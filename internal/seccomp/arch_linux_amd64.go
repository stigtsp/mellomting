//go:build !cgo

package seccomp

import "golang.org/x/sys/unix"

const auditArch = unix.AUDIT_ARCH_X86_64

// runtime.clone adds CLONE_SETTLS in sys_linux_amd64.s for Go threads.
const cloneFlags = threadFlags | unix.CLONE_SETTLS

const kernelLargeFile = 0x8000
