package stellar

import (
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/stellar/go/xdr"
)

// ErrUnknownEventType is wrapped by the error DecodeEvent returns when
// topic 0 names an event type this build doesn't recognize — e.g. a newer
// contract version emitting an event type added after this indexer was
// built. Callers should log it and skip the event rather than treat it as a
// decode failure that halts ingestion; a *known* event type with a
// malformed payload is a real bug and must still be treated as a hard
// error.
var ErrUnknownEventType = errors.New("unknown event type")

// DecodeEvent decodes a Soroban contract event into a ContractEvent.
// id is the RPC's stable per-event id, used to dedupe events in storage.
func DecodeEvent(topics []string, valueXdr string, ledger uint64, txHash string, id string) (ContractEvent, error) {
	if len(topics) < 2 {
		return ContractEvent{}, fmt.Errorf("event %s: not enough topics (got %d)", id, len(topics))
	}

	eventType, err := decodeSymbolTopic(topics[0])
	if err != nil {
		return ContractEvent{}, fmt.Errorf("event %s: topic 0: %w", id, err)
	}

	bountyID, err := decodeU64Topic(topics[1])
	if err != nil {
		return ContractEvent{}, fmt.Errorf("event %s: topic 1: %w", id, err)
	}

	val, err := decodeScVal(valueXdr)
	if err != nil {
		return ContractEvent{}, fmt.Errorf("event %s: value: %w", id, err)
	}

	payload := make(map[string]any)

	switch eventType {
	case "posted":
		// Payload: (owner, amount, token, claim_deadline, arbiter, review_window)
		vec, ok := val.GetVec()
		if !ok || vec == nil || len(*vec) != 6 {
			return ContractEvent{}, fmt.Errorf("event %s: invalid payload for posted event", id)
		}
		owner, err := scValToAddress((*vec)[0])
		if err != nil {
			return ContractEvent{}, fmt.Errorf("event %s: owner: %w", id, err)
		}
		payload["owner"] = owner

		amount, err := scValToI128String((*vec)[1])
		if err != nil {
			return ContractEvent{}, fmt.Errorf("event %s: amount: %w", id, err)
		}
		payload["amount"] = amount

		token, err := scValToAddress((*vec)[2])
		if err != nil {
			return ContractEvent{}, fmt.Errorf("event %s: token: %w", id, err)
		}
		payload["token"] = token

		deadline, ok := (*vec)[3].GetU64()
		if !ok {
			return ContractEvent{}, fmt.Errorf("event %s: claim_deadline is not a u64", id)
		}
		payload["claim_deadline"] = uint64(deadline)

		arbiter, err := scValToAddress((*vec)[4])
		if err != nil {
			return ContractEvent{}, fmt.Errorf("event %s: arbiter: %w", id, err)
		}
		payload["arbiter"] = arbiter

		reviewWindow, ok := (*vec)[5].GetU64()
		if !ok {
			return ContractEvent{}, fmt.Errorf("event %s: review_window is not a u64", id)
		}
		payload["review_window"] = uint64(reviewWindow)

	case "claimed":
		// Payload: claimant (address)
		claimant, err := scValToAddress(val)
		if err != nil {
			return ContractEvent{}, fmt.Errorf("event %s: claimant: %w", id, err)
		}
		payload["claimant"] = claimant

	case "submitted":
		// Payload: (claimant, link, review_ends)
		vec, ok := val.GetVec()
		if !ok || vec == nil || len(*vec) != 3 {
			return ContractEvent{}, fmt.Errorf("event %s: invalid payload for submitted event", id)
		}
		claimant, err := scValToAddress((*vec)[0])
		if err != nil {
			return ContractEvent{}, fmt.Errorf("event %s: claimant: %w", id, err)
		}
		payload["claimant"] = claimant

		link, ok := (*vec)[1].GetStr()
		if !ok {
			return ContractEvent{}, fmt.Errorf("event %s: link is not a string", id)
		}
		payload["link"] = string(link)

		reviewEnds, ok := (*vec)[2].GetU64()
		if !ok {
			return ContractEvent{}, fmt.Errorf("event %s: review_ends is not a u64", id)
		}
		payload["review_ends"] = uint64(reviewEnds)

	case "rejected":
		// Payload: (reason, new_deadline). new_deadline is the resulting
		// claim_deadline on a first rejection, or the dispute_ends on a
		// second — the caller must track rejection_count to know which.
		vec, ok := val.GetVec()
		if !ok || vec == nil || len(*vec) != 2 {
			return ContractEvent{}, fmt.Errorf("event %s: invalid payload for rejected event", id)
		}
		reason, ok := (*vec)[0].GetStr()
		if !ok {
			return ContractEvent{}, fmt.Errorf("event %s: reason is not a string", id)
		}
		payload["reason"] = string(reason)

		newDeadline, ok := (*vec)[1].GetU64()
		if !ok {
			return ContractEvent{}, fmt.Errorf("event %s: new_deadline is not a u64", id)
		}
		payload["new_deadline"] = uint64(newDeadline)

	case "disputed":
		// Payload: dispute_ends (u64, not wrapped in a vec)
		disputeEnds, ok := val.GetU64()
		if !ok {
			return ContractEvent{}, fmt.Errorf("event %s: dispute_ends is not a u64", id)
		}
		payload["dispute_ends"] = uint64(disputeEnds)

	case "resolved":
		// Payload: (claimant_amount, owner_amount) — the amount each side
		// actually received, from either resolve_dispute or split_unresolved.
		vec, ok := val.GetVec()
		if !ok || vec == nil || len(*vec) != 2 {
			return ContractEvent{}, fmt.Errorf("event %s: invalid payload for resolved event", id)
		}
		claimantAmount, err := scValToI128String((*vec)[0])
		if err != nil {
			return ContractEvent{}, fmt.Errorf("event %s: claimant_amount: %w", id, err)
		}
		payload["claimant_amount"] = claimantAmount

		ownerAmount, err := scValToI128String((*vec)[1])
		if err != nil {
			return ContractEvent{}, fmt.Errorf("event %s: owner_amount: %w", id, err)
		}
		payload["owner_amount"] = ownerAmount

	case "completed":
		// Payload: (claimant, amount)
		vec, ok := val.GetVec()
		if !ok || vec == nil || len(*vec) != 2 {
			return ContractEvent{}, fmt.Errorf("event %s: invalid payload for completed event", id)
		}
		claimant, err := scValToAddress((*vec)[0])
		if err != nil {
			return ContractEvent{}, fmt.Errorf("event %s: claimant: %w", id, err)
		}
		payload["claimant"] = claimant

		amount, err := scValToI128String((*vec)[1])
		if err != nil {
			return ContractEvent{}, fmt.Errorf("event %s: amount: %w", id, err)
		}
		payload["amount"] = amount

	case "cancelled":
		// Payload: (owner, amount)
		vec, ok := val.GetVec()
		if !ok || vec == nil || len(*vec) != 2 {
			return ContractEvent{}, fmt.Errorf("event %s: invalid payload for cancelled event", id)
		}
		owner, err := scValToAddress((*vec)[0])
		if err != nil {
			return ContractEvent{}, fmt.Errorf("event %s: owner: %w", id, err)
		}
		payload["owner"] = owner

		amount, err := scValToI128String((*vec)[1])
		if err != nil {
			return ContractEvent{}, fmt.Errorf("event %s: amount: %w", id, err)
		}
		payload["amount"] = amount

	default:
		return ContractEvent{}, fmt.Errorf("event %s: %w: %q", id, ErrUnknownEventType, eventType)
	}

	return ContractEvent{
		ID:       id,
		Type:     eventType,
		BountyID: bountyID,
		Ledger:   ledger,
		TxHash:   txHash,
		Payload:  payload,
	}, nil
}

