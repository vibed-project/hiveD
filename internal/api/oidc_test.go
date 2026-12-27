package api

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/coreos/go-oidc/v3/oidc/oidctest"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	v1alpha1connect "github.com/vibed-project/hiveD/gen/hived/v1alpha1/hivedv1alpha1connect"
	"github.com/vibed-project/hiveD/internal/events"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/store"
)

type testIDP struct {
	url string
	key *ecdsa.PrivateKey
}

func newTestIDP(t *testing.T) testIDP {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s := &oidctest.Server{
		PublicKeys: []oidctest.PublicKey{{PublicKey: key.Public(), KeyID: "k1", Algorithm: oidc.ES256}},
		Algorithms: []string{oidc.ES256},
	}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	s.SetIssuer(srv.URL)
	return testIDP{url: srv.URL, key: key}
}

func (p testIDP) token(t *testing.T, sub string, colonies any) string {
	t.Helper()
	b, _ := json.Marshal(map[string]any{
		"iss": p.url, "aud": "hived-cli", "sub": sub, "hived_colonies": colonies,
		"exp": time.Now().Add(time.Hour).Unix(),
	})
	return oidctest.SignIDToken(p.key, "k1", oidc.ES256, string(b))
}

func bearer[T any](req *connect.Request[T], token string) *connect.Request[T] {
	req.Header().Set("Authorization", "Bearer "+token)
	return req
}

