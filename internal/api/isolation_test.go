package api

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	v1alpha1connect "github.com/vibed-project/hiveD/gen/hived/v1alpha1/hivedv1alpha1connect"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/store"
)

// The Colony isolation suite drives the mounted Keeper handler over HTTP with
// real PASETO tokens, so the interceptor, authorization and colony scoping
// are all on the path. It runs against the memory store here and against
// Postgres in isolation_postgres_test.go (build tag integration).
//
// The cross-colony assertions do not rely on timing. Both stores deliver a
// kind's Watch events in resource_version order, so the suite writes to the
// colony the caller must not see first and to its own colony second: by the
// time the second event arrives, a leaked first one would already have been
// received.

func TestColonyIsolation_MemoryStore(t *testing.T) {
	runColonyIsolationSuite(t, func(t *testing.T) (store.ResourceStore, store.EventStore) {
		s := store.NewMemoryStore()
		return s, s
	})
}

// isolationTimeout bounds every wait on a Watch stream. The stores poll every
// 250ms, so this is generous even for a slow CI runner.
const isolationTimeout = 15 * time.Second

func runColonyIsolationSuite(t *testing.T, newStores func(t *testing.T) (store.ResourceStore, store.EventStore)) {
	cases := map[string]func(*testing.T, *isolationEnv){
		"watch":      testWatchIsolation,
		"list":       testListIsolation,
		"run writes": testRunWriteIsolation,
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			rs, es := newStores(t)
			run(t, newIsolationEnv(t, rs, es))
		})
	}
}

type isolationEnv struct {
	rs  store.ResourceStore
	srv *httptest.Server
	// Authorization header values.
	acme, hive, runTok, bootstrapTok string
	// seq makes the names of resources created during a test unique.
	seq int
}

func newIsolationEnv(t *testing.T, rs store.ResourceStore, es store.EventStore) *isolationEnv {
	t.Helper()
	seed(t, rs, []string{"acme", "other"}, "bot")
	for _, c := range []string{"acme", "other"} {
		if _, err := NewAgentVersionHandler(rs).Apply(devCtx(), connect.NewRequest(&v1alpha1.ApplyAgentVersionRequest{
			Object: &v1alpha1.AgentVersion{Metadata: &v1alpha1.ObjectMeta{Colony: c, Name: "bot-v1"},
				Spec: &v1alpha1.AgentVersionSpec{Agent: "bot", Version: "v1"}},
		})); err != nil {
			t.Fatalf("seed agentversion: %v", err)
		}
		if _, err := NewRunHandler(rs).Apply(devCtx(), connect.NewRequest(&v1alpha1.ApplyRunRequest{
			Object: &v1alpha1.Run{Metadata: &v1alpha1.ObjectMeta{Colony: c, Name: "run-1"}, Spec: &v1alpha1.RunSpec{AgentRef: "bot"}},
		})); err != nil {
			t.Fatalf("seed run: %v", err)
		}
		if _, err := NewPolicyHandler(rs).Apply(devCtx(), connect.NewRequest(&v1alpha1.ApplyPolicyRequest{
			Object: &v1alpha1.Policy{Metadata: &v1alpha1.ObjectMeta{Colony: c, Name: "careful"}},
		})); err != nil {
			t.Fatalf("seed policy: %v", err)
		}
	}

	key := identity.GenerateSigningKey()
	verifier, err := identity.NewTokenVerifier("test", key.Public())
	if err != nil {
		t.Fatal(err)
	}
	issuer := identity.NewIssuer("test", key)
	tok := func(s string, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return "Bearer " + s
	}
	env := &isolationEnv{
		rs:   rs,
		acme: tok(issuer.Operator(identity.OperatorGrant{Subject: "alice", Colony: "acme", TTL: time.Hour})),
		hive: tok(issuer.Operator(identity.OperatorGrant{Subject: "root", AllColonies: true, TTL: time.Hour})),
		runTok: tok(issuer.Run(identity.RunGrant{
			Colony: "acme", Run: "run-1", Attempt: 1, TTL: time.Hour,
		})),
		bootstrapTok: tok(issuer.Bootstrap(identity.RunGrant{
			Colony: "acme", Run: "run-1", Attempt: 1, TTL: time.Minute,
		})),
	}
	env.srv = httptest.NewServer(NewHandler(rs, es, verifier, slog.New(slog.NewTextHandler(io.Discard, nil)), nil))
	t.Cleanup(env.srv.Close)
	return env
}

