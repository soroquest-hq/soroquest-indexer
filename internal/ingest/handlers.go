package ingest

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/big"

	"github.com/jackc/pgx/v5"
	"github.com/soroquest-hq/soroquest-indexer/internal/db"
	"github.com/soroquest-hq/soroquest-indexer/internal/stellar"
)

// processEvent durably applies one contract event: it ensures the bounty row
// exists (fetching it from the contract if this is the first event the
// indexer has seen for it), records the event itself, and applies the
// event's state change — all in one transaction, so a crash can't leave the
// event row, the bounty row and the cursor inconsistent with each other.
//
// Processing is idempotent: if this exact event (by its RPC event id) has
// already been recorded, nothing further happens.
func processEvent(ctx context.Context, database *db.DB, rpc *stellar.Client, evt stellar.ContractEvent) error {
	log.Printf("Processing event %s (%s) for bounty %d at ledger %d", evt.ID, evt.Type, evt.BountyID, evt.Ledger)

	tx, err := database.Pool().Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx for event %s: %w", evt.ID, err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op once committed

	// The event row has a foreign key on bounty_id, so the bounty must exist
	// before the event can be inserted. If this is the first event the
	// indexer has seen for this bounty, fetch its full current state
	// (including title/description, which events don't carry) directly from
	// the contract, rather than writing a placeholder.
	created, err := ensureBountyExists(ctx, database, tx, rpc, evt)
	if err != nil {
		return fmt.Errorf("ensure bounty %d exists: %w", evt.BountyID, err)
	}

	inserted, err := database.InsertEvent(ctx, tx, db.Event{
		EventID:   evt.ID,
		BountyID:  evt.BountyID,
		EventType: evt.Type,
		Ledger:    evt.Ledger,
		TxHash:    evt.TxHash,
		Payload:   evt.Payload,
	})
	if err != nil {
		return fmt.Errorf("insert event %s: %w", evt.ID, err)
	}
	if !inserted {
		// Already processed before: commit the no-op (ensureBountyExists may
		// have done nothing but a cheap SELECT) and stop. Re-applying the
		// state change below would be redundant at best, and if the bounty
		// was just freshly created by ensureBountyExists, it would be wrong.
		return tx.Commit(ctx)
	}

	// If ensureBountyExists just created this row from the contract's
	// current state, that state is already authoritative — possibly further
	// ahead than this one event, if the indexer is catching up after a gap.
	// Re-applying this event's own incremental change on top of it could
	// move the bounty backwards (e.g. force status back to "claimed" after
	// it has already been completed). Only apply the incremental change when
	// the bounty already existed before this event.
	if !created {
		if err := applyEvent(ctx, database, tx, evt); err != nil {
			return fmt.Errorf("apply event %s: %w", evt.ID, err)
		}
	}

	return tx.Commit(ctx)
}

// ensureBountyExists makes sure a row for the triggering event's bounty
// exists, creating it if this is the first time the indexer has seen it. It
// reports created=true when it had to do so.
//
// The contract guarantees "posted" is always a bounty's first-ever event, so
// the new row's mutable fields (status, claimant, deadlines, rejection
// count, submission link) are seeded from that event's own payload — its
// state at the moment it was posted — rather than from the contract's
// current state. Seeding from "now" would be wrong when catching up a
// backlog: if several of this bounty's later events (e.g. two rejections)
// already happened on-chain before the indexer got to them, the contract's
// current state already reflects them, and applyEvent would then double
// count their increments when it replays those same events on top. Only
// fields the contract never updates after posting (owner/title/description/
// amount/token/arbiter/review_window/created_at) come from the contract
// read, since "posted" doesn't carry title/description at all.
func ensureBountyExists(ctx context.Context, database *db.DB, tx pgx.Tx, rpc *stellar.Client, evt stellar.ContractEvent) (created bool, err error) {
	bountyID := evt.BountyID
	_, err = database.GetBountyTx(ctx, tx, bountyID)
	if err == nil {
		return false, nil
	}
	if !errors.Is(err, db.ErrBountyNotFound) {
		// A real failure (e.g. connectivity) — do not treat it as "the
		// bounty doesn't exist" and overwrite it with a fresh contract read.
		return false, err
	}

	contractBounty, err := rpc.GetBountyFromContract(ctx, bountyID)
	if err != nil {
		// Retry later instead of saving incomplete data: returning here
		// rolls back the whole transaction, so neither the bounty nor the
		// event that triggered this gets recorded. The next ingestion tick
		// will see the same event again and retry.
		return false, fmt.Errorf("read bounty %d from contract: %w", bountyID, err)
	}

	b := db.Bounty{
		ID:           bountyID,
		Owner:        contractBounty.Owner,
		Title:        contractBounty.Title,
		Description:  contractBounty.Description,
		Amount:       contractBounty.Amount,
		Token:        contractBounty.Token,
		Arbiter:      contractBounty.Arbiter,
		ReviewWindow: contractBounty.ReviewWindow,
		CreatedAt:    contractBounty.CreatedAt,
	}

	if evt.Type == "posted" {
		claimDeadline, _ := evt.Payload["claim_deadline"].(uint64)
		b.Status = "open"
		b.ClaimDeadline = claimDeadline
	} else {
		// Should not happen on a real contract, since "posted" is always
		// first. Fall back to the contract's current snapshot rather than
		// refusing to record the bounty at all.
		log.Printf("WARNING: bounty %d first seen via %q event, not \"posted\" — seeding from current contract state", bountyID, evt.Type)
		b.Status = contractBounty.Status
		b.Claimant = contractBounty.Claimant
		b.ClaimDeadline = contractBounty.ClaimDeadline
		b.ReviewEnds = contractBounty.ReviewEnds
		b.DisputeEnds = contractBounty.DisputeEnds
		b.RejectionCount = contractBounty.RejectionCount
		b.SubmissionLink = contractBounty.SubmissionLink
		b.LastRejectionReason = contractBounty.LastRejectionReason
	}

	if err := database.InsertBounty(ctx, tx, b); err != nil {
		return false, fmt.Errorf("insert bounty %d: %w", bountyID, err)
	}
	return true, nil
}

