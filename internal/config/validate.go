package config

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"net"
	"net/mail"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"mellomting/internal/landlock"
	"mellomting/internal/sandbox"
)

// Defaults follow PLAN §76 and the per-section suggested defaults;
// every limit is finite (PLAN §9.1).
const (
	defaultMaxHeaderBytes          = 32768
	defaultMaxBodyBytes            = 16777216
	defaultMaxResponseBytes        = 67108864
	defaultMaxInflightRequests     = 64
	defaultMaxBufferedRequestBytes = 67108864

	defaultReadHeaderTimeout  = 5 * time.Second
	defaultReadBodyTimeout    = 60 * time.Second
	defaultIdleTimeout        = 120 * time.Second
	defaultStreamIdleTimeout  = 120 * time.Second
	defaultStreamWriteTimeout = 30 * time.Second

	// Backend defaults are sized for a local inference server, not for
	// an ordinary HTTP service. A healthy single-GPU model spends tens
	// of seconds on admission and long-context prefill before it can
	// emit a response header, so the header bound has to cover queueing
	// plus prefill; a 30s bound turned healthy 40-160 KB connector requests
	// into 504s at exactly 30.0s while the backend was still making
	// progress, and the retries that provoked deepened the overload.
	//
	// The header bound is what those 504s were about, not the
	// concurrency. A continuous-batching server runs many sequences at
	// once, so max_concurrency stays high enough to let it batch;
	// whatever it cannot take waits in the local queue, which
	// queue_size bounds and a client disconnect drains, rather than in
	// the backend's private queue where neither is true.
	defaultConnectTimeout   = 3 * time.Second
	defaultHeaderTimeout    = 300 * time.Second
	defaultRequestTimeout   = 30 * time.Minute
	defaultBackendQueueSize = 32
	// No connector client waits ten minutes to be forwarded, so the back
	// half of the wait the incident report proposed would hold global
	// and per-key in-flight slots for requests nobody will read. Two
	// minutes still absorbs bursts far beyond the 5s that caused the
	// 504 wave, while bounding what one wedged backend can hold.
	defaultQueueTimeout = 120 * time.Second
	// defaultConnectorStreamIdleTimeout is longer than a configured server's
	// default: attached servers are often single-GPU hosts serving long
	// contexts, where a request paused under KV-cache pressure (SGLang
	// retraction) is silent for minutes while healthy. Twice the header
	// bound, which covers the same queueing before a response starts: a
	// stream already running has more context held, so a longer pause.
	defaultConnectorStreamIdleTimeout = 10 * time.Minute
	defaultMaxConcurrency             = 8

	// A decision server answers in milliseconds, not minutes
	// (SYSTEMONE_PLAN §D11): the bounds a non-streaming call waits on
	// are 30s — 200 times the observed latency — so a wedged decision
	// server is refused in seconds rather than holding a slot for half
	// an hour. The header bound is kept no larger than the request
	// bound.
	decisionRequestTimeout = 30 * time.Second
	decisionHeaderTimeout  = 30 * time.Second

	// Ceilings on a server's admission settings. Each in-flight slot
	// may hold a backend connection, so the cap stays within the
	// listener's connection bound; each queued request holds global and
	// per-key in-flight slots while it waits, so neither the queue nor
	// its wait may be unbounded. A wait longer than request_timeout
	// would outlive the request it is waiting to send.
	maxServerConcurrency = 1024
	maxServerQueueSize   = 4096

	// defaultMaxConnections bounds concurrently accepted connections at
	// the listener (T-L15, PLAN §9.1).
	defaultMaxConnections = 1024

	defaultGlobalRPS    = 100.0
	defaultGlobalBurst  = 200
	defaultPreauthRPS   = 100.0
	defaultPreauthBurst = 200
	defaultAuthLogRate  = 1.0
	// DefaultPreauthSources caps the number of per-source pre-auth
	// states (PLAN §33): sources are not bounded by the key store, so
	// the registry must be bounded to keep a flood of distinct
	// addresses from growing memory without limit.
	DefaultPreauthSources  = 4096
	defaultAccountingQueue = 4096
	// defaultAccountingReplayMaxBytes bounds the JSONL tail replayed at
	// startup (PLAN §40).
	defaultAccountingReplayMaxBytes int64 = 1 << 30

	defaultAffinityTTL        = 2 * time.Hour
	defaultMaxAffinityEntries = 10000

	defaultConnectorMaxAttachments       = 16
	defaultConnectorMaxAttachmentsPerKey = 8
	defaultConnectorMaxModels            = 16
	defaultConnectorMaxQuotaTokens       = 262144
	maxConnectorAttachments              = 256
	maxConnectorModels                   = 256

	defaultRetryMaxAttempts    = 1
	defaultRetryMaxAttemptsMax = 8
	defaultRetryInitialBackoff = 100 * time.Millisecond
	defaultRetryMaxBackoff     = 1 * time.Second
)