func (e *isolationEnv) nextName(prefix string) string {
	e.seq++
	return fmt.Sprintf("%s-%d", prefix, e.seq)
}

// colonyKind is one colony-scoped kind, reached through its generated client.
type colonyKind struct {
	name string
	// seeded is the name newIsolationEnv gave this kind in every colony.
	seeded string
	list   func(ctx context.Context, e *isolationEnv, auth string, opts *v1alpha1.ListOptions) ([]*v1alpha1.ObjectMeta, int64, error)
	watch  func(ctx context.Context, e *isolationEnv, auth string, opts *v1alpha1.ListOptions, since int64) *watchStream
	// create writes a new resource of this kind as the dev principal, so the
	// write itself is never what a test is checking.
	create func(t *testing.T, e *isolationEnv, colony, name string)
}

func withAuth[T any](req *connect.Request[T], auth string) *connect.Request[T] {
	if auth != "" {
		req.Header().Set("Authorization", auth)
	}
	return req
}

var colonyKinds = []colonyKind{
	{
		name:   "Agent",
		seeded: "bot",
		list: func(ctx context.Context, e *isolationEnv, auth string, opts *v1alpha1.ListOptions) ([]*v1alpha1.ObjectMeta, int64, error) {
			res, err := v1alpha1connect.NewAgentServiceClient(e.srv.Client(), e.srv.URL).List(ctx,
				withAuth(connect.NewRequest(&v1alpha1.ListAgentsRequest{Options: opts}), auth))
			if err != nil {
				return nil, 0, err
			}
			var out []*v1alpha1.ObjectMeta
			for _, item := range res.Msg.Items {
				out = append(out, item.GetMetadata())
			}
			return out, res.Msg.GetListMeta().GetResourceVersion(), nil
		},
		watch: func(ctx context.Context, e *isolationEnv, auth string, opts *v1alpha1.ListOptions, since int64) *watchStream {
			return drainWatch(ctx, func() (*connect.ServerStreamForClient[v1alpha1.AgentWatchEvent], error) {
				return v1alpha1connect.NewAgentServiceClient(e.srv.Client(), e.srv.URL).Watch(ctx,
					withAuth(connect.NewRequest(&v1alpha1.WatchAgentsRequest{Options: opts, SinceResourceVersion: since}), auth))
			}, func(ev *v1alpha1.AgentWatchEvent) *v1alpha1.ObjectMeta { return ev.GetObject().GetMetadata() })
		},
		create: func(t *testing.T, e *isolationEnv, colony, name string) {
			t.Helper()
			if _, err := NewAgentHandler(e.rs).Apply(devCtx(), connect.NewRequest(&v1alpha1.ApplyAgentRequest{
				Object: &v1alpha1.Agent{Metadata: &v1alpha1.ObjectMeta{Colony: colony, Name: name}},
			})); err != nil {
				t.Fatalf("create Agent %s/%s: %v", colony, name, err)
			}
		},
	},
	{
		name:   "AgentVersion",
		seeded: "bot-v1",
		list: func(ctx context.Context, e *isolationEnv, auth string, opts *v1alpha1.ListOptions) ([]*v1alpha1.ObjectMeta, int64, error) {
			res, err := v1alpha1connect.NewAgentVersionServiceClient(e.srv.Client(), e.srv.URL).List(ctx,
				withAuth(connect.NewRequest(&v1alpha1.ListAgentVersionsRequest{Options: opts}), auth))
			if err != nil {
				return nil, 0, err
			}
			var out []*v1alpha1.ObjectMeta
			for _, item := range res.Msg.Items {
				out = append(out, item.GetMetadata())
			}
			return out, res.Msg.GetListMeta().GetResourceVersion(), nil
		},
		watch: func(ctx context.Context, e *isolationEnv, auth string, opts *v1alpha1.ListOptions, since int64) *watchStream {
			return drainWatch(ctx, func() (*connect.ServerStreamForClient[v1alpha1.AgentVersionWatchEvent], error) {
				return v1alpha1connect.NewAgentVersionServiceClient(e.srv.Client(), e.srv.URL).Watch(ctx,
					withAuth(connect.NewRequest(&v1alpha1.WatchAgentVersionsRequest{Options: opts, SinceResourceVersion: since}), auth))
			}, func(ev *v1alpha1.AgentVersionWatchEvent) *v1alpha1.ObjectMeta {
				return ev.GetObject().GetMetadata()
			})
		},
		create: func(t *testing.T, e *isolationEnv, colony, name string) {
			t.Helper()
			if _, err := NewAgentVersionHandler(e.rs).Apply(devCtx(), connect.NewRequest(&v1alpha1.ApplyAgentVersionRequest{
				Object: &v1alpha1.AgentVersion{Metadata: &v1alpha1.ObjectMeta{Colony: colony, Name: name},
					Spec: &v1alpha1.AgentVersionSpec{Agent: "bot", Version: name}},
			})); err != nil {
				t.Fatalf("create AgentVersion %s/%s: %v", colony, name, err)
			}
		},
	},
	{
		name:   "Run",
		seeded: "run-1",
		list: func(ctx context.Context, e *isolationEnv, auth string, opts *v1alpha1.ListOptions) ([]*v1alpha1.ObjectMeta, int64, error) {
			res, err := v1alpha1connect.NewRunServiceClient(e.srv.Client(), e.srv.URL).List(ctx,
				withAuth(connect.NewRequest(&v1alpha1.ListRunsRequest{Options: opts}), auth))
			if err != nil {
				return nil, 0, err
			}
			var out []*v1alpha1.ObjectMeta
			for _, item := range res.Msg.Items {
				out = append(out, item.GetMetadata())
			}
			return out, res.Msg.GetListMeta().GetResourceVersion(), nil
		},
		watch: func(ctx context.Context, e *isolationEnv, auth string, opts *v1alpha1.ListOptions, since int64) *watchStream {
			return drainWatch(ctx, func() (*connect.ServerStreamForClient[v1alpha1.RunWatchEvent], error) {
				return v1alpha1connect.NewRunServiceClient(e.srv.Client(), e.srv.URL).Watch(ctx,
					withAuth(connect.NewRequest(&v1alpha1.WatchRunsRequest{Options: opts, SinceResourceVersion: since}), auth))
			}, func(ev *v1alpha1.RunWatchEvent) *v1alpha1.ObjectMeta { return ev.GetObject().GetMetadata() })
		},
		create: func(t *testing.T, e *isolationEnv, colony, name string) {
			t.Helper()
			if _, err := NewRunHandler(e.rs).Apply(devCtx(), connect.NewRequest(&v1alpha1.ApplyRunRequest{
				Object: &v1alpha1.Run{Metadata: &v1alpha1.ObjectMeta{Colony: colony, Name: name}, Spec: &v1alpha1.RunSpec{AgentRef: "bot"}},
			})); err != nil {
				t.Fatalf("create Run %s/%s: %v", colony, name, err)
			}
		},
	},
	{
		name:   "Policy",
		seeded: "careful",
		list: func(ctx context.Context, e *isolationEnv, auth string, opts *v1alpha1.ListOptions) ([]*v1alpha1.ObjectMeta, int64, error) {
			res, err := v1alpha1connect.NewPolicyServiceClient(e.srv.Client(), e.srv.URL).List(ctx,
				withAuth(connect.NewRequest(&v1alpha1.ListPoliciesRequest{Options: opts}), auth))
			if err != nil {
				return nil, 0, err
			}
			var out []*v1alpha1.ObjectMeta
			for _, item := range res.Msg.Items {
				out = append(out, item.GetMetadata())
			}
			return out, res.Msg.GetListMeta().GetResourceVersion(), nil
		},
		watch: func(ctx context.Context, e *isolationEnv, auth string, opts *v1alpha1.ListOptions, since int64) *watchStream {
			return drainWatch(ctx, func() (*connect.ServerStreamForClient[v1alpha1.PolicyWatchEvent], error) {
				return v1alpha1connect.NewPolicyServiceClient(e.srv.Client(), e.srv.URL).Watch(ctx,
					withAuth(connect.NewRequest(&v1alpha1.WatchPoliciesRequest{Options: opts, SinceResourceVersion: since}), auth))
			}, func(ev *v1alpha1.PolicyWatchEvent) *v1alpha1.ObjectMeta { return ev.GetObject().GetMetadata() })
		},
		create: func(t *testing.T, e *isolationEnv, colony, name string) {
			t.Helper()
			if _, err := NewPolicyHandler(e.rs).Apply(devCtx(), connect.NewRequest(&v1alpha1.ApplyPolicyRequest{
				Object: &v1alpha1.Policy{Metadata: &v1alpha1.ObjectMeta{Colony: colony, Name: name}},
			})); err != nil {
				t.Fatalf("create Policy %s/%s: %v", colony, name, err)
			}
		},
	},
}

