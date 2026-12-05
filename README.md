# Animatrix API

Animatrix API is a RESTful server for managing ABM archives.

## Features

- CRUD operations for series, seasons, and episodes
- Bulk registration API
- Recently updated series endpoint
- Search endpoint
- Supports PostgreSQL database
- Object storage integration (for thumbnails, etc.)

## Directory Structure

```
.
├── main.go                # Entry point
├── Dockerfile             # Docker build file
├── compose.yaml           # Docker Compose
├── ent/                   # ent ORM definitions
├── internal/              # Routers, utilities, etc.
```

## API Endpoints

### Series
- `GET    /v1/series`                 - List all series
- `POST   /v1/series`                 - Create a new series
- `GET    /v1/series/{series_id}`     - Get a specific series
- `PATCH  /v1/series/{series_id}`     - Update a series
- `DELETE /v1/series/{series_id}`     - Delete a series (returns 204; 404 if not found; 409 if it has seasons)
- `POST   /v1/series/bulk`            - Bulk create series
- `GET    /v1/series/recent`          - List recently updated series

### Season
- `GET    /v1/season`                 - List all seasons
- `POST   /v1/season`                 - Create a new season
- `GET    /v1/season/{season_id}`     - Get a specific season
- `PATCH  /v1/season/{season_id}`     - Update a season
- `DELETE /v1/season/{season_id}`     - Delete a season (returns 204; 404 if not found; 409 if it has episodes)
- `POST   /v1/season/bulk`            - Bulk create seasons

### Episode
- `GET    /v1/episode`                - List all episodes
- `POST   /v1/episode`                - Create a new episode
- `GET    /v1/episode/{episode_id}`   - Get a specific episode
- `PATCH  /v1/episode/{episode_id}`   - Update an episode
- `DELETE /v1/episode/{episode_id}`   - Delete an episode (returns 204; 404 if not found)
- `POST   /v1/episode/bulk`           - Bulk create episodes

### Search
- `GET    /v1/search`                 - Search series, seasons

### Syoboi Calendar
- `GET /v1/syoboi/titles?q={keyword}` searches up to 30 titles and returns `Titles` keyed by TID.
- `GET /v1/syoboi/titles/{tid}` returns `Titles` with the requested title's metadata and comment.
- `GET /v1/syoboi/titles/{tid}/programs?count={episode_number}` returns `Programs` keyed by PID and `SubTitles` keyed by TID and episode number.

