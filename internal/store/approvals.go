package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// ApprovalState says where an Approval stands (ADR-0009).
type ApprovalState string

const (
	ApprovalPending  ApprovalState = "pending"
	ApprovalApproved ApprovalState = "approved"
	ApprovalDenied   ApprovalState = "denied"
	ApprovalExpired  ApprovalState = "expired"
)

// Approval is a tool call held for a person to decide. It belongs to the
// call record with the same RunUID, Step and CallID, and is purged with it.
type Approval struct {
	Colony, Name string
	Run, RunUID  string
	Attempt      int32
	Step         int64
	CallID       string
	// Tool is the name the model called.
	Tool      string
	RiskClass string
	Policy    string
	// Arguments are the call's arguments as JSON, sent as they are if the
	// call is approved.
	Arguments   []byte
	State       ApprovalState
	RequestedAt time.Time
	Deadline    time.Time
	DecidedBy   string
	// DecidedByIss is the OIDC issuer of a person who decided, with
	// DecidedBy their subject. It is empty for an operator token or the
	// Keeper.
	DecidedByIss string
	DecidedAt    time.Time
	Reason       string
}

// Decider is who decides an Approval: a person by (Issuer, Subject), or an
// operator token's subject or the Keeper with no Issuer.
type Decider struct {
	Subject string
	Issuer  string
}

// ApprovalQuery selects Approvals of one Colony, oldest first.
type ApprovalQuery struct {
	Colony string
	// Run and State narrow the list when set.
	Run       string
	State     ApprovalState
	PageSize  int32
	PageToken string
}

// ApprovalStore keeps Approvals and the calls they hold.
type ApprovalStore interface {
	// RequestApproval records c as a pending call and a as its Approval,
	// together, if no call has c's key. It reports whether it did. If the key
	// is taken it returns the earlier call record and changes nothing.
	RequestApproval(ctx context.Context, c ToolCall, a Approval) (earlier ToolCall, created bool, err error)
	// GetApproval returns an Approval by name, or ErrNotFound.
	GetApproval(ctx context.Context, colony, name string) (Approval, error)
	// ApprovalForCall returns the Approval of a call, or ErrNotFound.
	ApprovalForCall(ctx context.Context, runUID string, step int64, callID string) (Approval, error)
	// ListApprovals returns a page of Approvals.
	ListApprovals(ctx context.Context, q ApprovalQuery) (items []Approval, nextPageToken string, err error)
	// DecideApproval moves a pending Approval to state. It returns ErrNotFound
	// if there is no such Approval and ErrConflict, with the Approval as it
	// is, if it is no longer pending.
	DecideApproval(ctx context.Context, colony, name string, state ApprovalState, by Decider, reason string, at time.Time) (Approval, error)
	// OpenApprovals counts a Run's pending Approvals.
	OpenApprovals(ctx context.Context, runUID string) (int, error)
	// PendingApprovals returns a Run's pending Approvals.
	PendingApprovals(ctx context.Context, runUID string) ([]Approval, error)
	// StartApprovedCall moves the call of an approved Approval from pending to
	// started, just before it is sent. It returns ErrNotFound if the call is
	// not pending: only one caller sends it.
	StartApprovedCall(ctx context.Context, runUID string, step int64, callID string) error
}

// ErrInvalidApproval means an Approval lacked a field it needs.
var ErrInvalidApproval = errors.New("store: invalid approval")

// NewApprovalName returns a name for an Approval requested at t. Names sort
// in the order they were made, which is the order Approvals are listed in.
func NewApprovalName(t time.Time) string {
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Errorf("store: reading random bytes for approval name: %w", err))
	}
	return fmt.Sprintf("ap-%013x%s", t.UnixMilli(), hex.EncodeToString(b[:]))
}

func checkApproval(c ToolCall, a Approval) error {
	if err := checkToolCall(c); err != nil {
		return err
	}
	if a.Colony != c.Colony || a.Name == "" || a.Deadline.IsZero() {
		return fmt.Errorf("%w: colony %q, name %q", ErrInvalidApproval, a.Colony, a.Name)
	}
	return nil
}

func checkDecision(state ApprovalState) error {
	switch state {
	case ApprovalApproved, ApprovalDenied, ApprovalExpired:
		return nil
	}
	return fmt.Errorf("%w: cannot decide %q", ErrInvalidApproval, state)
}

// --- MemoryStore ---

