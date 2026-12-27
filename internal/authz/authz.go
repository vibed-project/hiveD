// Package authz is the one seam hiveD's run-time access decisions go
// through (hiveD#76, vibeD ADR-0003 C.9): a request names a subject, an
// action, a resource and a context, the shape of the OpenID AuthZEN
// Authorization API. Local, the default, evaluates the Run's stored
// effective Policy (ADR-0009) as before. Narrowed adds a central PDP, asked
// over AuthZEN, that can only narrow what Local allows, and that denies when
// it does not answer.
package authz

import (
	"context"
	"fmt"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/identity"
	"github.com/vibed-project/hiveD/internal/policy"
)

// Actions a Run's requests are decided for.
const (
	// ActionToolList offers a tool to the model.
	ActionToolList = "tool.list"
	// ActionToolCall calls a tool.
	ActionToolCall = "tool.call"
	// ActionModelCall calls a model.
	ActionModelCall = "model.call"
)

// Subject is who asks: for hiveD, always a Run.
type Subject struct {
	Type       string         `json:"type"`
	ID         string         `json:"id"`
	Properties map[string]any `json:"properties,omitempty"`
}

// Action is what the subject wants to do.
type Action struct {
	Name       string         `json:"name"`
	Properties map[string]any `json:"properties,omitempty"`
}

// Resource is what the action is on: a tool or a model.
type Resource struct {
	Type       string         `json:"type"`
	ID         string         `json:"id"`
	Properties map[string]any `json:"properties,omitempty"`
}

// Request is one decision to make, in AuthZEN's shape. Its local part is
// what Local evaluates and is never sent.
type Request struct {
	Subject  Subject        `json:"subject"`
	Action   Action         `json:"action"`
	Resource Resource       `json:"resource"`
	Context  map[string]any `json:"context,omitempty"`

	local local
}

type local struct {
	policy          *v1alpha1.EffectivePolicy
	tool            *policy.Tool
	provider, model string
}

// Decision is the answer. A nil Denial allows, and a non-nil Gate then
// holds the call for a person.
type Decision struct {
	Denial *policy.Denial
	Gate   *policy.Gate
}

// Allowed reports whether the request may go ahead, perhaps after an
// Approval.
func (d Decision) Allowed() bool { return d.Denial == nil }

// Authorizer decides requests. EvaluateAll answers in the order asked.
type Authorizer interface {
	Evaluate(ctx context.Context, req Request) Decision
	EvaluateAll(ctx context.Context, reqs []Request) []Decision
}

// RunSubject is the subject for a Run: its Colony and name, with the
// Agent, version, attempt and on whose behalf it runs as properties.
func RunSubject(colony, run, agent, agentVersion string, attempt int32, onBehalfOf identity.Person) Subject {
	props := map[string]any{"colony": colony, "run": run, "agent": agent, "agent_version": agentVersion, "attempt": attempt}
	if !onBehalfOf.IsZero() {
		props["on_behalf_of"] = map[string]string{"iss": onBehalfOf.Issuer, "sub": onBehalfOf.Subject}
	}
	return Subject{Type: "run", ID: colony + "/" + run, Properties: props}
}

// ToolRequest asks whether subject may do action (ActionToolList or
// ActionToolCall) with t, under the Run's effective policy eff.
func ToolRequest(subject Subject, action string, colony string, t policy.Tool, eff *v1alpha1.EffectivePolicy) Request {
	tool := t
	return Request{
		Subject: subject,
		Action:  Action{Name: action},
		Resource: Resource{Type: "tool", ID: colony + "/" + t.String(), Properties: map[string]any{
			"tool": t.Name, "server_tool": t.ServerTool, "model_name": t.ModelName(), "risk_class": policy.RiskOf(t.RiskClass),
		}},
		local: local{policy: eff, tool: &tool},
	}
}

// ModelRequest asks whether subject may call the model provider/name.
func ModelRequest(subject Subject, provider, name string, eff *v1alpha1.EffectivePolicy) Request {
	return Request{
		Subject:  subject,
		Action:   Action{Name: ActionModelCall},
		Resource: Resource{Type: "model", ID: provider + "/" + name, Properties: map[string]any{"provider": provider, "name": name}},
		local:    local{policy: eff, provider: provider, model: name},
	}
}

// Local decides with the Run's effective Policy alone, as hiveD always has.
// It makes no network call.
type Local struct{}

// Evaluate implements Authorizer.
func (Local) Evaluate(_ context.Context, req Request) Decision { return evaluateLocal(req) }

// EvaluateAll implements Authorizer.
func (Local) EvaluateAll(_ context.Context, reqs []Request) []Decision {
	out := make([]Decision, len(reqs))
	for i, r := range reqs {
		out[i] = evaluateLocal(r)
	}
	return out
}

func evaluateLocal(req Request) Decision {
	l := req.local
	switch req.Action.Name {
	case ActionToolList:
		if l.tool == nil {
			break
		}
		return Decision{Denial: policy.CheckTool(l.policy, *l.tool)}
	case ActionToolCall:
		if l.tool == nil {
			break
		}
		if d := policy.CheckTool(l.policy, *l.tool); d != nil {
			return Decision{Denial: d}
		}
		return Decision{Gate: policy.NeedsApproval(l.policy, *l.tool)}
	case ActionModelCall:
		return Decision{Denial: policy.CheckModel(l.policy, l.provider, l.model)}
	}
	// A request hiveD did not build is not allowed.
	return Decision{Denial: &policy.Denial{Reason: fmt.Sprintf("no rule for the action %q", req.Action.Name)}}
}

var _ Authorizer = Local{}
