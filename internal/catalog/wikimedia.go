package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	wikidataAPI = "https://www.wikidata.org/w/api.php"
	commonsAPI  = "https://commons.wikimedia.org/w/api.php"
)

type WikidataCandidate struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description"`
}

type cachedWikidataSearch struct {
	matches []WikidataCandidate
	expires time.Time
}

type Wikimedia struct {
	client      *http.Client
	upstream    chan struct{}
	nextRequest time.Time
	cacheMu     sync.Mutex
	searchCache map[string]cachedWikidataSearch
}

func NewWikimedia() *Wikimedia {
	return &Wikimedia{
		client: &http.Client{
			Timeout: 8 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		upstream: make(chan struct{}, 1), searchCache: make(map[string]cachedWikidataSearch),
	}
}

type wikimediaDelay struct {
	wait time.Duration
}

func (e *wikimediaDelay) Error() string { return "Wikimedia requested a retry delay" }

func retryDelay(header string) time.Duration {
	if seconds, err := strconv.ParseInt(header, 10, 32); err == nil && seconds >= 0 {
		return max(time.Second, time.Duration(seconds)*time.Second)
	}
	if deadline, err := http.ParseTime(header); err == nil {
		return max(time.Second, time.Until(deadline))
	}
	return time.Minute
}

func (w *Wikimedia) get(ctx context.Context, endpoint string, query url.Values, result any) error {
	select {
	case w.upstream <- struct{}{}:
		defer func() { <-w.upstream }()
	case <-ctx.Done():
		return ctx.Err()
	}
	delay := time.Until(w.nextRequest)
	if delay > time.Second {
		return &wikimediaDelay{wait: delay}
	}
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	query.Set("format", "json")
	query.Set("formatversion", "2")
	query.Set("maxlag", "5")
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?"+query.Encode(), nil)
	if err != nil {
		return err
	}
	request.Header.Set("User-Agent", "Animatrix-API/1.0 (+https://github.com/clustlight/animatrix-api/issues)")
	request.Header.Set("Accept", "application/json")
	nextDelay := time.Second
	defer func() { w.nextRequest = time.Now().Add(nextDelay) }()
	response, err := w.client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusTooManyRequests || response.StatusCode == http.StatusServiceUnavailable {
		nextDelay = retryDelay(response.Header.Get("Retry-After"))
		return &wikimediaDelay{wait: nextDelay}
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("Wikimedia HTTP %d", response.StatusCode)
	}
	const limit = 4 << 20
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return err
	}
	var envelope struct {
		Error *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if len(body) > limit || json.Unmarshal(body, &envelope) != nil {
		return errors.New("invalid Wikimedia response")
	}
	if envelope.Error != nil {
		if envelope.Error.Code == "maxlag" || envelope.Error.Code == "ratelimited" {
			nextDelay = retryDelay(response.Header.Get("Retry-After"))
			return &wikimediaDelay{wait: nextDelay}
		}
		return fmt.Errorf("Wikimedia error: %s", envelope.Error.Code)
	}
	return json.Unmarshal(body, result)
}

func (w *Wikimedia) Search(ctx context.Context, name string) ([]WikidataCandidate, error) {
	w.cacheMu.Lock()
	entry := w.searchCache[name]
	w.cacheMu.Unlock()
	if time.Now().Before(entry.expires) {
		return entry.matches, nil
	}
	var result struct {
		Search []WikidataCandidate `json:"search"`
	}
	if err := w.get(ctx, wikidataAPI, url.Values{
		"action": {"wbsearchentities"}, "search": {name}, "language": {"ja"},
		"uselang": {"ja"}, "type": {"item"}, "limit": {"8"},
	}, &result); err != nil {
		return nil, err
	}
	matches := []WikidataCandidate{}
	for _, candidate := range result.Search {
		if wikidataIDPattern.MatchString(candidate.ID) && candidate.Label != "" {
			matches = append(matches, candidate)
		}
	}
	w.cacheMu.Lock()
	if len(w.searchCache) >= 256 {
		for key := range w.searchCache {
			delete(w.searchCache, key)
			break
		}
	}
	w.searchCache[name] = cachedWikidataSearch{matches: matches, expires: time.Now().Add(6 * time.Hour)}
	w.cacheMu.Unlock()
	return matches, nil
}

type wikidataClaim struct {
	Rank       string                       `json:"rank"`
	Qualifiers map[string][]json.RawMessage `json:"qualifiers"`
	MainSnak   struct {
		DataValue struct {
			Value json.RawMessage `json:"value"`
		} `json:"datavalue"`
	} `json:"mainsnak"`
}

type wikidataClaims map[string][]wikidataClaim

func activeClaims(claims []wikidataClaim) []json.RawMessage {
	var preferred, normal []json.RawMessage
	for _, claim := range claims {
		if claim.Rank == "deprecated" || len(claim.Qualifiers["P582"]) > 0 {
			continue
		}
		value := claim.MainSnak.DataValue.Value
		if claim.Rank == "preferred" {
			preferred = append(preferred, value)
		} else {
			normal = append(normal, value)
		}
	}
	return append(preferred, normal...)
}

func claimString(claims []wikidataClaim, valid func(string) bool) string {
	for _, raw := range activeClaims(claims) {
		var value string
		if json.Unmarshal(raw, &value) == nil && value != "" && valid(value) {
			return value
		}
	}
	return ""
}

func (claims wikidataClaims) matchesKind(kind string) bool {
	human, classified := false, false
	for _, raw := range activeClaims(claims["P31"]) {
		var item struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &item) == nil && item.ID != "" {
			classified = true
			human = human || item.ID == "Q5"
		}
	}
	return classified && human == (kind == "person")
}

