package localdocker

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
	"strings"
)

// apiVersion is served by Docker Engine 28 and later and by Podman's
// Docker-compatible API.
const apiVersion = "/v1.44"

// libpodVersion prefixes Podman's own API, which reports things the
// compatible one does not. Paths starting with /libpod/ use it.
const libpodVersion = "/v4.0.0"

const maxResponseBytes = 8 << 20

// engine is a minimal client for the parts of the Docker Engine API that
// local-docker needs, spoken over a unix socket.
type engine struct{ http *http.Client }

func newEngine(socket string) *engine {
	dialer := &net.Dialer{}
	return &engine{http: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socket)
		},
	}}}
}

type apiError struct {
	status  int
	message string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("engine returned %d: %s", e.status, e.message)
}

func hasStatus(err error, status int) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.status == status
}

// open sends a request and returns the response if its status is below 400.
// The caller closes the body.
func (c *engine) open(ctx context.Context, method, path string, query url.Values, body any) (*http.Response, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	}
	prefix := apiVersion
	if strings.HasPrefix(path, "/libpod/") {
		prefix = libpodVersion
	}
	u := "http://engine" + prefix + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, r)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("engine %s %s: %w", method, path, err)
	}
	if resp.StatusCode < 400 {
		return resp, nil
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	var msg struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &msg) != nil || msg.Message == "" {
		msg.Message = strings.TrimSpace(string(raw))
	}
	return nil, &apiError{status: resp.StatusCode, message: msg.Message}
}

// call sends a request and decodes the JSON response into out, if given.
func (c *engine) call(ctx context.Context, method, path string, query url.Values, body, out any) error {
	resp, err := c.open(ctx, method, path, query, body)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	limited := io.LimitReader(resp.Body, maxResponseBytes)
	if out == nil {
		_, err = io.Copy(io.Discard, limited)
		return err
	}
	if err := json.NewDecoder(limited).Decode(out); err != nil {
		return fmt.Errorf("engine %s %s: decode: %w", method, path, err)
	}
	return nil
}

type versionInfo struct {
	Version    string
	Components []struct{ Name, Version string }
}

type networkCreate struct {
	Name       string
	Driver     string
	Internal   bool
	EnableIPv6 bool
	Labels     map[string]string `json:",omitempty"`
	Options    map[string]string `json:",omitempty"`
}

type networkInfo struct {
	Name       string
	Internal   bool
	EnableIPv6 bool
	Labels     map[string]string
	IPAM       struct {
		Config []struct{ Subnet, Gateway string }
	}
	Containers map[string]json.RawMessage
}

type libpodNetworkInfo struct {
	NetworkInterface string `json:"network_interface"`
}

type endpointConfig struct {
	Aliases []string `json:",omitempty"`
}

type networkConnect struct {
	Container      string
	EndpointConfig *endpointConfig `json:",omitempty"`
}

type networkDisconnect struct {
	Container string
	Force     bool
}

type imageInfo struct {
	ID     string `json:"Id"`
	Config struct {
		Volumes map[string]json.RawMessage
	}
}

type containerCreate struct {
	Image            string
	Entrypoint       []string `json:",omitempty"`
	Cmd              []string `json:",omitempty"`
	Env              []string `json:",omitempty"`
	Labels           map[string]string
	User             string
	Tty              bool
	Healthcheck      healthcheck
	HostConfig       hostConfig
	NetworkingConfig struct {
		EndpointsConfig map[string]endpointConfig
	}
}

type healthcheck struct{ Test []string }

type hostConfig struct {
	NetworkMode    string
	Privileged     bool
	ReadonlyRootfs bool
	CapDrop        []string
	SecurityOpt    []string
	Memory         int64
	MemorySwap     int64
	NanoCpus       int64
	PidsLimit      int64
	Tmpfs          map[string]string
	IpcMode        string
	AutoRemove     bool
	RestartPolicy  struct{ Name string }
	LogConfig      *logConfig `json:",omitempty"`
}

type logConfig struct {
	Type   string
	Config map[string]string
}

type containerInfo struct {
	State struct {
		Status    string
		ExitCode  int
		OOMKilled bool
	}
	Config struct {
		Labels map[string]string
	}
}

type containerSummary struct {
	Names  []string
	Labels map[string]string
}
