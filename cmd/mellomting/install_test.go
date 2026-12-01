package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"mellomting/internal/auth"
	"mellomting/internal/config"
	"mellomting/internal/launchd"
	"mellomting/internal/systemd"
	"mellomting/internal/version"
)

// writeSourceBinary creates a fake "source binary" with known content and
// a non-world-executable mode, so the tests can verify that install
// installs 0755 explicitly rather than copying the source mode.
func writeSourceBinary(t *testing.T) string {
	t.Helper()
	src := filepath.Join(t.TempDir(), "source-binary")
	if err := os.WriteFile(src, []byte("fake-mellomting-binary-bytes\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return src
}

func TestInstallBinaryInstallsExecutableCopy(t *testing.T) {
	src := writeSourceBinary(t)
	prefix := filepath.Join(t.TempDir(), "prefix")
	dest := filepath.Join(prefix, "bin", version.Name)
	if err := installBinary(src, dest); err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("read installed binary: %v", err)
	}
	if string(got) != string(want) {
		t.Fatalf("installed content = %q, want %q", got, want)
	}
	st, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o755 {
		t.Fatalf("installed mode = %v (want 0755)", st.Mode())
	}
	entries, err := os.ReadDir(filepath.Join(prefix, "bin"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != version.Name {
		t.Fatalf("bin dir entries = %v (want exactly %q, no temp leftovers)", entries, version.Name)
	}
}

func TestInstallBinaryRefusesSymlinkDestination(t *testing.T) {
	src := writeSourceBinary(t)
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "elsewhere")
	if err := os.WriteFile(target, []byte("do-not-touch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(bin, version.Name)
	if err := os.Symlink(target, dest); err != nil {
		t.Fatal(err)
	}
	err := installBinary(src, dest)
	if err == nil {
		t.Fatal("installBinary over a symlink destination succeeded (want refusal)")
	}
	if !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("refusal error = %v (want a symlink mention)", err)
	}
	if b, err := os.ReadFile(target); err != nil || string(b) != "do-not-touch\n" {
		t.Fatalf("symlink target was modified: %q (%v)", b, err)
	}
	st, err := os.Lstat(dest)
	if err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink destination was replaced: st=%v err=%v", st, err)
	}
}

func TestInstallBinaryRefusesDirectoryDestination(t *testing.T) {
	src := writeSourceBinary(t)
	prefix := filepath.Join(t.TempDir(), "prefix")
	dest := filepath.Join(prefix, "bin", version.Name)
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	err := installBinary(src, dest)
	if err == nil || !strings.Contains(err.Error(), "directory") {
		t.Fatalf("installBinary over a directory destination = %v (want refusal)", err)
	}
}

func TestInstallBinaryReplacesExistingAndResetsMode(t *testing.T) {
	src := writeSourceBinary(t)
	prefix := filepath.Join(t.TempDir(), "prefix")
	dest := filepath.Join(prefix, "bin", version.Name)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, []byte("very old content"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := installBinary(src, dest); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "fake-mellomting-binary") || strings.Contains(string(got), "very old content") {
		t.Fatalf("installed content = %q (want the new source bytes)", got)
	}
	st, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o755 {
		t.Fatalf("mode after replace = %v (want 0755)", st.Mode())
	}
}

func TestInstallBinaryAlreadyInstalled(t *testing.T) {
	path := filepath.Join(t.TempDir(), version.Name)
	if err := os.WriteFile(path, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := installBinary(path, path); !errors.Is(err, errAlreadyInstalled) {
		t.Fatalf("installBinary(src=dest) = %v (want errAlreadyInstalled)", err)
	}
}

// TestInstallBinaryNoOpThroughSymlinkedPrefix is the macOS /var case:
// the destination's prefix reaches the same physical file through a
// symlink, so a literal-path comparison misses the no-op.
func TestInstallBinaryNoOpThroughSymlinkedPrefix(t *testing.T) {
	base := t.TempDir()
	realPrefix := filepath.Join(base, "real")
	dest := filepath.Join(realPrefix, "bin", version.Name)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, []byte("existing"), 0o755); err != nil {
		t.Fatal(err)
	}
	linkPrefix := filepath.Join(base, "link")
	if err := os.MkdirAll(linkPrefix, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realPrefix, filepath.Join(linkPrefix, "real")); err != nil {
		t.Fatal(err)
	}
	if err := installBinary(dest, filepath.Join(linkPrefix, "real", "bin", version.Name)); !errors.Is(err, errAlreadyInstalled) {
		t.Fatalf("installBinary through a symlinked prefix = %v (want errAlreadyInstalled)", err)
	}
}

func TestSameResolvedPath(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real", version.Name)
	if err := os.MkdirAll(filepath.Dir(real), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(real, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "real"), filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	if !sameResolvedPath(real, filepath.Join(base, "link", version.Name)) {
		t.Fatal("sameResolvedPath through a symlinked component = false (want true)")
	}
	if sameResolvedPath(real, filepath.Join(base, "missing")) {
		t.Fatal("sameResolvedPath with a missing second path = true (want false)")
	}
}

func TestPerformInstallFresh(t *testing.T) {
	src := writeSourceBinary(t)
	prefix := filepath.Join(t.TempDir(), "prefix")
	code, out, errOut := captureOutput(t, func() int {
		_, c := performInstall(src, prefix)
		return c
	})
	if code != 0 {
		t.Fatalf("performInstall exit = %d, stderr: %s", code, errOut)
	}
	dest := filepath.Join(prefix, "bin", version.Name)
	if !strings.Contains(out, "installed "+version.Version+" at "+dest) {
		t.Fatalf("stdout = %q (want installed %s at %s)", out, version.Version, dest)
	}
	if strings.Contains(out, "log/runtime directories") {
		t.Fatalf("stdout = %q (the install must not print the verbose directory note)", out)
	}
	if st, err := os.Stat(dest); err != nil || st.Mode().Perm() != 0o755 {
		t.Fatalf("installed file state = st:%v err:%v (want a 0755 file)", st, err)
	}
}

func TestPerformInstallTrailingSlashPrefix(t *testing.T) {
	src := writeSourceBinary(t)
	base := t.TempDir()
	code, _, errOut := captureOutput(t, func() int {
		_, c := performInstall(src, base+"/")
		return c
	})
	if code != 0 {
		t.Fatalf("performInstall exit = %d, stderr: %s", code, errOut)
	}
	if _, err := os.Stat(filepath.Join(base, "bin", version.Name)); err != nil {
		t.Fatalf("installed file missing: %v", err)
	}
}

func TestPerformInstallAlreadyInstalled(t *testing.T) {
	prefix := t.TempDir()
	dest := filepath.Join(prefix, "bin", version.Name)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, []byte("existing"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, out, _ := captureOutput(t, func() int {
		_, c := performInstall(dest, prefix)
		return c
	})
	if code != 0 {
		t.Fatalf("performInstall no-op exit = %d (want 0)", code)
	}
	if !strings.Contains(out, "already installed at "+dest) {
		t.Fatalf("stdout = %q (want already installed at %s)", out, dest)
	}
	if strings.Contains(out, "log/runtime directories") {
		t.Fatalf("stdout = %q (the no-op install must not repeat the directory note)", out)
	}
}

// D15: `install` is the sole installation command. The development-era
// top-level `--install` / `-install` forms are rejected as unknown commands,
// and `install` flag/argument errors fail closed before any filesystem write.
func TestInstallDispatch(t *testing.T) {
	t.Run("top-level --install is unknown", func(t *testing.T) {
		code, _, errOut := captureOutput(t, func() int {
			return commandDispatch([]string{"mellomting", "--install"})
		})
		if code != 2 {
			t.Fatalf("commandDispatch --install exit = %d (want 2)", code)
		}
		if !strings.Contains(errOut, `unknown command "--install"`) {
			t.Fatalf("stderr = %q (want unknown command)", errOut)
		}
	})
	t.Run("top-level -install is unknown", func(t *testing.T) {
		code, _, errOut := captureOutput(t, func() int {
			return commandDispatch([]string{"mellomting", "-install"})
		})
		if code != 2 || !strings.Contains(errOut, `unknown command "-install"`) {
			t.Fatalf("-install exit = %d stderr=%q (want 2, unknown command)", code, errOut)
		}
	})
	// Safe-to-run `install` error paths: each fails during flag/argument
	// handling, before currentExecutable or any write to the destination.
	for name, args := range map[string][]string{
		"unknown flag":   {"install", "--bogus"},
		"empty prefix":   {"install", "--prefix", ""},
		"unexpected arg": {"install", "extra"},
	} {
		t.Run(name, func(t *testing.T) {
			code, _, _ := captureOutput(t, func() int {
				return commandDispatch(append([]string{"mellomting"}, args...))
			})
			if code != 2 {
				t.Fatalf("commandDispatch %v exit = %d (want 2)", args, code)
			}
		})
	}
}

func TestInstallCmdUsageErrors(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"unknown flag", []string{"--bogus"}},
		{"unexpected positional", []string{"extra"}},
		{"empty prefix", []string{"--prefix", ""}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, _, _ := captureOutput(t, func() int {
				return installCmd(tc.args)
			})
			if code != 2 {
				t.Fatalf("installCmd %v exit = %d (want 2)", tc.args, code)
			}
		})
	}
}

// TestInstallCmdSystemdFailClosedBeforeWrite proves --systemd fails closed
// before the binary is written when the host cannot provision. Regression:
// previously the binary landed at <prefix>/bin/, then the systemd half
// failed with "requires a Linux host", leaving a half-install behind. On a
// provisionable Linux root host the command would mutate /etc, so that
// path is exercised on a real host, not in a unit test.
func TestInstallCmdSystemdFailClosedBeforeWrite(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("host is Linux; provisioning mutates /etc and is exercised on a real Linux root host")
	}
	prefix := filepath.Join(t.TempDir(), "prefix")
	code, out, _ := captureOutput(t, func() int {
		return installCmd([]string{"--systemd", "--prefix", prefix})
	})
	if code != 1 {
		t.Fatalf("installCmd --systemd exit = %d (want 1: fail closed on non-Linux), stdout=%q", code, out)
	}
	if _, err := os.Stat(filepath.Join(prefix, "bin", version.Name)); !os.IsNotExist(err) {
		t.Fatalf("binary was written before the systemd preflight failed (want not found): %v", err)
	}
}

