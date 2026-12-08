-- The RPC's per-event id (format "<TOID>-<index>") uniquely identifies a
-- contract event. Recording it lets re-processing the same event become a
-- no-op instead of inserting a duplicate row or re-applying its state change.
ALTER TABLE events ADD COLUMN IF NOT EXISTS event_id TEXT;

CREATE UNIQUE INDEX IF NOT EXISTS idx_events_event_id_unique ON events (event_id);
