package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"mellomting/internal/config"
)

// Where a configuration came from, for messages and the serve log.
const (
	originFlag   = "--config"
	originSystem = "system"
	originUser   = "user"
)

// errNoConfig marks a resolver error that found no configuration at all,
// as opposed to one it found and refused.
var errNoConfig = errors.New("no configuration")

// actsAsRoot reports a caller that must not take paths from its
// environment: root, and a setuid binary, whose environment belongs to
// whoever ran it.
func actsAsRoot(uid, euid int) bool { return euid == 0 || uid != euid }

// systemConfigPath is the system configuration; a variable so tests need
// not depend on the host's /etc.
var systemConfigPath = config.DefaultConfigPath

// isSystemConfig reports a system install: the system configuration found
// by inference, or named by --config (as the systemd unit does).
func isSystemConfig(origin, resolved string) bool {
	return origin == originSystem || resolved == systemConfigPath
}

func loadCommandConfig(explicit string) (*config.Config, error) {
	path, _, err := ResolveConfigPath(explicit)
	if err != nil {
		return nil, err
	}
	return config.Load(path)
}

// ResolveConfigPath finds the configuration a command reads (D1). An
// explicit --config PATH always wins and never falls back, even when it
// does not exist. Otherwise root reads the system configuration only,
// and never consults HOME or XDG_*, which under sudo may still be the
// invoking user's. Anyone else gets the configuration that exists of the
// system one and their own, and is refused when both do: preferring
// either would let leftovers from an experiment decide which key store a
// key lands in, or whose traffic top shows.
//
// A service manager always passes --config (the systemd unit, the
// LaunchAgent), so what a managed daemon loads never depends on its
// environment; inference is for a person at a shell. The working
// directory is never consulted: an implicit ./config.yaml would let
// whoever can write the directory pick the auth files and backends.
func ResolveConfigPath(explicit string) (path, origin string, err error) {
	return resolveConfigPath(explicit, os.Getuid(), os.Geteuid(), os.Getenv)
}

func resolveConfigPath(explicit string, uid, euid int, getenv func(string) string) (string, string, error) {
	if explicit != "" {
		if strings.HasPrefix(explicit, "~") {
			return "", "", fmt.Errorf("%s: the shell did not expand ~; use $HOME or the full path", explicit)
		}
		return explicit, originFlag, nil
	}
	system := systemConfigPath
	if actsAsRoot(uid, euid) {
		if !present(system) {
			return "", "", fmt.Errorf("%w at %s; as root that is the only one read (run without sudo for your own)", errNoConfig, system)
		}
		return system, originSystem, nil
	}
	dir, err := userConfigDir(getenv)
	if err != nil {
		if present(system) {
			return system, originSystem, nil
		}
		return "", "", fmt.Errorf("%w at %s, and no per-user one: %v", errNoConfig, system, err)
	}
	user := filepath.Join(dir, "config.yaml")
	// Unlike the system path, a per-user one counts only when it can be
	// seen: a HOME the caller cannot traverse (sudo -u with HOME kept)
	// holds no configuration of theirs.
	_, ownErr := os.Lstat(user)
	switch sys, own := present(system), ownErr == nil; {
	case sys && own:
		return "", "", fmt.Errorf("two configurations, %s and %s; pass --config-dir, or remove the one you do not use", system, user)
	case own:
		if err := checkUserConfig(user); err != nil {
			return "", "", err
		}
		return user, originUser, nil
	case sys:
		return system, originSystem, nil
	default:
		return "", "", fmt.Errorf("%w at %s or %s; create one with mellomting init", errNoConfig, user, system)
	}
}

// configFlagFor is the flag a printed command needs to reach path: the
// directory for a config.yaml, else the file.
func configFlagFor(path string) string {
	if filepath.Base(path) == "config.yaml" {
		return " --config-dir " + filepath.Dir(path)
	}
	return " --config " + path
}

// present reports whether anything is at path. Only "does not exist"
// counts as absent: an unreadable /etc/mellomting is still the system
// install, never a reason to fall through to another configuration.
func present(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, os.ErrNotExist)
}

