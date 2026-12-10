// Package sim makes up a busy daemon for `mellomting top --simulate`
// and for top's golden frames: keys at their limits, a connector whose
// vLLM is queueing, an SGLang server in cooldown, an Ollama server with
// loaded models and another Mellomting with no metrics. Everything is
// derived from a seed and a clock, so the same seed at the same second
// gives the same frame. Addresses are documentation ranges (RFC 5737,
// RFC 3849).
package sim

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"net"
	"strconv"
	"sync"
	"time"

	"mellomting/internal/adminapi"
	"mellomting/internal/backendmetrics"
	"mellomting/internal/connector"
	"mellomting/internal/inflight"
	"mellomting/internal/logging"
	"mellomting/internal/stats"
)

type key struct {
	id, name, connector string
	share               float64 // of offered load
	conc                int
	rps                 float64
	burst               int
	tph                 int64
	models              []string
	remote, ua          string
}

var keys = []key{
	{id: "k-agents", name: "coding_agents", share: 0.42, conc: 8, rps: 10, burst: 20,
		models: []string{"chat-large", "chat-fast"}, remote: "192.0.2.10", ua: "agent-runner/2.1 (host 192.0.2.10)"},
	{id: "k-index", name: "doc_indexer", share: 0.24, conc: 8, rps: 10, burst: 20,
		models: []string{"chat-large"}, remote: "198.51.100.7", ua: "python-httpx/0.28.1"},
	{id: "k-batch", name: "batch_jobs", share: 0.16, rps: 2, burst: 4,
		models: []string{"chat-fast", "local-30b"}, remote: "2001:db8::17", ua: "openai-python/1.99.0"},
	{id: "k-ops", name: "dashboard", share: 0.10, tph: 2_000_000,
		models: []string{"local-30b", "embed-small"}, remote: "192.0.2.44", ua: "curl/8.11.1"},
	{id: "k-lab", name: "notebooks", share: 0.08, conc: 4,
		models: []string{"embed-small"}, remote: "198.51.100.23", ua: "Mozilla/5.0 (X11; Linux x86_64)"},
	{id: "k-connector", name: "lab", connector: "lab"},
}

// serverOf is where each model runs.
var serverOf = map[string][]string{
	"chat-large":  {"gpu1", "connector-lab-6"},
	"chat-fast":   {"gpu1"},
	"local-30b":   {"ollama1"},
	"embed-small": {"gpu2", "edge2"},
}

// Sim is a made-up daemon. It is not safe for concurrent use.
type Sim struct {
	snapshotMu sync.Mutex // a resumed stream can start while its cancelled predecessor is finishing a snapshot
	store      *stats.Store
	now        time.Time
	started    time.Time
	seed       uint64
	clock      func() time.Time
	quota      int64
	logs       *logging.Ring
	log        slog.Handler
	reqs       int64
}

// New fills the five-minute window ending at start. With a clock, each
// Stats call first advances to the clock's time.
func New(seed uint64, start time.Time, clock func() time.Time) *Sim {
	s := &Sim{seed: seed, now: start.Add(-stats.Window).Truncate(time.Second), started: start.Add(-17*time.Hour - 9*time.Minute), clock: clock}
	s.store = stats.New(func() time.Time { return s.now })
	s.quota = 1_610_000
	s.logs, s.log = newLog()
	s.startupLogs()
	s.advanceTo(start)
	return s
}

// Stats is the simulated GET /stats.
func (s *Sim) Stats(_ context.Context, since, logsAfter int64) (adminapi.Stats, error) {
	var at time.Time
	if s.clock != nil {
		at = s.clock()
	}
	return s.snapshotAt(at, since, logsAfter), nil
}

func (s *Sim) snapshotAt(at time.Time, since, logsAfter int64) adminapi.Stats {
	s.snapshotMu.Lock()
	defer s.snapshotMu.Unlock()
	if !at.IsZero() {
		s.advanceTo(at)
	}
	st := s.Snapshot(since)
	if logsAfter >= 0 {
		st.Logs, st.LogsFirst = s.logs.Since(uint64(logsAfter), adminapi.MaxLogBytes)
	}
	return st
}

func (s *Sim) advanceTo(t time.Time) {
	for !s.now.After(t.Add(-time.Second)) {
		s.second()
		s.now = s.now.Add(time.Second)
	}
}