// TestOperatorsSignInWithOIDC drives the mounted handler with real OIDC and
// Keeper tokens: a person gets the Colony their claim names, a Run they
// create acts for them by (iss, sub), and operator tokens keep working.
func TestOperatorsSignInWithOIDC(t *testing.T) {
	s := twoColonies(t)
	idp := newTestIDP(t)
	key := identity.GenerateSigningKey()
	kv, err := identity.NewTokenVerifier("test", key.Public())
	if err != nil {
		t.Fatal(err)
	}
	ov, err := identity.NewOIDCVerifier(identity.OIDCConfig{Issuer: idp.url, Audience: "hived-cli"})
	if err != nil {
		t.Fatal(err)
	}
	login := LoginInfo{Issuer: idp.url, ClientID: "hived-cli", Audience: "hived-cli", Scopes: []string{"openid"}}
	srv := httptest.NewServer(NewHandler(s, store.NewMemoryStore(), identity.Verifiers{Keeper: kv, OIDC: ov},
		slog.New(slog.NewTextHandler(io.Discard, nil)), nil, WithLogin(login)))
	t.Cleanup(srv.Close)
	ctx := context.Background()
	runs := v1alpha1connect.NewRunServiceClient(srv.Client(), srv.URL)
	colonies := v1alpha1connect.NewColonyServiceClient(srv.Client(), srv.URL)

	ada := idp.token(t, "ada", []string{"acme"})
	if _, err := runs.List(ctx, bearer(connect.NewRequest(&v1alpha1.ListRunsRequest{Options: &v1alpha1.ListOptions{Colony: "acme"}}), ada)); err != nil {
		t.Fatalf("ada lists Runs in acme: %v", err)
	}
	_, err = runs.List(ctx, bearer(connect.NewRequest(&v1alpha1.ListRunsRequest{Options: &v1alpha1.ListOptions{Colony: "other"}}), ada))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("ada in other: %v, want PermissionDenied", err)
	}

	got, err := runs.Apply(ctx, bearer(connect.NewRequest(&v1alpha1.ApplyRunRequest{Object: &v1alpha1.Run{
		Metadata: &v1alpha1.ObjectMeta{Colony: "acme", Name: "adas-run"}, Spec: &v1alpha1.RunSpec{AgentRef: "bot"},
	}}), ada))
	if err != nil {
		t.Fatal(err)
	}
	if obo := got.Msg.GetStatus().GetOnBehalfOf(); obo.GetIssuer() != idp.url || obo.GetSubject() != "ada" {
		t.Fatalf("onBehalfOf = %v, want (%s, ada)", obo, idp.url)
	}

	root := idp.token(t, "root", "*")
	list, err := colonies.List(ctx, bearer(connect.NewRequest(&v1alpha1.ListColoniesRequest{}), root))
	if err != nil || len(list.Msg.GetItems()) != 2 {
		t.Fatalf("a hive-wide person lists %v, %v; want both Colonies", list, err)
	}

	for name, token := range map[string]string{
		"no Colonies claim": idp.token(t, "eve", nil),
		"two Colonies":      idp.token(t, "eve", []string{"acme", "other"}),
	} {
		_, err := runs.List(ctx, bearer(connect.NewRequest(&v1alpha1.ListRunsRequest{Options: &v1alpha1.ListOptions{Colony: "acme"}}), token))
		if connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Fatalf("%s: %v, want Unauthenticated", name, err)
		}
	}

	ops, err := identity.NewIssuer("test", key).Operator(identity.OperatorGrant{Subject: "ci", Colony: "acme", TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runs.List(ctx, bearer(connect.NewRequest(&v1alpha1.ListRunsRequest{Options: &v1alpha1.ListOptions{Colony: "acme"}}), ops)); err != nil {
		t.Fatalf("an operator token with OIDC on: %v", err)
	}

	res, err := srv.Client().Get(srv.URL + LoginPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var published LoginInfo
	if err := json.NewDecoder(res.Body).Decode(&published); err != nil || published.Issuer != idp.url || published.ClientID != "hived-cli" {
		t.Fatalf("login info = %+v, %v", published, err)
	}
	res2, err := srv.Client().Get(srv.URL + KeysPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = res2.Body.Close()
	if res2.StatusCode != http.StatusOK {
		t.Fatalf("keys: %s", res2.Status)
	}
}

func TestNoLoginInfoWithoutOIDC(t *testing.T) {
	srv := httptest.NewServer(NewHandler(store.NewMemoryStore(), store.NewMemoryStore(), identity.InsecureDevVerifier{},
		slog.New(slog.NewTextHandler(io.Discard, nil)), nil))
	t.Cleanup(srv.Close)
	res, err := srv.Client().Get(srv.URL + LoginPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("login info without OIDC: %s", res.Status)
	}
}

func TestAPersonsDecisionNamesTheirIssuer(t *testing.T) {
	f := newApprovalFixture(t)
	name := f.hold(1, time.Now().Add(time.Hour))
	ada := identity.Person{Issuer: "https://id.example.com", Subject: "ada"}
	ctx := identity.WithPrincipal(context.Background(), identity.Principal{Kind: identity.KindOperator, Subject: "ada", Person: ada, Colony: "acme"})

	a, err := f.decide(ctx, name, v1alpha1.ApprovalState_APPROVAL_STATE_APPROVED, "ok")
	if err != nil {
		t.Fatal(err)
	}
	if a.DecidedBy != "ada" || a.DecidedByIss != ada.Issuer {
		t.Fatalf("decided by (%q, %q), want (%q, %q)", a.DecidedByIss, a.DecidedBy, ada.Issuer, ada.Subject)
	}
	es, _ := f.store.ListEvents(context.Background(), "acme", "r1", 0, 10)
	if len(es) != 1 || es[0].Type != events.TypeApprovalDecided ||
		!strings.Contains(string(es[0].Payload), `"decided_by":"ada"`) ||
		!strings.Contains(string(es[0].Payload), `"decided_by_iss":"https://id.example.com"`) {
		t.Fatalf("events = %+v", es)
	}
}

func TestAnOperatorTokensDecisionHasNoIssuer(t *testing.T) {
	f := newApprovalFixture(t)
	name := f.hold(1, time.Now().Add(time.Hour))
	a, err := f.decide(operator("acme"), name, v1alpha1.ApprovalState_APPROVAL_STATE_APPROVED, "ok")
	if err != nil {
		t.Fatal(err)
	}
	if a.DecidedBy != "alice" || a.DecidedByIss != "" {
		t.Fatalf("decided by (%q, %q)", a.DecidedByIss, a.DecidedBy)
	}
	es, _ := f.store.ListEvents(context.Background(), "acme", "r1", 0, 10)
	if strings.Contains(string(es[0].Payload), "decided_by_iss") {
		t.Fatalf("payload %s names an issuer", es[0].Payload)
	}
}
