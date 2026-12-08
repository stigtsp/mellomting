package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"mellomting/internal/auth"
	"mellomting/internal/backend"
	"mellomting/internal/config"
	"mellomting/internal/discovery"
	"mellomting/internal/landlock"
	"mellomting/internal/sandbox"
	"mellomting/internal/seatbelt"
	"mellomting/internal/securefile"
	"mellomting/internal/systemd"
)

// initSandboxCheck is the capability probe for this platform's sandbox.
// Tests replace it so supported, too-old, and unsupported-host behavior
// is deterministic on every CI platform.
var initSandboxCheck = func() sandbox.Report {
	if runtime.GOOS == "darwin" {
		return seatbelt.Check()
	}
	return landlock.Check()
}

const defaultInitListen = "127.0.0.1:8080"

var (
	initServerNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	initServerNameLike    = regexp.MustCompile(`^[A-Za-z0-9-]+$`)
)

// serverList is a repeatable flag value for --server.
type serverList []string

func (s *serverList) String() string { return strings.Join(*s, ",") }

func (s *serverList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

// initListener is the parsed D17 listener value.
type initListener struct {
	Network        string
	Address        string
	AllowPlaintext bool
}

// initArguments is the fully parsed, preflight-validated form of
// `mellomting init`.
type initArguments struct {
	ConfigPath  string
	UsersPath   string
	PepperPath  string
	Listener    initListener
	Sandbox     initSandbox
	SandboxMode string
	DryRun      bool
	Servers     []discovery.Server
	// Connectors enables connectors (init --connectors): the proxy accepts attaching
	// servers, and --server becomes optional.
	Connectors bool
	// Hosts and ACME are server.hosts and server.tls.acme (init --host,
	// --acme).
	Hosts []string
	ACME  bool
	// User reports init --user: ConfigPath is in the per-user
	// configuration directory and AdminSocket in the per-user state
	// directory, both created by init.
	User        bool
	AdminSocket string
	// LaunchdHint adds install --launchd to the next steps: on macOS,
	// for anyone but root, whom it refuses.
	LaunchdHint bool
	// UnitInstalled reports a mellomting systemd unit on this host, from
	// the installer or the Debian package: the unit, not `serve`, runs
	// the daemon, so the next steps point at systemctl.
	UnitInstalled bool
}

// packagedUnitPath is where the Debian package installs the unit;
// `install --systemd` writes systemd.UnitPath.
const packagedUnitPath = "/lib/systemd/system/" + systemd.UnitName + ".service"

// systemdUnitInstalled reports whether a mellomting unit exists on this
// host, wherever the installer or the package puts it.
func systemdUnitInstalled() bool {
	for _, p := range []string{systemd.UnitPath, packagedUnitPath} {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

// initCmd runs `mellomting init`.
//
// Exit codes: 0 ok, 1 platform/preflight failure, 2 usage error.
func initCmd(args []string) int {
	fs := commandFlags("init", "Create configuration and key files from inference servers.\n"+
		"With --edge, create a configuration that attaches the servers to that\n"+
		"proxy instead; the connector key is read from standard input and checked\n"+
		"with the proxy first:\n\n"+
		"  echo \"$CONNECTOR_KEY\" | sudo mellomting init --edge https://proxy.example.org\n\n"+
		"With --connectors, the proxy also accepts servers that attach themselves\n"+
		"(see init --edge on their side); --server is then optional, and an\n"+
		"edge for connectors alone needs none.\n\n"+
		"Run as root, init writes /etc/mellomting. Run as anyone else, it writes\n"+
		"$XDG_CONFIG_HOME/mellomting (default ~/.config/mellomting), for a daemon\n"+
		"run as yourself; on macOS that is the only choice. Other commands find\n"+
		"either without --config-dir.\n\n"+
		"Requires Linux or macOS; use --dry-run elsewhere. Existing files are preserved.")
	var servers serverList
	var configPath, listen, sandboxMode, edge, caFile, backendKeyFile string
	var dryRun, insecureEdge, user, connectors, acme bool
	var hosts serverList
	fs.Var(&servers, "server", "server `URL` or NAME=URL, required; repeat for multiple servers.\nWith --edge: a plain URL, default "+defaultAttachServer)
	addConfigFlags(fs, &configPath,
		"destination `DIR` (default: /etc/mellomting as root, otherwise ~/.config/mellomting)",
		"destination file `PATH`, for a configuration outside a configuration directory")
	fs.BoolVar(&user, "user", false, "insist on the per-user directories, the default when not root")
	fs.StringVar(&listen, "listen", defaultInitListen, "listener `ADDRESS`: IP:port or absolute socket path")
	fs.StringVar(&sandboxMode, "sandbox", sandbox.ModeBestEffort, "sandbox `MODE` for this platform: required, best-effort, disabled")
	fs.BoolVar(&connectors, "connectors", false, "accept servers that attach as connectors; --server becomes optional")
	fs.Var(&hosts, "host", "DNS `NAME` the proxy is served under; repeat for several")
	fs.BoolVar(&acme, "acme", false, "obtain certificates for the --host names over ACME; --listen defaults to :443")
	fs.BoolVar(&dryRun, "dry-run", false, "validate and print config without writing files")
	fs.StringVar(&edge, "edge", "", "attach the servers to the proxy at `URL` instead of serving them")
	fs.StringVar(&caFile, "ca-file", "", "with --edge: PEM `PATH` of CAs for the proxy (default: system roots)")
	fs.StringVar(&backendKeyFile, "backend-key-file", "", "with --edge: `PATH` of a bearer token for the servers")
	fs.BoolVar(&insecureEdge, "insecure-edge", false, "with --edge: allow a plain http proxy off loopback (sends the connector key unencrypted)")
	if err := parseCommandFlags(fs, args); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "mellomting: init: unexpected arguments %q\n", fs.Args())
		return 2
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	// Either flag names a destination; init treats them alike.
	if set["config-dir"] {
		set["config"] = true
	}
	sandboxSet := set["sandbox"]
	target, err := initTarget(user, set["config"], actsAsRoot(os.Getuid(), os.Geteuid()), dryRun, runtime.GOOS, present(systemConfigPath))
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: init: %v\n", err)
		return 2
	}
	var adminSocket string
	switch target {
	case originSystem:
		configPath = config.DefaultConfigPath
	case originUser:
		user = true
		if configPath, adminSocket, err = userInitPaths(os.Getenv); err != nil {
			fmt.Fprintf(os.Stderr, "mellomting: init: %v\n", err)
			return 2
		}
		// Only a proxy has an admin socket.
		if edge == "" {
			if err := checkSocketPath(adminSocket); err != nil {
				fmt.Fprintf(os.Stderr, "mellomting: init: %v\n", err)
				return 2
			}
		}
	}
	// A unit runs as the service account, which only root sets up;
	// anyone else runs the daemon themselves.
	unitInstalled := os.Geteuid() == 0 && systemdUnitInstalled()
	for _, f := range []string{"connectors", "host", "acme"} {
		if edge != "" && set[f] {
			fmt.Fprintf(os.Stderr, "mellomting: init: --%s is for the proxy; --edge attaches to one\n", f)
			return 2
		}
	}
	if acme && len(hosts) == 0 {
		fmt.Fprintln(os.Stderr, "mellomting: init: --acme needs at least one --host")
		return 2
	}
	if acme && !set["listen"] {
		listen = ":443"
	}
	if edge != "" {
		return initAttachCmd(initAttach{
			configPath: configPath, user: user, edge: edge, servers: servers,
			caFile: caFile, backendKeyFile: backendKeyFile, insecureEdge: insecureEdge,
			sandbox: initSandboxFor(runtime.GOOS), sandboxMode: sandboxMode,
			dryRun: dryRun, unitInstalled: unitInstalled,
		}, set["listen"], sandboxSet)
	}
	for _, f := range []string{"ca-file", "backend-key-file", "insecure-edge"} {
		if set[f] {
			fmt.Fprintf(os.Stderr, "mellomting: init: --%s needs --edge\n", f)
			return 2
		}
	}

	parsed, err := parseInitArguments(connectors, configPath, listen, sandboxMode, sandboxSet, dryRun, []string(servers))
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: init: %v\n", err)
		return 2
	}
	parsed.Hosts, parsed.ACME = hosts, acme
	parsed.UnitInstalled = unitInstalled
	parsed.User = user
	parsed.AdminSocket = adminSocket
	parsed.LaunchdHint = runtime.GOOS == "darwin" && !actsAsRoot(os.Getuid(), os.Geteuid())
	if err := parsed.Sandbox.preflight(parsed.SandboxMode, sandboxSet, initSandboxCheck); err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: init: %v\n", err)
		return 1
	}
	if !parsed.DryRun && !initCommitSupported {
		fmt.Fprintln(os.Stderr, "mellomting: init: creating files requires Linux or macOS; use --dry-run to preview the configuration")
		return 1
	}
	return runInit(parsed)
}

