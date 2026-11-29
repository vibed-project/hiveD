// Package localdocker is the local-docker Executor: it runs each Cell as a
// hardened container through the Docker Engine API on a unix socket, with
// Docker or Podman. It is meant for development and CI.
//
// Access to an engine socket is equivalent to root on the engine host, so
// whatever process uses this Executor holds that power. Cells never get the
// socket. Cells are containers that share the host kernel, not microVMs.
//
// Each Cell gets its own internal network. The only other members are the
// configured control plane containers, so a Cell cannot reach another Cell,
// other containers or the outside world. Keeping a Cell away from services on
// the engine host additionally needs Docker Engine 28 or later, whose
// "isolated" gateway mode gives the host no address on that network. Podman
// has no known equivalent, so it is refused unless Config.AllowHostAccess
// is set.
//
// On Podman each Cell network also gets a bridge name of its own. Netavark
// (seen with 1.17) writes /run/sysctl.d/10-netavark-<bridge>.conf turning
// forwarding off for an internal network and keeps the file after the network
// is removed. With the default names (podman1, podman2, ...) a later ordinary
// network that reuses the name gets no outbound access. With a name nothing
// else uses, the leftover file is harmless. It stays until the engine host
// restarts.
//
// Provision serialises calls for one Cell inside a process. Two processes
// managing the same hive on one engine are not supported.
package localdocker

import (
	"context"
	"crypto/rand"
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
	"sync"
	"time"

	"github.com/vibed-project/hiveD/internal/executor"
)

// Defaults used for zero values in Config and CellSpec.
const (
	DefaultSocket       = "/var/run/docker.sock"
	DefaultMilliCPU     = 1000
	DefaultMemoryBytes  = 512 << 20
	DefaultPIDs         = 256
	DefaultScratchBytes = 64 << 20
)

// cellUser is the unprivileged uid and gid every Cell runs as, whatever the
// image says.
const cellUser = "65532:65532"

const (
	labelManaged = "hived.managed"
	labelHive    = "hived.hive"
	labelColony  = "hived.colony"
	labelRun     = "hived.run"
	labelRunUID  = "hived.run-uid"
	labelAttempt = "hived.attempt"

	refPrefix            = "hived-cell-"
	gatewayModeOption    = "com.docker.network.bridge.gateway_mode_ipv4"
	minDockerMajor       = 28
	cleanupTimeout       = 30 * time.Second
	isolatedGatewayValue = "isolated"
	bridgeNameOption     = "com.docker.network.bridge.name"
	bridgePrefix         = "hvd"
	// maxInterfaceName is the Linux limit.
	maxInterfaceName = 15
)

var (
	refPattern  = regexp.MustCompile(`^` + refPrefix + `[0-9a-f]{24}$`)
	namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
)

// ErrHostReachable means the engine cannot keep a Cell away from services on
// its host, and Config.AllowHostAccess is not set.
var ErrHostReachable = errors.New("local-docker: this engine cannot stop a Cell from reaching services on the engine host " +
	"(Docker Engine 28 or later can); set AllowHostAccess to run without that protection")

// Peer is a control plane container, such as the Keeper or mindD, that every
// Cell may reach. A Cell can reach every port the container listens on, so
// only list containers that are safe to expose that way.
type Peer struct {
	// Container is the name or ID of a running container.
	Container string
	// Alias is the host name the Cell uses for it.
	Alias string
}

// Config configures the Executor.
type Config struct {
	// Socket is the path of the engine's unix socket.
	Socket string
	// HiveName scopes every engine object, so installations sharing an engine
	// do not see or remove each other's Cells.
	HiveName string
	Peers    []Peer
	// AllowHostAccess permits an engine on which Cells can reach services on
	// the engine host. This is insecure and off by default.
	AllowHostAccess bool
	// Defaults replaces the package defaults for zero CellSpec resources.
	Defaults executor.Resources
	// ScratchBytes is the size of the writable /tmp. It counts against the
	// Cell's memory limit.
	ScratchBytes int64
}

