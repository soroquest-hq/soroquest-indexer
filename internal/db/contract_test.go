package db

import (
	"context"
	"errors"
	"os"
	"testing"
)

// setupContractTestDB connects to the Postgres instance named by
// DATABASE_URL, running the real embedded migrations against it, and
// truncates the tables EnsureContractID touches so each test starts from a
// clean slate. It skips (rather than fails) when DATABASE_URL isn't set,
// the same convention internal/ingest's Postgres tests use.
func setupContractTestDB(t *testing.T) *DB {
	t.Helper()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("DATABASE_URL not set; skipping Postgres integration test (CI provides a Postgres service for this)")
	}

	ctx := context.Background()
	database, err := Connect(ctx, url)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(database.Close)

	if _, err := database.Pool().Exec(ctx, "TRUNCATE events, bounties, contract_meta RESTART IDENTITY CASCADE"); err != nil {
		t.Fatalf("truncate tables: %v", err)
	}
	return database
}

func TestEnsureContractID_FreshDatabase_RecordsIt(t *testing.T) {
	database := setupContractTestDB(t)
	ctx := context.Background()

	if err := database.EnsureContractID(ctx, "CONTRACTONE"); err != nil {
		t.Fatalf("EnsureContractID on a fresh database: %v", err)
	}

	var stored string
	if err := database.Pool().QueryRow(ctx, `SELECT contract_id FROM contract_meta WHERE id = 1`).Scan(&stored); err != nil {
		t.Fatalf("read back stored contract id: %v", err)
	}
	if stored != "CONTRACTONE" {
		t.Errorf("stored contract id = %q, want CONTRACTONE", stored)
	}
}

func TestEnsureContractID_MatchingID_Succeeds(t *testing.T) {
	database := setupContractTestDB(t)
	ctx := context.Background()

	if err := database.EnsureContractID(ctx, "CONTRACTONE"); err != nil {
		t.Fatalf("first EnsureContractID: %v", err)
	}
	if err := database.EnsureContractID(ctx, "CONTRACTONE"); err != nil {
		t.Fatalf("second EnsureContractID with the same id should succeed: %v", err)
	}
}

func TestEnsureContractID_DifferentID_Refused(t *testing.T) {
	database := setupContractTestDB(t)
	ctx := context.Background()

	if err := database.EnsureContractID(ctx, "CONTRACTONE"); err != nil {
		t.Fatalf("first EnsureContractID: %v", err)
	}
	err := database.EnsureContractID(ctx, "CONTRACTTWO")
	if !errors.Is(err, ErrContractIDMismatch) {
		t.Fatalf("EnsureContractID with a different id = %v, want ErrContractIDMismatch", err)
	}
}

func TestEnsureContractID_ExistingDataNoStoredID_Refused(t *testing.T) {
	database := setupContractTestDB(t)
	ctx := context.Background()

	// Simulate a database populated before contract-id tracking existed:
	// a bounty row, but no contract_meta row.
	const insertBounty = `
		INSERT INTO bounties (id, owner, title, description, amount, token, status, created_at)
		VALUES (999, 'GTEST', 'T', 'D', 100, 'CTOKEN', 'open', 1)
	`
	if _, err := database.Pool().Exec(ctx, insertBounty); err != nil {
		t.Fatalf("seed pre-existing bounty row: %v", err)
	}

	err := database.EnsureContractID(ctx, "ANYCONTRACT")
	if !errors.Is(err, ErrContractIDMismatch) {
		t.Fatalf("EnsureContractID on a database with data but no stored id = %v, want ErrContractIDMismatch", err)
	}
}
