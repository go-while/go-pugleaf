package main

import (
	"path/filepath"
	"testing"
)

func TestAddIPv6ListenerRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tor.cfg")
	addEntryToConfigFile(path, "::1", 11119, "sample.onion:119", false)
	configs, _, err := parseConfigFile(path, "", "127.0.0.1", 9050, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(configs) != 1 || configs[0].Target.ListenHost != "::1" || configs[0].Target.ListenPort != 11119 {
		t.Fatalf("listener config = %+v", configs)
	}
}
