package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/store"
)

func TestModelGatewayIsServedOnlyWhenConfigured(t *testing.T) {
	status := func(opts ...Option) int {
		s := store.NewMemoryStore()
		srv := httptest.NewServer(NewHandler(s, s, identity.InsecureDevVerifier{}, quietLogger(), nil, opts...))
		defer srv.Close()
		resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if got := status(); got != http.StatusNotFound {
		t.Fatalf("without a gateway: %d", got)
	}
	stand := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	if got := status(WithModelGateway(stand)); got != http.StatusTeapot {
		t.Fatalf("with a gateway: %d", got)
	}
}

func TestAgentVersionLimitsThatCannotBeEnforcedAreRefused(t *testing.T) {
	s := store.NewMemoryStore()
	seed(t, s, []string{"acme"}, "bot")
	h := NewAgentVersionHandler(s)
	apply := func(name string, limits *v1alpha1.LimitsSpec) error {
		_, err := h.Apply(devCtx(), connect.NewRequest(&v1alpha1.ApplyAgentVersionRequest{Object: &v1alpha1.AgentVersion{
			Metadata: &v1alpha1.ObjectMeta{Colony: "acme", Name: name},
			Spec:     &v1alpha1.AgentVersionSpec{Agent: "bot", Limits: limits},
		}}))
		return err
	}
	for name, limits := range map[string]*v1alpha1.LimitsSpec{
		"cost": {MaxCost: "0.50"}, "zero-cost": {MaxCost: "0"}, "negative": {MaxTokens: -1},
	} {
		if err := apply(name, limits); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: err = %v, want InvalidArgument", name, err)
		}
	}
	if err := apply("fine", &v1alpha1.LimitsSpec{MaxTokens: 100, MaxSteps: 3, Timeout: &durationpb.Duration{Seconds: 60}}); err != nil {
		t.Fatal(err)
	}
}
