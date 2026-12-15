package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"mellomting/internal/auth"
	"mellomting/internal/config"
	"mellomting/internal/landlock"
	"mellomting/internal/sandbox"
	"mellomting/internal/version"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == seccompProbeArg {
		runSeccompProbe()
	}
	os.Exit(commandDispatch(os.Args))
}

// commandDispatch dispatches the top-level command and returns the process
// exit code. It is factored out of main so the dispatch is testable without
// os.Exit.
func commandDispatch(argv []string) int {
	if len(argv) < 2 {
		usage(os.Stderr)
		return 2
	}

	switch argv[1] {
	case "version", "-v", "--version":
		fmt.Fprintln(os.Stdout, version.String())
		return 0
	case "help", "-h", "--help":
		usage(os.Stdout)
		return 0
	case "install":
		return installCmd(argv[2:])
	case "init", "--init":
		return initCmd(argv[2:])
	case "config":
		return configCmd(argv[2:])
	case "sandbox":
		return sandboxCmd(argv[2:])
	case "key":
		return keyCmd(argv[2:])
	case "usage":
		return usageCmd(argv[2:])
	case "top":
		return topCmd(argv[2:])
	case "serve":
		return serveCmd(argv[2:])
	case "connector":
		return connectorCmd(argv[2:])
	case "acme":
		return acmeCmd(argv[2:])
	default:
		fmt.Fprintf(os.Stderr, "mellomting: %s\n", describeUnknownCommand(argv[1]))
		usage(os.Stderr)
		return 2
	}
}

func describeUnknownCommand(cmd string) string {
	return fmt.Sprintf("unknown command %q", cmd)
}

func subcommand(args []string, defaults string) (string, []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return args[0], args[1:]
	}
	return defaults, args
}

// configCmd runs `mellomting config [check|show-effective|upgrade]`.
//
// Exit codes: 0 ok, 1 invalid or unreadable configuration, 2 usage error.
func configCmd(args []string) int {
	if groupHelp(args, "config", "  check           Validate configuration\n  show-effective  Show configuration with defaults\n  upgrade         Replace deprecated YAML keys") {
		return 0
	}
	sub, rest := subcommand(args, "check")
	var summary string
	switch sub {
	case "check":
		summary = "Validate configuration."
	case "show-effective":
		summary = "Show configuration with defaults."
	case "upgrade":
		summary = "Replace deprecated YAML keys in the selected configuration."
	default:
		fmt.Fprintf(os.Stderr, "mellomting: unknown config subcommand %q (want check, show-effective, or upgrade)\n", sub)
		return 2
	}
	fs := commandFlags("config "+sub, summary)
	var dryRun bool
	if sub == "upgrade" {
		fs.BoolVar(&dryRun, "dry-run", false, "print the upgraded YAML without replacing the file")
	}
	var configPath string
	addConfigFlags(fs, &configPath, configDirFlagHelp, configFlagHelp)
	if err := parseCommandFlags(fs, rest); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "mellomting: config %s: unexpected arguments %q\n", sub, fs.Args())
		return 2
	}
	resolved, origin, err := ResolveConfigPath(configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: config %s failed: %v\n", sub, err)
		return 1
	}

	if sub == "upgrade" {
		if err := upgradeConfig(resolved, dryRun, os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "mellomting: config upgrade failed: %v\n", err)
			return 1
		}
		return 0
	}
	if sub == "check" {
		cfg, err := config.Load(resolved)
		if err != nil {
			fmt.Fprintf(os.Stderr, "mellomting: config %s failed: %v\n", sub, err)
			return 1
		}
		system := isSystemConfig(origin, resolved)
		warns, errs := acmeFindings(cfg, resolved, system, acmeRefusedForCgo, os.Getenv)
		if runtime.GOOS == "linux" && cfg.Security.Seccomp.Mode == sandbox.ModeRequired {
			if err := probeSeccomp(); err != nil {
				errs = append(errs, fmt.Sprintf("security.seccomp.mode: required: %v", err))
			}
		}
		warns = append(cfg.Warnings(), warns...)
		for _, w := range warns {
			fmt.Fprintf(os.Stderr, "mellomting: config check: warning: %s\n", w)
		}
		if len(errs) > 0 {
			for _, e := range errs {
				fmt.Fprintf(os.Stderr, "mellomting: config check failed: %s\n", e)
			}
			return 1
		}
		fmt.Fprintf(os.Stdout, "Configuration at %s is valid.\n", resolved)
		return 0
	}

	_, out, err := config.LoadEffective(resolved)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: config %s failed: %v\n", sub, err)
		return 1
	}
	fmt.Fprint(os.Stdout, string(out))
	return 0
}

