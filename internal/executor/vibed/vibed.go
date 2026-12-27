// Package vibed is the vibeD Executor: it runs each Cell as a vibeD job (a
// VibedJob, vibeD ADR-0002), which vibeD runs once as a Kubernetes Pod, in a
// Kata microVM when the operator sets a RuntimeClass (ADR-0003).
//
// It talks to vibeD's HTTP API through a client generated from the vendored
// third_party/vibed/api/openapi.yaml, and never imports a vibeD module.
//
// A Cell reaches the control plane through vibeD job egress: the Keeper's and
// mindD's Services are the job's allowed_services. The external hosts a Policy
// granted (CellSpec.EgressAllow) are its allowed_hosts, reached through
// vibeD's egress proxy. Nothing else is allowed. The bootstrap token is passed as a secret_env value, which vibeD
// keeps in a Kubernetes Secret owned by the job, never in the job's spec.
package vibed

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/vibed-project/hiveD/internal/executor"
	"github.com/vibed-project/hiveD/internal/executor/vibed/vibedapi"
)

// Name is what Capabilities reports, and the value of HIVED_EXECUTOR.
const Name = "vibed"

// DefaultStopGrace is how long a Cell has between SIGTERM and SIGKILL. vibeD
// fixes it when the job is created, and has no separate kill, so it is also
// the longest SignalKill takes.
const DefaultStopGrace = 10 * time.Second

// EnvBootstrapToken is the variable whose value goes to vibeD as a secret. It
// matches scheduler.EnvBootstrapToken, which a test checks.
const EnvBootstrapToken = "HIVED_BOOTSTRAP_TOKEN" //nolint:gosec // a variable name, not a credential

// requiredFeatures are the vibeD capabilities the Executor uses. It refuses
// to start without any of them.
var requiredFeatures = []string{
	"jobs", "jobs.egress", "jobs.exit-code", "jobs.labels",
	"jobs.logs-after-exit", "jobs.secret-env", "jobs.stop",
}

const (
	labelManaged = "hived.dev/managed"
	labelHive    = "hived.dev/hive"
	labelColony  = "hived.dev/colony"
	labelRun     = "hived.dev/run"
	labelRunUID  = "hived.dev/run-uid"
	labelAttempt = "hived.dev/attempt"

	refPrefix = "hived-"
	// logPoll is how often a followed log waits for the container to start.
	logPoll = 500 * time.Millisecond
	// maxErrorBody bounds the part of an error response kept for a message.
	maxErrorBody = 4 << 10
)

var (
	refPattern = regexp.MustCompile(`^` + refPrefix + `[0-9a-f]{24}$`)
	// labelValue is a Kubernetes label value that is not empty.
	labelValue = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]{0,61}[A-Za-z0-9])?$`)
	// serviceHost is the host of an in-cluster Service URL:
	// name.namespace, optionally followed by .svc or .svc.cluster.local.
	serviceHost = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)\.([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)(\.svc(\.cluster\.local)?)?$`)
)

// ErrOpenEgress means vibeD does not limit what a job can reach to an
// allowlist, so a Cell could reach more than the control plane.
var ErrOpenEgress = errors.New("vibed: this vibeD does not limit job egress to an allowlist " +
	"(its chart needs networkPolicy.enabled and egressControl.enabled)")

// Config configures the Executor.
type Config struct {
	// URL is vibeD's API, such as https://vibed.example.com.
	URL string
	// Token is a static bearer token, such as a vibeD API key, that hiveD
	// uses with vibeD. Every job belongs to its identity. Exactly one of
	// Token and Tokens is set.
	Token string
	// Tokens mints Keeper tokens for vibeD instead: a Run token to create a
	// Cell's job, so vibeD owns it as the hive and labels it with the Run,
	// and an operator token for every other call.
	Tokens TokenSource
	// HiveName scopes every job, so installations sharing a vibeD identity do
	// not see or remove each other's Cells.
	HiveName string
	// Services are the in-cluster Services every Cell may reach, as
	// namespace/service:port: the Keeper and mindD (ServiceFromURL). The vibeD
	// operator must allow each in jobs.allowedServices.
	Services []string
	// StopGrace is the time between SIGTERM and SIGKILL. Zero means
	// DefaultStopGrace.
	StopGrace time.Duration
	// HTTPClient makes the requests. nil means http.Client{}. Each call but
	// a followed log is bounded to 30 seconds.
	HTTPClient *http.Client
}

