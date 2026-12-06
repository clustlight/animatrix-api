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
### Home
- `GET /v1/home` returns the current Japanese broadcast quarter, a recent episode per series, and a weekly selection from an earlier year in the same quarter.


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
- `GET    /v1/search?q={query}`       - Full-text search across series, seasons, and episodes
- `GET    /v1/search/suggestions?q={query}` - Up to eight title suggestions with OpenSearch enabled
- `GET    /v1/search/status` - Current index availability, searchable document count, pending queue count and synchronization timestamps

### Catalog
- `GET /v1/catalog` lists each matching series with one of its matching seasons. Use `view=season` to list all matching seasons individually. It accepts `q`, `year`, `quarter`, `format`, `source`, repeated `genre` and `tag` IDs, `person`, `role`, `sort=title_desc` and `offset`. Use the response's `next_offset` for the next page.
- Use `tid=missing` to restrict results to seasons without a positive Syoboi TID. It can be combined with the other catalog filters.
- Genre selections match any selected genre. Tag selections require every selected tag. All structured criteria must match the same season. A person and role must match the same credit.
- `GET /v1/catalog/facets` lists genres, tags and credit roles.
- `GET /v1/catalog/people?q={name}` searches credited people by name, reading or aliases. `GET /v1/catalog/staff?q={name}` limits the same search to people with staff credits. `GET /v1/catalog/studios?q={name}` searches credited studios.
- `GET /v1/catalog/people/{id}` retrieves a person, including people listed under `/staff`. `GET /v1/catalog/studios/{id}` retrieves a studio. `PATCH` on either detail path updates the reading and aliases. Existing studio IDs also work on the `/people/{id}` detail path.
- Append `/profile` to a person or studio detail path to read or update their links and Wikimedia profile. `GET /profile/candidates?q={name}` looks up Wikidata matches and returns local credits for comparison. Once an editor confirms a Wikidata ID, the API queues the refresh and checks it again every 30 days.
- Profile link overrides use `manual_links`. A URL takes precedence over Wikidata, an empty string hides the link, and `null` removes the override. Set `image_url` to an HTTPS image URL with `PATCH /profile`. An empty string removes the image.
- `GET /v1/catalog/seasons/{season_id}` returns classification and credits. `PATCH` updates the supplied fields and marks them as manually managed. `POST /v1/catalog/seasons/{season_id}/import` imports from the saved description and accepts an optional linked TID and category.

### Syoboi Calendar
- `GET /v1/syoboi/titles?q={keyword}` searches up to 30 titles and returns `Titles` keyed by TID.
- `GET /v1/syoboi/titles/{tid}` returns `Titles` with the requested title's metadata and comment.
- `GET /v1/syoboi/titles/{tid}/programs?count={episode_number}` returns `Programs` keyed by PID and `SubTitles` keyed by TID and episode number.
- `GET /v1/syoboi/titles/{tid}/programs?counts=1,2,3` looks up up to 48 episode counts through `ProgLookup`. It returns an object keyed by episode count with `timestamp` and optional `description`.
- Syoboi lookup caching and request timing are shared across API replicas. Lookups return `429` for an upstream rate limit, `503` when the request queue is busy or the upstream service is temporarily unavailable, and `504` for an upstream timeout. Read `Retry-After` for the wait in seconds. The API logs the operation, source of each delay or error, and the queue and upstream times. Refresh status supplies `next_run_at` when the worker is waiting for its next attempt.
- `POST /v1/syoboi/refresh` queues a metadata refresh. The first successful refresh scans every linked TID. Subsequent runs query `LastUpdate` and fetch details for changed titles and newly linked seasons. `GET /v1/syoboi/refresh` reports progress, including `discovering` while identifying changes. The update checkpoint advances on completion. The refresh fills missing title fields and imports explicit classifications and structured credits. It preserves manually managed catalog fields and leaves unknown classifications empty. The film category maps to the movie format. The OVA category also contains streaming releases and requires an explicit format in the description.
- Each accepted start or resume opens a 10-minute cooldown shared by API replicas. Duplicate requests during a running job return its current state. Starts during the cooldown return `429` with `Retry-After` and `next_start_at`. Use `DELETE /v1/syoboi/refresh?job_id={job_id}` to cancel the selected job; updates already committed remain saved.

## Physical media deletion

The existing `DELETE /v1/episode/{id}` and `DELETE /v1/series/{id}` endpoints remove the catalog entry and retain its files. The Web delete dialog also offers physical deletion. This option requires the management token and creates a job.

- `POST /v1/media/deletions` accepts `{"kind":"episode","resource_id":"series_s1_p1"}` or the equivalent `series` request. It returns HTTP 202 with the job ID. A series with seasons still returns HTTP 409.
- `GET /v1/media/deletions/{job_id}` reads the job. `POST /v1/media/deletions/{job_id}/retry` requeues a failed job. Both are also available in the Web app at `/media/deletions`.
- Physical deletion targets exactly the files under the existing ABM keys. A versioned bucket also has its matching historical versions removed. Series deletion targets the two series images. Season deletion keeps its existing behavior and preserves the shared series image.

To enable this flow, first update all dataloader instances so they reserve a resource via the API around registration and upload. Set their `MEDIA_UPLOAD_TOKEN` to match the API. Stop older or direct writers before enabling deletion. The API cannot coordinate uploads that bypass its reservation endpoint.

Copy `.env.media-api.sample` to `.env.media-api` and set distinct random values for `MEDIA_DELETE_TOKEN` and `MEDIA_UPLOAD_TOKEN`. The delete token authorizes job management and is entered in the Web dialog. Copy `.env.media-worker.sample` to `.env.media-worker` and configure the database, MinIO endpoint, and bucket. Keep these settings in their respective service files and use HTTPS to access the API outside local development. Start it with `docker compose --profile media up -d --build`. The worker connects to the API database and MinIO without exposing an HTTP port.

