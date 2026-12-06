package handler

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSyoboiBatchedPrograms(t *testing.T) {
	calls := 0
	client := &http.Client{Transport: syoboiTransportFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		q := r.URL.Query()
		if q.Get("Command") != "ProgLookup" || q.Get("TID") != "2032" || q.Get("Count") != "1,2,3" || q.Get("JOIN") != "SubTitles" {
			t.Fatalf("unexpected request: %s", r.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`
<ProgLookupResponse><Result><Code>200</Code></Result><ProgItems>
  <ProgItem id="60"><TID>2032</TID><Count>1</Count><StTime>2026-06-01 22:00:00</StTime><SubTitle>再放送</SubTitle></ProgItem>
  <ProgItem id="30"><TID>2032</TID><Count>1</Count><StTime>2026-05-31 23:59:00</StTime><Deleted>1</Deleted></ProgItem>
  <ProgItem id="40"><TID>2032</TID><Count>1</Count><StTime>2026-06-01 00:30:00</StTime><ProgComment>コメント</ProgComment><SubTitle>他の題名</SubTitle></ProgItem>
  <ProgItem id="50"><TID>2032</TID><Count>2</Count><StTime>2026-06-08 00:30:00</StTime><STSubTitle>共通の副題</STSubTitle></ProgItem>
  <ProgItem id="10"><TID>9999</TID><Count>3</Count><StTime>2026-06-08 00:30:00</StTime></ProgItem>
</ProgItems></ProgLookupResponse>`))}, nil
	})}
	router := newSyoboiHandler(client).routes()
	for _, counts := range []string{"3,2,1,2", "1,2,3"} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/titles/2032/programs?counts="+counts, nil))
		const want = `{"1":{"timestamp":"2026-05-31T15:30:00Z","description":"コメント"},"2":{"timestamp":"2026-06-07T15:30:00Z","description":"共通の副題"}}`
		if response.Code != http.StatusOK || response.Body.String() != want {
			t.Fatalf("unexpected response: %d %s", response.Code, response.Body)
		}
	}
	for _, counts := range []string{"", "0,1", "1,,2", strings.Repeat("1,", 48) + "1"} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/titles/2032/programs?counts="+counts, nil))
		if response.Code != http.StatusBadRequest {
			t.Fatalf("expected invalid input for %q, got %d", counts, response.Code)
		}
	}
	if calls != 1 {
		t.Fatalf("expected one request with a canonical order, got %d", calls)
	}
}

func TestSyoboiProgramBatchSplitsAtResponseLimit(t *testing.T) {
	var queries []string
	client := &http.Client{Transport: syoboiTransportFunc(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query().Get("Count")
		queries = append(queries, q)
		items := strings.Repeat("<ProgItem/>", 5000)
		if q != "1,2" {
			items = fmt.Sprintf("<ProgItem id=%q><TID>2032</TID><Count>%s</Count><StTime>2026-06-01 00:30:00</StTime></ProgItem>", q, q)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("<ProgLookupResponse><ProgItems>" + items + "</ProgItems></ProgLookupResponse>"))}, nil
	})}
	response := httptest.NewRecorder()
	newSyoboiHandler(client).routes().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/titles/2032/programs?counts=1,2", nil))
	if response.Code != http.StatusOK || strings.Join(queries, "/") != "1,2/1/2" || !strings.Contains(response.Body.String(), `,"2":`) {
		t.Fatalf("expected both smaller responses, got queries=%v status=%d body=%s", queries, response.Code, response.Body)
	}
}