// overwriteError is init's refusal to replace files that exist.
func overwriteError(existing []string) error {
	return fmt.Errorf("refusing to overwrite existing %s; remove them to start over, or write elsewhere with --config-dir", strings.Join(existing, ", "))
}

// initTarget decides where init writes: originFlag for an explicit
// --config, originSystem for /etc/mellomting, originUser for the per-user
// directories. Root writes the system configuration and never reads HOME,
// which under sudo may be the invoking user's; anyone else writes their
// own. Either refuses where the result would be a second configuration
// beside one that exists, which every later command would then refuse;
// a dry run, which writes nothing, previews instead.
func initTarget(user, configSet, root, dryRun bool, goos string, systemExists bool) (string, error) {
	sysDir := filepath.Dir(config.DefaultConfigPath)
	switch {
	case user && configSet:
		return "", errors.New("--user and --config-dir exclude each other")
	case configSet:
		return originFlag, nil
	case root && user:
		return "", errors.New("--user writes your own configuration; run it without sudo")
	case root && goos == "darwin" && !dryRun:
		return "", errors.New("on macOS mellomting runs as you: run init without sudo, or pass --config-dir")
	case root:
		return originSystem, nil
	case systemExists && !dryRun:
		return "", fmt.Errorf("this host has a system configuration in %s; use sudo to change it, or --config-dir DIR for a separate one", sysDir)
	default:
		return originUser, nil
	}
}

