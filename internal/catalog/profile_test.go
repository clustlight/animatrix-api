package catalog

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type profileTransport func(*http.Request) (*http.Response, error)

func (f profileTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func profileResponse(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}
}

func testProfileRefresh(t *testing.T, ctx context.Context, store *Store, id int64) {
	t.Helper()
	qid := "Q990000000000001"
	manualWebsite := "https://example.test/manual"
	imageURL := "https://example.test/portrait.jpg"
	hidden := ""
	profile, err := store.UpdateProfile(ctx, id, ProfileChanges{ImageURL: &imageURL})
	if err != nil || profile.ImageURL != imageURL || profile.WikidataID != "" {
		t.Fatalf("save just the image URL = %+v, %v", profile, err)
	}
	insecureURL := "http://example.test/portrait.jpg"
	if _, err := store.UpdateProfile(ctx, id, ProfileChanges{ImageURL: &insecureURL}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("insecure image URL = %v", err)
	}
	profile, err = store.UpdateProfile(ctx, id, ProfileChanges{
		WikidataID: &qid, ManualLinks: map[string]*string{"website": &manualWebsite, "x": &hidden},
	})
	if err != nil || profile.WikidataID != qid || profile.RefreshAt == nil {
		t.Fatalf("bind profile = %+v, %v", profile, err)
	}
	source := NewWikimedia()
	rateLimited := false
	requests := 0
	source.client.Transport = profileTransport(func(r *http.Request) (*http.Response, error) {
		requests++
		if r.Header.Get("User-Agent") == "" || r.URL.Query().Get("maxlag") == "" {
			t.Fatalf("Wikimedia headers or parameters missing: %s", r.URL)
		}
		if rateLimited {
			return &http.Response{
				StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"180"}}, Body: http.NoBody,
			}, nil
		}
		switch r.URL.Query().Get("action") {
		case "wbgetentities":
			if r.URL.Query().Get("ids") != qid {
				t.Fatalf("unexpected entity request: %s", r.URL)
			}
			return profileResponse(`{"entities":{"Q990000000000001":{"claims":{
				"P31":[{"mainsnak":{"datavalue":{"value":{"id":"Q5"}}}}],
				"P856":[
					{"qualifiers":{"P582":[{}]},"mainsnak":{"datavalue":{"value":"https://example.test/old"}}},
					{"mainsnak":{"datavalue":{"value":"https://example.test/wikidata"}}}
				],
				"P2002":[{"mainsnak":{"datavalue":{"value":"example_handle"}}}],
				"P18":[{"mainsnak":{"datavalue":{"value":"Example portrait.jpg"}}}]
			}}}}`), nil
		default:
			t.Fatalf("unexpected Wikimedia request: %s", r.URL)
			return nil, nil
		}
	})
	refresh := func() Profile {
		t.Helper()
		if err := store.refreshProfile(ctx, source); err != nil {
			t.Fatal(err)
		}
		profile, err := store.Profile(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return profile
	}
	profile = refresh()
	if requests != 1 || profile.LastSyncedAt == nil || profile.ImageURL != imageURL ||
		profile.Links["website"] != manualWebsite ||
		profile.WikidataLinks["website"] != "https://example.test/wikidata" || profile.Links["x"] != "" {
		t.Fatalf("unexpected first refresh: %+v", profile)
	}
	if _, err := store.QueueProfileRefresh(ctx, id); !errors.Is(err, ErrInvalid) {
		t.Fatalf("refresh immediately after sync = %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
UPDATE catalog_profiles SET last_synced_at = now() - interval '11 minutes' WHERE person_id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := store.QueueProfileRefresh(ctx, id); err != nil {
		t.Fatal(err)
	}
	profile = refresh()
	if profile.ImageURL != imageURL {
		t.Fatalf("refresh changed image URL: %+v", profile)
	}
	profile, err = store.UpdateProfile(ctx, id, ProfileChanges{ManualLinks: map[string]*string{"x": nil}})
	if err != nil || profile.Links["x"] != "https://x.com/example_handle" || profile.Links["website"] != manualWebsite {
		t.Fatalf("remove one override = %+v, %v", profile, err)
	}
	if _, err := store.db.ExecContext(ctx, "UPDATE catalog_profiles SET refresh_at = now() WHERE person_id = $1", id); err != nil {
		t.Fatal(err)
	}
	rateLimited = true
	profile = refresh()
	if profile.SyncError != "rate_limited" || profile.RefreshAt == nil ||
		time.Until(*profile.RefreshAt) < 170*time.Second || profile.ImageURL != imageURL {
		t.Fatalf("refresh after throttling = %+v", profile)
	}
	previousRequests := requests
	if _, err := store.db.ExecContext(ctx, "UPDATE catalog_profiles SET refresh_at = now() WHERE person_id = $1", id); err != nil {
		t.Fatal(err)
	}
	refresh()
	if requests != previousRequests {
		t.Fatal("a queued profile bypassed the saved Wikimedia pause")
	}
	profile, err = store.UpdateProfile(ctx, id, ProfileChanges{WikidataID: &hidden})
	if err != nil || profile.WikidataID != "" || profile.RefreshAt != nil ||
		profile.ImageURL != imageURL || profile.Links["website"] != manualWebsite {
		t.Fatalf("unlink should retain manual profile details: %+v, %v", profile, err)
	}
	if profile, err := store.UpdateProfile(ctx, id, ProfileChanges{ImageURL: &hidden}); err != nil ||
		profile.ImageURL != "" || profile.Links["website"] != manualWebsite {
		t.Fatalf("clear image URL = %+v, %v", profile, err)
	}
}

func testProfileImageMigration(t *testing.T, ctx context.Context, store *Store, id int64) {
	t.Helper()
	if _, err := store.db.ExecContext(ctx, `
ALTER TABLE catalog_profiles ADD COLUMN published_image jsonb;
ALTER TABLE catalog_profiles DROP COLUMN image_url;
DELETE FROM catalog_migrations WHERE name = 'catalog_profile_image_url'`); err != nil {
		t.Fatal(err)
	}
	legacyURL := "https://example.test/previous.jpg"
	if _, err := store.db.ExecContext(ctx, `
UPDATE catalog_profiles SET published_image = jsonb_build_object('url', $2::text) WHERE person_id = $1`, id, legacyURL); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, store.db); err != nil {
		t.Fatal(err)
	}
	if profile, err := store.Profile(ctx, id); err != nil || profile.ImageURL != legacyURL {
		t.Fatalf("migrate existing image URL = %+v, %v", profile, err)
	}
	blank := ""
	if _, err := store.UpdateProfile(ctx, id, ProfileChanges{ImageURL: &blank}); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, store.db); err != nil {
		t.Fatal(err)
	}
	if profile, err := store.Profile(ctx, id); err != nil || profile.ImageURL != "" {
		t.Fatalf("schema reinstall restored a removed image = %+v, %v", profile, err)
	}
}

func TestWikidataSearchCachesPublicCandidates(t *testing.T) {
	source := NewWikimedia()
	requests := 0
	source.client.Transport = profileTransport(func(r *http.Request) (*http.Response, error) {
		requests++
		if r.URL.Query().Get("search") != "架空の人物" || r.URL.Query().Get("action") != "wbsearchentities" {
			t.Fatalf("unexpected candidate request: %s", r.URL)
		}
		return profileResponse(`{"search":[{"id":"Q990000000000001","label":"架空の人物","description":"スタッフ"}]}`), nil
	})
	for range 2 {
		results, err := source.Search(context.Background(), "架空の人物")
		if err != nil || len(results) != 1 || results[0].ID != "Q990000000000001" {
			t.Fatalf("candidate search = %+v, %v", results, err)
		}
	}
	if requests != 1 {
		t.Fatalf("candidate search made %d upstream requests", requests)
	}
}
