package broker_test

import (
	"encoding/json"
	"strings"
	"testing"

	"connectrpc.com/connect"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
)

// withPolicy stores the Run with an effective policy of one Policy, "p".
func (h *harness) withPolicy(spec string) {
	h.t.Helper()
	h.setStatus(`{"phase":"RUN_PHASE_RUNNING","attempt":1,"bootstrappedAttempt":1,"agentVersionRef":"av",
		"policy":{"policies":[{"name":"p","source":"colony","spec":` + spec + `}]}}`)
}

func (h *harness) toolNames() []string {
	h.t.Helper()
	res, err := h.broker.ListRunTools(h.ctx(), connect.NewRequest(&v1alpha1.ListRunToolsRequest{Colony: "acme", Run: "r1"}))
	if err != nil {
		h.t.Fatal(err)
	}
	var names []string
	for _, d := range res.Msg.Tools {
		names = append(names, d.Name)
	}
	return names
}

func TestAPolicyNarrowsTheTools(t *testing.T) {
	for _, tc := range []struct {
		name, spec, want string
	}{
		{"no rules", `{}`, "files__read,files__write,spawn,wait,helper"},
		{"one server tool denied", `{"tools":{"deny":[{"tool":"files","serverTools":["write"]}]}}`, "files__read,spawn,wait,helper"},
		{"a whole Tool denied", `{"tools":{"deny":[{"tool":"files"}]}}`, "spawn,wait,helper"},
		// No Tool in the harness has a risk class, so all count as destructive.
		{"unclassified tools are destructive", `{"tools":{"deny":[{"riskClass":"destructive"}]}}`, ""},
		{"an allow list", `{"tools":{"allow":[{"tool":"files","serverTools":["read"]},{"tool":"wait"}]}}`, "files__read,wait"},
		// spawn_run is useless once no AGENT Tool is left.
		{"spawn goes with the last AGENT Tool", `{"tools":{"deny":[{"tool":"helper"}]}}`, "files__read,files__write,wait"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.withPolicy(tc.spec)
			if got := strings.Join(h.toolNames(), ","); got != tc.want {
				t.Fatalf("tools = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestACallToADeniedToolIsRefusedAndRecorded(t *testing.T) {
	h := newHarness(t)
	h.withPolicy(`{"tools":{"deny":[{"tool":"files","serverTools":["write"]}]}}`)
	_, err := h.call(1, "c1", "files__write", map[string]any{"path": "x"})
	if code(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), `Policy "p"`) {
		t.Fatalf("err = %v, want PermissionDenied naming the Policy", err)
	}
	if got := h.server.seen(); len(got) != 0 {
		t.Fatalf("the tool server was contacted: %v", got)
	}
	var types []string
	var denial map[string]any
	for _, e := range h.events() {
		types = append(types, e.Type)
		if e.Type == "PolicyDenied" {
			if err := json.Unmarshal(e.Payload, &denial); err != nil {
				t.Fatal(err)
			}
		}
	}
	if strings.Join(types, ",") != "ToolCalled,PolicyDenied" {
		t.Fatalf("events = %v", types)
	}
	if denial["what"] != "tool" || denial["subject"] != "files__write" || denial["policy"] != "p" {
		t.Fatalf("PolicyDenied = %v", denial)
	}
	// The allowed tool still works.
	if res, err := h.call(1, "c2", "files__read", map[string]any{"path": "x"}); err != nil || res.IsError {
		t.Fatalf("allowed call: %v %v", err, res)
	}
}

func TestAPolicyLowersTheChildCap(t *testing.T) {
	h := newHarness(t)
	h.withPolicy(`{"limits":{"maxChildren":1}}`)
	for i := range 2 {
		res, err := h.call(int64(i), "c", "helper", nil)
		if err != nil {
			t.Fatal(err)
		}
		if refused := res.IsError; refused != (i == 1) {
			t.Fatalf("call %d refused = %v", i, refused)
		}
	}
	if len(h.children()) != 1 {
		t.Fatalf("children = %d, want 1", len(h.children()))
	}
}