// rng is a generator for one second and purpose, so a frame does not
// depend on how many seconds were simulated before it.
func (s *Sim) rng(salt uint64) *rand.Rand {
	return rand.New(rand.NewPCG(s.seed^uint64(s.now.Unix()), salt))
}

// load is the offered requests per second at t: two slow waves and a
// burst every few minutes.
func load(t time.Time) float64 {
	x := float64(t.Unix())
	l := 34 + 12*math.Sin(x/41) + 6*math.Sin(x/11.3)
	if int64(x)%180 < 25 {
		l += 22
	}
	return math.Max(l, 4)
}

func (s *Sim) second() {
	r := s.rng(1)
	// Retries draw from their own generator, so adding them moved none
	// of the draws the frames were made from.
	rr := s.rng(3)
	l := load(s.now)
	for _, k := range keys {
		if k.share == 0 {
			continue
		}
		n := poisson(r, l*k.share)
		for range n {
			model := k.models[r.IntN(len(k.models))]
			servers := serverOf[model]
			server := servers[r.IntN(len(servers))]
			smp := stats.Sample{KeyID: k.id, KeyName: k.name, Model: model, Server: server, Status: 200,
				BytesIn: int64(2000 + r.IntN(14000)), TTFB: time.Duration(150+r.IntN(1800)) * time.Millisecond}
			smp.TokensIn = int64(400 + r.IntN(3000))
			smp.TokensOut = int64(80 + r.IntN(900))
			smp.BytesOut = smp.TokensOut * 6
			smp.Duration = smp.TTFB + time.Duration(smp.TokensOut*int64(20+r.IntN(40)))*time.Millisecond
			// Not drawn from r, which would move every number after it.
			smp.Stream = server != "gpu2" && smp.TokensOut%5 != 0
			switch {
			case server == "gpu2" && r.Float64() < 0.35:
				smp.Status, smp.ErrorClass, smp.TokensIn, smp.TokensOut, smp.BytesOut = 502, "backend_connect", 0, 0, 120
			case server == "connector-lab-6" && r.Float64() < 0.03:
				smp.Status, smp.ErrorClass, smp.TokensOut = 504, "backend_timeout", 0
			case model == "embed-small":
				smp.TokensOut, smp.BytesOut = 0, 4096
			}
			s.retry(rr, &smp, servers)
			if model == "chat-large" {
				// Session affinity: mostly at home, with gpu1 taking the
				// connector's sessions when it is full. Not drawn from r, so
				// the other figures stay where they were.
				smp.Affinity = "home"
				if server == "gpu1" && (s.now.Unix()+int64(n))%3 == 0 {
					smp.Affinity = "spill"
				}
			}
			s.store.Record(smp)
			s.accessLog(smp)
			s.quota += smp.TokensIn + smp.TokensOut
		}
	}
	// The screenshot's case: coding_agents at its concurrency bound.
	for range poisson(r, 3.2+2*math.Sin(float64(s.now.Unix())/23)) {
		s.store.Refuse(stats.KeyConcurrency, "k-agents", "coding_agents", "", "")
	}
	if s.now.Unix()%60 < 12 {
		for range poisson(r, 3) {
			s.store.Refuse(stats.KeyRate, "k-batch", "batch_jobs", "", "")
		}
	}
	if r.Float64() < 0.08 {
		s.store.Refuse(stats.Auth, "", "", "", "")
		s.logAt(s.now, slog.LevelWarn, "auth rejected", "class", "unknown_key", "remote", "203.0.113.50", "suppressed", 0)
	}
	if r.Float64() < 0.05 {
		smp := stats.Sample{KeyID: "k-index", KeyName: "doc_indexer", Model: "chat-large",
			Server: "connector-lab-6", Status: 503, ErrorClass: "queue_timeout", Duration: 30 * time.Second}
		s.store.Record(smp)
		s.accessLog(smp)
	}
	s.store.Sample(s.gauges(r))
}

// retry scripts the retry loop: gpu2's refused connections are retried
// in vain, edge2 rescues embed-small requests that failed on gpu2 first,
// the connector rescues some of chat-large's from gpu1, and gpu1 now and
// then answers a repeat after a 503.
func (s *Sim) retry(r *rand.Rand, smp *stats.Sample, servers []string) {
	x := r.Float64()
	switch {
	case smp.Status >= 500:
		if smp.Server == "gpu2" && x < 0.5 {
			smp.Retries = 1
		}
	case len(servers) > 1 && smp.Server == servers[1] && x < 0.12:
		smp.Retries, smp.Fallbacks, smp.Rescued = 1, 1, true
	case smp.Server == "gpu1" && x < 0.03:
		smp.Retries, smp.Rescued = 1, true
	}
}

