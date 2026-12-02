package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	stdlog "log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"mellomting/internal/acme"
	"mellomting/internal/config"
	"mellomting/internal/securefile"
	"mellomting/internal/systemd"
)

// acmeRefusedForCgo is whether serve must refuse tls.acme on this build.
// Only Linux drops a capability, with syscall.AllThreadsSyscall, which
// refuses to run with cgo; elsewhere dropCapabilities is a no-op and a cgo
// build loses nothing. A variable so a test can force it.
var acmeRefusedForCgo = cgoEnabled && runtime.GOOS == "linux"

// http01Address is where HTTP-01 is answered: port 80, the one the protocol
// fixes, on the ingress's host, so an ingress bound to one address does not
// open port 80 on every other. An empty host is every address, IPv4 and
// IPv6, as for the ingress.
func http01Address(ingress string) string {
	host, _, err := net.SplitHostPort(ingress)
	if err != nil {
		return ":80"
	}
	return net.JoinHostPort(host, "80")
}

// The port-80 server answers small GETs only, so its bounds are fixed
// rather than configured. MaxHeaderBytes also bounds the path a redirect
// echoes into Location. A validator sends its request at once, so a short
// header timeout costs it nothing and frees a slot held by a stalled
// sender quickly. The per-source cap stops one host from holding every
// slot; the total is raised to match, since keep-alives are off and a slot
// lives for at most one request, while staying well inside the unit's
// descriptor limit.
const (
	http01Timeout              = 10 * time.Second
	http01HeaderTimeout        = 2 * time.Second
	http01IdleTimeout          = 30 * time.Second
	http01MaxHeaderBytes       = 8 << 10
	http01MaxConnections       = 128
	http01MaxSourceConnections = 4
)

// handshakeLogEvery is how often the ingress logs a failed TLS handshake.
const handshakeLogEvery = time.Minute

// defaultACMEStorage is storage_dir when the configuration leaves it out:
// the state directory the systemd unit grants for a system install, else
// the per-user state directory.
func defaultACMEStorage(system bool, getenv func(string) string) (string, error) {
	if system {
		return filepath.Join(systemd.StateDir, "acme"), nil
	}
	dir, err := userStateDir(getenv)
	if err != nil {
		return "", fmt.Errorf("server.tls.acme.storage_dir has no default: %w", err)
	}
	return filepath.Join(dir, "acme"), nil
}

// prepareACME settles what serve decides about tls.acme before it binds
// anything: whether this build can run it, and the storage directory.
func prepareACME(cfg *config.Config, system bool, getenv func(string) string) error {
	a := cfg.Server.TLS.ACME
	if a == nil {
		return nil
	}
	if acmeRefusedForCgo {
		return errors.New(acmeCgoRefusal)
	}
	if a.StorageDir == "" {
		dir, err := defaultACMEStorage(system, getenv)
		if err != nil {
			return err
		}
		a.StorageDir = dir
		if errs := config.ACMEStorageConflicts(cfg); len(errs) > 0 {
			return errors.New(strings.Join(errs, "; "))
		}
	}
	return nil
}

// executablePath is os.Executable, a variable so a test can name one.
var executablePath = os.Executable

// acmeStorageOverlaps runs config.ACMEStorageOverlaps with what serve knows
// beyond the configuration: the configuration file, and the executable, which
// a user install keeps under the home directory a storage_dir could cover.
func acmeStorageOverlaps(cfg *config.Config, configPath string) []error {
	abs, err := filepath.Abs(configPath)
	if err != nil {
		return []error{fmt.Errorf("server.tls.acme.storage_dir: locating the configuration file to check it is outside: %w", err)}
	}
	extra := []config.NamedPath{{Name: "the configuration file", Path: abs}}
	exe, err := executablePath()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		return []error{fmt.Errorf("server.tls.acme.storage_dir: locating the executable to check it is outside: %w", err)}
	}
	extra = append(extra, config.NamedPath{Name: "the mellomting executable", Path: exe})
	return config.ACMEStorageOverlaps(cfg, extra...)
}

