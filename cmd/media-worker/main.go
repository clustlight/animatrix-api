package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/url"
	"os"
	"os/signal"
	"syscall"

	"github.com/clustlight/animatrix-api/internal/media"
	"github.com/clustlight/animatrix-api/internal/utils"
	"github.com/joho/godotenv"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

func main() {
	audit, err := parseAudit(os.Args[1:])
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	_ = godotenv.Load()
	db, err := utils.OpenDB()
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	endpoint, err := url.Parse(os.Getenv("MEDIA_STORAGE_ENDPOINT"))
	if err != nil || endpoint.Host == "" || (endpoint.Scheme != "http" && endpoint.Scheme != "https") ||
		(endpoint.Path != "" && endpoint.Path != "/") || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		log.Fatal("MEDIA_STORAGE_ENDPOINT must be the MinIO HTTP(S) endpoint")
	}
	key, secret, bucket := os.Getenv("MEDIA_STORAGE_ACCESS_KEY"), os.Getenv("MEDIA_STORAGE_SECRET_KEY"), os.Getenv("MEDIA_STORAGE_BUCKET")
	if key == "" || secret == "" || bucket == "" {
		log.Fatal("MEDIA_STORAGE_ACCESS_KEY, MEDIA_STORAGE_SECRET_KEY and MEDIA_STORAGE_BUCKET are required")
	}
	client, err := minio.New(endpoint.Host, &minio.Options{
		Creds:        credentials.NewStaticV4(key, secret, ""),
		Secure:       endpoint.Scheme == "https",
		BucketLookup: minio.BucketLookupPath,
		Region:       os.Getenv("MEDIA_STORAGE_REGION"),
	})
	if err != nil {
		log.Fatal(err)
	}
	store := media.NewStore(db)
	storage := media.MinIO{Client: client, Bucket: bucket}
	if audit != nil {
		if err := audit.run(ctx, store, storage); err != nil {
			log.Fatal(err)
		}
		return
	}
	auditDone := make(chan struct{})
	go func() {
		defer close(auditDone)
		store.RunAudits(ctx, storage)
	}()
	store.Run(ctx, storage)
	<-auditDone
}
