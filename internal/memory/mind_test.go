//go:build mind

// These tests run against a real mindD configured as hiveD requires. Run them
// with scripts/test-mind.sh.
package memory_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	episodicv1 "github.com/vibed-project/hiveD/gen/mindd/episodic/v1"
	kvv1 "github.com/vibed-project/hiveD/gen/mindd/kv/v1"
	"github.com/vibed-project/hiveD/internal/api"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/memory"
	"github.com/vibed-project/hiveD/internal/store"
)

type mind struct {
	endpoint string
	key      identity.SigningKey
	layout   memory.Layout
	// nonce keeps the data of one test apart from every other's, so the tests
	// can run against a mindD that has been used before.
	nonce string
}

func realMind(t *testing.T) *mind {
	t.Helper()
	endpoint := os.Getenv("HIVED_TEST_MIND_ENDPOINT")
	if endpoint == "" {
		if os.Getenv("HIVED_REQUIRE_MIND") != "" {
			t.Fatal("HIVED_TEST_MIND_ENDPOINT is not set")
		}
		t.Skip("no mindD configured; use scripts/test-mind.sh")
	}
	key, err := identity.LoadSigningKey(os.Getenv("HIVED_TEST_MIND_KEY_FILE"))
	if err != nil {
		t.Fatal(err)
	}
	layout, err := memory.NewLayout(endpoint, "", "")
	if err != nil {
		t.Fatal(err)
	}
	m := &mind{endpoint: endpoint, key: key, layout: layout, nonce: strings.ToLower(t.Name()) + time.Now().Format("-150405.000000000")}

	c := m.as(t, "ready")
	deadline := time.Now().Add(60 * time.Second)
	for {
		_, err := c.KV.Get(context.Background(), connect.NewRequest(&kvv1.GetRequest{Namespace: layout.KVNamespace, Key: m.runKey("ready")}))
		if err == nil {
			return m
		}
		if time.Now().After(deadline) {
			t.Fatalf("mindD is not usable: %v", err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func (m *mind) token(t *testing.T, g identity.MemoryGrant) string {
	t.Helper()
	token, err := identity.NewMemoryIssuer(m.key).Issue(g)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func (m *mind) client(t *testing.T, token string) *memory.Client {
	t.Helper()
	c, err := memory.New(m.endpoint, func() string { return token })
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// as returns a client holding what a Run of colony would be given.
// as is a Run of the test, whose run UID is the nonce, in colony.
func (m *mind) as(t *testing.T, colony string) *memory.Client {
	t.Helper()
	return m.asRun(t, colony, m.nonce)
}

func (m *mind) asRun(t *testing.T, colony, uid string) *memory.Client {
	t.Helper()
	return m.client(t, m.token(t, m.layout.Grant(colony, "bot", uid, time.Minute)))
}

// key is a key of the test's Run, and session one of its transcript
// sessions: both inside what the Run's token is confined to.
func (m *mind) runKey(name string) string { return m.layout.Config(m.nonce).KeyPrefix + name }

func (m *mind) session(suffix string) string {
	return m.layout.Config(m.nonce).SessionId + suffix
}

func (m *mind) put(c *memory.Client, key, value string, version *uint64) (uint64, error) {
	resp, err := c.KV.Put(context.Background(), connect.NewRequest(&kvv1.PutRequest{
		Namespace: m.layout.KVNamespace, Key: key, Value: []byte(value), IfVersion: version,
	}))
	if err != nil {
		return 0, err
	}
	return resp.Msg.Version, nil
}

func (m *mind) get(t *testing.T, c *memory.Client, key string) (string, bool) {
	t.Helper()
	resp, err := c.KV.Get(context.Background(), connect.NewRequest(&kvv1.GetRequest{Namespace: m.layout.KVNamespace, Key: key}))
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	return string(resp.Msg.Value), resp.Msg.Found
}

func (m *mind) append(t *testing.T, c *memory.Client, session, dedup, payload string) *episodicv1.Event {
	t.Helper()
	resp, err := c.Episodic.Append(context.Background(), connect.NewRequest(&episodicv1.AppendRequest{
		Namespace: m.layout.EpisodicNamespace, Type: "message", Payload: []byte(payload),
		SessionId: session, DedupKey: dedup,
	}))
	if err != nil {
		t.Fatalf("append: %v", err)
	}
	return resp.Msg.Event
}

func (m *mind) read(c *memory.Client, session string, after uint64) ([]string, error) {
	stream, err := c.Episodic.Range(context.Background(), connect.NewRequest(&episodicv1.RangeRequest{
		Namespace: m.layout.EpisodicNamespace, SessionId: session, AfterCursor: after,
	}))
	if err != nil {
		return nil, err
	}
	defer func() { _ = stream.Close() }()
	var out []string
	for stream.Receive() {
		out = append(out, string(stream.Msg().Payload))
	}
	return out, stream.Err()
}

func (m *mind) mustRead(t *testing.T, c *memory.Client, session string, after uint64) string {
	t.Helper()
	got, err := m.read(c, session, after)
	if err != nil {
		t.Fatalf("range: %v", err)
	}
	return strings.Join(got, ",")
}

func TestMindStateAndTranscript(t *testing.T) {
	m := realMind(t)
	c := m.as(t, "acme")
	key := m.runKey("state")

	v1, err := m.put(c, key, "one", nil)
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	if got, found := m.get(t, c, key); !found || got != "one" {
		t.Fatalf("get = %q %v", got, found)
	}
	if _, err := m.put(c, key, "two", &v1); err != nil {
		t.Fatalf("conditional put: %v", err)
	}
	if _, err := m.put(c, key, "stale", &v1); err == nil {
		t.Fatal("a write based on an old version was accepted")
	}
	if got, _ := m.get(t, c, key); got != "two" {
		t.Fatalf("get = %q", got)
	}

	session, other := m.session(""), m.session("/b")
	first := m.append(t, c, session, m.runKey("a/1"), "hello")
	repeat := m.append(t, c, session, m.runKey("a/1"), "hello again")
	if repeat.Id != first.Id || repeat.Cursor != first.Cursor || string(repeat.Payload) != "hello" {
		t.Fatalf("a repeated append wrote again: %v then %v", first, repeat)
	}
	m.append(t, c, other, m.runKey("b/1"), "elsewhere")
	m.append(t, c, session, m.runKey("a/2"), "world")
	if got := m.mustRead(t, c, session, 0); got != "hello,world" {
		t.Fatalf("session = %q", got)
	}
	if got := m.mustRead(t, c, session, first.Cursor); got != "world" {
		t.Fatalf("after the first event = %q", got)
	}
}

func TestMindSeparatesColonies(t *testing.T) {
	m := realMind(t)
	acme, globex := m.as(t, "acme"), m.as(t, "globex")
	key, session, dedup := m.runKey("state"), m.session(""), m.runKey("d")

	if _, err := m.put(acme, key, "acme secret", nil); err != nil {
		t.Fatal(err)
	}
	mine := m.append(t, acme, session, dedup, "acme transcript")

	if got, found := m.get(t, globex, key); found {
		t.Fatalf("another Colony read %q", got)
	}
	if got := m.mustRead(t, globex, session, 0); got != "" {
		t.Fatalf("another Colony read the transcript: %q", got)
	}
	if got := m.mustRead(t, globex, "", 0); strings.Contains(got, "acme transcript") {
		t.Fatalf("another Colony read the whole log: %q", got)
	}
	if _, err := m.put(globex, key, "overwritten", nil); err != nil {
		t.Fatal(err)
	}
	theirs := m.append(t, globex, session, dedup, "globex transcript")
	if theirs.Id == mine.Id || string(theirs.Payload) != "globex transcript" {
		t.Fatalf("a dedup key returned another Colony's event: %v", theirs)
	}
	if got, _ := m.get(t, acme, key); got != "acme secret" {
		t.Fatalf("another Colony changed the value to %q", got)
	}
}

// TestMindSeparatesRunsOfAColony is #66's acceptance: a Run's token cannot
// read, overwrite or list another Run's checkpoint, or read or write its
// transcript, in the same Colony. It needs a mindD that enforces key_prefixes
// (after v0.3.0); scripts/test-mind.sh says so with
// HIVED_TEST_MIND_KEY_PREFIXES when it runs one. Against v0.3.0 the test is
// skipped: hiveD's side, the claim, is checked by TestLayout.
func TestMindSeparatesRunsOfAColony(t *testing.T) {
	m := realMind(t)
	if os.Getenv("HIVED_TEST_MIND_KEY_PREFIXES") == "" {
		t.Skip("this mindD does not enforce key_prefixes (mindD v0.3.0); set HIVED_MIND_IMAGE to a newer one")
	}
	ctx := context.Background()
	other := m.nonce + "-other"
	mine, theirs := m.as(t, "acme"), m.asRun(t, "acme", other)
	cfg, theirCfg := m.layout.Config(m.nonce), m.layout.Config(other)

	if _, err := m.put(mine, cfg.KeyPrefix+"checkpoint", "mine", nil); err != nil {
		t.Fatal(err)
	}
	m.append(t, mine, cfg.SessionId, cfg.KeyPrefix+"1/0", "my transcript")

	denied := func(name string, err error) {
		t.Helper()
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("%s: err = %v, want PermissionDenied", name, err)
		}
	}
	_, err := theirs.KV.Get(ctx, connect.NewRequest(&kvv1.GetRequest{Namespace: m.layout.KVNamespace, Key: cfg.KeyPrefix + "checkpoint"}))
	denied("get another Run's checkpoint", err)
	_, err = m.put(theirs, cfg.KeyPrefix+"checkpoint", "overwritten", nil)
	denied("overwrite another Run's checkpoint", err)
	_, err = m.read(theirs, cfg.SessionId, 0)
	denied("read another Run's transcript", err)
	_, err = theirs.Episodic.Append(ctx, connect.NewRequest(&episodicv1.AppendRequest{
		Namespace: m.layout.EpisodicNamespace, Type: "message", Payload: []byte("x"),
		SessionId: cfg.SessionId, DedupKey: theirCfg.KeyPrefix + "1/0",
	}))
	denied("append to another Run's transcript", err)
	// A dedup key another Run's event holds is refused, so it neither
	// returns that event nor reveals more than that it is taken.
	_, err = theirs.Episodic.Append(ctx, connect.NewRequest(&episodicv1.AppendRequest{
		Namespace: m.layout.EpisodicNamespace, Type: "message", Payload: []byte("x"),
		SessionId: theirCfg.SessionId, DedupKey: cfg.KeyPrefix + "1/0",
	}))
	denied("reuse another Run's dedup key", err)
	m.append(t, theirs, theirCfg.SessionId, theirCfg.KeyPrefix+"1/0", "their transcript")
	// Listing every session returns only the Run's own.
	if all := m.mustRead(t, theirs, "", 0); strings.Contains(all, "my transcript") {
		t.Fatalf("another Run listed the transcript: %q", all)
	}

	// Scan, which a Run's token does not grant, is clipped to the prefix for
	// a token that may scan.
	g := m.layout.Grant("acme", "bot", other, time.Minute)
	g.Ops = append(g.Ops, "kv.scan")
	scanner := m.client(t, m.token(t, g))
	scan, err := scanner.KV.Scan(ctx, connect.NewRequest(&kvv1.ScanRequest{Namespace: m.layout.KVNamespace}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = scan.Close() }()
	for scan.Receive() {
		if k := scan.Msg().GetKey(); !strings.HasPrefix(k, theirCfg.KeyPrefix) {
			t.Errorf("scan returned %q, outside %q", k, theirCfg.KeyPrefix)
		}
	}
	if err := scan.Err(); err != nil {
		t.Fatal(err)
	}

	// The Run's own memory is untouched.
	if v, found := m.get(t, mine, cfg.KeyPrefix+"checkpoint"); !found || v != "mine" {
		t.Fatalf("own checkpoint = %q %v", v, found)
	}
}

func TestMindRunTokenCannotDoMore(t *testing.T) {
	m := realMind(t)
	ctx := context.Background()
	c := m.as(t, "acme")
	ns, log := m.layout.KVNamespace, m.layout.EpisodicNamespace

	denied := func(name string, err error) {
		t.Helper()
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("%s: err = %v, want PermissionDenied", name, err)
		}
	}
	_, err := c.KV.Delete(ctx, connect.NewRequest(&kvv1.DeleteRequest{Namespace: ns, Key: m.runKey("k")}))
	denied("kv delete", err)
	scan, err := c.KV.Scan(ctx, connect.NewRequest(&kvv1.ScanRequest{Namespace: ns}))
	if err == nil {
		for scan.Receive() {
		}
		err = scan.Err()
		_ = scan.Close()
	}
	denied("kv scan", err)
	tailCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tail, err := c.Episodic.Tail(tailCtx, connect.NewRequest(&episodicv1.TailRequest{Namespace: log}))
	if err == nil {
		for tail.Receive() {
		}
		err = tail.Err()
		_ = tail.Close()
	}
	denied("episodic tail", err)
	_, err = c.Episodic.Expire(ctx, connect.NewRequest(&episodicv1.ExpireRequest{
		Namespace: log, BeforeCursor: 1, MaxRows: 1, Action: episodicv1.ExpireAction_EXPIRE_ACTION_HARD_DELETE,
	}))
	denied("episodic expire", err)

	// A token for other namespace names gets nothing from the real ones.
	elsewhere, lerr := memory.NewLayout(m.endpoint, "not-"+ns, "not-"+log)
	if lerr != nil {
		t.Fatal(lerr)
	}
	outsider := m.client(t, m.token(t, elsewhere.Grant("acme", "bot", m.nonce, time.Minute)))
	_, err = outsider.KV.Get(ctx, connect.NewRequest(&kvv1.GetRequest{Namespace: ns, Key: m.runKey("k")}))
	denied("another namespace, kv", err)
	_, err = m.read(outsider, "", 0)
	denied("another namespace, episodic", err)
}

func TestMindRefusesOtherTokens(t *testing.T) {
	m := realMind(t)
	grant := m.layout.Grant("acme", "bot", m.nonce, time.Minute)

	otherKey, err := identity.NewMemoryIssuer(identity.GenerateSigningKey()).Issue(grant)
	if err != nil {
		t.Fatal(err)
	}
	// The Keeper's own token for the same Run, even when signed with the key
	// mindD trusts, names the wrong issuer.
	runToken, err := identity.NewIssuer("hive", m.key).Run(identity.RunGrant{Colony: "acme", Run: "r1", Attempt: 1, TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	short := grant
	short.TTL = time.Second
	expired := m.token(t, short)
	time.Sleep(2100 * time.Millisecond)

	for name, token := range map[string]string{
		"no token": "", "garbage": "v4.public.nonsense", "another key": otherKey,
		"a Keeper token": runToken, "expired": expired,
	} {
		c := m.client(t, token)
		_, err := c.KV.Get(context.Background(), connect.NewRequest(&kvv1.GetRequest{Namespace: m.layout.KVNamespace, Key: m.runKey("k")}))
		if connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Errorf("%s: unary err = %v, want Unauthenticated", name, err)
		}
		if _, err := m.read(c, "", 0); connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Errorf("%s: stream err = %v, want Unauthenticated", name, err)
		}
	}
}

// What the Keeper hands a Drone must work against mindD as it stands.
func TestMindAcceptsWhatBootstrapReturns(t *testing.T) {
	m := realMind(t)
	ctx := context.Background()
	s := store.NewMemoryStore()
	for _, r := range []store.Resource{
		{Kind: "AgentVersion", Colony: "acme", Name: "bot-v1", Spec: []byte(`{"agent":"bot"}`)},
		{Kind: "Run", Colony: "acme", Name: "r1", Spec: []byte(`{"agentRef":"bot"}`),
			Status: []byte(`{"phase":"RUN_PHASE_SCHEDULING","attempt":1,"agentVersionRef":"bot-v1"}`)},
	} {
		if _, err := s.Apply(ctx, r, nil); err != nil {
			t.Fatal(err)
		}
	}
	handler := api.NewDroneHandler(s, identity.NewIssuer("hive", identity.GenerateSigningKey()), nil).
		WithMemory(identity.NewMemoryIssuer(m.key), m.layout)
	boot, err := handler.Bootstrap(ctx, connect.NewRequest(&v1alpha1.BootstrapRequest{Colony: "acme", Run: "r1", Attempt: 1}))
	if err != nil {
		t.Fatal(err)
	}
	cfg := boot.Msg.Manifest.Memory
	c, err := memory.New(cfg.Endpoint, func() string { return boot.Msg.MemoryToken })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.put(c, cfg.KeyPrefix+"checkpoint", "step 1", nil); err != nil {
		t.Fatalf("put: %v", err)
	}
	if got, found := m.get(t, c, cfg.KeyPrefix+"checkpoint"); !found || got != "step 1" {
		t.Fatalf("get = %q %v", got, found)
	}
	m.append(t, c, cfg.SessionId, cfg.KeyPrefix+"1/0", "from bootstrap")
	if got := m.mustRead(t, c, cfg.SessionId, 0); got != "from bootstrap" {
		t.Fatalf("session = %q", got)
	}
}
