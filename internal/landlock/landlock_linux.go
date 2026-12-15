//go:build linux

package landlock

import (
	"runtime"

	llsys "github.com/landlock-lsm/go-landlock/landlock/syscall"

	"mellomting/internal/sandbox"
)

// Check probes the kernel without creating or enforcing a ruleset.
func Check() sandbox.Report {
	abi, err := llsys.LandlockGetABIVersion()
	if err != nil {
		return sandbox.Report{
			Platform: runtime.GOOS,
			Backend:  Backend,
			Reason:   "kernel does not accept Landlock (" + err.Error() + ")",
		}
	}
	var errata int
	if abi >= ScopedIPCABI {
		if fixed, err := llsys.LandlockGetErrata(); err == nil {
			errata = fixed
		}
	}
	return sandbox.Report{
		Platform:  runtime.GOOS,
		Backend:   Backend,
		Supported: true,
		KernelABI: abi,
		UsableABI: usableABI(abi, errata),
	}
}
