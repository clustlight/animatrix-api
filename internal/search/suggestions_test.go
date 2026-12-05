package search

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestSuggestionsUseNormalizedTitleAndKeepMatchedLabel(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/test/_search" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		for _, want := range []string{
			`"size":8`, `"collapse":{"field":"series_id"}`,
			`"exists":{"field":"suggestion_title"}`,
			`"boost":4,"filter":{"term":{"suggestion_title":"ボザロ"}}`,
			`"boost":3,"filter":{"term":{"exact_title":"ボザロ"}}`,
			`"boost":2,"filter":{"prefix":{"suggestion_title":"ボザロ"}}`,
			`"boost":1,"filter":{"prefix":{"exact_title":"ボザロ"}}`,
			`"boost":0.5,"filter":{"wildcard":{"title_substring":"*ボザロ*"}}`,
		} {
			if !strings.Contains(string(body), want) {
				t.Errorf("missing %s in %s", want, body)
			}
		}
		_, _ = io.WriteString(w, `{"hits":{"hits":[
			{"_source":{"series_id":7,"suggestion_labels":["ぼざろ特番","ぼざろ"]}},
			{"_source":{"series_id":21,"suggestion_labels":["特集ボザロ","ボザロの番組"]}},
			{"_source":{"series_id":38,"suggestion_labels":["特別編","ライブぼざろ特集"]}}
		]}}`)
	}))
	defer server.Close()
	idx, err := NewIndex(server.URL, "test", "", "")
	if err != nil {
		t.Fatal(err)
	}
	got, err := idx.Suggestions(context.Background(), " ﾎﾞざﾛ ")
	want := []SuggestionHit{
		{SeriesID: 7, MatchedTitle: "ぼざろ"},
		{SeriesID: 21, MatchedTitle: "ボザロの番組"},
		{SeriesID: 38, MatchedTitle: "ライブぼざろ特集"},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Suggestions = %+v, %v. Expected %+v", got, err, want)
	}
}

func TestTitleSubstringPatternQuotesWildcardMetacharacters(t *testing.T) {
	if got := titleSubstringPattern(`a\b*?`); got != `*a\\b\*\?*` {
		t.Fatalf("unexpected wildcard pattern: %q", got)
	}
}

func TestPrepareSuggestionDocumentWithAliases(t *testing.T) {
	doc := document{Title: "風の町", ShortTitle: "かぜまち", Aliases: []string{"Ｂｒｅｅｚｅ"}}
	doc.prepareTitles(true)
	if doc.SuggestionTitle != "風ノ町" || !reflect.DeepEqual(doc.ExactTitle, []string{"風ノ町", "カゼマチ", "breeze"}) {
		t.Fatalf("unexpected search fields: %+v", doc)
	}
	if !reflect.DeepEqual(doc.SuggestionLabels, []string{"風の町", "かぜまち", "Ｂｒｅｅｚｅ"}) {
		t.Fatalf("unexpected display labels: %q", doc.SuggestionLabels)
	}
	episode := document{Title: "第1話"}
	episode.prepareTitles(false)
	encoded, err := json.Marshal(episode)
	if err != nil || strings.Contains(string(encoded), `"suggestion_`) {
		t.Fatalf("episode should have no suggestion fields: %s, %v", encoded, err)
	}
}