// applyDefaults fills zero-valued fields with the PLAN defaults. Zero
// values that an operator would want explicitly (e.g. queue_size 0) are
// not distinguishable from omitted fields in YAML and take the default.
func applyDefaults(c *Config, dir string) {
	// The users file and pepper sit beside the configuration unless it
	// names them: /etc/mellomting for a system install, the XDG config
	// directory for a user's.
	c.Auth.UsersFile = cmp.Or(c.Auth.UsersFile, filepath.Join(dir, "users.yaml"))
	c.Auth.PepperFile = cmp.Or(c.Auth.PepperFile, filepath.Join(dir, "auth.pepper"))

	s := &c.Server
	s.MaxHeaderBytes = cmp.Or(s.MaxHeaderBytes, defaultMaxHeaderBytes)
	s.MaxBodyBytes = cmp.Or(s.MaxBodyBytes, defaultMaxBodyBytes)
	s.MaxResponseBytes = cmp.Or(s.MaxResponseBytes, defaultMaxResponseBytes)
	s.MaxInflightRequests = cmp.Or(s.MaxInflightRequests, defaultMaxInflightRequests)
	s.MaxBufferedRequestBytes = cmp.Or(s.MaxBufferedRequestBytes, defaultMaxBufferedRequestBytes)
	s.MaxConnections = cmp.Or(s.MaxConnections, defaultMaxConnections)
	s.ReadHeaderTimeout = cmp.Or(s.ReadHeaderTimeout, Duration(defaultReadHeaderTimeout))
	s.ReadBodyTimeout = cmp.Or(s.ReadBodyTimeout, Duration(defaultReadBodyTimeout))
	s.IdleTimeout = cmp.Or(s.IdleTimeout, Duration(defaultIdleTimeout))
	s.StreamIdleTimeout = cmp.Or(s.StreamIdleTimeout, Duration(defaultStreamIdleTimeout))
	s.StreamWriteTimeout = cmp.Or(s.StreamWriteTimeout, Duration(defaultStreamWriteTimeout))

	// Only a unix listener has a file mode to default.
	if s.Listen.Network == "unix" {
		s.Listen.Mode = cmp.Or(s.Listen.Mode, DefaultUnixSocketMode)
	}

	sec := &c.Security
	sec.BackendNetwork.Mode = cmp.Or(sec.BackendNetwork.Mode, "loopback-only")
	sec.Landlock.Mode = cmp.Or(sec.Landlock.Mode, sandbox.ModeBestEffort)
	sec.Seccomp.Mode = cmp.Or(sec.Seccomp.Mode, sandbox.ModeBestEffort)
	sec.Seatbelt.Mode = cmp.Or(sec.Seatbelt.Mode, sandbox.ModeBestEffort)
	sec.Landlock.MinimumABI = cmp.Or(sec.Landlock.MinimumABI, landlock.DefaultMinimumABI)

	if a := c.Server.TLS.ACME; a != nil {
		a.DirectoryURL = cmp.Or(a.DirectoryURL, DefaultACMEDirectory)
	}

	c.Logging.Format = cmp.Or(c.Logging.Format, "json")
	c.Logging.Level = cmp.Or(c.Logging.Level, "info")

	// Accounting fields default only when accounting is enabled: validate
	// rejects them when it is off, and defaulting them here would mask
	// that rejection.
	if a := &c.Accounting; a.Enabled {
		a.Path = cmp.Or(a.Path, DefaultAccountingPath)
		a.EnsureStreamUsage = cmp.Or(a.EnsureStreamUsage, new(true))
		a.ReplayOnStart = cmp.Or(a.ReplayOnStart, new(true))
		a.ReplayMaxBytes = cmp.Or(a.ReplayMaxBytes, defaultAccountingReplayMaxBytes)
		a.QueueSize = cmp.Or(a.QueueSize, defaultAccountingQueue)
		a.Overflow = cmp.Or(a.Overflow, "drop-and-alert")
		a.FSync = cmp.Or(a.FSync, "interval")
		if a.FSync == "interval" {
			a.FSyncInterval = cmp.Or(a.FSyncInterval, Duration(5*time.Second))
		}
	}

	l := &c.Limits
	l.GlobalRequestsPerSecond = cmp.Or(l.GlobalRequestsPerSecond, defaultGlobalRPS)
	l.GlobalBurst = cmp.Or(l.GlobalBurst, defaultGlobalBurst)
	l.PreauthRequestsPerSecond = cmp.Or(l.PreauthRequestsPerSecond, defaultPreauthRPS)
	l.PreauthBurst = cmp.Or(l.PreauthBurst, defaultPreauthBurst)
	l.AuthFailureLogRate = cmp.Or(l.AuthFailureLogRate, defaultAuthLogRate)

	c.Shutdown.GracePeriod = cmp.Or(c.Shutdown.GracePeriod, Duration(30*time.Second))

	c.Responses.AffinityTTL = cmp.Or(c.Responses.AffinityTTL, Duration(defaultAffinityTTL))
	c.Responses.MaxAffinityEntries = cmp.Or(c.Responses.MaxAffinityEntries, defaultMaxAffinityEntries)

	c.Retry.MaxAttempts = cmp.Or(c.Retry.MaxAttempts, defaultRetryMaxAttempts)
	c.Retry.InitialBackoff = cmp.Or(c.Retry.InitialBackoff, Duration(defaultRetryInitialBackoff))
	c.Retry.MaxBackoff = cmp.Or(c.Retry.MaxBackoff, Duration(defaultRetryMaxBackoff))

	// Connector limits default only when connectors are enabled, like
	// accounting: validate rejects them when connectors are off.
	if a := &c.Connectors; a.Enabled {
		a.MaxAttachments = cmp.Or(a.MaxAttachments, defaultConnectorMaxAttachments)
		a.MaxAttachmentsPerKey = cmp.Or(a.MaxAttachmentsPerKey, min(defaultConnectorMaxAttachmentsPerKey, a.MaxAttachments))
		a.MaxConcurrency = cmp.Or(a.MaxConcurrency, defaultMaxConcurrency)
		a.MaxModels = cmp.Or(a.MaxModels, defaultConnectorMaxModels)
		a.QueueSize = cmp.Or(a.QueueSize, defaultBackendQueueSize)
		a.QueueTimeout = cmp.Or(a.QueueTimeout, Duration(defaultQueueTimeout))
		a.StreamIdleTimeout = cmp.Or(a.StreamIdleTimeout, Duration(defaultConnectorStreamIdleTimeout))
		a.MaxQuotaTokens = cmp.Or(a.MaxQuotaTokens, defaultConnectorMaxQuotaTokens)
	}

	for name, b := range c.Backends {
		b.ConnectTimeout = cmp.Or(b.ConnectTimeout, Duration(defaultConnectTimeout))
		b.HeaderTimeout = cmp.Or(b.HeaderTimeout, Duration(defaultHeaderTimeout))
		b.RequestTimeout = cmp.Or(b.RequestTimeout, Duration(defaultRequestTimeout))
		b.StreamIdleTimeout = cmp.Or(b.StreamIdleTimeout, Duration(defaultStreamIdleTimeout))
		// Admission limits are resolved per server in normalization,
		// where an explicit queue_size: 0 can still be told from unset.
		c.Backends[name] = b
	}

	for name, m := range c.Models {
		m.Type = cmp.Or(m.Type, "generation")
		// Strategy is inferred from the replica count rather than being a
		// fixed default, so it is not a cmp.Or case.
		if m.Strategy == "" {
			m.Strategy = "single"
			if len(m.Backends) > 1 {
				m.Strategy = "least-inflight"
			}
		}
		c.Models[name] = m
	}
}

