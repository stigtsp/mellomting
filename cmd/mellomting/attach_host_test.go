package main

import (
	"os"
	"path/filepath"
	"testing"

	"mellomting/internal/connector"
)

// The host ID hashes the machine ID, never sends it, tells machines
// cloned with one apart by their boot, and falls back to the seed; every form is one the edge accepts.
func TestHostID(t *testing.T) {
	dir := t.TempDir()
	mid := filepath.Join(dir, "machine-id")
	if err := os.WriteFile(mid, []byte("0123456789abcdef0123456789abcdef\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	boot := func(name, id string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(id+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	boot1 := boot("boot1", "11111111-1111-4111-8111-111111111111")
	boot2 := boot("boot2", "22222222-2222-4222-8222-222222222222")
	absent := filepath.Join(dir, "absent")
	a := hostID([]string{absent, mid}, boot1, "seed1")
	if !connector.ValidInstance(a) || a == "0123456789abcdef0123456789abcdef" {
		t.Fatalf("host %q", a)
	}
	if b := hostID([]string{mid}, boot1, "seed2"); b != a {
		t.Fatal("the seed changed a machine-id host")
	}
	if b := hostID([]string{mid}, boot2, "seed1"); b == a {
		t.Fatal("two machines with one machine ID are one host")
	}
	if b := hostID([]string{mid}, absent, "seed1"); !connector.ValidInstance(b) {
		t.Fatalf("host without a boot ID %q", b)
	}
	s := hostID([]string{absent}, boot1, "seed1")
	if !connector.ValidInstance(s) || s == a {
		t.Fatalf("seed host %q", s)
	}
	if hostID(nil, boot1, "") != "" {
		t.Fatal("host from nothing")
	}
}