// TokenSource mints the Keeper tokens the Executor presents to vibeD, each
// with the audience vibed. A token is minted per request and never reaches
// a Cell.
type TokenSource interface {
	// Create is the Run token that creates spec's job. vibeD accepts a job
	// create only with a Run token, and owns the job as the hive.
	Create(spec executor.CellSpec) (string, error)
	// Manage is an operator token for all of the hive's Colonies, for
	// capabilities, status, logs, stop, delete and the orphan scan. A Cell
	// handle does not name its Run, so these cannot use a Run token.
	Manage() (string, error)
}

// Executor implements executor.Executor.
type Executor struct {
	cfg Config
	api *vibedapi.ClientWithResponses
	raw *vibedapi.Client
	vm  bool
}

var _ executor.Executor = (*Executor)(nil)

// New checks cfg, asks vibeD what it supports and refuses to start unless it
// has everything a Cell needs.
func New(ctx context.Context, cfg Config) (*Executor, error) {
	u, err := url.Parse(cfg.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("vibed: URL must be an http or https URL such as https://vibed.example.com")
	}
	if (cfg.Token == "") == (cfg.Tokens == nil) {
		return nil, errors.New("vibed: exactly one of a token and Keeper tokens is required")
	}
	if !labelValue.MatchString(cfg.HiveName) {
		return nil, fmt.Errorf("vibed: hive name %q must be a Kubernetes label value", cfg.HiveName)
	}
	for _, s := range cfg.Services {
		if !validService(s) {
			return nil, fmt.Errorf("vibed: service %q: want namespace/service:port", s)
		}
	}
	if cfg.StopGrace == 0 {
		cfg.StopGrace = DefaultStopGrace
	}
	if cfg.StopGrace < 0 || cfg.StopGrace > 5*time.Minute {
		return nil, errors.New("vibed: the stop grace period must be from 0s to 5m")
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	static, tokens := cfg.Token, cfg.Tokens
	auth := vibedapi.WithRequestEditorFn(func(ctx context.Context, req *http.Request) error {
		token := static
		if tokens != nil {
			var err error
			if t, ok := ctx.Value(createToken{}).(string); ok {
				token = t
			} else if token, err = tokens.Manage(); err != nil {
				return fmt.Errorf("vibed: keeper token: %w", err)
			}
		}
		req.Header.Set("Authorization", "Bearer "+token)
		return nil
	})
	base := strings.TrimSuffix(cfg.URL, "/")
	api, err := vibedapi.NewClientWithResponses(base, vibedapi.WithHTTPClient(httpClient), auth)
	if err != nil {
		return nil, fmt.Errorf("vibed: %w", err)
	}
	raw, err := vibedapi.NewClient(base, vibedapi.WithHTTPClient(httpClient), auth)
	if err != nil {
		return nil, fmt.Errorf("vibed: %w", err)
	}
	e := &Executor{cfg: cfg, api: api, raw: raw}
	if err := e.probe(ctx); err != nil {
		return nil, err
	}
	return e, nil
}

// createToken carries the Run token of one job create to the request editor.
type createToken struct{}

// probe reads vibeD's capabilities and fails closed.
func (e *Executor) probe(ctx context.Context) error {
	cctx, cancel := e.call(ctx)
	defer cancel()
	resp, err := e.api.GetCapabilitiesWithResponse(cctx)
	if err != nil {
		return fmt.Errorf("vibed: capabilities: %w", err)
	}
	if resp.JSON200 == nil {
		if resp.StatusCode() == http.StatusNotFound {
			return errors.New("vibed: this vibeD has no /v1/capabilities: it is older than the first release with jobs")
		}
		return fmt.Errorf("vibed: capabilities: %s", describe(resp.HTTPResponse, resp.Body))
	}
	caps := resp.JSON200
	var missing []string
	for _, f := range requiredFeatures {
		if !slices.Contains(caps.Features, f) {
			missing = append(missing, f)
		}
	}
	if caps.Jobs == nil || caps.Jobs.Enabled == nil || !*caps.Jobs.Enabled {
		return fmt.Errorf("vibed: jobs are not enabled on vibeD %s (jobs.enabled)", caps.Version)
	}
	if len(missing) > 0 {
		return fmt.Errorf("vibed: vibeD %s lacks features the vibeD Executor needs: %s", caps.Version, strings.Join(missing, ", "))
	}
	if caps.Jobs.Egress == nil || *caps.Jobs.Egress != vibedapi.Allowlist {
		return ErrOpenEgress
	}
	e.vm = caps.Jobs.Isolation != nil && *caps.Jobs.Isolation == vibedapi.Vm
	return nil
}

// VMIsolation reports whether vibeD runs jobs in a microVM.
func (e *Executor) VMIsolation() bool { return e.vm }

// Capabilities implements executor.Executor.
func (e *Executor) Capabilities(context.Context) (executor.Capabilities, error) {
	return executor.Capabilities{Name: Name, Isolation: executor.IsolationControlPlaneOnly}, nil
}

// call bounds one API call.
func (e *Executor) call(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, 30*time.Second)
}

