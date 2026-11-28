package main

import (
	"fmt"
	"os"
	"testing"
)

// TestMain points the XDG directories at a scratch directory: init
// --user writes there, and no test may reach the real ones.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "mellomting-xdg-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Setenv("XDG_CONFIG_HOME", dir+"/config")
	os.Setenv("XDG_STATE_HOME", dir+"/state")
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
