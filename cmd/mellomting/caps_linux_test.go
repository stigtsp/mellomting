package main

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Dropping capabilities is irreversible for the process, so the drop runs
// in a re-executed copy of the test binary: a test process running as root
// must not lose its own privileges halfway through the suite.
const capsChildEnv = "MELLOMTING_CAPS_CHILD"

// capFields are the per-thread sets the drop must leave empty. The
// bounding set is systemd's to control and is deliberately not checked.
var capFields = []string{"CapInh", "CapPrm", "CapEff", "CapAmb"}

// The child starts this many goroutines pinned to their own OS threads
// before dropping, so a drop that only reached the calling thread shows.
const capsLockedThreads = 4

// TestDropCapabilitiesClearsAllThreads needs a process that starts with a
// capability, which CI provides by running the test binary under a wrapper
// that grants CAP_NET_BIND_SERVICE in the ambient set.
func TestDropCapabilitiesClearsAllThreads(t *testing.T) {
	if os.Getenv(capsChildEnv) != "" {
		capsChild()
		return
	}
	if os.Getenv("MELLOMTING_CAPS_TEST") != "1" {
		t.Skip("set MELLOMTING_CAPS_TEST=1 and run with a capability (CI does this)")
	}
	if cgoEnabled {
		t.Fatal("capability drop needs a CGO_ENABLED=0 build")
	}
	runCapsChild(t, "TestDropCapabilitiesClearsAllThreads", "require-caps")
}

// TestDropCapabilitiesUnprivileged checks the drop is accepted from a
// process that holds nothing: lowering sets needs no privilege, so serve
// must not fail where no capability was granted.
func TestDropCapabilitiesUnprivileged(t *testing.T) {
	if os.Getenv(capsChildEnv) != "" {
		capsChild()
		return
	}
	runCapsChild(t, "TestDropCapabilitiesUnprivileged", "any")
}

func runCapsChild(t *testing.T, test, mode string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+test+"$", "-test.count=1")
	cmd.Env = append(os.Environ(), capsChildEnv+"="+mode)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "caps-child-ok") {
		t.Fatalf("child did not report success:\n%s", out)
	}
}

// capsChild runs in the re-executed process and exits; it never returns
// to the test framework, whose result would otherwise mask its own.
func capsChild() {
	fail := func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, format+"\n", args...)
		os.Exit(1)
	}

	release := make(chan struct{})
	started := make(chan struct{})
	for range capsLockedThreads {
		go func() {
			runtime.LockOSThread()
			started <- struct{}{}
			<-release
		}()
	}
	for range capsLockedThreads {
		<-started
	}

	before, err := threadCaps()
	if err != nil {
		fail("read caps before drop: %v", err)
	}
	if len(before) < capsLockedThreads+1 {
		fail("only %d threads, want at least %d", len(before), capsLockedThreads+1)
	}
	if os.Getenv(capsChildEnv) == "require-caps" {
		held := false
		for _, sets := range before {
			for _, f := range capFields {
				if !isZeroCapSet(sets[f]) {
					held = true
				}
			}
		}
		if !held {
			fail("child started with no capabilities; run it under a capability-granting wrapper")
		}
	}

	if err := dropCapabilities(); err != nil {
		// A cgo build may be refused, but only with an error that says
		// how to build instead.
		if cgoEnabled && strings.Contains(err.Error(), "CGO_ENABLED=0") {
			fmt.Println("caps-child-ok")
			os.Exit(0)
		}
		fail("dropCapabilities: %v", err)
	}

	after, err := threadCaps()
	if err != nil {
		fail("read caps after drop: %v", err)
	}
	for task, sets := range after {
		for _, f := range capFields {
			if !isZeroCapSet(sets[f]) {
				fail("task %s: %s = %q after drop, want all zero", task, f, sets[f])
			}
		}
	}
	fmt.Println("caps-child-ok")
	os.Exit(0)
}

func isZeroCapSet(hex string) bool {
	return hex == "0000000000000000"
}

// threadCaps returns the capability fields of every thread in the process,
// keyed by task id.
func threadCaps() (map[string]map[string]string, error) {
	tasks, err := filepath.Glob("/proc/self/task/*/status")
	if err != nil {
		return nil, err
	}
	out := make(map[string]map[string]string, len(tasks))
	for _, path := range tasks {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		sets := make(map[string]string, len(capFields))
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			name, val, ok := strings.Cut(sc.Text(), ":")
			if !ok {
				continue
			}
			for _, field := range capFields {
				if name == field {
					sets[field] = strings.TrimSpace(val)
				}
			}
		}
		err = sc.Err()
		f.Close()
		if err != nil {
			return nil, err
		}
		for _, field := range capFields {
			if _, ok := sets[field]; !ok {
				return nil, fmt.Errorf("%s: no %s line", path, field)
			}
		}
		out[filepath.Base(filepath.Dir(path))] = sets
	}
	return out, nil
}
