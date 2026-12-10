package adminapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mellomting/internal/inflight"
	"mellomting/internal/stats"
	"mellomting/internal/testsupport"
)

type fakeStats struct {
	since     int64
	logsAfter int64
}

func (f *fakeStats) Inflight() int { return 3 }

func (f *fakeStats) Stats(since, logsAfter int64) Stats {
	f.since, f.logsAfter = since, logsAfter
	return Stats{
		NowMillis: 1, Global: GlobalInfo{MaxInflight: 64, Inflight: 3},
		Stats:   stats.Export{Seq: 42},
		Keys:    []KeyInfo{{ID: "k1", Name: "alice", ConcurrentRequests: 8, Inflight: 8}},
		Servers: []ServerInfo{{Name: "gpu1", Kind: "configured", MaxConcurrency: 8}},
	}
}

func get(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	return w
}

func TestStatsShape(t *testing.T) {
	src := &fakeStats{}
	w := get(t, Handler(inflight.New(), nil, src, nil), "/stats?since=17&logs_after=9")
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("status %d type %q", w.Code, w.Header().Get("Content-Type"))
	}
	if src.since != 17 || src.logsAfter != 9 {
		t.Fatalf("since passed as %d, logs_after as %d", src.since, src.logsAfter)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"now_ms", "started_ms", "global", "stats", "keys", "servers", "connectors", "requests"} {
		if _, ok := m[k]; !ok {
			t.Errorf("missing %q", k)
		}
	}
}

func TestStatsBadSince(t *testing.T) {
	for _, q := range []string{"since=-1", "logs_after=-1", "logs_after=x"} {
		if w := get(t, Handler(inflight.New(), nil, &fakeStats{}, nil), "/stats?"+q); w.Code != http.StatusBadRequest {
			t.Fatalf("%s: status %d", q, w.Code)
		}
	}
}

func TestStatsAbsentWithoutSource(t *testing.T) {
	if w := get(t, Handler(inflight.New(), nil, nil, nil), "/stats"); w.Code != http.StatusNotFound {
		t.Fatalf("status %d", w.Code)
	}
}

// The old view keeps its shape, so an older top still works.
func TestInflightUnchanged(t *testing.T) {
	w := get(t, Handler(inflight.New(), nil, &fakeStats{}, nil), "/inflight")
	var m map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	if len(m) != 2 || m["requests"] == nil || m["connectors"] == nil {
		t.Fatalf("inflight keys %v", m)
	}
}

func TestStatsWireBudget(t *testing.T) {
	var st Stats
	name := strings.Repeat("<", 256)
	models := make([]string, 256)
	for i := range models {
		models[i] = name
	}
	for range 20 {
		st.Servers = append(st.Servers, ServerInfo{Models: models})
	}
	b, err := marshalStats(&st)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > MaxStatsReply {
		t.Fatal(len(b))
	}
	var got Stats
	if err = json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if !got.Stats.Truncated || len(got.Servers) == 0 || len(got.OmittedRows) != 1 || got.OmittedRows[0] != "servers" {
		t.Fatal("missing partial server list or truncation marker")
	}
}

func TestStreamCoalescesAndReleasesViewers(t *testing.T) {
	live := inflight.New()
	srv := testsupport.NewPipeServer(t, Handler(live, nil, constantStats{}, nil))
	client := &http.Client{Transport: srv.Transport, Timeout: 5 * time.Second}
	var viewers []*http.Response
	defer func() {
		for _, v := range viewers {
			v.Body.Close()
		}
	}()
	for range 8 {
		resp, err := client.Get(srv.URL + "/stats/stream")
		if err != nil {
			t.Fatal(err)
		}
		viewers = append(viewers, resp)
		if resp.StatusCode != 200 {
			t.Fatal(resp.Status)
		}
	}
	resp, err := client.Get(srv.URL + "/stats/stream")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 503 {
		t.Fatal(resp.Status)
	}
	dec := json.NewDecoder(viewers[len(viewers)-1].Body)
	var first Stats
	if err := dec.Decode(&first); err != nil || first.LiveOnly {
		t.Fatal(first.LiveOnly, err)
	}
	req := live.Begin("request", "key", "", "", "", "chat")
	defer req.End()
	for range 500 {
		req.Wrote(1)
	}
	var next Stats
	if err := dec.Decode(&next); err != nil {
		t.Fatal(err)
	}
	if !next.LiveOnly || len(next.Requests) != 1 || next.Requests[0].BytesOut != 500 {
		t.Fatalf("burst frame: %+v", next)
	}
	var heartbeat Stats
	if err := dec.Decode(&heartbeat); err != nil || heartbeat.LiveOnly || heartbeat.Stats.Seq != 42 {
		t.Fatal("missing idle history heartbeat", err)
	}
	for _, v := range viewers {
		v.Body.Close()
	}
	viewers = nil
	deadline := time.Now().Add(time.Second)
	for {
		v, err := client.Get(srv.URL + "/stats/stream")
		if err != nil {
			t.Fatal(err)
		}
		v.Body.Close()
		if v.StatusCode == 200 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("viewer slot was not released")
		}
	}
}

type constantStats struct{}

func (constantStats) Inflight() int { return 1 }
func (constantStats) Stats(since, after int64) Stats {
	return Stats{NowMillis: time.Now().UnixMilli(), StartedMillis: 1, Stats: stats.Export{Seq: 42}}
}

func TestStreamDropsStalledReader(t *testing.T) {
	done := make(chan struct{})
	h := Handler(inflight.New(), nil, constantStats{}, nil)
	srv := testsupport.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		h.ServeHTTP(w, r)
	}))
	conn, err := srv.Transport.DialContext(context.Background(), "tcp", "")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "GET /stats/stream HTTP/1.1\r\nHost: admin\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	// net.Pipe has no send buffer. Without a write deadline the first
	// frame would retain its viewer slot until the connection closes.
	select {
	case <-done:
	case <-time.After(6 * time.Second):
		t.Fatal("stalled stream still active")
	}
}
