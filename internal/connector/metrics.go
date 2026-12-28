package connector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"sync"
	"time"

	"mellomting/internal/backendmetrics"
)

const (
	// MetricsPath is answered by the connector itself with its local
	// server's load report; it is never relayed (PLAN §104).
	MetricsPath = "/mellomting/backend-metrics"
	// maxConnectorMetricsBytes bounds the reply the edge accepts.
	maxConnectorMetricsBytes = 16 << 10
	// metricsCache spares the local server when several readers ask at
	// once; the edge asks every few seconds at most.
	metricsCache = 2 * time.Second
	// metricsTimeout bounds one read on either side.
	metricsTimeout = 2 * time.Second
)

// metricsHandler serves the local server's report, read only when the
// edge asks. enabled false is the connector operator refusing to share
// their server's load (attach.metrics: false): every ask is a 404.
//
// The report's Detail goes only to an edge that asks with
// metricsDetailQuery: older edges refuse unknown fields, and would
// otherwise lose the whole report.
//
// GPUs go only to an edge that also sends GPUHeader, for the same
// reason; gpus is nil when the connector collects none.
func metricsHandler(enabled bool, fetch backendmetrics.Fetch, gpus func() []backendmetrics.GPU) http.Handler {
	var mu sync.Mutex
	var at time.Time
	var reading *backendmetrics.Reading
	var failed bool // the last read, rather than there being no report
	var tracker backendmetrics.Tracker
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !enabled {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if time.Since(at) > metricsCache {
			ctx, cancel := context.WithTimeout(r.Context(), metricsTimeout)
			got, ok, err := tracker.Read(ctx, fetch)
			cancel()
			reading, failed = nil, err != nil
			if err == nil && ok {
				reading = &got
			}
			at = time.Now()
		}
		if failed {
			// Not a 404: the edge would not ask again for minutes.
			http.Error(w, "backend unavailable", http.StatusServiceUnavailable)
			return
		}
		if reading == nil {
			http.NotFound(w, r)
			return
		}
		out := *reading
		if r.URL.RawQuery != metricsDetailQuery {
			out = out.Basic()
		} else if gpus != nil && r.Header.Get(GPUHeader) == "1" {
			out.GPUs = gpus()
		}
		body, err := json.Marshal(out)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	})
}

// metricsDetailQuery is how an edge asks for the report's Detail.
const metricsDetailQuery = "detail=1"

// GPUHeader, set to 1 beside metricsDetailQuery, is how an edge asks
// for the host's GPUs. A header, not another query: an older connector
// matches the query exactly and would drop Detail too.
const GPUHeader = "Mellomting-GPUs"

// localFetch reads the local server's own endpoints with its bearer
// token, never the edge's.
// concurrency is what the connector tells the edge its server takes at
// once: attach.max_concurrency, else what the server reports, else 0,
// which sends nothing and leaves the edge's limit. Asked at every
// attach, as the server may have restarted with another setting. With
// attach.metrics off the server is not asked: its operator chose to tell
// the edge nothing about it.
func concurrency(ctx context.Context, o Options) int {
	if o.MaxConcurrency > 0 || !o.Metrics {
		return o.MaxConcurrency
	}
	ctx, cancel := context.WithTimeout(ctx, concurrencyProbeTimeout)
	defer cancel()
	n := backendmetrics.MaxConcurrency(ctx, localFetch(o))
	if n > 0 && o.Log != nil {
		o.Log.Info("server reports its concurrency", "max_concurrency", n)
	}
	return n
}

// concurrencyProbeTimeout bounds asking the server, so a slow one
// delays an attach by no more than this.
const concurrencyProbeTimeout = 5 * time.Second

func localFetch(o Options) backendmetrics.Fetch {
	client := localProbeClient(o)
	return func(ctx context.Context, path string, limit int64) (int, []byte, error) {
		u := o.Backend.Clone()
		u.Path = path
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return 0, nil, err
		}
		if o.BackendKey != "" {
			req.Header.Set("Authorization", "Bearer "+o.BackendKey)
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(io.LimitReader(resp.Body, limit))
		return resp.StatusCode, b, err
	}
}

