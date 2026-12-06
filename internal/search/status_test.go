package search

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/clustlight/animatrix-api/ent"
)

func TestNewIndexRequiresOpenSearchURL(t *testing.T) {
	for _, rawURL := range []string{"", " \t\n"} {
		if _, err := NewIndex(rawURL, "", "", ""); err == nil || err.Error() != "OPENSEARCH_URL is required" {
			t.Errorf("NewIndex(%q) error = %v, want missing OpenSearch URL", rawURL, err)
		}
	}
}

func TestCountDocuments(t *testing.T) {
	tests := []struct {
		name  string
		code  int
		body  string
		count int64
		issue string
	}{
		{"ready", 200, `{"count":17,"_shards":{"total":1,"successful":1,"failed":0}}`, 17, ""},
		{"empty", 200, `{"count":0,"_shards":{"total":1,"successful":1,"failed":0}}`, 0, ""},
		{"missing index", 404, `{"error":{"type":"index_not_found_exception"}}`, -1, ""},
		{"other 404", 404, `{"error":"no matching route"}`, -1, "opensearch_unavailable"},
		{"forbidden", 403, `{"error":"access denied"}`, -1, "opensearch_unavailable"},
		{"partial shards", 200, `{"count":17,"_shards":{"total":2,"successful":1,"failed":1}}`, -1, "opensearch_shards_unavailable"},
		{"unallocated shard", 200, `{"count":17,"_shards":{"total":2,"successful":1,"failed":0}}`, -1, "opensearch_shards_unavailable"},
		{"missing count", 200, `{"_shards":{"total":1,"successful":1,"failed":0}}`, -1, "opensearch_unavailable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/test-index/_count" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(tt.code)
				fmt.Fprint(w, tt.body)
			}))
			defer server.Close()
			idx, err := NewIndex(server.URL, "test-index", "", "")
			if err != nil {
				t.Fatal(err)
			}
			count, issue := idx.countDocuments(t.Context())
			if issue != tt.issue || (count == nil) != (tt.count < 0) || (count != nil && *count != tt.count) {
				t.Fatalf("count = %v, issue = %q", count, issue)
			}
		})
	}
}

func TestStatusTracksCommittedSync(t *testing.T) {
	conn := os.Getenv("ANIMATRIX_TEST_DATABASE_URL")
	if conn == "" {
		t.Skip("set ANIMATRIX_TEST_DATABASE_URL to disposable PostgreSQL")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	base, err := sql.Open("postgres", conn)
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	name := fmt.Sprintf("search_status_test_%d", time.Now().UnixNano())
	if _, err := base.ExecContext(ctx, "CREATE SCHEMA "+name); err != nil {
		t.Fatal(err)
	}
	defer base.Exec("DROP SCHEMA " + name + " CASCADE")
	dsn, err := url.Parse(conn)
	if err != nil {
		t.Fatal(err)
	}
	query := dsn.Query()
	query.Set("search_path", name)
	dsn.RawQuery = query.Encode()
	db, err := sql.Open("postgres", dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB("postgres", db)))
	defer client.Close()
	if err := client.Schema.Create(ctx); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := InstallQueue(ctx, db); err != nil {
			t.Fatal(err)
		}
	}

	var exists, rejectBulk, offline atomic.Bool
	var documents atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/idx/_count":
			switch {
			case offline.Load():
				http.Error(w, "unavailable", 503)
			case !exists.Load():
				w.WriteHeader(404)
				fmt.Fprint(w, `{"error":{"type":"index_not_found_exception"}}`)
			default:
				fmt.Fprintf(w, `{"count":%d,"_shards":{"total":1,"successful":1,"failed":0}}`, documents.Load())
			}
		case "/_alias/idx":
			w.WriteHeader(http.StatusOK)
		case "/idx/_bulk":
			if rejectBulk.Load() {
				http.Error(w, "unavailable", 503)
				return
			}
			documents.Store(1)
			fmt.Fprint(w, `{"items":[{"index":{"status":201}}]}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(500)
		}
	}))
	defer upstream.Close()
	idx, err := NewIndex(upstream.URL, "idx", "", "")
	if err != nil {
		t.Fatal(err)
	}
	check := func(state string, pending int64, wantLastSynced bool) IndexStatus {
		t.Helper()
		got := idx.Status(ctx, db)
		if got.State != state || got.PendingDocuments == nil || *got.PendingDocuments != pending ||
			(got.LastSyncedAt != nil) != wantLastSynced {
			t.Fatalf("wanted state %s and %d pending, got %+v", state, pending, got)
		}
		return got
	}

	if got := check("building", 0, false); got.IndexedDocuments != nil {
		t.Fatalf("building status has indexed count: %+v", got)
	}
	exists.Store(true)
	check("ready", 0, false)
	if _, err := client.Series.Create().SetSeriesID("test").SetTitle("Test").Save(ctx); err != nil {
		t.Fatal(err)
	}
	check("syncing", 1, false)
	rejectBulk.Store(true)
	if _, err := idx.syncBatch(ctx, db); err == nil {
		t.Fatal("failed bulk should be reported")
	}
	if err := idx.recordSyncFailure(ctx, db); err != nil {
		t.Fatal(err)
	}
	if got := check("sync_error", 1, false); got.LastSyncErrorAt == nil {
		t.Fatalf("sync error timestamp is missing: %+v", got)
	}
	offline.Store(true)
	if got := check("unavailable", 1, false); got.IndexedDocuments != nil || got.Issue != "opensearch_unavailable" {
		t.Fatalf("unavailable status = %+v", got)
	}
	offline.Store(false)
	rejectBulk.Store(false)
	if count, err := idx.syncBatch(ctx, db); err != nil || count != 1 {
		t.Fatalf("syncBatch = %d, %v", count, err)
	}
	if got := check("ready", 0, true); got.IndexedDocuments == nil || *got.IndexedDocuments != 1 ||
		got.LastSyncErrorAt == nil || !got.LastSyncedAt.After(*got.LastSyncErrorAt) {
		t.Fatalf("recovered status = %+v", got)
	}
	if _, err := db.ExecContext(ctx, "DROP TABLE animatrix_search_sync_status"); err != nil {
		t.Fatal(err)
	}
	if got := idx.Status(ctx, db); got.State != "unavailable" || got.Issue != "queue_unavailable" ||
		got.PendingDocuments != nil || got.IndexedDocuments == nil {
		t.Fatalf("missing queue status = %+v", got)
	}
}
