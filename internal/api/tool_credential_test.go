package api

import (
	"testing"

	"connectrpc.com/connect"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/store"
)

func TestToolCredentialIsValidated(t *testing.T) {
	mcp := func(c *v1alpha1.ToolCredential) *v1alpha1.ToolSpec {
		return &v1alpha1.ToolSpec{Type: v1alpha1.ToolType_TOOL_TYPE_MCP, Endpoint: "http://tools:9000/mcp", Credential: c}
	}
	runToken := func(aud string) *v1alpha1.ToolCredential {
		return &v1alpha1.ToolCredential{Kind: &v1alpha1.ToolCredential_RunToken{RunToken: &v1alpha1.RunTokenCredential{Audience: aud}}}
	}
	secret := func(name string) *v1alpha1.ToolCredential {
		return &v1alpha1.ToolCredential{Kind: &v1alpha1.ToolCredential_Secret{Secret: name}}
	}
	tests := map[string]struct {
		spec *v1alpha1.ToolSpec
		ok   bool
	}{
		"none":                      {mcp(nil), true},
		"the Tool's own audience":   {mcp(runToken("")), true},
		"steward":                   {mcp(runToken("steward")), true},
		"mindd":                     {mcp(runToken("mindd")), true},
		"the Keeper's own audience": {mcp(runToken("hived")), false},
		"another Tool's audience":   {mcp(runToken("tool:acme/other")), false},
		"an unknown audience":       {mcp(runToken("everyone")), false},
		"a secret":                  {mcp(secret("steward-key")), true},
		"a bad secret name":         {mcp(secret("Steward_Key")), false},
		"an empty secret name":      {mcp(secret("")), false},
		"no kind":                   {mcp(&v1alpha1.ToolCredential{}), false},
		"on a BUILTIN Tool":         {&v1alpha1.ToolSpec{Type: v1alpha1.ToolType_TOOL_TYPE_BUILTIN, Builtin: "spawn_run", Credential: runToken("")}, false},
		"on an AGENT Tool":          {&v1alpha1.ToolSpec{Type: v1alpha1.ToolType_TOOL_TYPE_AGENT, AgentRef: "bot", Credential: secret("k")}, false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			s := store.NewMemoryStore()
			seed(t, s, []string{"acme"}, "bot")
			_, err := NewToolHandler(s).Apply(devCtx(), connect.NewRequest(&v1alpha1.ApplyToolRequest{
				Object: &v1alpha1.Tool{Metadata: &v1alpha1.ObjectMeta{Colony: "acme", Name: "t"}, Spec: tc.spec},
			}))
			if tc.ok && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if !tc.ok && connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Fatalf("err = %v, want InvalidArgument", err)
			}
		})
	}
}
