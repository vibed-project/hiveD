package authz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/vibed-project/hiveD/internal/policy"
)

// AuthZEN paths, relative to the PDP's base URL.
const (
	evaluationPath  = "/access/v1/evaluation"
	evaluationsPath = "/access/v1/evaluations"
)

// PDPConfig is a central PDP reached over the AuthZEN Authorization API.
type PDPConfig struct {
	// URL is the PDP's base URL; requests go to <URL>/access/v1/evaluation
	// and <URL>/access/v1/evaluations.
	URL string
	// Name names the PDP in Events and logs, as pdp:<Name>.
	Name string
	// Token, if set, is sent as a bearer token.
	Token string
	// Timeout bounds one request. No answer in time is a denial.
	Timeout time.Duration
	// CacheTTL keeps a decision this long. Zero keeps none.
	CacheTTL time.Duration
	// Transport makes the requests. nil means http.DefaultTransport.
	Transport http.RoundTripper
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// DefaultPDPTimeout bounds a PDP request when PDPConfig.Timeout is zero.
const DefaultPDPTimeout = 2 * time.Second

// maxCache bounds the decision cache; when full it is emptied.
const maxCache = 10000

// maxAnswer bounds a PDP's answer.
const maxAnswer = 1 << 20

// Narrowed decides with Local first and then asks the PDP about whatever
// Local allows. The PDP can deny it or hold it for an Approval, never allow
// what Local denies, which it is not even asked about. A PDP that does not
// answer, or answers something unreadable, denies.
type Narrowed struct {
	cfg    PDPConfig
	by     string
	client *http.Client
	log    *slog.Logger

	mu    sync.Mutex
	cache map[string]cached
}

type cached struct {
	answer answer
	until  time.Time
}

// answer is one AuthZEN decision: decision, and a context that may carry a
// reason and hiveD's approval_required.
type answer struct {
	Decision bool `json:"decision"`
	Context  struct {
		ApprovalRequired bool            `json:"approval_required"`
		Reason           json.RawMessage `json:"reason"`
		ReasonAdmin      json.RawMessage `json:"reason_admin"`
	} `json:"context"`
}

// NewNarrowed checks cfg and returns the Authorizer that asks the PDP.
func NewNarrowed(cfg PDPConfig, log *slog.Logger) (*Narrowed, error) {
	u, err := url.Parse(cfg.URL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("authz: the PDP URL must look like https://pdp.example.org")
	}
	if cfg.Token != "" && u.Scheme != "https" && !loopback(u.Hostname()) {
		return nil, errors.New("authz: refusing to send the PDP token over plain http; use https")
	}
	if cfg.Name == "" {
		cfg.Name = u.Hostname()
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultPDPTimeout
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if log == nil {
		log = slog.Default()
	}
	cfg.URL = strings.TrimSuffix(cfg.URL, "/")
	transport := cfg.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	return &Narrowed{
		cfg: cfg, by: "pdp:" + cfg.Name, log: log,
		client: &http.Client{
			Transport: transport,
			// A redirect could send the request, and the token, elsewhere.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		cache: map[string]cached{},
	}, nil
}

func loopback(h string) bool { return h == "localhost" || h == "127.0.0.1" || h == "::1" }

// By is how Events name this PDP: pdp:<name>. A Policy's name cannot
// contain a colon, so it never looks like one.
func (n *Narrowed) By() string { return n.by }

// Evaluate implements Authorizer.
func (n *Narrowed) Evaluate(ctx context.Context, req Request) Decision {
	return n.EvaluateAll(ctx, []Request{req})[0]
}

// EvaluateAll implements Authorizer, asking the PDP once for every request
// Local allows and the cache does not answer.
func (n *Narrowed) EvaluateAll(ctx context.Context, reqs []Request) []Decision {
	out := Local{}.EvaluateAll(ctx, reqs)
	var ask []int
	var keys []string
	now := n.cfg.Now()
	for i, r := range reqs {
		if !out[i].Allowed() {
			continue
		}
		key, err := cacheKey(r)
		if err != nil {
			out[i] = n.deny(r, "the request could not be encoded")
			continue
		}
		if a, ok := n.cached(key, now); ok {
			out[i] = n.apply(r, out[i], a, true)
			continue
		}
		ask = append(ask, i)
		keys = append(keys, key)
	}
	if len(ask) == 0 {
		return out
	}
	sent := make([]Request, len(ask))
	for j, i := range ask {
		sent[j] = reqs[i]
	}
	answers, err := n.ask(ctx, sent)
	if err != nil {
		n.log.Warn("pdp: no decision; denying", "pdp", n.cfg.Name, "requests", len(sent), "error", err)
		for _, i := range ask {
			out[i] = n.deny(reqs[i], "the PDP did not answer")
		}
		return out
	}
	for j, i := range ask {
		n.store(keys[j], answers[j], now)
		out[i] = n.apply(reqs[i], out[i], answers[j], false)
	}
	return out
}

// apply narrows Local's decision d by the PDP's answer a.
func (n *Narrowed) apply(r Request, d Decision, a answer, fromCache bool) Decision {
	reason := a.reason()
	n.log.Info("pdp decision", "pdp", n.cfg.Name, "subject", r.Subject.ID, "action", r.Action.Name,
		"resource", r.Resource.ID, "decision", a.Decision, "approval_required", a.Context.ApprovalRequired,
		"reason", reason, "cached", fromCache)
	if !a.Decision {
		if reason == "" {
			reason = "the PDP denied it"
		}
		return Decision{Denial: &policy.Denial{Policy: n.by, Reason: reason}}
	}
	if a.Context.ApprovalRequired && r.Action.Name == ActionToolCall && d.Gate == nil {
		d.Gate = &policy.Gate{Policy: n.by, Timeout: policy.DefaultApprovalTimeout}
	}
	return d
}

func (n *Narrowed) deny(r Request, reason string) Decision {
	n.log.Info("pdp decision", "pdp", n.cfg.Name, "subject", r.Subject.ID, "action", r.Action.Name,
		"resource", r.Resource.ID, "decision", false, "reason", reason)
	return Decision{Denial: &policy.Denial{Policy: n.by, Reason: reason}}
}

// reason is the PDP's reason, as a string or an AuthZEN map of languages.
func (a answer) reason() string {
	for _, raw := range []json.RawMessage{a.Context.Reason, a.Context.ReasonAdmin} {
		if len(raw) == 0 {
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) == nil && s != "" {
			return bounded(s)
		}
		var m map[string]string
		if json.Unmarshal(raw, &m) == nil {
			if s := m["en"]; s != "" {
				return bounded(s)
			}
			for _, s := range m {
				if s != "" {
					return bounded(s)
				}
			}
		}
	}
	return ""
}

func bounded(s string) string {
	const max = 512
	if len(s) > max {
		s = s[:max]
	}
	return strings.ToValidUTF8(s, "")
}

func cacheKey(r Request) (string, error) {
	b, err := json.Marshal(r)
	return string(b), err
}

func (n *Narrowed) cached(key string, now time.Time) (answer, bool) {
	if n.cfg.CacheTTL <= 0 {
		return answer{}, false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	c, ok := n.cache[key]
	if !ok || !now.Before(c.until) {
		return answer{}, false
	}
	return c.answer, true
}

func (n *Narrowed) store(key string, a answer, now time.Time) {
	if n.cfg.CacheTTL <= 0 {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.cache) >= maxCache {
		n.cache = map[string]cached{}
	}
	n.cache[key] = cached{answer: a, until: now.Add(n.cfg.CacheTTL)}
}

// ask sends one AuthZEN evaluation, or a batch for several.
func (n *Narrowed) ask(ctx context.Context, reqs []Request) ([]answer, error) {
	ctx, cancel := context.WithTimeout(ctx, n.cfg.Timeout)
	defer cancel()
	if len(reqs) == 1 {
		var a answer
		if err := n.post(ctx, evaluationPath, reqs[0], &a); err != nil {
			return nil, err
		}
		return []answer{a}, nil
	}
	var res struct {
		Evaluations []answer `json:"evaluations"`
	}
	if err := n.post(ctx, evaluationsPath, struct {
		Evaluations []Request `json:"evaluations"`
	}{reqs}, &res); err != nil {
		return nil, err
	}
	if len(res.Evaluations) != len(reqs) {
		return nil, fmt.Errorf("asked %d, answered %d", len(reqs), len(res.Evaluations))
	}
	return res.Evaluations, nil
}

func (n *Narrowed) post(ctx context.Context, path string, body, into any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.cfg.URL+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if n.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+n.cfg.Token)
	}
	res, err := n.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("the PDP answered %s", res.Status)
	}
	dec := json.NewDecoder(io.LimitReader(res.Body, maxAnswer))
	if err := dec.Decode(into); err != nil {
		return fmt.Errorf("the PDP's answer: %w", err)
	}
	return nil
}

var _ Authorizer = (*Narrowed)(nil)
