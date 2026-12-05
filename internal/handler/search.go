package handler

import (
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/clustlight/animatrix-api/ent"
	"github.com/clustlight/animatrix-api/internal/controller"
	"github.com/clustlight/animatrix-api/internal/search"
	"github.com/clustlight/animatrix-api/internal/types"
)

func SearchStatusHandler(db *sql.DB, index *search.Index) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		status := index.Status(r.Context(), db)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(status)
	}
}

func searchQuery(w http.ResponseWriter, r *http.Request) (string, bool) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if query == "" {
		http.Error(w, "query parameter 'q' is required", http.StatusBadRequest)
		return "", false
	}
	if !utf8.ValidString(query) || utf8.RuneCountInString(query) > 512 {
		http.Error(w, "query must be valid UTF-8 and at most 512 characters", http.StatusBadRequest)
		return "", false
	}
	return query, true
}

func SearchHandler(client *ent.Client, index *search.Index) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		query, ok := searchQuery(w, r)
		if !ok {
			return
		}
		ctx := r.Context()
		var result []types.SeriesResponse
		var err error
		if index == nil {
			result, err = controller.SearchSeries(ctx, client, query)
		} else {
			ids, searchErr := index.SeriesIDs(ctx, query)
			if searchErr != nil {
				log.Printf("search request failed: %v", searchErr)
				http.Error(w, "search is temporarily unavailable", http.StatusServiceUnavailable)
				return
			}
			result, err = controller.SearchSeriesByID(ctx, client, ids)
		}
		if err != nil {
			log.Printf("load search results: %v", err)
			http.Error(w, "could not load search results", http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(result)
	}
}

func SearchSuggestionsHandler(client *ent.Client, index *search.Index) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		query, ok := searchQuery(w, r)
		if !ok {
			return
		}
		if index == nil {
			http.Error(w, "search suggestions are unavailable", http.StatusServiceUnavailable)
			return
		}
		hits, err := index.Suggestions(r.Context(), query)
		if err != nil {
			log.Printf("search suggestions request failed: %v", err)
			http.Error(w, "search suggestions are temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		result, err := controller.SearchSuggestions(r.Context(), client, hits)
		if err != nil {
			log.Printf("load search suggestions: %v", err)
			http.Error(w, "could not load search suggestions", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(result)
	}
}