// cellRef is the job name of a Cell. It is derived from the hive and the
// Cell's ID, so a retried Provision finds the same job.
func (e *Executor) cellRef(id executor.CellID) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		e.cfg.HiveName, id.Colony, id.Run, id.RunUID, strconv.FormatInt(int64(id.Attempt), 10),
	}, "\x00")))
	return refPrefix + hex.EncodeToString(sum[:12])
}

func (e *Executor) labels(id executor.CellID) (map[string]string, error) {
	out := map[string]string{
		labelManaged: "true",
		labelHive:    e.cfg.HiveName,
		labelColony:  id.Colony,
		labelRun:     id.Run,
		labelRunUID:  id.RunUID,
		labelAttempt: strconv.FormatInt(int64(id.Attempt), 10),
	}
	for k, v := range out {
		if !labelValue.MatchString(v) {
			return nil, fmt.Errorf("%w: %s %q is not a valid vibeD label value (at most 63 characters)", executor.ErrUnsupported, k, v)
		}
	}
	return out, nil
}

// owns reports whether a job was created by this Executor for its hive.
func (e *Executor) owns(job *vibedapi.Job) bool {
	if job == nil || job.Labels == nil {
		return false
	}
	l := *job.Labels
	return l[labelManaged] == "true" && l[labelHive] == e.cfg.HiveName
}

func cellID(job *vibedapi.Job) (executor.CellID, bool) {
	l := *job.Labels
	attempt, err := strconv.ParseInt(l[labelAttempt], 10, 32)
	id := executor.CellID{Colony: l[labelColony], Run: l[labelRun], RunUID: l[labelRunUID], Attempt: int32(attempt)}
	return id, err == nil && id.Validate() == nil
}

// Provision implements executor.Executor.
func (e *Executor) Provision(ctx context.Context, spec executor.CellSpec) (executor.CellHandle, error) {
	var none executor.CellHandle
	if err := spec.Validate(); err != nil {
		return none, err
	}
	if spec.Resources.PIDs != 0 {
		return none, fmt.Errorf("%w: process limit (vibeD has no per-job process limit)", executor.ErrUnsupported)
	}
	switch spec.Lane {
	case "", "general":
	case "fast":
		return none, fmt.Errorf("%w: lane %q (vibeD's fast lane runs JavaScript and WebAssembly, not a Drone image)", executor.ErrUnsupported, spec.Lane)
	default:
		return none, fmt.Errorf("%w: lane %q (vibeD has the lanes general and fast)", executor.ErrUnsupported, spec.Lane)
	}
	labels, err := e.labels(spec.ID)
	if err != nil {
		return none, err
	}
	ref := e.cellRef(spec.ID)
	body := e.jobCreate(ref, spec, labels)

	cctx, cancel := e.call(ctx)
	defer cancel()
	if e.cfg.Tokens != nil {
		tok, err := e.cfg.Tokens.Create(spec)
		if err != nil {
			return none, fmt.Errorf("vibed: keeper token: %w", err)
		}
		cctx = context.WithValue(cctx, createToken{}, tok)
	}
	resp, err := e.api.CreateJobWithResponse(cctx, body)
	if err != nil {
		return none, redact(fmt.Errorf("vibed: create job: %w", err), spec.Env)
	}
	handle := executor.CellHandle{Ref: ref}
	switch resp.StatusCode() {
	case http.StatusCreated:
		return handle, nil
	case http.StatusOK:
		return handle, executor.ErrAlreadyExists
	case http.StatusConflict:
		// A job of that name with another spec: the earlier attempt's Cell,
		// started with an older token or command.
		job, err := e.job(ctx, ref)
		if err != nil {
			return none, err
		}
		if !e.owns(job) {
			return none, fmt.Errorf("vibed: job %s exists and does not belong to hive %q", ref, e.cfg.HiveName)
		}
		return handle, executor.ErrAlreadyExists
	case http.StatusBadRequest:
		return none, redact(fmt.Errorf("%w: vibeD refused the Cell: %s", executor.ErrUnsupported, describe(resp.HTTPResponse, resp.Body)), spec.Env)
	}
	return none, redact(fmt.Errorf("vibed: create job: %s", describe(resp.HTTPResponse, resp.Body)), spec.Env)
}

