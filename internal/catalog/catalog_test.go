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
}
