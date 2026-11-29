package store

import (
	"context"
	"errors"
	"fmt"
)

// Usage is what a Run has spent on model calls, over all its attempts.
type Usage struct {
	InputTokens  int64
	OutputTokens int64
	TotalTokens  int64
	Calls        int64
}

// UsageStore keeps each Run's model usage. It is a ledger beside RunStatus: a
// Drone reports status, but only the Model Gateway writes here.
type UsageStore interface {
	// GetUsage returns a Run's usage, which is zero before its first call.
	GetUsage(ctx context.Context, runUID string) (Usage, error)
	// AddUsage adds delta to a Run's usage in one step, so that concurrent
	// additions are all counted, and returns the new total. No field of delta
	// may be negative: usage only grows.
	AddUsage(ctx context.Context, runUID, colony, run string, delta Usage) (Usage, error)
}

// ErrInvalidUsage means a usage addition was negative or named no Run.
var ErrInvalidUsage = errors.New("store: invalid usage")

func checkUsage(runUID string, d Usage) error {
	if runUID == "" || d.InputTokens < 0 || d.OutputTokens < 0 || d.TotalTokens < 0 || d.Calls < 0 {
		return fmt.Errorf("%w: run %q, %+v", ErrInvalidUsage, runUID, d)
	}
	return nil
}

func (m *MemoryStore) GetUsage(_ context.Context, runUID string) (Usage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.usage[runUID], nil
}

func (m *MemoryStore) AddUsage(_ context.Context, runUID, _, _ string, d Usage) (Usage, error) {
	if err := checkUsage(runUID, d); err != nil {
		return Usage{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.usage == nil {
		m.usage = map[string]Usage{}
	}
	u := m.usage[runUID]
	u.InputTokens += d.InputTokens
	u.OutputTokens += d.OutputTokens
	u.TotalTokens += d.TotalTokens
	u.Calls += d.Calls
	m.usage[runUID] = u
	return u, nil
}

func (s *PostgresStore) GetUsage(ctx context.Context, runUID string) (Usage, error) {
	var u Usage
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(SUM(input_tokens), 0)::bigint, COALESCE(SUM(output_tokens), 0)::bigint,
			COALESCE(SUM(total_tokens), 0)::bigint, COALESCE(SUM(calls), 0)::bigint
		FROM run_usage WHERE run_uid = $1`, runUID).
		Scan(&u.InputTokens, &u.OutputTokens, &u.TotalTokens, &u.Calls)
	if err != nil {
		return Usage{}, fmt.Errorf("store: get usage: %w", err)
	}
	return u, nil
}

func (s *PostgresStore) AddUsage(ctx context.Context, runUID, colony, run string, d Usage) (Usage, error) {
	if err := checkUsage(runUID, d); err != nil {
		return Usage{}, err
	}
	var u Usage
	err := s.pool.QueryRow(ctx, `
		INSERT INTO run_usage (run_uid, colony, run, input_tokens, output_tokens, total_tokens, calls)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (run_uid) DO UPDATE SET
			input_tokens = run_usage.input_tokens + EXCLUDED.input_tokens,
			output_tokens = run_usage.output_tokens + EXCLUDED.output_tokens,
			total_tokens = run_usage.total_tokens + EXCLUDED.total_tokens,
			calls = run_usage.calls + EXCLUDED.calls,
			updated_at = now()
		RETURNING input_tokens, output_tokens, total_tokens, calls`,
		runUID, colony, run, d.InputTokens, d.OutputTokens, d.TotalTokens, d.Calls).
		Scan(&u.InputTokens, &u.OutputTokens, &u.TotalTokens, &u.Calls)
	if err != nil {
		return Usage{}, fmt.Errorf("store: add usage: %w", err)
	}
	return u, nil
}

var (
	_ UsageStore = (*MemoryStore)(nil)
	_ UsageStore = (*PostgresStore)(nil)
)
