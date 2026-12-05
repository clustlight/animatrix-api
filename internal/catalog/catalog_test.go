package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/clustlight/animatrix-api/internal/search"
)

func TestParseSyoboiUsesExplicitClassificationAndCredits(t *testing.T) {
	meta := parseSyoboi(1, "*スタッフ\n:原作:題名\n:監督・脚本:花子\n:アニメーション制作:制作社\n*キャスト\n:主人公:太郎\n*メモ\n:ジャンル:コメディ、SF\n:タグ:学園")
	if meta.MediaFormat != nil || meta.SourceType != nil || len(*meta.Credits) != 5 ||
		(*meta.Credits)[2].Role != "脚本" || (*meta.Credits)[3].Kind != "studio" ||
		(*meta.Credits)[4].Character != "主人公" || len(*meta.Genres) != 2 || (*meta.Tags)[0] != "学園" {
		t.Fatalf("metadata parsed incorrectly: %+v", meta)
	}
	if !noChanges(parseSyoboi(10, "*メモ\n-昔のテレビ番組を思い出す作品")) {
		t.Fatal("broad Syoboi categories or free text must not fill catalog fields")
	}
	if !noChanges(parseSyoboi(7, "")) {
		t.Fatal("an ambiguous Syoboi category must leave the format unset")
	}
}

const annotatedCredits = `*スタッフ
:監督・脚本:監督A(Studio Example)
:制作:Studio Example
:製作:製作委員会(配給会社A、Studio Example)
*キャスト
:登場人物A:声優A(#13、#14)、声優B（#18、#19）、声優C（#22(再放送)）、声優D(#24)
:登場人物B:声優E、
*メモ
-後から追記した情報`

func TestParseSyoboiIgnoresCreditNotes(t *testing.T) {
	got := parseSyoboi(0, annotatedCredits)
	want := []Credit{
		{Kind: "staff", Name: "監督A", Role: "監督"},
		{Kind: "staff", Name: "監督A", Role: "脚本"},
		{Kind: "studio", Name: "Studio Example", Role: "制作"},
		{Kind: "studio", Name: "製作委員会", Role: "製作"},
		{Kind: "cast", Name: "声優A", Role: "出演", Character: "登場人物A"},
		{Kind: "cast", Name: "声優B", Role: "出演", Character: "登場人物A"},
		{Kind: "cast", Name: "声優C", Role: "出演", Character: "登場人物A"},
		{Kind: "cast", Name: "声優D", Role: "出演", Character: "登場人物A"},
		{Kind: "cast", Name: "声優E、", Role: "出演", Character: "登場人物B"},
	}
	if got.Credits == nil || !slices.Equal(*got.Credits, want) {
		t.Fatalf("credits = %v, want %v", got.Credits, want)
	}
}

const linkedSyoboiCredits = `*スタッフ
:アニメーション制作:ブレインズ・ベース
:製作:[[やはりこの製作委員会はまちがっている。]]、TBS
*キャスト
:役A:[[声優 A（別名）、B]]、声優C(#2)`

func TestParseSyoboiKeepsLinkedCreditNamesTogether(t *testing.T) {
	got := parseSyoboi(0, linkedSyoboiCredits)
	want := []Credit{
		{Kind: "studio", Role: "アニメーション制作", Name: "ブレインズ・ベース"},
		{Kind: "studio", Role: "製作", Name: "やはりこの製作委員会はまちがっている。"},
		{Kind: "studio", Role: "製作", Name: "TBS"},
		{Kind: "cast", Role: "出演", Character: "役A", Name: "声優 A（別名）、B"},
		{Kind: "cast", Role: "出演", Character: "役A", Name: "声優C"},
	}
	if got.Credits == nil || !slices.Equal(*got.Credits, want) {
		t.Fatalf("credits = %v, want %v", got.Credits, want)
	}
}