// dropLeftoverCapabilities clears capabilities a non-root serve still holds
// once every bind is done, before the sandbox, ACME or not. The shipped
// unit grants CAP_NET_BIND_SERVICE to every serve, so holding that alone
// is expected and dropped quietly; any other capability (from setcap, or
// a unit of the operator's own) is warned about. ACME has already dropped by
// now, so this finds nothing there. Root is left alone: running serve as
// root is outside the supported deployments, and dropping its DAC
// capabilities could break reloading files it reads by capability. A cgo
// build cannot change every thread, so it refuses to start rather than
// carry them under the sandbox.
func dropLeftoverCapabilities(log *slog.Logger) error {
	if !capsPlatform {
		return nil
	}
	status := procStatus()
	if !capabilitiesToDrop(status, os.Geteuid()) {
		return nil
	}
	if cgoEnabled {
		return errCgoHoldsCapabilities
	}
	if err := dropCapabilities(); err != nil {
		return err
	}
	if onlyBindService(status) {
		log.Debug("dropped CAP_NET_BIND_SERVICE before the sandbox")
	} else {
		log.Warn("process held capabilities it does not use; dropped them before the sandbox")
	}
	return nil
}

// errCgoHoldsCapabilities is why a cgo serve that starts with a
// capability, as the shipped unit grants, refuses to run.
var errCgoHoldsCapabilities = errors.New("process holds capabilities (the shipped unit grants CAP_NET_BIND_SERVICE), and a cgo build cannot drop them from every thread; rebuild with CGO_ENABLED=0 (make build does)")

// capabilitiesToDrop reports whether a /proc/<pid>/status text shows a
// capability in the permitted or ambient set of a process that is not root.
// A set that cannot be read counts as held: dropping needs no privilege and
// costs a process that holds nothing nothing.
func capabilitiesToDrop(status string, euid int) bool {
	if euid == 0 {
		return false
	}
	for _, name := range []string{"CapPrm", "CapAmb"} {
		v, ok := capField(status, name)
		if !ok || v != 0 {
			return true
		}
	}
	return false
}

func capField(status, name string) (uint64, bool) {
	for line := range strings.SplitSeq(status, "\n") {
		n, val, ok := strings.Cut(line, ":")
		if !ok || n != name {
			continue
		}
		v, err := strconv.ParseUint(strings.TrimSpace(val), 16, 64)
		return v, err == nil
	}
	return 0, false
}

// capNetBindService is CAP_NET_BIND_SERVICE's bit (linux/capability.h).
const capNetBindService = 10

// onlyBindService reports whether a /proc/<pid>/status text shows no
// permitted or ambient capability but CAP_NET_BIND_SERVICE, what the unit
// grants. Anything unreadable counts as more: the answer only decides
// between a warning and a debug line.
func onlyBindService(status string) bool {
	for _, name := range []string{"CapPrm", "CapAmb"} {
		v, ok := capField(status, name)
		if !ok || v&^(1<<capNetBindService) != 0 {
			return false
		}
	}
	return true
}

// privilegedBindError explains a permission error binding port 80 or 443.
// Both remedies are Linux ones; elsewhere the error stands as it is.
func privilegedBindError(err error, system bool, goos string) error {
	if !errors.Is(err, syscall.EACCES) || goos != "linux" {
		return err
	}
	if system {
		return fmt.Errorf("%w; binding a port below 1024 needs CAP_NET_BIND_SERVICE: the shipped unit grants it; a unit from before it did, or one of your own, needs CapabilityBoundingSet= and AmbientCapabilities=CAP_NET_BIND_SERVICE", err)
	}
	return fmt.Errorf("%w; binding a port below 1024 as a user needs the sysctl net.ipv4.ip_unprivileged_port_start lowered to the lowest port configured", err)
}

// newACMEManager reads what ACME needs from disk and builds the manager.
// It runs before the sandbox: the CA roots, the EAB key and the store's
// directories are out of reach afterwards. It contacts no CA.
func newACMEManager(a *config.ACME, hosts []string, systemRoots *x509.CertPool, log *slog.Logger) (*acme.Manager, error) {
	roots, err := acmeRoots(a, systemRoots)
	if err != nil {
		return nil, err
	}
	var kid string
	var mac []byte
	if a.EAB != nil {
		kid = a.EAB.KeyID
		if mac, err = readEABKey(a.EAB.MACKeyFile); err != nil {
			return nil, err
		}
	}
	store, err := acme.OpenStore(a.StorageDir, a.DirectoryURL, hosts)
	if err != nil {
		return nil, err
	}
	client, err := acme.NewHTTPClient(a.DirectoryURL, roots)
	if err != nil {
		return nil, err
	}
	m, err := acme.NewManager(acme.Config{
		Domains:      hosts,
		Email:        a.Email,
		DirectoryURL: a.DirectoryURL,
		EABKeyID:     kid,
		EABMACKey:    mac,
		Store:        store,
		HTTPClient:   client,
		Log:          log,
	})
	if err != nil {
		return nil, err
	}
	log.Info("acme configured",
		"domains", len(hosts),
		"directory_url", a.DirectoryURL,
		"storage_dir", a.StorageDir,
		"eab", a.EAB != nil,
	)
	if strings.Contains(a.DirectoryURL, "staging") {
		log.Warn("acme directory looks like a staging CA; its certificates will not be trusted by clients", "directory_url", a.DirectoryURL)
	}
	return m, nil
}

