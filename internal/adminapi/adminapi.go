// Package adminapi serves the daemon's live-request view over a
// dedicated socket (PLAN §43).
//
// It is deliberately not part of the ingress surface. What it answers —
// every caller's address, user agent, key and token use — is exactly
// what one tenant must not learn about another, and the ingress is open
// to every client that holds a key. The separation is the socket's file
// permissions: the daemon creates it 0600, so only the service account
// and root can read it, and no API key grants access to it.
package adminapi

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"mellomting/internal/acme"
	"mellomting/internal/connector"
	"mellomting/internal/inflight"
)

// Snapshot is the response of GET /inflight.
type Snapshot struct {
	Requests []inflight.Record `json:"requests"`
	// Connectors lists attached connectors (PLAN §104): null when connectors are
	// disabled, [] when enabled with none attached, so top can tell the
	// two apart.
	Connectors []connector.Record `json:"connectors"`
}

// Connectors lists attached connectors.
type Connectors interface {
	Snapshot() []connector.Record
}

// CertSource is the ACME manager: certificate state for top, and a way to
// clear a domain's backoff after the operator fixed what made it fail.
type CertSource interface {
	Status() []acme.DomainStatus
	Retry(domain string) error
}

// maxRetryForm bounds the POST /acme/retry body: one domain name.
const maxRetryForm = 4 << 10

// Handler serves the admin routes. Like the ingress it is an explicit
// route table with no catch-all (PLAN §11.3).
//
// connectors may be nil (connectors disabled); st may be nil (no statistics),
// which leaves GET /stats a 404 like any unknown route; certs may be nil
// (no tls.acme), which does the same for the /acme routes.
//
// POST /acme/retry is the one route that changes anything. It only clears
// backoff schedules: the manager's order ceilings and the CA's Retry-After
// still hold, so even a caller looping on it cannot flood the CA.
func Handler(live *inflight.Registry, connectors Connectors, st StatsSource, certs CertSource) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /inflight", func(w http.ResponseWriter, _ *http.Request) {
		snap := Snapshot{Requests: live.Snapshot()}
		if connectors != nil {
			snap.Connectors = connectors.Snapshot()
		}
		body, err := json.Marshal(snap)
		writeJSON(w, body, err)
	})
	if st != nil {
		slots := make(chan struct{}, 8)
		statsHandler := func(w http.ResponseWriter, r *http.Request) {
			query := r.URL.Query()
			cursor := func(key string, fallback int64) (int64, bool) {
				v := query.Get(key)
				if v == "" {
					return fallback, true
				}
				n, err := strconv.ParseInt(v, 10, 64)
				if err != nil || n < 0 {
					http.Error(w, key+" must be a non-negative integer", http.StatusBadRequest)
					return 0, false
				}
				return n, true
			}
			since, ok := cursor("since", 0)
			if !ok {
				return
			}
			logsAfter, ok := cursor("logs_after", -1)
			if !ok {
				return
			}
			if r.URL.Path == "/stats/stream" {
				if r.Method != http.MethodGet {
					w.Header().Set("Allow", http.MethodGet)
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				select {
				case slots <- struct{}{}:
					defer func() { <-slots }()
				default:
					http.Error(w, "too many live viewers", http.StatusServiceUnavailable)
					return
				}
				streamStats(w, r, live, st, since, logsAfter)
				return
			}
			frame := st.Stats(since, logsAfter)
			body, err := marshalStats(&frame)
			writeJSON(w, body, err)
		}
		mux.HandleFunc("GET /stats", statsHandler)
		mux.HandleFunc("GET /stats/stream", statsHandler)
	}
	if certs != nil {
		mux.HandleFunc("GET /acme", func(w http.ResponseWriter, _ *http.Request) {
			body, err := json.Marshal(certs.Status())
			writeJSON(w, body, err)
		})
		mux.HandleFunc("POST /acme/retry", func(w http.ResponseWriter, r *http.Request) {
			r.Body = http.MaxBytesReader(w, r.Body, maxRetryForm)
			if err := r.ParseForm(); err != nil {
				http.Error(w, "invalid form", http.StatusBadRequest)
				return
			}
			domains := []string{r.PostForm.Get("domain")}
			if domains[0] == "" {
				domains = domains[:0]
				for _, s := range certs.Status() {
					domains = append(domains, s.Domain)
				}
			}
			for _, d := range domains {
				if err := certs.Retry(d); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			for _, d := range domains {
				_, _ = w.Write([]byte("retry scheduled for " + d + "\n"))
			}
		})
	}
	return mux
}

func writeJSON(w http.ResponseWriter, body []byte, err error) {
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

// streamStats sends at most five frames per second per viewer. Only the
// one-second heartbeat builds history, metadata and log deltas.
func streamStats(w http.ResponseWriter, r *http.Request, live *inflight.Registry, src StatsSource, since, logsAfter int64) {
	controller := http.NewResponseController(w)
	w.Header().Set("Content-Type", "application/x-ndjson")
	var nextFull time.Time
	for r.Context().Err() == nil {
		changed := live.Changes()
		now := time.Now()
		full := !now.Before(nextFull)
		var frame Stats
		if full {
			frame = src.Stats(since, logsAfter)
			nextFull = now.Add(time.Second)
		} else {
			frame = Stats{LiveOnly: true, Global: GlobalInfo{Inflight: src.Inflight()}, NowMillis: now.UnixMilli(), Requests: live.Snapshot(), Recent: live.Recent()}
		}
		body, err := marshalStats(&frame)
		if err != nil || len(body) > MaxStatsReply {
			return
		}
		if err := controller.SetWriteDeadline(time.Now().Add(3 * time.Second)); err != nil {
			return
		}
		if _, err := w.Write(append(body, '\n')); err != nil {
			return
		}
		if err := controller.Flush(); err != nil {
			return
		}
		if full {
			since = frame.Stats.Seq
			if n := len(frame.Logs); n > 0 {
				logsAfter = int64(frame.Logs[n-1].Seq)
			}
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(time.Until(nextFull)):
		case <-changed:
		}
		if delay := time.Until(now.Add(200 * time.Millisecond)); delay > 0 {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(delay):
			}
		}
	}
}
