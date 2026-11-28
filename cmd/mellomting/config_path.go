package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"mellomting/internal/config"
)

// ResolveConfigPath implements the D1 configuration lookup used by every
// config-dependent CLI command: an explicit --config PATH when supplied
// (never falling back, even when the named path does not exist), and
// otherwise /etc/mellomting/config.yaml.
//
// The working directory is never consulted: these commands run as root, so
// an implicit ./config.yaml would let whoever can write the directory pick
// the auth files, backends, and sandbox mode. Name it to use it.
func ResolveConfigPath(explicit string) string {
	if explicit != "" {
		return explicit
	}
	return config.DefaultConfigPath
}

// userConfigDir is the per-user configuration directory, by the XDG base
// directory rules: $XDG_CONFIG_HOME/mellomting, else
// $HOME/.config/mellomting. It is consulted only by commands that write
// a configuration (init --user), which record the absolute result; the
// daemon itself never reads the environment to find its files, so what
// it loads does not depend on how it was started. ~/.config rather than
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

// userInitPaths are where init --user writes the configuration and the
// admin socket it names. A socket path too long to bind is refused here,
// rather than by serve at every start.
func userInitPaths(getenv func(string) string) (configPath, adminSocket string, err error) {
	cfgDir, err := userConfigDir(getenv)
	if err != nil {
		return "", "", err
	}
	stateDir, err := userStateDir(getenv)
	if err != nil {
		return "", "", err
	}
	adminSocket = filepath.Join(stateDir, "admin.sock")
	if len(adminSocket) > maxSocketPath {
		return "", "", fmt.Errorf("admin socket %s is longer than the %d bytes a Unix socket path allows; set XDG_STATE_HOME to a shorter directory", adminSocket, maxSocketPath)
	}
	return filepath.Join(cfgDir, "config.yaml"), adminSocket, nil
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
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	st := fi.Sys().(*syscall.Stat_t)
	if int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("%s must be owned by the effective user", dir)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s must not be group- or world-writable", dir)
	}
	if int(st.Gid) != os.Getegid() {
		if err := os.Lchown(dir, -1, os.Getegid()); err != nil {
			return fmt.Errorf("give %s the caller's group: %w", dir, err)
		}
	}
	return nil
}