// tokens is an engine's running token total after t seconds at about
// rate a second, swinging by half over a period of p seconds.
func tokens(rate, t, p float64) float64 {
	return rate*t - rate/2*p*math.Cos(t/p)
}

func (s *Sim) gauges(r *rand.Rand) stats.Gauges {
	l := load(s.now)
	t := float64(s.now.Unix() - s.started.Unix())
	// Engines are read every 5 seconds, as backendmetrics does.
	t = math.Floor(t/5) * 5
	readAt := s.started.UnixMilli() + int64(t)*1000
	cpan := min(8, 4+int(l/18)+r.IntN(2))
	return stats.Gauges{
		GlobalInflight: s.inflight(),
		Keys: map[string]stats.KeyGauge{
			"k-agents": {Name: "coding_agents", Inflight: 8, AtLimit: true},
			"k-index":  {Name: "doc_indexer", Inflight: cpan, AtLimit: cpan >= 8},
			"k-batch":  {Name: "batch_jobs", Inflight: 1 + r.IntN(3)},
			"k-lab":    {Name: "notebooks", Inflight: r.IntN(3)},
		},
		Servers: map[string]stats.ServerGauge{
			"gpu1": {Admitted: s.gpu1(), HasMetrics: true, Running: s.gpu1(), KVPercent: 41 + 20*math.Sin(float64(s.now.Unix())/37), HasKV: true,
				HasCache: true, CacheQueries: 5000 * t, CacheHits: 3550 * t,
				HasTokens: true, PromptTokens: tokens(9800, t, 41), GenerationTokens: tokens(1400, t, 23), ReadAt: readAt},
			"connector-lab-6": {Admitted: 24, HasMetrics: true, Running: 6, Waiting: s.labWaiting(), KVPercent: 94, HasKV: true,
				Preemptions: s.preemptions(), HasCache: true, CacheQueries: 3000 * t, CacheHits: 1740 * t,
				HasTokens: true, PromptTokens: tokens(4100, t, 53), GenerationTokens: tokens(690, t, 29), ReadAt: readAt},
			"gpu2": {Admitted: 1, HasMetrics: true, Running: 1, KVPercent: 12, HasKV: true,
				PromptTokens: 800 * t, HasCache: true, CacheHitRate: 0.64, HasTokens: true, ReadAt: readAt},
			"ollama1": {Admitted: 2 + r.IntN(2)},
			"edge2":   {Admitted: r.IntN(3)},
		},
	}
}

// dropped scripts a disk stall: for half a minute of every five, the
// accounting writer drops records.
func dropped(t time.Time) int64 {
	if c := t.Unix() % 300; c >= 200 && c < 230 {
		return (c - 199) * 7
	}
	return 0
}

func (s *Sim) gpu1() int       { return 10 + int(load(s.now)/6) }
func (s *Sim) labWaiting() int { return 16 + int(s.now.Unix()%5) }

// preemptions is the connector's engine preempting a request every 40 s: its
// KV cache is too small for what the edge sends it.
func (s *Sim) preemptions() float64 { return float64(12 + (s.now.Unix()-s.started.Unix())/40) }
func (s *Sim) inflight() int        { return 8 + 7 + 3 + 1 + s.gpu1() + 2 }

func poisson(r *rand.Rand, mean float64) int {
	if mean <= 0 {
		return 0
	}
	// Knuth: fine for the small means used here.
	lim, k, p := math.Exp(-mean), 0, 1.0
	for {
		p *= r.Float64()
		if p <= lim {
			return k
		}
		k++
	}
}

