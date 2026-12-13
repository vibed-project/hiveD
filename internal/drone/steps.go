package drone

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"connectrpc.com/connect"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	v1alpha1connect "github.com/vibed-project/hiveD/gen/hived/v1alpha1/hivedv1alpha1connect"
)

// toolClient is the part of ToolBrokerService the Drone calls.
type toolClient = v1alpha1connect.ToolBrokerServiceClient

// maxInternalRetries bounds the retries of a Broker error that says the call
// was not sent.
const maxInternalRetries = 3

// listTools asks the Broker which tools the Run may use. The Keeper may be
// away, or a tool server down, so it asks again until the Run ends.
func (d *Drone) listTools(ctx context.Context, m *v1alpha1.RunManifest) ([]ToolSpec, error) {
	if m.GetToolBrokerUrl() == "" {
		return nil, nil
	}
	client := d.cfg.Broker(m.GetToolBrokerUrl())
	for n := 0; ; n++ {
		res, err := client.ListRunTools(ctx, connect.NewRequest(&v1alpha1.ListRunToolsRequest{Colony: d.cfg.Colony, Run: d.cfg.Run}))
		if err == nil {
			var out []ToolSpec
			for _, t := range res.Msg.GetTools() {
				out = append(out, ToolSpec{
					Name: t.GetName(), Description: t.GetDescription(),
					Schema: t.GetInputSchema().AsMap(), Repeatable: t.GetRepeatable(),
				})
			}
			return out, nil
		}
		if connect.CodeOf(err) == connect.CodeFailedPrecondition {
			if stop := d.stopped(ctx); stop != nil {
				return nil, stop
			}
		}
		if !transient(err) {
			return nil, &failRun{msg: "the Run's tools could not be listed: " + connect.CodeOf(err).String()}
		}
		d.log.Warn("listing tools failed; asking again", "error", err)
		if err := sleep(ctx, d.cfg.Backoff.delay(n)); err != nil {
			return nil, err
		}
	}
}

// runTool runs one tool call of the model and returns what the model is told.
// A refusal or a failure of the tool is a result the model can act on. Only a
// Run that is over, or a Keeper that cannot be asked, is an error.
func (d *Drone) runTool(ctx context.Context, m *v1alpha1.RunManifest, step int64, tc ToolCall, tools map[string]ToolSpec) (string, error) {
	if err := d.waitWhilePaused(ctx); err != nil {
		return "", err
	}
	args := map[string]any{}
	if a := tc.Function.Arguments; a != "" {
		if err := json.Unmarshal([]byte(a), &args); err != nil || args == nil {
			return toolError("invalid_arguments", "the arguments are not a JSON object"), nil
		}
	}
	if m.GetToolBrokerUrl() == "" {
		return toolError("no_tools", "this Run has no tools"), nil
	}
	spec := tools[tc.Function.Name]
	client := d.cfg.Broker(m.GetToolBrokerUrl())

	id := tc.ID
	for round := 1; ; round++ {
		content, err := d.callTool(ctx, client, step, id, tc.Function.Name, args)
		if err != nil {
			return "", err
		}
		// A tool that is safe to ask again, such as wait_run, is asked again
		// under a new call id while it says it is not done. The ids follow
		// from the model's, so a Cell that stops and resumes asks the same
		// ones and the Broker replays the answers it already gave.
		if !spec.Repeatable || !notDone(content) {
			return content, nil
		}
		id = fmt.Sprintf("%s~%d", tc.ID, round+1)
		if err := sleep(ctx, d.cfg.Backoff.Min); err != nil {
			return "", err
		}
	}
}

// notDone reports whether a tool's answer is an object that says done: false.
func notDone(content string) bool {
	var v struct {
		Done *bool `json:"done"`
	}
	return json.Unmarshal([]byte(content), &v) == nil && v.Done != nil && !*v.Done
}

func toolError(code, msg string) string {
	return string(mustJSON(map[string]any{"error": code, "message": msg}))
}

