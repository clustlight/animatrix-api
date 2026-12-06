package media

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"testing"
	"time"
)

type removeFunc func(context.Context, []string) error

func (f removeFunc) Remove(ctx context.Context, keys []string) error { return f(ctx, keys) }

func openMediaTestDB(t *testing.T, ctx context.Context) *sql.DB {
	t.Helper()
	dsn := os.Getenv("ANIMATRIX_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set ANIMATRIX_TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	open := func(dsn string) *sql.DB {
		db, err := sql.Open("postgres", dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	admin := open(dsn)
	schemaName := "test_media_" + strconv.FormatInt(time.Now().UnixNano(), 10)
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schemaName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Exec("DROP SCHEMA " + schemaName + " CASCADE") })
	endpoint, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	query := endpoint.Query()
	query.Set("search_path", schemaName)
	endpoint.RawQuery = query.Encode()
	return open(endpoint.String())
}

func TestMediaDeletionWithUploadReservation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	db := openMediaTestDB(t, ctx)
	if _, err := db.ExecContext(ctx, `CREATE TABLE series (id bigint GENERATED ALWAYS AS IDENTITY, series_id text UNIQUE);
		CREATE TABLE seasons (series_seasons bigint);
		CREATE TABLE episodes (id bigint GENERATED ALWAYS AS IDENTITY, episode_id text UNIQUE)`); err != nil {
		t.Fatal(err)
	}
	if err := Install(ctx, db); err != nil {
		t.Fatal(err)
	}
	store := NewStore(db)
	const id = "26-abm_s1_p1"
	const token = "6cd9d5be-c52f-4d22-9e1e-708ef604cc97"
	insert := func() error {
		_, err := db.ExecContext(ctx, "INSERT INTO episodes(episode_id) VALUES ($1)", id)
		return err
	}
	if err := store.ReserveUpload(ctx, "episode", id, token); err != nil {
		t.Fatal(err)
	}
	if err := insert(); err != nil {
		t.Fatal(err)
	}
	job, err := store.Enqueue(ctx, "episode", id)
	if err != nil || !job.WaitingForUpload {
		t.Fatalf("enqueue: %+v, %v", job, err)
	}
	duplicate, err := store.Enqueue(ctx, "episode", id)
	if err != nil || duplicate.ID != job.ID {
		t.Fatalf("duplicate: %+v, %v", duplicate, err)
	}
	if err := store.ReserveUpload(ctx, "episode", id, token); !errors.Is(err, ErrBusy) {
		t.Fatalf("reservation during deletion: %v", err)
	}
	if err := insert(); !IsDeletionPending(err) {
		t.Fatalf("registration during deletion: %v", err)
	}
	remove := removeFunc(func(_ context.Context, keys []string) error {
		expected := []string{"26-abm/s1_p1/thumbnail.png", "26-abm/s1_p1/video.mp4"}
		if !reflect.DeepEqual(keys, expected) {
			t.Fatalf("removed keys %v, want %v", keys, expected)
		}
		return nil
	})
	if processed, err := store.processNext(ctx, remove); err != nil || processed {
		t.Fatalf("worker during upload: %t, %v", processed, err)
	}
	if err := store.ReleaseUpload(ctx, "episode", id, token); err != nil {
		t.Fatal(err)
	}
	simulatedFailure := removeFunc(func(context.Context, []string) error { return errors.New("storage unavailable") })
	if processed, err := store.processNext(ctx, simulatedFailure); err != nil || !processed {
		t.Fatalf("failed attempt: %t, %v", processed, err)
	}
	if current, err := store.Get(ctx, job.ID); err != nil || current.Status != "pending" || current.Attempts != 1 {
		t.Fatalf("job after first failure: %+v, %v", current, err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE media_deletions SET status='failed' WHERE id=$1", job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Retry(ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	if processed, err := store.processNext(ctx, remove); err != nil || !processed {
		t.Fatalf("worker after release: %t, %v", processed, err)
	}
	if current, err := store.Get(ctx, job.ID); err != nil || current.Status != "done" {
		t.Fatalf("completed job: %+v, %v", current, err)
	}
	if duplicate, err := store.Enqueue(ctx, "episode", id); err != nil || duplicate.ID != job.ID {
		t.Fatalf("retry after completion: %+v, %v", duplicate, err)
	}
	if err := insert(); err != nil {
		t.Fatalf("registration after deletion: %v", err)
	}
	if _, err := db.ExecContext(ctx, `WITH entry AS (
		INSERT INTO series(series_id) VALUES ('26-abm') RETURNING id
	) INSERT INTO seasons(series_seasons) SELECT id FROM entry`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Enqueue(ctx, "series", "26-abm"); !errors.Is(err, ErrHasSeasons) {
		t.Fatalf("media deletion of series with seasons: %v", err)
	}
}
