package main

import (
	"fmt"
	"os"
	"testing"
)

// TestMain points the XDG directories and the system configuration at a
// scratch directory: per-user init writes there, and no test may depend on
// the host's own, such as a developer machine with the service installed.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "mellomting-xdg-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Setenv("XDG_CONFIG_HOME", dir+"/config")
	os.Setenv("XDG_STATE_HOME", dir+"/state")
	systemConfigPath = dir + "/etc/config.yaml"
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
