//go:build !linux && !darwin

package main

const initCommitSupported = false

func defaultCommitOps() commitOps { return nil }
