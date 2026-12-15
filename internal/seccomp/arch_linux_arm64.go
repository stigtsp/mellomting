//go:build !cgo

package seccomp

import "golang.org/x/sys/unix"

const auditArch = unix.AUDIT_ARCH_AARCH64

const cloneFlags = threadFlags

const kernelLargeFile = 0x20000