// TestSystemdNextSteps pins the concise D16 operator-facing post-install
// text: one completion line, at most three next actions, no PLAN references
// (the target host has no repository), no manual pepper generation or
// ownership steps (the installer does them), and no verbose artifact/
// permission inventory.
func TestSystemdNextSteps(t *testing.T) {
	for _, r := range []systemd.Report{
		{ConfigCreated: true, PepperCreated: true, UsersCreated: true},
		{},
	} {
		got := systemdNextSteps("/usr/local/bin/mellomting", r)
		if strings.Contains(got, "PLAN") {
			t.Errorf("next steps reference PLAN:\n%s", got)
		}
		for _, banned := range []string{
			"head -c 64", "/dev/urandom", "chmod 640", "chown root:",
			"left untouched", "service account", "log/state dirs", "0750",
		} {
			if strings.Contains(got, banned) {
				t.Errorf("next steps contain the banned detail %q:\n%s", banned, got)
			}
		}
		for _, want := range []string{
			"Mellomting installed.",
			"editor /etc/mellomting/config.yaml",
			"key create production",
			"systemctl enable --now " + systemd.UnitName,
		} {
			if !strings.Contains(got, want) {
				t.Errorf("next steps missing %q:\n%s", want, got)
			}
		}
	}
}

func TestInstallLaunchdUsageErrors(t *testing.T) {
	for _, args := range [][]string{
		{"--launchd", "--systemd", "--config", "/c"}, // both service managers
		{"--config", "/c"},                           // --config without --launchd
	} {
		code, _, _ := captureOutput(t, func() int { return installCmd(args) })
		if code != 2 {
			t.Errorf("installCmd %q exit = %d, want 2", args, code)
		}
	}
}

