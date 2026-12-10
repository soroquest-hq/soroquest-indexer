package stellar

import (
	"encoding/base64"
	"math/big"
	"strings"
	"testing"

	"github.com/stellar/go/strkey"
	"github.com/stellar/go/xdr"
)

// --- test helpers: build real XDR the same way the contract would emit it ---

const testOwner = "GASYJUP4DZTUSRRHWLJ2MU4AUDNLQZECX7C5J5HBW6UVDXLXKWWEHCJP"
const testClaimant = "GC33W7BKB4BFYB6CBIZB3DIKAXGCPIK2IFN27C3DTD53Z22OLTYIDDEW"
const testToken = "CDLZFC3SYJYDZT7K67VZ75HPJVIEUVNIXF47ZG2FB2RMQQVU2HHGCYSC"
const testArbiter = "GBSRXSWZ4TQ72PYUH5WYYRL656LCIUWIY4F6U7ZVWWRZPTOO4ZCFILVX"

func mustB64(t *testing.T, v xdr.ScVal) string {
	t.Helper()
	b, err := v.MarshalBinary()
	if err != nil {
		t.Fatalf("marshal scval: %v", err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func scvSymbol(s string) xdr.ScVal {
	sym := xdr.ScSymbol(s)
	return xdr.ScVal{Type: xdr.ScValTypeScvSymbol, Sym: &sym}
}

func scvU64(v uint64) xdr.ScVal {
	u := xdr.Uint64(v)
	return xdr.ScVal{Type: xdr.ScValTypeScvU64, U64: &u}
}

func scvU32(v uint32) xdr.ScVal {
	u := xdr.Uint32(v)
	return xdr.ScVal{Type: xdr.ScValTypeScvU32, U32: &u}
}

func scvI128(hi int64, lo uint64) xdr.ScVal {
	parts := xdr.Int128Parts{Hi: xdr.Int64(hi), Lo: xdr.Uint64(lo)}
	return xdr.ScVal{Type: xdr.ScValTypeScvI128, I128: &parts}
}

func scvAddress(t *testing.T, address string) xdr.ScVal {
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

func scvVec(vals ...xdr.ScVal) xdr.ScVal {
	vec := xdr.ScVec(vals)
	vecPtr := &vec
	return xdr.ScVal{Type: xdr.ScValTypeScvVec, Vec: &vecPtr}
}

// splitI128 is the inverse of decoder.go's i128PartsToBigInt: it splits an
// arbitrary-precision value into the (hi, lo) halves an XDR Int128Parts
// would carry, so tests can build amounts beyond 64 bits.
func splitI128(v *big.Int) (hi int64, lo uint64) {
	mask64 := new(big.Int).SetUint64(^uint64(0))
	loBig := new(big.Int).And(v, mask64)
	hiBig := new(big.Int).Rsh(v, 64)
	return hiBig.Int64(), loBig.Uint64()
}

// --- error-path tests ---

func TestDecodeEvent_InvalidInput(t *testing.T) {
	_, err := DecodeEvent([]string{}, "", 100, "00", "evt-1")
	if err == nil {
		t.Errorf("Expected error for missing topics, got nil")
	}
}

func TestDecodeEvent_InvalidTopics(t *testing.T) {
	_, err := DecodeEvent([]string{"topic0", "topic1"}, "invalidXDR", 100, "00", "evt-1")
	if err == nil {
		t.Errorf("Expected error for invalid base64, got nil")
	}
}

func TestDecodeEvent_NonSymbolTopic(t *testing.T) {
	invalidB64 := base64.StdEncoding.EncodeToString([]byte("random bytes"))
	_, err := DecodeEvent([]string{invalidB64, invalidB64}, "", 100, "00", "evt-1")
	if err == nil {
		t.Errorf("Expected error for invalid XDR types, got nil")
	}
}

func TestDecodeEvent_UnknownEventType(t *testing.T) {
	topic0 := mustB64(t, scvSymbol("mystery"))
	topic1 := mustB64(t, scvU64(1))
	value := mustB64(t, scvAddress(t, testOwner))
	_, err := DecodeEvent([]string{topic0, topic1}, value, 100, "deadbeef", "evt-1")
	if err == nil {
		t.Errorf("Expected error for unknown event type, got nil")
	}
}

// --- real XDR round-trip tests for all eight event types ---

func TestDecodeEvent_Posted(t *testing.T) {
	topic0 := mustB64(t, scvSymbol("posted"))
	topic1 := mustB64(t, scvU64(42))
	// Amount larger than 64 bits: 2^70 + 5, which overflows a plain uint64/int64.
	wantAmount := new(big.Int).Lsh(big.NewInt(1), 70)
	wantAmount.Add(wantAmount, big.NewInt(5))
	hi, lo := splitI128(wantAmount)
	value := mustB64(t, scvVec(
		scvAddress(t, testOwner),
		scvI128(hi, lo),
		scvAddress(t, testToken),
		scvU64(999999), // non-zero deadline
		scvAddress(t, testArbiter),
		scvU64(100), // review_window
	))

	evt, err := DecodeEvent([]string{topic0, topic1}, value, 555, "deadbeef", "evt-posted-1")
	if err != nil {
		t.Fatalf("DecodeEvent: %v", err)
	}
	if evt.Type != "posted" {
		t.Errorf("Type = %q, want posted", evt.Type)
	}
	if evt.BountyID != 42 {
		t.Errorf("BountyID = %d, want 42", evt.BountyID)
	}
	if evt.Ledger != 555 {
		t.Errorf("Ledger = %d, want 555", evt.Ledger)
	}
	if evt.ID != "evt-posted-1" {
		t.Errorf("ID = %q, want evt-posted-1", evt.ID)
	}
	if evt.Payload["owner"] != testOwner {
		t.Errorf("owner = %v, want %s", evt.Payload["owner"], testOwner)
	}
	if evt.Payload["token"] != testToken {
		t.Errorf("token = %v, want %s", evt.Payload["token"], testToken)
	}
	if evt.Payload["claim_deadline"] != uint64(999999) {
		t.Errorf("claim_deadline = %v, want 999999", evt.Payload["claim_deadline"])
	}
	if evt.Payload["amount"] != wantAmount.String() {
		t.Errorf("amount = %v, want %s (full i128, not truncated to the low 64 bits)", evt.Payload["amount"], wantAmount.String())
	}
	if evt.Payload["arbiter"] != testArbiter {
		t.Errorf("arbiter = %v, want %s", evt.Payload["arbiter"], testArbiter)
	}
	if evt.Payload["review_window"] != uint64(100) {
		t.Errorf("review_window = %v, want 100", evt.Payload["review_window"])
	}
}

func TestDecodeEvent_Submitted(t *testing.T) {
	topic0 := mustB64(t, scvSymbol("submitted"))
	topic1 := mustB64(t, scvU64(7))
	value := mustB64(t, scvVec(
		scvAddress(t, testClaimant),
		mustStrScVal("https://example.com/pr/1"),
		scvU64(1100),
	))

	evt, err := DecodeEvent([]string{topic0, topic1}, value, 100, "cafe", "evt-submitted-1")
	if err != nil {
		t.Fatalf("DecodeEvent: %v", err)
	}
	if evt.Type != "submitted" || evt.BountyID != 7 {
		t.Fatalf("unexpected event: %+v", evt)
	}
	if evt.Payload["claimant"] != testClaimant {
		t.Errorf("claimant = %v, want %s", evt.Payload["claimant"], testClaimant)
	}
	if evt.Payload["link"] != "https://example.com/pr/1" {
		t.Errorf("link = %v, want https://example.com/pr/1", evt.Payload["link"])
	}
	if evt.Payload["review_ends"] != uint64(1100) {
		t.Errorf("review_ends = %v, want 1100", evt.Payload["review_ends"])
	}
}

func TestDecodeEvent_Rejected(t *testing.T) {
	topic0 := mustB64(t, scvSymbol("rejected"))
	topic1 := mustB64(t, scvU64(7))
	value := mustB64(t, scvVec(
		mustStrScVal("not good enough"),
		scvU64(1200),
	))

	evt, err := DecodeEvent([]string{topic0, topic1}, value, 100, "cafe", "evt-rejected-1")
	if err != nil {
		t.Fatalf("DecodeEvent: %v", err)
	}
	if evt.Type != "rejected" || evt.BountyID != 7 {
		t.Fatalf("unexpected event: %+v", evt)
	}
	if evt.Payload["reason"] != "not good enough" {
		t.Errorf("reason = %v, want \"not good enough\"", evt.Payload["reason"])
	}
	if evt.Payload["new_deadline"] != uint64(1200) {
		t.Errorf("new_deadline = %v, want 1200", evt.Payload["new_deadline"])
	}
}

func TestDecodeEvent_Disputed(t *testing.T) {
	topic0 := mustB64(t, scvSymbol("disputed"))
	topic1 := mustB64(t, scvU64(7))
	value := mustB64(t, scvU64(1300)) // dispute_ends, not wrapped in a vec

	evt, err := DecodeEvent([]string{topic0, topic1}, value, 100, "cafe", "evt-disputed-1")
	if err != nil {
		t.Fatalf("DecodeEvent: %v", err)
	}
	if evt.Type != "disputed" || evt.BountyID != 7 {
		t.Fatalf("unexpected event: %+v", evt)
	}
	if evt.Payload["dispute_ends"] != uint64(1300) {
		t.Errorf("dispute_ends = %v, want 1300", evt.Payload["dispute_ends"])
	}
}

func TestDecodeEvent_Resolved(t *testing.T) {
	topic0 := mustB64(t, scvSymbol("resolved"))
	topic1 := mustB64(t, scvU64(7))
	value := mustB64(t, scvVec(
		scvI128(0, 60_000_000),
		scvI128(0, 40_000_000),
	))

	evt, err := DecodeEvent([]string{topic0, topic1}, value, 100, "cafe", "evt-resolved-1")
	if err != nil {
		t.Fatalf("DecodeEvent: %v", err)
	}
	if evt.Type != "resolved" || evt.BountyID != 7 {
		t.Fatalf("unexpected event: %+v", evt)
	}
	if evt.Payload["claimant_amount"] != "60000000" {
		t.Errorf("claimant_amount = %v, want 60000000", evt.Payload["claimant_amount"])
	}
	if evt.Payload["owner_amount"] != "40000000" {
		t.Errorf("owner_amount = %v, want 40000000", evt.Payload["owner_amount"])
	}
}

func TestDecodeEvent_Claimed(t *testing.T) {
	topic0 := mustB64(t, scvSymbol("claimed"))
	topic1 := mustB64(t, scvU64(7))
	value := mustB64(t, scvAddress(t, testClaimant))

	evt, err := DecodeEvent([]string{topic0, topic1}, value, 100, "cafe", "evt-claimed-1")
	if err != nil {
		t.Fatalf("DecodeEvent: %v", err)
	}
	if evt.Type != "claimed" || evt.BountyID != 7 {
		t.Fatalf("unexpected event: %+v", evt)
	}
	if evt.Payload["claimant"] != testClaimant {
		t.Errorf("claimant = %v, want %s", evt.Payload["claimant"], testClaimant)
	}
}

func TestDecodeEvent_Completed(t *testing.T) {
	topic0 := mustB64(t, scvSymbol("completed"))
	topic1 := mustB64(t, scvU64(7))
	value := mustB64(t, scvVec(
		scvAddress(t, testClaimant),
		scvI128(0, 100_000_000),
	))

	evt, err := DecodeEvent([]string{topic0, topic1}, value, 100, "cafe", "evt-completed-1")
	if err != nil {
		t.Fatalf("DecodeEvent: %v", err)
	}
	if evt.Type != "completed" {
		t.Fatalf("unexpected event: %+v", evt)
	}
	if evt.Payload["claimant"] != testClaimant {
		t.Errorf("claimant = %v, want %s", evt.Payload["claimant"], testClaimant)
	}
	if evt.Payload["amount"] != "100000000" {
		t.Errorf("amount = %v, want 100000000", evt.Payload["amount"])
	}
}

func TestDecodeEvent_Cancelled(t *testing.T) {
	topic0 := mustB64(t, scvSymbol("cancelled"))
	topic1 := mustB64(t, scvU64(9))
	value := mustB64(t, scvVec(
		scvAddress(t, testOwner),
		scvI128(0, 50_000_000),
	))

	evt, err := DecodeEvent([]string{topic0, topic1}, value, 100, "cafe", "evt-cancelled-1")
	if err != nil {
		t.Fatalf("DecodeEvent: %v", err)
	}
	if evt.Type != "cancelled" {
		t.Fatalf("unexpected event: %+v", evt)
	}
	if evt.Payload["owner"] != testOwner {
		t.Errorf("owner = %v, want %s", evt.Payload["owner"], testOwner)
	}
	if evt.Payload["amount"] != "50000000" {
		t.Errorf("amount = %v, want 50000000", evt.Payload["amount"])
	}
}
