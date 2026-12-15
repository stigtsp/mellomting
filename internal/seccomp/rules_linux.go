//go:build !cgo && (amd64 || arm64)

package seccomp

import (
	"os"

	"golang.org/x/sys/unix"
)

// Each syscall maps to alternatives. All comparisons in an alternative
// must match. No entry means EPERM, including for future syscalls.
type rules map[uint32][][]comparison

type comparison struct {
	arg, mask, value uint32
}

func eq(arg, value uint32) comparison { return comparison{arg, ^uint32(0), value} }

func (m rules) allow(nr uint32, and ...comparison) {
	m[nr] = append(m[nr], and)
}

func (m rules) common(numbers ...uint32) {
	for _, nr := range numbers {
		m.allow(nr)
	}
}

const threadFlags = unix.CLONE_VM | unix.CLONE_FS | unix.CLONE_FILES | unix.CLONE_SIGHAND | unix.CLONE_SYSVSEM | unix.CLONE_THREAD

func (p Profile) rules() rules {
	m := make(rules)
	m.common(
		// Go rereads the cgroup CPU limit via pread on an existing FD.
		unix.SYS_READ, unix.SYS_PREAD64, unix.SYS_WRITE, unix.SYS_WRITEV, unix.SYS_CLOSE,
		unix.SYS_EPOLL_CREATE1, unix.SYS_EPOLL_CTL, unix.SYS_EPOLL_PWAIT, unix.SYS_EVENTFD2,
		unix.SYS_CLOCK_GETTIME, unix.SYS_NANOSLEEP, unix.SYS_SCHED_YIELD, unix.SYS_SCHED_GETAFFINITY,
		unix.SYS_FUTEX, unix.SYS_GETPID, unix.SYS_GETTID, unix.SYS_GETRANDOM,
		unix.SYS_RT_SIGACTION, unix.SYS_RT_SIGPROCMASK, unix.SYS_RT_SIGRETURN, unix.SYS_SIGALTSTACK,
		unix.SYS_MUNMAP, unix.SYS_MADVISE, unix.SYS_MINCORE, unix.SYS_EXIT, unix.SYS_EXIT_GROUP,
	)
	// The pure Go runtime uses clone with these exact flags. No fork,
	// new namespace or pointer-based clone3 is needed after startup.
	m.allow(unix.SYS_CLONE, eq(0, cloneFlags))
	m.allow(unix.SYS_TGKILL, eq(0, uint32(os.Getpid())))
	m.allow(unix.SYS_KILL, eq(0, uint32(os.Getpid())))
	m.allow(unix.SYS_PRCTL, eq(0, unix.PR_SET_VMA), eq(1, unix.PR_SET_VMA_ANON_NAME))
	m.allow(unix.SYS_MMAP, comparison{2, unix.PROT_EXEC, 0}, comparison{3, unix.MAP_ANONYMOUS | unix.MAP_TYPE, unix.MAP_ANONYMOUS | unix.MAP_PRIVATE})
	m.allow(unix.SYS_MPROTECT, comparison{2, unix.PROT_EXEC, 0})
	for _, cmd := range []uint32{unix.F_GETFL, unix.F_SETFL, unix.F_GETFD, unix.F_SETFD} {
		m.allow(unix.SYS_FCNTL, eq(1, cmd))
	}
	p.network(m)
	if p.Reload || p.DNS || p.ACME {
		// O_RDONLY alone would also match O_TRUNC. Allow only the
		// flags used by os.Open and securefile.Read.
		const readFlags = unix.O_NONBLOCK | unix.O_NOFOLLOW | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_LARGEFILE
		m.allow(unix.SYS_OPENAT, comparison{2, ^uint32(readFlags), 0})
		m.common(unix.SYS_NEWFSTATAT, unix.SYS_FSTAT)
	}
	if p.ACME {
		// storage.save creates a fresh file before an atomic rename.
		const create = unix.O_WRONLY | unix.O_CREAT | unix.O_EXCL
		m.allow(unix.SYS_OPENAT, comparison{2, ^uint32(unix.O_CLOEXEC | unix.O_LARGEFILE), create}, eq(3, 0600))
		m.common(unix.SYS_RENAMEAT, unix.SYS_GETEUID)
	}
	if p.UnixListener || p.ACME {
		m.allow(unix.SYS_UNLINKAT, eq(2, 0))
	}
	// Writer.Close syncs even with fsync: never. It never reopens the log.
	if p.Accounting || p.ACME {
		m.allow(unix.SYS_FSYNC)
	}
	if p.GPUPID > 0 {
		// os/exec uses pidfds when available and wait4/kill otherwise.
		m.common(unix.SYS_WAITID, unix.SYS_WAIT4)
		m.allow(unix.SYS_PIDFD_SEND_SIGNAL, eq(1, uint32(unix.SIGKILL)))
		m.allow(unix.SYS_KILL, eq(0, uint32(p.GPUPID)), eq(1, uint32(unix.SIGKILL)))
	}
	return m
}

func (p Profile) network(m rules) {
	// Accepted streams and outbound connections both use TCP keepalive.
	m.common(unix.SYS_GETSOCKNAME, unix.SYS_GETPEERNAME, unix.SYS_SHUTDOWN)
	m.allow(unix.SYS_SETSOCKOPT, eq(1, unix.SOL_SOCKET), eq(2, unix.SO_KEEPALIVE))
	for _, opt := range []uint32{unix.TCP_NODELAY, unix.TCP_KEEPIDLE, unix.TCP_KEEPINTVL, unix.TCP_KEEPCNT} {
		m.allow(unix.SYS_SETSOCKOPT, eq(1, unix.IPPROTO_TCP), eq(2, opt))
	}
	if p.Accept {
		m.allow(unix.SYS_ACCEPT4)
	}
	if !p.DialTCP && !p.DNS {
		return
	}
	m.allow(unix.SYS_CONNECT)
	m.allow(unix.SYS_GETSOCKOPT, eq(1, unix.SOL_SOCKET), eq(2, unix.SO_ERROR))
	m.allow(unix.SYS_SETSOCKOPT, eq(1, unix.IPPROTO_IPV6), eq(2, unix.IPV6_V6ONLY))
	if p.DNS {
		m.allow(unix.SYS_SETSOCKOPT, eq(1, unix.SOL_SOCKET), eq(2, unix.SO_BROADCAST))
		// Go's connected UDP resolver uses read/write or recvfrom.
		m.allow(unix.SYS_RECVFROM)
	}
	// Go creates sockets atomically nonblocking and close-on-exec.
	// Checking protocol as well as type excludes MPTCP and raw sockets.
	for _, family := range []uint32{unix.AF_INET, unix.AF_INET6} {
		const flags = unix.SOCK_NONBLOCK | unix.SOCK_CLOEXEC
		if p.DialTCP {
			m.allow(unix.SYS_SOCKET, eq(0, family), eq(1, unix.SOCK_STREAM|flags), eq(2, 0))
		}
		if p.DNS {
			m.allow(unix.SYS_SOCKET, eq(0, family), eq(1, unix.SOCK_DGRAM|flags), eq(2, 0))
		}
	}
}
