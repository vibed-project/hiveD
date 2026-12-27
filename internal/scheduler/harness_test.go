package scheduler_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	v1alpha1connect "github.com/vibed-project/hiveD/gen/hived/v1alpha1/hivedv1alpha1connect"
	"github.com/vibed-project/hiveD/internal/api"
	"github.com/vibed-project/hiveD/internal/executor"
	"github.com/vibed-project/hiveD/internal/executor/fake"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/runs"
	"github.com/vibed-project/hiveD/internal/scheduler"
	"github.com/vibed-project/hiveD/internal/store"
)

// clock is a settable time source. It starts at the real time because the
// tokens are verified against the real clock.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// flakyExecutor is the fake with switchable failures.
type flakyExecutor struct {
	*fake.Executor
	mu                             sync.Mutex
	statusErr, destroyErr, listErr error
	signalErr                      error
	// signalIgnored accepts Signal and does nothing, like an engine whose
	// Cell has not stopped yet.
	signalIgnored bool
	beforeStatus  func()
	provisions    int
}

func (f *flakyExecutor) get(err *error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return *err
}

func (f *flakyExecutor) set(err *error, v error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	*err = v
}

func (f *flakyExecutor) Provision(ctx context.Context, s executor.CellSpec) (executor.CellHandle, error) {
	f.mu.Lock()
	f.provisions++
	f.mu.Unlock()
	return f.Executor.Provision(ctx, s)
}

func (f *flakyExecutor) Status(ctx context.Context, h executor.CellHandle) (executor.CellStatus, error) {
	f.mu.Lock()
	hook := f.beforeStatus
	f.beforeStatus = nil
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	if err := f.get(&f.statusErr); err != nil {
		return executor.CellStatus{}, err
	}
	return f.Executor.Status(ctx, h)
}

func (f *flakyExecutor) Signal(ctx context.Context, h executor.CellHandle, s executor.Signal) error {
	if err := f.get(&f.signalErr); err != nil {
		return err
	}
	f.mu.Lock()
	ignored := f.signalIgnored
	f.mu.Unlock()
	if ignored {
		return nil
	}
	return f.Executor.Signal(ctx, h, s)
}

func (f *flakyExecutor) Destroy(ctx context.Context, h executor.CellHandle) error {
	if err := f.get(&f.destroyErr); err != nil {
		return err
	}
	return f.Executor.Destroy(ctx, h)
}

func (f *flakyExecutor) List(ctx context.Context) ([]executor.CellInfo, error) {
	if err := f.get(&f.listErr); err != nil {
		return nil, err
	}
	return f.Executor.List(ctx)
}

// flakyStore can refuse status writes, which is how a crash between a
// decision and its record looks.
type flakyStore struct {
	*store.MemoryStore
	mu          sync.Mutex
	refuseWrite func(store.Resource) error
	getErr      error
}

func (f *flakyStore) ApplyStatus(ctx context.Context, r store.Resource, v int64) (store.Resource, error) {
	f.mu.Lock()
	refuse := f.refuseWrite
	f.mu.Unlock()
	if refuse != nil {
		if err := refuse(r); err != nil {
			return store.Resource{}, err
		}
	}
	return f.MemoryStore.ApplyStatus(ctx, r, v)
}

func (f *flakyStore) Get(ctx context.Context, kind, colony, name string) (store.Resource, error) {
	f.mu.Lock()
	err := f.getErr
	f.mu.Unlock()
	if err != nil && kind == "Run" {
		return store.Resource{}, err
	}
	return f.MemoryStore.Get(ctx, kind, colony, name)
}

const (
	keeperURL = "http://keeper:8080"
	hive      = "test"
)

