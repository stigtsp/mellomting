package main

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// dropCapabilities empties the permitted, effective, inheritable and
// ambient sets of every thread once the privileged binds are done, so the
// confined process holds no capability whatever the Landlock mode or ABI.
// The bounding set is left to systemd.
//
// capset acts on the calling thread only, and Go may run later code on any
// thread, so both calls go through AllThreadsSyscall, which the runtime
// refuses (ENOTSUP) when cgo is linked.
func dropCapabilities() error {
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var data [2]unix.CapUserData // version 3 takes two words per set
	_, _, errno := syscall.AllThreadsSyscall(unix.SYS_CAPSET,
		uintptr(unsafe.Pointer(&hdr)), uintptr(unsafe.Pointer(&data[0])), 0)
	if errno != 0 {
		return capsError("capset", errno)
	}
	// Emptying permitted and inheritable already empties the ambient set:
	// the kernel intersects it with both on every capset, so the order of
	// the two calls does not matter. The explicit clear states the intent
	// and does not rest on that rule.
	_, _, errno = syscall.AllThreadsSyscall6(unix.SYS_PRCTL,
		unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_CLEAR_ALL, 0, 0, 0, 0)
	if errno != 0 {
		return capsError("clear ambient capabilities", errno)
	}
	return nil
}

func capsError(op string, errno syscall.Errno) error {
	if errno == syscall.ENOTSUP {
		return fmt.Errorf("drop capabilities: %s: cannot change every thread with cgo linked; build with CGO_ENABLED=0", op)
	}
	return fmt.Errorf("drop capabilities: %s: %w", op, errno)
}

// capsPlatform is whether this platform has capabilities to drop.
const capsPlatform = true

// procStatus is /proc/self/status, empty when unreadable.
func procStatus() string {
	b, _ := os.ReadFile("/proc/self/status")
	return string(b)
}
