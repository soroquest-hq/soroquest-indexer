package stellar

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/stellar/go/keypair"
	"github.com/stellar/go/strkey"
	"github.com/stellar/go/toid"
	"github.com/stellar/go/txnbuild"
	"github.com/stellar/go/xdr"
)

// ContractEvent represents a decoded Soroban contract event.
type ContractEvent struct {
	ID       string // RPC event id, e.g. "0016010972359577600-0000000008" — stable and unique per event
	Type     string // posted|claimed|submitted|rejected|disputed|resolved|completed|cancelled
	BountyID uint64
	Ledger   uint64
	TxHash   string
	Payload  map[string]any // decoded event data
}

// EventsPage is the result of one getEvents RPC call — at most one page.
// stellar-rpc scans at most 10,000 ledgers per request regardless of how
// many events matched (https://github.com/stellar/stellar-rpc/issues/275),
// so a single call can return few or no events while still leaving most of
// the caller's requested range unscanned. Callers must keep calling
// GetEvents, feeding back Cursor, until ScannedThroughLedger reaches
// LatestLedger — a short page is NOT by itself proof the whole window (or
// even the caller's intended range) was covered.
type EventsPage struct {
	Events []ContractEvent
	// Cursor to pass to the next call's cursor argument, to continue from
	// exactly where this page left off.
	Cursor string
	// ScannedThroughLedger is the ledger this call's scan has verifiably
	// covered up to and including. It is decoded from Cursor and is only
	// meaningful when Full is false: stellar-rpc returns a "window end"
	// cursor (whose ledger component is the last ledger it scanned) only
	// when a request's result has fewer events than the requested limit,
	// which is precisely when the whole requested window was scanned
	// (capped at 10,000 ledgers or the node's retention tip, whichever
	// comes first). When Full is true, the returned cursor instead points
	// at the last event returned, which says nothing about how far the
	// scan actually got, so ScannedThroughLedger is 0 in that case.
	ScannedThroughLedger uint64
	// Full reports whether this page returned exactly the requested
	// limit's worth of events, meaning more matching events may exist
	// before the scan window ends and the caller must keep paginating
	// with Cursor without assuming anything about scan coverage yet.
	Full bool
	// LatestLedger is the RPC node's current latest ledger — its retention
	// tip, not this call's scan progress. The scan has only actually
	// reached it once ScannedThroughLedger >= LatestLedger.
	LatestLedger uint64
	// OldestLedger is the oldest ledger retained by the RPC node as of this call.
	OldestLedger uint64
}

// Health is the result of a getHealth call.
type Health struct {
	Status                string
	LatestLedger          uint64
	OldestLedger          uint64
	LedgerRetentionWindow uint64
}

// ContractBounty is the decoded result of the contract's get_bounty read.
type ContractBounty struct {
	Owner               string
	Title               string
	Description         string
	Amount              string // decimal string, full i128 range
	Token               string
	Status              string // open|claimed|submitted|disputed|completed|cancelled
	Claimant            *string
	Arbiter             string
	ReviewWindow        uint64
	CreatedAt           uint64
	ClaimDeadline       uint64
	ReviewEnds          uint64
	DisputeEnds         uint64
	RejectionCount      uint32
	SubmissionLink      *string
	LastRejectionReason *string
}

// Client wraps the Stellar RPC connection.
type Client struct {
	rpcURL            string
	contractID        string
	networkPassphrase string
	httpClient        *http.Client
}