// watchStream is a client Watch stream reduced to the metadata of the
// objects it delivers. Bookmarks carry no object and are dropped.
type watchStream struct {
	objects <-chan *v1alpha1.ObjectMeta
	// done receives the stream's terminal error (nil on a clean end) once
	// objects is closed.
	done <-chan error
}

// drainWatch opens the stream in its own goroutine: over HTTP/1.1 the client
// call does not return until the server sends its first message, which a
// Watch with nothing to replay only does once something changes.
func drainWatch[E any](ctx context.Context, open func() (*connect.ServerStreamForClient[E], error), meta func(*E) *v1alpha1.ObjectMeta) *watchStream {
	objects := make(chan *v1alpha1.ObjectMeta, 64)
	done := make(chan error, 1)
	go func() {
		defer close(done)
		defer close(objects)
		stream, openErr := open()
		if openErr != nil {
			done <- openErr
			return
		}
		defer func() { _ = stream.Close() }()
		for stream.Receive() {
			m := meta(stream.Msg())
			if m == nil {
				continue
			}
			select {
			case objects <- m:
			case <-ctx.Done():
				done <- ctx.Err()
				return
			}
		}
		done <- stream.Err()
	}()
	return &watchStream{objects: objects, done: done}
}

// until reads objects until one named name in colony arrives and returns
// everything received up to and including it.
func (w *watchStream) until(t *testing.T, colony, name string) []*v1alpha1.ObjectMeta {
	t.Helper()
	var got []*v1alpha1.ObjectMeta
	timeout := time.After(isolationTimeout)
	for {
		select {
		case m, ok := <-w.objects:
			if !ok {
				t.Fatalf("stream ended (%v) before %s/%s arrived; received %s", <-w.done, colony, name, describe(got))
			}
			got = append(got, m)
			if m.GetColony() == colony && m.GetName() == name {
				return got
			}
		case <-timeout:
			t.Fatalf("timed out waiting for %s/%s; received %s", colony, name, describe(got))
		}
	}
}

