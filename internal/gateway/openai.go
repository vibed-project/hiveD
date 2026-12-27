package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// maxResponseBytes bounds a provider's reply.
const maxResponseBytes = 8 << 20

// OpenAI calls an OpenAI-compatible chat completions API, such as OpenAI's
// own, vLLM or Ollama.
type OpenAI struct {
	url    string
	key    string
	client *http.Client
}

// NewOpenAI returns a provider for the API at baseURL, such as
// "https://api.openai.com/v1" or "http://ollama:11434/v1". apiKey may be
// empty. A key is only sent over https, or to this machine.
func NewOpenAI(baseURL, apiKey string) (*OpenAI, error) {
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("gateway: the provider URL must look like https://api.openai.com/v1, without credentials or a query")
	}
	if apiKey != "" && u.Scheme != "https" && !isLoopback(u.Hostname()) {
		return nil, errors.New("gateway: refusing to send an API key over unencrypted http; use https")
	}
	if strings.ContainsAny(apiKey, " \t\r\n") {
		return nil, errors.New("gateway: the API key contains whitespace")
	}
	return &OpenAI{
		url: strings.TrimSuffix(u.String(), "/") + "/chat/completions",
		key: apiKey,
		// A redirect could send the request, and the key, somewhere else.
		client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}, nil
}

// WrapTransport puts wrap around the provider's transport, such as SPIFFE's
// mTLS for some endpoints (internal/spiffe). Call it before the first call.
func (o *OpenAI) WrapTransport(wrap func(http.RoundTripper) http.RoundTripper) {
	next := o.client.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	o.client.Transport = wrap(next)
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

var shortID = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// safeID keeps a provider's short error identifier, unless it holds the key or
// a recognisable piece of it.
func (p *OpenAI) safeID(s string) string {
	if !shortID.MatchString(s) {
		return ""
	}
	if p.key != "" && (strings.Contains(s, p.key) || (len(s) > 6 && strings.Contains(p.key, s))) {
		return ""
	}
	return s
}

// Complete implements Provider. It never retries: a retried call is billed
// again.
func (p *OpenAI) Complete(ctx context.Context, request []byte) (Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url, bytes.NewReader(request))
	if err != nil {
		return Response{}, fmt.Errorf("gateway: build provider request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if tok, ok := bearer(ctx); ok {
		req.Header.Set("Authorization", "Bearer "+tok)
	} else if p.key != "" {
		req.Header.Set("Authorization", "Bearer "+p.key)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		// A failure to connect sent nothing. Anything later may have run.
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			return Response{}, fmt.Errorf("gateway: reach provider: %w", err)
		}
		return Response{}, fmt.Errorf("%w: %w", ErrMayBeBilled, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))

	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error struct {
				Code any    `json:"code"`
				Type string `json:"type"`
			} `json:"error"`
		}
		_ = json.Unmarshal(body, &e)
		code, _ := e.Error.Code.(string)
		retry := resp.Header.Get("Retry-After")
		if !shortID.MatchString(retry) {
			retry = ""
		}
		return Response{}, &ProviderError{Status: resp.StatusCode, Code: p.safeID(code), Type: p.safeID(e.Error.Type), RetryAfter: retry}
	}
	if err != nil {
		return Response{}, fmt.Errorf("%w: read provider reply: %w", ErrMayBeBilled, err)
	}
	if len(body) > maxResponseBytes {
		return Response{}, fmt.Errorf("%w: the reply is larger than %d bytes", ErrMayBeBilled, maxResponseBytes)
	}
	var reply struct {
		Choices []json.RawMessage `json:"choices"`
		Usage   *struct {
			Prompt     int64 `json:"prompt_tokens"`
			Completion int64 `json:"completion_tokens"`
			Total      int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &reply); err != nil || len(reply.Choices) == 0 {
		return Response{}, fmt.Errorf("%w: the reply is not a chat completion", ErrMayBeBilled)
	}
	// The reply goes to the Cell, so it must never carry the key.
	if p.key != "" && bytes.Contains(body, []byte(p.key)) {
		body = bytes.ReplaceAll(body, []byte(p.key), []byte("[redacted]"))
	}
	out := Response{Body: body}
	if u := reply.Usage; u != nil {
		out.Usage = &TokenCount{Input: u.Prompt, Output: u.Completion, Total: u.Total}
	}
	return out, nil
}
