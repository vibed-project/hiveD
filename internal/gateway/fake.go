package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// Turn is one scripted reply of the fake provider.
type Turn struct {
	Content   string         `json:"content,omitempty"`
	ToolCalls []FakeToolCall `json:"tool_calls,omitempty"`
}

// FakeToolCall is a tool call the fake provider asks for.
type FakeToolCall struct {
	Name string `json:"name"`
	// Arguments is a JSON document, as a string.
	Arguments string `json:"arguments"`
}

// Fake is a model for tests and demos. It calls nothing. It picks its reply
// by how many assistant messages the request already holds, so a Run that
// resumes with the same transcript gets the same next reply, whichever
// process serves it. Past the end of the script it answers "done".
type Fake struct {
	Script []Turn
}

// LoadFakeScript reads a JSON list of Turns.
func LoadFakeScript(path string) ([]Turn, error) {
	f, err := os.Open(path) //nolint:gosec // path is the operator's own configuration
	if err != nil {
		return nil, fmt.Errorf("gateway: open fake script: %w", err)
	}
	defer func() { _ = f.Close() }()
	d := json.NewDecoder(io.LimitReader(f, 1<<20))
	d.DisallowUnknownFields()
	var turns []Turn
	if err := d.Decode(&turns); err != nil {
		return nil, fmt.Errorf("gateway: read fake script: %w", err)
	}
	return turns, nil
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
			Role string `json:"role"`
		} `json:"messages"`
		MaxTokens           int64 `json:"max_tokens"`
		MaxCompletionTokens int64 `json:"max_completion_tokens"`
	}
	if err := json.Unmarshal(request, &req); err != nil {
		return Response{}, errors.New("gateway: fake provider: unreadable request")
	}
	n := 0
	for _, m := range req.Messages {
		if m.Role == "assistant" {
			n++
		}
	}
	turn := Turn{Content: "done"}
	if n < len(f.Script) {
		turn = f.Script[n]
	}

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