// Snapshot is the reply at the current simulated second.
func (s *Sim) Snapshot(since int64) adminapi.Stats {
	now := s.now
	r := s.rng(2)
	st := adminapi.Stats{
		NowMillis:     now.UnixMilli(),
		StartedMillis: s.started.UnixMilli(),
		Global: adminapi.GlobalInfo{MaxInflight: 256, Inflight: s.inflight(), RPS: 200, Burst: 400,
			Accounting: adminapi.AccountingInfo{Enabled: true, Dropped: dropped(now)}},
		Stats: s.store.Since(since, adminapi.MaxStatsBytes),
	}
	hour := now.Truncate(time.Hour).Add(time.Hour)
	day := now.Truncate(24 * time.Hour).Add(24 * time.Hour)
	inflightOf := map[string]int{"k-agents": 8, "k-index": min(8, 4+int(load(now)/18)), "k-batch": 2, "k-lab": 1}
	for _, k := range keys {
		ki := adminapi.KeyInfo{ID: k.id, Name: k.name, Connector: k.connector, ConcurrentRequests: k.conc,
			RequestsPerSecond: k.rps, Burst: k.burst, Inflight: inflightOf[k.id], TokensPerHour: k.tph}
		if k.tph > 0 {
			ki.HourUsed = k.tph*8/10 + s.quota%(k.tph/10)
			ki.HourResetsMillis, ki.DayResetsMillis = hour.UnixMilli(), day.UnixMilli()
		}
		st.Keys = append(st.Keys, ki)
	}
	wave := float64(now.Unix())
	st.Servers = []adminapi.ServerInfo{
		{Name: "edge2", Kind: "configured", Models: []string{"embed-small"}, Admitted: 1, MaxConcurrency: 16, QueueSize: 64},
		{Name: "gpu1", Kind: "configured", Models: []string{"chat-fast", "chat-large"},
			Admitted: s.gpu1(), MaxConcurrency: 32, QueueSize: 64,
			Metrics: &backendmetrics.Reading{Engine: "vllm", HasQueue: true, Running: float64(s.gpu1()),
				KVPercent: 41 + 20*math.Sin(wave/37), HasKV: true, PromptTokens: 9.1e8, GenerationTokens: 2.2e8, At: now, HasCache: true,
				Detail: &backendmetrics.Detail{Version: "0.11.2", KVTokens: 959138, KVDtype: "fp8", TTFTP50: 0.42, TTFTP95: 1.9}}},
		{Name: "gpu2", Kind: "configured", Models: []string{"embed-small"}, Admitted: 1, MaxConcurrency: 8, QueueSize: 16,
			Health: []adminapi.HealthInfo{{Backend: "auto-gpu2-1f2e3d4c5b6a", Model: "embed-small",
				CooldownUntilMillis: now.Add(time.Duration(40-now.Unix()%40) * time.Second).UnixMilli()}},
			Metrics: &backendmetrics.Reading{Engine: "sglang", HasQueue: true, Running: 1, KVPercent: 12, HasKV: true, HasCache: true, CacheHitRate: 0.64, At: now,
				Detail: &backendmetrics.Detail{Version: "0.5.21", KVTokens: 384896, MaxRunning: 8, TTFTP50: 0.9, TTFTP95: 3.2}}},
		{Name: "ollama1", Kind: "configured", Models: []string{"local-30b"}, Admitted: 2 + r.IntN(2), MaxConcurrency: 4, QueueSize: 16,
			Metrics: &backendmetrics.Reading{Engine: "ollama", At: now, Loaded: []backendmetrics.LoadedModel{
				{Name: "local-30b", VRAMBytes: 19e9, ExpiresAt: now.Add(4 * time.Minute), ParameterSize: "30.5B", Quantization: "Q4_K_M"},
				{Name: "nomic-embed-text:latest", VRAMBytes: 6e8, ExpiresAt: now.Add(90 * time.Second)}}}},
	}
	st.Models = []adminapi.ModelInfo{
		{Name: "chat-fast", Strategy: "single"},
		{Name: "chat-large", Strategy: "least-inflight", Affinity: true},
		{Name: "embed-small", Strategy: "round-robin"},
		{Name: "local-30b", Strategy: "single"},
	}
	st.Connectors = []connector.Record{{
		Name: "connector-lab-6", KeyName: "lab", Namespace: "lab", Remote: "203.0.113.50:51834", AgeMillis: 3*3600_000 + 12*60_000,
		State: "serving", Models: []connector.Model{{Name: "chat-large", ContextLength: 131072}},
		Admitted: 24, MaxConcurrency: 24, Streams: 24, Requests: 18342, Failures: 3, Host: "9f3c2a7d5e8b41c6a0d7f2e9b3c5a1d8",
		Metrics: &backendmetrics.Reading{Engine: "vllm", HasQueue: true, Running: 6, Waiting: float64(s.labWaiting()), KVPercent: 94, HasKV: true,
			PromptTokens: 3.3e8, GenerationTokens: 7.1e7, Preemptions: s.preemptions(), HasCache: true, At: now,
			GPUs: simGPUs(wave)},
	}}
	st.Requests = s.requests(r)
	// Its own generator, so the frames drawn from r do not move.
	st.Recent = s.recent(s.rng(4))
	return st
}

