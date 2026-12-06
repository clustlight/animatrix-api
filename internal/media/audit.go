package media

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/clustlight/animatrix-api/internal/utils"
	"github.com/minio/minio-go/v7"
)

type AuditReport struct {
	Bucket     string      `json:"bucket"`
	StartedAt  time.Time   `json:"started_at"`
	FinishedAt time.Time   `json:"finished_at"`
	Summary    AuditCounts `json:"summary"`
	Findings   []Finding   `json:"findings"`
}

type AuditCounts struct {
	RegisteredKeys int `json:"registered_keys"`
	ScannedObjects int `json:"scanned_objects"`
	MissingVideos  int `json:"missing_videos"`
	MissingImages  int `json:"missing_images"`
	Unregistered   int `json:"unregistered_objects"`
	Changing       int `json:"changing_objects"`
	DeletionFailed int `json:"deletion_failed_objects"`
	Unmanaged      int `json:"unmanaged_objects"`
}

type Finding struct {
	Difference string `json:"difference"`
	Activity   string `json:"activity,omitempty"`
	Kind       string `json:"kind"`
	ID         string `json:"resource_id"`
	Media      string `json:"media"`
	Key        string `json:"key"`
}

type auditAsset struct {
	kind  string
	id    string
	media string
}

type auditInventory struct {
	registered map[string]auditAsset
	activity   map[string]string
}

// Audit reads the current object listing between two short catalog snapshots.
func (s *Store) Audit(ctx context.Context, storage MinIO) (AuditReport, error) {
	started := time.Now().UTC()
	before, err := s.auditInventory(ctx)
	if err != nil {
		return AuditReport{}, fmt.Errorf("read initial catalog inventory: %w", err)
	}
	listCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	objects := make(map[string]struct{})
	for obj := range storage.Client.ListObjects(listCtx, storage.Bucket, minio.ListObjectsOptions{Recursive: true}) {
		if obj.Err != nil {
			return AuditReport{}, fmt.Errorf("list current objects in %q: %w", storage.Bucket, obj.Err)
		}
		objects[obj.Key] = struct{}{}
	}
	if err := ctx.Err(); err != nil {
		return AuditReport{}, err
	}
	after, err := s.auditInventory(ctx)
	if err != nil {
		return AuditReport{}, fmt.Errorf("read final catalog inventory: %w", err)
	}
	report := compareMedia(before, after, objects)
	report.Bucket = storage.Bucket
	report.StartedAt, report.FinishedAt = started, time.Now().UTC()
	return report, nil
}

func (s *Store) auditInventory(ctx context.Context) (auditInventory, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return auditInventory{}, err
	}
	defer tx.Rollback()
	inventory := auditInventory{registered: make(map[string]auditAsset), activity: make(map[string]string)}
	rows, err := tx.QueryContext(ctx, `
SELECT 'episode', episode_id FROM episodes
UNION ALL SELECT 'series', series_id FROM series
UNION ALL SELECT 'season', season_id FROM seasons`)
	if err != nil {
		return auditInventory{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var kind, id string
		if err := rows.Scan(&kind, &id); err != nil {
			return auditInventory{}, err
		}
		switch kind {
		case "episode":
			thumbnail, video := utils.EpisodeObjectKeys(id)
			inventory.remember(thumbnail, auditAsset{kind, id, "thumbnail"})
			inventory.remember(video, auditAsset{kind, id, "video"})
		case "series":
			thumbnail, portrait := utils.SeriesObjectKeys(id)
			inventory.remember(thumbnail, auditAsset{kind, id, "thumbnail"})
			inventory.remember(portrait, auditAsset{kind, id, "portrait"})
		case "season":
			inventory.remember(utils.SeasonThumbnailObjectKey(id), auditAsset{kind, id, "thumbnail"})
		}
	}
	if err := rows.Err(); err != nil {
		return auditInventory{}, err
	}
	if err := inventory.readActivity(ctx, tx); err != nil {
		return auditInventory{}, err
	}
	return inventory, tx.Commit()
}

