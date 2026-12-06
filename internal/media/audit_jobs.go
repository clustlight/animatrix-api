package media

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
	"unicode/utf8"
)

const auditJobColumns = "id, status, requested_at, started_at, finished_at, bucket, summary"

const AuditPageSize = 100

var ErrAuditIncomplete = errors.New("media audit results are not available")

type AuditJob struct {
	ID          int64        `json:"id"`
	Status      string       `json:"status"`
	RequestedAt time.Time    `json:"requested_at"`
	StartedAt   *time.Time   `json:"started_at"`
	FinishedAt  *time.Time   `json:"finished_at"`
	Bucket      *string      `json:"bucket"`
	Summary     *AuditCounts `json:"summary"`
}

type FindingPage struct {
	Findings []Finding `json:"findings"`
	Page     int       `json:"page"`
	PageSize int       `json:"page_size"`
	HasMore  bool      `json:"has_more"`
}

func (s *Store) QueueAudit(ctx context.Context) (AuditJob, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AuditJob{}, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(505173919)"); err != nil {
		return AuditJob{}, err
	}
	job, err := scanAuditJob(tx.QueryRowContext(ctx, "SELECT "+auditJobColumns+" FROM media_audits WHERE status IN ('pending', 'running')"))
	if errors.Is(err, sql.ErrNoRows) {
		job, err = scanAuditJob(tx.QueryRowContext(ctx, "INSERT INTO media_audits DEFAULT VALUES RETURNING "+auditJobColumns))
	}
	if err != nil {
		return AuditJob{}, err
	}
	return job, tx.Commit()
}

func (s *Store) LatestAudit(ctx context.Context) (*AuditJob, error) {
	job, err := scanAuditJob(s.db.QueryRowContext(ctx, "SELECT "+auditJobColumns+" FROM media_audits ORDER BY id DESC LIMIT 1"))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &job, err
}

func (s *Store) AuditJob(ctx context.Context, id int64) (AuditJob, error) {
	return scanAuditJob(s.db.QueryRowContext(ctx, "SELECT "+auditJobColumns+" FROM media_audits WHERE id=$1", id))
}

func scanAuditJob(row *sql.Row) (AuditJob, error) {
	var job AuditJob
	var summary []byte
	if err := row.Scan(&job.ID, &job.Status, &job.RequestedAt, &job.StartedAt, &job.FinishedAt, &job.Bucket, &summary); err != nil {
		return AuditJob{}, err
	}
	if summary != nil {
		if err := json.Unmarshal(summary, &job.Summary); err != nil {
			return AuditJob{}, err
		}
	}
	return job, nil
}

func (s *Store) AuditFindings(ctx context.Context, id int64, filter, search string, page int) (FindingPage, error) {
	switch filter {
	case "", "missing_video", "missing_image", "unregistered", "changing", "deletion_failed":
	default:
		return FindingPage{}, ErrInvalid
	}
	if page < 1 || page > 10_000_000 || utf8.RuneCountInString(search) > 255 {
		return FindingPage{}, ErrInvalid
	}

	job, err := s.AuditJob(ctx, id)
	if err != nil {
		return FindingPage{}, err
	}
	if job.Status != "done" {
		return FindingPage{}, ErrAuditIncomplete
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT difference, activity, kind, resource_id, media, object_key FROM media_audit_findings
WHERE audit_id=$1
  AND ($2='' OR CASE $2
    WHEN 'missing_video' THEN difference='missing' AND media='video' AND activity=''
    WHEN 'missing_image' THEN difference='missing' AND media<>'video' AND activity=''
    WHEN 'unregistered' THEN difference='unregistered' AND activity=''
    WHEN 'changing' THEN activity NOT IN ('', 'deletion_failed')
    WHEN 'deletion_failed' THEN activity='deletion_failed'
    END)
  AND ($3='' OR strpos(lower(resource_id), lower($3))>0 OR strpos(lower(object_key), lower($3))>0)
ORDER BY position LIMIT $4 OFFSET $5`, id, filter, search, AuditPageSize+1, int64(page-1)*AuditPageSize)
	if err != nil {
		return FindingPage{}, err
	}
	defer rows.Close()
	result := FindingPage{Page: page, PageSize: AuditPageSize, Findings: make([]Finding, 0, AuditPageSize)}
	for rows.Next() {
		var finding Finding
		if err := rows.Scan(&finding.Difference, &finding.Activity, &finding.Kind, &finding.ID, &finding.Media, &finding.Key); err != nil {
			return FindingPage{}, err
		}
		if len(result.Findings) == AuditPageSize {
			result.HasMore = true
			break
		}
		result.Findings = append(result.Findings, finding)
	}
	return result, rows.Err()
}
