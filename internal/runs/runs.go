// Package runs reads and writes Run resources and their status. The Scheduler
// and the Drone service both change a Run's status, so every write here is
// conditional on the version it was computed from.
package runs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/store"
)

// Kind is the store kind of a Run.
const Kind = "Run"

// ParentLabel is the label a child Run carries with the name of its parent,
// so the children of a Run can be listed.
const ParentLabel = "hived.io/parent-run"

// Condition types the Keeper records in RunStatus.conditions.
const (
	// ConditionAttemptStarted says when the current attempt began.
	ConditionAttemptStarted = "AttemptStarted"
	// ConditionCancelRequested says when the Keeper first saw spec.cancel on
	// a Run with a live Drone.
	ConditionCancelRequested = "CancelRequested"
	// ConditionFinished marks a terminal phase that came from
	// DroneService.Finish, not from the Keeper's own judgement.
	ConditionFinished = "Finished"
)

// Run is a decoded Run resource. Status changes are made on Status and stored
// with Save.
type Run struct {
	Resource store.Resource
	Spec     *v1alpha1.RunSpec
	Status   *v1alpha1.RunStatus
}

// Decode turns a stored resource into a Run.
func Decode(r store.Resource) (*Run, error) {
	out := &Run{Resource: r, Spec: &v1alpha1.RunSpec{}, Status: &v1alpha1.RunStatus{}}
	if err := unmarshal(r.Spec, out.Spec); err != nil {
		return nil, fmt.Errorf("runs: decode spec of %s/%s: %w", r.Colony, r.Name, err)
	}
	if err := unmarshal(r.Status, out.Status); err != nil {
		return nil, fmt.Errorf("runs: decode status of %s/%s: %w", r.Colony, r.Name, err)
	}
	return out, nil
}

// New returns the resource of a Run that has not been scheduled: phase
// PENDING, attempt 0, as RunService.Apply creates one.
func New(colony, name string, spec *v1alpha1.RunSpec, labels map[string]string, onBehalfOf identity.Person) (store.Resource, error) {
	specJSON, err := protojson.Marshal(spec)
	if err != nil {
		return store.Resource{}, fmt.Errorf("runs: encode spec: %w", err)
	}
	status, err := protojson.Marshal(&v1alpha1.RunStatus{Phase: v1alpha1.RunPhase_RUN_PHASE_PENDING, OnBehalfOf: PersonProto(onBehalfOf)})
	if err != nil {
		return store.Resource{}, fmt.Errorf("runs: encode status: %w", err)
	}
	return store.Resource{
		Kind: Kind, APIVersion: store.DefaultAPIVersion, Colony: colony, Name: name,
		Labels: labels, Spec: specJSON, Status: status,
	}, nil
}

// OnBehalfOf is the person the Run acts for, or nobody.
func (r *Run) OnBehalfOf() identity.Person {
	return PersonFrom(r.Status.GetOnBehalfOf())
}

// PersonFrom converts a stored Person; nil is nobody.
func PersonFrom(p *v1alpha1.Person) identity.Person {
	return identity.Person{Issuer: p.GetIssuer(), Subject: p.GetSubject()}
}

// PersonProto converts a Person for storage; nobody is nil.
func PersonProto(p identity.Person) *v1alpha1.Person {
	if p.IsZero() {
		return nil
	}
	return &v1alpha1.Person{Issuer: p.Issuer, Subject: p.Subject}
}

// Get loads one Run.
func Get(ctx context.Context, s store.ResourceStore, colony, name string) (*Run, error) {
	r, err := s.Get(ctx, Kind, colony, name)
	if err != nil {
		return nil, err
	}
	return Decode(r)
}

// Save writes the Run's status if the Run is unchanged since it was loaded,
// and returns store.ErrConflict otherwise. On success r reflects what is
// stored.
func Save(ctx context.Context, s store.ResourceStore, r *Run) error {
	r.Status.ObservedGeneration = r.Resource.Generation
	status, err := protojson.Marshal(r.Status)
	if err != nil {
		return fmt.Errorf("runs: encode status: %w", err)
	}
	next := r.Resource
	next.Status = status
	saved, err := s.ApplyStatus(ctx, next, r.Resource.ResourceVersion)
	if err != nil {
		return err
	}
	r.Resource = saved
	return nil
}

// maxUpdateAttempts bounds Update's retries.
const maxUpdateAttempts = 10

// Update loads a Run, lets change edit its status and saves it. If the Run
// changed meanwhile it starts again, so change must check its preconditions
// every time it is called. An error from change is returned as is and nothing
// is written.
//
// Use it for a request that stays valid whatever else changed, once its
// preconditions hold. A decision based on something observed outside the Run,
// such as a Cell's state, must use Save once and give up on a conflict.
func Update(ctx context.Context, s store.ResourceStore, colony, name string, change func(*Run) error) (*Run, error) {
	var last error
	for range maxUpdateAttempts {
		r, err := Get(ctx, s, colony, name)
		if err != nil {
			return nil, err
		}
		if err := change(r); err != nil {
			return nil, err
		}
		if last = Save(ctx, s, r); last == nil {
			return r, nil
		}
		if !errors.Is(last, store.ErrConflict) {
			return nil, last
		}
	}
	return nil, last
}

// Active reports whether a Run in this phase has a Drone working on it:
// RUNNING, or WAITING_FOR_APPROVAL, which is RUNNING with a tool call held.
func Active(p v1alpha1.RunPhase) bool {
	return p == v1alpha1.RunPhase_RUN_PHASE_RUNNING || p == v1alpha1.RunPhase_RUN_PHASE_WAITING_FOR_APPROVAL
}

// Terminal reports whether a Run in this phase is finished for good.
func Terminal(p v1alpha1.RunPhase) bool {
	switch p {
	case v1alpha1.RunPhase_RUN_PHASE_SUCCEEDED, v1alpha1.RunPhase_RUN_PHASE_FAILED,
		v1alpha1.RunPhase_RUN_PHASE_CANCELLED, v1alpha1.RunPhase_RUN_PHASE_TIMED_OUT:
		return true
	default:
		return false
	}
}

// Condition returns the condition of the given type, or nil.
func Condition(s *v1alpha1.RunStatus, kind string) *v1alpha1.Condition {
	for _, c := range s.GetConditions() {
		if c.GetType() == kind {
			return c
		}
	}
	return nil
}

// SetCondition records a condition as true since at, replacing any other of
// the same type.
func SetCondition(s *v1alpha1.RunStatus, kind, reason string, at time.Time) {
	s.Conditions = slices.DeleteFunc(s.Conditions, func(c *v1alpha1.Condition) bool { return c.GetType() == kind })
	s.Conditions = append(s.Conditions, &v1alpha1.Condition{
		Type: kind, Status: "True", Reason: reason, LastTransitionTime: timestamppb.New(at),
	})
}

// Since returns when the condition of the given type was set, or the zero time.
func Since(s *v1alpha1.RunStatus, kind string) time.Time {
	if c := Condition(s, kind); c.GetLastTransitionTime() != nil {
		return c.GetLastTransitionTime().AsTime()
	}
	return time.Time{}
}

func unmarshal(data []byte, m proto.Message) error {
	if len(data) == 0 {
		return nil
	}
	return protojson.Unmarshal(data, m)
}
