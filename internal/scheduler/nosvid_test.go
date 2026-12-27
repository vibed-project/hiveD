package scheduler_test

import (
	"sort"
	"strings"
	"testing"

	"github.com/vibed-project/hiveD/internal/scheduler"
)

// TestACellInheritsNothingFromTheKeeper checks vibeD ADR-0003's invariant
// that no SVID reaches a Cell: with the Keeper's process pointed at a
// SPIFFE Workload API, a Cell's environment is still exactly what the
// Scheduler sets, and the Executors mount nothing of the Keeper's.
func TestACellInheritsNothingFromTheKeeper(t *testing.T) {
	t.Setenv("SPIFFE_ENDPOINT_SOCKET", "unix:///run/spire/agent/public/api.sock")
	t.Setenv("HIVED_SPIFFE_TRUST_DOMAIN", "example.org")
	_, d := started(t)
	var keys []string
	for k, v := range d.env {
		keys = append(keys, k)
		if strings.Contains(strings.ToLower(k), "spiffe") || strings.Contains(v, "spire") {
			t.Errorf("the Cell got %s=%s", k, v)
		}
	}
	sort.Strings(keys)
	// GREETING is the test AgentVersion's own runtime.env.
	want := []string{"GREETING", scheduler.EnvAttempt, scheduler.EnvBootstrapToken, scheduler.EnvColony, scheduler.EnvKeeperURL, scheduler.EnvRun}
	sort.Strings(want)
	if strings.Join(keys, ",") != strings.Join(want, ",") {
		t.Fatalf("Cell env keys = %v, want exactly %v", keys, want)
	}
}