func TestCheckLaunchdHost(t *testing.T) {
	if err := checkLaunchdHost("darwin", 501); err != nil {
		t.Errorf("darwin user: %v", err)
	}
	if err := checkLaunchdHost("linux", 501); err == nil {
		t.Error("linux accepted")
	}
	if err := checkLaunchdHost("darwin", 0); err == nil {
		t.Error("root accepted: a LaunchAgent belongs to a user")
	}
}

// On a host that cannot take a LaunchAgent, nothing is installed.
func TestInstallLaunchdFailClosedBeforeWrite(t *testing.T) {
	if runtime.GOOS == "darwin" && os.Geteuid() != 0 {
		t.Skip("host can take a LaunchAgent")
	}
	prefix := filepath.Join(t.TempDir(), "prefix")
	code, _, _ := captureOutput(t, func() int {
		return installCmd([]string{"--launchd", "--config", "/c/config.yaml", "--prefix", prefix})
	})
	if code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if _, err := os.Stat(filepath.Join(prefix, "bin", version.Name)); !os.IsNotExist(err) {
		t.Fatalf("binary written before the preflight failed: %v", err)
	}
}

// A configuration that would not load is refused before anything is
// written, so launchd is never left restarting a daemon that cannot start.
func TestInstallLaunchdRefusesBadConfig(t *testing.T) {
	if runtime.GOOS != "darwin" || os.Geteuid() == 0 {
		t.Skip("needs a macOS user")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := filepath.Join(home, "config.yaml")
	writeFile(t, cfg, "version: 1\nbogus: true\n")
	code, _, errOut := captureOutput(t, func() int {
		return installCmd([]string{"--launchd", "--config", cfg})
	})
	if code != 1 {
		t.Fatalf("exit = %d, want 1; stderr %q", code, errOut)
	}
	for _, p := range []string{filepath.Join(home, ".local", "bin", version.Name), launchd.PlistPath(home)} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s written: %v", p, err)
		}
	}
}

