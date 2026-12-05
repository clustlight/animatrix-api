package search

import (
	"bytes"
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/lib/pq"
)

const (
	queueLock = 520247218 // Shared by workers using this PostgreSQL database.
	batchSize = 200
	pollDelay = 2 * time.Second
)

//go:embed queue.sql
var queueSchema string

func InstallQueue(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1)", queueLock); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, queueSchema); err != nil {
		return err
	}
	return tx.Commit()
}

func (idx *Index) Run(ctx context.Context, db *sql.DB) {
	suggestionsReady := false
	for ctx.Err() == nil {
		if err := idx.sync(ctx, db, &suggestionsReady); err != nil && ctx.Err() == nil {
			log.Printf("OpenSearch synchronization failed: %v", err)
			if err := idx.recordSyncFailure(ctx, db); err != nil && ctx.Err() == nil {
				log.Printf("record OpenSearch synchronization failure: %v", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollDelay):
		}
	}
}

func (idx *Index) sync(ctx context.Context, db *sql.DB, suggestionsReady *bool) error {
	ready, err := idx.ensureIndex(ctx, db)
	if err != nil || !ready {
		return err
	}
	if !*suggestionsReady {
		ready, err := idx.ensureSuggestionMapping(ctx, db)
		if err != nil || !ready {
			return err
		}
		*suggestionsReady = true
	}
	for {
		count, err := idx.syncBatch(ctx, db)
		if err != nil || count < batchSize {
			return err
		}
	}
}

const suggestionMapping = `{"properties":{
	"suggestion_title":{"type":"keyword"},
	"suggestion_labels":{"type":"keyword","index":false,"doc_values":false}
}}`

func (idx *Index) ensureSuggestionMapping(ctx context.Context, db *sql.DB) (bool, error) {
	path := "/" + idx.name + "/_mapping"
	resp, err := idx.request(ctx, http.MethodGet, path, "", nil)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if err := checkResponse(resp); err != nil {
		return false, err
	}
	var mappings map[string]struct {
		Mappings struct {
			Properties map[string]json.RawMessage `json:"properties"`
		} `json:"mappings"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&mappings); err != nil {
		return false, err
	}
	if len(mappings) == 0 {
		return false, fmt.Errorf("no OpenSearch index mapping for %s", idx.name)
	}
	ready := true
	for _, index := range mappings {
		fields := index.Mappings.Properties
		ready = ready && fields["suggestion_title"] != nil && fields["suggestion_labels"] != nil
	}
	if ready {
		return true, nil
	}

	// Queue the backfill first so an interruption at either service remains retryable.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	locked, err := lockQueue(ctx, tx)
	if err != nil || !locked {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO animatrix_search_queue (kind, entity_id)
		SELECT 'series', id FROM series
		UNION ALL SELECT 'seasons', id FROM seasons
		ON CONFLICT (kind, entity_id) DO NOTHING
	`); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	updated, err := idx.request(ctx, http.MethodPut, path, "application/json", strings.NewReader(suggestionMapping))
	if err != nil {
		return false, err
	}
	defer updated.Body.Close()
	err = checkResponse(updated)
	return err == nil, err
}

func (idx *Index) ensureIndex(ctx context.Context, db *sql.DB) (bool, error) {
	exists, err := idx.indexExists(ctx)
	if err != nil || exists {
		return exists, err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	locked, err := lockQueue(ctx, tx)
	if err != nil || !locked {
		return false, err
	}
	exists, err = idx.indexExists(ctx)
	if err != nil || exists {
		return exists, err
	}

	// Commit the full backfill before creating the index. If either system fails,
	// the next attempt can enqueue the same documents again without losing edits.
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO animatrix_search_queue (kind, entity_id)
		SELECT 'series', id FROM series
		UNION ALL SELECT 'seasons', id FROM seasons
		UNION ALL SELECT 'episodes', id FROM episodes
		ON CONFLICT (kind, entity_id) DO NOTHING
	`); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}

	resp, err := idx.request(ctx, http.MethodPut, "/"+idx.name+"-data", "application/json", strings.NewReader(fmt.Sprintf(indexMapping, idx.name)))
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if err := checkResponse(resp); err != nil {
		// Another worker may have created it after our backfill transaction committed.
		exists, _ := idx.indexExists(ctx)
		if !exists {
			return false, err
		}
	}
	return true, nil
}

func (idx *Index) indexExists(ctx context.Context) (bool, error) {
	resp, err := idx.request(ctx, http.MethodHead, "/_alias/"+idx.name, "", nil)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	return resp.StatusCode == http.StatusOK, checkResponse(resp)
}

func lockQueue(ctx context.Context, tx *sql.Tx) (bool, error) {
	var locked bool
	err := tx.QueryRowContext(ctx, "SELECT pg_try_advisory_xact_lock($1)", queueLock).Scan(&locked)
	return locked, err
}

const pendingDocuments = `
	WITH pending AS (
		SELECT kind, entity_id, revision
		FROM animatrix_search_queue ORDER BY revision LIMIT $1
	)
	SELECT q.kind, q.entity_id, q.revision,
		COALESCE(s.id, sn.series_seasons, parent.series_seasons),
		COALESCE(s.title, sn.season_title, e.title, ''),
		COALESCE(s.title_yomi, sn.season_title_yomi, ''),
		COALESCE(s.title_en, sn.season_title_en, ''),
		COALESCE(sn.season_short_title, ''),
		s.aliases,
		COALESCE(s.description, sn.description, e.description, '')
	FROM pending q
	LEFT JOIN series s ON q.kind = 'series' AND s.id = q.entity_id
	LEFT JOIN seasons sn ON q.kind = 'seasons' AND sn.id = q.entity_id
	LEFT JOIN episodes e ON q.kind = 'episodes' AND e.id = q.entity_id
	LEFT JOIN seasons parent ON parent.id = e.season_episodes
	ORDER BY q.revision
`

type change struct {
	kind     string
	entityID int64
	revision int64
	doc      *document
}

func (idx *Index) syncBatch(ctx context.Context, db *sql.DB) (int, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	locked, err := lockQueue(ctx, tx)
	if err != nil || !locked {
		return 0, err
	}
	changes, err := readChanges(ctx, tx)
	if err != nil || len(changes) == 0 {
		return 0, err
	}
	if err := idx.bulk(ctx, changes); err != nil {
		return 0, err
	}

	kinds := make([]string, 0, len(changes))
	ids := make([]int64, 0, len(changes))
	revisions := make([]int64, 0, len(changes))
	for _, c := range changes {
		kinds = append(kinds, c.kind)
		ids = append(ids, c.entityID)
		revisions = append(revisions, c.revision)
	}
	// A newer change may have committed while this batch was sent to OpenSearch.
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM animatrix_search_queue q
		USING unnest($1::text[], $2::bigint[], $3::bigint[]) done(kind, entity_id, revision)
		WHERE (q.kind, q.entity_id, q.revision) = (done.kind, done.entity_id, done.revision)
	`, pq.Array(kinds), pq.Array(ids), pq.Array(revisions)); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO animatrix_search_sync_status (index_name, last_synced_at)
		VALUES ($1, clock_timestamp())
		ON CONFLICT (index_name) DO UPDATE SET last_synced_at = EXCLUDED.last_synced_at
	`, idx.name); err != nil {
		return 0, err
	}
	return len(changes), tx.Commit()
}

func readChanges(ctx context.Context, tx *sql.Tx) ([]change, error) {
	rows, err := tx.QueryContext(ctx, pendingDocuments, batchSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	changes := make([]change, 0, batchSize)
	for rows.Next() {
		var c change
		var parentID sql.NullInt64
		var doc document
		var aliases []byte
		if err := rows.Scan(&c.kind, &c.entityID, &c.revision, &parentID,
			&doc.Title, &doc.Reading, &doc.EnglishTitle, &doc.ShortTitle, &aliases, &doc.Description); err != nil {
			return nil, err
		}
		if parentID.Valid {
			doc.SeriesID = int(parentID.Int64)
			if len(aliases) != 0 {
				if err := json.Unmarshal(aliases, &doc.Aliases); err != nil {
					return nil, fmt.Errorf("decode aliases for series %d: %w", doc.SeriesID, err)
				}
			}
			doc.prepareTitles(c.kind != "episodes")
			c.doc = &doc
		}
		changes = append(changes, c)
	}
	return changes, rows.Err()
}

func (idx *Index) bulk(ctx context.Context, changes []change) error {
	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	for _, c := range changes {
		action := "index"
		if c.doc == nil {
			action = "delete"
		}
		id := fmt.Sprintf("%s-%d", c.kind, c.entityID)
		if err := enc.Encode(map[string]map[string]string{action: {"_id": id}}); err != nil {
			return err
		}
		if c.doc != nil {
			if err := enc.Encode(c.doc); err != nil {
				return err
			}
		}
	}

	// Require the alias so OpenSearch cannot create an index with dynamic mappings. If it
	// disappears, the next sync must create it with the Kuromoji mapping.
	resp, err := idx.request(ctx, http.MethodPost, "/"+idx.name+"/_bulk?require_alias=true", "application/x-ndjson", &body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := checkResponse(resp); err != nil {
		return err
	}
	var result struct {
		Items []map[string]struct {
			Status int             `json:"status"`
			Result string          `json:"result"`
			Error  json.RawMessage `json:"error"`
		} `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return err
	}
	if len(result.Items) != len(changes) {
		return fmt.Errorf("OpenSearch bulk response contained %d of %d items", len(result.Items), len(changes))
	}
	for i, item := range result.Items {
		action := "index"
		if changes[i].doc == nil {
			action = "delete"
		}
		outcome, ok := item[action]
		if !ok {
			return fmt.Errorf("OpenSearch bulk response item %d is missing the %s result", i, action)
		}
		if outcome.Status >= 200 && outcome.Status < 300 {
			continue
		}
		if action == "delete" && outcome.Status == http.StatusNotFound && outcome.Result == "not_found" && len(outcome.Error) == 0 {
			continue
		}
		return fmt.Errorf("OpenSearch bulk %s for %s-%d failed with HTTP %d: %s",
			action, changes[i].kind, changes[i].entityID, outcome.Status, outcome.Error)
	}
	return nil
}
