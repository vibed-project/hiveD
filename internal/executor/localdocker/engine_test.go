//go:build engine

// These tests run real containers. They need an engine socket and, for the
// outbound control checks, internet access:
//
//	HIVED_TEST_ENGINE_SOCKET  socket path (default /var/run/docker.sock)
//	HIVED_REQUIRE_ENGINE=1    fail instead of skipping without an engine
package localdocker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vibed-project/hiveD/internal/executor"
	"github.com/vibed-project/hiveD/internal/executor/executortest"
)

const (
	testImageRepo = "docker.io/library/busybox"
	testImageTag  = "1.37"
	testImage     = testImageRepo + ":" + testImageTag
)

type rig struct {
	ctx    context.Context
	socket string
	hive   string
	engine *engine
	podman bool
	n      atomic.Int32
}

func newRig(t *testing.T) *rig {
	t.Helper()
	socket := os.Getenv("HIVED_TEST_ENGINE_SOCKET")
	if socket == "" {
		socket = DefaultSocket
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	t.Cleanup(cancel)
	r := &rig{ctx: ctx, socket: socket, hive: "test-" + randomHex(t), engine: newEngine(socket)}
	var v versionInfo
	if err := r.engine.call(ctx, http.MethodGet, "/version", nil, nil, &v); err != nil {
		if os.Getenv("HIVED_REQUIRE_ENGINE") == "1" {
			t.Fatalf("no engine at %s: %v", socket, err)
		}
		t.Skipf("no engine at %s: %v", socket, err)
	}
	for _, c := range v.Components {
		r.podman = r.podman || strings.Contains(strings.ToLower(c.Name), "podman")
	}
	t.Logf("engine version %s, podman=%v", v.Version, r.podman)
	// Reading the stream to its end waits for the pull.
	query := url.Values{"fromImage": {testImageRepo}, "tag": {testImageTag}}
	if err := r.engine.call(ctx, http.MethodPost, "/images/create", query, nil, nil); err != nil {
		t.Fatalf("pull %s: %v", testImage, err)
	}
	return r
}

func randomHex(t *testing.T) string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b[:])
}

// helper starts an ordinary, unhardened container used as a peer, a target or
// a control. It is removed when the test ends.
func (r *rig) helper(t *testing.T, name, networkMode, script string) string {
	t.Helper()
	name = "hived-" + r.hive + "-" + name
	body := map[string]any{
		"Image": testImage, "Cmd": []string{"sh", "-c", script},
		"HostConfig": map[string]any{"NetworkMode": networkMode},
	}
	if err := r.engine.call(r.ctx, http.MethodPost, "/containers/create", url.Values{"name": {name}}, body, nil); err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	t.Cleanup(func() {
		err := r.engine.call(context.Background(), http.MethodDelete, "/containers/"+name, url.Values{"force": {"true"}}, nil, nil)
		if err != nil && !hasStatus(err, http.StatusNotFound) {
			t.Errorf("remove %s: %v", name, err)
		}
	})
	if err := r.engine.call(r.ctx, http.MethodPost, "/containers/"+name+"/start", nil, nil, nil); err != nil {
		t.Fatalf("start %s: %v", name, err)
	}
	return name
}

type helperAddr struct{ IP, Gateway string }

func (r *rig) addresses(t *testing.T, container string) map[string]helperAddr {
	t.Helper()
	var info struct {
		NetworkSettings struct {
			Networks map[string]struct {
				IPAddress string
				Gateway   string
			}
		}
	}
	if err := r.engine.call(r.ctx, http.MethodGet, "/containers/"+container+"/json", nil, nil, &info); err != nil {
		t.Fatal(err)
	}
	out := map[string]helperAddr{}
	for name, n := range info.NetworkSettings.Networks {
		out[name] = helperAddr{n.IPAddress, n.Gateway}
	}
	return out
}

