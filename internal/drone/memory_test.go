package drone_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"connectrpc.com/connect"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	episodicv1 "github.com/vibed-project/hiveD/gen/mindd/episodic/v1"
	"github.com/vibed-project/hiveD/gen/mindd/episodic/v1/episodicv1connect"
	kvv1 "github.com/vibed-project/hiveD/gen/mindd/kv/v1"
	"github.com/vibed-project/hiveD/gen/mindd/kv/v1/kvv1connect"
	"github.com/vibed-project/hiveD/internal/drone"
	"github.com/vibed-project/hiveD/internal/memory"
)

// fakeMind speaks the parts of mindD that the Drone uses, with the same
// version and dedup rules.
type fakeMind struct {
	kvv1connect.UnimplementedKVHandler
	episodicv1connect.UnimplementedEpisodicHandler
	mu       sync.Mutex
	kv       map[string]*kvv1.GetResponse
	events   map[string]*episodicv1.Event
	capToken []string
	// different makes a repeated Append answer with another event.
	different bool
}

func (m *fakeMind) Get(_ context.Context, req *connect.Request[kvv1.GetRequest]) (*connect.Response[kvv1.GetResponse], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.capToken = append(m.capToken, req.Header().Get("x-mindd-capability"))
	if v, ok := m.kv[req.Msg.Key]; ok {
		return connect.NewResponse(v), nil
	}
	return connect.NewResponse(&kvv1.GetResponse{}), nil
}

func (m *fakeMind) Put(_ context.Context, req *connect.Request[kvv1.PutRequest]) (*connect.Response[kvv1.PutResponse], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, exists := m.kv[req.Msg.Key]
	if req.Msg.IfVersion != nil {
		var have uint64
		if exists {
			have = cur.Version
		}
		if *req.Msg.IfVersion != have {
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("version mismatch"))
		}
	}
	version := uint64(1)
	if exists {
		version = cur.Version + 1
	}
	m.kv[req.Msg.Key] = &kvv1.GetResponse{Found: true, Value: req.Msg.Value, Version: version}
	return connect.NewResponse(&kvv1.PutResponse{Version: version}), nil
}

func (m *fakeMind) Append(_ context.Context, req *connect.Request[episodicv1.AppendRequest]) (*connect.Response[episodicv1.AppendResponse], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.events[req.Msg.DedupKey]; ok {
		if m.different {
			return connect.NewResponse(&episodicv1.AppendResponse{Event: &episodicv1.Event{Payload: []byte("other")}}), nil
		}
		return connect.NewResponse(&episodicv1.AppendResponse{Event: e}), nil
	}
	e := &episodicv1.Event{Id: req.Msg.DedupKey, Payload: req.Msg.Payload, SessionId: req.Msg.SessionId}
	m.events[req.Msg.DedupKey] = e
	return connect.NewResponse(&episodicv1.AppendResponse{Event: e}), nil
}

func newMind(t *testing.T) (*fakeMind, string) {
	t.Helper()
	m := &fakeMind{kv: map[string]*kvv1.GetResponse{}, events: map[string]*episodicv1.Event{}}
	mux := http.NewServeMux()
	mux.Handle(kvv1connect.NewKVHandler(m))
	mux.Handle(episodicv1connect.NewEpisodicHandler(m))
	srv := httptest.NewUnstartedServer(mux)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	t.Cleanup(srv.Close)
	return m, srv.URL
}

