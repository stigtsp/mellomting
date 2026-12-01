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

	"mellomting/internal/acme"
	"mellomting/internal/agent"
	"mellomting/internal/inflight"
)

// Snapshot is the response of GET /inflight.
type Snapshot struct {
	Requests []inflight.Record `json:"requests"`
	// Agents lists attached agents (PLAN §104): null when agents are
	// disabled, [] when enabled with none attached, so top can tell the
	// two apart.
	Agents []agent.Record `json:"agents"`
}

// Agents lists attached agents.
type Agents interface {
	Snapshot() []agent.Record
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
// route table with no catch-all (PLAN §11.3): this socket answers one
// question and nothing else.
//
// agents may be nil (agents disabled); st may be nil (no statistics),
// which leaves GET /stats a 404 like any unknown route; certs may be nil
// (no tls.acme), which does the same for the /acme routes.
//
// POST /acme/retry is the one route that changes anything. It only clears
// backoff schedules: the manager's order ceilings and the CA's Retry-After
// still hold, so even a caller looping on it cannot flood the CA.
func Handler(live *inflight.Registry, agents Agents, st StatsSource, certs CertSource) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /inflight", func(w http.ResponseWriter, _ *http.Request) {
		snap := Snapshot{Requests: live.Snapshot()}
		if agents != nil {
			snap.Agents = agents.Snapshot()
		}
		body, err := json.Marshal(snap)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	})
	if st != nil {
		mux.HandleFunc("GET /stats", func(w http.ResponseWriter, r *http.Request) {
			var since int64
			if v := r.URL.Query().Get("since"); v != "" {
				n, err := strconv.ParseInt(v, 10, 64)
				if err != nil || n < 0 {
					http.Error(w, "since must be a non-negative integer", http.StatusBadRequest)
					return
				}
				since = n
			}
			// Logs only for a caller that asks: -1 is none.
			logsAfter := int64(-1)
			if v := r.URL.Query().Get("logs_after"); v != "" {
				n, err := strconv.ParseInt(v, 10, 64)
				if err != nil || n < 0 {
					http.Error(w, "logs_after must be a non-negative integer", http.StatusBadRequest)
					return
				}
				logsAfter = n
			}
			body, err := json.Marshal(st.Stats(since, logsAfter))
			if err != nil {
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
		})
	}
	if certs != nil {
		mux.HandleFunc("GET /acme", func(w http.ResponseWriter, _ *http.Request) {
			body, err := json.Marshal(certs.Status())
			if err != nil {
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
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
