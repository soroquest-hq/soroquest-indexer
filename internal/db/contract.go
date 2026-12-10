package db

import (
	"context"
	"errors"
	"fmt"
	"log"

	"github.com/jackc/pgx/v5"
)

// ErrContractIDMismatch is returned by EnsureContractID when the database
// cannot be safely used with the given contract ID.
var ErrContractIDMismatch = errors.New("contract id mismatch")

// EnsureContractID checks that this database belongs to contractID, the
// configured CONTRACT_ID, recording it on a genuinely fresh database.
//
// Bounty IDs restart at 1 on every new contract deployment, so a database
// seeded from one contract cannot be reused for another without silently
// colliding bounty IDs across unrelated contracts. Three cases:
//   - No stored contract_id and no existing bounty rows: a genuinely fresh
//     database. Record contractID and proceed.
//   - No stored contract_id but existing bounty rows: this database was
//     populated before contract-id tracking existed (or by a build that
//     predates it). It is not safe to assume those rows belong to
//     contractID, so refuse and let an operator decide (record the
//     correct id manually, or start from an empty database).
//   - A stored contract_id that differs from contractID: refuse.
func (d *DB) EnsureContractID(ctx context.Context, contractID string) error {
	var stored string
	err := d.pool.QueryRow(ctx, `SELECT contract_id FROM contract_meta WHERE id = 1`).Scan(&stored)
	if err == nil {
		if stored != contractID {
			return fmt.Errorf(
				"%w: this database was indexed from contract %s, but CONTRACT_ID is set to %s; bounty IDs restart on a new contract, so reusing this database would silently mix the two — start from a fresh database instead",
				ErrContractIDMismatch, stored, contractID,
			)
		}
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("read stored contract id: %w", err)
	}

	var bountyCount int
	if err := d.pool.QueryRow(ctx, `SELECT COUNT(*) FROM bounties`).Scan(&bountyCount); err != nil {
		return fmt.Errorf("count existing bounties: %w", err)
	}
	if bountyCount > 0 {
		return fmt.Errorf(
			"%w: this database already has %d bounty row(s) but no recorded contract id (it predates contract-id tracking); refusing to start against CONTRACT_ID=%s without confirming that data actually came from this contract — record the correct contract_id in contract_meta manually, or start from a fresh database",
			ErrContractIDMismatch, bountyCount, contractID,
		)
	}

	if _, err := d.pool.Exec(ctx, `INSERT INTO contract_meta (id, contract_id) VALUES (1, $1)`, contractID); err != nil {
		return fmt.Errorf("record contract id: %w", err)
	}
	log.Printf("contract id %s recorded for this database", contractID)
	return nil
}