// Executor implements executor.Executor.
type Executor struct {
	cfg    Config
	engine *engine
	podman bool
	// isolated is true when Cell networks give the host no address.
	isolated bool

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

var _ executor.Executor = (*Executor)(nil)

// New connects to the engine and checks what it can enforce by creating and
// inspecting a throwaway network.
func New(ctx context.Context, cfg Config) (*Executor, error) {
	if cfg.Socket == "" {
		cfg.Socket = DefaultSocket
	}
	if !namePattern.MatchString(cfg.HiveName) {
		return nil, fmt.Errorf("local-docker: invalid hive name %q", cfg.HiveName)
	}
	aliases := map[string]bool{}
	for _, p := range cfg.Peers {
		if !namePattern.MatchString(p.Container) || !namePattern.MatchString(p.Alias) {
			return nil, fmt.Errorf("local-docker: invalid peer %q with alias %q", p.Container, p.Alias)
		}
		if aliases[p.Alias] {
			return nil, fmt.Errorf("local-docker: duplicate peer alias %q", p.Alias)
		}
		aliases[p.Alias] = true
	}
	cfg.Peers = slices.Clone(cfg.Peers)
	d := &cfg.Defaults
	if d.MilliCPU < 0 || d.MemoryBytes < 0 || d.PIDs < 0 || cfg.ScratchBytes < 0 {
		return nil, errors.New("local-docker: resource defaults must not be negative")
	}
	d.MilliCPU = orDefault(d.MilliCPU, DefaultMilliCPU)
	d.MemoryBytes = orDefault(d.MemoryBytes, DefaultMemoryBytes)
	d.PIDs = orDefault(d.PIDs, DefaultPIDs)
	cfg.ScratchBytes = orDefault(cfg.ScratchBytes, DefaultScratchBytes)

	e := &Executor{cfg: cfg, engine: newEngine(cfg.Socket), locks: map[string]*sync.Mutex{}}

	var v versionInfo
	if err := e.engine.call(ctx, http.MethodGet, "/version", nil, nil, &v); err != nil {
		return nil, fmt.Errorf("local-docker: %w", err)
	}
	for _, c := range v.Components {
		if strings.Contains(strings.ToLower(c.Name), "podman") {
			e.podman = true
		}
	}
	isolated, err := e.probeIsolation(ctx, v)
	if err != nil {
		return nil, err
	}
	e.isolated = isolated
	if !isolated && !cfg.AllowHostAccess {
		return nil, ErrHostReachable
	}
	return e, nil
}

// canIsolate reports whether the engine is one known to honour the isolated
// gateway mode. Older Docker releases ignore unknown network options, so the
// version is checked as well as the resulting network.
func canIsolate(podman bool, v versionInfo) bool {
	major, _, _ := strings.Cut(v.Version, ".")
	n, err := strconv.Atoi(major)
	return !podman && err == nil && n >= minDockerMajor
}

func (e *Executor) probeIsolation(ctx context.Context, v versionInfo) (bool, error) {
	if !canIsolate(e.podman, v) {
		return false, nil
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return false, err
	}
	name := "hived-isolation-probe-" + hex.EncodeToString(b[:])
	if err := e.engine.call(ctx, http.MethodPost, "/networks/create", nil, e.networkSpec(name, nil, true), nil); err != nil {
		return false, fmt.Errorf("local-docker: probe network isolation: %w", err)
	}
	var info networkInfo
	inspectErr := e.engine.call(ctx, http.MethodGet, "/networks/"+name, nil, nil, &info)
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if err := e.engine.call(cctx, http.MethodDelete, "/networks/"+name, nil, nil, nil); err != nil {
		return false, fmt.Errorf("local-docker: remove probe network %s: %w", name, err)
	}
	if inspectErr != nil {
		return false, fmt.Errorf("local-docker: probe network isolation: %w", inspectErr)
	}
	return hostHasNoAddress(info), nil
}

func hostHasNoAddress(n networkInfo) bool {
	if !n.Internal || n.EnableIPv6 {
		return false
	}
	for _, c := range n.IPAM.Config {
		if c.Gateway != "" {
			return false
		}
	}
	return true
}

func (e *Executor) networkSpec(name string, labels map[string]string, isolate bool) networkCreate {
	spec := networkCreate{Name: name, Driver: "bridge", Internal: true, Labels: labels}
	if isolate {
		spec.Options = map[string]string{gatewayModeOption: isolatedGatewayValue}
	}
	if e.podman {
		spec.Options = map[string]string{bridgeNameOption: bridgeName(name)}
	}
	return spec
}

// bridgeName derives a Cell's own interface name from its ref.
func bridgeName(ref string) string {
	return (bridgePrefix + strings.TrimPrefix(ref, refPrefix))[:maxInterfaceName]
}

// checkBridgeName makes sure Podman used the Cell's own bridge name. It must
// run before anything joins the network, which is when netavark writes the
// file described in the package documentation.
func (e *Executor) checkBridgeName(ctx context.Context, ref string) error {
	var info libpodNetworkInfo
	if err := e.engine.call(ctx, http.MethodGet, "/libpod/networks/"+ref+"/json", nil, nil, &info); err != nil {
		return fmt.Errorf("local-docker: inspect cell network: %w", err)
	}
	if info.NetworkInterface != bridgeName(ref) {
		return fmt.Errorf("local-docker: podman named the bridge of %s %q instead of %q; "+
			"refusing, because it could cut off networks created later", ref, info.NetworkInterface, bridgeName(ref))
	}
	return nil
}

// Capabilities reports the isolation this engine was found to provide.
func (e *Executor) Capabilities(context.Context) (executor.Capabilities, error) {
	isolation := executor.IsolationHostReachable
	if e.isolated {
		isolation = executor.IsolationControlPlaneOnly
	}
	return executor.Capabilities{Name: "local-docker", Isolation: isolation}, nil
}

// cellRef derives the name shared by a Cell's container and network, so one
// attempt of one Run can only ever have one of each.
func (e *Executor) cellRef(id executor.CellID) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%d", e.cfg.HiveName, id.RunUID, id.Attempt))
	return refPrefix + hex.EncodeToString(sum[:12])
}

