-- +goose Up
-- A person who decides an Approval is recorded by OIDC issuer and subject
-- (vibeD ADR-0003). decided_by keeps the subject; this is the issuer, empty
-- for an operator token and for the Keeper.
ALTER TABLE approvals ADD COLUMN decided_by_iss text NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE approvals DROP COLUMN decided_by_iss;
