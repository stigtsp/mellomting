# macOS Per-User Agent Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A macOS workstation user can attach local inference servers to an edge, without root:
`mellomting init --edge` and `mellomting install --launchd`, with Seatbelt applied.

**Architecture:** The agent runtime (`serve` with `attach`) already works on
macOS. The gaps are in setup. `init`'s create-only commit gets a darwin
build. `init --edge` run without root gets a per-user default directory.
The XDG base directory is resolved once at setup and written into the
configuration and the plist as absolute paths. A new `internal/launchd`
renders a user LaunchAgent. `serve` and every other command keep reading
only the explicit `--config`, falling back to `/etc` when it is absent.

**Tech Stack:** Go standard library, `golang.org/x/sys/unix` (already a dependency), `encoding/xml` for plist escaping.

**Spec:** this document's Background section. It records the decisions
made in the design conversation of 2026-11-28; there is no separate spec.

## Background

What already works on darwin:
- the `darwin/arm64` release binary
- `install --prefix ~/.local`
- `serve` in attach mode (`cmd/mellomting/serve.go:297`): reads only the
  agent key and an optional CA/backend key at startup, then dials only the
  edge and its servers (`serve.go:667`)
- Seatbelt (`internal/seatbelt`)
- agent reconnect and backoff

Gaps this plan closes:
1. `init_commit_other.go` makes every non-Linux `init` refuse to write
   (`init.go:156`, `init_attach.go:70`). The Linux ops use only calls x/sys
   also provides on darwin (`Openat`, `Fstatat`, `Linkat`, `Unlinkat`,
   `Fchown`, `Fchmod`, `Fsync`).
2. `init --edge` without `--config` writes `/etc/mellomting`, and prints
   `sudo systemctl` whenever a unit file exists, even for a non-root user.
3. There is no launchd support. launchd's default `ExitTimeOut` (20s) is
   shorter than the default `shutdown.grace_period` (30s), so a stop kills
   the drain.
4. The docs cover only Debian/systemd for agents.

Path decisions (from the design conversation):
- **Resolve at setup only.** The per-user directory comes from
  `$XDG_CONFIG_HOME/mellomting`, falling back to `$HOME/.config/mellomting`.
  It is used only by `init --edge` (when not root and `--config` is absent)
  and by `install --launchd`. Neither writes anything that depends on the
  environment later: the configuration and the plist hold absolute paths.
- **No runtime lookup.** `ResolveConfigPath` is unchanged. `serve`,
  `agent check`, etc. take `--config` or use `/etc/mellomting/config.yaml`.
- **`~/.config` on macOS too**, not `os.UserConfigDir()`. That would be
  `~/Library/Application Support`: a space in every CLI line and fewer of
  the 104 bytes macOS allows in a `sun_path`.
- **Logs** go to `~/Library/Logs/mellomting/` through the plist. The agent
  keeps no state, so there is no state directory.
- **Root behaviour is unchanged.** euid 0 keeps `/etc/mellomting` and the
  systemd next steps.

Out of scope (follow-ups, not in this plan):
- non-root `init` without `--edge` (an edge serving clients from a home
  directory)
- `install --systemd --user`
- load metrics for llama.cpp, LM Studio and MLX servers
- log rotation for the LaunchAgent log (newsyslog needs root)

## Global Constraints

- No new dependencies (PLAN §88). Plist rendering uses `encoding/xml` escaping.
- Fail closed: a relative or empty `XDG_CONFIG_HOME` is ignored (as the XDG spec requires); an empty or relative `HOME` is an error, never a cwd-relative path.
- Secret files stay 0600 and must not become readable by others (`securefile.Read`).
- `ResolveConfigPath` and `config.DefaultConfigPath` keep their current behaviour.
- `gofmt -l .` empty; `go vet ./...`, `go test ./...`, `go test -race ./...` pass; `GOOS=linux go vet ./...` passes.
- Prose rules from AGENTS.md "Writing" apply to comments, docs and commit messages; no attribution trailers in commits.

## Review Focus

1. Group inheritance on macOS: BSD semantics give a new directory its parent's group. If `~/.config/mellomting` gets a group other than the user's egid, `securefile.ServiceGroup` makes `commitFiles` chown the secrets to that group at 0640. The per-user directory must end up with the caller's egid (Task 2 test `TestEnsureUserConfigDirOwnGroup`).
2. A user running `sudo mellomting init --edge` must still get `/etc/mellomting` and the systemd next steps (Task 2 test `TestDefaultInitConfigPathRoot`).
3. Running `init --edge` again over an existing per-user configuration is refused with the existing "refusing to overwrite" error, and nothing is half-written (covered by the existing commit tests once Task 1 enables them on darwin).
4. Plist paths containing spaces, `&` or `<` (a home directory named after a person, or `Application Support`) produce valid XML that `plutil -lint` accepts (Task 3 test `TestRenderEscapes`, plus `TestRenderLints` on darwin).
5. `install --launchd` with a grace period above launchd's default sets `ExitTimeOut` above the grace period (Task 3 test `TestRenderExitTimeout`).