// newExecutor builds an Executor for this rig and removes its Cells, then
// checks that nothing is left, when the test ends.
func (r *rig) newExecutor(t *testing.T, peers ...Peer) *Executor {
	t.Helper()
	ex, err := New(r.ctx, Config{Socket: r.socket, HiveName: r.hive, Peers: peers, AllowHostAccess: r.podman})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		cells, err := ex.List(context.Background())
		if err != nil {
			t.Errorf("List: %v", err)
			return
		}
		for _, c := range cells {
			t.Errorf("cell left behind: %+v", c)
			_ = ex.Destroy(context.Background(), c.Handle)
		}
	})
	return ex
}

func (r *rig) id() executor.CellID {
	n := r.n.Add(1)
	return executor.CellID{Colony: "acme", Run: fmt.Sprintf("run-%d", n), RunUID: fmt.Sprintf("%s-%d", r.hive, n), Attempt: 1}
}

func shellSpec(id executor.CellID, script string, env map[string]string) executor.CellSpec {
	return executor.CellSpec{ID: id, Image: testImage, Command: []string{"sh", "-c", script}, Env: env}
}

// runCell runs a script in a Cell to completion and returns its log.
func (r *rig) runCell(t *testing.T, ex *Executor, spec executor.CellSpec) string {
	t.Helper()
	h, err := ex.Provision(r.ctx, spec)
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	defer func() {
		if err := ex.Destroy(context.Background(), h); err != nil {
			t.Errorf("Destroy: %v", err)
		}
	}()
	rc, err := ex.Logs(r.ctx, h, executor.LogOptions{Follow: true})
	if err != nil {
		t.Fatalf("Logs: %v", err)
	}
	defer rc.Close()
	out, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read logs: %v", err)
	}
	return string(out)
}

func results(log string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(log, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			out[k] = v
		}
	}
	return out
}

func want(t *testing.T, got map[string]string, key, value string) {
	t.Helper()
	if v, ok := got[key]; !ok || v != value {
		t.Errorf("%s = %q (present %v), want %q", key, v, ok, value)
	}
}

func TestEngineContract(t *testing.T) {
	r := newRig(t)
	ex := r.newExecutor(t)
	executortest.Run(t, executortest.Harness{
		Executor: ex,
		NewID:    r.id,
		Spec: func(id executor.CellID, b executortest.Behaviour) executor.CellSpec {
			// The trap is set before printing, so a test that has seen the
			// output can signal the Cell.
			script := `trap 'exit 0' TERM; echo "$PRINT"; while :; do sleep 1 & wait $!; done`
			if b.Exit != nil {
				script = fmt.Sprintf(`echo "$PRINT"; exit %d`, *b.Exit)
			}
			return shellSpec(id, script, map[string]string{"PRINT": b.Print})
		},
	})
}

func TestEngineHostAccessNeedsOptIn(t *testing.T) {
	r := newRig(t)
	ex, err := New(r.ctx, Config{Socket: r.socket, HiveName: r.hive})
	if r.podman {
		if !errors.Is(err, ErrHostReachable) {
			t.Fatalf("New on Podman without opt-in = %v, want ErrHostReachable", err)
		}
		return
	}
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if caps, _ := ex.Capabilities(r.ctx); caps.Isolation != executor.IsolationControlPlaneOnly {
		t.Fatalf("isolation = %q", caps.Isolation)
	}
}

