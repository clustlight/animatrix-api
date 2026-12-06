package internal

import (
	"database/sql"
	"net/http"

	"github.com/clustlight/animatrix-api/ent"
	"github.com/clustlight/animatrix-api/internal/handler"
	"github.com/clustlight/animatrix-api/internal/search"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/cors"
)

func NewRouter(client *ent.Client, index *search.Index, db *sql.DB, syoboi http.Handler, catalogHandlers ...http.Handler) *chi.Mux {
	r := chi.NewRouter()

	r.Use(cors.Handler(cors.Options{
		AllowedOrigins:   []string{"*"},
		AllowedMethods:   []string{"GET", "POST", "PATCH", "DELETE"},
		AllowedHeaders:   []string{"Accept", "Authorization", "Content-Type", "X-CSRF-Token"},
		ExposedHeaders:   []string{"Link", "Retry-After"},
		AllowCredentials: false,
		MaxAge:           300,
	}))

	r.Route("/v1", func(api chi.Router) {
		handler.RegisterMediaRoutes(api, db)
		api.Get("/home", handler.HomeHandler(client))

		api.Get("/series", handler.GetAllSeries(client))
		api.Post("/series", handler.CreateSeries(client))
		api.Get("/series/{series_id}", handler.GetSeriesDetail(client))
		api.Patch("/series/{series_id}", handler.UpdateSeries(client))
		api.Delete("/series/{series_id}", handler.DeleteSeries(client))

		api.Post("/series/bulk", handler.BulkCreateSeriesHandler(client))

		api.Get("/series/recent", handler.GetRecentlyUpdatedSeriesHandler(client))

		api.Get("/season", handler.GetAllSeasons(client))
		api.Post("/season", handler.CreateSeason(client))
		api.Get("/season/{season_id}", handler.GetSeasonDetail(client))
		api.Patch("/season/{season_id}", handler.UpdateSeason(client))
		api.Delete("/season/{season_id}", handler.DeleteSeason(client))

		api.Post("/season/bulk", handler.BulkCreateSeasonHandler(client))

		api.Get("/episode", handler.GetAllEpisodes(client))
		api.Post("/episode", handler.CreateEpisode(client))
		api.Get("/episode/{episode_id}", handler.GetEpisodeDetail(client))
		api.Patch("/episode/{episode_id}", handler.UpdateEpisode(client))
		api.Delete("/episode/{episode_id}", handler.DeleteEpisode(client))

		api.Post("/episode/bulk", handler.BulkCreateEpisodeHandler(client))

		api.Get("/search", handler.SearchHandler(client, index))
		api.Get("/search/status", handler.SearchStatusHandler(db, index))
		api.Get("/search/suggestions", handler.SearchSuggestionsHandler(client, index))
		api.Mount("/syoboi", syoboi)
		if len(catalogHandlers) != 0 {
			api.Mount("/catalog", catalogHandlers[0])
		}
	})
	return r
}