// validate enforces every cross-field constraint (PLAN §28) and returns
// all violations at once.
func validate(c *Config) error {
	var errs []string
	if c.Version != 1 {
		errs = append(errs, fmt.Sprintf("version: %d is not supported (want 1)", c.Version))
	}
	if c.ServesClients() {
		errs = append(errs, validateServer(&c.Server)...)
		errs = append(errs, validateAuth(&c.Auth)...)
		errs = append(errs, ACMEStorageConflicts(c)...)
	}
	errs = append(errs, validateAttach(c.Attach)...)
	errs = append(errs, validateSecurity(&c.Security)...)
	errs = append(errs, validateLogging(&c.Logging)...)
	errs = append(errs, validateAccounting(&c.Accounting)...)
	errs = append(errs, validateLimits(&c.Limits)...)
	errs = append(errs, validateShutdown(&c.Shutdown)...)
	errs = append(errs, validateResponses(&c.Responses)...)
	errs = append(errs, validateRetry(&c.Retry)...)
	errs = append(errs, validateConnectors(&c.Connectors)...)
	// Nothing to serve is fine for an edge of attached models only, and
	// for a daemon that serves no clients.
	optional := c.Connectors.Enabled || !c.ServesClients()
	errs = append(errs, validateBackends(c.Backends, c.Security.BackendNetwork, optional)...)
	errs = append(errs, validateModels(c.Models, c.Backends, optional || c.DiscoversModels())...)

	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

// validateTrustedProxies checks server.trusted_proxies (PLAN §18.1).
// Every entry must be able to match something: an unparseable CIDR, or
// an entry naming a listener this server does not have, is a silent
// no-op that leaves the operator believing a forwarded client address
// is honoured when it is not.
func validateTrustedProxies(s *Server) []string {
	var errs []string
	seen := make(map[string]bool, len(s.TrustedProxies))
	for _, entry := range s.TrustedProxies {
		switch {
		case seen[entry]:
			errs = append(errs, fmt.Sprintf("server.trusted_proxies: duplicate entry %q", entry))
		case entry == TrustedProxyUnix:
			if s.Listen.Network != "unix" {
				errs = append(errs, `server.trusted_proxies: "unix" requires server.listen.network: unix`)
			}
		default:
			p, err := netip.ParsePrefix(entry)
			switch {
			case err != nil:
				errs = append(errs, fmt.Sprintf("server.trusted_proxies: %q is not a CIDR like 127.0.0.1/32 (or the literal %q)", entry, TrustedProxyUnix))
			case p.Addr() != p.Masked().Addr():
				errs = append(errs, fmt.Sprintf("server.trusted_proxies: %q has bits set below the prefix length; write %q", entry, p.Masked().String()))
			case s.Listen.Network == "unix":
				errs = append(errs, fmt.Sprintf("server.trusted_proxies: %q cannot match a Unix listener; use %q", entry, TrustedProxyUnix))
			}
		}
		seen[entry] = true
	}
	return errs
}

// TrustedProxyPrefixes is the CIDR entries of a validated
// server.trusted_proxies; the "unix" entry names no address.
func TrustedProxyPrefixes(entries []string) []netip.Prefix {
	var out []netip.Prefix
	for _, e := range entries {
		if p, err := netip.ParsePrefix(e); err == nil {
			out = append(out, p.Masked())
		}
	}
	return out
}

func requirePositive[T ~int | ~int64 | ~float64](errs *[]string, field string, value T) {
	if value <= 0 {
		*errs = append(*errs, field+": must be > 0")
	}
}

func validateServer(s *Server) []string {
	var errs []string

	switch s.Listen.Network {
	case "tcp":
		if s.Listen.Mode != "" {
			errs = append(errs, "server.listen.mode: only valid for network unix")
		}
		host, _, err := net.SplitHostPort(s.Listen.Address)
		if err != nil {
			errs = append(errs, fmt.Sprintf("server.listen.address: %q must be host:port for network tcp", s.Listen.Address))
		} else if IsNonLoopbackHost(host) && !TLSConfigured(s.TLS) && !ACMEConfigured(s.TLS) && !s.AllowPlaintextNonLoopback {
			errs = append(errs, "server: non-loopback TCP listener requires tls configuration or allow_plaintext_non_loopback: true")
		}
	case "unix":
		// Absolute, like every other path the daemon is handed: the
		// socket is resolved against the working directory otherwise,
		// and a sandbox policy that names it by the configured spelling
		// would grant a path the kernel never evaluates (PLAN §53.2).
		switch {
		case s.Listen.Address == "":
			errs = append(errs, "server.listen.address: required for network unix")
		case !filepath.IsAbs(s.Listen.Address):
			errs = append(errs, fmt.Sprintf("server.listen.address: %q must be an absolute path", s.Listen.Address))
		}
		if mode, err := strconv.ParseUint(s.Listen.Mode, 8, 16); err != nil || mode == 0 || mode > 0o777 {
			errs = append(errs, fmt.Sprintf("server.listen.mode: %q must be an octal mode like 0660", s.Listen.Mode))
		}
	default:
		errs = append(errs, `server.listen.network: required, one of "unix" or "tcp"`)
		if s.Listen.Mode != "" {
			errs = append(errs, "server.listen.mode: only valid for network unix")
		}
	}

	if s.AdminSocket != "" && s.AdminSocket != AdminSocketDisabled && !filepath.IsAbs(s.AdminSocket) {
		errs = append(errs, fmt.Sprintf("server.admin_socket: %q must be an absolute path or %q", s.AdminSocket, AdminSocketDisabled))
	}
	if s.ModelsCompat != "" && s.ModelsCompat != ModelsCompatVLLM {
		errs = append(errs, fmt.Sprintf("server.models_compat: %q must be empty or %q", s.ModelsCompat, ModelsCompatVLLM))
	}
	if s.AdminSocket != "" && s.AdminSocket == s.Listen.Address {
		errs = append(errs, "server.admin_socket: must differ from server.listen.address")
	}

	errs = append(errs, validateTrustedProxies(s)...)

	requirePositive(&errs, "server.max_header_bytes", s.MaxHeaderBytes)
	requirePositive(&errs, "server.max_body_bytes", s.MaxBodyBytes)
	requirePositive(&errs, "server.max_response_bytes", s.MaxResponseBytes)
	requirePositive(&errs, "server.max_inflight_requests", s.MaxInflightRequests)
	requirePositive(&errs, "server.max_buffered_request_bytes", s.MaxBufferedRequestBytes)
	requirePositive(&errs, "server.max_connections", s.MaxConnections)
	requirePositive(&errs, "server.read_header_timeout", s.ReadHeaderTimeout)
	requirePositive(&errs, "server.read_body_timeout", s.ReadBodyTimeout)
	requirePositive(&errs, "server.idle_timeout", s.IdleTimeout)
	requirePositive(&errs, "server.stream_idle_timeout", s.StreamIdleTimeout)
	requirePositive(&errs, "server.stream_write_timeout", s.StreamWriteTimeout)

	if s.Listen.Network == "unix" && (TLSConfigured(s.TLS) || ACMEConfigured(s.TLS)) {
		errs = append(errs, "server.tls: only valid when listen network is tcp")
	}

	if TLSConfigured(s.TLS) && (s.TLS.CertFile == "" || s.TLS.KeyFile == "") {
		errs = append(errs, "server.tls: cert_file and key_file are required together")
	}

	errs = append(errs, validateHosts(s)...)
	errs = append(errs, validateACME(s)...)
	errs = append(errs, validateRoot(s.Root)...)

	return errs
}

// validateHosts checks server.hosts. A name is only used for a
// certificate, so a listener without TLS refuses them rather than accept
// a setting that does nothing.
func validateHosts(s *Server) []string {
	if len(s.Hosts) == 0 {
		return nil
	}
	var errs []string
	if !TLSConfigured(s.TLS) && !ACMEConfigured(s.TLS) {
		errs = append(errs, "server.hosts: only used with server.tls (acme or cert_file), which this listener does not have")
	}
	if len(s.Hosts) > MaxHosts {
		errs = append(errs, fmt.Sprintf("server.hosts: at most %d names, have %d", MaxHosts, len(s.Hosts)))
	}
	seen := make(map[string]bool, len(s.Hosts))
	for _, h := range s.Hosts {
		if !validHostName(h) {
			errs = append(errs, fmt.Sprintf("server.hosts: %q must be a lower-case DNS name without wildcard, trailing dot or IP literal", h))
		}
		if seen[h] {
			errs = append(errs, fmt.Sprintf("server.hosts: %q is listed twice", h))
		}
		seen[h] = true
	}
	return errs
}

// TLSConfigured reports whether a static TLS keypair is configured at
// all; validate requires both halves together. It is false for ACME on
// purpose: callers that load the keypair must not run for ACME. Checks
// that only ask whether the ingress is encrypted also test ACMEConfigured.
func TLSConfigured(t TLS) bool { return t.CertFile != "" || t.KeyFile != "" }

// ACMEConfigured reports whether certificates come from ACME.
func ACMEConfigured(t TLS) bool { return t.ACME != nil }

func validateACME(s *Server) []string {
	a := s.TLS.ACME
	if a == nil {
		return nil
	}
	var errs []string

	if TLSConfigured(s.TLS) {
		errs = append(errs, "server.tls.acme: cannot be combined with cert_file or key_file")
	}
	if s.Listen.Network == "tcp" {
		// The HTTP-01 listener takes port 80, so the ingress cannot.
		if _, port, err := net.SplitHostPort(s.Listen.Address); err == nil {
			if n, err := net.LookupPort("tcp", port); err == nil && n == 80 {
				errs = append(errs, "server.tls.acme: the listen address cannot use port 80, which serves HTTP-01 challenges")
			}
		}
	}

	if len(s.Hosts) == 0 {
		errs = append(errs, "server.hosts: required with server.tls.acme, the names to obtain certificates for")
	}

	if a.Email != "" {
		// The bare address only: it becomes a mailto: contact URL.
		if addr, err := mail.ParseAddress(a.Email); err != nil || addr.Name != "" || addr.Address != a.Email {
			errs = append(errs, fmt.Sprintf("server.tls.acme.email: %q must be a plain email address", a.Email))
		}
	}

	if u, err := url.Parse(a.DirectoryURL); err != nil || u.Scheme != "https" || u.Host == "" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		// The URL is not echoed: it may carry credentials.
		errs = append(errs, "server.tls.acme.directory_url: must be an https URL without userinfo, query or fragment")
	}

	if a.StorageDir != "" && !filepath.IsAbs(a.StorageDir) {
		errs = append(errs, fmt.Sprintf("server.tls.acme.storage_dir: %q must be an absolute path", a.StorageDir))
	}
	if a.CARootFile != "" && !filepath.IsAbs(a.CARootFile) {
		errs = append(errs, fmt.Sprintf("server.tls.acme.ca_root_file: %q must be an absolute path", a.CARootFile))
	}
	if e := a.EAB; e != nil {
		if e.KeyID == "" || e.MACKeyFile == "" {
			errs = append(errs, "server.tls.acme.eab: key_id and mac_key_file are required together")
		}
		if e.MACKeyFile != "" && !filepath.IsAbs(e.MACKeyFile) {
			errs = append(errs, fmt.Sprintf("server.tls.acme.eab.mac_key_file: %q must be an absolute path", e.MACKeyFile))
		}
	}
	return errs
}