---

## Unverified here

- Seatbelt with a hostname `https` edge: `bsd.sb` imports `system.sb`, which grants `mach-lookup` to `com.apple.trustd`/`com.apple.trustd.agent`, and the profile grants the mDNSResponder socket when a host is named. The platform verifier should therefore work after confinement, but this session runs inside nono, where Seatbelt cannot be applied. Task 4 Step 2 must be run on a Mac outside any sandbox against a real `https://` hostname edge before the docs claim it works.
- `fsync` on darwin does not flush the drive cache (`F_FULLFSYNC` does). Task 1 uses `F_FULLFSYNC` in the darwin build, falling back to `fsync` when the filesystem refuses it.

### Task 1: Create-only commit on darwin

**Files:**
- Rename: `cmd/mellomting/init_commit_linux.go` → `cmd/mellomting/init_commit_unix.go`, build tag `linux || darwin`
- Create: `cmd/mellomting/fsync_linux.go`, `cmd/mellomting/fsync_darwin.go`: `func durableSync(fd int) error` (Linux `unix.Fsync`; darwin `F_FULLFSYNC` via `unix.FcntlInt`, falling back to `unix.Fsync` on error)
- Modify: `cmd/mellomting/init_commit_other.go` (tag `!linux && !darwin`, messages "local init commit needs Linux or macOS")
- Modify: `cmd/mellomting/init.go` (help text, "creating files requires Linux" → "requires Linux or macOS", the `commitOps` doc comment)
- Modify: `cmd/mellomting/init_attach.go:70` (same message)
- Test: `cmd/mellomting/init_test.go:974,1401,1533`: change the skips to `runtime.GOOS != "linux" && runtime.GOOS != "darwin"`

**Interfaces:**
- Produces: `initCommitSupported == true` on darwin; `defaultCommitOps()` works there.

- [ ] **Step 1:** Change the three skip conditions in `init_test.go`. Run `go test ./cmd/mellomting -run 'TestCommitInitArtifacts' -v` on darwin. Expected: FAIL ("local init commit is Linux-only").
- [ ] **Step 2:** Rename the file and fix the build tags. `commitIdentity` converts `Stat_t` fields with `uint64(...)`, which compiles for darwin's narrower field types. Check with `GOOS=darwin go vet ./cmd/mellomting && GOOS=linux go vet ./cmd/mellomting`.
- [ ] **Step 3:** Run `go test ./cmd/mellomting -run 'TestCommit|TestInit' -v` on darwin. Expected: PASS. `TestCommitInitArtifactsAdoptsDirectoryGroup` may skip when the user has no supplementary group.
- [ ] **Step 4:** Update the user-visible "requires Linux" strings and any test asserting them (`grep -rn 'requires Linux' cmd`).
- [ ] **Step 5:** Commit: `run init's create-only commit on macOS`.

### Task 2: Per-user default for `init --edge`

**Files:**
- Modify: `cmd/mellomting/config_path.go` (add helpers below)
- Modify: `cmd/mellomting/init.go:136-142` (choose the default; `unitInstalled` only when euid is 0)
- Modify: `cmd/mellomting/init_attach.go` (`runInitAttach`: create the per-user directory before commit; next steps)
- Test: `cmd/mellomting/config_path_test.go`, `cmd/mellomting/init_test.go`

**Interfaces:**
- Produces:
  - `func userConfigDir(getenv func(string) string) (string, error)` returns `<base>/mellomting`, where base is `XDG_CONFIG_HOME` when absolute, else `$HOME/.config`. Errors when `HOME` is empty or relative.
  - `func defaultAttachConfigPath(euid int, getenv func(string) string) (path string, perUser bool, err error)` returns `config.DefaultConfigPath, false` for euid 0, else `userConfigDir()/config.yaml, true`.
  - `func ensureUserConfigDir(dir string) error` creates missing parents with `os.MkdirAll(..., 0o700)` and the leaf at 0700. It then requires the leaf to be a directory (not a symlink) owned by the euid. If its group is not the egid it runs `os.Lchown(dir, -1, egid)`, and it fails if the leaf is group- or world-writable.
  - `initAttach` gains `perUser bool`.

