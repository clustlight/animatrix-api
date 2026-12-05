package types

import "fmt"

type SeriesResponse struct {
	SeriesID     string           `json:"series_id"`
	Title        string           `json:"title"`
	TitleYomi    string           `json:"title_yomi"`
	TitleEn      string           `json:"title_en"`
	Aliases      []string         `json:"aliases,omitempty"`
	ThumbnailURL string           `json:"thumbnail_url"`
	PortraitURL  string           `json:"portrait_url"`
	Description  string           `json:"description"`
	Seasons      []SeasonResponse `json:"seasons,omitempty"`
}

type SeriesSuggestion struct {
	SeriesID     string `json:"series_id"`
	Title        string `json:"title"`
	ThumbnailURL string `json:"thumbnail_url"`
	MatchedTitle string `json:"matched_title,omitempty"`
}

type CreateSeriesRequest struct {
	SeriesID    string   `json:"series_id" validate:"required"`
	Title       string   `json:"title" validate:"required"`
	TitleYomi   string   `json:"title_yomi,omitempty"`
	TitleEn     string   `json:"title_en,omitempty"`
	Aliases     []string `json:"aliases,omitempty"`
	Description string   `json:"description,omitempty"`
}

type UpdateSeriesRequest struct {
	Title       *string  `json:"title,omitempty"`
	TitleYomi   *string  `json:"title_yomi,omitempty"`
	TitleEn     *string  `json:"title_en,omitempty"`
	Aliases     []string `json:"aliases,omitempty"`
	Description *string  `json:"description,omitempty"`
}

func (r *CreateSeriesRequest) ValidateRequired() error {
	if r.SeriesID == "" {
		return fmt.Errorf("series_id is required")
	}
	if r.Title == "" {
		return fmt.Errorf("title is required")
	}
	return nil
}
