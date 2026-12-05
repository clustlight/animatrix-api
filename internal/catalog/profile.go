package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/lib/pq"
)

type Profile struct {
	WikidataID    string            `json:"wikidata_id"`
	Links         map[string]string `json:"links"`
	ManualLinks   map[string]string `json:"manual_links"`
	WikidataLinks map[string]string `json:"wikidata_links"`
	ImageURL      string            `json:"image_url"`
	RefreshAt     *time.Time        `json:"refresh_at,omitempty"`
	LastSyncedAt  *time.Time        `json:"last_synced_at,omitempty"`
	SyncError     string            `json:"sync_error,omitempty"`
}

type ProfileChanges struct {
	WikidataID  *string            `json:"wikidata_id"`
	ManualLinks map[string]*string `json:"manual_links"`
	ImageURL    *string            `json:"image_url"`
}

var wikidataIDPattern = regexp.MustCompile(`^Q[1-9][0-9]{0,15}$`)

func profileURL(value string, httpsOnly bool) bool {
	if len(value) > 2048 || strings.ContainsAny(value, "\\<>") || strings.IndexFunc(value, unicode.IsSpace) >= 0 {
		return false
	}
	u, err := url.Parse(value)
	return err == nil && u.Hostname() != "" && u.User == nil &&
		(u.Scheme == "https" || !httpsOnly && u.Scheme == "http")
}

func validProfileLink(key string) bool {
	switch key {
	case "website", "agency", "x", "instagram", "youtube", "tiktok", "bluesky":
		return true
	default:
		return false
	}
}

func (s *Store) Profile(ctx context.Context, id int64) (Profile, error) {
	profile := Profile{WikidataLinks: map[string]string{}, ManualLinks: map[string]string{}, Links: map[string]string{}}
	var manual, automatic []byte
	err := s.db.QueryRowContext(ctx, `
SELECT wikidata_id, manual_links, wikidata_links, image_url, refresh_at, last_synced_at, sync_error
FROM catalog_profiles WHERE person_id = $1`, id).Scan(
		&profile.WikidataID, &manual, &automatic, &profile.ImageURL, &profile.RefreshAt, &profile.LastSyncedAt, &profile.SyncError)
	if errors.Is(err, sql.ErrNoRows) {
		return profile, nil
	}
	if err != nil {
		return profile, err
	}
	if err := json.Unmarshal(manual, &profile.ManualLinks); err != nil {
		return profile, err
	}
	if err := json.Unmarshal(automatic, &profile.WikidataLinks); err != nil {
		return profile, err
	}
	for key, value := range profile.WikidataLinks {
		profile.Links[key] = value
	}
	for key, value := range profile.ManualLinks {
		if value == "" {
			delete(profile.Links, key)
		} else {
			profile.Links[key] = value
		}
	}
	return profile, nil
}

func (s *Store) UpdateProfile(ctx context.Context, id int64, changes ProfileChanges) (Profile, error) {
	if changes.WikidataID != nil {
		normalized := strings.ToUpper(strings.TrimSpace(*changes.WikidataID))
		if normalized != "" && !wikidataIDPattern.MatchString(normalized) {
			return Profile{}, ErrInvalid
		}
		changes.WikidataID = &normalized
	}
	if changes.ImageURL != nil {
		imageURL := strings.TrimSpace(*changes.ImageURL)
		if imageURL != "" && !profileURL(imageURL, true) {
			return Profile{}, ErrInvalid
		}
		changes.ImageURL = &imageURL
	}
	set := make(map[string]string)
	remove := []string{}
	for key, field := range changes.ManualLinks {
		if !validProfileLink(key) {
			return Profile{}, ErrInvalid
		}
		if field == nil {
			remove = append(remove, key)
			continue
		}
		value := strings.TrimSpace(*field)
		if value != "" && !profileURL(value, false) {
			return Profile{}, ErrInvalid
		}
		set[key] = value
	}
	links, err := json.Marshal(set)
	if err != nil {
		return Profile{}, err
	}
	_, err = s.db.ExecContext(ctx, `
INSERT INTO catalog_profiles AS p (person_id, wikidata_id, manual_links, image_url, refresh_at)
VALUES ($1, COALESCE($2, ''), $3::jsonb, COALESCE($5, ''), CASE WHEN COALESCE($2, '') <> '' THEN now() END)
ON CONFLICT (person_id) DO UPDATE SET
    manual_links = (p.manual_links - $4::text[]) || EXCLUDED.manual_links,
    wikidata_id = COALESCE($2, p.wikidata_id),
    wikidata_links = CASE WHEN p.wikidata_id <> COALESCE($2, p.wikidata_id) THEN '{}' ELSE p.wikidata_links END,
    image_url = COALESCE($5, p.image_url),
    refresh_at = CASE WHEN p.wikidata_id <> COALESCE($2, p.wikidata_id) THEN EXCLUDED.refresh_at ELSE p.refresh_at END,
    last_synced_at = CASE WHEN p.wikidata_id <> COALESCE($2, p.wikidata_id) THEN NULL ELSE p.last_synced_at END,
    sync_error = CASE WHEN p.wikidata_id <> COALESCE($2, p.wikidata_id) THEN '' ELSE p.sync_error END,
    attempts = CASE WHEN p.wikidata_id <> COALESCE($2, p.wikidata_id) THEN 0 ELSE p.attempts END`,
		id, changes.WikidataID, string(links), pq.Array(remove), changes.ImageURL)
	if err != nil {
		return Profile{}, err
	}
	return s.Profile(ctx, id)
}

func (s *Store) QueueProfileRefresh(ctx context.Context, id int64) (Profile, error) {
	result, err := s.db.ExecContext(ctx, `
UPDATE catalog_profiles SET refresh_at = now(), sync_error = '', attempts = 0
WHERE person_id = $1 AND wikidata_id <> '' AND attempts = 0
  AND (last_synced_at IS NULL OR last_synced_at <= now() - interval '10 minutes')`, id)
	if err != nil {
		return Profile{}, err
	}
	if updated, err := result.RowsAffected(); err != nil || updated == 0 {
		if err != nil {
			return Profile{}, err
		}
		return Profile{}, ErrInvalid
	}
	return s.Profile(ctx, id)
}

func (s *Store) ProfileWorks(ctx context.Context, id int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT s.season_title FROM catalog_credits c JOIN seasons s ON s.id = c.season_id
WHERE c.person_id = $1 GROUP BY s.season_title ORDER BY max(s.first_year) DESC NULLS LAST, s.season_title LIMIT 6`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	works := []string{}
	for rows.Next() {
		var title string
		if err := rows.Scan(&title); err != nil {
			return nil, err
		}
		works = append(works, title)
	}
	return works, rows.Err()
}
