package controller

import (
	"context"
	"fmt"
	"time"

	"entgo.io/ent/dialect/sql"
	"github.com/clustlight/animatrix-api/ent"
	"github.com/clustlight/animatrix-api/ent/predicate"
	"github.com/clustlight/animatrix-api/ent/season"
	"github.com/clustlight/animatrix-api/ent/series"
	"github.com/clustlight/animatrix-api/internal/utils"
)

type Home struct {
	Year    int           `json:"year"`
	Quarter int           `json:"quarter"`
	Current *homeShelf    `json:"current"`
	Latest  []homeEpisode `json:"latest"`
	Archive *homeShelf    `json:"archive"`
}

type homeShelf struct {
	Year    int          `json:"year"`
	Quarter int          `json:"quarter"`
	Seasons []homeSeason `json:"seasons"`
}

type homeSeason struct {
	SeriesID     string `json:"series_id"`
	SeasonID     string `json:"season_id"`
	Title        string `json:"title"`
	ThumbnailURL string `json:"thumbnail_url"`
	FirstMonth   int    `json:"first_month"`
}

type homeEpisode struct {
	EpisodeID     string    `json:"episode_id"`
	EpisodeNumber int       `json:"episode_number"`
	Title         string    `json:"title"`
	SeasonTitle   string    `json:"season_title"`
	ThumbnailURL  string    `json:"thumbnail_url"`
	Timestamp     time.Time `json:"timestamp,omitzero"`
}

var japanBroadcastTime = time.FixedZone("JST", 9*60*60)

func GetHome(ctx context.Context, client *ent.Client, now time.Time) (Home, error) {
	now = now.In(japanBroadcastTime)
	home := Home{Year: now.Year(), Quarter: quarter(int(now.Month())), Latest: []homeEpisode{}}
	episodes, err := recentEpisodes(ctx, client)
	if err != nil {
		return home, err
	}
	seen := make(map[int]bool)
	for _, ep := range episodes {
		parent := ep.Edges.Season
		if parent == nil || parent.Edges.Series == nil || seen[parent.Edges.Series.ID] {
			continue
		}
		seen[parent.Edges.Series.ID] = true
		home.Latest = append(home.Latest, homeEpisode{
			EpisodeID: ep.EpisodeID, EpisodeNumber: ep.EpisodeNumber, Title: ep.Title,
			SeasonTitle: parent.SeasonTitle, ThumbnailURL: utils.BuildEpisodeResponse(ep).ThumbnailURL,
			Timestamp: ep.Timestamp,
		})
		if len(home.Latest) == 6 {
			break
		}
	}

	recent, err := findHomePeriod(ctx, client, season.Or(
		season.FirstYearLT(home.Year),
		season.And(season.FirstYearEQ(home.Year), season.FirstMonthLTE(home.Quarter*3)),
	))
	if err != nil {
		return home, err
	}
	if recent != nil {
		home.Current, err = loadHomeShelf(ctx, client, recent.FirstYear, quarter(recent.FirstMonth), 6, "")
		if err != nil {
			return home, err
		}
	}

	archive := []predicate.Season{inHomeQuarter(home.Quarter), season.FirstYearLT(home.Year)}
	if home.Current != nil && home.Current.Quarter == home.Quarter {
		archive = append(archive, season.FirstYearNEQ(home.Current.Year))
	}
	past, err := findHomePeriod(ctx, client, append(archive, season.FirstYearLTE(home.Year-5))...)
	if err != nil {
		return home, err
	}
	if past == nil {
		past, err = findHomePeriod(ctx, client, archive...)
		if err != nil {
			return home, err
		}
	}
	if past != nil {
		year, week := now.ISOWeek()
		home.Archive, err = loadHomeShelf(ctx, client, past.FirstYear, home.Quarter, 4, fmt.Sprintf("%d-%d", year, week))
	}
	return home, err
}

func quarter(month int) int {
	return (month-1)/3 + 1
}

func inHomeQuarter(q int) predicate.Season {
	return season.And(season.FirstMonthGTE(q*3-2), season.FirstMonthLTE(q*3))
}

func findHomePeriod(ctx context.Context, client *ent.Client, filters ...predicate.Season) (*ent.Season, error) {
	result, err := client.Season.Query().
		Where(season.FirstYearGTE(1000), season.FirstMonthGTE(1), season.FirstMonthLTE(12)).
		Where(filters...).
		Select(season.FieldFirstYear, season.FieldFirstMonth).
		Order(ent.Desc(season.FieldFirstYear, season.FieldFirstMonth)).
		First(ctx)
	return result, ent.MaskNotFound(err)
}

func loadHomeShelf(ctx context.Context, client *ent.Client, year, q, limit int, week string) (*homeShelf, error) {
	query := client.Season.Query().
		Where(season.FirstYearEQ(year), inHomeQuarter(q)).
		Select(season.FieldSeasonID, season.FieldSeasonTitle, season.FieldFirstMonth).
		WithSeries(func(q *ent.SeriesQuery) { q.Select(series.FieldSeriesID) }).
		Limit(limit)
	if week == "" {
		query.Order(ent.Asc(season.FieldFirstMonth, season.FieldSeasonTitle))
	} else {
		query.Order(func(s *sql.Selector) {
			s.OrderExpr(sql.ExprFunc(func(b *sql.Builder) {
				b.WriteString("md5(").WriteString(s.C(season.FieldSeasonID)).WriteString(" || ").Arg(week).WriteByte(')')
			}))
		})
	}
	rows, err := query.Order(ent.Asc(season.FieldSeasonID)).All(ctx)
	if err != nil {
		return nil, err
	}
	shelf := &homeShelf{Year: year, Quarter: q, Seasons: make([]homeSeason, 0, len(rows))}
	for _, row := range rows {
		response := utils.BuildSeasonResponse(row, false)
		shelf.Seasons = append(shelf.Seasons, homeSeason{
			SeriesID: response.SeriesID, SeasonID: response.SeasonID, Title: response.SeasonTitle,
			ThumbnailURL: response.ThumbnailURL, FirstMonth: response.FirstMonth,
		})
	}
	return shelf, nil
}
