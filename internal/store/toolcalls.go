package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// ToolCallState says how far a tool call got.
type ToolCallState string

const (
	// ToolCallStarted means the Broker recorded the call and may have sent it.
	// A record that is still started after the Keeper stopped has an unknown
	// outcome.
	ToolCallStarted ToolCallState = "started"
	// ToolCallCompleted means the tool answered and Result holds the answer.
	ToolCallCompleted ToolCallState = "completed"
	// ToolCallUnknown means the call may or may not have run: the Broker sent
	// it and then lost the connection or ran out of time.
	ToolCallUnknown ToolCallState = "unknown"
	// ToolCallPending means the call waits for an Approval and has not been
	// sent. Approving it moves it to started; denying it, to completed.
	ToolCallPending ToolCallState = "pending"
)

// ToolCall is the record of one call a Run made through the Tool Broker. It
// holds tool content, so it is kept apart from Events and purged on a timer.
type ToolCall struct {
	// RunUID, Step and CallID identify the call. A repeat of the same call has
	// the same three.
	RunUID string
	Step   int64
	CallID string

	Colony, Run string
	Attempt     int32
	// Tool is the name the model called.
	Tool string
	// Fingerprint is a digest of the tool and arguments, so that a different
	// call under the same key is noticed.
	Fingerprint string
	State       ToolCallState
	// Result is the tool's answer as JSON. It is set when State is completed.
	Result     []byte
	IsError    bool
	StartedAt  time.Time
	FinishedAt time.Time
}

// ToolCallStore keeps the Tool Broker's call records.
type ToolCallStore interface {
	// BeginToolCall records c as started if no call has that key. It reports
	// whether it did. If the key is taken it returns the earlier record and
	// changes nothing, whatever that record says.
	BeginToolCall(ctx context.Context, c ToolCall) (earlier ToolCall, created bool, err error)
	// GetToolCall returns a call's record, or ErrNotFound.
	GetToolCall(ctx context.Context, runUID string, step int64, callID string) (ToolCall, error)
	// FinishToolCall moves a started call to completed or unknown, or a
	// pending one to completed when its Approval is denied. It returns
	// ErrNotFound otherwise: a record never changes twice.
	FinishToolCall(ctx context.Context, runUID string, step int64, callID string, state ToolCallState, result []byte, isError bool) error
	// PurgeToolCalls deletes records that started before the given time, with
	// their Approvals, and returns how many. A call still waiting for its
	// Approval is kept.
	PurgeToolCalls(ctx context.Context, before time.Time) (int64, error)
}

// ErrInvalidToolCall means a call record lacked its key, or finished in a
// state other than completed or unknown.
var ErrInvalidToolCall = errors.New("store: invalid tool call")

func checkToolCall(c ToolCall) error {
	if c.RunUID == "" || c.CallID == "" || c.Step < 0 || c.Tool == "" || c.Fingerprint == "" {
		return fmt.Errorf("%w: run %q, step %d, call %q", ErrInvalidToolCall, c.RunUID, c.Step, c.CallID)
	}
	return nil
}

func checkFinish(state ToolCallState) error {
	if state != ToolCallCompleted && state != ToolCallUnknown {
		return fmt.Errorf("%w: cannot finish in state %q", ErrInvalidToolCall, state)
	}
	return nil
}

type toolCallKey struct {
	run    string
	step   int64
	callID string
}