// sandboxCmd runs `mellomting sandbox check`.
//
// Without -config the command is a pure capability report and exits 0.
// With -config the configured security.landlock policy is enforced in the
// result: mode required plus an unsupported or too-old kernel exits 1.
func sandboxCmd(args []string) int {
	if groupHelp(args, "sandbox", "  check  Report the sandbox this host would enforce") {
		return 0
	}
	sub, rest := subcommand(args, "check")
	if sub != "check" {
		fmt.Fprintf(os.Stderr, "mellomting: unknown sandbox subcommand %q (want check)\n", sub)
		return 2
	}

	fs := commandFlags("sandbox check", "Report the sandbox this host would enforce, and whether it is available.\nWithout a readable configuration, report the capability only.")
	var configPath string
	addConfigFlags(fs, &configPath, configDirFlagHelp, configFlagHelp)
	if err := parseCommandFlags(fs, rest); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "mellomting: sandbox %s: unexpected arguments %q\n", sub, fs.Args())
		return 2
	}

	resolved, _, resolveErr := ResolveConfigPath(configPath)

	// Report the backend for this platform, and the mode that governs
	// it, so the answer is about the sandbox this host would actually
	// enforce rather than the one another host would. No configuration,
	// or an unreadable one found by default, is a capability-only report
	// (no mode); an explicit --config that cannot be loaded is an error.
	mode, minABI := "", landlock.DefaultMinimumABI
	if resolveErr != nil && !errors.Is(resolveErr, errNoConfig) {
		fmt.Fprintf(os.Stderr, "mellomting: sandbox check failed: %v\n", resolveErr)
		return 1
	}
	loadErr := resolveErr
	var cfg *config.Config
	if loadErr == nil {
		cfg, loadErr = config.Load(resolved)
	}
	if loadErr != nil {
		if configPath != "" {
			fmt.Fprintf(os.Stderr, "mellomting: sandbox check failed: %v\n", loadErr)
			return 1
		}
		cfg = &config.Config{}
		cfg.Security.Landlock.MinimumABI = minABI
	}
	b := platformSandbox(cfg)
	if loadErr == nil {
		mode, minABI = b.mode, cfg.Security.Landlock.MinimumABI
	}
	report := b.check()
	isLandlock := report.Backend == landlock.Backend

	fmt.Println("mellomting: sandbox check")
	fmt.Printf("  platform:          %s\n", report.Platform)
	fmt.Printf("  backend:           %s\n", report.Backend)
	if isLandlock {
		fmt.Printf("  library max ABI:   %d\n", landlock.MaxABI)
	}

	ok := report.Supported
	switch {
	case !report.Supported:
		fmt.Printf("  sandbox:           unavailable (%s)\n", report.Reason)
	case isLandlock:
		fmt.Printf("  kernel ABI:        %d\n", report.KernelABI)
		fmt.Printf("  usable ABI:        %d\n", report.UsableABI)
		if report.KernelABI >= landlock.ScopedIPCABI && report.UsableABI < landlock.ScopedIPCABI {
			fmt.Println("  ABI limit:         kernel signal scoping fix unconfirmed")
		}
		if report.UsableABI < landlock.UDPABI {
			fmt.Printf("  UDP restrictions:  unavailable (needs ABI %d)\n", landlock.UDPABI)
		}
		if report.UsableABI < landlock.ScopedIPCABI {
			fmt.Printf("  IPC scoping:       unavailable (needs ABI %d)\n", landlock.ScopedIPCABI)
		}
		ok = report.UsableABI >= minABI
	default:
		fmt.Println("  sandbox:           available")
	}
	if mode != "" {
		fmt.Printf("  mode:              %s\n", mode)
	}
	if isLandlock {
		fmt.Printf("  minimum required:  %d\n", minABI)
	}

	reason := report.Reason
	if report.Supported {
		reason = fmt.Sprintf("usable ABI %d below minimum %d", report.UsableABI, minABI)
	}
	// Report both layers even if the first required one is unavailable.
	code := 0
	fmt.Printf("  %-18s ", report.Backend+" result:")
	switch {
	case mode == sandbox.ModeDisabled:
		fmt.Println("not enforced (mode disabled)")
	case ok && isLandlock:
		fmt.Printf("ok (will enforce Landlock ABI %d)\n", report.UsableABI)
	case ok:
		fmt.Println("ok (will enforce the Seatbelt profile)")
	case mode == "":
		fmt.Printf("report only (%s)\n", reason)
	case mode != sandbox.ModeRequired:
		fmt.Printf("not enforced (%s)\n", reason)
	default:
		fmt.Printf("FAIL (%s)\n", reason)
		code = 1
	}
	if report.Platform == "linux" {
		secMode := cfg.Security.Seccomp.Mode
		if secMode == "" {
			secMode = sandbox.ModeBestEffort
		}
		if secMode == sandbox.ModeDisabled {
			fmt.Println("  seccomp:           disabled")
		} else if err := probeSeccomp(); err != nil {
			fmt.Printf("  seccomp:           unavailable (%s, %v)\n", secMode, err)
			if secMode == sandbox.ModeRequired {
				code = 1
			}
		} else {
			fmt.Printf("  seccomp:           allowlist (%s, TSYNC probe passed)\n", secMode)
		}
	}
	return code
}

