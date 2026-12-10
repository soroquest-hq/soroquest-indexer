package stellar

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stellar/go/toid"
	"github.com/stellar/go/xdr"
)

// windowEndCursor builds a cursor string in the same "window end" shape
// stellar-rpc returns when a request's scan reaches the end of its window
// with fewer than the requested limit of matching events: the maximum
// possible tx/op/event position within the given ledger. See
// client.go's decodeCursorLedger.
func windowEndCursor(ledger uint64) string {
	id := toid.New(int32(ledger), toid.TransactionMask, toid.OperationMask)
	return fmt.Sprintf("%019d-%010d", id.ToInt64(), uint32(math.MaxUint32))
}

// fakeRawEvent builds one "contract" event in the shape the real RPC returns:
// ledger as a JSON number, value as a plain base64 string (not an {xdr: ...}
// object), and a unique per-event id.
func fakeRawEvent(t *testing.T, bountyID uint64, ledger uint64, id string) map[string]any {
	t.Helper()
	topic0 := mustB64(t, scvSymbol("claimed"))
	topic1 := mustB64(t, scvU64(bountyID))
	value := mustB64(t, scvAddress(t, testClaimant))
	return map[string]any{
		"type":   "contract",
		"ledger": ledger, // number, not a string
		"txHash": "deadbeef",
		"id":     id,
		"topic":  []string{topic0, topic1},
		"value":  value, // plain string, not {"xdr": "..."}
	}
}

func readRPCBody(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		t.Fatalf("decode request body: %v", err)
	}
	return body
}

func writeRPCResult(t *testing.T, w http.ResponseWriter, result any) {
	t.Helper()
	resp := map[string]any{"jsonrpc": "2.0", "id": 1, "result": result}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		t.Fatalf("encode response: %v", err)
	}
}

func TestClient_GetEvents_SinglePage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readRPCBody(t, r)
		if body["method"] != "getEvents" {
			t.Fatalf("unexpected method: %v", body["method"])
		}
		params := body["params"].(map[string]any)
		if _, ok := params["startLedger"]; !ok {
			t.Errorf("first request should set startLedger")
		}

		writeRPCResult(t, w, map[string]any{
			"events":       []map[string]any{fakeRawEvent(t, 1, 100, "evt-1")},
			"cursor":       windowEndCursor(149),
			"latestLedger": 150,
			"oldestLedger": 1,
		})
	}))
	defer server.Close()

	c := NewClient(server.URL, "CDLZFC3SYJYDZT7K67VZ75HPJVIEUVNIXF47ZG2FB2RMQQVU2HHGCYSC", "Test SDF Network ; September 2015")
	page, err := c.GetEvents(t.Context(), 50, "")
	if err != nil {
		t.Fatalf("GetEvents: %v", err)
	}
	if len(page.Events) != 1 {
		t.Fatalf("got %d events, want 1", len(page.Events))
	}
	if page.Events[0].BountyID != 1 || page.Events[0].Type != "claimed" {
		t.Errorf("unexpected event: %+v", page.Events[0])
	}
	if page.Full {
		t.Errorf("Full = true, want false (fewer events than the limit)")
	}
	if page.ScannedThroughLedger != 149 {
		t.Errorf("ScannedThroughLedger = %d, want 149 (decoded from the window-end cursor)", page.ScannedThroughLedger)
	}
	if page.LatestLedger != 150 {
		t.Errorf("LatestLedger = %d, want 150", page.LatestLedger)
	}
	if page.OldestLedger != 1 {
		t.Errorf("OldestLedger = %d, want 1", page.OldestLedger)
	}
}