// NamedPath is a file storage_dir must not reach, named for the error.
type NamedPath struct{ Name, Path string }

// acmeProtected is what storage_dir must not contain, from the configuration.
func acmeProtected(c *Config) []NamedPath {
	a := c.Server.TLS.ACME
	ps := []NamedPath{
		{"auth.users_file", c.Auth.UsersFile},
		{"auth.pepper_file", c.Auth.PepperFile},
	}
	for _, name := range slices.Sorted(maps.Keys(c.Backends)) {
		if path := c.Backends[name].APIKeyFile; path != "" {
			ps = append(ps, NamedPath{"backend " + name + " api_key_file", path})
		}
	}
	if a.EAB != nil {
		ps = append(ps, NamedPath{"server.tls.acme.eab.mac_key_file", a.EAB.MACKeyFile})
	}
	if a.CARootFile != "" {
		ps = append(ps, NamedPath{"server.tls.acme.ca_root_file", a.CARootFile})
	}
	if c.Accounting.Enabled {
		ps = append(ps, NamedPath{"accounting.path", c.Accounting.Path})
	}
	return ps
}

// ACMEStorageConflicts refuses a storage_dir that is, or is an ancestor of,
// the directory of the users file, the pepper, the EAB MAC key, the CA
// roots or the accounting log. The sandbox grants storage_dir read, write,
// create and remove, which must not reach those files. A storage_dir below
// one of them is allowed: a grant on a subtree cannot reach files in its
// parent. serve calls it again once it has filled in the default. It
// compares strings only; ACMEStorageOverlaps is the check a symlink or a
// case-insensitive file system cannot get past.
func ACMEStorageConflicts(c *Config) []string {
	a := c.Server.TLS.ACME
	if a == nil || a.StorageDir == "" || !filepath.IsAbs(a.StorageDir) {
		return nil
	}
	dir := filepath.Clean(a.StorageDir)
	if dir == "/" {
		return []string{`server.tls.acme.storage_dir: "/" would let the daemon write anywhere`}
	}
	var errs []string
	for _, o := range acmeProtected(c) {
		if !filepath.IsAbs(o.Path) {
			continue
		}
		od := filepath.Dir(filepath.Clean(o.Path))
		if within(dir, od) {
			errs = append(errs, fmt.Sprintf("server.tls.acme.storage_dir: %s contains %s, the directory of %s; give it a directory of its own", dir, od, o.Name))
		}
	}
	return errs
}

