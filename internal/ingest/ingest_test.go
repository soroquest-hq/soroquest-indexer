package ingest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/soroquest-hq/soroquest-indexer/internal/db"
	"github.com/soroquest-hq/soroquest-indexer/internal/stellar"
	"github.com/stellar/go/keypair"
	"github.com/stellar/go/strkey"
	"github.com/stellar/go/xdr"
)

// testTokenAddr is a syntactically valid contract address, reused as both
// the token field in fake bounty responses and the Client's contractID
// (the fake RPC server below ignores which contract was actually asked
// about and always serves the one bounty it was configured with).
const testTokenAddr = "CDLZFC3SYJYDZT7K67VZ75HPJVIEUVNIXF47ZG2FB2RMQQVU2HHGCYSC"

const testPassphrase = "Test SDF Network ; September 2015"

// --- Postgres integration test setup ---

// setupTestDB connects to the Postgres instance named by DATABASE_URL,
// running the real embedded migrations against it, and truncates its
// tables so each test starts from a clean slate. It skips the test (rather
// than failing) when DATABASE_URL isn't set, since these tests require a
// real database service (provided in CI) and must not touch the production
// database or fail a run on a machine without one configured.
func setupTestDB(t *testing.T) *db.DB {
	t.Helper()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("DATABASE_URL not set; skipping Postgres integration test (CI provides a Postgres service for this)")
	}

	ctx := context.Background()
	database, err := db.Connect(ctx, url)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(database.Close)

	if _, err := database.Pool().Exec(ctx, "TRUNCATE events, bounties RESTART IDENTITY CASCADE"); err != nil {
		t.Fatalf("truncate tables: %v", err)
	}
	return database
}

// contractEvent builds a ContractEvent directly (decoding real event XDR
// into this shape is covered separately by internal/stellar's decoder
// tests; these tests focus on processEvent's database behavior).
func contractEvent(id, eventType string, bountyID, ledger uint64, payload map[string]any) stellar.ContractEvent {
	if payload == nil {
		payload = map[string]any{}
	}
	return stellar.ContractEvent{
		ID: id, Type: eventType, BountyID: bountyID, Ledger: ledger, TxHash: "deadbeef", Payload: payload,
	}
}

// --- fake contract RPC server (serves one canned get_bounty response) ---

type fakeContractBounty struct {
	owner, title, description, token string
	amount                            uint64
	status                            string // contract variant name, e.g. "Open"
	claimant                          *string
	createdAt, claimDeadline          uint64
}

// newFakeContractServer starts an httptest server that answers any
// simulateTransaction call with b encoded the same way a real get_bounty
// simulation result is shaped (verified against live testnet in
// internal/stellar's tests): an ScVal map with Symbol keys, sorted
// alphabetically by field name.
func newFakeContractServer(t *testing.T, b fakeContractBounty) *httptest.Server {
	t.Helper()
	bountyXdr := mustBountyXDR(t, b)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result": map[string]any{
				"latestLedger": 100,
				"results": []map[string]any{
					{"xdr": bountyXdr},
				},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
}

func mustBountyXDR(t *testing.T, b fakeContractBounty) string {
	t.Helper()

	entry := func(key string, val xdr.ScVal) xdr.ScMapEntry {
		k := xdr.ScSymbol(key)
		return xdr.ScMapEntry{Key: xdr.ScVal{Type: xdr.ScValTypeScvSymbol, Sym: &k}, Val: val}
	}

	claimantVal := xdr.ScVal{Type: xdr.ScValTypeScvVoid}
	if b.claimant != nil {
		claimantVal = scvAddr(t, *b.claimant)
	}

	m := xdr.ScMap{
		entry("amount", scvI128Val(0, b.amount)),
		entry("claim_deadline", scvU64Val(b.claimDeadline)),
		entry("claimant", claimantVal),
		entry("created_at", scvU64Val(b.createdAt)),
		entry("description", scvStrVal(b.description)),
		entry("id", scvU64Val(1)),
		entry("owner", scvAddr(t, b.owner)),
		entry("status", scvVecVal(scvSymVal(b.status))),
		entry("title", scvStrVal(b.title)),
		entry("token", scvAddr(t, b.token)),
	}
	mPtr := &m
	return mustB64XDR(t, xdr.ScVal{Type: xdr.ScValTypeScvMap, Map: &mPtr})
}

