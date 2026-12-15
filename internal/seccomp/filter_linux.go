//go:build !cgo && (amd64 || arm64)

package seccomp

import (
	"fmt"
	"maps"
	"runtime"
	"slices"
	"unsafe"

	"golang.org/x/sys/unix"
)

const Supported = true

// seccomp_data starts with nr, arch, instruction_pointer and six uint64
// arguments. Both ABIs are little-endian. Compare the low word for int
// arguments and check the high word too for unsigned long mapping flags.
const (
	nrOffset   = 0
	archOffset = 4
	argsOffset = 16
	load       = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
	jeq        = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
	andK       = unix.BPF_ALU | unix.BPF_AND | unix.BPF_K
	ret        = unix.BPF_RET | unix.BPF_K
	deny       = unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)
)

func (m rules) compile() ([]unix.SockFilter, error) {
	// Exact syscall comparisons also reject x32 and its legacy numbers.
	code := []unix.SockFilter{
		{Code: load, K: archOffset},
		{Code: jeq, K: auditArch, Jt: 1},
		{Code: ret, K: deny},
		{Code: load, K: nrOffset},
	}
	numbers := slices.Sorted(maps.Keys(m))
	// Unconditional calls share the loaded syscall number. Handle them
	// first so the hot read/write path skips all argument decoding.
	for _, nr := range numbers {
		for _, checks := range m[nr] {
			if len(checks) != 0 {
				continue
			}
			if len(m[nr]) != 1 {
				return nil, fmt.Errorf("seccomp: unconditional rule shadows constraints for %d", nr)
			}
			code = append(code, unix.SockFilter{Code: jeq, K: nr, Jf: 1}, unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_ALLOW})
		}
	}
	for _, nr := range numbers {
		for _, checks := range m[nr] {
			if len(checks) == 0 {
				continue
			}
			start := len(code)
			code = append(code, unix.SockFilter{Code: jeq, K: nr})
			for _, c := range checks {
				if c.word >= 12 || c.mask == 0 || c.value&^c.mask != 0 {
					return nil, fmt.Errorf("seccomp: invalid comparison for %d", nr)
				}
				code = append(code, unix.SockFilter{Code: load, K: argsOffset + 4*c.word})
				if c.mask != ^uint32(0) {
					code = append(code, unix.SockFilter{Code: andK, K: c.mask})
				}
				code = append(code, unix.SockFilter{Code: jeq, K: c.value})
			}
			code = append(code, unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_ALLOW})
			// Any mismatch skips this alternative and reloads nr.
			if len(code)-start-1 > 255 {
				return nil, fmt.Errorf("seccomp: branch too long for %d", nr)
			}
			for i := start; i < len(code); i++ {
				if code[i].Code == jeq {
					code[i].Jf = uint8(len(code) - i - 1)
				}
			}
			code = append(code, unix.SockFilter{Code: load, K: nrOffset})
		}
	}
	code = append(code, unix.SockFilter{Code: ret, K: deny})
	if len(numbers) == 0 || len(code) > unix.BPF_MAXINSNS {
		return nil, fmt.Errorf("seccomp: invalid program size")
	}
	return code, nil
}

// Apply installs one complete program. A per-thread fallback would leave
// other goroutines unconfined. TSYNC propagates no_new_privs on success.
func (p Profile) Apply() error {
	code, err := p.rules().compile()
	if err != nil {
		return err
	}
	prog := unix.SockFprog{Len: uint16(len(code)), Filter: &code[0]}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("set no_new_privs: %w", err)
	}
	r, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&prog)))
	runtime.KeepAlive(code)
	if err := installResult(r, errno); err != nil {
		return err
	}
	// An inherited filter can suppress seccomp(2) and return zero.
	// Repeat the harmless prctl that just succeeded. Our allowlist
	// denies it, so this also checks that enforcement actually began.
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != unix.EPERM {
		return fmt.Errorf("seccomp verification: expected EPERM, got %v", err)
	}
	return nil
}

func installResult(result uintptr, errno unix.Errno) error {
	if errno != 0 {
		return fmt.Errorf("install seccomp filter: %w", errno)
	}
	// TSYNC can return the conflicting thread's ID with errno == 0.
	if result != 0 {
		return fmt.Errorf("seccomp thread synchronization failed on tid %d", result)
	}
	return nil
}