func (e *Executor) jobCreate(ref string, spec executor.CellSpec, labels map[string]string) vibedapi.JobCreate {
	names := make([]string, 0, len(spec.Env))
	for k := range spec.Env {
		names = append(names, k)
	}
	slices.Sort(names)
	var env []vibedapi.EnvVar
	var secret []vibedapi.JobSecretEnvVar
	for _, k := range names {
		v := spec.Env[k]
		if k == EnvBootstrapToken {
			secret = append(secret, vibedapi.JobSecretEnvVar{Name: k, Value: &v})
			continue
		}
		env = append(env, vibedapi.EnvVar{Name: k, Value: &v})
	}
	grace := e.cfg.StopGrace.String()
	body := vibedapi.JobCreate{
		Name:            ref,
		Image:           spec.Image,
		Labels:          &labels,
		StopGracePeriod: &grace,
		Egress:          &vibedapi.JobEgress{AllowedServices: &e.cfg.Services},
	}
	// External hosts go through vibeD's egress proxy, over HTTP(S).
	if len(spec.EgressAllow) > 0 {
		hosts := slices.Clone(spec.EgressAllow)
		body.Egress.AllowedHosts = &hosts
	}
	if len(spec.Command) > 0 {
		cmd := spec.Command
		body.Command = &cmd
	}
	if len(env) > 0 {
		body.Env = &env
	}
	if len(secret) > 0 {
		body.SecretEnv = &secret
	}
	if r := spec.Resources; r.MilliCPU > 0 || r.MemoryBytes > 0 {
		res := &vibedapi.JobResources{}
		if r.MilliCPU > 0 {
			cpu := strconv.FormatInt(r.MilliCPU, 10) + "m"
			res.Cpu = &cpu
		}
		if r.MemoryBytes > 0 {
			mem := strconv.FormatInt(r.MemoryBytes, 10)
			res.Memory = &mem
		}
		body.Resources = res
	}
	return body
}

// job returns the job behind ref, ErrNotFound when it does not exist, is not
// a Cell's job, or belongs to another hive.
func (e *Executor) job(ctx context.Context, ref string) (*vibedapi.Job, error) {
	if !refPattern.MatchString(ref) {
		return nil, executor.ErrNotFound
	}
	cctx, cancel := e.call(ctx)
	defer cancel()
	resp, err := e.api.GetJobWithResponse(cctx, ref)
	if err != nil {
		return nil, fmt.Errorf("vibed: get job %s: %w", ref, err)
	}
	switch {
	case resp.StatusCode() == http.StatusNotFound:
		return nil, executor.ErrNotFound
	case resp.JSON200 == nil:
		return nil, fmt.Errorf("vibed: get job %s: %s", ref, describe(resp.HTTPResponse, resp.Body))
	case !e.owns(resp.JSON200):
		return nil, executor.ErrNotFound
	}
	return resp.JSON200, nil
}

// Status implements executor.Executor.
func (e *Executor) Status(ctx context.Context, h executor.CellHandle) (executor.CellStatus, error) {
	job, err := e.job(ctx, h.Ref)
	if err != nil {
		return executor.CellStatus{}, err
	}
	return status(job), nil
}

// exitStopped is reported for a job that vibeD ended, by a stop or its
// deadline, and whose process then exited 0: the code of a process ended by
// SIGTERM. A Cell that was killed must not look as if it succeeded.
const exitStopped = 128 + 15

