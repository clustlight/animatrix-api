package media

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/lib/pq"
)

type auditClaim struct {
	id      int64
	attempt int
}

func (s *Store) RunAudits(ctx context.Context, storage MinIO) {
	run := func(ctx context.Context) (AuditReport, error) { return s.Audit(ctx, storage) }
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := s.processAudit(ctx, run); err != nil && ctx.Err() == nil {
			log.Printf("media audit worker: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Store) processAudit(ctx context.Context, run func(context.Context) (AuditReport, error)) error {
	var claim auditClaim
	err := s.db.QueryRowContext(ctx, `
WITH candidate AS (
    SELECT id FROM media_audits
    WHERE status='pending' OR (status='running' AND lease_until<=clock_timestamp())
    ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED
)
UPDATE media_audits j SET status='running', attempt=attempt+1, started_at=clock_timestamp(),
    lease_until=clock_timestamp()+interval '90 seconds'
FROM candidate WHERE j.id=candidate.id RETURNING j.id, j.attempt`).Scan(&claim.id, &claim.attempt)
	var postgresErr *pq.Error
	if errors.Is(err, sql.ErrNoRows) || (errors.As(err, &postgresErr) && postgresErr.Code == "42P01") {
		return nil
	}
	if err != nil {
		return err
	}

	auditCtx, cancelAudit := context.WithTimeout(ctx, 30*time.Minute)
	defer cancelAudit()
	leaseCtx, stopLease := context.WithCancel(ctx)
	leaseDone := make(chan error, 1)
	go func() {
		err := s.renewAuditLease(leaseCtx, claim)
		if err != nil {
			cancelAudit()
		}
		leaseDone <- err
	}()
	report, auditErr := run(auditCtx)
	stopLease()
	if err := <-leaseDone; err != nil {
		return fmt.Errorf("audit %d lost its lease: %w", claim.id, err)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if auditErr == nil {
		auditErr = auditCtx.Err()
	}
	if auditErr != nil {
		if err := s.finishAudit(ctx, claim, nil); err != nil {
			return errors.Join(auditErr, err)
		}
		return fmt.Errorf("audit %d failed: %w", claim.id, auditErr)
	}
	return s.finishAudit(ctx, claim, &report)
}

func (s *Store) renewAuditLease(ctx context.Context, claim auditClaim) error {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			result, err := s.db.ExecContext(ctx, `UPDATE media_audits
SET lease_until=clock_timestamp()+interval '90 seconds'
WHERE id=$1 AND attempt=$2 AND status='running' AND lease_until>clock_timestamp()`, claim.id, claim.attempt)
			if ctx.Err() != nil {
				return nil
			}
			if err := checkAuditClaim(result, err); err != nil {
				return err
			}
		}
	}
}

func (s *Store) finishAudit(ctx context.Context, claim auditClaim, report *AuditReport) error {
	const finish = `UPDATE media_audits SET status=$3, finished_at=clock_timestamp(),
lease_until=NULL, bucket=$4, summary=$5::jsonb
WHERE id=$1 AND attempt=$2 AND status='running' AND lease_until>clock_timestamp()`
	if report == nil {
		return checkAuditClaim(s.db.ExecContext(ctx, finish, claim.id, claim.attempt, "failed", nil, nil))
	}
	summary, err := json.Marshal(report.Summary)
	if err != nil {
		return err
	}
	findings, err := json.Marshal(report.Findings)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := checkAuditClaim(tx.ExecContext(ctx, finish, claim.id, claim.attempt, "done", report.Bucket, string(summary))); err != nil {
		return err
	}
	if len(report.Findings) > 0 {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO media_audit_findings(audit_id, position, difference, activity, kind, resource_id, media, object_key)
SELECT $1, position, item->>'difference', COALESCE(item->>'activity', ''), item->>'kind',
    item->>'resource_id', item->>'media', item->>'key'
FROM jsonb_array_elements($2::jsonb) WITH ORDINALITY AS finding(item, position)`, claim.id, string(findings)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func checkAuditClaim(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err == nil && affected != 1 {
		return errors.New("audit lease expired or was claimed by another worker")
	}
	return err
}
