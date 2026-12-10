ALTER TABLE bounties DROP CONSTRAINT IF EXISTS bounties_status_check;
ALTER TABLE bounties ADD CONSTRAINT bounties_status_check
    CHECK (status IN ('open','claimed','completed','cancelled'));

ALTER TABLE bounties DROP COLUMN IF EXISTS last_rejection_reason;
ALTER TABLE bounties DROP COLUMN IF EXISTS submission_link;
ALTER TABLE bounties DROP COLUMN IF EXISTS rejection_count;
ALTER TABLE bounties DROP COLUMN IF EXISTS dispute_ends;
ALTER TABLE bounties DROP COLUMN IF EXISTS review_ends;
ALTER TABLE bounties DROP COLUMN IF EXISTS review_window;
ALTER TABLE bounties DROP COLUMN IF EXISTS arbiter;
