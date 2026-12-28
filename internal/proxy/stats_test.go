package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"mellomting/internal/accounting"
	"mellomting/internal/backend"
	"mellomting/internal/config"
	"mellomting/internal/inflight"
	"mellomting/internal/stats"
	"mellomting/internal/testsupport"
)

func series(e stats.Export, dim, id string) *stats.SeriesExport {
	for i := range e.Series {
		if e.Series[i].Dim == dim && e.Series[i].ID == id {
			return &e.Series[i]
		}
	}
	return nil
}

func TestRequestRecordedInStats(t *testing.T) {
	p, _ := connectorProxy(t, []string{"connector-a-1"}, func(cfg *config.Config) fakeConnectors {
		return fakeConnectors{"connector-a-1": connectorClient(t, cfg, "connector-a-1")}
	})
	st, later := steppedStore()
	p.SetStats(st)
	if w := run(t, p, http.MethodPost, "/v1/chat/completions", `{"model":"lab/m","messages":[]}`, labKey()); w.Code != 200 {
		t.Fatalf("status %d", w.Code)
	}
	later()
	e := st.Since(0, 1<<20)
	b := e.Global.Buckets[0]
	if b.OK != 1 || b.TokensIn != 1 || b.TokensOut != 1 || b.BytesOut == 0 {
		t.Fatalf("global bucket %+v", b)
	}
	for _, want := range [][2]string{{"key", "K1"}, {"model", "lab/m"}, {"server", "connector-a-1"}} {
		if series(e, want[0], want[1]) == nil {
			t.Errorf("no %s series %q", want[0], want[1])
		}
	}
}

// A stream cancelled before its usage arrived is charged its reservation.
// That is no measure of how fast the server generates.
func TestCancelledStreamHasNoSpeed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := newProxy(t, newFakeVLLM(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			for range 20 {
				_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"content":"x"}}]}`+"\n\n")
				w.(http.Flusher).Flush()
				time.Sleep(50 * time.Millisecond)
			}
			cancel()
			<-r.Context().Done()
		}))
		p.cfg.Accounting.UnknownUsageReservation = 32768
		p.inflight = inflight.New()
		st, later := steppedStore()
		p.SetStats(st)
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gen-1","stream":true}`)).WithContext(ctx)
		p.ChatCompletions(&Req{W: httptest.NewRecorder(), R: r, Key: testKey("gen-1")})
		later()
		b := st.Since(0, 1<<20).Global.Buckets[0]
		if b.TokensOut != 32768 {
			t.Fatalf("charged %d tokens, want the reservation", b.TokensOut)
		}
		if b.Speed != nil {
			t.Fatalf("the reservation counted as a decode speed: %v", *b.Speed)
		}
	})
}

