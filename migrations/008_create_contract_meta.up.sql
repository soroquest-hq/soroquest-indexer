-- Records which contract_id this database's bounty data was indexed from.
-- Bounty IDs restart at 1 on a new contract deployment, so a database that
-- already holds data must never be pointed at a different contract without
-- an operator's explicit decision (see db.EnsureContractID).
CREATE TABLE IF NOT EXISTS contract_meta (
    id          INT PRIMARY KEY DEFAULT 1,
    contract_id TEXT NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
