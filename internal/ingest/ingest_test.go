package ingest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/soroquest-hq/soroquest-indexer/internal/db"
	"github.com/soroquest-hq/soroquest-indexer/internal/stellar"
	"github.com/stellar/go/keypair"
	"github.com/stellar/go/strkey"
	"github.com/stellar/go/toid"
	"github.com/stellar/go/xdr"
)

// testTokenAddr is a syntactically valid contract address, reused as both
// the token field in fake bounty responses and the Client's contractID
// (the fake RPC server below ignores which contract was actually asked
// about and always serves the one bounty it was configured with).
const testTokenAddr = "CDLZFC3SYJYDZT7K67VZ75HPJVIEUVNIXF47ZG2FB2RMQQVU2HHGCYSC"

// testArbiterAddr is used as fakeContractBounty's default arbiter when a
// test doesn't care about its value.
const testArbiterAddr = "GBSRXSWZ4TQ72PYUH5WYYRL656LCIUWIY4F6U7ZVWWRZPTOO4ZCFILVX"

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
	amount                           uint64
	status                           string // contract variant name, e.g. "Open"
	claimant                         *string
	createdAt, claimDeadline         uint64
	// Phase 4A fields. arbiter defaults to testArbiterAddr when empty; the
	// rest default to their zero value, which is what a freshly posted
	// bounty has.
	arbiter                         string
	reviewWindow, reviewEnds        uint64
	disputeEnds                     uint64
	rejectionCount                  uint32
	submissionLink, rejectionReason *string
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

	arbiter := b.arbiter
	if arbiter == "" {
		arbiter = testArbiterAddr
	}

	submissionLinkVal := xdr.ScVal{Type: xdr.ScValTypeScvVoid}
	if b.submissionLink != nil {
		submissionLinkVal = scvStrVal(*b.submissionLink)
	}
	rejectionReasonVal := xdr.ScVal{Type: xdr.ScValTypeScvVoid}
	if b.rejectionReason != nil {
		rejectionReasonVal = scvStrVal(*b.rejectionReason)
	}

	m := xdr.ScMap{
		entry("amount", scvI128Val(0, b.amount)),
		entry("arbiter", scvAddr(t, arbiter)),
		entry("claim_deadline", scvU64Val(b.claimDeadline)),
		entry("claimant", claimantVal),
		entry("created_at", scvU64Val(b.createdAt)),
		entry("description", scvStrVal(b.description)),
		entry("dispute_ends", scvU64Val(b.disputeEnds)),
		entry("id", scvU64Val(1)),
		entry("last_rejection_reason", rejectionReasonVal),
		entry("owner", scvAddr(t, b.owner)),
		entry("rejection_count", scvU32Val(b.rejectionCount)),
		entry("review_ends", scvU64Val(b.reviewEnds)),
		entry("review_window", scvU64Val(b.reviewWindow)),
		entry("status", scvVecVal(scvSymVal(b.status))),
		entry("submission_link", submissionLinkVal),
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

func scvU32Val(v uint32) xdr.ScVal {
	u := xdr.Uint32(v)
	return xdr.ScVal{Type: xdr.ScValTypeScvU32, U32: &u}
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

// --- Phase 4A: submission review and dispute lifecycle paths ---

func TestProcessEvent_Approved(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	owner, _ := keypair.Random()
	claimant, _ := keypair.Random()

	server := newFakeContractServer(t, fakeContractBounty{
		owner: owner.Address(), title: "T", description: "D",
		token: testTokenAddr, amount: 1_000, status: "Open", reviewWindow: 100,
	})
	defer server.Close()
	rpc := stellar.NewClient(server.URL, testTokenAddr, testPassphrase)

	process := func(evt stellar.ContractEvent) {
		if err := processEvent(ctx, database, rpc, evt); err != nil {
			t.Fatalf("processEvent %s: %v", evt.ID, err)
		}
	}
	process(contractEvent("evt-1", "posted", 10, 100, nil))
	process(contractEvent("evt-2", "claimed", 10, 101, map[string]any{"claimant": claimant.Address()}))
	process(contractEvent("evt-3", "submitted", 10, 102, map[string]any{
		"claimant": claimant.Address(), "link": "https://example.com/pr/1", "review_ends": uint64(202),
	}))
	// Owner approves well before review_ends: approve_completion emits
	// "completed" just like release_after_review does.
	process(contractEvent("evt-4", "completed", 10, 103, nil))

	b, err := database.GetBounty(ctx, 10)
	if err != nil {
		t.Fatalf("GetBounty: %v", err)
	}
	if b.Status != "completed" {
		t.Errorf("status = %q, want completed", b.Status)
	}
	if b.Claimant == nil || *b.Claimant != claimant.Address() {
		t.Errorf("claimant = %v, want %s (preserved through completion)", b.Claimant, claimant.Address())
	}
	if b.SubmissionLink == nil || *b.SubmissionLink != "https://example.com/pr/1" {
		t.Errorf("submission_link = %v, want the submitted link", b.SubmissionLink)
	}
}

func TestProcessEvent_ReleasedAfterReview(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	owner, _ := keypair.Random()
	claimant, _ := keypair.Random()

	server := newFakeContractServer(t, fakeContractBounty{
		owner: owner.Address(), title: "T", description: "D",
		token: testTokenAddr, amount: 1_000, status: "Open", reviewWindow: 100,
	})
	defer server.Close()
	rpc := stellar.NewClient(server.URL, testTokenAddr, testPassphrase)

	process := func(evt stellar.ContractEvent) {
		if err := processEvent(ctx, database, rpc, evt); err != nil {
			t.Fatalf("processEvent %s: %v", evt.ID, err)
		}
	}
	process(contractEvent("evt-1", "posted", 11, 100, nil))
	process(contractEvent("evt-2", "claimed", 11, 101, map[string]any{"claimant": claimant.Address()}))
	process(contractEvent("evt-3", "submitted", 11, 102, map[string]any{
		"claimant": claimant.Address(), "link": "https://example.com/pr/2", "review_ends": uint64(202),
	}))
	// Nobody acted before review_ends: release_after_review (permissionless)
	// emits the same "completed" event approve_completion does.
	process(contractEvent("evt-4", "completed", 11, 300, nil))

	b, err := database.GetBounty(ctx, 11)
	if err != nil {
		t.Fatalf("GetBounty: %v", err)
	}
	if b.Status != "completed" {
		t.Errorf("status = %q, want completed", b.Status)
	}
	if b.ReviewEnds != 202 {
		t.Errorf("review_ends = %d, want 202 (preserved through completion)", b.ReviewEnds)
	}
}

func TestProcessEvent_RejectedOnceThenApproved(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	owner, _ := keypair.Random()
	claimant, _ := keypair.Random()

	server := newFakeContractServer(t, fakeContractBounty{
		owner: owner.Address(), title: "T", description: "D",
		token: testTokenAddr, amount: 1_000, status: "Open", reviewWindow: 100,
	})
	defer server.Close()
	rpc := stellar.NewClient(server.URL, testTokenAddr, testPassphrase)

	process := func(evt stellar.ContractEvent) {
		if err := processEvent(ctx, database, rpc, evt); err != nil {
			t.Fatalf("processEvent %s: %v", evt.ID, err)
		}
	}
	process(contractEvent("evt-1", "posted", 12, 100, nil))
	process(contractEvent("evt-2", "claimed", 12, 101, map[string]any{"claimant": claimant.Address()}))
	process(contractEvent("evt-3", "submitted", 12, 102, map[string]any{
		"claimant": claimant.Address(), "link": "https://example.com/v1", "review_ends": uint64(202),
	}))
	process(contractEvent("evt-4", "rejected", 12, 150, map[string]any{
		"reason": "needs more work", "new_deadline": uint64(500),
	}))
	process(contractEvent("evt-5", "submitted", 12, 160, map[string]any{
		"claimant": claimant.Address(), "link": "https://example.com/v2", "review_ends": uint64(260),
	}))
	process(contractEvent("evt-6", "completed", 12, 200, nil))

	b, err := database.GetBounty(ctx, 12)
	if err != nil {
		t.Fatalf("GetBounty: %v", err)
	}
	if b.Status != "completed" {
		t.Errorf("status = %q, want completed", b.Status)
	}
	if b.RejectionCount != 1 {
		t.Errorf("rejection_count = %d, want 1", b.RejectionCount)
	}
	if b.LastRejectionReason == nil || *b.LastRejectionReason != "needs more work" {
		t.Errorf("last_rejection_reason = %v, want \"needs more work\"", b.LastRejectionReason)
	}
	if b.ClaimDeadline != 500 {
		t.Errorf("claim_deadline = %d, want 500 (set by the first rejection)", b.ClaimDeadline)
	}
	if b.SubmissionLink == nil || *b.SubmissionLink != "https://example.com/v2" {
		t.Errorf("submission_link = %v, want the resubmitted link", b.SubmissionLink)
	}
}

// driveToDisputed replays the event sequence for a bounty rejected twice:
// posted, claimed, submitted, rejected (1st), submitted (2nd), rejected
// (2nd), disputed. Returns the bounty id.
func driveToDisputed(t *testing.T, ctx context.Context, database *db.DB, rpc *stellar.Client, bountyID uint64, claimant string) {
	t.Helper()
	process := func(evt stellar.ContractEvent) {
		if err := processEvent(ctx, database, rpc, evt); err != nil {
			t.Fatalf("processEvent %s: %v", evt.ID, err)
		}
	}
	process(contractEvent("evt-1", "posted", bountyID, 100, nil))
	process(contractEvent("evt-2", "claimed", bountyID, 101, map[string]any{"claimant": claimant}))
	process(contractEvent("evt-3", "submitted", bountyID, 102, map[string]any{
		"claimant": claimant, "link": "https://example.com/v1", "review_ends": uint64(202),
	}))
	process(contractEvent("evt-4", "rejected", bountyID, 150, map[string]any{
		"reason": "not good enough", "new_deadline": uint64(500),
	}))
	process(contractEvent("evt-5", "submitted", bountyID, 160, map[string]any{
		"claimant": claimant, "link": "https://example.com/v2", "review_ends": uint64(260),
	}))
	process(contractEvent("evt-6", "rejected", bountyID, 270, map[string]any{
		"reason": "still not good", "new_deadline": uint64(360), // this is the dispute end, not a claim deadline
	}))
	process(contractEvent("evt-7", "disputed", bountyID, 270, map[string]any{
		"dispute_ends": uint64(360),
	}))
}

func TestProcessEvent_DisputedThenResolved_PayClaimant(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	owner, _ := keypair.Random()
	claimant, _ := keypair.Random()

	server := newFakeContractServer(t, fakeContractBounty{
		owner: owner.Address(), title: "T", description: "D",
		token: testTokenAddr, amount: 1_000, status: "Open", reviewWindow: 100,
	})
	defer server.Close()
	rpc := stellar.NewClient(server.URL, testTokenAddr, testPassphrase)

	driveToDisputed(t, ctx, database, rpc, 13, claimant.Address())

	disputed, err := database.GetBounty(ctx, 13)
	if err != nil {
		t.Fatalf("GetBounty after dispute: %v", err)
	}
	if disputed.Status != "disputed" || disputed.DisputeEnds != 360 || disputed.RejectionCount != 2 {
		t.Fatalf("unexpected bounty after dispute: %+v", disputed)
	}

	// Arbiter resolves in the claimant's favor.
	if err := processEvent(ctx, database, rpc, contractEvent("evt-8", "resolved", 13, 300, map[string]any{
		"claimant_amount": "1000", "owner_amount": "0",
	})); err != nil {
		t.Fatalf("processEvent resolved: %v", err)
	}

	b, err := database.GetBounty(ctx, 13)
	if err != nil {
		t.Fatalf("GetBounty: %v", err)
	}
	if b.Status != "completed" {
		t.Errorf("status = %q, want completed", b.Status)
	}
	if b.Claimant == nil || *b.Claimant != claimant.Address() {
		t.Errorf("claimant = %v, want %s (kept through dispute resolution)", b.Claimant, claimant.Address())
	}
}

func TestProcessEvent_DisputedThenResolved_PayOwner(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	owner, _ := keypair.Random()
	claimant, _ := keypair.Random()

	server := newFakeContractServer(t, fakeContractBounty{
		owner: owner.Address(), title: "T", description: "D",
		token: testTokenAddr, amount: 1_000, status: "Open", reviewWindow: 100,
	})
	defer server.Close()
	rpc := stellar.NewClient(server.URL, testTokenAddr, testPassphrase)

	driveToDisputed(t, ctx, database, rpc, 14, claimant.Address())

	// Arbiter resolves in the owner's favor.
	if err := processEvent(ctx, database, rpc, contractEvent("evt-8", "resolved", 14, 300, map[string]any{
		"claimant_amount": "0", "owner_amount": "1000",
	})); err != nil {
		t.Fatalf("processEvent resolved: %v", err)
	}

	b, err := database.GetBounty(ctx, 14)
	if err != nil {
		t.Fatalf("GetBounty: %v", err)
	}
	if b.Status != "cancelled" {
		t.Errorf("status = %q, want cancelled", b.Status)
	}
	if b.Claimant == nil || *b.Claimant != claimant.Address() {
		t.Errorf("claimant = %v, want %s (the \"resolved\" event, unlike \"cancelled\", must keep the claimant)", b.Claimant, claimant.Address())
	}
}

func TestProcessEvent_DisputedThenSplit(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	owner, _ := keypair.Random()
	claimant, _ := keypair.Random()

	server := newFakeContractServer(t, fakeContractBounty{
		owner: owner.Address(), title: "T", description: "D",
		token: testTokenAddr, amount: 1_000, status: "Open", reviewWindow: 100,
	})
	defer server.Close()
	rpc := stellar.NewClient(server.URL, testTokenAddr, testPassphrase)

	driveToDisputed(t, ctx, database, rpc, 15, claimant.Address())

	// Nobody resolved before dispute_ends: split_unresolved divides the
	// amount, with the odd unit to the claimant.
	if err := processEvent(ctx, database, rpc, contractEvent("evt-8", "resolved", 15, 400, map[string]any{
		"claimant_amount": "500", "owner_amount": "500",
	})); err != nil {
		t.Fatalf("processEvent resolved: %v", err)
	}

	b, err := database.GetBounty(ctx, 15)
	if err != nil {
		t.Fatalf("GetBounty: %v", err)
	}
	if b.Status != "completed" {
		t.Errorf("status = %q, want completed (the claimant received a nonzero share)", b.Status)
	}
	if b.Claimant == nil || *b.Claimant != claimant.Address() {
		t.Errorf("claimant = %v, want %s", b.Claimant, claimant.Address())
	}
}

func TestProcessEvent_NewEventSequence_ReprocessingChangesNothing(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	owner, _ := keypair.Random()
	claimant, _ := keypair.Random()

	server := newFakeContractServer(t, fakeContractBounty{
		owner: owner.Address(), title: "T", description: "D",
		token: testTokenAddr, amount: 1_000, status: "Open", reviewWindow: 100,
	})
	defer server.Close()
	rpc := stellar.NewClient(server.URL, testTokenAddr, testPassphrase)

	batch := []stellar.ContractEvent{
		contractEvent("evt-1", "posted", 16, 100, nil),
		contractEvent("evt-2", "claimed", 16, 101, map[string]any{"claimant": claimant.Address()}),
		contractEvent("evt-3", "submitted", 16, 102, map[string]any{
			"claimant": claimant.Address(), "link": "https://example.com/v1", "review_ends": uint64(202),
		}),
		contractEvent("evt-4", "rejected", 16, 150, map[string]any{
			"reason": "not good enough", "new_deadline": uint64(500),
		}),
		contractEvent("evt-5", "submitted", 16, 160, map[string]any{
			"claimant": claimant.Address(), "link": "https://example.com/v2", "review_ends": uint64(260),
		}),
		contractEvent("evt-6", "rejected", 16, 270, map[string]any{
			"reason": "still not good", "new_deadline": uint64(360),
		}),
		contractEvent("evt-7", "disputed", 16, 270, map[string]any{"dispute_ends": uint64(360)}),
		contractEvent("evt-8", "resolved", 16, 400, map[string]any{"claimant_amount": "1000", "owner_amount": "0"}),
	}

	processBatch := func() {
		for _, evt := range batch {
			if err := processEvent(ctx, database, rpc, evt); err != nil {
				t.Fatalf("processEvent %s: %v", evt.ID, err)
			}
		}
	}
	processBatch()
	first, err := database.GetBounty(ctx, 16)
	if err != nil {
		t.Fatalf("GetBounty after first pass: %v", err)
	}

	processBatch() // reprocessing the same batch must change nothing

	second, err := database.GetBounty(ctx, 16)
	if err != nil {
		t.Fatalf("GetBounty after second pass: %v", err)
	}
	if !reflect.DeepEqual(first, second) {
		t.Errorf("reprocessing the batch changed the bounty row:\nfirst:  %+v\nsecond: %+v", first, second)
	}
	if second.RejectionCount != 2 {
		t.Errorf("rejection_count = %d, want 2 (must not double-count on reprocessing)", second.RejectionCount)
	}

	events, err := database.ListEventsByBounty(ctx, 16)
	if err != nil {
		t.Fatalf("ListEventsByBounty: %v", err)
	}
	if len(events) != len(batch) {
		t.Fatalf("got %d events after processing the same batch twice, want %d (no duplicates)", len(events), len(batch))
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

// --- multi-window catch-up (the 10,000-ledger-per-request scan cap) ---
//
// stellar-rpc scans at most 10,000 ledgers per getEvents request, regardless
// of how many events matched (https://github.com/stellar/stellar-rpc/issues/275).
// On an empty database starting ~120,000 ledgers behind the tip, a single
// request only ever covers the first 10,000 of those, and a short/empty
// page from that one request is not proof the rest of the range has no
// events. windowEndCursorForTest/decodeTestCursorLedger build and read
// cursors in stellar-rpc's real format so this test exercises the
// production cursor-decoding code, not a shortcut.

// windowEndCursorForTest builds a cursor in the same "window end" shape
// stellar-rpc returns when a request's scan reaches the end of its window
// with fewer than the requested limit of matching events.
func windowEndCursorForTest(ledger uint64) string {
	id := toid.New(int32(ledger), toid.TransactionMask, toid.OperationMask)
	return fmt.Sprintf("%019d-%010d", id.ToInt64(), uint32(math.MaxUint32))
}

func decodeTestCursorLedger(t *testing.T, cursor string) uint64 {
	t.Helper()
	toidPart, _, ok := strings.Cut(cursor, "-")
	if !ok {
		t.Fatalf("malformed test cursor %q", cursor)
	}
	toidVal, err := strconv.ParseInt(toidPart, 10, 64)
	if err != nil {
		t.Fatalf("malformed test cursor %q: %v", cursor, err)
	}
	return uint64(toid.Parse(toidVal).LedgerSequence)
}

func fakeRawPostedEvent(t *testing.T, bountyID, ledger uint64, id, owner, token string) map[string]any {
	t.Helper()
	topic0 := mustB64XDR(t, scvSymVal("posted"))
	topic1 := mustB64XDR(t, scvU64Val(bountyID))
	value := mustB64XDR(t, scvVecVal(
		scvAddr(t, owner),
		scvI128Val(0, 5_000_000),
		scvAddr(t, token),
		scvU64Val(999999),
		scvAddr(t, testArbiterAddr),
		scvU64Val(100),
	))
	return map[string]any{
		"type":   "contract",
		"ledger": ledger,
		"txHash": "deadbeef",
		"id":     id,
		"topic":  []string{topic0, topic1},
		"value":  value,
	}
}

// multiWindowFakeRPC emulates stellar-rpc's real getEvents behavior closely
// enough to exercise the 10,000-ledger scan cap: each request scans at most
// ledgerScanCap ledgers from its effective start (the given startLedger, or
// one past the ledger encoded in the given cursor), and returns a
// window-end cursor (decodable the same way a real one is) whenever the
// scan reaches the end of that window without filling the page — which is
// exactly what happens here, since there is only ever one matching event.
type multiWindowFakeRPC struct {
	t            *testing.T
	eventLedger  uint64
	eventID      string
	bountyID     uint64
	owner        string
	token        string
	latestLedger uint64
	oldestLedger uint64
	bountyXdr    string
	requestCount int
}

const fakeLedgerScanCap = 10000

func (f *multiWindowFakeRPC) server() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			f.t.Fatalf("decode request: %v", err)
		}
		switch body["method"] {
		case "getHealth":
			f.writeResult(w, map[string]any{
				"status": "healthy", "latestLedger": f.latestLedger, "oldestLedger": f.oldestLedger, "ledgerRetentionWindow": 120960,
			})
		case "simulateTransaction":
			f.writeResult(w, map[string]any{
				"latestLedger": f.latestLedger,
				"results":      []map[string]any{{"xdr": f.bountyXdr}},
			})
		case "getEvents":
			f.requestCount++
			params, _ := body["params"].(map[string]any)
			pagination, _ := params["pagination"].(map[string]any)
			cursorStr, _ := pagination["cursor"].(string)

			var effectiveStart uint64
			if cursorStr != "" {
				effectiveStart = decodeTestCursorLedger(f.t, cursorStr) + 1
			} else if sl, ok := params["startLedger"].(float64); ok {
				effectiveStart = uint64(sl)
			}

			endLedger := effectiveStart + fakeLedgerScanCap
			if tip := f.latestLedger + 1; endLedger > tip {
				endLedger = tip
			}

			var events []map[string]any
			if f.eventLedger >= effectiveStart && f.eventLedger < endLedger {
				events = append(events, fakeRawPostedEvent(f.t, f.bountyID, f.eventLedger, f.eventID, f.owner, f.token))
			}
			cursor := windowEndCursorForTest(endLedger - 1)

			f.writeResult(w, map[string]any{
				"events":       events,
				"cursor":       cursor,
				"latestLedger": f.latestLedger,
				"oldestLedger": f.oldestLedger,
			})
		default:
			f.t.Fatalf("unexpected method: %v", body["method"])
		}
	}))
}

