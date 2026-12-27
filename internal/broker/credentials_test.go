package broker_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/broker"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/store"
)

const hive = "test-hive"

// credentialsFile writes a tool credentials file, and the secret it names.
func credentialsFile(t *testing.T, body string) broker.Credentials {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "steward.key"), []byte("sk-steward-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "tools.yaml")
	if err := os.WriteFile(path, []byte(strings.ReplaceAll(body, "$DIR", dir)), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := broker.LoadCredentials(path)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// withCredential gives the files Tool a credential.
func withCredential(h *harness, credential string) {
	h.apply("Tool", "files", fmt.Sprintf(`{"type":"TOOL_TYPE_MCP","endpoint":%q,"credential":%s}`, endpoint, credential), "")
}

type keys struct {
	issuer *identity.Issuer
	key    identity.SigningKey
}

func newKeys() keys {
	k := identity.GenerateSigningKey()
	return keys{issuer: identity.NewIssuer(hive, k), key: k}
}

func (k keys) verify(t *testing.T, aud, value string) (identity.Principal, error) {
	t.Helper()
	v, err := identity.NewAudienceVerifier(hive, aud, k.key.Public())
	if err != nil {
		t.Fatal(err)
	}
	token, ok := strings.CutPrefix(value, "Bearer ")
	if !ok {
		t.Fatalf("credential %q is not a bearer token", value)
	}
	return v.Verify(context.Background(), token)
}

// noLeak checks that value appears nowhere the Cell, an operator or a log
// can see: the Run's answers, its Events, the call records and the log.
func noLeak(t *testing.T, h *harness, value string, answers ...any) {
	t.Helper()
	secret := strings.TrimPrefix(value, "Bearer ")
	for _, a := range answers {
		b, _ := json.Marshal(a)
		if strings.Contains(string(b), secret) {
			t.Fatalf("the Run's answer contains the credential: %s", b)
		}
	}
	for _, e := range h.events() {
		if strings.Contains(string(e.Payload), secret) {
			t.Fatalf("Event %s contains the credential", e.Type)
		}
	}
	if rec, err := h.store.GetToolCall(context.Background(), h.run.UID, 1, "c1"); err == nil {
		b, _ := json.Marshal(rec)
		if strings.Contains(string(b), secret) {
			t.Fatal("a call record contains the credential")
		}
	}
	if strings.Contains(h.log.String(), secret) {
		t.Fatal("the log contains the credential")
	}
}

func TestAToolWithoutACredentialGetsNone(t *testing.T) {
	h := newHarness(t, func(c *broker.Config) { c.Issuer = newKeys().issuer })
	if res, err := h.call(1, "c1", "files__read", map[string]any{"path": "a"}); err != nil || res.IsError {
		t.Fatalf("call: %v %v", err, res)
	}
	for _, c := range h.server.credentials() {
		if !c.IsZero() {
			t.Fatalf("a Tool without a credential was sent %v", c)
		}
	}
}

func TestARunTokenForTheToolsOwnAudience(t *testing.T) {
	k := newKeys()
	h := newHarness(t, func(c *broker.Config) { c.Issuer = k.issuer })
	h.setStatus(`{"phase":"RUN_PHASE_RUNNING","attempt":1,"bootstrappedAttempt":1,"agentVersionRef":"av",
		"onBehalfOf":{"issuer":"https://id.example.com","subject":"alice-sub"}}`)
	withCredential(h, `{"runToken":{}}`)

	list, err := h.broker.ListRunTools(h.ctx(), connect.NewRequest(&v1alpha1.ListRunToolsRequest{Colony: "acme", Run: "r1"}))
	if err != nil {
		t.Fatal(err)
	}
	res, err := h.call(1, "c1", "files__read", map[string]any{"path": "a"})
	if err != nil || res.IsError {
		t.Fatalf("call: %v %v", err, res)
	}
	creds := h.server.credentials()
	if len(creds) != 2 {
		t.Fatalf("server saw %d requests, want a list and a call", len(creds))
	}
	own := identity.ToolAudience("acme", "files")
	for _, c := range creds {
		if c.Header != "Authorization" {
			t.Fatalf("header %q", c.Header)
		}
		p, err := k.verify(t, own, c.Value)
		if err != nil {
			t.Fatalf("the tool's own verifier refused its token: %v", err)
		}
		if p.Kind != identity.KindRun || p.Colony != "acme" || p.Run != "r1" || p.Attempt != 1 ||
			p.OnBehalfOf != (identity.Person{Issuer: "https://id.example.com", Subject: "alice-sub"}) {
			t.Fatalf("token is %+v", p)
		}
		// Useless anywhere else: another tool, a service, the Keeper.
		for _, aud := range []string{identity.ToolAudience("acme", "other"), identity.AudienceStewarD, identity.AudienceMindD} {
			if _, err := k.verify(t, aud, c.Value); err == nil {
				t.Fatalf("a token for %s was accepted for %s", own, aud)
			}
		}
		keeper, err := identity.NewTokenVerifier(hive, k.key.Public())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := keeper.Verify(context.Background(), strings.TrimPrefix(c.Value, "Bearer ")); err == nil {
			t.Fatal("the Keeper accepted a tool's token")
		}
	}
	noLeak(t, h, creds[1].Value, list.Msg, res)
}

func TestAServiceAudienceNeedsTheKeepersConsent(t *testing.T) {
	k := newKeys()
	h := newHarness(t, func(c *broker.Config) { c.Issuer = k.issuer })
	withCredential(h, `{"runToken":{"audience":"steward"}}`)

	_, err := h.call(1, "c1", "files__read", map[string]any{"path": "a"})
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("err = %v, want FailedPrecondition", err)
	}
	if got := h.server.seen(); len(got) != 0 {
		t.Fatalf("sent without consent: %v", got)
	}
	_, err = h.broker.ListRunTools(h.ctx(), connect.NewRequest(&v1alpha1.ListRunToolsRequest{Colony: "acme", Run: "r1"}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("list err = %v, want FailedPrecondition", err)
	}

	// Allowed for another endpoint only: still refused.
	other := newHarness(t, func(c *broker.Config) {
		c.Issuer = k.issuer
		c.Credentials = credentialsFile(t, "audiences:\n- audience: steward\n  endpoints: [\"http://steward:7474/mcp\"]\n")
	})
	withCredential(other, `{"runToken":{"audience":"steward"}}`)
	if _, err := other.call(1, "c1", "files__read", map[string]any{"path": "a"}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("err = %v, want FailedPrecondition", err)
	}

	// Allowed for this endpoint: sent, for steward and nothing else.
	ok := newHarness(t, func(c *broker.Config) {
		c.Issuer = k.issuer
		c.Credentials = credentialsFile(t, "audiences:\n- audience: steward\n  endpoints: [\""+endpoint+"\"]\n")
	})
	withCredential(ok, `{"runToken":{"audience":"steward"}}`)
	res, err := ok.call(1, "c1", "files__read", map[string]any{"path": "a"})
	if err != nil || res.IsError {
		t.Fatalf("call: %v %v", err, res)
	}
	creds := ok.server.credentials()
	if len(creds) != 1 {
		t.Fatalf("server saw %d requests", len(creds))
	}
	if _, err := k.verify(t, identity.AudienceStewarD, creds[0].Value); err != nil {
		t.Fatalf("StewarD would refuse it: %v", err)
	}
	if _, err := k.verify(t, identity.ToolAudience("acme", "files"), creds[0].Value); err == nil {
		t.Fatal("a steward token works as the tool's own")
	}
}

func TestASecretGoesOnlyWhereTheKeeperSays(t *testing.T) {
	file := "secrets:\n- name: steward-key\n  file: $DIR/steward.key\n  endpoints: [\"" + endpoint + "\"]\n"
	h := newHarness(t, func(c *broker.Config) { c.Credentials = credentialsFile(t, file) })
	withCredential(h, `{"secret":"steward-key"}`)
	res, err := h.call(1, "c1", "files__read", map[string]any{"path": "a"})
	if err != nil || res.IsError {
		t.Fatalf("call: %v %v", err, res)
	}
	creds := h.server.credentials()
	if len(creds) != 1 || creds[0] != (broker.Credential{Header: "Authorization", Value: "Bearer sk-steward-secret"}) {
		t.Fatalf("credentials = %#v", creds)
	}
	if got := fmt.Sprintf("%v %+v %#v %s", creds[0], creds[0], creds[0], creds[0]); strings.Contains(got, "sk-steward") {
		t.Fatalf("a credential printed its value: %s", got)
	}
	noLeak(t, h, "sk-steward-secret", res)

	refused := map[string]struct{ file, credential string }{
		"a secret the Keeper lacks": {file, `{"secret":"other-key"}`},
		"another endpoint":          {strings.ReplaceAll(file, endpoint, "http://steward:7474/mcp"), `{"secret":"steward-key"}`},
		"another Colony":            {file + "  colonies: [globex]\n", `{"secret":"steward-key"}`},
		"no credentials file":       {"", `{"secret":"steward-key"}`},
	}
	for name, tc := range refused {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, func(c *broker.Config) {
				if tc.file != "" {
					c.Credentials = credentialsFile(t, tc.file)
				}
			})
			withCredential(h, tc.credential)
			if _, err := h.call(1, "c1", "files__read", map[string]any{"path": "a"}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Fatalf("err = %v, want FailedPrecondition", err)
			}
			if got := h.server.seen(); len(got) != 0 {
				t.Fatalf("sent: %v", got)
			}
			// Refused before it was recorded: the same call can go through
			// once the configuration allows it.
			if rec, err := h.store.GetToolCall(context.Background(), h.run.UID, 1, "c1"); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("a refused call was recorded: %+v, %v", rec, err)
			}
		})
	}
}

func TestARunTokenNeedsAnIssuer(t *testing.T) {
	h := newHarness(t)
	withCredential(h, `{"runToken":{}}`)
	if _, err := h.call(1, "c1", "files__read", map[string]any{"path": "a"}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("err = %v, want FailedPrecondition", err)
	}
}
