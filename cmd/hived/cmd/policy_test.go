package cmd

import (
	"strings"
	"testing"
	"time"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
)

// policyManifest is the example from ADR-0009 and the resource reference.
const policyManifest = `apiVersion: hived/v1alpha1
kind: Policy
metadata:
  name: careful
  colony: acme
spec:
  tools:
    allow:
      - riskClass: read
      - tool: docs-search
    deny:
      - tool: shell
  models:
    allow:
      - provider: ollama
      - provider: openai
        name: gpt-5-mini
  approvals:
    - riskClass: destructive
      timeout: 3600s
    - tool: payments
      serverTools: [refund]
  limits:
    maxSteps: 50
    maxTokens: 200000
    timeout: 1800s
    maxChildren: 4
`

func TestPolicyManifestParses(t *testing.T) {
	docs, err := readDocs(writeFile(t, t.TempDir(), "policy.yaml", policyManifest))
	if err != nil {
		t.Fatalf("readDocs: %v", err)
	}
	if len(docs) != 1 || docs[0].Kind != "Policy" {
		t.Fatalf("docs = %v, want one Policy", docs)
	}
	p := &v1alpha1.Policy{}
	if err := unmarshalOpts.Unmarshal(docs[0].JSON, p); err != nil {
		t.Fatalf("strict unmarshal: %v", err)
	}
	spec := p.GetSpec()
	if got := spec.GetTools().GetAllow()[0].GetRiskClass(); got != "read" {
		t.Errorf("tools.allow[0].riskClass = %q, want read", got)
	}
	if got := spec.GetApprovals()[1].GetServerTools(); len(got) != 1 || got[0] != "refund" {
		t.Errorf("approvals[1].serverTools = %v, want [refund]", got)
	}
	if got := spec.GetApprovals()[0].GetTimeout().AsDuration(); got != time.Hour {
		t.Errorf("approvals[0].timeout = %v, want 1h", got)
	}
	if got := spec.GetLimits().GetMaxChildren(); got != 4 {
		t.Errorf("limits.maxChildren = %d, want 4", got)
	}
	if got := policySections(spec); got != "tools,models,approvals,limits" {
		t.Errorf("policySections = %q", got)
	}
}

// A misspelt rule must never be dropped, because a dropped deny allows.
func TestPolicyManifestRejectsTypos(t *testing.T) {
	typo := strings.Replace(policyManifest, "    deny:", "    denny:", 1)
	docs, err := readDocs(writeFile(t, t.TempDir(), "policy.yaml", typo))
	if err != nil {
		t.Fatalf("readDocs: %v", err)
	}
	if err := unmarshalOpts.Unmarshal(docs[0].JSON, &v1alpha1.Policy{}); err == nil || !strings.Contains(err.Error(), "denny") {
		t.Fatalf("err = %v, want it to name the misspelt field", err)
	}
}

func TestResolvePolicyKind(t *testing.T) {
	for _, alias := range []string{"policy", "policies", "pol"} {
		if got, err := resolveKind(alias); err != nil || got != "Policy" {
			t.Errorf("resolveKind(%q) = %q, %v; want Policy", alias, got, err)
		}
	}
	if got := policySections(&v1alpha1.PolicySpec{}); got != "-" {
		t.Errorf("policySections(empty) = %q, want -", got)
	}
}