func (f *multiWindowFakeRPC) writeResult(w http.ResponseWriter, result any) {
	f.t.Helper()
	resp := map[string]any{"jsonrpc": "2.0", "id": 1, "result": result}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		f.t.Fatalf("encode response: %v", err)
	}
}

// TestTick_MultiWindowCatchUp_NoSkippedEvents reproduces the bug: on an
// empty database starting well behind the RPC node's tip, the one matching
// event sits more than 25,000 ledgers after the start — past the first two
// 10,000-ledger scan windows, which both come back empty. A tick must keep
// scanning window by window until it actually reaches the node's latest
// ledger, not stop (and wrongly advance its cursor to latestLedger) just
// because one request's page was short.
func TestTick_MultiWindowCatchUp_NoSkippedEvents(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	owner, _ := keypair.Random()
	const (
		startLedger  = 100000
		eventLedger  = 125001 // 25,001 ledgers after start: past two full 10,000-ledger windows
		latestLedger = 132000 // four windows: [100000,110000) [110000,120000) [120000,130000) [130000,132001)
		bountyID     = 42
	)

	fake := &multiWindowFakeRPC{
		t:            t,
		eventLedger:  eventLedger,
		eventID:      "evt-posted-42",
		bountyID:     bountyID,
		owner:        owner.Address(),
		token:        testTokenAddr,
		latestLedger: latestLedger,
		oldestLedger: 1,
		bountyXdr: mustBountyXDR(t, fakeContractBounty{
			owner: owner.Address(), title: "Multi-window bounty", description: "D",
			token: testTokenAddr, amount: 5_000_000, status: "Open", createdAt: eventLedger,
		}),
	}
	server := fake.server()
	defer server.Close()

	rpc := stellar.NewClient(server.URL, testTokenAddr, testPassphrase)
	idx := New(database, rpc, startLedger)

	if err := idx.tick(ctx); err != nil {
		t.Fatalf("tick: %v", err)
	}

	if fake.requestCount < 4 {
		t.Errorf("getEvents was called %d times, want at least 4 (one per 10,000-ledger window up to the tip) — a short/empty page must not be treated as fully caught up", fake.requestCount)
	}

	b, err := database.GetBounty(ctx, bountyID)
	if err != nil {
		t.Fatalf("GetBounty: %v (the event at ledger %d, %d ledgers past the start, was skipped instead of being scanned in a later window)", err, eventLedger, eventLedger-startLedger)
	}
	if b.Title != "Multi-window bounty" {
		t.Errorf("unexpected bounty: %+v", b)
	}

	lastLedger, err := GetLastLedger(ctx, database)
	if err != nil {
		t.Fatalf("GetLastLedger: %v", err)
	}
	if lastLedger != latestLedger {
		t.Errorf("saved cursor = %d, want %d (should reach the RPC node's actual tip, not stop early)", lastLedger, latestLedger)
	}
}
