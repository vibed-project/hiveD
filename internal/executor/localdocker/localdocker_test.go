package localdocker

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/vibed-project/hiveD/internal/executor"
)

// stubEngine answers just enough of the Engine API to check what Provision
// sends and how it reacts to an engine that misbehaves. Behaviour against
// real engines is covered by engine_test.go.
type stubEngine struct {
	mu       sync.Mutex
	version  string
	podman   bool
	gateway  func(network string) string // gateway reported for a network
	volumes  bool
	startErr string
	// ignoreBridgeName makes the stub Podman assign its own interface name.
	ignoreBridgeName bool

	networks   map[string]networkCreate
	containers map[string]containerCreate
	connected  []networkConnect
}

func newStub() *stubEngine {
	return &stubEngine{
		version: "28.0.0", gateway: func(string) string { return "" },
		networks: map[string]networkCreate{}, containers: map[string]containerCreate{},
	}
}

func (s *stubEngine) serve(t *testing.T) string {
	t.Helper()
	// Unix socket paths are length limited, so avoid t.TempDir.
	dir, err := os.MkdirTemp("", "ee")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, status int, body any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	fail := func(w http.ResponseWriter, status int, msg string) {
		reply(w, status, map[string]string{"message": msg})
	}
	handle := func(pattern string, f http.HandlerFunc) {
		method, path, _ := strings.Cut(pattern, " ")
		mux.HandleFunc(method+" "+apiVersion+path, func(w http.ResponseWriter, r *http.Request) {
			s.mu.Lock()
			defer s.mu.Unlock()
			f(w, r)
		})
	}
	handle("GET /version", func(w http.ResponseWriter, _ *http.Request) {
		name := "Engine"
		if s.podman {
			name = "Podman Engine"
		}
		reply(w, 200, map[string]any{"Version": s.version, "Components": []map[string]string{{"Name": name}}})
	})
	handle("POST /networks/create", func(w http.ResponseWriter, r *http.Request) {
		var n networkCreate
		_ = json.NewDecoder(r.Body).Decode(&n)
		s.networks[n.Name] = n
		reply(w, 201, map[string]string{})
	})
	handle("GET /networks/{name}", func(w http.ResponseWriter, r *http.Request) {
		n, ok := s.networks[r.PathValue("name")]
		if !ok {
			fail(w, 404, "no such network")
			return
		}
		reply(w, 200, map[string]any{
			"Name": n.Name, "Internal": n.Internal, "Labels": n.Labels,
			"IPAM": map[string]any{"Config": []map[string]string{{"Subnet": "10.0.0.0/24", "Gateway": s.gateway(n.Name)}}},
		})
	})
	mux.HandleFunc("GET "+libpodVersion+"/libpod/networks/{name}/json", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		name := s.networks[r.PathValue("name")].Options[bridgeNameOption]
		if s.ignoreBridgeName || name == "" {
			name = "podman4"
		}
		reply(w, 200, libpodNetworkInfo{NetworkInterface: name})
	})
	handle("DELETE /networks/{name}", func(w http.ResponseWriter, r *http.Request) {
		delete(s.networks, r.PathValue("name"))
		w.WriteHeader(204)
	})
	handle("POST /networks/{name}/connect", func(w http.ResponseWriter, r *http.Request) {
		var c networkConnect
		_ = json.NewDecoder(r.Body).Decode(&c)
		s.connected = append(s.connected, c)
		w.WriteHeader(200)
	})
	handle("POST /networks/{name}/disconnect", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
	handle("GET /images/{name...}", func(w http.ResponseWriter, _ *http.Request) {
		cfg := map[string]any{}
		if s.volumes {
			cfg["Volumes"] = map[string]any{"/data": map[string]any{}}
		}
		reply(w, 200, map[string]any{"Id": "sha256:abc", "Config": cfg})
	})
	handle("POST /containers/create", func(w http.ResponseWriter, r *http.Request) {
		var c containerCreate
		_ = json.NewDecoder(r.Body).Decode(&c)
		s.containers[r.URL.Query().Get("name")] = c
		reply(w, 201, map[string]string{})
	})
	handle("GET /containers/{name}/json", func(w http.ResponseWriter, r *http.Request) {
		c, ok := s.containers[r.PathValue("name")]
		if !ok {
			fail(w, 404, "no such container")
			return
		}
		reply(w, 200, map[string]any{"State": map[string]any{"Status": "created"}, "Config": map[string]any{"Labels": c.Labels}})
	})
	handle("POST /containers/{name}/start", func(w http.ResponseWriter, _ *http.Request) {
		if s.startErr != "" {
			fail(w, 500, s.startErr)
			return
		}
		w.WriteHeader(204)
	})
	handle("DELETE /containers/{name}", func(w http.ResponseWriter, r *http.Request) {
		delete(s.containers, r.PathValue("name"))
		w.WriteHeader(204)
	})
	srv := &httptest.Server{Listener: l, Config: &http.Server{Handler: mux}} //nolint:gosec // test server
	srv.Start()
	t.Cleanup(srv.Close)
	return socket
}

