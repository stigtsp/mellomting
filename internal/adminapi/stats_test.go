package adminapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mellomting/internal/inflight"
	"mellomting/internal/stats"
)

type fakeStats struct {
	since     int64
	logsAfter int64
}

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
	b, err := marshalStats(st)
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