// decodeConnectorMetrics accepts a connector's report only in the exact
// shape, within the size bound, and with every figure clamped: the
// connector's operator is not the edge's (PLAN §104.6).
func decodeConnectorMetrics(r io.Reader) (*backendmetrics.Reading, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxConnectorMetricsBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxConnectorMetricsBytes {
		return nil, errors.New("connector metrics too large")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var out backendmetrics.Reading
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	if err := backendmetrics.Sanitize(&out); err != nil {
		return nil, err
	}
	// The edge's clock, not the connector's.
	out.At = time.Now()
	return &out, nil
}

// pollConnectorMetrics asks one attachment for its report over rt, the
// attachment's raw transport: outside admission and outside the
// request and failure counters, so observing a connector never changes
// what routing or the operator sees of its traffic. It returns when to
// ask next.
func pollConnectorMetrics(ctx context.Context, rt http.RoundTripper, a *attachment) time.Duration {
	ctx, cancel := context.WithTimeout(ctx, metricsTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://connector.invalid"+MetricsPath+"?"+metricsDetailQuery, nil)
	if err != nil {
		return backendmetrics.Retry
	}
	req.Header.Set(GPUHeader, "1")
	resp, err := rt.RoundTrip(req)
	if err != nil {
		a.metrics.Store(nil)
		return backendmetrics.Retry
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusServiceUnavailable {
		a.metrics.Store(nil) // the connector could not read its server just now
		return backendmetrics.Retry
	}
	if resp.StatusCode != http.StatusOK {
		// An older connector, one whose operator refused, or a server that
		// publishes nothing.
		a.metrics.Store(nil)
		return backendmetrics.Absent
	}
	m, err := decodeConnectorMetrics(resp.Body)
	if err != nil {
		a.metrics.Store(nil)
		return backendmetrics.Absent
	}
	a.metrics.Store(m)
	return backendmetrics.Interval
}

// fresh is r unless it is older than backendmetrics.Stale, as the
// configured servers' poller shows them. A draining attachment is not
// polled again, and a poll can take its time, so without the bound a
// reading could stand for minutes; r.At is the edge's clock, so a
// reader can show its age.
func fresh(r *backendmetrics.Reading, now time.Time) *backendmetrics.Reading {
	if r == nil || now.Sub(r.At) > backendmetrics.Stale {
		return nil
	}
	return r
}

// maxMetricsPolls bounds the connector polls in flight at once. Each is
// bounded by metricsTimeout, so a slow connector holds one slot, not the
// schedule of every other.
const maxMetricsPolls = 8

// metricsPolls schedules connector polls: each attachment on its own due
// time, at most maxMetricsPolls at once, and never two for one.
type metricsPolls struct {
	poll func(context.Context, *attachment) time.Duration
	due  map[*attachment]time.Time
	busy map[*attachment]bool
	// done carries finished polls back. It holds maxMetricsPolls, as
	// many as can be running, so a poll never blocks on its send, even
	// after the loop has gone.
	done chan polled
}

type polled struct {
	a    *attachment
	next time.Time
}

func newMetricsPolls(poll func(context.Context, *attachment) time.Duration) *metricsPolls {
	return &metricsPolls{poll: poll, due: map[*attachment]time.Time{}, busy: map[*attachment]bool{},
		done: make(chan polled, maxMetricsPolls)}
}

// start records the polls that have finished, then starts those of
// ready that are due while slots remain. ready is every attachment that
// may be polled; the rest are forgotten.
func (m *metricsPolls) start(ctx context.Context, now time.Time, ready []*attachment) {
	for settled := false; !settled; {
		select {
		case p := <-m.done:
			delete(m.busy, p.a)
			m.due[p.a] = p.next
		default:
			settled = true
		}
	}
	keep := make(map[*attachment]bool, len(ready))
	for _, a := range ready {
		keep[a] = true
	}
	for a := range m.due {
		if !keep[a] && !m.busy[a] {
			delete(m.due, a)
		}
	}
	var due []*attachment
	for _, a := range ready {
		if !m.busy[a] && !now.Before(m.due[a]) {
			due = append(due, a)
		}
	}
	// Longest overdue first, so with every slot taken no attachment
	// waits behind others that keep coming due.
	slices.SortStableFunc(due, func(x, y *attachment) int { return m.due[x].Compare(m.due[y]) })
	for _, a := range due[:min(len(due), maxMetricsPolls-len(m.busy))] {
		m.busy[a] = true
		go func() {
			next := m.poll(ctx, a)
			m.done <- polled{a, time.Now().Add(next)}
		}()
	}
}

// PollMetrics asks every serving attachment for its report on its own
// schedule until ctx ends. The daemon runs it only when an admin socket
// can show the result.
func (g *Registry) PollMetrics(ctx context.Context) {
	polls := newMetricsPolls(func(ctx context.Context, a *attachment) time.Duration {
		return pollConnectorMetrics(ctx, a.tr, a)
	})
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		g.mu.Lock()
		var ready []*attachment
		for _, a := range g.atts {
			if a.client != nil && !a.draining.Load() {
				ready = append(ready, a)
			}
		}
		g.mu.Unlock()
		polls.start(ctx, time.Now(), ready)
	}
}