// runInit performs discovery, aggregation, rendering, and commit (B9). It is
// non-interactive: a --dry-run writes the exact config YAML to stdout and
// bounded discovery context to stderr and touches no files; otherwise it
// prints a bounded routing summary, writes the artifacts, and prints one
// completion line plus two next commands.
func runInit(args initArguments) int {
	var aggregate discovery.Result
	if len(args.Servers) > 0 {
		var err error
		if aggregate, err = discoverInit(args.Servers); err != nil {
			fmt.Fprintf(os.Stderr, "mellomting: init: %v\n", err)
			return 1
		}
	}
	artifacts, err := renderInitArtifacts(args, aggregate)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: init: %v\n", err)
		return 1
	}

	if args.DryRun {
		if _, err := os.Stdout.Write(artifacts.Config); err != nil {
			fmt.Fprintf(os.Stderr, "mellomting: init: cannot write output: %v\n", err)
			return 1
		}
		if err := printInitSummary(os.Stderr, args, aggregate); err != nil {
			fmt.Fprintf(os.Stderr, "mellomting: init: cannot write output: %v\n", err)
			return 1
		}
		return 0
	}

	// The pre-publication summary must be writable before any filesystem
	// mutation (D10).
	if err := printInitSummary(os.Stdout, args, aggregate); err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: init: cannot write output: %v\n", err)
		return 1
	}
	if args.User {
		// The daemon creates no directories, so the socket's must exist
		// before it starts.
		for _, dir := range []string{filepath.Dir(args.ConfigPath), filepath.Dir(args.AdminSocket)} {
			if err := ensurePrivateDir(dir); err != nil {
				fmt.Fprintf(os.Stderr, "mellomting: init: %v\n", err)
				return 1
			}
		}
	}
	if err := commitInitArtifacts(args, artifacts, nil); err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: init: %v\n", err)
		return 1
	}
	if err := printInitCompletion(os.Stdout, args); err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: init: cannot write output: %v\n", err)
		return 1
	}
	return 0
}

// discoverInit asks each server for its models and groups them.
func discoverInit(servers []discovery.Server) (discovery.Result, error) {
	policy, err := discovery.DerivePolicy(servers)
	if err != nil {
		return discovery.Result{}, err
	}
	results, err := discoverInitServers(context.Background(), servers, policy)
	if err != nil {
		return discovery.Result{}, err
	}
	return discovery.Aggregate(servers, results)
}

func discoverInitServers(ctx context.Context, servers []discovery.Server, policy config.BackendNetwork) (map[string][]string, error) {
	opts := discovery.Options{Network: policy}
	results := make(map[string][]string, len(servers))
	for _, s := range servers {
		ids, err := discovery.Fetch(ctx, s, opts)
		if err != nil {
			return nil, fmt.Errorf("server %s: %w", s.Name, err)
		}
		results[s.Name] = ids
	}
	return results, nil
}

// printInitSummary renders the bounded discovered-routing table (D10/B9):
// at most 20 model rows plus an omitted count. It never prints pepper or
// credential contents.
func printInitSummary(w io.Writer, args initArguments, aggregate discovery.Result) error {
	if len(args.Servers) == 0 {
		_, err := fmt.Fprintln(w, "no servers: models come from attaching connectors")
		return err
	}
	models := aggregate.SortedModels()
	const limit = 20
	if _, err := fmt.Fprintf(w, "discovered %s:\n", plural(len(models), "model")); err != nil {
		return err
	}
	for i, name := range models {
		if i >= limit {
			if _, err := fmt.Fprintf(w, "  (%d more omitted)\n", len(models)-limit); err != nil {
				return err
			}
			break
		}
		if _, err := fmt.Fprintf(w, "  %s: %s\n", name, strings.Join(aggregate.Models[name], ", ")); err != nil {
			return err
		}
	}
	return nil
}

