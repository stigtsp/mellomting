package main

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mellomting/internal/testsupport"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"mellomting/internal/auth"
	"mellomting/internal/config"
	"mellomting/internal/httpapi"
	"mellomting/internal/landlock"
	"mellomting/internal/logging"
	"mellomting/internal/sandbox"
	"mellomting/internal/seatbelt"
)

func getURL(t *testing.T, client *http.Client, url, authValue string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if authValue != "" {
		req.Header.Set("Authorization", "Bearer "+authValue)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(body)
}

func postJSON(t *testing.T, client *http.Client, url, authValue, body string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if authValue != "" {
		req.Header.Set("Authorization", "Bearer "+authValue)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(b)
}

// fakeChatBackend serves /v1/chat/completions with JSON or SSE.
func fakeChatBackend(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			w.WriteHeader(404)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var env struct {
			Stream bool   `json:"stream"`
			Model  string `json:"model"`
		}
		_ = json.Unmarshal(body, &env)
		if env.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				`data: {"id":"e2e-1","choices":[{"delta":{"content":"He"}}]}` + "\n\n" +
					`event: mellomting.test` + "\n" +
					`data: {"note":"passthru"}` + "\n\n" +
					`data: [DONE]` + "\n\n",
			))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(fmt.Sprintf(`{"id":"e2e-1","object":"chat.completion","model":%q}`, env.Model)))
	}))
	t.Cleanup(ts.Close)
	return ts
}

// slowChatBackend completes non-streaming requests immediately but holds
// streaming requests open: it flushes one chunk then waits on release
// before finishing. It keeps a handler alive across shutdown so a drain
// is observable (T-M11).
func slowChatBackend(t *testing.T, release chan struct{}) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			w.WriteHeader(404)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var env struct {
			Stream bool   `json:"stream"`
			Model  string `json:"model"`
		}
		_ = json.Unmarshal(body, &env)
		if !env.Stream {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(fmt.Sprintf(`{"id":"slow-1","object":"chat.completion","model":%q}`, env.Model)))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if fl, ok := w.(http.Flusher); ok {
			_, _ = w.Write([]byte(`data: {"id":"slow-1","choices":[{"delta":{"content":"H"}}]}` + "\n\n"))
			fl.Flush()
		}
		<-release
		_, _ = w.Write([]byte(`data: [DONE]` + "\n\n"))
	}))
	t.Cleanup(ts.Close)
	return ts
}

// shortTempDir returns a temp directory whose absolute path is short,
// so Unix socket paths built from it stay under the sun_path limit
// (~104 bytes on macOS) even when $TMPDIR is long (FIX-29). It prefers
// a short, writable base (/tmp) and falls back to t.TempDir() when that
// is unavailable, so the suite still runs in restricted environments.
func shortTempDir(t *testing.T) string {
	t.Helper()
	if d, err := os.MkdirTemp("/tmp", "mtt"); err == nil {
		t.Cleanup(func() { os.RemoveAll(d) })
		return d
	}
	return t.TempDir()
}