// keyCmd runs the offline key-management subcommands (PLAN §29). The daemon
// treats the users file as read-only; only this CLI rewrites it.
//
//	mellomting key create NAME [flags]
//	mellomting key list
//	mellomting key enable|disable|revoke ID
//
// Exit codes: 0 ok, 1 load/validation failure or unknown id, 2 usage error.
func keyCmd(args []string) int {
	if groupHelp(args, "key", "  create NAME  Create an API key\n  list         List keys\n  enable ID    Enable a key\n  disable ID   Disable a key\n  revoke ID    Permanently remove a key") {
		return 0
	}
	sub, rest := subcommand(args, "list")
	switch sub {
	case "create", "list", "enable", "disable", "revoke":
	default:
		fmt.Fprintf(os.Stderr, "mellomting: unknown key subcommand %q (want create, list, enable, disable, or revoke)\n", sub)
		return 2
	}

	c, code := keyParseFlags(sub, rest)
	if c == nil {
		return code
	}

	switch sub {
	case "create":
		return keyCreate(c)
	case "list":
		return keyList(c)
	case "enable":
		return keySetEnabled(c, sub, true)
	case "disable":
		return keySetEnabled(c, sub, false)
	default:
		return keyRevoke(c)
	}
}

// keyFlags is one parsed key subcommand. operand is the NAME of a key to
// create or the ID of a key to enable, disable, or revoke.
type keyFlags struct {
	configPath         string
	operand            string
	models             string
	expires            *time.Time
	concurrentRequests int
	requestsPerSecond  float64
	burst              int
	connector          string
	register           []auth.ConnectorModel
}

// keyOperand names the positional argument of each subcommand; list
// takes none.
var keyOperand = map[string]string{"create": "NAME", "enable": "ID", "disable": "ID", "revoke": "ID"}

