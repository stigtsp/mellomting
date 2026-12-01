//go:build cgo

package main

// cgoEnabled reports whether cgo is linked. With cgo, threads created by C
// code are outside the Go runtime's reach, so syscall.AllThreadsSyscall
// refuses to run.
const cgoEnabled = true
