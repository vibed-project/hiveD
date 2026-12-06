package broker

import (
	"fmt"
	"net/url"
	"strings"
)

// Allowlist is the set of MCP server URLs the Broker may contact. A Colony's
// operators register Tools, but the Keeper makes the request and passes the
// answer on to a Cell, so an operator who could name any URL could make the
// Keeper reach anything it can, such as a cloud metadata service. The
// allowlist belongs to whoever runs the Keeper. An empty one allows nothing.
type Allowlist struct {
	entries []*url.URL
}

// ParseAllowlist parses URLs of the form http://host:port/path. A tool server
// is allowed if it has the same scheme, host and port as an entry and its
// path equals the entry's or continues it after a slash.
func ParseAllowlist(urls []string) (Allowlist, error) {
	var a Allowlist
	for _, s := range urls {
		u, err := parseEndpoint(s)
		if err != nil {
			return Allowlist{}, fmt.Errorf("broker: allowed endpoint %q: %w", s, err)
		}
		a.entries = append(a.entries, u)
	}
	return a, nil
}

func parseEndpoint(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, fmt.Errorf("must be an http or https URL with a host")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return nil, fmt.Errorf("must not have credentials, a query or a fragment")
	}
	return u, nil
}

// Allows reports whether endpoint may be contacted.
func (a Allowlist) Allows(endpoint string) bool {
	u, err := parseEndpoint(endpoint)
	if err != nil {
		return false
	}
	for _, e := range a.entries {
		if e.Scheme != u.Scheme || !strings.EqualFold(e.Host, u.Host) {
			continue
		}
		base := strings.TrimSuffix(e.EscapedPath(), "/")
		path := u.EscapedPath()
		if path == base || strings.HasPrefix(path, base+"/") {
			// A path that climbs out of the entry is not inside it.
			if !strings.Contains(path, "..") && !strings.Contains(strings.ToLower(path), "%2e") {
				return true
			}
		}
	}
	return false
}

// Entries returns the allowed URLs.
func (a Allowlist) Entries() []string {
	out := make([]string, len(a.entries))
	for i, e := range a.entries {
		out[i] = e.String()
	}
	return out
}
