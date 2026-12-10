-- Phase 4A: the contract's post_bounty now takes an arbiter and a review
-- window, and submit_work/reject_work/resolve_dispute/split_unresolved
-- drive bounties through two new states (submitted, disputed) tracked with
-- these additional fields.
ALTER TABLE bounties ADD COLUMN IF NOT EXISTS arbiter TEXT NOT NULL DEFAULT '';
ALTER TABLE bounties ADD COLUMN IF NOT EXISTS review_window BIGINT NOT NULL DEFAULT 0;
ALTER TABLE bounties ADD COLUMN IF NOT EXISTS review_ends BIGINT NOT NULL DEFAULT 0;
ALTER TABLE bounties ADD COLUMN IF NOT EXISTS dispute_ends BIGINT NOT NULL DEFAULT 0;
ALTER TABLE bounties ADD COLUMN IF NOT EXISTS rejection_count INT NOT NULL DEFAULT 0;
ALTER TABLE bounties ADD COLUMN IF NOT EXISTS submission_link TEXT;
ALTER TABLE bounties ADD COLUMN IF NOT EXISTS last_rejection_reason TEXT;

ALTER TABLE bounties DROP CONSTRAINT IF EXISTS bounties_status_check;
ALTER TABLE bounties ADD CONSTRAINT bounties_status_check
    CHECK (status IN ('open','claimed','submitted','disputed','completed','cancelled'));