func (i auditInventory) remember(key string, asset auditAsset) {
	old, exists := i.registered[key]
	// Series images can also be referenced by seasons or older episode IDs.
	if !exists ||
		(old.kind == "season" && asset.kind != "season") ||
		(old.kind == "episode" && asset.kind == "series") ||
		(asset.kind == old.kind && asset.id < old.id) {
		i.registered[key] = asset
	}
}

func (i auditInventory) readActivity(ctx context.Context, tx *sql.Tx) error {
	var hasUploads, hasDeletions bool
	if err := tx.QueryRowContext(ctx, "SELECT to_regclass('media_uploads') IS NOT NULL, to_regclass('media_deletions') IS NOT NULL").
		Scan(&hasUploads, &hasDeletions); err != nil {
		return err
	}
	if hasUploads {
		rows, err := tx.QueryContext(ctx, "SELECT kind, resource_id FROM media_uploads")
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var kind, id string
			if err := rows.Scan(&kind, &id); err != nil {
				return err
			}
			keys, err := keys(kind, id)
			if err != nil {
				return err
			}
			for _, key := range keys {
				i.activity[key] = "upload_reserved"
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	if !hasDeletions {
		return nil
	}
	rows, err := tx.QueryContext(ctx, "SELECT unnest(object_keys), status FROM media_deletions WHERE status <> 'done'")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key, status string
		if err := rows.Scan(&key, &status); err != nil {
			return err
		}
		activity := "deletion_" + status
		if i.activity[key] != "deletion_failed" {
			i.activity[key] = activity
		}
	}
	return rows.Err()
}

func compareMedia(before, after auditInventory, objects map[string]struct{}) AuditReport {
	report := AuditReport{
		Summary:  AuditCounts{RegisteredKeys: len(after.registered), ScannedObjects: len(objects)},
		Findings: make([]Finding, 0),
	}
	for key, asset := range after.registered {
		if _, exists := objects[key]; !exists {
			report.add("missing", auditActivity(before, after, key), key, asset)
		}
	}
	for key := range objects {
		if _, registered := after.registered[key]; registered {
			continue
		}
		asset, registeredBefore := before.registered[key]
		if !registeredBefore {
			var recognized bool
			asset, recognized = identifyObject(key)
			if !recognized {
				report.Summary.Unmanaged++
				continue
			}
		}
		report.add("unregistered", auditActivity(before, after, key), key, asset)
	}
	slices.SortFunc(report.Findings, func(a, b Finding) int { return strings.Compare(a.Key, b.Key) })
	return report
}

func auditActivity(before, after auditInventory, key string) string {
	if activity := after.activity[key]; activity != "" {
		return activity
	}
	if before.activity[key] != "" || before.registered[key] != after.registered[key] {
		return "changed_during_scan"
	}
	return ""
}

func (r *AuditReport) add(difference, activity, key string, asset auditAsset) {
	r.Findings = append(r.Findings, Finding{
		Difference: difference, Activity: activity, Kind: asset.kind, ID: asset.id, Media: asset.media, Key: key,
	})
	switch {
	case activity == "deletion_failed":
		r.Summary.DeletionFailed++
	case activity != "":
		r.Summary.Changing++
	case difference == "unregistered":
		r.Summary.Unregistered++
	case asset.media == "video":
		r.Summary.MissingVideos++
	default:
		r.Summary.MissingImages++
	}
}

func identifyObject(key string) (auditAsset, bool) {
	parts := strings.Split(key, "/")
	if len(parts) < 2 || len(parts) > 3 || !resourceID.MatchString(parts[0]) {
		return auditAsset{}, false
	}
	switch len(parts) {
	case 2:
		switch parts[1] {
		case "thumbnail.png":
			return auditAsset{"series", parts[0], "thumbnail"}, true
		case "portrait.png":
			return auditAsset{"series", parts[0], "portrait"}, true
		case "video.mp4":
			return auditAsset{"episode", parts[0], "video"}, true
		}
	case 3:
		id := parts[0] + "_" + parts[1]
		objectKeys, err := keys("episode", id)
		if err != nil {
			return auditAsset{}, false
		}
		switch key {
		case objectKeys[0]:
			return auditAsset{"episode", id, "thumbnail"}, true
		case objectKeys[1]:
			return auditAsset{"episode", id, "video"}, true
		}
	}
	return auditAsset{}, false
}
