package db

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Event mirrors the events table.
type Event struct {
	ID        uint64         `json:"id"`
	EventID   string         `json:"event_id"` // RPC event id, unique: dedupes re-delivered events
	BountyID  uint64         `json:"bounty_id"`
	EventType string         `json:"event_type"`
	Ledger    uint64         `json:"ledger"`
	TxHash    string         `json:"tx_hash"`
	Payload   map[string]any `json:"payload"`
	CreatedAt time.Time      `json:"created_at"`
}

// InsertEvent inserts a new event record. If an event with the same EventID
// has already been recorded, it is a no-op: inserted reports false, and the
// caller should skip re-applying the event's side effects.
func (d *DB) InsertEvent(ctx context.Context, tx pgx.Tx, e Event) (inserted bool, err error) {
	query := `
		INSERT INTO events (
			event_id, bounty_id, event_type, ledger, tx_hash, payload
		) VALUES (
			$1, $2, $3, $4, $5, $6
		)
		ON CONFLICT (event_id) DO NOTHING
	`
	tag, err := tx.Exec(ctx, query,
		e.EventID, e.BountyID, e.EventType, e.Ledger, e.TxHash, e.Payload,
	)
	if err != nil {
		return false, fmt.Errorf("insert event %s: %w", e.EventID, err)
	}
	return tag.RowsAffected() > 0, nil
}

// ListEventsByBounty fetches all events for a given bounty.
func (d *DB) ListEventsByBounty(ctx context.Context, bountyID uint64) ([]Event, error) {
	query := `
		SELECT id, event_id, bounty_id, event_type, ledger, tx_hash, payload, created_at
		FROM events
		WHERE bounty_id = $1
		ORDER BY ledger ASC
	`
	rows, err := d.pool.Query(ctx, query, bountyID)
	if err != nil {
		return nil, fmt.Errorf("list events for bounty %d: %w", bountyID, err)
	}
	defer rows.Close()

	var events []Event
	for rows.Next() {
		var e Event
		var eventID *string
		if err := rows.Scan(
			&e.ID, &eventID, &e.BountyID, &e.EventType, &e.Ledger, &e.TxHash, &e.Payload, &e.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan event row: %w", err)
		}
		if eventID != nil {
			e.EventID = *eventID
		}
		events = append(events, e)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list events for bounty %d: %w", bountyID, err)
	}

	return events, nil
}
