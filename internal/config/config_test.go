package config

import (
	"strings"
	"testing"
	"time"
)

func TestToolSettings(t *testing.T) {
	t.Setenv("HIVED_TOOL_ENDPOINTS", " http://a:9000/mcp, ,https://b.example ,")
	t.Setenv("HIVED_TOOL_CALL_TIMEOUT", "90s")
	t.Setenv("HIVED_TOOL_CALL_RETENTION", "48h")
	t.Setenv("HIVED_TOOL_CREDENTIALS_FILE", "/etc/hived/tools.yaml")
	c, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.ToolEndpoints) != 2 || c.ToolEndpoints[0] != "http://a:9000/mcp" || c.ToolEndpoints[1] != "https://b.example" {
		t.Fatalf("endpoints = %q", c.ToolEndpoints)
	}
	if c.ToolCallTimeout != 90*time.Second || c.ToolCallRetention != 48*time.Hour || c.ToolCredentialsFile != "/etc/hived/tools.yaml" {
		t.Fatalf("timeout %v, retention %v, credentials %q", c.ToolCallTimeout, c.ToolCallRetention, c.ToolCredentialsFile)
	}
}

func TestToolSettingsDefaultToNothing(t *testing.T) {
	c, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.ToolEndpoints) != 0 || c.ToolCallTimeout != 0 || c.ToolCallRetention != 0 || c.ToolCredentialsFile != "" {
		t.Fatalf("%+v", c)
	}
}

func TestBadToolDurationsAreRefused(t *testing.T) {
	for _, name := range []string{"HIVED_TOOL_CALL_TIMEOUT", "HIVED_TOOL_CALL_RETENTION"} {
		for _, v := range []string{"soon", "0", "-5m", "10"} {
			t.Run(name+"="+v, func(t *testing.T) {
				t.Setenv(name, v)
				if _, err := FromEnv(); err == nil {
					t.Fatal("accepted")
				}
			})
		}
	}
}

func TestCellRetention(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  time.Duration
		ok    bool
	}{
		{"", 0, true},
		{"0s", 0, true},
		{"10m", 10 * time.Minute, true},
		{"-1s", 0, false},
		{"later", 0, false},
		{"10", 0, false},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv("HIVED_CELL_RETENTION", tc.value)
			c, err := FromEnv()
			if (err == nil) != tc.ok {
				t.Fatalf("err = %v, want ok %v", err, tc.ok)
			}
			if err == nil && c.CellRetention != tc.want {
				t.Fatalf("retention = %v, want %v", c.CellRetention, tc.want)
			}
		})
	}
}

func TestVibed(t *testing.T) {
	t.Setenv("HIVED_VIBED_URL", "https://vibed.example")
	t.Setenv("HIVED_VIBED_TOKEN_FILE", "/run/secrets/vibed")
	for _, tc := range []struct {
		value string
		want  time.Duration
		ok    bool
	}{
		{"", 0, true},
		{"30s", 30 * time.Second, true},
		{"0s", 0, false},
		{"6m", 0, false},
		{"soon", 0, false},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv("HIVED_VIBED_STOP_GRACE", tc.value)
			c, err := FromEnv()
			if (err == nil) != tc.ok {
				t.Fatalf("err = %v, want ok %v", err, tc.ok)
			}
			if err == nil && (c.VibedStopGrace != tc.want || c.VibedURL != "https://vibed.example" || c.VibedTokenFile != "/run/secrets/vibed") {
				t.Fatalf("config = %+v", c)
			}
		})
	}
}

func TestOIDCIsOffByDefault(t *testing.T) {
	for _, k := range []string{"HIVED_OIDC_ISSUER", "HIVED_OIDC_CLIENT_ID", "HIVED_OIDC_AUDIENCE", "HIVED_OIDC_COLONIES_CLAIM", "HIVED_OIDC_SCOPES"} {
		t.Setenv(k, "")
	}
	c, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if c.OIDCIssuer != "" || c.OIDCAudience != "" {
		t.Fatalf("OIDC = %q, %q; want off", c.OIDCIssuer, c.OIDCAudience)
	}
}

