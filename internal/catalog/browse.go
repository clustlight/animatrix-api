package catalog

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/clustlight/animatrix-api/ent"
	"github.com/clustlight/animatrix-api/internal/search"
	"github.com/clustlight/animatrix-api/internal/utils"
	"github.com/lib/pq"
)

type Facets struct {
	Genres []Label  `json:"genres"`
	Tags   []Label  `json:"tags"`
	Roles  []string `json:"roles"`
}

func (s *Store) Facets(ctx context.Context) (Facets, error) {
	out := Facets{Genres: []Label{}, Tags: []Label{}, Roles: []string{}}
	rows, err := s.db.QueryContext(ctx, `
SELECT l.id, l.kind, l.name FROM catalog_labels l
WHERE EXISTS (SELECT 1 FROM catalog_season_labels sl WHERE sl.label_id = l.id)
ORDER BY l.name, l.id`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var label Label
		var kind string
		if err := rows.Scan(&label.ID, &kind, &label.Name); err != nil {
			return out, err
		}
		if kind == "genre" {
			out.Genres = append(out.Genres, label)
		} else {
			out.Tags = append(out.Tags, label)
		}
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	roles, err := s.db.QueryContext(ctx, "SELECT DISTINCT role FROM catalog_credits ORDER BY role")
	if err != nil {
		return out, err
	}
	defer roles.Close()
	for roles.Next() {
		var role string
		if err := roles.Scan(&role); err != nil {
			return out, err
		}
		out.Roles = append(out.Roles, role)
	}
	return out, roles.Err()
}

func (s *Store) Person(ctx context.Context, id int64) (Person, error) {
	return s.personByKind(ctx, id, "")
}

func (s *Store) Studio(ctx context.Context, id int64) (Person, error) {
	return s.personByKind(ctx, id, "studio")
}

func (s *Store) personByKind(ctx context.Context, id int64, kind string) (Person, error) {
	var person Person
	err := s.db.QueryRowContext(ctx, `
SELECT id, kind, name, disambiguation, reading, aliases
FROM catalog_people WHERE id = $1 AND ($2 = '' OR kind = $2)`, id, kind).
		Scan(&person.ID, &person.Kind, &person.Name, &person.Disambiguation, &person.Reading, pq.Array(&person.Aliases))
	return person, err
}

func (s *Store) UpdatePerson(ctx context.Context, id int64, reading string, aliases []string) (Person, error) {
	return s.updatePersonByKind(ctx, id, "", reading, aliases)
}

func (s *Store) UpdateStudio(ctx context.Context, id int64, reading string, aliases []string) (Person, error) {
	return s.updatePersonByKind(ctx, id, "studio", reading, aliases)
}

func (s *Store) updatePersonByKind(ctx context.Context, id int64, kind, reading string, aliases []string) (Person, error) {
	reading = strings.TrimSpace(reading)
	aliases = cleanNames(aliases)
	keys := make([]string, 0, len(aliases)+1)
	for _, name := range append([]string{reading}, aliases...) {
		if utf8.RuneCountInString(name) > 240 {
			return Person{}, ErrInvalid
		}
		if key := search.NormalizeTitle(name); key != "" {
			keys = append(keys, key)
		}
	}
	var person Person
	err := s.db.QueryRowContext(ctx, `
UPDATE catalog_people SET reading = $2, aliases = $3::text[], search_aliases = $4::text[]
WHERE id = $1 AND ($5 = '' OR kind = $5)
RETURNING id, kind, name, disambiguation, reading, aliases`, id, reading, pq.Array(aliases), pq.Array(keys), kind).
		Scan(&person.ID, &person.Kind, &person.Name, &person.Disambiguation, &person.Reading, pq.Array(&person.Aliases))
	return person, err
}

func (s *Store) FindPeople(ctx context.Context, keyword string) ([]Person, error) {
	return s.findCreditHolders(ctx, keyword, "person", "")
}

func (s *Store) FindStudios(ctx context.Context, keyword string) ([]Person, error) {
	return s.findCreditHolders(ctx, keyword, "studio", "studio")
}

func (s *Store) FindStaff(ctx context.Context, keyword string) ([]Person, error) {
	return s.findCreditHolders(ctx, keyword, "person", "staff")
}

func (s *Store) findCreditHolders(ctx context.Context, keyword, kind, creditKind string) ([]Person, error) {
	key := search.NormalizeTitle(keyword)
	if key == "" {
		return []Person{}, nil
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT p.id, p.kind, p.name, p.disambiguation FROM catalog_people p
WHERE p.kind = $2
  AND (strpos(p.name_key, $1) > 0 OR EXISTS(SELECT 1 FROM unnest(p.search_aliases) name WHERE strpos(name, $1) > 0))
  AND EXISTS(SELECT 1 FROM catalog_credits c WHERE c.person_id = p.id AND ($3 = '' OR c.kind = $3))
ORDER BY (p.name_key = $1) DESC, (strpos(p.name_key, $1) = 1) DESC, p.name, p.id LIMIT 40`,
		key, kind, creditKind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	people := []Person{}
	for rows.Next() {
		var person Person
		if err := rows.Scan(&person.ID, &person.Kind, &person.Name, &person.Disambiguation); err != nil {
			return nil, err
		}
		people = append(people, person)
	}
	return people, rows.Err()
}

type Filter struct {
	Genres       []int64
	Tags         []int64
	Format       string
	Source       string
	Person       int64
	Role         string
	Year         int
	Quarter      int
	UnknownMonth bool
	MissingTID   bool
	SeriesView   bool
	Descending   bool
	Keyword      string
	Offset       int
}

type Match struct {
	SeriesID     string   `json:"series_id"`
	SeriesTitle  string   `json:"series_title"`
	SeasonID     string   `json:"season_id"`
	SeasonTitle  string   `json:"season_title"`
	Year         int      `json:"year"`
	Month        int      `json:"month"`
	ThumbnailURL string   `json:"thumbnail_url"`
	Credits      []Credit `json:"credits,omitempty"`
}

type Results struct {
	Items      []Match `json:"items"`
	NextOffset *int    `json:"next_offset"`
}

const seasonTables = ` FROM seasons s JOIN series r ON r.id = s.series_seasons
LEFT JOIN catalog_seasons m ON m.season_id = s.id `
const pageSize = 40

func buildFilter(f Filter) ([]string, []any) {
	conditions := []string{"TRUE"}
	args := []any{}
	add := func(format string, value any) {
		args = append(args, value)
		conditions = append(conditions, fmt.Sprintf(format, len(args)))
	}
	if len(f.Genres) > 0 {
		add(`EXISTS(SELECT 1 FROM catalog_season_labels sl JOIN catalog_labels l ON l.id = sl.label_id
WHERE sl.season_id = s.id AND l.kind = 'genre' AND l.id = ANY($%d::bigint[]))`, pq.Array(f.Genres))
	}
	if len(f.Tags) > 0 {
		add(`NOT EXISTS(SELECT 1 FROM unnest($%d::bigint[]) AS requested(id)
WHERE NOT EXISTS(SELECT 1 FROM catalog_season_labels sl JOIN catalog_labels l ON l.id = sl.label_id
WHERE sl.season_id = s.id AND l.kind = 'tag' AND l.id = requested.id))`, pq.Array(f.Tags))
	}
	if f.Format != "" {
		add("m.media_format = $%d", f.Format)
	}
	if f.Source != "" {
		add("m.source_type = $%d", f.Source)
	}
	if f.Year != 0 {
		add("s.first_year = $%d", f.Year)
	}
	if f.Quarter != 0 {
		add("s.first_month BETWEEN 1 AND 12 AND ((s.first_month - 1) / 3) + 1 = $%d", f.Quarter)
	}
	if f.UnknownMonth {
		conditions = append(conditions, "(s.first_month IS NULL OR s.first_month NOT BETWEEN 1 AND 12)")
	}
	if f.MissingTID {
		conditions = append(conditions, "COALESCE(s.shoboi_tid, 0) <= 0")
	}
	var creditConditions []string
	if f.Person != 0 {
		args = append(args, f.Person)
		creditConditions = append(creditConditions, fmt.Sprintf("c.person_id = $%d", len(args)))
	}
	if f.Role != "" {
		args = append(args, f.Role)
		creditConditions = append(creditConditions, fmt.Sprintf("c.role = $%d", len(args)))
	}
	if len(creditConditions) != 0 {
		conditions = append(conditions, "EXISTS(SELECT 1 FROM catalog_credits c WHERE c.season_id = s.id AND "+strings.Join(creditConditions, " AND ")+")")
	}
	return conditions, args
}

// Find applies all catalog filters before collapsing to a series or applying the result limit.
func (s *Store) Find(ctx context.Context, f Filter, index *search.Index, legacyIDs func(context.Context, string) ([]string, error)) (Results, error) {
	out := Results{Items: []Match{}}
	conditions, args := buildFilter(f)
	order := "series_title ASC, series_id ASC"
	if f.Descending {
		order = "series_title DESC, series_id ASC"
	}
	if f.Keyword != "" {
		if index != nil {
			eligible, err := s.eligibleSeries(ctx, conditions, args)
			if err != nil {
				return out, err
			}
			ids, err := index.RestrictedSeriesIDs(ctx, f.Keyword, eligible)
			if err != nil {
				return out, fmt.Errorf("%w: %v", ErrSearchUnavailable, err)
			}
			args = append(args, pq.Array(ids))
			conditions = append(conditions, fmt.Sprintf("r.id = ANY($%d::bigint[])", len(args)))
			order = fmt.Sprintf("array_position($%d::bigint[], parent_id), series_id", len(args))
		} else {
			ids, err := legacyIDs(ctx, f.Keyword)
			if err != nil {
				return out, err
			}
			args = append(args, pq.Array(ids))
			conditions = append(conditions, fmt.Sprintf("r.series_id = ANY($%d::text[])", len(args)))
		}
	}
	seasonOrder := "year, month, number, season_id"
	resultSet := "SELECT * FROM matched"
	if f.SeriesView {
		resultSet = "SELECT DISTINCT ON (series_id) * FROM matched ORDER BY series_id, " + seasonOrder
	}
	query := `WITH matched AS (
 SELECT r.id AS parent_id, r.series_id, r.title AS series_title, s.season_id, s.season_title,
        COALESCE(s.first_year, 0) AS year, COALESCE(s.first_month, 0) AS month, s.season_number AS number` +
		seasonTables + " WHERE " + strings.Join(conditions, " AND ") + "), results AS (" + resultSet + `)
SELECT series_id, series_title, season_id, season_title, year, month FROM results ORDER BY ` +
		order + ", " + seasonOrder + fmt.Sprintf(" LIMIT %d OFFSET $%d", pageSize+1, len(args)+1)
	rows, err := s.db.QueryContext(ctx, query, append(args, f.Offset)...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var row Match
		if err := rows.Scan(&row.SeriesID, &row.SeriesTitle, &row.SeasonID, &row.SeasonTitle, &row.Year, &row.Month); err != nil {
			return out, err
		}
		row.ThumbnailURL = utils.BuildSeriesResponse(&ent.Series{SeriesID: row.SeriesID}, false, false).ThumbnailURL
		out.Items = append(out.Items, row)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	rows.Close()
	if len(out.Items) > pageSize {
		next := f.Offset + pageSize
		out.NextOffset, out.Items = &next, out.Items[:pageSize]
	}
	if f.Person != 0 {
		err = s.loadMatchCredits(ctx, out.Items, f)
	}
	return out, err
}

var ErrSearchUnavailable = fmt.Errorf("catalog keyword search unavailable")

func (s *Store) eligibleSeries(ctx context.Context, conditions []string, args []any) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT DISTINCT r.id"+seasonTables+" WHERE "+strings.Join(conditions, " AND "), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) loadMatchCredits(ctx context.Context, matches []Match, f Filter) error {
	if len(matches) == 0 {
		return nil
	}
	ids := make([]string, len(matches))
	positions := make(map[string]int, len(matches))
	for i, match := range matches {
		ids[i], positions[match.SeasonID] = match.SeasonID, i
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT s.season_id, c.person_id, c.kind, c.name, c.role, c.character
FROM catalog_credits c JOIN seasons s ON s.id = c.season_id
WHERE s.season_id = ANY($1::text[]) AND c.person_id = $2 AND ($3 = '' OR c.role = $3)
ORDER BY c.position`, pq.Array(ids), f.Person, f.Role)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var seasonID string
		var credit Credit
		if err := rows.Scan(&seasonID, &credit.PersonID, &credit.Kind, &credit.Name, &credit.Role, &credit.Character); err != nil {
			return err
		}
		i := positions[seasonID]
		matches[i].Credits = append(matches[i].Credits, credit)
	}
	return rows.Err()
}