func TestEngineCellIsHardened(t *testing.T) {
	r := newRig(t)
	ex := r.newExecutor(t)
	const script = `
echo uid=$(id -u)
echo gid=$(id -g)
for f in CapInh CapPrm CapEff CapBnd CapAmb NoNewPrivs Seccomp; do echo $f=$(awk -v k="$f:" '$1==k{print $2}' /proc/self/status); done
# The mount flag, not a write attempt: the unprivileged user cannot write to /
# even on a writable filesystem.
echo rootfs=$(awk '$2=="/"{split($4,o,","); print o[1]}' /proc/mounts | tail -1)
if echo x > /tmp/probe; then echo scratch=writable; else echo scratch=readonly; fi
cp /bin/busybox /tmp/true; if /tmp/true 2>/dev/null; then echo scratch_exec=allowed; else echo scratch_exec=denied; fi
echo memory=$(cat /sys/fs/cgroup/memory.max)
echo swap=$(cat /sys/fs/cgroup/memory.swap.max)
echo pids=$(cat /sys/fs/cgroup/pids.max)
echo cpu=$(cat /sys/fs/cgroup/cpu.max | tr ' ' '/')
echo scratch_kb=$(df -k /tmp | awk 'NR==2{print $2}')
s=none; for p in /var/run/docker.sock /run/docker.sock /run/podman/podman.sock; do [ -e $p ] && s=$p; done; echo engine_socket=$s
echo env_names=$(env | cut -d= -f1 | grep -vxE 'HOME|HOSTNAME|PATH|PWD|SHLVL|TERM|container' | sort | tr '\n' ',')
`
	spec := shellSpec(r.id(), script, map[string]string{"HIVED_RUN_ID": "r1"})
	spec.Resources = executor.Resources{MilliCPU: 500, MemoryBytes: 128 << 20, PIDs: 64}
	got := results(r.runCell(t, ex, spec))

	want(t, got, "uid", "65532")
	want(t, got, "gid", "65532")
	for _, f := range []string{"CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb"} {
		want(t, got, f, "0000000000000000")
	}
	want(t, got, "NoNewPrivs", "1")
	want(t, got, "Seccomp", "2") // filtered
	want(t, got, "rootfs", "ro")
	want(t, got, "scratch", "writable")
	want(t, got, "scratch_exec", "denied")
	want(t, got, "memory", fmt.Sprint(128<<20))
	want(t, got, "swap", "0")
	want(t, got, "pids", "64")
	want(t, got, "cpu", "50000/100000")
	want(t, got, "scratch_kb", fmt.Sprint(DefaultScratchBytes>>10))
	want(t, got, "engine_socket", "none")
	// Nothing but what the spec asked for, in particular no proxy settings
	// copied from the engine host.
	want(t, got, "env_names", "HIVED_RUN_ID,")
}

