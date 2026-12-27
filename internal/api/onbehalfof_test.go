package api

import (
	"context"
	"testing"

	"connectrpc.com/connect"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/store"
)

var (
	alice = &v1alpha1.Person{Issuer: "https://id.example.com", Subject: "alice-sub"}
	bob   = &v1alpha1.Person{Issuer: "https://id.example.com", Subject: "bob-sub"}
)

func operatorCtx(colony string, person identity.Person) context.Context {
	return identity.WithPrincipal(context.Background(), identity.Principal{
		Kind: identity.KindOperator, Subject: "op", Colony: colony, Person: person,
	})
}

func applyAgent(ctx context.Context, s store.ResourceStore, binding *v1alpha1.Person) error {
	_, err := NewAgentHandler(s).Apply(ctx, connect.NewRequest(&v1alpha1.ApplyAgentRequest{
		Object: &v1alpha1.Agent{
			Metadata: &v1alpha1.ObjectMeta{Colony: "acme", Name: "bot"},
			Spec:     &v1alpha1.AgentSpec{Description: "d", OnBehalfOf: binding},
		},
	}))
	return err
}

func person(p *v1alpha1.Person) identity.Person {
	return identity.Person{Issuer: p.GetIssuer(), Subject: p.GetSubject()}
}

func TestAgentBindingNeedsAHiveWideOperator(t *testing.T) {
	colonyOp := operatorCtx("acme", identity.Person{})
	hiveOp := operatorCtx("", identity.Person{})
	signedInAlice := operatorCtx("acme", person(alice))
	tests := []struct {
		name    string
		before  *v1alpha1.Person // applied by a hive-wide operator first; nil leaves the Agent unbound
		ctx     context.Context
		binding *v1alpha1.Person
		want    connect.Code // 0: accepted
	}{
		{"a Colony operator creates an unbound Agent", nil, colonyOp, nil, 0},
		{"a Colony operator may not bind a new Agent", nil, colonyOp, alice, connect.CodePermissionDenied},
		{"a Colony operator may not bind an existing Agent", &v1alpha1.Person{}, colonyOp, alice, connect.CodePermissionDenied},
		{"a Colony operator may not rebind", alice, colonyOp, bob, connect.CodePermissionDenied},
		{"a Colony operator may re-apply the same binding", alice, colonyOp, alice, 0},
		{"a Colony operator may remove a binding", alice, colonyOp, nil, 0},
		{"a hive-wide operator may bind", nil, hiveOp, alice, 0},
		{"a hive-wide operator may rebind", alice, hiveOp, bob, 0},
		{"a signed-in person may bind to themselves", nil, signedInAlice, alice, 0},
		{"a signed-in person may not bind to someone else", nil, signedInAlice, bob, connect.CodePermissionDenied},
		{"insecure dev auth may bind", nil, devCtx(), alice, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := store.NewMemoryStore()
			seed(t, s, []string{"acme"})
			if tc.before != nil {
				// An empty Person creates the Agent unbound.
				if err := applyAgent(hiveOp, s, nilIfEmpty(tc.before)); err != nil {
					t.Fatalf("setup: %v", err)
				}
			}
			err := applyAgent(tc.ctx, s, tc.binding)
			if tc.want == 0 {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				r, err := s.Get(context.Background(), "Agent", "acme", "bot")
				if err != nil {
					t.Fatal(err)
				}
				a, err := resourceToAgent(r)
				if err != nil {
					t.Fatal(err)
				}
				if person(a.GetSpec().GetOnBehalfOf()) != person(tc.binding) {
					t.Fatalf("stored binding %v, want %v", a.GetSpec().GetOnBehalfOf(), tc.binding)
				}
				return
			}
			if connect.CodeOf(err) != tc.want {
				t.Fatalf("err = %v, want %s", err, tc.want)
			}
		})
	}
}

