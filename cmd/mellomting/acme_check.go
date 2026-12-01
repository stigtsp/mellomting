package main

import (
	"path/filepath"
	"strings"

	"mellomting/internal/config"
)

// acmeStateDir is the only writable state the systemd unit grants (its
// ReadWritePaths and StateDirectory).
const acmeStateDir = "/var/lib/mellomting"

// acmeFindings reports what `config check` should say about tls.acme
// beyond validity. cgo is acmeRefusedForCgo, as in serve: on Linux serve
// drops CAP_NET_BIND_SERVICE with syscall.AllThreadsSyscall, which cgo
// refuses, so serve would refuse to start. A storage_dir outside the state directory of a system install
// is a warning, not an error, because only the unit (not this process)
// makes that path read-only.
func acmeFindings(cfg *config.Config, system, cgo bool) (warns, errs []string) {
	a := cfg.Server.TLS.ACME
	if !config.ACMEConfigured(cfg.Server.TLS) {
		return nil, nil
	}
	if cgo {
		errs = append(errs, "server.tls.acme needs a build without cgo (CGO_ENABLED=0): serve cannot drop its port-binding capability on a cgo build and will refuse to start")
	}
	if system && a.StorageDir != "" {
		rel, err := filepath.Rel(acmeStateDir, filepath.Clean(a.StorageDir))
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			warns = append(warns, "server.tls.acme.storage_dir "+a.StorageDir+" is outside "+acmeStateDir+", which the systemd unit's ProtectSystem=strict leaves read-only; certificates cannot be stored there unless the unit's ReadWritePaths includes it")
		}
	}
	return warns, errs
}
