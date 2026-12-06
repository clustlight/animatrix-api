package internal

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/clustlight/animatrix-api/ent"
	"github.com/clustlight/animatrix-api/internal/catalog"
	"github.com/clustlight/animatrix-api/internal/handler"
	"github.com/clustlight/animatrix-api/internal/search"
	"github.com/clustlight/animatrix-api/internal/types"
	_ "github.com/lib/pq"
)

func TestSearchRoutesWhenOpenSearchUnavailable(t *testing.T) {
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer upstream.Close()
	index, err := search.NewIndex(upstream.URL, "test-index", "", "")
	if err != nil {
		t.Fatal(err)
	}
	router := NewRouter(nil, index, nil, http.NotFoundHandler())
	paths := []string{"/v1/search?q=anime", "/v1/search/suggestions?q=anime"}
	for _, path := range paths {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: HTTP %d %s, want 503", path, response.Code, response.Body.String())
		}
	}
	if got := requests.Load(); got != int32(len(paths)) {
		t.Errorf("OpenSearch received %d requests, want %d", got, len(paths))
	}
}

func TestOpenSearchIntegration(t *testing.T) {
	dsn := os.Getenv("ANIMATRIX_TEST_DATABASE_URL")
	server := os.Getenv("ANIMATRIX_TEST_OPENSEARCH_URL")
	if dsn == "" || server == "" {
		t.Skip("set ANIMATRIX_TEST_DATABASE_URL and ANIMATRIX_TEST_OPENSEARCH_URL to disposable test services")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB("postgres", db)))
	defer client.Close()
	if err := client.Schema.Create(ctx); err != nil {
		t.Fatal(err)
	}
	var unavailable atomic.Bool
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if unavailable.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		req, err := http.NewRequestWithContext(r.Context(), r.Method, server+r.URL.RequestURI(), r.Body)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		req.Header = r.Header.Clone()
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		defer res.Body.Close()
		for k, values := range res.Header {
			w.Header()[k] = values
		}
		w.WriteHeader(res.StatusCode)
		if r.Method != http.MethodHead {
			_, _ = io.Copy(w, res.Body)
		}
	}))
	defer proxy.Close()

	idx, err := search.NewIndex(proxy.URL, "animatrix-integration-"+strconv.FormatInt(time.Now().UnixNano(), 10), "", "")
	if err != nil {
		t.Fatal(err)
	}
	catalogStore, err := catalog.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	router := NewRouter(client, idx, db, http.NotFoundHandler(),
		handler.NewCatalogRouter(catalogStore, idx, catalog.NewWikimedia()))
	call := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(rec, req)
		return rec
	}
	ok := func(method, path, body string) {
		t.Helper()
		response := call(method, path, body)
		if response.Code < 200 || response.Code >= 300 {
			t.Fatalf("%s %s: HTTP %d %s", method, path, response.Code, response.Body.String())
		}
	}
	await := func(query string, want ...string) {
		t.Helper()
		deadline := time.Now().Add(18 * time.Second)
		var response *httptest.ResponseRecorder
		for time.Now().Before(deadline) && ctx.Err() == nil {
			response = call("GET", "/v1/search?q="+url.QueryEscape(query), "")
			var series []types.SeriesResponse
			if response.Code == 200 && json.Unmarshal(response.Body.Bytes(), &series) == nil && series != nil {
				ids := make([]string, 0, len(series))
				for _, row := range series {
					ids = append(ids, row.SeriesID)
				}
				if slices.Equal(ids, want) {
					return
				}
			}
			time.Sleep(250 * time.Millisecond)
		}
		if response == nil {
			t.Fatalf("%q: timed out before the first request", query)
		}
		t.Fatalf("%q: expected %v, got HTTP %d %s", query, want, response.Code, response.Body.String())
	}

	ok("POST", "/v1/series", `{"series_id":"library","title":"星の図書館","title_yomi":"ほしのとしょかん","title_en":"Star Library","description":"主人公は毎朝、公園で走った。"}`)
	ok("POST", "/v1/series", `{"series_id":"town","title":"風の町","description":"星の図書館の紹介"}`)
	ok("POST", "/v1/season", `{"season_id":"season-one","series_id":"library","season_title":"猫の冒険","description":"夕暮れの高原を歩く"}`)
	ok("POST", "/v1/episode/bulk", `[
		{"season_id":"season-one","episode_id":"episode-one","title":"海辺の秘密","description":"古い灯台を探す","duration":60,"duration_string":"1:00","timestamp":"2026-01-01T00:00:00Z","format_id":"mp4","width":640,"height":480,"dynamic_range":"SDR"},
		{"season_id":"season-one","episode_id":"episode-two","title":"海辺の秘密 続","description":"灯台に戻った","duration":60,"duration_string":"1:00","timestamp":"2026-01-01T00:00:00Z","format_id":"mp4","width":640,"height":480,"dynamic_range":"SDR"}
	]`)
	if err := search.InstallQueue(ctx, db); err != nil {
		t.Fatal(err)
	}
	workersDone := make(chan struct{})
	go func() {
		defer close(workersDone)
		idx.Run(ctx, db)
	}()
	defer func() {
		cancel()
		<-workersDone
	}()

	await("走る", "library")
	await("高原", "library")
	await("灯台", "library")
	await("ホシノトショカン", "library")
	catalogQuery := "/v1/catalog?q=" + url.QueryEscape("猫")
	catalogResponse := call("GET", catalogQuery, "")
	var catalogMatches catalog.Results
	if err := json.Unmarshal(catalogResponse.Body.Bytes(), &catalogMatches); err != nil ||
		catalogResponse.Code != http.StatusOK || len(catalogMatches.Items) != 1 || catalogMatches.Items[0].SeriesID != "library" {
		t.Fatalf("catalog keyword search: HTTP %d %s (%v)", catalogResponse.Code, catalogResponse.Body.String(), err)
	}
	await("ａｒ ｌｉｂ", "library")
	await("星の図書館", "library", "town")
	await("猫", "library")
	ok("PATCH", "/v1/season/season-one", `{"season_title_yomi":"ねこのぼうけん","season_title_en":"Feline Voyage","season_short_title":"にゃんぼう"}`)
	seasonResponse := call("GET", "/v1/season/season-one", "")
	var seasonMetadata types.SeasonResponse
	if err := json.Unmarshal(seasonResponse.Body.Bytes(), &seasonMetadata); err != nil ||
		seasonResponse.Code != http.StatusOK || seasonMetadata.SeasonTitleYomi != "ねこのぼうけん" ||
		seasonMetadata.SeasonTitleEn != "Feline Voyage" || seasonMetadata.SeasonShortTitle != "にゃんぼう" {
		t.Fatalf("season title metadata: HTTP %d %s (%v)", seasonResponse.Code, seasonResponse.Body.String(), err)
	}
	await("ねこのぼうけん", "library")
	await("Feline Voyage", "library")
	await("ニャンボウ", "library")
	suggestions := call("GET", "/v1/search/suggestions?q="+url.QueryEscape("にゃんぼう"), "")
	var matches []types.SeriesSuggestion
	if err := json.Unmarshal(suggestions.Body.Bytes(), &matches); err != nil || suggestions.Code != http.StatusOK ||
		len(matches) != 1 || matches[0].SeriesID != "library" || matches[0].MatchedTitle != "にゃんぼう" {
		t.Fatalf("season short-title suggestions: HTTP %d %s (%v)", suggestions.Code, suggestions.Body.String(), err)
	}
	suggestions = call("GET", "/v1/search/suggestions?q="+url.QueryEscape("ゃんぼ"), "")
	if err := json.Unmarshal(suggestions.Body.Bytes(), &matches); err != nil || suggestions.Code != http.StatusOK ||
		len(matches) != 1 || matches[0].SeriesID != "library" || matches[0].MatchedTitle != "にゃんぼう" {
		t.Fatalf("substring suggestions: HTTP %d %s (%v)", suggestions.Code, suggestions.Body.String(), err)
	}
	ok("PATCH", "/v1/series/library", `{"aliases":[" 紺図書 ","紺としょ","紺トショ",""]}`)
	await("紺トショ", "library")
	suggestions = call("GET", "/v1/search/suggestions?q="+url.QueryEscape("紺としょ"), "")
	if err := json.Unmarshal(suggestions.Body.Bytes(), &matches); err != nil || suggestions.Code != http.StatusOK ||
		len(matches) != 1 || matches[0].SeriesID != "library" || matches[0].MatchedTitle != "紺としょ" {
		t.Fatalf("alias suggestions: HTTP %d %s (%v)", suggestions.Code, suggestions.Body.String(), err)
	}
	seriesResponse := call("GET", "/v1/series/library", "")
	var savedSeries types.SeriesResponse
	if err := json.Unmarshal(seriesResponse.Body.Bytes(), &savedSeries); err != nil || seriesResponse.Code != http.StatusOK ||
		!slices.Equal(savedSeries.Aliases, []string{"紺図書", "紺としょ"}) {
		t.Fatalf("saved aliases: HTTP %d %s (%v)", seriesResponse.Code, seriesResponse.Body.String(), err)
	}
	ok("PATCH", "/v1/series/library", `{"aliases":[]}`)
	await("紺としょ")
	ok("PATCH", "/v1/season/season-one", `{"season_short_title":""}`)
	await("ニャンボウ")
	await("Feline Voyage", "library")
	ok("PATCH", "/v1/season/season-one", `{"series_id":"town"}`)
	await("猫", "town")
	await("灯台", "town")

	unavailable.Store(true)
	ok("PATCH", "/v1/episode/episode-one", `{"description":"乗客が夜の列車に乗った"}`)
	r := call("GET", "/v1/search?q="+url.QueryEscape("列車"), "")
	if r.Code != http.StatusServiceUnavailable {
		t.Fatalf("search outage: HTTP %d %s", r.Code, r.Body.String())
	}
	if r := call("GET", catalogQuery, ""); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("catalog search outage: HTTP %d %s", r.Code, r.Body.String())
	}
	r = call("GET", "/v1/search/status", "")
	var status search.IndexStatus
	if err := json.Unmarshal(r.Body.Bytes(), &status); err != nil ||
		r.Code != http.StatusOK || status.State != "unavailable" || status.IndexedDocuments != nil ||
		status.PendingDocuments == nil || *status.PendingDocuments != 1 {
		t.Fatalf("search status during outage: HTTP %d %s (%v)", r.Code, r.Body.String(), err)
	}
	time.Sleep(2500 * time.Millisecond)
	var pending int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM animatrix_search_queue").Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("outage must keep the update in the queue: count=%d err=%v", pending, err)
	}
	unavailable.Store(false)
	await("列車", "town")
	ok("DELETE", "/v1/episode/episode-two", "")
	await("灯台")
	ok("DELETE", "/v1/episode/episode-one", "")
	await("列車")
}
