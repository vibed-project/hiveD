package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Turn is one scripted reply of the fake provider.
type Turn struct {
	// Content is the reply's text. {{tool.<field>}} in it is replaced as in
	// FakeToolCall.Arguments, without JSON escaping.
	Content   string         `json:"content,omitempty"`
	ToolCalls []FakeToolCall `json:"tool_calls,omitempty"`
	// DelayMS makes the reply take this long, so that a test can act while a
	// Run is in the middle of a step. At most MaxFakeDelay.
	DelayMS int `json:"delay_ms,omitempty"`
}

// FakeToolCall is a tool call the fake provider asks for.
type FakeToolCall struct {
	Name string `json:"name"`
	// Arguments is a JSON document, as a string. {{tool.<field>}} in it is
	// replaced by that field of the latest tool result in the transcript, so
	// a script can pass on what a tool returned, such as the name of a child
	// Run to wait for. The field may be a path into nested objects, such as
	// {{tool.structuredContent.greeting}} for an MCP tool's structured
	// result. A missing field becomes empty.
	Arguments string `json:"arguments"`
}

// MaxFakeDelay bounds Turn.DelayMS.
const MaxFakeDelay = time.Minute

// Fake is a model for tests and demos. It calls nothing. It picks its reply
// by how many assistant messages the request already holds, so a Run that
// resumes with the same transcript gets the same next reply, whichever
// process serves it. Past the end of the script it answers "done".
type Fake struct {
	// Script serves every model that Models does not name.
	Script []Turn
	// Models holds a script per model name (spec.model.name), so that the
	// Agents of one test can follow different scripts.
	Models map[string][]Turn
}

// LoadFakeScript reads a fake provider's script: either a JSON list of
// Turns, used for every model, or an object from model name to such a list,
// where "*" serves the models it does not name.
func LoadFakeScript(path string) (*Fake, error) {
	f, err := os.Open(path) //nolint:gosec // path is the operator's own configuration
	if err != nil {
		return nil, fmt.Errorf("gateway: open fake script: %w", err)
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("gateway: read fake script: %w", err)
	}
	decode := func(v any) error {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.DisallowUnknownFields()
		if err := d.Decode(v); err != nil {
			return fmt.Errorf("gateway: read fake script: %w", err)
		}
		return nil
	}

	out := &Fake{}
	if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && trimmed[0] == '{' {
		if err := decode(&out.Models); err != nil {
			return nil, err
		}
		if len(out.Models) == 0 {
			return nil, errors.New("gateway: read fake script: no models")
		}
		out.Script = out.Models["*"]
		delete(out.Models, "*")
	} else if err := decode(&out.Script); err != nil {
		return nil, err
	}
	for _, turns := range append([][]Turn{out.Script}, slices.Collect(maps.Values(out.Models))...) {
		for _, t := range turns {
			if t.DelayMS < 0 || time.Duration(t.DelayMS)*time.Millisecond > MaxFakeDelay {
				return nil, fmt.Errorf("gateway: read fake script: delay_ms must be between 0 and %d", MaxFakeDelay.Milliseconds())
			}
		}
	}
	return out, nil
}

// Complete implements Provider. It counts a token for roughly every four
// bytes and respects the request's output limit when counting.
func (f *Fake) Complete(ctx context.Context, request []byte) (Response, error) {
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	var req struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		MaxTokens           int64 `json:"max_tokens"`
		MaxCompletionTokens int64 `json:"max_completion_tokens"`
	}
	if err := json.Unmarshal(request, &req); err != nil {
		return Response{}, errors.New("gateway: fake provider: unreadable request")
	}
	n := 0
	var lastTool json.RawMessage
	for _, m := range req.Messages {
		switch m.Role {
		case "assistant":
			n++
		case "tool":
			lastTool = m.Content
		}
	}
	script, ok := f.Models[req.Model]
	if !ok {
		script = f.Script
	}
	turn := Turn{Content: "done"}
	if n < len(script) {
		turn = script[n]
	}
	if turn.DelayMS > 0 {
		t := time.NewTimer(time.Duration(turn.DelayMS) * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			return Response{}, ctx.Err()
		case <-t.C:
		}
	}
	fields := toolResult(lastTool)
	turn.Content = fill(turn.Content, fields, false)
	calls := make([]FakeToolCall, len(turn.ToolCalls))
	for i, c := range turn.ToolCalls {
		c.Arguments = fill(c.Arguments, fields, true)
		calls[i] = c
	}
	turn.ToolCalls = calls

	message := map[string]any{"role": "assistant", "content": turn.Content}
	finish, size := "stop", len(turn.Content)
	if len(turn.ToolCalls) > 0 {
		var calls []any
		for i, c := range turn.ToolCalls {
			calls = append(calls, map[string]any{
				"id": fmt.Sprintf("call_%d_%d", n, i), "type": "function",
				"function": map[string]any{"name": c.Name, "arguments": c.Arguments},
			})
			size += len(c.Name) + len(c.Arguments)
		}
		message["tool_calls"], finish = calls, "tool_calls"
		if strings.TrimSpace(turn.Content) == "" {
			message["content"] = nil
		}
	}
	usage := TokenCount{Input: int64(len(request)/4 + 1), Output: int64(size/4 + 1)}
	for _, limit := range []int64{req.MaxTokens, req.MaxCompletionTokens} {
		if limit > 0 && usage.Output > limit {
			usage.Output, finish = limit, "length"
		}
	}
	usage.Total = usage.Input + usage.Output
	body, err := json.Marshal(map[string]any{
		"id": fmt.Sprintf("fake-%d", n), "object": "chat.completion", "model": req.Model,
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finish}},
		"usage": map[string]any{
			"prompt_tokens": usage.Input, "completion_tokens": usage.Output, "total_tokens": usage.Total,
		},
	})
	if err != nil {
		return Response{}, err
	}
	return Response{Body: body, Usage: &usage}, nil
}

var toolField = regexp.MustCompile(`{{tool\.([A-Za-z0-9_]+(?:\.[A-Za-z0-9_]+)*)}}`)

// toolResult reads the latest tool result, which arrives as a JSON string
// holding an object. Anything else has no fields.
func toolResult(content json.RawMessage) map[string]any {
	var text string
	var fields map[string]any
	if json.Unmarshal(content, &text) == nil {
		_ = json.Unmarshal([]byte(text), &fields)
	}
	return fields
}

// fill replaces {{tool.<field>}}, where field may be a path such as
// structuredContent.greeting, with the field's value, escaped for use
// inside a JSON string when inJSON is set. A missing field becomes empty.
func fill(s string, fields map[string]any, inJSON bool) string {
	return toolField.ReplaceAllStringFunc(s, func(m string) string {
		var v any = fields
		for _, key := range strings.Split(toolField.FindStringSubmatch(m)[1], ".") {
			obj, isObject := v.(map[string]any)
			if !isObject {
				return ""
			}
			if v = obj[key]; v == nil {
				return ""
			}
		}
		text, isString := v.(string)
		if !isString {
			b, _ := json.Marshal(v)
			text = string(b)
		}
		if !inJSON {
			return text
		}
		b, _ := json.Marshal(text)
		return string(b[1 : len(b)-1])
	})
}
