package handler

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/clustlight/animatrix-api/internal/catalog"
	"github.com/lib/pq"
)

const syoboiRefreshSchema = `
CREATE TABLE IF NOT EXISTS animatrix_syoboi_refresh (
    singleton boolean PRIMARY KEY CHECK (singleton),
    status text NOT NULL,
    pending_tids bigint[] NOT NULL,
    total integer NOT NULL,
    updated_seasons integer NOT NULL DEFAULT 0,
    attempts integer NOT NULL DEFAULT 0,
    next_run_at timestamptz NOT NULL DEFAULT now()
);
ALTER TABLE animatrix_syoboi_refresh
    ADD COLUMN IF NOT EXISTS job_id bigint NOT NULL DEFAULT 1,
    ADD COLUMN IF NOT EXISTS next_start_at timestamptz`

const (
	syoboiRefreshCooldown = 10 * time.Minute
	syoboiBatchSize       = 100
	syoboiBatchInterval   = 5 * time.Second
	syoboiBatchLock       = 520247222
)

type syoboiRefreshStatus struct {
	JobID          int64      `json:"job_id,omitempty"`
	Status         string     `json:"status"`
	Total          int        `json:"total"`
	Processed      int        `json:"processed"`
	UpdatedSeasons int        `json:"updated_seasons"`
	NextRunAt      *time.Time `json:"next_run_at,omitempty"`
	NextStartAt    *time.Time `json:"next_start_at,omitempty"`
}

func (h *syoboiHandler) titleRefreshStatus(ctx context.Context) (syoboiRefreshStatus, error) {
	status := syoboiRefreshStatus{Status: "idle"}
	err := h.db.QueryRowContext(ctx, `
SELECT job_id, status, total, total - cardinality(pending_tids), updated_seasons,
       CASE WHEN status IN ('running', 'failed') AND next_run_at > now() THEN next_run_at END,
       CASE WHEN next_start_at > now() THEN next_start_at END
FROM animatrix_syoboi_refresh`).Scan(
		&status.JobID, &status.Status, &status.Total, &status.Processed, &status.UpdatedSeasons,
		&status.NextRunAt, &status.NextStartAt)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return status, err
}

func (h *syoboiHandler) getTitleRefresh(w http.ResponseWriter, r *http.Request) {
	status, err := h.titleRefreshStatus(r.Context())
	if err != nil {
		log.Printf("read Syoboi refresh: %v", err)
		http.Error(w, "failed to read Syoboi refresh status", http.StatusInternalServerError)
		return
	}
	writeTitleRefresh(w, status, http.StatusOK)
}

func (h *syoboiHandler) startTitleRefresh(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	status, err := h.titleRefreshStatus(ctx)
	started := false
	if err == nil && status.Status != "running" && status.NextStartAt == nil {
		started, err = h.queueTitleRefresh(ctx)
		if err == nil {
			status, err = h.titleRefreshStatus(ctx)
		}
	}
	if err != nil {
		log.Printf("start Syoboi refresh: %v", err)
		http.Error(w, "failed to start Syoboi refresh", http.StatusInternalServerError)
		return
	}
	if !started && status.Status != "running" && status.NextStartAt != nil {
		setSyoboiRetryAfter(w, time.Until(*status.NextStartAt))
		writeTitleRefresh(w, status, http.StatusTooManyRequests)
		return
	}
	writeTitleRefresh(w, status, http.StatusAccepted)
}

