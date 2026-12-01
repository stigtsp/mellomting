package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"mellomting/internal/securefile"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"mellomting/internal/auth"
	"mellomting/internal/config"
	"mellomting/internal/launchd"
	"mellomting/internal/systemd"
	"mellomting/internal/tlsconfig"
	"mellomting/internal/version"
)

// defaultInstallPrefix is the conventional FHS prefix for locally
// installed software; the binary is installed at <prefix>/bin/mellomting
// (matching deploy/mellomting.service, which execs
// /usr/local/bin/mellomting).
const defaultInstallPrefix = "/usr/local"

// errAlreadyInstalled is returned by installBinary when source and
// destination are the same resolved path (a re-install on top of itself
// is a no-op, not an error).
var errAlreadyInstalled = errors.New("already installed")

// installCmd runs `mellomting install [--prefix DIR] [--systemd]`: it
// copies the running binary into <prefix>/bin/ (default prefix:
// /usr/local), so a built or downloaded binary can be installed without a
// package manager. With --systemd it additionally provisions the daemon
// as a systemd service (Linux, root): service user, config/log/state/run
// dirs, the hardened unit and logrotate, and a daemon-reload.
//
// Exit codes: 0 ok (including the already-installed no-op), 1 install
// failure, 2 usage error.
func installCmd(args []string) int {
	flags := commandFlags("install", "Install this binary. With --systemd, also prepare the service and configuration.\n"+
		"With --launchd, also install a LaunchAgent that runs serve at login.\n"+
		"Existing configuration and auth files are preserved; the service is not started.")
	prefix := flags.String("prefix", "", "install the binary in `DIR`/bin (default "+defaultInstallPrefix+" as root, otherwise ~/.local)")
	systemdInstall := flags.Bool("systemd", false, "install as a systemd service (Linux, root)")
	launchdInstall := flags.Bool("launchd", false, "install as a LaunchAgent of the current user (macOS, not root)")
	var configPath string
	addConfigFlags(flags, &configPath,
		"with --launchd: the configuration `DIR` to serve (default: the one other commands find)",
		"with --launchd: the configuration file `PATH` to serve")
	if err := parseCommandFlags(flags, args); err != nil {
		return flagExitCode(err)
	}
	if flags.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "mellomting: install: unexpected arguments %q\n", flags.Args())
		return 2
	}
	set := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { set[f.Name] = true })
	switch {
	case *launchdInstall && *systemdInstall:
		fmt.Fprintln(os.Stderr, "mellomting: install: --launchd and --systemd exclude each other")
		return 2
	case !*launchdInstall && (set["config"] || set["config-dir"]):
		fmt.Fprintln(os.Stderr, "mellomting: install: --config-dir and --config need --launchd")
		return 2
	}
	if !set["prefix"] {
		p, err := defaultPrefix(actsAsRoot(os.Getuid(), os.Geteuid()), os.Getenv("HOME"))
		if err != nil {
			fmt.Fprintf(os.Stderr, "mellomting: install: %v\n", err)
			return 1
		}
		*prefix = p
	}
	// Checked before anything is copied: a shell leaves ~ unexpanded in
	// --prefix=~/.local, and a relative prefix would put the binary in
	// the working directory.
	if !filepath.IsAbs(*prefix) {
		fmt.Fprintf(os.Stderr, "mellomting: install: --prefix %q must be an absolute path\n", *prefix)
		return 2
	}
	if *launchdInstall {
		return installLaunchd(*prefix, configPath)
	}
	src, err := currentExecutable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: install: %v\n", err)
		return 1
	}

	// Preflight the systemd half before writing anything, so a run that
	// cannot provision (e.g. a non-Linux host) fails closed without
	// leaving a freshly installed binary behind.
	if *systemdInstall {
		p := &systemd.Provision{}
		if err := p.CheckHost(); err != nil {
			fmt.Fprintf(os.Stderr, "mellomting: install --systemd: %v\n", err)
			return 1
		}
	}

	dest, code := performInstall(src, *prefix)
	if code != 0 {
		return code
	}
	if *systemdInstall {
		p := &systemd.Provision{BinaryPath: dest}
		report, err := p.Run()
		if err != nil {
			fmt.Fprintf(os.Stderr, "mellomting: install --systemd: %v\n", err)
			return 1
		}
		printSystemdNextSteps(dest, report)
	}
	return 0
}