func TestAgentBindingIsValidated(t *testing.T) {
	for name, p := range map[string]*v1alpha1.Person{
		"no subject":          {Issuer: "https://id.example.com"},
		"no issuer":           {Subject: "alice"},
		"relative issuer":     {Issuer: "id.example.com", Subject: "alice"},
		"plain http":          {Issuer: "http://id.example.com", Subject: "alice"},
		"issuer with a query": {Issuer: "https://id.example.com/?x=1", Subject: "alice"},
		"control character":   {Issuer: "https://id.example.com", Subject: "ali\nce"},
	} {
		t.Run(name, func(t *testing.T) {
			s := store.NewMemoryStore()
			seed(t, s, []string{"acme"})
			if err := applyAgent(devCtx(), s, p); connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Fatalf("err = %v, want InvalidArgument", err)
			}
		})
	}
	s := store.NewMemoryStore()
	seed(t, s, []string{"acme"})
	if err := applyAgent(devCtx(), s, &v1alpha1.Person{Issuer: "http://localhost:8080/realms/dev", Subject: "a"}); err != nil {
		t.Fatalf("an http issuer on loopback was refused: %v", err)
	}
}

func createRun(ctx context.Context, t *testing.T, s store.ResourceStore, status *v1alpha1.RunStatus, cancel bool) *v1alpha1.Run {
	t.Helper()
	resp, err := NewRunHandler(s).Apply(ctx, connect.NewRequest(&v1alpha1.ApplyRunRequest{
		Object: &v1alpha1.Run{
			Metadata: &v1alpha1.ObjectMeta{Colony: "acme", Name: "run-1"},
			Spec:     &v1alpha1.RunSpec{AgentRef: "bot", Cancel: cancel},
			Status:   status,
		},
	}))
	if err != nil {
		t.Fatalf("apply Run: %v", err)
	}
	return resp.Msg
}

func TestARunActsForItsCreatorOrItsAgentsBinding(t *testing.T) {
	tests := []struct {
		name    string
		binding *v1alpha1.Person
		ctx     context.Context
		want    *v1alpha1.Person
	}{
		{"nobody", nil, operatorCtx("acme", identity.Person{}), nil},
		{"the Agent's binding", alice, operatorCtx("acme", identity.Person{}), alice},
		{"the signed-in creator", nil, operatorCtx("acme", person(bob)), bob},
		{"the signed-in creator over the binding", alice, operatorCtx("acme", person(bob)), bob},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := store.NewMemoryStore()
			seed(t, s, []string{"acme"})
			if err := applyAgent(devCtx(), s, tc.binding); err != nil {
				t.Fatal(err)
			}
			// What the request says in status is ignored.
			got := createRun(tc.ctx, t, s, &v1alpha1.RunStatus{OnBehalfOf: &v1alpha1.Person{Issuer: "https://evil.example", Subject: "x"}}, false)
			if person(got.GetStatus().GetOnBehalfOf()) != person(tc.want) {
				t.Fatalf("on_behalf_of = %v, want %v", got.GetStatus().GetOnBehalfOf(), tc.want)
			}
		})
	}
}

func TestOnBehalfOfIsSetOnce(t *testing.T) {
	s := store.NewMemoryStore()
	seed(t, s, []string{"acme"})
	if err := applyAgent(devCtx(), s, alice); err != nil {
		t.Fatal(err)
	}
	createRun(operatorCtx("acme", identity.Person{}), t, s, nil, false)
	// Rebinding the Agent, or cancelling as another person, changes nothing.
	if err := applyAgent(devCtx(), s, bob); err != nil {
		t.Fatal(err)
	}
	got := createRun(operatorCtx("acme", person(bob)), t, s, nil, true)
	if !got.GetSpec().GetCancel() {
		t.Fatal("cancel was not applied")
	}
	if person(got.GetStatus().GetOnBehalfOf()) != person(alice) {
		t.Fatalf("on_behalf_of = %v after an update, want alice", got.GetStatus().GetOnBehalfOf())
	}
}

func nilIfEmpty(p *v1alpha1.Person) *v1alpha1.Person {
	if p.GetIssuer() == "" && p.GetSubject() == "" {
		return nil
	}
	return p
}
