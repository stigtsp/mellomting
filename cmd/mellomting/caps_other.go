//go:build !linux

package main

// dropCapabilities is a no-op where there are no Linux capabilities. On
// macOS low ports need no privilege, and the Seatbelt profile refuses binds
// after startup.
func dropCapabilities() error { return nil }

const capsPlatform = false

func procStatus() string { return "" }