// status maps a job onto a Cell's state. A job that waits for its Pod is
// running as far as the Scheduler is concerned: the bootstrap timeout ends
// an attempt whose Cell never starts.
func status(job *vibedapi.Job) executor.CellStatus {
	switch job.Phase {
	case vibedapi.Succeeded:
		return executor.CellStatus{State: executor.StateExited}
	case vibedapi.Failed:
		st := executor.CellStatus{State: executor.StateExited, ExitCode: -1}
		if job.ExitCode != nil {
			st.ExitCode = *job.ExitCode
		}
		if st.ExitCode == 0 {
			st.ExitCode = exitStopped
		}
		st.OOMKilled = job.OomKilled != nil && *job.OomKilled
		return st
	}
	return executor.CellStatus{State: executor.StateRunning}
}

// Signal implements executor.Executor. vibeD has one way to stop a job:
// SIGTERM, then SIGKILL after the grace period fixed at creation. So a kill
// takes up to Config.StopGrace, and the Cell can still exit 0, which Status
// reports as 143.
func (e *Executor) Signal(ctx context.Context, h executor.CellHandle, s executor.Signal) error {
	if s != executor.SignalStop && s != executor.SignalKill {
		return fmt.Errorf("%w: signal %q", executor.ErrUnsupported, s)
	}
	if _, err := e.job(ctx, h.Ref); err != nil {
		return err
	}
	cctx, cancel := e.call(ctx)
	defer cancel()
	resp, err := e.api.StopJobWithResponse(cctx, h.Ref)
	if err != nil {
		return fmt.Errorf("vibed: stop job %s: %w", h.Ref, err)
	}
	switch resp.StatusCode() {
	case http.StatusAccepted:
		return nil
	case http.StatusNotFound:
		return executor.ErrNotFound
	}
	return fmt.Errorf("vibed: stop job %s: %s", h.Ref, describe(resp.HTTPResponse, resp.Body))
}

// Logs implements executor.Executor. Before the container starts there is no
// output: without Follow the reader is empty, with it the reader waits.
func (e *Executor) Logs(ctx context.Context, h executor.CellHandle, opts executor.LogOptions) (io.ReadCloser, error) {
	if _, err := e.job(ctx, h.Ref); err != nil {
		return nil, err
	}
	for {
		resp, err := e.raw.StreamJobLogs(ctx, h.Ref, &vibedapi.StreamJobLogsParams{Follow: &opts.Follow})
		if err != nil {
			return nil, fmt.Errorf("vibed: logs of job %s: %w", h.Ref, err)
		}
		switch resp.StatusCode {
		case http.StatusOK:
			return newSSEReader(resp.Body), nil
		case http.StatusNotFound:
			_ = resp.Body.Close()
			return nil, executor.ErrNotFound
		case http.StatusConflict:
			_ = resp.Body.Close()
			if !opts.Follow {
				return io.NopCloser(strings.NewReader("")), nil
			}
			// No container yet. A job that ended without one has no output.
			job, err := e.job(ctx, h.Ref)
			if err != nil {
				return nil, err
			}
			if status(job).State == executor.StateExited {
				return io.NopCloser(strings.NewReader("")), nil
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(logPoll):
			}
		default:
			msg := describe(resp, readSome(resp.Body))
			_ = resp.Body.Close()
			return nil, fmt.Errorf("vibed: logs of job %s: %s", h.Ref, msg)
		}
	}
}