// err waits for the stream to fail and returns its error. A stream that
// delivers an object first is a failure: a refused Watch must not leak.
func (w *watchStream) err(t *testing.T) error {
	t.Helper()
	timeout := time.After(isolationTimeout)
	for {
		select {
		case m, ok := <-w.objects:
			if ok {
				t.Fatalf("refused watch delivered %s/%s", m.GetColony(), m.GetName())
			}
			return <-w.done
		case <-timeout:
			t.Fatal("timed out waiting for the watch to be refused")
		}
	}
}

func describe(metas []*v1alpha1.ObjectMeta) string {
	out := "["
	for i, m := range metas {
		if i > 0 {
			out += " "
		}
		out += m.GetColony() + "/" + m.GetName()
	}
	return out + "]"
}

func requireOnlyColony(t *testing.T, colony string, metas []*v1alpha1.ObjectMeta) {
	t.Helper()
	for _, m := range metas {
		if m.GetColony() != colony {
			t.Fatalf("cross-colony leak: caller scoped to %q received %s/%s (all: %s)",
				colony, m.GetColony(), m.GetName(), describe(metas))
		}
	}
}

func testWatchIsolation(t *testing.T, e *isolationEnv) {
	for _, k := range colonyKinds {
		t.Run(k.name, func(t *testing.T) {
			// A colony-bound operator sees only its own colony, whether it
			// names it, omits the colony, or sends no options at all. A
			// label selector (ignored by Watch, a known limitation) must not
			// widen the scope either.
			for name, opts := range map[string]*v1alpha1.ListOptions{
				"named colony":   {Colony: "acme"},
				"empty colony":   {},
				"no options":     nil,
				"label selector": {Colony: "acme", LabelSelector: map[string]string{"no": "match"}},
			} {
				t.Run("bound operator, "+name+", replay and live", func(t *testing.T) {
					ctx, cancel := context.WithTimeout(context.Background(), isolationTimeout)
					defer cancel()
					w := k.watch(ctx, e, e.acme, opts, 0)
					got := w.until(t, "acme", k.seeded)
					foreign, own := e.nextName("live"), e.nextName("live")
					k.create(t, e, "other", foreign)
					k.create(t, e, "acme", own)
					got = append(got, w.until(t, "acme", own)...)
					requireOnlyColony(t, "acme", got)
				})
			}

			t.Run("bound operator, list then watch since its resource version", func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), isolationTimeout)
				defer cancel()
				items, rv, err := k.list(ctx, e, e.acme, &v1alpha1.ListOptions{Colony: "acme"})
				if err != nil {
					t.Fatalf("List: %v", err)
				}
				requireOnlyColony(t, "acme", items)
				// Changes in the other colony both before and after the list
				// resource version must stay invisible.
				k.create(t, e, "other", e.nextName("before"))
				w := k.watch(ctx, e, e.acme, &v1alpha1.ListOptions{Colony: "acme"}, rv)
				foreign, own := e.nextName("live"), e.nextName("live")
				k.create(t, e, "other", foreign)
				k.create(t, e, "acme", own)
				got := w.until(t, "acme", own)
				requireOnlyColony(t, "acme", got)
				if len(got) != 1 {
					t.Fatalf("watch since %d replayed %s, want only acme/%s", rv, describe(got), own)
				}
			})

			t.Run("bound operator, since zero replays only its own colony", func(t *testing.T) {
				// A cursor below every row is the widest replay there is.
				ctx, cancel := context.WithTimeout(context.Background(), isolationTimeout)
				defer cancel()
				marker := e.nextName("marker")
				k.create(t, e, "other", e.nextName("foreign"))
				k.create(t, e, "acme", marker)
				requireOnlyColony(t, "acme", k.watch(ctx, e, e.acme, &v1alpha1.ListOptions{Colony: "acme"}, 0).until(t, "acme", marker))
			})

			t.Run("bound operator, other colony is denied", func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), isolationTimeout)
				defer cancel()
				for _, since := range []int64{0, 1} {
					err := k.watch(ctx, e, e.acme, &v1alpha1.ListOptions{Colony: "other"}, since).err(t)
					if connect.CodeOf(err) != connect.CodePermissionDenied {
						t.Fatalf("since %d: err = %v, want PermissionDenied", since, err)
					}
				}
			})

			// A hive-wide operator token carries no colony. It may watch any
			// colony it names, one per stream, and must name one: an empty
			// colony is InvalidArgument, never "all colonies".
			t.Run("hive operator must name a colony", func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), isolationTimeout)
				defer cancel()
				for name, opts := range map[string]*v1alpha1.ListOptions{
					"empty colony":   {},
					"no options":     nil,
					"label selector": {LabelSelector: map[string]string{"no": "match"}},
				} {
					err := k.watch(ctx, e, e.hive, opts, 0).err(t)
					if connect.CodeOf(err) != connect.CodeInvalidArgument {
						t.Fatalf("%s: err = %v, want InvalidArgument", name, err)
					}
				}
			})

			t.Run("hive operator sees only the colony it names", func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), isolationTimeout)
				defer cancel()
				w := k.watch(ctx, e, e.hive, &v1alpha1.ListOptions{Colony: "other"}, 0)
				got := w.until(t, "other", k.seeded)
				foreign, own := e.nextName("live"), e.nextName("live")
				k.create(t, e, "acme", foreign)
				k.create(t, e, "other", own)
				got = append(got, w.until(t, "other", own)...)
				requireOnlyColony(t, "other", got)
			})

			t.Run("cell credentials cannot watch", func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), isolationTimeout)
				defer cancel()
				for name, auth := range map[string]string{"run": e.runTok, "bootstrap": e.bootstrapTok} {
					err := k.watch(ctx, e, auth, &v1alpha1.ListOptions{Colony: "acme"}, 0).err(t)
					if connect.CodeOf(err) != connect.CodePermissionDenied {
						t.Fatalf("%s token: err = %v, want PermissionDenied", name, err)
					}
				}
			})
		})
	}
}

