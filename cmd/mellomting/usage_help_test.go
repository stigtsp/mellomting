package main

import (
	"bytes"
	"strings"
	"testing"

	"mellomting/internal/config"
	"mellomting/internal/discovery"
)

// TestUsageHelpHasNoPlanReferences: the help text is operator-facing
// output on the target host, which has no repository; PLAN citations
// belong in the repo docs, not in CLI help.
func TestUsageHelpHasNoPlanReferences(t *testing.T) {
	var buf bytes.Buffer
	usage(&buf)
	if strings.Contains(buf.String(), "PLAN") {
		t.Errorf("usage help references PLAN:\n%s", buf.String())
	}
}

func TestCommandHelp(t *testing.T) {
	commands := []string{
		"", "init", "serve", "install", "top", "key", "key create", "key list",
		"key enable", "key disable", "key revoke", "config", "config check",
		"config show-effective", "sandbox", "sandbox check", "usage", "usage report",
		"acme", "acme retry",
	}
	for _, command := range commands {
		t.Run(command, func(t *testing.T) {
			args := append([]string{"mellomting"}, strings.Fields(command)...)
			args = append(args, "--help")
			code, out, errOut := captureOutput(t, func() int { return commandDispatch(args) })
			if code != 0 || errOut != "" || !strings.Contains(out, "Usage: mellomting") {
				t.Fatalf("help: code=%d stdout=%q stderr=%q", code, out, errOut)
			}
			if command == "key" && (!strings.Contains(out, "create") || !strings.Contains(out, "revoke")) {
				t.Fatalf("key help must list its commands: %q", out)
			}
			if command == "serve" && !strings.Contains(out, "--config PATH") {
				t.Fatalf("flag spelling missing: %q", out)
			}
			if command == "serve" && (!strings.Contains(out, "key changes apply automatically") || strings.Contains(out, "apply on reload")) {
				t.Fatalf("serve help must describe automatic key reloads: %q", out)
			}
		})
	}
}

func TestInvalidFlagsRemainErrors(t *testing.T) {
	for _, command := range []string{"init", "serve", "install", "key create", "config check", "sandbox check", "usage report"} {
		t.Run(command, func(t *testing.T) {
			args := append([]string{"mellomting"}, strings.Fields(command)...)
			args = append(args, "--unknown-flag")
			code, out, errOut := captureOutput(t, func() int { return commandDispatch(args) })
			if code != 2 || out != "" || !strings.Contains(errOut, "flag provided but not defined") {
				t.Fatalf("invalid flag: code=%d stdout=%q stderr=%q", code, out, errOut)
			}
		})
	}
}

// TestInitSummaryWording pins the discovery summary on every platform.
// The end-to-end journey that showed this text only runs where init can
// write files, so its wording went stale unnoticed until CI.
func TestInitSummaryWording(t *testing.T) {
	var out bytes.Buffer
	if err := printInitSummary(&out, initArguments{Servers: []discovery.Server{{Name: "a"}}}, discovery.Result{Models: map[string][]string{
		"alpha": {"a"},
		"beta":  {"a", "b"},
	}}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"discovered 2 models:", "  alpha: a\n", "  beta: a, b\n"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("summary missing %q:\n%s", want, out.String())
		}
	}
	out.Reset()
	if err := printInitSummary(&out, initArguments{Servers: []discovery.Server{{Name: "a"}}}, discovery.Result{Models: map[string][]string{"alpha": {"a"}}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "discovered 1 model:") {
		t.Fatalf("one model must not be pluralised:\n%s", out.String())
	}
}

func TestInitNextSteps(t *testing.T) {
	var out bytes.Buffer
	if err := printInitCompletion(&out, initArguments{ConfigPath: "/tmp/config.yaml"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "key create local --config-dir /tmp") {
		t.Fatalf("next command must create a key with a valid username: %s", out.String())
	}
}

// TestInitNextStepsSystemConfig: the next steps omit --config for the
// default configuration path, and name systemctl instead of `serve`
// only where a unit (from the package or `install --systemd`) runs the
// daemon; a host without one is told to run `serve`.
func TestInitNextStepsSystemConfig(t *testing.T) {
	cases := []struct {
		name string
		args initArguments
		want string
	}{
		{
			"default path with a unit",
			initArguments{ConfigPath: config.DefaultConfigPath, UnitInstalled: true},
			"initialized /etc/mellomting/config.yaml\nnext:\n  sudo mellomting key create local\n  sudo systemctl enable --now mellomting\n",
		},
		{
			"default path without a unit",
			initArguments{ConfigPath: config.DefaultConfigPath},
			"initialized /etc/mellomting/config.yaml\nnext:\n  mellomting key create local\n  mellomting serve\n",
		},
		{
			"per-user on macOS",
			initArguments{ConfigPath: "/Users/a/.config/mellomting/config.yaml", User: true, LaunchdHint: true},
			"initialized /Users/a/.config/mellomting/config.yaml\nnext:\n  mellomting key create local\n  mellomting serve\nor, to run it at login:\n  mellomting install --launchd\n",
		},
		{
			"custom path with a unit",
			initArguments{ConfigPath: "/srv/mt/config.yaml", UnitInstalled: true},
			"initialized /srv/mt/config.yaml\nnext:\n  mellomting key create local --config-dir /srv/mt\n  mellomting serve --config-dir /srv/mt\n",
		},
		{
			"connectors with a unit",
			initArguments{ConfigPath: config.DefaultConfigPath, UnitInstalled: true, Connectors: true},
			"initialized " + config.DefaultConfigPath + "\nnext:\n  sudo mellomting key create lab --connector lab\n  sudo mellomting key create local --models 'lab/*'\n  sudo systemctl enable --now mellomting\n",
		},
		{
			"file not named config.yaml",
			initArguments{ConfigPath: "/srv/mt/edge.yaml"},
			"initialized /srv/mt/edge.yaml\nnext:\n  mellomting key create local --config /srv/mt/edge.yaml\n  mellomting serve --config /srv/mt/edge.yaml\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			if err := printInitCompletion(&out, tc.args); err != nil {
				t.Fatal(err)
			}
			if out.String() != tc.want {
				t.Fatalf("next steps:\n%s\nwant:\n%s", out.String(), tc.want)
			}
		})
	}
}