// recent makes up the last requests to finish, newest first: mostly
// successes, with the failures the script has — gpu2 refusing
// connections, the connector timing out and queueing, and a stream that
// broke after its headers.
func (s *Sim) recent(r *rand.Rand) []inflight.Finished {
	out := make([]inflight.Finished, 0, inflight.RecentCap)
	at := s.now
	for i := range inflight.RecentCap {
		k := keys[r.IntN(len(keys)-1)]
		model := k.models[r.IntN(len(k.models))]
		servers := serverOf[model]
		f := inflight.Finished{RequestID: fmt.Sprintf("req-%04x%04x", at.Unix()&0xffff, 0x100+i), KeyID: k.id, KeyName: k.name,
			Model: model, Server: servers[r.IntN(len(servers))], Endpoint: "POST /v1/chat/completions", Status: 200, ErrorClass: "ok",
			TTFBMillis: int64(150 + r.IntN(1800)), TokensIn: int64(400 + r.IntN(3000)), TokensOut: int64(80 + r.IntN(900)),
			UserAgent: k.ua, FinishedMillis: at.UnixMilli()}
		f.DurationMillis = f.TTFBMillis + f.TokensOut*int64(20+r.IntN(40))
		f.BytesOut = f.TokensOut * 6
		if model == "embed-small" {
			f.Endpoint, f.TokensOut, f.BytesOut = "POST /v1/embeddings", 0, 4096
		}
		switch x := r.Float64(); {
		case f.Server == "gpu2" && x < 0.35:
			f.Status, f.ErrorClass, f.TTFBMillis, f.TokensIn, f.TokensOut, f.BytesOut = 502, "backend_connect", 0, 0, 0, 120
			f.DurationMillis = int64(2 + r.IntN(30))
		case f.Server == "connector-lab-6" && x < 0.06:
			f.Status, f.ErrorClass, f.TTFBMillis, f.TokensIn, f.TokensOut, f.BytesOut = 504, "backend_timeout", 0, 0, 0, 140
			f.DurationMillis = 120_000
		case f.Server == "connector-lab-6" && x < 0.12:
			f.Status, f.ErrorClass, f.TTFBMillis, f.TokensIn, f.TokensOut, f.BytesOut = 503, "queue_timeout", 0, 0, 0, 150
			f.DurationMillis = 30_000
		case f.Server == "gpu1" && x < 0.04:
			f.ErrorClass = "backend_stream_error"
			f.BytesOut /= 3
		}
		out = append(out, f)
		at = at.Add(-time.Duration(50+r.IntN(900)) * time.Millisecond)
	}
	return out
}

// requests makes up the live table: the harness key's eight, the
// connector's 24 mostly waiting on vLLM's queue, and a few others.
func (s *Sim) requests(r *rand.Rand) []inflight.Record {
	var out []inflight.Record
	add := func(k key, model, server string, phase inflight.Phase, age time.Duration) {
		rec := inflight.Record{RequestID: fmt.Sprintf("req-%04x%04x", s.now.Unix()&0xffff, len(out)), KeyID: k.id, KeyName: k.name,
			Remote: net.JoinHostPort(k.remote, strconv.Itoa(40000+r.IntN(20000))), UserAgent: k.ua, Endpoint: "/v1/chat/completions",
			Model: model, Backend: server, Phase: phase, AgeMillis: age.Milliseconds(), BytesIn: int64(2000 + r.IntN(30000))}
		rec.PhaseMillis = rec.AgeMillis
		switch phase {
		case inflight.PhaseStreaming:
			rec.TTFBMillis = int64(300 + r.IntN(2000))
			rec.PhaseMillis = rec.AgeMillis - rec.TTFBMillis
			rec.BytesOut = int64(r.IntN(40000))
		case inflight.PhaseWaiting:
			rec.PhaseMillis = rec.AgeMillis - int64(r.IntN(200))
		}
		out = append(out, rec)
	}
	for i := range 8 {
		ph := inflight.PhaseStreaming
		if i%3 == 0 {
			ph = inflight.PhaseWaiting
		}
		add(keys[0], keys[0].models[i%2], "gpu1", ph, time.Duration(2+r.IntN(60))*time.Second)
	}
	for i := range 6 {
		ph := inflight.PhaseWaiting
		if i < 2 {
			ph = inflight.PhaseStreaming
		}
		add(keys[1], keys[1].models[0], "connector-lab-6", ph, time.Duration(20+r.IntN(150))*time.Second)
	}
	add(keys[2], "local-30b", "ollama1", inflight.PhaseStreaming, 4*time.Second)
	add(keys[2], "chat-fast", "gpu1", inflight.PhaseQueued, 1200*time.Millisecond)
	add(keys[4], "embed-small", "edge2", inflight.PhaseSending, 300*time.Millisecond)
	add(keys[3], "local-30b", "ollama1", inflight.PhaseReading, 80*time.Millisecond)
	return out
}