// NewClient creates a new Stellar RPC client.
func NewClient(rpcURL, contractID, networkPassphrase string) *Client {
	return &Client{
		rpcURL:            rpcURL,
		contractID:        contractID,
		networkPassphrase: networkPassphrase,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

// rpcRequest is a generic JSON-RPC request.
type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int    `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcError struct {
	Message string `json:"message"`
}

type eventFilter struct {
	Type        string   `json:"type"`
	ContractIDs []string `json:"contractIds"`
}

type eventsPagination struct {
	Cursor string `json:"cursor,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

type getEventsParams struct {
	StartLedger uint64           `json:"startLedger,omitempty"`
	Filters     []eventFilter    `json:"filters"`
	Pagination  eventsPagination `json:"pagination"`
}

type rawEvent struct {
	Type   string   `json:"type"`
	Ledger uint64   `json:"ledger"`
	TxHash string   `json:"txHash"`
	ID     string   `json:"id"`
	Topic  []string `json:"topic"`
	Value  string   `json:"value"`
}

type getEventsResult struct {
	Events       []rawEvent `json:"events"`
	Cursor       string     `json:"cursor"`
	LatestLedger uint64     `json:"latestLedger"`
	OldestLedger uint64     `json:"oldestLedger"`
}

const eventsPageLimit = 1000

// doRPC performs a JSON-RPC call and decodes `result` into v. It returns an
// error on transport failure, a non-2xx response, or an RPC-level error.
func (c *Client) doRPC(ctx context.Context, method string, params any, v any) error {
	reqBody := rpcRequest{JSONRPC: "2.0", ID: 1, Method: method, Params: params}

	b, err := json.Marshal(reqBody)
	if err != nil {
		return fmt.Errorf("marshal %s request: %w", method, err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", c.rpcURL, bytes.NewReader(b))
	if err != nil {
		return fmt.Errorf("build %s request: %w", method, err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("%s request failed: %w", method, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read %s response: %w", method, err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("%s request failed with status %d: %s", method, resp.StatusCode, string(body))
	}

	var rpcRes struct {
		Error  *rpcError       `json:"error"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(body, &rpcRes); err != nil {
		return fmt.Errorf("parse %s response: %w. Body: %s", method, err, string(body))
	}
	if rpcRes.Error != nil {
		return fmt.Errorf("%s rpc error: %s", method, rpcRes.Error.Message)
	}
	if v != nil {
		if err := json.Unmarshal(rpcRes.Result, v); err != nil {
			return fmt.Errorf("parse %s result: %w", method, err)
		}
	}
	return nil
}

// GetEvents fetches one page of contract events. On the first call for a
// given starting position, pass fromLedger and an empty cursor; to continue
// from where a previous call left off, pass the previous EventsPage.Cursor
// and fromLedger is ignored (the RPC rejects startLedger and cursor
// together).
//
// stellar-rpc scans at most 10,000 ledgers per request
// (https://github.com/stellar/stellar-rpc/issues/275), so one call is not
// guaranteed to reach the caller's intended end of range, even if it
// returns no events at all. Callers must loop, feeding EventsPage.Cursor
// back in, until EventsPage.ScannedThroughLedger reaches
// EventsPage.LatestLedger.
func (c *Client) GetEvents(ctx context.Context, fromLedger uint64, cursor string) (EventsPage, error) {
	params := getEventsParams{
		Filters: []eventFilter{
			{Type: "contract", ContractIDs: []string{c.contractID}},
		},
		Pagination: eventsPagination{Limit: eventsPageLimit},
	}
	if cursor != "" {
		params.Pagination.Cursor = cursor
	} else {
		params.StartLedger = fromLedger
	}

	var page getEventsResult
	if err := c.doRPC(ctx, "getEvents", params, &page); err != nil {
		return EventsPage{}, err
	}

	events := make([]ContractEvent, 0, len(page.Events))
	for _, raw := range page.Events {
		if raw.Type != "contract" {
			continue
		}
		evt, err := DecodeEvent(raw.Topic, raw.Value, raw.Ledger, raw.TxHash, raw.ID)
		if err != nil {
			if errors.Is(err, ErrUnknownEventType) {
				// A newer contract version may emit event types this build
				// predates. Skipping it (rather than aborting the whole
				// page) keeps ingestion moving; a malformed *known* event
				// below still falls through as a hard error.
				log.Printf("WARNING: %v — skipping this event and continuing ingestion", err)
				continue
			}
			return EventsPage{}, fmt.Errorf("decode event %s: %w", raw.ID, err)
		}
		events = append(events, evt)
	}

	full := len(page.Events) == eventsPageLimit
	var scannedThrough uint64
	if !full {
		// Fewer events than the limit means stellar-rpc scanned this
		// entire request's window (not cut short by the limit), so its
		// returned cursor is a "window end" cursor: its ledger component
		// is the last ledger actually scanned, whether or not any event
		// matched there. See decodeCursorLedger.
		ledger, err := decodeCursorLedger(page.Cursor)
		if err != nil {
			return EventsPage{}, fmt.Errorf("decode cursor %q: %w", page.Cursor, err)
		}
		scannedThrough = ledger
	}

	return EventsPage{
		Events:               events,
		Cursor:               page.Cursor,
		ScannedThroughLedger: scannedThrough,
		Full:                 full,
		LatestLedger:         page.LatestLedger,
		OldestLedger:         page.OldestLedger,
	}, nil
}

// decodeCursorLedger extracts the ledger sequence encoded in a getEvents
// cursor string. Per stellar-rpc's cursor format (SEP-35's "TOID" packing
// ledger/transaction-order/operation-order into a signed int64, here
// formatted as "<19-digit TOID>-<10-digit event index>"), confirmed against
// stellar-rpc's source
// (cmd/stellar-rpc/internal/methods/get_events.go: the window-end cursor on
// a short page sets Ledger = endLedger-1, i.e. the last ledger actually
// scanned) and the Cursor type's String()/ParseCursor in the Stellar Go SDK.
func decodeCursorLedger(cursor string) (uint64, error) {
	toidPart, _, ok := strings.Cut(cursor, "-")
	if !ok {
		return 0, fmt.Errorf("malformed cursor %q: missing '-'", cursor)
	}
	toidVal, err := strconv.ParseInt(toidPart, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("malformed cursor %q: %w", cursor, err)
	}
	id := toid.Parse(toidVal)
	if id.LedgerSequence < 0 {
		return 0, fmt.Errorf("malformed cursor %q: negative ledger", cursor)
	}
	return uint64(id.LedgerSequence), nil
}

// GetHealth reports the RPC node's current ledger range, used to clamp the
// ingestion start position to what the node actually retains.
func (c *Client) GetHealth(ctx context.Context) (Health, error) {
	var res struct {
		Status                string `json:"status"`
		LatestLedger          uint64 `json:"latestLedger"`
		OldestLedger          uint64 `json:"oldestLedger"`
		LedgerRetentionWindow uint64 `json:"ledgerRetentionWindow"`
	}
	if err := c.doRPC(ctx, "getHealth", nil, &res); err != nil {
		return Health{}, err
	}
	return Health{
		Status:                res.Status,
		LatestLedger:          res.LatestLedger,
		OldestLedger:          res.OldestLedger,
		LedgerRetentionWindow: res.LedgerRetentionWindow,
	}, nil
}

// GetBountyFromContract reads a bounty's authoritative current state directly
// from the contract via simulateTransaction, for fields events don't carry
// (title, description) and as a source of truth when the indexer's database
// hasn't seen a bounty yet.
func (c *Client) GetBountyFromContract(ctx context.Context, bountyID uint64) (ContractBounty, error) {
	envelope, err := c.buildGetBountyEnvelope(bountyID)
	if err != nil {
		return ContractBounty{}, fmt.Errorf("build get_bounty simulation: %w", err)
	}

	var simRes struct {
		Error   string `json:"error"`
		Results []struct {
			Xdr string `json:"xdr"`
		} `json:"results"`
	}
	if err := c.doRPC(ctx, "simulateTransaction", map[string]any{"transaction": envelope}, &simRes); err != nil {
		return ContractBounty{}, err
	}
	if simRes.Error != "" {
		return ContractBounty{}, fmt.Errorf("get_bounty simulation failed: %s", simRes.Error)
	}
	if len(simRes.Results) == 0 {
		return ContractBounty{}, fmt.Errorf("get_bounty simulation returned no result")
	}

	return DecodeContractBounty(simRes.Results[0].Xdr)
}

func (c *Client) buildGetBountyEnvelope(bountyID uint64) (string, error) {
	rawContractID, err := strkey.Decode(strkey.VersionByteContract, c.contractID)
	if err != nil {
		return "", fmt.Errorf("decode contract id: %w", err)
	}
	var contractHash xdr.Hash
	copy(contractHash[:], rawContractID)
	scAddr, err := xdr.NewScAddress(xdr.ScAddressTypeScAddressTypeContract, xdr.ContractId(contractHash))
	if err != nil {
		return "", fmt.Errorf("build contract address: %w", err)
	}

	arg := xdr.ScVal{Type: xdr.ScValTypeScvU64, U64: (*xdr.Uint64)(&bountyID)}

	op := &txnbuild.InvokeHostFunction{
		HostFunction: xdr.HostFunction{
			Type: xdr.HostFunctionTypeHostFunctionTypeInvokeContract,
			InvokeContract: &xdr.InvokeContractArgs{
				ContractAddress: scAddr,
				FunctionName:    xdr.ScSymbol("get_bounty"),
				Args:            []xdr.ScVal{arg},
			},
		},
	}

	// A throwaway, never-funded keypair is enough: simulateTransaction never
	// checks the source account's existence or signatures, only its shape.
	kp, err := keypair.Random()
	if err != nil {
		return "", fmt.Errorf("generate simulation keypair: %w", err)
	}
	op.SourceAccount = kp.Address()
	sourceAccount := txnbuild.NewSimpleAccount(kp.Address(), 0)

	tx, err := txnbuild.NewTransaction(txnbuild.TransactionParams{
		SourceAccount:        &sourceAccount,
		IncrementSequenceNum: true,
		Operations:           []txnbuild.Operation{op},
		BaseFee:              100,
		Preconditions:        txnbuild.Preconditions{TimeBounds: txnbuild.NewInfiniteTimeout()},
	})
	if err != nil {
		return "", fmt.Errorf("build transaction: %w", err)
	}

	return tx.Base64()
}
