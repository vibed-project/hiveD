// Package executortest is the contract every Executor must satisfy. Each
// implementation runs it from its own tests.
package executortest

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/vibed-project/hiveD/internal/executor"
)

// Behaviour says what a test Cell does once started.
type Behaviour struct {
	// Print is written to the Cell's log at start.
	Print string
	// Exit, when set, makes the Cell exit with this code after printing.
	// When nil the Cell runs until signalled, and exits on SignalStop.
	Exit *int
}

// Harness connects the contract to one Executor.
type Harness struct {
	Executor executor.Executor
	// NewID returns a CellID no earlier call returned.
	NewID func() executor.CellID
	// Spec returns a spec for a Cell with the given identity and behaviour.
	Spec func(id executor.CellID, b Behaviour) executor.CellSpec
	// Started applies the behaviour for Executors that run no code. It may
	// be nil.
	Started func(t *testing.T, h executor.CellHandle, b Behaviour)
	// Egress says the Executor enforces CellSpec.EgressAllow. Without it, a
	// spec that has one must be refused.
	Egress bool
}

// Run executes the contract.
func Run(t *testing.T, h Harness) {
	t.Helper()
	ex := h.Executor
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)

	provision := func(t *testing.T, id executor.CellID, b Behaviour) executor.CellHandle {
		t.Helper()
		handle, err := ex.Provision(ctx, h.Spec(id, b))
		if err != nil {
			t.Fatalf("Provision: %v", err)
		}
		t.Cleanup(func() {
			if err := ex.Destroy(context.Background(), handle); err != nil {
				t.Errorf("cleanup Destroy: %v", err)
			}
		})
		if h.Started != nil {
			h.Started(t, handle, b)
		}
		return handle
	}
	waitState := func(t *testing.T, handle executor.CellHandle, want executor.CellState) executor.CellStatus {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			st, err := ex.Status(ctx, handle)
			if err != nil {
				t.Fatalf("Status: %v", err)
			}
			if st.State == want {
				return st
			}
			if time.Now().After(deadline) {
				t.Fatalf("state = %q, want %q", st.State, want)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	waitLog := func(t *testing.T, handle executor.CellHandle, want string) string {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			got := readLogs(ctx, t, ex, handle)
			if strings.Contains(got, want) {
				return got
			}
			if time.Now().After(deadline) {
				t.Fatalf("logs = %q, want them to contain %q", got, want)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	find := func(t *testing.T, handle executor.CellHandle) (executor.CellInfo, bool) {
		t.Helper()
		cells, err := ex.List(ctx)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		for _, c := range cells {
			if c.Handle == handle {
				return c, true
			}
		}
		return executor.CellInfo{}, false
	}

	t.Run("capabilities", func(t *testing.T) {
		caps, err := ex.Capabilities(ctx)
		if err != nil || caps.Name == "" || caps.Isolation == "" {
			t.Fatalf("Capabilities = %+v, %v", caps, err)
		}
	})

	t.Run("lifecycle", func(t *testing.T) {
		id := h.NewID()
		handle := provision(t, id, Behaviour{Print: "hello-from-cell"})
		waitState(t, handle, executor.StateRunning)
		waitLog(t, handle, "hello-from-cell")

		info, ok := find(t, handle)
		if !ok || info.ID != id {
			t.Fatalf("List entry = %+v, found %v, want ID %+v", info, ok, id)
		}
		if err := ex.Destroy(ctx, handle); err != nil {
			t.Fatalf("Destroy: %v", err)
		}
		if _, err := ex.Status(ctx, handle); !errors.Is(err, executor.ErrNotFound) {
			t.Fatalf("Status after Destroy = %v, want ErrNotFound", err)
		}
		if _, ok := find(t, handle); ok {
			t.Fatal("destroyed cell is still listed")
		}
		if err := ex.Destroy(ctx, handle); err != nil {
			t.Fatalf("second Destroy: %v", err)
		}
	})

	t.Run("exit code and logs survive exit", func(t *testing.T) {
		code := 7
		handle := provision(t, h.NewID(), Behaviour{Print: "last-words", Exit: &code})
		if st := waitState(t, handle, executor.StateExited); st.ExitCode != code {
			t.Fatalf("exit code = %d, want %d", st.ExitCode, code)
		}
		waitLog(t, handle, "last-words")
		for _, s := range []executor.Signal{executor.SignalStop, executor.SignalKill} {
			if err := ex.Signal(ctx, handle, s); err != nil {
				t.Fatalf("Signal(%s) on an exited cell: %v", s, err)
			}
		}
	})

	for _, s := range []executor.Signal{executor.SignalStop, executor.SignalKill} {
		t.Run("signal "+string(s), func(t *testing.T) {
			handle := provision(t, h.NewID(), Behaviour{Print: "ready"})
			waitLog(t, handle, "ready")
			if err := ex.Signal(ctx, handle, s); err != nil {
				t.Fatalf("Signal: %v", err)
			}
			st := waitState(t, handle, executor.StateExited)
			if s == executor.SignalKill && st.ExitCode == 0 {
				t.Fatal("a killed cell reported exit code 0")
			}
		})
	}

	t.Run("follow ends when the cell exits", func(t *testing.T) {
		handle := provision(t, h.NewID(), Behaviour{Print: "following"})
		rc, err := ex.Logs(ctx, handle, executor.LogOptions{Follow: true})
		if err != nil {
			t.Fatalf("Logs: %v", err)
		}
		defer func() { _ = rc.Close() }()
		done := make(chan string, 1)
		go func() {
			b, err := io.ReadAll(rc)
			if err != nil {
				done <- "read error: " + err.Error()
				return
			}
			done <- string(b)
		}()
		waitLog(t, handle, "following")
		select {
		case got := <-done:
			t.Fatalf("follow ended while the cell was running: %q", got)
		case <-time.After(500 * time.Millisecond):
		}
		if err := ex.Signal(ctx, handle, executor.SignalKill); err != nil {
			t.Fatalf("Signal: %v", err)
		}
		select {
		case got := <-done:
			if !strings.Contains(got, "following") {
				t.Fatalf("followed logs = %q", got)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("follow did not end after the cell exited")
		}
	})

	t.Run("one cell per attempt", func(t *testing.T) {
		id := h.NewID()
		first := provision(t, id, Behaviour{Print: "one"})
		again, err := ex.Provision(ctx, h.Spec(id, Behaviour{Print: "two"}))
		if !errors.Is(err, executor.ErrAlreadyExists) || again != first {
			t.Fatalf("second Provision = %+v, %v; want %+v and ErrAlreadyExists", again, err, first)
		}
		next := id
		next.Attempt++
		if other := provision(t, next, Behaviour{Print: "three"}); other == first {
			t.Fatal("a new attempt reused the previous handle")
		}
	})

	t.Run("concurrent provision starts one cell", func(t *testing.T) {
		spec := h.Spec(h.NewID(), Behaviour{Print: "race"})
		type result struct {
			h   executor.CellHandle
			err error
		}
		results := make(chan result, 4)
		for range cap(results) {
			go func() {
				handle, err := ex.Provision(ctx, spec)
				results <- result{handle, err}
			}()
		}
		var created int
		var handle executor.CellHandle
		for range cap(results) {
			r := <-results
			switch {
			case r.err == nil:
				created++
				handle = r.h
			case !errors.Is(r.err, executor.ErrAlreadyExists):
				t.Errorf("Provision: %v", r.err)
			}
		}
		t.Cleanup(func() { _ = ex.Destroy(context.Background(), handle) })
		if created != 1 {
			t.Fatalf("%d calls created a cell, want 1", created)
		}
	})

	t.Run("rejects what it cannot do", func(t *testing.T) {
		spec := h.Spec(h.NewID(), Behaviour{})
		spec.EgressAllow = []string{"example.com:443"}
		if _, err := ex.Provision(ctx, spec); !errors.Is(err, executor.ErrInvalidSpec) {
			t.Fatalf("egress host with a port: %v, want ErrInvalidSpec", err)
		}
		spec.EgressAllow = []string{"example.com", "*.example.org"}
		handle, err := ex.Provision(ctx, spec)
		switch {
		case h.Egress && err != nil:
			t.Fatalf("egress allowlist: %v", err)
		case h.Egress:
			if err := ex.Destroy(ctx, handle); err != nil {
				t.Fatalf("Destroy: %v", err)
			}
		case !errors.Is(err, executor.ErrUnsupported):
			t.Fatalf("egress allowlist: %v, want ErrUnsupported", err)
		}
		bad := h.Spec(h.NewID(), Behaviour{})
		bad.ID.Attempt = 0
		if _, err := ex.Provision(ctx, bad); !errors.Is(err, executor.ErrInvalidSpec) {
			t.Fatalf("attempt 0: %v, want ErrInvalidSpec", err)
		}
		secret := h.Spec(h.NewID(), Behaviour{})
		secret.Env = map[string]string{"TOKEN": "sensitive\x00value"}
		_, err = ex.Provision(ctx, secret)
		if !errors.Is(err, executor.ErrInvalidSpec) || strings.Contains(err.Error(), "sensitive") {
			t.Fatalf("bad env: %v, want ErrInvalidSpec without the value", err)
		}
	})

	t.Run("unknown handle", func(t *testing.T) {
		for _, ref := range []string{"", "no-such-cell", "../../etc"} {
			handle := executor.CellHandle{Ref: ref}
			if _, err := ex.Status(ctx, handle); !errors.Is(err, executor.ErrNotFound) {
				t.Errorf("Status(%q) = %v, want ErrNotFound", ref, err)
			}
			if err := ex.Signal(ctx, handle, executor.SignalKill); !errors.Is(err, executor.ErrNotFound) {
				t.Errorf("Signal(%q) = %v, want ErrNotFound", ref, err)
			}
			if _, err := ex.Logs(ctx, handle, executor.LogOptions{}); !errors.Is(err, executor.ErrNotFound) {
				t.Errorf("Logs(%q) = %v, want ErrNotFound", ref, err)
			}
			if err := ex.Destroy(ctx, handle); err != nil {
				t.Errorf("Destroy(%q) = %v, want nil", ref, err)
			}
		}
	})
}

func readLogs(ctx context.Context, t *testing.T, ex executor.Executor, h executor.CellHandle) string {
	t.Helper()
	rc, err := ex.Logs(ctx, h, executor.LogOptions{})
	if err != nil {
		t.Fatalf("Logs: %v", err)
	}
	defer func() { _ = rc.Close() }()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read logs: %v", err)
	}
	return string(b)
}
