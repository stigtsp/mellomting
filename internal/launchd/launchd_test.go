package launchd

import (
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func connector() Connector {
	return Connector{
		BinaryPath:  "/b/mellomting",
		ConfigPath:  "/c/config.yaml",
		LogPath:     "/l/mellomting.log",
		GracePeriod: 30 * time.Second,
	}
}

func render(t *testing.T, a Connector) string {
	t.Helper()
	out, err := Render(a)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestRenderArgs(t *testing.T) {
	out := render(t, connector())
	at := 0
	for _, want := range []string{
		"<key>Label</key>", "<string>mellomting</string>",
		"<key>ProgramArguments</key>",
		"<string>/b/mellomting</string>", "<string>serve</string>",
		"<string>--config</string>", "<string>/c/config.yaml</string>",
	} {
		i := strings.Index(out[at:], want)
		if i < 0 {
			t.Fatalf("%q missing or out of order in:\n%s", want, out)
		}
		at += i + len(want)
	}
	for _, want := range []string{
		"<key>RunAtLoad</key>\n\t<true/>",
		"<key>KeepAlive</key>\n\t<true/>",
		"<key>StandardOutPath</key>\n\t<string>/l/mellomting.log</string>",
		"<key>StandardErrorPath</key>\n\t<string>/l/mellomting.log</string>",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "ProcessType") {
		t.Error("ProcessType set; the default is intended")
	}
}

func TestRenderExitTimeout(t *testing.T) {
	for _, tc := range []struct {
		grace time.Duration
		want  string
	}{
		{30 * time.Second, "40"},
		{0, "20"},
		{95 * time.Second, "105"},
		{1500 * time.Millisecond, "20"},
		{90*time.Second + time.Millisecond, "101"},
	} {
		a := connector()
		a.GracePeriod = tc.grace
		want := "<key>ExitTimeOut</key>\n\t<integer>" + tc.want + "</integer>"
		if out := render(t, a); !strings.Contains(out, want) {
			t.Errorf("grace %v: want %q in:\n%s", tc.grace, want, out)
		}
	}
}

func TestRenderEscapes(t *testing.T) {
	a := connector()
	a.ConfigPath = "/Users/a & b/<c>/config.yaml"
	out := render(t, a)
	if !strings.Contains(out, "/Users/a &amp; b/&lt;c&gt;/config.yaml") {
		t.Fatalf("path not escaped:\n%s", out)
	}
	var doc struct {
		XMLName xml.Name `xml:"plist"`
		Dict    struct {
			Strings []string `xml:"array>string"`
		} `xml:"dict"`
	}
	dec := xml.NewDecoder(strings.NewReader(out))
	dec.Strict = true
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("not well-formed XML: %v\n%s", err, out)
	}
	if got := doc.Dict.Strings; len(got) != 4 || got[3] != a.ConfigPath {
		t.Fatalf("ProgramArguments decoded as %q", got)
	}
}

func TestRenderRejectsRelative(t *testing.T) {
	for _, mut := range []func(*Connector){
		func(a *Connector) { a.BinaryPath = "mellomting" },
		func(a *Connector) { a.ConfigPath = "config.yaml" },
		func(a *Connector) { a.LogPath = "" },
	} {
		a := connector()
		mut(&a)
		if _, err := Render(a); err == nil {
			t.Errorf("%+v accepted", a)
		}
	}
}

func TestPaths(t *testing.T) {
	if got := PlistPath("/Users/a"); got != "/Users/a/Library/LaunchAgents/mellomting.plist" {
		t.Errorf("PlistPath = %q", got)
	}
	if got := LogPath("/Users/a"); got != "/Users/a/Library/Logs/mellomting/mellomting.log" {
		t.Errorf("LogPath = %q", got)
	}
}

func TestInstallWritesPlist(t *testing.T) {
	home := t.TempDir()
	a := connector()
	a.LogPath = LogPath(home)
	plist := PlistPath(home)
	if err := Install(a, plist); err != nil {
		t.Fatal(err)
	}
	want, _ := Render(a)
	got, err := os.ReadFile(plist)
	if err != nil || string(got) != string(want) {
		t.Fatalf("plist = %q, %v", got, err)
	}
	st, err := os.Stat(plist)
	if err != nil || st.Mode().Perm() != 0o644 {
		t.Fatalf("plist mode = %v, %v; want 0644", st.Mode().Perm(), err)
	}
	logDir, err := os.Stat(filepath.Dir(a.LogPath))
	if err != nil || logDir.Mode().Perm() != 0o700 {
		t.Fatalf("log directory: %v, %v; want 0700", logDir, err)
	}
	// Reinstalling replaces the plist, e.g. after the binary moved.
	a.BinaryPath = "/other/mellomting"
	if err := Install(a, plist); err != nil {
		t.Fatalf("reinstall: %v", err)
	}
	if got, _ := os.ReadFile(plist); !strings.Contains(string(got), "/other/mellomting") {
		t.Fatal("reinstall did not replace the plist")
	}
}

func TestInstallRefusesSymlink(t *testing.T) {
	home := t.TempDir()
	target := filepath.Join(home, "target")
	if err := os.WriteFile(target, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	plist := PlistPath(home)
	if err := os.MkdirAll(filepath.Dir(plist), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, plist); err != nil {
		t.Fatal(err)
	}
	a := connector()
	a.LogPath = LogPath(home)
	if err := Install(a, plist); err == nil {
		t.Fatal("symlinked plist replaced")
	}
	if got, _ := os.ReadFile(target); string(got) != "keep" {
		t.Fatalf("symlink target changed: %q", got)
	}
}