func mustB64XDR(t *testing.T, v xdr.ScVal) string {
	t.Helper()
	raw, err := v.MarshalBinary()
	if err != nil {
		t.Fatalf("marshal scval: %v", err)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func scvSymVal(s string) xdr.ScVal {
	sym := xdr.ScSymbol(s)
	return xdr.ScVal{Type: xdr.ScValTypeScvSymbol, Sym: &sym}
}

func scvU64Val(v uint64) xdr.ScVal {
	u := xdr.Uint64(v)
	return xdr.ScVal{Type: xdr.ScValTypeScvU64, U64: &u}
}

func scvStrVal(s string) xdr.ScVal {
	str := xdr.ScString(s)
	return xdr.ScVal{Type: xdr.ScValTypeScvString, Str: &str}
}

func scvI128Val(hi int64, lo uint64) xdr.ScVal {
	parts := xdr.Int128Parts{Hi: xdr.Int64(hi), Lo: xdr.Uint64(lo)}
	return xdr.ScVal{Type: xdr.ScValTypeScvI128, I128: &parts}
}

func scvVecVal(vals ...xdr.ScVal) xdr.ScVal {
	vec := xdr.ScVec(vals)
	vecPtr := &vec
	return xdr.ScVal{Type: xdr.ScValTypeScvVec, Vec: &vecPtr}
}

func scvAddr(t *testing.T, address string) xdr.ScVal {
	t.Helper()
	var scAddr xdr.ScAddress
	if strings.HasPrefix(address, "C") {
		raw, err := strkey.Decode(strkey.VersionByteContract, address)
		if err != nil {
			t.Fatalf("decode contract address: %v", err)
		}
		var h xdr.Hash
		copy(h[:], raw)
		scAddr, err = xdr.NewScAddress(xdr.ScAddressTypeScAddressTypeContract, xdr.ContractId(h))
		if err != nil {
			t.Fatalf("new sc address: %v", err)
		}
	} else {
		accountID, err := xdr.AddressToAccountId(address)
		if err != nil {
			t.Fatalf("address to account id: %v", err)
		}
		scAddr, err = xdr.NewScAddress(xdr.ScAddressTypeScAddressTypeAccount, accountID)
		if err != nil {
			t.Fatalf("new sc address: %v", err)
		}
	}
	return xdr.ScVal{Type: xdr.ScValTypeScvAddress, Address: &scAddr}
}

// --- integration tests ---

func TestProcessEvent_PostedOnEmptyDB(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	owner, err := keypair.Random()
	if err != nil {
		t.Fatalf("generate owner keypair: %v", err)
	}

	server := newFakeContractServer(t, fakeContractBounty{
		owner: owner.Address(), title: "Fix the bug", description: "A real bug, not a placeholder",
		token: testTokenAddr, amount: 5_000_000, status: "Open", createdAt: 100,
	})
	defer server.Close()
	rpc := stellar.NewClient(server.URL, testTokenAddr, testPassphrase)

	evt := contractEvent("evt-1", "posted", 1, 100, nil)
	if err := processEvent(ctx, database, rpc, evt); err != nil {
		t.Fatalf("processEvent: %v", err)
	}

	b, err := database.GetBounty(ctx, 1)
	if err != nil {
		t.Fatalf("GetBounty: %v", err)
	}
	if b.Title != "Fix the bug" || b.Description != "A real bug, not a placeholder" {
		t.Errorf("title/description not read from the contract: %+v", b)
	}
	if b.Owner != owner.Address() {
		t.Errorf("owner = %q, want %q", b.Owner, owner.Address())
	}
	if b.Status != "open" {
		t.Errorf("status = %q, want open", b.Status)
	}
	if b.Claimant != nil {
		t.Errorf("claimant = %v, want nil", *b.Claimant)
	}

	events, err := database.ListEventsByBounty(ctx, 1)
	if err != nil {
		t.Fatalf("ListEventsByBounty: %v", err)
	}
	if len(events) != 1 || events[0].EventID != "evt-1" || events[0].EventType != "posted" {
		t.Fatalf("unexpected events: %+v", events)
	}
}

func TestProcessEvent_FullSequence_Completed(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	owner, _ := keypair.Random()
	claimant, _ := keypair.Random()

	server := newFakeContractServer(t, fakeContractBounty{
		owner: owner.Address(), title: "T", description: "D",
		token: testTokenAddr, amount: 1_000, status: "Open",
	})
	defer server.Close()
	rpc := stellar.NewClient(server.URL, testTokenAddr, testPassphrase)

	process := func(evt stellar.ContractEvent) {
		if err := processEvent(ctx, database, rpc, evt); err != nil {
			t.Fatalf("processEvent %s: %v", evt.ID, err)
		}
	}
	process(contractEvent("evt-1", "posted", 2, 100, nil))
	process(contractEvent("evt-2", "claimed", 2, 101, map[string]any{"claimant": claimant.Address()}))
	process(contractEvent("evt-3", "completed", 2, 102, nil))

	b, err := database.GetBounty(ctx, 2)
	if err != nil {
		t.Fatalf("GetBounty: %v", err)
	}
	if b.Status != "completed" {
		t.Errorf("status = %q, want completed", b.Status)
	}
	if b.Claimant == nil || *b.Claimant != claimant.Address() {
		t.Errorf("claimant = %v, want %s (must be preserved through completion)", b.Claimant, claimant.Address())
	}

	events, err := database.ListEventsByBounty(ctx, 2)
	if err != nil {
		t.Fatalf("ListEventsByBounty: %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("got %d events, want 3 (posted, claimed, completed)", len(events))
	}
}

func TestProcessEvent_Cancelled_ClearsClaimant(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	owner, _ := keypair.Random()
	claimant, _ := keypair.Random()

	server := newFakeContractServer(t, fakeContractBounty{
		owner: owner.Address(), title: "T", description: "D",
		token: testTokenAddr, amount: 1_000, status: "Open",
	})
	defer server.Close()
	rpc := stellar.NewClient(server.URL, testTokenAddr, testPassphrase)

	process := func(evt stellar.ContractEvent) {
		if err := processEvent(ctx, database, rpc, evt); err != nil {
			t.Fatalf("processEvent %s: %v", evt.ID, err)
		}
	}
	process(contractEvent("evt-1", "posted", 3, 100, nil))
	process(contractEvent("evt-2", "claimed", 3, 101, map[string]any{"claimant": claimant.Address()}))
	process(contractEvent("evt-3", "cancelled", 3, 102, nil))

	b, err := database.GetBounty(ctx, 3)
	if err != nil {
		t.Fatalf("GetBounty: %v", err)
	}
	if b.Status != "cancelled" {
		t.Errorf("status = %q, want cancelled", b.Status)
	}
	if b.Claimant != nil {
		t.Errorf("claimant = %v, want nil (the contract clears the claimant on cancellation)", *b.Claimant)
	}
}

func TestProcessEvent_SameBatchTwice_Idempotent(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	owner, _ := keypair.Random()
	claimant, _ := keypair.Random()

	server := newFakeContractServer(t, fakeContractBounty{
		owner: owner.Address(), title: "T", description: "D",
		token: testTokenAddr, amount: 1_000, status: "Open",
	})
	defer server.Close()
	rpc := stellar.NewClient(server.URL, testTokenAddr, testPassphrase)

	batch := []stellar.ContractEvent{
		contractEvent("evt-1", "posted", 4, 100, nil),
		contractEvent("evt-2", "claimed", 4, 101, map[string]any{"claimant": claimant.Address()}),
	}

	processBatch := func() {
		for _, evt := range batch {
			if err := processEvent(ctx, database, rpc, evt); err != nil {
				t.Fatalf("processEvent %s: %v", evt.ID, err)
			}
		}
	}
	processBatch()
	processBatch() // reprocessing the same batch must change nothing

	b, err := database.GetBounty(ctx, 4)
	if err != nil {
		t.Fatalf("GetBounty: %v", err)
	}
	if b.Status != "claimed" || b.Claimant == nil || *b.Claimant != claimant.Address() {
		t.Errorf("unexpected bounty state after reprocessing the same batch: %+v", b)
	}

	events, err := database.ListEventsByBounty(ctx, 4)
	if err != nil {
		t.Fatalf("ListEventsByBounty: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("got %d events after processing the same batch twice, want 2 (no duplicates)", len(events))
	}
}
