package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"time"
)

func (s *Store) RunProfileRefresh(ctx context.Context, source *Wikimedia) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		if err := s.refreshProfile(ctx, source); err != nil && ctx.Err() == nil {
			log.Printf("refresh catalog profile: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Store) refreshProfile(ctx context.Context, source *Wikimedia) error {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var active bool
	if err := tx.QueryRowContext(ctx, "SELECT pg_try_advisory_xact_lock(520247221)").Scan(&active); err != nil || !active {
		return err
	}
	var id int64
	var wikidataID, kind string
	var attempts int
	// Do not hold a lock on the profile row while waiting for external requests.
	err = tx.QueryRowContext(ctx, `
SELECT p.person_id, p.wikidata_id, c.kind, p.attempts
FROM catalog_profiles p JOIN catalog_people c ON c.id = p.person_id
WHERE p.refresh_at <= now()
  AND NOT EXISTS (SELECT 1 FROM catalog_profile_source_pause WHERE source = 'wikimedia' AND resume_at > now())
ORDER BY p.refresh_at, p.person_id LIMIT 1`).Scan(&id, &wikidataID, &kind, &attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	links, candidate, fetchErr := source.profile(ctx, wikidataID, kind)
	if fetchErr != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(fetchErr, errWikidataMismatch) {
		_, err := tx.ExecContext(ctx, `
UPDATE catalog_profiles SET refresh_at = NULL, sync_error = 'entity_mismatch', attempts = 0, wikidata_links = '{}',
    image_candidate = NULL,
    published_image = CASE WHEN published_image->>'provider' = 'commons' THEN NULL ELSE published_image END
WHERE person_id = $1 AND wikidata_id = $2`, id, wikidataID)
		if err != nil {
			return err
		}
		return tx.Commit()
	}
	if fetchErr != nil {
		log.Printf("fetch catalog profile for %s: %v", wikidataID, fetchErr)
		return deferProfileRefresh(ctx, tx, id, wikidataID, attempts, links, fetchErr)
	}

	linkData, err := json.Marshal(links)
	if err != nil {
		return err
	}
	var imageData any
	if candidate != nil {
		data, err := json.Marshal(candidate)
		if err != nil {
			return err
		}
		imageData = string(data)
	}
	_, err = tx.ExecContext(ctx, `
UPDATE catalog_profiles SET wikidata_links = $3::jsonb, image_candidate = $4::jsonb,
    published_image = CASE WHEN published_image->>'provider' = 'commons'
        AND published_image->>'key' IS DISTINCT FROM $4::jsonb->>'key' THEN NULL ELSE published_image END,
    refresh_at = clock_timestamp() + interval '30 days', last_synced_at = clock_timestamp(), sync_error = '', attempts = 0
WHERE person_id = $1 AND wikidata_id = $2`, id, wikidataID, string(linkData), imageData)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func deferProfileRefresh(ctx context.Context, tx *sql.Tx, id int64, wikidataID string, attempts int, links map[string]string, fetchErr error) error {
	var linkData any
	if links != nil {
		data, err := json.Marshal(links)
		if err != nil {
			return err
		}
		linkData = string(data)
	}
	issue := "unavailable"
	wait := time.Minute << min(attempts, 2)
	var rateLimit *wikimediaDelay
	if errors.As(fetchErr, &rateLimit) {
		issue = "rate_limited"
		wait = max(wait, rateLimit.wait)
		// Persist the upstream pause for the whole queue, including other API replicas.
		if _, err := tx.ExecContext(ctx, `
INSERT INTO catalog_profile_source_pause (source, resume_at)
VALUES ('wikimedia', clock_timestamp() + $1 * interval '1 second')
ON CONFLICT (source) DO UPDATE SET resume_at = GREATEST(catalog_profile_source_pause.resume_at, EXCLUDED.resume_at)`,
			rateLimit.wait.Seconds()); err != nil {
			return err
		}
	}
	if attempts >= 2 {
		wait = max(wait, 24*time.Hour)
	}
	_, err := tx.ExecContext(ctx, `
UPDATE catalog_profiles SET refresh_at = clock_timestamp() + $3 * interval '1 second', sync_error = $4,
    attempts = LEAST(attempts + 1, 3), wikidata_links = COALESCE($5::jsonb, wikidata_links)
WHERE person_id = $1 AND wikidata_id = $2`, id, wikidataID, wait.Seconds(), issue, linkData)
	if err != nil {
		return err
	}
	return tx.Commit()
}
