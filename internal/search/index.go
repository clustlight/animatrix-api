package search

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

const MaxResults = 200

var validIndexName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,199}$`)
var wildcardEscaper = strings.NewReplacer("\\", "\\\\", "*", "\\*", "?", "\\?")

type Index struct {
	url      string
	name     string
	username string
	password string
	client   *http.Client
}

func NewIndex(rawURL, name, username, password string) (*Index, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil, fmt.Errorf("OPENSEARCH_URL is required")
	}
	endpoint, err := url.Parse(rawURL)
	if err != nil || endpoint == nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") ||
		endpoint.Hostname() == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return nil, fmt.Errorf("OPENSEARCH_URL must be an HTTP(S) URL without credentials, query, or fragment")
	}
	if name == "" {
		name = "animatrix-search-v1"
	}
	if !validIndexName.MatchString(name) {
		return nil, fmt.Errorf("invalid OPENSEARCH_INDEX")
	}
	if username == "" && password != "" {
		return nil, fmt.Errorf("OPENSEARCH_USERNAME is required when OPENSEARCH_PASSWORD is set")
	}

	return &Index{
		url:      strings.TrimRight(endpoint.String(), "/"),
		name:     name,
		username: username,
		password: password,
		client:   &http.Client{Timeout: 15 * time.Second},
	}, nil
}

const indexMapping = `{
	"settings": {
		"number_of_shards": 1,
		"number_of_replicas": 0,
		"refresh_interval": "1s"
	},
	"aliases": {"%s": {"is_write_index": true}},
	"mappings": {
		"dynamic": "strict",
		"properties": {
			"series_id": {"type": "long"},
			"title": {"type": "text", "analyzer": "kuromoji"},
			"reading": {"type": "text", "analyzer": "kuromoji"},
			"english_title": {"type": "text", "analyzer": "kuromoji"},
			"description": {"type": "text", "analyzer": "kuromoji"},
			"title_substring": {"type": "wildcard"},
			"exact_title": {"type": "keyword"},
			"suggestion_title": {"type": "keyword"},
			"suggestion_labels": {"type": "keyword", "index": false, "doc_values": false}
		}
	}
}`

type document struct {
	SeriesID         int      `json:"series_id"`
	Title            string   `json:"title"`
	Reading          string   `json:"reading"`
	EnglishTitle     string   `json:"english_title"`
	ShortTitle       string   `json:"-"`
	Aliases          []string `json:"-"`
	Description      string   `json:"description"`
	TitleSubstring   []string `json:"title_substring"`
	ExactTitle       []string `json:"exact_title"`
	SuggestionTitle  string   `json:"suggestion_title,omitempty"`
	SuggestionLabels []string `json:"suggestion_labels,omitempty"`
}

// NormalizeTitle gives stored titles and queries the same search form.
func NormalizeTitle(text string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return -1
		case r >= 'ぁ' && r <= 'ゖ':
			return r + ('ァ' - 'ぁ')
		case r == '-' || r == '‐' || r == '‑':
			return 'ー'
		default:
			return unicode.ToLower(r)
		}
	}, norm.NFKC.String(text))
}

func (doc *document) prepareTitles(suggestible bool) {
	if suggestible {
		doc.SuggestionTitle = NormalizeTitle(doc.Title)
	}
	for _, title := range append([]string{doc.Title, doc.Reading, doc.EnglishTitle, doc.ShortTitle}, doc.Aliases...) {
		if normalized := NormalizeTitle(title); normalized != "" {
			doc.TitleSubstring = append(doc.TitleSubstring, normalized)
			if suggestible {
				doc.SuggestionLabels = append(doc.SuggestionLabels, title)
			}
		}
	}
	doc.ExactTitle = doc.TitleSubstring
}

func (idx *Index) SeriesIDs(ctx context.Context, query string) ([]int, error) {
	return idx.seriesIDs(ctx, query, nil)
}

func (idx *Index) RestrictedSeriesIDs(ctx context.Context, query string, eligible []int64) ([]int, error) {
	if len(eligible) == 0 {
		return nil, nil
	}
	return idx.seriesIDs(ctx, query, eligible)
}

func titleSubstringPattern(key string) string {
	return "*" + wildcardEscaper.Replace(key) + "*"
}

func (idx *Index) seriesIDs(ctx context.Context, query string, eligible []int64) ([]int, error) {
	matches := []any{map[string]any{
		"multi_match": map[string]any{
			"query":    norm.NFKC.String(query),
			"fields":   []string{"title^8", "reading^6", "english_title^6", "description"},
			"operator": "and",
		},
	}}
	if normalized := NormalizeTitle(query); normalized != "" {
		matches = append(matches, map[string]any{
			"constant_score": map[string]any{
				"filter": map[string]any{"wildcard": map[string]any{"title_substring": titleSubstringPattern(normalized)}},
				"boost":  4,
			},
		}, map[string]any{
			"constant_score": map[string]any{
				"filter": map[string]any{"term": map[string]string{"exact_title": normalized}},
				"boost":  16,
			},
		})
	}
	criteria := map[string]any{"should": matches, "minimum_should_match": 1}
	if eligible != nil {
		criteria["filter"] = map[string]any{"terms": map[string]any{"series_id": eligible}}
	}
	hits, err := idx.find(ctx, map[string]any{
		"size":             MaxResults,
		"track_total_hits": false,
		"_source":          []string{"series_id"},
		"collapse":         map[string]string{"field": "series_id"},
		"sort":             []any{map[string]string{"_score": "desc"}, map[string]string{"series_id": "asc"}},
		"query":            map[string]any{"bool": criteria},
	})
	if err != nil {
		return nil, err
	}
	ids := make([]int, 0, len(hits))
	for _, hit := range hits {
		ids = append(ids, hit.Source.SeriesID)
	}
	return ids, nil
}

type SuggestionHit struct {
	SeriesID     int
	MatchedTitle string
}

func (idx *Index) Suggestions(ctx context.Context, query string) ([]SuggestionHit, error) {
	key := NormalizeTitle(query)
	if utf8.RuneCountInString(key) < 2 {
		return nil, nil
	}
	rank := func(operator, field, value string, boost float64) map[string]any {
		return map[string]any{"constant_score": map[string]any{
			"filter": map[string]any{operator: map[string]string{field: value}},
			"boost":  boost,
		}}
	}
	hits, err := idx.find(ctx, map[string]any{
		"size":             8,
		"track_total_hits": false,
		"_source":          []string{"series_id", "suggestion_labels"},
		"collapse":         map[string]string{"field": "series_id"},
		"sort":             []any{map[string]string{"_score": "desc"}, map[string]string{"series_id": "asc"}},
		"query": map[string]any{"bool": map[string]any{
			"filter": map[string]any{"exists": map[string]string{"field": "suggestion_title"}},
			"must": map[string]any{"dis_max": map[string]any{"queries": []any{
				rank("term", "suggestion_title", key, 4), rank("term", "exact_title", key, 3),
				rank("prefix", "suggestion_title", key, 2), rank("prefix", "exact_title", key, 1),
				rank("wildcard", "title_substring", titleSubstringPattern(key), 0.5),
			}}},
		}},
	})
	if err != nil {
		return nil, err
	}
	results := make([]SuggestionHit, 0, len(hits))
	for _, hit := range hits {
		results = append(results, SuggestionHit{
			SeriesID:     hit.Source.SeriesID,
			MatchedTitle: matchedTitle(key, hit.Source.SuggestionLabels),
		})
	}
	return results, nil
}

func matchedTitle(key string, labels []string) string {
	var prefix, partial string
	for _, label := range labels {
		normalized := NormalizeTitle(label)
		if normalized == key {
			return label
		}
		if prefix == "" && strings.HasPrefix(normalized, key) {
			prefix = label
		}
		if partial == "" && strings.Contains(normalized, key) {
			partial = label
		}
	}
	if prefix != "" {
		return prefix
	}
	return partial
}

type searchHit struct {
	Source struct {
		SeriesID         int      `json:"series_id"`
		SuggestionLabels []string `json:"suggestion_labels"`
	} `json:"_source"`
}

func (idx *Index) find(ctx context.Context, query map[string]any) ([]searchHit, error) {
	body, err := json.Marshal(query)
	if err != nil {
		return nil, err
	}
	var result struct {
		TimedOut bool `json:"timed_out"`
		Hits     struct {
			Hits []searchHit `json:"hits"`
		} `json:"hits"`
	}
	response, err := idx.request(ctx, http.MethodPost, "/"+idx.name+"/_search?allow_partial_search_results=false", "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if err := checkResponse(response); err != nil {
		return nil, err
	}
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		return nil, err
	}
	if result.TimedOut {
		return nil, fmt.Errorf("OpenSearch query timed out")
	}
	return result.Hits.Hits, nil
}

func (idx *Index) request(ctx context.Context, method, path, contentType string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, idx.url+path, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if idx.username != "" {
		req.SetBasicAuth(idx.username, idx.password)
	}
	return idx.client.Do(req)
}

func checkResponse(response *http.Response) error {
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		return nil
	}
	detail, _ := io.ReadAll(io.LimitReader(response.Body, 2048))
	return fmt.Errorf("OpenSearch HTTP %d: %s", response.StatusCode, strings.TrimSpace(string(detail)))
}
