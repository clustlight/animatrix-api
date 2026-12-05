package catalog

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/clustlight/animatrix-api/internal/search"
)

func syoboiFormat(value string) string {
	switch search.NormalizeTitle(value) {
	case "tv", "tvアニメ", "テレビアニメ":
		return "tv"
	case "映画", "劇場版", "劇場アニメ":
		return "movie"
	case "ova", "oad":
		return "ova"
	case "ona", "webアニメ", "配信アニメ":
		return "ona"
	case "特別編", "スペシャル":
		return "special"
	default:
		return ""
	}
}

func syoboiSource(role, value string) string {
	value = strings.TrimSpace(value)
	forms := []struct {
		term string
		key  string
	}{
		{"オリジナルアニメ", "original"}, {"オリジナル", "original"},
		{"漫画", "manga"}, {"マンガ", "manga"}, {"コミック", "manga"},
		{"ライトノベル", "novel"}, {"小説", "novel"}, {"ゲーム", "game"},
	}
	for _, item := range forms {
		if value == item.term {
			return item.key
		}
		if role == "原作" && (strings.HasPrefix(value, item.term+"「") ||
			strings.HasSuffix(value, "（"+item.term+"）") || strings.HasSuffix(value, "("+item.term+")")) {
			return item.key
		}
	}
	return ""
}

func splitCatalogLabels(value string) []string {
	return cleanNames(strings.FieldsFunc(value, func(r rune) bool {
		return r == '、' || r == '，' || r == ','
	}))
}