// An attached connector's usage claim is scaled to what accounting charged,
// so a lying connector cannot inflate the graphs (PLAN §104.6).
func TestUntrustedTokensScaledToCharge(t *testing.T) {
	p, _ := connectorProxy(t, []string{"connector-a-1"}, func(cfg *config.Config) fakeConnectors {
		c, err := backend.New(backend.Options{
			Name: "connector-a-1", Cfg: config.ConnectorBackend(cfg.Connectors), Network: backend.Policy{Mode: "loopback-only"},
			MaxResponseBytes: cfg.Server.MaxResponseBytes, Log: testsupport.DiscardLogger(), Untrusted: true,
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				body := `{"id":"x","object":"chat.completion","choices":[],"usage":{"prompt_tokens":900000000,"completion_tokens":100000000,"total_tokens":1000000000}}`
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		return fakeConnectors{"connector-a-1": c}
	})
	st, later := steppedStore()
	p.SetStats(st)
	p.quota = accounting.NewQuota()
	key := labKey()
	const payload = `{"model":"lab/m","messages":[]}`
	run(t, p, http.MethodPost, "/v1/chat/completions", payload, key)
	fullCharge, _, _, _ := p.quota.Usage(key.ID, time.Now())
	later()
	b := st.Since(0, 1<<20).Global.Buckets[0]
	if moved := b.BytesIn + b.BytesOut; b.TokensIn+b.TokensOut > moved || b.TokensIn+b.TokensOut == 0 {
		t.Fatalf("tokens in=%d out=%d exceed the %d bytes that moved", b.TokensIn, b.TokensOut, moved)
	}
	if b.TokensIn <= b.TokensOut {
		t.Fatalf("scaling lost the reported split: in=%d out=%d", b.TokensIn, b.TokensOut)
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(payload))
	r.Header.Set("Content-Type", "application/json")
	p.ChatCompletions(&Req{W: partialWriter{httptest.NewRecorder()}, R: r, Key: key})
	total, _, _, _ := p.quota.Usage(key.ID, time.Now())
	if fullCharge <= int64(len(payload)+3) || total != 2*fullCharge {
		t.Fatalf("full delivery charged %d, partial delivery charged %d", fullCharge, total-fullCharge)
	}
}

func TestDrainingRecordedAsRefusal(t *testing.T) {
	p, _ := connectorProxy(t, nil, func(*config.Config) fakeConnectors { return fakeConnectors{} })
	st, later := steppedStore()
	p.SetStats(st)
	p.BeginDraining()
	run(t, p, http.MethodPost, "/v1/chat/completions", `{"model":"lab/m","messages":[]}`, labKey())
	later()
	if e := st.Since(0, 1<<20); e.Global.Refusals["draining"] != 1 {
		t.Fatalf("refusals %v", e.Global.Refusals)
	}
}

// Reported usage is clamped to 2^40 per field and a charge can reach the
// response bound, so the scaling must not multiply them as integers.
func TestScaleTokensNoOverflow(t *testing.T) {
	in, out := scaleTokens(1<<40, 1<<40, 1<<26)
	if in < 0 || out < 0 || in+out > 1<<26 || in != out || in < (1<<25)-1 {
		t.Fatalf("scaled to in=%d out=%d", in, out)
	}
	if in, out := scaleTokens(3, 1, 100); in != 3 || out != 1 {
		t.Fatalf("under the charge: %d %d", in, out)
	}
	if in, out := scaleTokens(0, 0, 50); in != 0 || out != 50 {
		t.Fatalf("no split reported: %d %d", in, out)
	}
}

// flakyConnector is an attached connector whose first answer is 503 while
// *fail is set, and a chat completion after.
func flakyConnector(t *testing.T, cfg *config.Config, name string, fail *bool) *backend.Client {
	t.Helper()
	c, err := backend.New(backend.Options{
		Name: name, Cfg: config.ConnectorBackend(cfg.Connectors), Network: backend.Policy{Mode: "loopback-only"},
		MaxResponseBytes: cfg.Server.MaxResponseBytes, Log: testsupport.DiscardLogger(), Untrusted: true,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			status, body := 200, `{"id":"x","object":"chat.completion","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
			if *fail {
				*fail = false
				status, body = 503, `{"error":{"message":"busy"}}`
			}
			return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
				Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A retry is counted, and a fallback when it moves to another backend;
// a success after either is rescued.
func TestRetriesAndFallbacksRecorded(t *testing.T) {
	for _, c := range []struct {
		name               string
		connectors         []string
		retries, fallbacks uint32
	}{
		{"same backend", []string{"connector-a-1"}, 1, 0},
		{"other backend", []string{"connector-a-1", "connector-a-2"}, 1, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			fail := true
			p, _ := connectorProxy(t, c.connectors, func(cfg *config.Config) fakeConnectors {
				table := fakeConnectors{}
				for _, name := range c.connectors {
					table[name] = flakyConnector(t, cfg, name, &fail)
				}
				return table
			})
			p.cfg.Retry.MaxAttempts = 3
			st, later := steppedStore()
			p.SetStats(st)
			if w := run(t, p, http.MethodPost, "/v1/chat/completions", `{"model":"lab/m","messages":[]}`, labKey()); w.Code != 200 {
				t.Fatalf("status %d: %s", w.Code, w.Body)
			}
			// A request served first time is neither.
			run(t, p, http.MethodPost, "/v1/chat/completions", `{"model":"lab/m","messages":[]}`, labKey())
			later()
			e := st.Since(0, 1<<20)
			b := e.Global.Buckets[0]
			if b.OK != 2 || b.Retries != c.retries || b.Fallbacks != c.fallbacks || b.Rescued != 1 {
				t.Fatalf("global bucket %+v", b)
			}
			if m := series(e, "model", "lab/m"); m == nil || m.Buckets[0].Retries != c.retries || m.Buckets[0].Rescued != 1 {
				t.Fatalf("model series %+v", m)
			}
		})
	}
}

// A finished request is kept among the recent ones with the access
// log's metadata, a failure included, and never the client's unknown
// model string.
func TestRecentRequestsKept(t *testing.T) {
	fail := false
	p, _ := connectorProxy(t, []string{"connector-a-1"}, func(cfg *config.Config) fakeConnectors {
		return fakeConnectors{"connector-a-1": flakyConnector(t, cfg, "connector-a-1", &fail)}
	})
	p.inflight = inflight.New()
	run(t, p, http.MethodPost, "/v1/chat/completions", `{"model":"lab/m","messages":[{"role":"user","content":"secret prompt"}]}`, labKey())
	fail = true
	run(t, p, http.MethodPost, "/v1/chat/completions", `{"model":"lab/m","messages":[]}`, labKey())
	run(t, p, http.MethodPost, "/v1/chat/completions", `{"model":"lab/no-such-model","messages":[]}`, labKey())
	got := p.inflight.Recent()
	if len(got) != 3 {
		t.Fatalf("recent %+v", got)
	}
	unknown, failed, ok := got[0], got[1], got[2]
	if ok.Status != 200 || ok.ErrorClass != "ok" || ok.Model != "lab/m" || ok.Server != "connector-a-1" ||
		ok.KeyID != "K1" || ok.Endpoint != "POST /v1/chat/completions" || ok.TokensIn+ok.TokensOut == 0 ||
		ok.BytesOut == 0 || ok.RequestID == "" || ok.FinishedMillis == 0 {
		t.Fatalf("success %+v", ok)
	}
	if failed.Status < 500 || failed.ErrorClass == "ok" || failed.Server != "connector-a-1" || failed.TokensIn+failed.TokensOut != 0 {
		t.Fatalf("failure %+v", failed)
	}
	if unknown.Model != "" || unknown.Status < 400 {
		t.Fatalf("unknown model %+v", unknown)
	}
	if b, _ := json.Marshal(got); strings.Contains(string(b), "secret") || strings.Contains(string(b), "no-such-model") {
		t.Fatalf("content in recent requests: %s", b)
	}
}

// A pick of a detached replica reached no backend: skipping it is not
// a fallback.
func TestDetachedPickNotAFallback(t *testing.T) {
	p, _ := connectorProxy(t, []string{"connector-a-1", "connector-a-2"}, func(cfg *config.Config) fakeConnectors {
		return fakeConnectors{"connector-a-2": connectorClient(t, cfg, "connector-a-2")}
	})
	st, later := steppedStore()
	p.SetStats(st)
	if w := run(t, p, http.MethodPost, "/v1/chat/completions", `{"model":"lab/m","messages":[]}`, labKey()); w.Code != 200 {
		t.Fatalf("status %d", w.Code)
	}
	later()
	if b := st.Since(0, 1<<20).Global.Buckets[0]; b.Retries != 0 || b.Fallbacks != 0 || b.Rescued != 0 {
		t.Fatalf("global bucket %+v", b)
	}
}

// steppedStore is a stats store whose clock moves only when later is
// called: Since exports complete seconds only.
func steppedStore() (*stats.Store, func()) {
	now := time.Now()
	return stats.New(func() time.Time { return now }), func() { now = now.Add(time.Second) }
}

// A model no route knows is the client's string, not a model: it must
// not become a stats series, or junk names would pin memory and push
// real models into (other).
func TestUnknownModelNotASeries(t *testing.T) {
	p, _ := connectorProxy(t, []string{"connector-a-1"}, func(cfg *config.Config) fakeConnectors {
		return fakeConnectors{"connector-a-1": connectorClient(t, cfg, "connector-a-1")}
	})
	st, later := steppedStore()
	p.SetStats(st)
	junk := strings.Repeat("\x1bjunk", 2000)
	if w := run(t, p, http.MethodPost, "/v1/chat/completions", `{"model":"`+strings.ReplaceAll(junk, "\x1b", `\u001b`)+`","messages":[]}`, labKey()); w.Code == 200 {
		t.Fatal("unknown model served")
	}
	later()
	for _, s := range st.Since(0, 1<<20).Series {
		if s.Dim == "model" {
			t.Fatalf("unknown model recorded as series %.40q", s.ID)
		}
	}
}

// An exhausted request-memory budget is not a drain: top must name the
// limit that refused, not tell the operator the daemon is stopping.
func TestBodyBudgetRefusalNamed(t *testing.T) {
	p, _ := connectorProxy(t, nil, func(*config.Config) fakeConnectors { return fakeConnectors{} })
	st, later := steppedStore()
	p.SetStats(st)
	p.budget = newBudget(1)
	if w := run(t, p, http.MethodPost, "/v1/chat/completions", `{"model":"lab/m","messages":[]}`, labKey()); w.Code != 503 {
		t.Fatalf("status %d", w.Code)
	}
	later()
	if r := st.Since(0, 1<<20).Global.Refusals; r["body_budget"] != 1 || r["draining"] != 0 {
		t.Fatalf("refusals %v", r)
	}
}

// The live table names the server, as the statistics do: top ties a
// request to its server by that name, and a generated backend name
// (auto-<server>-<hash>) matches nothing it shows.
func TestServerName(t *testing.T) {
	p := &Proxy{cfg: &config.Config{Backends: map[string]config.Backend{
		"auto-gpu1-6a1d0c3e9b27": {Server: "gpu1"}, "b1": {},
	}}}
	for in, want := range map[string]string{"auto-gpu1-6a1d0c3e9b27": "gpu1", "b1": "b1", "connector-lab-6": "connector-lab-6"} {
		if got := p.serverName(in); got != want {
			t.Errorf("serverName(%q) = %q, want %q", in, got, want)
		}
	}
}

type partialWriter struct{ *httptest.ResponseRecorder }

func (w partialWriter) Write([]byte) (int, error) { return 3, io.ErrClosedPipe }

func TestBufferedDeliveryRecordsPartialWrite(t *testing.T) {
	p := newProxy(t, newFakeVLLM(t, okJSON))
	p.inflight = inflight.New()
	st, later := steppedStore()
	p.SetStats(st)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gen-1"}`))
	r.Header.Set("Content-Type", "application/json")
	p.ChatCompletions(&Req{W: partialWriter{httptest.NewRecorder()}, R: r, Key: testKey("gen-1")})
	got := p.inflight.Recent()
	if len(got) != 1 || got[0].BytesOut != 3 || got[0].ErrorClass != "client_write_error" {
		t.Fatalf("recent = %+v", got)
	}
	later()
	b := st.Since(0, 1<<20).Global.Buckets[0]
	if b.OK != 1 || b.Broken != 1 || b.BytesOut != 3 {
		t.Fatalf("partial delivery stats = %+v", b)
	}
}

func TestResponseIDRoutesRecordOwningModel(t *testing.T) {
	p := newProxy(t, newFakeVLLM(t, okJSON))
	p.inflight = inflight.New()
	key := testKey("gen-1")
	p.affinity.Put(key.ID, "resp-1", "b1", "gen-1")
	run(t, p, http.MethodGet, "/v1/responses/resp-1", "", key)
	run(t, p, http.MethodPost, "/v1/responses/resp-1/cancel", "", key)
	got := p.inflight.Recent()
	if len(got) != 2 {
		t.Fatalf("recent = %+v", got)
	}
	for _, req := range got {
		if req.Model != "gen-1" || req.Status != 200 {
			t.Errorf("finished = %+v", req)
		}
	}
}
