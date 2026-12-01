package main

import (
	"errors"
	"io/fs"
	"path/filepath"
	"strings"

	"mellomting/internal/config"
	"mellomting/internal/systemd"
)

// acmeCgoRefusal is why serve and config check refuse tls.acme on a cgo
// build for Linux.
const acmeCgoRefusal = "server.tls.acme needs a build without cgo (CGO_ENABLED=0): a cgo build cannot drop the port-binding capability from every thread"

// acmeFindings reports what `config check` should say about tls.acme
// beyond validity. cgo is acmeRefusedForCgo, as in serve: on Linux serve
// drops CAP_NET_BIND_SERVICE with syscall.AllThreadsSyscall, which cgo
// refuses, so serve would refuse to start. A storage_dir outside the state
// directory of a system install is a warning, not an error: the unit's
// ReadWritePaths is the only writable state it grants, and only the unit
// (not this process) makes other paths read-only. The default storage_dir,
// which serve fills in, is checked for overlap as serve checks it, on the
// file system as well where it already exists.
func acmeFindings(cfg *config.Config, configPath string, system, cgo bool, getenv func(string) string) (warns, errs []string) {
	a := cfg.Server.TLS.ACME
	if !config.ACMEConfigured(cfg.Server.TLS) {
		return nil, nil
	}
	if cgo {
		errs = append(errs, acmeCgoRefusal)
	}
	effective := cfg
	if a.StorageDir == "" {
		if dir, err := defaultACMEStorage(system, getenv); err != nil {
			errs = append(errs, err.Error())
			effective = nil
		} else {
			withDefault, ac := *cfg, *a
			ac.StorageDir = dir
			withDefault.Server.TLS.ACME = &ac
			errs = append(errs, config.ACMEStorageConflicts(&withDefault)...)
			effective = &withDefault
		}
	}
	if effective != nil {
		// A group member checking a system install cannot walk the daemon
		// user's 0700 storage_dir. That is not a fault in the
		// configuration, and serve repeats the check as the daemon user,
		// fail-closed.
		for _, err := range acmeStorageOverlaps(effective, configPath) {
			if errors.Is(err, fs.ErrPermission) {
				warns = append(warns, err.Error()+"; not checked here, serve repeats the check as the daemon user")
			} else {
				errs = append(errs, err.Error())
			}
		}
	}
	if system && a.StorageDir != "" {
		rel, err := filepath.Rel(systemd.StateDir, filepath.Clean(a.StorageDir))
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			warns = append(warns, "server.tls.acme.storage_dir "+a.StorageDir+" is outside "+systemd.StateDir+", which the systemd unit's ProtectSystem=strict leaves read-only; certificates cannot be stored there unless the unit's ReadWritePaths includes it")
		}
	}
	return warns, errs
}
