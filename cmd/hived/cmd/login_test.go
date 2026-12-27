package cmd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	v1alpha1connect "github.com/vibed-project/hiveD/gen/hived/v1alpha1/hivedv1alpha1connect"
)

// fakeJWT is shaped like a JWT; the CLI never verifies one, the Keeper does.
func fakeJWT(sub string, exp time.Time) string {
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	return enc(map[string]string{"alg": "ES256"}) + "." + enc(map[string]any{"sub": sub, "exp": exp.Unix()}) + ".sig"
}

// fakeIDP serves discovery, device authorization and a token endpoint.
type fakeIDP struct {
	srv *httptest.Server

	mu       sync.Mutex
	issued   int
	expiry   time.Duration
	refused  bool
	forms    []string
	audience string
}

func newFakeIDP(t *testing.T) *fakeIDP {
	t.Helper()
	f := &fakeIDP{expiry: time.Hour}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		u := f.srv.URL
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": u, "authorization_endpoint": u + "/auth", "token_endpoint": u + "/token",
			"device_authorization_endpoint": u + "/device", "jwks_uri": u + "/keys",
		})
	})
	mux.HandleFunc("POST /device", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		f.audience = r.PostForm.Get("audience")
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"device_code": "dev-1", "user_code": "ABCD-EFGH", "verification_uri": f.srv.URL + "/activate",
			"expires_in": 60, "interval": 1,
		})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		defer f.mu.Unlock()
		f.forms = append(f.forms, r.PostForm.Get("grant_type"))
		w.Header().Set("Content-Type", "application/json")
		if f.refused {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"error":"invalid_grant"}`)
			return
		}
		f.issued++
		exp := time.Now().Add(f.expiry)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": fakeJWT("ada-access", exp), "token_type": "Bearer", "expires_in": int(f.expiry.Seconds()),
			"refresh_token": fmt.Sprintf("refresh-%d", f.issued), "id_token": fakeJWT(fmt.Sprintf("ada-%d", f.issued), exp),
		})
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// fakeKeeper publishes sign-in details and records the bearer of each call.
type fakeKeeper struct {
	v1alpha1connect.UnimplementedColonyServiceHandler
	mu    sync.Mutex
	auths []string
}

func (k *fakeKeeper) List(_ context.Context, req *connect.Request[v1alpha1.ListColoniesRequest]) (*connect.Response[v1alpha1.ListColoniesResponse], error) {
	k.mu.Lock()
	k.auths = append(k.auths, req.Header().Get("Authorization"))
	k.mu.Unlock()
	return connect.NewResponse(&v1alpha1.ListColoniesResponse{}), nil
}

func (k *fakeKeeper) last() string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.auths[len(k.auths)-1]
}

func startKeeper(t *testing.T, info *loginInfo) (*fakeKeeper, string) {
	t.Helper()
	k := &fakeKeeper{}
	mux := http.NewServeMux()
	mux.Handle(v1alpha1connect.NewColonyServiceHandler(k))
	if info != nil {
		mux.HandleFunc("GET "+loginPath, func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(info) })
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return k, srv.URL
}

func useTempCredentials(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hived", "credentials.json")
	saved := credentialsPath
	credentialsPath = func() (string, error) { return path, nil }
	t.Cleanup(func() { credentialsPath = saved })
	return path
}

func withFlags(t *testing.T, server string) {
	t.Helper()
	saved := flags
	t.Cleanup(func() { flags = saved })
	flags.server, flags.output, flags.token, flags.timeout = server, "table", "", 10*time.Second
}

func run(t *testing.T, c interface {
	SetArgs([]string)
	SetOut(w io.Writer)
	SetErr(w io.Writer)
	Execute() error
}, args ...string) (string, string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&errOut)
	c.SetArgs(args)
	err := c.Execute()
	return out.String(), errOut.String(), err
}

func listColonies(t *testing.T) error {
	t.Helper()
	_, err := colonyClient().List(context.Background(), connect.NewRequest(&v1alpha1.ListColoniesRequest{}))
	return err
}

func TestLoginSignsInAndLaterCommandsSendTheToken(t *testing.T) {
	path := useTempCredentials(t)
	idp := newFakeIDP(t)
	k, keeper := startKeeper(t, &loginInfo{Issuer: idp.srv.URL, ClientID: "hived-cli", Audience: "hived-cli", Scopes: []string{"openid"}})
	withFlags(t, keeper)

	out, prompt, err := run(t, newLoginCmd())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, idp.srv.URL+"/activate") || !strings.Contains(prompt, "ABCD-EFGH") {
		t.Fatalf("prompt %q does not say where to sign in", prompt)
	}
	if !strings.Contains(out, "as ada-1 ("+idp.srv.URL+")") {
		t.Fatalf("output %q", out)
	}
	if idp.audience != "" {
		t.Fatalf("asked for audience %q; the ID token's audience is the client", idp.audience)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("credentials file: %v, %v", info, err)
	}

	if err := listColonies(t); err != nil {
		t.Fatal(err)
	}
	if got, want := k.last(), "Bearer "+fakeJWT("ada-1", time.Now().Add(time.Hour)); !strings.HasPrefix(got, "Bearer ") || subjectOf(strings.TrimPrefix(got, "Bearer ")) != "ada-1" {
		t.Fatalf("sent %q, want the ID token (%q)", got, want)
	}

	// --token wins over the sign-in.
	flags.token = "v4.public.ops"
	if err := listColonies(t); err != nil {
		t.Fatal(err)
	}
	if got := k.last(); got != "Bearer v4.public.ops" {
		t.Fatalf("sent %q, want --token", got)
	}
	flags.token = ""

	// Another Keeper gets nothing from this sign-in.
	k2, other := startKeeper(t, nil)
	flags.server = other
	if err := listColonies(t); err != nil {
		t.Fatal(err)
	}
	if got := k2.last(); got != "" {
		t.Fatalf("another Keeper was sent %q", got)
	}
	flags.server = keeper

	out, _, err = run(t, newLogoutCmd())
	if err != nil || !strings.Contains(out, "Signed out") {
		t.Fatalf("logout: %q, %v", out, err)
	}
	if err := listColonies(t); err != nil {
		t.Fatal(err)
	}
	if got := k.last(); got != "" {
		t.Fatalf("sent %q after logout", got)
	}
}

func TestLoginSendsTheAccessTokenForAnAPIAudience(t *testing.T) {
	useTempCredentials(t)
	idp := newFakeIDP(t)
	k, keeper := startKeeper(t, &loginInfo{Issuer: idp.srv.URL, ClientID: "hived-cli", Audience: "https://hived.example", Scopes: []string{"openid"}})
	withFlags(t, keeper)
	if _, _, err := run(t, newLoginCmd()); err != nil {
		t.Fatal(err)
	}
	if idp.audience != "https://hived.example" {
		t.Fatalf("asked for audience %q", idp.audience)
	}
	if err := listColonies(t); err != nil {
		t.Fatal(err)
	}
	if got := subjectOf(strings.TrimPrefix(k.last(), "Bearer ")); got != "ada-access" {
		t.Fatalf("sent the token of %q, want the access token", got)
	}
}

func TestAnExpiringSignInIsRenewed(t *testing.T) {
	useTempCredentials(t)
	idp := newFakeIDP(t)
	k, keeper := startKeeper(t, &loginInfo{Issuer: idp.srv.URL, ClientID: "hived-cli", Audience: "hived-cli", Scopes: []string{"openid"}})
	withFlags(t, keeper)
	idp.expiry = 10 * time.Second // inside refreshMargin
	if _, _, err := run(t, newLoginCmd()); err != nil {
		t.Fatal(err)
	}
	idp.expiry = time.Hour
	if err := listColonies(t); err != nil {
		t.Fatal(err)
	}
	if got := subjectOf(strings.TrimPrefix(k.last(), "Bearer ")); got != "ada-2" {
		t.Fatalf("sent the token of %q, want the renewed one", got)
	}
	if idp.forms[len(idp.forms)-1] != "refresh_token" {
		t.Fatalf("grants %v", idp.forms)
	}
	// The renewed token is kept: no further refresh.
	if err := listColonies(t); err != nil {
		t.Fatal(err)
	}
	if idp.issued != 2 {
		t.Fatalf("issued %d tokens, want 2", idp.issued)
	}
}

func TestAnExpiredSignInThatCannotBeRenewedFailsTheCommand(t *testing.T) {
	useTempCredentials(t)
	idp := newFakeIDP(t)
	k, keeper := startKeeper(t, &loginInfo{Issuer: idp.srv.URL, ClientID: "hived-cli", Audience: "hived-cli", Scopes: []string{"openid"}})
	withFlags(t, keeper)
	idp.expiry = 10 * time.Second
	if _, _, err := run(t, newLoginCmd()); err != nil {
		t.Fatal(err)
	}
	idp.refused = true
	err := listColonies(t)
	if connect.CodeOf(err) != connect.CodeUnauthenticated || !strings.Contains(err.Error(), "hived login") {
		t.Fatalf("err = %v, want Unauthenticated naming hived login", err)
	}
	if len(k.auths) != 0 {
		t.Fatal("the Keeper was called without a credential")
	}
}

func TestLoginNeedsAnIssuer(t *testing.T) {
	useTempCredentials(t)
	_, keeper := startKeeper(t, nil)
	withFlags(t, keeper)
	if _, _, err := run(t, newLoginCmd()); err == nil || !strings.Contains(err.Error(), "--issuer") {
		t.Fatalf("err = %v", err)
	}
}

func TestNoSignInSendsNoHeader(t *testing.T) {
	useTempCredentials(t)
	k, keeper := startKeeper(t, nil)
	withFlags(t, keeper)
	if err := listColonies(t); err != nil {
		t.Fatal(err)
	}
	if got := k.last(); got != "" {
		t.Fatalf("sent %q", got)
	}
}

// TestMain keeps every test of this package away from the user's own
// sign-ins.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "hived-cli-test")
	if err != nil {
		panic(err)
	}
	credentialsPath = func() (string, error) { return filepath.Join(dir, "credentials.json"), nil }
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
