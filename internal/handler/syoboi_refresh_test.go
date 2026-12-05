package handler

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func TestSyoboiRefreshPreservesExistingMetadata(t *testing.T) {
	dsn := os.Getenv("ANIMATRIX_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set ANIMATRIX_TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	base, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	schema := fmt.Sprintf("syoboi_refresh_test_%d", time.Now().UnixNano())
	if _, err := base.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer base.Exec("DROP SCHEMA " + schema + " CASCADE")
	endpoint, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	params := endpoint.Query()
	params.Set("search_path", schema)
	endpoint.RawQuery = params.Encode()
	db, err := sql.Open("postgres", endpoint.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, syoboiRefreshSchema+`;
CREATE TABLE seasons (
    id integer PRIMARY KEY, shoboi_tid bigint,
    season_title text, season_title_yomi text, season_title_en text, description text
);
INSERT INTO seasons VALUES
    (1, 1234, 'シーズン1', '既存の読み', '', '取り込み済みと手動の追記'),
    (2, 1234, 'シーズン2', NULL, 'Existing English', '別のTIDから追記した説明'),
    (3, 1234, 'シーズン3', NULL, NULL, '編集中の説明'),
    (4, 0, 'シーズン4', NULL, NULL, '手動登録'),
    (5, 6789, 'シーズン5', '既存の読み', 'Existing English', '補完済み'),
    (6, 9876, 'シーズン6', NULL, NULL, '上流で見つからないタイトル');`); err != nil {
		t.Fatal(err)
	}
	calls := 0
	upstream := &http.Client{Transport: syoboiTransportFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		params := r.URL.Query()
		if params.Get("Command") != "TitleLookup" || params.Get("Fields") != "TID,TitleYomi,TitleEN" ||
			params.Get("TID") != "1234,9876" || params.Get("fmt") != "csv" {
			t.Fatalf("unexpected title request: %s", r.URL)
		}
		if calls == 1 {
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Retry-After": {"90"}},
				Body:       http.NoBody,
			}, nil
		}
		if _, err := db.ExecContext(ctx, "UPDATE seasons SET season_title_en = 'Manual edit' WHERE id = 3"); err != nil {
			t.Fatal(err)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("TID,TitleYomi,TitleEN\n1234,あたらしいよみ,New English\n")),
		}, nil
	})}
	h := newSyoboiHandler(upstream)
	h.db = db
	router := h.routes()
	assertStatus := func(method string, code int, want syoboiRefreshStatus) {
		t.Helper()
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(method, "/refresh", nil))
		var got syoboiRefreshStatus
		if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil || response.Code != code || got != want {
			t.Fatalf("%s /refresh returned %d %s, want %d %+v", method, response.Code, response.Body, code, want)
		}
	}
	assertStatus(http.MethodGet, http.StatusOK, syoboiRefreshStatus{Status: "idle"})
	for range 2 {
		assertStatus(http.MethodPost, http.StatusAccepted, syoboiRefreshStatus{Status: "running", Total: 2})
	}
	if err := h.refreshTitleBatch(ctx); err != nil {
		t.Fatal(err)
	}

	// A new API process can resume the same job and observes the saved Retry-After.
	restarted := newSyoboiHandler(upstream)
	restarted.db = db
	if err := restarted.refreshTitleBatch(ctx); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("requests before Retry-After elapsed: %d", calls)
	}
	if _, err := db.ExecContext(ctx, "UPDATE animatrix_syoboi_refresh SET next_run_at = now()"); err != nil {
		t.Fatal(err)
	}
	if err := restarted.refreshTitleBatch(ctx); err != nil {
		t.Fatal(err)
	}
	assertStatus(http.MethodGet, http.StatusOK, syoboiRefreshStatus{
		Status: "completed", Total: 2, Processed: 2, UpdatedSeasons: 3,
	})

	rows, err := db.QueryContext(ctx, `
SELECT season_title, COALESCE(season_title_yomi, ''), COALESCE(season_title_en, ''), description
FROM seasons ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	want := [][4]string{
		{"シーズン1", "既存の読み", "New English", "取り込み済みと手動の追記"},
		{"シーズン2", "あたらしいよみ", "Existing English", "別のTIDから追記した説明"},
		{"シーズン3", "あたらしいよみ", "Manual edit", "編集中の説明"},
		{"シーズン4", "", "", "手動登録"},
		{"シーズン5", "既存の読み", "Existing English", "補完済み"},
		{"シーズン6", "", "", "上流で見つからないタイトル"},
	}
	for _, expected := range want {
		var got [4]string
		if !rows.Next() {
			t.Fatalf("expected metadata row %q", expected[0])
		}
		if err := rows.Scan(&got[0], &got[1], &got[2], &got[3]); err != nil || got != expected {
			t.Fatalf("got %q, want %q (error: %v)", got, expected, err)
		}
	}
	if rows.Next() || rows.Err() != nil {
		t.Fatal("unexpected rows after expected metadata")
	}
}
