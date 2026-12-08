DROP INDEX IF EXISTS idx_events_event_id_unique;
ALTER TABLE events DROP COLUMN IF EXISTS event_id;