// DecodeContractBounty decodes the get_bounty simulateTransaction result (a
// base64 XDR ScVal) into a ContractBounty.
//
// The contract's #[contracttype] Bounty struct is encoded as an ScVal map
// with Symbol keys, sorted alphabetically by field name: amount, arbiter,
// claim_deadline, claimant, created_at, description, dispute_ends, id,
// last_rejection_reason, owner, rejection_count, review_ends,
// review_window, status, submission_link, title, token. A unit enum
// variant such as BountyStatus::Open encodes as a one-element vec holding
// the variant's name as a Symbol. Option<Address> and Option<String> encode
// as ScvVoid for None, or the value itself for Some. All of this was
// verified against a real testnet get_bounty response.
func DecodeContractBounty(xdrBase64 string) (ContractBounty, error) {
	val, err := decodeScVal(xdrBase64)
	if err != nil {
		return ContractBounty{}, err
	}

	m, ok := val.GetMap()
	if !ok || m == nil {
		return ContractBounty{}, fmt.Errorf("expected bounty map, got %v", val.Type)
	}

	fields := make(map[string]xdr.ScVal, len(*m))
	for _, entry := range *m {
		key, ok := entry.Key.GetSym()
		if !ok {
			return ContractBounty{}, fmt.Errorf("bounty map key is not a symbol")
		}
		fields[string(key)] = entry.Val
	}

	field := func(name string) (xdr.ScVal, error) {
		v, ok := fields[name]
		if !ok {
			return xdr.ScVal{}, fmt.Errorf("bounty map missing field %q", name)
		}
		return v, nil
	}

	var b ContractBounty

	ownerVal, err := field("owner")
	if err != nil {
		return ContractBounty{}, err
	}
	if b.Owner, err = scValToAddress(ownerVal); err != nil {
		return ContractBounty{}, fmt.Errorf("owner: %w", err)
	}

	titleVal, err := field("title")
	if err != nil {
		return ContractBounty{}, err
	}
	title, ok := titleVal.GetStr()
	if !ok {
		return ContractBounty{}, fmt.Errorf("title is not a string")
	}
	b.Title = string(title)

	descVal, err := field("description")
	if err != nil {
		return ContractBounty{}, err
	}
	description, ok := descVal.GetStr()
	if !ok {
		return ContractBounty{}, fmt.Errorf("description is not a string")
	}
	b.Description = string(description)

	amountVal, err := field("amount")
	if err != nil {
		return ContractBounty{}, err
	}
	if b.Amount, err = scValToI128String(amountVal); err != nil {
		return ContractBounty{}, fmt.Errorf("amount: %w", err)
	}

	tokenVal, err := field("token")
	if err != nil {
		return ContractBounty{}, err
	}
	if b.Token, err = scValToAddress(tokenVal); err != nil {
		return ContractBounty{}, fmt.Errorf("token: %w", err)
	}

	statusVal, err := field("status")
	if err != nil {
		return ContractBounty{}, err
	}
	if b.Status, err = decodeStatusEnum(statusVal); err != nil {
		return ContractBounty{}, fmt.Errorf("status: %w", err)
	}

	claimantVal, err := field("claimant")
	if err != nil {
		return ContractBounty{}, err
	}
	if claimantVal.Type != xdr.ScValTypeScvVoid {
		claimant, err := scValToAddress(claimantVal)
		if err != nil {
			return ContractBounty{}, fmt.Errorf("claimant: %w", err)
		}
		b.Claimant = &claimant
	}

	createdAtVal, err := field("created_at")
	if err != nil {
		return ContractBounty{}, err
	}
	createdAt, ok := createdAtVal.GetU64()
	if !ok {
		return ContractBounty{}, fmt.Errorf("created_at is not a u64")
	}
	b.CreatedAt = uint64(createdAt)

	deadlineVal, err := field("claim_deadline")
	if err != nil {
		return ContractBounty{}, err
	}
	deadline, ok := deadlineVal.GetU64()
	if !ok {
		return ContractBounty{}, fmt.Errorf("claim_deadline is not a u64")
	}
	b.ClaimDeadline = uint64(deadline)

	arbiterVal, err := field("arbiter")
	if err != nil {
		return ContractBounty{}, err
	}
	if b.Arbiter, err = scValToAddress(arbiterVal); err != nil {
		return ContractBounty{}, fmt.Errorf("arbiter: %w", err)
	}

	reviewWindowVal, err := field("review_window")
	if err != nil {
		return ContractBounty{}, err
	}
	reviewWindow, ok := reviewWindowVal.GetU64()
	if !ok {
		return ContractBounty{}, fmt.Errorf("review_window is not a u64")
	}
	b.ReviewWindow = uint64(reviewWindow)

	reviewEndsVal, err := field("review_ends")
	if err != nil {
		return ContractBounty{}, err
	}
	reviewEnds, ok := reviewEndsVal.GetU64()
	if !ok {
		return ContractBounty{}, fmt.Errorf("review_ends is not a u64")
	}
	b.ReviewEnds = uint64(reviewEnds)

	disputeEndsVal, err := field("dispute_ends")
	if err != nil {
		return ContractBounty{}, err
	}
	disputeEnds, ok := disputeEndsVal.GetU64()
	if !ok {
		return ContractBounty{}, fmt.Errorf("dispute_ends is not a u64")
	}
	b.DisputeEnds = uint64(disputeEnds)

	rejectionCountVal, err := field("rejection_count")
	if err != nil {
		return ContractBounty{}, err
	}
	rejectionCount, ok := rejectionCountVal.GetU32()
	if !ok {
		return ContractBounty{}, fmt.Errorf("rejection_count is not a u32")
	}
	b.RejectionCount = uint32(rejectionCount)

	submissionLinkVal, err := field("submission_link")
	if err != nil {
		return ContractBounty{}, err
	}
	if submissionLinkVal.Type != xdr.ScValTypeScvVoid {
		link, ok := submissionLinkVal.GetStr()
		if !ok {
			return ContractBounty{}, fmt.Errorf("submission_link is not a string")
		}
		s := string(link)
		b.SubmissionLink = &s
	}

	lastRejectionReasonVal, err := field("last_rejection_reason")
	if err != nil {
		return ContractBounty{}, err
	}
	if lastRejectionReasonVal.Type != xdr.ScValTypeScvVoid {
		reason, ok := lastRejectionReasonVal.GetStr()
		if !ok {
			return ContractBounty{}, fmt.Errorf("last_rejection_reason is not a string")
		}
		s := string(reason)
		b.LastRejectionReason = &s
	}

	return b, nil
}