// applyEvent updates a bounty that already exists in the database to
// reflect one new event. Every case but "posted" loads the bounty's full
// current row first and mutates only the fields the event actually
// changes, so UpdateBounty's write never clobbers a mutable column this
// event doesn't know about with a zero value.
func applyEvent(ctx context.Context, database *db.DB, tx pgx.Tx, evt stellar.ContractEvent) error {
	if evt.Type == "posted" {
		// The bounty already existed, so a prior event already created it
		// with the correct contract-sourced state; nothing further to do.
		return nil
	}

	existing, err := database.GetBountyTx(ctx, tx, evt.BountyID)
	if err != nil {
		return fmt.Errorf("load bounty %d: %w", evt.BountyID, err)
	}
	b := existing

	switch evt.Type {
	case "claimed":
		claimant, _ := evt.Payload["claimant"].(string)
		b.Status = "claimed"
		b.Claimant = &claimant

	case "submitted":
		claimant, _ := evt.Payload["claimant"].(string)
		link, _ := evt.Payload["link"].(string)
		reviewEnds, _ := evt.Payload["review_ends"].(uint64)
		b.Status = "submitted"
		b.Claimant = &claimant
		b.SubmissionLink = &link
		b.ReviewEnds = reviewEnds

	case "rejected":
		// Payload: (reason, new_deadline). new_deadline is the resulting
		// claim_deadline on the first rejection; on a second rejection it is
		// the dispute_ends the "disputed" event (which always immediately
		// follows, in the same transaction) sets instead — so only the
		// first rejection writes it here as claim_deadline.
		reason, _ := evt.Payload["reason"].(string)
		newDeadline, _ := evt.Payload["new_deadline"].(uint64)
		b.RejectionCount = existing.RejectionCount + 1
		b.LastRejectionReason = &reason
		if b.RejectionCount == 1 {
			b.Status = "claimed"
			b.ClaimDeadline = newDeadline
		}

	case "disputed":
		disputeEnds, _ := evt.Payload["dispute_ends"].(uint64)
		b.Status = "disputed"
		b.DisputeEnds = disputeEnds

	case "resolved":
		// Payload: (claimant_amount, owner_amount). Completed if the
		// claimant received anything, otherwise cancelled (resolve_dispute
		// paying the owner, or an even split_unresolved giving the
		// claimant's share to a claimant who happens to receive 0).
		claimantAmount, _ := evt.Payload["claimant_amount"].(string)
		if positiveAmount(claimantAmount) {
			b.Status = "completed"
		} else {
			b.Status = "cancelled"
		}

	case "completed":
		b.Status = "completed"
		// Claimant is preserved (not cleared) through completion.

	case "cancelled":
		// The contract clears the claimant on cancellation.
		b.Status = "cancelled"
		b.Claimant = nil

	default:
		return fmt.Errorf("unknown event type %q", evt.Type)
	}

	return database.UpdateBounty(ctx, tx, b)
}

// positiveAmount reports whether s, a decimal i128 string from the
// decoder, represents a value greater than zero. Parsed with math/big
// since an escrowed amount can exceed 64 bits.
func positiveAmount(s string) bool {
	amount, ok := new(big.Int).SetString(s, 10)
	return ok && amount.Sign() > 0
}
