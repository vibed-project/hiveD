package memory_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	episodicv1 "github.com/vibed-project/hiveD/gen/mindd/episodic/v1"
	"github.com/vibed-project/hiveD/gen/mindd/episodic/v1/episodicv1connect"
	kvv1 "github.com/vibed-project/hiveD/gen/mindd/kv/v1"
	"github.com/vibed-project/hiveD/gen/mindd/kv/v1/kvv1connect"
	"github.com/vibed-project/hiveD/internal/memory"
)

type recorder struct {
	mu   sync.Mutex
	seen []string
}

func (r *recorder) add(h http.Header, proto string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen = append(r.seen, proto+" "+h.Get("Content-Type")+" "+h.Get("x-mindd-capability"))
}

type fakeKV struct {
	kvv1connect.UnimplementedKVHandler
}

func (fakeKV) Get(context.Context, *connect.Request[kvv1.GetRequest]) (*connect.Response[kvv1.GetResponse], error) {
	return connect.NewResponse(&kvv1.GetResponse{Found: true, Value: []byte("v")}), nil
}

type fakeEpisodic struct {
	episodicv1connect.UnimplementedEpisodicHandler
}

func (fakeEpisodic) Range(_ context.Context, _ *connect.Request[episodicv1.RangeRequest], s *connect.ServerStream[episodicv1.Event]) error {
	return s.Send(&episodicv1.Event{Id: "e1"})
}

// The client must speak gRPC over unencrypted HTTP/2, which is what mindD
// serves, and send the current token on unary and streaming calls alike.
func TestClientSpeaksGRPCAndSendsTheCurrentToken(t *testing.T) {
	rec := &recorder{}
	mux := http.NewServeMux()
	mux.Handle(kvv1connect.NewKVHandler(fakeKV{}))
	mux.Handle(episodicv1connect.NewEpisodicHandler(fakeEpisodic{}))
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r.Header, r.Proto)
		mux.ServeHTTP(w, r)
	}))
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true) // no HTTP/1 fallback
	srv.Config.Protocols = protocols
	srv.Start()
	defer srv.Close()

	token := "first"
	var mu sync.Mutex
	c, err := memory.New(srv.URL, func() string { mu.Lock(); defer mu.Unlock(); return token })
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	got, err := c.KV.Get(ctx, connect.NewRequest(&kvv1.GetRequest{Namespace: "n", Key: "k"}))
	if err != nil || string(got.Msg.Value) != "v" {
		t.Fatalf("Get: %v %v", got, err)
	}
	mu.Lock()
	token = "second"
	mu.Unlock()
	stream, err := c.Episodic.Range(ctx, connect.NewRequest(&episodicv1.RangeRequest{Namespace: "n"}))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for stream.Receive() {
		n++
	}
	if err := stream.Err(); err != nil || n != 1 {
		t.Fatalf("Range: %d events, %v", n, err)
	}
	_ = stream.Close()

	want := []string{"HTTP/2.0 application/grpc Bearer first", "HTTP/2.0 application/grpc Bearer second"}
	if !slices.Equal(rec.seen, want) {
		t.Fatalf("requests = %q, want %q", rec.seen, want)
	}
}

func TestClientDoesNotFollowRedirects(t *testing.T) {
	var leaked []string
	var mu sync.Mutex
	h2c := func(h http.HandlerFunc) *httptest.Server {
		s := httptest.NewUnstartedServer(h)
		p := new(http.Protocols)
		p.SetUnencryptedHTTP2(true)
		s.Config.Protocols = p
		s.Start()
		t.Cleanup(s.Close)
		return s
	}
	other := h2c(func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		leaked = append(leaked, r.Header.Get("x-mindd-capability"))
	})
	first := h2c(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	})
	c, err := memory.New(first.URL, func() string { return "secret" })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.KV.Get(context.Background(), connect.NewRequest(&kvv1.GetRequest{})); err == nil {
		t.Fatal("a redirect was treated as an answer")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(leaked) != 0 {
		t.Fatalf("the client followed the redirect, sending %q", leaked)
	}
}

