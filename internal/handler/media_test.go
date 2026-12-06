package handler

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestMediaRoutesRequireDistinctCredentials(t *testing.T) {
	t.Setenv("MEDIA_DELETE_TOKEN", "delete-test-token")
	t.Setenv("MEDIA_UPLOAD_TOKEN", "upload-test-token")
	router := chi.NewRouter()
	RegisterMediaRoutes(router, &sql.DB{})
	for _, test := range []struct {
		method, route, wrongToken string
	}{
		{http.MethodPost, "/media/deletions", "upload-test-token"},
		{http.MethodGet, "/media/deletions/1", "upload-test-token"},
		{http.MethodPost, "/media/deletions/1/retry", "upload-test-token"},
		{http.MethodPost, "/media/audits", "upload-test-token"},
		{http.MethodGet, "/media/audits/latest", "upload-test-token"},
		{http.MethodGet, "/media/audits/1", "upload-test-token"},
		{http.MethodGet, "/media/audits/1/findings", "upload-test-token"},
		{http.MethodPost, "/media/uploads/reserve", "delete-test-token"},
		{http.MethodPost, "/media/uploads/release", "delete-test-token"},
	} {
		request := httptest.NewRequest(test.method, test.route, strings.NewReader("{}"))
		request.Header.Set("Authorization", "Bearer "+test.wrongToken)
		result := httptest.NewRecorder()
		router.ServeHTTP(result, request)
		if result.Code != http.StatusUnauthorized {
			t.Errorf("%s %s: got %d, want 401", test.method, test.route, result.Code)
		}
	}
}