func TestInstallLaunchd(t *testing.T) {
	if runtime.GOOS != "darwin" || os.Geteuid() == 0 {
		t.Skip("needs a macOS user")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := filepath.Join(home, "config.yaml")
	key := filepath.Join(home, "agent.key")
	writeFile(t, cfg, "version: 1\nattach:\n  edge: https://edge.example.org\n  key_file: "+key+"\n  servers: [\"http://127.0.0.1:11434\"]\nshutdown:\n  grace_period: 60s\n")

	// Without its key the agent could not start: refused, nothing written.
	code, _, errOut := captureOutput(t, func() int {
		return installCmd([]string{"--launchd", "--config", cfg})
	})
	if code != 1 || !strings.Contains(errOut, "attach.key_file") {
		t.Fatalf("missing key: exit = %d, stderr %q", code, errOut)
	}
	if _, err := os.Stat(launchd.PlistPath(home)); !os.IsNotExist(err) {
		t.Fatalf("plist written for an agent without its key: %v", err)
	}
	if err := os.WriteFile(key, []byte("mt_agent_test\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	code, out, errOut := captureOutput(t, func() int {
		return installCmd([]string{"--launchd", "--config", cfg})
	})
	if code != 0 {
		t.Fatalf("exit = %d; stderr %q", code, errOut)
	}
	bin := filepath.Join(home, ".local", "bin", version.Name)
	if _, err := os.Stat(bin); err != nil {
		t.Fatalf("binary not under ~/.local: %v", err)
	}
	plist, err := os.ReadFile(launchd.PlistPath(home))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"<string>" + bin + "</string>", "<string>" + cfg + "</string>", "<integer>70</integer>"} {
		if !strings.Contains(string(plist), want) {
			t.Errorf("plist lacks %q:\n%s", want, plist)
		}
	}
	if !strings.Contains(out, "launchctl bootstrap gui/") || strings.Contains(out, "sudo") {
		t.Errorf("next steps:\n%s", out)
	}
}

