package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"mellomting/internal/backend"
	"mellomting/internal/config"
	"mellomting/internal/connector"
	"mellomting/internal/securefile"
	"mellomting/internal/systemd"
	"mellomting/internal/version"
)

// attachOptions reads what the attach section names (the keys, the edge
// CA and the system trust store) before the sandbox, and returns one
// connector.Options per server (PLAN §104). The trust store is preloaded for
// the reason buildDaemon preloads it: crypto/x509 would otherwise read it
// on the first handshake, after confinement.
func attachOptions(a *config.Attach, log *slog.Logger) ([]connector.Options, error) {
	key, err := readSecret(a.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("attach.key_file: %w", err)
	}
	return attachOptionsWithKey(a, key, log)
}

// attachOptionsWithKey is attachOptions with the connector key in hand.
func attachOptionsWithKey(a *config.Attach, key string, log *slog.Logger) ([]connector.Options, error) {
	edge, err := config.ParseEdgeURL(a.Edge)
	if err != nil {
		return nil, fmt.Errorf("attach.edge: %w", err)
	}
	var backendKey string
	if a.BackendKeyFile != "" {
		if backendKey, err = readSecret(a.BackendKeyFile); err != nil {
			return nil, fmt.Errorf("attach.backend_key_file: %w", err)
		}
	}
	system, err := x509.SystemCertPool()
	if err != nil {
		return nil, fmt.Errorf("load system trust store: %w", err)
	}
	roots := system
	if a.CAFile != "" {
		if roots, err = readCAFile(a.CAFile); err != nil {
			return nil, fmt.Errorf("attach.ca_file: %w", err)
		}
	}
	opts := make([]connector.Options, 0, len(a.Servers))
	for _, s := range a.Servers {
		u, err := backend.ParseBaseURL(s)
		if err != nil {
			return nil, fmt.Errorf("attach.backends: %w", err)
		}
		opts = append(opts, connector.Options{
			Edge:           edge,
			Key:            key,
			Backend:        u,
			BackendKey:     backendKey,
			RootCAs:        roots,
			BackendRootCAs: system,
			UserAgent:      "mellomting-connector/" + version.String(),
			Metrics:        a.MetricsEnabled(),
			MaxConcurrency: a.MaxConcurrency,
			Log:            log.With("component", "connector", "backend", u.Redacted()),
		})
	}
	return opts, nil
}

// instanceFile holds this machine's connector seed in the state directory.
// It keeps the feature's former name, so an upgraded connector keeps its
// seed, and with it its sessions.
const instanceFile = "agent-instance"

// setInstances gives each server's connector its instance ID: a hash of a
// random seed kept in the state directory and the server's URL, so it
// survives restarts and differs between two machines that run the same
// key against the same local URL. Without a seed the connectors send none and
// the edge ranks them by attachment, which a reattach changes.
func setInstances(opts []connector.Options, system bool, getenv func(string) string, log *slog.Logger) {
	seed := setInstanceIDs(opts, system, getenv, log)
	if host := hostID(machineIDPaths, bootIDPath, seed); host != "" {
		for i := range opts {
			opts[i].Host = host
		}
	}
}

// machineIDPaths are where Linux keeps the machine ID: systemd's, and
// D-Bus's on systems without it.
var machineIDPaths = []string{"/etc/machine-id", "/var/lib/dbus/machine-id"}

// bootIDPath is the running kernel's random ID, new at each boot.
const bootIDPath = "/proc/sys/kernel/random/boot_id"

// hostID is this machine's identity for the edge: a hash of its machine
// ID, so the raw ID (which other programs use) never leaves it, as
// sd_id128_get_machine_app_specific does. The boot ID goes in too:
// machines cloned from one image can share a machine ID, and top would
// show them as one host with one machine's GPUs. Without a machine ID
// (macOS) the seed stands in: one machine, unless a system and a user
// connector both run.
func hostID(paths []string, bootPath, seed string) string {
	src := ""
	for _, p := range paths {
		if b, err := os.ReadFile(p); err == nil {
			if id := strings.TrimSpace(string(b)); len(id) >= 16 && len(id) <= 64 {
				src = "machine-id\x00" + id
				if boot, err := os.ReadFile(bootPath); err == nil {
					src += "\x00" + strings.TrimSpace(string(boot))
				}
				break
			}
		}
	}
	if src == "" && seed != "" {
		src = "seed\x00" + seed
	}
	if src == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("mellomting host\x00" + src))
	return hex.EncodeToString(sum[:16])
}

// setInstanceIDs sets each server's instance ID and returns the seed,
// or "" without one.
func setInstanceIDs(opts []connector.Options, system bool, getenv func(string) string, log *slog.Logger) string {
	dir := systemd.StateDir
	if !system {
		var err error
		if dir, err = userStateDir(getenv); err != nil {
			log.Warn("connector instance unavailable; sessions move on reattach", "error", err.Error())
			return ""
		}
	}
	seed, err := instanceSeed(filepath.Join(dir, instanceFile))
	if err != nil {
		log.Warn("connector instance unavailable; sessions move on reattach", "path", filepath.Join(dir, instanceFile), "error", err.Error())
		return ""
	}
	for i := range opts {
		sum := sha256.Sum256([]byte(seed + "\x00" + opts[i].Backend.String()))
		opts[i].Instance = hex.EncodeToString(sum[:16])
	}
	return seed
}

// instanceSeed reads the seed at path, creating it on first use.
func instanceSeed(path string) (string, error) {
	data, err := securefile.Read(path, 256)
	if err == nil {
		if s := strings.TrimSpace(string(data)); len(s) >= 32 {
			return s, nil
		}
		return "", errors.New("seed file is too short")
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	seed := hex.EncodeToString(b)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return instanceSeed(path) // another connector wrote it first
	}
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(seed + "\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return seed, err
}

func readCAFile(path string) (*x509.CertPool, error) {
	pem, err := securefile.ReadPublic(path, 1<<20)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("no certificates found")
	}
	return pool, nil
}

// readSecret reads a one-line secret from a file that only its owner, and
// at most its group, can read.
func readSecret(path string) (string, error) {
	data, err := securefile.Read(path, 4096)
	if err != nil {
		return "", err
	}
	s := strings.TrimSpace(string(data))
	if s == "" {
		return "", errors.New("file is empty")
	}
	return s, nil
}

// attachments runs one connector per server until stopped.
type attachments struct {
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func startAttachments(opts []connector.Options, log *slog.Logger) *attachments {
	ctx, cancel := context.WithCancel(context.Background())
	a := &attachments{cancel: cancel}
	for _, o := range opts {
		a.wg.Go(func() { connector.Run(ctx, o) })
	}
	log.Info("attaching", "edge", opts[0].Edge.Redacted(), "servers", len(opts))
	return a
}

// stop begins draining every attachment and returns a channel closed
// once all have detached. The caller bounds the wait: each attachment
// lets in-flight streams finish, which the shutdown grace period cuts
// short by exiting.
func (a *attachments) stop() <-chan struct{} {
	a.cancel()
	done := make(chan struct{})
	go func() { a.wg.Wait(); close(done) }()
	return done
}
