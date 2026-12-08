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

// oldestLedgerMargin guards against the RPC node pruning its oldest
// retained ledger in the gap between the getHealth call that reported it
// and the getEvents call that follows: without a margin, that race can
// make the chosen start ledger fail as "before oldest ledger".
const oldestLedgerMargin = 5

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

// tick runs one ingestion cycle: it fetches new events and processes them,
// looping over as many getEvents calls as it takes to actually catch up to
// the RPC node's latest ledger.
//
// stellar-rpc scans at most 10,000 ledgers per request regardless of how
// many events matched (https://github.com/stellar/stellar-rpc/issues/275),
// so a single call — even one returning no events — is not proof the
// caller's whole range was covered. A short/empty page only proves the
// scan reached EventsPage.ScannedThroughLedger, which can be far short of
// the node's actual latest ledger; tick keeps calling GetEvents, following
// its cursor, until that catches up.
//
// Progress is checkpointed (via SaveLastLedger) each time a page proves a
// new ledger has been fully scanned, not just once at the end, so a crash
// partway through a long catch-up resumes from near where it left off
// instead of rescanning from the start. Event processing itself
// (processEvent) is separately idempotent, so even the unsaved portion of
// progress since the last checkpoint is safe to redo.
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
	log.Printf("ingest: starting scan from ledger %d (node retains %d-%d)", fromLedger, health.OldestLedger, health.LatestLedger)

	// prevScanned guards against a stuck cursor: a window-end cursor must
	// always decode to a ledger strictly past the previous one, since each
	// call scans forward. If it doesn't, something is wrong with the RPC
	// response (or this code's understanding of it); looping forever on
	// the same cursor would otherwise hang the ingester.
	prevScanned := lastLedger

	cursor := ""
	for {
		page, err := idx.rpc.GetEvents(ctx, fromLedger, cursor)
		if err != nil {
			return fmt.Errorf("get events: %w", err)
		}

		for _, event := range page.Events {
			if err := processEvent(ctx, idx.db, idx.rpc, event); err != nil {
				return fmt.Errorf("process event %s: %w", event.ID, err)
			}
		}

		if page.Full {
			// There may be more matching events before this window ends;
			// the returned cursor points at the last event, not a scan
			// boundary, so progress can't be checkpointed yet. Keep
			// paginating.
			log.Printf("ingest: scan window full (%d events), continuing from the same window's cursor", len(page.Events))
			cursor = page.Cursor
			continue
		}

		// Fewer events than the limit: stellar-rpc scanned this whole
		// request's window (capped at 10,000 ledgers, or the node's
		// retention tip, whichever came first), whether or not anything
		// matched in it. ScannedThroughLedger is safe to persist as the
		// new ingestion position.
		if page.ScannedThroughLedger <= prevScanned {
			return fmt.Errorf(
				"getEvents cursor did not advance past ledger %d; aborting instead of looping forever",
				prevScanned,
			)
		}
		if err := SaveLastLedger(ctx, idx.db, page.ScannedThroughLedger); err != nil {
			return fmt.Errorf("save ingestion progress at ledger %d: %w", page.ScannedThroughLedger, err)
		}
		prevScanned = page.ScannedThroughLedger

		if page.ScannedThroughLedger >= page.LatestLedger {
			// Caught up to the RPC node's current tip: this tick is done.
			log.Printf("ingest: caught up to the node's latest ledger %d (%d events in this window)", page.LatestLedger, len(page.Events))
			return nil
		}

		// Not yet caught up — the 10,000-ledger cap cut the window short
		// of the tip. Continue scanning forward from the window-end cursor.
		log.Printf("ingest: scanned through ledger %d of %d (%d events in this window), continuing", page.ScannedThroughLedger, page.LatestLedger, len(page.Events))
		cursor = page.Cursor
	}
}

// determineStartLedger picks the next ledger to request events from.
//
// On a cold start (lastLedger == 0, meaning nothing has been ingested yet),
// it honors the optional START_LEDGER override if one was configured,
// otherwise it starts from the RPC node's oldest retained ledger so it
// never requests a ledger the node has already pruned (requesting ledger 1
// against a node whose retention window starts well above that fails
// forever). A small margin is added past the oldest retained ledger, since
// the node can advance its retention window (pruning that exact ledger) in
// the gap between the getHealth call that reported it and the getEvents
// call that follows.
//
// Otherwise it resumes from lastLedger+1. If that has fallen behind the
// node's retention window — e.g. the indexer was down longer than the
// window covers — the gap is unrecoverable from this RPC node; it logs a
// clear warning and resumes from the oldest ledger still available (plus
// the same margin) instead of failing forever.
func (idx *Indexer) determineStartLedger(lastLedger, oldestLedger uint64) uint64 {
	var desired uint64
	if lastLedger == 0 {
		if idx.startLedger > 0 {
			desired = idx.startLedger
		} else {
			return oldestLedger + oldestLedgerMargin
		}
	} else {
		desired = lastLedger + 1
	}

	if desired < oldestLedger {
		log.Printf(
			"WARNING: next ledger to ingest (%d) is behind the RPC node's retention window (oldest available ledger %d) — events in ledgers %d-%d can no longer be recovered from this RPC node; resuming from %d",
			desired, oldestLedger, desired, oldestLedger-1, oldestLedger+oldestLedgerMargin,
		)
		return oldestLedger + oldestLedgerMargin
	}
	return desired
}
