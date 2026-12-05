package catalog

import (
	"context"
	"database/sql"
	"slices"

	"github.com/clustlight/animatrix-api/internal/search"
	"github.com/lib/pq"
)

func repairSyoboiCredits(ctx context.Context, tx *sql.Tx) error {
	if err := repairSyoboiCreditNames(ctx, tx, "syoboi_credit_names_v1", legacyCreditNames, creditNamesWithoutNotes); err != nil {
		return err
	}
	return repairSyoboiCreditNames(ctx, tx, "syoboi_credit_links_v1", creditNamesWithoutNotes, linkedCreditNames)
}

func repairSyoboiCreditNames(ctx context.Context, tx *sql.Tx, migration string, before, after syoboiCreditFormat) error {
	marker, err := tx.ExecContext(ctx, `
INSERT INTO catalog_migrations (name) VALUES ($1)
ON CONFLICT DO NOTHING`, migration)
	if err != nil {
		return err
	}
	inserted, err := marker.RowsAffected()
	if err != nil || inserted == 0 {
		return err
	}
	if err := LockWrites(ctx, tx); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `
SELECT s.id, s.description, ARRAY(
    SELECT DISTINCT p.id FROM catalog_credits c JOIN catalog_people p ON p.id = c.person_id
    LEFT JOIN catalog_profiles profile ON profile.person_id = p.id
    WHERE c.season_id = s.id AND (
        p.reading <> '' OR cardinality(p.aliases) > 0 OR p.disambiguation <> '' OR
        profile.wikidata_id <> '' OR profile.image_url <> '' OR profile.manual_links <> '{}'::jsonb
    )
)
FROM seasons s LEFT JOIN catalog_seasons m ON m.season_id = s.id
WHERE NOT COALESCE(m.credits_manual, false)
  AND (s.description LIKE '%*スタッフ%' OR s.description LIKE '%*キャスト%')
  AND (NOT $1 OR EXISTS (
      SELECT 1 FROM catalog_credits c WHERE c.season_id = s.id AND c.name LIKE '%[[%'
  ))
ORDER BY s.id FOR UPDATE OF s`, after == linkedCreditNames)
	if err != nil {
		return err
	}
	defer rows.Close()
	type seasonCredits struct {
		id          int64
		description string
		editedIDs   pq.Int64Array
	}
	var seasons []seasonCredits
	for rows.Next() {
		var season seasonCredits
		if err := rows.Scan(&season.id, &season.description, &season.editedIDs); err != nil {
			return err
		}
		seasons = append(seasons, season)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, season := range seasons {
		current, err := readMetadata(ctx, tx, season.id)
		if err != nil {
			return err
		}
		legacy := parseSyoboiDescription(0, season.description, before)
		parsed := parseSyoboiDescription(0, season.description, after)
		var previous, corrected []Credit
		if legacy.Credits != nil {
			previous = *legacy.Credits
		}
		if parsed.Credits != nil {
			corrected = *parsed.Credits
		}
		updated, changed := reconcileCreditNames(current.Credits, previous, corrected, season.editedIDs)
		if changed {
			if err := updateFields(ctx, tx, season.id, Changes{Credits: &updated}, false); err != nil {
				return err
			}
		}
	}
	return nil
}

type creditRole struct {
	role      string
	character string
}

func groupCredits(credits []Credit) map[creditRole][]Credit {
	groups := make(map[creditRole][]Credit)
	for _, credit := range credits {
		key := creditRole{credit.Role, credit.Character}
		groups[key] = append(groups[key], credit)
	}
	return groups
}

func reconcileCreditNames(current, previous, corrected []Credit, editedIDs []int64) ([]Credit, bool) {
	currentGroups, previousGroups, correctedGroups :=
		groupCredits(current), groupCredits(previous), groupCredits(corrected)
	replacements := make(map[creditRole][]Credit)
	for key, original := range previousGroups {
		stored, next := currentGroups[key], correctedGroups[key]
		// A differing group can have come from a different description or catalog edit.
		if equalCredits(stored, next) || (len(stored) > 0 && !equalCredits(stored, original)) {
			continue
		}
		for _, old := range stored {
			index := slices.IndexFunc(next, func(credit Credit) bool {
				return old.Kind == credit.Kind && search.NormalizeTitle(old.Name) == search.NormalizeTitle(credit.Name)
			})
			if index >= 0 {
				// Keep the established person link and any disambiguation.
				next[index] = old
			} else if slices.Contains(editedIDs, old.PersonID) {
				// Keep manually curated people linked when their identity would change.
				next = stored
				break
			}
		}
		if !equalCredits(stored, next) {
			replacements[key] = next
		}
	}
	if len(replacements) == 0 {
		return current, false
	}
	var updated []Credit
	applied := make(map[creditRole]bool, len(replacements))
	for _, credit := range current {
		key := creditRole{credit.Role, credit.Character}
		if next, ok := replacements[key]; ok {
			if !applied[key] {
				updated = append(updated, next...)
				applied[key] = true
			}
		} else {
			updated = append(updated, credit)
		}
	}
	for _, credit := range corrected {
		key := creditRole{credit.Role, credit.Character}
		if next, ok := replacements[key]; ok && !applied[key] {
			updated = append(updated, next...)
			applied[key] = true
		}
	}
	return updated, true
}