func (h *syoboiHandler) queueTitleRefresh(ctx context.Context) (bool, error) {
	// The conflict condition applies across replicas. A failed job can resume its pending TIDs.
	result, err := h.db.ExecContext(ctx, `
WITH targets AS (
    SELECT ARRAY(
        SELECT DISTINCT shoboi_tid FROM seasons
        WHERE shoboi_tid BETWEEN 1 AND 4294967295
        ORDER BY shoboi_tid
    ) AS tids
)
INSERT INTO animatrix_syoboi_refresh AS job (singleton, status, pending_tids, total, next_start_at)
SELECT true, CASE WHEN cardinality(tids) = 0 THEN 'completed' ELSE 'running' END, tids, cardinality(tids),
       clock_timestamp() + $1 * interval '1 second'
FROM targets
ON CONFLICT (singleton) DO UPDATE SET
    status = CASE WHEN job.status = 'failed' THEN 'running' ELSE EXCLUDED.status END,
    pending_tids = CASE WHEN job.status = 'failed' THEN job.pending_tids ELSE EXCLUDED.pending_tids END,
    total = CASE WHEN job.status = 'failed' THEN job.total ELSE EXCLUDED.total END,
    updated_seasons = CASE WHEN job.status = 'failed' THEN job.updated_seasons ELSE 0 END,
    attempts = 0,
    job_id = job.job_id + 1,
    next_run_at = GREATEST(job.next_run_at, now()),
    next_start_at = clock_timestamp() + $1 * interval '1 second'
WHERE job.status <> 'running'
  AND (job.next_start_at IS NULL OR job.next_start_at <= clock_timestamp())`, syoboiRefreshCooldown.Seconds())
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows != 0, err
}