func TestEndpointAndNamespaceValidation(t *testing.T) {
	for _, bad := range []string{"", "mind:7777", "grpc://mind:7777", "http://", "http://u:p@mind", "http://mind/api", "http://mind?x=1"} {
		if _, err := memory.NewLayout(bad, "", ""); err == nil {
			t.Errorf("endpoint %q accepted", bad)
		}
	}
	for _, bad := range []string{"*", "a*", "kv/x", "a b", "-a", strings.Repeat("a", 64)} {
		if _, err := memory.NewLayout("http://mind:7777", bad, ""); err == nil {
			t.Errorf("kv namespace %q accepted", bad)
		}
		if _, err := memory.NewLayout("http://mind:7777", "", bad); err == nil {
			t.Errorf("episodic namespace %q accepted", bad)
		}
	}
	if _, err := memory.New("http://mind:7777", nil); err == nil {
		t.Error("a client without a token source was accepted")
	}
}

func TestLayout(t *testing.T) {
	l, err := memory.NewLayout("http://mind:7777", "", "")
	if err != nil {
		t.Fatal(err)
	}
	g := l.Grant("acme", "bot", "uid-1", time.Hour)
	if g.Tenant != "acme" || g.Agent != "bot" || g.TTL != time.Hour {
		t.Fatalf("grant = %+v", g)
	}
	// Stated here independently of the code: widening it needs a decision.
	if want := []string{"kv/hived-state", "episodic/hived-transcripts"}; !slices.Equal(g.Namespaces, want) {
		t.Fatalf("namespaces = %v", g.Namespaces)
	}
	if want := []string{"kv.get", "kv.put", "episodic.append", "episodic.range"}; !slices.Equal(g.Ops, want) {
		t.Fatalf("ops = %v", g.Ops)
	}
	// Each Run is confined to its own keys and its own transcript session.
	want := map[string][]string{"kv/hived-state": {"run/uid-1/"}, "episodic/hived-transcripts": {"run/uid-1"}}
	if len(g.KeyPrefixes) != len(want) {
		t.Fatalf("key prefixes = %v", g.KeyPrefixes)
	}
	for ns, p := range want {
		if !slices.Equal(g.KeyPrefixes[ns], p) {
			t.Fatalf("key prefixes = %v, want %v", g.KeyPrefixes, want)
		}
	}
	g.Ops[0] = "*"
	g.KeyPrefixes["kv/hived-state"][0] = ""
	if again := l.Grant("acme", "bot", "uid-1", time.Hour); again.Ops[0] != "kv.get" || again.KeyPrefixes["kv/hived-state"][0] != "run/uid-1/" {
		t.Fatal("a caller can change what later grants allow")
	}
	c := l.Config("uid-1")
	if c.Endpoint != "http://mind:7777" || c.KeyPrefix != "run/uid-1/" || c.SessionId != "run/uid-1" ||
		c.KvNamespace != "hived-state" || c.EpisodicNamespace != "hived-transcripts" {
		t.Fatalf("config = %v", c)
	}
}

// The vendored files are copies of a mindD release. An edit would silently
// make hiveD's client disagree with the server it talks to.
func TestVendoredProtoIsUnmodified(t *testing.T) {
	root := filepath.Join("..", "..", "third_party", "mindd")
	readme, err := os.ReadFile(filepath.Join(root, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]string{}
	for _, m := range regexp.MustCompile(`(?m)^    ([0-9a-f]{64})  (\S+)$`).FindAllStringSubmatch(string(readme), -1) {
		listed[m[2]] = m[1]
	}
	files, err := filepath.Glob(filepath.Join(root, "proto", "mindd", "*", "v1", "*.proto"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 || len(files) != len(listed) {
		t.Fatalf("%d files, %d checksums", len(files), len(listed))
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		rel, err := filepath.Rel(root, f)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(b)
		if got := hex.EncodeToString(sum[:]); listed[filepath.ToSlash(rel)] != got {
			t.Errorf("%s does not match its checksum in third_party/mindd/README.md", rel)
		}
	}
}