// ACMEStorageOverlaps is ACMEStorageConflicts against the file system, for
// the paths in the configuration plus extra (the configuration file and the
// executable, which only the caller knows). It holds two rules:
//
//  1. each protected file, symlinks resolved, lies neither in the resolved
//     storage_dir nor below it, compared by identity (os.SameFile) so a bind
//     mount or another spelling on a case-insensitive file system is caught;
//  2. no entry under storage_dir is a symlink or aliases a protected inode.
//
// Together they are complete: a lookup that passes through an entry under
// storage_dir either follows a symlink there (rule 2) or ends there (rule
// 1). Once confined the daemon cannot add a symlink there (Landlock has no
// MakeSym; Seatbelt creates regular files only) nor remove a directory, so
// neither rule can be undone. A relative path is taken against the working
// directory, as serve opens it. A resolution error other than "does not
// exist" refuses, wrapped so a caller can tell a check it could not run
// (fs.ErrPermission) from a conflict. A storage_dir that does not exist yet
// has nothing to compare.
func ACMEStorageOverlaps(c *Config, extra ...NamedPath) []error {
	a := c.Server.TLS.ACME
	if a == nil || a.StorageDir == "" || !filepath.IsAbs(a.StorageDir) {
		return nil
	}
	root, err := filepath.EvalSymlinks(a.StorageDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	var sd os.FileInfo
	if err == nil {
		sd, err = os.Stat(root)
	}
	if err != nil {
		return []error{fmt.Errorf("server.tls.acme.storage_dir: %w", err)}
	}
	var errs []error
	var protected []os.FileInfo
paths:
	for _, o := range append(acmeProtected(c), extra...) {
		if o.Path == "" {
			continue
		}
		dir, err := resolvedParent(o.Path)
		if err != nil {
			errs = append(errs, fmt.Errorf("server.tls.acme.storage_dir: %s %q cannot be checked against it: %w", o.Name, o.Path, err))
			continue
		}
		for d := dir; d != ""; d = parentDir(d) {
			if fi, err := os.Stat(d); err == nil && os.SameFile(fi, sd) {
				errs = append(errs, fmt.Errorf("server.tls.acme.storage_dir: %s is %s, which contains %s; give it a directory of its own", a.StorageDir, d, o.Name))
				continue paths
			}
		}
		if fi, err := os.Stat(o.Path); err == nil {
			protected = append(protected, fi)
		} else if !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	err = filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.Type().IsRegular() {
			fi, err := e.Info()
			if err != nil {
				return err
			}
			for _, orig := range protected {
				if os.SameFile(fi, orig) {
					return fmt.Errorf("%s aliases protected file %s", p, orig.Name())
				}
			}
		}
		if e.Type()&fs.ModeSymlink != 0 {
			errs = append(errs, fmt.Errorf("server.tls.acme.storage_dir: %s is a symlink; nothing under storage_dir may be one", p))
		}
		return nil
	})
	if err != nil {
		errs = append(errs, fmt.Errorf("server.tls.acme.storage_dir: %w", err))
	}
	return errs
}

// resolvedParent is the directory p resolves into: that of p with every
// symlink followed, or, while p does not exist yet (an accounting log before
// its first write), its directory resolved. "" when neither exists, since
// the confined daemon cannot create a directory.
func resolvedParent(p string) (string, error) {
	p, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	r, err := filepath.EvalSymlinks(p)
	if err == nil {
		return filepath.Dir(r), nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	r, err = filepath.EvalSymlinks(filepath.Dir(p))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return r, err
}

// parentDir is dir's parent, or "" at the root.
func parentDir(dir string) string {
	p := filepath.Dir(dir)
	if p == dir {
		return ""
	}
	return p
}

// within reports whether p is base or below it; both are clean and absolute.
func within(base, p string) bool {
	rel, err := filepath.Rel(base, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// validHostName accepts a lower-case LDH hostname. Upper case is refused
// rather than folded so the configured name is the name in the certificate
// and in the storage path.
func validHostName(d string) bool {
	if d == "" || len(d) > 253 || net.ParseIP(d) != nil {
		return false
	}
	for label := range strings.SplitSeq(d, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
				return false
			}
		}
	}
	return true
}

func validateRoot(r *Root) []string {
	if r == nil {
		return nil
	}
	var errs []string
	switch {
	case r.Redirect != "" && r.Text != "":
		errs = append(errs, "server.root: set exactly one of redirect or text")
	case r.Redirect == "" && r.Text == "":
		errs = append(errs, "server.root: set one of redirect or text")
	}
	if r.Redirect != "" {
		if u, err := url.Parse(r.Redirect); err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
			errs = append(errs, "server.root.redirect: must be an absolute https URL without userinfo")
		}
	}
	if len(r.Text) > MaxRootText {
		errs = append(errs, fmt.Sprintf("server.root.text: %d bytes exceeds %d", len(r.Text), MaxRootText))
	}
	return errs
}

// validateAuth requires both auth paths to be absolute. They select what a
// privileged `key` command reads and rewrites, so resolving them against
// the working directory would make the files used depend on where the
// command was run from.
func validateAuth(a *Auth) []string {
	var errs []string
	switch {
	case a.UsersFile == "":
		errs = append(errs, "auth.users_file: required")
	case !filepath.IsAbs(a.UsersFile):
		errs = append(errs, "auth.users_file: must be an absolute path")
	case filepath.Dir(filepath.Clean(a.UsersFile)) == "/":
		// The sandbox grants read access to the users file's directory
		// (the reload must follow a renamed file), here the whole
		// filesystem.
		errs = append(errs, "auth.users_file: must not be in the root directory, which the sandbox would have to grant read access to in full")
	}
	switch {
	case a.PepperFile == "":
		errs = append(errs, "auth.pepper_file: required")
	case !filepath.IsAbs(a.PepperFile):
		errs = append(errs, "auth.pepper_file: must be an absolute path")
	}
	return errs
}

func validateSecurity(s *Security) []string {
	var errs []string

	bn := s.BackendNetwork
	switch bn.Mode {
	case "loopback-only", "any":
		if len(bn.CIDRs) > 0 {
			errs = append(errs, "security.backend_network.cidrs: only valid when mode is allowed-cidrs")
		}
	case "allowed-cidrs":
		if len(bn.CIDRs) == 0 {
			errs = append(errs, "security.backend_network.cidrs: required when mode is allowed-cidrs")
		}
		for _, cidr := range bn.CIDRs {
			if _, _, err := net.ParseCIDR(cidr); err != nil {
				errs = append(errs, fmt.Sprintf("security.backend_network.cidrs: %q is not a valid CIDR", cidr))
			}
		}
	default:
		errs = append(errs, fmt.Sprintf("security.backend_network.mode: %q must be loopback-only, allowed-cidrs, or any", bn.Mode))
	}

	l := s.Landlock
	switch l.Mode {
	case sandbox.ModeRequired, sandbox.ModeBestEffort, sandbox.ModeDisabled:
	default:
		errs = append(errs, fmt.Sprintf("security.landlock.mode: %q must be required, best-effort, or disabled", l.Mode))
	}
	if l.MinimumABI < 1 || l.MinimumABI > landlock.MaxABI {
		errs = append(errs, fmt.Sprintf("security.landlock.minimum_abi: %d out of range 1..%d", l.MinimumABI, landlock.MaxABI))
	}

	switch s.Seccomp.Mode {
	case sandbox.ModeRequired, sandbox.ModeBestEffort, sandbox.ModeDisabled:
	default:
		errs = append(errs, fmt.Sprintf("security.seccomp.mode: %q must be required, best-effort, or disabled", s.Seccomp.Mode))
	}
	switch s.Seatbelt.Mode {
	case sandbox.ModeRequired, sandbox.ModeBestEffort, sandbox.ModeDisabled:
	default:
		errs = append(errs, fmt.Sprintf("security.seatbelt.mode: %q must be required, best-effort, or disabled", s.Seatbelt.Mode))
	}

	return errs
}

