package ingest

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/soroquest-hq/soroquest-indexer/internal/db"
	"github.com/soroquest-hq/soroquest-indexer/internal/stellar"
)

const pollInterval = 5 * time.Second

// Indexer drives the ingestion loop.
type Indexer struct {
	db  *db.DB
	rpc *stellar.Client
	// startLedger optionally overrides where a fresh (never-synced) database
	// starts ingesting from. 0 means "not set": fall back to the RPC node's
	// oldest retained ledger.
	startLedger uint64
}

// New creates a new Indexer. startLedger is the optional START_LEDGER
// setting; pass 0 if it isn't configured.
func New(database *db.DB, rpc *stellar.Client, startLedger uint64) *Indexer {
	return &Indexer{db: database, rpc: rpc, startLedger: startLedger}
}

// Run starts the ingestion loop. Blocks until ctx is cancelled.
func (idx *Indexer) Run(ctx context.Context) error {
	for {
		if err := idx.tick(ctx); err != nil {
			log.Printf("ingest tick error: %v — retrying in %v", err, pollInterval)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

// tick runs one ingestion cycle: fetch new events (following pagination
// exhaustively), process each one, then advance the cursor.
func (idx *Indexer) tick(ctx context.Context) error {
	lastLedger, err := GetLastLedger(ctx, idx.db)
	if err != nil {
		return fmt.Errorf("read cursor: %w", err)
	}

	health, err := idx.rpc.GetHealth(ctx)
	if err != nil {
		return fmt.Errorf("get health: %w", err)
	}

	fromLedger := idx.determineStartLedger(lastLedger, health.OldestLedger)

	page, err := idx.rpc.GetEvents(ctx, fromLedger)
	if err != nil {
		return fmt.Errorf("get events: %w", err)
	}

	for _, event := range page.Events {
		if err := processEvent(ctx, idx.db, idx.rpc, event); err != nil {
			return fmt.Errorf("process event %s: %w", event.ID, err)
		}
	}

	// GetEvents paginates exhaustively, so page.LatestLedger marks a ledger
	// the window has been fully scanned up to — whether or not any matching
	// events were found in it. It is always safe to advance the cursor to
	// it, and doing so (rather than only advancing to the highest ledger
	// among the events found) is what lets a window with zero events make
	// progress instead of re-requesting ledger 1 forever.
	if page.LatestLedger > lastLedger {
		tx, err := idx.db.Pool().Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin cursor update: %w", err)
		}
		if err := UpdateLastLedgerTx(ctx, tx, page.LatestLedger); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("update cursor: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit cursor update: %w", err)
		}
	}

	return nil
}

// determineStartLedger picks the next ledger to request events from.
//
// On a cold start (lastLedger == 0, meaning nothing has been ingested yet),
// it honors the optional START_LEDGER override if one was configured,
// otherwise it starts from the RPC node's oldest retained ledger so it
// never requests a ledger the node has already pruned (requesting ledger 1
// against a node whose retention window starts well above that fails
// forever).
//
// Otherwise it resumes from lastLedger+1. If that has fallen behind the
// node's retention window — e.g. the indexer was down longer than the
// window covers — the gap is unrecoverable from this RPC node; it logs a
// clear warning and resumes from the oldest ledger still available instead
// of failing forever.
func (idx *Indexer) determineStartLedger(lastLedger, oldestLedger uint64) uint64 {
	var desired uint64
	if lastLedger == 0 {
		if idx.startLedger > 0 {
			desired = idx.startLedger
		} else {
			desired = oldestLedger
		}
	} else {
		desired = lastLedger + 1
	}

	if desired < oldestLedger {
		log.Printf(
			"WARNING: next ledger to ingest (%d) is behind the RPC node's retention window (oldest available ledger %d) — events in ledgers %d-%d can no longer be recovered from this RPC node; resuming from %d",
			desired, oldestLedger, desired, oldestLedger-1, oldestLedger,
		)
		return oldestLedger
	}
	return desired
}