// printInitCompletion prints exactly one completion line and two next
// commands (B9). It never prints pepper or credential contents. The
// default configuration path is every command's default, so --config is
// omitted for it. A systemd unit, where installed, runs the daemon on that
// path alone, so only then is the second step systemctl rather than
// `serve`.
func printInitCompletion(w io.Writer, args initArguments) error {
	configFlag := configFlagFor(args.ConfigPath)
	if args.User || args.ConfigPath == config.DefaultConfigPath {
		configFlag = ""
	}
	sudo, run := "", "mellomting serve"+configFlag
	if args.UnitInstalled && args.ConfigPath == config.DefaultConfigPath {
		sudo, run = "sudo ", "sudo systemctl enable --now "+systemd.UnitName
	}
	steps := []string{sudo + "mellomting key create local" + configFlag, run}
	if args.Connectors {
		// The edge needs a key for its connectors as well as a client key
		// for their namespace.
		steps = []string{sudo + "mellomting key create lab --connector lab" + configFlag,
			sudo + "mellomting key create local --models 'lab/*'" + configFlag, run}
	}
	_, err := fmt.Fprintf(w, "initialized %s\nnext:\n  %s\n", args.ConfigPath, strings.Join(steps, "\n  "))
	if err == nil && args.LaunchdHint {
		_, err = fmt.Fprintf(w, "or, to run it at login:\n  mellomting install --launchd%s\n", configFlag)
	}
	return err
}

func parseInitArguments(connectors bool, configPath, listen, sandboxMode string, sandboxSet, dryRun bool, rawServers []string) (initArguments, error) {
	var servers []discovery.Server
	switch {
	case len(rawServers) > 0:
		var err error
		if servers, err = parseInitServers(rawServers); err != nil {
			return initArguments{}, err
		}
	case !connectors:
		return initArguments{}, fmt.Errorf("at least one --server is required, or --connectors for an edge that connectors attach to\nexample: mellomting init --server http://127.0.0.1:8000")
	}
	if listen == "" {
		listen = defaultInitListen
	}
	listener, err := parseInitListen(listen)
	if err != nil {
		return initArguments{}, err
	}
	if !sandboxSet {
		sandboxMode = sandbox.ModeBestEffort
	}
	switch sandboxMode {
	case sandbox.ModeRequired, sandbox.ModeBestEffort, sandbox.ModeDisabled:
	default:
		return initArguments{}, fmt.Errorf("--sandbox must be required, best-effort, or disabled")
	}
	cfgPath, usersPath, pepperPath, err := resolveInitAuthPaths(configPath)
	if err != nil {
		return initArguments{}, err
	}
	return initArguments{
		ConfigPath:  cfgPath,
		UsersPath:   usersPath,
		PepperPath:  pepperPath,
		Listener:    listener,
		Sandbox:     initSandboxFor(runtime.GOOS),
		SandboxMode: sandboxMode,
		DryRun:      dryRun,
		Servers:     servers,
		Connectors:  connectors,
	}, nil
}

func parseInitServers(raw []string) ([]discovery.Server, error) {
	if len(raw) > discovery.MaxServers {
		return nil, fmt.Errorf("at most %d --server values are accepted", discovery.MaxServers)
	}
	type parsedServer struct {
		name     string
		explicit bool
		url      string
	}
	parsed := make([]parsedServer, 0, len(raw))
	anyExplicit := false
	for _, v := range raw {
		p := parsedServer{url: v}
		if before, after, ok := strings.Cut(v, "="); ok {
			prefix := before
			if prefix == "" || initServerNameLike.MatchString(prefix) {
				p.name = prefix
				p.url = after
				p.explicit = true
				anyExplicit = true
			}
		}
		parsed = append(parsed, p)
	}
	if anyExplicit {
		for i, p := range parsed {
			if !p.explicit {
				return nil, fmt.Errorf("server %d: if any server has a name, all servers must have names", i+1)
			}
		}
	} else if len(parsed) == 1 {
		parsed[0].name = "local"
	} else {
		for i := range parsed {
			parsed[i].name = fmt.Sprintf("local-%d", i+1)
		}
	}

	names := make(map[string]bool, len(parsed))
	destinations := make(map[string]bool, len(parsed))
	out := make([]discovery.Server, 0, len(parsed))
	for i, p := range parsed {
		if !initServerNamePattern.MatchString(p.name) {
			return nil, fmt.Errorf("server %d: invalid name %q; use 1–63 lowercase letters, digits or hyphens, starting with a letter", i+1, p.name)
		}
		if names[p.name] {
			return nil, fmt.Errorf("server %d: duplicate name %q", i+1, p.name)
		}
		names[p.name] = true

		u, err := backend.ParseBaseURL(p.url)
		if err != nil {
			return nil, fmt.Errorf("server %d: %v", i+1, err)
		}
		if u.Path != "" {
			return nil, fmt.Errorf("server %d: URL must not contain a path", i+1)
		}
		host := u.Hostname()
		ip := net.ParseIP(host)
		if ip == nil {
			return nil, fmt.Errorf("server %d: URL host must be a literal IP address", i+1)
		}
		port := u.Port()
		if port == "" {
			return nil, fmt.Errorf("server %d: URL must include an explicit port", i+1)
		}
		portNum, err := strconv.Atoi(port)
		if err != nil || portNum < 1 || portNum > 65535 {
			return nil, fmt.Errorf("server %d: URL port must be decimal in 1..65535", i+1)
		}
		destination := u.Scheme + "|" + canonicalInitIP(ip) + "|" + strconv.Itoa(portNum)
		if destinations[destination] {
			return nil, fmt.Errorf("server %d: duplicate address %s://%s:%d", i+1, u.Scheme, canonicalInitIP(ip), portNum)
		}
		destinations[destination] = true
		out = append(out, discovery.Server{Name: p.name, BaseURL: p.url})
	}
	return out, nil
}