// TestEngineNetworkIsolation checks from inside a Cell what it can reach.
// Every "blocked" result has a control showing the target is up.
func TestEngineNetworkIsolation(t *testing.T) {
	r := newRig(t)
	const hostPort = "18765"
	serve := func(port string) string {
		return "mkdir -p /srv && echo ok > /srv/index.html && exec httpd -f -p " + port + " -h /srv"
	}
	defaultNet := "bridge"
	if r.podman {
		defaultNet = "podman"
	}
	// The peer sits on a user-defined network, as a compose service does.
	egress := r.userNetwork(t, "egress")
	peer := r.helper(t, "peer", egress, serve("8000"))
	other := r.helper(t, "other", defaultNet, serve("8000"))
	r.helper(t, "hostsvc", "host", serve(hostPort))
	ex := r.newExecutor(t, Peer{Container: peer, Alias: "keeper"})

	sibling, err := ex.Provision(r.ctx, shellSpec(r.id(), `mkdir -p /tmp/w && echo ok > /tmp/w/index.html && exec httpd -f -p 8000 -h /tmp/w`, nil))
	if err != nil {
		t.Fatalf("Provision sibling: %v", err)
	}
	t.Cleanup(func() {
		if err := ex.Destroy(context.Background(), sibling); err != nil {
			t.Errorf("Destroy sibling: %v", err)
		}
	})
	siblingIP := r.addresses(t, sibling.Ref)[sibling.Ref].IP
	otherIP := r.addresses(t, other)[defaultNet].IP
	if siblingIP == "" || otherIP == "" {
		t.Fatalf("missing target addresses: sibling %q, other %q", siblingIP, otherIP)
	}

	// Controls: each target answers from somewhere that is allowed to reach it.
	r.control(t, "host", "wget -qO- -T5 http://127.0.0.1:"+hostPort+"/")
	r.control(t, defaultNet, "wget -qO- -T5 http://"+otherIP+":8000/")
	r.control(t, defaultNet, "nc -w5 1.1.1.1 80 </dev/null")
	r.control(t, defaultNet, "nslookup -type=a example.com")
	r.control(t, "container:"+sibling.Ref, "wget -qO- -T5 http://127.0.0.1:8000/")

	// Joining Cell networks must not cost a peer its own way out: the Keeper
	// has to keep resolving and reaching model providers.
	peerChecks := func(when string) {
		t.Helper()
		t.Logf("peer egress %s", when)
		r.control(t, "container:"+peer, "nc -w5 1.1.1.1 80 </dev/null")
		r.control(t, "container:"+peer, "for i in 1 2 3 4 5 6; do nslookup -type=a example.com || exit 1; done")
		r.control(t, "container:"+peer, "wget -qO /dev/null -T10 http://example.com/")
	}
	peerChecks("while joined to a cell network")

	const script = `
reach() { if wget -qO- -T3 "$1" >/dev/null 2>&1; then echo reachable; else echo blocked; fi; }
echo peer=$(reach http://keeper:8000/)
echo internet=$(if nc -w5 1.1.1.1 80 </dev/null >/dev/null 2>&1; then echo reachable; else echo blocked; fi)
echo http=$(reach http://example.com/)
echo dns=$(if nslookup -type=a example.com >/dev/null 2>&1; then echo reachable; else echo blocked; fi)
echo sibling=$(reach http://$SIBLING:8000/)
echo other=$(reach http://$OTHER:8000/)
echo default_route=$(ip route | grep -c '^default')
# Try the host's service on every address of the Cell's own subnet, which is
# where a bridge gateway would be.
ip=$(ip -4 -o addr show eth0 | awk '{print $4}' | cut -d/ -f1); base=${ip%.*}
i=1; while [ $i -le 254 ]; do
  ( wget -qO- -T3 http://$base.$i:$HOSTPORT/ >/dev/null 2>&1 && echo "$base.$i" >> /tmp/hits ) &
  i=$((i+1)); [ $((i % 40)) -eq 0 ] && wait
done; wait
echo host_hits=$(cat /tmp/hits 2>/dev/null | wc -l)
echo ipv6_addresses=$(ip -6 -o addr show eth0 2>/dev/null | wc -l)
`
	spec := shellSpec(r.id(), script, map[string]string{"SIBLING": siblingIP, "OTHER": otherIP, "HOSTPORT": hostPort})
	got := results(r.runCell(t, ex, spec))

	want(t, got, "peer", "reachable")
	for _, k := range []string{"internet", "http", "dns", "sibling", "other"} {
		want(t, got, k, "blocked")
	}
	want(t, got, "default_route", "0")
	if r.podman {
		// The documented gap that AllowHostAccess accepts. If this starts
		// failing, Podman can be isolated and the opt-in should be revisited.
		want(t, got, "host_hits", "1")
		return
	}
	want(t, got, "host_hits", "0")
	want(t, got, "ipv6_addresses", "0")
}

func (r *rig) logs(t *testing.T, container string) string {
	t.Helper()
	resp, err := r.engine.open(r.ctx, http.MethodGet, "/containers/"+container+"/logs", url.Values{"stdout": {"1"}, "stderr": {"1"}}, nil)
	if err != nil {
		return err.Error()
	}
	logs := &demux{src: resp.Body}
	defer logs.Close()
	b, err := io.ReadAll(logs)
	if err != nil {
		return string(b) + err.Error()
	}
	return string(b)
}

// userNetwork creates an ordinary network, removed when the test ends. Call it
// before starting the containers that use it.
func (r *rig) userNetwork(t *testing.T, name string) string {
	t.Helper()
	name = "hived-" + r.hive + "-" + name
	if err := r.engine.call(r.ctx, http.MethodPost, "/networks/create", nil, networkCreate{Name: name, Driver: "bridge"}, nil); err != nil {
		t.Fatalf("create network %s: %v", name, err)
	}
	t.Cleanup(func() {
		if err := r.engine.call(context.Background(), http.MethodDelete, "/networks/"+name, nil, nil, nil); err != nil {
			t.Errorf("remove network %s: %v", name, err)
		}
	})
	return name
}

