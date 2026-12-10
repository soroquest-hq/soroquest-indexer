package db

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrBountyNotFound is returned by GetBounty when no row matches the given
// id. Any other error from GetBounty is a real failure (e.g. a connectivity
// problem) and must not be treated as "the bounty doesn't exist".
var ErrBountyNotFound = errors.New("bounty not found")

// Bounty mirrors the bounties table.
type Bounty struct {
	ID          uint64  `json:"id"`
	Owner       string  `json:"owner"`
	Title       string  `json:"title"`
	Description string  `json:"description"`
	Amount      string  `json:"amount"` // raw i128 as decimal string
	Token       string  `json:"token"`
	Status      string  `json:"status"` // open|claimed|submitted|disputed|completed|cancelled
	Claimant    *string `json:"claimant"`
	// Trusted third party who resolves a dispute. Fixed at creation.
	Arbiter string `json:"arbiter"`
	// Ledgers given to the owner (or arbiter, once disputed) to act before
	// the matching permissionless fallback becomes callable. Fixed at
	// creation.
	ReviewWindow        uint64    `json:"review_window"`
	CreatedAt           uint64    `json:"created_at"` // ledger sequence
	ClaimDeadline       uint64    `json:"claim_deadline"`
	ReviewEnds          uint64    `json:"review_ends"`  // 0 until submit_work
	DisputeEnds         uint64    `json:"dispute_ends"` // 0 until a second rejection
	RejectionCount      uint32    `json:"rejection_count"`
	SubmissionLink      *string   `json:"submission_link"`
	LastRejectionReason *string   `json:"last_rejection_reason"`
	UpdatedAt           time.Time `json:"updated_at"`
}

// ListFilter holds query parameters for listing bounties.
type ListFilter struct {
	Status *string
	Limit  int
	Offset int
}

// InsertBounty inserts a new bounty record.
func (d *DB) InsertBounty(ctx context.Context, tx pgx.Tx, b Bounty) error {
	query := `
		INSERT INTO bounties (
			id, owner, title, description, amount, token, status, claimant,
			arbiter, review_window, created_at, claim_deadline, review_ends,
			dispute_ends, rejection_count, submission_link, last_rejection_reason
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17
		)
	`
	_, err := tx.Exec(ctx, query,
		b.ID, b.Owner, b.Title, b.Description, b.Amount, b.Token, b.Status, b.Claimant,
		b.Arbiter, b.ReviewWindow, b.CreatedAt, b.ClaimDeadline, b.ReviewEnds,
		b.DisputeEnds, b.RejectionCount, b.SubmissionLink, b.LastRejectionReason,
	)
	return err
}

// UpdateBounty updates an existing bounty record's mutable fields. Owner,
// title, description, amount, token, arbiter, review_window and created_at
// never change after creation and are not touched here.
func (d *DB) UpdateBounty(ctx context.Context, tx pgx.Tx, b Bounty) error {
	query := `
		UPDATE bounties
		SET status = $1, claimant = $2, claim_deadline = $3, review_ends = $4,
			dispute_ends = $5, rejection_count = $6, submission_link = $7,
			last_rejection_reason = $8, updated_at = NOW()
		WHERE id = $9
	`
	_, err := tx.Exec(ctx, query,
		b.Status, b.Claimant, b.ClaimDeadline, b.ReviewEnds, b.DisputeEnds,
		b.RejectionCount, b.SubmissionLink, b.LastRejectionReason, b.ID,
	)
	return err
}

// querier is satisfied by both *pgxpool.Pool and pgx.Tx, so a bounty can be
// read either outside a transaction (the API) or inside one (ingestion,
// where it must see the transaction's own uncommitted writes).
type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

const bountyColumns = `
	id, owner, title, description, amount, token, status, claimant,
	arbiter, review_window, created_at, claim_deadline, review_ends,
	dispute_ends, rejection_count, submission_link, last_rejection_reason, updated_at
`

const getBountyQuery = `SELECT ` + bountyColumns + ` FROM bounties WHERE id = $1`

