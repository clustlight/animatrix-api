package media

import (
	"context"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
)

func TestCompareMediaKeepsCatalogChangesOutOfMismatchTotals(t *testing.T) {
	const (
		newKey      = "24-new/s1_p1/video.mp4"
		oldKey      = "12-old/s2_p1/video.mp4"
		releasedKey = "17-upload/s1_p1/thumbnail.png"
	)
	before := auditInventory{
		registered: map[string]auditAsset{oldKey: {"episode", "12-old_s2_p1", "video"}},
		activity:   map[string]string{releasedKey: "upload_reserved"},
	}
	after := auditInventory{
		registered: map[string]auditAsset{newKey: {"episode", "24-new_s1_p1", "video"}},
	}
	objects := map[string]struct{}{oldKey: {}, releasedKey: {}}
	report := compareMedia(before, after, objects)
	if expected := (AuditCounts{RegisteredKeys: 1, ScannedObjects: 2, Changing: 3}); report.Summary != expected {
		t.Fatalf("summary %+v, want %+v", report.Summary, expected)
	}
	for _, item := range report.Findings {
		if item.Activity != "changed_during_scan" {
			t.Errorf("expected a catalog change: %+v", item)
		}
	}
}

func TestStorageAudit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client := openMediaTestMinIO(t)
	db := openMediaTestDB(t, ctx)
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE episodes (episode_id text PRIMARY KEY);
		CREATE TABLE series (series_id text PRIMARY KEY);
		CREATE TABLE seasons (season_id text PRIMARY KEY);
		INSERT INTO episodes VALUES ('26-missing_s1_p1'), ('26-good_s1_p2'), ('26-uploading_s1_p3'), ('26-removed_s1_p4');
		INSERT INTO series VALUES ('26-good');
		INSERT INTO seasons VALUES ('26-moved_s1');
	`); err != nil {
		t.Fatal(err)
	}
	bucket := "audit-test-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	if err := client.MakeBucket(ctx, bucket, minio.MakeBucketOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := client.EnableVersioning(ctx, bucket); err != nil {
		t.Fatal(err)
	}
	storage := MinIO{Client: client, Bucket: bucket}
	const hidden = "26-removed/s1_p4/video.mp4"
	objectKeys := []string{
		hidden, "26-good/s1_p2/video.mp4", "26-good/s1_p2/thumbnail.png", "26-good/thumbnail.png",
		"26-moved/thumbnail.png", "26-orphan/s1_p1/video.mp4", "26-pending/s1_p1/video.mp4",
		"26-failed/s1_p1/video.mp4", "reports/notes.txt",
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if err := storage.Remove(cleanup, objectKeys); err != nil {
			t.Error(err)
		}
		if err := client.RemoveBucket(cleanup, bucket); err != nil {
			t.Error(err)
		}
	})
	for _, key := range objectKeys {
		if _, err := client.PutObject(ctx, bucket, key, strings.NewReader("media"), 5, minio.PutObjectOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := client.RemoveObject(ctx, bucket, hidden, minio.RemoveObjectOptions{}); err != nil {
		t.Fatal(err)
	}

	store := NewStore(db)
	report, err := store.Audit(ctx, storage)
	if err != nil {
		t.Fatalf("audit before media queue installation: %v", err)
	}
	if report.Summary.Changing != 0 || report.Summary.Unregistered != 3 {
		t.Fatalf("unexpected initial summary: %+v", report.Summary)
	}
	if err := Install(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := store.ReserveUpload(ctx, "episode", "26-uploading_s1_p3", "7d1315a7-055e-4855-9917-dfbafb5e95e8"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO media_deletions(kind, resource_id, object_keys, status) VALUES
		('episode', '26-pending_s1_p1', ARRAY['26-pending/s1_p1/video.mp4'], 'pending'),
		('episode', '26-failed_s1_p1', ARRAY['26-failed/s1_p1/video.mp4'], 'failed')`); err != nil {
		t.Fatal(err)
	}

	report, err = store.Audit(ctx, storage)
	if err != nil {
		t.Fatal(err)
	}
	expected := AuditCounts{
		RegisteredKeys: 11, ScannedObjects: 8, MissingVideos: 2, MissingImages: 3,
		Unregistered: 1, Changing: 3, DeletionFailed: 1, Unmanaged: 1,
	}
	if report.Summary != expected {
		t.Fatalf("summary %+v, want %+v", report.Summary, expected)
	}
	findings := make(map[string]string)
	for _, item := range report.Findings {
		findings[item.Key] = item.Difference + "/" + item.Activity
	}
	if expected := (map[string]string{
		"26-failed/s1_p1/video.mp4":        "unregistered/deletion_failed",
		"26-good/portrait.png":             "missing/",
		"26-missing/s1_p1/thumbnail.png":   "missing/",
		"26-missing/s1_p1/video.mp4":       "missing/",
		"26-orphan/s1_p1/video.mp4":        "unregistered/",
		"26-pending/s1_p1/video.mp4":       "unregistered/deletion_pending",
		"26-removed/s1_p4/thumbnail.png":   "missing/",
		hidden:                             "missing/",
		"26-uploading/s1_p3/thumbnail.png": "missing/upload_reserved",
		"26-uploading/s1_p3/video.mp4":     "missing/upload_reserved",
	}); !reflect.DeepEqual(findings, expected) {
		t.Fatalf("findings %+v, want %+v", findings, expected)
	}

	job, err := store.QueueAudit(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.processAudit(ctx, func(ctx context.Context) (AuditReport, error) { return store.Audit(ctx, storage) }); err != nil {
		t.Fatal(err)
	}
	latest, err := store.LatestAudit(ctx)
	if err != nil || latest == nil || latest.ID != job.ID || latest.Status != "done" ||
		latest.Summary == nil || *latest.Summary != expected {
		t.Fatalf("completed audit: %+v, %v", latest, err)
	}
	page, err := store.AuditFindings(ctx, job.ID, "unregistered", "26-ORPHAN", 1)
	if err != nil || len(page.Findings) != 1 || page.Findings[0].Key != "26-orphan/s1_p1/video.mp4" {
		t.Fatalf("filtered audit findings: %+v, %v", page, err)
	}
}
