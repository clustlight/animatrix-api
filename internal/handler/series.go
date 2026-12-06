package handler

import (
	"encoding/json"
	"net/http"

	"github.com/clustlight/animatrix-api/ent"
	"github.com/clustlight/animatrix-api/internal/controller"
	"github.com/clustlight/animatrix-api/internal/media"
	"github.com/clustlight/animatrix-api/internal/types"

	"github.com/go-chi/chi/v5"
)

func GetAllSeries(client *ent.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		series, err := controller.GetAllSeries(ctx, client)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(series)
	}
}

func GetSeriesDetail(client *ent.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		seriesID := chi.URLParam(r, "series_id")
		ctx := r.Context()

		series, err := controller.GetSeries(ctx, client, seriesID)
		if err != nil {
			switch err.(type) {
			case *ent.NotFoundError:
				http.Error(w, "Series not found", http.StatusNotFound)
			default:
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(series)
	}
}

func CreateSeries(client *ent.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {

		var seriesData types.CreateSeriesRequest
		if err := json.NewDecoder(r.Body).Decode(&seriesData); err != nil {
			http.Error(w, "Invalid request payload", http.StatusBadRequest)
			return
		}

		if err := seriesData.ValidateRequired(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		ctx := r.Context()
		newSeries, err := controller.CreateSeries(ctx, client, &seriesData)
		if err != nil {
			if media.IsDeletionPending(err) {
				http.Error(w, "Media deletion is pending", http.StatusConflict)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(newSeries)
	}
}

func UpdateSeries(client *ent.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		seriesID := chi.URLParam(r, "series_id")
		var seriesData types.UpdateSeriesRequest
		if err := json.NewDecoder(r.Body).Decode(&seriesData); err != nil {
			http.Error(w, "Invalid request payload", http.StatusBadRequest)
			return
		}

		ctx := r.Context()
		updatedSeries, err := controller.UpdateSeries(ctx, client, seriesID, &seriesData)
		if err != nil {
			switch err.(type) {
			case *ent.NotFoundError:
				http.Error(w, "Series not found", http.StatusNotFound)
			default:
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
			return
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(updatedSeries)
	}
}

func BulkCreateSeriesHandler(client *ent.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var seriesList []types.CreateSeriesRequest
		if err := json.NewDecoder(r.Body).Decode(&seriesList); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		newSeriesList, err := controller.BulkCreateSeries(r.Context(), client, seriesList)
		if err != nil {
			if media.IsDeletionPending(err) {
				http.Error(w, "Media deletion is pending", http.StatusConflict)
				return
			}
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(newSeriesList)
	}
}

func GetRecentlyUpdatedSeriesHandler(client *ent.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		series, err := controller.GetRecentlyUpdatedSeries(ctx, client)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(series)
	}
}

func DeleteSeries(client *ent.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		seriesID := chi.URLParam(r, "series_id")
		if seriesID == "" {
			http.Error(w, "series_id required", http.StatusBadRequest)
			return
		}
		if err := controller.DeleteSeries(r.Context(), client, seriesID); err != nil {
			switch {
			case err == controller.ErrHasChildren:
				http.Error(w, "Series has seasons; cannot delete", http.StatusConflict)
			default:
				if _, ok := err.(*ent.NotFoundError); ok {
					http.Error(w, "Series not found", http.StatusNotFound)
				} else {
					http.Error(w, err.Error(), http.StatusInternalServerError)
				}
			}
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
