# Post-start seccomp

Linux amd64 and arm64 release builds (`CGO_ENABLED=0`) install a syscall
allowlist by default. Only `serve` and its disposable probe run under this
filter. The [systemd unit](../deploy/mellomting.service) also filters the
whole service from launch. The in-process filter works without systemd.

## Configuration

Both Linux layers default to `best-effort`. Each warns independently if
unavailable. To refuse startup unless both apply, use:

```yaml
security:
  landlock:
    mode: required
    minimum_abi: 4
  seccomp:
    mode: required
```

`disabled` skips the named layer. On Linux an explicit `init --sandbox`
mode applies to both. macOS uses Seatbelt. Linux cgo builds and unreviewed
architectures treat seccomp as unavailable. A cgo build can use other
thread creation and resolver paths. The release filter assumes Go's
own runtime and resolver.

Run `mellomting sandbox check --config /path/to/config.yaml` in the service
environment. A child tests installation and exits. The parent's thread
state can still cause a synchronization failure. Look for `seccomp enforced`
and its `features` array in the startup log. `sandbox enforced` reports
Landlock or Seatbelt separately. A `Seccomp: 2` entry in procfs might
describe only the outer filter.

## Configuration to syscall map

Both startup paths in [serve.go](../cmd/mellomting/serve.go) use the same
[policy](../internal/sandbox/sandbox.go). After opening listeners, starting
the optional GPU child and dropping capabilities, the daemon applies
Landlock and then seccomp. This order lets the final filter omit Landlock
setup, exec, bind and listen. No listener accepts and no connector dials
before both mode checks succeed.

[FromPolicy](../internal/seccomp/profile.go) selects the groups below.
[Profile.rules](../internal/seccomp/rules_linux.go) is the executable map
of syscall numbers and argument constraints. Entries for one syscall are
alternatives. All comparisons within an alternative must match.