var socialHandlePattern = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,99}$`)
var youtubeChannelPattern = regexp.MustCompile(`^UC[a-zA-Z0-9_-]{22}$`)
var errWikidataMismatch = errors.New("Wikidata item type does not match the catalog entry")

func (w *Wikimedia) profile(ctx context.Context, id, kind string) (map[string]string, *ProfileImage, error) {
	var result struct {
		Entities map[string]struct {
			Claims wikidataClaims `json:"claims"`
		} `json:"entities"`
	}
	if err := w.get(ctx, wikidataAPI, url.Values{
		"action": {"wbgetentities"}, "ids": {id}, "props": {"claims"},
	}, &result); err != nil {
		return nil, nil, err
	}
	claims := result.Entities[id].Claims
	if !claims.matchesKind(kind) {
		return nil, nil, errWikidataMismatch
	}
	links := make(map[string]string)
	if website := claimString(claims["P856"], func(value string) bool { return profileURL(value, false) }); website != "" {
		links["website"] = website
	}
	for _, social := range []struct {
		key, property, prefix string
		valid                 func(string) bool
	}{
		{"x", "P2002", "https://x.com/", socialHandlePattern.MatchString},
		{"instagram", "P2003", "https://www.instagram.com/", socialHandlePattern.MatchString},
		{"youtube", "P2397", "https://www.youtube.com/channel/", youtubeChannelPattern.MatchString},
		{"tiktok", "P7085", "https://www.tiktok.com/@", socialHandlePattern.MatchString},
		{"bluesky", "P12361", "https://bsky.app/profile/", socialHandlePattern.MatchString},
	} {
		if handle := claimString(claims[social.property], social.valid); handle != "" {
			links[social.key] = social.prefix + handle
		}
	}
	property := "P18"
	if kind == "studio" {
		property = "P154"
	}
	filename := claimString(claims[property], func(value string) bool {
		return len(value) <= 512 && !strings.ContainsAny(value, "|\n\r")
	})
	if filename == "" {
		return links, nil, nil
	}
	image, err := w.commonsImage(ctx, filename)
	return links, image, err
}

type commonsMetadata map[string]struct {
	Value string `json:"value"`
}

var htmlTagPattern = regexp.MustCompile(`<[^>]*>`)

func (m commonsMetadata) text(key string) string {
	return strings.TrimSpace(html.UnescapeString(htmlTagPattern.ReplaceAllString(m[key].Value, "")))
}

func (w *Wikimedia) commonsImage(ctx context.Context, filename string) (*ProfileImage, error) {
	var result struct {
		Query struct {
			Pages []struct {
				ImageInfo []struct {
					Thumbnail string          `json:"thumburl"`
					SourceURL string          `json:"descriptionurl"`
					SHA1      string          `json:"sha1"`
					Metadata  commonsMetadata `json:"extmetadata"`
				} `json:"imageinfo"`
			} `json:"pages"`
		} `json:"query"`
	}
	if err := w.get(ctx, commonsAPI, url.Values{
		"action": {"query"}, "titles": {"File:" + filename}, "prop": {"imageinfo"},
		"iiprop": {"url|sha1|extmetadata"}, "iiurlwidth": {"480"},
		"iiextmetadatafilter": {"Artist|Attribution|AttributionRequired|LicenseShortName|LicenseUrl|Restrictions"},
	}, &result); err != nil {
		return nil, err
	}
	for _, page := range result.Query.Pages {
		for _, info := range page.ImageInfo {
			validThumbnail := wikimediaURL(info.Thumbnail, "thumb.wikimedia.org") ||
				wikimediaURL(info.Thumbnail, "upload.wikimedia.org")
			if !validThumbnail ||
				!wikimediaURL(info.SourceURL, "commons.wikimedia.org") || info.SHA1 == "" {
				continue
			}
			metadata := info.Metadata
			image := &ProfileImage{
				Provider: "commons", URL: info.Thumbnail, SourceURL: info.SourceURL,
				Author: metadata.text("Attribution"), License: metadata.text("LicenseShortName"),
				LicenseURL: metadata.text("LicenseUrl"), Restrictions: metadata.text("Restrictions"),
			}
			if image.Author == "" {
				image.Author = metadata.text("Artist")
			}
			if !profileURL(image.LicenseURL, false) {
				image.LicenseURL = ""
			}
			image.CanPublish = reusableCommonsLicense(image.License, image.LicenseURL, image.Author) &&
				(!strings.EqualFold(metadata.text("AttributionRequired"), "true") || image.Author != "")
			key := sha256.Sum256([]byte(strings.Join([]string{
				info.SHA1, image.SourceURL, image.Author, image.License, image.LicenseURL, image.Restrictions,
			}, "\n")))
			image.Key = hex.EncodeToString(key[:])
			return image, nil
		}
	}
	return nil, nil
}

func wikimediaURL(value, host string) bool {
	u, err := url.Parse(value)
	return err == nil && profileURL(value, true) && u.Host == host
}

func reusableCommonsLicense(license, licenseURL, author string) bool {
	switch {
	case strings.EqualFold(license, "Public domain"), strings.HasPrefix(license, "CC0"):
		return true
	case strings.HasPrefix(license, "CC BY ") || strings.HasPrefix(license, "CC BY-SA "):
		parsed, err := url.Parse(licenseURL)
		return err == nil && parsed.Hostname() == "creativecommons.org" &&
			strings.HasPrefix(parsed.Path, "/licenses/") && author != ""
	default:
		return false
	}
}
