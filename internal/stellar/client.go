package stellar

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/stellar/go/keypair"
	"github.com/stellar/go/strkey"
	"github.com/stellar/go/txnbuild"
	"github.com/stellar/go/xdr"
)

// ContractEvent represents a decoded Soroban contract event.
type ContractEvent struct {
	ID       string // RPC event id, e.g. "0016010972359577600-0000000008" — stable and unique per event
	Type     string // posted|claimed|completed|cancelled
	BountyID uint64
	Ledger   uint64
	TxHash   string
	Payload  map[string]any // decoded event data
}

// EventsPage is the result of a (possibly multi-request, paginated) call to GetEvents.
type EventsPage struct {
	Events []ContractEvent
	// LatestLedger is the ledger the RPC node had most recently ingested as of the
	// last page of this call. Events have been fetched exhaustively up to this
	// ledger, so it is always safe to advance the ingestion cursor to it.
	LatestLedger uint64
	// OldestLedger is the oldest ledger retained by the RPC node as of this call.
	OldestLedger uint64
}

// Health is the result of a getHealth call.
type Health struct {
	Status                string
	LatestLedger           uint64
	OldestLedger           uint64
	LedgerRetentionWindow  uint64
}

// ContractBounty is the decoded result of the contract's get_bounty read.
type ContractBounty struct {
	Owner         string
	Title         string
	Description   string
	Amount        string // decimal string, full i128 range
	Token         string
	Status        string // open|claimed|completed|cancelled
	Claimant      *string
	CreatedAt     uint64
	ClaimDeadline uint64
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

// GetEvents fetches all contract events from fromLedger onwards, following
// pagination via the RPC cursor until the window is exhausted. The returned
// EventsPage.LatestLedger marks how far the window has been fully covered, so
// callers can safely advance their ingestion cursor to it.
func (c *Client) GetEvents(ctx context.Context, fromLedger uint64) (EventsPage, error) {
	var all []ContractEvent
	var page getEventsResult
	cursor := ""
	useCursor := false

	for {
		params := getEventsParams{
			Filters: []eventFilter{
				{Type: "contract", ContractIDs: []string{c.contractID}},
			},
			Pagination: eventsPagination{Limit: eventsPageLimit},
		}
		if useCursor {
			params.Pagination.Cursor = cursor
		} else {
			params.StartLedger = fromLedger
		}

		if err := c.doRPC(ctx, "getEvents", params, &page); err != nil {
			return EventsPage{}, err
		}

		for _, raw := range page.Events {
			if raw.Type != "contract" {
				continue
			}
			evt, err := DecodeEvent(raw.Topic, raw.Value, raw.Ledger, raw.TxHash, raw.ID)
			if err != nil {
				return EventsPage{}, fmt.Errorf("decode event %s: %w", raw.ID, err)
			}
			all = append(all, evt)
		}

		if len(page.Events) < eventsPageLimit {
			// Last page: the window has been scanned exhaustively up to
			// page.LatestLedger as of this call.
			break
		}
		cursor = page.Cursor
		useCursor = true
	}

	return EventsPage{
		Events:       all,
		LatestLedger: page.LatestLedger,
		OldestLedger: page.OldestLedger,
	}, nil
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
