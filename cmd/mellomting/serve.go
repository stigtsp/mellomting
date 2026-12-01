// Command serve: run the Mellomting proxy daemon (PLAN §92).
//
// Startup is fail-closed: configuration, the key store, the pepper,
// backend URL/validation, and (when required) the sandbox gate must all
// succeed before the listener accepts traffic. On SIGINT/SIGTERM the
// daemon performs the graceful shutdown sequence (PLAN §74).
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"mellomting/internal/accounting"
	"mellomting/internal/acme"
	"mellomting/internal/adminapi"
	"mellomting/internal/agent"
	"mellomting/internal/auth"
	"mellomting/internal/backend"
	"mellomting/internal/config"
	"mellomting/internal/httpapi"
	"mellomting/internal/inflight"
	"mellomting/internal/landlock"
	"mellomting/internal/limiter"
	"mellomting/internal/logging"
	"mellomting/internal/proxy"
	"mellomting/internal/routing"
	"mellomting/internal/sandbox"
	"mellomting/internal/seatbelt"
	"mellomting/internal/securefile"
	"mellomting/internal/stats"
	"mellomting/internal/tlsconfig"
	"mellomting/internal/version"
)

// adminSocketMode keeps the live-request view to the service account
// and root: it shows every caller's address, user agent and token use,
// which is not the ingress's audience.
const adminSocketMode = "0600"

// listenerAddrs is the set of bound sockets the sandbox policy must
// keep open.
func listenerAddrs(lns ...net.Listener) []net.Addr {
	addrs := make([]net.Addr, 0, len(lns))
	for _, ln := range lns {
		if ln != nil {
			addrs = append(addrs, ln.Addr())
		}
	}
	return addrs
}

// daemon holds the fully-wired components of one Mellomting instance.
type daemon struct {
	users     *usersWatcher // polls the users file for changes (PLAN §30)
	cfg       *config.Config
	log       *slog.Logger
	api       *httpapi.Server
	proxy     *proxy.Proxy
	acc       *accounting.Writer // usage JSONL writer; nil when disabled
	live      *inflight.Registry // in-flight requests, for `mellomting top`
	pepper    []byte             // HMAC pepper, loaded once at startup (PLAN §27)
	tlsConfig *tls.Config        // listener TLS (PLAN §67, §68); nil when absent
	certs     *acme.Manager      // ACME issuance (PLAN §68); nil without tls.acme
	agents    *agent.Registry    // attached agents (PLAN §104); nil when disabled
	// stats serves throughput history on the admin socket; nil without
	// one, so nothing is recorded that nobody can read.
	stats *statsSource
	// pollModels keeps /v1/models' view of what the configured servers
	// report until its context ends.
	pollModels func(context.Context)
}