func canonicalInitIP(ip net.IP) string {
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	return ip.String()
}

func parseInitListen(raw string) (initListener, error) {
	if raw == "" {
		return initListener{}, fmt.Errorf("--listen is required")
	}
	if strings.HasPrefix(raw, "/") {
		if !filepath.IsAbs(raw) {
			return initListener{}, fmt.Errorf("--listen Unix path must be absolute")
		}
		cleaned := filepath.Clean(raw)
		if cleaned != raw || cleaned == "/" {
			return initListener{}, fmt.Errorf("--listen Unix path must be an absolute cleaned path")
		}
		return initListener{Network: "unix", Address: cleaned}, nil
	}

	host, portStr, err := net.SplitHostPort(raw)
	if err != nil {
		if strings.Count(raw, ":") >= 3 && !strings.Contains(raw, "/") && !strings.Contains(raw, ".") {
			return initListener{}, fmt.Errorf("--listen IPv6 host must be bracketed")
		}
		return initListener{}, fmt.Errorf("--listen must be host:port or an absolute Unix path")
	}
	if host != "" && strings.Contains(host, ":") && !strings.HasPrefix(raw, "[") {
		return initListener{}, fmt.Errorf("--listen IPv6 host must be bracketed")
	}
	var ip net.IP
	if host != "" {
		ip = net.ParseIP(host)
		if ip == nil {
			return initListener{}, fmt.Errorf("--listen TCP host must be empty or a literal IP address")
		}
	}
	if strings.ContainsAny(portStr, "+-") {
		return initListener{}, fmt.Errorf("--listen port must be decimal in 1..65535")
	}
	for _, r := range portStr {
		if r < '0' || r > '9' {
			return initListener{}, fmt.Errorf("--listen port must be decimal in 1..65535")
		}
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return initListener{}, fmt.Errorf("--listen port must be decimal in 1..65535")
	}

	allowPlaintext := host == ""
	if ip != nil {
		allowPlaintext = !ip.IsLoopback()
	}

	address := ":" + strconv.Itoa(port)
	if host != "" {
		address = net.JoinHostPort(ip.String(), strconv.Itoa(port))
	}
	return initListener{Network: "tcp", Address: address, AllowPlaintext: allowPlaintext}, nil
}

func resolveInitAuthPaths(configRaw string) (configPath, usersPath, pepperPath string, err error) {
	if configRaw == "" {
		configRaw = config.DefaultConfigPath
	}
	abs, err := filepath.Abs(configRaw)
	if err != nil {
		return "", "", "", fmt.Errorf("--config path: %v", err)
	}
	if !filepath.IsAbs(abs) {
		return "", "", "", fmt.Errorf("--config path must be absolute after resolution")
	}
	dir := filepath.Dir(abs)
	return abs, filepath.Join(dir, "users.yaml"), filepath.Join(dir, "auth.pepper"), nil
}

// initSandbox is the sandbox of the platform init is writing a
// configuration for: the section that governs it (PLAN §53.1). Both
// platforms default to best-effort, so only the section varies.
type initSandbox struct {
	section string
}

const (
	landlockSection = "landlock"
	seatbeltSection = "seatbelt"
)

func initSandboxFor(goos string) initSandbox {
	if goos == "darwin" {
		return initSandbox{section: seatbeltSection}
	}
	return initSandbox{section: landlockSection}
}

// doc renders the sandbox section of the generated configuration, or nil
// for the default mode: a generated file states only what --sandbox
// changed, and Landlock's minimum_abi is left to its default as well.
func (s initSandbox) doc(mode string) map[string]any {
	if mode == sandbox.ModeBestEffort {
		return nil
	}
	return map[string]any{"mode": mode}
}