// checkUserConfig refuses a per-user configuration someone else could
// have put there or could change: its directory and the file must be
// real (no symlinks), owned by the caller, and writable by no one else.
// A planted XDG_CONFIG_HOME then cannot steer a command to another
// user's choice of key store or backends. The file is loaded by name
// afterwards, so whoever can write a parent of the directory could swap
// it in between; that is someone who already controls the caller's
// environment or home.
func checkUserConfig(path string) error {
	if err := checkPrivate(filepath.Dir(path), true); err != nil {
		return err
	}
	return checkPrivate(path, false)
}

func checkPrivate(path string, dir bool) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	switch {
	case dir && !fi.IsDir():
		return fmt.Errorf("%s is not a directory", path)
	case !dir && !fi.Mode().IsRegular():
		return fmt.Errorf("%s is not a regular file", path)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("%s must be owned by the effective user", path)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s must not be group- or world-writable", path)
	}
	return nil
}

// userConfigDir is the per-user configuration directory, by the XDG base
// directory rules: $XDG_CONFIG_HOME/mellomting, else
// $HOME/.config/mellomting. Root never consults it. ~/.config rather than
// os.UserConfigDir on macOS: Application Support puts a space in every
// command line and eats into the 104 bytes darwin allows a socket path.
func userConfigDir(getenv func(string) string) (string, error) {
	return xdgDir(getenv, "XDG_CONFIG_HOME", ".config")
}

// userStateDir is the per-user state directory, $XDG_STATE_HOME/mellomting
// else $HOME/.local/state/mellomting: what the daemon makes rather than
// what the operator writes, such as the admin socket.
func userStateDir(getenv func(string) string) (string, error) {
	return xdgDir(getenv, "XDG_STATE_HOME", filepath.Join(".local", "state"))
}

func xdgDir(getenv func(string) string, env, fallback string) (string, error) {
	// The spec says a relative value is invalid and to be ignored.
	if x := getenv(env); filepath.IsAbs(x) {
		return filepath.Join(x, "mellomting"), nil
	}
	home := getenv("HOME")
	if !filepath.IsAbs(home) {
		return "", errors.New("HOME is not set to an absolute path")
	}
	return filepath.Join(home, fallback, "mellomting"), nil
}

// maxSocketPath is the longest Unix socket path every supported platform
// binds: sun_path holds 104 bytes on darwin (108 on Linux), terminator
// included.
const maxSocketPath = 103

// userInitPaths are where init writes for someone who is not root: the
// configuration, and the admin socket a proxy's configuration names.
func userInitPaths(getenv func(string) string) (configPath, adminSocket string, err error) {
	cfgDir, err := userConfigDir(getenv)
	if err != nil {
		return "", "", err
	}
	stateDir, err := userStateDir(getenv)
	if err != nil {
		return "", "", err
	}
	return filepath.Join(cfgDir, "config.yaml"), filepath.Join(stateDir, "admin.sock"), nil
}

// checkSocketPath refuses a socket path too long to bind, so init
// reports it rather than serve at every start.
func checkSocketPath(p string) error {
	if len(p) > maxSocketPath {
		return fmt.Errorf("admin socket %s is longer than the %d bytes a Unix socket path allows; set XDG_STATE_HOME to a shorter directory", p, maxSocketPath)
	}
	return nil
}

// ensurePrivateDir creates a per-user directory at 0700 and checks one
// that exists: a real directory, owned by the caller, writable by no one
// else. The group is set to the caller's own because
// commitFiles reads a foreign directory group as a service group and
// widens the secrets to 0640 for it; a per-user directory has none.
func ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if err := checkPrivate(dir, true); err != nil {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if st := fi.Sys().(*syscall.Stat_t); int(st.Gid) != os.Getegid() {
		if err := os.Lchown(dir, -1, os.Getegid()); err != nil {
			return fmt.Errorf("give %s the caller's group: %w", dir, err)
		}
	}
	return nil
}