func (e *Executor) labels(id executor.CellID) map[string]string {
	return map[string]string{
		labelManaged: "true",
		labelHive:    e.cfg.HiveName,
		labelColony:  id.Colony,
		labelRun:     id.Run,
		labelRunUID:  id.RunUID,
		labelAttempt: strconv.FormatInt(int64(id.Attempt), 10),
	}
}

func (e *Executor) owns(labels map[string]string) bool {
	return labels[labelManaged] == "true" && labels[labelHive] == e.cfg.HiveName
}

func cellID(labels map[string]string) executor.CellID {
	attempt, _ := strconv.ParseInt(labels[labelAttempt], 10, 32)
	return executor.CellID{
		Colony: labels[labelColony], Run: labels[labelRun],
		RunUID: labels[labelRunUID], Attempt: int32(attempt),
	}
}

func (e *Executor) lock(ref string) (unlock func()) {
	e.mu.Lock()
	l, ok := e.locks[ref]
	if !ok {
		l = &sync.Mutex{}
		e.locks[ref] = l
	}
	e.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// container returns the Cell's container, or ErrNotFound. A container with
// the right name but not this hive's labels is reported as an error and is
// never touched.
func (e *Executor) container(ctx context.Context, ref string) (containerInfo, error) {
	var info containerInfo
	err := e.engine.call(ctx, http.MethodGet, "/containers/"+ref+"/json", nil, nil, &info)
	switch {
	case hasStatus(err, http.StatusNotFound):
		return info, executor.ErrNotFound
	case err != nil:
		return info, fmt.Errorf("local-docker: %w", err)
	case !e.owns(info.Config.Labels):
		return info, fmt.Errorf("local-docker: container %s does not belong to hive %q", ref, e.cfg.HiveName)
	}
	return info, nil
}

func (e *Executor) network(ctx context.Context, ref string) (networkInfo, error) {
	var info networkInfo
	err := e.engine.call(ctx, http.MethodGet, "/networks/"+ref, nil, nil, &info)
	switch {
	case hasStatus(err, http.StatusNotFound):
		return info, executor.ErrNotFound
	case err != nil:
		return info, fmt.Errorf("local-docker: %w", err)
	// An engine may resolve a name prefix or an ID, so match the name too.
	case info.Name != ref || !e.owns(info.Labels):
		return info, fmt.Errorf("local-docker: network %s does not belong to hive %q", ref, e.cfg.HiveName)
	}
	return info, nil
}

// Provision implements executor.Executor. Spec.Lane is a hint this Executor
// has no use for. The image must already be present on the engine: nothing is
// pulled.
func (e *Executor) Provision(ctx context.Context, spec executor.CellSpec) (executor.CellHandle, error) {
	var none executor.CellHandle
	if err := spec.Validate(); err != nil {
		return none, err
	}
	if len(spec.EgressAllow) > 0 {
		return none, fmt.Errorf("%w: egress allowlist (local-docker Cells reach only the control plane)", executor.ErrUnsupported)
	}
	ref := e.cellRef(spec.ID)
	handle := executor.CellHandle{Ref: ref}
	defer e.lock(ref)()

	existing, err := e.container(ctx, ref)
	switch {
	case err == nil && existing.State.Status != "created":
		return handle, executor.ErrAlreadyExists
	case err != nil && !errors.Is(err, executor.ErrNotFound):
		return none, err
	}
	// Anything left is from a Provision that never started the Cell.
	if err := e.remove(ctx, ref); err != nil {
		return none, err
	}

	image, err := e.image(ctx, spec.Image)
	if err != nil {
		return none, err
	}

	labels := e.labels(spec.ID)
	if err := e.engine.call(ctx, http.MethodPost, "/networks/create", nil, e.networkSpec(ref, labels, e.isolated), nil); err != nil {
		return none, fmt.Errorf("local-docker: create cell network: %w", err)
	}
	if err := e.start(ctx, ref, image, spec, labels); err != nil {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if cerr := e.remove(cctx, ref); cerr != nil {
			err = errors.Join(err, cerr)
		}
		return none, redact(err, spec.Env)
	}
	return handle, nil
}

func (e *Executor) image(ctx context.Context, name string) (imageInfo, error) {
	var info imageInfo
	segments := strings.Split(name, "/")
	for i, s := range segments {
		if s == "" || s == "." || s == ".." {
			return info, fmt.Errorf("%w: image %q", executor.ErrInvalidSpec, name)
		}
		segments[i] = url.PathEscape(s)
	}
	err := e.engine.call(ctx, http.MethodGet, "/images/"+strings.Join(segments, "/")+"/json", nil, nil, &info)
	switch {
	case hasStatus(err, http.StatusNotFound):
		return info, fmt.Errorf("local-docker: image %q is not present on the engine; pull or build it first", name)
	case err != nil:
		return info, fmt.Errorf("local-docker: inspect image: %w", err)
	case info.ID == "":
		return info, fmt.Errorf("local-docker: engine returned no ID for image %q", name)
	case len(info.Config.Volumes) > 0:
		// The engine would mount a writable, unbounded volume for each,
		// getting around the read-only root filesystem.
		return info, fmt.Errorf("%w: image %q declares volumes", executor.ErrUnsupported, name)
	}
	return info, nil
}

// start verifies the new network, connects the peers and runs the container.
func (e *Executor) start(ctx context.Context, ref string, image imageInfo, spec executor.CellSpec, labels map[string]string) error {
	net, err := e.network(ctx, ref)
	if err != nil {
		return err
	}
	if !net.Internal {
		return fmt.Errorf("local-docker: network %s is not internal", ref)
	}
	if e.isolated && !hostHasNoAddress(net) {
		return fmt.Errorf("local-docker: network %s gave the host an address: %w", ref, ErrHostReachable)
	}
	if e.podman {
		if err := e.checkBridgeName(ctx, ref); err != nil {
			return err
		}
	}
	for _, p := range e.cfg.Peers {
		body := networkConnect{Container: p.Container, EndpointConfig: &endpointConfig{Aliases: []string{p.Alias}}}
		if err := e.engine.call(ctx, http.MethodPost, "/networks/"+ref+"/connect", nil, body, nil); err != nil {
			return fmt.Errorf("local-docker: connect peer %q: %w", p.Container, err)
		}
	}
	body := e.containerSpec(ref, image.ID, spec, labels)
	if err := e.engine.call(ctx, http.MethodPost, "/containers/create", url.Values{"name": {ref}}, body, nil); err != nil {
		return fmt.Errorf("local-docker: create cell: %w", err)
	}
	if err := e.engine.call(ctx, http.MethodPost, "/containers/"+ref+"/start", nil, nil, nil); err != nil {
		return fmt.Errorf("local-docker: start cell: %w", err)
	}
	return nil
}

func (e *Executor) containerSpec(ref, imageID string, spec executor.CellSpec, labels map[string]string) containerCreate {
	env := make([]string, 0, len(spec.Env))
	for k, v := range spec.Env {
		env = append(env, k+"="+v)
	}
	slices.Sort(env)

	memory := orDefault(spec.Resources.MemoryBytes, e.cfg.Defaults.MemoryBytes)
	host := hostConfig{
		NetworkMode:    ref,
		ReadonlyRootfs: true,
		CapDrop:        []string{"ALL"},
		SecurityOpt:    []string{"no-new-privileges"},
		Memory:         memory,
		MemorySwap:     memory, // equal to Memory: no swap
		NanoCpus:       orDefault(spec.Resources.MilliCPU, e.cfg.Defaults.MilliCPU) * 1_000_000,
		PidsLimit:      orDefault(spec.Resources.PIDs, e.cfg.Defaults.PIDs),
		Tmpfs:          map[string]string{"/tmp": fmt.Sprintf("rw,noexec,nosuid,nodev,mode=1777,size=%d", e.cfg.ScratchBytes)},
		IpcMode:        "private",
	}
	host.RestartPolicy.Name = "no"
	if !e.podman {
		// Bound what a noisy Cell can write to the host's disk. Podman logs
		// through the host's own log service by default, which rotates.
		host.LogConfig = &logConfig{Type: "json-file", Config: map[string]string{"max-size": "10m", "max-file": "3"}}
	}

	body := containerCreate{
		Image:       imageID,
		Env:         env,
		Labels:      labels,
		User:        cellUser,
		Healthcheck: healthcheck{Test: []string{"NONE"}},
		HostConfig:  host,
	}
	if len(spec.Command) > 0 {
		body.Entrypoint, body.Cmd = spec.Command[:1], spec.Command[1:]
	}
	body.NetworkingConfig.EndpointsConfig = map[string]endpointConfig{ref: {}}
	return body
}

// Status implements executor.Executor.
func (e *Executor) Status(ctx context.Context, h executor.CellHandle) (executor.CellStatus, error) {
	if !refPattern.MatchString(h.Ref) {
		return executor.CellStatus{}, executor.ErrNotFound
	}
	info, err := e.container(ctx, h.Ref)
	if errors.Is(err, executor.ErrNotFound) {
		if _, nerr := e.network(ctx, h.Ref); nerr != nil {
			return executor.CellStatus{}, nerr
		}
		return executor.CellStatus{State: executor.StateIncomplete}, nil
	}
	if err != nil {
		return executor.CellStatus{}, err
	}
	return status(info), nil
}

func status(info containerInfo) executor.CellStatus {
	switch info.State.Status {
	case "created", "configured", "initialized":
		return executor.CellStatus{State: executor.StateIncomplete}
	case "running", "paused", "restarting", "stopping":
		return executor.CellStatus{State: executor.StateRunning}
	default: // exited, stopped, dead, removing
		return executor.CellStatus{State: executor.StateExited, ExitCode: info.State.ExitCode, OOMKilled: info.State.OOMKilled}
	}
}

// Signal implements executor.Executor.
func (e *Executor) Signal(ctx context.Context, h executor.CellHandle, s executor.Signal) error {
	names := map[executor.Signal]string{executor.SignalStop: "SIGTERM", executor.SignalKill: "SIGKILL"}
	name, ok := names[s]
	if !ok {
		return fmt.Errorf("%w: signal %q", executor.ErrUnsupported, s)
	}
	if !refPattern.MatchString(h.Ref) {
		return executor.ErrNotFound
	}
	if _, err := e.container(ctx, h.Ref); err != nil {
		return err
	}
	err := e.engine.call(ctx, http.MethodPost, "/containers/"+h.Ref+"/kill", url.Values{"signal": {name}}, nil, nil)
	if err == nil {
		return nil
	}
	// Engines differ in how they refuse to signal a stopped container, so ask
	// for the state instead of interpreting the error.
	if info, ierr := e.container(ctx, h.Ref); ierr == nil && status(info).State == executor.StateExited {
		return nil
	}
	return fmt.Errorf("local-docker: signal cell: %w", err)
}

// Logs implements executor.Executor.
func (e *Executor) Logs(ctx context.Context, h executor.CellHandle, opts executor.LogOptions) (io.ReadCloser, error) {
	if !refPattern.MatchString(h.Ref) {
		return nil, executor.ErrNotFound
	}
	if _, err := e.container(ctx, h.Ref); err != nil {
		return nil, err
	}
	query := url.Values{"stdout": {"1"}, "stderr": {"1"}, "follow": {strconv.FormatBool(opts.Follow)}}
	resp, err := e.engine.open(ctx, http.MethodGet, "/containers/"+h.Ref+"/logs", query, nil)
	if err != nil {
		return nil, fmt.Errorf("local-docker: logs: %w", err)
	}
	return &demux{src: resp.Body}, nil
}

// Destroy implements executor.Executor.
func (e *Executor) Destroy(ctx context.Context, h executor.CellHandle) error {
	if !refPattern.MatchString(h.Ref) {
		return nil // no Cell can have such a handle
	}
	defer e.lock(h.Ref)()
	return e.remove(ctx, h.Ref)
}

// remove deletes the Cell's container and then its network. Missing objects
// are not an error.
func (e *Executor) remove(ctx context.Context, ref string) error {
	_, err := e.container(ctx, ref)
	switch {
	case err == nil:
		query := url.Values{"force": {"true"}, "v": {"true"}}
		err = e.engine.call(ctx, http.MethodDelete, "/containers/"+ref, query, nil, nil)
		if err != nil && !hasStatus(err, http.StatusNotFound) {
			return fmt.Errorf("local-docker: remove cell: %w", err)
		}
	case !errors.Is(err, executor.ErrNotFound):
		return err
	}

	net, err := e.network(ctx, ref)
	if errors.Is(err, executor.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	// Peers are disconnected by name as well as by what the network lists: a
	// stopped peer is not listed, and removing a network it still refers to
	// would keep it from starting again.
	members := make([]string, 0, len(net.Containers)+len(e.cfg.Peers))
	for id := range net.Containers {
		members = append(members, id)
	}
	for _, p := range e.cfg.Peers {
		members = append(members, p.Container)
	}
	var disconnectErrs []error
	for _, m := range members {
		err := e.engine.call(ctx, http.MethodPost, "/networks/"+ref+"/disconnect", nil,
			networkDisconnect{Container: m, Force: true}, nil)
		if err != nil {
			// Usually "not connected". It matters only if removal fails.
			disconnectErrs = append(disconnectErrs, err)
		}
	}
	err = e.engine.call(ctx, http.MethodDelete, "/networks/"+ref, nil, nil, nil)
	if err != nil && !hasStatus(err, http.StatusNotFound) {
		return errors.Join(append([]error{fmt.Errorf("local-docker: remove cell network: %w", err)}, disconnectErrs...)...)
	}
	return nil
}

// List implements executor.Executor. It includes Cells left incomplete by an
// interrupted Provision, including a network without a container.
func (e *Executor) List(ctx context.Context) ([]executor.CellInfo, error) {
	filters, err := json.Marshal(map[string][]string{
		"label": {labelManaged + "=true", labelHive + "=" + e.cfg.HiveName},
	})
	if err != nil {
		return nil, err
	}
	// Containers are listed first: a Cell being provisioned meanwhile then
	// shows up as incomplete at worst.
	var containers []containerSummary
	query := url.Values{"all": {"true"}, "filters": {string(filters)}}
	if err := e.engine.call(ctx, http.MethodGet, "/containers/json", query, nil, &containers); err != nil {
		return nil, fmt.Errorf("local-docker: list cells: %w", err)
	}
	var networks []networkInfo
	if err := e.engine.call(ctx, http.MethodGet, "/networks", url.Values{"filters": {string(filters)}}, nil, &networks); err != nil {
		return nil, fmt.Errorf("local-docker: list cell networks: %w", err)
	}

	cells := map[string]executor.CellInfo{}
	for _, c := range containers {
		if !e.owns(c.Labels) || len(c.Names) == 0 {
			continue
		}
		ref := strings.TrimPrefix(c.Names[0], "/")
		if !refPattern.MatchString(ref) {
			continue
		}
		info, err := e.container(ctx, ref)
		if errors.Is(err, executor.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		cells[ref] = executor.CellInfo{Handle: executor.CellHandle{Ref: ref}, ID: cellID(c.Labels), Status: status(info)}
	}
	for _, n := range networks {
		if _, seen := cells[n.Name]; seen || !e.owns(n.Labels) || !refPattern.MatchString(n.Name) {
			continue
		}
		cells[n.Name] = executor.CellInfo{
			Handle: executor.CellHandle{Ref: n.Name}, ID: cellID(n.Labels),
			Status: executor.CellStatus{State: executor.StateIncomplete},
		}
	}
	out := make([]executor.CellInfo, 0, len(cells))
	for _, c := range cells {
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b executor.CellInfo) int { return strings.Compare(a.Handle.Ref, b.Handle.Ref) })
	return out, nil
}

// redact removes environment values from an error, in case the engine echoed
// part of a request back. errors.Is still matches the original.
func redact(err error, env map[string]string) error {
	msg := err.Error()
	clean := msg
	for _, v := range env {
		if len(v) >= 8 {
			clean = strings.ReplaceAll(clean, v, "[redacted]")
		}
	}
	if clean == msg {
		return err
	}
	return &redactedError{msg: clean, err: err}
}

// redactedError deliberately has no Unwrap, which would hand out the original
// message.
type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string        { return e.msg }
func (e *redactedError) Is(target error) bool { return errors.Is(e.err, target) }

func orDefault(v, def int64) int64 {
	if v == 0 {
		return def
	}
	return v
}