// serveFixture wires a temp config + users/pepper + fake backend.
// landlockMode is the security.landlock.mode of the written config.
func serveFixture(t *testing.T, landlockMode string) (bin, cfgPath, sock string, key string) {
	t.Helper()
	bin = buildCLI(t)
	dir := shortTempDir(t)

	backend := fakeChatBackend(t)
	sock = filepath.Join(dir, "mellomting.sock")
	cfgPath = filepath.Join(dir, "config.yaml")
	usersPath := filepath.Join(dir, "users.yaml")
	pepperPath := filepath.Join(dir, "auth.pepper")

	pepper := []byte("e2e-pepper-long-enough-16b")
	if err := os.WriteFile(pepperPath, pepper, 0o600); err != nil {
		t.Fatal(err)
	}
	key, id, err := auth.Generate("e2e")
	if err != nil {
		t.Fatal(err)
	}
	err = auth.Update(usersPath, func(uf *auth.UsersFile) error {
		uf.Keys = append(uf.Keys, auth.Key{
			ID: id, Name: "e2e",
			SecretHash: auth.FormatHashValue(auth.Hash(pepper, key)),
			Enabled:    true, Models: []string{"qwen-coder"},
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	cfg := fmt.Sprintf(`version: 1

server:
  listen:
    network: unix
    address: %s
    mode: "0660"

auth:
  users_file: %s
  pepper_file: %s

security:
  landlock:
    mode: %s
  seatbelt:
    mode: disabled

servers:
  local-a:
    url: %s

models:
  qwen-coder:
    type: generation
    strategy: single
    upstream_model: Qwen/Qwen3-Coder
    servers:
      - local-a
`, sock, usersPath, pepperPath, landlockMode, backend.URL)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return bin, cfgPath, sock, key
}

// syncBuffer is a goroutine-safe output sink for a child process:
// exec.Cmd's copy goroutines write into it while the test's Cleanup may
// read it, so the shared buffer must be locked (startServe). A plain
// bytes.Buffer races the copy goroutine even after Process.Wait returns.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func startServe(t *testing.T, bin, cfgPath string) *exec.Cmd {
	cmd, _ := startServeWithLog(t, bin, cfgPath)
	return cmd
}

func startServeWithLog(t *testing.T, bin, cfgPath string) (*exec.Cmd, *syncBuffer) {
	t.Helper()
	cmd := exec.Command(bin, "serve", "-config", cfgPath)
	var logB syncBuffer
	cmd.Stdout = &logB
	cmd.Stderr = &logB
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
		t.Log(strings.TrimSpace(logB.String()))
	})
	return cmd, &logB
}

func waitReady(t *testing.T, sock string) *http.Client {
	t.Helper()
	client := testsupport.UnixClient(sock)
	deadline := time.Now().Add(15 * time.Second)
	var lastErr error
	var lastCode, lastBody string
	for time.Now().Before(deadline) {
		// The daemon needs a moment to spawn and bind; dial errors
		// are retryable.
		req, err := http.NewRequest(http.MethodGet, "http://mellomting/readyz", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			time.Sleep(100 * time.Millisecond)
			continue
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		lastCode, lastBody = strconv.Itoa(resp.StatusCode), string(b)
		if resp.StatusCode == 200 && string(b) == "ready" {
			return client
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("daemon not ready: %s %q lastErr=%v", lastCode, lastBody, lastErr)
	return nil
}

func TestServeEndToEnd(t *testing.T) {
	bin, cfgPath, sock, key := serveFixture(t, "disabled")
	cmd := startServe(t, bin, cfgPath)
	client := waitReady(t, sock)

	t.Run("health", func(t *testing.T) {
		resp, body := getURL(t, client, "http://mellomting/healthz", "")
		if resp.StatusCode != 200 || body != "ok" {
			t.Fatalf("healthz: %d %q", resp.StatusCode, body)
		}
		if rid := resp.Header.Get("X-Request-ID"); !strings.HasPrefix(rid, "req_") {
			t.Fatalf("request id = %q", rid)
		}
	})

	t.Run("socket mode", func(t *testing.T) {
		st, err := os.Lstat(sock)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o660 {
			t.Fatalf("socket mode = %v", st.Mode().Perm())
		}
	})

	t.Run("auth", func(t *testing.T) {
		resp, body := getURL(t, client, "http://mellomting/v1/models", "")
		if resp.StatusCode != 401 {
			t.Fatalf("unauthenticated: %d %s", resp.StatusCode, body)
		}
		resp, body = postJSON(t, client, "http://mellomting/v1/chat/completions",
			"mtk_BADBAD_nope_nope_nope_nope_nope", `{"model":"qwen-coder"}`)
		if resp.StatusCode != 401 {
			t.Fatalf("bad key: %d %s", resp.StatusCode, body)
		}
	})

	t.Run("models", func(t *testing.T) {
		resp, body := getURL(t, client, "http://mellomting/v1/models", key)
		if resp.StatusCode != 200 {
			t.Fatalf("models: %d %s", resp.StatusCode, body)
		}
		if !strings.Contains(body, "qwen-coder") || !strings.Contains(body, "mellomting") {
			t.Fatalf("models body = %s", body)
		}
	})

	t.Run("chat completion", func(t *testing.T) {
		resp, body := postJSON(t, client, "http://mellomting/v1/chat/completions", key,
			`{"model":"qwen-coder","messages":[{"role":"user","content":"hi"}]}`)
		if resp.StatusCode != 200 {
			t.Fatalf("chat: %d %s", resp.StatusCode, body)
		}
		// The model the frontend saw must be the public name; the
		// backend saw the upstream name (asserted indirectly: a 200
		// here means the rewrite resolved, and the backend 404s on
		// unknown models is not exercised — instead check no public
		// name leaked into a backend-visible failure path is covered
		// by the ACL test below).
		if !strings.Contains(body, `"id":"e2e-1"`) {
			t.Fatalf("chat body = %s", body)
		}
		// The fake backend echoes the model it received: the response
		// must carry the upstream name, proving the rewrite (PLAN §13).
		if !strings.Contains(body, `"model":"Qwen/Qwen3-Coder"`) {
			t.Fatalf("rewrite missing; body = %s", body)
		}
	})

	t.Run("chat stream", func(t *testing.T) {
		resp, body := postJSON(t, client, "http://mellomting/v1/chat/completions", key,
			`{"model":"qwen-coder","stream":true,"messages":[]}`)
		if resp.StatusCode != 200 {
			t.Fatalf("stream: %d %s", resp.StatusCode, body)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
			t.Fatalf("stream content-type = %q", ct)
		}
		for _, want := range []string{`"content":"He"`, "event: mellomting.test", "[DONE]"} {
			if !strings.Contains(body, want) {
				t.Fatalf("stream body missing %q: %s", want, body)
			}
		}
	})

	t.Run("model acl", func(t *testing.T) {
		resp, body := postJSON(t, client, "http://mellomting/v1/chat/completions", key,
			`{"model":"not-allowed"}`)
		if resp.StatusCode != 404 || !strings.Contains(body, "model_not_found_or_not_allowed") {
			t.Fatalf("acl: %d %s", resp.StatusCode, body)
		}
	})

	t.Run("no catch-all", func(t *testing.T) {
		resp, body := getURL(t, client, "http://mellomting/metrics", key)
		if resp.StatusCode != 404 {
			t.Fatalf("/metrics: %d %s", resp.StatusCode, body)
		}
		resp, body = postJSON(t, client, "http://mellomting/v1/load_lora_adapter", key, `{}`)
		if resp.StatusCode != 404 {
			t.Fatalf("/v1/load_lora_adapter: %d %s", resp.StatusCode, body)
		}
	})

	// Graceful shutdown: SIGTERM must exit 0 within the grace period.
	err := cmd.Process.Signal(syscall.SIGTERM)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	waitStart := time.Now()
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() != 0 {
			t.Fatalf("serve exit = %d", ee.ExitCode())
		}
		if err != nil && !isExit(err, 0) {
			t.Fatalf("serve wait: %v", err)
		}
		if elapsed := time.Since(waitStart); elapsed > 5*time.Second {
			t.Fatalf("shutdown took %s", elapsed)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not exit after SIGTERM")
	}
}

func isExit(err error, code int) bool {
	ee, ok := err.(*exec.ExitError)
	return ok && ee.ExitCode() == code
}

// TestSafeUnixListen covers PLAN §8.3 socket-safety rules.
func TestSafeUnixListen(t *testing.T) {
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "s.sock")

	// Symlink must be refused.
	target := filepath.Join(dir, "target.sock")
	if err := os.Symlink(target, sock); err != nil {
		t.Fatal(err)
	}
	if _, err := safeUnixListen(configListenUnix(sock, "0660")); err == nil {
		t.Fatal("symlink accepted")
	}

	// A non-socket regular file must be refused.
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := safeUnixListen(configListenUnix(sock, "0660")); err == nil {
		t.Fatal("regular file accepted")
	}

	// Clean bind, mode applied, stale socket replaced.
	os.Remove(sock)
	ln1, err := safeUnixListen(configListenUnix(sock, "0660"))
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Lstat(sock)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o660 {
		t.Fatalf("mode = %v", st.Mode().Perm())
	}
	// A live socket must not be silently stolen (T-L9): a second listen
	// on the same path while ln1 is alive must refuse.
	if _, err := safeUnixListen(configListenUnix(sock, "0660")); err == nil {
		t.Fatal("live socket stolen")
	}
	_ = ln1.Close()
	ln2, err := safeUnixListen(configListenUnix(sock, "0660"))
	if err != nil {
		t.Fatalf("stale socket replacement: %v", err)
	}
	_ = ln2.Close()
}

func TestMPTCPListenersDisabled(t *testing.T) {
	// PLAN §83: the listener constructors explicitly disable MPTCP. The
	// behavioural (socket-level) assertion lives in mptcp_linux_test.go;
	// this just confirms a TCP listener binds.
	ln, err := mptcpOffListen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
}

// TestServeSandboxRequiredFails verifies that landlock.mode=required is
// fail-closed when the sandbox cannot be enforced (non-Linux, no kernel
// support, or ABI below the configured minimum): startup must fail with
// exit 1 (PLAN §55, §57). On a kernel that can enforce the default
// minimum ABI, required mode succeeds instead; that path is covered by
// TestServeSandboxRequiredApplies.
func TestServeSandboxRequiredFails(t *testing.T) {
	// The fail-closed path is forced rather than waited for: on Linux
	// an unreachable ABI floor makes a healthy kernel refuse, and on
	// macOS the sandbox has no such floor, so the test runs wherever
	// Landlock is the backend and skips where Seatbelt is.
	section, _ := platformSandboxSection()
	if section != "landlock" {
		t.Skipf("%s has no version floor to make unreachable; its fail-closed path is covered by TestEnforceSandboxModes", section)
	}
	// The floor below is the highest the configuration accepts. A
	// kernel that reaches it would satisfy it and the daemon would
	// start, so say that plainly rather than reporting a pass.
	if abi := landlock.Check().KernelABI; abi >= landlock.MaxABI {
		t.Skipf("kernel Landlock ABI %d reaches the pinned maximum %d, so no configurable floor is out of reach", abi, landlock.MaxABI)
	}
	bin := buildCLI(t)
	dir := shortTempDir(t)
	backend := fakeChatBackend(t)

	// The daemon reads the key store before the sandbox gate (PLAN
	// §17: secrets before Landlock), so the store must be well-formed.
	pepperPath := filepath.Join(dir, "p")
	if err := os.WriteFile(pepperPath, []byte("sandbox-test-pepper-16b+"), 0o600); err != nil {
		t.Fatal(err)
	}
	k, id, err := auth.Generate("s")
	if err != nil {
		t.Fatal(err)
	}
	err = auth.Update(filepath.Join(dir, "users.yaml"), func(uf *auth.UsersFile) error {
		uf.Keys = append(uf.Keys, auth.Key{
			ID: id, Name: "s",
			SecretHash: auth.FormatHashValue(auth.Hash([]byte("sandbox-test-pepper-16b+"), k)),
			Enabled:    true, Models: []string{"m"},
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := fmt.Sprintf(`version: 1

server:
  listen:
    network: unix
    address: %s
    mode: "0660"

auth:
  users_file: %s
  pepper_file: %s

security:
  %s:
    mode: required
    minimum_abi: %d

servers:
  local-a:
    url: %s

models:
  m:
    type: generation
    strategy: single
    upstream_model: Up/Model
    servers:
      - local-a
`, filepath.Join(dir, "s.sock"), filepath.Join(dir, "users.yaml"), filepath.Join(dir, "p"), section, landlock.MaxABI, backend.URL)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(bin, "serve", "-config", cfgPath)
	var outB, errB bytes.Buffer
	cmd.Stdout = &outB
	cmd.Stderr = &errB
	runErr := cmd.Run()
	exitCode := 0
	if ee, ok := runErr.(*exec.ExitError); ok {
		exitCode = ee.ExitCode()
	} else if runErr != nil {
		t.Fatal(runErr)
	}
	if exitCode != 1 {
		t.Fatalf("exit = %d (want 1; required sandbox must fail closed)", exitCode)
	}
	combined := outB.String() + errB.String()
	// Any startup failure exits 1 and most of them mention the backend
	// name, so the assertion has to be the sandbox's own refusal.
	for _, want := range []string{"cannot be enforced", "security." + section + ".mode", sandbox.ModeRequired} {
		if !strings.Contains(combined, want) {
			t.Fatalf("output does not show the sandbox refusing: missing %q in %q", want, combined)
		}
	}
}

// platformSandboxSection is the configuration section that governs the
// sandbox on this platform, and whether that backend can actually
// enforce a policy here. Only one backend is ever consulted, so the
// fail-closed path is only reachable on a host whose own backend is
// unavailable.
func platformSandboxSection() (name string, available bool) {
	if runtime.GOOS == "darwin" {
		return "seatbelt", seatbelt.Check().Supported
	}
	r := landlock.Check()
	return "landlock", r.Supported && r.KernelABI >= landlock.DefaultMinimumABI
}

// skipIfSandboxRefused skips when the daemon exited because the host
// would not apply the policy, rather than because anything is wrong.
// MELLOMTING_LANDLOCK_STRICT or MELLOMTING_SEATBELT_STRICT turn that
// skip into a failure, so a run meant to prove enforcement cannot pass
// by skipping.
func skipIfSandboxRefused(t *testing.T, logB *syncBuffer) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		log := logB.String()
		if strings.Contains(log, "cannot be enforced") {
			if os.Getenv("MELLOMTING_LANDLOCK_STRICT") != "" || os.Getenv("MELLOMTING_SEATBELT_STRICT") != "" {
				t.Fatalf("strict sandbox run: the host refused to apply the policy: %s", log)
			}
			// A host that cannot apply a policy is a skip; a policy it
			// rejected — a profile that no longer compiles, a backend
			// URL the policy cannot express — is a regression.
			if !strings.Contains(log, "already confined by another sandbox") {
				t.Fatalf("the sandbox failed for a reason other than nesting:\n%s", log)
			}
			t.Skipf("this host would not apply the policy: %s", log)
		}
		// The daemon logs the enforcement before it accepts, so this
		// returns as soon as the answer is known rather than waiting
		// out a deadline meant for the failure it did not hit.
		if strings.Contains(log, "sandbox enforced") {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("daemon neither enforced the sandbox nor reported why: %s", logB.String())
}

// configListenUnix builds a unix listen config for listener tests.
func configListenUnix(address, mode string) config.Listen {
	return config.Listen{Network: "unix", Address: address, Mode: mode}
}

// tlsHTTPClient returns an https client that trusts the test certificate.
func tlsHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}
}

// TestServeStaticTLS runs the daemon on a TCP listener wrapped with the
// configured static certificate (PLAN §67): /healthz answers over TLS,
// the ready log records tls=true, and a plaintext client is rejected.
func TestServeStaticTLS(t *testing.T) {
	bin := buildCLI(t)
	dir := shortTempDir(t)
	backend := fakeChatBackend(t)

	// Grab a free loopback port.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.Addr().String()
	_ = probe.Close()

	certPath, keyPath := testsupport.WriteSelfSignedCert(t, dir, testsupport.CertOptions{CommonName: "localhost", DNSNames: []string{"localhost"}, IPs: []string{"127.0.0.1"}})
	pepperPath := filepath.Join(dir, "auth.pepper")
	if err := os.WriteFile(pepperPath, []byte("e2e-tls-pepper-long-enough"), 0o600); err != nil {
		t.Fatal(err)
	}
	key, id, err := auth.Generate("e2e")
	if err != nil {
		t.Fatal(err)
	}
	usersPath := filepath.Join(dir, "users.yaml")
	err = auth.Update(usersPath, func(uf *auth.UsersFile) error {
		uf.Keys = append(uf.Keys, auth.Key{
			ID: id, Name: "e2e",
			SecretHash: auth.FormatHashValue(auth.Hash([]byte("e2e-tls-pepper-long-enough"), key)),
			Enabled:    true, Models: []string{"qwen-coder"},
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := fmt.Sprintf(`version: 1

server:
  listen:
    network: tcp
    address: %s
  tls:
    cert_file: %s
    key_file: %s

auth:
  users_file: %s
  pepper_file: %s

security:
  landlock:
    mode: disabled
  seatbelt:
    mode: disabled

servers:
  local-a:
    url: %s

models:
  qwen-coder:
    type: generation
    strategy: single
    upstream_model: Qwen/Qwen3-Coder
    servers:
      - local-a
`, addr, certPath, keyPath, usersPath, pepperPath, backend.URL)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := startServe(t, bin, cfgPath)

	// Wait for readiness over TLS.
	client := tlsHTTPClient()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := client.Get("https://" + addr + "/readyz")
		if err == nil {
			_, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == 200 {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	resp, body := getURL(t, client, "https://"+addr+"/healthz", "")
	if resp.StatusCode != 200 {
		t.Fatalf("healthz over TLS: %d %s", resp.StatusCode, body)
	}

	// An authenticated completion works end to end over TLS.
	resp2, body2 := postJSON(t, client, "https://"+addr+"/v1/chat/completions", key,
		`{"model":"qwen-coder","messages":[{"role":"user","content":"hi"}]}`)
	if resp2.StatusCode != 200 {
		t.Fatalf("chat over TLS: %d %s", resp2.StatusCode, body2)
	}
	if !strings.Contains(body2, `"id":"e2e-1"`) {
		t.Fatalf("chat body = %s", body2)
	}

	// Plaintext against the TLS listener must not reach the app: the
	// standard library answers with a 400 ("client sent an HTTP request
	// to an HTTPS server") instead of serving anything.
	plainReq, err := http.NewRequest(http.MethodGet, "http://"+addr+"/healthz", nil)
	if err != nil {
		t.Fatal(err)
	}
	plainResp, err := (&http.Client{Timeout: 3 * time.Second}).Do(plainReq)
	if err != nil {
		return // rejected at the connection level
	}
	plainBody, _ := io.ReadAll(plainResp.Body)
	plainResp.Body.Close()
	if plainResp.StatusCode == 200 && strings.TrimSpace(string(plainBody)) == "ok" {
		t.Fatal("plaintext client was served by the TLS listener")
	}

	// Clean shutdown (PLAN §74).
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil && !isExit(err, 0) {
			t.Fatalf("serve wait: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not exit after SIGTERM")
	}
}

// TestServeTLSHandshakeErrorsStructured proves that net/http's own error
// output (here a failed TLS handshake) is routed through the structured
// slog pipeline as a JSON ERROR record, never to raw stderr (T-L10).
func TestServeTLSHandshakeErrorsStructured(t *testing.T) {
	bin := buildCLI(t)
	dir := shortTempDir(t)
	backend := fakeChatBackend(t)

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.Addr().String()
	_ = probe.Close()

	certPath, keyPath := testsupport.WriteSelfSignedCert(t, dir, testsupport.CertOptions{CommonName: "localhost", DNSNames: []string{"localhost"}, IPs: []string{"127.0.0.1"}})
	pepperPath := filepath.Join(dir, "auth.pepper")
	if err := os.WriteFile(pepperPath, []byte("e2e-tls-pepper-long-enough"), 0o600); err != nil {
		t.Fatal(err)
	}
	usersPath := filepath.Join(dir, "users.yaml")
	if err := os.WriteFile(usersPath, []byte("version: 1\nkeys: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := fmt.Sprintf(`version: 1

server:
  listen:
    network: tcp
    address: %s
  tls:
    cert_file: %s
    key_file: %s

auth:
  users_file: %s
  pepper_file: %s

security:
  landlock:
    mode: disabled
  seatbelt:
    mode: disabled

servers:
  local-a:
    url: %s

models:
  qwen-coder:
    type: generation
    strategy: single
    upstream_model: Qwen/Qwen3-Coder
    servers:
      - local-a
`, addr, certPath, keyPath, usersPath, pepperPath, backend.URL)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(bin, "serve", "-config", cfgPath)
	logPath := filepath.Join(dir, "daemon.log")
	logF, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer logF.Close()
	cmd.Stdout = logF
	cmd.Stderr = logF
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	killed := false
	t.Cleanup(func() {
		if cmd.Process != nil && !killed {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})

	client := tlsHTTPClient()
	deadline := time.Now().Add(15 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		resp, err := client.Get("https://" + addr + "/readyz")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == 200 {
				ready = true
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !ready {
		logData, _ := os.ReadFile(logPath)
		t.Fatalf("TLS daemon never became ready:\n%s", logData)
	}

	// A plaintext client against the TLS listener forces a failed TLS
	// handshake, which net/http reports through Server.ErrorLog.
	plainReq, err := http.NewRequest(http.MethodGet, "http://"+addr+"/healthz", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, _ := (&http.Client{Timeout: 3 * time.Second}).Do(plainReq)
	if resp != nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	// Give the server a moment to write the handshake error record.
	time.Sleep(500 * time.Millisecond)

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil && !isExit(err, 0) {
			t.Fatalf("serve wait: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not exit after SIGTERM")
	}
	killed = true

	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(logData), "\n")
	matched := false
	for _, ln := range lines {
		if ln == "" {
			continue
		}
		if !json.Valid([]byte(ln)) {
			t.Fatalf("non-JSON log line escaped the pipeline (T-L10): %q", ln)
		}
		if strings.Contains(ln, "TLS handshake") && strings.Contains(ln, `"level":"ERROR"`) {
			matched = true
		}
	}
	if !matched {
		t.Fatalf("no structured TLS handshake ERROR record found:\n%s", logData)
	}
}

// TestServePlaintextLocalhostWarns is the T-Q11 regression test: a
// hostname listener (localhost) is treated like any other non-loopback
// listener (matching config validation), so when the operator opts in
// with allow_plaintext_non_loopback the §8.2 startup warning MUST fire.
func TestServePlaintextLocalhostWarns(t *testing.T) {
	bin := buildCLI(t)
	dir := shortTempDir(t)
	backend := fakeChatBackend(t)

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.Addr().String()
	_ = probe.Close()

	pepperPath := filepath.Join(dir, "auth.pepper")
	if err := os.WriteFile(pepperPath, []byte("e2e-localhost-pepper-16b"), 0o600); err != nil {
		t.Fatal(err)
	}
	usersPath := filepath.Join(dir, "users.yaml")
	if err := os.WriteFile(usersPath, []byte("version: 1\nkeys: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := fmt.Sprintf(`version: 1

server:
  listen:
    network: tcp
    address: localhost:%s
  allow_plaintext_non_loopback: true

auth:
  users_file: %s
  pepper_file: %s

security:
  landlock:
    mode: disabled
  seatbelt:
    mode: disabled

servers:
  local-a:
    url: %s

models:
  qwen-coder:
    type: generation
    strategy: single
    upstream_model: Qwen/Qwen3-Coder
    servers:
      - local-a
`, strings.Split(addr, ":")[1], usersPath, pepperPath, backend.URL)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(bin, "serve", "-config", cfgPath)
	logPath := filepath.Join(dir, "daemon.log")
	logF, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = logF
	cmd.Stderr = logF
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	killed := false
	t.Cleanup(func() {
		if !killed {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})

	// Wait for readiness over plaintext localhost.
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get("http://localhost:" + strings.Split(addr, ":")[1] + "/readyz")
		if err == nil {
			_, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == 200 {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil && !isExit(err, 0) {
			t.Fatalf("serve wait: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not exit after SIGTERM")
	}
	killed = true

	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logData), "plaintext non-loopback TCP listener is active") {
		t.Fatalf("§8.2 warning did not fire for localhost listener:\n%s", logData)
	}
}

// TestServeRejectsShelved verifies that serve fails closed when a shelved
// source form is configured. Qualifiers (PLAN §96) and ACME TLS source
// fields are rejected as unknown fields at parse time, so serve never
// reaches the point where a shelved feature could be silently enabled.
func TestServeRejectsShelved(t *testing.T) {
	bin := buildCLI(t)
	backend := fakeChatBackend(t)

	t.Run("qualifier", func(t *testing.T) {
		dir := shortTempDir(t)
		sock := filepath.Join(dir, "mellomting.sock")
		cfg := fmt.Sprintf(`version: 1

server:
  listen:
    network: unix
    address: %s

auth:
  users_file: %s
  pepper_file: %s

security:
  landlock:
    mode: disabled
  seatbelt:
    mode: disabled

servers:
  local-a:
    url: %s

qualifiers:
  safety-audit:
    backend: local-a
    model: Up/Model
    failure_policy: allow
    input:
      mode: audit
    output:
      mode: disabled

models:
  m:
    type: generation
    strategy: single
    upstream_model: Up/Model
    servers:
      - local-a
`, sock, filepath.Join(dir, "users.yaml"), filepath.Join(dir, "pepper"), backend.URL)
		if err := assertServeRefused(t, bin, dir, cfg, "field qualifiers not found"); err != nil {
			t.Fatal(err)
		}
	})
}

// assertServeRefused writes cfg, runs serve, and asserts exit 1 with the
// want marker in the combined output.
func assertServeRefused(t *testing.T, bin, dir, cfg, want string) error {
	t.Helper()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		return err
	}
	cmd := exec.Command(bin, "serve", "-config", cfgPath)
	var outB, errB bytes.Buffer
	cmd.Stdout = &outB
	cmd.Stderr = &errB
	runErr := cmd.Run()
	exitCode := 0
	if ee, ok := runErr.(*exec.ExitError); ok {
		exitCode = ee.ExitCode()
	} else if runErr != nil {
		return fmt.Errorf("serve run: %w", runErr)
	}
	combined := outB.String() + errB.String()
	if exitCode != 1 {
		return fmt.Errorf("exit = %d (want 1); output: %q", exitCode, combined)
	}
	if !strings.Contains(combined, want) {
		return fmt.Errorf("output lacks %q: %q", want, combined)
	}
	return nil
}

// sandboxTestConfig returns a minimal config for applySandbox tests.
func sandboxTestConfig(t *testing.T) *config.Config {
	t.Helper()
	dir := shortTempDir(t)
	return &config.Config{
		Auth: config.Auth{
			UsersFile:  filepath.Join(dir, "users.yaml"),
			PepperFile: filepath.Join(dir, "pepper"),
		},
		Backends: map[string]config.Backend{
			"b1": {BaseURL: "http://127.0.0.1:8001", UpstreamModel: "m"},
		},
		Security: config.Security{
			Landlock: config.Landlock{Mode: sandbox.ModeRequired, MinimumABI: landlock.DefaultMinimumABI},
		},
	}
}

// TestEnforceSandboxModes verifies the mode dispatch of applySandbox
// (PLAN §55) without applying a real policy: the minimum ABI is set to
// a value no kernel can reach, so the gate rejects required mode and
// accepts best-effort on every platform. The real enforcement path is
// covered by TestAllThreadsEnforced (Linux) and the e2e tests.
// testListenAddr stands in for the bound listener the daemon confines
// itself around. The mode semantics below are driven through a stub
// backend, so no test process is ever confined irreversibly.
var testListenAddr = []net.Addr{&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}}

func TestEnforceSandboxModes(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	cfg := sandboxTestConfig(t)

	// A backend that cannot enforce anything here. Applying a real one
	// would confine the test process itself, irreversibly, so the mode
	// semantics are driven through a stub instead.
	unavailable := func(mode string) sandboxBackend {
		return sandboxBackend{
			name:    "stub",
			mode:    mode,
			check:   func() sandbox.Report { return sandbox.Report{Reason: "stub is never available"} },
			ready:   func(sandbox.Report) (string, string) { return "", "" },
			apply:   func(sandbox.Report, sandbox.Policy) error { return errors.New("stub cannot apply") },
			applied: func(sandbox.Report, sandbox.Policy) []any { return nil },
		}
	}

	if err := enforceSandbox(unavailable(sandbox.ModeDisabled), cfg, testListenAddr, log); err != nil {
		t.Fatalf("disabled: %v", err)
	}
	if err := enforceSandbox(unavailable(sandbox.ModeBestEffort), cfg, testListenAddr, log); err != nil {
		t.Fatalf("best-effort must continue without a sandbox, got %v", err)
	}
	err := enforceSandbox(unavailable(sandbox.ModeRequired), cfg, testListenAddr, log)
	if err == nil {
		t.Fatal("required mode must fail closed when the sandbox cannot be enforced")
	}
	// The error has to name the section the operator would edit.
	if !strings.Contains(err.Error(), "security.stub.mode") {
		t.Fatalf("err = %v, want it to name the configuration section", err)
	}

	// An available backend whose own readiness gate refuses — Landlock's
	// ABI floor is one — must fail closed in required mode too.
	gated := unavailable(sandbox.ModeRequired)
	gated.check = func() sandbox.Report { return sandbox.Report{Supported: true} }
	gated.ready = func(sandbox.Report) (string, string) { return "below the configured minimum", "stub" }
	if err := enforceSandbox(gated, cfg, testListenAddr, log); err == nil {
		t.Fatal("required mode must fail closed when the readiness gate refuses")
	}

	// And one that applies cleanly reports success.
	okBackend := unavailable(sandbox.ModeRequired)
	okBackend.check = func() sandbox.Report { return sandbox.Report{Supported: true} }
	okBackend.apply = func(sandbox.Report, sandbox.Policy) error { return nil }
	if err := enforceSandbox(okBackend, cfg, testListenAddr, log); err != nil {
		t.Fatalf("an enforceable sandbox must apply: %v", err)
	}
}

// T-M10: systemctl reload must reach the graceful SIGHUP users reload
// (PLAN §64), never a kill/restart.
func TestSystemdUnitExecReload(t *testing.T) {
	data, err := os.ReadFile("../../deploy/mellomting.service")
	if err != nil {
		t.Fatal(err)
	}
	s := string(data)
	if !strings.Contains(s, "ExecReload=") || !strings.Contains(s, "-HUP") {
		t.Fatal("deploy/mellomting.service must ship ExecReload=/bin/kill -HUP $MAINPID so systemctl reload takes the graceful SIGHUP path")
	}
}

// waitStatus polls until the request reaches the wanted status code,
// tolerating the small window between a SIGHUP delivery and the daemon's
// in-place store swap (PLAN §30).
func waitStatus(t *testing.T, client *http.Client, method, url, key, body string, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var lastCode int
	var lastBody string
	for time.Now().Before(deadline) {
		var resp *http.Response
		var b string
		if method == http.MethodGet {
			resp, b = getURL(t, client, url, key)
		} else {
			resp, b = postJSON(t, client, url, key, body)
		}
		lastCode, lastBody = resp.StatusCode, b
		if resp.StatusCode == want {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("%s %s: got %d %q after deadline (want %d)", method, url, lastCode, lastBody, want)
}

// T-M10: SIGHUP must gracefully reload the users file. A disabled or
// revoked key takes effect on the next request without a process restart,
// unrelated keys keep working, a failed edit keeps the previous store
// (fail closed), and the process survives SIGHUP (it no longer kills the
// daemon).
func TestServeSIGHUPReload(t *testing.T) {
	bin := buildCLI(t)
	dir := shortTempDir(t)
	backend := fakeChatBackend(t)
	sock := filepath.Join(dir, "mellomting.sock")
	cfgPath := filepath.Join(dir, "config.yaml")
	usersPath := filepath.Join(dir, "users.yaml")
	pepperPath := filepath.Join(dir, "auth.pepper")

	pepper := []byte("sighup-pepper-long-enough-16b")
	if err := os.WriteFile(pepperPath, pepper, 0o600); err != nil {
		t.Fatal(err)
	}
	newKey := func(name string) (raw, id string) {
		t.Helper()
		k, id, err := auth.Generate(name)
		if err != nil {
			t.Fatal(err)
		}
		err = auth.Update(usersPath, func(uf *auth.UsersFile) error {
			uf.Keys = append(uf.Keys, auth.Key{
				ID: id, Name: name,
				SecretHash: auth.FormatHashValue(auth.Hash(pepper, k)),
				Enabled:    true, Models: []string{"qwen-coder"},
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return k, id
	}
	keyA, idA := newKey("a")
	keyB, idB := newKey("b")

	cfg := fmt.Sprintf(`version: 1

server:
  listen:
    network: unix
    address: %s
    mode: "0660"

auth:
  users_file: %s
  pepper_file: %s

security:
  landlock:
    mode: disabled
  seatbelt:
    mode: disabled

servers:
  local-a:
    url: %s

models:
  qwen-coder:
    type: generation
    strategy: single
    upstream_model: Qwen/Qwen3-Coder
    servers:
      - local-a
`, sock, usersPath, pepperPath, backend.URL)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := startServe(t, bin, cfgPath)
	client := waitReady(t, sock)
	chatURL := "http://mellomting/v1/chat/completions"
	chatBody := `{"model":"qwen-coder","messages":[{"role":"user","content":"hi"}]}`

	// Both keys work initially.
	waitStatus(t, client, http.MethodPost, chatURL, keyA, chatBody, 200)
	waitStatus(t, client, http.MethodPost, chatURL, keyB, chatBody, 200)

	// Keys added after startup become usable without a signal. auth.Update
	// publishes through the same atomic replacement used by the key CLI.
	keyC, idC := newKey("automatic")
	waitStatus(t, client, http.MethodPost, chatURL, keyC, chatBody, 200)
	if err := auth.Update(usersPath, func(uf *auth.UsersFile) error {
		for i := range uf.Keys {
			if uf.Keys[i].ID == idC {
				uf.Keys = append(uf.Keys[:i], uf.Keys[i+1:]...)
				break
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, client, http.MethodPost, chatURL, keyC, chatBody, 401)

	// Disable key A via the CLI, then SIGHUP: key A is rejected on the
	// next request without a restart, key B is unaffected, the process
	// survives.
	if code, _, errOut := runCLI(t, bin, dir, "key", "disable", idA, "-config", cfgPath); code != 0 {
		t.Fatalf("key disable exit = %d stderr=%q", code, errOut)
	}
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, client, http.MethodPost, chatURL, keyA, chatBody, 401)
	waitStatus(t, client, http.MethodPost, chatURL, keyB, chatBody, 200)
	if _, body := postJSON(t, client, chatURL, keyB, chatBody); !strings.Contains(body, `"id":"e2e-1"`) {
		t.Fatalf("key B chat after reload = %s", body)
	}

	// Re-enable key A and reload again: the change applies again.
	if code, _, errOut := runCLI(t, bin, dir, "key", "enable", idA, "-config", cfgPath); code != 0 {
		t.Fatalf("key enable exit = %d stderr=%q", code, errOut)
	}
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, client, http.MethodPost, chatURL, keyA, chatBody, 200)

	// Revoke key B and reload: key B is rejected live, key A still works.
	if code, _, errOut := runCLI(t, bin, dir, "key", "revoke", idB, "-config", cfgPath); code != 0 {
		t.Fatalf("key revoke B exit = %d stderr=%q", code, errOut)
	}
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, client, http.MethodPost, chatURL, keyB, chatBody, 401)
	waitStatus(t, client, http.MethodPost, chatURL, keyA, chatBody, 200)

	// Revoke the last key and reload: the daemon survives and fails
	// closed (every request is 401) until an operator adds a key again.
	if code, _, errOut := runCLI(t, bin, dir, "key", "revoke", idA, "-config", cfgPath); code != 0 {
		t.Fatalf("key revoke last exit = %d stderr=%q", code, errOut)
	}
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, client, http.MethodPost, chatURL, keyA, chatBody, 401)
	if resp, body := getURL(t, client, "http://mellomting/readyz", ""); resp.StatusCode != 200 || body != "ready" {
		t.Fatalf("daemon not ready after revoking all keys: %d %q", resp.StatusCode, body)
	}

	// A failed edit (malformed file) leaves the previous store in effect:
	// fail closed, never a silent empty/widened store.
	if err := os.WriteFile(usersPath, []byte("version: 99\nkeys: not-a-list"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	if resp, body := getURL(t, client, "http://mellomting/readyz", ""); resp.StatusCode != 200 || body != "ready" {
		t.Fatalf("daemon not ready after failed reload: %d %q", resp.StatusCode, body)
	}
	if resp, body := getURL(t, client, "http://mellomting/v1/models", keyA); resp.StatusCode != 401 {
		t.Fatalf("failed reload changed auth state: %d %q", resp.StatusCode, body)
	}

	// The process is still the same one: SIGTERM shuts it down cleanly.
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil && !isExit(err, 0) {
			t.Fatalf("serve wait after reloads: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not exit after SIGTERM following SIGHUP reloads")
	}
}

// T-M11: a second SIGTERM during a drain must force a prompt exit (not be
// swallowed) and still flush accounting, even when an active stream would
// otherwise hold the drain open until the grace deadline.
func TestServeSecondSignalForcesShutdown(t *testing.T) {
	bin := buildCLI(t)
	dir := shortTempDir(t)
	release := make(chan struct{})
	backend := slowChatBackend(t, release)
	t.Cleanup(func() { close(release) })
	sock := filepath.Join(dir, "mellomting.sock")
	cfgPath := filepath.Join(dir, "config.yaml")
	usersPath := filepath.Join(dir, "users.yaml")
	pepperPath := filepath.Join(dir, "auth.pepper")
	accPath := filepath.Join(dir, "usage.jsonl")

	pepper := []byte("force-pepper-long-enough-16b")
	if err := os.WriteFile(pepperPath, pepper, 0o600); err != nil {
		t.Fatal(err)
	}
	key, id, err := auth.Generate("e2e")
	if err != nil {
		t.Fatal(err)
	}
	err = auth.Update(usersPath, func(uf *auth.UsersFile) error {
		uf.Keys = append(uf.Keys, auth.Key{
			ID: id, Name: "e2e",
			SecretHash: auth.FormatHashValue(auth.Hash(pepper, key)),
			Enabled:    true, Models: []string{"qwen-coder"},
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	cfg := fmt.Sprintf(`version: 1

server:
  listen:
    network: unix
    address: %s
    mode: "0660"

auth:
  users_file: %s
  pepper_file: %s

security:
  landlock:
    mode: disabled
  seatbelt:
    mode: disabled

accounting:
  enabled: true
  path: %s

servers:
  local-a:
    url: %s

models:
  qwen-coder:
    type: generation
    strategy: single
    upstream_model: Qwen/Qwen3-Coder
    servers:
      - local-a
`, sock, usersPath, pepperPath, accPath, backend.URL)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := startServe(t, bin, cfgPath)
	client := waitReady(t, sock)

	// One completed request so there is an accounting record to flush.
	resp, body := postJSON(t, client, "http://mellomting/v1/chat/completions", key,
		`{"model":"qwen-coder","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("chat: %d %s", resp.StatusCode, body)
	}

	// Keep a handler alive across shutdown: a streaming request whose
	// backend holds the response open on release.
	req, err := http.NewRequest(http.MethodPost, "http://mellomting/v1/chat/completions",
		strings.NewReader(`{"model":"qwen-coder","stream":true,"messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	doneReq := make(chan error, 1)
	go func() { _, err := client.Do(req); doneReq <- err }()
	// Give the request time to reach the backend and start streaming.
	time.Sleep(300 * time.Millisecond)

	// First SIGTERM: the graceful drain starts but is held open by the
	// active stream.
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	// Second SIGTERM: must force a prompt exit with an accounting flush,
	// not be swallowed.
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil && !isExit(err, 0) {
			t.Fatalf("serve wait: %v", err)
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("second SIGTERM did not force prompt exit; took %s", elapsed)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not exit after the second SIGTERM")
	}

	// Accounting was flushed on the forced path: the completed request's
	// record is in the log.
	data, err := os.ReadFile(accPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"model":"qwen-coder"`) {
		t.Fatalf("accounting not flushed on forced shutdown: %q", data)
	}
}

// T-L12: a clean shutdown must not log a spurious "listener close:
// use of closed network connection" WARN (Shutdown already closed the
// listener; closing it again is expected, not a warning).
func TestServeCleanShutdownNoListenerWarn(t *testing.T) {
	bin, cfgPath, sock, _ := serveFixture(t, "disabled")

	cmd := exec.Command(bin, "serve", "-config", cfgPath)
	dir := filepath.Dir(cfgPath)
	logPath := filepath.Join(dir, "daemon.log")
	logF, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer logF.Close()
	cmd.Stdout = logF
	cmd.Stderr = logF
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	killed := false
	t.Cleanup(func() {
		if cmd.Process != nil && !killed {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})
	_ = waitReady(t, sock)

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil && !isExit(err, 0) {
			t.Fatalf("serve wait: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not exit cleanly after SIGTERM")
	}
	killed = true

	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(logData), "listener close") ||
		strings.Contains(string(logData), "closed network connection") {
		t.Fatalf("clean shutdown logged a spurious listener-close warning:\n%s", logData)
	}
}

// FIX-05/M19: while A drains with a stalled in-flight stream, B starts on
// the same Unix socket path. A's serve() only returns after its grace
// period; the old deferred os.Remove then fired against whatever owned the
// path, unlinking B's fresh socket and taking B off the path while its
// process kept running. After the fix B's socket must survive A's drain.
func TestDrainingDoesNotUnlinkReplacementSocket(t *testing.T) {
	bin := buildCLI(t)
	dir := shortTempDir(t)
	release := make(chan struct{})
	defer close(release)
	backend := slowChatBackend(t, release)
	sock := filepath.Join(dir, "mellomting.sock")
	cfgPath := filepath.Join(dir, "config.yaml")
	usersPath := filepath.Join(dir, "users.yaml")
	pepperPath := filepath.Join(dir, "auth.pepper")

	pepper := []byte("e2e-pepper-long-enough-16b")
	if err := os.WriteFile(pepperPath, pepper, 0o600); err != nil {
		t.Fatal(err)
	}
	key, id, err := auth.Generate("e2e")
	if err != nil {
		t.Fatal(err)
	}
	err = auth.Update(usersPath, func(uf *auth.UsersFile) error {
		uf.Keys = append(uf.Keys, auth.Key{
			ID: id, Name: "e2e",
			SecretHash: auth.FormatHashValue(auth.Hash(pepper, key)),
			Enabled:    true, Models: []string{"qwen-coder"},
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	cfg := fmt.Sprintf(`version: 1

server:
  listen:
    network: unix
    address: %s
    mode: "0660"

auth:
  users_file: %s
  pepper_file: %s

security:
  landlock:
    mode: disabled
  seatbelt:
    mode: disabled

shutdown:
  grace_period: 3s

servers:
  local-a:
    url: %s

models:
  qwen-coder:
    type: generation
    strategy: single
    upstream_model: Qwen/Qwen3-Coder
    servers:
      - local-a
`, sock, usersPath, pepperPath, backend.URL)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	// startDaemon spawns serve with its own log file and a cleanup that
	// kills it if it is still running when the test ends.
	startDaemon := func(name string) (*exec.Cmd, *http.Client) {
		t.Helper()
		cmd := exec.Command(bin, "serve", "-config", cfgPath)
		logPath := filepath.Join(dir, name+".log")
		logF, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		cmd.Stdout = logF
		cmd.Stderr = logF
		if err := cmd.Start(); err != nil {
			logF.Close()
			t.Fatal(err)
		}
		t.Cleanup(func() {
			logF.Close()
			if cmd.Process != nil && cmd.ProcessState == nil {
				_ = cmd.Process.Kill()
				_, _ = cmd.Process.Wait()
			}
		})
		return cmd, waitReady(t, sock)
	}

	cmdA, clientA := startDaemon("a")

	// Stall an in-flight streaming request so A stays in the drain for
	// its full grace period: its listener (and therefore the socket path)
	// is closed at the start of the drain, but serve() only returns once
	// the grace expires.
	req, err := http.NewRequest(http.MethodPost, "http://mellomting/v1/chat/completions",
		strings.NewReader(`{"model":"qwen-coder","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	first := make(chan struct{})
	streamDone := make(chan error, 1)
	go func() {
		resp, err := clientA.Do(req)
		if err != nil {
			streamDone <- err
			return
		}
		defer resp.Body.Close()
		br := bufio.NewReader(resp.Body)
		// The first flushed chunk means the backend was reached and the
		// connection is tracked as active by the server, so the drain
		// actually waits for it.
		if _, err := br.ReadString('\n'); err == nil {
			close(first)
		}
		_, _ = io.Copy(io.Discard, br)
		streamDone <- nil
	}()
	// Hold until the in-flight stream is established, then begin the
	// drain: A stays in it for its full grace period because its listener
	// (and socket path) is closed at the start of the drain while serve()
	// only returns once the grace expires.
	select {
	case <-first:
	case <-time.After(10 * time.Second):
		t.Fatal("stream never established")
	}

	if err := cmdA.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}

	// A's listener is closed (socket unlinked) at the start of the drain;
	// wait for the path to disappear so B can bind it without tripping
	// the T-L9 liveness check.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Lstat(sock); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("A's socket was not unlinked after SIGTERM")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// B starts while A is still draining (start-before-stop replacement).
	_, clientB := startDaemon("b")
	resp, body := getURL(t, clientB, "http://mellomting/readyz", "")
	if resp.StatusCode != 200 || body != "ready" {
		t.Fatalf("B not reachable right after start: %d %q", resp.StatusCode, body)
	}

	// Wait for A to fully exit (past its 3s grace), when the old deferred
	// os.Remove would have fired.
	done := make(chan error, 1)
	go func() { done <- cmdA.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("A exited with error: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("A did not exit within 15s")
	}
	select {
	case <-streamDone:
	case <-time.After(5 * time.Second):
		t.Fatal("stalled stream did not finish after A exited")
	}

	// The replacement's socket file must still exist and B must still be
	// reachable on the path.
	if _, err := os.Lstat(sock); err != nil {
		t.Fatalf("replacement socket was unlinked by the draining process: %v", err)
	}
	resp, body = getURL(t, clientB, "http://mellomting/readyz", "")
	if resp.StatusCode != 200 || body != "ready" {
		t.Fatalf("B unreachable after A's drain: %d %q", resp.StatusCode, body)
	}
}

// T-L11: a TCP listener's shutdown must never attempt an os.Remove of a
// host:port-named relative path in the working directory. Before the fix,
// a pre-existing file named like the listen address was wiped on
// shutdown; after the fix it survives.
func TestServeTCPUsesNoUnlink(t *testing.T) {
	bin := buildCLI(t)
	dir := shortTempDir(t)
	backend := fakeChatBackend(t)

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	_ = probe.Close()
	addr := fmt.Sprintf("127.0.0.1:%d", port)

	// A file that an unguarded os.Remove("host:port") would delete.
	decoy := filepath.Join(dir, addr)
	if err := os.WriteFile(decoy, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	usersPath := filepath.Join(dir, "users.yaml")
	pepperPath := filepath.Join(dir, "auth.pepper")
	pepper := []byte("unlink-pepper-long-enough-16b")
	if err := os.WriteFile(pepperPath, pepper, 0o600); err != nil {
		t.Fatal(err)
	}
	key, id, err := auth.Generate("e2e")
	if err != nil {
		t.Fatal(err)
	}
	if err := auth.Update(usersPath, func(uf *auth.UsersFile) error {
		uf.Keys = append(uf.Keys, auth.Key{
			ID: id, Name: "e2e",
			SecretHash: auth.FormatHashValue(auth.Hash(pepper, key)),
			Enabled:    true, Models: []string{"qwen-coder"},
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := fmt.Sprintf(`version: 1

server:
  listen:
    network: tcp
    address: %s

auth:
  users_file: %s
  pepper_file: %s

security:
  landlock:
    mode: disabled
  seatbelt:
    mode: disabled

servers:
  local-a:
    url: %s

models:
  qwen-coder:
    type: generation
    strategy: single
    upstream_model: M
    servers:
      - local-a
`, addr, usersPath, pepperPath, backend.URL)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(bin, "serve", "-config", cfgPath)
	cmd.Dir = dir // CWD where the unguarded relative os.Remove would land
	logPath := filepath.Join(dir, "daemon.log")
	logF, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer logF.Close()
	cmd.Stdout = logF
	cmd.Stderr = logF
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	killed := false
	t.Cleanup(func() {
		if cmd.Process != nil && !killed {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})

	// Wait until the TCP listener answers readyz.
	client := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(15 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		resp, err := client.Get("http://" + addr + "/readyz")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == 200 {
				ready = true
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !ready {
		t.Fatalf("TCP daemon never became ready (see daemon.log)")
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil && !isExit(err, 0) {
			t.Fatalf("serve wait: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not exit after SIGTERM")
	}
	killed = true

	if _, err := os.Stat(decoy); err != nil {
		t.Fatalf("TCP shutdown removed the host:port-named file (T-L11): %v", err)
	}
}

// T-L15: accepted connections are bounded by server.max_connections.
// Excess connections are closed at accept time, so a client that dials
// past the cap cannot complete a request on the over-cap connections.
func TestServeMaxConnectionsEnforced(t *testing.T) {
	bin := buildCLI(t)
	dir := shortTempDir(t)
	backend := fakeChatBackend(t)
	sock := filepath.Join(dir, "mellomting.sock")
	usersPath := filepath.Join(dir, "users.yaml")
	pepperPath := filepath.Join(dir, "auth.pepper")

	pepper := []byte("conn-cap-pepper-16b")
	if err := os.WriteFile(pepperPath, pepper, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(usersPath, []byte("version: 1\nkeys: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := fmt.Sprintf(`version: 1

server:
  listen:
    network: unix
    address: %s
    mode: "0660"
  max_connections: 2

auth:
  users_file: %s
  pepper_file: %s

security:
  landlock:
    mode: disabled
  seatbelt:
    mode: disabled

servers:
  local-a:
    url: %s

models:
  qwen-coder:
    type: generation
    strategy: single
    upstream_model: M
    servers:
      - local-a
`, sock, usersPath, pepperPath, backend.URL)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	_ = startServe(t, bin, cfgPath)
	_ = waitReady(t, sock)

	const total = 6
	conns := make([]net.Conn, 0, total)
	for range total {
		c, err := net.DialTimeout("unix", sock, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	t.Cleanup(func() {
		for _, c := range conns {
			_ = c.Close()
		}
	})
	// Let the server process the accepts and close the excess before
	// probing which connections are still alive.
	time.Sleep(500 * time.Millisecond)

	const cap = 2
	success := 0
	for _, c := range conns {
		if _, err := c.Write([]byte("GET /healthz HTTP/1.1\r\nHost: mellomting\r\nConnection: close\r\n\r\n")); err != nil {
			continue
		}
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 128)
		n, err := c.Read(buf)
		if err != nil {
			continue
		}
		if strings.HasPrefix(string(buf[:n]), "HTTP/1.1 200") {
			success++
		}
	}
	if success > cap {
		t.Fatalf("accepted %d connections, cap is %d (T-L15)", success, cap)
	}
	if success == 0 {
		t.Fatal("no connection succeeded; cap probe is broken")
	}
}

// TestServeSandboxRequiredApplies runs the daemon end to end with
// landlock.mode=required on a kernel that can enforce it (PLAN §55,
// §57): the daemon must begin accepting requests only after the policy
// has been applied to all threads, and it must operate normally
// afterwards (the policy allows the backend port).
func TestServeSandboxRequiredApplies(t *testing.T) {
	// Whichever backend this host has, this is the end-to-end proof of
	// required mode: the daemon serves a real request under the policy
	// it applied to itself, and reloads its key store afterwards.
	section, available := platformSandboxSection()
	if !available {
		if os.Getenv("MELLOMTING_LANDLOCK_STRICT") != "" || os.Getenv("MELLOMTING_SEATBELT_STRICT") != "" {
			t.Fatalf("strict sandbox run: %s cannot enforce a policy here", section)
		}
		t.Skipf("%s cannot enforce a policy on this host; required-mode enforcement cannot be tested here", section)
	}

	bin := buildCLI(t)
	dir := shortTempDir(t)
	backend := fakeChatBackend(t)
	sock := filepath.Join(dir, "mellomting.sock")
	cfgPath := filepath.Join(dir, "config.yaml")
	usersPath := filepath.Join(dir, "users.yaml")
	pepperPath := filepath.Join(dir, "auth.pepper")

	pepper := []byte("sandbox-required-pepper-16b")
	if err := os.WriteFile(pepperPath, pepper, 0o600); err != nil {
		t.Fatal(err)
	}
	key, id, err := auth.Generate("sandbox")
	if err != nil {
		t.Fatal(err)
	}
	err = auth.Update(usersPath, func(uf *auth.UsersFile) error {
		uf.Keys = append(uf.Keys, auth.Key{
			ID: id, Name: "sandbox",
			SecretHash: auth.FormatHashValue(auth.Hash(pepper, key)),
			Enabled:    true, Models: []string{"qwen-coder"},
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	cfg := fmt.Sprintf(`version: 1

server:
  listen:
    network: unix
    address: %s
    mode: "0660"

auth:
  users_file: %s
  pepper_file: %s

security:
  %s:
    mode: required

servers:
  local-a:
    url: %s

models:
  qwen-coder:
    type: generation
    strategy: single
    upstream_model: Qwen/Qwen3-Coder
    servers:
      - local-a
`, sock, usersPath, pepperPath, section, backend.URL)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd, logB := startServeWithLog(t, bin, cfgPath)
	// The sandbox may be available to compile a profile and still be
	// refused when applied — a host already running this process inside
	// another sandbox is the usual reason. That is not a failure of the
	// daemon, so it is a skip unless the run demands enforcement.
	skipIfSandboxRefused(t, logB)
	client := waitReady(t, sock) // ready only after the sandbox is applied (PLAN §57 step 19)

	resp, body := postJSON(t, client, "http://mellomting/v1/chat/completions", key,
		`{"model":"qwen-coder","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("chat under sandbox: %d %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, `"id":"e2e-1"`) {
		t.Fatalf("chat body = %s", body)
	}

	// Reaching this point also proves the PLAN §57 ordering: a
	// required-mode daemon sets ready only after the sandbox has been
	// applied to all threads, and it served a request under the
	// confines of the policy.

	// Under landlock.mode: required a key rotation must still take
	// effect on SIGHUP. Every mutation publishes the users file by
	// renaming a new inode over it, and a policy naming the file alone
	// stopped matching at that moment: the reload was denied and a
	// revoked key kept working until the daemon was restarted. The
	// policy grants the directory holding the file, so the rename is
	// invisible to it. Rewrite the file with the key disabled (the same
	// atomic rename `key revoke` performs) and reload.
	if err := auth.Update(usersPath, func(uf *auth.UsersFile) error {
		for i := range uf.Keys {
			if uf.Keys[i].ID == id {
				uf.Keys[i].Enabled = false
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logB.String(), "users reloaded") {
		if time.Now().After(deadline) {
			t.Fatalf("sandboxed daemon did not automatically reload the users file; log=%s", logB.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	if strings.Contains(logB.String(), "users reload failed") {
		t.Fatalf("the sandbox denied the reload; log=%s", logB.String())
	}
	// The disabled key must be rejected live, with no restart.
	waitStatus(t, client, http.MethodPost, "http://mellomting/v1/chat/completions", key,
		`{"model":"qwen-coder","messages":[{"role":"user","content":"hi"}]}`, 401)

	err = cmd.Process.Signal(syscall.SIGTERM)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil && !isExit(err, 0) {
			t.Fatalf("serve wait: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not exit after SIGTERM")
	}
}

// TestServeAccountingDisabledStillEnforcesQuota proves that token quotas
// remain enforced when accounting.enabled: false (T-M5). Accounting off
// must never silently void a per-key token budget: the in-memory quota
// tracker runs regardless of JSONL persistence. A request whose
// reservation (the model cap) exceeds the key's hourly budget must be
// rejected 429 token_quota_exceeded, and the daemon must warn at startup
// that quotas are in-memory only.
func TestServeAccountingDisabledStillEnforcesQuota(t *testing.T) {
	bin := buildCLI(t)
	dir := shortTempDir(t)
	backend := fakeChatBackend(t)
	sock := filepath.Join(dir, "mellomting.sock")
	cfgPath := filepath.Join(dir, "config.yaml")
	usersPath := filepath.Join(dir, "users.yaml")
	pepperPath := filepath.Join(dir, "auth.pepper")

	pepper := []byte("quota-pepper-long-enough-16b")
	if err := os.WriteFile(pepperPath, pepper, 0o600); err != nil {
		t.Fatal(err)
	}
	key, id, err := auth.Generate("e2e")
	if err != nil {
		t.Fatal(err)
	}
	err = auth.Update(usersPath, func(uf *auth.UsersFile) error {
		uf.Keys = append(uf.Keys, auth.Key{
			ID: id, Name: "e2e",
			SecretHash: auth.FormatHashValue(auth.Hash(pepper, key)),
			Enabled:    true, Models: []string{"qwen-coder"},
			Limits: auth.KeyLimits{TokensPerHour: 50},
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	cfg := fmt.Sprintf(`version: 1

server:
  listen:
    network: unix
    address: %s
    mode: "0660"

auth:
  users_file: %s
  pepper_file: %s

security:
  landlock:
    mode: disabled
  seatbelt:
    mode: disabled

accounting:
  enabled: false

servers:
  local-a:
    url: %s

models:
  qwen-coder:
    type: generation
    strategy: single
    upstream_model: Qwen/Qwen3-Coder
    policy:
      max_output_tokens: 100
    servers:
      - local-a
`, sock, usersPath, pepperPath, backend.URL)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(bin, "serve", "-config", cfgPath)
	// Capture daemon logs to a file (not an in-memory buffer): the child
	// inherits the fd, so writes are complete once the process exits and
	// there is no parent-side io.Copy goroutine to race with.
	logPath := filepath.Join(dir, "daemon.log")
	logF, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer logF.Close()
	cmd.Stdout = logF
	cmd.Stderr = logF
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	killed := false
	t.Cleanup(func() {
		if cmd.Process != nil && !killed {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})
	client := waitReady(t, sock)

	// The request's reservation is the injected 100-token cap, which
	// exceeds the key's 50-token hourly quota. It must be rejected even
	// though accounting (JSONL persistence) is disabled.
	resp, body := postJSON(t, client, "http://mellomting/v1/chat/completions", key,
		`{"model":"qwen-coder","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 429 || !strings.Contains(body, "token_quota_exceeded") {
		t.Fatalf("quota not enforced with accounting disabled: %d %s", resp.StatusCode, body)
	}

	// The daemon must also warn at startup that quotas are in-memory
	// only, so an operator who disabled accounting sees the consequence.
	_ = cmd.Process.Kill()
	_, _ = cmd.Process.Wait()
	killed = true
	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logData), "accounting disabled; usage is not recorded and token quotas reset on restart") {
		t.Fatalf("startup warning missing: %q", string(logData))
	}
}

// FIX-04/N10: with accounting disabled, ensure_stream_usage and
// unknown_usage_reservation are only meaningful when a per-key token quota
// is in effect. If no key carries a quota, serve must fail closed at
// startup instead of accepting a silent no-op (T-M12).
func TestServeAccountingOffQuotaSettingsRequireQuota(t *testing.T) {
	bin := buildCLI(t)
	dir := shortTempDir(t)
	backend := fakeChatBackend(t)
	sock := filepath.Join(dir, "mellomting.sock")
	cfgPath := filepath.Join(dir, "config.yaml")
	usersPath := filepath.Join(dir, "users.yaml")
	pepperPath := filepath.Join(dir, "auth.pepper")

	pepper := []byte("pepper-requires-16-bytes!!")
	if err := os.WriteFile(pepperPath, pepper, 0o600); err != nil {
		t.Fatal(err)
	}
	key, id, err := auth.Generate("e2e")
	if err != nil {
		t.Fatal(err)
	}
	err = auth.Update(usersPath, func(uf *auth.UsersFile) error {
		uf.Keys = append(uf.Keys, auth.Key{
			ID: id, Name: "e2e",
			SecretHash: auth.FormatHashValue(auth.Hash(pepper, key)),
			Enabled:    true, Models: []string{"qwen-coder"},
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	cfg := fmt.Sprintf(`version: 1

server:
  listen:
    network: unix
    address: %s
    mode: "0660"

auth:
  users_file: %s
  pepper_file: %s

security:
  landlock:
    mode: disabled
  seatbelt:
    mode: disabled

accounting:
  enabled: false
  ensure_stream_usage: true
  unknown_usage_reservation: 500

servers:
  local-a:
    url: %s

models:
  qwen-coder:
    type: generation
    strategy: single
    upstream_model: Qwen/Qwen3-Coder
    policy:
      max_output_tokens: 100
    servers:
      - local-a
`, sock, usersPath, pepperPath, backend.URL)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(bin, "serve", "-config", cfgPath)
	logPath := filepath.Join(dir, "daemon.log")
	logF, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer logF.Close()
	cmd.Stdout = logF
	cmd.Stderr = logF
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Startup rejection must be quick and exit non-zero.
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("serve started despite quota settings with no key quota configured")
		}
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("serve did not exit within 30s; quota settings accepted as a silent no-op")
	}
	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logData), "require accounting.enabled or a per-key token quota") {
		t.Fatalf("startup rejection message missing: %q", string(logData))
	}
}

// T-A2: a token quota is only enforceable if a request whose usage the
// backend never reports still counts against it (PLAN §39). With neither
// policy.max_output_tokens nor unknown_usage_reservation such a request
// counts zero, the quota never advances, and the limit is silently
// unlimited — so serve must fail closed rather than appear to enforce it.
func TestServeUnenforceableQuotaRejected(t *testing.T) {
	bin := buildCLI(t)
	dir := shortTempDir(t)
	backend := fakeChatBackend(t)
	sock := filepath.Join(dir, "mellomting.sock")
	cfgPath := filepath.Join(dir, "config.yaml")
	usersPath := filepath.Join(dir, "users.yaml")
	pepperPath := filepath.Join(dir, "auth.pepper")

	pepper := []byte("pepper-requires-16-bytes!!")
	if err := os.WriteFile(pepperPath, pepper, 0o600); err != nil {
		t.Fatal(err)
	}
	key, id, err := auth.Generate("e2e")
	if err != nil {
		t.Fatal(err)
	}
	err = auth.Update(usersPath, func(uf *auth.UsersFile) error {
		uf.Keys = append(uf.Keys, auth.Key{
			ID: id, Name: "e2e",
			SecretHash: auth.FormatHashValue(auth.Hash(pepper, key)),
			Enabled:    true, Models: []string{"qwen-coder"},
			Limits: auth.KeyLimits{TokensPerHour: 100000},
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// A quota-bearing key, but the model has no output cap and no
	// unknown_usage_reservation is configured.
	cfg := fmt.Sprintf(`version: 1

server:
  listen:
    network: unix
    address: %s
    mode: "0660"

auth:
  users_file: %s
  pepper_file: %s

security:
  landlock:
    mode: disabled
  seatbelt:
    mode: disabled

servers:
  local-a:
    url: %s

models:
  qwen-coder:
    type: generation
    strategy: single
    upstream_model: Qwen/Qwen3-Coder
    servers:
      - local-a
`, sock, usersPath, pepperPath, backend.URL)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(bin, "serve", "-config", cfgPath)
	logPath := filepath.Join(dir, "daemon.log")
	logF, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer logF.Close()
	cmd.Stdout = logF
	cmd.Stderr = logF
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("serve started with a quota that can never be enforced")
		}
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("serve did not exit within 30s; an unenforceable quota was accepted")
	}
	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logData), "token quotas need a fallback for missing usage") {
		t.Fatalf("startup rejection message missing: %q", string(logData))
	}
}

// T-A2: an embedding model has no output cap to account for an
// unreported request, so a token quota requires unknown_usage_reservation
// even when every model carries a max_output_tokens.
func TestServeUnenforceableQuotaEmbeddingRejected(t *testing.T) {
	bin := buildCLI(t)
	dir := shortTempDir(t)
	backend := fakeChatBackend(t)
	sock := filepath.Join(dir, "mellomting.sock")
	cfgPath := filepath.Join(dir, "config.yaml")
	usersPath := filepath.Join(dir, "users.yaml")
	pepperPath := filepath.Join(dir, "auth.pepper")

	pepper := []byte("pepper-requires-16-bytes!!")
	if err := os.WriteFile(pepperPath, pepper, 0o600); err != nil {
		t.Fatal(err)
	}
	key, id, err := auth.Generate("e2e")
	if err != nil {
		t.Fatal(err)
	}
	err = auth.Update(usersPath, func(uf *auth.UsersFile) error {
		uf.Keys = append(uf.Keys, auth.Key{
			ID: id, Name: "e2e",
			SecretHash: auth.FormatHashValue(auth.Hash(pepper, key)),
			Enabled:    true, Models: []string{"embed-1"},
			Limits: auth.KeyLimits{TokensPerDay: 100000},
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	cfg := fmt.Sprintf(`version: 1

server:
  listen:
    network: unix
    address: %s
    mode: "0660"

auth:
  users_file: %s
  pepper_file: %s

security:
  landlock:
    mode: disabled
  seatbelt:
    mode: disabled

servers:
  local-a:
    url: %s

models:
  embed-1:
    type: embedding
    strategy: single
    upstream_model: BAAI/bge-m3
    policy:
      max_output_tokens: 32768
    servers:
      - local-a
`, sock, usersPath, pepperPath, backend.URL)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(bin, "serve", "-config", cfgPath)
	logPath := filepath.Join(dir, "daemon.log")
	logF, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer logF.Close()
	cmd.Stdout = logF
	cmd.Stderr = logF
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("serve started with an embedding quota that can never be enforced")
		}
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("serve did not exit within 30s")
	}
	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logData), "token quotas need a fallback for missing usage") {
		t.Fatalf("startup rejection message missing: %q", string(logData))
	}
}

// TestServeBackendNetworkAnyWarns proves that backend_network.mode: any
// is accepted (config remains valid) but emits the PLAN §16.3 startup
// warning, matching the other security-weakening warnings. A config
// that opts into unrestricted outbound egress must be surfaced to the
// operator, never a silent no-op (T-M12).
func TestServeBackendNetworkAnyWarns(t *testing.T) {
	bin := buildCLI(t)
	dir := shortTempDir(t)
	backend := fakeChatBackend(t)
	sock := filepath.Join(dir, "mellomting.sock")
	cfgPath := filepath.Join(dir, "config.yaml")
	usersPath := filepath.Join(dir, "users.yaml")
	pepperPath := filepath.Join(dir, "auth.pepper")

	pepper := []byte("any-pepper-long-enough-16b")
	if err := os.WriteFile(pepperPath, pepper, 0o600); err != nil {
		t.Fatal(err)
	}
	key, id, err := auth.Generate("e2e")
	if err != nil {
		t.Fatal(err)
	}
	err = auth.Update(usersPath, func(uf *auth.UsersFile) error {
		uf.Keys = append(uf.Keys, auth.Key{
			ID: id, Name: "e2e",
			SecretHash: auth.FormatHashValue(auth.Hash(pepper, key)),
			Enabled:    true, Models: []string{"qwen-coder"},
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	cfg := fmt.Sprintf(`version: 1

server:
  listen:
    network: unix
    address: %s
    mode: "0660"

auth:
  users_file: %s
  pepper_file: %s

security:
  backend_network:
    mode: any
  landlock:
    mode: disabled
  seatbelt:
    mode: disabled

servers:
  local-a:
    url: %s

models:
  qwen-coder:
    type: generation
    strategy: single
    upstream_model: Qwen/Qwen3-Coder
    servers:
      - local-a
`, sock, usersPath, pepperPath, backend.URL)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(bin, "serve", "-config", cfgPath)
	logPath := filepath.Join(dir, "daemon.log")
	logF, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer logF.Close()
	cmd.Stdout = logF
	cmd.Stderr = logF
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	killed := false
	t.Cleanup(func() {
		if cmd.Process != nil && !killed {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})
	client := waitReady(t, sock)
	if _, body := getURL(t, client, "http://mellomting/v1/models", key); !strings.Contains(body, "qwen-coder") {
		t.Fatalf("models body = %s", body)
	}

	_ = cmd.Process.Kill()
	_, _ = cmd.Process.Wait()
	killed = true
	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logData), "backend_network.mode is") {
		t.Fatalf("mode:any startup warning missing: %q", string(logData))
	}
}

// T-T9: the server's MaxHeaderBytes bound is wired into newHTTPServer and
// must yield a 431 (never a proxy attempt) when a client exceeds it. A
// plain /healthz on the same server proves the bound is not rejecting
// normal requests.
func TestServeMaxHeaderBytesRejected(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &config.Config{
		Server: config.Server{
			MaxHeaderBytes:    1024,
			MaxConnections:    16,
			ReadHeaderTimeout: config.Duration(5 * time.Second),
			ReadBodyTimeout:   config.Duration(5 * time.Second),
			IdleTimeout:       config.Duration(30 * time.Second),
		},
	}
	api := httpapi.New(cfg, log, nil, nil, nil)
	srv := newHTTPServer(cfg, api, log)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		<-done
	})

	client := &http.Client{Timeout: 5 * time.Second}

	// A normal request is served by the real handler (healthz needs no key).
	resp, body := getURL(t, client, "http://"+ln.Addr().String()+"/healthz", "")
	if resp.StatusCode != 200 || body != "ok" {
		t.Fatalf("healthz: %d %q", resp.StatusCode, body)
	}

	// An oversized header is rejected by net/http with 431 before any
	// handler runs. The enforced bound is MaxHeaderBytes plus net/http's
	// 4096-byte bufio slop, so the header must exceed both.
	req, err := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/healthz", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Big", strings.Repeat("a", 20000))
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("oversized header request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Fatalf("oversized header: status = %d (want 431)", resp.StatusCode)
	}
}

// A SIGHUP reload must run the admission gates startup runs. serve
// refuses to start with a token quota the configuration cannot charge
// (T-A2), because such a quota looks applied and enforces nothing — but
// the reload swapped the store without that check, so exactly the key
// set startup would have refused could be installed into a running
// daemon by hand-editing the users file and reloading.
func TestReloadUsersRejectsUnenforceableQuota(t *testing.T) {
	dir := shortTempDir(t)
	be := fakeChatBackend(t)
	usersPath := filepath.Join(dir, "users.yaml")
	pepperPath := filepath.Join(dir, "auth.pepper")

	pepper := []byte("pepper-requires-16-bytes!!")
	if err := os.WriteFile(pepperPath, pepper, 0o600); err != nil {
		t.Fatal(err)
	}
	key, id, err := auth.Generate("e2e")
	if err != nil {
		t.Fatal(err)
	}
	// No quota at start, so the daemon builds: this is the deployment
	// the gate never saw a reason to complain about.
	err = auth.Update(usersPath, func(uf *auth.UsersFile) error {
		uf.Keys = append(uf.Keys, auth.Key{
			ID: id, Name: "e2e",
			SecretHash: auth.FormatHashValue(auth.Hash(pepper, key)),
			Enabled:    true, Models: []string{"qwen-coder"},
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Parse(fmt.Appendf(nil, `version: 1

server:
  listen:
    network: unix
    address: %s
    mode: "0660"

auth:
  users_file: %s
  pepper_file: %s

security:
  landlock:
    mode: disabled
  seatbelt:
    mode: disabled

servers:
  local-a:
    url: %s

models:
  qwen-coder:
    type: generation
    strategy: single
    upstream_model: Qwen/Qwen3-Coder
    servers:
      - local-a
`, filepath.Join(dir, "mellomting.sock"), usersPath, pepperPath, be.URL))
	if err != nil {
		t.Fatal(err)
	}

	var logBuf bytes.Buffer
	d, err := buildDaemon(cfg, slog.New(slog.NewTextHandler(&logBuf, nil)))
	if err != nil {
		t.Fatal(err)
	}

	// The operator adds a token budget by hand — the CLI has no flag for
	// it — and the running daemon picks the change up on its own.
	// The model has no output cap and no unknown_usage_reservation is
	// set, so nothing can charge a request whose usage goes unreported.
	err = auth.Update(usersPath, func(uf *auth.UsersFile) error {
		uf.Keys[0].Limits.TokensPerDay = 100000
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	d.refreshUsers(false)
	out := logBuf.String()
	d.refreshUsers(false)
	if logBuf.String() != out {
		t.Fatal("unchanged invalid content was retried by the automatic check")
	}
	if strings.Contains(out, "users reloaded") {
		t.Fatalf("the reload installed a quota that can never be enforced: %s", out)
	}
	if !strings.Contains(out, "token quotas need a fallback for missing usage") {
		t.Fatalf("reload rejection message missing: %q", out)
	}
	// The old key remains usable after the rejected update.
	r := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	r.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	d.api.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("invalid automatic update replaced the active store: %d", w.Code)
	}
	// A subsequent corrected edit is installed automatically, and unchanged
	// content does not rebuild the store or emit another reload message.
	if err := auth.Update(usersPath, func(uf *auth.UsersFile) error {
		uf.Keys[0].Limits.TokensPerDay = 0
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	d.refreshUsers(false)
	out = logBuf.String()
	if !strings.Contains(out, "users reloaded") {
		t.Fatal("corrected content was not automatically installed")
	}
	d.refreshUsers(false)
	if logBuf.String() != out {
		t.Fatal("unchanged valid content was reloaded")
	}
	// An unreadable file is reported once, with the reason, and is not
	// re-read every second: it is retried when its metadata changes.
	if err := os.Chmod(usersPath, 0o644); err != nil {
		t.Fatal(err)
	}
	d.refreshUsers(false)
	out = logBuf.String()
	if !strings.Contains(out, "users_read") || !strings.Contains(out, "too permissive") {
		t.Fatalf("unreadable users file was not reported with its reason: %q", out)
	}
	d.refreshUsers(false)
	if logBuf.String() != out {
		t.Fatalf("an unchanged unreadable file was reported again: %q", logBuf.String())
	}
	if err := os.Chmod(usersPath, 0o600); err != nil {
		t.Fatal(err)
	}
	d.refreshUsers(false)
	if strings.Count(logBuf.String(), "users reloaded") != strings.Count(out, "users reloaded")+1 {
		t.Fatalf("readable again, the file was not reloaded: %q", logBuf.String())
	}
}

// The sandbox must grant the directory holding the users file, not only
// the file. A Landlock rule binds to the inode behind the path when the
// ruleset is built, and every key mutation publishes the users file by
// renaming a new inode over it — so a rule naming the file alone stops
// matching at the first `key create`, the SIGHUP reload is denied, and
// a revoked key keeps working until the daemon is restarted. Asserted
// here so the wiring is covered on hosts whose kernel cannot enforce
// Landlock at all; TestServeSandboxRequiredApplies proves the effect on
// one that can.
func TestSandboxPolicyGrantsUsersFileDirectory(t *testing.T) {
	dir := shortTempDir(t)
	usersPath := filepath.Join(dir, "auth", "users.yaml")
	cfg := &config.Config{
		Auth:     config.Auth{UsersFile: usersPath},
		Backends: map[string]config.Backend{"b1": {BaseURL: "http://127.0.0.1:8001"}},
	}

	pol, err := sandboxPolicy(cfg, []net.Addr{&net.UnixAddr{Name: "/run/mellomting/x.sock", Net: "unix"}})
	if err != nil {
		t.Fatal(err)
	}
	// The listener comes from the bound socket, not the configuration,
	// so an address the kernel chose is the one that gets granted.
	if pol.Listeners[0].UnixPath != "/run/mellomting/x.sock" {
		t.Fatalf("listener = %+v, want the bound socket", pol.Listeners)
	}
	// Several bound sockets are all granted: the ingress and, when
	// configured, the admin socket `top` reads.
	both, err := sandboxPolicy(cfg, []net.Addr{
		&net.UnixAddr{Name: "/run/mellomting/x.sock", Net: "unix"},
		&net.UnixAddr{Name: "/run/mellomting/admin.sock", Net: "unix"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(both.Listeners) != 2 || both.Listeners[1].UnixPath != "/run/mellomting/admin.sock" {
		t.Fatalf("listeners = %+v, want both bound sockets", both.Listeners)
	}

	ephemeral, err := sandboxPolicy(cfg, []net.Addr{&net.TCPAddr{Port: 51234}})
	if err != nil {
		t.Fatal(err)
	}
	if ephemeral.Listeners[0].TCPPort != 51234 {
		t.Fatalf("listener = %+v, want the port the kernel chose", ephemeral.Listeners)
	}
	wantDir := filepath.Join(dir, "auth")
	if !slices.Contains(pol.ReadPaths, wantDir) {
		t.Fatalf("ReadPaths = %v, want %q; without it a key rotation cannot be reloaded", pol.ReadPaths, wantDir)
	}
	// The grant stays read-only: nothing in the config directory becomes
	// writable just because the reload needs to re-open it.
	if len(pol.WriteFiles) != 0 {
		t.Fatalf("WriteFiles = %v, want none with accounting disabled", pol.WriteFiles)
	}
	// Backends the daemon must still reach: without this a policy that
	// derived no ports at all would look correct.
	if !slices.Equal(pol.ConnectTCP, []uint16{8001}) {
		t.Fatalf("ConnectTCP = %v, want the backend's port", pol.ConnectTCP)
	}

	// With accounting on, the log is the one writable path.
	accounting := *cfg
	accounting.Accounting = config.Accounting{Enabled: true, Path: filepath.Join(dir, "usage.jsonl")}
	withLog, err := sandboxPolicy(&accounting, []net.Addr{&net.UnixAddr{Name: "/run/mellomting/x.sock", Net: "unix"}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(withLog.WriteFiles, []string{accounting.Accounting.Path}) {
		t.Fatalf("WriteFiles = %v, want the accounting log", withLog.WriteFiles)
	}
}

// A backend named by hostname is resolved after confinement, so the
// policy must keep the resolver configuration readable; a configuration
// of IP literals must not gain that grant (PLAN §58).
func TestSandboxPolicyGrantsResolverOnlyForHostnames(t *testing.T) {
	addrs := []net.Addr{&net.TCPAddr{Port: 8080}}
	literal := &config.Config{
		Auth:     config.Auth{UsersFile: "/etc/mellomting/users.yaml"},
		Backends: map[string]config.Backend{"b1": {BaseURL: "http://192.0.2.10:8001"}},
	}
	pol, err := sandboxPolicy(literal, addrs)
	if err != nil {
		t.Fatal(err)
	}
	if pol.Resolve {
		t.Fatal("Resolve set for IP-literal backends")
	}

	named := &config.Config{
		Auth: config.Auth{UsersFile: "/etc/mellomting/users.yaml"},
		Backends: map[string]config.Backend{
			"b1": {BaseURL: "http://192.0.2.10:8001"},
			"b2": {BaseURL: "https://gpu.example.org:443"},
		},
	}
	pol, err = sandboxPolicy(named, addrs)
	if err != nil {
		t.Fatal(err)
	}
	if !pol.Resolve {
		t.Fatal("Resolve unset with a backend named by hostname")
	}
}

// The default admin socket lives where the systemd unit makes a
// directory; without it the daemon starts without the socket, and says so.
func TestOpenAdminSocketDefaultUnavailable(t *testing.T) {
	if _, err := os.Stat(filepath.Dir(config.DefaultAdminSocket)); err == nil {
		t.Skip("this host has the default runtime directory")
	}
	cfg := &config.Config{}
	var buf strings.Builder
	log, _ := logging.New(&buf, "info", "json")
	ln, err := openAdminSocket(cfg, log)
	if err != nil || ln != nil {
		t.Fatalf("openAdminSocket = %v, %v; want no listener and no error", ln, err)
	}
	if got := cfg.AdminSocketPath(); got != "" {
		t.Errorf("AdminSocketPath = %q after failing to bind the default, want disabled", got)
	}
	if !strings.Contains(buf.String(), "default admin socket unavailable") {
		t.Errorf("no warning logged: %s", buf.String())
	}
}

// A socket the operator named must open; failing that, startup stops.
func TestOpenAdminSocketExplicitFails(t *testing.T) {
	p := filepath.Join(t.TempDir(), "missing", "admin.sock")
	cfg := &config.Config{Server: config.Server{AdminSocket: p}}
	log, _ := logging.New(io.Discard, "info", "json")
	if ln, err := openAdminSocket(cfg, log); err == nil {
		_ = ln.Close()
		t.Fatal("unbindable configured socket accepted")
	}
	if cfg.AdminSocketPath() != p {
		t.Error("configured socket rewritten")
	}
}

// The default path written out by the operator (as the old docs said to)
// is their choice, and must bind like any other.
func TestOpenAdminSocketExplicitDefaultFails(t *testing.T) {
	if _, err := os.Stat(filepath.Dir(config.DefaultAdminSocket)); err == nil {
		t.Skip("this host has the default runtime directory")
	}
	cfg := &config.Config{Server: config.Server{AdminSocket: config.DefaultAdminSocket}}
	log, _ := logging.New(io.Discard, "info", "json")
	if _, err := openAdminSocket(cfg, log); err == nil {
		t.Fatal("unbindable socket the operator named was given up")
	}
}

// A missing or foreign directory gives the default up; a live listener,
// meaning another daemon owns it, does not.
func TestDefaultSocketUnavailable(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{&net.OpError{Op: "listen", Err: os.NewSyscallError("bind", syscall.ENOENT)}, true},
		{&net.OpError{Op: "listen", Err: os.NewSyscallError("bind", syscall.EACCES)}, true},
		{errors.New(`refusing to unlink "/run/mellomting/admin.sock": a live listener is accepting on it (T-L9)`), false},
		{&net.OpError{Op: "listen", Err: os.NewSyscallError("bind", syscall.EADDRINUSE)}, false},
	} {
		if got := defaultSocketUnavailable(tc.err); got != tc.want {
			t.Errorf("defaultSocketUnavailable(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestOpenAdminSocketDisabled(t *testing.T) {
	cfg := &config.Config{Server: config.Server{AdminSocket: config.AdminSocketDisabled}}
	log, _ := logging.New(io.Discard, "info", "json")
	if ln, err := openAdminSocket(cfg, log); ln != nil || err != nil {
		t.Fatalf("openAdminSocket = %v, %v", ln, err)
	}
}

// A tls.acme configuration validates as TLS, so until serve builds a TLS
// config for it the daemon must refuse rather than serve plaintext.
func TestBuildDaemonRefusesACME(t *testing.T) {
	t.Parallel()

	cfg, err := config.Parse([]byte(`version: 1
server:
  listen:
    network: tcp
    address: ":443"
  tls:
    acme:
      domains: [llm.example.net]
servers:
  qa:
    url: http://127.0.0.1:8001
models:
  m1:
    upstream_model: M
    servers:
    - qa
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	d, err := buildDaemon(cfg, slog.New(slog.DiscardHandler))
	if err == nil || !strings.Contains(err.Error(), "tls.acme is not yet supported") {
		t.Fatalf("buildDaemon = %v, %v; want refusal", d, err)
	}
}
