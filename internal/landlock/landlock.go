package landlock

import (
	ll "github.com/landlock-lsm/go-landlock/landlock"

	"mellomting/internal/sandbox"
)

// Index by ABI so the configured ceiling and the presets cannot drift.
// Review the resolver grants and errata check when upgrading go-landlock.
var abiPresets = [...]ll.Config{
	1: ll.V1, 2: ll.V2, 3: ll.V3, 4: ll.V4, 5: ll.V5, 6: ll.V6,
	7: ll.V7, 8: ll.V8, 9: ll.V9, 10: ll.V10, 11: ll.V11,
}

// MaxABI is the highest reviewed Landlock preset.
const MaxABI = len(abiPresets) - 1

// UDPABI is the first ABI that restricts UDP bind, connect and send.
const UDPABI = 10

// go-landlock's internal.DetectedABIVersion caps the usable ABI at 5
// without the signal scoping fix (erratum 2). Requesting a higher preset
// there would fail Restrict and leave best-effort deployments unconfined.
func usableABI(kernel, errata int) int {
	if kernel >= ScopedIPCABI && errata&0x2 == 0 {
		return ScopedIPCABI - 1
	}
	return min(kernel, MaxABI)
}

func networkRules(abi int, pol sandbox.Policy) []ll.Rule {
	var rules []ll.Rule
	for _, port := range pol.ConnectTCP {
		rules = append(rules, ll.ConnectTCP(port))
	}
	if abi >= UDPABI && pol.Resolve {
		// The first DNS datagram implicitly binds an ephemeral source port.
		rules = append(rules, ll.BindUDP(0), ll.ConnectSendUDP(53))
	}
	return rules
}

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