// acmeRoots is the pool the CA's TLS certificate is verified against:
// ca_root_file when set, else systemRoots.
func acmeRoots(a *config.ACME, systemRoots *x509.CertPool) (*x509.CertPool, error) {
	if a.CARootFile == "" {
		return systemRoots, nil
	}
	pem, err := securefile.ReadPublic(a.CARootFile, 1<<20)
	if err != nil {
		return nil, fmt.Errorf("server.tls.acme.ca_root_file: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("server.tls.acme.ca_root_file %q holds no PEM certificate", a.CARootFile)
	}
	return roots, nil
}

// acmeTLSConfig serves whatever certificate the manager holds for the SNI
// name. NextProtos stays unset as on the static path: the ingress speaks
// HTTP/1.1.
func acmeTLSConfig(m *acme.Manager) *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: m.GetCertificate}
}

// readEABKey reads the base64url EAB MAC key under the secret-file rules.
// Errors never quote the file's content.
func readEABKey(path string) ([]byte, error) {
	b, err := securefile.Read(path, 4<<10)
	if err != nil {
		return nil, fmt.Errorf("server.tls.acme.eab.mac_key_file: %w", err)
	}
	s := strings.TrimRight(strings.TrimSpace(string(b)), "=")
	key, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(key) == 0 {
		return nil, fmt.Errorf("server.tls.acme.eab.mac_key_file %q does not hold a base64url key", path)
	}
	return key, nil
}

// newHTTP01Server is the port-80 server: its own http.Server, so no ingress
// route is reachable over plain HTTP, with short fixed timeouts, no request
// body, and its own connection cap so idle connections there cannot use up
// the descriptors the ingress needs.
func newHTTP01Server(h http.Handler, log *slog.Logger) *http.Server {
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Body = http.MaxBytesReader(w, r.Body, 0)
			h.ServeHTTP(w, r)
		}),
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelError),
		MaxHeaderBytes:    http01MaxHeaderBytes,
		ReadHeaderTimeout: http01HeaderTimeout,
		ReadTimeout:       http01Timeout,
		WriteTimeout:      http01Timeout,
		IdleTimeout:       http01IdleTimeout,
	}
	limitConnections(srv, http01MaxConnections, http01MaxSourceConnections, nil)
	// A validation fetch is one request. A connection kept open after it
	// only holds one of the capped slots, and a client that idles there
	// could keep the CA's own fetch out.
	srv.SetKeepAlivesEnabled(false)
	return srv
}

// newHandshakeLog is the ingress ErrorLog. A public TLS port sees scanners
// all day, each failed handshake one line otherwise, and with ACME every
// handshake for a name without a certificate fails too, so handshake
// errors are logged once per handshakeLogEvery, with a count of those
// held back, at info: a client failing its handshake is not a server
// fault, and a certificate not yet issued is normal at first start (a
// failed issuance is logged by the ACME manager). Every other server error
// passes straight through.
func newHandshakeLog(log *slog.Logger, now func() time.Time) *stdlog.Logger {
	return stdlog.New(&handshakeWriter{log: log, now: now}, "", 0)
}

type handshakeWriter struct {
	log        *slog.Logger
	now        func() time.Time
	mu         sync.Mutex
	last       time.Time
	suppressed int
}

func (h *handshakeWriter) Write(p []byte) (int, error) {
	msg := strings.TrimSpace(string(p))
	if !strings.Contains(msg, "TLS handshake error") {
		h.log.Error(msg)
		return len(p), nil
	}
	now := h.now()
	h.mu.Lock()
	if !h.last.IsZero() && now.Sub(h.last) < handshakeLogEvery {
		h.suppressed++
		h.mu.Unlock()
		return len(p), nil
	}
	held := h.suppressed
	h.last, h.suppressed = now, 0
	h.mu.Unlock()
	if held > 0 {
		h.log.Info(msg, "suppressed", held)
	} else {
		h.log.Info(msg)
	}
	return len(p), nil
}