func (s *stubEngine) counts() (networks, containers int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.networks), len(s.containers)
}

func testSpec() executor.CellSpec {
	return executor.CellSpec{
		ID:    executor.CellID{Colony: "acme", Run: "run", RunUID: "uid", Attempt: 1},
		Image: "registry.example/drone:1",
		Env:   map[string]string{"B": "2", "A": "super-secret-token"},
	}
}

func TestNewFailsClosed(t *testing.T) {
	cases := map[string]struct {
		setup    func(*stubEngine)
		isolated bool
	}{
		"docker 28":             {func(*stubEngine) {}, true},
		"docker 29":             {func(s *stubEngine) { s.version = "29.8.2" }, true},
		"old docker":            {func(s *stubEngine) { s.version = "27.5.1" }, false},
		"unreadable version":    {func(s *stubEngine) { s.version = "dev" }, false},
		"podman":                {func(s *stubEngine) { s.podman = true; s.version = "99.0" }, false},
		"host keeps an address": {func(s *stubEngine) { s.gateway = func(string) string { return "10.0.0.1" } }, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			stub := newStub()
			tc.setup(stub)
			socket := stub.serve(t)
			ctx := context.Background()

			ex, err := New(ctx, Config{Socket: socket, HiveName: "h"})
			if tc.isolated {
				if err != nil {
					t.Fatalf("New: %v", err)
				}
			} else {
				if !errors.Is(err, ErrHostReachable) {
					t.Fatalf("New = %v, want ErrHostReachable", err)
				}
				ex, err = New(ctx, Config{Socket: socket, HiveName: "h", AllowHostAccess: true})
				if err != nil {
					t.Fatalf("New with opt-in: %v", err)
				}
			}
			want := executor.IsolationHostReachable
			if tc.isolated {
				want = executor.IsolationControlPlaneOnly
			}
			if caps, _ := ex.Capabilities(ctx); caps.Isolation != want {
				t.Errorf("isolation = %q, want %q", caps.Isolation, want)
			}
			if n, _ := stub.counts(); n != 0 {
				t.Errorf("%d probe networks left behind", n)
			}
		})
	}
}