// Destroy implements executor.Executor. vibeD deletes the job's Pod, its
// Secret and its NetworkPolicy with it.
func (e *Executor) Destroy(ctx context.Context, h executor.CellHandle) error {
	if _, err := e.job(ctx, h.Ref); errors.Is(err, executor.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	cctx, cancel := e.call(ctx)
	defer cancel()
	resp, err := e.api.DeleteJobWithResponse(cctx, h.Ref)
	if err != nil {
		return fmt.Errorf("vibed: delete job %s: %w", h.Ref, err)
	}
	switch resp.StatusCode() {
	case http.StatusNoContent, http.StatusNotFound:
		return nil
	}
	return fmt.Errorf("vibed: delete job %s: %s", h.Ref, describe(resp.HTTPResponse, resp.Body))
}

// List implements executor.Executor.
func (e *Executor) List(ctx context.Context) ([]executor.CellInfo, error) {
	selector := labelManaged + "=true," + labelHive + "=" + e.cfg.HiveName
	cctx, cancel := e.call(ctx)
	defer cancel()
	resp, err := e.api.ListJobsWithResponse(cctx, &vibedapi.ListJobsParams{Selector: &selector})
	if err != nil {
		return nil, fmt.Errorf("vibed: list jobs: %w", err)
	}
	if resp.JSON200 == nil {
		return nil, fmt.Errorf("vibed: list jobs: %s", describe(resp.HTTPResponse, resp.Body))
	}
	out := make([]executor.CellInfo, 0, len(resp.JSON200.Items))
	for i := range resp.JSON200.Items {
		job := &resp.JSON200.Items[i]
		if !e.owns(job) || !refPattern.MatchString(job.JobId) {
			continue
		}
		id, ok := cellID(job)
		if !ok {
			continue
		}
		out = append(out, executor.CellInfo{Handle: executor.CellHandle{Ref: job.JobId}, ID: id, Status: status(job)})
	}
	return out, nil
}

// ServiceFromURL turns the URL a Cell uses for an in-cluster Service, such as
// http://hived-keeper.hived:8080, into vibeD's namespace/service:port.
func ServiceFromURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("vibed: %q is not a URL", raw)
	}
	m := serviceHost.FindStringSubmatch(u.Hostname())
	if m == nil {
		return "", fmt.Errorf("vibed: the host of %q must name a Service as service.namespace, optionally with .svc or .svc.cluster.local", raw)
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	if port == "" {
		return "", fmt.Errorf("vibed: %q has no port", raw)
	}
	return m[3] + "/" + m[1] + ":" + port, nil
}

func validService(s string) bool {
	nsName, port, ok := strings.Cut(s, ":")
	ns, name, ok2 := strings.Cut(nsName, "/")
	n, err := strconv.Atoi(port)
	return ok && ok2 && err == nil && n > 0 && n < 65536 &&
		serviceHost.MatchString(name+"."+ns)
}

// sseReader turns vibeD's Server-Sent Events log stream back into lines.
type sseReader struct {
	body io.ReadCloser
	sc   *bufio.Scanner
	buf  []byte
	err  error
}

func newSSEReader(body io.ReadCloser) *sseReader {
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	return &sseReader{body: body, sc: sc}
}

func (r *sseReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		r.next()
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

// next reads one event. vibeD sends each log line as one data field, and a
// failure after the stream began as an "error" event.
func (r *sseReader) next() {
	event := ""
	var data []string
	for r.sc.Scan() {
		line := r.sc.Text()
		switch {
		case line == "":
			if event == "error" {
				r.err = fmt.Errorf("vibed: log stream: %s", strings.Join(data, " "))
				return
			}
			if len(data) > 0 {
				r.buf = []byte(strings.Join(data, "\n") + "\n")
				return
			}
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		}
	}
	if err := r.sc.Err(); err != nil {
		r.err = fmt.Errorf("vibed: log stream: %w", err)
		return
	}
	if len(data) > 0 && event != "error" {
		r.buf = []byte(strings.Join(data, "\n") + "\n")
		return
	}
	r.err = io.EOF
}

func (r *sseReader) Close() error { return r.body.Close() }

func readSome(r io.Reader) []byte {
	b, _ := io.ReadAll(io.LimitReader(r, maxErrorBody))
	return b
}

// describe makes an error response into a message: vibeD's error code and
// message when the body has them, else the HTTP status.
func describe(resp *http.Response, body []byte) string {
	status := "no response"
	if resp != nil {
		status = resp.Status
	}
	var e vibedapi.Error
	if json.Unmarshal(body, &e) == nil && e.Message != "" {
		return fmt.Sprintf("%s: %s (%s)", status, e.Message, e.Code)
	}
	return status
}

// redact removes the values of env from err's message, so that no error the
// Keeper logs or stores carries the bootstrap token.
func redact(err error, env map[string]string) error {
	msg := err.Error()
	for _, v := range env {
		if len(v) >= 4 {
			msg = strings.ReplaceAll(msg, v, "[redacted]")
		}
	}
	return &redactedError{msg: msg, err: err}
}

type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string        { return e.msg }
func (e *redactedError) Is(target error) bool { return errors.Is(e.err, target) }
