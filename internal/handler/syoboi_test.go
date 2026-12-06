package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type syoboiTransportFunc func(*http.Request) (*http.Response, error)

func (f syoboiTransportFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestSyoboiRoutes(t *testing.T) {
	tests := []struct {
		path, query string
		upstream    string
		want        string
	}{
		{
			path:     "/titles?q=%E9%AC%BC%E6%BB%85%20%26%20test&callback=ignored",
			query:    "Limit=30&Req=TitleSearch&Search=%E9%AC%BC%E6%BB%85+%26+test",
			upstream: `{"Titles":{"2032":{"Title":"テスト"}},"Programs":null}`,
			want:     `{"Titles":{"2032":{"Title":"テスト"}}}`,
		},
		{
			path: "/titles/99999", query: "Req=TitleFull&TID=99999",
			upstream: `{"Titles":null}`, want: `{"Titles":null}`,
		},
		{
			path: "/titles/2032/programs?count=1", query: "Count=1&Req=ProgramByCount%2CSubTitles&TID=2032",
			upstream: `{"Programs":{"174542":{"Count":"1","StTime":"1286468700"}},"SubTitles":{"2032":{"1":"虚夢/LOST"}}}`,
			want:     `{"Programs":{"174542":{"Count":"1","StTime":"1286468700"}},"SubTitles":{"2032":{"1":"虚夢/LOST"}}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: syoboiTransportFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Method != http.MethodGet || r.URL.String() != syoboiEndpoint+"?"+tt.query || r.Header.Get("Origin") != "" {
					t.Fatalf("unexpected upstream request: %s %s (Origin %q)", r.Method, r.URL, r.Header.Get("Origin"))
				}
				const expectedAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) " +
					"Chrome/158.0.0.0 Safari/537.36"
				if agent := r.UserAgent(); agent != expectedAgent {
					t.Fatalf("unexpected upstream User-Agent: %q", agent)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(tt.upstream))}, nil
			})}
			router := newSyoboiHandler(client).routes()
			for range 2 {
				request := httptest.NewRequest(http.MethodGet, tt.path, nil)
				request.Header.Set("Origin", "https://frontend.example")
				response := httptest.NewRecorder()
				router.ServeHTTP(response, request)
				if response.Code != http.StatusOK || response.Body.String() != tt.want {
					t.Fatalf("unexpected response: %d %s", response.Code, response.Body)
				}
			}
			if calls != 1 {
				t.Fatalf("expected one upstream request, got %d", calls)
			}
		})
	}
}

func TestSyoboiRequestErrors(t *testing.T) {
	tests := []struct {
		name, path string
		upstream   *http.Response
		err        error
		want       int
	}{
		{name: "missing query", path: "/titles", want: http.StatusBadRequest},
		{name: "invalid TID", path: "/titles/0", want: http.StatusBadRequest},
		{name: "invalid count", path: "/titles/2032/programs?count=1,2", want: http.StatusBadRequest},
		{name: "HTTP error", path: "/titles?q=test", upstream: &http.Response{StatusCode: http.StatusInternalServerError}, want: http.StatusBadGateway},
		{name: "upstream unavailable", path: "/titles?q=test", upstream: &http.Response{StatusCode: http.StatusServiceUnavailable}, want: http.StatusServiceUnavailable},
		{name: "upstream timeout", path: "/titles?q=test", upstream: &http.Response{StatusCode: http.StatusGatewayTimeout}, want: http.StatusGatewayTimeout},
		{name: "non-JSON", path: "/titles?q=test", upstream: &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("<html>unavailable</html>"))}, want: http.StatusBadGateway},
		{name: "timeout", path: "/titles?q=test", err: context.DeadlineExceeded, want: http.StatusGatewayTimeout},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &http.Client{Transport: syoboiTransportFunc(func(*http.Request) (*http.Response, error) {
				if tt.want == http.StatusBadRequest {
					t.Fatal("invalid parameters reached the upstream API")
				}
				return tt.upstream, tt.err
			})}
			response := httptest.NewRecorder()
			newSyoboiHandler(client).routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, tt.path, nil))
			if response.Code != tt.want {
				t.Fatalf("got status %d, want %d", response.Code, tt.want)
			}
		})
	}
}

func TestSyoboiRateLimitRepliesDuringCooldown(t *testing.T) {
	calls := 0
	client := &http.Client{Transport: syoboiTransportFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{"Retry-After": {"7200"}},
			Body:       http.NoBody,
		}, nil
	})}
	router := newSyoboiHandler(client).routes()
	for _, path := range []string{"/titles?q=first", "/titles/2032", "/titles/2032/programs?count=1"} {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx))
		cancel()
		if response.Code != http.StatusTooManyRequests || response.Header().Get("Retry-After") != "7200" {
			t.Fatalf("%s returned HTTP %d, retry after %q", path, response.Code, response.Header().Get("Retry-After"))
		}
	}
	if calls != 1 {
		t.Fatalf("upstream calls during cooldown = %d, want one", calls)
	}
}
