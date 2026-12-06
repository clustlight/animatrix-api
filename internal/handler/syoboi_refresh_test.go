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
	"sync"
	"testing"
	"time"

	"github.com/clustlight/animatrix-api/internal/catalog"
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
    id integer PRIMARY KEY, season_id text UNIQUE, shoboi_tid bigint,
    season_title text, season_title_yomi text, season_title_en text, season_short_title text, description text
);
INSERT INTO seasons VALUES
    (1, 's1', 1234, 'シーズン1', '既存の読み', '', NULL, '取り込み済みと手動の追記'),
    (2, 's2', 1234, 'シーズン2', NULL, 'Existing English', NULL, '別のTIDから追記した説明'),
    (3, 's3', 1234, 'シーズン3', NULL, NULL, NULL, '編集中の説明'),
    (4, 's4', 0, 'シーズン4', NULL, NULL, NULL, '手動登録'),
    (5, 's5', 6789, 'シーズン5', '既存の読み', 'Existing English', NULL, '補完済み'),
    (6, 's6', 9876, 'シーズン6', NULL, NULL, NULL, '上流で見つからないタイトル');`); err != nil {
		t.Fatal(err)
	}
	store, err := catalog.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	manualFormat := "tv"
	manualTags := []string{"手動タグ"}
	if _, err := store.Update(ctx, "s1", catalog.Changes{MediaFormat: &manualFormat, Tags: &manualTags}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	upstream := &http.Client{Transport: syoboiTransportFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		params := r.URL.Query()
		if params.Get("Command") != "TitleLookup" || params.Get("Fields") != "TID,TitleYomi,TitleEN,ShortTitle,Cat,Comment" ||
			params.Get("TID") != "1234,6789,9876" || params.Get("fmt") != "csv" {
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
			Body: io.NopCloser(strings.NewReader("TID,TitleYomi,TitleEN,ShortTitle,Cat,Comment\n" +
				"1234,あたらしいよみ,New English,短縮,8,\"*スタッフ\n:原作:漫画「題名」\n:監督:監督A\n*キャスト\n:主人公:声優A\n:タグ:役の声優B\"\n" +
				"6789,,,,7,\"*スタッフ\n:アニメーション制作:制作A\n:作品形式:OVA\n:ジャンル:コメディ\n:タグ:日常\"\n")),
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
		if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil || response.Code != code {
			t.Fatalf("%s /refresh returned %d %s, want %d %+v", method, response.Code, response.Body, code, want)
		}
		if want.Status != "idle" {
			if got.JobID != 1 || got.NextStartAt == nil || time.Until(*got.NextStartAt) < 9*time.Minute {
				t.Fatalf("missing job ID or start cooldown: %+v", got)
			}
			got.JobID, got.NextStartAt = 0, nil
		}
		if got != want {
			t.Fatalf("%s /refresh returned %d %s, want %d %+v", method, response.Code, response.Body, code, want)
		}
	}
	assertStatus(http.MethodGet, http.StatusOK, syoboiRefreshStatus{Status: "idle"})
	for range 2 {
		assertStatus(http.MethodPost, http.StatusAccepted, syoboiRefreshStatus{Status: "running", Total: 3})
	}
	if err := h.refreshTitleBatch(ctx); err != nil {
		t.Fatal(err)
	}

	// A due worker that shares a cooldown should reschedule without taking an attempt.
	if _, err := db.ExecContext(ctx, "UPDATE animatrix_syoboi_refresh SET next_run_at = now()"); err != nil {
		t.Fatal(err)
	}
	if err := h.refreshTitleBatch(ctx); err != nil {
		t.Fatal(err)
	}
	var attempts int
	if err := db.QueryRowContext(ctx, "SELECT attempts FROM animatrix_syoboi_refresh").Scan(&attempts); err != nil || attempts != 1 {
		t.Fatalf("attempts during cooldown = %d, %v", attempts, err)
	}
	waiting, err := h.titleRefreshStatus(ctx)
	if err != nil || waiting.Status != "running" || waiting.Processed != 0 ||
		waiting.NextRunAt == nil || time.Until(*waiting.NextRunAt) < time.Minute {
		t.Fatalf("cooldown progress = %+v, %v", waiting, err)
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
		Status: "completed", Total: 3, Processed: 3, UpdatedSeasons: 4,
	})
	first, err := store.Get(ctx, "s1")
	if err != nil || first.MediaFormat != "tv" || first.SourceType != "manga" ||
		len(first.Tags) != 1 || first.Tags[0].Name != "手動タグ" ||
		len(first.Credits) != 3 || first.Credits[1].PersonID == 0 || first.Credits[1].Character != "主人公" {
		t.Fatalf("first catalog metadata = %+v, %v", first, err)
	}
	fifth, err := store.Get(ctx, "s5")
	if err != nil || fifth.MediaFormat != "ova" || len(fifth.Credits) != 1 ||
		fifth.Credits[0].Kind != "studio" || len(fifth.Genres) != 1 || fifth.Genres[0].Name != "コメディ" ||
		len(fifth.Tags) != 1 || fifth.Tags[0].Name != "日常" {
		t.Fatalf("fifth catalog metadata = %+v, %v", fifth, err)
	}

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
	t.Run("start cooldown and cancel during an upstream request", func(t *testing.T) {
		testSyoboiRefreshCancellation(t, ctx, db)
	})
}

func testSyoboiRefreshCancellation(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()
	started := make(chan struct{})
	release := make(chan struct{})
	permitResponse := sync.OnceFunc(func() { close(release) })
	defer permitResponse()
	worker := newSyoboiHandler(&http.Client{Transport: syoboiTransportFunc(func(r *http.Request) (*http.Response, error) {
		close(started)
		select {
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-release:
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(
			"TID,TitleYomi,TitleEN,ShortTitle,Cat,Comment\n1234,,,捨てる変更,0,\n"))}, nil
	})})
	worker.db = db
	cancelAPI := newSyoboiHandler(nil)
	cancelAPI.db = db
	router := cancelAPI.routes()

	call := func(method, path string, code int) (syoboiRefreshStatus, http.Header) {
		t.Helper()
		requestCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(method, path, nil).WithContext(requestCtx))
		var status syoboiRefreshStatus
		if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil || rec.Code != code {
			t.Fatalf("%s %s returned %d %s (%v), expected %d", method, path, rec.Code, rec.Body, err, code)
		}
		return status, rec.Header()
	}
	advance := func() {
		t.Helper()
		if _, err := db.ExecContext(ctx, "UPDATE animatrix_syoboi_refresh SET next_start_at = now(), next_run_at = now()"); err != nil {
			t.Fatal(err)
		}
	}

	completed, header := call(http.MethodPost, "/refresh", http.StatusTooManyRequests)
	if completed.JobID != 1 || completed.Status != "completed" || header.Get("Retry-After") == "" {
		t.Fatalf("completed job cooldown = %+v (%v)", completed, header)
	}
	advance()
	first, _ := call(http.MethodPost, "/refresh", http.StatusAccepted)
	duplicate, _ := call(http.MethodPost, "/refresh", http.StatusAccepted)
	if first.JobID != 2 || first.Status != "running" || duplicate.JobID != first.JobID ||
		first.NextStartAt == nil || duplicate.NextStartAt == nil || !duplicate.NextStartAt.Equal(*first.NextStartAt) {
		t.Fatalf("duplicate start changed the job or cooldown: %+v, %+v", first, duplicate)
	}
	if _, err := db.ExecContext(ctx, "UPDATE seasons SET season_short_title = '' WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	workerDone := make(chan error, 1)
	go func() { workerDone <- worker.refreshTitleBatch(ctx) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not reach the upstream request")
	}
	if err := cancelAPI.refreshTitleBatch(ctx); err != nil {
		t.Fatal("another replica should skip the running batch:", err)
	}
	canceled, _ := call(http.MethodDelete, "/refresh?job_id=2", http.StatusOK)
	if canceled.Status != "canceled" || canceled.Processed != 0 || canceled.NextStartAt == nil ||
		!canceled.NextStartAt.Equal(*first.NextStartAt) {
		t.Fatalf("cancellation while fetching: %+v", canceled)
	}
	call(http.MethodPost, "/refresh", http.StatusTooManyRequests)

	advance()
	replacement, _ := call(http.MethodPost, "/refresh", http.StatusAccepted)
	if replacement.JobID != 3 {
		t.Fatalf("replacement job: %+v", replacement)
	}
	permitResponse()
	select {
	case err := <-workerDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not discard the canceled response")
	}
	var shortTitle string
	if err := db.QueryRowContext(ctx, "SELECT season_short_title FROM seasons WHERE id = 1").Scan(&shortTitle); err != nil || shortTitle != "" {
		t.Fatalf("canceled worker changed the season: %q, %v", shortTitle, err)
	}
	if current, _ := call(http.MethodGet, "/refresh", http.StatusOK); current.JobID != replacement.JobID || current.Status != "running" || current.Processed != 0 {
		t.Fatalf("canceled worker changed the replacement job: %+v", current)
	}
	if current, _ := call(http.MethodDelete, "/refresh?job_id=2", http.StatusConflict); current.Status != "running" || current.JobID != replacement.JobID {
		t.Fatalf("stale cancellation changed the current job: %+v", current)
	}
	if _, err := db.ExecContext(ctx, "UPDATE animatrix_syoboi_refresh SET next_run_at = now() + interval '20 minutes'"); err != nil {
		t.Fatal(err)
	}
	waiting, _ := call(http.MethodDelete, "/refresh?job_id=3", http.StatusOK)
	if waiting.Status != "canceled" {
		t.Fatalf("cancellation while waiting: %+v", waiting)
	}
	// The worker still skips the stopped job after the upstream wait has passed.
	advance()
	if err := worker.refreshTitleBatch(ctx); err != nil {
		t.Fatal(err)
	}
}