// TestClient_GetEvents_FullPageRequiresFollowUpCursor verifies that a full
// page (length == the request limit) is reported as Full, with no claim
// about scan coverage (ScannedThroughLedger == 0), and that a second call
// using its cursor continues from exactly where it left off (omitting
// startLedger) and correctly reports its own window-end cursor.
func TestClient_GetEvents_FullPageRequiresFollowUpCursor(t *testing.T) {
	requestCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount++
		body := readRPCBody(t, r)
		params := body["params"].(map[string]any)
		pagination := params["pagination"].(map[string]any)

		if requestCount == 1 {
			if _, ok := params["startLedger"]; !ok {
				t.Errorf("first request should set startLedger")
			}
			if _, ok := pagination["cursor"]; ok {
				t.Errorf("first request should not set a cursor")
			}
			events := make([]map[string]any, eventsPageLimit)
			for i := 0; i < eventsPageLimit; i++ {
				events[i] = fakeRawEvent(t, uint64(i+1), 100, fmt.Sprintf("evt-%d", i))
			}
			writeRPCResult(t, w, map[string]any{
				"events":       events,
				"cursor":       fmt.Sprintf("evt-%d", eventsPageLimit-1),
				"latestLedger": 500,
				"oldestLedger": 1,
			})
			return
		}

		if requestCount == 2 {
			if _, ok := params["startLedger"]; ok {
				t.Errorf("follow-up request must omit startLedger when using a cursor")
			}
			if pagination["cursor"] != fmt.Sprintf("evt-%d", eventsPageLimit-1) {
				t.Errorf("follow-up request did not carry the previous page's cursor: %v", pagination["cursor"])
			}
			writeRPCResult(t, w, map[string]any{
				"events":       []map[string]any{fakeRawEvent(t, 9999, 200, "evt-last")},
				"cursor":       windowEndCursor(499),
				"latestLedger": 500,
				"oldestLedger": 1,
			})
			return
		}

		t.Fatalf("unexpected extra request %d", requestCount)
	}))
	defer server.Close()

	c := NewClient(server.URL, "CDLZFC3SYJYDZT7K67VZ75HPJVIEUVNIXF47ZG2FB2RMQQVU2HHGCYSC", "Test SDF Network ; September 2015")

	page1, err := c.GetEvents(t.Context(), 1, "")
	if err != nil {
		t.Fatalf("GetEvents (first page): %v", err)
	}
	if !page1.Full {
		t.Errorf("Full = false, want true (the page returned exactly the request limit)")
	}
	if len(page1.Events) != eventsPageLimit {
		t.Fatalf("got %d events, want %d", len(page1.Events), eventsPageLimit)
	}
	if page1.ScannedThroughLedger != 0 {
		t.Errorf("ScannedThroughLedger = %d, want 0 (a full page's cursor points at its last event, not a scan boundary)", page1.ScannedThroughLedger)
	}

	page2, err := c.GetEvents(t.Context(), 0, page1.Cursor)
	if err != nil {
		t.Fatalf("GetEvents (follow-up page): %v", err)
	}
	if requestCount != 2 {
		t.Fatalf("expected exactly 2 requests, got %d", requestCount)
	}
	if len(page2.Events) != 1 || page2.Events[0].BountyID != 9999 {
		t.Fatalf("unexpected follow-up page: %+v", page2.Events)
	}
	if page2.Full {
		t.Errorf("Full = true, want false")
	}
	if page2.ScannedThroughLedger != 499 {
		t.Errorf("ScannedThroughLedger = %d, want 499", page2.ScannedThroughLedger)
	}
}

func TestClient_GetEvents_DecodeErrorPropagates(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeRPCResult(t, w, map[string]any{
			"events": []map[string]any{
				{
					"type":   "contract",
					"ledger": 100,
					"txHash": "deadbeef",
					"id":     "evt-bad",
					"topic":  []string{"not-valid-base64-xdr!!", "also-bad"},
					"value":  "AAAA",
				},
			},
			"cursor":       "evt-bad",
			"latestLedger": 150,
			"oldestLedger": 1,
		})
	}))
	defer server.Close()

	c := NewClient(server.URL, "CDLZFC3SYJYDZT7K67VZ75HPJVIEUVNIXF47ZG2FB2RMQQVU2HHGCYSC", "Test SDF Network ; September 2015")
	_, err := c.GetEvents(t.Context(), 1, "")
	if err == nil {
		t.Fatal("expected a decode error to propagate instead of being silently skipped")
	}
}

// TestClient_GetEvents_UnknownEventTypeSkipped verifies that an event whose
// type this build doesn't recognize (e.g. one a newer contract version
// added) is logged and skipped rather than aborting the whole page —
// unlike a malformed *known* event, which TestClient_GetEvents_DecodeErrorPropagates
// confirms still propagates as a hard error.
func TestClient_GetEvents_UnknownEventTypeSkipped(t *testing.T) {
	mysteryTopic0 := mustB64(t, scvSymbol("mystery"))
	mysteryTopic1 := mustB64(t, scvU64(99))
	mysteryValue := mustB64(t, scvAddress(t, testOwner))

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeRPCResult(t, w, map[string]any{
			"events": []map[string]any{
				{
					"type": "contract", "ledger": 100, "txHash": "deadbeef", "id": "evt-mystery",
					"topic": []string{mysteryTopic0, mysteryTopic1}, "value": mysteryValue,
				},
				fakeRawEvent(t, 1, 101, "evt-claimed"),
			},
			"cursor":       windowEndCursor(149),
			"latestLedger": 150,
			"oldestLedger": 1,
		})
	}))
	defer server.Close()

	c := NewClient(server.URL, "CDLZFC3SYJYDZT7K67VZ75HPJVIEUVNIXF47ZG2FB2RMQQVU2HHGCYSC", "Test SDF Network ; September 2015")
	page, err := c.GetEvents(t.Context(), 50, "")
	if err != nil {
		t.Fatalf("GetEvents: %v (an unknown event type must not abort the page)", err)
	}
	if len(page.Events) != 1 {
		t.Fatalf("got %d events, want 1 (the unknown-type event skipped, the known one kept)", len(page.Events))
	}
	if page.Events[0].ID != "evt-claimed" {
		t.Errorf("unexpected surviving event: %+v", page.Events[0])
	}
	// The page must still report a usable scan position, so ingestion
	// keeps moving instead of being stuck retrying the same window forever.
	if page.ScannedThroughLedger != 149 {
		t.Errorf("ScannedThroughLedger = %d, want 149", page.ScannedThroughLedger)
	}
}

