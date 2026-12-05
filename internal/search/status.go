package search

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"time"
)

type IndexStatus struct {
	State            string     `json:"state"`
	IndexName        string     `json:"index_name,omitempty"`
	Issue            string     `json:"issue,omitempty"`
	IndexedDocuments *int64     `json:"indexed_documents"`
	PendingDocuments *int64     `json:"pending_documents"`
	LastSyncedAt     *time.Time `json:"last_synced_at"`
	LastSyncErrorAt  *time.Time `json:"last_sync_error_at"`
	CheckedAt        time.Time  `json:"checked_at"`
}

// Status checks the configured index and the shared queue without changing either.
func (idx *Index) Status(ctx context.Context, db *sql.DB) IndexStatus {
	if idx == nil {
		return IndexStatus{State: "disabled", CheckedAt: time.Now().UTC()}
	}

	status := IndexStatus{IndexName: idx.name}
	var pending int64
	var synced, failed sql.NullTime
	queueCtx, cancelQueue := context.WithTimeout(ctx, 2*time.Second)
	queueErr := db.QueryRowContext(queueCtx, `
		SELECT (SELECT count(*) FROM animatrix_search_queue), last_synced_at, last_sync_error_at
		FROM (VALUES ($1::text)) AS target(index_name)
		LEFT JOIN animatrix_search_sync_status USING (index_name)
	`, idx.name).Scan(&pending, &synced, &failed)
	cancelQueue()
	if queueErr == nil {
		status.PendingDocuments = &pending
		if synced.Valid {
			at := synced.Time.UTC()
			status.LastSyncedAt = &at
		}
		if failed.Valid {
			at := failed.Time.UTC()
			status.LastSyncErrorAt = &at
		}
	}

	indexCtx, cancelIndex := context.WithTimeout(ctx, 3*time.Second)
	docs, issue := idx.countDocuments(indexCtx)
	cancelIndex()
	status.IndexedDocuments = docs
	status.CheckedAt = time.Now().UTC()

	switch {
	case issue != "":
		status.State, status.Issue = "unavailable", issue
	case queueErr != nil:
		status.State, status.Issue = "unavailable", "queue_unavailable"
	case (docs == nil || pending > 0) && failed.Valid &&
		status.CheckedAt.Sub(failed.Time) < 30*time.Second && (!synced.Valid || failed.Time.After(synced.Time)):
		status.State, status.Issue = "sync_error", "worker_failure"
	case docs == nil:
		status.State = "building"
	case pending > 0:
		status.State = "syncing"
	default:
		status.State = "ready"
	}
	return status
}

// A nil count without an issue means the index has not been created yet.
func (idx *Index) countDocuments(ctx context.Context) (*int64, string) {
	const issue = "opensearch_unavailable"
	resp, err := idx.request(ctx, http.MethodGet, "/"+idx.name+"/_count", "", nil)
	if err != nil {
		return nil, issue
	}
	defer resp.Body.Close()
	decoder := json.NewDecoder(io.LimitReader(resp.Body, 16<<10))
	if resp.StatusCode == http.StatusNotFound {
		var failure struct {
			Error struct {
				Type string `json:"type"`
			} `json:"error"`
		}
		if decoder.Decode(&failure) == nil && failure.Error.Type == "index_not_found_exception" {
			return nil, ""
		}
		return nil, issue
	}
	var response struct {
		Count  *int64 `json:"count"`
		Shards struct {
			Total      int `json:"total"`
			Successful int `json:"successful"`
			Failed     int `json:"failed"`
		} `json:"_shards"`
	}
	if resp.StatusCode != http.StatusOK || decoder.Decode(&response) != nil ||
		response.Count == nil || response.Shards.Total <= 0 {
		return nil, issue
	}
	if response.Shards.Failed != 0 || response.Shards.Successful != response.Shards.Total {
		return nil, "opensearch_shards_unavailable"
	}
	return response.Count, ""
}

func (idx *Index) recordSyncFailure(ctx context.Context, db *sql.DB) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, err := db.ExecContext(ctx, `
		INSERT INTO animatrix_search_sync_status AS status (index_name, last_sync_error_at)
		VALUES ($1, clock_timestamp())
		ON CONFLICT (index_name) DO UPDATE SET last_sync_error_at = EXCLUDED.last_sync_error_at
		WHERE status.last_sync_error_at IS NULL OR status.last_synced_at > status.last_sync_error_at
		    OR status.last_sync_error_at <= EXCLUDED.last_sync_error_at - INTERVAL '10 seconds'
	`, idx.name)
	return err
}
