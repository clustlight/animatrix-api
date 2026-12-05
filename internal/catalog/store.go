package catalog

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/clustlight/animatrix-api/internal/search"
	"github.com/lib/pq"
)

//go:embed schema.sql
var schema string

type Store struct {
	db *sql.DB
}

func LockWrites(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(520247220)")
	return err
}

func Open(ctx context.Context, db *sql.DB) (*Store, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(520247219)"); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, schema); err != nil {
		return nil, err
	}
	if err := repairSyoboiCredits(ctx, tx); err != nil {
		return nil, fmt.Errorf("repair Syoboi credits: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &Store{db: db}, nil
}

type Label struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type Credit struct {
	PersonID       int64  `json:"person_id,omitempty"`
	Kind           string `json:"kind"`
	Name           string `json:"name"`
	Role           string `json:"role"`
	Character      string `json:"character"`
	Disambiguation string `json:"disambiguation,omitempty"`
}

type Person struct {
	ID             int64    `json:"id"`
	Kind           string   `json:"kind"`
	Name           string   `json:"name"`
	Disambiguation string   `json:"disambiguation"`
	Reading        string   `json:"reading,omitempty"`
	Aliases        []string `json:"aliases,omitempty"`
}

type Metadata struct {
	MediaFormat   string           `json:"media_format"`
	SourceType    string           `json:"source_type"`
	Genres        []Label          `json:"genres"`
	Tags          []Label          `json:"tags"`
	Credits       []Credit         `json:"credits"`
	CreditImages  map[int64]string `json:"credit_images,omitempty"`
	CreditsManual bool             `json:"-"`
	GenresManual  bool             `json:"-"`
	TagsManual    bool             `json:"-"`
	FormatManual  bool             `json:"-"`
	SourceManual  bool             `json:"-"`
}

type Changes struct {
	MediaFormat *string   `json:"media_format"`
	SourceType  *string   `json:"source_type"`
	Genres      *[]string `json:"genres"`
	Tags        *[]string `json:"tags"`
	Credits     *[]Credit `json:"credits"`
}

var ErrInvalid = errors.New("invalid catalog metadata")

var formats = []string{"tv", "movie", "ova", "ona", "special"}
var sources = []string{"original", "manga", "novel", "game", "other"}

func ValidFormat(value string) bool { return value == "" || slices.Contains(formats, value) }
func ValidSource(value string) bool { return value == "" || slices.Contains(sources, value) }

func cleanNames(names []string) []string {
	result := make([]string, 0, len(names))
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		key := search.NormalizeTitle(name)
		if key != "" && !seen[key] {
			result = append(result, name)
			seen[key] = true
		}
	}
	return result
}

func (c Changes) validate() error {
	if c.MediaFormat != nil && !ValidFormat(*c.MediaFormat) ||
		c.SourceType != nil && !ValidSource(*c.SourceType) {
		return ErrInvalid
	}
	for _, labels := range []*[]string{c.Genres, c.Tags} {
		if labels != nil {
			for _, name := range *labels {
				if utf8.RuneCountInString(name) > 120 {
					return ErrInvalid
				}
			}
		}
	}
	if c.Credits != nil {
		for _, credit := range *c.Credits {
			if !slices.Contains([]string{"staff", "cast", "studio"}, credit.Kind) ||
				(credit.PersonID == 0 && search.NormalizeTitle(credit.Name) == "") ||
				credit.PersonID < 0 || strings.TrimSpace(credit.Role) == "" ||
				(credit.Kind == "cast" && strings.TrimSpace(credit.Character) == "") {
				return ErrInvalid
			}
			for _, field := range []string{credit.Name, credit.Role, credit.Character, credit.Disambiguation} {
				if utf8.RuneCountInString(field) > 240 {
					return ErrInvalid
				}
			}
		}
	}
	return nil
}

func (s *Store) Get(ctx context.Context, seasonID string) (Metadata, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return Metadata{}, err
	}
	defer tx.Rollback()
	var id int64
	if err := tx.QueryRowContext(ctx, "SELECT id FROM seasons WHERE season_id = $1", seasonID).Scan(&id); err != nil {
		return Metadata{}, err
	}
	data, err := readMetadata(ctx, tx, id)
	if err != nil {
		return data, err
	}
	return data, tx.Commit()
}

