package handler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
)

const (
	syoboiEndpoint       = "https://cal.syoboi.jp/json.php"
	syoboiTitleEndpoint  = "https://cal.syoboi.jp/db.php"
	syoboiResponseLimit  = 4 << 20
	syoboiRequestGap     = time.Second
	syoboiCacheEntries   = 128
	syoboiCacheBodyLimit = 64 << 10
	syoboiUserAgent      = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) " +
		"Chrome/158.0.0.0 Safari/537.36"
)

type syoboiHandler struct {
	client      *http.Client
	db          *sql.DB
	upstream    chan struct{}
	nextRequest time.Time // Accessed while holding upstream.
	backoffCode int       // Accessed while holding upstream.
	cacheMu     sync.Mutex
	cache       map[string]syoboiCacheEntry
}

type syoboiCacheEntry struct {
	body    []byte
	expires time.Time
}

func NewSyoboiRouter(ctx context.Context, db *sql.DB) (http.Handler, error) {
	setup, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := db.ExecContext(setup, syoboiRefreshSchema); err != nil {
		return nil, fmt.Errorf("create Syoboi refresh table: %w", err)
	}
	client := &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	h := newSyoboiHandler(client)
	h.db = db
	go h.runTitleRefresh(ctx)
	return h.routes(), nil
}

func newSyoboiHandler(client *http.Client) *syoboiHandler {
	return &syoboiHandler{
		client:   client,
		upstream: make(chan struct{}, 1),
		cache:    make(map[string]syoboiCacheEntry),
	}
}

func (h *syoboiHandler) routes() http.Handler {
	r := chi.NewRouter()
	r.Get("/titles", h.searchTitles)
	r.Get("/titles/{tid}", h.getTitle)
	r.Get("/titles/{tid}/programs", h.getPrograms)
	r.Get("/refresh", h.getTitleRefresh)
	r.Post("/refresh", h.startTitleRefresh)
	r.Delete("/refresh", h.cancelTitleRefresh)
	return r
}

func (h *syoboiHandler) searchTitles(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if query == "" {
		http.Error(w, "query parameter 'q' is required", http.StatusBadRequest)
		return
	}
	h.fetch(w, r, url.Values{"Req": {"TitleSearch"}, "Search": {query}, "Limit": {"30"}}, "Titles")
}

func (h *syoboiHandler) getTitle(w http.ResponseWriter, r *http.Request) {
	tid := positiveID(chi.URLParam(r, "tid"))
	if tid == "" {
		http.Error(w, "'tid' must be a positive integer", http.StatusBadRequest)
		return
	}
	h.fetch(w, r, url.Values{"Req": {"TitleFull"}, "TID": {tid}}, "Titles")
}

func (h *syoboiHandler) getPrograms(w http.ResponseWriter, r *http.Request) {
	tid := positiveID(chi.URLParam(r, "tid"))
	count := positiveID(r.URL.Query().Get("count"))
	if tid == "" || count == "" {
		http.Error(w, "'tid' and 'count' must be positive integers", http.StatusBadRequest)
		return
	}
	h.fetch(w, r, url.Values{
		"Req": {"ProgramByCount,SubTitles"}, "TID": {tid}, "Count": {count},
	}, "Programs", "SubTitles")
}

func positiveID(value string) string {
	n, err := strconv.ParseUint(value, 10, 32)
	if err != nil || n == 0 {
		return ""
	}
	return strconv.FormatUint(n, 10)
}

