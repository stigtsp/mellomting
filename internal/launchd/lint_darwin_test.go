package launchd

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// plutil is the parser launchd itself uses, so it is the check that
// counts; the XML decode in TestRenderEscapes runs everywhere.
func TestRenderLints(t *testing.T) {
	plutil, err := exec.LookPath("plutil")
	if err != nil {
		t.Skip("plutil not on PATH")
	}
	a := connector()
	a.ConfigPath = "/Users/a & b/Application Support/<c>/config.yaml"
	out, err := Render(a)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "mellomting.plist")
	if err := os.WriteFile(p, out, 0o644); err != nil {
		t.Fatal(err)
	}
	if msg, err := exec.Command(plutil, "-lint", p).CombinedOutput(); err != nil {
		t.Fatalf("plutil -lint: %v\n%s\n%s", err, msg, out)
	}
}
