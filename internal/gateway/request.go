package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
)

// A Cell's request is rebuilt from what the gateway checked, never forwarded
// as received. Anything not listed here is refused, because a provider field
// the gateway does not understand could choose another model, multiply the
// output, run a tool at the provider (past the Tool Broker) or make the
// provider fetch a URL, which would be a way out of a Cell that has none.
// Rebuilding also settles repeated JSON keys: the provider gets the one value
// that was checked.

type object = map[string]any

func invalid(format string, args ...any) error { return &requestError{fmt.Sprintf(format, args...)} }

type requestError struct{ msg string }

func (e *requestError) Error() string { return e.msg }

// onlyKeys refuses an object with a key outside allowed.
func onlyKeys(where string, o object, allowed ...string) error {
	var unknown []string
	for k := range o {
		if !slices.Contains(allowed, k) {
			unknown = append(unknown, strconv.Quote(truncate(k, 64)))
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	slices.Sort(unknown)
	return invalid("%s: unsupported field %s", where, strings.Join(unknown, ", "))
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func asObject(where string, v any) (object, error) {
	o, ok := v.(object)
	if !ok {
		return nil, invalid("%s must be an object", where)
	}
	return o, nil
}

func isNumber(v any) bool { _, ok := v.(json.Number); return ok }
func isString(v any) bool { _, ok := v.(string); return ok }
func isBool(v any) bool   { _, ok := v.(bool); return ok }

// positive reads a whole number of at least 1.
func positive(where string, v any) (int64, error) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, invalid("%s must be a whole number", where)
	}
	i, err := n.Int64()
	if err != nil || i < 1 {
		return 0, invalid("%s must be a whole number of at least 1", where)
	}
	return i, nil
}

// decodeRequest parses exactly one JSON object.
func decodeRequest(body []byte) (object, error) {
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber() // keep numbers exactly as sent
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, invalid("the request body is not valid JSON")
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, invalid("the request body has data after the JSON object")
	}
	return asObject("the request body", v)
}

var numberFields = []string{"temperature", "top_p", "seed", "presence_penalty", "frequency_penalty"}

var tokenLimitFields = []string{"max_tokens", "max_completion_tokens"}

var requestFields = append(append([]string{
	"model", "messages", "tools", "tool_choice", "parallel_tool_calls",
	"stop", "response_format", "reasoning_effort", "n", "stream",
}, numberFields...), tokenLimitFields...)

// checkRequest validates a Cell's request for the given model and removes
// what must not reach the provider. null is the same as absent.
func checkRequest(req object, model string) error {
	for k, v := range req {
		if v == nil {
			delete(req, k)
		}
	}
	if err := onlyKeys("request", req, requestFields...); err != nil {
		return err
	}
	if got, _ := req["model"].(string); got != model {
		return &modelError{model}
	}
	if v, ok := req["stream"]; ok {
		if v != false {
			return invalid("streaming responses are not supported")
		}
		delete(req, "stream")
	}
	if v, ok := req["n"]; ok {
		if n, err := positive("n", v); err != nil || n != 1 {
			return invalid("n must be 1")
		}
		delete(req, "n")
	}
	for _, k := range numberFields {
		if v, ok := req[k]; ok && !isNumber(v) {
			return invalid("%s must be a number", k)
		}
	}
	for _, k := range tokenLimitFields {
		if v, ok := req[k]; ok {
			if _, err := positive(k, v); err != nil {
				return err
			}
		}
	}
	if v, ok := req["parallel_tool_calls"]; ok && !isBool(v) {
		return invalid("parallel_tool_calls must be true or false")
	}
	if v, ok := req["reasoning_effort"]; ok && !isString(v) {
		return invalid("reasoning_effort must be a string")
	}
	if err := checkStop(req["stop"]); err != nil {
		return err
	}
	if err := checkResponseFormat(req["response_format"]); err != nil {
		return err
	}
	if err := checkTools(req["tools"]); err != nil {
		return err
	}
	if err := checkToolChoice(req["tool_choice"]); err != nil {
		return err
	}
	return checkMessages(req["messages"])
}

type modelError struct{ allowed string }

func (e *modelError) Error() string {
	return fmt.Sprintf("this Run may only use the model %q", e.allowed)
}

func checkStop(v any) error {
	switch s := v.(type) {
	case nil, string:
		return nil
	case []any:
		for _, x := range s {
			if !isString(x) {
				return invalid("stop must be a string or a list of strings")
			}
		}
		return nil
	}
	return invalid("stop must be a string or a list of strings")
}

func checkResponseFormat(v any) error {
	if v == nil {
		return nil
	}
	o, err := asObject("response_format", v)
	if err != nil {
		return err
	}
	switch o["type"] {
	case "text", "json_object":
		return onlyKeys("response_format", o, "type")
	case "json_schema":
		return onlyKeys("response_format", o, "type", "json_schema")
	}
	return invalid("response_format.type must be text, json_object or json_schema")
}

// checkFunction validates {"type":"function","function":{...}}.
func checkFunction(where string, v any, outer []string, inner ...string) error {
	o, err := asObject(where, v)
	if err != nil {
		return err
	}
	if o["type"] != "function" {
		return invalid("%s: only function tools are supported", where)
	}
	if err := onlyKeys(where, o, append([]string{"type", "function"}, outer...)...); err != nil {
		return err
	}
	f, err := asObject(where+".function", o["function"])
	if err != nil {
		return err
	}
	if name, _ := f["name"].(string); name == "" {
		return invalid("%s.function.name is required", where)
	}
	return onlyKeys(where+".function", f, inner...)
}

