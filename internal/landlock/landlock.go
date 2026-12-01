package landlock

import "github.com/landlock-lsm/go-landlock/landlock"

// Referencing the pinned go-landlock release keeps the dependency in the
// module graph on every platform (PLAN §54). A release that dropped the
// top ABI would fail the build here and force the re-review PLAN §55
// asks for.
var _ = landlock.V9

// MaxABI is the highest Landlock ABI the pinned go-landlock release
// supports (PLAN §54). Bump it only with a reviewed release upgrade.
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