func (m *MemoryStore) BeginToolCall(_ context.Context, c ToolCall) (ToolCall, bool, error) {
	if err := checkToolCall(c); err != nil {
		return ToolCall{}, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	k := toolCallKey{c.RunUID, c.Step, c.CallID}
	if old, ok := m.toolCalls[k]; ok {
		return old, false, nil
	}
	if m.toolCalls == nil {
		m.toolCalls = map[toolCallKey]ToolCall{}
	}
	c.State = ToolCallStarted
	c.Result = nil
	c.IsError = false
	c.StartedAt = time.Now().UTC()
	c.FinishedAt = time.Time{}
	m.toolCalls[k] = c
	return c, true, nil
}

func (m *MemoryStore) GetToolCall(_ context.Context, runUID string, step int64, callID string) (ToolCall, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.toolCalls[toolCallKey{runUID, step, callID}]
	if !ok {
		return ToolCall{}, ErrNotFound
	}
	return c, nil
}

func (m *MemoryStore) FinishToolCall(_ context.Context, runUID string, step int64, callID string, state ToolCallState, result []byte, isError bool) error {
	if err := checkFinish(state); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	k := toolCallKey{runUID, step, callID}
	c, ok := m.toolCalls[k]
	// A pending call may only be answered, as a denied one is.
	finishable := c.State == ToolCallStarted || (c.State == ToolCallPending && state == ToolCallCompleted)
	if !ok || !finishable {
		return ErrNotFound
	}
	c.State = state
	c.Result = append([]byte(nil), result...)
	c.IsError = isError
	c.FinishedAt = time.Now().UTC()
	m.toolCalls[k] = c
	return nil
}

func (m *MemoryStore) PurgeToolCalls(_ context.Context, before time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	for k, c := range m.toolCalls {
		if c.StartedAt.Before(before) && c.State != ToolCallPending {
			delete(m.toolCalls, k)
			n++
		}
	}
	for id, a := range m.approvals {
		if !m.approvalLive(a) {
			delete(m.approvals, id)
		}
	}
	return n, nil
}

func (s *PostgresStore) BeginToolCall(ctx context.Context, c ToolCall) (ToolCall, bool, error) {
	if err := checkToolCall(c); err != nil {
		return ToolCall{}, false, err
	}
	tag, err := s.pool.Exec(ctx, `
		INSERT INTO tool_calls (run_uid, step, call_id, colony, run, attempt, tool, fingerprint, state)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'started')
		ON CONFLICT (run_uid, step, call_id) DO NOTHING`,
		c.RunUID, c.Step, c.CallID, c.Colony, c.Run, c.Attempt, c.Tool, c.Fingerprint)
	if err != nil {
		return ToolCall{}, false, fmt.Errorf("store: begin tool call: %w", err)
	}
	// Read the row back either way: a created row has its server time, and an
	// existing one is the answer.
	got, err := s.GetToolCall(ctx, c.RunUID, c.Step, c.CallID)
	if err != nil {
		return ToolCall{}, false, err
	}
	return got, tag.RowsAffected() == 1, nil
}

func (s *PostgresStore) GetToolCall(ctx context.Context, runUID string, step int64, callID string) (ToolCall, error) {
	var c ToolCall
	var finished *time.Time
	err := s.pool.QueryRow(ctx, `
		SELECT run_uid, step, call_id, colony, run, attempt, tool, fingerprint, state,
			result, is_error, started_at, finished_at
		FROM tool_calls WHERE run_uid = $1 AND step = $2 AND call_id = $3`, runUID, step, callID).
		Scan(&c.RunUID, &c.Step, &c.CallID, &c.Colony, &c.Run, &c.Attempt, &c.Tool, &c.Fingerprint,
			&c.State, &c.Result, &c.IsError, &c.StartedAt, &finished)
	if errors.Is(err, pgx.ErrNoRows) {
		// Purged between the insert and the read.
		return ToolCall{}, ErrNotFound
	}
	if err != nil {
		return ToolCall{}, fmt.Errorf("store: get tool call: %w", err)
	}
	if finished != nil {
		c.FinishedAt = *finished
	}
	return c, nil
}

func (s *PostgresStore) FinishToolCall(ctx context.Context, runUID string, step int64, callID string, state ToolCallState, result []byte, isError bool) error {
	if err := checkFinish(state); err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE tool_calls SET state = $4, result = $5, is_error = $6, finished_at = now()
		WHERE run_uid = $1 AND step = $2 AND call_id = $3
			AND (state = 'started' OR (state = 'pending' AND $4 = 'completed'))`,
		runUID, step, callID, string(state), result, isError)
	if err != nil {
		return fmt.Errorf("store: finish tool call: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) PurgeToolCalls(ctx context.Context, before time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM tool_calls WHERE started_at < $1 AND state <> 'pending'`, before)
	if err != nil {
		return 0, fmt.Errorf("store: purge tool calls: %w", err)
	}
	return tag.RowsAffected(), nil
}

var (
	_ ToolCallStore = (*MemoryStore)(nil)
	_ ToolCallStore = (*PostgresStore)(nil)
)
