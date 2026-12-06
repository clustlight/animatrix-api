package media

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/lib/pq"
	"github.com/minio/minio-go/v7"
)

type ObjectRemover interface {
	Remove(ctx context.Context, keys []string) error
}

type MinIO struct {
	Client *minio.Client
	Bucket string
}

func (m MinIO) Remove(ctx context.Context, keys []string) error {
	versioning, err := m.Client.GetBucketVersioning(ctx, m.Bucket)
	if err != nil {
		return fmt.Errorf("read bucket versioning: %w", err)
	}
	for _, key := range keys {
		if versioning.Enabled() || versioning.Suspended() {
			err = m.removeVersions(ctx, key)
		} else {
			err = m.Client.RemoveObject(ctx, m.Bucket, key, minio.RemoveObjectOptions{})
		}
		if err != nil {
			return fmt.Errorf("remove object %q: %w", key, err)
		}
	}
	return nil
}

func (m MinIO) removeVersions(ctx context.Context, key string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var previous []string
	var latest string
	for obj := range m.Client.ListObjects(ctx, m.Bucket, minio.ListObjectsOptions{
		Prefix: key, Recursive: true, WithVersions: true,
	}) {
		if obj.Err != nil {
			return obj.Err
		}
		if obj.Key != key {
			continue
		}
		if obj.VersionID == "" {
			return errors.New("MinIO returned an empty version ID")
		}
		if obj.IsLatest {
			latest = obj.VersionID
		} else {
			previous = append(previous, obj.VersionID)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Keep the latest entry in place until older data is gone.
	for _, version := range append(previous, latest) {
		if version == "" {
			continue
		}
		if err := m.Client.RemoveObject(ctx, m.Bucket, key, minio.RemoveObjectOptions{VersionID: version}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) Run(ctx context.Context, storage ObjectRemover) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		processed, err := s.processNext(ctx, storage)
		if err != nil && ctx.Err() == nil {
			log.Printf("media deletion worker: %v", err)
		}
		if processed && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Store) processNext(ctx context.Context, storage ObjectRemover) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var id int64
	var keys []string
	var attempts int
	err = tx.QueryRowContext(ctx, `SELECT d.id, d.object_keys, d.attempts FROM media_deletions d
		WHERE d.status='pending' AND d.next_attempt_at<=now()
		AND NOT EXISTS (
			SELECT 1 FROM media_uploads u WHERE u.kind=d.kind AND u.resource_id=d.resource_id
		)
		ORDER BY d.next_attempt_at,d.id LIMIT 1 FOR UPDATE OF d SKIP LOCKED`).
		Scan(&id, pq.Array(&keys), &attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	removeCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	removeErr := storage.Remove(removeCtx, keys)
	cancel()
	attempts++
	status := "done"
	var delay int
	if removeErr != nil {
		log.Printf("media deletion %d attempt %d: %v", id, attempts, removeErr)
		status = "pending"
		delay = 5 << (attempts - 1)
		if attempts >= 5 {
			status = "failed"
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE media_deletions
		SET status=$2, attempts=$3, next_attempt_at=clock_timestamp()+($4::integer * interval '1 second')
		WHERE id=$1`, id, status, attempts, delay); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
