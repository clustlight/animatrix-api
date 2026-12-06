package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/clustlight/animatrix-api/internal"
	"github.com/clustlight/animatrix-api/internal/catalog"
	"github.com/clustlight/animatrix-api/internal/handler"
	"github.com/clustlight/animatrix-api/internal/media"
	"github.com/clustlight/animatrix-api/internal/search"
	"github.com/clustlight/animatrix-api/internal/utils"
)

func main() {
	client, db := utils.NewDBClient()
	defer client.Close()

	deleteToken, uploadToken := os.Getenv("MEDIA_DELETE_TOKEN"), os.Getenv("MEDIA_UPLOAD_TOKEN")
	if deleteToken != "" || uploadToken != "" {
		if deleteToken == "" || uploadToken == "" || deleteToken == uploadToken {
			log.Fatal("MEDIA_DELETE_TOKEN and MEDIA_UPLOAD_TOKEN must both be set and distinct")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := media.Install(ctx, db)
		cancel()
		if err != nil {
			log.Fatalf("install media deletion queue: %v", err)
		}
	}

	store, err := catalog.Open(context.Background(), db)
	if err != nil {
		log.Fatalf("install catalog schema: %v", err)
	}
	wikimedia := catalog.NewWikimedia()
	go store.RunProfileRefresh(context.Background(), wikimedia)

	var index *search.Index
	if endpoint := os.Getenv("OPENSEARCH_URL"); endpoint != "" {
		var err error
		index, err = search.NewIndex(endpoint, os.Getenv("OPENSEARCH_INDEX"), os.Getenv("OPENSEARCH_USERNAME"), os.Getenv("OPENSEARCH_PASSWORD"))
		if err != nil {
			log.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err = search.InstallQueue(ctx, db)
		cancel()
		if err != nil {
			log.Fatalf("install search queue: %v", err)
		}
		go index.Run(context.Background(), db)
	}

	syoboi, err := handler.NewSyoboiRouter(context.Background(), db)
	if err != nil {
		log.Fatal(err)
	}
	log.Println("server started at :8080")
	log.Fatal(http.ListenAndServe(":8080", internal.NewRouter(client, index, db, syoboi, handler.NewCatalogRouter(store, client, index, wikimedia))))
}
