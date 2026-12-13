-- +goose Up
-- A tool call a Policy holds for a person to decide (ADR-0009) is recorded
-- as pending: written, not sent.
ALTER TABLE tool_calls DROP CONSTRAINT tool_calls_state_check;
ALTER TABLE tool_calls ADD CONSTRAINT tool_calls_state_check
  CHECK (state IN ('pending', 'started', 'completed', 'unknown'));

-- One row per held call. It holds the call's arguments, which are tool
-- content, so it is deleted with its call record when that is purged.
CREATE TABLE approvals (
  colony       text        NOT NULL,
  name         text        NOT NULL,
  run          text        NOT NULL,
  run_uid      text        NOT NULL,
  attempt      integer     NOT NULL,
  step         bigint      NOT NULL,
  call_id      text        NOT NULL,
  tool         text        NOT NULL,
  risk_class   text        NOT NULL,
  policy       text        NOT NULL,
  arguments    bytea       NOT NULL,
  state        text        NOT NULL CHECK (state IN ('pending', 'approved', 'denied', 'expired')),
  requested_at timestamptz NOT NULL DEFAULT now(),
  deadline     timestamptz NOT NULL,
  decided_by   text        NOT NULL DEFAULT '',
  decided_at   timestamptz,
  reason       text        NOT NULL DEFAULT '',
  PRIMARY KEY (colony, name),
  UNIQUE (run_uid, step, call_id),
  FOREIGN KEY (run_uid, step, call_id) REFERENCES tool_calls (run_uid, step, call_id) ON DELETE CASCADE
);

CREATE INDEX approvals_pending_idx ON approvals (run_uid) WHERE state = 'pending';

-- +goose Down
DROP TABLE approvals;
DELETE FROM tool_calls WHERE state = 'pending';
ALTER TABLE tool_calls DROP CONSTRAINT tool_calls_state_check;
ALTER TABLE tool_calls ADD CONSTRAINT tool_calls_state_check
  CHECK (state IN ('started', 'completed', 'unknown'));