func checkTools(v any) error {
	if v == nil {
		return nil
	}
	list, ok := v.([]any)
	if !ok {
		return invalid("tools must be a list")
	}
	for i, t := range list {
		if err := checkFunction(fmt.Sprintf("tools[%d]", i), t, nil, "name", "description", "parameters", "strict"); err != nil {
			return err
		}
	}
	return nil
}

func checkToolChoice(v any) error {
	switch c := v.(type) {
	case nil:
		return nil
	case string:
		if c == "auto" || c == "none" || c == "required" {
			return nil
		}
		return invalid("tool_choice must be auto, none, required or a function")
	default:
		return checkFunction("tool_choice", c, nil, "name")
	}
}

// replyOnly are fields a provider or client library puts on a reply. A client
// sends the reply back as history, so they are dropped rather than refused,
// and never reach the provider.
var replyOnly = []string{"reasoning", "reasoning_content", "thinking", "annotations", "audio"}

// tidyMessage drops what a replayed reply carries and a request does not need:
// null fields, a reply's own extras, and the position of each tool call.
func tidyMessage(m object) {
	for k, v := range m {
		if v == nil && k != "content" {
			delete(m, k)
		}
	}
	if m["role"] != "assistant" {
		return
	}
	for _, k := range replyOnly {
		delete(m, k)
	}
	calls, _ := m["tool_calls"].([]any)
	for _, c := range calls {
		if call, ok := c.(object); ok {
			delete(call, "index")
		}
	}
}

func checkMessages(v any) error {
	list, ok := v.([]any)
	if !ok || len(list) == 0 {
		return invalid("messages must be a non-empty list")
	}
	for i, m := range list {
		where := fmt.Sprintf("messages[%d]", i)
		o, err := asObject(where, m)
		if err != nil {
			return err
		}
		tidyMessage(o)
		if err := onlyKeys(where, o, "role", "content", "name", "tool_calls", "tool_call_id", "refusal"); err != nil {
			return err
		}
		switch o["role"] {
		case "system", "developer", "user", "assistant", "tool":
		default:
			return invalid("%s.role is not supported", where)
		}
		if calls := o["tool_calls"]; calls != nil {
			cl, ok := calls.([]any)
			if !ok {
				return invalid("%s.tool_calls must be a list", where)
			}
			for j, c := range cl {
				if err := checkFunction(fmt.Sprintf("%s.tool_calls[%d]", where, j), c, []string{"id"}, "name", "arguments"); err != nil {
					return err
				}
			}
		}
		if err := checkContent(where+".content", o["content"]); err != nil {
			return err
		}
	}
	return nil
}

// checkContent allows text, and images only when their bytes are in the
// request. A remote image URL would make the provider fetch an address the
// Cell chose.
func checkContent(where string, v any) error {
	switch c := v.(type) {
	case nil, string:
		return nil
	case []any:
		for i, p := range c {
			at := fmt.Sprintf("%s[%d]", where, i)
			o, err := asObject(at, p)
			if err != nil {
				return err
			}
			switch o["type"] {
			case "text":
				if err := onlyKeys(at, o, "type", "text"); err != nil {
					return err
				}
				if !isString(o["text"]) {
					return invalid("%s.text must be a string", at)
				}
			case "image_url":
				if err := onlyKeys(at, o, "type", "image_url"); err != nil {
					return err
				}
				img, err := asObject(at+".image_url", o["image_url"])
				if err != nil {
					return err
				}
				if err := onlyKeys(at+".image_url", img, "url", "detail"); err != nil {
					return err
				}
				if url, _ := img["url"].(string); !strings.HasPrefix(url, "data:image/") {
					return invalid("%s: images must be inline data:image/ URLs; remote URLs are not allowed", at)
				}
			default:
				return invalid("%s: only text and inline images are supported", at)
			}
		}
		return nil
	}
	return invalid("%s must be a string or a list of parts", where)
}

// applyParams sets the AgentVersion's model.params. They are the operator's
// and override whatever the Cell sent.
func applyParams(req object, params map[string]string) error {
	for k, v := range params {
		switch {
		case slices.Contains(numberFields, k):
			var n json.Number
			if err := json.Unmarshal([]byte(v), &n); err != nil || n == "" {
				return fmt.Errorf("model.params.%s must be a number", k)
			}
			req[k] = n
		case slices.Contains(tokenLimitFields, k):
			n := json.Number(v)
			if _, err := positive(k, n); err != nil {
				return fmt.Errorf("model.params.%s must be a whole number of at least 1", k)
			}
			req[k] = n
		case k == "reasoning_effort":
			req[k] = v
		default:
			return fmt.Errorf("model.params.%s is not supported", truncate(k, 64))
		}
	}
	return nil
}

// clampOutput keeps the reply within the tokens a Run has left. It lowers
// every output limit in the request and adds field when there is none.
func clampOutput(req object, remaining int64, field string) {
	found := false
	for _, k := range tokenLimitFields {
		v, ok := req[k]
		if !ok {
			continue
		}
		found = true
		if n, err := positive(k, v); err != nil || n > remaining {
			req[k] = json.Number(strconv.FormatInt(remaining, 10))
		}
	}
	if !found {
		req[field] = json.Number(strconv.FormatInt(remaining, 10))
	}
}
