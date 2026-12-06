-- +goose Up
-- One row per tool call a Run made through the Tool Broker, keyed so that a
-- repeated call is recognised. The row is written before the tool is
-- contacted. Arguments and results are tool content, so rows are purged after
-- a retention period (ADR-0007).
CREATE TABLE tool_calls (
  run_uid     text        NOT NULL,
  step        bigint      NOT NULL,
  call_id     text        NOT NULL,
  colony      text        NOT NULL,
  run         text        NOT NULL,
  attempt     integer     NOT NULL,
  tool        text        NOT NULL,
  fingerprint text        NOT NULL,
  state       text        NOT NULL CHECK (state IN ('started', 'completed', 'unknown')),
  result      bytea,
  is_error    boolean     NOT NULL DEFAULT false,
  started_at  timestamptz NOT NULL DEFAULT now(),
  finished_at timestamptz,
  PRIMARY KEY (run_uid, step, call_id)
);

CREATE INDEX tool_calls_started_at_idx ON tool_calls (started_at);

-- +goose Down
DROP TABLE tool_calls;
