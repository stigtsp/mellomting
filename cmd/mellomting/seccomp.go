package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"mellomting/internal/sandbox"
	"mellomting/internal/seccomp"
)

const seccompProbeArg = "--internal-seccomp-probe"

// An inherited filter may kill the caller of seccomp(2) without returning
// an error. Probe in a disposable child before opening startup secrets.
// The daemon still has to synchronize its own threads after Landlock.
func probeSeccomp() error {
	if !seccomp.Supported {
		return errors.New("requires a CGO_ENABLED=0 Linux amd64 or arm64 build")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/proc/self/exe", seccompProbeArg)
	cmd.Env = []string{}
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("seccomp probe: %w", err)
	}
	if string(out) != "ok\n" {
		return errors.New("seccomp probe did not complete")
	}
	return nil
}

func runSeccompProbe() {
	if err := (seccomp.Profile{}).Apply(); err != nil {
		os.Exit(1)
	}
	fmt.Println("ok")
	os.Exit(0)
}

// A successful probe claims no coverage for the parent. Only Apply can
// establish that its current thread group shares one filter tree.
func prepareSeccomp(mode string, log *slog.Logger) (string, error) {
	if runtime.GOOS != "linux" || mode == sandbox.ModeDisabled {
		return mode, nil
	}
	if seccomp.Supported && strings.Contains(procStatus(), "\nSeccomp:\t0\n") {
		return mode, nil
	}
	if err := probeSeccomp(); err != nil {
		if mode != sandbox.ModeBestEffort {
			return mode, fmt.Errorf("security.seccomp.mode: %s; cannot be enforced: %w", mode, err)
		}
		log.Warn("running without in-process seccomp", "reason", err.Error())
		return sandbox.ModeDisabled, nil
	}
	return mode, nil
}
