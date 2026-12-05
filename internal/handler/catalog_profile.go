package handler

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/clustlight/animatrix-api/internal/catalog"
	"github.com/go-chi/chi/v5"
)

func catalogProfileRouter(store *catalog.Store, source *catalog.Wikimedia, subject func(context.Context, int64) (catalog.Person, error)) http.Handler {
	router := chi.NewRouter()
	type operation func(http.ResponseWriter, *http.Request, catalog.Person)
	route := func(operation operation) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
			if err != nil || id <= 0 {
				writeCatalog(w, nil, catalog.ErrInvalid)
				return
			}
			person, err := subject(r.Context(), id)
			if err != nil {
				writeCatalog(w, nil, err)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			operation(w, r, person)
		}
	}
	router.Get("/", route(func(w http.ResponseWriter, r *http.Request, person catalog.Person) {
		profile, err := store.Profile(r.Context(), person.ID)
		writeCatalog(w, profile, err)
	}))
	router.Patch("/", route(func(w http.ResponseWriter, r *http.Request, person catalog.Person) {
		var changes catalog.ProfileChanges
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&changes) != nil {
			writeCatalog(w, nil, catalog.ErrInvalid)
			return
		}
		profile, err := store.UpdateProfile(r.Context(), person.ID, changes)
		writeCatalog(w, profile, err)
	}))
	router.Get("/candidates", route(func(w http.ResponseWriter, r *http.Request, person catalog.Person) {
		name := strings.TrimSpace(r.URL.Query().Get("q"))
		if name == "" {
			name = person.Name
		}
		if !utf8.ValidString(name) || utf8.RuneCountInString(name) > 240 {
			writeCatalog(w, nil, catalog.ErrInvalid)
			return
		}
		works, err := store.ProfileWorks(r.Context(), person.ID)
		if err != nil {
			writeCatalog(w, nil, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
		defer cancel()
		candidates, err := source.Search(ctx, name)
		if err != nil {
			log.Printf("find Wikidata candidates: %v", err)
			http.Error(w, "Wikidata is temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		writeCatalog(w, struct {
			Candidates []catalog.WikidataCandidate `json:"candidates"`
			Works      []string                    `json:"works"`
		}{candidates, works}, nil)
	}))
	router.Post("/refresh", route(func(w http.ResponseWriter, r *http.Request, person catalog.Person) {
		profile, err := store.QueueProfileRefresh(r.Context(), person.ID)
		writeCatalog(w, profile, err)
	}))
	router.Post("/image", route(func(w http.ResponseWriter, r *http.Request, person catalog.Person) {
		var approval catalog.ProfileImageApproval
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&approval) != nil {
			writeCatalog(w, nil, catalog.ErrInvalid)
			return
		}
		profile, err := store.ApproveProfileImage(r.Context(), person.ID, approval)
		writeCatalog(w, profile, err)
	}))
	router.Delete("/image", route(func(w http.ResponseWriter, r *http.Request, person catalog.Person) {
		profile, err := store.UnpublishProfileImage(r.Context(), person.ID)
		writeCatalog(w, profile, err)
	}))
	return router
}
