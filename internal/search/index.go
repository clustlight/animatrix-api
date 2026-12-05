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

	"golang.org/x/text/unicode/norm"
)

const MaxResults = 200

var validIndexName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,199}$`)

type Index struct {
	url      string
	name     string
	username string
	password string
	client   *http.Client
}

func NewIndex(rawURL, name, username, password string) (*Index, error) {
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
			"exact_title": {"type": "keyword"}
		}
	}
}`

type document struct {
	SeriesID       int      `json:"series_id"`
	Title          string   `json:"title"`
	Reading        string   `json:"reading"`
	EnglishTitle   string   `json:"english_title"`
	Description    string   `json:"description"`
	TitleSubstring []string `json:"title_substring"`
	ExactTitle     []string `json:"exact_title"`
}

// Normalize the stored titles and their queries the same way for substring matching.
func normalizeTitle(text string) string {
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

func (doc *document) prepareTitles() {
	for _, title := range []string{doc.Title, doc.Reading, doc.EnglishTitle} {
		if normalized := normalizeTitle(title); normalized != "" {
			doc.TitleSubstring = append(doc.TitleSubstring, normalized)
		}
	}
	doc.ExactTitle = doc.TitleSubstring
}

func (idx *Index) SeriesIDs(ctx context.Context, query string) ([]int, error) {
	matches := []any{map[string]any{
		"multi_match": map[string]any{
			"query":    norm.NFKC.String(query),
			"fields":   []string{"title^8", "reading^6", "english_title^6", "description"},
			"operator": "and",
		},
	}}
	if normalized := normalizeTitle(query); normalized != "" {
		escaped := strings.NewReplacer("\\", "\\\\", "*", "\\*", "?", "\\?").Replace(normalized)
		matches = append(matches, map[string]any{
			"constant_score": map[string]any{
				"filter": map[string]any{"wildcard": map[string]any{"title_substring": "*" + escaped + "*"}},
				"boost":  4,
			},
		}, map[string]any{
			"constant_score": map[string]any{
				"filter": map[string]any{"term": map[string]string{"exact_title": normalized}},
				"boost":  16,
			},
		})
	}
	body, err := json.Marshal(map[string]any{
		"size":             MaxResults,
		"track_total_hits": false,
		"_source":          []string{"series_id"},
		"collapse":         map[string]string{"field": "series_id"},
		"sort":             []any{map[string]string{"_score": "desc"}, map[string]string{"series_id": "asc"}},
		"query":            map[string]any{"bool": map[string]any{"should": matches, "minimum_should_match": 1}},
	})
	if err != nil {
		return nil, err
	}
	var result struct {
		TimedOut bool `json:"timed_out"`
		Hits     struct {
			Hits []struct {
				Source struct {
					SeriesID int `json:"series_id"`
				} `json:"_source"`
			} `json:"hits"`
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
	ids := make([]int, 0, len(result.Hits.Hits))
	for _, hit := range result.Hits.Hits {
		ids = append(ids, hit.Source.SeriesID)
	}
	return ids, nil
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
