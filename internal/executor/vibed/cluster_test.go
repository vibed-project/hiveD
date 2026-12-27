//go:build vibedcluster

package vibed

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vibed-project/hiveD/internal/executor"
	"github.com/vibed-project/hiveD/internal/executor/executortest"
)

// clusterExecutor connects to the vibeD that scripts/vibed-cluster.sh starts,
// or skips. HIVED_TEST_VIBED_REQUIRE turns the skip into a failure.
//
//	HIVED_TEST_VIBED_URL      vibeD's API, such as http://localhost:18090
//	HIVED_TEST_VIBED_TOKEN    an API key of vibeD
//	HIVED_TEST_VIBED_IMAGE    an image vibeD allows, with sh, run as non-root
//	HIVED_TEST_VIBED_SERVICE  an in-cluster HTTP Service jobs may reach, as
//	                          namespace/service:port
func clusterExecutor(t *testing.T, services ...string) (*Executor, string) {
	t.Helper()
	url, token, image := os.Getenv("HIVED_TEST_VIBED_URL"), os.Getenv("HIVED_TEST_VIBED_TOKEN"), os.Getenv("HIVED_TEST_VIBED_IMAGE")
	if url == "" || token == "" || image == "" {
		if os.Getenv("HIVED_TEST_VIBED_REQUIRE") != "" {
			t.Fatal("HIVED_TEST_VIBED_URL, HIVED_TEST_VIBED_TOKEN and HIVED_TEST_VIBED_IMAGE are required")
		}
		t.Skip("no vibeD: set HIVED_TEST_VIBED_URL, HIVED_TEST_VIBED_TOKEN and HIVED_TEST_VIBED_IMAGE")
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	ex, err := New(context.Background(), Config{
		URL: url, Token: token, HiveName: "it-" + hex.EncodeToString(b),
		Services: services, StopGrace: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return ex, image
}

func shellSpec(id executor.CellID, image, script string, env map[string]string) executor.CellSpec {
	return executor.CellSpec{
		ID: id, Image: image, Command: []string{"sh", "-c", script}, Env: env,
		Resources: executor.Resources{MilliCPU: 100, MemoryBytes: 64 << 20},
	}
}

func TestClusterContract(t *testing.T) {
	ex, image := clusterExecutor(t)
	var n atomic.Int32
	executortest.Run(t, executortest.Harness{
		Executor: ex,
		NewID: func() executor.CellID {
			i := n.Add(1)
			return executor.CellID{Colony: "acme", Run: fmt.Sprintf("run-%d", i), RunUID: fmt.Sprintf("uid-%d", i), Attempt: 1}
		},
		Spec: func(id executor.CellID, b executortest.Behaviour) executor.CellSpec {
			// The trap is set before printing, so a test that has seen the
			// output can signal the Cell.
			script := `trap 'exit 0' TERM; echo "$PRINT"; while :; do sleep 1 & wait $!; done`
			if b.Exit != nil {
				script = fmt.Sprintf(`echo "$PRINT"; exit %d`, *b.Exit)
			}
			return shellSpec(id, image, script, map[string]string{"PRINT": b.Print})
		},
		Egress: true,
	})
}

// TestClusterCell checks what the contract cannot: the bootstrap token
// reaches the Cell, and the Cell reaches the allowed Service and its granted
// host (example.com, through vibeD's proxy), but not another host, the
// Kubernetes API or the internet directly (TCP connects, not HTTP). It needs
// the cluster to reach example.com.
func TestClusterCell(t *testing.T) {
	service := os.Getenv("HIVED_TEST_VIBED_SERVICE")
	if service == "" {
		t.Skip("set HIVED_TEST_VIBED_SERVICE to check a Cell's network")
	}
	ex, image := clusterExecutor(t, service)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	nsName, port, _ := strings.Cut(service, ":")
	ns, name, _ := strings.Cut(nsName, "/")
	allowed := fmt.Sprintf("http://%s.%s:%s/", name, ns, port)
	// kindnet applies a new NetworkPolicy about a second late: wait first.
	// BusyBox wget ignores no_proxy, so the Service is called with -Y off; Go,
	// the Drone's language, honours the NO_PROXY vibeD sets.
	script := `sleep 5
echo "token=$HIVED_BOOTSTRAP_TOKEN"
if wget -Y off -q -T 5 -O /dev/null "$ALLOWED"; then echo allowed=ok; else echo allowed=blocked; fi
if wget -q -T 10 -O /dev/null http://example.com/; then echo granted=reached; else echo granted=refused; fi
if wget -q -T 10 -O /dev/null http://example.org/; then echo proxied=reached; else echo proxied=refused; fi
if nc -z -w 5 kubernetes.default.svc 443; then echo apiserver=reached; else echo apiserver=blocked; fi
if nc -z -w 5 1.1.1.1 443; then echo internet=reached; else echo internet=blocked; fi`
	spec := shellSpec(executor.CellID{Colony: "acme", Run: "net", RunUID: "uid-net", Attempt: 1}, image, script,
		map[string]string{EnvBootstrapToken: "bootstrap-token-for-the-cell", "ALLOWED": allowed})
	spec.EgressAllow = []string{"example.com"}
	h, err := ex.Provision(ctx, spec)
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	defer func() {
		if err := ex.Destroy(context.Background(), h); err != nil {
			t.Errorf("Destroy: %v", err)
		}
	}()
	for {
		st, err := ex.Status(ctx, h)
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		if st.State == executor.StateExited {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("the Cell did not exit")
		case <-time.After(time.Second):
		}
	}
	rc, err := ex.Logs(ctx, h, executor.LogOptions{})
	if err != nil {
		t.Fatalf("Logs: %v", err)
	}
	b, _ := io.ReadAll(rc)
	_ = rc.Close()
	out := string(b)
	for _, want := range []string{"token=bootstrap-token-for-the-cell", "allowed=ok", "granted=reached", "proxied=refused", "apiserver=blocked", "internet=blocked"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
}