// serveCmd runs the proxy daemon.
//
// Exit codes: 0 clean shutdown, 1 startup or shutdown failure,
// 2 usage error.
func serveCmd(args []string) int {
	fs := commandFlags("serve", "Run the proxy until interrupted. Configuration changes need a restart;\nkey changes apply automatically; SIGHUP (systemctl reload) checks at once.")
	var configPath string
	addConfigFlags(fs, &configPath, configDirFlagHelp, configFlagHelp)
	if err := parseCommandFlags(fs, args); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "mellomting: serve: unexpected arguments %q\n", fs.Args())
		return 2
	}
	resolved, origin, err := ResolveConfigPath(configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: serve: %v\n", err)
		return 1
	}
	cfg, err := config.Load(resolved)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: serve: invalid configuration: %v\n", err)
		return 1
	}
	// The ring copies the log for top from the first line, before it is
	// known whether an admin socket will serve it; it is dropped below if
	// none does.
	logs := logging.NewRing()
	log, err := newDaemonLogger(cfg, logs)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mellomting: serve: invalid logging configuration: %v\n", err)
		return 1
	}
	log.Info("configuration loaded", "path", resolved, "origin", origin)

	if cfg.Attach != nil {
		logs.Disable() // an attach-only daemon has no admin socket
		return serveAttach(cfg, log)
	}

	// Decided before the first bind, the admin socket's included: a cgo
	// build refuses tls.acme before it holds any socket.
	system := isSystemConfig(origin, resolved)
	if err := prepareACME(cfg, system, os.Getenv); err != nil {
		log.Error("startup failed", "error_class", "startup")
		fmt.Fprintf(os.Stderr, "mellomting: serve: %v\n", err)
		return 1
	}

	// The admin socket is bound before the sandbox, as the policy has to
	// name every listener the daemon keeps answering on, and before the
	// daemon is built, so a default socket that cannot be bound turns
	// off the tracking behind it too.
	adminLn, err := openAdminSocket(cfg, log)
	if err != nil {
		log.Error("admin listener failed", "error_class", "listener")
		fmt.Fprintf(os.Stderr, "mellomting: serve: admin socket: %v\n", err)
		return 1
	}
	closeAdmin := func() {
		if adminLn != nil {
			_ = adminLn.Close()
		}
	}

	if adminLn == nil {
		logs.Disable()
	}
	d, err := buildDaemon(cfg, log)
	if err == nil && d.stats != nil {
		d.stats.logs = logs
	}
	if err == nil && d.certs != nil {
		// storage_dir exists now (OpenStore made it) and the sandbox, which
		// grants it, is still to come.
		if errs := acmeStorageOverlaps(cfg, resolved); len(errs) > 0 {
			msgs := make([]string, len(errs))
			for i, e := range errs {
				msgs[i] = e.Error()
			}
			err = errors.New(strings.Join(msgs, "; "))
		}
	}
	if err != nil {
		closeAdmin()
		log.Error("startup failed", "error_class", "startup")
		fmt.Fprintf(os.Stderr, "mellomting: serve: %v\n", err)
		return 1
	}

	ln, err := buildListener(cfg.Server.Listen)
	if err != nil {
		closeAdmin()
		log.Error("listener failed", "error_class", "listener", "network", cfg.Server.Listen.Network)
		if d.certs != nil {
			err = privilegedBindError(err, system, runtime.GOOS)
		}
		fmt.Fprintf(os.Stderr, "mellomting: serve: %v\n", err)
		return 1
	}
	// Static TLS (PLAN §67): wrap the listener before the sandbox is
	// applied. The certificate and key were already loaded with the rest
	// of the startup secrets (PLAN §57 step 9).
	if d.tlsConfig != nil {
		ln = tls.NewListener(ln, d.tlsConfig)
	}
	// ACME (PLAN §68): port 80 for HTTP-01, bound before the sandbox like
	// every listener. With both privileged binds done the capability that
	// allowed them is dropped, so the confined process holds none whatever
	// the sandbox mode or ABI.
	var httpLn net.Listener
	if d.certs != nil {
		http01Addr := http01Address(cfg.Server.Listen.Address)
		httpLn, err = mptcpOffListen(http01Addr)
		if err != nil {
			closeAdmin()
			_ = ln.Close()
			log.Error("listener failed", "error_class", "listener", "network", "tcp", "address", http01Addr)
			fmt.Fprintf(os.Stderr, "mellomting: serve: port 80: %v\n", privilegedBindError(err, system, runtime.GOOS))
			return 1
		}
		if err := dropCapabilities(); err != nil {
			closeAdmin()
			_ = ln.Close()
			_ = httpLn.Close()
			log.Error("startup failed", "error_class", "capabilities")
			fmt.Fprintf(os.Stderr, "mellomting: serve: %v\n", err)
			return 1
		}
	}
	// FIX-05/M19: there is deliberately NO deferred os.Remove of the Unix
	// socket path here. Go's net.UnixListener already unlinks the socket
	// when the listener is closed, and Shutdown/Close close it at the
	// start of the grace period (T-L11's liveness check at serve.go:396
	// stays). A deferred os.Remove fires only after serve() returns — up
	// to grace_period later — against whatever then owns the path,
	// unlinking a start-before-stop / blue-green replacement's fresh
	// socket and taking it off the path while its process keeps running.

	if !config.TLSConfigured(cfg.Server.TLS) && !config.ACMEConfigured(cfg.Server.TLS) &&
		cfg.Server.Listen.Network == "tcp" &&
		config.IsNonLoopbackListenAddress(cfg.Server.Listen.Address) &&
		cfg.Server.AllowPlaintextNonLoopback {
		log.Warn("plaintext non-loopback TCP listener is active")
	}

	if cfg.Security.BackendNetwork.Mode == "any" {
		log.Warn("backend_network.mode is \"any\": backend addresses are unrestricted")
	}

	// Sandbox confinement (PLAN §53-63, §95). This is the last step
	// before the listener accepts (PLAN §57 step 19): the policy is
	// applied to every runtime thread and verified before any client
	// request may be processed. No config/secret file descriptors are
	// open here (auth.LoadUsers/LoadPepper and securefile.Read close
	// their own FDs), so the open-file caveat (PLAN §59) is satisfied.
	err = dropLeftoverCapabilities(cfg, log)
	if err == nil {
		err = applySandbox(cfg, listenerAddrs(ln, adminLn, httpLn), log)
	}
	if err != nil {
		log.Error("sandbox enforcement failed", "error_class", "sandbox")
		_ = ln.Close()
		if adminLn != nil {
			_ = adminLn.Close()
		}
		if httpLn != nil {
			_ = httpLn.Close()
		}
		fmt.Fprintf(os.Stderr, "mellomting: serve: %v\n", err)
		return 1
	}

	// The port-80 server starts first, then the ingress, then issuance:
	// the manager's first order needs port 80 answering.
	var httpSrv *http.Server
	httpErr := make(chan error, 1)
	if httpLn != nil {
		port := 443
		if a, ok := ln.Addr().(*net.TCPAddr); ok {
			port = a.Port
		}
		httpSrv = newHTTP01Server(acme.HTTPHandler(cfg.Server.Hosts, port, d.certs), d.log)
		go func() { httpErr <- httpSrv.Serve(httpLn) }()
		defer func() { _ = httpSrv.Close() }()
	}

	srv := newHTTPServer(cfg, d.api, d.log)
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()

	// certsDone closes when the manager has returned, so the drain can
	// wait for an attempt in progress to save its state.
	stopCerts := func() {}
	certsDone := make(chan struct{})
	if d.certs != nil {
		var cctx context.Context
		cctx, stopCerts = context.WithCancel(context.Background())
		defer stopCerts()
		go func() { d.certs.Run(cctx); close(certsDone) }()
	} else {
		close(certsDone)
	}

	if adminLn != nil {
		// Its own server: a slow or wedged admin reader must not touch
		// the ingress, and the admin socket carries no client traffic
		// to bound.
		adminSrv := &http.Server{
			Handler:           adminapi.Handler(d.live, d.agentLister(), d.statsLister(), d.certSource()),
			ReadHeaderTimeout: cfg.Server.ReadHeaderTimeout.Duration(),
		}
		go func() { _ = adminSrv.Serve(adminLn) }()
		defer func() { _ = adminSrv.Close() }()
		sctx, stopSampler := context.WithCancel(context.Background())
		defer stopSampler()
		go runSampler(sctx, d.stats)
		go d.stats.poller.Run(sctx)
		if d.agents != nil {
			go d.agents.PollMetrics(sctx)
		}
		log.Info("admin socket ready", "address", cfg.AdminSocketPath())
	}

	if d.pollModels != nil {
		mctx, stopModels := context.WithCancel(context.Background())
		defer stopModels()
		go d.pollModels(mctx)
	}

	if d.agents != nil {
		actx, stopAgents := context.WithCancel(context.Background())
		go d.agents.Run(actx)
		// Hijacked agent connections are invisible to srv.Shutdown;
		// close them on every exit path.
		defer func() { stopAgents(); d.agents.Close() }()
	}

	d.api.SetReady(true)
	ready := []any{
		"version", version.String(),
		"network", cfg.Server.Listen.Network,
		"address", cfg.Server.Listen.Address,
		"tls", d.tlsConfig != nil,
		"backends", len(cfg.Backends),
		"models", len(cfg.Models),
	}
	if d.certs != nil {
		ready = append(ready, "acme", true, "acme_domains", len(cfg.Server.Hosts))
	}
	log.Info("mellomting ready", ready...)

	// Signals: SIGINT/SIGTERM start the graceful drain (PLAN §74).
	// SIGHUP reloads the users file in place (PLAN §30, T-M10) instead of
	// killing the daemon; the default terminate disposition is suppressed
	// while the signal is registered, so SIGHUP can never kill the
	// process.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigCh)
	usersPoll := time.NewTicker(time.Second)
	defer usersPoll.Stop()

	// exitCode is 1 when a failure, not a signal, started the drain; the
	// drain is the same either way, so buffered accounting is flushed.
	exitCode := 0
	for stopping := false; !stopping; {
		select {
		case <-usersPoll.C:
			d.refreshUsers(false)
		case err := <-errCh:
			// Serve returns before the drain only on failure; the drain
			// still runs, so buffered accounting is flushed.
			log.Error("server stopped", "error_class", "server", "error", err)
			exitCode, stopping = 1, true
		case err := <-httpErr:
			log.Error("port 80 server stopped", "error_class", "server", "error", err)
			exitCode, stopping = 1, true
		case sig := <-sigCh:
			if sig == syscall.SIGHUP {
				d.refreshUsers(true)
				continue
			}
			stopping = true
		}
	}

	log.Info("shutting down", "grace_period", cfg.Shutdown.GracePeriod.Duration().String())
	// PLAN §74: 1-2. stop accepting, reject new admissions. Port 80
	// carries only short plain-HTTP answers, so it closes at once, and no
	// order starts during the drain.
	d.proxy.BeginDraining()
	stopCerts()
	if httpSrv != nil {
		_ = httpSrv.Close()
	}
	// 3. let active streams finish up to the deadline. A second
	// SIGINT/SIGTERM/SIGHUP during the drain forces a prompt exit with an
	// accounting flush instead of being swallowed (T-M11): the drain
	// either completes on its own or the second signal severs remaining
	// handlers.
	timeout := cfg.Shutdown.GracePeriod.Duration()
	gctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	shutdownDone := make(chan struct{})
	go func() {
		_ = srv.Shutdown(gctx)
		close(shutdownDone)
	}()
	forced := false
	select {
	case <-shutdownDone:
	case sig := <-sigCh:
		log.Warn("second signal during drain; forcing shutdown", "signal", sig.String())
		// 4. cancel whatever remains.
		srv.Close()
		<-shutdownDone
		forced = true
	}
	// The manager stops at its next check of the context, but an attempt
	// in progress saves its order and attempt record first; give it what
	// is left of the grace period rather than cut a write short. A forced
	// shutdown does not wait.
	if !forced {
		waitCerts(certsDone, gctx, sigCh, log)
	}
	// 7. close listener. Shutdown already closed it on the clean path,
	// so "use of closed network connection" is expected, not a WARN
	// (T-L12).
	if err := ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		log.Warn("listener close", "error", err)
	}
	// 8. flush and close the accounting writer (PLAN §42). The final-sync
	// error (e.g. ENOSPC) is surfaced here (T-M11), never discarded.
	if d.acc != nil {
		if err := d.acc.Close(); err != nil {
			log.Error("accounting final-sync failed", "error", err)
		}
	}
	log.Info("shutdown complete")
	return exitCode
}