func readMetadata(ctx context.Context, db *sql.Tx, id int64) (Metadata, error) {
	data := Metadata{Genres: []Label{}, Tags: []Label{}, Credits: []Credit{}}
	err := db.QueryRowContext(ctx, `
SELECT media_format, source_type, genres_manual, tags_manual, credits_manual, format_manual, source_manual
FROM catalog_seasons WHERE season_id = $1`, id).
		Scan(&data.MediaFormat, &data.SourceType, &data.GenresManual, &data.TagsManual, &data.CreditsManual, &data.FormatManual, &data.SourceManual)
	if errors.Is(err, sql.ErrNoRows) {
		return data, nil
	}
	if err != nil {
		return data, err
	}
	labels, err := db.QueryContext(ctx, `
SELECT l.id, l.kind, l.name FROM catalog_season_labels sl
JOIN catalog_labels l ON l.id = sl.label_id WHERE sl.season_id = $1 ORDER BY l.name, l.id`, id)
	if err != nil {
		return data, err
	}
	defer labels.Close()
	for labels.Next() {
		var label Label
		var kind string
		if err := labels.Scan(&label.ID, &kind, &label.Name); err != nil {
			return data, err
		}
		if kind == "genre" {
			data.Genres = append(data.Genres, label)
		} else {
			data.Tags = append(data.Tags, label)
		}
	}
	if err := labels.Err(); err != nil {
		return data, err
	}
	credits, err := db.QueryContext(ctx, `
SELECT COALESCE(c.person_id, 0), c.kind, c.name, c.role, c.character, COALESCE(p.disambiguation, ''),
       COALESCE(profile.image_url, '')
FROM catalog_credits c LEFT JOIN catalog_people p ON p.id = c.person_id
LEFT JOIN catalog_profiles profile ON profile.person_id = c.person_id AND c.kind IN ('cast', 'studio')
WHERE c.season_id = $1 ORDER BY c.position`, id)
	if err != nil {
		return data, err
	}
	defer credits.Close()
	for credits.Next() {
		var credit Credit
		var imageURL string
		if err := credits.Scan(&credit.PersonID, &credit.Kind, &credit.Name, &credit.Role, &credit.Character, &credit.Disambiguation, &imageURL); err != nil {
			return data, err
		}
		data.Credits = append(data.Credits, credit)
		if imageURL != "" {
			if data.CreditImages == nil {
				data.CreditImages = make(map[int64]string)
			}
			data.CreditImages[credit.PersonID] = imageURL
		}
	}
	return data, credits.Err()
}

