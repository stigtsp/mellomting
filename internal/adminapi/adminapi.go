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

// Handler serves the admin routes. Like the ingress it is an explicit
// route table with no catch-all (PLAN §11.3): this socket answers one
// question and nothing else.
//
// agents may be nil (agents disabled); st may be nil (no statistics),
// which leaves GET /stats a 404 like any unknown route.
func Handler(live *inflight.Registry, agents Agents, st StatsSource) http.Handler {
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
	return mux
}
