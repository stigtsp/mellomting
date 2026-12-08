package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"mellomting/internal/config"
)

func TestConfigUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	input := "# inference hosts\nversion: 1\nserver: {listen: '127.0.0.1:8080'}\nservers:\n  servers: {url: 'http://127.0.0.1:8000'}\nmodels:\n  agents: {servers: [servers]} # preserve this alias\n"
	if err := os.WriteFile(path, []byte(input), 0o640); err != nil {
		t.Fatal(err)
	}
	read := func() []byte {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	code, preview, stderr := captureOutput(t, func() int { return configCmd([]string{"upgrade", "--config-dir", filepath.Dir(path), "--dry-run"}) })
	if code != 0 || string(read()) != input {
		t.Fatalf("preview failed: %d %s", code, stderr)
	}
	for _, want := range []string{"# inference hosts", "backends:", "  servers:", "agents:", "[servers]", "# preserve this alias"} {
		if !strings.Contains(preview, want) {
			t.Fatalf("preview missing %s: %s", want, preview)
		}
	}
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			if err := upgradeConfig(path, false, io.Discard); err != nil {
				t.Errorf("concurrent upgrade: %v", err)
			}
		})
	}
	wg.Wait()
	if string(read()) != preview {
		t.Fatalf("upgrade differs from preview: %s", read())
	}
	original, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if original.Mode().Perm() != 0o640 {
		t.Fatal(original.Mode())
	}
	if err := upgradeConfig(path, false, io.Discard); err != nil {
		t.Fatal(err)
	}
	current, err := os.Stat(path)
	if err != nil || !os.SameFile(original, current) {
		t.Fatal("no-op upgrade replaced file", err)
	}
}

func TestConfigUpgradeRefusesInvalidAndSymlink(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	input := []byte("version: 1\nservers: {}\nbackends: {}\n")
	if err := os.WriteFile(path, input, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, dryRun := range []bool{true, false} {
		if err := upgradeConfig(path, dryRun, io.Discard); err == nil {
			t.Fatal("conflicting keys accepted")
		}
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, input) {
		t.Fatal("original changed", err)
	}
	link := filepath.Join(dir, "link.yaml")
	valid := []byte("version: 1\nserver: {listen: '127.0.0.1:8080'}\nservers: {local: {url: 'http://127.0.0.1:8000'}}\n")
	if err := os.WriteFile(path, valid, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	for _, dryRun := range []bool{true, false} {
		if err := upgradeConfig(link, dryRun, io.Discard); err == nil {
			t.Fatal("symlink accepted")
		}
	}
	got, err = os.ReadFile(path)
	if err != nil || !bytes.Equal(got, valid) {
		t.Fatal("symlink destination changed", err)
	}

}

func TestConfigUpgradeBoundsOutput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	input := "version: 1\nserver: {listen: '127.0.0.1:8080'}\nservers: {local: {url: 'http://127.0.0.1:8000'}}\n#"
	input += strings.Repeat("a", config.MaxFileBytes-len(input)-1) + "\n"
	if err := os.WriteFile(path, []byte(input), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := upgradeConfig(path, false, io.Discard); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("size check: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != input {
		t.Fatal("oversized output replaced input", err)
	}
}

func TestAttachLogsDeprecatedBackendKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	// Stop before the connector dials the edge.
	input := "version: 1\nattach: {edge: 'https://edge.example.org', key_file: " + filepath.Join(dir, "absent.key") + ", servers: ['http://127.0.0.1:8000']}\n"
	if err := os.WriteFile(path, []byte(input), 0o600); err != nil {
		t.Fatal(err)
	}
	code, log, _ := captureOutput(t, func() int { return serveCmd([]string{"--config", path}) })
	if code != 1 || !strings.Contains(log, "attach.servers is deprecated; use backends") || strings.Count(log, "mellomting config upgrade") != 1 {
		t.Fatalf("exit %d; log %q", code, log)
	}
}
