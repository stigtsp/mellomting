package main

import (
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// chdirIn moves the process working directory to dir for the duration of
// the test and restores it afterwards.
func chdirIn(t *testing.T, dir string) {
	t.Helper()
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(old) })
}

// withConfigs points the resolver at a system configuration and a
// per-user configuration directory under a temporary root, creating each
// that is asked for.
func withConfigs(t *testing.T, system, user bool) (sysPath, userPath string, getenv func(string) string) {
	t.Helper()
	root := t.TempDir()
	sysPath = filepath.Join(root, "etc", "config.yaml")
	userPath = filepath.Join(root, "home", ".config", "mellomting", "config.yaml")
	old := systemConfigPath
	systemConfigPath = sysPath
	t.Cleanup(func() { systemConfigPath = old })
	for _, c := range []struct {
		make bool
		path string
	}{{system, sysPath}, {user, userPath}} {
		if !c.make {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(c.path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(c.path, []byte("version: 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return sysPath, userPath, fakeEnv(map[string]string{"HOME": filepath.Join(root, "home")})
}

// TestResolveConfigPath pins D1: an explicit --config wins and never falls
// back; root reads only the system configuration and never the
// environment; anyone else gets whichever configuration exists, and is
// refused when both or neither do.
func TestResolveConfigPath(t *testing.T) {
	const uid = 1000
	cases := []struct {
		name         string
		system, user bool
		uid, euid    int
		explicit     string
		want         string // "system", "user", the explicit path, or "" for an error
		errHas       string
	}{
		{name: "explicit missing path", explicit: "/nowhere/c.yaml", uid: uid, euid: uid, want: "/nowhere/c.yaml"},
		{name: "explicit wins over both", system: true, user: true, explicit: "/x.yaml", uid: uid, euid: uid, want: "/x.yaml"},
		{name: "unexpanded tilde", explicit: "~/c.yaml", uid: uid, euid: uid, errHas: "did not expand ~"},
		{name: "user only", user: true, uid: uid, euid: uid, want: "user"},
		{name: "system only", system: true, uid: uid, euid: uid, want: "system"},
		{name: "both", system: true, user: true, uid: uid, euid: uid, errHas: "two configurations"},
		{name: "neither", uid: uid, euid: uid, errHas: "create one with mellomting init"},
		{name: "root ignores the user config", system: true, user: true, want: "system"},
		{name: "root without a system config", user: true, errHas: "without sudo"},
		{name: "setuid reads only the system config", system: true, user: true, uid: uid, euid: 0, want: "system"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sysPath, userPath, getenv := withConfigs(t, tc.system, tc.user)
			if tc.euid == 0 {
				// Root must not read the environment at all.
				getenv = func(k string) string { t.Fatalf("root read %s", k); return "" }
			}
			got, _, err := resolveConfigPath(tc.explicit, tc.uid, tc.euid, getenv)
			want := map[string]string{"system": sysPath, "user": userPath}[tc.want]
			if want == "" {
				want = tc.want
			}
			if tc.errHas != "" {
				if err == nil || !strings.Contains(err.Error(), tc.errHas) {
					t.Fatalf("got %q, %v; want an error containing %q", got, err, tc.errHas)
				}
				return
			}
			if err != nil || got != want {
				t.Fatalf("got %q, %v; want %q", got, err, want)
			}
		})
	}
}

// A per-user configuration someone else could change is refused, not
// loaded: group-writable here.
func TestResolveConfigPathRefusesWritableUserConfig(t *testing.T) {
	_, userPath, getenv := withConfigs(t, false, true)
	if err := os.Chmod(userPath, 0o620); err != nil {
		t.Fatal(err)
	}
	if _, _, err := resolveConfigPath("", os.Getuid(), os.Geteuid(), getenv); err == nil || !strings.Contains(err.Error(), "writable") {
		t.Fatalf("err = %v, want a refusal", err)
	}
	if err := os.Chmod(userPath, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.Rename(filepath.Dir(userPath), link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(link, filepath.Dir(userPath)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := resolveConfigPath("", os.Getuid(), os.Geteuid(), getenv); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("symlinked directory: err = %v, want a refusal", err)
	}
}

// TestResolveConfigPathIgnoresCwd pins D1: the working directory is never
// consulted. A ./config.yaml planted by whoever can write the directory
// would choose users_file, pepper_file, the backends and the sandbox mode.
func TestResolveConfigPathIgnoresCwd(t *testing.T) {
	_, _, getenv := withConfigs(t, false, false)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("version: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	chdirIn(t, dir)
	if got, _, err := resolveConfigPath("", 1000, 1000, getenv); err == nil {
		t.Fatalf("resolved %q from nothing; the cwd must never be consulted", got)
	}
}

// TestCwdConfigNotPickedUp pins D1 against the real binary: a valid
// config.yaml sitting in the working directory must not be loaded by a
// config-dependent command run without --config. Running the command from
// a directory someone else can write must not hand them the config, which
// selects the auth files, the backends, and the sandbox mode.
func TestCwdConfigNotPickedUp(t *testing.T) {
	bin := buildCLI(t)
	dir := t.TempDir()
	planted := `version: 1
server:
  listen:
    network: unix
    address: /run/mellomting/x.sock
    mode: "0660"
auth:
  users_file: ` + dir + `/users.yaml
  pepper_file: ` + dir + `/auth.pepper
servers:
  a:
    url: http://127.0.0.1:8001
models:
  m:
    type: generation
    strategy: single
    upstream_model: m
    servers: [a]
`
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(planted), 0o600); err != nil {
		t.Fatal(err)
	}

	code, out, errOut := runCLI(t, bin, dir, "config", "check")
	if code == 0 {
		t.Fatalf("config check loaded the working-directory config (exit 0): %s", out)
	}
	if strings.Contains(out+errOut, filepath.Join(dir, "config.yaml")) {
		t.Fatalf("the planted config was resolved: %s", out+errOut)
	}
	if !strings.Contains(out+errOut, "/etc/mellomting/config.yaml") {
		t.Fatalf("want the system default path in the output, got: %s", out+errOut)
	}

	// Naming it explicitly still works.
	code, out, errOut = runCLI(t, bin, dir, "config", "check", "--config", "./config.yaml")
	if code != 0 {
		t.Fatalf("explicit --config ./config.yaml exit = %d: %s%s", code, out, errOut)
	}
}

// TestConfigHelpNoLookup pins D1: --help performs no config-path lookup and
// succeeds for every config-dependent command. This
// guards against an accidental lookup that would fail on a cwd with a
// hostile ./config.yaml.
func TestConfigHelpNoLookup(t *testing.T) {
	hostile := t.TempDir()
	if err := os.Symlink("/dev/null", filepath.Join(hostile, "config.yaml")); err != nil {
		t.Fatal(err)
	}
	chdirIn(t, hostile)

	commands := map[string]func([]string) int{
		"config check":          func(a []string) int { return configCmd(append([]string{"check"}, a...)) },
		"config show-effective": func(a []string) int { return configCmd(append([]string{"show-effective"}, a...)) },
		"usage report":          func(a []string) int { return usageCmd(append([]string{"report"}, a...)) },
		"serve":                 serveCmd,
		"sandbox check":         func(a []string) int { return sandboxCmd(append([]string{"check"}, a...)) },
		"key create":            func(a []string) int { _, code := keyParseFlags("create", a); return code },
	}
	for name, run := range commands {
		t.Run(name, func(t *testing.T) {
			code, _, _ := captureOutput(t, func() int { return run([]string{"--help"}) })
			if code != 0 {
				t.Fatalf("%s --help exit = %d (want 0)", name, code)
			}
		})
	}
}

// TestConfigFlagPostSubcommand pins D1: --config is accepted at the
// post-command or post-subcommand position and routes to the given path.
func TestConfigFlagPostSubcommand(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "c.yaml")
	cfgContent := `version: 1
server:
  listen:
    network: unix
    address: /run/mellomting/x.sock
    mode: "0660"
auth:
  users_file: ` + dir + `/users.yaml
  pepper_file: ` + dir + `/auth.pepper
servers:
  a:
    url: http://127.0.0.1:8001
models:
  m:
    type: generation
    strategy: single
    upstream_model: m
    servers: [a]
`
	if err := os.WriteFile(cfg, []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}
	chdirIn(t, t.TempDir()) // no ./config.yaml here

	code, out, _ := captureOutput(t, func() int {
		return configCmd([]string{"check", "--config", cfg})
	})
	if code != 0 {
		t.Fatalf("config check --config exit = %d", code)
	}
	if !strings.Contains(out, cfg) {
		t.Fatalf("config check --config output = %q (want resolved path %q)", out, cfg)
	}
}

// TestConfigRootLevelFlagRejected pins D1: a root-level --config is not a
// recognized command and is rejected at dispatch time. Exercised against the
// real binary so os.Exit paths are covered.
func TestConfigRootLevelFlagRejected(t *testing.T) {
	bin := buildCLI(t)
	dir := t.TempDir()
	code, _, errOut := runCLI(t, bin, dir, "--config", filepath.Join(dir, "x.yaml"), "serve")
	if code == 0 {
		t.Fatalf("root-level --config accepted (exit 0)")
	}
	if !strings.Contains(errOut, "unknown command") {
		t.Fatalf("root-level --config stderr = %q (want unknown command)", errOut)
	}
}

// Every config-dependent command rejects trailing operands rather than
// silently ignoring them. A path typed without --config used to be
// discarded, so `config check /some/typo.yaml` reported on the default
// configuration instead — a misleading result from a fail-closed
// validation command.
func TestTrailingArgumentsRejected(t *testing.T) {
	bin := buildCLI(t)
	dir := t.TempDir()
	stray := filepath.Join(dir, "typo.yaml")

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"config check", []string{"config", "check", stray}},
		{"config show-effective", []string{"config", "show-effective", stray}},
		{"sandbox check", []string{"sandbox", "check", stray}},
		{"serve", []string{"serve", stray}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out, errOut := runCLI(t, bin, dir, tc.args...)
			if code != 2 {
				t.Fatalf("exit = %d, want 2 (usage error): %s%s", code, out, errOut)
			}
			if !strings.Contains(errOut, "unexpected arguments") {
				t.Fatalf("stderr = %q, want an unexpected-arguments message", errOut)
			}
		})
	}
}

func fakeEnv(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestUserConfigDir(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string // empty: an error
	}{
		{"xdg", map[string]string{"XDG_CONFIG_HOME": "/x", "HOME": "/h"}, "/x/mellomting"},
		{"relative xdg is ignored", map[string]string{"XDG_CONFIG_HOME": "rel", "HOME": "/h"}, "/h/.config/mellomting"},
		{"home", map[string]string{"HOME": "/h"}, "/h/.config/mellomting"},
		{"no home", map[string]string{}, ""},
		{"relative home", map[string]string{"HOME": "rel"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := userConfigDir(fakeEnv(tc.env))
			if tc.want == "" {
				if err == nil {
					t.Fatalf("userConfigDir = %q, want an error", got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("userConfigDir = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestUserStateDir(t *testing.T) {
	for env, want := range map[string]string{
		"XDG_STATE_HOME=/s":  "/s/mellomting",
		"XDG_STATE_HOME=rel": "/h/.local/state/mellomting",
		"":                   "/h/.local/state/mellomting",
	} {
		m := map[string]string{"HOME": "/h"}
		if k, v, ok := strings.Cut(env, "="); ok {
			m[k] = v
		}
		if got, err := userStateDir(fakeEnv(m)); err != nil || got != want {
			t.Errorf("%q: userStateDir = %q, %v; want %q", env, got, err, want)
		}
	}
}

func TestUserInitPaths(t *testing.T) {
	cfg, sock, err := userInitPaths(fakeEnv(map[string]string{"HOME": "/h"}))
	if err != nil || cfg != "/h/.config/mellomting/config.yaml" || sock != "/h/.local/state/mellomting/admin.sock" {
		t.Fatalf("userInitPaths = %q, %q, %v", cfg, sock, err)
	}
	if _, _, err := userInitPaths(fakeEnv(nil)); err == nil {
		t.Fatal("no HOME: want an error")
	}
	if err := checkSocketPath("/" + strings.Repeat("d", maxSocketPath)); err == nil {
		t.Fatal("admin socket path beyond sun_path accepted")
	}
	if err := checkSocketPath("/h/.local/state/mellomting/admin.sock"); err != nil {
		t.Fatal(err)
	}
}

// A connector has no admin socket, so a state directory too long for one
// does not stop init --edge.
func TestInitEdgeIgnoresLongStateDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("per-user init is not for root")
	}
	t.Setenv("XDG_STATE_HOME", "/"+strings.Repeat("d", maxSocketPath))
	code, _, errOut := captureOutput(t, func() int {
		return initCmd([]string{"--edge", "https://edge.example.org", "--dry-run"})
	})
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
}

func TestEnsurePrivateDirOwnGroup(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a", "mellomting")
	if err := ensurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o700 {
		t.Errorf("mode = %o, want 700", st.Mode().Perm())
	}
	if gid := statGid(t, dir); gid != os.Getegid() {
		t.Errorf("gid = %d, want the caller's %d", gid, os.Getegid())
	}
	// Running it again over the directory it made is fine.
	if err := ensurePrivateDir(dir); err != nil {
		t.Fatalf("second run: %v", err)
	}
}

func TestEnsurePrivateDirRejectsGroupWritable(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "mellomting")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o770); err != nil {
		t.Fatal(err)
	}
	if err := ensurePrivateDir(dir); err == nil {
		t.Fatal("group-writable directory accepted")
	}
}

func TestEnsurePrivateDirRejectsSymlink(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "mellomting")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := ensurePrivateDir(link); err == nil {
		t.Fatal("symlinked directory accepted")
	}
}

func statGid(t *testing.T, path string) int {
	t.Helper()
	st, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return int(st.Sys().(*syscall.Stat_t).Gid)
}

// key commands on a connector's configuration say keys live on the edge,
// instead of failing on the default users file a connector never has.
func TestKeyOnAttachConfig(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfg, []byte("version: 1\nattach:\n  edge: https://edge.example.org\n  key_file: /k/connector.key\n  servers: [\"http://127.0.0.1:11434\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := captureOutput(t, func() int { return keyCmd([]string{"list", "--config", cfg}) })
	if code != 1 || !strings.Contains(errOut, "on the edge") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
}

// A per-user path the caller cannot see (sudo -u with HOME kept) is no
// configuration of theirs: the system one is used, not refused as two.
func TestResolveConfigPathUnreadableHome(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads through the permission bits")
	}
	sysPath, userPath, getenv := withConfigs(t, true, false)
	home := filepath.Dir(filepath.Dir(filepath.Dir(userPath)))
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(home, 0o700) })
	got, _, err := resolveConfigPath("", os.Getuid(), os.Geteuid(), getenv)
	if err != nil || got != sysPath {
		t.Fatalf("got %q, %v; want %q", got, err, sysPath)
	}
}

func TestConfigDirFlag(t *testing.T) {
	parse := func(args ...string) (string, error) {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		var path string
		addConfigFlags(fs, &path, configDirFlagHelp, configFlagHelp)
		return path, fs.Parse(args)
	}
	if p, err := parse("--config-dir", "/srv/mt"); err != nil || p != "/srv/mt/config.yaml" {
		t.Fatalf("--config-dir = %q, %v", p, err)
	}
	// What an installed unit or LaunchAgent passes keeps working.
	if p, err := parse("--config", "/etc/mellomting/config.yaml"); err != nil || p != "/etc/mellomting/config.yaml" {
		t.Fatalf("--config = %q, %v", p, err)
	}
	if _, err := parse("--config-dir", "/a", "--config", "/b/config.yaml"); err == nil {
		t.Fatal("both flags must be refused")
	}
	if _, err := parse("--config-dir", ""); err == nil {
		t.Fatal("an empty directory must be refused")
	}
	if got := configFlagFor("/srv/mt/config.yaml"); got != " --config-dir /srv/mt" {
		t.Fatalf("configFlagFor = %q", got)
	}
	if got := configFlagFor("/srv/mt/edge.yaml"); got != " --config /srv/mt/edge.yaml" {
		t.Fatalf("configFlagFor = %q", got)
	}
}