func decodeScVal(b64 string) (xdr.ScVal, error) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return xdr.ScVal{}, fmt.Errorf("decode base64: %w", err)
	}
	var v xdr.ScVal
	if err := v.UnmarshalBinary(raw); err != nil {
		return xdr.ScVal{}, fmt.Errorf("decode xdr: %w", err)
	}
	return v, nil
}

func decodeSymbolTopic(b64 string) (string, error) {
	v, err := decodeScVal(b64)
	if err != nil {
		return "", err
	}
	sym, ok := v.GetSym()
	if !ok {
		return "", fmt.Errorf("expected symbol, got %v", v.Type)
	}
	return string(sym), nil
}

func decodeU64Topic(b64 string) (uint64, error) {
	v, err := decodeScVal(b64)
	if err != nil {
		return 0, err
	}
	u, ok := v.GetU64()
	if !ok {
		return 0, fmt.Errorf("expected u64, got %v", v.Type)
	}
	return uint64(u), nil
}

func scValToAddress(v xdr.ScVal) (string, error) {
	addr, ok := v.GetAddress()
	if !ok {
		return "", fmt.Errorf("expected address, got %v", v.Type)
	}
	s, err := addr.String()
	if err != nil {
		return "", fmt.Errorf("render address: %w", err)
	}
	return s, nil
}