func scanBountyRow(row pgx.Row) (Bounty, error) {
	var b Bounty
	err := row.Scan(
		&b.ID, &b.Owner, &b.Title, &b.Description, &b.Amount, &b.Token, &b.Status, &b.Claimant,
		&b.Arbiter, &b.ReviewWindow, &b.CreatedAt, &b.ClaimDeadline, &b.ReviewEnds,
		&b.DisputeEnds, &b.RejectionCount, &b.SubmissionLink, &b.LastRejectionReason, &b.UpdatedAt,
	)
	return b, err
}

func scanBounty(ctx context.Context, q querier, id uint64) (Bounty, error) {
	b, err := scanBountyRow(q.QueryRow(ctx, getBountyQuery, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Bounty{}, fmt.Errorf("bounty %d: %w", id, ErrBountyNotFound)
	}
	if err != nil {
		return Bounty{}, fmt.Errorf("get bounty %d: %w", id, err)
	}
	return b, nil
}

// GetBounty fetches a single bounty by ID.
func (d *DB) GetBounty(ctx context.Context, id uint64) (Bounty, error) {
	return scanBounty(ctx, d.pool, id)
}

// GetBountyTx fetches a single bounty by ID within an existing transaction,
// so ingestion sees its own uncommitted writes and a consistent snapshot.
func (d *DB) GetBountyTx(ctx context.Context, tx pgx.Tx, id uint64) (Bounty, error) {
	return scanBounty(ctx, tx, id)
}

// ListBounties fetches bounties with optional filters and pagination.
func (d *DB) ListBounties(ctx context.Context, statusFilter *string, ownerFilter *string, claimantFilter *string, limit, offset int) ([]Bounty, int, error) {
	var bounties []Bounty
	var total int

	queryConditions := []string{}
	args := []interface{}{}
	argId := 1

	if statusFilter != nil {
		queryConditions = append(queryConditions, fmt.Sprintf("status = $%d", argId))
		args = append(args, *statusFilter)
		argId++
	}
	if ownerFilter != nil {
		queryConditions = append(queryConditions, fmt.Sprintf("owner = $%d", argId))
		args = append(args, *ownerFilter)
		argId++
	}
	if claimantFilter != nil {
		queryConditions = append(queryConditions, fmt.Sprintf("claimant = $%d", argId))
		args = append(args, *claimantFilter)
		argId++
	}

	whereClause := ""
	if len(queryConditions) > 0 {
		whereClause = " WHERE " + strings.Join(queryConditions, " AND ")
	}

	// 1. Get total count
	countQuery := `SELECT COUNT(*) FROM bounties` + whereClause
	err := d.pool.QueryRow(ctx, countQuery, args...).Scan(&total)
	if err != nil {
		return nil, 0, err
	}

	// 2. Fetch data
	dataQuery := `
		SELECT ` + bountyColumns + `
		FROM bounties
	` + whereClause + `
		ORDER BY id DESC
		LIMIT $` + fmt.Sprint(argId) + ` OFFSET $` + fmt.Sprint(argId+1)

	args = append(args, limit, offset)

	rows, err := d.pool.Query(ctx, dataQuery, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	for rows.Next() {
		b, err := scanBountyRow(rows)
		if err != nil {
			return nil, 0, err
		}
		bounties = append(bounties, b)
	}

	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	return bounties, total, nil
}

// GetStats returns platform-wide aggregate statistics.
func (d *DB) GetStats(ctx context.Context) (Stats, error) {
	query := `
		SELECT 
			COUNT(*),
			COUNT(*) FILTER (WHERE status = 'open'),
			COUNT(*) FILTER (WHERE status = 'claimed'),
			COUNT(*) FILTER (WHERE status = 'completed'),
			COUNT(*) FILTER (WHERE status = 'cancelled'),
			COALESCE(SUM(amount) FILTER (WHERE status = 'completed'), 0)
		FROM bounties
	`
	var s Stats
	err := d.pool.QueryRow(ctx, query).Scan(
		&s.Total, &s.Open, &s.Claimed, &s.Completed, &s.Cancelled, &s.TotalUSDC,
	)
	return s, err
}

// Stats holds aggregate bounty statistics.
type Stats struct {
	Total     int    `json:"total"`
	Open      int    `json:"open"`
	Claimed   int    `json:"claimed"`
	Completed int    `json:"completed"`
	Cancelled int    `json:"cancelled"`
	TotalUSDC string `json:"total_usdc"` // sum of completed bounty amounts
}