// waitCerts waits for the ACME manager to return, until the grace period
// ends or a second signal arrives. A manager already done is seen first:
// otherwise a grace period that ran out during srv.Shutdown would race it
// and warn about a manager that has stopped.
func waitCerts(done <-chan struct{}, grace context.Context, sigCh <-chan os.Signal, log *slog.Logger) {
	select {
	case <-done:
		return
	default:
	}
	select {
	case <-done:
	case <-grace.Done():
		log.Warn("acme manager still running at the end of the grace period")
	case sig := <-sigCh:
		log.Warn("second signal during drain; forcing shutdown", "signal", sig.String())
	}
}

// openAdminSocket binds the admin socket, or none when it is disabled.
// The default lives in the directory the systemd unit creates. Where a
// proxy left it unset and that directory is missing or not ours (macOS,
// a shell, a container, a second daemon run by a user on a host with the
// service), the daemon runs without it rather than refusing to start
// over a view nobody asked for, and disables it in cfg so nothing is
// tracked for it. A live listener on the default still stops startup: a
// second daemon must not run unobserved while top, pointed at its
// configuration, shows the first one's traffic. A path the operator
// wrote, the default's included, must bind.
func openAdminSocket(cfg *config.Config, log *slog.Logger) (net.Listener, error) {
	p := cfg.AdminSocketPath()
	if p == "" {
		return nil, nil
	}
	ln, err := buildListener(config.Listen{Network: "unix", Address: p, Mode: adminSocketMode})
	if err == nil || !cfg.AdminSocketDefaulted() {
		return ln, err
	}
	if !defaultSocketUnavailable(err) {
		return nil, fmt.Errorf("%w; set server.admin_socket to a path of your own, or to disabled", err)
	}
	log.Warn("default admin socket unavailable; mellomting top cannot reach this daemon",
		"address", p, "error", err.Error(),
		"hint", "set server.admin_socket to a path in a directory you own, or to disabled")
	cfg.Server.AdminSocket = config.AdminSocketDisabled
	return nil, nil
}

// defaultSocketUnavailable reports a bind failure that means the default
// socket's directory is not this daemon's to use, as opposed to another
// daemon already listening there.
func defaultSocketUnavailable(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission)
}

// serveAttach runs a daemon that attaches to an edge (PLAN §104): no
// listener, keys or accounting, so nothing to reload on SIGHUP.
func serveAttach(cfg *config.Config, log *slog.Logger) int {
	attach, err := attachOptions(cfg.Attach, log)
	if err != nil {
		log.Error("startup failed", "error_class", "startup")
		fmt.Fprintf(os.Stderr, "mellomting: serve: %v\n", err)
		return 1
	}
	err = dropLeftoverCapabilities(cfg, log)
	if err == nil {
		err = applySandbox(cfg, nil, log)
	}
	if err != nil {
		log.Error("sandbox enforcement failed", "error_class", "sandbox")
		fmt.Fprintf(os.Stderr, "mellomting: serve: %v\n", err)
		return 1
	}
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigCh)
	att := startAttachments(attach, log)
	log.Info("mellomting ready", "version", version.String(), "role", "attach")

	for sig := range sigCh {
		if sig != syscall.SIGHUP {
			break
		}
	}
	grace := cfg.Shutdown.GracePeriod.Duration()
	log.Info("shutting down", "grace_period", grace.String())
	detached := att.stop()
	t := time.NewTimer(grace)
	defer t.Stop()
	select {
	case <-detached:
	case <-t.C:
		log.Warn("grace period ended with attachments still draining")
	case sig := <-sigCh:
		log.Warn("second signal during drain; forcing shutdown", "signal", sig.String())
	}
	log.Info("shutdown complete")
	return 0
}

// newDaemonLogger builds the structured logger per PLAN §43, copying
// what it writes into logs for top.
func newDaemonLogger(cfg *config.Config, logs *logging.Ring) (*slog.Logger, error) {
	return logging.NewWithRing(os.Stdout, cfg.Logging.Level, cfg.Logging.Format, logs)
}

// applySandbox builds the post-startup policy from the validated
// configuration and enforces it on every runtime thread (PLAN §55-63,
// §95). It runs after all listener/secret file descriptors are settled
// and before the listener accepts (PLAN §57 step 19); no client request
// may be processed before it returns nil in required mode.
//
// Mode semantics (PLAN §55):
//   - "disabled":     no sandbox; an informational log.
//   - "best-effort":  enforce the full policy, or continue with a
//     warning when the policy cannot be applied. The daemon never runs
//     under a partially degraded policy.
//   - "required":     enforce the full policy or fail startup. It never
//     falls back to the library's BestEffort() downgrade, which could
//     degrade to no protection (PLAN §55 step 5).
//
// The policy is the minimal post-startup right set (PLAN §58): read the
// users file (SIGHUP reload, PLAN §30), write the accounting log, and
// connect to the configured backend TCP ports. Secrets are preloaded
// and their FDs closed before this runs (PLAN §59).
func applySandbox(cfg *config.Config, listeners []net.Addr, log *slog.Logger) error {
	return enforceSandbox(platformSandbox(cfg), cfg, listeners, log)
}

