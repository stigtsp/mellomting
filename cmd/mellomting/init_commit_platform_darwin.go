package main

import (
	"errors"

	"golang.org/x/sys/unix"
)

// durableSync flushes fd to stable storage for init's create-only commit.
// fsync on darwin hands the data to the drive but does not flush the
// drive's cache, so a power loss can still lose a file init reported as
// written; F_FULLFSYNC does. A filesystem that does not support it
// (network mounts) gets plain fsync, the best it offers; any other
// failure, an I/O error above all, is returned rather than papered over.
func durableSync(fd int) error {
	_, err := unix.FcntlInt(uintptr(fd), unix.F_FULLFSYNC, 0)
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOTTY) || errors.Is(err, unix.EINVAL) {
		return unix.Fsync(fd)
	}
	return err
}
