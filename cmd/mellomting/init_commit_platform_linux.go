package main

import "golang.org/x/sys/unix"

// durableSync flushes fd to stable storage for init's create-only commit.
func durableSync(fd int) error { return unix.Fsync(fd) }
