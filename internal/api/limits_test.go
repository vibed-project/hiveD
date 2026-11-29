package api

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/structpb"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	v1alpha1connect "github.com/vibed-project/hiveD/gen/hived/v1alpha1/hivedv1alpha1connect"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/store"
)

// A request is read before its token is checked, so the size limit is what
// stops an unauthenticated caller, such as code in a Cell, from making the
// Keeper hold arbitrarily large requests in memory.
func TestRequestSizeIsLimitedBeforeAuthentication(t *testing.T) {
	key := identity.GenerateSigningKey()
	verifier, err := identity.NewTokenVerifier("test", key.Public())
	if err != nil {
		t.Fatal(err)
	}
	s := store.NewMemoryStore()
	srv := httptest.NewServer(NewHandler(s, s, verifier, quietLogger(), nil,
		WithDroneService(NewDroneHandler(s, identity.NewIssuer("test", key), nil))))
	defer srv.Close()

	send := func(size int) map[string]error {
		payload, err := structpb.NewStruct(map[string]any{"x": strings.Repeat("a", size)})
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		_, runErr := v1alpha1connect.NewRunServiceClient(http.DefaultClient, srv.URL).Apply(ctx,
			connect.NewRequest(&v1alpha1.ApplyRunRequest{Object: &v1alpha1.Run{Spec: &v1alpha1.RunSpec{Input: payload}}}))
		_, eventErr := v1alpha1connect.NewEventServiceClient(http.DefaultClient, srv.URL).Append(ctx,
			connect.NewRequest(&v1alpha1.AppendEventRequest{Object: &v1alpha1.Event{Payload: payload}}))
		_, droneErr := v1alpha1connect.NewDroneServiceClient(http.DefaultClient, srv.URL).Finish(ctx,
			connect.NewRequest(&v1alpha1.FinishRequest{Result: payload}))
		return map[string]error{"RunService": runErr, "EventService": eventErr, "DroneService": droneErr}
	}
	for name, err := range send(1000) {
		if connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Errorf("%s, small request: err = %v, want Unauthenticated", name, err)
		}
	}
	for name, err := range send(maxRequestBytes + 1) {
		if connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Errorf("%s, oversized request: code = %v, want ResourceExhausted", name, connect.CodeOf(err))
		}
	}
}

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }
