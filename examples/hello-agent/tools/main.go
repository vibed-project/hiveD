// Command hello-tools is the MCP server of examples/hello-agent: a tool
// server a Run reaches through the Keeper's Tool Broker. It serves two tools:
// greet, which says hello, and sleep, which takes its time, so that a Run can
// be interrupted in the middle of a tool call. It is an example, not part of
// hiveD.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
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

const maxSleep = 30 * time.Second

func main() {
	addr := flag.String("addr", ":9000", "address to serve MCP on, at /mcp")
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