func validateLogging(l *Logging) []string {
	var errs []string
	switch l.Format {
	case "json", "text":
	default:
		errs = append(errs, fmt.Sprintf("logging.format: %q must be json or text", l.Format))
	}
	switch l.Level {
	case "debug", "info", "warn", "error":
	default:
		errs = append(errs, fmt.Sprintf("logging.level: %q must be debug, info, warn, or error", l.Level))
	}
	return errs
}

func validateAccounting(a *Accounting) []string {
	var errs []string

	if !a.Enabled {
		// FIX-04/N10: ensure_stream_usage and unknown_usage_reservation
		// govern token-quota charging (PLAN §38-39), not the JSONL, so
		// they stay usable when accounting is disabled but per-key token
		// quotas are configured. serve rejects them at startup when no
		// quota exists; every other field still requires accounting to
		// be enabled.
		set := a.Path != "" || a.ReplayOnStart != nil ||
			a.ReplayMaxBytes != 0 || a.QueueSize != 0 || a.Overflow != "" || a.FSync != "" ||
			a.FSyncInterval != 0
		if set {
			errs = append(errs, "accounting: remaining fields must be empty when enabled is false")
		}
		if a.UnknownUsageReservation < 0 {
			errs = append(errs, "accounting.unknown_usage_reservation: must be >= 0")
		}
		return errs
	}

	if a.Path == "" {
		errs = append(errs, "accounting.path: required when accounting is enabled")
	}
	if a.QueueSize <= 0 {
		errs = append(errs, "accounting.queue_size: must be > 0 when accounting is enabled")
	}
	if a.ReplayMaxBytes < 0 {
		errs = append(errs, "accounting.replay_max_bytes: must be >= 0")
	}
	if a.UnknownUsageReservation < 0 {
		errs = append(errs, "accounting.unknown_usage_reservation: must be >= 0")
	}
	if a.Overflow != "drop-and-alert" {
		errs = append(errs, fmt.Sprintf("accounting.overflow: %q must be drop-and-alert", a.Overflow))
	}
	switch a.FSync {
	case "interval":
		if a.FSyncInterval.Duration() <= 0 {
			errs = append(errs, "accounting.fsync_interval: must be > 0 when fsync is interval")
		}
	case "every", "never":
		if a.FSyncInterval != 0 {
			errs = append(errs, "accounting.fsync_interval: only valid when fsync is interval")
		}
	default:
		errs = append(errs, fmt.Sprintf("accounting.fsync: %q must be interval, every, or never", a.FSync))
	}

	return errs
}

// FiniteRate excludes the NaN and infinity values that YAML and CLI flags accept.
func FiniteRate(rate float64) bool {
	return !math.IsNaN(rate) && !math.IsInf(rate, 0)
}

func requirePositiveRate(errs *[]string, field string, rate float64) {
	if !FiniteRate(rate) {
		*errs = append(*errs, field+": must be finite")
		return
	}
	requirePositive(errs, field, rate)
}

func validateLimits(l *Limits) []string {
	var errs []string
	requirePositiveRate(&errs, "limits.global_requests_per_second", l.GlobalRequestsPerSecond)
	requirePositive(&errs, "limits.global_burst", l.GlobalBurst)
	requirePositiveRate(&errs, "limits.preauth_requests_per_second", l.PreauthRequestsPerSecond)
	requirePositive(&errs, "limits.preauth_burst", l.PreauthBurst)
	requirePositiveRate(&errs, "limits.auth_failure_log_rate", l.AuthFailureLogRate)
	return errs
}

func validateShutdown(s *Shutdown) []string {
	var errs []string
	if s.GracePeriod.Duration() <= 0 {
		errs = append(errs, "shutdown.grace_period: must be > 0")
	}
	return errs
}

func validateResponses(r *Responses) []string {
	var errs []string
	requirePositive(&errs, "responses.affinity_ttl", r.AffinityTTL)
	requirePositive(&errs, "responses.max_affinity_entries", r.MaxAffinityEntries)
	return errs
}

func validateConnectors(a *Connectors) []string {
	if !a.Enabled {
		if a.MaxAttachments != 0 || a.MaxAttachmentsPerKey != 0 || a.MaxConcurrency != 0 || a.MaxModels != 0 ||
			a.QueueSize != 0 || a.QueueTimeout != 0 || a.StreamIdleTimeout != 0 || a.MaxQuotaTokens != 0 {
			return []string{"connectors: limits are set but connectors.enabled is false"}
		}
		return nil
	}
	var errs []string
	if a.MaxAttachments < 1 || a.MaxAttachments > maxConnectorAttachments {
		errs = append(errs, fmt.Sprintf("connectors.max_attachments: must be between 1 and %d, got %d", maxConnectorAttachments, a.MaxAttachments))
	}
	if a.MaxAttachmentsPerKey < 1 || a.MaxAttachmentsPerKey > a.MaxAttachments {
		errs = append(errs, fmt.Sprintf("connectors.max_attachments_per_key: must be between 1 and max_attachments (%d), got %d", a.MaxAttachments, a.MaxAttachmentsPerKey))
	}
	if a.MaxConcurrency < 1 || a.MaxConcurrency > maxServerConcurrency {
		errs = append(errs, fmt.Sprintf("connectors.max_concurrency: must be between 1 and %d, got %d", maxServerConcurrency, a.MaxConcurrency))
	}
	if a.QueueSize < 1 || a.QueueSize > maxServerQueueSize {
		errs = append(errs, fmt.Sprintf("connectors.queue_size: must be between 1 and %d, got %d", maxServerQueueSize, a.QueueSize))
	}
	if d := a.QueueTimeout.Duration(); d <= 0 || d > defaultRequestTimeout {
		errs = append(errs, fmt.Sprintf("connectors.queue_timeout: must be > 0 and at most request_timeout (%s), got %s", defaultRequestTimeout, d))
	}
	if d := a.StreamIdleTimeout.Duration(); d <= 0 || d > defaultRequestTimeout {
		errs = append(errs, fmt.Sprintf("connectors.stream_idle_timeout: must be > 0 and at most request_timeout (%s), got %s", defaultRequestTimeout, d))
	}
	if a.MaxModels < 1 || a.MaxModels > maxConnectorModels {
		errs = append(errs, fmt.Sprintf("connectors.max_models: must be between 1 and %d, got %d", maxConnectorModels, a.MaxModels))
	}
	if a.MaxQuotaTokens < 1 {
		errs = append(errs, fmt.Sprintf("connectors.max_quota_tokens: must be > 0, got %d", a.MaxQuotaTokens))
	}
	return errs
}

