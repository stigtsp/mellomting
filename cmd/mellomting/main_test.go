package main

import (
	"fmt"
	"os"
	"testing"
)

// capsChildEnv marks the re-executed child of the capability tests
// (caps_linux_test.go).
const capsChildEnv = "MELLOMTING_CAPS_CHILD"

// TestMain points the XDG directories and the system configuration at a
// scratch directory: per-user init writes there, and no test may depend on
// the host's own, such as a developer machine with the service installed.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == seccompProbeArg {
		runSeccompProbe()
	}
	// The capability test's re-executed child ends in os.Exit, so a
	// scratch directory made here would never be removed; it needs none.
	if os.Getenv(capsChildEnv) != "" {
		os.Exit(m.Run())
	}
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
