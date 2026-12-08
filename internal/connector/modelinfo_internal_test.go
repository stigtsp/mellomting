package connector

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"mellomting/internal/discovery"
	"mellomting/internal/modelinfo"
	"mellomting/internal/testsupport"
)

// fakeOllama is a local server answering /v1/models and Ollama's
// /api/show for one model, whose num_ctx a test can change; api, when
// set, answers every /api request with that status.
type fakeOllama struct {
	mu     sync.Mutex
	numCtx string
	api    int
}

func (f *fakeOllama) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(code int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	}
	switch {
	case r.URL.Path == "/v1/models":
		return reply(200, `{"object":"list","data":[{"object":"model","id":"d3"}]}`)
	case f.api != 0:
		return reply(f.api, "")
	case r.URL.Path == "/api/ps":
		return reply(200, `{"models":[]}`)
	case r.URL.Path == "/api/show":
		return reply(200, `{"parameters":"num_ctx `+f.numCtx+`","capabilities":["completion","tools"]}`)
	}
	return reply(404, "")
}

func (f *fakeOllama) set(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func withFake(t *testing.T, rt http.RoundTripper) Options {
	t.Helper()
	prev := localTransport
	localTransport = func(Options) http.RoundTripper { return rt }
	t.Cleanup(func() { localTransport = prev })
	u, _ := url.Parse("http://127.0.0.1:11434")
	return Options{Backend: u, Log: testsupport.DiscardLogger(), info: &modelinfo.Cache{}}
}

// The watcher re-reads the local server's API: a changed num_ctx
// replaces the attachment like a model change, and lookups that fail do
// not.
func TestWatcherPicksUpModelInfoChanges(t *testing.T) {
	restore := SetTimingsForTest(10 * time.Millisecond)
	defer restore()
	f := &fakeOllama{numCtx: "16384"}
	o := withFake(t, f)
	models := []discovery.Model{{ID: "d3"}}
	served := withInfo(context.Background(), o, models)
	if served[0].ContextLength != 16384 || !served[0].Caps.Tools {
		t.Fatalf("served %+v", served)
	}
	watch := func() (endEvent, bool) {
		ctx, cancel := context.WithCancel(context.Background())
		out := make(chan endEvent, 1)
		done := make(chan struct{})
		go func() {
			defer close(done)
			watchBackend(ctx, o, models, served, &stats{}, out)
		}()
		defer func() {
			cancel()
			<-done
		}()
		select {
		case ev := <-out:
			return ev, true
		case <-time.After(300 * time.Millisecond):
			return endEvent{}, false
		}
	}

	f.set(func() { f.api = http.StatusInternalServerError })
	if ev, ok := watch(); ok {
		t.Fatalf("failed lookups reported %v", ev.reason)
	}

	f.set(func() { f.api, f.numCtx = 0, "32768" })
	ev, ok := watch()
	if !ok || ev.reason != endModelsChanged || !slices.Equal(ev.models, models) {
		t.Fatalf("event %v %v", ev, ok)
	}
	if got := withInfo(context.Background(), o, ev.models); got[0].ContextLength != 32768 {
		t.Fatalf("the replacement would serve %+v", got)
	}
}

// The edge parses what the connector serves with its strict parser: windows
// and capabilities survive, and unknown ones are omitted rather than
// sent as zero or empty.
func TestModelListJSONParsesAtTheEdge(t *testing.T) {
	ms := []discovery.Model{
		{ID: "a:1", ContextLength: 16384, Caps: discovery.Capabilities{Known: true, Tools: true, Image: true}},
		{ID: "b"},
		{ID: "e", Caps: discovery.Capabilities{Known: true, Embedding: true}},
		{ID: "plain", Caps: discovery.Capabilities{Known: true}},
	}
	b, err := modelListJSON(ms)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`"context_length":0`, `{"id":"b","object":"model","supported`} {
		if bytes.Contains(b, []byte(bad)) {
			t.Fatalf("unknown sent as a value (%s): %s", bad, b)
		}
	}
	got, err := readModelList(bytes.NewReader(b), 16)
	if err != nil || !slices.Equal(got, ms) {
		t.Fatalf("got %+v, %v from %s", got, err, b)
	}
}

func TestAuthenticatedProbesStopAtRedirect(t *testing.T) {
	server := testsupport.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirected" {
			t.Error("probe followed backend redirect")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Error("probe missing backend credential")
		}
		http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
	}))
	o := withFake(t, server.Transport)
	o.BackendKey = "test-key"
	if _, err := probeBackend(t.Context(), o); err == nil {
		t.Error("redirect accepted as model list")
	}
	status, _, _ := localRequest(o)(t.Context(), "GET", "/api/ps", nil, 256)
	if status != http.StatusTemporaryRedirect {
		t.Errorf("metadata status = %d", status)
	}
}