// installLaunchd runs `install --launchd`: the binary under the user's
// prefix and a LaunchAgent serving configPath. Everything that can be
// checked is checked before anything is written.
func installLaunchd(prefix, configPath string) int {
	if err := checkLaunchdHost(runtime.GOOS, os.Geteuid()); err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: install --launchd: %v\n", err)
		return 1
	}
	home := os.Getenv("HOME")
	if !filepath.IsAbs(home) {
		fmt.Fprintln(os.Stderr, "mellomting: install --launchd: HOME is not set to an absolute path")
		return 1
	}
	resolved, _, err := ResolveConfigPath(configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: install --launchd: %v\n", err)
		return 1
	}
	// The plist names the file explicitly, so what the agent loads never
	// depends on launchd's environment.
	abs, err := filepath.Abs(resolved)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: install --launchd: %v\n", err)
		return 2
	}
	// launchd would restart a daemon that cannot start every ten seconds;
	// refuse the configuration here instead.
	cfg, err := config.Load(abs)
	if err == nil {
		err = checkStartupFiles(cfg)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: install --launchd: %v\n", err)
		return 1
	}
	src, err := currentExecutable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: install: %v\n", err)
		return 1
	}
	dest, code := performInstall(src, prefix)
	if code != 0 {
		return code
	}
	agent := launchd.Agent{
		BinaryPath:  dest,
		ConfigPath:  abs,
		LogPath:     launchd.LogPath(home),
		GracePeriod: cfg.Shutdown.GracePeriod.Duration(),
	}
	plist := launchd.PlistPath(home)
	if err := launchd.Install(agent, plist); err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: install --launchd: %v\n", err)
		return 1
	}
	fmt.Fprint(os.Stdout, launchdNextSteps(plist, agent.LogPath))
	return 0
}

// defaultPrefix is where install puts the binary without --prefix: the
// system prefix for root, ~/.local for anyone else, who could not write
// the former and whose daemon runs as them.
func defaultPrefix(root bool, home string) (string, error) {
	if root {
		return defaultInstallPrefix, nil
	}
	if !filepath.IsAbs(home) {
		return "", errors.New("HOME is not set to an absolute path; pass --prefix")
	}
	return filepath.Join(home, ".local"), nil
}

// onPath reports whether dir is one of the directories in path.
func onPath(dir, path string) bool {
	for _, d := range filepath.SplitList(path) {
		if d != "" && filepath.Clean(d) == filepath.Clean(dir) {
			return true
		}
	}
	return false
}