- [ ] **Step 1: Failing tests** in `config_path_test.go`:
  - `TestUserConfigDir`, table-driven over a fake getenv:
    - `{XDG_CONFIG_HOME:"/x"}` gives `/x/mellomting`
    - `{XDG_CONFIG_HOME:"rel", HOME:"/h"}` gives `/h/.config/mellomting`
    - `{HOME:"/h"}` gives `/h/.config/mellomting`
    - `{}` is an error
    - `{HOME:"rel"}` is an error
  - `TestDefaultInitConfigPathRoot`: euid 0 with `HOME=/h` gives `/etc/mellomting/config.yaml, false`.
  - `TestDefaultInitConfigPathUser`: euid 501 with `HOME=/h` gives `/h/.config/mellomting/config.yaml, true`.
  - `TestEnsureUserConfigDirOwnGroup`: in `t.TempDir()`, `ensureUserConfigDir(tmp+"/a/mellomting")`, then stat. Mode perm is `0o700`, gid is `os.Getegid()`.
  - `TestEnsureUserConfigDirRejectsGroupWritable`: a pre-made dir at 0770 gives an error.
  - `TestEnsureUserConfigDirRejectsSymlink`: the leaf is a symlink to a 0700 dir; expect an error.
- [ ] **Step 2:** Run `go test ./cmd/mellomting -run 'UserConfigDir|DefaultInitConfigPath' -v`. Expected: FAIL (undefined).
- [ ] **Step 3:** Implement the helpers in `config_path.go`. Comment why: resolved once at setup, so the running daemon's configuration never depends on its environment.
- [ ] **Step 4:** Wire them up in `initCmd`. When `edge != ""` and `--config` is unset, call `defaultAttachConfigPath(os.Geteuid(), os.Getenv)`; on error print `mellomting: init: <err>; pass --config` and exit 2. Set `unitInstalled: os.Geteuid() == 0 && systemdUnitInstalled()`. In `runInitAttach`, when `a.perUser && !a.dryRun`, call `ensureUserConfigDir(dir)` before reading the key.
- [ ] **Step 5:** Next steps for a non-root user: `mellomting serve --config <abs>`, and on darwin also `mellomting install --launchd --config <abs>`. Test `TestInitAttachNextStepsPerUser` asserts that stdout contains neither `sudo` nor `systemctl`, and contains `--config ` followed by the absolute path. Drive `runInitAttach` the way the existing attach tests do (fake edge via `httptest`; check `init_test.go` for the helper).
- [ ] **Step 6:** Run `go test ./cmd/mellomting -v -run 'Init|UserConfig'`. Expected: PASS.
- [ ] **Step 7:** Commit: `default init --edge to a per-user directory when not root`.

### Task 3: `install --launchd`

**Files:**
- Create: `internal/launchd/launchd.go`, `internal/launchd/launchd_test.go`, `internal/launchd/lint_darwin_test.go`
- Modify: `cmd/mellomting/install.go` (flag, preflight, next steps)
- Test: `cmd/mellomting/install_test.go`
- Modify: `AGENTS.md` (add `launchd` to the internal package list)

**Interfaces:**
- Produces, in `internal/launchd`:
  - `const Label = "mellomting"`
  - `type Agent struct { BinaryPath, ConfigPath, LogPath string; GracePeriod time.Duration }`
  - `func Render(a Agent) ([]byte, error)`: errors unless every path is absolute.
  - `func PlistPath(home string) string` returns `home + "/Library/LaunchAgents/mellomting.plist"`.
  - `func LogPath(home string) string` returns `home + "/Library/Logs/mellomting/mellomting.log"`.
  - `func Install(a Agent, plistPath string) error`: creates the LaunchAgents directory (0755) and the log directory (0700) when missing. It refuses a symlink at `plistPath` and writes the plist atomically at 0644 (same temp, fsync, rename pattern as `installBinary`).
- Plist contents:
  - `Label`
  - `ProgramArguments` `[BinaryPath, "serve", "--config", ConfigPath]`
  - `RunAtLoad` true
  - `KeepAlive` true
  - `ExitTimeOut` = `max(20, ceil(GracePeriod.Seconds()) + 10)`
  - `StandardOutPath` and `StandardErrorPath` both `LogPath`
  - no `ProcessType`. Unset means "light resource limits" on CPU and disk I/O (`man launchd.plist`); the relay uses little of either, and network I/O is not throttled. `Interactive` is the documented opt-out if that proves wrong.

