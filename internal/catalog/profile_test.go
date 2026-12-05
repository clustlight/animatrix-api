package catalog

import (
	"context"
	"errors"
	"fmt"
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
	hidden := ""
	profile, err := store.UpdateProfile(ctx, id, ProfileChanges{
		WikidataID: &qid, ManualLinks: map[string]*string{"website": &manualWebsite, "x": &hidden},
	})
	if err != nil || profile.WikidataID != qid || profile.RefreshAt == nil {
		t.Fatalf("bind profile = %+v, %v", profile, err)
	}
	source := NewWikimedia()
	version := "first"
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
		case "query":
			if r.URL.Query().Get("titles") != "File:Example portrait.jpg" {
				t.Fatalf("unexpected Commons file request: %s", r.URL)
			}
			return profileResponse(fmt.Sprintf(`{"query":{"pages":[{"imageinfo":[{
				"thumburl":"https://thumb.wikimedia.org/example.jpg",
				"descriptionurl":"https://commons.wikimedia.org/wiki/File:Example_portrait.jpg",
				"sha1":%q, "extmetadata":{
					"Artist":{"value":"<a>Example Author</a>"},
					"AttributionRequired":{"value":"true"},
					"LicenseShortName":{"value":"CC BY-SA 4.0"},
					"LicenseUrl":{"value":"https://creativecommons.org/licenses/by-sa/4.0/"},
					"Restrictions":{"value":"personality"}
				}
			}]}]}}`, version)), nil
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
	if profile.LastSyncedAt == nil || profile.Image != nil || profile.ImageCandidate == nil ||
		!profile.ImageCandidate.CanPublish || profile.ImageCandidate.Author != "Example Author" ||
		profile.ImageCandidate.Restrictions != "personality" || profile.Links["website"] != manualWebsite ||
		profile.WikidataLinks["website"] != "https://example.test/wikidata" || profile.Links["x"] != "" {
		t.Fatalf("unexpected first refresh: %+v", profile)
	}
	candidate := profile.ImageCandidate.Key
	if _, err := store.ApproveProfileImage(ctx, id, ProfileImageApproval{CandidateKey: candidate}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("approval without confirmation = %v", err)
	}
	profile, err = store.ApproveProfileImage(ctx, id, ProfileImageApproval{CandidateKey: candidate, RightsConfirmed: true})
	if err != nil || profile.Image == nil || profile.Image.Key != candidate {
		t.Fatalf("approval = %+v, %v", profile, err)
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
	version = "second"
	profile = refresh()
	if profile.Image != nil || profile.ImageCandidate == nil || profile.ImageCandidate.Key == candidate {
		t.Fatalf("new asset must be reviewed: %+v", profile)
	}
	if _, err := store.ApproveProfileImage(ctx, id, ProfileImageApproval{CandidateKey: candidate, RightsConfirmed: true}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("approval of superseded asset = %v", err)
	}
	profile, err = store.UpdateProfile(ctx, id, ProfileChanges{ManualLinks: map[string]*string{"x": nil}})
	if err != nil || profile.Links["x"] != "https://x.com/example_handle" || profile.Links["website"] != manualWebsite {
		t.Fatalf("remove one override = %+v, %v", profile, err)
	}
	profile, err = store.ApproveProfileImage(ctx, id, ProfileImageApproval{RightsConfirmed: true, ManualImage: &ProfileImage{
		URL: "https://example.test/portrait.jpg", SourceURL: "https://example.test/press", License: "掲載許可済み",
	}})
	if err != nil || profile.Image == nil || profile.Image.Provider != "manual" {
		t.Fatalf("approved manual asset = %+v, %v", profile, err)
	}
	if _, err := store.db.ExecContext(ctx, "UPDATE catalog_profiles SET refresh_at = now() WHERE person_id = $1", id); err != nil {
		t.Fatal(err)
	}
	rateLimited = true
	profile = refresh()
	if profile.SyncError != "rate_limited" || profile.RefreshAt == nil ||
		time.Until(*profile.RefreshAt) < 170*time.Second || profile.Image == nil || profile.Image.Provider != "manual" {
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
		profile.Image == nil || profile.Image.Provider != "manual" || profile.Links["website"] != manualWebsite {
		t.Fatalf("unlink should retain manual profile details: %+v, %v", profile, err)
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
