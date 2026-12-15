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
	word, mask, value uint32
}

func masked(arg, mask, value uint32) comparison { return comparison{2 * arg, mask, value} }
func eq(arg, value uint32) comparison           { return masked(arg, ^uint32(0), value) }
func highZero(arg uint32) comparison            { return comparison{2*arg + 1, ^uint32(0), 0} }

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
		unix.SYS_EPOLL_PWAIT,
		unix.SYS_CLOCK_GETTIME, unix.SYS_NANOSLEEP, unix.SYS_SCHED_YIELD,
		unix.SYS_GETPID, unix.SYS_GETTID,
		unix.SYS_RT_SIGACTION, unix.SYS_RT_SIGPROCMASK, unix.SYS_RT_SIGRETURN, unix.SYS_SIGALTSTACK,
		unix.SYS_MUNMAP, unix.SYS_MINCORE, unix.SYS_EXIT, unix.SYS_EXIT_GROUP,
	)
	// The pure Go runtime uses clone with these exact flags. No fork,
	// new namespace or pointer-based clone3 is needed after startup.
	m.allow(unix.SYS_CLONE, eq(0, cloneFlags))
	m.allow(unix.SYS_TGKILL, eq(0, uint32(os.Getpid())))
	m.allow(unix.SYS_KILL, eq(0, uint32(os.Getpid())))
	m.allow(unix.SYS_PRCTL, eq(0, unix.PR_SET_VMA), eq(1, unix.PR_SET_VMA_ANON_NAME))
	m.allow(unix.SYS_SCHED_GETAFFINITY, eq(0, 0))
	m.allow(unix.SYS_GETRANDOM, eq(2, 0))
	m.allow(unix.SYS_EPOLL_CREATE1, eq(0, unix.EPOLL_CLOEXEC))
	m.allow(unix.SYS_EPOLL_CTL, eq(1, unix.EPOLL_CTL_ADD))
	m.allow(unix.SYS_EPOLL_CTL, eq(1, unix.EPOLL_CTL_DEL))
	m.allow(unix.SYS_EVENTFD2, eq(0, 0), eq(1, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK))
	// runtime/os_linux.go uses only FUTEX_WAIT_PRIVATE and FUTEX_WAKE_PRIVATE.
	const futexWaitPrivate, futexWakePrivate = 128, 129
	m.allow(unix.SYS_FUTEX, eq(1, futexWaitPrivate))
	m.allow(unix.SYS_FUTEX, eq(1, futexWakePrivate))
	// runtime/mem_linux.go reserves inaccessible arenas and maps pages
	// over them with MAP_FIXED. No file mappings or executable pages.
	const anon = unix.MAP_ANONYMOUS | unix.MAP_PRIVATE
	for _, prot := range []uint32{unix.PROT_NONE, unix.PROT_READ | unix.PROT_WRITE} {
		m.allow(unix.SYS_MPROTECT, eq(2, prot), highZero(2))
		for _, flags := range []uint32{anon, anon | unix.MAP_FIXED} {
			m.allow(unix.SYS_MMAP, eq(2, prot), highZero(2), eq(3, flags), highZero(3))
		}
	}
	for _, advice := range []uint32{unix.MADV_FREE, unix.MADV_DONTNEED, unix.MADV_HUGEPAGE, unix.MADV_NOHUGEPAGE, unix.MADV_COLLAPSE} {
		m.allow(unix.SYS_MADVISE, eq(2, advice))
	}
	p.network(m)
	if p.Reload || p.DNS || p.ACME {
		// Go toggles O_NONBLOCK by round-tripping F_GETFL. Linux reports
		// its kernel O_LARGEFILE bit even though unix.O_LARGEFILE is 0.
		const status = kernelLargeFile | unix.O_NONBLOCK | unix.O_NOFOLLOW | unix.O_DIRECTORY
		m.allow(unix.SYS_FCNTL, eq(1, unix.F_GETFL))
		m.allow(unix.SYS_FCNTL, eq(1, unix.F_SETFL), masked(2, ^uint32(status), unix.O_RDONLY))
		// O_RDONLY alone would also match O_TRUNC. Allow only the
		// flags used by os.Open and securefile.Read.
		const readFlags = unix.O_NONBLOCK | unix.O_NOFOLLOW | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_LARGEFILE
		m.allow(unix.SYS_OPENAT, masked(2, ^uint32(readFlags), 0))
		m.common(unix.SYS_NEWFSTATAT, unix.SYS_FSTAT)
	}
	if p.ACME {
		m.allow(unix.SYS_FCNTL, eq(1, unix.F_SETFL), masked(2, ^uint32(kernelLargeFile|unix.O_NONBLOCK), unix.O_WRONLY))
		// storage.save creates a fresh file before an atomic rename.
		const create = unix.O_WRONLY | unix.O_CREAT | unix.O_EXCL
		m.allow(unix.SYS_OPENAT, masked(2, ^uint32(unix.O_CLOEXEC|unix.O_LARGEFILE), create), eq(3, 0600))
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
		// os.Process.Wait uses either a pidfd or waitid followed by wait4.
		// No pidfd can be opened or received after setup.
		m.allow(unix.SYS_WAITID, eq(0, unix.P_PIDFD), eq(3, unix.WEXITED))
		m.allow(unix.SYS_WAITID, eq(0, unix.P_PID), eq(1, uint32(p.GPUPID)), eq(3, unix.WEXITED|unix.WNOWAIT))
		m.allow(unix.SYS_WAIT4, eq(0, uint32(p.GPUPID)), eq(2, 0))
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
		m.allow(unix.SYS_ACCEPT4, eq(3, unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC))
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
		m.allow(unix.SYS_RECVFROM, eq(3, 0))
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