// enforceSandbox applies one backend's policy under the configured mode.
// The mode semantics — disabled does nothing, best-effort warns, required
// refuses to start — are the same whichever backend enforces them, so
// they live here and are exercised against a stub rather than by
// confining the test process irreversibly.
func enforceSandbox(b sandboxBackend, cfg *config.Config, listeners []net.Addr, log *slog.Logger) error {
	if b.mode == sandbox.ModeDisabled {
		log.Info("sandbox disabled by configuration", "backend", b.name)
		return nil
	}

	pol, err := sandboxPolicy(cfg, listeners)
	if err != nil {
		return err
	}

	failClosed := func(reason, detail string) error {
		if b.mode == sandbox.ModeRequired {
			msg := reason
			if detail != "" {
				msg += ": " + detail
			}
			return fmt.Errorf("security.%s.mode: %s; cannot be enforced: %s", b.name, b.mode, msg)
		}
		log.Warn("running without a sandbox", "backend", b.name, "reason", reason, "detail", detail)
		return nil
	}

	report := b.check()
	if !report.Supported {
		return failClosed("unsupported host", report.Reason)
	}
	if reason, detail := b.ready(report); reason != "" {
		return failClosed(reason, detail)
	}
	if err := b.apply(report, pol); err != nil {
		return failClosed("sandbox application failed", err.Error())
	}
	fields := append([]any{"backend", b.name, "mode", b.mode}, b.applied(report, pol)...)
	log.Info("sandbox enforced", append(fields, "rules", pol.Summarize())...)
	return nil
}

// sandboxBackend is one platform's enforcement mechanism, bound to the
// configuration section that governs it. Only the backend for the
// running platform is ever consulted, so a configuration may carry both
// and be served anywhere (PLAN §55).
type sandboxBackend struct {
	name  string
	mode  string
	check func() sandbox.Report
	// ready reports why an available sandbox still must not be used,
	// or "" when it is ready. It is where a backend puts the version
	// floor its own mechanism has.
	ready func(sandbox.Report) (reason, detail string)
	apply func(sandbox.Report, sandbox.Policy) error
	// applied names what was enforced, for the operational log,
	// including the platform's own grants behind a policy flag such as
	// Resolve, which the platform-neutral summary cannot name.
	applied func(sandbox.Report, sandbox.Policy) []any
}

func platformSandbox(cfg *config.Config) sandboxBackend {
	if runtime.GOOS == "darwin" {
		return sandboxBackend{
			name:  "seatbelt",
			mode:  cfg.Security.Seatbelt.Mode,
			check: seatbelt.Check,
			ready: func(sandbox.Report) (string, string) { return "", "" },
			apply: func(_ sandbox.Report, p sandbox.Policy) error { return seatbelt.Apply(p) },
			applied: func(_ sandbox.Report, p sandbox.Policy) []any {
				if p.Resolve {
					return []any{"resolver_socket", seatbelt.ResolverSocket}
				}
				return nil
			},
		}
	}
	// Landlock is the backend everywhere else, including platforms with
	// no sandbox at all: Check reports it unavailable there and the mode
	// decides whether that is fatal.
	l := cfg.Security.Landlock
	return sandboxBackend{
		name:  "landlock",
		mode:  l.Mode,
		check: landlock.Check,
		ready: func(r sandbox.Report) (string, string) {
			if r.KernelABI < l.MinimumABI {
				return "kernel Landlock ABI is below the configured minimum",
					fmt.Sprintf("kernel ABI %d < minimum_abi %d", r.KernelABI, l.MinimumABI)
			}
			return "", ""
		},
		// Enforce at the highest ABI supported by both the kernel and
		// the pinned library (PLAN §55 step 3).
		//
		// On non-Linux builds Apply always returns a non-nil error by
		// design (PLAN §7 fail-closed), so the nil check is statically
		// "always true" there; staticcheck reports SA4023 only under
		// GOOS=darwin and is scoped to the linux build in the quality
		// gate (see AGENTS.md).
		apply: func(r sandbox.Report, p sandbox.Policy) error {
			return landlock.Apply(min(r.KernelABI, landlock.MaxABI), p)
		},
		applied: func(r sandbox.Report, p sandbox.Policy) []any {
			abi := min(r.KernelABI, landlock.MaxABI)
			fields := []any{"kernel_abi", r.KernelABI, "applied_abi", abi, "ipc_scoped", abi >= landlock.ScopedIPCABI}
			if p.Resolve {
				// Usually all of /etc: the widening an operator most
				// needs to see, so it is listed rather than implied.
				fields = append(fields, "resolver_read", sandbox.ResolverPaths())
			}
			return fields
		},
	}
}

// checkQuotaEnforceable fails closed when the configuration would leave a
// per-key token quota unenforceable (PLAN §39). It is a pure function of
// the configuration and the key store, so it runs before any client,
// writer, or listener is built — both because a configuration error
// should be reported before resources are opened, and because it is then
// testable without them.
func checkQuotaEnforceable(cfg *config.Config, users *auth.UsersFile) error {
	hasQuota := quotaKeysConfigured(users.Keys)

	// FIX-04/N10: ensure_stream_usage and unknown_usage_reservation are
	// only meaningful when a per-key token quota is in effect. With
	// accounting disabled and no quota anywhere, accepting them would be
	// a silent no-op.
	if !cfg.Accounting.Enabled && !hasQuota &&
		(cfg.Accounting.EnsureStreamUsage != nil || cfg.Accounting.UnknownUsageReservation != 0) {
		return fmt.Errorf("accounting.ensure_stream_usage/unknown_usage_reservation require accounting.enabled or a per-key token quota (tokens_per_hour or tokens_per_day)")
	}

	// A quota is only enforceable if a request whose usage the backend
	// never reports still counts against it. The fallback amount is
	// unknown_usage_reservation, or the model's output cap on a
	// generation model; with both zero such a request counts zero, the
	// quota never advances, and the limit is silently unlimited. An
	// embedding or decision model has no output cap to fall back to, so
	// only the reservation can account for it.
	if !hasQuota || cfg.Accounting.UnknownUsageReservation != 0 {
		return nil
	}
	var uncounted []string
	for name, m := range cfg.Models {
		if m.Type == "embedding" || m.Type == "decision" || m.Policy.MaxOutputTokens == 0 {
			uncounted = append(uncounted, name)
		}
	}
	if len(uncounted) == 0 {
		return nil
	}
	slices.Sort(uncounted)
	return fmt.Errorf("token quotas need a fallback for missing usage on %s (%s); set accounting.unknown_usage_reservation or, for generation models, policy.max_output_tokens", plural(len(uncounted), "model"), strings.Join(uncounted, ", "))
}

// quotaKeysConfigured reports whether any key carries a token budget, so
// the daemon can warn when accounting is disabled but quotas would
// otherwise apply (T-M5).
func quotaKeysConfigured(keys []auth.Key) bool {
	for _, k := range keys {
		if k.Limits.TokensPerHour > 0 || k.Limits.TokensPerDay > 0 {
			return true
		}
	}
	return false
}