func scValToI128String(v xdr.ScVal) (string, error) {
	parts, ok := v.GetI128()
	if !ok {
		return "", fmt.Errorf("expected i128, got %v", v.Type)
	}
	return i128PartsToBigInt(parts).String(), nil
}

// i128PartsToBigInt combines the hi/lo halves of an XDR Int128Parts into a
// full-precision signed value. Using only Lo silently truncates any amount
// at or above 2^64 stroops (~1.8e12 whole units) to its low 64 bits.
func i128PartsToBigInt(parts xdr.Int128Parts) *big.Int {
	result := big.NewInt(int64(parts.Hi))
	result.Lsh(result, 64)
	result.Or(result, new(big.Int).SetUint64(uint64(parts.Lo)))
	return result
}

// decodeStatusEnum decodes a unit enum variant (e.g. BountyStatus::Open),
// encoded by soroban-sdk as a one-element vec holding the variant name as a
// Symbol, into its lowercase name ("open").
func decodeStatusEnum(v xdr.ScVal) (string, error) {
	vec, ok := v.GetVec()
	if !ok || vec == nil || len(*vec) == 0 {
		return "", fmt.Errorf("expected non-empty vec, got %v", v.Type)
	}
	sym, ok := (*vec)[0].GetSym()
	if !ok {
		return "", fmt.Errorf("status variant is not a symbol")
	}
	return strings.ToLower(string(sym)), nil
}
