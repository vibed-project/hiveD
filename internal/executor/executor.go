// Package executor defines how the Keeper creates and controls Cells
// (docs/PROJECT.md section 7). An Executor runs a Cell. It does not decide
// whether a Run may execute, and it holds no hiveD state of its own: the
// engine behind it is the source of truth for which Cells exist, so a
// restarted Keeper can find them again with List.
package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/policy"
)

var (
	// ErrNotFound means no Cell, or no leftover of one, matches the handle.
	ErrNotFound = errors.New("executor: cell not found")
	// ErrAlreadyExists means a Cell for this Run attempt was already started.
	// Provision returns the existing handle together with this error.
	ErrAlreadyExists = errors.New("executor: cell already exists")
	// ErrInvalidSpec means the CellSpec is malformed.
	ErrInvalidSpec = errors.New("executor: invalid cell spec")
	// ErrUnsupported means the spec asks for something this Executor cannot
	// enforce or provide. An Executor must return it rather than ignore the
	// request.
	ErrUnsupported = errors.New("executor: not supported by this executor")
)

// Executor creates and controls Cells.
type Executor interface {
	// Capabilities reports what this Executor can provide and enforce.
	Capabilities(ctx context.Context) (Capabilities, error)
	// Provision creates and starts the Cell for one attempt of a Run. It
	// starts at most one Cell per CellID: if one was already started it
	// returns that handle and ErrAlreadyExists, whether or not the new spec
	// matches. Leftovers of an interrupted Provision that never started are
	// replaced. On any other error nothing is left behind, as far as the
	// engine allows.
	Provision(ctx context.Context, spec CellSpec) (CellHandle, error)
	// Status reports the current state of a Cell.
	Status(ctx context.Context, h CellHandle) (CellStatus, error)
	// Signal asks a Cell to stop. It does not wait for the Cell to exit, and
	// signalling a Cell that already exited succeeds.
	Signal(ctx context.Context, h CellHandle, s Signal) error
	// Logs returns the Cell's combined stdout and stderr. The caller closes
	// the reader. Logs stay available after exit, until Destroy.
	Logs(ctx context.Context, h CellHandle, opts LogOptions) (io.ReadCloser, error)
	// Destroy removes the Cell and everything created for it. It is
	// idempotent: destroying a Cell that does not exist succeeds.
	Destroy(ctx context.Context, h CellHandle) error
	// List returns every Cell this Executor manages for its hive, including
	// leftovers, so that orphans can be found and destroyed.
	List(ctx context.Context) ([]CellInfo, error)
}

// Capabilities describes an Executor.
type Capabilities struct {
	// Name identifies the implementation, for example "local-docker".
	Name string
	// Isolation says what the Executor enforces on a Cell's network.
	Isolation NetworkIsolation
}

// NetworkIsolation is how far an Executor keeps a Cell away from everything
// except the control plane services it was configured to reach.
type NetworkIsolation string

const (
	// IsolationControlPlaneOnly: a Cell reaches the configured control plane
	// services and nothing else, including the machine that runs it.
	IsolationControlPlaneOnly NetworkIsolation = "control-plane-only"
	// IsolationHostReachable: no outside network access, but a Cell can reach
	// services listening on the engine host. Not a security boundary.
	IsolationHostReachable NetworkIsolation = "host-reachable"
	// IsolationNone: nothing is enforced. Only the fake Executor, which runs
	// no code, may report this.
	IsolationNone NetworkIsolation = "none"
)

// CellID names one attempt of one Run.
type CellID struct {
	Colony  string
	Run     string
	RunUID  string
	Attempt int32
}

