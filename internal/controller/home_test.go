package controller

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"slices"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/clustlight/animatrix-api/ent"
	_ "github.com/lib/pq"
)

func TestHomeShelves(t *testing.T) {
	conn := os.Getenv("ANIMATRIX_TEST_DATABASE_URL")
	if conn == "" {
		t.Skip("set ANIMATRIX_TEST_DATABASE_URL to disposable PostgreSQL")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	base, err := sql.Open("postgres", conn)
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	schemaName := fmt.Sprintf("home_test_%d", time.Now().UnixNano())
	if _, err := base.ExecContext(ctx, "CREATE SCHEMA "+schemaName); err != nil {
		t.Fatal(err)
	}
	defer base.Exec("DROP SCHEMA " + schemaName + " CASCADE")
	dsn, err := url.Parse(conn)
	if err != nil {
		t.Fatal(err)
	}
	params := dsn.Query()
	params.Set("search_path", schemaName)
	dsn.RawQuery = params.Encode()
	db, err := sql.Open("postgres", dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB("postgres", db)))
	defer client.Close()
	if err := client.Schema.Create(ctx); err != nil {
		t.Fatal(err)
	}

	// It is already October 1 in Japan.
	now := time.Date(2026, time.September, 30, 15, 0, 0, 0, time.UTC)
	getHome := func(at time.Time) Home {
		t.Helper()
		home, err := GetHome(ctx, client, at)
		if err != nil {
			t.Fatal(err)
		}
		return home
	}
	if home := getHome(now); home.Year != 2026 || home.Quarter != 4 || home.Current != nil ||
		home.Archive != nil || home.Latest == nil || len(home.Latest) != 0 {
		t.Fatalf("empty home: %+v", home)
	}

	saveSeason := func(id string, year, month int) *ent.Season {
		t.Helper()
		show, err := client.Series.Create().SetSeriesID("series-" + id).SetTitle(id).Save(ctx)
		if err != nil {
			t.Fatal(err)
		}
		s, err := client.Season.Create().SetSeries(show).SetSeasonID(id + "_s1").SetSeasonTitle(id).
			SetSeasonNumber(1).SetFirstYear(year).SetFirstMonth(month).Save(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	saveEpisode := func(id string, number int, when time.Time, s *ent.Season) {
		t.Helper()
		_, err := client.Episode.Create().SetSeason(s).SetEpisodeID(id).SetTitle(id).SetEpisodeNumber(number).
			SetTimestamp(when).SetDuration(60).SetDurationString("1:00").SetFormatID("mp4").
			SetWidth(640).SetHeight(480).SetDynamicRange("SDR").SetMetadata("").Save(ctx)
		if err != nil {
			t.Fatal(err)
		}
	}

	current := saveSeason("current", 2026, 10)
	other := saveSeason("other", 2026, 11)
	saveSeason("future", 2027, 1)
	saveSeason("missing-month", 2026, 0)
	saveSeason("recent-fall", 2024, 10)
	saveSeason("winter", 2024, 1)
	saveSeason("older-fall", 2020, 11)
	for i := range 7 {
		saveSeason(fmt.Sprintf("archive-%d", i), 2021, 10)
	}
	saveEpisode("archive-latest", 1, now.Add(-time.Hour), other)
	saveEpisode("unrelated-id", 2, now, current)
	saveEpisode("old-episode", 1, now.Add(-2*time.Hour), current)

	home := getHome(now)
	if home.Current == nil || home.Current.Year != 2026 || home.Current.Quarter != 4 ||
		len(home.Current.Seasons) != 2 || home.Current.Seasons[0].SeriesID != "series-current" ||
		home.Current.Seasons[0].SeasonID != current.SeasonID {
		t.Fatalf("current seasons: %+v", home.Current)
	}
	if len(home.Latest) != 2 || home.Latest[0].EpisodeID != "unrelated-id" || home.Latest[0].EpisodeNumber != 2 ||
		home.Latest[0].SeasonTitle != current.SeasonTitle || !home.Latest[0].Timestamp.Equal(now) ||
		home.Latest[1].EpisodeID != "archive-latest" || !home.Latest[1].Timestamp.Equal(now.Add(-time.Hour)) {
		t.Fatalf("recent episodes: %+v", home.Latest)
	}
	if home.Archive == nil || home.Archive.Year != 2021 || home.Archive.Quarter != 4 || len(home.Archive.Seasons) != 4 {
		t.Fatalf("archive shelf: %+v", home.Archive)
	}
	if !slices.Equal(home.Archive.Seasons, getHome(now.Add(time.Hour)).Archive.Seasons) ||
		slices.Equal(home.Archive.Seasons, getHome(now.AddDate(0, 0, 7)).Archive.Seasons) {
		t.Fatal("archive selection should be stable within a week and rotate across weeks")
	}
	fallback := getHome(time.Date(2025, time.February, 1, 0, 0, 0, 0, time.UTC))
	if fallback.Current == nil || fallback.Current.Year != 2024 || fallback.Current.Quarter != 4 ||
		fallback.Archive == nil || fallback.Archive.Year != 2024 || fallback.Archive.Quarter != 1 {
		t.Fatalf("fallback periods: current = %+v, archive = %+v", fallback.Current, fallback.Archive)
	}
}