func (h *syoboiHandler) cancelTitleRefresh(w http.ResponseWriter, r *http.Request) {
	jobID, err := strconv.ParseInt(r.URL.Query().Get("job_id"), 10, 64)
	if err != nil || jobID <= 0 {
		http.Error(w, "'job_id' must be a positive integer", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	_, err = h.db.ExecContext(ctx, `
UPDATE animatrix_syoboi_refresh SET status = 'canceled'
WHERE job_id = $1 AND status IN ('running', 'failed')`, jobID)
	if err != nil {
		log.Printf("cancel Syoboi refresh: %v", err)
		http.Error(w, "failed to cancel Syoboi refresh", http.StatusInternalServerError)
		return
	}
	status, err := h.titleRefreshStatus(ctx)
	if err != nil {
		log.Printf("read canceled Syoboi refresh: %v", err)
		http.Error(w, "failed to read Syoboi refresh status", http.StatusInternalServerError)
		return
	}
	code := http.StatusOK
	if status.JobID != jobID {
		code = http.StatusConflict
	}
	writeTitleRefresh(w, status, code)
}

func writeTitleRefresh(w http.ResponseWriter, status syoboiRefreshStatus, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(status)
}

func (h *syoboiHandler) runTitleRefresh(ctx context.Context) {
	ticker := time.NewTicker(syoboiBatchInterval)
	defer ticker.Stop()
	for {
		if err := h.refreshTitleBatch(ctx); err != nil && ctx.Err() == nil {
			log.Printf("Syoboi refresh: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (h *syoboiHandler) refreshTitleBatch(ctx context.Context) error {
	tx, err := h.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var locked bool
	if err := tx.QueryRowContext(ctx, "SELECT pg_try_advisory_xact_lock($1)", syoboiBatchLock).Scan(&locked); err != nil || !locked {
		return err
	}
	var jobID int64
	var tids pq.Int64Array
	var attempts int
	// Serialize workers across replicas without locking the job row during the upstream request.
	err = tx.QueryRowContext(ctx, `
SELECT job_id, pending_tids[1:$1], attempts FROM animatrix_syoboi_refresh
WHERE status = 'running' AND next_run_at <= now()`, syoboiBatchSize).Scan(&jobID, &tids, &attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	metadata, fetchErr := h.fetchTitleBatch(ctx, tx, jobID, tids)
	// Cancel and start can update the job while fetching. Only the same active job may apply data.
	var currentStatus string
	err = tx.QueryRowContext(ctx, `
SELECT status FROM animatrix_syoboi_refresh WHERE job_id = $1 FOR UPDATE`, jobID).Scan(&currentStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if currentStatus != "running" {
		var responseErr *syoboiStatusError
		if errors.As(fetchErr, &responseErr) &&
			(responseErr.status == http.StatusTooManyRequests || responseErr.status == http.StatusServiceUnavailable) {
			// Honor a retry delay learned just as the user canceled.
			_, err := tx.ExecContext(ctx, `
UPDATE animatrix_syoboi_refresh
SET next_run_at = GREATEST(next_run_at, clock_timestamp() + $2 * interval '1 second')
WHERE job_id = $1`, jobID, responseErr.retryAfter.Seconds())
			if err != nil {
				return err
			}
			return tx.Commit()
		}
		return nil
	}
	if fetchErr != nil {
		delay, retry := syoboiRefreshRetry(fetchErr, attempts)
		addAttempt := 1
		var responseErr *syoboiStatusError
		if errors.As(fetchErr, &responseErr) && responseErr.deferred {
			// An interactive lookup already learned the upstream retry time.
			addAttempt = 0
		} else {
			log.Printf("fetch Syoboi title metadata (attempt %d): %v", attempts+1, fetchErr)
		}
		status := "failed"
		if retry && (addAttempt == 0 || attempts < 2) {
			status = "running"
		}
		_, err := tx.ExecContext(ctx, `
UPDATE animatrix_syoboi_refresh
SET status = $1, attempts = attempts + $3,
    next_run_at = clock_timestamp() + $2 * interval '1 second'`, status, delay.Seconds(), addAttempt)
		if err != nil {
			return err
		}
		return tx.Commit()
	}

	updated, err := metadata.fillSeasons(ctx, tx)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
UPDATE animatrix_syoboi_refresh
SET status = CASE WHEN cardinality(pending_tids) <= $1 THEN 'completed' ELSE 'running' END,
    pending_tids = pending_tids[($1 + 1):],
    updated_seasons = updated_seasons + $2, attempts = 0,
    next_run_at = clock_timestamp() + $3 * interval '1 second'`, len(tids), updated, syoboiBatchInterval.Seconds())
	if err != nil {
		return err
	}
	return tx.Commit()
}

func syoboiRefreshRetry(err error, attempts int) (time.Duration, bool) {
	delay := (15*time.Second)<<min(attempts, 2) + time.Duration(rand.IntN(6))*time.Second
	var responseErr *syoboiStatusError
	if errors.As(err, &responseErr) {
		if responseErr.deferred {
			return responseErr.retryAfter, true
		}
		return max(delay, responseErr.retryAfter), responseErr.status == http.StatusTooManyRequests || responseErr.status >= 500
	}
	var requestErr *url.Error
	return delay, errors.As(err, &requestErr)
}

type syoboiTitleBatch struct {
	tids       []int64
	yomi       []string
	en         []string
	short      []string
	categories []int
	comments   []string
}

func (h *syoboiHandler) fetchTitleBatch(ctx context.Context, tx *sql.Tx, jobID int64, tids []int64) (syoboiTitleBatch, error) {
	if err := h.acquireUpstream(ctx); err != nil {
		return syoboiTitleBatch{}, err
	}
	defer h.releaseUpstream()
	if err := h.waitForUpstream(ctx); err != nil {
		return syoboiTitleBatch{}, err
	}
	var active bool
	if err := tx.QueryRowContext(ctx, `
SELECT EXISTS (SELECT 1 FROM animatrix_syoboi_refresh WHERE job_id = $1 AND status = 'running')`, jobID).Scan(&active); err != nil {
		return syoboiTitleBatch{}, err
	}
	if !active {
		return syoboiTitleBatch{}, context.Canceled
	}
	ids := make([]string, len(tids))
	for i, tid := range tids {
		ids[i] = strconv.FormatInt(tid, 10)
	}
	query := url.Values{
		"Command": {"TitleLookup"},
		"TID":     {strings.Join(ids, ",")},
		"Fields":  {"TID,TitleYomi,TitleEN,ShortTitle,Cat,Comment"},
		"fmt":     {"csv"},
	}
	body, _, err := h.get(ctx, syoboiTitleEndpoint+"?"+query.Encode(), "text/csv")
	if err != nil {
		return syoboiTitleBatch{}, err
	}
	return parseSyoboiTitles(body, tids)
}

func parseSyoboiTitles(body []byte, requested []int64) (syoboiTitleBatch, error) {
	if !utf8.Valid(body) {
		return syoboiTitleBatch{}, errors.New("invalid Syoboi title encoding")
	}
	records, err := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(body, []byte("\ufeff")))).ReadAll()
	if err != nil || len(records) == 0 || !slices.Equal(records[0], []string{"TID", "TitleYomi", "TitleEN", "ShortTitle", "Cat", "Comment"}) {
		return syoboiTitleBatch{}, errors.New("invalid Syoboi title CSV")
	}
	var titles syoboiTitleBatch
	for _, record := range records[1:] {
		tid, err := strconv.ParseInt(record[0], 10, 64)
		if err != nil || !slices.Contains(requested, tid) || slices.Contains(titles.tids, tid) {
			return syoboiTitleBatch{}, fmt.Errorf("unexpected Syoboi TID %q", record[0])
		}
		titles.tids = append(titles.tids, tid)
		titles.yomi = append(titles.yomi, strings.TrimSpace(record[1]))
		titles.en = append(titles.en, strings.TrimSpace(record[2]))
		titles.short = append(titles.short, strings.TrimSpace(record[3]))
		category, _ := strconv.Atoi(strings.TrimSpace(record[4]))
		titles.categories = append(titles.categories, category)
		titles.comments = append(titles.comments, record[5])
	}
	return titles, nil
}

func (titles syoboiTitleBatch) fillSeasons(ctx context.Context, tx *sql.Tx) (int64, error) {
	if len(titles.tids) == 0 {
		return 0, nil
	}
	if err := catalog.LockWrites(ctx, tx); err != nil {
		return 0, err
	}
	// Apply the blank-field check in the write itself so concurrent manual edits take precedence.
	rows, err := tx.QueryContext(ctx, `
UPDATE seasons
SET season_title_yomi = CASE WHEN titles.yomi <> '' AND NULLIF(btrim(season_title_yomi), '') IS NULL
                             THEN titles.yomi ELSE season_title_yomi END,
    season_title_en = CASE WHEN titles.en <> '' AND NULLIF(btrim(season_title_en), '') IS NULL
                           THEN titles.en ELSE season_title_en END,
    season_short_title = CASE WHEN titles.short <> '' AND NULLIF(btrim(season_short_title), '') IS NULL
                             THEN titles.short ELSE season_short_title END
FROM unnest($1::bigint[], $2::text[], $3::text[], $4::text[]) AS titles(tid, yomi, en, short)
WHERE shoboi_tid = titles.tid AND (
    (titles.yomi <> '' AND NULLIF(btrim(season_title_yomi), '') IS NULL) OR
    (titles.en <> '' AND NULLIF(btrim(season_title_en), '') IS NULL) OR
    (titles.short <> '' AND NULLIF(btrim(season_short_title), '') IS NULL)
) RETURNING seasons.id`, pq.Array(titles.tids), pq.Array(titles.yomi), pq.Array(titles.en), pq.Array(titles.short))
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	updated := make(map[int64]struct{})
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return 0, err
		}
		updated[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	rows.Close()
	for i, tid := range titles.tids {
		ids, err := catalog.FillSyoboi(ctx, tx, tid, titles.categories[i], titles.comments[i])
		if err != nil {
			return 0, err
		}
		for _, id := range ids {
			updated[id] = struct{}{}
		}
	}
	return int64(len(updated)), nil
}
