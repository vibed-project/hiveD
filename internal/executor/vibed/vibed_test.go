package vibed

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vibed-project/hiveD/internal/executor"
	"github.com/vibed-project/hiveD/internal/executor/executortest"
	"github.com/vibed-project/hiveD/internal/executor/vibed/vibedapi"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/scheduler"
)

const testToken = "vibed-test-token"

// fakeVibed is an in-memory vibeD jobs API. A job "runs" when it is created:
// it prints its PRINT variable, then exits with EXIT if that is set, and
// otherwise runs until stopped.
type fakeVibed struct {
	t    *testing.T
	caps vibedapi.Capabilities

	mu      sync.Mutex
	jobs    map[string]*fakeJob
	created []vibedapi.JobCreate
	// createStatus, when set, answers the next create with it.
	createStatus int
	createBody   string
	// keeper, when set, makes the fake accept only Keeper tokens for vibeD,
	// as vibeD's auth.hived does: a Run token to create, an operator token
	// for all Colonies for everything else. creators records who created.
	keeper   *identity.TokenVerifier
	creators []identity.Principal
}

type fakeJob struct {
	job    vibedapi.Job
	spec   string
	lines  []string
	done   chan struct{}
	noPod  bool
	closed bool
}

func newFakeVibed(t *testing.T) (*fakeVibed, *httptest.Server) {
	t.Helper()
	on, allow, vm := true, vibedapi.Allowlist, vibedapi.Vm
	f := &fakeVibed{t: t, jobs: map[string]*fakeJob{}}
	f.caps = vibedapi.Capabilities{Version: "v0.9.0-test", Features: slices.Clone(requiredFeatures)}
	f.caps.Jobs = &struct {
		Egress            *vibedapi.CapabilitiesJobsEgress    `json:"egress,omitempty"`
		Enabled           *bool                               `json:"enabled,omitempty"`
		Isolation         *vibedapi.CapabilitiesJobsIsolation `json:"isolation,omitempty"`
		MaxActiveDeadline *string                             `json:"max_active_deadline,omitempty"`
		RequireDigest     *bool                               `json:"require_digest,omitempty"`
		RuntimeClass      *string                             `json:"runtime_class,omitempty"`
	}{Egress: &allow, Enabled: &on, Isolation: &vm}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeVibed) serve(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/v1/")
	if f.keeper != nil {
		p, err := f.keeper.Verify(r.Context(), strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		creating := r.Method == http.MethodPost && path == "jobs"
		switch {
		case err != nil:
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		case creating && p.Kind != identity.KindRun, !creating && (p.Kind != identity.KindOperator || p.Colony != ""):
			writeErr(w, http.StatusForbidden, "forbidden")
			return
		case creating:
			f.mu.Lock()
			f.creators = append(f.creators, p)
			f.mu.Unlock()
		}
	} else if r.Header.Get("Authorization") != "Bearer "+testToken {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	switch {
	case r.Method == http.MethodGet && path == "capabilities":
		f.mu.Lock()
		caps := f.caps
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, caps)
	case r.Method == http.MethodPost && path == "jobs":
		f.create(w, r)
	case r.Method == http.MethodGet && path == "jobs":
		f.list(w, r)
	case strings.HasPrefix(path, "jobs/"):
		name, action, _ := strings.Cut(strings.TrimPrefix(path, "jobs/"), "/")
		f.mu.Lock()
		j := f.jobs[name]
		f.mu.Unlock()
		if j == nil {
			writeErr(w, http.StatusNotFound, "not_found")
			return
		}
		switch {
		case r.Method == http.MethodGet && action == "":
			f.mu.Lock()
			job := j.job
			f.mu.Unlock()
			writeJSON(w, http.StatusOK, job)
		case r.Method == http.MethodDelete && action == "":
			f.mu.Lock()
			delete(f.jobs, name)
			f.finish(j, vibedapi.Failed, 137, "Stopped")
			f.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && action == "stop":
			f.mu.Lock()
			f.finish(j, vibedapi.Failed, 0, "Stopped")
			job := j.job
			f.mu.Unlock()
			writeJSON(w, http.StatusAccepted, job)
		case r.Method == http.MethodGet && action == "logs":
			f.logs(w, r, j)
		default:
			writeErr(w, http.StatusMethodNotAllowed, "method")
		}
	default:
		writeErr(w, http.StatusNotFound, "not_found")
	}
}

func (f *fakeVibed) create(w http.ResponseWriter, r *http.Request) {
	var body vibedapi.JobCreate
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_job")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createStatus != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(f.createStatus)
		_, _ = io.WriteString(w, f.createBody)
		f.createStatus = 0
		return
	}
	f.created = append(f.created, body)
	// Like vibeD, secret values are not part of what makes two creates equal.
	cmp := body
	cmp.SecretEnv = nil
	spec, _ := json.Marshal(cmp)
	if j, ok := f.jobs[body.Name]; ok {
		if j.spec != string(spec) {
			writeErr(w, http.StatusConflict, "conflict")
			return
		}
		writeJSON(w, http.StatusOK, j.job)
		return
	}
	now := time.Now()
	j := &fakeJob{spec: string(spec), done: make(chan struct{})}
	j.job = vibedapi.Job{JobId: body.Name, Image: body.Image, Labels: body.Labels, Phase: vibedapi.Running, StartedAt: &now}
	env := map[string]string{}
	if body.Env != nil {
		for _, e := range *body.Env {
			env[e.Name] = *e.Value
		}
	}
	if env["NO_POD"] != "" {
		j.job.Phase = vibedapi.Pending
		j.noPod = true
	} else {
		j.lines = append(j.lines, env["PRINT"])
	}
	if v, ok := env["EXIT"]; ok {
		code, _ := strconv.Atoi(v)
		phase := vibedapi.Succeeded
		if code != 0 {
			phase = vibedapi.Failed
		}
		f.finish(j, phase, code, "Exited")
	}
	f.jobs[body.Name] = j
	writeJSON(w, http.StatusCreated, j.job)
}