func splitCreditNames(value string, readLinks bool) []string {
	var names []string
	var name strings.Builder
	depth := 0
	for value != "" {
		if readLinks && depth == 0 && strings.HasPrefix(value, "[[") {
			if label, rest, ok := strings.Cut(value[2:], "]]"); ok {
				// A linked name can contain a comma or parentheses that are part of the name.
				name.WriteString(label)
				value = rest
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(value)
		value = value[size:]
		switch r {
		case '(', '（':
			depth++
			continue
		case ')', '）':
			if depth > 0 {
				depth--
				continue
			}
		}
		if depth != 0 {
			continue
		}
		if r == '、' {
			names = append(names, name.String())
			name.Reset()
			continue
		}
		name.WriteRune(r)
	}
	// A trailing ideographic comma can also be part of a credited name.
	if strings.TrimSpace(name.String()) == "" && len(names) != 0 {
		names[len(names)-1] += "、"
		return cleanNames(names)
	}
	return cleanNames(append(names, name.String()))
}

func splitCreditList(value string) []string {
	// A trailing ideographic comma can be part of a credited name.
	value = strings.TrimSpace(value)
	parts := strings.Split(strings.TrimSuffix(value, "、"), "、")
	if strings.HasSuffix(value, "、") {
		parts[len(parts)-1] += "、"
	}
	return cleanNames(parts)
}

func parseSyoboi(category int, description string) Changes {
	return parseSyoboiDescription(category, description, linkedCreditNames)
}

type syoboiCreditFormat uint8

const (
	legacyCreditNames syoboiCreditFormat = iota
	creditNamesWithoutNotes
	linkedCreditNames
)

func (format syoboiCreditFormat) names(value string) []string {
	if format == legacyCreditNames {
		return splitCreditList(value)
	}
	return splitCreditNames(value, format == linkedCreditNames)
}

func parseSyoboiDescription(category int, description string, creditFormat syoboiCreditFormat) Changes {
	var changes Changes
	var genres, tags []string
	var credits []Credit
	format, source := "", ""
	// Syoboi category 7 also contains original streaming releases.
	if category == 8 {
		format = "movie"
	}
	section := ""
	for _, raw := range strings.Split(description, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "**") {
			continue
		}
		if strings.HasPrefix(line, "*") {
			section = strings.TrimSpace(strings.TrimPrefix(line, "*"))
			continue
		}
		if value, ok := strings.CutPrefix(line, "-"); ok {
			switch section {
			case "ジャンル":
				genres = append(genres, splitCatalogLabels(value)...)
			case "タグ":
				tags = append(tags, splitCatalogLabels(value)...)
			}
			continue
		}
		if !strings.HasPrefix(line, ":") {
			continue
		}
		role, value, found := strings.Cut(line[1:], ":")
		role, value = strings.TrimSpace(role), strings.TrimSpace(value)
		if !found || role == "" || value == "" {
			continue
		}
		if section != "キャスト" {
			switch role {
			case "作品形式", "形式":
				if explicit := syoboiFormat(value); explicit != "" {
					format = explicit
				}
				continue
			case "原作", "原作種別":
				if explicit := syoboiSource(role, value); explicit != "" {
					source = explicit
					continue
				}
				if role == "原作種別" {
					continue
				}
			case "ジャンル":
				genres = append(genres, splitCatalogLabels(value)...)
				continue
			case "タグ":
				tags = append(tags, splitCatalogLabels(value)...)
				continue
			}
		}
		for _, name := range creditFormat.names(value) {
			switch section {
			case "キャスト":
				credits = append(credits, Credit{Kind: "cast", Name: name, Role: "出演", Character: role})
			case "スタッフ":
				for _, r := range strings.Split(role, "・") {
					r = strings.TrimSpace(r)
					if r == "" {
						continue
					}
					kind := "staff"
					if r == "制作" && creditFormat != legacyCreditNames ||
						slices.Contains([]string{"アニメーション制作", "アニメ制作", "制作会社", "アニメーション制作協力", "制作協力", "製作"}, r) {
						kind = "studio"
					}
					credits = append(credits, Credit{Kind: kind, Name: name, Role: r})
				}
			}
		}
	}
	if format != "" {
		changes.MediaFormat = &format
	}
	if source != "" {
		changes.SourceType = &source
	}
	if len(genres) != 0 {
		changes.Genres = &genres
	}
	if len(tags) != 0 {
		changes.Tags = &tags
	}
	if len(credits) != 0 {
		changes.Credits = &credits
	}
	return changes
}

// FillSyoboi applies metadata to the seasons still linked to this TID.
func FillSyoboi(ctx context.Context, tx *sql.Tx, tid int64, category int, description string) ([]int64, error) {
	changes := parseSyoboi(category, description)
	if noChanges(changes) {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, "SELECT id FROM seasons WHERE shoboi_tid = $1 ORDER BY id FOR UPDATE", tid)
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
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	var updated []int64
	for _, id := range ids {
		changed, err := fillSeason(ctx, tx, id, changes)
		if err != nil {
			return nil, err
		}
		if changed {
			updated = append(updated, id)
		}
	}
	return updated, nil
}

func noChanges(c Changes) bool {
	return c.MediaFormat == nil && c.SourceType == nil && c.Genres == nil && c.Tags == nil && c.Credits == nil
}

func equalLabels(current []Label, next []string) bool {
	expected := cleanNames(next)
	if len(current) != len(expected) {
		return false
	}
	keys := make(map[string]bool, len(expected))
	for _, name := range expected {
		keys[search.NormalizeTitle(name)] = true
	}
	for _, label := range current {
		if !keys[search.NormalizeTitle(label.Name)] {
			return false
		}
	}
	return true
}

func equalCredits(current, next []Credit) bool {
	type identity struct{ kind, role, name, character string }
	identities := func(credits []Credit) []identity {
		var entries []identity
		seen := make(map[identity]bool)
		for _, c := range credits {
			key := identity{c.Kind, c.Role, search.NormalizeTitle(c.Name), c.Character}
			if !seen[key] {
				entries = append(entries, key)
				seen[key] = true
			}
		}
		return entries
	}
	return slices.Equal(identities(current), identities(next))
}

func fillSeason(ctx context.Context, tx *sql.Tx, id int64, changes Changes) (bool, error) {
	current, err := readMetadata(ctx, tx, id)
	if err != nil {
		return false, err
	}
	if current.FormatManual || changes.MediaFormat != nil && current.MediaFormat == *changes.MediaFormat {
		changes.MediaFormat = nil
	}
	if current.SourceManual || changes.SourceType != nil && current.SourceType == *changes.SourceType {
		changes.SourceType = nil
	}
	if current.GenresManual || changes.Genres != nil && equalLabels(current.Genres, *changes.Genres) {
		changes.Genres = nil
	}
	if current.TagsManual || changes.Tags != nil && equalLabels(current.Tags, *changes.Tags) {
		changes.Tags = nil
	}
	if current.CreditsManual || changes.Credits != nil && equalCredits(current.Credits, *changes.Credits) {
		changes.Credits = nil
	}
	if noChanges(changes) {
		return false, nil
	}
	return true, updateFields(ctx, tx, id, changes, false)
}

// ImportSeason uses the saved description and leaves manual metadata intact.
func (s *Store) ImportSeason(ctx context.Context, seasonID string, expectedTID int64, category int) (Metadata, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Metadata{}, err
	}
	defer tx.Rollback()
	if err := LockWrites(ctx, tx); err != nil {
		return Metadata{}, err
	}
	var id, tid int64
	var description string
	if err := tx.QueryRowContext(ctx, `
SELECT id, COALESCE(shoboi_tid, 0), COALESCE(description, '')
FROM seasons WHERE season_id = $1 FOR UPDATE`, seasonID).Scan(&id, &tid, &description); err != nil {
		return Metadata{}, err
	}
	if expectedTID != 0 && tid != expectedTID {
		return Metadata{}, ErrInvalid
	}
	if changes := parseSyoboi(category, description); !noChanges(changes) {
		if _, err := fillSeason(ctx, tx, id, changes); err != nil {
			return Metadata{}, err
		}
	}
	data, err := readMetadata(ctx, tx, id)
	if err != nil {
		return data, err
	}
	return data, tx.Commit()
}