- [ ] **Step 1: Failing tests** in `launchd_test.go`:
  - `TestRenderArgs`: the output contains `<string>/b/mellomting</string>`, `<string>serve</string>`, `<string>--config</string>` and `<string>/c/config.yaml</string>`, in that order.
  - `TestRenderExitTimeout`: grace 30s gives `<key>ExitTimeOut</key>\n\t<integer>40</integer>`; grace 0 gives `20`; grace 95s gives `105`.
  - `TestRenderEscapes`: `ConfigPath: "/Users/a & b/<c>/config.yaml"` gives output that contains `a &amp; b/&lt;c&gt;` and that `xml.Unmarshal` into a struct reading the `<plist>` accepts.
  - `TestRenderRejectsRelative`: `BinaryPath: "mellomting"` is an error.
  - `TestInstallRefusesSymlink`: a symlink at the plist path gives an error, and its target is unchanged.
  - `lint_darwin_test.go`, `TestRenderLints`: write the plist to `t.TempDir()` and run `plutil -lint`; skip when `plutil` is not on PATH.
- [ ] **Step 2:** Run `go test ./internal/launchd -v`. Expected: FAIL.
- [ ] **Step 3:** Implement `launchd.go`. Render with a fixed template and `xml.EscapeText` for each string; no plist library.
- [ ] **Step 4:** Wire `install.go`:
  - Add `--launchd` and `--config PATH`. `--config` is required with `--launchd`, made absolute, and must load with `config.Load`, so a broken configuration is caught before launchd restarts it in a loop.
  - Preflight (before copying the binary): `runtime.GOOS == "darwin"`, euid != 0 (message: "--launchd installs a per-user LaunchAgent; run it as that user"), `--systemd` not also given.
  - When `--prefix` was not given with `--launchd`, default it to `$HOME/.local`.
  - `GracePeriod` comes from `cfg.Shutdown.GracePeriod.Duration()`.
  - Next steps print:
    - `launchctl bootstrap gui/$(id -u) <plist>`
    - `launchctl kickstart -k gui/$(id -u)/mellomting` (restart after a config change)
    - `tail -f <log>`
  - Install does not run launchctl itself, matching `--systemd`, which does not start the service.
- [ ] **Step 5: Tests** in `install_test.go`:
  - `TestInstallLaunchdNeedsConfig`: exit 2 without `--config`.
  - `TestInstallLaunchdRefusedWithSystemd`: exit 2.
  - `TestInstallLaunchdNonDarwin`: exit 1 on non-darwin; skipped on darwin.
  - `TestLaunchdNextSteps`: the output contains `launchctl bootstrap gui/` and no `sudo`.
- [ ] **Step 6:** Run `go test ./internal/launchd ./cmd/mellomting -v -run 'Launchd|Render|Install'`, then `GOOS=linux go vet ./...`. Expected: PASS.
- [ ] **Step 7:** Commit: `add install --launchd for a per-user agent on macOS`.

### Task 4: Documentation

**Files:**
- Modify: `docs/OPERATIONS.md` (new "### Agent on macOS, without root" under Agents; installation mentions `--launchd`)
- Modify: `docs/CONFIGURATION.md` (`## Attach`: per-user default path)
- Modify: `AGENTS.md` (Current status: one sentence)

- [ ] **Step 1:** Write the OPERATIONS section. Cover:
  - the whole flow: download, `install --prefix ~/.local`, `init --edge ... --server`, `install --launchd --config`, `launchctl bootstrap`
  - the common local server ports (Ollama 11434, LM Studio 1234, `llama-server` and `mlx_lm.server` 8080) and that `--server` defaults to vLLM's 8000
  - sleep: the agent detaches while the Mac sleeps and reattaches on wake. Use `caffeinate -s` or run a second agent for the same model.
  - that `security.seatbelt.mode: required` fails when started inside another sandbox
  - that the log is not rotated
  - key rotation: replace `agent.key`, then `launchctl kickstart -k`
- [ ] **Step 2:** Run the doc commands by hand on a Mac against a loopback edge (`serve` with `agents.enabled: true` on `127.0.0.1`, plus `--insecure-edge` not needed for loopback). Confirm `agent attached` on the edge.
- [ ] **Step 3:** Commit: `document running an agent on macOS without root`.

## Outcome

Where the branch departed from this plan:

- Every command, not only `init`, picks its configuration without
  `--config` by one rule (PLAN §77a.1): root reads `/etc` only and never
  the environment; anyone else gets whichever of `/etc` and the per-user
  configuration exists, and is refused when both do. `init` writes the
  per-user directories for anyone but root, names an admin socket under
  `$XDG_STATE_HOME/mellomting` for a proxy, and refuses to create a second
  configuration beside a system one. `--user` remains as an explicit form.
  `install` defaults to `~/.local` without root, and `install --launchd`
  takes `--config` only to override that rule.
- A proxy opens `config.DefaultAdminSocket` unless configured otherwise,
  and gives it up with a warning where its directory is missing or not
  writable.
- The darwin rule against adopting a directory's group lives in
  `securefile.ServiceGroup`, so `key create` follows it as well as `init`.
- Generated configurations leave out the default sandbox section.
- The checks under "Unverified here" are still outstanding.