func mindMemory(t *testing.T, url string, token string) *drone.MindMemory {
	t.Helper()
	c, err := memory.New(url, func() string { return token })
	if err != nil {
		t.Fatal(err)
	}
	m, err := drone.NewMindMemory(c, &v1alpha1.MemoryConfig{
		Endpoint: url, KvNamespace: "hived", EpisodicNamespace: "hived", KeyPrefix: "run/u1/", SessionId: "run/u1",
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestMindMemoryKeepsTheCheckpoint(t *testing.T) {
	mind, url := newMind(t)
	ctx := context.Background()
	m := mindMemory(t, url, "cap-1")
	if cp, err := m.Load(ctx); err != nil || cp != nil {
		t.Fatalf("a Run with no checkpoint: %v, %v", cp, err)
	}
	ref, err := m.Save(ctx, drone.Checkpoint{Messages: []drone.Message{{Role: "user", Content: "a"}}})
	if err != nil || ref != "run/u1/checkpoint@1" {
		t.Fatalf("ref %q, %v", ref, err)
	}
	if _, err := m.Save(ctx, drone.Checkpoint{Messages: []drone.Message{{Role: "user", Content: "b"}}}); err != nil {
		t.Fatal(err)
	}
	if _, ok := mind.kv["run/u1/checkpoint"]; !ok {
		t.Fatalf("keys = %v, want the checkpoint under the Run's prefix", mind.kv)
	}
	// A replacement Cell reads it.
	next := mindMemory(t, url, "cap-2")
	cp, err := next.Load(ctx)
	if err != nil || cp == nil || cp.Messages[0].Content != "b" {
		t.Fatalf("checkpoint = %v, %v", cp, err)
	}
	if mind.capToken[len(mind.capToken)-1] != "Bearer cap-2" {
		t.Fatalf("the capability token was %q", mind.capToken)
	}
}

func TestACellThatWasReplacedCannotOverwriteTheCheckpoint(t *testing.T) {
	_, url := newMind(t)
	ctx := context.Background()
	old := mindMemory(t, url, "t")
	if _, err := old.Save(ctx, drone.Checkpoint{Messages: []drone.Message{{Role: "user", Content: "old"}}}); err != nil {
		t.Fatal(err)
	}
	fresh := mindMemory(t, url, "t")
	if _, err := fresh.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := fresh.Save(ctx, drone.Checkpoint{Messages: []drone.Message{{Role: "user", Content: "new"}}}); err != nil {
		t.Fatal(err)
	}
	// The old Cell is still running and writes on top of what it last saw.
	if _, err := old.Save(ctx, drone.Checkpoint{Messages: []drone.Message{{Role: "user", Content: "stale"}}}); !errors.Is(err, drone.ErrReplaced) {
		t.Fatalf("a stale Save: %v, want ErrReplaced", err)
	}
	got, _ := mindMemory(t, url, "t").Load(ctx)
	if got.Messages[0].Content != "new" {
		t.Fatalf("the checkpoint is %q, want the replacement's", got.Messages[0].Content)
	}
}

func TestEpisodicAppendsAreIdempotentAndChecked(t *testing.T) {
	mind, url := newMind(t)
	ctx := context.Background()
	m := mindMemory(t, url, "t")
	e := drone.Event{DedupKey: "run/u1/step/0/reply", Role: "assistant", Payload: []byte(`{"a":1}`)}
	for range 2 {
		if err := m.Append(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	if len(mind.events) != 1 {
		t.Fatalf("events = %d, want 1", len(mind.events))
	}
	// A key outside the Run's prefix is never sent.
	if err := m.Append(ctx, drone.Event{DedupKey: "run/other/step/0", Payload: []byte("x")}); err == nil {
		t.Fatal("a dedup key outside the prefix was accepted")
	}
	if len(mind.events) != 1 {
		t.Fatal("the event with a foreign key was sent")
	}
	// If mindD answers with another event than was appended, the log is not
	// what the Drone thinks.
	mind.different = true
	if err := m.Append(ctx, e); err == nil {
		t.Fatal("a different event under the same key went unnoticed")
	}
}

func TestMindMemoryNeedsAKeyPrefix(t *testing.T) {
	c, err := memory.New("http://mind:7777", func() string { return "t" })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := drone.NewMindMemory(c, &v1alpha1.MemoryConfig{}); err == nil {
		t.Fatal("memory without a key prefix was accepted")
	}
}