// A relative prefix is refused before anything is copied.
func TestInstallLaunchdRelativePrefix(t *testing.T) {
	if runtime.GOOS != "darwin" || os.Geteuid() == 0 {
		t.Skip("needs a macOS user")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	chdirIn(t, home)
	cfg := filepath.Join(home, "config.yaml")
	writeFile(t, cfg, "version: 1\nattach:\n  edge: https://edge.example.org\n  key_file: /k/agent.key\n  servers: [\"http://127.0.0.1:11434\"]\n")
	for _, prefix := range []string{"", "~/.local"} {
		code, _, _ := captureOutput(t, func() int {
			return installCmd([]string{"--launchd", "--config", cfg, "--prefix", prefix})
		})
		if code != 2 {
			t.Errorf("--prefix %q: exit = %d, want 2", prefix, code)
		}
	}
	entries, _ := os.ReadDir(home)
	for _, e := range entries {
		if e.Name() != "config.yaml" {
			t.Errorf("left behind: %s", e.Name())
		}
	}
}

// The preflight reads every file serve loads at startup, the CA included.
func TestCheckStartupFilesAttachCA(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "agent.key")
	if err := os.WriteFile(key, []byte("mt_agent_test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Attach: &config.Attach{KeyFile: key, CAFile: filepath.Join(dir, "missing-ca.pem")}}
	if err := checkStartupFiles(cfg); err == nil || !strings.Contains(err.Error(), "attach.ca_file") {
		t.Fatalf("err = %v, want attach.ca_file refused", err)
	}
	cfg.Attach.CAFile = ""
	if err := checkStartupFiles(cfg); err != nil {
		t.Fatal(err)
	}
}

func TestSystemdNextStepsReportsDropIn(t *testing.T) {
	got := systemdNextSteps("/usr/bin/mellomting", systemd.Report{ACMEDropIn: true})
	if !strings.Contains(got, systemd.ACMEDropInPath) || !strings.Contains(got, "CAP_NET_BIND_SERVICE") {
		t.Errorf("output lacks drop-in line: %q", got)
	}
}

// With tls.acme the preflight reads the CA roots and the EAB key too.
func TestCheckStartupFilesACME(t *testing.T) {
	dir := t.TempDir()
	pepper := filepath.Join(dir, "auth.pepper")
	if err := os.WriteFile(pepper, []byte("pepper-requires-16-bytes!!"), 0o600); err != nil {
		t.Fatal(err)
	}
	users := filepath.Join(dir, "users.yaml")
	if err := auth.Update(users, func(*auth.UsersFile) error { return nil }); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.Auth.PepperFile, cfg.Auth.UsersFile = pepper, users
	cfg.Server.TLS.ACME = &config.ACME{CARootFile: filepath.Join(dir, "missing-ca.pem")}
	if err := checkStartupFiles(cfg); err == nil || !strings.Contains(err.Error(), "ca_root_file") {
		t.Fatalf("err = %v, want ca_root_file refused", err)
	}
	cfg.Server.TLS.ACME = &config.ACME{EAB: &config.EAB{KeyID: "kid", MACKeyFile: filepath.Join(dir, "missing-eab.key")}}
	if err := checkStartupFiles(cfg); err == nil || !strings.Contains(err.Error(), "mac_key_file") {
		t.Fatalf("err = %v, want mac_key_file refused", err)
	}
	cfg.Server.TLS.ACME = &config.ACME{}
	if err := checkStartupFiles(cfg); err != nil {
		t.Fatal(err)
	}
}