// checkStartupFiles reads the files serve reads before it does anything
// else, which config.Load leaves alone: the agent's key and CA, or the
// proxy's pepper, users file and TLS pair, or the ACME CA roots and EAB
// key. It contacts nothing.
func checkStartupFiles(cfg *config.Config) error {
	if a := cfg.Attach; a != nil {
		if _, err := readSecret(a.KeyFile); err != nil {
			return fmt.Errorf("attach.key_file: %w", err)
		}
		if a.BackendKeyFile != "" {
			if _, err := readSecret(a.BackendKeyFile); err != nil {
				return fmt.Errorf("attach.backend_key_file: %w", err)
			}
		}
		if a.CAFile != "" {
			if _, err := securefile.ReadPublic(a.CAFile, 1<<20); err != nil {
				return fmt.Errorf("attach.ca_file: %w", err)
			}
		}
		return nil
	}
	if _, err := auth.LoadPepper(cfg.Auth.PepperFile); err != nil {
		return fmt.Errorf("auth.pepper_file: %w", err)
	}
	if _, err := auth.LoadUsers(cfg.Auth.UsersFile); err != nil {
		return fmt.Errorf("auth.users_file: %w", err)
	}
	if t := cfg.Server.TLS; t.CertFile != "" || t.KeyFile != "" {
		if _, err := tlsconfig.Files(t.CertFile, t.KeyFile); err != nil {
			return fmt.Errorf("server.tls: %w", err)
		}
	}
	if a := cfg.Server.TLS.ACME; a != nil {
		if _, err := acmeRoots(a, nil); err != nil {
			return err
		}
		if a.EAB != nil {
			if _, err := readEABKey(a.EAB.MACKeyFile); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkLaunchdHost refuses hosts a per-user LaunchAgent does not fit:
// anything but macOS, and root, whose jobs are LaunchDaemons with a
// service account this command does not create.
func checkLaunchdHost(goos string, euid int) error {
	if goos != "darwin" {
		return errors.New("LaunchAgents exist only on macOS; on Linux use --systemd")
	}
	if euid == 0 {
		return errors.New("a LaunchAgent belongs to a user; run this as the user who will run the agent, without sudo")
	}
	return nil
}

// launchdNextSteps is the text after a LaunchAgent install: load it,
// restart it after a change, read its log. launchd reads a plist only
// when the job is bootstrapped, so a reinstall over a loaded job needs a
// bootout first; kickstart restarts the process with the plist it has.
func launchdNextSteps(plist, logPath string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "LaunchAgent written to %s\n\nNext:\n", plist)
	fmt.Fprintf(&b, "  launchctl bootstrap gui/$(id -u) %s\n", plist)
	fmt.Fprintf(&b, "or, if it is already loaded, to pick up this plist:\n")
	fmt.Fprintf(&b, "  launchctl bootout gui/$(id -u)/%s && launchctl bootstrap gui/$(id -u) %s\n", launchd.Label, plist)
	fmt.Fprintf(&b, "After changing the configuration or key:\n")
	fmt.Fprintf(&b, "  launchctl kickstart -k gui/$(id -u)/%s\n", launchd.Label)
	// ExitTimeOut is fixed from it at install time.
	fmt.Fprintf(&b, "After changing shutdown.grace_period, rerun install --launchd and reload it.\n")
	fmt.Fprintf(&b, "Log:\n  tail -f %s\n", logPath)
	return b.String()
}

// performInstall installs the binary at src into <prefix>/bin/ and
// reports the result on stdout/stderr. On success it returns the resolved
// destination path so the caller can pass it to systemd provisioning.
func performInstall(src, prefix string) (dest string, code int) {
	dest = filepath.Join(prefix, "bin", version.Name)
	if err := installBinary(src, dest); err != nil {
		if errors.Is(err, errAlreadyInstalled) {
			fmt.Fprintf(os.Stdout, "already installed at %s\n", dest)
			return dest, 0
		}
		fmt.Fprintf(os.Stderr, "mellomting: install: %v\n", err)
		if errors.Is(err, fs.ErrPermission) {
			fmt.Fprintln(os.Stderr, "mellomting: permission denied; leave out --prefix to install in ~/.local, or use sudo")
		}
		return dest, 1
	}
	fmt.Fprintf(os.Stdout, "installed %s at %s\n", version.Version, dest)
	if bin := filepath.Dir(dest); !onPath(bin, os.Getenv("PATH")) {
		fmt.Fprintf(os.Stdout, "note: %s is not on your PATH; add it, or run %s by its full path\n", bin, dest)
	}
	return dest, 0
}

// systemdNextSteps renders the concise post-install text (D16): one
// completion line and the three remaining operator actions in execution
// order. It deliberately omits the artifact/permission inventory — those
// details live in documentation, not the ordinary success path.
func systemdNextSteps(binaryPath string, r systemd.Report) string {
	var b strings.Builder
	b.WriteString("Mellomting installed.\n\n")
	if r.ACMEDropIn {
		fmt.Fprintf(&b, "Wrote %s: it grants CAP_NET_BIND_SERVICE so serve can bind :80 and :443 for tls.acme, then drops it.\n\n", systemd.ACMEDropInPath)
	}
	b.WriteString("Next:\n")
	fmt.Fprintf(&b, "  sudo editor %s\n", systemd.ConfigPath)
	fmt.Fprintf(&b, "  sudo %s key create production\n", binaryPath)
	fmt.Fprintf(&b, "  sudo systemctl enable --now %s\n", systemd.UnitName)
	return b.String()
}

// printSystemdNextSteps prints the post-install text (systemdNextSteps):
// what provisioning did and the operator's remaining steps.
func printSystemdNextSteps(binaryPath string, r systemd.Report) {
	fmt.Fprint(os.Stdout, systemdNextSteps(binaryPath, r))
}

// installBinary copies src to dest atomically: the copy is written to a
// temporary file in the destination directory, fsynced, and renamed over
// dest, so concurrent readers never observe a partial binary and the
// replace is a single syscall. The installed file is always mode 0755,
// independent of umask and of the source file's mode. installBinary
// refuses to replace a symlink (the same stance as safeUnixListen, PLAN
// §8.3) and returns errAlreadyInstalled when src and dest address the
// same file, including through symlinked path components (macOS's /var
// is a symlink to /private/var).
func installBinary(src, dest string) error {
	if sameResolvedPath(src, dest) {
		return errAlreadyInstalled
	}
	if st, err := os.Lstat(dest); err == nil && st.IsDir() {
		return fmt.Errorf("refusing to replace %q: it is a directory", dest)
	}
	destDir := filepath.Dir(dest)
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return fmt.Errorf("create %q: %w", destDir, err)
	}
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open %q: %w", src, err)
	}
	defer in.Close()
	srcInfo, err := in.Stat()
	if err != nil {
		return fmt.Errorf("stat %q: %w", src, err)
	}
	// securefile.Replace refuses a symlink or non-regular destination,
	// fsyncs the copy and the parent directory, and sets the mode through
	// the descriptor rather than by path.
	return securefile.Replace(dest, 0o755, func(w io.Writer) error {
		n, err := io.Copy(w, in)
		if err != nil {
			return fmt.Errorf("copy %q to %q: %w", src, destDir, err)
		}
		if n != srcInfo.Size() {
			return fmt.Errorf("verify %q: copied %d bytes, source is %d", dest, n, srcInfo.Size())
		}
		return nil
	})
}

// sameResolvedPath reports whether a and b address the same file after
// resolving symlinked path components (macOS's /var is /private/var, so
// a literal-path comparison would miss a no-op re-install). b may not
// exist yet; in that case the install is not a no-op.
func sameResolvedPath(a, b string) bool {
	if a == b {
		return true
	}
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && ra == rb
}

// currentExecutable resolves the path of the running binary.
// os.Executable already resolves symlinks on supported platforms
// (/proc/self/exe on Linux, proc_pidpath on Darwin); EvalSymlinks is a
// defensive re-resolve so the no-op re-install check below is exact.
func currentExecutable() (string, error) {
	p, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve executable path: %w", err)
	}
	if p, err = filepath.EvalSymlinks(p); err != nil {
		return "", fmt.Errorf("resolve executable path: %w", err)
	}
	return p, nil
}
