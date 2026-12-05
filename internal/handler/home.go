package handler

import (
	"encoding/json"
	"log"
	"net/http"
	"time"

	"github.com/clustlight/animatrix-api/ent"
	"github.com/clustlight/animatrix-api/internal/controller"
)

func HomeHandler(client *ent.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := controller.GetHome(r.Context(), client, time.Now())
		if err != nil {
			log.Printf("get home: %v", err)
			http.Error(w, "failed to load home", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(data)
	}
}
