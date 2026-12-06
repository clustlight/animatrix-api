package media

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"regexp"
	"strings"

	"github.com/clustlight/animatrix-api/internal/utils"
	"github.com/lib/pq"
)

//go:embed schema.sql
var schema string

var (
	ErrInvalid    = errors.New("invalid media resource")
	ErrBusy       = errors.New("media upload or deletion is already in progress")
	ErrHasSeasons = errors.New("series has seasons")
	resourceID    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,254}$`)
)

type Job struct {
	ID               int64  `json:"id"`
	Kind             string `json:"kind"`
	ResourceID       string `json:"resource_id"`
	Status           string `json:"status"`
	Attempts         int    `json:"attempts"`
	WaitingForUpload bool   `json:"waiting_for_upload"`
}

type Store struct{ db *sql.DB }

func NewStore(db *sql.DB) *Store { return &Store{db: db} }

func Install(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(505173918)"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, schema); err != nil {
		return err
	}
	return tx.Commit()
}

func keys(kind, id string) ([]string, error) {
	if !resourceID.MatchString(id) {
		return nil, ErrInvalid
	}
	switch kind {
	case "episode":
		if _, suffix, hasSeparator := strings.Cut(id, "_"); hasSeparator && (suffix == "" || suffix == "." || suffix == "..") {
			return nil, ErrInvalid
		}
		thumbnail, video := utils.EpisodeObjectKeys(id)
		return []string{thumbnail, video}, nil
	case "series":
		thumbnail, portrait := utils.SeriesObjectKeys(id)
		return []string{thumbnail, portrait}, nil
	default:
		return nil, ErrInvalid
	}
}

func lockResource(ctx context.Context, tx *sql.Tx, kind, id string) error {
	_, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtext($1), hashtext($2))", kind, id)
	return err
}

func IsDeletionPending(err error) bool {
	var postgresErr *pq.Error
	return errors.As(err, &postgresErr) && postgresErr.Constraint == "media_deletions_active"
}

func (s *Store) Enqueue(ctx context.Context, kind, id string) (Job, error) {
	objectKeys, err := keys(kind, id)
	if err != nil {
		return Job{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, err
	}
	defer tx.Rollback()
	if err := lockResource(ctx, tx, kind, id); err != nil {
		return Job{}, err
	}
	job, err := readJob(tx.QueryRowContext(ctx, jobQuery+` WHERE d.kind=$1 AND d.resource_id=$2 AND d.status<>'done'`, kind, id))
	if err == nil {
		return job, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Job{}, err
	}
	if err := deleteCatalogEntry(ctx, tx, kind, id); errors.Is(err, sql.ErrNoRows) {
		job, err := readJob(tx.QueryRowContext(ctx, jobQuery+` WHERE d.kind=$1 AND d.resource_id=$2
			AND d.status='done' ORDER BY d.id DESC LIMIT 1`, kind, id))
		if err != nil {
			return Job{}, err
		}
		return job, tx.Commit()
	} else if err != nil {
		return Job{}, err
	}
	var jobID int64
	err = tx.QueryRowContext(ctx, `INSERT INTO media_deletions(kind, resource_id, object_keys)
		VALUES ($1,$2,$3) RETURNING id`, kind, id, pq.Array(objectKeys)).Scan(&jobID)
	if err != nil {
		return Job{}, err
	}
	job, err = readJob(tx.QueryRowContext(ctx, jobQuery+" WHERE d.id=$1", jobID))
	if err != nil {
		return Job{}, err
	}
	return job, tx.Commit()
}

func deleteCatalogEntry(ctx context.Context, tx *sql.Tx, kind, id string) error {
	var row int
	if kind == "episode" {
		return tx.QueryRowContext(ctx, "DELETE FROM episodes WHERE episode_id=$1 RETURNING id", id).Scan(&row)
	}
	if err := tx.QueryRowContext(ctx, "SELECT id FROM series WHERE series_id=$1 FOR UPDATE", id).Scan(&row); err != nil {
		return err
	}
	var hasSeasons bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM seasons WHERE series_seasons=$1)", row).Scan(&hasSeasons); err != nil {
		return err
	}
	if hasSeasons {
		return ErrHasSeasons
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM series WHERE id=$1", row)
	return err
}

const jobQuery = `SELECT d.id, d.kind, d.resource_id, d.status, d.attempts,
	d.status='pending' AND EXISTS (
		SELECT 1 FROM media_uploads u WHERE u.kind=d.kind AND u.resource_id=d.resource_id
	)
	FROM media_deletions d`

func readJob(row *sql.Row) (Job, error) {
	var job Job
	err := row.Scan(&job.ID, &job.Kind, &job.ResourceID, &job.Status, &job.Attempts, &job.WaitingForUpload)
	return job, err
}

func (s *Store) Get(ctx context.Context, id int64) (Job, error) {
	return readJob(s.db.QueryRowContext(ctx, jobQuery+" WHERE d.id=$1", id))
}

func (s *Store) Retry(ctx context.Context, id int64) (Job, error) {
	if _, err := s.db.ExecContext(ctx, `UPDATE media_deletions SET status='pending', attempts=0,
		next_attempt_at=now() WHERE id=$1 AND status='failed'`, id); err != nil {
		return Job{}, err
	}
	return s.Get(ctx, id)
}

// A reservation is released by its holder. A lost process must be confirmed
// stopped before releasing its reservation because it may still be writing.
func (s *Store) ReserveUpload(ctx context.Context, kind, id, token string) error {
	if _, err := keys(kind, id); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockResource(ctx, tx, kind, id); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO media_uploads(kind, resource_id, token)
		SELECT $1,$2,$3 WHERE NOT EXISTS (
			SELECT 1 FROM media_deletions WHERE kind=$1 AND resource_id=$2 AND status<>'done'
		) ON CONFLICT (kind, resource_id) DO UPDATE SET token=EXCLUDED.token
		WHERE media_uploads.token=EXCLUDED.token`, kind, id, token)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return ErrBusy
	}
	return tx.Commit()
}

func (s *Store) ReleaseUpload(ctx context.Context, kind, id, token string) error {
	if _, err := keys(kind, id); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM media_uploads WHERE kind=$1 AND resource_id=$2 AND token=$3`, kind, id, token)
	return err
}
