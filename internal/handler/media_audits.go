package handler

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/clustlight/animatrix-api/internal/media"
	"github.com/go-chi/chi/v5"
)

func registerMediaAudits(admin chi.Router, store *media.Store) {
	admin.Post("/media/audits", func(w http.ResponseWriter, r *http.Request) {
		job, err := store.QueueAudit(r.Context())
		writeMediaJSON(w, job, err, http.StatusAccepted)
	})
	admin.Get("/media/audits/latest", func(w http.ResponseWriter, r *http.Request) {
		job, err := store.LatestAudit(r.Context())
		writeMediaJSON(w, job, err, http.StatusOK)
	})
	admin.Get("/media/audits/{job_id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := mediaJobID(w, r)
		if !ok {
			return
		}
		job, err := store.AuditJob(r.Context(), id)
		writeMediaJSON(w, job, err, http.StatusOK)
	})
	admin.Get("/media/audits/{job_id}/findings", func(w http.ResponseWriter, r *http.Request) {
		id, ok := mediaJobID(w, r)
		if !ok {
			return
		}
		query := r.URL.Query()
		page := 1
		if value := query.Get("page"); value != "" {
			var err error
			page, err = strconv.Atoi(value)
			if err != nil || page < 1 {
				writeMediaError(w, media.ErrInvalid)
				return
			}
		}
		findings, err := store.AuditFindings(r.Context(), id, query.Get("filter"), strings.TrimSpace(query.Get("q")), page)
		writeMediaJSON(w, findings, err, http.StatusOK)
	})
}