func (h *syoboiHandler) fetch(w http.ResponseWriter, r *http.Request, query url.Values, field string, optionalFields ...string) {
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	body, err := h.lookup(ctx, query.Encode(), field, optionalFields)
	if err != nil {
		var responseErr *syoboiStatusError
		if errors.As(err, &responseErr) {
			switch responseErr.status {
			case http.StatusTooManyRequests, http.StatusServiceUnavailable:
				setSyoboiRetryAfter(w, responseErr.retryAfter)
				w.Header().Set("Cache-Control", "no-store")
				http.Error(w, "Syoboi temporarily unavailable", responseErr.status)
				return
			case http.StatusGatewayTimeout:
				http.Error(w, "Syoboi request timed out", http.StatusGatewayTimeout)
				return
			}
		}
		var timeout net.Error
		if errors.As(err, &timeout) && timeout.Timeout() {
			http.Error(w, "Syoboi request timed out", http.StatusGatewayTimeout)
			return
		}
		http.Error(w, "failed to fetch data from Syoboi", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(body)
}

func setSyoboiRetryAfter(w http.ResponseWriter, delay time.Duration) {
	seconds := 1 + max(0, (delay-1)/time.Second)
	w.Header().Set("Retry-After", strconv.FormatInt(int64(seconds), 10))
}

func (h *syoboiHandler) lookup(ctx context.Context, query, field string, optionalFields []string) ([]byte, error) {
	if body := h.cached(query); body != nil {
		return body, nil
	}
	if err := h.acquireUpstream(ctx); err != nil {
		return nil, err
	}
	defer h.releaseUpstream()
	// A request that finished while we were waiting may have populated the cache.
	if body := h.cached(query); body != nil {
		return body, nil
	}
	if err := h.waitForUpstream(ctx); err != nil {
		return nil, err
	}
	body, headers, err := h.get(ctx, syoboiEndpoint+"?"+query, "application/json")
	if err != nil {
		return nil, err
	}
	var data map[string]json.RawMessage
	if json.Unmarshal(body, &data) != nil || data[field] == nil {
		return nil, errors.New("invalid Syoboi response")
	}
	result := map[string]json.RawMessage{field: data[field]}
	for _, optionalField := range optionalFields {
		result[optionalField] = data[optionalField]
	}
	body, err = json.Marshal(result)
	if err != nil {
		return nil, err
	}
	h.remember(query, body, syoboiCacheExpiry(headers))
	return body, nil
}

func (h *syoboiHandler) acquireUpstream(ctx context.Context) error {
	select {
	case h.upstream <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *syoboiHandler) releaseUpstream() {
	<-h.upstream
}

func (h *syoboiHandler) waitForUpstream(ctx context.Context) error {
	if delay := time.Until(h.nextRequest); delay > 0 {
		if h.backoffCode != 0 {
			return &syoboiStatusError{status: h.backoffCode, retryAfter: delay, deferred: true}
		}
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

type syoboiStatusError struct {
	status     int
	retryAfter time.Duration
	deferred   bool
}

func (err *syoboiStatusError) Error() string {
	return fmt.Sprintf("unexpected Syoboi status: %d", err.status)
}

func (h *syoboiHandler) get(ctx context.Context, endpoint, accept string) ([]byte, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", syoboiUserAgent)

	delay := syoboiRequestGap
	backoffCode := 0
	defer func() {
		h.nextRequest = time.Now().Add(delay)
		h.backoffCode = backoffCode
	}()
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
			delay = syoboiRetryDelay(resp.Header.Get("Retry-After"))
			backoffCode = resp.StatusCode
		}
		return nil, nil, &syoboiStatusError{status: resp.StatusCode, retryAfter: delay}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, syoboiResponseLimit+1))
	if err != nil {
		return nil, nil, err
	}
	if len(body) > syoboiResponseLimit {
		return nil, nil, errors.New("Syoboi response is too large")
	}
	return body, resp.Header, nil
}

func (h *syoboiHandler) cached(query string) []byte {
	h.cacheMu.Lock()
	defer h.cacheMu.Unlock()
	entry := h.cache[query]
	if time.Now().Before(entry.expires) {
		return entry.body
	}
	delete(h.cache, query)
	return nil
}

func (h *syoboiHandler) remember(query string, body []byte, expires time.Time) {
	if len(body) > syoboiCacheBodyLimit || !time.Now().Before(expires) {
		return
	}
	h.cacheMu.Lock()
	defer h.cacheMu.Unlock()
	if len(h.cache) >= syoboiCacheEntries {
		for key := range h.cache {
			delete(h.cache, key)
			break
		}
	}
	h.cache[query] = syoboiCacheEntry{body: body, expires: expires}
}

func syoboiCacheExpiry(headers http.Header) time.Time {
	now := time.Now()
	const maxAge = time.Minute
	expires := now.Add(maxAge)
	value := headers.Get("Expires")
	upstreamExpiry, err := http.ParseTime(value)
	if err != nil {
		upstreamExpiry, err = time.Parse(time.RFC1123Z, value)
	}
	if err == nil && upstreamExpiry.Before(expires) {
		expires = upstreamExpiry
	}
	for directive := range strings.SplitSeq(headers.Get("Cache-Control"), ",") {
		name, value, _ := strings.Cut(strings.TrimSpace(directive), "=")
		switch strings.ToLower(name) {
		case "no-cache", "no-store", "private":
			return time.Time{}
		case "max-age":
			if age, err := time.ParseDuration(strings.Trim(value, `"`) + "s"); err == nil {
				expires = now.Add(min(maxAge, age))
			}
		}
	}
	return expires
}

func syoboiRetryDelay(value string) time.Duration {
	if seconds, err := time.ParseDuration(value + "s"); err == nil {
		return max(syoboiRequestGap, seconds)
	}
	if deadline, err := http.ParseTime(value); err == nil {
		return max(syoboiRequestGap, time.Until(deadline))
	}
	return time.Minute
}