// preflight refuses to write a configuration this host could not then
// serve: a required sandbox the platform cannot enforce would make the
// very next command fail closed. Turning the sandbox off entirely stays
// deliberate — best-effort still applies one wherever it can.
func (s initSandbox) preflight(mode string, explicit bool, check func() sandbox.Report) error {
	if mode == sandbox.ModeDisabled {
		if !explicit {
			return fmt.Errorf("--sandbox %s must be supplied explicitly", mode)
		}
		return nil
	}
	if mode != sandbox.ModeRequired {
		return nil
	}
	report := check()
	if !report.Supported {
		return fmt.Errorf("%s required but unavailable: %s; use --sandbox best-effort to allow running without it", s.section, report.Reason)
	}
	if s.section == landlockSection && report.KernelABI < landlock.DefaultMinimumABI {
		return fmt.Errorf("landlock ABI %d is below the required minimum %d; use --sandbox best-effort to allow running without it", report.KernelABI, landlock.DefaultMinimumABI)
	}
	return nil
}

// initPepperRand is the pepper entropy source. Tests replace it with a
// deterministic source while the production path remains crypto/rand.
var initPepperRand = func(n int) ([]byte, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return nil, fmt.Errorf("generate pepper: %w", err)
	}
	return b, nil
}

// initArtifacts is the fully rendered and validated in-memory output of
// init. No byte in this value has been written to disk.
type initArtifacts struct {
	Config     []byte
	Users      []byte
	Pepper     []byte
	Normalized *config.Config
}

// renderInitArtifacts builds the exact config, users, and pepper bytes from
// parsed arguments and discovered models (B7). It parses and validates the
// rendered config and users representation before returning, and it never
// touches the filesystem.
func renderInitArtifacts(args initArguments, discovered discovery.Result) (initArtifacts, error) {
	var policy config.BackendNetwork
	if len(args.Servers) > 0 {
		if len(discovered.Models) == 0 {
			return initArtifacts{}, errors.New("discovery returned no models")
		}
		var err error
		if policy, err = discovery.DerivePolicy(args.Servers); err != nil {
			return initArtifacts{}, err
		}
	}

	pepper, err := initPepperRand(auth.PepperBytes)
	if err != nil {
		return initArtifacts{}, err
	}
	if err := auth.ValidatePepper(pepper); err != nil {
		return initArtifacts{}, err
	}
	pepperBytes := []byte(auth.EncodePepper(pepper))

	usersBytes := auth.EmptyUsersBytes()
	if _, err := auth.ParseUsers(usersBytes); err != nil {
		return initArtifacts{}, fmt.Errorf("render empty users file: %w", err)
	}

	configBytes, err := renderInitConfig(args, discovered, policy)
	if err != nil {
		return initArtifacts{}, err
	}
	cfg, err := config.ParseAt(configBytes, args.ConfigPath)
	if err != nil {
		return initArtifacts{}, fmt.Errorf("rendered configuration failed validation: %w", err)
	}

	return initArtifacts{
		Config:     configBytes,
		Users:      usersBytes,
		Pepper:     pepperBytes,
		Normalized: cfg,
	}, nil
}

func renderInitConfig(args initArguments, discovered discovery.Result, policy config.BackendNetwork) ([]byte, error) {
	// The one-line listen: a unix socket gets the default mode, and the
	// users file and pepper are written beside the configuration, where
	// it looks for them when it does not name them.
	server := map[string]any{
		"listen": args.Listener.Address,
	}
	if args.AdminSocket != "" {
		server["admin_socket"] = args.AdminSocket
	}
	if len(args.Hosts) > 0 {
		server["hosts"] = args.Hosts
	}
	if args.ACME {
		server["tls"] = map[string]any{"acme": true}
	} else if args.Listener.Network == "tcp" && args.Listener.AllowPlaintext {
		server["allow_plaintext_non_loopback"] = true
	}

	var networkDoc map[string]any
	switch policy.Mode {
	case "":
		// No servers: the default, loopback-only, is left unwritten.
	case "loopback-only":
		networkDoc = map[string]any{"mode": policy.Mode}
	case "allowed-cidrs":
		networkDoc = map[string]any{
			"mode":  policy.Mode,
			"cidrs": policy.CIDRs,
		}
	default:
		return nil, fmt.Errorf("unsupported derived backend network policy %q", policy.Mode)
	}

	security := map[string]any{}
	if networkDoc != nil {
		security["backend_network"] = networkDoc
	}
	if sb := args.Sandbox.doc(args.SandboxMode); sb != nil {
		security[args.Sandbox.section] = sb
	}

	servers := make(map[string]any, len(args.Servers))
	for _, s := range args.Servers {
		servers[s.Name] = map[string]any{"url": s.BaseURL}
	}

	models := make(map[string]any, len(discovered.Models))
	for _, name := range discovered.SortedModels() {
		replicas := append([]string(nil), discovered.Models[name]...)
		models[name] = map[string]any{"servers": replicas}
	}

	doc := map[string]any{"version": 1, "server": server}
	if len(security) > 0 {
		doc["security"] = security
	}
	if len(servers) > 0 {
		doc["servers"], doc["models"] = servers, models
	}
	if args.Connectors {
		doc["connectors"] = map[string]any{"enabled": true}
	}
	out, err := yaml.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("render configuration: %w", err)
	}
	return out, nil
}

