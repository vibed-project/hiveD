package config

import (
	"testing"
	"time"
)

func TestToolSettings(t *testing.T) {
	t.Setenv("HIVED_TOOL_ENDPOINTS", " http://a:9000/mcp, ,https://b.example ,")
	t.Setenv("HIVED_TOOL_CALL_TIMEOUT", "90s")
	t.Setenv("HIVED_TOOL_CALL_RETENTION", "48h")
	c, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.ToolEndpoints) != 2 || c.ToolEndpoints[0] != "http://a:9000/mcp" || c.ToolEndpoints[1] != "https://b.example" {
		t.Fatalf("endpoints = %q", c.ToolEndpoints)
	}
	if c.ToolCallTimeout != 90*time.Second || c.ToolCallRetention != 48*time.Hour {
		t.Fatalf("timeout %v, retention %v", c.ToolCallTimeout, c.ToolCallRetention)
	}
}

func TestToolSettingsDefaultToNothing(t *testing.T) {
	c, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.ToolEndpoints) != 0 || c.ToolCallTimeout != 0 || c.ToolCallRetention != 0 {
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