func TestCatalogFiltersUseOneSeasonAndResolvePeople(t *testing.T) {
	conn := os.Getenv("ANIMATRIX_TEST_DATABASE_URL")
	if conn == "" {
		t.Skip("set ANIMATRIX_TEST_DATABASE_URL to disposable PostgreSQL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	base, err := sql.Open("postgres", conn)
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	schemaName := fmt.Sprintf("catalog_test_%d", time.Now().UnixNano())
	if _, err := base.ExecContext(ctx, "CREATE SCHEMA "+schemaName); err != nil {
		t.Fatal(err)
	}
	defer base.Exec("DROP SCHEMA " + schemaName + " CASCADE")
	dsn, err := url.Parse(conn)
	if err != nil {
		t.Fatal(err)
	}
	params := dsn.Query()
	params.Set("search_path", schemaName)
	dsn.RawQuery = params.Encode()
	db, err := sql.Open("postgres", dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `
CREATE TABLE series (id bigint PRIMARY KEY, series_id text, title text);
CREATE TABLE seasons (id bigint PRIMARY KEY, season_id text, series_seasons bigint, season_title text,
    season_number int, first_year int, first_month int, shoboi_tid bigint, description text);
INSERT INTO series VALUES (1, 'one', 'One'), (2, 'two', 'Two');
INSERT INTO seasons VALUES (11, 'one-spring', 1, 'One Spring', 1, 2024, 4, 100, ''),
 (21, 'two-spring', 2, 'Two Spring', 1, 2024, 4, 200, ''),
 (22, 'two-summer', 2, 'Two Summer', 2, 2024, 7, 201, '');`); err != nil {
		t.Fatal(err)
	}
	store, err := Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, db); err != nil {
		t.Fatal("reinstall schema:", err)
	}
	save := func(id string, changes Changes) Metadata {
		t.Helper()
		meta, err := store.Update(ctx, id, changes)
		if err != nil {
			t.Fatal(err)
		}
		return meta
	}
	genres := []string{"コメディ", " コメディ "}
	tags := []string{"学園", "音楽"}
	cast := Credit{Kind: "cast", Name: "花子", Role: "出演", Character: "主人公"}
	credits := []Credit{cast, cast, {Kind: "staff", Name: "監督A", Role: "監督"}}
	first := save("one-spring", Changes{Genres: &genres, Tags: &tags, Credits: &credits})
	save("two-spring", Changes{Genres: &genres, Tags: &tags})
	otherCredits := []Credit{cast}
	save("two-summer", Changes{Credits: &otherCredits})
	if len(first.Genres) != 1 || len(first.Tags) != 2 || len(first.Credits) != 2 || first.Credits[0].PersonID == 0 {
		t.Fatalf("saved data: %+v", first)
	}
	personID := first.Credits[0].PersonID
	if _, err := store.UpdatePerson(ctx, personID, "はなこ", []string{"Ｈａｎａｋｏ"}); err != nil {
		t.Fatal(err)
	}
	for _, keyword := range []string{"ハナコ", "Hanako"} {
		if people, err := store.FindPeople(ctx, keyword); err != nil || len(people) != 1 || people[0].ID != personID {
			t.Fatalf("find person %q = %+v, %v", keyword, people, err)
		}
	}
	facets, err := store.Facets(ctx)
	if err != nil || len(facets.Genres) != 1 || len(facets.Tags) != 2 || len(facets.Roles) != 2 {
		t.Fatalf("facets = %+v, %v", facets, err)
	}
	f := Filter{Year: 2024, Quarter: 2, Person: personID, Role: "出演", SeriesView: true,
		Genres: []int64{first.Genres[0].ID}, Tags: []int64{first.Tags[0].ID, first.Tags[1].ID}}
	results, err := store.Find(ctx, f, nil, nil)
	if err != nil || len(results.Items) != 1 || results.Items[0].SeasonID != "one-spring" ||
		len(results.Items[0].Credits) != 1 || results.Items[0].Credits[0].Character != "主人公" {
		t.Fatalf("combined filters: %+v, %v", results, err)
	}
	f.Role = "監督"
	results, err = store.Find(ctx, f, nil, nil)
	if err != nil || len(results.Items) != 0 {
		t.Fatalf("person and role must match the same credit: %+v, %v", results, err)
	}

	f.Role, f.Keyword = "出演", "One"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"terms":{"series_id":[1]}`) {
			t.Errorf("eligible series filter missing from OpenSearch query: %s", body)
		}
		_, _ = io.WriteString(w, `{"hits":{"hits":[{"_source":{"series_id":1}}]}}`)
	}))
	defer upstream.Close()
	index, err := search.NewIndex(upstream.URL, "catalog-test", "", "")
	if err != nil {
		t.Fatal(err)
	}
	results, err = store.Find(ctx, f, index, nil)
	if err != nil || len(results.Items) != 1 || results.Items[0].SeasonID != "one-spring" {
		t.Fatalf("combined keyword and metadata filters: %+v, %v", results, err)
	}

	emptyTags := []string{}
	save("one-spring", Changes{Tags: &emptyTags})
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = FillSyoboi(ctx, tx, 100, 8, "*キャスト\n:別役:別人\n*メモ\n:タグ:上流")
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	saved, err := store.Get(ctx, "one-spring")
	if err != nil || saved.MediaFormat != "movie" || len(saved.Tags) != 0 || len(saved.Credits) != 2 {
		t.Fatalf("refresh must preserve manual tags and credits: %+v, %v", saved, err)
	}

	// Simulate snapshots written by the old parser and a season with only a saved description.
	for _, query := range []string{
		"UPDATE seasons SET description = $1 WHERE id IN (11, 21, 22)",
		"INSERT INTO seasons VALUES (23, 'two-fall', 2, 'Two Fall', 3, 2024, 10, 202, $1)",
	} {
		if _, err := db.ExecContext(ctx, query, annotatedCredits); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM catalog_migrations WHERE name = 'syoboi_credit_names_v1'"); err != nil {
		t.Fatal(err)
	}
	legacy := parseSyoboiDescription(0, annotatedCredits, legacyCreditNames)
	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := updateFields(ctx, tx, 21, Changes{Credits: legacy.Credits}, false); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, db); err != nil {
		t.Fatal("repair existing credits:", err)
	}
	if _, err := Open(ctx, db); err != nil {
		t.Fatal("reopen after repair:", err)
	}
	for _, seasonID := range []string{"two-spring", "two-fall"} {
		meta, err := store.Get(ctx, seasonID)
		if err != nil || len(meta.Credits) != 9 ||
			!slices.ContainsFunc(meta.Credits, func(c Credit) bool { return c.Kind == "studio" && c.Name == "Studio Example" }) {
			t.Fatalf("repaired %s: %+v, %v", seasonID, meta, err)
		}
	}
	for _, keyword := range []string{"", "  ", "#14)"} {
		if people, err := store.FindPeople(ctx, keyword); err != nil || len(people) != 0 {
			t.Fatalf("find %q = %+v, %v", keyword, people, err)
		}
	}
	if studios, err := store.FindStudios(ctx, "Studio Example)"); err != nil || len(studios) != 0 {
		t.Fatalf("find malformed studio = %+v, %v", studios, err)
	}
	people, err := store.FindPeople(ctx, "声優A")
	if err != nil || len(people) != 1 || people[0].Name != "声優A" {
		t.Fatalf("find repaired cast member = %+v, %v", people, err)
	}
	saved, err = store.Get(ctx, "one-spring")
	if err != nil || !saved.CreditsManual || len(saved.Credits) != 2 || saved.Credits[0].PersonID != personID {
		t.Fatalf("repair changed manual credits: %+v, %v", saved, err)
	}
	var description string
	if err := db.QueryRowContext(ctx, "SELECT description FROM seasons WHERE id = 21").Scan(&description); err != nil || description != annotatedCredits {
		t.Fatalf("repair changed saved description: %q, %v", description, err)
	}

	t.Run("separate credit holder lookups", func(t *testing.T) {
		const sharedName = "共通候補 両方担当"
		credits := []Credit{
			{Kind: "staff", Name: sharedName, Role: "監督"},
			{Kind: "cast", Name: sharedName, Role: "出演", Character: "役A"},
			{Kind: "studio", Name: "共通候補 制作会社", Role: "制作"},
		}
		for i := range 42 {
			credits = append(credits, Credit{
				Kind: "cast", Name: fmt.Sprintf("共通候補 %02d", i), Role: "出演", Character: "役B",
			})
		}
		if _, err := store.Update(ctx, "two-fall", Changes{Credits: &credits}); err != nil {
			t.Fatal(err)
		}
		studios, err := store.FindStudios(ctx, "共通候補")
		if err != nil || len(studios) != 1 || studios[0].Kind != "studio" {
			t.Fatalf("studio search after matching more than 40 people: %+v, %v", studios, err)
		}
		staff, err := store.FindStaff(ctx, "共通候補")
		if err != nil || len(staff) != 1 || staff[0].Name != sharedName {
			t.Fatalf("staff search: %+v, %v", staff, err)
		}
		people, err := store.FindPeople(ctx, sharedName)
		if err != nil || len(people) != 1 || people[0].ID != staff[0].ID {
			t.Fatalf("shared person identity: %+v, %v", people, err)
		}
		if people, err := store.FindPeople(ctx, studios[0].Name); err != nil || len(people) != 0 {
			t.Fatalf("person search includes a studio: %+v, %v", people, err)
		}
		if _, err := store.Studio(ctx, staff[0].ID); err != sql.ErrNoRows {
			t.Fatalf("studio detail with a person ID: %v", err)
		}
		if _, err := store.UpdateStudio(ctx, staff[0].ID, "テスト", nil); err != sql.ErrNoRows {
			t.Fatalf("studio update with a person ID: %v", err)
		}
		updated, err := store.UpdateStudio(ctx, studios[0].ID, "よみ", []string{"別名A"})
		if err != nil || updated.ID != studios[0].ID {
			t.Fatalf("studio update: %+v, %v", updated, err)
		}
		legacy, err := store.Person(ctx, studios[0].ID)
		if err != nil || legacy.ID != updated.ID || legacy.Reading != "よみ" || !slices.Equal(legacy.Aliases, []string{"別名A"}) {
			t.Fatalf("legacy studio detail: %+v, %v", legacy, err)
		}
	})
	t.Run("profile refresh preserves editorial decisions", func(t *testing.T) {
		testProfileRefresh(t, ctx, store, personID)
	})
	t.Run("previous profile images migrate to URLs", func(t *testing.T) {
		testProfileImageMigration(t, ctx, store, personID)
	})
	t.Run("season metadata includes cast and studio profile images", func(t *testing.T) {
		credits := []Credit{
			{Kind: "cast", Name: "画像あり声優", Role: "出演", Character: "主人公"},
			{Kind: "studio", Name: "画像あり制作会社", Role: "制作"},
			{Kind: "cast", Name: "画像なし声優", Role: "出演", Character: "友人"},
		}
		metadata, err := store.Update(ctx, "two-summer", Changes{Credits: &credits})
		if err != nil || len(metadata.Credits) != len(credits) || len(metadata.CreditImages) != 0 {
			t.Fatalf("season without profile images: %+v, %v", metadata, err)
		}
		castID, studioID := metadata.Credits[0].PersonID, metadata.Credits[1].PersonID
		castURL, studioURL := "https://example.test/actor.jpg", "https://example.test/logo.png"
		for id, imageURL := range map[int64]string{castID: castURL, studioID: studioURL} {
			if _, err := store.UpdateProfile(ctx, id, ProfileChanges{ImageURL: &imageURL}); err != nil {
				t.Fatal(err)
			}
		}
		metadata, err = store.Get(ctx, "two-summer")
		if err != nil || len(metadata.CreditImages) != 2 ||
			metadata.CreditImages[castID] != castURL || metadata.CreditImages[studioID] != studioURL {
			t.Fatalf("season profile images: %+v, %v", metadata, err)
		}
		blank := ""
		if _, err := store.UpdateProfile(ctx, castID, ProfileChanges{ImageURL: &blank}); err != nil {
			t.Fatal(err)
		}
		metadata, err = store.Get(ctx, "two-summer")
		if err != nil || len(metadata.CreditImages) != 1 || metadata.CreditImages[studioID] != studioURL {
			t.Fatalf("season after clearing a profile image: %+v, %v", metadata, err)
		}
	})
	t.Run("linked name migration preserves manual credits and existing correct links", func(t *testing.T) {
		if _, err := db.ExecContext(ctx, `
INSERT INTO seasons VALUES (31, 'links-auto', 2, 'Links auto', 4, 2025, 1, 301, $1),
 (32, 'links-manual', 2, 'Links manual', 5, 2025, 4, 302, $1)`, linkedSyoboiCredits); err != nil {
			t.Fatal(err)
		}
		legacy := parseSyoboiDescription(0, linkedSyoboiCredits, creditNamesWithoutNotes)
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := updateFields(ctx, tx, 31, Changes{Credits: legacy.Credits}, false); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM catalog_migrations WHERE name = 'syoboi_credit_links_v1'"); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		manual, err := store.Update(ctx, "links-manual", Changes{Credits: legacy.Credits})
		if err != nil {
			t.Fatal(err)
		}
		before, err := store.Get(ctx, "links-auto")
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, err := Open(ctx, db); err != nil {
				t.Fatal(err)
			}
		}
		after, err := store.Get(ctx, "links-auto")
		want := *parseSyoboi(0, linkedSyoboiCredits).Credits
		if err != nil || !equalCredits(after.Credits, want) ||
			after.Credits[0].PersonID != before.Credits[0].PersonID ||
			after.Credits[2].PersonID != before.Credits[2].PersonID {
			t.Fatalf("repaired credits: %+v, %v", after, err)
		}
		preserved, err := store.Get(ctx, "links-manual")
		if err != nil || !slices.Equal(preserved.Credits, manual.Credits) {
			t.Fatalf("manual credits: %+v, %v", preserved, err)
		}
	})
	t.Run("missing TID includes each unlinked season", func(t *testing.T) {
		if _, err := db.ExecContext(ctx, `
UPDATE seasons SET shoboi_tid = CASE id WHEN 11 THEN NULL WHEN 22 THEN 0 WHEN 23 THEN -1 END
WHERE id IN (11, 22, 23)`); err != nil {
			t.Fatal(err)
		}
		check := func(filter Filter, want ...string) {
			t.Helper()
			results, err := store.Find(ctx, filter, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, match := range results.Items {
				ids = append(ids, match.SeasonID)
			}
			if !slices.Equal(ids, want) {
				t.Fatalf("season IDs = %v, want %v", ids, want)
			}
		}
		check(Filter{MissingTID: true, Year: 2024}, "one-spring", "two-summer", "two-fall")
		check(Filter{MissingTID: true, Year: 2024, Quarter: 2}, "one-spring")
		if _, err := db.ExecContext(ctx, "UPDATE seasons SET shoboi_tid = 999 WHERE id = 22"); err != nil {
			t.Fatal(err)
		}
		check(Filter{MissingTID: true, Year: 2024}, "one-spring", "two-fall")
	})
}