type harness struct {
	t      *testing.T
	clock  *clock
	store  *flakyStore
	exec   *flakyExecutor
	issuer *identity.Issuer
	// verifier checks the tokens issuer signs.
	verifier *identity.TokenVerifier
	server   *httptest.Server
	sched    *scheduler.Scheduler
	drones   *api.DroneHandler
	// retention is the Scheduler's CellRetention from the next restart on.
	retention time.Duration
	// operator is an operator token for acme.
	operator string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	key := identity.GenerateSigningKey()
	verifier, err := identity.NewTokenVerifier(hive, key.Public())
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{
		t:        t,
		clock:    &clock{now: time.Now()},
		store:    &flakyStore{MemoryStore: store.NewMemoryStore()},
		exec:     &flakyExecutor{Executor: fake.New()},
		issuer:   identity.NewIssuer(hive, key),
		verifier: verifier,
	}
	h.drones = api.NewDroneHandler(h.store, h.issuer, h.clock.Now)
	h.server = httptest.NewServer(api.NewHandler(h.store, h.store, verifier, quiet(), nil,
		api.WithDroneService(h.drones), api.WithRunLogs(h.exec)))
	h.operator, err = h.issuer.Operator(identity.OperatorGrant{Subject: "op", Colony: "acme", TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.server.Close)
	h.restart()
	h.apply("Colony", "", "acme", &v1alpha1.ColonySpec{})
	h.apply("Agent", "acme", "bot", &v1alpha1.AgentSpec{})
	return h
}

// restart replaces the Scheduler, as a restarted Keeper would. The store and
// the Executor's Cells survive.
func (h *harness) restart() {
	h.t.Helper()
	s, err := scheduler.New(context.Background(), scheduler.Config{
		KeeperURL: keeperURL, Now: h.clock.Now, CellRetention: h.retention, Approvals: h.store,
	},
		h.store, h.store, h.exec, h.issuer, quiet())
	if err != nil {
		h.t.Fatal(err)
	}
	h.sched = s
}

func (h *harness) apply(kind, colony, name string, spec proto.Message) {
	h.t.Helper()
	b, err := protojson.Marshal(spec)
	if err != nil {
		h.t.Fatal(err)
	}
	if _, err := h.store.Apply(context.Background(), store.Resource{Kind: kind, Colony: colony, Name: name, Spec: b}, nil); err != nil {
		h.t.Fatal(err)
	}
}

func version(change ...func(*v1alpha1.AgentVersionSpec)) *v1alpha1.AgentVersionSpec {
	v := &v1alpha1.AgentVersionSpec{
		Agent: "bot", Version: "v1", Instructions: "count",
		Runtime: &v1alpha1.RuntimeSpec{Image: "drone:test", Env: map[string]string{"GREETING": "hi"}},
	}
	for _, c := range change {
		c(v)
	}
	return v
}

// newRun stores a Run the way RunService.Apply does.
func (h *harness) newRun(name string, change ...func(*v1alpha1.RunSpec)) {
	h.t.Helper()
	spec := &v1alpha1.RunSpec{AgentRef: "bot"}
	for _, c := range change {
		c(spec)
	}
	_, err := api.NewRunHandler(h.store).Apply(
		identity.WithPrincipal(context.Background(), identity.Principal{Kind: identity.KindInsecureDev}),
		connect.NewRequest(&v1alpha1.ApplyRunRequest{Object: &v1alpha1.Run{
			Metadata: &v1alpha1.ObjectMeta{Colony: "acme", Name: name}, Spec: spec,
		}}))
	if err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) cancelRun(name string) {
	h.t.Helper()
	h.newRun(name, func(s *v1alpha1.RunSpec) { s.Cancel = true })
}

func (h *harness) tick() {
	h.t.Helper()
	if err := h.sched.Tick(context.Background()); err != nil {
		h.t.Fatalf("Tick: %v", err)
	}
}

func (h *harness) run(name string) *runs.Run {
	h.t.Helper()
	r, err := runs.Get(context.Background(), h.store.MemoryStore, "acme", name)
	if err != nil {
		h.t.Fatal(err)
	}
	return r
}

func (h *harness) expect(name string, phase v1alpha1.RunPhase, attempt int32) *v1alpha1.RunStatus {
	h.t.Helper()
	s := h.run(name).Status
	if s.Phase != phase || s.Attempt != attempt {
		h.t.Fatalf("%s: phase %s attempt %d (%q), want %s attempt %d", name, s.Phase, s.Attempt, s.Message, phase, attempt)
	}
	return s
}

func (h *harness) cells() []executor.CellInfo {
	h.t.Helper()
	c, err := h.exec.Executor.List(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	return c
}

// oneCell returns the only Cell that has not exited, which must belong to
// the attempt. Exited Cells of earlier attempts are kept for their logs.
func (h *harness) oneCell(attempt int32) executor.CellHandle {
	h.t.Helper()
	var live []executor.CellInfo
	for _, c := range h.cells() {
		switch {
		case c.Status.State != executor.StateExited:
			live = append(live, c)
		case c.ID.Attempt >= attempt:
			h.t.Fatalf("cells = %+v, want only earlier attempts besides %d", h.cells(), attempt)
		}
	}
	if len(live) != 1 || live[0].ID.Attempt != attempt {
		h.t.Fatalf("cells = %+v, want exactly one live for attempt %d", h.cells(), attempt)
	}
	return live[0].Handle
}

// keptAttempts returns the attempts of the Cells that exist, live or not.
func (h *harness) keptAttempts() []int32 {
	h.t.Helper()
	var out []int32
	for _, c := range h.cells() {
		out = append(out, c.ID.Attempt)
	}
	slices.Sort(out)
	return out
}

func (h *harness) eventTypes(run string) []string {
	h.t.Helper()
	list, err := h.store.ListEvents(context.Background(), "acme", run, 0, 100)
	if err != nil {
		h.t.Fatal(err)
	}
	var out []string
	for _, e := range list {
		out = append(out, e.Type)
	}
	return out
}

func (h *harness) expectEvents(run string, want ...string) {
	h.t.Helper()
	if got := h.eventTypes(run); !slices.Equal(got, want) {
		h.t.Fatalf("events = %v, want %v", got, want)
	}
}

// drone is a scripted Drone. It knows only what its Cell was given.
type drone struct {
	h       *harness
	run     string
	attempt int32
	cell    executor.CellHandle
	env     map[string]string
	token   string
}

// droneIn reads the environment of the Cell for an attempt.
func (h *harness) droneIn(run string, attempt int32) *drone {
	h.t.Helper()
	for _, c := range h.cells() {
		if c.ID.Run != run || c.ID.Attempt != attempt {
			continue
		}
		spec, err := h.exec.Spec(c.Handle)
		if err != nil {
			h.t.Fatal(err)
		}
		return &drone{h: h, run: run, attempt: attempt, cell: c.Handle, env: spec.Env, token: spec.Env[scheduler.EnvBootstrapToken]}
	}
	h.t.Fatalf("no cell for %s attempt %d", run, attempt)
	return nil
}

func call[Req, Res any](d *drone, fn func(context.Context, *connect.Request[Req]) (*connect.Response[Res], error), msg *Req) (*Res, error) {
	req := connect.NewRequest(msg)
	req.Header().Set("Authorization", "Bearer "+d.token)
	resp, err := fn(context.Background(), req)
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

func (d *drone) client() v1alpha1connect.DroneServiceClient {
	return v1alpha1connect.NewDroneServiceClient(http.DefaultClient, d.h.server.URL)
}

// bootstrap calls Bootstrap and, if accepted, switches to the Run token.
func (d *drone) bootstrap() (*v1alpha1.BootstrapResponse, error) {
	resp, err := call(d, d.client().Bootstrap, &v1alpha1.BootstrapRequest{
		Colony: d.env[scheduler.EnvColony], Run: d.env[scheduler.EnvRun], Attempt: d.attempt,
	})
	if err == nil {
		d.token = resp.IdentityToken
	}
	return resp, err
}

func (d *drone) mustBootstrap() *v1alpha1.BootstrapResponse {
	d.h.t.Helper()
	resp, err := d.bootstrap()
	if err != nil {
		d.h.t.Fatalf("bootstrap %s attempt %d: %v", d.run, d.attempt, err)
	}
	return resp
}

func (d *drone) heartbeat(step int64, checkpoint string) (*v1alpha1.HeartbeatResponse, error) {
	return call(d, d.client().Heartbeat, &v1alpha1.HeartbeatRequest{
		Colony: "acme", Run: d.run, Attempt: d.attempt, Step: step, CheckpointRef: checkpoint,
		Tokens: &v1alpha1.TokenUsage{Input: step, Output: step, Total: 2 * step},
	})
}

func (d *drone) mustHeartbeat(step int64, checkpoint string) *v1alpha1.HeartbeatResponse {
	d.h.t.Helper()
	resp, err := d.heartbeat(step, checkpoint)
	if err != nil {
		d.h.t.Fatalf("heartbeat: %v", err)
	}
	return resp
}

func finishRequest(d *drone, phase v1alpha1.RunPhase, answer string) *v1alpha1.FinishRequest {
	result, err := structpb.NewStruct(map[string]any{"answer": answer})
	if err != nil {
		d.h.t.Fatal(err)
	}
	return &v1alpha1.FinishRequest{Colony: "acme", Run: d.run, Attempt: d.attempt, Phase: phase, Result: result, Step: 3, Message: "done"}
}

func (d *drone) finish(phase v1alpha1.RunPhase, answer string) error {
	_, err := call(d, d.client().Finish, finishRequest(d, phase, answer))
	return err
}

func (d *drone) emit(kind string) error {
	client := v1alpha1connect.NewEventServiceClient(http.DefaultClient, d.h.server.URL)
	payload, err := structpb.NewStruct(map[string]any{"attempt": float64(d.attempt), "n": strconv.Itoa(1)})
	if err != nil {
		return err
	}
	_, err = call(d, client.Append, &v1alpha1.AppendEventRequest{Object: &v1alpha1.Event{
		Colony: "acme", Run: d.run, Type: kind, Payload: payload,
	}})
	return err
}

func wantCode(t *testing.T, err error, code connect.Code) {
	t.Helper()
	if err == nil || connect.CodeOf(err) != code {
		t.Fatalf("err = %v, want %s", err, code)
	}
}

var errBoom = errors.New("boom")

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }
