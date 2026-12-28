package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"mellomting/internal/adminapi"
	"mellomting/internal/auth"
	"mellomting/internal/config"
	"mellomting/internal/topview"
)

// `top` answers the question an operator asks while something is slow:
// what is this daemon doing right now. The whole path is exercised —
// a real daemon, a real request held open by a slow backend, the admin
// socket, and the rendered table.
func TestTopShowsAnInFlightRequest(t *testing.T) {
	bin := buildCLI(t)
	dir := shortTempDir(t)

	// A backend that holds the request open until the test lets go, so
	// there is something in flight to observe.
	release := make(chan struct{})
	defer close(release)
	started := make(chan struct{}, 1)
	be := newSlowBackend(t, started, release)

	sock := filepath.Join(dir, "m.sock")
	admin := filepath.Join(dir, "admin.sock")
	cfgPath := filepath.Join(dir, "config.yaml")
	usersPath := filepath.Join(dir, "users.yaml")
	pepperPath := filepath.Join(dir, "auth.pepper")

	pepper := []byte("top-pepper-long-enough-16b")
	if err := os.WriteFile(pepperPath, pepper, 0o600); err != nil {
		t.Fatal(err)
	}
	key, id, err := auth.Generate("watcher")
	if err != nil {
		t.Fatal(err)
	}
	err = auth.Update(usersPath, func(uf *auth.UsersFile) error {
		uf.Keys = append(uf.Keys, auth.Key{
			ID: id, Name: "watcher",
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
  admin_socket: %s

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
`, sock, admin, usersPath, pepperPath, be.URL)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	startServe(t, bin, cfgPath)
	client := waitReady(t, sock)

	// Subscribe before admission so the request must wake the viewer on
	// the same connection that delivered the initial history.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	frames := make(chan adminapi.Stats)
	streamErr := make(chan error, 1)
	go func() {
		streamErr <- newAdminSource(unixClient(admin)).Stream(ctx, 0, 0, func(st adminapi.Stats) {
			select {
			case frames <- st:
			case <-ctx.Done():
			}
		})
	}()
	nextFrame := func() adminapi.Stats {
		t.Helper()
		select {
		case st := <-frames:
			return st
		case err := <-streamErr:
			t.Fatalf("live stream: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return adminapi.Stats{}
	}
	if st := nextFrame(); st.LiveOnly || st.StartedMillis == 0 {
		t.Fatal("missing initial history")
	}

	// Hold one request open, with a user agent to look for.
	go func() {
		req, err := http.NewRequest(http.MethodPost, "http://mellomting/v1/chat/completions",
			strings.NewReader(`{"model":"qwen-coder","messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("User-Agent", "top-test/9.9")
		if resp, err := client.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the backend never received the request")
	}

	for {
		st := nextFrame()
		if st.LiveOnly && len(st.Requests) == 1 && st.Requests[0].UserAgent == "top-test/9.9" {
			if st.Global.Inflight != 1 {
				t.Fatalf("inflight = %d", st.Global.Inflight)
			}
			break
		}
		// Scheduling may put the request on a history boundary.
		if len(st.Requests) == 1 && !st.LiveOnly {
			break
		}
	}
	cancel()
	<-streamErr

	// The admin socket must not be world-readable: it shows every
	// caller's address, user agent and token use.
	info, err := os.Stat(admin)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("admin socket mode = %#o, want 0600", perm)
	}

	deadline := time.Now().Add(10 * time.Second)
	var out string
	for time.Now().Before(deadline) {
		code, stdout, stderr := runCLI(t, bin, dir, "top", "--once", "--config", cfgPath)
		if code != 0 {
			t.Fatalf("top exit = %d stderr=%q", code, stderr)
		}
		out = stdout
		if strings.Contains(out, "top-test/9.9") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	for _, want := range []string{"in flight 1 of", "watcher", "qwen-coder", "top-test/9.9", "waiting"} {
		if !strings.Contains(out, want) {
			t.Fatalf("top output missing %q:\n%s", want, out)
		}
	}
}

// A daemon whose admin socket is disabled publishes no view, and top
// says so rather than failing obscurely.
func TestTopWithoutAdminSocket(t *testing.T) {
	bin, dir := keyCLIFixture(t)
	cfg := filepath.Join(dir, "config.yaml")
	data, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "server:\n") {
		t.Fatalf("fixture has no server section:\n%s", data)
	}
	writeFile(t, cfg, strings.Replace(string(data), "server:\n", "server:\n  admin_socket: disabled\n", 1))
	code, _, stderr := runCLI(t, bin, dir, "top", "--once", "--config", cfg)
	if code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if !strings.Contains(stderr, "admin_socket") {
		t.Fatalf("stderr = %q, want it to name the setting", stderr)
	}
}

// Where the default socket's directory is missing the daemon runs
// without it, and top says so instead of reporting no daemon.
func TestTopDefaultSocketWithoutDirectory(t *testing.T) {
	if present(filepath.Dir(config.DefaultAdminSocket)) {
		t.Skip("this host has the default runtime directory")
	}
	bin, dir := keyCLIFixture(t)
	cfg := filepath.Join(dir, "config.yaml")
	data, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "admin_socket") {
		t.Fatalf("fixture sets admin_socket:\n%s", data)
	}
	code, _, stderr := runCLI(t, bin, dir, "top", "--once", "--config", cfg)
	if code != 1 || !strings.Contains(stderr, "does not exist") || !strings.Contains(stderr, "server.admin_socket") {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
}

// newSlowBackend answers only once the test releases it, so a request
// stays in flight long enough to be observed.
func newSlowBackend(t *testing.T, started chan<- struct{}, release <-chan struct{}) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		case <-time.After(30 * time.Second):
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion"}`))
	}))
	t.Cleanup(ts.Close)
	return ts
}

