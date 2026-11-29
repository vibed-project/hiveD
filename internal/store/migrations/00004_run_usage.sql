-- +goose Up
CREATE TABLE run_usage (
  run_uid       text   PRIMARY KEY,
  colony        text   NOT NULL,
  run           text   NOT NULL,
  input_tokens  bigint NOT NULL,
  output_tokens bigint NOT NULL,
  total_tokens  bigint NOT NULL,
  calls         bigint NOT NULL,
  updated_at    timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX run_usage_run_idx ON run_usage (colony, run);

-- +goose Down
DROP TABLE run_usage;
