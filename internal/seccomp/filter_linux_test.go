//go:build !cgo && (amd64 || arm64)

package seccomp

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"mellomting/internal/acme"
)

// Evaluate the emitted instructions on synthetic seccomp_data. Foreign
// ABIs and dangerous calls can be checked without executing any of them.
func decision(t *testing.T, code []unix.SockFilter, arch, nr uint32, args ...uint64) uint32 {
	t.Helper()
	data := [16]uint32{nr, arch}
	for i, a := range args {
		data[4+i*2], data[5+i*2] = uint32(a), uint32(a>>32)
	}
	var a uint32
	for pc := 0; pc < len(code); pc++ {
		in := code[pc]
		switch in.Code {
		case load:
			a = data[in.K/4]
		case jeq:
			if a == in.K {
				pc += int(in.Jt)
			} else {
				pc += int(in.Jf)
			}
		case andK:
			a &= in.K
		case ret:
			return in.K
		default:
			t.Fatalf("unexpected instruction %+v", in)
		}
	}
	t.Fatal("filter fell off the end")
	return 0
}

func TestAllowlist(t *testing.T) {
	// Signaling our own process is always allowed, even without a helper.
	helperPID := os.Getpid() + 1
	const stream = unix.SOCK_STREAM | unix.SOCK_NONBLOCK | unix.SOCK_CLOEXEC
	const udp = unix.SOCK_DGRAM | unix.SOCK_NONBLOCK | unix.SOCK_CLOEXEC
	for _, p := range []Profile{
		{Accept: true, Reload: true},
		{Accept: true, Reload: true, UnixListener: true, Accounting: true, DialTCP: true},
		{DialTCP: true},
		{DialTCP: true, DNS: true, GPUPID: helperPID},
		{Accept: true, Reload: true, DialTCP: true, DNS: true, ACME: true},
	} {
		code, err := p.rules().compile()
		if err != nil {
			t.Fatal(err)
		}
		check := func(want bool, nr uint32, args ...uint64) {
			t.Helper()
			action := deny
			if want {
				action = unix.SECCOMP_RET_ALLOW
			}
			if got := decision(t, code, auditArch, nr, args...); got != action {
				t.Errorf("%+v syscall %d %v got %#x want %#x", p, nr, args, got, action)
			}
		}
		if decision(t, code, 0, unix.SYS_READ) != deny {
			t.Fatal("foreign arch allowed")
		}
		for _, nr := range []uint32{0x40000000 | unix.SYS_READ, 512, 547, 0xffffffff, unix.SYS_EXECVE, unix.SYS_EXECVEAT, unix.SYS_PTRACE, unix.SYS_CLONE3, unix.SYS_BPF, unix.SYS_SECCOMP, unix.SYS_IO_URING_SETUP, unix.SYS_BIND, unix.SYS_LISTEN, unix.SYS_SOCKETPAIR, unix.SYS_OPENAT2, unix.SYS_IOCTL, unix.SYS_UNSHARE, unix.SYS_MOUNT} {
			check(false, nr)
		}
		check(true, unix.SYS_READ)
		check(true, unix.SYS_PREAD64)
		// Match the flags passed to the kernel, including the amd64
		// assembly addition to runtime.cloneFlags.
		const base = unix.CLONE_VM | unix.CLONE_FS | unix.CLONE_FILES | unix.CLONE_SIGHAND | unix.CLONE_SYSVSEM | unix.CLONE_THREAD
		check(runtime.GOARCH == "amd64", unix.SYS_CLONE, base|unix.CLONE_SETTLS)
		check(runtime.GOARCH == "arm64", unix.SYS_CLONE, base)
		check(false, unix.SYS_CLONE, cloneFlags|unix.CLONE_NEWUSER)
		check(false, unix.SYS_CLONE, cloneFlags&^unix.CLONE_THREAD)
		check(false, unix.SYS_CLONE, unix.CLONE_NEWUSER)
		check(true, unix.SYS_MMAP, 0, 0, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANON|unix.MAP_PRIVATE)
		check(false, unix.SYS_MMAP, 0, 0, unix.PROT_EXEC, unix.MAP_ANON|unix.MAP_PRIVATE)
		check(false, unix.SYS_MPROTECT, 0, 0, unix.PROT_EXEC)
		check(false, unix.SYS_PRCTL, unix.PR_SET_SECCOMP)
		check(p.Accept, unix.SYS_ACCEPT4)
		check(p.DialTCP, unix.SYS_CONNECT)
		check(p.DialTCP, unix.SYS_SOCKET, unix.AF_INET, stream, 0)
		check(p.DNS, unix.SYS_SOCKET, unix.AF_INET6, udp, 0)
		check(false, unix.SYS_SOCKET, unix.AF_INET, stream, unix.IPPROTO_MPTCP)
		check(false, unix.SYS_SOCKET, unix.AF_UNIX, stream, 0)
		check(false, unix.SYS_SOCKET, unix.AF_INET, 1<<32|unix.SOCK_RAW, 0)
		check(false, unix.SYS_SETSOCKOPT, 0, unix.SOL_SOCKET, unix.SO_ATTACH_FILTER)
		check(p.Reload || p.DNS || p.ACME, unix.SYS_OPENAT, 0, 0, unix.O_RDONLY|unix.O_CLOEXEC)
		check(false, unix.SYS_OPENAT, 0, 0, 1<<32|unix.O_TRUNC)
		check(p.ACME, unix.SYS_OPENAT, 0, 0, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
		check(false, unix.SYS_OPENAT, 0, 0, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0644)
		check(p.ACME, unix.SYS_RENAMEAT)
		check(p.ACME || p.UnixListener, unix.SYS_UNLINKAT)
		check(p.ACME || p.Accounting, unix.SYS_FSYNC)
		check(p.GPUPID != 0, unix.SYS_WAITID)
		check(p.GPUPID != 0, unix.SYS_KILL, uint64(helperPID), uint64(unix.SIGKILL))
	}
}

func TestInvalidFilter(t *testing.T) {
	m := rules{}
	m.allow(unix.SYS_SOCKET)
	m.allow(unix.SYS_SOCKET, eq(0, unix.AF_INET))
	if _, err := m.compile(); err == nil {
		t.Fatal("accepted unconditional socket rule")
	}
	if installResult(123, 0) == nil || !errors.Is(installResult(0, unix.EINVAL), unix.EINVAL) || installResult(0, 0) != nil {
		t.Fatal("incorrect TSYNC result handling")
	}
}

// Never apply an irreversible filter to the parent test process.
func TestEnforcement(t *testing.T) {
	const key = "MELLOMTING_SECCOMP_TEST_CHILD"
	switch os.Getenv(key) {
	case "conflict":
		testConflict(t)
	case "edge":
		testThreads(t)
	case "proxy":
		testProxy(t)
	case "connector":
		testConnector(t)
	case "gpu":
		time.Sleep(20 * time.Second)
		return
	default:
		for _, role := range []string{"edge", "proxy", "connector", "conflict"} {
			t.Run(role, func(t *testing.T) {
				cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestEnforcement$", "-test.timeout=15s")
				cmd.Env = append(os.Environ(), key+"="+role, "TMPDIR="+t.TempDir())
				out, err := cmd.CombinedOutput()
				if err != nil || !strings.Contains(string(out), "enforced "+role) {
					t.Fatalf("%v: %s", err, out)
				}
			})
		}
		return
	}
	fmt.Println("enforced", os.Getenv(key))
}

func testThreads(t *testing.T) {
	// Hold existing threads pinned through installation, then force the
	// runtime to create more while the existing workers remain pinned.
	control := func() error {
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
		if err == nil {
			unix.Close(fd)
		}
		return err
	}
	if err := control(); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	ready := make(chan struct{})
	done := make(chan error)
	release := make(chan struct{})
	defer close(release)
	worker := func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		ready <- struct{}{}
		<-start
		done <- control()
		<-release
	}
	for range 4 {
		go worker()
		<-ready
	}
	if err := (Profile{Accept: true, Reload: true}).Apply(); err != nil {
		t.Fatal(err)
	}
	close(start)
	for range 12 {
		go worker()
		<-ready
	}
	for range 16 {
		if err := <-done; !errors.Is(err, unix.EPERM) {
			t.Fatalf("socket after TSYNC: %v", err)
		}
	}
}

