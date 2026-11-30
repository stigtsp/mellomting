// Package landlock reports the Landlock sandbox capability of this host
// (PLAN §53-63).
//
// Landlock is a Linux-only kernel feature. On other platforms Check
// reports it as unavailable; Mellomting never silently degrades a
// required sandbox to none (PLAN §7, §55).
package landlock

import "github.com/landlock-lsm/go-landlock/landlock"

// The pinned go-landlock release is referenced so the dependency is kept
// in the module graph (PLAN §54: "pin the dependency to a reviewed
// release"). If a future pinned release dropped the top ABI, this blank
// use would fail the build and force the re-review that PLAN §55 asks
// for. Bump MaxABI only together with a reviewed release upgrade.
var _ = landlock.V9

// MaxABI is the highest Landlock ABI supported by the pinned go-landlock
// v0.9.0 release (PLAN §54). Bump only when the pinned release is
// reviewed and upgraded.
const MaxABI = 9

// DefaultMinimumABI is the default configured minimum (PLAN §55). ABI 4
// is the floor this program needs: TCP connect for backend dialing.
// Scoped IPC (ABI 6, the PLAN §62 signal/abstract-UDS confinement) and
// ABI 8's TSYNC all-thread path apply when the kernel offers them; below
// ABI 8 go-landlock's all-thread prctl/restrict-self fallback still
// confines every thread. A floor of 6 left Linux 6.7-6.11 kernels, still
// common on distributions, running without any sandbox under
// best-effort, which is worse than confinement without IPC scoping.
const DefaultMinimumABI = 4

// ScopedIPCABI is the first ABI that scopes signals and abstract Unix
// sockets to the domain (PLAN §62). Below it the rest of the policy
// applies without that scoping, and serve and sandbox check say so.
const ScopedIPCABI = 6

// Backend is the name this enforcement mechanism reports itself under.
const Backend = "landlock"

// Check probes the kernel for Landlock support without applying any
// restriction. It is platform-specific (see the _linux/_other files).
