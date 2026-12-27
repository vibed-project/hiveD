package main

import (
	"testing"

	v1alpha1 "github.com/vibed-project/hiveD/gen/hived/v1alpha1"
	"github.com/vibed-project/hiveD/internal/drone"
)

func TestRunMemory(t *testing.T) {
	token := func() string { return "t" }

	// No memory config: the Keeper has no mindD (hiveD#91).
	mem, err := runMemory(&v1alpha1.RunManifest{}, token)
	if err != nil {
		t.Fatalf("no memory config: %v", err)
	}
	if _, ok := mem.(drone.NoMemory); !ok {
		t.Fatalf("no memory config gave %T, want drone.NoMemory", mem)
	}

	mem, err = runMemory(&v1alpha1.RunManifest{Memory: &v1alpha1.MemoryConfig{
		Endpoint: "http://mind:7777", KeyPrefix: "run/uid-1/",
	}}, token)
	if err != nil {
		t.Fatalf("mindD: %v", err)
	}
	if _, ok := mem.(*drone.MindMemory); !ok {
		t.Fatalf("mindD gave %T, want *drone.MindMemory", mem)
	}

	// A memory config that names no usable endpoint is still an error, not
	// quietly no memory.
	if _, err := runMemory(&v1alpha1.RunManifest{Memory: &v1alpha1.MemoryConfig{KeyPrefix: "run/uid-1/"}}, token); err == nil {
		t.Fatal("a memory config without an endpoint was accepted")
	}
}
