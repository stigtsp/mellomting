package main

import (
	"os"
	"path/filepath"
	"testing"

	"mellomting/internal/connector"
)

// The host ID hashes the machine ID, never sends it, and falls back to
// the seed; every form is one the edge accepts.
func TestHostID(t *testing.T) {
	dir := t.TempDir()
	mid := filepath.Join(dir, "machine-id")
	if err := os.WriteFile(mid, []byte("0123456789abcdef0123456789abcdef\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := hostID([]string{filepath.Join(dir, "absent"), mid}, "seed1")
	if !connector.ValidInstance(a) || a == "0123456789abcdef0123456789abcdef" {
		t.Fatalf("host %q", a)
	}
	if b := hostID([]string{mid}, "seed2"); b != a {
		t.Fatal("the seed changed a machine-id host")
	}
	s := hostID([]string{filepath.Join(dir, "absent")}, "seed1")
	if !connector.ValidInstance(s) || s == a {
		t.Fatalf("seed host %q", s)
	}
	if hostID(nil, "") != "" {
		t.Fatal("host from nothing")
	}
}