// backendBaseURLs returns the configured backend base URLs (PLAN §60).
func backendBaseURLs(cfg *config.Config) []string {
	urls := make([]string, 0, len(cfg.Backends))
	for _, b := range cfg.Backends {
		urls = append(urls, b.BaseURL)
	}
	return urls
}

// buildListener creates the ingress listener (PLAN §8).
func buildListener(l config.Listen) (net.Listener, error) {
	switch l.Network {
	case "unix":
		return safeUnixListen(l)
	default:
		return mptcpOffListen(l.Address)
	}
}

// isSocketLive reports whether a live listener is accepting on the Unix
// socket path: a successful dial means an owner is bound to it (T-L9). A
// stale socket (no listener behind it) refuses the dial.
func isSocketLive(addr string) bool {
	conn, err := net.DialTimeout("unix", addr, 500*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// mptcpOffListen listens on TCP with MPTCP explicitly disabled
// (PLAN §61, §83).
func mptcpOffListen(addr string) (net.Listener, error) {
	var lc net.ListenConfig
	lc.SetMultipathTCP(false)
	return lc.Listen(context.Background(), "tcp", addr)
}

// safeUnixListen creates a pathname Unix socket per PLAN §8.3: it
// refuses to replace a symlink or any non-socket file, removes a stale
// socket, and applies the configured mode after bind. An empty mode takes
// the PLAN §8.1 default (0660).
func safeUnixListen(l config.Listen) (net.Listener, error) {
	modeStr := l.Mode
	if l.Mode == "" {
		modeStr = config.DefaultUnixSocketMode
	}
	mode, err := strconv.ParseUint(modeStr, 8, 16)
	if err != nil || mode == 0 || mode > 0o777 {
		return nil, fmt.Errorf("unix socket mode %q must be octal (e.g. 0660)", modeStr)
	}
	if st, err := os.Lstat(l.Address); err == nil {
		if st.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("refusing to unlink %q: it is a symlink", l.Address)
		}
		if st.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("refusing to unlink %q: it is not a unix socket", l.Address)
		}
		// Liveness check (T-L9): refuse to steal a socket a live
		// listener is accepting on. Only a stale socket (nothing
		// behind it, so a dial is refused) is removed.
		if isSocketLive(l.Address) {
			return nil, fmt.Errorf("refusing to unlink %q: a live listener is accepting on it (T-L9)", l.Address)
		}
		if err := os.Remove(l.Address); err != nil {
			return nil, fmt.Errorf("remove stale socket %q: %w", l.Address, err)
		}
	}
	var lc net.ListenConfig
	lc.SetMultipathTCP(false)
	ln, err := lc.Listen(context.Background(), "unix", l.Address)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(l.Address, os.FileMode(mode)); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("chmod %q: %w", l.Address, err)
	}
	return ln, nil
}

// newHTTPServer builds the net/http server with the PLAN §9.1 timeouts.
// There is deliberately no WriteTimeout (it would break long LLM streams,
// PLAN §9.1); per-stream idle bounds are enforced in the proxy.
// ReadTimeout bounds the full request read (headers + body) by the sum
// of the header and body budgets, the closest available approximation.
func newHTTPServer(cfg *config.Config, api *httpapi.Server, log *slog.Logger) *http.Server {
	srv := &http.Server{
		Handler: api.Handler(),
		// Route net/http's own error output (TLS handshake failures,
		// unexpected handler panics) through the structured pipeline so
		// no plaintext message bypasses it (T-L10).
		ErrorLog:          newHandshakeLog(log, time.Now),
		MaxHeaderBytes:    cfg.Server.MaxHeaderBytes,
		ReadHeaderTimeout: cfg.Server.ReadHeaderTimeout.Duration(),
		ReadTimeout:       cfg.Server.ReadHeaderTimeout.Duration() + cfg.Server.ReadBodyTimeout.Duration(),
		IdleTimeout:       cfg.Server.IdleTimeout.Duration(),
	}
	limitConnections(srv, cfg.Server.MaxConnections, ingressPerSource(cfg), config.TrustedProxyPrefixes(cfg.Server.TrustedProxies))
	return srv
}

// The ingress's per-source connection cap is an eighth of max_connections,
// but never under ingressSourceFloor or over max_connections. It counts
// in-flight requests and SSE streams as well as idle sockets, since only an
// agent attach hijacks its connection: the floor keeps a host's parallel
// streams under a small max_connections from being cut off at accept,
// while one host can no longer hold the whole cap. Trusted proxies, which
// carry everyone, are exempt, and so is a Unix socket, whose peers have no
// address.
const (
	ingressSourceShare = 8
	ingressSourceFloor = 16
)

// ingressPerSource is the ingress's per-source connection cap, 0 for none.
func ingressPerSource(cfg *config.Config) int {
	if cfg.Server.Listen.Network == "unix" {
		return 0
	}
	m := cfg.Server.MaxConnections
	return min(m, max(m/ingressSourceShare, ingressSourceFloor))
}

// connLimit bounds a server's accepted connections (T-L15, PLAN §9.1): at
// most max, and at most perSource from one source (limiter.SourceKey) when
// perSource is positive, peers inside exempt aside. A refused connection
// is closed at accept time, so a flood of sockets cannot exhaust fds.
//
// At the total cap a new connection displaces, in order:
//
//   - the oldest connection that has not finished a request yet (a TLS
//     handshake or a request head still arriving, or nothing sent at
//     all) from the source holding the most connections, provided that
//     source holds at least as many as the newcomer's;
//   - the longest-idle keep-alive connection.
//
// A connection carrying a request is never displaced, so a stream is
// never cut. Shedding unfinished connections from the heaviest source is
// what lets a client with one connection in, past a few hosts holding
// every slot with sockets that never send a request: theirs go first,
// and the newcomer is never the heaviest. At its own source's cap a
// connection may displace only that source's longest-idle one, so one
// source never takes another's share.
//
// StateHijacked releases a slot like StateClosed: net/http fires it when
// a handler hijacks the connection (only agent attach does; SSE streams
// flush over the connection and keep counting).
type connLimit struct {
	max, perSource int
	exempt         []netip.Prefix
	now            func() time.Time

	mu      sync.Mutex
	conns   map[net.Conn]*connEntry // admitted and not yet closed
	sources map[string]int          // only sources with a connection open
}

type connEntry struct {
	source string // "" when not counted per source
	// fresh: no request has been read on it yet (StateNew).
	fresh     bool
	since     time.Time // admitted
	idle      bool
	idleSince time.Time
}

func limitConnections(srv *http.Server, max, perSource int, exempt []netip.Prefix) *connLimit {
	l := &connLimit{max: max, perSource: perSource, exempt: exempt, now: time.Now,
		conns: map[net.Conn]*connEntry{}, sources: map[string]int{}}
	srv.ConnState = l.state
	return l
}

