package drone

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Model asks a model for the next reply.
type Model interface {
	Complete(ctx context.Context, messages []Message, tools []ToolSpec) (Reply, error)
}

// ToolSpec is a tool as the model sees it.
type ToolSpec struct {
	Name        string
	Description string
	Schema      map[string]any
	// Repeatable is set for a tool whose call the Drone may repeat under a new
	// call id (wait_run).
	Repeatable bool
}

// Reply is what the model said.
type Reply struct {
	Content   string
	ToolCalls []ToolCall
}

// ModelError is a refusal or failure of the Model Gateway.
type ModelError struct {
	Status int
	// Code is the gateway's error code, such as run_token_budget_exhausted.
	Code       string
	Message    string
	RetryAfter time.Duration
}

func (e *ModelError) Error() string {
	return fmt.Sprintf("model gateway: status %d code %q: %s", e.Status, e.Code, e.Message)
}

// Codes of the Model Gateway that the Drone acts on (ADR-0006).
const (
	codeBudgetExhausted = "run_token_budget_exhausted"
	codeCallInProgress  = "call_in_progress"
	codeAttemptEnded    = "attempt_not_current"
	codeRunCancelled    = "run_cancelled"
)

// GatewayModel calls the Keeper's Model Gateway.
type GatewayModel struct {
	// URL is the manifest's model_gateway_url; the Drone appends
	// /chat/completions.
	URL    string
	Model  string
	Bearer func() string
	HTTP   *http.Client
}

const maxReplyBytes = 4 << 20

// Complete implements Model.
func (g *GatewayModel) Complete(ctx context.Context, messages []Message, tools []ToolSpec) (Reply, error) {
	body := map[string]any{"model": g.Model, "messages": messages}
	if len(tools) > 0 {
		var ts []any
		for _, t := range tools {
			ts = append(ts, map[string]any{"type": "function", "function": map[string]any{
				"name": t.Name, "description": t.Description, "parameters": t.Schema,
			}})
		}
		body["tools"] = ts
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return Reply{}, fmt.Errorf("drone: encode model request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(g.URL, "/")+"/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return Reply{}, fmt.Errorf("drone: build model request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+g.Bearer())
	client := g.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	res, err := client.Do(req)
	if err != nil {
		return Reply{}, &transportError{err}
	}
	defer func() { _ = res.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxReplyBytes))
	if err != nil {
		return Reply{}, &transportError{err}
	}
	if res.StatusCode != http.StatusOK {
		return Reply{}, modelError(res, data)
	}
	return parseReply(data)
}

// Unreachable wraps an error that means the gateway could not be reached, so
// that the Drone asks again until the Run ends. GatewayModel does this itself;
// other Models may too.
func Unreachable(err error) error { return &transportError{err} }

// transportError means the request may not have reached the gateway.
type transportError struct{ err error }

func (e *transportError) Error() string { return "model gateway unreachable: " + e.err.Error() }
func (e *transportError) Unwrap() error { return e.err }

func modelError(res *http.Response, data []byte) *ModelError {
	e := &ModelError{Status: res.StatusCode}
	var body struct {
		Error struct {
			Message string `json:"message"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &body) == nil {
		e.Code, e.Message = body.Error.Code, body.Error.Message
	}
	if s, err := strconv.Atoi(res.Header.Get("Retry-After")); err == nil && s > 0 {
		e.RetryAfter = time.Duration(s) * time.Second
	}
	return e
}

func parseReply(data []byte) (Reply, error) {
	var body struct {
		Choices []struct {
			Message struct {
				Content   json.RawMessage `json:"content"`
				ToolCalls []ToolCall      `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(data, &body); err != nil {
		return Reply{}, fmt.Errorf("drone: the model's reply is not JSON: %w", err)
	}
	if len(body.Choices) == 0 {
		return Reply{}, errors.New("drone: the model's reply has no choices")
	}
	m := body.Choices[0].Message
	r := Reply{ToolCalls: m.ToolCalls, Content: textOf(m.Content)}
	for i := range r.ToolCalls {
		r.ToolCalls[i].Type = "function"
	}
	return r, nil
}

// textOf reads content that is a string, or a list of parts of which the text
// ones are joined.
func textOf(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return ""
	}
	var b strings.Builder
	for _, p := range parts {
		if p.Type == "text" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}