func testListIsolation(t *testing.T, e *isolationEnv) {
	// A page token is a caller-supplied (colony, name) cursor. One naming
	// another colony must not move the scope there. Pages are ordered by
	// colony, so a cursor at "other" leaves nothing of acme's to return, and
	// one at "acme" leaves all of other's.
	cursorAt := func(colony string) string {
		return base64.RawURLEncoding.EncodeToString([]byte(colony + "\x00"))
	}
	for _, k := range colonyKinds {
		t.Run(k.name, func(t *testing.T) {
			ctx := context.Background()
			type call struct {
				auth string
				opts *v1alpha1.ListOptions
				// colony is the only colony the result may hold, or the
				// error code is what the call must fail with.
				colony string
				code   connect.Code
				// mayBeEmpty is set where an empty page is the right answer.
				mayBeEmpty bool
			}
			calls := map[string]call{
				"bound, named colony":      {e.acme, &v1alpha1.ListOptions{Colony: "acme"}, "acme", 0, false},
				"bound, empty colony":      {e.acme, &v1alpha1.ListOptions{}, "acme", 0, false},
				"bound, no options":        {e.acme, nil, "acme", 0, false},
				"bound, label selector":    {e.acme, &v1alpha1.ListOptions{LabelSelector: map[string]string{"no": "match"}}, "acme", 0, true},
				"bound, foreign cursor":    {e.acme, &v1alpha1.ListOptions{PageToken: cursorAt("other")}, "acme", 0, true},
				"bound, one per page":      {e.acme, &v1alpha1.ListOptions{PageSize: 1}, "acme", 0, false},
				"bound, other colony":      {e.acme, &v1alpha1.ListOptions{Colony: "other"}, "", connect.CodePermissionDenied, false},
				"hive, named colony":       {e.hive, &v1alpha1.ListOptions{Colony: "other"}, "other", 0, false},
				"hive, foreign cursor":     {e.hive, &v1alpha1.ListOptions{Colony: "other", PageToken: cursorAt("acme")}, "other", 0, false},
				"hive, empty colony":       {e.hive, &v1alpha1.ListOptions{}, "", connect.CodeInvalidArgument, false},
				"hive, no options":         {e.hive, nil, "", connect.CodeInvalidArgument, false},
				"run token":                {e.runTok, &v1alpha1.ListOptions{Colony: "acme"}, "", connect.CodePermissionDenied, false},
				"bootstrap token":          {e.bootstrapTok, &v1alpha1.ListOptions{Colony: "acme"}, "", connect.CodePermissionDenied, false},
				"no token":                 {"", &v1alpha1.ListOptions{Colony: "acme"}, "", connect.CodeUnauthenticated, false},
				"hive, invalid colony":     {e.hive, &v1alpha1.ListOptions{Colony: "Other"}, "", connect.CodeInvalidArgument, false},
				"bound, colony case trick": {e.acme, &v1alpha1.ListOptions{Colony: "ACME"}, "", connect.CodePermissionDenied, false},
			}
			for name, c := range calls {
				t.Run(name, func(t *testing.T) {
					items, _, err := k.list(ctx, e, c.auth, c.opts)
					if c.code != 0 {
						if connect.CodeOf(err) != c.code {
							t.Fatalf("err = %v, want %v", err, c.code)
						}
						return
					}
					if err != nil {
						t.Fatalf("List: %v", err)
					}
					if len(items) == 0 && !c.mayBeEmpty {
						t.Fatalf("List returned nothing, want %s's %s", c.colony, k.seeded)
					}
					requireOnlyColony(t, c.colony, items)
				})
			}
		})
	}
}