// ConnectorBackend is the backend configuration an attached connector is served
// under: the connectors block's admission cap, queue and stream idle bound,
// and the static timeouts every configured backend gets. Only those fields
// matter: a connector is reached over its own connection, so nothing is
// dialed, and the base URL only supplies the scheme the transport needs.
func ConnectorBackend(a Connectors) Backend {
	return Backend{
		BaseURL:           "http://connector.invalid",
		HeaderTimeout:     Duration(defaultHeaderTimeout),
		RequestTimeout:    Duration(defaultRequestTimeout),
		StreamIdleTimeout: cmp.Or(a.StreamIdleTimeout, Duration(defaultConnectorStreamIdleTimeout)),
		MaxConcurrency:    a.MaxConcurrency,
		QueueSize:         a.QueueSize,
		QueueTimeout:      a.QueueTimeout,
	}
}

// ConnectorNamespaceWildcard lets a connector key register models under the
// names its server advertises, without a namespace prefix.
const ConnectorNamespaceWildcard = "*"

// connectorNamespacePattern is the grammar of a connector key's namespace: the
// first segment of every public name the key's connectors register.
var connectorNamespacePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,63}$`)

// ValidateConnectorNamespace checks a connector key's namespace.
func ValidateConnectorNamespace(ns string) error {
	if ns == ConnectorNamespaceWildcard || connectorNamespacePattern.MatchString(ns) {
		return nil
	}
	return errors.New("invalid connector namespace: use 1-64 lowercase letters, digits, '.', '_' or '-', starting with a letter or digit, or * for no prefix")
}

// ConnectorModelName is the public name an attached model is served under:
// "<namespace>/<advertised id>", or the advertised id itself for the
// wildcard namespace.
func ConnectorModelName(ns, id string) string {
	if ns == ConnectorNamespaceWildcard {
		return id
	}
	return ns + "/" + id
}

// ValidConnectorModelID narrows discovery's ID rules for attached models to
// the ASCII characters ids use in practice (vLLM, NIM, llama.cpp,
// Ollama): a connector's operator is not the edge's, and Unicode would let
// it register lookalikes of other models' names (PLAN §104.6). Aliases
// in a connector key's register list follow the same rule.
func ValidConnectorModelID(id string) bool {
	if id == "" || len(id) > maxConnectorModelIDBytes {
		return false
	}
	for i := range len(id) {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.IndexByte("._:@+/-", c) >= 0:
		default:
			return false
		}
	}
	return true
}

// maxConnectorModelIDBytes bounds an advertised id or alias (PLAN §104.4).
const maxConnectorModelIDBytes = 256

// MaxConnectorRegister bounds a connector key's register list.
const MaxConnectorRegister = maxConnectorModels

// ConnectorRegisteredName is the public name for one entry of a connector key's
// register list (PLAN §104.4): the alias when set, else the advertised
// id, under the key's namespace. The alias is a bare name (no "/"), and
// under the wildcard namespace the result may not contain "/" either,
// so a list cannot reach into another namespace.
func ConnectorRegisteredName(ns, id, alias string) (string, error) {
	if !ValidConnectorModelID(id) {
		return "", fmt.Errorf("register id %q: use 1-256 ASCII letters, digits or ._:@+/-", id)
	}
	base := id
	if alias != "" {
		if !ValidConnectorModelID(alias) || strings.Contains(alias, "/") {
			return "", fmt.Errorf("register alias %q: use 1-256 ASCII letters, digits or ._:@+- (no /)", alias)
		}
		base = alias
	}
	if ns == ConnectorNamespaceWildcard && strings.Contains(base, "/") {
		return "", fmt.Errorf("register id %q: a * connector key cannot register names containing /; give it an alias", id)
	}
	public := ConnectorModelName(ns, base)
	if err := ValidateModelName(public); err != nil {
		return "", fmt.Errorf("register %q: %v", base, err)
	}
	return public, nil
}

func validateRetry(r *Retry) []string {
	var errs []string
	if r.MaxAttempts < 1 || r.MaxAttempts > defaultRetryMaxAttemptsMax {
		errs = append(errs, fmt.Sprintf("retry.max_attempts: %d out of range 1..%d", r.MaxAttempts, defaultRetryMaxAttemptsMax))
	}
	requirePositive(&errs, "retry.initial_backoff", r.InitialBackoff)
	requirePositive(&errs, "retry.max_backoff", r.MaxBackoff)
	if r.InitialBackoff.Duration() > r.MaxBackoff.Duration() {
		errs = append(errs, "retry.initial_backoff: must not exceed retry.max_backoff")
	}
	return errs
}

// validateBackends checks the configured backends. With connectors enabled
// there may be none: an edge can serve attached models only.
func validateBackends(backends map[string]Backend, bn BackendNetwork, optional bool) []string {
	var errs []string
	if len(backends) == 0 && !optional {
		return []string{"backends: at least one backend is required"}
	}

	allowed := make([]netip.Prefix, 0, len(bn.CIDRs))
	for _, cidr := range bn.CIDRs {
		if p, err := netip.ParsePrefix(cidr); err == nil {
			allowed = append(allowed, p)
		}
	}

	for name, b := range backends {
		prefix := fmt.Sprintf("backends.%s", name)

		u, err := url.Parse(b.BaseURL)
		if err != nil || b.BaseURL == "" {
			errs = append(errs, prefix+".base_url: is not a valid URL")
			continue
		}
		switch u.Scheme {
		case "http", "https":
		default:
			errs = append(errs, fmt.Sprintf("%s.base_url: unsupported scheme %q (want http or https)", prefix, u.Scheme))
		}
		if u.User != nil {
			errs = append(errs, fmt.Sprintf("%s.base_url: userinfo is not supported", prefix))
		}
		if u.RawQuery != "" {
			errs = append(errs, fmt.Sprintf("%s.base_url: query strings are not supported", prefix))
		}
		if u.Fragment != "" {
			errs = append(errs, fmt.Sprintf("%s.base_url: fragments are not supported", prefix))
		}
		if p := u.Path; p != "" && p != "/" {
			errs = append(errs, fmt.Sprintf("%s.base_url: path %q must be empty or /", prefix, p))
		}

		// A trailing colon splits cleanly into a host and an empty port,
		// so it must be rejected explicitly. backend.ParseBaseURL
		// refuses it too; catching it here keeps `config check` from
		// blessing a configuration `serve` then refuses.
		host, port, err := net.SplitHostPort(u.Host)
		if err != nil || host == "" || port == "" {
			errs = append(errs, fmt.Sprintf("%s.base_url: host %q is malformed or missing a port", prefix, u.Host))
		} else {
			if bn.Mode == "loopback-only" && IsNonLoopbackHost(host) {
				errs = append(errs, fmt.Sprintf("%s.base_url: %q is not a loopback IP literal; loopback-only mode requires a literal loopback destination", prefix, host))
			}
			if bn.Mode == "allowed-cidrs" {
				if addr, err := netip.ParseAddr(host); err == nil && !inAnyPrefix(addr, allowed) {
					errs = append(errs, fmt.Sprintf("%s.base_url: %q is not within security.backend_network.cidrs", prefix, host))
				}
			}
		}

		if b.UpstreamModel == "" && b.Namespace == "" {
			errs = append(errs, prefix+".upstream_model: required")
		}
		if b.ConnectTimeout.Duration() <= 0 {
			errs = append(errs, prefix+".connect_timeout: must be > 0")
		}
		if b.HeaderTimeout.Duration() <= 0 {
			errs = append(errs, prefix+".header_timeout: must be > 0")
		}
		if b.RequestTimeout.Duration() <= 0 {
			errs = append(errs, prefix+".request_timeout: must be > 0")
		}
		if b.StreamIdleTimeout.Duration() <= 0 {
			errs = append(errs, prefix+".stream_idle_timeout: must be > 0")
		}
		if b.MaxConcurrency < 1 {
			errs = append(errs, prefix+".max_concurrency: must be >= 1")
		}
		if b.QueueSize < 0 {
			errs = append(errs, prefix+".queue_size: must be >= 0")
		}
		if b.QueueTimeout.Duration() <= 0 {
			errs = append(errs, prefix+".queue_timeout: must be > 0")
		}
	}

	return errs
}

// SupportedStrategies is the canonical routing strategy set (PLAN §19).
// routing derives its own acceptance set from this list, so the config
// validator and the router can never drift (FIX-24b; routing imports
// config, so the list cannot live in routing without an import cycle).
var SupportedStrategies = []string{
	"single",
	"round-robin",
	"least-inflight",
}

// ModelWildcard is the key ACL entry that grants every public model
// (PLAN §31).
const ModelWildcard = "*"

// ModelPrefixWildcardSuffix ends a key ACL entry that grants every model
// under a namespace: "exp1/*" grants "exp1/<anything>" (PLAN §104).
const ModelPrefixWildcardSuffix = "/*"

// ValidateModelName rejects a public model name that would mean
// something else once written into a key's model ACL: the wildcard
// itself, and a name holding the separator `key create --models` splits
// on. Both discovery and configuration validation apply it, so a name an
// inference server advertises can never reach an ACL as a sentinel.
func ValidateModelName(name string) error {
	switch {
	case name == ModelWildcard:
		return fmt.Errorf("%q is the ACL wildcard and cannot name a model", ModelWildcard)
	case strings.Contains(name, ","):
		return errors.New("a model name cannot contain a comma, which separates entries in a key's model list")
	case strings.HasSuffix(name, ModelPrefixWildcardSuffix):
		return fmt.Errorf("a model name cannot end in %q, which grants a namespace in a key's model list", ModelPrefixWildcardSuffix)
	}
	return nil
}

func validateModels(models map[string]Model, backends map[string]Backend, optional bool) []string {
	var errs []string
	if len(models) == 0 && !optional {
		return []string{"models: at least one public model is required"}
	}

	for name, m := range models {
		prefix := fmt.Sprintf("models.%s", name)

		if err := ValidateModelName(name); err != nil {
			errs = append(errs, prefix+": "+err.Error())
		}

		switch m.Type {
		case "generation", "embedding", "decision":
		default:
			errs = append(errs, fmt.Sprintf("%s.type: %q must be generation, embedding, or decision", prefix, m.Type))
		}

		if !slices.Contains(SupportedStrategies, m.Strategy) {
			errs = append(errs, fmt.Sprintf("%s.strategy: %q is not a supported routing strategy", prefix, m.Strategy))
		}
		if m.Strategy == "single" && len(m.Backends) != 1 {
			errs = append(errs, fmt.Sprintf("%s: strategy single requires exactly one backend", prefix))
		}

		if len(m.Backends) == 0 {
			errs = append(errs, prefix+".backends: at least one backend reference is required")
		}
		seen := make(map[string]bool, len(m.Backends))
		for _, ref := range m.Backends {
			if ref.Name == "" {
				errs = append(errs, prefix+".backends: empty backend reference")
				continue
			}
			if _, ok := backends[ref.Name]; !ok {
				errs = append(errs, fmt.Sprintf("%s.backends: unknown backend %q", prefix, ref.Name))
			}
			if seen[ref.Name] {
				errs = append(errs, fmt.Sprintf("%s.backends: duplicate backend %q", prefix, ref.Name))
			}
			seen[ref.Name] = true
		}

		if m.Policy.MaxOutputTokens < 0 {
			errs = append(errs, prefix+".policy.max_output_tokens: must be >= 0")
		}
		if n := m.Policy.ContextLength; n < 0 || n >= 1<<31 {
			errs = append(errs, prefix+".policy.context_length: must be between 0 and 2^31-1")
		} else if n > 0 && m.Policy.MaxOutputTokens > n {
			errs = append(errs, prefix+".policy.max_output_tokens: exceeds policy.context_length")
		}
		// A decision model emits no tokens, so an output cap is
		// meaningless on it (SYSTEMONE_PLAN §D2); refusing it keeps a
		// generation policy copy-pasted onto a decision model from
		// reading as a limit.
		if m.Type == "decision" && m.Policy.MaxOutputTokens != 0 {
			errs = append(errs, prefix+".policy.max_output_tokens: not meaningful on a decision model")
		}
	}

	return errs
}

// IsNonLoopbackHost reports whether host is anything other than a
// literal loopback address. It fails closed: any hostname — localhost
// included — counts as non-loopback, because a name can resolve
// anywhere (T-Q11, PLAN §8.2).
func IsNonLoopbackHost(host string) bool {
	if addr, err := netip.ParseAddr(host); err == nil {
		return !addr.IsLoopback()
	}
	return true
}

// IsNonLoopbackListenAddress reports whether a tcp listen address is
// non-loopback, failing closed on a malformed address. validate reports
// a malformed address separately with its own message, so it splits the
// address itself rather than calling this.
func IsNonLoopbackListenAddress(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return true
	}
	return IsNonLoopbackHost(host)
}

func inAnyPrefix(addr netip.Addr, prefixes []netip.Prefix) bool {
	for _, p := range prefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}