func TestClient_GetEvents_RPCError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]any{"jsonrpc": "2.0", "id": 1, "error": map[string]any{"message": "start ledger before oldest ledger"}}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	c := NewClient(server.URL, "CDLZFC3SYJYDZT7K67VZ75HPJVIEUVNIXF47ZG2FB2RMQQVU2HHGCYSC", "Test SDF Network ; September 2015")
	_, err := c.GetEvents(t.Context(), 1, "")
	if err == nil {
		t.Fatal("expected rpc-level error to be returned")
	}
}

func TestClient_GetHealth(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readRPCBody(t, r)
		if body["method"] != "getHealth" {
			t.Fatalf("unexpected method: %v", body["method"])
		}
		writeRPCResult(t, w, map[string]any{
			"status":                "healthy",
			"latestLedger":          3730763,
			"oldestLedger":          3609804,
			"ledgerRetentionWindow": 120960,
		})
	}))
	defer server.Close()

	c := NewClient(server.URL, "CDLZFC3SYJYDZT7K67VZ75HPJVIEUVNIXF47ZG2FB2RMQQVU2HHGCYSC", "Test SDF Network ; September 2015")
	health, err := c.GetHealth(t.Context())
	if err != nil {
		t.Fatalf("GetHealth: %v", err)
	}
	if health.Status != "healthy" || health.LatestLedger != 3730763 || health.OldestLedger != 3609804 || health.LedgerRetentionWindow != 120960 {
		t.Errorf("unexpected health: %+v", health)
	}
}

func TestClient_GetBountyFromContract_SimulationError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readRPCBody(t, r)
		if body["method"] != "simulateTransaction" {
			t.Fatalf("unexpected method: %v", body["method"])
		}
		writeRPCResult(t, w, map[string]any{
			"error":        "HostError: Error(Contract, #1)",
			"latestLedger": 100,
		})
	}))
	defer server.Close()

	c := NewClient(server.URL, "CDLZFC3SYJYDZT7K67VZ75HPJVIEUVNIXF47ZG2FB2RMQQVU2HHGCYSC", "Test SDF Network ; September 2015")
	_, err := c.GetBountyFromContract(t.Context(), 1)
	if err == nil {
		t.Fatal("expected simulation error to propagate")
	}
}

func TestClient_GetBountyFromContract_Success(t *testing.T) {
	bountyXdr := mustBountyMapXDR(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeRPCResult(t, w, map[string]any{
			"latestLedger": 100,
			"results": []map[string]any{
				{"auth": []string{}, "xdr": bountyXdr},
			},
		})
	}))
	defer server.Close()

	c := NewClient(server.URL, "CDLZFC3SYJYDZT7K67VZ75HPJVIEUVNIXF47ZG2FB2RMQQVU2HHGCYSC", "Test SDF Network ; September 2015")
	b, err := c.GetBountyFromContract(t.Context(), 1)
	if err != nil {
		t.Fatalf("GetBountyFromContract: %v", err)
	}
	if b.Title != "Test bounty" || b.Status != "open" {
		t.Errorf("unexpected bounty: %+v", b)
	}
}

// mustBountyMapXDR builds a minimal Bounty map in the same shape confirmed
// against a live testnet get_bounty call: an ScVal map with Symbol keys,
// sorted alphabetically by field name.
func mustBountyMapXDR(t *testing.T) string {
	t.Helper()

	entry := func(key string, val xdr.ScVal) xdr.ScMapEntry {
		k := xdr.ScSymbol(key)
		return xdr.ScMapEntry{Key: xdr.ScVal{Type: xdr.ScValTypeScvSymbol, Sym: &k}, Val: val}
	}

	noClaimant := xdr.ScVal{Type: xdr.ScValTypeScvVoid}
	noLink := xdr.ScVal{Type: xdr.ScValTypeScvVoid}
	noReason := xdr.ScVal{Type: xdr.ScValTypeScvVoid}
	m := xdr.ScMap{
		entry("amount", scvI128(0, 10_000_000)),
		entry("arbiter", scvAddress(t, testArbiter)),
		entry("claim_deadline", scvU64(0)),
		entry("claimant", noClaimant),
		entry("created_at", scvU64(100)),
		entry("description", mustStrScVal("A test description")),
		entry("dispute_ends", scvU64(0)),
		entry("id", scvU64(1)),
		entry("last_rejection_reason", noReason),
		entry("owner", scvAddress(t, testOwner)),
		entry("rejection_count", scvU32(0)),
		entry("review_ends", scvU64(0)),
		entry("review_window", scvU64(100)),
		entry("status", scvVec(scvSymbol("Open"))),
		entry("submission_link", noLink),
		entry("title", mustStrScVal("Test bounty")),
		entry("token", scvAddress(t, testToken)),
	}
	mPtr := &m
	return mustB64(t, xdr.ScVal{Type: xdr.ScValTypeScvMap, Map: &mPtr})
}

func mustStrScVal(s string) xdr.ScVal {
	str := xdr.ScString(s)
	return xdr.ScVal{Type: xdr.ScValTypeScvString, Str: &str}
}
