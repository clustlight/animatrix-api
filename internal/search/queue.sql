CREATE SEQUENCE IF NOT EXISTS animatrix_search_revision;

CREATE TABLE IF NOT EXISTS animatrix_search_queue (
    kind text NOT NULL,
    entity_id bigint NOT NULL,
    revision bigint NOT NULL DEFAULT nextval('animatrix_search_revision'),
    PRIMARY KEY (kind, entity_id)
);

CREATE INDEX IF NOT EXISTS animatrix_search_queue_revision_idx
    ON animatrix_search_queue (revision);

CREATE TABLE IF NOT EXISTS animatrix_search_sync_status (
    index_name text PRIMARY KEY,
    last_synced_at timestamptz,
    last_sync_error_at timestamptz
);

CREATE OR REPLACE FUNCTION animatrix_enqueue_search_change() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    changed_id bigint;
BEGIN
    IF TG_OP = 'DELETE' THEN
        changed_id := OLD.id;
    ELSE
        changed_id := NEW.id;
    END IF;

    INSERT INTO animatrix_search_queue (kind, entity_id)
    VALUES (TG_TABLE_NAME, changed_id)
    ON CONFLICT (kind, entity_id) DO UPDATE SET revision = EXCLUDED.revision;

    IF TG_TABLE_NAME = 'seasons' AND TG_OP = 'UPDATE' THEN
        IF OLD.series_seasons IS DISTINCT FROM NEW.series_seasons THEN
            INSERT INTO animatrix_search_queue (kind, entity_id)
            SELECT 'episodes', id FROM episodes WHERE season_episodes = NEW.id ORDER BY id
            ON CONFLICT (kind, entity_id) DO UPDATE SET revision = EXCLUDED.revision;
        END IF;
    END IF;

    RETURN NULL;
END;
$$;

CREATE OR REPLACE TRIGGER animatrix_search_series
AFTER INSERT OR DELETE OR UPDATE OF title, title_yomi, title_en, aliases, description ON series
FOR EACH ROW EXECUTE FUNCTION animatrix_enqueue_search_change();

CREATE OR REPLACE TRIGGER animatrix_search_seasons
AFTER INSERT OR DELETE OR UPDATE OF season_title, season_title_yomi, season_title_en, season_short_title, description, series_seasons ON seasons
FOR EACH ROW EXECUTE FUNCTION animatrix_enqueue_search_change();

CREATE OR REPLACE TRIGGER animatrix_search_episodes
AFTER INSERT OR DELETE OR UPDATE OF title, description, season_episodes ON episodes
FOR EACH ROW EXECUTE FUNCTION animatrix_enqueue_search_change();