func (l *connLimit) state(c net.Conn, s http.ConnState) {
	if s == http.StateNew {
		if victim, ok := l.admit(c); !ok {
			closeRaw(c)
		} else if victim != nil {
			closeRaw(victim)
		}
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	switch s {
	case http.StateIdle, http.StateActive:
		if e := l.conns[c]; e != nil {
			e.fresh = false
			e.idle = s == http.StateIdle
			e.idleSince = l.now()
		}
	case http.StateClosed, http.StateHijacked:
		// A connection refused or displaced is no longer in conns, so its
		// StateClosed releases nothing twice.
		l.releaseLocked(c)
	}
}

// admit counts a new connection, reporting whether it may stay and the
// connection it displaces, which the caller closes off the lock.
func (l *connLimit) admit(c net.Conn) (victim net.Conn, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := &connEntry{source: l.sourceOf(c.RemoteAddr()), fresh: true, since: l.now()}
	atSource := e.source != "" && l.sources[e.source] >= l.perSource
	switch {
	case atSource:
		victim = l.longestIdleLocked(e.source)
	case len(l.conns) >= l.max:
		victim = l.heaviestFreshLocked(l.weight(e.source))
		if victim == nil {
			victim = l.longestIdleLocked("")
		}
	}
	if atSource || len(l.conns) >= l.max {
		if victim == nil {
			return nil, false
		}
		l.releaseLocked(victim)
	}
	l.conns[c] = e
	if e.source != "" {
		l.sources[e.source]++
	}
	return victim, true
}

// weight is how many connections a source holds; uncounted peers weigh
// nothing.
func (l *connLimit) weight(source string) int {
	if source == "" {
		return 0
	}
	return l.sources[source]
}

// heaviestFreshLocked is the oldest connection without a request yet
// from the source holding the most connections, among sources holding at
// least floor; nil when there is none.
func (l *connLimit) heaviestFreshLocked(floor int) net.Conn {
	var pick net.Conn
	var pickW int
	var pickSince time.Time
	for c, e := range l.conns {
		if !e.fresh {
			continue
		}
		w := l.weight(e.source)
		if w < floor {
			continue
		}
		if pick == nil || w > pickW || w == pickW && e.since.Before(pickSince) {
			pick, pickW, pickSince = c, w, e.since
		}
	}
	return pick
}

// longestIdleLocked is the connection idle the longest, from source unless
// that is "", and nil when none is.
func (l *connLimit) longestIdleLocked(source string) net.Conn {
	var oldest net.Conn
	var since time.Time
	for c, e := range l.conns {
		if e.idle && (source == "" || e.source == source) && (oldest == nil || e.idleSince.Before(since)) {
			oldest, since = c, e.idleSince
		}
	}
	return oldest
}

// closeRaw closes a refused or displaced connection's socket. A TLS
// connection is closed beneath crypto/tls: an idle keep-alive or one not
// yet past its handshake needs no close_notify, and sending one could
// wait out the write deadline crypto/tls sets on a peer that stops
// reading.
func closeRaw(c net.Conn) {
	if tc, ok := c.(*tls.Conn); ok {
		c = tc.NetConn()
	}
	_ = c.Close()
}

func (l *connLimit) releaseLocked(c net.Conn) {
	e, ok := l.conns[c]
	if !ok {
		return
	}
	delete(l.conns, c)
	if e.source == "" {
		return
	}
	if l.sources[e.source]--; l.sources[e.source] <= 0 {
		delete(l.sources, e.source)
	}
}

// sourceOf is the key a connection counts under per source, "" when it is
// not counted: no per-source cap, or a peer in exempt. A TCP peer always
// parses; anything else shares one counted key rather than escaping the cap.
func (l *connLimit) sourceOf(a net.Addr) string {
	if l.perSource <= 0 {
		return ""
	}
	ap, err := netip.ParseAddrPort(a.String())
	if err != nil {
		return "unparsed"
	}
	ip := ap.Addr().Unmap()
	for _, p := range l.exempt {
		if p.Contains(ip) {
			return ""
		}
	}
	return limiter.SourceKey(ip.String())
}

// sandboxPolicy builds the post-startup policy from validated
// configuration and the bound listener (PLAN §58, §60, §62). It is
// backend-neutral, and separate from applySandbox so what the daemon
// confines itself to can be asserted on any host, not only one that
// can enforce it.
func sandboxPolicy(cfg *config.Config, listeners []net.Addr) (sandbox.Policy, error) {
	// A daemon that attaches dials the edge and its local servers, as the
	// proxy dials its backends, and reads nothing once confined.
	urls := backendBaseURLs(cfg)
	if a := cfg.Attach; a != nil {
		urls = append([]string{a.Edge}, a.Servers...)
	}
	ports, err := sandbox.BackendPorts(urls...)
	if err != nil {
		return sandbox.Policy{}, fmt.Errorf("sandbox: %w", err)
	}
	pol := sandbox.Policy{ConnectTCP: ports}
	if cfg.ServesClients() {
		// The users file's directory rather than the file: a Landlock
		// rule binds to the inode behind the path, and every key
		// mutation renames a new users file over the old one, so a rule
		// on the file stops matching at the first `key create` and the
		// SIGHUP reload meant to apply it is denied. The grant is
		// read-only, but the directory normally also holds the pepper
		// and the configuration, both already read at startup; an
		// operator who wants the narrower grant gives the users file a
		// directory of its own (PLAN §30, §58).
		pol.ReadPaths = []string{filepath.Dir(cfg.Auth.UsersFile)}
	}
	// A backend named by hostname is resolved per connection (PLAN
	// §16.2), after confinement, so the resolver must keep working. An
	// all-literal configuration keeps the narrower policy. TCP port 53
	// is deliberately not granted: the port rule cannot name a host, so
	// it would open TCP to any host on 53, and Go only falls back to TCP
	// for a truncated UDP reply, which a single-name lookup rarely
	// produces.
	pol.Resolve = sandbox.NamesHost(urls...)
	if cfg.Accounting.Enabled {
		pol.WriteFiles = append(pol.WriteFiles, cfg.Accounting.Path)
	}
	// ACME (PLAN §68, amended §58): the certificate store, and the CA's
	// port. The port rule cannot name a host, so this opens that port to
	// any destination; the CA client's host pinning is the control.
	if a := cfg.Server.TLS.ACME; a != nil {
		caPorts, err := sandbox.BackendPorts(append(urls, a.DirectoryURL)...)
		if err != nil {
			return sandbox.Policy{}, fmt.Errorf("sandbox: %w", err)
		}
		pol.ConnectTCP = caPorts
		pol.Resolve = pol.Resolve || sandbox.NamesHost(a.DirectoryURL)
		pol.StateDirs = append(pol.StateDirs, a.StorageDir)
	}
	// The listener is already bound; a backend that filters accepts has
	// to be told to keep it open. It is read from the listener itself
	// rather than the configuration, because the two differ whenever
	// the operator asked the kernel to choose: an address ending in :0
	// is a real port by now, and naming the configured 0 would grant
	// nothing and leave the daemon unable to answer.
	for _, a := range listeners {
		switch addr := a.(type) {
		case *net.UnixAddr:
			pol.Listeners = append(pol.Listeners, sandbox.Listener{UnixPath: addr.Name})
		case *net.TCPAddr:
			pol.Listeners = append(pol.Listeners, sandbox.Listener{TCPPort: uint16(addr.Port)})
		}
	}
	return pol, nil
}

// newBackendClients builds one client per configured backend. Backends
// generated from one server admit through one pool: normalization makes
// a backend per (model, server) pair, but the engine behind a server has
// one capacity however many public models it serves, and a pool per
// model would let it see that capacity times the number of models.
func newBackendClients(cfg *config.Config, policy backend.Policy, roots *x509.CertPool, log *slog.Logger) (map[string]*backend.Client, error) {
	clients := make(map[string]*backend.Client, len(cfg.Backends))
	pools := make(map[string]*backend.Admission)
	for name, b := range cfg.Backends {
		// Every backend of a server carries the same static admission
		// defaults, so the first one seen can size the pool.
		pool := pools[b.Server]
		if pool == nil {
			pool = backend.NewAdmission(b)
			if b.Server != "" {
				pools[b.Server] = pool
			}
		}
		client, err := backend.New(backend.Options{
			Name:             name,
			Cfg:              b,
			Network:          policy,
			MaxResponseBytes: cfg.Server.MaxResponseBytes,
			Log:              log,
			Admission:        pool,
			RootCAs:          roots,
		})
		if err != nil {
			return nil, fmt.Errorf("backend %q: %w", name, err)
		}
		// The timeouts have no configuration key and cannot appear in
		// `config show-effective`, whose output must stay a valid
		// configuration file. This line is where an operator reads
		// what a backend is actually being served under — above all
		// the header bound, which decides whether a long prefill
		// returns or is reported as a backend failure.
		log.Info("backend admission",
			"backend", name,
			"server", b.Server,
			"connect_timeout", b.ConnectTimeout.Duration().String(),
			"header_timeout", b.HeaderTimeout.Duration().String(),
			"request_timeout", b.RequestTimeout.Duration().String(),
			"stream_idle_timeout", b.StreamIdleTimeout.Duration().String(),
			"max_concurrency", b.MaxConcurrency,
			"queue_size", b.QueueSize,
			"queue_timeout", b.QueueTimeout.Duration().String(),
		)
		clients[name] = client
	}
	return clients, nil
}

// buildDaemon wires the key store, router, backend clients, proxy, and
// HTTP surface from validated configuration. It performs no I/O beyond
// reading the key store, pepper, backend credentials, the static TLS
// certificate and key (PLAN §57 step 9), and with tls.acme the CA roots,
// EAB key and certificate store, whose directories it creates; all of
// those FDs are closed before the sandbox is applied.
func buildDaemon(cfg *config.Config, log *slog.Logger) (*daemon, error) {
	pepper, err := auth.LoadPepper(cfg.Auth.PepperFile)
	if err != nil {
		return nil, fmt.Errorf("load pepper: %w", err)
	}
	// Before any client, router, or writer is constructed: a key set
	// the daemon cannot serve should be reported without opening
	// resources first.
	watcher := &usersWatcher{path: cfg.Auth.UsersFile}
	data, err := watcher.load()
	if err != nil {
		return nil, fmt.Errorf("load users file: %w", err)
	}
	store, users, err := parseStore(cfg, pepper, data)
	if err != nil {
		return nil, err
	}

	policy, err := backend.PolicyFromConfig(cfg.Security.BackendNetwork)
	if err != nil {
		return nil, err
	}

	// The trust store is read here, with the rest of the startup
	// secrets and before the sandbox: crypto/x509 would otherwise read
	// it on the first https handshake, which happens after confinement,
	// and the policy grants no path to it (PLAN §57 step 9, §58).
	roots, err := x509.SystemCertPool()
	if err != nil {
		return nil, fmt.Errorf("load system trust store: %w", err)
	}

	// Static TLS (PLAN §57 step 9, §67): the certificate and key are
	// loaded once, before the sandbox, and are reloaded only by a process
	// restart in v1.
	var tlsConfig *tls.Config
	if config.TLSConfigured(cfg.Server.TLS) {
		tlsCfg, err := tlsconfig.Files(cfg.Server.TLS.CertFile, cfg.Server.TLS.KeyFile)
		if err != nil {
			return nil, err
		}
		if err := tlsconfig.CoversHosts(tlsCfg, cfg.Server.Hosts); err != nil {
			return nil, err
		}
		tlsConfig = tlsCfg
		log.Info("static tls configured",
			"cert_file", cfg.Server.TLS.CertFile,
			"key_file", cfg.Server.TLS.KeyFile,
		)
	}
	// ACME (PLAN §68): the CA roots, EAB key and stored certificates are
	// read now, before the sandbox; issuance starts once serve is
	// listening.
	var certs *acme.Manager
	if a := cfg.Server.TLS.ACME; a != nil {
		if certs, err = newACMEManager(a, cfg.Server.Hosts, roots, log); err != nil {
			return nil, err
		}
		tlsConfig = acmeTLSConfig(certs)
	}

	clients, err := newBackendClients(cfg, policy, roots, log)
	if err != nil {
		return nil, err
	}

	var agents *agent.Registry
	router, err := routing.New(cfg, func(name string) int {
		c, ok := clients[name]
		if !ok {
			if agents != nil {
				return agents.Inflight(name)
			}
			return 0
		}
		return c.Inflight()
	})
	if err != nil {
		return nil, fmt.Errorf("routing: %w", err)
	}

	// Token accounting (PLAN §37-42). Token quotas are always enforced
	// (T-M5): the quota tracker is in-memory and independent of JSONL
	// persistence, so accounting.enabled:false can no longer silently
	// void per-key token budgets. accounting.enabled only controls
	// whether usage records are written and replayed at startup. Startup
	// is fail-closed: an unusable accounting file is a startup error
	// rather than a silent reset.

	quota := accounting.NewQuota()
	var writer *accounting.Writer
	if cfg.Accounting.Enabled {
		w, err := accounting.NewWriter(accounting.WriterConfig{
			Path:          cfg.Accounting.Path,
			QueueSize:     cfg.Accounting.QueueSize,
			FSync:         cfg.Accounting.FSync,
			FSyncInterval: cfg.Accounting.FSyncInterval.Duration(),
			Overflow:      cfg.Accounting.Overflow,
			Log:           log,
		})
		if err != nil {
			return nil, err
		}
		writer = w
		if cfg.Accounting.ReplayOnStart != nil && *cfg.Accounting.ReplayOnStart {
			if err := quota.Replay(cfg.Accounting.Path, cfg.Accounting.ReplayMaxBytes); err != nil {
				_ = writer.Close()
				return nil, fmt.Errorf("accounting replay: %w", err)
			}
		}
		log.Info("accounting enabled",
			"path", cfg.Accounting.Path,
			"fsync", cfg.Accounting.FSync,
			"queue_size", cfg.Accounting.QueueSize,
		)
	} else if quotaKeysConfigured(users.Keys) {
		log.Warn("accounting disabled; usage is not recorded and token quotas reset on restart")
	}

	// Requests are tracked only when something can read the view: with
	// no admin socket the registry would record work nobody observes.
	var live *inflight.Registry
	if cfg.AdminSocketPath() != "" {
		live = inflight.New()
	}
	prox, err := proxy.New(cfg, router, clients, log, quota, writer, live)
	if err != nil {
		return nil, fmt.Errorf("proxy: %w", err)
	}
	api := httpapi.New(cfg, log, store, router, prox)
	if cfg.Agents.Enabled {
		agents = agent.NewRegistry(cfg.Agents, router, cfg.Server.MaxResponseBytes, log)
		agents.SetActive(api.KeyActive)
		prox.SetAgents(agents)
		api.SetAgents(agents)
		log.Info("agents enabled",
			"max_attachments", cfg.Agents.MaxAttachments,
			"max_concurrency", cfg.Agents.MaxConcurrency,
			"max_models", cfg.Agents.MaxModels,
		)
	}

	log.Info("configuration loaded",
		"backends", len(cfg.Backends),
		"models", len(cfg.Models),
		"keys", len(users.Keys),
		"accounting_enabled", cfg.Accounting.Enabled,
	)
	if len(users.Keys) == 0 {
		log.Warn("no API keys configured; add one with mellomting key create")
	}
	var src *statsSource
	if live != nil {
		st := stats.New(nil)
		api.SetStats(st)
		prox.SetStats(st)
		src = &statsSource{cfg: cfg, started: time.Now(), store: st, api: api, clients: clients,
			router: router, quota: quota, acc: writer, live: live, agents: agents,
			poller: newMetricsPoller(cfg, clients, log)}
		src.metrics = src.poller.Latest
	}
	return &daemon{cfg: cfg, log: log, api: api, proxy: prox, acc: writer, live: live, pepper: pepper, tlsConfig: tlsConfig, certs: certs, users: watcher, agents: agents, stats: src,
		pollModels: func(ctx context.Context) { pollModelInfo(ctx, cfg, clients, router, log) }}, nil
}

// parseStore validates users-file bytes and builds the key store the daemon
// will serve from. It is the one admission path for a key set, at
// startup and on every SIGHUP reload alike, so a key set startup would
// refuse — a token quota the configuration cannot enforce, which would
// be silently unlimited — cannot slip in through a reload either.
func parseStore(cfg *config.Config, pepper, data []byte) (*auth.Store, *auth.UsersFile, error) {
	users, err := auth.ParseUsers(data)
	if err != nil {
		return nil, nil, fmt.Errorf("load users file: %w", err)
	}
	if err := checkQuotaEnforceable(cfg, users); err != nil {
		return nil, nil, err
	}
	store, err := auth.NewStore(users, pepper)
	if err != nil {
		return nil, nil, fmt.Errorf("key store: %w", err)
	}
	return store, users, nil
}

// refreshUsers reloads the users file and atomically swaps the running
// key store when the file changed (PLAN §30), or regardless when forced
// (SIGHUP). Fail closed: on any error the previous store stays in
// effect, so a malformed edit can never widen or empty access. The
// pepper is reused from memory, so the reload needs no file access
// beyond the users file's directory, the only read the Landlock policy
// grants after startup (PLAN §58). In-flight requests are unaffected;
// they keep serving against the store they looked up (PLAN §74). It
// runs on the signal loop, which serializes the once-a-second poll
// with SIGHUP.
func (d *daemon) refreshUsers(force bool) {
	data, changed, err := d.users.poll(force)
	if err != nil {
		d.log.Error("users reload failed; keeping previous store", "error_class", "users_read", "error", err)
		return
	}
	if !changed {
		return
	}
	store, users, err := parseStore(d.cfg, d.pepper, data)
	if err != nil {
		d.log.Error("users reload failed; keeping previous store", "error_class", "configuration", "error", err)
		return
	}
	d.api.ReloadStore(store)
	if d.agents != nil {
		d.agents.CheckKeys()
	}
	d.log.Info("users reloaded", "keys", len(users.Keys))
	if len(users.Keys) == 0 {
		d.log.Warn("no API keys configured; add one with mellomting key create")
	}
}

// usersWatcher polls the users file once per second and reads it only
// when its metadata changed or on request (PLAN §30).
type usersWatcher struct {
	path     string
	last     os.FileInfo // metadata as last examined; nil while the file is absent
	examined bool        // last is meaningful: an absent file was seen absent
}

// poll returns the file's contents when its metadata changed since the
// last poll, or regardless when forced; changed is false when there is
// nothing to do. The examined metadata is remembered on every outcome,
// so a missing or unreadable file (or one parsed and rejected by the
// caller) is reported once and retried when it changes or when forced.
// A replacement landing mid-read is not an error: nothing is returned
// and the next poll reads the finished file.
func (w *usersWatcher) poll(force bool) (data []byte, changed bool, err error) {
	seen, err := os.Lstat(w.path)
	if !force && w.examined && sameUsersFile(w.last, seen) {
		return nil, false, nil
	}
	w.last, w.examined = seen, true
	if err != nil {
		return nil, false, err
	}
	data, err = securefile.Read(w.path, securefile.DefaultMaxSize)
	if err != nil {
		return nil, false, err
	}
	after, err := os.Lstat(w.path)
	if err != nil {
		return nil, false, err
	}
	if !sameUsersFile(seen, after) {
		return nil, false, nil
	}
	return data, true, nil
}

// load reads the file at startup, allowing a few replacements to land
// mid-read before giving up.
func (w *usersWatcher) load() ([]byte, error) {
	for range 3 {
		data, changed, err := w.poll(true)
		if err != nil {
			return nil, err
		}
		if changed {
			return data, nil
		}
	}
	return nil, errors.New("users file kept changing while reading")
}

// sameUsersFile includes identity because key commands replace files by
// rename, and a replacement can preserve the old timestamp and size.
func sameUsersFile(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil // an absent file is unchanged while it stays absent
	}
	return os.SameFile(a, b) &&
		a.ModTime().Equal(b.ModTime()) && a.Size() == b.Size() && a.Mode() == b.Mode()
}

// statsLister is the /stats source for the admin socket; see
// agentLister for why the nil check is here.
func (d *daemon) statsLister() adminapi.StatsSource {
	if d.stats == nil {
		return nil
	}
	return d.stats
}

// certSource is the ACME view for the admin socket; see agentLister for
// why the nil check is here.
func (d *daemon) certSource() adminapi.CertSource {
	if d.certs == nil {
		return nil
	}
	return d.certs
}

// agentLister is the attached-agent view for the admin socket, nil when
// agents are disabled. The nil check must happen here: a nil
// *agent.Registry stored in the interface would not compare equal to nil.
func (d *daemon) agentLister() adminapi.Agents {
	if d.agents == nil {
		return nil
	}
	return d.agents
}