| Startup fact | Group | Post-start operations |
|---|---|---|
| Every process | `runtime` | Go thread creation with exact clone flags, own-process signaling, private futex wait/wake, GC, scheduling, clocks, entropy, epoll, descriptor I/O and exit. On amd64 Go passes `CLONE_SETTLS` to set the thread-local storage base during thread creation. |
| Every process | `stream` | Existing socket addresses, shutdown, TCP keepalive and no-delay options. Includes reverse HTTP/2 over an existing connection. |
| At least one bound listener | `accept` | `accept4` with nonblocking and close-on-exec flags for ingress, admin and HTTP-01. |
| A bound Unix listener | `unix-cleanup` | `unlinkat` without directory removal for socket cleanup. An optional admin listener that failed to bind adds no grant. |
| A backend, attachment or CA destination | `tcp-dial` | Create nonblocking close-on-exec IPv4/IPv6 TCP sockets, connect and check socket errors. No raw sockets or MPTCP. |
| A configured hostname | `dns` | Resolver file reads, UDP sockets, broadcast option and datagram reads. Go also uses [UDP for address selection](https://go.dev/src/net/addrselect.go). |
| Users file | `users-reload` | Read-only opens and metadata for polling and SIGHUP, including files replaced by rename. |
| Accounting enabled | `accounting` | Sync the already-open descriptor, including the final sync. [Rotation](../deploy/mellomting.logrotate) uses copytruncate. No writable open. |
| Native ACME storage | `acme` | Read state, create new exclusive 0600 files, sync files and directories, rename and clean up. Static TLS adds no write permissions. |
| GPU watcher started | `gpu-child` | Wait for exit via a pidfd or the helper PID. The daemon cannot signal or restart the helper. The existing child retains its own launch policy. |

The Go allocator can reserve inaccessible memory and map private anonymous
pages read-write, including fixed replacements. Both words of the mapping
flags and protections are checked. Only the allocator's advice operations
are allowed. The poller can add and remove descriptors. Profiles that open
files can use `F_GETFL` and limited `F_SETFL` flags to toggle nonblocking I/O.
Those flag values are permitted on any open descriptor.

The GPU watcher starts outside the daemon's Landlock signal scope. On
Linux cancellation closes its output pipe so the next write fails.
The kernel parent-death signal covers a stalled child on connector exit.

A connectors-only edge with no ACME or other backend cannot create a
socket or call `connect`. It still accepts clients and attached connectors.
A daemon running with `attach:` dials the edge and its own backends. Its
internal HTTP listener serves an existing connection and needs no kernel
accept. IP-only destinations add no UDP permission.

Seccomp cannot inspect the path or address behind a pointer. Landlock
supplies path and TCP port checks, and from ABI 10 restricts UDP sends
to port 53 when DNS is enabled. Without those checks, permitted operations
such as unlink or connect have the reach of the service account and its
other sandbox layers. Already-open descriptors remain usable. See the
[threat model](../THREAT_MODEL.md).

## Enforcement

The [compiler](../internal/seccomp/filter_linux.go) emits classic BPF
directly with `golang.org/x/sys/unix`. It checks the native audit
architecture and exact syscall numbers. Foreign ABIs, x32 numbers,
unknown calls and failed argument checks return `EPERM`. The same action
applies to future syscalls. The daemon never learns exceptions from
traffic or widens the installed policy on reload. A denied syscall can
fail a request even in best-effort mode. Changing policy requires restart.

The installer pins its OS thread, sets no-new-privileges and requests
`SECCOMP_FILTER_FLAG_TSYNC` for one complete program.
[Linux synchronizes no-new-privileges](https://github.com/torvalds/linux/blob/v6.12/kernel/seccomp.c#L562-L610)
with the filter. New threads inherit it. Only zero return and zero errno
mean success. [seccomp(2)](https://man7.org/linux/man-pages/man2/seccomp.2.html)
can return a positive conflicting thread ID on failure. After a zero
return, the installer repeats the same no-new-privileges call. It must
now fail with `EPERM`. This detects an outer filter that silently skipped
installation and returned zero. There is no single-thread or weaker-profile
retry.

An [outer filter takes precedence](https://docs.kernel.org/userspace-api/seccomp_filter.html)
if it imposes a stronger action. When an existing filter is detected or
its status is unknown, startup first probes in a child using
`/proc/self/exe` with an empty environment. An outer kill during that probe
cannot kill the daemon. The probe cannot guarantee that a different
parent-specific policy permits the real call. Keep `@sandbox` explicit
in the unit. Its inclusion in other syscall groups varies between
[systemd v255](https://github.com/systemd/systemd/blob/v255/src/shared/seccomp-util.c#L819-L826)
and [v257](https://github.com/systemd/systemd/blob/v257/src/shared/seccomp-util.c#L316-L325).

## Maintenance

The [upstream Go bindings](https://github.com/seccomp/libseccomp-golang)
require cgo, which conflicts with Mellomting's [all-thread capability
drop](../cmd/mellomting/caps_linux.go) and Linux ACME startup. Neither
release builds nor CI depend on libseccomp. A syscall denylist would
leave newly introduced kernel interfaces accessible. The reviewed
allowlist trades that exposure for testing on every toolchain change.

Run `CGO_ENABLED=0 go test ./internal/seccomp ./cmd/mellomting` and
`CGO_ENABLED=0 go test -tags integration ./integration` on native Linux.
The [tests](../internal/seccomp/filter_linux_test.go) evaluate emitted
instructions on synthetic inputs and exercise the kernel in child
processes. The matrix checks all feature combinations against socket families
and unlisted syscall numbers. Kernel tests cover existing and new threads,
conflicting filter trees, socket creation, ACME order persistence and helper
cleanup. CI repeats kernel checks under the shipped service filter on amd64
and arm64.

On Go upgrades check [thread flags](https://go.dev/src/runtime/os_linux.go),
[the poller](https://go.dev/src/internal/runtime/syscall/linux/syscall_linux.go),
[memory naming](https://go.dev/src/runtime/set_vma_name_linux.go), resolver,
pidfd and filesystem paths on both architectures. Trace only synthetic
workloads. A successful request can miss a GC, fallback or shutdown path.
Add the smallest justified rule and a regression test for each new need.
