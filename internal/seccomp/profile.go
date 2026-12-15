// Package seccomp compiles the Linux daemon's post-start syscall allowlist.
// Landlock supplies the pathname and port checks that classic BPF cannot.
package seccomp

import "mellomting/internal/sandbox"

// Profile contains only capabilities needed after the listeners and GPU
// helper have started. No paths, URLs or secrets enter the filter.
type Profile struct {
	Accept, UnixListener     bool
	DialTCP, DNS             bool
	Reload, Accounting, ACME bool
	GPUPID                   int
}

// FromPolicy takes the actual bound listeners and helper PID. An optional
// admin socket or GPU watcher that failed to start needs no cleanup rights.
func FromPolicy(p sandbox.Policy, gpuPID int) Profile {
	f := Profile{
		Accept: len(p.Listeners) != 0, DialTCP: len(p.ConnectTCP) != 0, DNS: p.Resolve,
		Reload: len(p.ReadPaths) != 0, Accounting: len(p.WriteFiles) != 0,
		ACME: len(p.StateDirs) != 0, GPUPID: gpuPID,
	}
	for _, l := range p.Listeners {
		if l.UnixPath != "" {
			f.UnixListener = true
		}
	}
	return f
}

// Features names the active syscall groups for the startup log.
func (p Profile) Features() []string {
	names := []string{"runtime", "stream"}
	for _, g := range []struct {
		active bool
		name   string
	}{
		{p.Accept, "accept"}, {p.UnixListener, "unix-cleanup"}, {p.DialTCP, "tcp-dial"},
		{p.DNS, "dns"}, {p.Reload, "users-reload"}, {p.Accounting, "accounting"},
		{p.ACME, "acme"}, {p.GPUPID > 0, "gpu-child"},
	} {
		if g.active {
			names = append(names, g.name)
		}
	}
	return names
}