func TestProvisionRequest(t *testing.T) {
	stub := newStub()
	ex, err := New(context.Background(), Config{
		Socket: stub.serve(t), HiveName: "h", Peers: []Peer{{Container: "keeper-1", Alias: "keeper"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	h, err := ex.Provision(context.Background(), testSpec())
	if err != nil {
		t.Fatal(err)
	}

	n := stub.networks[h.Ref]
	if !n.Internal || n.EnableIPv6 || n.Options[gatewayModeOption] != "isolated" || n.Labels[labelHive] != "h" {
		t.Errorf("network = %+v", n)
	}
	if len(stub.connected) != 1 || stub.connected[0].Container != "keeper-1" ||
		!slices.Equal(stub.connected[0].EndpointConfig.Aliases, []string{"keeper"}) {
		t.Errorf("connected = %+v", stub.connected)
	}

	c := stub.containers[h.Ref]
	hc := c.HostConfig
	checks := map[string]bool{
		"unprivileged user":   c.User == cellUser,
		"not privileged":      !hc.Privileged,
		"read-only root":      hc.ReadonlyRootfs,
		"all caps dropped":    slices.Equal(hc.CapDrop, []string{"ALL"}),
		"no new privileges":   slices.Equal(hc.SecurityOpt, []string{"no-new-privileges"}),
		"only its network":    hc.NetworkMode == h.Ref && len(c.NetworkingConfig.EndpointsConfig) == 1,
		"memory limit":        hc.Memory == DefaultMemoryBytes && hc.MemorySwap == hc.Memory,
		"cpu limit":           hc.NanoCpus == DefaultMilliCPU*1_000_000,
		"pid limit":           hc.PidsLimit == DefaultPIDs,
		"no restart":          hc.RestartPolicy.Name == "no",
		"private ipc":         hc.IpcMode == "private",
		"bounded logs":        hc.LogConfig != nil && hc.LogConfig.Config["max-size"] != "",
		"no healthcheck":      slices.Equal(c.Healthcheck.Test, []string{"NONE"}),
		"image pinned by id":  c.Image == "sha256:abc",
		"env sorted and same": slices.Equal(c.Env, []string{"A=super-secret-token", "B=2"}),
	}
	for name, ok := range checks {
		if !ok {
			t.Errorf("%s: not satisfied by %+v", name, c)
		}
	}
}

func TestPodmanCellNetworksGetTheirOwnBridge(t *testing.T) {
	for name, ignored := range map[string]bool{"honoured": false, "ignored by the engine": true} {
		t.Run(name, func(t *testing.T) {
			stub := newStub()
			stub.podman, stub.ignoreBridgeName = true, ignored
			ex, err := New(context.Background(), Config{
				Socket: stub.serve(t), HiveName: "h", AllowHostAccess: true,
				Peers: []Peer{{Container: "keeper-1", Alias: "keeper"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			h, err := ex.Provision(context.Background(), testSpec())
			if ignored {
				if err == nil {
					t.Fatal("provisioned on a shared bridge name")
				}
				// Nothing may join first: that is what does the damage.
				if n, c := stub.counts(); n != 0 || c != 0 || len(stub.connected) != 0 {
					t.Fatalf("networks %d, containers %d, connections %d", n, c, len(stub.connected))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			bridge := stub.networks[h.Ref].Options[bridgeNameOption]
			if len(bridge) != maxInterfaceName || !strings.HasPrefix(bridge, bridgePrefix) {
				t.Errorf("bridge name = %q", bridge)
			}
			other := testSpec()
			other.ID.Attempt++
			h2, err := ex.Provision(context.Background(), other)
			if err != nil {
				t.Fatal(err)
			}
			if stub.networks[h2.Ref].Options[bridgeNameOption] == bridge {
				t.Error("two cells share a bridge name")
			}
		})
	}
}

func TestProvisionCleansUp(t *testing.T) {
	cases := map[string]struct {
		setup func(*stubEngine)
		want  error
	}{
		// The probe passes and only the Cell's own network has a gateway.
		"cell network exposes the host": {func(s *stubEngine) {
			s.gateway = func(name string) string {
				if strings.HasPrefix(name, refPrefix) {
					return "10.0.0.1"
				}
				return ""
			}
		}, ErrHostReachable},
		"image declares a volume": {func(s *stubEngine) { s.volumes = true }, executor.ErrUnsupported},
		"engine echoes a secret":  {func(s *stubEngine) { s.startErr = "bad env A=super-secret-token" }, nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			stub := newStub()
			tc.setup(stub)
			ex, err := New(context.Background(), Config{Socket: stub.serve(t), HiveName: "h"})
			if err != nil {
				t.Fatal(err)
			}
			_, err = ex.Provision(context.Background(), testSpec())
			if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("Provision = %v, want %v", err, tc.want)
			}
			if strings.Contains(err.Error(), "super-secret-token") {
				t.Errorf("error leaks an environment value: %v", err)
			}
			if n, c := stub.counts(); n != 0 || c != 0 {
				t.Errorf("left behind %d networks and %d containers", n, c)
			}
		})
	}
}

func TestNewRejectsBadConfig(t *testing.T) {
	for name, cfg := range map[string]Config{
		"no hive":         {},
		"bad hive":        {HiveName: "a b"},
		"bad peer":        {HiveName: "h", Peers: []Peer{{Container: "../x", Alias: "keeper"}}},
		"missing alias":   {HiveName: "h", Peers: []Peer{{Container: "x"}}},
		"duplicate alias": {HiveName: "h", Peers: []Peer{{Container: "a", Alias: "k"}, {Container: "b", Alias: "k"}}},
		"negative":        {HiveName: "h", ScratchBytes: -1},
	} {
		if _, err := New(context.Background(), cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestDemux(t *testing.T) {
	frame := func(stream byte, s string) []byte {
		h := make([]byte, 8)
		h[0] = stream
		binary.BigEndian.PutUint32(h[4:], uint32(len(s)))
		return append(h, s...)
	}
	read := func(b []byte) (string, error) {
		out, err := io.ReadAll(&demux{src: io.NopCloser(bytes.NewReader(b))})
		return string(out), err
	}
	got, err := read(slices.Concat(frame(1, "out "), frame(2, "err "), frame(1, ""), frame(1, "end")))
	if err != nil || got != "out err end" {
		t.Fatalf("got %q, %v", got, err)
	}
	for name, b := range map[string][]byte{
		"cut header":  frame(1, "abc")[:5],
		"cut payload": frame(1, "abc")[:10],
		"not framed":  []byte("plain text log line"),
	} {
		if _, err := read(b); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