// commitFileIdentity is the platform-independent identity of one filesystem
// object. It is used to revalidate opened parents and to roll back only the
// inodes this invocation created.
type commitFileIdentity struct {
	Dev  uint64
	Ino  uint64
	Mode uint64
	Uid  uint64
	Gid  uint64
}

// commitOps is the filesystem seam for the D4 init transaction. The
// production implementation (Linux and darwin) is directory-FD-relative.
type commitOps interface {
	openParent(path string) (fd int, id commitFileIdentity, err error)
	fstatParent(fd int) (commitFileIdentity, error)
	lstatInDir(fd int, name string) (commitFileIdentity, error)
	createInDir(fd int, name string, mode uint32) (fileFD int, id commitFileIdentity, err error)
	fchownFile(fd int, name string, gid int) error
	fchmodFile(fd int, name string, mode uint32) error
	writeAll(fd int, name string, data []byte) error
	fsyncFile(fd int, name string) error
	fstatFile(fd int, name string) (commitFileIdentity, error)
	closeFile(fd int, name string) error
	linkInDir(fd int, oldname, newname string) error
	unlinkInDir(fd int, name string) error
	fsyncDir(fd int) error
}

type commitFile struct {
	temp      string
	final     string
	path      string
	data      []byte
	fd        int
	id        commitFileIdentity
	published bool
}

// commitInitArtifacts publishes rendered init artifacts with create-only,
// directory-FD-relative semantics (D4/D5). It never overwrites an existing
// final path and never follows a final-component symlink. A --dry-run
// invocation returns from runInit before reaching this function.
func commitInitArtifacts(args initArguments, artifacts initArtifacts, ops commitOps) error {
	return commitFiles([]commitFile{
		{path: args.PepperPath, data: artifacts.Pepper},
		{path: args.UsersPath, data: artifacts.Users},
		{path: args.ConfigPath, data: artifacts.Config},
	}, ops)
}

