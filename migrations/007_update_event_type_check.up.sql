-- Phase 4A: the contract emits four new event types (submitted, rejected,
-- disputed, resolved) alongside the original four.
ALTER TABLE events DROP CONSTRAINT IF EXISTS events_event_type_check;
ALTER TABLE events ADD CONSTRAINT events_event_type_check
    CHECK (event_type IN ('posted','claimed','submitted','rejected','disputed','resolved','completed','cancelled'));