func TestOIDCSettings(t *testing.T) {
	t.Setenv("HIVED_OIDC_ISSUER", "https://id.example.com/realms/hive")
	t.Setenv("HIVED_OIDC_CLIENT_ID", "hived-cli")
	t.Setenv("HIVED_OIDC_AUDIENCE", "")
	t.Setenv("HIVED_OIDC_COLONIES_CLAIM", "groups")
	t.Setenv("HIVED_OIDC_SCOPES", "openid, groups ,")
	c, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if c.OIDCAudience != "hived-cli" || c.OIDCColoniesClaim != "groups" || strings.Join(c.OIDCScopes, ",") != "openid,groups" {
		t.Fatalf("config = %+v", c)
	}

	t.Setenv("HIVED_OIDC_CLIENT_ID", "")
	if _, err := FromEnv(); err == nil {
		t.Fatal("an issuer without a client or audience was accepted")
	}
}

func TestPDPSettings(t *testing.T) {
	for _, k := range []string{"HIVED_PDP_URL", "HIVED_PDP_NAME", "HIVED_PDP_TOKEN_FILE", "HIVED_PDP_TIMEOUT", "HIVED_PDP_CACHE_TTL"} {
		t.Setenv(k, "")
	}
	c, err := FromEnv()
	if err != nil || c.PDPURL != "" || c.PDPTimeout != 2*time.Second || c.PDPCacheTTL != 0 {
		t.Fatalf("defaults = %+v, %v", c, err)
	}
	t.Setenv("HIVED_PDP_URL", "https://pdp.example.org")
	t.Setenv("HIVED_PDP_TIMEOUT", "500ms")
	t.Setenv("HIVED_PDP_CACHE_TTL", "30s")
	if c, err = FromEnv(); err != nil || c.PDPTimeout != 500*time.Millisecond || c.PDPCacheTTL != 30*time.Second {
		t.Fatalf("config = %+v, %v", c, err)
	}
	for k, v := range map[string]string{"HIVED_PDP_TIMEOUT": "0", "HIVED_PDP_CACHE_TTL": "-1s"} {
		t.Run(k, func(t *testing.T) {
			t.Setenv(k, v)
			if _, err := FromEnv(); err == nil {
				t.Fatalf("%s=%s accepted", k, v)
			}
		})
	}
	t.Setenv("HIVED_PDP_URL", "")
	if _, err := FromEnv(); err == nil {
		t.Fatal("PDP settings without HIVED_PDP_URL were accepted")
	}
}

func TestVibedAuth(t *testing.T) {
	for v, want := range map[string]string{"": "token", "token": "token", "keeper": "keeper"} {
		t.Setenv("HIVED_VIBED_AUTH", v)
		c, err := FromEnv()
		if err != nil || c.VibedAuth != want {
			t.Fatalf("HIVED_VIBED_AUTH=%q: %q, %v", v, c.VibedAuth, err)
		}
	}
	t.Setenv("HIVED_VIBED_AUTH", "apikey")
	if _, err := FromEnv(); err == nil {
		t.Fatal("an unknown HIVED_VIBED_AUTH was accepted")
	}
}

func TestModelAuth(t *testing.T) {
	for v, want := range map[string]string{"": "key", "key": "key", "routed": "routed"} {
		t.Setenv("HIVED_MODEL_AUTH", v)
		c, err := FromEnv()
		if err != nil || c.ModelAuth != want {
			t.Fatalf("HIVED_MODEL_AUTH=%q: %q, %v", v, c.ModelAuth, err)
		}
	}
	t.Setenv("HIVED_MODEL_AUTH", "token")
	if _, err := FromEnv(); err == nil {
		t.Fatal("an unknown HIVED_MODEL_AUTH was accepted")
	}
}