func keyParseFlags(sub string, rest []string) (*keyFlags, int) {
	var summary string
	switch sub {
	case "create":
		summary = "Create an API key for NAME. The key is printed once, to stdout.\nIt may use every model unless --models narrows it.\nWith --connector it is a connector key instead: it attaches a daemon to this edge\nand registers models under NAMESPACE/, and can do nothing else.\n--register limits a connector key to the listed advertised ids, each\noptionally served under an alias: --register qwen3-coder:30b=coder,gpt-oss:20b"
	case "list":
		summary = "List keys and their status."
	case "enable":
		summary = "Enable a key."
	case "disable":
		summary = "Disable a key."
	case "revoke":
		summary = "Permanently remove a key."
	}
	operand := keyOperand[sub]
	fs := commandFlags(strings.TrimSpace("key "+sub+" "+operand), summary)
	c := &keyFlags{}
	addConfigFlags(fs, &c.configPath, configDirFlagHelp, configFlagHelp)
	var expires string
	var register string
	if sub == "create" {
		fs.StringVar(&c.models, "models", config.ModelWildcard, "comma-separated `MODELS` the key may use; * means all")
		fs.StringVar(&expires, "expires", "", "expiry `DATE`: YYYY-MM-DD or RFC3339")
		fs.IntVar(&c.concurrentRequests, "concurrent-requests", 0, "maximum concurrent requests (0: use default)")
		fs.Float64Var(&c.requestsPerSecond, "requests-per-second", 0, "request rate limit (0: no rate limit)")
		fs.IntVar(&c.burst, "burst", 0, "rate-limit burst (defaults to one second of rate)")
		fs.StringVar(&c.connector, "connector", "", "create a connector key registering models under `NAMESPACE`/ (* for no prefix)")
		fs.StringVar(&register, "register", "", "with --connector: comma-separated advertised `IDS` the connector may register, each as ID or ID=ALIAS (default: all)")
	}

	// The operand may sit before or after the flags.
	if operand != "" {
		c.operand, rest = subcommand(rest, "")
	}
	if err := parseCommandFlags(fs, rest); err != nil {
		return nil, flagExitCode(err)
	}
	if c.operand == "" && operand != "" && fs.NArg() == 1 {
		c.operand = fs.Arg(0)
	} else if fs.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "mellomting: key %s: unexpected arguments %q\n", sub, fs.Args())
		return nil, 2
	}
	if operand != "" && c.operand == "" {
		fmt.Fprintf(os.Stderr, "mellomting: key %s: missing %s (usage: mellomting key %s %s [flags])\n", sub, operand, sub, operand)
		return nil, 2
	}
	if sub != "create" {
		return c, 0
	}

	// D18: NAME is the key's username segment; validate it before any
	// entropy use or filesystem mutation.
	if err := auth.ValidateUsername(c.operand); err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: key create: %v\n", err)
		return nil, 2
	}
	if c.connector != "" {
		// A connector key uses no model ACL and is not subject to per-key
		// request limits (it makes no requests); refuse flags that would
		// silently do nothing.
		var useless []string
		fs.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "models", "concurrent-requests", "requests-per-second", "burst":
				useless = append(useless, "--"+f.Name)
			}
		})
		if len(useless) > 0 {
			fmt.Fprintf(os.Stderr, "mellomting: key create: %s cannot be combined with --connector: a connector key has no model list or request limits\n", strings.Join(useless, ", "))
			return nil, 2
		}
		if err := config.ValidateConnectorNamespace(c.connector); err != nil {
			fmt.Fprintf(os.Stderr, "mellomting: key create: --connector: %v\n", err)
			return nil, 2
		}
		if register != "" {
			reg, err := parseRegister(register)
			if err == nil {
				err = auth.ValidateRegister(c.connector, reg)
			}
			if err != nil {
				fmt.Fprintf(os.Stderr, "mellomting: key create: --register: %v\n", err)
				return nil, 2
			}
			c.register = reg
		}
	} else if register != "" {
		fmt.Fprintln(os.Stderr, "mellomting: key create: --register needs --connector: only a connector key registers models")
		return nil, 2
	}
	if expires != "" {
		t, err := parseExpiry(expires)
		if err != nil {
			fmt.Fprintf(os.Stderr, "mellomting: key create: invalid --expires %q (want YYYY-MM-DD or RFC3339)\n", expires)
			return nil, 2
		}
		c.expires = &t
	}
	if !config.FiniteRate(c.requestsPerSecond) {
		fmt.Fprintf(os.Stderr, "mellomting: key create: --requests-per-second must be finite, got %v\n", c.requestsPerSecond)
		return nil, 2
	}
	// Per-key limits fail closed on negative values (T-X8); the daemon
	// rejects them at the key-store boundary, the CLI must not emit them
	// in the first place.
	for _, l := range []struct {
		flag  string
		value float64
	}{
		{"concurrent-requests", float64(c.concurrentRequests)},
		{"requests-per-second", c.requestsPerSecond},
		{"burst", float64(c.burst)},
	} {
		if l.value < 0 {
			fmt.Fprintf(os.Stderr, "mellomting: key create: --%s must be >= 0, got %v\n", l.flag, l.value)
			return nil, 2
		}
	}
	return c, 0
}