// CellSpec is what an Executor needs to start a Cell.
type CellSpec struct {
	ID CellID
	// Agent, AgentVersion and OnBehalfOf describe the Run, for an engine
	// that records them, such as vibeD with Keeper tokens. None is needed to
	// start a Cell, and none reaches it.
	Agent        string
	AgentVersion string
	OnBehalfOf   identity.Person
	// Image contains the Drone and the agent bundle.
	Image string
	// Command overrides the image's entrypoint and arguments when set.
	Command []string
	// Env is the Cell's environment. It may carry the short-lived bootstrap
	// token (ADR-0003), so it must never be logged or put in an error.
	Env       map[string]string
	Resources Resources
	// Lane is a hint (ADR-0003). Empty means no preference.
	Lane string
	// EgressAllow lists external hosts beyond the control plane that the
	// Cell may reach: host names such as "api.example.com" or wildcards such
	// as "*.example.com", without a port, granted by a Policy (ADR-0009).
	// Cells are deny-by-default; an Executor that cannot enforce the list
	// refuses the spec.
	EgressAllow []string
}

// Resources limits a Cell. A zero field selects the Executor's default; no
// field ever means unlimited.
type Resources struct {
	MilliCPU    int64
	MemoryBytes int64
	PIDs        int64
}

// CellHandle refers to a Cell. Ref is opaque to callers and is what the
// Keeper stores as RunStatus.cell_ref.
type CellHandle struct {
	Ref string
}

// CellState is the coarse lifecycle of a Cell.
type CellState string

const (
	// StateIncomplete means Provision did not finish: something exists but
	// was never started. Destroy it or Provision again.
	StateIncomplete CellState = "incomplete"
	StateRunning    CellState = "running"
	StateExited     CellState = "exited"
)

// CellStatus is the observed state of a Cell. A Cell exiting says nothing
// about whether its Run succeeded: only DroneService.Finish does.
type CellStatus struct {
	State CellState
	// ExitCode is meaningful only when State is StateExited.
	ExitCode  int
	OOMKilled bool
}

// CellInfo is one entry of List.
type CellInfo struct {
	Handle CellHandle
	ID     CellID
	Status CellStatus
}

// Signal is a request to stop a Cell.
type Signal string

const (
	// SignalStop asks the Cell's main process to shut down (SIGTERM). The
	// caller escalates to SignalKill if the Cell does not exit in time.
	SignalStop Signal = "stop"
	// SignalKill terminates the Cell immediately.
	SignalKill Signal = "kill"
)

// LogOptions configures Logs.
type LogOptions struct {
	// Follow keeps the reader open until the Cell exits or ctx is cancelled.
	Follow bool
}

var (
	idPart  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// Validate checks that the ID is complete and safe to use in engine object
// names and labels.
func (id CellID) Validate() error {
	for _, f := range []struct{ name, value string }{
		{"colony", id.Colony}, {"run", id.Run}, {"run uid", id.RunUID},
	} {
		if !idPart.MatchString(f.value) {
			return fmt.Errorf("%w: %s %q", ErrInvalidSpec, f.name, f.value)
		}
	}
	if id.Attempt < 1 {
		return fmt.Errorf("%w: attempt must be at least 1", ErrInvalidSpec)
	}
	return nil
}

// Validate checks the parts of a spec that every Executor rejects alike.
// Errors name environment variables but never include their values.
func (s CellSpec) Validate() error {
	if err := s.ID.Validate(); err != nil {
		return err
	}
	if s.Image == "" || strings.ContainsAny(s.Image, " \t\r\n\x00?#") {
		return fmt.Errorf("%w: image is empty or malformed", ErrInvalidSpec)
	}
	for k, v := range s.Env {
		if !envName.MatchString(k) {
			return fmt.Errorf("%w: environment variable name %q", ErrInvalidSpec, k)
		}
		if strings.ContainsRune(v, 0) {
			return fmt.Errorf("%w: environment variable %q contains a NUL byte", ErrInvalidSpec, k)
		}
	}
	r := s.Resources
	if r.MilliCPU < 0 || r.MemoryBytes < 0 || r.PIDs < 0 {
		return fmt.Errorf("%w: resource limits must not be negative", ErrInvalidSpec)
	}
	if len(s.EgressAllow) > policy.MaxEgressHosts {
		return fmt.Errorf("%w: at most %d egress hosts", ErrInvalidSpec, policy.MaxEgressHosts)
	}
	for _, h := range s.EgressAllow {
		if err := policy.ValidEgressHost(h); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidSpec, err)
		}
	}
	return nil
}