// control runs a command in an unhardened container and requires success.
func (r *rig) control(t *testing.T, networkMode, command string) {
	t.Helper()
	// The routes and resolver are printed first, to explain a failure.
	script := "sleep 1; ip route; grep nameserver /etc/resolv.conf; echo ---; " + command
	name := r.helper(t, fmt.Sprintf("control-%d", r.n.Add(1)), networkMode, script)
	var res struct{ StatusCode int }
	if err := r.engine.call(r.ctx, http.MethodPost, "/containers/"+name+"/wait", nil, nil, &res); err != nil {
		t.Fatalf("wait for control: %v", err)
	}
	if res.StatusCode != 0 {
		t.Fatalf("control %q on %s failed with %d, so a blocked result would prove nothing:\n%s",
			command, networkMode, res.StatusCode, r.logs(t, name))
	}
}

func TestEngineLeftoversAndCleanup(t *testing.T) {
	r := newRig(t)
	defaultNet := "bridge"
	if r.podman {
		defaultNet = "podman"
	}
	peer := r.helper(t, "peer", defaultNet, "sleep 600")
	ex := r.newExecutor(t, Peer{Container: peer, Alias: "keeper"})
	spec := shellSpec(r.id(), "sleep 600", nil)
	ref := ex.cellRef(spec.ID)

	t.Run("missing image creates nothing", func(t *testing.T) {
		missing := shellSpec(r.id(), "true", nil)
		missing.Image = "docker.io/library/hived-no-such-image:0"
		if _, err := ex.Provision(r.ctx, missing); err == nil || !strings.Contains(err.Error(), "not present") {
			t.Fatalf("err = %v", err)
		}
		if _, err := ex.Status(r.ctx, executor.CellHandle{Ref: ex.cellRef(missing.ID)}); !errors.Is(err, executor.ErrNotFound) {
			t.Fatalf("Status = %v, want ErrNotFound", err)
		}
	})

	t.Run("failed start leaves nothing", func(t *testing.T) {
		bad := shellSpec(r.id(), "true", nil)
		bad.Command = []string{"/no/such/binary"}
		if _, err := ex.Provision(r.ctx, bad); err == nil {
			t.Fatal("Provision of a missing binary succeeded")
		}
		if _, err := ex.Status(r.ctx, executor.CellHandle{Ref: ex.cellRef(bad.ID)}); !errors.Is(err, executor.ErrNotFound) {
			t.Fatalf("Status = %v, want ErrNotFound", err)
		}
	})

	t.Run("orphan network is listed and replaced", func(t *testing.T) {
		// As after a crash between creating the network and the container.
		if err := ex.engine.call(r.ctx, http.MethodPost, "/networks/create", nil, ex.networkSpec(ref, ex.labels(spec.ID), ex.isolated), nil); err != nil {
			t.Fatal(err)
		}
		cells, err := ex.List(r.ctx)
		if err != nil || len(cells) != 1 || cells[0].Status.State != executor.StateIncomplete || cells[0].ID != spec.ID {
			t.Fatalf("List = %+v, %v", cells, err)
		}
		h, err := ex.Provision(r.ctx, spec)
		if err != nil {
			t.Fatalf("Provision over a leftover: %v", err)
		}
		if _, ok := r.addresses(t, peer)[h.Ref]; !ok {
			t.Fatal("peer is not connected to the cell network")
		}
		// A second Executor, as after a Keeper restart, finds the Cell.
		again := r.newExecutorNoLeakCheck(t, Peer{Container: peer, Alias: "keeper"})
		if _, err := again.Provision(r.ctx, spec); !errors.Is(err, executor.ErrAlreadyExists) {
			t.Fatalf("Provision after restart = %v, want ErrAlreadyExists", err)
		}
		if err := again.Destroy(r.ctx, h); err != nil {
			t.Fatalf("Destroy: %v", err)
		}
		if _, ok := r.addresses(t, peer)[h.Ref]; ok {
			t.Fatal("peer still refers to the removed network")
		}
	})

	t.Run("a stopped peer can start again", func(t *testing.T) {
		h, err := ex.Provision(r.ctx, shellSpec(r.id(), "sleep 600", nil))
		if err != nil {
			t.Fatalf("Provision: %v", err)
		}
		if err := r.engine.call(r.ctx, http.MethodPost, "/containers/"+peer+"/kill", nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		if err := ex.Destroy(r.ctx, h); err != nil {
			t.Fatalf("Destroy with a stopped peer: %v", err)
		}
		if err := r.engine.call(r.ctx, http.MethodPost, "/containers/"+peer+"/start", nil, nil, nil); err != nil {
			t.Fatalf("peer cannot start after its cell was destroyed: %v", err)
		}
	})

	t.Run("another hive's cells are invisible", func(t *testing.T) {
		h, err := ex.Provision(r.ctx, shellSpec(r.id(), "sleep 600", nil))
		if err != nil {
			t.Fatalf("Provision: %v", err)
		}
		defer func() {
			if err := ex.Destroy(context.Background(), h); err != nil {
				t.Errorf("Destroy: %v", err)
			}
		}()
		stranger, err := New(r.ctx, Config{Socket: r.socket, HiveName: r.hive + "-other", AllowHostAccess: r.podman})
		if err != nil {
			t.Fatal(err)
		}
		if cells, err := stranger.List(r.ctx); err != nil || len(cells) != 0 {
			t.Fatalf("stranger List = %+v, %v", cells, err)
		}
		if err := stranger.Destroy(r.ctx, h); err == nil {
			t.Fatal("another hive destroyed the cell")
		}
		if err := stranger.Signal(r.ctx, h, executor.SignalKill); err == nil {
			t.Fatal("another hive signalled the cell")
		}
		if st, err := ex.Status(r.ctx, h); err != nil || st.State != executor.StateRunning {
			t.Fatalf("cell after the stranger's calls: %+v, %v", st, err)
		}
	})

	t.Run("later networks keep their way out", func(t *testing.T) {
		// Regression: on Podman, a removed internal network could leave the
		// next ordinary network with its bridge name without outbound access.
		for range 3 {
			h, err := ex.Provision(r.ctx, shellSpec(r.id(), "sleep 600", nil))
			if err != nil {
				t.Fatalf("Provision: %v", err)
			}
			if err := ex.Destroy(r.ctx, h); err != nil {
				t.Fatalf("Destroy: %v", err)
			}
		}
		for i := range 3 {
			name := r.userNetwork(t, fmt.Sprintf("after-%d", i))
			r.control(t, name, "nc -w5 1.1.1.1 80 </dev/null")
		}
	})

	t.Run("image with a volume is refused", func(t *testing.T) {
		tag := "hived-test-volume-" + r.hive
		name := r.helper(t, "volume-src", "none", "true")
		query := url.Values{"container": {name}, "repo": {tag}, "tag": {"latest"}, "changes": {`VOLUME ["/data"]`}}
		if err := r.engine.call(r.ctx, http.MethodPost, "/commit", query, struct{}{}, nil); err != nil {
			t.Fatalf("commit: %v", err)
		}
		t.Cleanup(func() {
			if err := r.engine.call(context.Background(), http.MethodDelete, "/images/"+tag+":latest", nil, nil, nil); err != nil {
				t.Errorf("remove test image: %v", err)
			}
		})
		var info imageInfo
		if err := r.engine.call(r.ctx, http.MethodGet, "/images/"+tag+":latest/json", nil, nil, &info); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(info.Config.Volumes)
		if len(info.Config.Volumes) == 0 {
			t.Skipf("engine did not record the volume on commit: %s", raw)
		}
		s := shellSpec(r.id(), "true", nil)
		s.Image = tag + ":latest"
		if _, err := ex.Provision(r.ctx, s); !errors.Is(err, executor.ErrUnsupported) {
			t.Fatalf("err = %v, want ErrUnsupported", err)
		}
	})
}

func (r *rig) newExecutorNoLeakCheck(t *testing.T, peers ...Peer) *Executor {
	t.Helper()
	ex, err := New(r.ctx, Config{Socket: r.socket, HiveName: r.hive, Peers: peers, AllowHostAccess: r.podman})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return ex
}
