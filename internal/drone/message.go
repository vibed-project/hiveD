// Package drone is the runtime inside a Cell: the default agent loop and its
// side of the Keeper contract (ADR-0001, DroneService and ToolBrokerService).
//
// The Drone makes no policy decisions. It asks the model what to do, asks the
// Tool Broker to do it, and keeps what happened in the Run's memory so that a
// replacement Cell can carry on.
package drone

import (
	"encoding/json"

	"google.golang.org/protobuf/types/known/structpb"
)

// Message is one entry of the transcript, in the shape the Model Gateway
// takes and returns.
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

// ToolCall is a call the model asked for.
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

// FunctionCall names the tool and carries its arguments as a JSON document in
// a string, as models give them.
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Checkpoint is everything a replacement Cell needs. It is saved after every
// step and after every model reply, before any tool of that reply runs.
type Checkpoint struct {
	Version int `json:"v"`
	// Messages is the whole transcript, system and input first.
	Messages []Message `json:"messages"`
}

const checkpointVersion = 1

// steps counts the model replies in the transcript. A tool call belongs to the
// step of the reply that asked for it, so the number is the same after a
// restart.
func (c Checkpoint) steps() int64 {
	var n int64
	for _, m := range c.Messages {
		if m.Role == "assistant" {
			n++
		}
	}
	return n
}

// pending returns the tool calls of the last reply that have no answer in the
// transcript yet, with the step they belong to.
func (c Checkpoint) pending() (calls []ToolCall, step int64) {
	last := -1
	for i, m := range c.Messages {
		if m.Role == "assistant" {
			last = i
		}
	}
	if last < 0 {
		return nil, 0
	}
	answered := map[string]bool{}
	for _, m := range c.Messages[last+1:] {
		if m.Role == "tool" {
			answered[m.ToolCallID] = true
		}
	}
	for _, tc := range c.Messages[last].ToolCalls {
		if !answered[tc.ID] {
			calls = append(calls, tc)
		}
	}
	return calls, c.steps() - 1
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic("drone: " + err.Error())
	}
	return b
}

func structFrom(m map[string]any) (*structpb.Struct, error) { return structpb.NewStruct(m) }
