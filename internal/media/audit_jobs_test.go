package media

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestAuditJobRecoveryAndPagination(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	db := openMediaTestDB(t, ctx)
	if _, err := db.ExecContext(ctx, `CREATE TABLE episodes (episode_id text); CREATE TABLE series (series_id text)`); err != nil {
		t.Fatal(err)
	}
	if err := Install(ctx, db); err != nil {
		t.Fatal(err)
	}
	store := NewStore(db)
	if latest, err := store.LatestAudit(ctx); err != nil || latest != nil {
		t.Fatalf("empty audit: %+v, %v", latest, err)
	}
	failed, err := store.QueueAudit(ctx)
	if err != nil || failed.Status != "pending" {
		t.Fatalf("queued audit: %+v, %v", failed, err)
	}
	if other, err := store.QueueAudit(ctx); err != nil || other.ID != failed.ID {
		t.Fatalf("duplicate audit: %+v, %v", other, err)
	}
	if _, err := store.AuditFindings(ctx, failed.ID, "", "", 1); !errors.Is(err, ErrAuditIncomplete) {
		t.Fatalf("findings before completion: %v", err)
	}
	unavailable := errors.New("MinIO unavailable")
	err = store.processAudit(ctx, func(context.Context) (AuditReport, error) { return AuditReport{}, unavailable })
	if !errors.Is(err, unavailable) {
		t.Fatalf("audit worker failure: %v", err)
	}
	if job, err := store.AuditJob(ctx, failed.ID); err != nil || job.Status != "failed" {
		t.Fatalf("failed audit: %+v, %v", job, err)
	}

	job, err := store.QueueAudit(ctx)
	if err != nil || job.ID == failed.ID {
		t.Fatalf("next audit: %+v, %v", job, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE media_audits SET status='running', attempt=1,
		lease_until=clock_timestamp()-interval '1 second' WHERE id=$1`, job.ID); err != nil {
		t.Fatal(err)
	}
	report := AuditReport{Bucket: "audit-bucket"}
	for i := 0; i <= AuditPageSize; i++ {
		id := fmt.Sprintf("series%03d_s1_p1", i)
		report.add("missing", "", fmt.Sprintf("series%03d/s1_p1/video.mp4", i), auditAsset{"episode", id, "video"})
	}
	if err := store.processAudit(ctx, func(context.Context) (AuditReport, error) {
		if err := store.finishAudit(ctx, auditClaim{job.ID, 1}, nil); err == nil {
			t.Error("expired worker updated a reclaimed audit")
		}
		return report, nil
	}); err != nil {
		t.Fatal(err)
	}
	first, err := store.AuditFindings(ctx, job.ID, "missing_video", "", 1)
	if err != nil || !first.HasMore || len(first.Findings) != AuditPageSize {
		t.Fatalf("first page: %+v, %v", first, err)
	}
	second, err := store.AuditFindings(ctx, job.ID, "missing_video", "", 2)
	if err != nil || second.HasMore || len(second.Findings) != 1 || second.Findings[0].ID != "series100_s1_p1" {
		t.Fatalf("second page: %+v, %v", second, err)
	}
}
