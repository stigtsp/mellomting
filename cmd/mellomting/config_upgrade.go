package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"gopkg.in/yaml.v3"

	"mellomting/internal/config"
	"mellomting/internal/securefile"
)

// Lock the directory rather than the inode the atomic replacement retires.
// Concurrent upgrades then read the preceding writer's result.
func upgradeConfig(path string, dryRun bool, out io.Writer) error {
	if !dryRun {
		dir, err := os.Open(filepath.Dir(path))
		if err != nil {
			return err
		}
		defer dir.Close()
		if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX); err != nil {
			return err
		}
	}
	original, err := os.Lstat(path)
	if err != nil {
		return err
	}
	data, err := securefile.ReadPublic(path, config.MaxFileBytes)
	if err != nil {
		return err
	}
	if _, err := config.ParseAt(data, path); err != nil {
		return err
	}
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return err
	}
	paths, err := config.RewriteDeprecatedKeys(&root)
	if err != nil {
		return err
	}
	if len(paths) > 0 {
		var buf bytes.Buffer
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(2)
		if err := enc.Encode(&root); err != nil {
			return err
		}
		if err := enc.Close(); err != nil {
			return err
		}
		if buf.Len() > config.MaxFileBytes {
			return fmt.Errorf("upgraded configuration exceeds %d bytes", config.MaxFileBytes)
		}
		data = buf.Bytes()
		if _, err := config.ParseAt(data, path); err != nil {
			return fmt.Errorf("validate upgraded configuration: %w", err)
		}
	}
	if dryRun {
		_, err = out.Write(data)
		return err
	}
	if len(paths) == 0 {
		_, err = fmt.Fprintf(out, "%s is already current.\n", path)
		return err
	}
	if err := securefile.ReplaceExisting(path, original, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	}); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "Upgraded %s.\n", path)
	return err
}