func (s *Store) Update(ctx context.Context, seasonID string, changes Changes) (Metadata, error) {
	if err := changes.validate(); err != nil {
		return Metadata{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Metadata{}, err
	}
	defer tx.Rollback()
	if err := LockWrites(ctx, tx); err != nil {
		return Metadata{}, err
	}
	var id int64
	if err := tx.QueryRowContext(ctx, "SELECT id FROM seasons WHERE season_id = $1 FOR UPDATE", seasonID).Scan(&id); err != nil {
		return Metadata{}, err
	}
	if err := updateFields(ctx, tx, id, changes, true); err != nil {
		return Metadata{}, err
	}
	data, err := readMetadata(ctx, tx, id)
	if err != nil {
		return data, err
	}
	return data, tx.Commit()
}

func updateFields(ctx context.Context, tx *sql.Tx, id int64, c Changes, manual bool) error {
	if _, err := tx.ExecContext(ctx, `
INSERT INTO catalog_seasons (season_id, media_format, source_type, genres_manual, tags_manual, credits_manual, format_manual, source_manual)
VALUES ($1, COALESCE($2, ''), COALESCE($3, ''), $4, $5, $6, $7, $8)
ON CONFLICT (season_id) DO UPDATE SET
 media_format = COALESCE($2, catalog_seasons.media_format),
 source_type = COALESCE($3, catalog_seasons.source_type),
 genres_manual = catalog_seasons.genres_manual OR $4,
 tags_manual = catalog_seasons.tags_manual OR $5,
 credits_manual = catalog_seasons.credits_manual OR $6,
 format_manual = catalog_seasons.format_manual OR $7,
 source_manual = catalog_seasons.source_manual OR $8`,
		id, c.MediaFormat, c.SourceType, manual && c.Genres != nil, manual && c.Tags != nil, manual && c.Credits != nil, manual && c.MediaFormat != nil, manual && c.SourceType != nil,
	); err != nil {
		return err
	}
	for _, labels := range []struct {
		kind  string
		names *[]string
	}{{"genre", c.Genres}, {"tag", c.Tags}} {
		if labels.names != nil {
			if err := replaceLabels(ctx, tx, id, labels.kind, cleanNames(*labels.names)); err != nil {
				return err
			}
		}
	}
	if c.Credits != nil {
		return replaceCredits(ctx, tx, id, *c.Credits, manual)
	}
	return nil
}

func replaceLabels(ctx context.Context, tx *sql.Tx, id int64, kind string, names []string) error {
	if _, err := tx.ExecContext(ctx, `
DELETE FROM catalog_season_labels sl USING catalog_labels l
WHERE sl.label_id = l.id AND sl.season_id = $1 AND l.kind = $2`, id, kind); err != nil {
		return err
	}
	keys := make([]string, len(names))
	for i, name := range names {
		keys[i] = search.NormalizeTitle(name)
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO catalog_labels (kind, name, name_key)
SELECT $1, value.name, value.key FROM unnest($2::text[], $3::text[]) AS value(name, key)
ORDER BY value.key ON CONFLICT (kind, name_key) DO NOTHING`, kind, pq.Array(names), pq.Array(keys)); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
INSERT INTO catalog_season_labels (season_id, label_id)
SELECT $1, id FROM catalog_labels WHERE kind = $2 AND name_key = ANY($3::text[])`, id, kind, pq.Array(keys))
	return err
}

func resolvePerson(ctx context.Context, tx *sql.Tx, credit Credit, manual bool) (Person, error) {
	person := Person{Kind: "person", Name: strings.TrimSpace(credit.Name), Disambiguation: strings.TrimSpace(credit.Disambiguation)}
	if credit.Kind == "studio" {
		person.Kind = "studio"
	}
	if credit.PersonID != 0 {
		err := tx.QueryRowContext(ctx, `
SELECT id, name, disambiguation FROM catalog_people WHERE id = $1 AND kind = $2`,
			credit.PersonID, person.Kind).Scan(&person.ID, &person.Name, &person.Disambiguation)
		if errors.Is(err, sql.ErrNoRows) {
			return person, fmt.Errorf("%w: unknown person", ErrInvalid)
		}
		return person, err
	}
	key := search.NormalizeTitle(person.Name)
	if !manual || person.Disambiguation == "" {
		var count int
		var id sql.NullInt64
		if err := tx.QueryRowContext(ctx, "SELECT count(*), min(id) FROM catalog_people WHERE kind = $1 AND name_key = $2", person.Kind, key).Scan(&count, &id); err != nil {
			return person, err
		}
		if count > 1 {
			return person, nil
		}
		if count == 1 {
			person.ID = id.Int64
			return person, tx.QueryRowContext(ctx, "SELECT name, disambiguation FROM catalog_people WHERE id = $1", person.ID).
				Scan(&person.Name, &person.Disambiguation)
		}
	}
	err := tx.QueryRowContext(ctx, `
INSERT INTO catalog_people (kind, name, name_key, disambiguation) VALUES ($1, $2, $3, $4)
ON CONFLICT (kind, name_key, disambiguation) DO UPDATE SET name_key = EXCLUDED.name_key
RETURNING id, name, disambiguation`, person.Kind, person.Name, key, person.Disambiguation).
		Scan(&person.ID, &person.Name, &person.Disambiguation)
	return person, err
}

func replaceCredits(ctx context.Context, tx *sql.Tx, seasonID int64, credits []Credit, manual bool) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM catalog_credits WHERE season_id = $1", seasonID); err != nil {
		return err
	}
	seen := make(map[Credit]bool)
	for position, credit := range credits {
		person, err := resolvePerson(ctx, tx, credit, manual)
		if err != nil {
			return err
		}
		credit.PersonID, credit.Name, credit.Disambiguation = person.ID, person.Name, person.Disambiguation
		credit.Role, credit.Character = strings.TrimSpace(credit.Role), strings.TrimSpace(credit.Character)
		if seen[credit] {
			continue
		}
		seen[credit] = true
		if _, err := tx.ExecContext(ctx, `
INSERT INTO catalog_credits (season_id, person_id, kind, name, name_key, role, character, position)
VALUES ($1, NULLIF($2::bigint, 0), $3, $4, $5, $6, $7, $8)`,
			seasonID, person.ID, credit.Kind, credit.Name, search.NormalizeTitle(credit.Name), credit.Role, credit.Character, position); err != nil {
			return err
		}
	}
	return nil
}
