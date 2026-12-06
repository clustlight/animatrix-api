package controller

import (
	"context"

	"github.com/clustlight/animatrix-api/ent"
	"github.com/clustlight/animatrix-api/ent/series"
	"github.com/clustlight/animatrix-api/internal/search"
	"github.com/clustlight/animatrix-api/internal/types"
	"github.com/clustlight/animatrix-api/internal/utils"
)

func SearchSeriesByID(ctx context.Context, client *ent.Client, ids []int) ([]types.SeriesResponse, error) {
	rows, err := searchSeriesRows(ctx, client, ids)
	if err != nil {
		return nil, err
	}
	results := make([]types.SeriesResponse, 0, len(rows))
	for _, row := range rows {
		results = append(results, utils.BuildSeriesResponse(row, false, false))
	}
	return results, nil
}

func SearchSuggestions(ctx context.Context, client *ent.Client, hits []search.SuggestionHit) ([]types.SeriesSuggestion, error) {
	ids := make([]int, 0, len(hits))
	matches := make(map[int]string, len(hits))
	for _, hit := range hits {
		ids = append(ids, hit.SeriesID)
		matches[hit.SeriesID] = hit.MatchedTitle
	}
	rows, err := searchSeriesRows(ctx, client, ids)
	if err != nil {
		return nil, err
	}
	result := make([]types.SeriesSuggestion, 0, len(rows))
	for _, row := range rows {
		series := utils.BuildSeriesResponse(row, false, false)
		suggestion := types.SeriesSuggestion{SeriesID: series.SeriesID, Title: series.Title, ThumbnailURL: series.ThumbnailURL}
		if match := matches[row.ID]; match != series.Title {
			suggestion.MatchedTitle = match
		}
		result = append(result, suggestion)
	}
	return result, nil
}

func searchSeriesRows(ctx context.Context, client *ent.Client, ids []int) ([]*ent.Series, error) {
	results := make([]*ent.Series, 0, len(ids))
	if len(ids) == 0 {
		return results, nil
	}
	rows, err := client.Series.Query().Where(series.IDIn(ids...)).All(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[int]*ent.Series, len(rows))
	for _, row := range rows {
		byID[row.ID] = row
	}
	for _, id := range ids {
		if row := byID[id]; row != nil {
			results = append(results, row)
			delete(byID, id)
		}
	}
	return results, nil
}