// testRunWriteIsolation covers Run writes, which are creating a Run and
// updating it, and the only update a Run accepts is setting spec.cancel.
func testRunWriteIsolation(t *testing.T, e *isolationEnv) {
	ctx := context.Background()
	client := v1alpha1connect.NewRunServiceClient(e.srv.Client(), e.srv.URL)
	apply := func(auth, colony, name string, cancel bool, ifVersion *int64) (*v1alpha1.Run, error) {
		res, err := client.Apply(ctx, withAuth(connect.NewRequest(&v1alpha1.ApplyRunRequest{
			Object: &v1alpha1.Run{
				Metadata: &v1alpha1.ObjectMeta{Colony: colony, Name: name},
				Spec:     &v1alpha1.RunSpec{AgentRef: "bot", Cancel: cancel},
			},
			IfResourceVersion: ifVersion,
		}), auth))
		if err != nil {
			return nil, err
		}
		return res.Msg, nil
	}
	stored := func(colony, name string) (store.Resource, bool) {
		r, err := e.rs.Get(ctx, "Run", colony, name)
		if err != nil {
			return store.Resource{}, false
		}
		return r, true
	}
	otherRun, ok := stored("other", "run-1")
	if !ok {
		t.Fatal("other/run-1 was not seeded")
	}
	version := otherRun.ResourceVersion

	denied := map[string]struct {
		auth, colony, name string
		cancel             bool
		ifVersion          *int64
		code               connect.Code
	}{
		"bound operator creates in other colony":          {e.acme, "other", "intruder", false, nil, connect.CodePermissionDenied},
		"bound operator cancels in other colony":          {e.acme, "other", "run-1", true, nil, connect.CodePermissionDenied},
		"bound operator cancels other run at its version": {e.acme, "other", "run-1", true, &version, connect.CodePermissionDenied},
		"bound operator, colony differs only in case":     {e.acme, "ACME", "intruder", false, nil, connect.CodePermissionDenied},
		"hive operator must name a colony":                {e.hive, "", "intruder", false, nil, connect.CodeInvalidArgument},
		"run token cannot create a Run":                   {e.runTok, "acme", "spawned", false, nil, connect.CodePermissionDenied},
		"run token cannot cancel its own Run":             {e.runTok, "acme", "run-1", true, nil, connect.CodePermissionDenied},
		"run token cannot cancel another colony's Run":    {e.runTok, "other", "run-1", true, nil, connect.CodePermissionDenied},
		"bootstrap token cannot create a Run":             {e.bootstrapTok, "acme", "spawned", false, nil, connect.CodePermissionDenied},
		"bootstrap token cannot cancel a Run":             {e.bootstrapTok, "acme", "run-1", true, nil, connect.CodePermissionDenied},
		"no token":                                        {"", "acme", "intruder", false, nil, connect.CodeUnauthenticated},
	}
	for name, c := range denied {
		t.Run(name, func(t *testing.T) {
			if _, err := apply(c.auth, c.colony, c.name, c.cancel, c.ifVersion); connect.CodeOf(err) != c.code {
				t.Fatalf("err = %v, want %v", err, c.code)
			}
		})
	}
	// Nothing a refused write named may have changed.
	for _, colony := range []string{"acme", "other", "ACME", ""} {
		for _, name := range []string{"intruder", "spawned"} {
			if _, ok := stored(colony, name); ok {
				t.Errorf("refused write created %s/%s", colony, name)
			}
		}
	}
	if r, _ := stored("other", "run-1"); r.ResourceVersion != version {
		t.Errorf("other/run-1 changed after refused writes: version %d, want %d", r.ResourceVersion, version)
	}
	if r, _ := stored("acme", "run-1"); r.ResourceVersion == 0 {
		t.Error("acme/run-1 is missing")
	} else if run, err := resourceToRun(r); err != nil || run.GetSpec().GetCancel() {
		t.Errorf("acme/run-1 was cancelled by a refused write (err %v)", err)
	}

	// The same writes succeed where the caller is allowed, which shows the
	// refusals above are about the colony and not a malformed request.
	t.Run("bound operator creates without a colony in its own", func(t *testing.T) {
		run, err := apply(e.acme, "", "mine", false, nil)
		if err != nil {
			t.Fatalf("Apply: %v", err)
		}
		if run.GetMetadata().GetColony() != "acme" {
			t.Fatalf("colony = %q, want acme", run.GetMetadata().GetColony())
		}
	})
	t.Run("bound operator cancels its own Run", func(t *testing.T) {
		run, err := apply(e.acme, "acme", "run-1", true, nil)
		if err != nil {
			t.Fatalf("Apply: %v", err)
		}
		if !run.GetSpec().GetCancel() {
			t.Fatal("cancel was not stored")
		}
	})
	t.Run("hive operator cancels a Run in the colony it names", func(t *testing.T) {
		run, err := apply(e.hive, "other", "run-1", true, &version)
		if err != nil {
			t.Fatalf("Apply: %v", err)
		}
		if run.GetMetadata().GetColony() != "other" || !run.GetSpec().GetCancel() {
			t.Fatalf("got %s/%s cancel=%v, want other/run-1 cancelled",
				run.GetMetadata().GetColony(), run.GetMetadata().GetName(), run.GetSpec().GetCancel())
		}
	})
}