// commitFiles publishes files that share one directory, create-only and
// directory-FD-relative (D4/D5), the last one (the configuration that
// names the others) only after the rest are durable.
func commitFiles(files []commitFile, ops commitOps) error {
	if ops == nil {
		if !initCommitSupported {
			return errors.New("open destination directory: local init commit needs Linux or macOS")
		}
		ops = defaultCommitOps()
	}
	dir := filepath.Dir(files[0].path)
	for i := range files {
		if filepath.Dir(files[i].path) != dir {
			return fmt.Errorf("%s and %s must share one parent directory", files[0].path, files[i].path)
		}
		files[i].final = filepath.Base(files[i].path)
		files[i].temp = fmt.Sprintf(".mellomting-init-%d-%s.tmp", os.Getpid(), files[i].final)
	}

	dirFD, dirID, err := ops.openParent(dir)
	if err != nil {
		return fmt.Errorf("open destination directory: %w", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = ops.closeFile(dirFD, dir)
		}
	}()

	if uint64(os.Geteuid()) != dirID.Uid {
		return fmt.Errorf("destination directory %s must be owned by the effective user", dir)
	}
	if dirID.Mode&0o022 != 0 {
		return fmt.Errorf("destination directory %s must not be group- or world-writable", dir)
	}
	if id, err := ops.fstatParent(dirFD); err != nil {
		return fmt.Errorf("revalidate destination directory: %w", err)
	} else if id.Dev != dirID.Dev || id.Ino != dirID.Ino {
		return fmt.Errorf("destination directory %s changed after it was opened", dir)
	}

	var existing []string
	for _, f := range files {
		if _, err := ops.lstatInDir(dirFD, f.final); err == nil {
			existing = append(existing, f.path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("stat destination %s: %w", f.path, err)
		}
	}
	if len(existing) > 0 {
		return overwriteError(existing)
	}

	// Group and mode follow the destination directory by the rule
	// securefile.ReplacePreservingOwner applies to the files `key create`
	// writes later, so both leave the same shape: the service group with
	// group-read at 0640 where the chown succeeds, the caller's own group
	// at 0600 where it is not permitted. Files are created at 0600 and
	// widened through the descriptor (umask cannot clip an fchmod), all
	// before publication, so a service-readable file never exists at its
	// final path in any other state.
	gid, adopt := securefile.ServiceGroup(int(dirID.Gid), os.Getegid())
	for i := range files {
		fd, id, err := ops.createInDir(dirFD, files[i].temp, 0o600)
		if err != nil {
			rollbackCommitFiles(ops, dirFD, files)
			return fmt.Errorf("create temporary %s: %w", files[i].temp, err)
		}
		files[i].fd = fd
		files[i].id = id
		if !adopt {
			continue
		}
		err = ops.fchownFile(fd, files[i].temp, gid)
		if errors.Is(err, fs.ErrPermission) {
			continue // not a member of the group: the file stays 0600, as key create leaves it
		}
		if err != nil {
			rollbackCommitFiles(ops, dirFD, files)
			return fmt.Errorf("give %s the group of %s (gid %d): %w", files[i].path, dir, gid, err)
		}
		if err := ops.fchmodFile(fd, files[i].temp, 0o640); err != nil {
			rollbackCommitFiles(ops, dirFD, files)
			return fmt.Errorf("chmod %s: %w", files[i].temp, err)
		}
	}

	for i := range files {
		if err := ops.writeAll(files[i].fd, files[i].temp, files[i].data); err != nil {
			rollbackCommitFiles(ops, dirFD, files)
			return fmt.Errorf("write %s: %w", files[i].temp, err)
		}
		if err := ops.fsyncFile(files[i].fd, files[i].temp); err != nil {
			rollbackCommitFiles(ops, dirFD, files)
			return fmt.Errorf("fsync %s: %w", files[i].temp, err)
		}
		if id, err := ops.fstatFile(files[i].fd, files[i].temp); err != nil {
			rollbackCommitFiles(ops, dirFD, files)
			return fmt.Errorf("revalidate %s: %w", files[i].temp, err)
		} else if id.Dev != files[i].id.Dev || id.Ino != files[i].id.Ino {
			rollbackCommitFiles(ops, dirFD, files)
			return fmt.Errorf("%s changed after it was created", files[i].temp)
		}
		if err := ops.closeFile(files[i].fd, files[i].temp); err != nil {
			rollbackCommitFiles(ops, dirFD, files)
			return fmt.Errorf("close %s: %w", files[i].temp, err)
		}
		files[i].fd = -1
	}

	// D4 order: publish and unlink every entry but the config, durably
	// sync the directory, then publish the config destination last.
	last := len(files) - 1
	for i := range last {
		if err := publishCommitFile(ops, dirFD, &files[i]); err != nil {
			rollbackCommitFiles(ops, dirFD, files)
			return err
		}
	}
	if err := ops.fsyncDir(dirFD); err != nil {
		rollbackCommitFiles(ops, dirFD, files)
		return fmt.Errorf("fsync destination directory: %w", err)
	}
	if err := publishCommitFile(ops, dirFD, &files[last]); err != nil {
		rollbackCommitFiles(ops, dirFD, files)
		return err
	}
	if err := ops.fsyncDir(dirFD); err != nil {
		rollbackCommitFiles(ops, dirFD, files)
		return fmt.Errorf("fsync destination directory: %w", err)
	}

	closed = true
	return nil
}

func publishCommitFile(ops commitOps, dirFD int, f *commitFile) error {
	id, err := ops.lstatInDir(dirFD, f.temp)
	if err != nil {
		return fmt.Errorf("revalidate %s: %w", f.temp, err)
	}
	if id.Dev != f.id.Dev || id.Ino != f.id.Ino {
		return fmt.Errorf("%s changed after it was created", f.temp)
	}
	if err := ops.linkInDir(dirFD, f.temp, f.final); err != nil {
		return fmt.Errorf("publish %s: %w", f.path, err)
	}
	f.published = true
	if err := ops.unlinkInDir(dirFD, f.temp); err != nil {
		return fmt.Errorf("unlink %s: %w", f.temp, err)
	}
	return nil
}

func rollbackCommitFiles(ops commitOps, dirFD int, files []commitFile) {
	for _, file := range slices.Backward(files) {
		if !file.published {
			continue
		}
		if id, err := ops.lstatInDir(dirFD, file.final); err == nil && id.Dev == file.id.Dev && id.Ino == file.id.Ino {
			_ = ops.unlinkInDir(dirFD, file.final)
		}
	}
	for _, file := range slices.Backward(files) {
		if file.id.Ino == 0 {
			continue
		}
		if id, err := ops.lstatInDir(dirFD, file.temp); err == nil && id.Dev == file.id.Dev && id.Ino == file.id.Ino {
			_ = ops.unlinkInDir(dirFD, file.temp)
		}
	}
}