// --simulate needs no configuration or daemon, and --once on a pipe
// prints the plain view without escape sequences.
func TestTopSimulateOnce(t *testing.T) {
	bin := buildCLI(t)
	dir := t.TempDir()
	code, out, stderr := runCLI(t, bin, dir, "top", "--simulate", "--once")
	if code != 0 {
		t.Fatalf("exit %d stderr %q", code, stderr)
	}
	for _, want := range []string{"in flight", "ATTENTION", "coding_agents", "refused", "connector-lab-6", "REQUESTS"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.ContainsRune(out, 0x1b) {
		t.Fatal("escape sequence on a pipe")
	}
}

func TestTopRedactFlag(t *testing.T) {
	bin := buildCLI(t)
	code, out, _ := runCLI(t, bin, t.TempDir(), "top", "--simulate", "--once", "--redact")
	if code != 0 || !strings.Contains(out, "REDACTED") || strings.Contains(out, "192.0.2.") || strings.Contains(out, "198.51.100.") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}

// A daemon from before /stats answers 404: top says so and shows the
// table it can.
func TestTopOldDaemonFallback(t *testing.T) {
	old := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/inflight" {
			w.Write([]byte(`{"requests":[{"request_id":"r1","key_id":"k","key_name":"old-key","remote":"192.0.2.9:1","endpoint":"/v1/chat/completions","phase":"waiting","age_ms":1500}],"connectors":null}`))
			return
		}
		http.NotFound(w, r)
	})
	client := &http.Client{Transport: handlerTransport{old}}
	var out, errw strings.Builder
	code := topOnce(context.Background(), &out, &errw, newAdminSource(client), topview.Options{Redact: true})
	if code != 0 || !strings.Contains(errw.String(), "older") || strings.Contains(out.String(), "old-key") || !strings.Contains(out.String(), "o░░░░░░") {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errw.String())
	}
	if strings.Contains(out.String(), "192.0.2.9") {
		t.Fatal("legacy table ignores --redact")
	}
}

// handlerTransport serves requests from a handler in-process, standing
// in for the admin socket.
type handlerTransport struct{ h http.Handler }

func (t handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	t.h.ServeHTTP(w, r)
	return w.Result(), nil
}

// With nothing at the socket, top says no daemon is listening there, not
// the HTTP client's placeholder URL.
func TestTopNoDaemon(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "admin.sock")
	_, err := newAdminSource(unixClient(sock)).Stats(context.Background(), 0, -1)
	if err == nil || !strings.Contains(err.Error(), "no daemon is listening on "+sock) || strings.Contains(err.Error(), "http://") {
		t.Fatalf("err = %v", err)
	}
}

func TestTopRejectsOversizedStreamFrame(t *testing.T) {
	c := handlerClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("logs_after") {
			t.Error("disabled log cursor sent")
		}
		fmt.Fprintln(w, strings.Repeat(" ", adminapi.MaxStatsReply)+"{}")
	}))
	err := newAdminSource(c).Stream(context.Background(), 0, -1, func(adminapi.Stats) { t.Error("accepted oversized live frame") })
	if err == nil {
		t.Fatal("expected frame size error")
	}
}

// top says what is wrong with a daemon that hangs or has no room for
// another viewer, rather than that it cannot read it.
func TestTopStreamSaysWhyItFailed(t *testing.T) {
	banner := func(err error) string {
		m := topview.NewModel(time.UTC)
		m.Fail(err)
		return topview.Frame(m, topview.NewUI(topview.Options{}), 120, 24).String()
	}
	ignore := func(adminapi.Stats) {}
	full := handlerClient(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "too many live viewers", http.StatusServiceUnavailable)
	}))
	if got := banner(newAdminSource(full).Stream(t.Context(), 0, 0, ignore)); !strings.Contains(got, "too many tops") {
		t.Errorf("no room: %s", got)
	}
	synctest.Test(t, func(t *testing.T) {
		hung := &http.Client{Transport: hungTransport{}}
		err := newAdminSource(hung).Stream(t.Context(), 0, 0, ignore)
		if got := banner(err); !strings.Contains(got, "did not answer in time") {
			t.Errorf("hung (%v): %s", err, got)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := newAdminSource(hung).Stream(ctx, 0, 0, ignore); errors.Is(err, context.DeadlineExceeded) {
			t.Error("closing top read as a timeout")
		}
	})
}

type hungTransport struct{}

func (hungTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}
