package handler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/clustlight/animatrix-api/ent"
	"github.com/clustlight/animatrix-api/internal/catalog"
	"github.com/clustlight/animatrix-api/internal/controller"
	"github.com/clustlight/animatrix-api/internal/search"
	"github.com/go-chi/chi/v5"
)

func NewCatalogRouter(store *catalog.Store, client *ent.Client, index *search.Index, source *catalog.Wikimedia) http.Handler {
	router := chi.NewRouter()
	router.Get("/", func(w http.ResponseWriter, r *http.Request) {
		f, err := catalogFilter(r.URL.Query())
		if err != nil {
			writeCatalog(w, nil, err)
			return
		}
		result, err := store.Find(r.Context(), f, index, func(ctx context.Context, q string) ([]string, error) {
			rows, err := controller.SearchSeries(ctx, client, q)
			ids := make([]string, 0, len(rows))
			for _, row := range rows {
				ids = append(ids, row.SeriesID)
			}
			return ids, err
		})
		writeCatalog(w, result, err)
	})
	router.Get("/facets", func(w http.ResponseWriter, r *http.Request) {
		items, err := store.Facets(r.Context())
		writeCatalog(w, items, err)
	})
	router.Get("/people", findCatalogPeople(store.FindPeople))
	router.Get("/studios", findCatalogPeople(store.FindStudios))
	router.Get("/staff", findCatalogPeople(store.FindStaff))
	// Previously published studio links use the people detail endpoints.
	router.Get("/people/{id}", getCatalogPerson(store.Person))
	router.Patch("/people/{id}", patchCatalogPerson(store.UpdatePerson))
	router.Get("/studios/{id}", getCatalogPerson(store.Studio))
	router.Patch("/studios/{id}", patchCatalogPerson(store.UpdateStudio))
	router.Mount("/people/{id}/profile", catalogProfileRouter(store, source, store.Person))
	router.Mount("/studios/{id}/profile", catalogProfileRouter(store, source, store.Studio))
	router.Get("/seasons/{id}", func(w http.ResponseWriter, r *http.Request) {
		data, err := store.Get(r.Context(), chi.URLParam(r, "id"))
		writeCatalog(w, data, err)
	})
	router.Patch("/seasons/{id}", func(w http.ResponseWriter, r *http.Request) {
		var changes catalog.Changes
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&changes); err != nil {
			writeCatalog(w, nil, catalog.ErrInvalid)
			return
		}
		data, err := store.Update(r.Context(), chi.URLParam(r, "id"), changes)
		writeCatalog(w, data, err)
	})
	router.Post("/seasons/{id}/import", func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			TID      int64 `json:"tid"`
			Category int   `json:"category"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&input); err != nil || input.TID < 0 {
			writeCatalog(w, nil, catalog.ErrInvalid)
			return
		}
		data, err := store.ImportSeason(r.Context(), chi.URLParam(r, "id"), input.TID, input.Category)
		writeCatalog(w, data, err)
	})
	return router
}

func findCatalogPeople(find func(context.Context, string) ([]catalog.Person, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := strings.TrimSpace(r.URL.Query().Get("q"))
		if !utf8.ValidString(q) || utf8.RuneCountInString(q) > 240 {
			writeCatalog(w, nil, catalog.ErrInvalid)
			return
		}
		items, err := find(r.Context(), q)
		writeCatalog(w, items, err)
	}
}

func getCatalogPerson(get func(context.Context, int64) (catalog.Person, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
		if err != nil || id <= 0 {
			writeCatalog(w, nil, catalog.ErrInvalid)
			return
		}
		person, err := get(r.Context(), id)
		writeCatalog(w, person, err)
	}
}

func patchCatalogPerson(update func(context.Context, int64, string, []string) (catalog.Person, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
		var input struct {
			Reading string   `json:"reading"`
			Aliases []string `json:"aliases"`
		}
		if err != nil || id <= 0 || json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&input) != nil {
			writeCatalog(w, nil, catalog.ErrInvalid)
			return
		}
		person, err := update(r.Context(), id, input.Reading, input.Aliases)
		writeCatalog(w, person, err)
	}
}

func parseCatalogIDs(values []string) ([]int64, error) {
	result := make([]int64, 0, len(values))
	for _, value := range values {
		id, err := strconv.ParseInt(value, 10, 64)
		if err != nil || id <= 0 {
			return nil, catalog.ErrInvalid
		}
		if !slices.Contains(result, id) {
			result = append(result, id)
		}
	}
	return result, nil
}

func catalogFilter(query url.Values) (catalog.Filter, error) {
	f := catalog.Filter{
		Format: query.Get("format"), Source: query.Get("source"),
		Role: strings.TrimSpace(query.Get("role")), Keyword: strings.TrimSpace(query.Get("q")),
		SeriesView: query.Get("view") != "season", Descending: query.Get("sort") == "title_desc",
	}
	if !catalog.ValidFormat(f.Format) || !catalog.ValidSource(f.Source) ||
		!utf8.ValidString(f.Keyword) || utf8.RuneCountInString(f.Keyword) > 512 ||
		!utf8.ValidString(f.Role) || utf8.RuneCountInString(f.Role) > 240 {
		return f, catalog.ErrInvalid
	}
	var err error
	if f.Genres, err = parseCatalogIDs(query["genre"]); err != nil {
		return f, err
	}
	if f.Tags, err = parseCatalogIDs(query["tag"]); err != nil {
		return f, err
	}
	if person := query.Get("person"); person != "" {
		if f.Person, err = strconv.ParseInt(person, 10, 64); err != nil || f.Person <= 0 {
			return f, catalog.ErrInvalid
		}
	}
	if year := query.Get("year"); year != "" {
		if f.Year, err = strconv.Atoi(year); err != nil || f.Year < 1000 || f.Year > 9999 {
			return f, catalog.ErrInvalid
		}
	}
	switch q := query.Get("quarter"); q {
	case "":
	case "unknown":
		f.UnknownMonth = true
	case "1q", "2q", "3q", "4q":
		f.Quarter = int(q[0] - '0')
	default:
		return f, catalog.ErrInvalid
	}
	switch query.Get("tid") {
	case "":
	case "missing":
		f.MissingTID = true
	default:
		return f, catalog.ErrInvalid
	}
	if offset := query.Get("offset"); offset != "" {
		if f.Offset, err = strconv.Atoi(offset); err != nil || f.Offset < 0 {
			return f, catalog.ErrInvalid
		}
	}
	return f, nil
}

func writeCatalog(w http.ResponseWriter, data any, err error) {
	switch {
	case err == nil:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(data)
	case errors.Is(err, sql.ErrNoRows):
		http.Error(w, "catalog item not found", http.StatusNotFound)
	case errors.Is(err, catalog.ErrInvalid):
		http.Error(w, "invalid catalog request", http.StatusBadRequest)
	case errors.Is(err, catalog.ErrSearchUnavailable):
		log.Printf("catalog search: %v", err)
		http.Error(w, "search is temporarily unavailable", http.StatusServiceUnavailable)
	default:
		log.Printf("catalog: %v", err)
		http.Error(w, "catalog request failed", http.StatusInternalServerError)
	}
}
