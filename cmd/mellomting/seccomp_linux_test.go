//go:build !cgo && (amd64 || arm64)

package main

import (
	"bytes"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"

	"mellomting/internal/sandbox"
)

// An inherited filter can allow installation, refuse it with EPERM, or
// suppress the syscall with an apparent success. Isolate each case.
func TestSeccompPreflight(t *testing.T) {
	const key = "MELLOMTING_TEST_OUTER_SECCOMP"
	outer := os.Getenv(key)
	if outer == "" {
		for _, mode := range []string{"allow", "deny", "suppress"} {
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSeccompPreflight$", "-test.timeout=20s")
			cmd.Env = append(os.Environ(), key+"="+mode)
			out, err := cmd.CombinedOutput()
			if err != nil || !bytes.Contains(out, []byte("PASS")) {
				t.Fatalf("%s: %v: %s", mode, err, out)
			}
		}
		return
	}
	action := uint32(unix.SECCOMP_RET_ALLOW)
	if outer == "suppress" {
		action = unix.SECCOMP_RET_ERRNO
	} else if outer == "deny" {
		action = unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)
	}
	code := []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: unix.SYS_SECCOMP, Jf: 1},
		{Code: unix.BPF_RET | unix.BPF_K, K: action},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
	}
	prog := unix.SockFprog{Len: uint16(len(code)), Filter: &code[0]}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	r, _, e := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&prog)))
	runtime.KeepAlive(code)
	if r != 0 || e != 0 {
		t.Fatalf("outer filter %d %v", r, e)
	}
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	if _, err := prepareSeccomp(sandbox.ModeRequired, log); (err != nil) != (outer != "allow") {
		t.Fatalf("required: %v", err)
	}
	mode, err := prepareSeccomp(sandbox.ModeBestEffort, log)
	if err != nil || (mode == sandbox.ModeDisabled) != (outer != "allow") || strings.Contains(buf.String(), "WARN") != (outer != "allow") {
		t.Fatalf("best effort: %q %v %s", mode, err, &buf)
	}

	if outer == "allow" {
		return
	}
	path := t.TempDir() + "/config.yaml"
	if err := os.WriteFile(path, []byte(`version: 1
security:
  landlock: {mode: disabled}
  seccomp: {mode: required}
attach:
  edge: https://edge.example.org
  key_file: /etc/mellomting/connector.key
  backends: ["http://127.0.0.1:8000"]
`), 0600); err != nil {
		t.Fatal(err)
	}
	codeResult, out, _ := captureOutput(t, func() int { return sandboxCmd([]string{"check", "--config", path}) })
	if codeResult != 1 || !strings.Contains(out, "not enforced (mode disabled)") || !strings.Contains(out, "seccomp:") {
		t.Fatalf("sandbox check exit=%d: %s", codeResult, out)
	}
}
