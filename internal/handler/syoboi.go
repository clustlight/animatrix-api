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
	if _, err := db.ExecContext(setup, syoboiRefreshSchema+";"+syoboiRequestSchema); err != nil {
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
	h.fetch(w, r, "title_search", url.Values{"Req": {"TitleSearch"}, "Search": {query}, "Limit": {"30"}}, "Titles")
}

func (h *syoboiHandler) getTitle(w http.ResponseWriter, r *http.Request) {
	tid := positiveID(chi.URLParam(r, "tid"))
	if tid == "" {
		http.Error(w, "'tid' must be a positive integer", http.StatusBadRequest)
		return
	}
	h.fetch(w, r, "title_detail", url.Values{"Req": {"TitleFull"}, "TID": {tid}}, "Titles")
}

func (h *syoboiHandler) getPrograms(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Has("counts") {
		h.getProgramBatch(w, r)
		return
	}
	tid := positiveID(chi.URLParam(r, "tid"))
	count := positiveID(r.URL.Query().Get("count"))
	if tid == "" || count == "" {
		http.Error(w, "'tid' and 'count' must be positive integers", http.StatusBadRequest)
		return
	}
	h.fetch(w, r, "program_detail", url.Values{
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

func syoboiLookupContext(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), 12*time.Second)
}

func (h *syoboiHandler) fetch(w http.ResponseWriter, r *http.Request, operation string, query url.Values, field string, optionalFields ...string) {
	ctx, cancel := syoboiLookupContext(r)
	defer cancel()
	body, err := h.request(ctx, operation, syoboiEndpoint+"?"+query.Encode(), "application/json", nil, func(body []byte) ([]byte, error) {
		var data map[string]json.RawMessage
		if json.Unmarshal(body, &data) != nil || data[field] == nil {
			return nil, errors.New("invalid Syoboi response")
		}
		result := map[string]json.RawMessage{field: data[field]}
		for _, optionalField := range optionalFields {
			result[optionalField] = data[optionalField]
		}
		return json.Marshal(result)
	})
	if err != nil {
		writeSyoboiLookupError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(body)
}

func syoboiHTTPStatus(err error) int {
	var responseErr *syoboiStatusError
	if errors.As(err, &responseErr) {
		switch responseErr.status {
		case http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return responseErr.status
		}
	}
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		return http.StatusGatewayTimeout
	}
	return http.StatusBadGateway
}

func writeSyoboiLookupError(w http.ResponseWriter, err error) {
	status := syoboiHTTPStatus(err)
	switch status {
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		var delayed *syoboiStatusError
		if errors.As(err, &delayed) {
			setSyoboiRetryAfter(w, delayed.retryAfter)
		}
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "Syoboi temporarily unavailable", status)
	case http.StatusGatewayTimeout:
		http.Error(w, "Syoboi request timed out", status)
	default:
		http.Error(w, "failed to fetch data from Syoboi", status)
	}
}

func setSyoboiRetryAfter(w http.ResponseWriter, delay time.Duration) {
	seconds := 1 + max(0, (delay-1)/time.Second)
	w.Header().Set("Retry-After", strconv.FormatInt(int64(seconds), 10))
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

type syoboiStatusError struct {
	status     int
	retryAfter time.Duration
	deferred   bool
}

func (err *syoboiStatusError) Error() string {
	return fmt.Sprintf("unexpected Syoboi status: %d", err.status)
}

var errSyoboiResponseTooLarge = errors.New("Syoboi response is too large")

func (h *syoboiHandler) get(ctx context.Context, endpoint, accept string) ([]byte, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", syoboiUserAgent)

	resp, err := h.client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var delay time.Duration
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
			delay = syoboiRetryDelay(resp.Header.Get("Retry-After"))
		}
		return nil, nil, &syoboiStatusError{status: resp.StatusCode, retryAfter: delay}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, syoboiResponseLimit+1))
	if err != nil {
		return nil, nil, err
	}
	if len(body) > syoboiResponseLimit {
		return nil, nil, errSyoboiResponseTooLarge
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