// parseExpiry accepts a bare date (expiring at the start of that day,
// UTC) or a full RFC 3339 timestamp.
func parseExpiry(s string) (time.Time, error) {
	if t, err := time.Parse(time.DateOnly, s); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, s)
}

// keyState loads configuration and resolves the users-file and pepper paths.
func keyState(c *keyFlags) (cfg *config.Config, usersPath, pepperPath string, exit int) {
	resolved, _, err := ResolveConfigPath(c.configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: key: %v\n", err)
		return nil, "", "", 1
	}
	cfg, err = config.Load(resolved)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: key: load config: %v\n", err)
		return nil, "", "", 1
	}
	if cfg.Attach != nil {
		fmt.Fprintf(os.Stderr, "mellomting: key: %s attaches to an edge and has no keys; manage keys on the edge\n", resolved)
		return nil, "", "", 1
	}
	usersPath = cfg.Auth.UsersFile
	pepperPath = cfg.Auth.PepperFile
	if usersPath == "" {
		fmt.Fprintln(os.Stderr, "mellomting: key: auth.users_file is not set in configuration")
		return nil, "", "", 1
	}
	return cfg, usersPath, pepperPath, 0
}

func keyCreate(c *keyFlags) int {
	cfg, usersPath, pepperPath, exit := keyState(c)
	if exit != 0 {
		return exit
	}

	pepper, err := auth.LoadPepper(pepperPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: key create: %v\n", err)
		return 1
	}

	var models []string
	if c.connector == "" {
		models, err = splitModels(c.models)
		if err != nil {
			fmt.Fprintf(os.Stderr, "mellomting: key create: %v\n", err)
			return 2
		}
	} else {
		if !cfg.Connectors.Enabled {
			fmt.Fprintln(os.Stderr, "mellomting: key create: warning: connectors.enabled is false; the key cannot attach until connectors are enabled")
		}
		if len(c.register) > cfg.Connectors.MaxModels {
			fmt.Fprintf(os.Stderr, "mellomting: key create: warning: %d register entries exceed connectors.max_models (%d); a connector serving them all cannot attach\n", len(c.register), cfg.Connectors.MaxModels)
		}
	}
	// A model not present in the loaded config is legal (an ACL may name
	// a model about to be added), but the operator should hear about it
	// (T-L4).
	for _, m := range models {
		if _, ok := cfg.Models[m]; !ok && !cfg.DiscoversModels() && m != config.ModelWildcard && !strings.HasSuffix(m, config.ModelPrefixWildcardSuffix) {
			fmt.Fprintf(os.Stderr, "mellomting: key create: warning: model %q is not configured; access will apply when it is added\n", m)
		}
	}
	limits := auth.KeyLimits{
		ConcurrentRequests: c.concurrentRequests,
		RequestsPerSecond:  c.requestsPerSecond,
		Burst:              c.burst,
	}

	// D18: generate the key inside the exclusive update, retrying a key-ID
	// collision against the loaded users file at most eight times before
	// failing without mutation.
	var key, id string
	err = auth.Update(usersPath, func(uf *auth.UsersFile) error {
		var genErr error
		key, id, genErr = chooseKeyID(func() (string, string, error) {
			return auth.Generate(c.operand)
		}, uf, 8)
		if genErr != nil {
			return genErr
		}
		uf.Keys = append(uf.Keys, auth.Key{
			ID:         id,
			Name:       c.operand,
			SecretHash: auth.FormatHashValue(auth.Hash(pepper, key)),
			Enabled:    true,
			ExpiresAt:  c.expires,
			Models:     models,
			Limits:     limits,
			Connector:  c.connector,
			Register:   c.register,
		})
		return nil
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: key create: write users file: %v\n", err)
		return 1
	}

	// D14/D18: stdout carries the raw key and a trailing newline only, so a
	// script can capture it directly (KEY=$(mellomting key create ...)). All
	// human context goes to stderr: one ACL-confirmation line plus one apply
	// instruction (PLAN §10, D16). The key is shown exactly once.
	fmt.Fprintln(os.Stdout, key)
	if c.connector != "" {
		fmt.Fprintf(os.Stderr, "Created connector key %q for %s.\n", c.operand, connectorAccess(c.connector, c.register))
		fmt.Fprintln(os.Stderr, keyApplyInstruction)
		return 0
	}
	access := strings.Join(models, ", ")
	if access == config.ModelWildcard {
		access = "all models"
	}
	fmt.Fprintf(os.Stderr, "Created API key %q for %s.\n", c.operand, access)
	fmt.Fprintln(os.Stderr, keyApplyInstruction)
	return 0
}

func keySetEnabled(c *keyFlags, sub string, enable bool) int {
	_, usersPath, _, exit := keyState(c)
	if exit != 0 {
		return exit
	}
	err := auth.Update(usersPath, func(uf *auth.UsersFile) error {
		return setEnabled(uf, c.operand, enable)
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: key %s: %v\n", sub, err)
		return 1
	}
	fmt.Fprintf(os.Stdout, "%sd key %s\n", sub, c.operand)
	fmt.Fprintln(os.Stderr, keyApplyInstruction)
	return 0
}

func keyList(c *keyFlags) int {
	_, usersPath, _, exit := keyState(c)
	if exit != 0 {
		return exit
	}
	uf, err := auth.LoadUsers(usersPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: key list: users file %s: %v\n", usersPath, err)
		return 1
	}
	if len(uf.Keys) == 0 {
		fmt.Println("no keys")
		return 0
	}
	now := time.Now()
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tNAME\tSTATUS\tEXPIRES\tMODELS")
	for _, k := range uf.Keys {
		status, expires := "enabled", "-"
		if !k.Enabled {
			status = "disabled"
		}
		if k.ExpiresAt != nil {
			expires = k.ExpiresAt.UTC().Format(time.RFC3339)
			if k.Enabled && k.ExpiresAt.Before(now) {
				status = "expired"
			}
		}
		access := strings.Join(k.Models, ", ")
		if k.IsConnector() {
			access = "connector: " + connectorAccess(k.Connector, k.Register)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", k.ID, k.Name, status, expires, access)
	}
	w.Flush()
	return 0
}

// connectorAccess describes what a connector key may register, for humans.
func connectorAccess(ns string, reg []auth.ConnectorModel) string {
	if len(reg) == 0 {
		return "models under " + connectorScope(ns)
	}
	names := make([]string, len(reg))
	for i, r := range reg {
		public, _ := config.ConnectorRegisteredName(ns, r.ID, r.As)
		names[i] = public
		if r.As != "" {
			names[i] += " (" + r.ID + ")"
		}
	}
	return strings.Join(names, ", ")
}

// parseRegister splits --register: comma-separated ID or ID=ALIAS.
// Neither ids nor aliases may contain "," or "=" (ValidConnectorModelID).
func parseRegister(s string) ([]auth.ConnectorModel, error) {
	var out []auth.ConnectorModel
	for p := range strings.SplitSeq(s, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		id, alias, _ := strings.Cut(p, "=")
		id, alias = strings.TrimSpace(id), strings.TrimSpace(alias)
		if strings.Contains(p, "=") && alias == "" {
			return nil, fmt.Errorf("%q: empty alias after =", p)
		}
		out = append(out, auth.ConnectorModel{ID: id, As: alias})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%q lists no ids", s)
	}
	return out, nil
}

// connectorScope describes a connector key's namespace for humans.
func connectorScope(ns string) string {
	if ns == config.ConnectorNamespaceWildcard {
		return "any name (no prefix)"
	}
	return ns + "/"
}

// keyApplyInstruction is the one apply instruction printed after a key
// mutation, explaining when the running daemon applies the change.
const keyApplyInstruction = "Key changes apply automatically within about a second."

func keyRevoke(c *keyFlags) int {
	_, usersPath, _, exit := keyState(c)
	if exit != 0 {
		return exit
	}
	err := auth.Update(usersPath, func(uf *auth.UsersFile) error {
		return revoke(uf, c.operand)
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: key revoke: %v\n", err)
		return 1
	}
	fmt.Fprintf(os.Stdout, "revoked key %s\n", c.operand)
	fmt.Fprintln(os.Stderr, keyApplyInstruction)
	return 0
}

func setEnabled(uf *auth.UsersFile, id string, enable bool) error {
	for i := range uf.Keys {
		if uf.Keys[i].ID == id {
			uf.Keys[i].Enabled = enable
			return nil
		}
	}
	return fmt.Errorf("key id %q not found", id)
}

func revoke(uf *auth.UsersFile, id string) error {
	for i := range uf.Keys {
		if uf.Keys[i].ID == id {
			uf.Keys = slices.Delete(uf.Keys, i, i+1)
			return nil
		}
	}
	return fmt.Errorf("key id %q not found", id)
}

// splitModels parses the --models list. The wildcard is accepted only on
// its own: a list that mixes it with names is ambiguous about what the
// operator meant to grant.
func splitModels(s string) ([]string, error) {
	var out []string
	wildcard := false
	for p := range strings.SplitSeq(s, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if p == config.ModelWildcard {
			wildcard = true
			continue
		}
		out = append(out, p)
	}
	switch {
	case wildcard && len(out) > 0:
		return nil, fmt.Errorf("--models: %q mixes the wildcard %q with named models; pass either %q alone or the names alone", s, config.ModelWildcard, config.ModelWildcard)
	case wildcard:
		return []string{config.ModelWildcard}, nil
	case len(out) == 0:
		return nil, errors.New("--models: no model named")
	}
	return out, nil
}

// userIDExists reports whether the users file already holds a key with the
// given ID (D18 collision check).
func userIDExists(uf *auth.UsersFile, id string) bool {
	for i := range uf.Keys {
		if uf.Keys[i].ID == id {
			return true
		}
	}
	return false
}

// chooseKeyID returns a freshly generated key whose ID is not already present
// in uf, retrying at most maxAttempts times (D18). A persistent collision or
// a generator (entropy) failure is returned; the users file is not mutated by
// the selection itself. The generator is injectable so the bounded-retry
// behaviour is testable without real randomness.
func chooseKeyID(generate func() (key, id string, err error), uf *auth.UsersFile, maxAttempts int) (string, string, error) {
	for range maxAttempts {
		key, id, err := generate()
		if err != nil {
			return "", "", err
		}
		if !userIDExists(uf, id) {
			return key, id, nil
		}
	}
	return "", "", fmt.Errorf("key id collision after %d attempts", maxAttempts)
}

func usage(w io.Writer) {
	fmt.Fprint(w, `Usage: mellomting <command> [flags]

  init       Create configuration from inference servers, or to attach them
  serve      Run the proxy, attach to an edge, or both
  connector      Check the attach section's key with the edge
  key        Manage API keys
  usage      Report token usage
  top        Watch traffic, limits and backends (--simulate to try it)
  acme       Retry ACME certificate issuance now
  config     Check, inspect, or upgrade configuration
  sandbox    Check sandbox support
  install    Install the binary, or a systemd or launchd service
  version    Show version
  help       Show this help

Run 'mellomting <command> --help' for details.
`)
}
