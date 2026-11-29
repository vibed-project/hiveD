package gateway_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vibed-project/hiveD/internal/gateway"
)

const apiKey = "sk-test-0123456789abcdef0123456789"

type upstream struct {
	mu      sync.Mutex
	hits    int
	headers http.Header
	path    string
	body    string
}

func serve(t *testing.T, u *upstream, h http.HandlerFunc) string {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.hits++
		u.headers, u.path, u.body = r.Header.Clone(), r.URL.Path, string(b)
		u.mu.Unlock()
		h(w, r)
	}))
	t.Cleanup(s.Close)
	return s.URL
}

func provider(t *testing.T, url, key string) *gateway.OpenAI {
	t.Helper()
	p, err := gateway.NewOpenAI(url, key)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestOpenAICall(t *testing.T) {
	u := &upstream{}
	url := serve(t, u, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"x"}}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`)
	})
	got, err := provider(t, url+"/v1/", apiKey).Complete(context.Background(), []byte(`{"a":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if u.path != "/v1/chat/completions" || u.body != `{"a":1}` || u.headers.Get("Authorization") != "Bearer "+apiKey || got.Usage == nil || got.Usage.Total != 7 {
		t.Fatalf("path %q body %q usage %+v", u.path, u.body, got.Usage)
	}
	// Keyless, as with a local Ollama.
	if _, err := provider(t, url, "").Complete(context.Background(), []byte(`{}`)); err != nil || u.headers.Get("Authorization") != "" {
		t.Fatalf("keyless: %v, header %q", err, u.headers.Get("Authorization"))
	}
}

func TestOpenAINeverLeaksTheKey(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"rejected key quoted":      {401, `{"error":{"message":"Incorrect API key provided: ` + apiKey + `","type":"auth","code":"invalid_api_key"}}`},
		"key as an error code":     {400, `{"error":{"code":"` + apiKey + `","type":"x-` + apiKey + `"}}`},
		"piece of the key as code": {400, `{"error":{"code":"0123456789abcdef","type":"x"}}`},
		"echo in a reply":          {200, `{"choices":[{"message":{"content":"your key is ` + apiKey + `"}}]}`},
	} {
		t.Run(name, func(t *testing.T) {
			url := serve(t, &upstream{}, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			got, err := provider(t, url, apiKey).Complete(context.Background(), []byte(`{}`))
			text := string(got.Body)
			if err != nil {
				var pe *gateway.ProviderError
				if !errors.As(err, &pe) {
					t.Fatal(err)
				}
				text = err.Error() + pe.Code + pe.Type
			}
			if strings.Contains(text, apiKey) || strings.Contains(text, "0123456789abcdef") {
				t.Fatalf("leaked: %s", text)
			}
		})
	}
}

func TestOpenAIDoesNotFollowRedirectsOrRetry(t *testing.T) {
	elsewhere, first := &upstream{}, &upstream{}
	target := serve(t, elsewhere, func(http.ResponseWriter, *http.Request) {})
	url := serve(t, first, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target, http.StatusTemporaryRedirect)
	})
	if _, err := provider(t, url, apiKey).Complete(context.Background(), []byte(`{}`)); err == nil {
		t.Fatal("a redirect was treated as a reply")
	}
	if elsewhere.hits != 0 {
		t.Fatalf("followed the redirect with %q", elsewhere.headers.Get("Authorization"))
	}
	failing := &upstream{}
	url = serve(t, failing, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) })
	_, err := provider(t, url, "").Complete(context.Background(), []byte(`{}`))
	if err == nil || failing.hits != 1 || errors.Is(err, gateway.ErrMayBeBilled) {
		t.Fatalf("err %v after %d requests", err, failing.hits)
	}
}

func TestOpenAISaysWhenACallMayBeBilled(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	_, err := provider(t, closed.URL, "").Complete(context.Background(), []byte(`{}`))
	if err == nil || errors.Is(err, gateway.ErrMayBeBilled) {
		t.Fatalf("nothing was sent: %v", err)
	}
	release := make(chan struct{})
	slow := serve(t, &upstream{}, func(http.ResponseWriter, *http.Request) { <-release })
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := provider(t, slow, "").Complete(ctx, []byte(`{}`)); !errors.Is(err, gateway.ErrMayBeBilled) {
		t.Fatalf("timeout: %v", err)
	}
	for name, body := range map[string]string{"not JSON": "<html>", "no choices": `{"object":"list"}`, "too large": `{"choices":[{}],"x":"` + strings.Repeat("a", 8<<20) + `"}`} {
		url := serve(t, &upstream{}, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) })
		if _, err := provider(t, url, "").Complete(context.Background(), []byte(`{}`)); !errors.Is(err, gateway.ErrMayBeBilled) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestOpenAIConfiguration(t *testing.T) {
	for _, ok := range [][2]string{
		{"https://api.example.com/v1", apiKey}, {"http://ollama:11434/v1", ""},
		{"http://127.0.0.1:8000", apiKey}, {"http://localhost:8000", apiKey}, {"http://[::1]:8000", apiKey},
	} {
		if _, err := gateway.NewOpenAI(ok[0], ok[1]); err != nil {
			t.Errorf("%v: %v", ok[0], err)
		}
	}
	for _, bad := range [][2]string{
		{"http://api.example.com/v1", apiKey}, {"http://127.0.0.1.example.com", apiKey}, {"ftp://x", ""}, {"api.example.com", ""},
		{"https://user:pw@api.example.com", ""}, {"https://api.example.com/v1?key=x", ""}, {"https://api.example.com", "two words"},
	} {
		_, err := gateway.NewOpenAI(bad[0], bad[1])
		if err == nil {
			t.Errorf("%v accepted", bad[0])
		} else if strings.Contains(err.Error(), apiKey) {
			t.Errorf("the error quotes the key: %v", err)
		}
	}
}

func TestFake(t *testing.T) {
	path := filepath.Join(t.TempDir(), "script.json")
	script := `[{"tool_calls":[{"name":"add","arguments":"{\"a\":1}"}]},{"content":"two"}]`
	if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	turns, err := gateway.LoadFakeScript(path)
	if err != nil {
		t.Fatal(err)
	}
	f := &gateway.Fake{Script: turns}
	ask := func(assistants int) string {
		t.Helper()
		msgs := `{"role":"user","content":"go"}` + strings.Repeat(`,{"role":"assistant","content":"a"}`, assistants)
		r, err := f.Complete(context.Background(), []byte(`{"model":"m","messages":[`+msgs+`]}`))
		if err != nil {
			t.Fatal(err)
		}
		return string(r.Body)
	}
	if got := ask(0); !strings.Contains(got, `"id":"call_0_0"`) || !strings.Contains(got, `"finish_reason":"tool_calls"`) {
		t.Fatalf("turn 0 = %s", got)
	}
	// The same transcript gets the same reply, which is what a resumed Run needs.
	if first, again := ask(0), ask(0); first != again || !strings.Contains(ask(1), `"content":"two"`) || !strings.Contains(ask(2), `"content":"done"`) {
		t.Fatalf("replies depend on more than the transcript: %s", ask(1))
	}
	for _, bad := range []string{`{}`, `[{"contnet":"typo"}]`, `nope`} {
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := gateway.LoadFakeScript(path); err == nil {
			t.Errorf("script %q accepted", bad)
		}
	}
}
