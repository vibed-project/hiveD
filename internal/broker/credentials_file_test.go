package broker

import (
	"errors"
	"strings"
	"testing"
)

func readSecret(name string) ([]byte, error) {
	switch name {
	case "/s/key":
		return []byte("  sk-1 \n"), nil
	case "/s/empty":
		return []byte(" \n"), nil
	case "/s/lines":
		return []byte("a\nb\n"), nil
	}
	return nil, errors.New("no such file")
}

func TestParseCredentials(t *testing.T) {
	c, err := parseCredentials([]byte(`
audiences:
- audience: steward
  endpoints: ["http://steward:7474/mcp"]
secrets:
- name: bearer
  file: /s/key
  endpoints: ["https://api.example.com/mcp"]
- name: api-key
  file: /s/key
  header: X-Api-Key
  endpoints: ["https://api.example.com/mcp"]
  colonies: [acme]
- name: token-scheme
  file: /s/key
  scheme: Token
  endpoints: ["https://api.example.com/mcp"]
- name: raw
  file: /s/key
  scheme: ""
  endpoints: ["https://api.example.com/mcp"]
`), readSecret)
	if err != nil {
		t.Fatal(err)
	}
	if !c.audiences["steward"].Allows("http://steward:7474/mcp") {
		t.Fatal("steward audience not allowed for its endpoint")
	}
	want := map[string]Credential{
		"bearer":       {Header: "Authorization", Value: "Bearer sk-1"},
		"api-key":      {Header: "X-Api-Key", Value: "sk-1"},
		"token-scheme": {Header: "Authorization", Value: "Token sk-1"},
		"raw":          {Header: "Authorization", Value: "sk-1"},
	}
	for name, w := range want {
		s := c.secrets[name]
		if (Credential{Header: s.header, Value: s.value}) != w {
			t.Errorf("%s = %q %q, want %v", name, s.header, s.value, w)
		}
	}
	if got := c.secrets["api-key"].colonies; len(got) != 1 || got[0] != "acme" {
		t.Errorf("colonies = %v", got)
	}
	if a, s := c.Summary(); len(a) != 1 || len(s) != 4 || strings.Contains(strings.Join(s, ","), "sk-1") {
		t.Errorf("summary = %v %v", a, s)
	}
}

func TestParseCredentialsRefuses(t *testing.T) {
	ep := `endpoints: ["https://api.example.com/mcp"]`
	tests := map[string]string{
		"the Keeper's own audience": "audiences: [{audience: hived, " + ep + "}]",
		"a tool audience":           "audiences: [{audience: \"tool:acme/x\", " + ep + "}]",
		"an unknown audience":       "audiences: [{audience: everyone, " + ep + "}]",
		"an audience twice":         "audiences: [{audience: steward, " + ep + "}, {audience: steward, " + ep + "}]",
		"no endpoints":              "audiences: [{audience: steward}]",
		"a bad endpoint":            "audiences: [{audience: steward, endpoints: [\"ftp://x\"]}]",
		"an unknown field":          "audiences: [{audience: steward, " + ep + ", colony: acme}]",
		"a bad secret name":         "secrets: [{name: Bad_Name, file: /s/key, " + ep + "}]",
		"a secret twice":            "secrets: [{name: a, file: /s/key, " + ep + "}, {name: a, file: /s/key, " + ep + "}]",
		"no file":                   "secrets: [{name: a, " + ep + "}]",
		"a missing file":            "secrets: [{name: a, file: /s/none, " + ep + "}]",
		"an empty file":             "secrets: [{name: a, file: /s/empty, " + ep + "}]",
		"several lines":             "secrets: [{name: a, file: /s/lines, " + ep + "}]",
		"a reserved header":         "secrets: [{name: a, file: /s/key, header: Host, " + ep + "}]",
		"a cookie":                  "secrets: [{name: a, file: /s/key, header: Cookie, " + ep + "}]",
		"a bad header":              "secrets: [{name: a, file: /s/key, header: \"X Key\", " + ep + "}]",
		"a scheme with a space":     "secrets: [{name: a, file: /s/key, scheme: \"A B\", " + ep + "}]",
		"a bad colony":              "secrets: [{name: a, file: /s/key, colonies: [Acme], " + ep + "}]",
		"a secret without endpoint": "secrets: [{name: a, file: /s/key}]",
	}
	for name, body := range tests {
		if _, err := parseCredentials([]byte(body), readSecret); err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), "sk-1") {
			t.Errorf("%s: the error shows the secret: %v", name, err)
		}
	}
}