// callTool sends one call to the Broker. The same call id is used for every
// retry, so the Broker, which sends a call at most once, answers a repeat from
// its record. An answer that says the call is pending, as a call held for an
// Approval is, is asked for again until it is final: the Drone only waits,
// and the Keeper decides (ADR-0009).
func (d *Drone) callTool(ctx context.Context, client toolClient, step int64, id, name string, args map[string]any) (string, error) {
	s, err := structFrom(args)
	if err != nil {
		return toolError("invalid_arguments", "the arguments cannot be sent"), nil
	}
	internal, waits := 0, 0
	for n := 0; ; n++ {
		res, err := client.CallTool(ctx, connect.NewRequest(&v1alpha1.CallToolRequest{
			Colony: d.cfg.Colony, Run: d.cfg.Run, Attempt: d.cfg.Attempt, Step: step, CallId: id, Name: name, Arguments: s,
		}))
		if err == nil && res.Msg.GetPending() {
			if waits == 0 {
				d.log.Info("tool call is pending; asking again until it is answered", "tool", name, "call", id)
			}
			if err := sleep(ctx, d.cfg.Backoff.delay(waits)); err != nil {
				return "", err
			}
			waits++
			continue
		}
		if err == nil {
			b, merr := json.Marshal(res.Msg.GetContent().AsMap())
			if merr != nil {
				return toolError("result_unusable", "the tool's answer could not be read"), nil
			}
			return string(b), nil
		}
		if e := ended(ctx); e != nil {
			return "", e
		}
		switch connect.CodeOf(err) {
		case connect.CodeFailedPrecondition:
			// The attempt is stale, the Run is cancelled, or the tool's server
			// is not allowed. The Keeper's answer to a Heartbeat tells which.
			if stop := d.stopped(ctx); stop != nil {
				return "", stop
			}
			return toolError("tool_unavailable", "the tool cannot be used on this Keeper"), nil
		case connect.CodePermissionDenied:
			return toolError("tool_denied", "this Run may not call "+name), nil
		case connect.CodeInvalidArgument:
			return toolError("invalid_call", err.Error()), nil
		case connect.CodeInternal:
			// The Broker did not send the call.
			if internal++; internal > maxInternalRetries {
				return toolError("tool_failed", "the Keeper could not run the tool"), nil
			}
		default:
			if !transient(err) {
				return "", fmt.Errorf("drone: call tool %s: %w", name, err)
			}
			// Unavailable also means the same call is still running.
		}
		if err := sleep(ctx, d.cfg.Backoff.delay(n)); err != nil {
			return "", err
		}
	}
}

// complete asks the model for the next reply, handling what the Model
// Gateway says (ADR-0006).
func (d *Drone) complete(ctx context.Context, model Model, messages []Message, tools []ToolSpec) (Reply, error) {
	failures := 0
	for n := 0; ; n++ {
		reply, err := model.Complete(ctx, messages, tools)
		if err == nil {
			return reply, nil
		}
		if e := ended(ctx); e != nil {
			return Reply{}, e
		}
		var me *ModelError
		wait := d.cfg.Backoff.delay(n)
		switch {
		case errors.As(err, &me):
			switch {
			case me.Code == codeBudgetExhausted:
				return Reply{}, &failRun{msg: "the Run used up its token budget"}
			case me.Code == codeAttemptEnded || me.Code == codeRunCancelled:
				if stop := d.stopped(ctx); stop != nil {
					return Reply{}, stop
				}
				d.stop(errReplaced)
				return Reply{}, errReplaced
			case me.Code == codeCallInProgress:
				// A call of an earlier Cell of this Run is still running. It
				// ends, and then this one goes ahead.
			case me.Status == http.StatusTooManyRequests, me.Status >= 500, me.Status == http.StatusUnauthorized:
				if failures++; failures > d.cfg.ModelRetries {
					return Reply{}, &failRun{msg: fmt.Sprintf("the model could not be reached: %s", me.Error())}
				}
			default:
				return Reply{}, &failRun{msg: fmt.Sprintf("the model refused the request: %s", me.Error())}
			}
			wait = max(wait, me.RetryAfter)
		case isTransport(err):
			// The Keeper is away. The Run's time limit or a cancel ends this.
		default:
			if failures++; failures > d.cfg.ModelRetries {
				return Reply{}, &failRun{msg: "the model's reply could not be used: " + err.Error()}
			}
		}
		d.log.Warn("model call failed; asking again", "error", err, "wait", wait.Round(time.Millisecond))
		if err := sleep(ctx, wait); err != nil {
			return Reply{}, err
		}
	}
}

func isTransport(err error) bool {
	var t *transportError
	return errors.As(err, &t)
}