func (m *MemoryStore) RequestApproval(_ context.Context, c ToolCall, a Approval) (ToolCall, bool, error) {
	if err := checkApproval(c, a); err != nil {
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
	if m.approvals == nil {
		m.approvals = map[string]Approval{}
	}
	now := time.Now().UTC()
	c.State = ToolCallPending
	c.Result, c.IsError, c.StartedAt, c.FinishedAt = nil, false, now, time.Time{}
	m.toolCalls[k] = c
	a.RunUID, a.Step, a.CallID, a.Run, a.Attempt, a.Tool = c.RunUID, c.Step, c.CallID, c.Run, c.Attempt, c.Tool
	a.State, a.RequestedAt = ApprovalPending, now
	a.DecidedBy, a.DecidedByIss, a.DecidedAt, a.Reason = "", "", time.Time{}, ""
	a.Arguments = append([]byte(nil), a.Arguments...)
	m.approvals[a.Colony+"/"+a.Name] = a
	return c, true, nil
}

// approvalLive reports whether a's call record still exists: an Approval is
// purged with its call.
func (m *MemoryStore) approvalLive(a Approval) bool {
	_, ok := m.toolCalls[toolCallKey{a.RunUID, a.Step, a.CallID}]
	return ok
}

func (m *MemoryStore) GetApproval(_ context.Context, colony, name string) (Approval, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.approvals[colony+"/"+name]
	if !ok || !m.approvalLive(a) {
		return Approval{}, ErrNotFound
	}
	return a, nil
}

func (m *MemoryStore) ApprovalForCall(_ context.Context, runUID string, step int64, callID string) (Approval, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, a := range m.approvals {
		if a.RunUID == runUID && a.Step == step && a.CallID == callID && m.approvalLive(a) {
			return a, nil
		}
	}
	return Approval{}, ErrNotFound
}

func (m *MemoryStore) ListApprovals(_ context.Context, q ApprovalQuery) ([]Approval, string, error) {
	_, after, err := decodePageToken(q.PageToken)
	if err != nil {
		return nil, "", err
	}
	size := int(clampPageSize(q.PageSize))
	m.mu.Lock()
	defer m.mu.Unlock()
	var all []Approval
	for _, a := range m.approvals {
		if a.Colony != q.Colony || !m.approvalLive(a) ||
			(q.Run != "" && a.Run != q.Run) || (q.State != "" && a.State != q.State) ||
			(q.PageToken != "" && a.Name <= after) {
			continue
		}
		all = append(all, a)
	}
	slices.SortFunc(all, func(x, y Approval) int { return strings.Compare(x.Name, y.Name) })
	if len(all) > size {
		return all[:size], encodePageToken(q.Colony, all[size-1].Name), nil
	}
	return all, "", nil
}

func (m *MemoryStore) DecideApproval(_ context.Context, colony, name string, state ApprovalState, by Decider, reason string, at time.Time) (Approval, error) {
	if err := checkDecision(state); err != nil {
		return Approval{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.approvals[colony+"/"+name]
	if !ok || !m.approvalLive(a) {
		return Approval{}, ErrNotFound
	}
	if a.State != ApprovalPending {
		return a, ErrConflict
	}
	a.State, a.DecidedBy, a.DecidedByIss, a.Reason, a.DecidedAt = state, by.Subject, by.Issuer, reason, at.UTC()
	m.approvals[colony+"/"+name] = a
	return a, nil
}

func (m *MemoryStore) PendingApprovals(_ context.Context, runUID string) ([]Approval, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Approval
	for _, a := range m.approvals {
		if a.RunUID == runUID && a.State == ApprovalPending && m.approvalLive(a) {
			out = append(out, a)
		}
	}
	slices.SortFunc(out, func(x, y Approval) int { return strings.Compare(x.Name, y.Name) })
	return out, nil
}

func (m *MemoryStore) OpenApprovals(ctx context.Context, runUID string) (int, error) {
	p, err := m.PendingApprovals(ctx, runUID)
	return len(p), err
}

func (m *MemoryStore) StartApprovedCall(_ context.Context, runUID string, step int64, callID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := toolCallKey{runUID, step, callID}
	c, ok := m.toolCalls[k]
	if !ok || c.State != ToolCallPending {
		return ErrNotFound
	}
	c.State = ToolCallStarted
	m.toolCalls[k] = c
	return nil
}

// --- PostgresStore ---

const approvalColumns = `colony, name, run, run_uid, attempt, step, call_id, tool, risk_class, policy,
	arguments, state, requested_at, deadline, decided_by, decided_by_iss, decided_at, reason`

func scanApproval(row pgx.Row) (Approval, error) {
	var a Approval
	var decided *time.Time
	err := row.Scan(&a.Colony, &a.Name, &a.Run, &a.RunUID, &a.Attempt, &a.Step, &a.CallID, &a.Tool,
		&a.RiskClass, &a.Policy, &a.Arguments, &a.State, &a.RequestedAt, &a.Deadline, &a.DecidedBy,
		&a.DecidedByIss, &decided, &a.Reason)
	if decided != nil {
		a.DecidedAt = *decided
	}
	return a, err
}

func (s *PostgresStore) RequestApproval(ctx context.Context, c ToolCall, a Approval) (ToolCall, bool, error) {
	if err := checkApproval(c, a); err != nil {
		return ToolCall{}, false, err
	}
	created := false
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			INSERT INTO tool_calls (run_uid, step, call_id, colony, run, attempt, tool, fingerprint, state)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'pending')
			ON CONFLICT (run_uid, step, call_id) DO NOTHING`,
			c.RunUID, c.Step, c.CallID, c.Colony, c.Run, c.Attempt, c.Tool, c.Fingerprint)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		created = true
		_, err = tx.Exec(ctx, `
			INSERT INTO approvals (colony, name, run, run_uid, attempt, step, call_id, tool, risk_class,
				policy, arguments, state, deadline)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, 'pending', $12)`,
			a.Colony, a.Name, c.Run, c.RunUID, c.Attempt, c.Step, c.CallID, c.Tool, a.RiskClass,
			a.Policy, a.Arguments, a.Deadline)
		return err
	})
	if err != nil {
		return ToolCall{}, false, fmt.Errorf("store: request approval: %w", err)
	}
	got, err := s.GetToolCall(ctx, c.RunUID, c.Step, c.CallID)
	if err != nil {
		return ToolCall{}, false, err
	}
	return got, created, nil
}

func (s *PostgresStore) GetApproval(ctx context.Context, colony, name string) (Approval, error) {
	a, err := scanApproval(s.pool.QueryRow(ctx,
		`SELECT `+approvalColumns+` FROM approvals WHERE colony = $1 AND name = $2`, colony, name))
	if errors.Is(err, pgx.ErrNoRows) {
		return Approval{}, ErrNotFound
	}
	if err != nil {
		return Approval{}, fmt.Errorf("store: get approval: %w", err)
	}
	return a, nil
}

func (s *PostgresStore) ApprovalForCall(ctx context.Context, runUID string, step int64, callID string) (Approval, error) {
	a, err := scanApproval(s.pool.QueryRow(ctx,
		`SELECT `+approvalColumns+` FROM approvals WHERE run_uid = $1 AND step = $2 AND call_id = $3`,
		runUID, step, callID))
	if errors.Is(err, pgx.ErrNoRows) {
		return Approval{}, ErrNotFound
	}
	if err != nil {
		return Approval{}, fmt.Errorf("store: get approval for call: %w", err)
	}
	return a, nil
}

func (s *PostgresStore) ListApprovals(ctx context.Context, q ApprovalQuery) ([]Approval, string, error) {
	_, after, err := decodePageToken(q.PageToken)
	if err != nil {
		return nil, "", err
	}
	size := clampPageSize(q.PageSize)
	rows, err := s.pool.Query(ctx, `SELECT `+approvalColumns+` FROM approvals
		WHERE colony = $1 AND ($2 = '' OR run = $2) AND ($3 = '' OR state = $3) AND ($4 = '' OR name > $5)
		ORDER BY name LIMIT $6`,
		q.Colony, q.Run, string(q.State), q.PageToken, after, size+1)
	if err != nil {
		return nil, "", fmt.Errorf("store: list approvals: %w", err)
	}
	defer rows.Close()
	var out []Approval
	for rows.Next() {
		a, err := scanApproval(rows)
		if err != nil {
			return nil, "", fmt.Errorf("store: list approvals: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("store: list approvals: %w", err)
	}
	if len(out) > int(size) {
		out = out[:size]
		return out, encodePageToken(q.Colony, out[size-1].Name), nil
	}
	return out, "", nil
}

func (s *PostgresStore) DecideApproval(ctx context.Context, colony, name string, state ApprovalState, by Decider, reason string, at time.Time) (Approval, error) {
	if err := checkDecision(state); err != nil {
		return Approval{}, err
	}
	a, err := scanApproval(s.pool.QueryRow(ctx, `
		UPDATE approvals SET state = $3, decided_by = $4, decided_by_iss = $7, reason = $5, decided_at = $6
		WHERE colony = $1 AND name = $2 AND state = 'pending'
		RETURNING `+approvalColumns, colony, name, string(state), by.Subject, reason, at, by.Issuer))
	if errors.Is(err, pgx.ErrNoRows) {
		cur, gerr := s.GetApproval(ctx, colony, name)
		if gerr != nil {
			return Approval{}, gerr
		}
		return cur, ErrConflict
	}
	if err != nil {
		return Approval{}, fmt.Errorf("store: decide approval: %w", err)
	}
	return a, nil
}

func (s *PostgresStore) PendingApprovals(ctx context.Context, runUID string) ([]Approval, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+approvalColumns+` FROM approvals
		WHERE run_uid = $1 AND state = 'pending' ORDER BY name`, runUID)
	if err != nil {
		return nil, fmt.Errorf("store: pending approvals: %w", err)
	}
	defer rows.Close()
	var out []Approval
	for rows.Next() {
		a, err := scanApproval(rows)
		if err != nil {
			return nil, fmt.Errorf("store: pending approvals: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: pending approvals: %w", err)
	}
	return out, nil
}

func (s *PostgresStore) OpenApprovals(ctx context.Context, runUID string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM approvals WHERE run_uid = $1 AND state = 'pending'`, runUID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: count open approvals: %w", err)
	}
	return n, nil
}

func (s *PostgresStore) StartApprovedCall(ctx context.Context, runUID string, step int64, callID string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE tool_calls SET state = 'started'
		WHERE run_uid = $1 AND step = $2 AND call_id = $3 AND state = 'pending'`, runUID, step, callID)
	if err != nil {
		return fmt.Errorf("store: start approved call: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

var (
	_ ApprovalStore = (*MemoryStore)(nil)
	_ ApprovalStore = (*PostgresStore)(nil)
)
