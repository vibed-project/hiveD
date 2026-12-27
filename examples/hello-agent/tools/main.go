// Command hello-tools is the MCP server of examples/hello-agent: a tool
// server a Run reaches through the Keeper's Tool Broker. It serves two tools:
// greet, which says hello, and sleep, which takes its time, so that a Run can
// be interrupted in the middle of a tool call. It is an example, not part of
// hiveD.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vibed-project/hiveD/internal/identity"
)

type greetIn struct {
	Name string `json:"name" jsonschema:"who to greet"`
}

type greetOut struct {
	Greeting string `json:"greeting"`
}

type sleepIn struct {
	Seconds float64 `json:"seconds" jsonschema:"how long to sleep, at most 30"`
}

type sleepOut struct {
	Slept float64 `json:"slept"`
}

type whoamiOut struct {
	Authenticated bool   `json:"authenticated"`
	Run           string `json:"run,omitempty"`
	Colony        string `json:"colony,omitempty"`
	Attempt       int32  `json:"attempt,omitempty"`
	// Reason says why a request was not authenticated.
	Reason string `json:"reason,omitempty"`
}

const maxSleep = 30 * time.Second

// verifier checks a Run token the way any service that trusts a Keeper does:
// with the Keeper's published key set, for this server's own audience.
type verifier struct {
	keysURL, hive, audience string
}

func (v verifier) whoami(ctx context.Context, header http.Header) whoamiOut {
	if v.keysURL == "" {
		return whoamiOut{Reason: "this server does not verify tokens"}
	}
	token, ok := strings.CutPrefix(header.Get("Authorization"), "Bearer ")
	if !ok {
		return whoamiOut{Reason: "no credential"}
	}
	keys, err := v.keys(ctx)
	if err != nil {
		return whoamiOut{Reason: "cannot read the Keeper's keys: " + err.Error()}
	}
	tv, err := identity.NewAudienceVerifier(v.hive, v.audience, keys...)
	if err != nil {
		return whoamiOut{Reason: err.Error()}
	}
	p, err := tv.Verify(ctx, token)
	if err != nil {
		return whoamiOut{Reason: "refused: " + err.Error()}
	}
	return whoamiOut{Authenticated: true, Run: p.Run, Colony: p.Colony, Attempt: p.Attempt}
}

func (v verifier) keys(ctx context.Context) ([]identity.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.keysURL, nil)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	var set struct {
		Keys []struct {
			Hex string `json:"public_key_hex"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(res.Body).Decode(&set); err != nil {
		return nil, err
	}
	var out []identity.PublicKey
	for _, k := range set.Keys {
		pk, err := identity.ParsePublicKey(k.Hex)
		if err != nil {
			return nil, err
		}
		out = append(out, pk)
	}
	return out, nil
}

func main() {
	addr := flag.String("addr", ":9000", "address to serve MCP on, at /mcp")
	var v verifier
	flag.StringVar(&v.keysURL, "keys-url", "", "the Keeper's key set, such as http://keeper:8080/.well-known/hived-keys.json; empty: whoami verifies nothing")
	flag.StringVar(&v.hive, "hive", "hived", "the hive whose Run tokens whoami accepts")
	flag.StringVar(&v.audience, "audience", "", "the audience whoami accepts, such as tool:demo/whoami")
	flag.Parse()
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))

	srv := mcp.NewServer(&mcp.Implementation{Name: "hello-tools", Version: "1"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "greet", Description: "Greets someone by name."},
		func(_ context.Context, _ *mcp.CallToolRequest, in greetIn) (*mcp.CallToolResult, greetOut, error) {
			name := in.Name
			if name == "" {
				name = "world"
			}
			log.Info("greet", "name", name)
			return nil, greetOut{Greeting: fmt.Sprintf("Hello, %s!", name)}, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "sleep", Description: "Waits for a number of seconds, at most 30."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in sleepIn) (*mcp.CallToolResult, sleepOut, error) {
			d := min(time.Duration(in.Seconds*float64(time.Second)), maxSleep)
			log.Info("sleep", "seconds", d.Seconds())
			select {
			case <-ctx.Done():
				return nil, sleepOut{}, ctx.Err()
			case <-time.After(d):
			}
			return nil, sleepOut{Slept: d.Seconds()}, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "whoami", Description: "Says which Run the caller's token names."},
		func(ctx context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, whoamiOut, error) {
			var header http.Header
			if req.Extra != nil {
				header = req.Extra.Header
			}
			out := v.whoami(ctx, header)
			log.Info("whoami", "authenticated", out.Authenticated, "run", out.Run, "reason", out.Reason)
			return nil, out, nil
		})

	mux := http.NewServeMux()
	mux.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	server := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	log.Info("serving MCP", "addr", *addr, "path", "/mcp")
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("server failed", "error", err)
		os.Exit(1)
	}
}