var usageBackend = map[string][]string{
	"chat-large":  {"auto-gpu1-6a1d0c3e9b27", "connector-lab-3", "connector-lab-6"},
	"chat-fast":   {"auto-gpu1-0f9e8d7c6b5a"},
	"local-30b":   {"auto-ollama1-3c4d5e6f7a8b"},
	"embed-small": {"auto-gpu2-1f2e3d4c5b6a", "auto-edge2-9a8b7c6d5e4f"},
}

// WriteUsage writes a month of accounting records ending at the
// current simulated second, busier in working hours and on weekdays, in
// the daemon's usage.jsonl format.
func (s *Sim) WriteUsage(w io.Writer) error {
	bw := bufio.NewWriter(w)
	enc := json.NewEncoder(bw)
	r := rand.New(rand.NewPCG(s.seed, 99))
	end := s.now
	for t := end.Add(-31 * 24 * time.Hour).Truncate(time.Hour); t.Before(end); t = t.Add(time.Hour) {
		busy := 0.3 + 0.7*math.Max(0, math.Sin(float64(t.Hour()-6)/24*2*math.Pi))
		if wd := t.Weekday(); wd == time.Saturday || wd == time.Sunday {
			busy *= 0.35
		}
		for _, k := range keys {
			if k.share == 0 {
				continue
			}
			for range poisson(r, 30*busy*k.share) {
				model := k.models[r.IntN(len(k.models))]
				bs := usageBackend[model]
				in, out := int64(400+r.IntN(3000)), int64(80+r.IntN(900))
				status := "exact"
				if r.Float64() < 0.01 {
					status = "unknown"
				}
				rec := map[string]any{
					"time": t.Add(time.Duration(r.IntN(3600)) * time.Second).Format(time.RFC3339Nano), "request_id": "sim",
					"key_id": k.id, "model": model, "backend": bs[r.IntN(len(bs))], "endpoint": "/v1/chat/completions",
					"status": 200, "input_tokens": in, "output_tokens": out, "total_tokens": in + out,
					"cached_tokens": in / 4, "usage_status": status, "charged_tokens": in + out,
				}
				if model == "chat-large" { // the reasoning model
					rec["reasoning_tokens"] = out / 3
				}
				if err := enc.Encode(rec); err != nil {
					return err
				}
			}
		}
	}
	return bw.Flush()
}

// simGPUs is an eight-way H100 host, one GPU held at its power cap.
func simGPUs(wave float64) []backendmetrics.GPU {
	f := func(v float64) *float64 { return &v }
	var gs []backendmetrics.GPU
	for i := range 8 {
		load := 88 + 10*math.Sin(wave/17+float64(i))
		g := backendmetrics.GPU{Index: i, Name: "NVIDIA H100 80GB HBM3", Util: f(math.Round(load)), MemUtil: f(math.Round(load * 0.6)),
			MemUsed: f(71.2e9), MemTotal: f(85.5e9), TempC: f(float64(64 + i)), PowerW: f(math.Round(5.5 * load)), PowerLimitW: f(700),
			ClockMHz: f(1980), MaxClockMHz: f(1980), PState: "P0", ECCErrors: f(0), Driver: "580.95.05"}
		if i == 5 {
			g.TempC, g.PowerW, g.ClockMHz, g.Throttle = f(84), f(700), f(1755), backendmetrics.ThrottlePowerCap
		}
		gs = append(gs, g)
	}
	return gs
}
