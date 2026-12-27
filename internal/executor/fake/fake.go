// Package fake is an in-memory Executor for tests. It runs no code and
// enforces nothing. Tests drive a Cell's behaviour with Exit and WriteLog.
package fake

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/vibed-project/hiveD/internal/executor"
)

// Executor implements executor.Executor in memory.
type Executor struct {
	mu    sync.Mutex
	cells map[string]*cell
	// changed is closed and replaced on every change, waking log followers.
	changed chan struct{}
	failure error
	// egress makes Provision accept an egress allowlist, as an Executor
	// that enforces one does.
	egress bool
}

type cell struct {
	spec   executor.CellSpec
	status executor.CellStatus
	log    []byte
}

var _ executor.Executor = (*Executor)(nil)

// New returns an empty fake Executor.
func New() *Executor {
	return &Executor{cells: map[string]*cell{}, changed: make(chan struct{})}
}

// AcceptEgress makes Provision accept CellSpec.EgressAllow, as an Executor
// that enforces an egress allowlist does. By default it refuses it.
func (e *Executor) AcceptEgress() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.egress = true
}

// FailNextProvision makes the next Provision return err and create nothing.
func (e *Executor) FailNextProvision(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.failure = err
}

// Exit ends a running Cell with the given code, as if its process returned.
func (e *Executor) Exit(h executor.CellHandle, code int) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	c, ok := e.cells[h.Ref]
	if !ok {
		return executor.ErrNotFound
	}
	e.exitLocked(c, code)
	return nil
}

// WriteLog appends to a Cell's log.
func (e *Executor) WriteLog(h executor.CellHandle, text string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	c, ok := e.cells[h.Ref]
	if !ok {
		return executor.ErrNotFound
	}
	c.log = append(c.log, text...)
	e.wakeLocked()
	return nil
}

// Spec returns the spec a Cell was provisioned with.
func (e *Executor) Spec(h executor.CellHandle) (executor.CellSpec, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c, ok := e.cells[h.Ref]
	if !ok {
		return executor.CellSpec{}, executor.ErrNotFound
	}
	return c.spec, nil
}

func (e *Executor) Capabilities(context.Context) (executor.Capabilities, error) {
	return executor.Capabilities{Name: "fake", Isolation: executor.IsolationNone}, nil
}

func (e *Executor) Provision(ctx context.Context, spec executor.CellSpec) (executor.CellHandle, error) {
	if err := ctx.Err(); err != nil {
		return executor.CellHandle{}, err
	}
	if err := spec.Validate(); err != nil {
		return executor.CellHandle{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(spec.EgressAllow) > 0 && !e.egress {
		return executor.CellHandle{}, fmt.Errorf("%w: egress allowlist", executor.ErrUnsupported)
	}
	if err := e.failure; err != nil {
		e.failure = nil
		return executor.CellHandle{}, err
	}
	h := executor.CellHandle{Ref: fmt.Sprintf("fake-%s-%d", spec.ID.RunUID, spec.ID.Attempt)}
	if _, ok := e.cells[h.Ref]; ok {
		return h, executor.ErrAlreadyExists
	}
	e.cells[h.Ref] = &cell{spec: spec, status: executor.CellStatus{State: executor.StateRunning}}
	return h, nil
}

func (e *Executor) Status(_ context.Context, h executor.CellHandle) (executor.CellStatus, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c, ok := e.cells[h.Ref]
	if !ok {
		return executor.CellStatus{}, executor.ErrNotFound
	}
	return c.status, nil
}

func (e *Executor) Signal(_ context.Context, h executor.CellHandle, s executor.Signal) error {
	var code int
	switch s {
	case executor.SignalStop:
		code = 0
	case executor.SignalKill:
		code = 137
	default:
		return fmt.Errorf("%w: signal %q", executor.ErrUnsupported, s)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	c, ok := e.cells[h.Ref]
	if !ok {
		return executor.ErrNotFound
	}
	e.exitLocked(c, code)
	return nil
}

func (e *Executor) Logs(ctx context.Context, h executor.CellHandle, opts executor.LogOptions) (io.ReadCloser, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c, ok := e.cells[h.Ref]
	if !ok {
		return nil, executor.ErrNotFound
	}
	if !opts.Follow {
		return io.NopCloser(bytes.NewReader(slices.Clone(c.log))), nil
	}
	ctx, cancel := context.WithCancel(ctx)
	return &follower{e: e, ref: h.Ref, ctx: ctx, cancel: cancel}, nil
}

func (e *Executor) Destroy(_ context.Context, h executor.CellHandle) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.cells, h.Ref)
	e.wakeLocked()
	return nil
}

func (e *Executor) List(context.Context) ([]executor.CellInfo, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]executor.CellInfo, 0, len(e.cells))
	for ref, c := range e.cells {
		out = append(out, executor.CellInfo{Handle: executor.CellHandle{Ref: ref}, ID: c.spec.ID, Status: c.status})
	}
	slices.SortFunc(out, func(a, b executor.CellInfo) int { return strings.Compare(a.Handle.Ref, b.Handle.Ref) })
	return out, nil
}

func (e *Executor) exitLocked(c *cell, code int) {
	if c.status.State != executor.StateRunning {
		return
	}
	c.status = executor.CellStatus{State: executor.StateExited, ExitCode: code}
	e.wakeLocked()
}

func (e *Executor) wakeLocked() {
	close(e.changed)
	e.changed = make(chan struct{})
}

type follower struct {
	e      *Executor
	ref    string
	off    int
	ctx    context.Context
	cancel context.CancelFunc
}

func (f *follower) Read(p []byte) (int, error) {
	for {
		if err := f.ctx.Err(); err != nil {
			return 0, err
		}
		f.e.mu.Lock()
		c, ok := f.e.cells[f.ref]
		if !ok {
			f.e.mu.Unlock()
			return 0, io.EOF
		}
		if f.off < len(c.log) {
			n := copy(p, c.log[f.off:])
			f.off += n
			f.e.mu.Unlock()
			return n, nil
		}
		if c.status.State == executor.StateExited {
			f.e.mu.Unlock()
			return 0, io.EOF
		}
		changed := f.e.changed
		f.e.mu.Unlock()
		select {
		case <-changed:
		case <-f.ctx.Done():
		}
	}
}

func (f *follower) Close() error {
	f.cancel()
	return nil
}
