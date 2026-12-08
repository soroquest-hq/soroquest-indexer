# ADR 0001: At-Least-Once Event Ingestion and Idempotency

## Status
Accepted

## Context
Soroban contract events are polled via the `getEvents` RPC method. RPC nodes can experience network partitions, rate limits, or transient timeouts, and the indexer process itself can crash or be restarted at any point. The indexer must guarantee that no contract events (bounty posted, claimed, completed, cancelled) are permanently skipped, and that duplicate event deliveries — whether from an RPC retry or from reprocessing after a crash — do not corrupt relational database state.

## Decision
1. **Ledger Cursor as Single Source of Progress**:
   - The indexer tracks the next ledger to resume from in the single-row `cursor` table (`last_ledger`).
   - On a cold start (no events ever ingested), the starting ledger is the optional `START_LEDGER` setting if configured, otherwise the RPC node's oldest retained ledger (`getHealth`'s `oldestLedger`) — never ledger 1, which would be outside the node's retention window on a long-lived network and fail forever. If the saved position has itself fallen behind the node's retention window (e.g. the indexer was down longer than the window covers), the gap is unrecoverable from that RPC node; a warning is logged and ingestion resumes from the oldest ledger still available rather than failing forever.
   - stellar-rpc scans at most 10,000 ledgers per `getEvents` request regardless of how many events matched (https://github.com/stellar/stellar-rpc/issues/275), so **a page shorter than the request limit is not proof the caller's whole range was scanned** — only that the request's own (up to 10,000-ledger) window was. Each poll keeps calling `getEvents`, following the RPC's own pagination cursor (a separate, short-lived concept from the database `cursor` table), until the cursor's decoded ledger (stellar-rpc's cursor is a TOID packing the real ledger it scanned through) reaches the response's reported `latestLedger` — the node's current tip, not scan progress. The database cursor is advanced incrementally, after each window proven fully scanned, not only once at the very end, so a crash midway through a long catch-up (which may take many requests) resumes near where it left off instead of rescanning from the start.

2. **Per-Event Atomic Transactions**:
   - Each event is processed in its own transaction: ensure the bounty row exists (reading its title, description and current state from the contract via `simulateTransaction`'s `get_bounty` if this is the first time the indexer has seen this bounty — events themselves don't carry title/description), insert the event row, and apply the event's incremental state change, all committed together.
   - If the contract read needed to create a new bounty row fails, the transaction rolls back entirely — the event is not recorded as processed, so the next poll retries it rather than persisting an incomplete bounty.
   - The ingestion cursor is advanced in a separate transaction only after every event up to that ledger has already been durably committed. A crash between committing an event and advancing the cursor simply causes that event to be seen again on the next poll, which is safe (see idempotency, below).

3. **Idempotent Inserts**:
   - Event insertions use `INSERT ... ON CONFLICT (event_id) DO NOTHING` against a unique constraint on the RPC's own globally unique per-event `id` (migration 005) — not a derived key, since neither `(bounty_id, event_type)` nor `(bounty_id, event_type, ledger)` is guaranteed unique for a contract event.
   - When an insert is a no-op (the event was already recorded), no further state change is applied: reprocessing the same event, or the same batch of events, is a no-op end to end.

## Consequences
- At-least-once delivery, exactly-once effect: the same event may be *seen* by the indexer more than once (RPC retries, or reprocessing after a crash between an event commit and the next cursor advance), but its effect on bounty state is applied at most once, because the effect is gated on a successful, uniquely-constrained event insert.
- Crash-resilient state recovery: on restart, the indexer resumes from the last durably-advanced cursor position; any events at or after that position are re-requested from the RPC and safely no-op if already recorded.
- A bounty's title and description are only ever sourced from the contract directly, never from a placeholder, so a bounty row is either absent or complete — it cannot be half-populated while the indexer retries a failed contract read.
