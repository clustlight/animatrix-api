package handler

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/clustlight/animatrix-api/internal/media"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

func RegisterMediaRoutes(router chi.Router, db *sql.DB) {
	if db == nil {
		return
	}
	store := media.NewStore(db)
	deleteToken, uploadToken := os.Getenv("MEDIA_DELETE_TOKEN"), os.Getenv("MEDIA_UPLOAD_TOKEN")
	// Require upload coordination whenever full deletion is exposed.
	if deleteToken == "" || uploadToken == "" {
		return
	}

	router.With(mediaBearer(deleteToken)).Post("/media/deletions", func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Kind       string `json:"kind"`
			ResourceID string `json:"resource_id"`
		}
		if !readMediaJSON(w, r, &input) {
			return
		}
		job, err := store.Enqueue(r.Context(), input.Kind, input.ResourceID)
		writeMediaJSON(w, job, err, http.StatusAccepted)
	})
	admin := router.With(mediaBearer(deleteToken))
	registerMediaAudits(admin, store)
	admin.Get("/media/deletions/{job_id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := mediaJobID(w, r)
		if !ok {
			return
		}
		job, err := store.Get(r.Context(), id)
		writeMediaJSON(w, job, err, http.StatusOK)
	})
	admin.Post("/media/deletions/{job_id}/retry", func(w http.ResponseWriter, r *http.Request) {
		id, ok := mediaJobID(w, r)
		if !ok {
			return
		}
		job, err := store.Retry(r.Context(), id)
		writeMediaJSON(w, job, err, http.StatusAccepted)
	})
	router.With(mediaBearer(uploadToken)).Route("/media/uploads", func(uploads chi.Router) {
		uploads.Post("/reserve", mediaUpload(store.ReserveUpload))
		uploads.Post("/release", mediaUpload(store.ReleaseUpload))
	})
}

func mediaBearer(token string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			value, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok || subtle.ConstantTimeCompare([]byte(value), []byte(token)) != 1 {
				w.Header().Set("WWW-Authenticate", "Bearer")
				http.Error(w, "Media authorization required", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func mediaUpload(update func(ctx context.Context, kind, id, token string) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Kind          string `json:"kind"`
			ResourceID    string `json:"resource_id"`
			ReservationID string `json:"reservation_id"`
		}
		if !readMediaJSON(w, r, &input) {
			return
		}
		token, err := uuid.Parse(input.ReservationID)
		if err != nil || token == uuid.Nil {
			http.Error(w, "Invalid upload reservation ID", http.StatusBadRequest)
			return
		}
		if err := update(r.Context(), input.Kind, input.ResourceID, token.String()); err != nil {
			writeMediaError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func mediaJobID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(chi.URLParam(r, "job_id"), 10, 64)
	if err != nil || id < 1 {
		http.Error(w, "Invalid media job ID", http.StatusBadRequest)
		return 0, false
	}
	return id, true
}

func readMediaJSON(w http.ResponseWriter, r *http.Request, input any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(input); err != nil {
		http.Error(w, "Invalid media request", http.StatusBadRequest)
		return false
	}
	return true
}

func writeMediaJSON(w http.ResponseWriter, data any, err error, status int) {
	if err != nil {
		writeMediaError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}

func writeMediaError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, media.ErrInvalid):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, sql.ErrNoRows):
		http.Error(w, "Media resource or job not found", http.StatusNotFound)
	case errors.Is(err, media.ErrHasSeasons), errors.Is(err, media.ErrBusy), errors.Is(err, media.ErrAuditIncomplete):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		log.Printf("media request: %v", err)
		http.Error(w, "Media request failed", http.StatusInternalServerError)
	}
}
