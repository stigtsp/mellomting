// Package launchd renders and installs the per-user LaunchAgent that runs
// `mellomting serve` at login on macOS. It is the user-level counterpart
// of internal/systemd: no root, no service account, the daemon runs as
// the user who installed it.
package launchd

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"time"

	"mellomting/internal/securefile"
)

// Label names the job to launchd (`launchctl kickstart gui/UID/mellomting`).
const Label = "mellomting"

// defaultExitTimeOut is launchd's own ExitTimeOut: the seconds between
// SIGTERM and SIGKILL when a job is stopped.
const defaultExitTimeOut = 20

// Connector is what the LaunchAgent runs. Every path must be absolute: launchd
// starts jobs in /, so a relative path would resolve against it.
type Connector struct {
	BinaryPath  string
	ConfigPath  string
	LogPath     string
	GracePeriod time.Duration // shutdown.grace_period of the configuration
}

// PlistPath is where a user's LaunchAgents live.
func PlistPath(home string) string {
	return filepath.Join(home, "Library", "LaunchAgents", Label+".plist")
}

// LogPath is the conventional per-user log location, where Console.app
// looks.
func LogPath(home string) string {
	return filepath.Join(home, "Library", "Logs", "mellomting", "mellomting.log")
}

// exitTimeOut gives the drain the configured grace period plus a margin
// before launchd sends SIGKILL; at launchd's default the 30s default
// grace period would be cut short.
func exitTimeOut(grace time.Duration) int {
	return max(defaultExitTimeOut, int(math.Ceil(grace.Seconds()))+10)
}

// Render returns the plist. It is written by hand rather than through a
// plist library (PLAN §88); every string goes through xml.EscapeText.
//
// ProcessType is left unset. That applies launchd's "light resource
// limits" to CPU and disk I/O, of which a relay uses little; network I/O
// is not throttled. Interactive is the opt-out if that proves wrong.
func Render(a Connector) ([]byte, error) {
	for _, p := range [...]struct{ name, path string }{
		{"binary", a.BinaryPath}, {"config", a.ConfigPath}, {"log", a.LogPath},
	} {
		if !filepath.IsAbs(p.path) {
			return nil, fmt.Errorf("%s path %q must be absolute", p.name, p.path)
		}
	}
	var b bytes.Buffer
	str := func(s string) {
		b.WriteString("<string>")
		_ = xml.EscapeText(&b, []byte(s)) // writes to a bytes.Buffer cannot fail
		b.WriteString("</string>")
	}
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	`)
	str(Label)
	b.WriteString("\n\t<key>ProgramArguments</key>\n\t<array>\n")
	for _, arg := range []string{a.BinaryPath, "serve", "--config", a.ConfigPath} {
		b.WriteString("\t\t")
		str(arg)
		b.WriteString("\n")
	}
	b.WriteString("\t</array>\n")
	b.WriteString("\t<key>RunAtLoad</key>\n\t<true/>\n")
	// KeepAlive restarts the connector after a crash; `launchctl bootout`
	// still stops it for good.
	b.WriteString("\t<key>KeepAlive</key>\n\t<true/>\n")
	fmt.Fprintf(&b, "\t<key>ExitTimeOut</key>\n\t<integer>%d</integer>\n", exitTimeOut(a.GracePeriod))
	b.WriteString("\t<key>StandardOutPath</key>\n\t")
	str(a.LogPath)
	b.WriteString("\n\t<key>StandardErrorPath</key>\n\t")
	str(a.LogPath)
	b.WriteString("\n</dict>\n</plist>\n")
	return b.Bytes(), nil
}

// Install writes the plist to plistPath, replacing a previous one
// atomically and refusing a symlink, and creates the log directory. It
// does not load the job: like install --systemd, it leaves starting the
// daemon to the operator.
func Install(a Connector, plistPath string) error {
	data, err := Render(a)
	if err != nil {
		return err
	}
	// The log names the edge, the local servers and their models.
	if err := os.MkdirAll(filepath.Dir(a.LogPath), 0o700); err != nil {
		return fmt.Errorf("create log directory: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(plistPath), err)
	}
	return securefile.Replace(plistPath, 0o644, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}