The worker's MinIO credentials need `s3:GetBucketVersioning` and `s3:DeleteObject` on the managed bucket and objects. With bucket versioning enabled or suspended, grant `s3:ListBucketVersions` and `s3:DeleteObjectVersion` for the managed keys. The MinIO SDK may also need `s3:GetBucketLocation` if a region is unspecified.

An upload reservation blocks the worker until the uploader releases it. After a dataloader crash, confirm its upload has stopped, then release the reservation using `POST /v1/media/uploads/release` with the upload token and the original `kind`, `resource_id`, and `reservation_id`. The reservation is recorded in `media_uploads` if the uploader is unable to report its ID. Physical deletion completion describes MinIO. If there is a separate cache or backup, those systems follow their own retention rules.

## Audit storage against the catalog

In the Web app, open **ストレージ照合** from the media deletion status page or go to `/media/audit`. Enter the media deletion token to view the latest audit or start a new one. The worker runs the same comparison as the CLI and records the result in PostgreSQL. Use the summary totals to filter the findings, or search by catalog ID or object key. Update the API, worker, and Web app together to enable the screen.

The Web app remembers an accepted media token in the browser tab for up to eight hours. Its audit and deletion screens share that authentication. A rejected token is cleared and the screen prompts for reauthentication. Use **認証を解除** to end the session early.

Run a one-off audit with the worker's existing database and MinIO configuration. Build the updated worker image first. The command reads the catalog and current object listing.

```sh
docker compose --profile media build media-worker
docker compose --profile media run --rm -T media-worker audit > media-audit.json
docker compose --profile media run --rm -T media-worker audit -format csv > media-audit.csv
```

The audit requires bucket-listing access (`s3:ListBucket`) and PostgreSQL read access. For the audit alone, MinIO deletion permissions and the API's deletion tokens are unnecessary. Use a separate read-only account when appropriate. Keep the API catalog database and the intended media bucket in the worker env.

JSON includes counts and per-key findings. CSV lists the findings and writes totals to stderr. A `missing` object has a catalog reference without a current object. An `unregistered` object matches the catalog's media path layout and has no generated catalog reference. Keys outside that layout are counted under `unmanaged_objects`. Series images, episode videos and thumbnails, and season references to shared thumbnails are checked. Missing videos and missing images have separate totals because some images are optional. Profile image URLs and historical MinIO versions are outside the audit scope.

The catalog snapshots bracketing the object listing help identify changes during the scan. Findings with an upload reservation, pending deletion, or a catalog change are marked in the `activity` column and counted under `changing_objects`. Failed deletion jobs are counted separately. Run the audit again after active uploads and deletions finish when you need a stable comparison.

## Full-text search

Run `docker compose up -d --build` in the API project. Compose builds the API and pulls the official OpenSearch image. An initialization service downloads Kuromoji into a version-specific volume before OpenSearch starts. This download requires internet access the first time each OpenSearch version is used. OpenSearch has a 2 GiB container memory limit by default and is reachable by the API over a private network. On Linux, set `vm.max_map_count` to at least `262144` on the Docker host. Persist the `opensearch-data` volume across deployments.

OpenSearch is required for text search, suggestions, and catalog keyword filtering. PostgreSQL remains the source of truth. On first use, the API installs database triggers and queues existing records for indexing. Search results populate as the backfill progresses. Subsequent changes are queued in the same transaction as each edit and normally appear within a few seconds. If OpenSearch is temporarily unavailable, the API retains queued changes and retries. Search returns HTTP 503 while OpenSearch is unavailable.

The status endpoint returns HTTP 200 for `building`, `syncing`, `ready`, `sync_error` and `unavailable`. Counts are null when their sources cannot be checked. The pending count includes queued deletions and can change during synchronization. The last synchronization timestamp is recorded when a batch completes successfully after this feature is installed. OpenSearch's refresh interval can briefly delay changes to the searchable count.

The search endpoint returns up to 200 distinct series in relevance order using its existing JSON array. Matches in a season or episode yield the parent series. It searches titles, stored readings, English titles, and descriptions. Titles and readings also support substring matching.

Series aliases can be written with `PATCH /v1/series/{series_id}` using `{"aliases":["short title","alternate title"]}`. An empty array clears them. Suggestions use titles, readings, English titles, short titles, and aliases. They include substring matches and rank exact and prefix matches first. Existing OpenSearch indexes receive the suggestion fields and a backfill of series and seasons automatically.

For a managed deployment, use OpenSearch 2.15 or later with `analysis-kuromoji` installed. Set `OPENSEARCH_URL`, with `OPENSEARCH_USERNAME` and `OPENSEARCH_PASSWORD` if required. The API's database role must be able to install the search queue and triggers. All API replicas sharing the same PostgreSQL database must use the same OpenSearch cluster and `OPENSEARCH_INDEX`.

Compose uses its bundled OpenSearch when `OPENSEARCH_URL` is unset or empty. For a standalone API process, set a valid `OPENSEARCH_URL` before startup. To rebuild the index, deploy the API replicas with a new `OPENSEARCH_INDEX` value. The API creates the new index and backfills it from PostgreSQL.

To run the OpenSearch integration test, set `ANIMATRIX_TEST_DATABASE_URL` to a fresh PostgreSQL database and `ANIMATRIX_TEST_OPENSEARCH_URL` to a disposable Kuromoji-enabled cluster, then run `go test ./internal -run TestOpenSearchIntegration`. The test creates and modifies sample data in both services.