// finish ends a job, unless it has ended. f.mu is held.
func (f *fakeVibed) finish(j *fakeJob, phase vibedapi.JobPhase, code int, reason string) {
	if j.closed {
		return
	}
	j.closed = true
	j.job.Phase, j.job.ExitCode, j.job.Reason = phase, &code, &reason
	close(j.done)
}

func (f *fakeVibed) list(w http.ResponseWriter, r *http.Request) {
	want := map[string]string{}
	for _, kv := range strings.Split(r.URL.Query().Get("selector"), ",") {
		if k, v, ok := strings.Cut(kv, "="); ok {
			want[k] = v
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	items := []vibedapi.Job{}
	for _, j := range f.jobs {
		ok := true
		for k, v := range want {
			if j.job.Labels == nil || (*j.job.Labels)[k] != v {
				ok = false
			}
		}
		if ok {
			items = append(items, j.job)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": len(items)})
}

func (f *fakeVibed) logs(w http.ResponseWriter, r *http.Request, j *fakeJob) {
	f.mu.Lock()
	noPod, lines := j.noPod, slices.Clone(j.lines)
	f.mu.Unlock()
	if noPod {
		writeErr(w, http.StatusConflict, "no_pod")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	for _, l := range lines {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", l)
	}
	w.(http.Flusher).Flush()
	if r.URL.Query().Get("follow") == "true" {
		select {
		case <-j.done:
		case <-r.Context().Done():
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, vibedapi.Error{Code: code, Message: code + " from fake vibeD"})
}

func newTestExecutor(t *testing.T, srv *httptest.Server, hive string) *Executor {
	t.Helper()
	ex, err := New(context.Background(), Config{
		URL: srv.URL, Token: testToken, HiveName: hive,
		Services: []string{"hived/hived-keeper:8080", "hived/mind:7777"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return ex
}

func TestContract(t *testing.T) {
	_, srv := newFakeVibed(t)
	ex := newTestExecutor(t, srv, "test")
	var n atomic.Int32
	executortest.Run(t, executortest.Harness{
		Executor: ex,
		NewID: func() executor.CellID {
			i := n.Add(1)
			return executor.CellID{Colony: "acme", Run: fmt.Sprintf("run-%d", i), RunUID: fmt.Sprintf("uid-%d", i), Attempt: 1}
		},
		Spec: func(id executor.CellID, b executortest.Behaviour) executor.CellSpec {
			env := map[string]string{"PRINT": b.Print}
			if b.Exit != nil {
				env["EXIT"] = strconv.Itoa(*b.Exit)
			}
			return executor.CellSpec{ID: id, Image: "registry.example/drone:1", Env: env}
		},
		Egress: true,
	})
}

func TestBootstrapTokenNameMatchesScheduler(t *testing.T) {
	if EnvBootstrapToken != scheduler.EnvBootstrapToken {
		t.Fatalf("EnvBootstrapToken = %q, scheduler uses %q", EnvBootstrapToken, scheduler.EnvBootstrapToken)
	}
}

func TestNewFailsClosed(t *testing.T) {
	public, none := vibedapi.Public, vibedapi.None
	off := false
	for _, tc := range []struct {
		name   string
		change func(*vibedapi.Capabilities)
		want   string
	}{
		{"jobs disabled", func(c *vibedapi.Capabilities) { c.Jobs.Enabled = &off }, "not enabled"},
		{"no jobs block", func(c *vibedapi.Capabilities) { c.Jobs = nil }, "not enabled"},
		{"missing feature", func(c *vibedapi.Capabilities) {
			c.Features = slices.DeleteFunc(c.Features, func(f string) bool { return f == "jobs.secret-env" })
		}, "jobs.secret-env"},
		{"public egress", func(c *vibedapi.Capabilities) { c.Jobs.Egress = &public }, "allowlist"},
		{"no egress field", func(c *vibedapi.Capabilities) { c.Jobs.Egress = nil }, "allowlist"},
		{"no microVM is fine", func(c *vibedapi.Capabilities) { c.Jobs.Isolation = &none }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, srv := newFakeVibed(t)
			tc.change(&f.caps)
			ex, err := New(context.Background(), Config{URL: srv.URL, Token: testToken, HiveName: "h"})
			if tc.want == "" {
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				if ex.VMIsolation() {
					t.Fatal("VMIsolation = true without a microVM")
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("New = %v, want an error about %q", err, tc.want)
			}
		})
	}
}

func TestNewChecksConfig(t *testing.T) {
	_, srv := newFakeVibed(t)
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"no url", Config{Token: testToken, HiveName: "h"}},
		{"url with user", Config{URL: "http://u:p@vibed", Token: testToken, HiveName: "h"}},
		{"no token", Config{URL: srv.URL, HiveName: "h"}},
		{"wrong token", Config{URL: srv.URL, Token: "nope", HiveName: "h"}},
		{"bad hive", Config{URL: srv.URL, Token: testToken, HiveName: "Not A Label!"}},
		{"bad service", Config{URL: srv.URL, Token: testToken, HiveName: "h", Services: []string{"keeper:8080"}}},
		{"long grace", Config{URL: srv.URL, Token: testToken, HiveName: "h", StopGrace: time.Hour}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := New(context.Background(), tc.cfg); err == nil {
				t.Fatal("New succeeded")
			}
		})
	}
	t.Run("old vibeD", func(t *testing.T) {
		old := httptest.NewServer(http.NotFoundHandler())
		defer old.Close()
		_, err := New(context.Background(), Config{URL: old.URL, Token: testToken, HiveName: "h"})
		if err == nil || !strings.Contains(err.Error(), "older") {
			t.Fatalf("New = %v", err)
		}
	})
}

func TestProvisionRequest(t *testing.T) {
	f, srv := newFakeVibed(t)
	ex := newTestExecutor(t, srv, "hive-a")
	id := executor.CellID{Colony: "acme", Run: "r1", RunUID: "u1", Attempt: 2}
	h, err := ex.Provision(context.Background(), executor.CellSpec{
		ID: id, Image: "registry.example/drone:1", Command: []string{"/drone", "run"},
		Env:       map[string]string{EnvBootstrapToken: "secret-token-value", "HIVED_RUN": "r1"},
		Resources: executor.Resources{MilliCPU: 500, MemoryBytes: 256 << 20},
	})
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if h.Ref != ex.cellRef(id) || !refPattern.MatchString(h.Ref) {
		t.Fatalf("ref = %q", h.Ref)
	}
	body := f.created[0]
	for _, e := range *body.Env {
		if e.Name == EnvBootstrapToken || strings.Contains(*e.Value, "secret-token-value") {
			t.Fatalf("the bootstrap token is in env: %+v", e)
		}
	}
	if s := *body.SecretEnv; len(s) != 1 || s[0].Name != EnvBootstrapToken || *s[0].Value != "secret-token-value" {
		t.Fatalf("secret_env = %+v", s)
	}
	wantLabels := map[string]string{
		labelManaged: "true", labelHive: "hive-a", labelColony: "acme",
		labelRun: "r1", labelRunUID: "u1", labelAttempt: "2",
	}
	if !mapsEqual(*body.Labels, wantLabels) {
		t.Fatalf("labels = %v", *body.Labels)
	}
	if got := *body.Egress.AllowedServices; !slices.Equal(got, []string{"hived/hived-keeper:8080", "hived/mind:7777"}) {
		t.Fatalf("allowed_services = %v", got)
	}
	if body.Egress.AllowedHosts != nil {
		t.Fatalf("allowed_hosts = %v without EgressAllow", *body.Egress.AllowedHosts)
	}

	_, err = ex.Provision(context.Background(), executor.CellSpec{
		ID:          executor.CellID{Colony: "acme", Run: "r2", RunUID: "u2", Attempt: 1},
		Image:       "registry.example/drone:1",
		EgressAllow: []string{"api.example.com", "*.cdn.example.com"},
	})
	if err != nil {
		t.Fatalf("Provision with egress: %v", err)
	}
	if got := f.created[1].Egress; got.AllowedHosts == nil || !slices.Equal(*got.AllowedHosts, []string{"api.example.com", "*.cdn.example.com"}) ||
		len(*got.AllowedServices) != 2 {
		t.Fatalf("egress = %+v", got)
	}
	if *body.Resources.Cpu != "500m" || *body.Resources.Memory != strconv.Itoa(256<<20) {
		t.Fatalf("resources = %s %s", *body.Resources.Cpu, *body.Resources.Memory)
	}
	if !slices.Equal(*body.Command, []string{"/drone", "run"}) || *body.StopGracePeriod != "10s" {
		t.Fatalf("command %v, grace %s", *body.Command, *body.StopGracePeriod)
	}
	if body.ActiveDeadline != nil {
		t.Fatal("active_deadline is set: the Scheduler enforces a Run's time limits")
	}

	// A retry with a new token is the same job.
	_, err = ex.Provision(context.Background(), executor.CellSpec{
		ID: id, Image: "registry.example/drone:1", Command: []string{"/drone", "run"},
		Env:       map[string]string{EnvBootstrapToken: "another-token", "HIVED_RUN": "r1"},
		Resources: executor.Resources{MilliCPU: 500, MemoryBytes: 256 << 20},
	})
	if !errors.Is(err, executor.ErrAlreadyExists) {
		t.Fatalf("retried Provision = %v, want ErrAlreadyExists", err)
	}
}

func TestProvisionRefuses(t *testing.T) {
	_, srv := newFakeVibed(t)
	ex := newTestExecutor(t, srv, "h")
	base := func() executor.CellSpec {
		return executor.CellSpec{ID: executor.CellID{Colony: "c", Run: "r", RunUID: "u", Attempt: 1}, Image: "img"}
	}
	for _, tc := range []struct {
		name   string
		change func(*executor.CellSpec)
	}{
		{"fast lane", func(s *executor.CellSpec) { s.Lane = "fast" }},
		{"unknown lane", func(s *executor.CellSpec) { s.Lane = "gpu" }},
		{"pids", func(s *executor.CellSpec) { s.Resources.PIDs = 64 }},
		{"run name too long for a label", func(s *executor.CellSpec) { s.ID.Run = strings.Repeat("a", 64) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := base()
			tc.change(&s)
			if _, err := ex.Provision(context.Background(), s); !errors.Is(err, executor.ErrUnsupported) {
				t.Fatalf("Provision = %v, want ErrUnsupported", err)
			}
		})
	}
	s := base()
	s.Lane = "general"
	if _, err := ex.Provision(context.Background(), s); err != nil {
		t.Fatalf("general lane: %v", err)
	}
}

func TestProvisionErrorsAreRedacted(t *testing.T) {
	f, srv := newFakeVibed(t)
	ex := newTestExecutor(t, srv, "h")
	f.createStatus = http.StatusBadRequest
	f.createBody = `{"code":"invalid_job","message":"env HIVED_BOOTSTRAP_TOKEN=leaked-token-value is bad"}`
	_, err := ex.Provision(context.Background(), executor.CellSpec{
		ID: executor.CellID{Colony: "c", Run: "r", RunUID: "u", Attempt: 1}, Image: "img",
		Env: map[string]string{EnvBootstrapToken: "leaked-token-value"},
	})
	if !errors.Is(err, executor.ErrUnsupported) {
		t.Fatalf("Provision = %v, want ErrUnsupported", err)
	}
	if strings.Contains(err.Error(), "leaked-token-value") || !strings.Contains(err.Error(), "invalid_job") {
		t.Fatalf("error = %q", err)
	}

	f.createStatus = http.StatusTooManyRequests
	f.createBody = `{"code":"quota_exceeded","message":"too many jobs"}`
	_, err = ex.Provision(context.Background(), executor.CellSpec{
		ID: executor.CellID{Colony: "c", Run: "r", RunUID: "u", Attempt: 1}, Image: "img",
	})
	if err == nil || errors.Is(err, executor.ErrUnsupported) || !strings.Contains(err.Error(), "quota_exceeded") {
		t.Fatalf("quota: %v, want a retryable error", err)
	}
}

func TestOtherHivesJobsAreInvisible(t *testing.T) {
	_, srv := newFakeVibed(t)
	a := newTestExecutor(t, srv, "hive-a")
	b := newTestExecutor(t, srv, "hive-b")
	id := executor.CellID{Colony: "c", Run: "r", RunUID: "u", Attempt: 1}
	h, err := a.Provision(context.Background(), executor.CellSpec{ID: id, Image: "img"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := b.Status(ctx, h); !errors.Is(err, executor.ErrNotFound) {
		t.Fatalf("Status from another hive = %v", err)
	}
	if err := b.Signal(ctx, h, executor.SignalKill); !errors.Is(err, executor.ErrNotFound) {
		t.Fatalf("Signal from another hive = %v", err)
	}
	if err := b.Destroy(ctx, h); err != nil {
		t.Fatalf("Destroy from another hive = %v", err)
	}
	if cells, err := b.List(ctx); err != nil || len(cells) != 0 {
		t.Fatalf("List from another hive = %v, %v", cells, err)
	}
	if _, err := a.Status(ctx, h); err != nil {
		t.Fatalf("the job is gone after another hive's Destroy: %v", err)
	}
}

func TestLogsBeforeThePodExists(t *testing.T) {
	f, srv := newFakeVibed(t)
	ex := newTestExecutor(t, srv, "h")
	h, err := ex.Provision(context.Background(), executor.CellSpec{
		ID: executor.CellID{Colony: "c", Run: "r", RunUID: "u", Attempt: 1}, Image: "img",
		Env: map[string]string{"NO_POD": "1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := ex.Status(context.Background(), h)
	if err != nil || st.State != executor.StateRunning {
		t.Fatalf("Pending job: %+v, %v", st, err)
	}
	rc, err := ex.Logs(context.Background(), h, executor.LogOptions{})
	if err != nil {
		t.Fatalf("Logs: %v", err)
	}
	if b, _ := io.ReadAll(rc); len(b) != 0 {
		t.Fatalf("logs = %q", b)
	}
	// A follow waits, and ends once the job ends without a Pod.
	go func() {
		time.Sleep(2 * logPoll)
		f.mu.Lock()
		f.finish(f.jobs[h.Ref], vibedapi.Failed, -1, "Unschedulable")
		f.jobs[h.Ref].job.ExitCode = nil
		f.mu.Unlock()
	}()
	rc, err = ex.Logs(context.Background(), h, executor.LogOptions{Follow: true})
	if err != nil {
		t.Fatalf("follow: %v", err)
	}
	if b, _ := io.ReadAll(rc); len(b) != 0 {
		t.Fatalf("logs = %q", b)
	}
	st, _ = ex.Status(context.Background(), h)
	if st.State != executor.StateExited || st.ExitCode == 0 {
		t.Fatalf("a job that failed before it ran = %+v, want exited and not 0", st)
	}
}

func TestStatus(t *testing.T) {
	code := func(n int) *int { return &n }
	yes := true
	for _, tc := range []struct {
		name string
		job  vibedapi.Job
		want executor.CellStatus
	}{
		{"pending", vibedapi.Job{Phase: vibedapi.Pending}, executor.CellStatus{State: executor.StateRunning}},
		{"running", vibedapi.Job{Phase: vibedapi.Running}, executor.CellStatus{State: executor.StateRunning}},
		{"succeeded", vibedapi.Job{Phase: vibedapi.Succeeded, ExitCode: code(0)}, executor.CellStatus{State: executor.StateExited}},
		{"failed", vibedapi.Job{Phase: vibedapi.Failed, ExitCode: code(3)}, executor.CellStatus{State: executor.StateExited, ExitCode: 3}},
		{"oom", vibedapi.Job{Phase: vibedapi.Failed, ExitCode: code(137), OomKilled: &yes},
			executor.CellStatus{State: executor.StateExited, ExitCode: 137, OOMKilled: true}},
		{"stopped, exited 0", vibedapi.Job{Phase: vibedapi.Failed, ExitCode: code(0), Stopped: &yes},
			executor.CellStatus{State: executor.StateExited, ExitCode: 143}},
		{"stopped, exited 1", vibedapi.Job{Phase: vibedapi.Failed, ExitCode: code(1), Stopped: &yes},
			executor.CellStatus{State: executor.StateExited, ExitCode: 1}},
		{"failed without running", vibedapi.Job{Phase: vibedapi.Failed}, executor.CellStatus{State: executor.StateExited, ExitCode: -1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := status(&tc.job); got != tc.want {
				t.Fatalf("status = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestServiceFromURL(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"http://hived-keeper.hived:8080", "hived/hived-keeper:8080"},
		{"http://mind.hived.svc:7777", "hived/mind:7777"},
		{"https://keeper.ns.svc.cluster.local", "ns/keeper:443"},
		{"http://keeper.ns", "ns/keeper:80"},
		{"http://keeper:8080", ""},
		{"http://10.0.0.1:8080", ""},
		{"http://keeper.example.com:8080", ""},
		{"ftp://keeper.ns", ""},
	} {
		got, err := ServiceFromURL(tc.in)
		if tc.want == "" {
			if err == nil {
				t.Errorf("ServiceFromURL(%q) = %q, want an error", tc.in, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("ServiceFromURL(%q) = %q, %v, want %q", tc.in, got, err, tc.want)
		}
	}
}

func TestSSEReader(t *testing.T) {
	in := "data: one\n\ndata:  two spaces\n\n: comment\n\ndata: a\ndata: b\n\nevent: error\ndata: stream broke\n\n"
	b, err := io.ReadAll(newSSEReader(io.NopCloser(strings.NewReader(in))))
	if want := "one\n two spaces\na\nb\n"; string(b) != want {
		t.Fatalf("read %q, want %q", b, want)
	}
	if err == nil || !strings.Contains(err.Error(), "stream broke") {
		t.Fatalf("err = %v, want the error event", err)
	}
	b, err = io.ReadAll(newSSEReader(io.NopCloser(strings.NewReader("data: last"))))
	if err != nil || string(b) != "last\n" {
		t.Fatalf("unterminated: %q, %v", b, err)
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// TestVendoredDefinition checks that the vendored OpenAPI definition is the
// one third_party/vibed/README.md names, so a change to it is deliberate.
func TestVendoredDefinition(t *testing.T) {
	readme, err := os.ReadFile("../../../third_party/vibed/README.md")
	if err != nil {
		t.Fatal(err)
	}
	var want string
	for _, line := range strings.Split(string(readme), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[1] == "api/openapi.yaml" {
			want = f[0]
		}
	}
	b, err := os.ReadFile("../../../third_party/vibed/api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	if got := hex.EncodeToString(sum[:]); want == "" || got != want {
		t.Fatalf("third_party/vibed/api/openapi.yaml has checksum %s, README.md lists %q", got, want)
	}
}

// keeperTokens mints Keeper tokens for vibeD as cmd/keeper does.
type keeperTokens struct {
	issuer *identity.Issuer
	fail   bool
}

func (k keeperTokens) Create(spec executor.CellSpec) (string, error) {
	if k.fail {
		return "", errors.New("no key")
	}
	return k.issuer.RunFor(identity.RunGrant{
		Colony: spec.ID.Colony, Run: spec.ID.Run, Attempt: spec.ID.Attempt,
		Agent: spec.Agent, OnBehalfOf: spec.OnBehalfOf, TTL: time.Minute,
	}, identity.AudienceVibeD)
}

func (k keeperTokens) Manage() (string, error) {
	if k.fail {
		return "", errors.New("no key")
	}
	return k.issuer.OperatorFor(identity.OperatorGrant{Subject: "keeper", AllColonies: true, TTL: time.Minute}, identity.AudienceVibeD)
}

// withKeeperTokens is a fake vibeD that takes only Keeper tokens for vibeD,
// and the token source for it.
func withKeeperTokens(t *testing.T) (*fakeVibed, *httptest.Server, keeperTokens) {
	t.Helper()
	f, srv := newFakeVibed(t)
	key := identity.GenerateSigningKey()
	v, err := identity.NewAudienceVerifier("test", identity.AudienceVibeD, key.Public())
	if err != nil {
		t.Fatal(err)
	}
	f.keeper = v
	return f, srv, keeperTokens{issuer: identity.NewIssuer("test", key)}
}

// TestContractWithKeeperTokens runs the whole Executor contract against a
// vibeD that accepts only Keeper tokens: every create is made with that
// Cell's own Run token, everything else with an operator token.
func TestContractWithKeeperTokens(t *testing.T) {
	f, srv, tokens := withKeeperTokens(t)
	ex, err := New(context.Background(), Config{URL: srv.URL, Tokens: tokens, HiveName: "test",
		Services: []string{"hived/hived-keeper:8080"}})
	if err != nil {
		t.Fatal(err)
	}
	var n atomic.Int32
	executortest.Run(t, executortest.Harness{
		Executor: ex,
		NewID: func() executor.CellID {
			i := n.Add(1)
			return executor.CellID{Colony: "acme", Run: fmt.Sprintf("run-%d", i), RunUID: fmt.Sprintf("uid-%d", i), Attempt: 1}
		},
		Spec: func(id executor.CellID, b executortest.Behaviour) executor.CellSpec {
			env := map[string]string{"PRINT": b.Print}
			if b.Exit != nil {
				env["EXIT"] = strconv.Itoa(*b.Exit)
			}
			return executor.CellSpec{ID: id, Image: "registry.example/drone:1", Env: env}
		},
		Egress: true,
	})
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.creators) == 0 || len(f.creators) != len(f.created) {
		t.Fatalf("%d creators for %d creates", len(f.creators), len(f.created))
	}
	for i, c := range f.created {
		p := f.creators[i]
		l := *c.Labels
		if p.Colony != l[labelColony] || p.Run != l[labelRun] || strconv.Itoa(int(p.Attempt)) != l[labelAttempt] {
			t.Fatalf("job %d (labels %v) created by %+v", i, l, p)
		}
	}
}

func TestKeeperTokensCarryThePerson(t *testing.T) {
	f, srv, tokens := withKeeperTokens(t)
	ex, err := New(context.Background(), Config{URL: srv.URL, Tokens: tokens, HiveName: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ada := identity.Person{Issuer: "https://id.example.com", Subject: "ada"}
	spec := executor.CellSpec{ID: executor.CellID{Colony: "acme", Run: "r1", RunUID: "u1", Attempt: 2},
		Agent: "bot", OnBehalfOf: ada, Image: "registry.example/drone:1"}
	if _, err := ex.Provision(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if p := f.creators[0]; p.OnBehalfOf != ada || p.Attempt != 2 {
		t.Fatalf("creator = %+v", p)
	}
}

func TestKeeperTokensFailClosed(t *testing.T) {
	_, srv, tokens := withKeeperTokens(t)
	tokens.fail = true
	if _, err := New(context.Background(), Config{URL: srv.URL, Tokens: tokens, HiveName: "test"}); err == nil || !strings.Contains(err.Error(), "keeper token") {
		t.Fatalf("New with no tokens: %v", err)
	}
	// A static token at a vibeD that takes only Keeper tokens is refused.
	if _, err := New(context.Background(), Config{URL: srv.URL, Token: testToken, HiveName: "test"}); err == nil {
		t.Fatal("a static token was accepted")
	}
	// Both, or neither, is a configuration error.
	_, srv2, good := withKeeperTokens(t)
	if _, err := New(context.Background(), Config{URL: srv2.URL, Token: testToken, Tokens: good, HiveName: "test"}); err == nil {
		t.Fatal("both a token and Keeper tokens were accepted")
	}
}
