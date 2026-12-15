//go:build !cgo

package seccomp

import "golang.org/x/sys/unix"

const auditArch = unix.AUDIT_ARCH_X86_64

func nativeRules(m rules) {
	// runtime.settls on new Go threads.
	const archSetFS = 0x1002
	m.allow(unix.SYS_ARCH_PRCTL, eq(0, archSetFS))
}