func testProxy(t *testing.T) {
	dir := os.Getenv("TMPDIR")
	const host = "test.invalid"
	store, err := acme.OpenStore(dir+"/acme", "https://ca.invalid/directory", []string{host})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := (Profile{Accept: true, DialTCP: true, DNS: true, Reload: true, ACME: true}).Apply(); err != nil {
		t.Fatal(err)
	}
	c, err := net.DialTimeout("tcp4", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	peer, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	peer.Close()
	u, err := net.Dial("udp4", "127.0.0.1:53")
	if err != nil {
		t.Fatal(err)
	}
	u.Close()
	order := acme.StoredOrder{URL: "https://ca.invalid/order", Key: []byte("fixture")}
	if err := store.SaveOrder(host, order); err != nil {
		t.Fatal(err)
	}
	if got, ok := store.LoadOrder(host); !ok || got.URL != order.URL {
		t.Fatal("ACME order read failed")
	}
	if err := store.ClearOrder(host); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/bad", nil, 0600); !errors.Is(err, unix.EPERM) {
		t.Fatalf("create without exclusive flag: %v", err)
	}
}

func testConnector(t *testing.T) {
	child := exec.Command(os.Args[0], "-test.run=^TestEnforcement$")
	child.Env = append(os.Environ(), "MELLOMTING_SECCOMP_TEST_CHILD=gpu")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer child.Process.Kill()
	if err := (Profile{DialTCP: true, GPUPID: child.Process.Pid}).Apply(); err != nil {
		t.Fatal(err)
	}
	if _, err := net.Dial("udp4", "127.0.0.1:53"); !errors.Is(err, unix.EPERM) {
		t.Fatalf("unexpected UDP: %v", err)
	}
	if _, err := os.Open("/etc/hosts"); !errors.Is(err, unix.EPERM) {
		t.Fatalf("unexpected open: %v", err)
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	var exit *exec.ExitError
	if !errors.As(child.Wait(), &exit) || !exit.ProcessState.Sys().(syscall.WaitStatus).Signaled() {
		t.Fatal("GPU helper did not exit by signal")
	}
}

// A thread with its own filter tree cannot join its sibling's TSYNC.
// The failed install must leave that sibling's policy unchanged.
func testConflict(t *testing.T) {
	ready := make(chan error)
	release := make(chan struct{})
	defer close(release)
	go func() {
		runtime.LockOSThread()
		// This thread must retire with its private filter.
		ins := unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_ALLOW}
		prog := unix.SockFprog{Len: 1, Filter: &ins}
		if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
			ready <- err
			return
		}
		_, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, 0, uintptr(unsafe.Pointer(&prog)))
		runtime.KeepAlive(&ins)
		if errno != 0 {
			ready <- errno
			return
		}
		ready <- nil
		<-release
	}()
	if err := <-ready; err != nil {
		t.Fatal(err)
	}
	if err := (Profile{}).Apply(); err == nil {
		t.Fatal("TSYNC accepted conflicting filter trees")
	}
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("partial installation: %v", err)
	}
	unix.Close(fd)
}
