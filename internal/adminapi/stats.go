package adminapi

import (
	"encoding/json"

	"mellomting/internal/backendmetrics"
	"mellomting/internal/connector"
	"mellomting/internal/inflight"
	"mellomting/internal/logging"
	"mellomting/internal/stats"
)

// MaxStatsBytes bounds the history in a /stats reply and MaxLogBytes its
// log records; top reads at most 4.5 MiB, which leaves room for the rest.
const (
	MaxStatsReply = 9 << 19
	MaxStatsBytes = 3 << 20
	MaxLogBytes   = 256 << 10
)

// Stats is the response of GET /stats: the throughput history and
// everything `mellomting top` sets beside it — limits, live load,
// backend reports — so one poll draws a whole frame.
type Stats struct {
	// LiveOnly frames replace just the request tables between history updates.
	LiveOnly      bool         `json:"live_only,omitempty"`
	NowMillis     int64        `json:"now_ms"`
	StartedMillis int64        `json:"started_ms"`
	Global        GlobalInfo   `json:"global"`
	Stats         stats.Export `json:"stats"`
	// Keys lists every key in the store, so history from usage.jsonl
	// resolves to names; secrets are never included.
	Keys    []KeyInfo    `json:"keys"`
	Servers []ServerInfo `json:"servers"`
	// Models is each configured model's routing; an attached model,
	// absent here, is always least-inflight.
	Models     []ModelInfo        `json:"models,omitempty"`
	Connectors []connector.Record `json:"connectors"`
	Requests   []inflight.Record  `json:"requests"`
	// Recent is the last requests to finish, newest first, at most
	// inflight.RecentCap; empty from a daemon without the ring.
	Recent []inflight.Finished `json:"recent,omitempty"`
	// Logs is the daemon's log records after the logs_after the request
	// gave (none without it), oldest first, at most MaxLogBytes of them;
	// LogsFirst is the oldest record the daemon still holds, so a reader
	// further behind knows it missed some. Both are empty from a daemon
	// without the log ring.
	Logs        []logging.Entry `json:"logs,omitempty"`
	OmittedRows []string        `json:"omitted_rows,omitempty"`
	LogsFirst   uint64          `json:"logs_first,omitempty"`
}

// GlobalInfo is the daemon-wide limits and their live use.
type GlobalInfo struct {
	MaxInflight int            `json:"max_inflight"`
	Inflight    int            `json:"inflight"`
	RPS         float64        `json:"rps,omitempty"`
	Burst       int            `json:"burst,omitempty"`
	Accounting  AccountingInfo `json:"accounting"`
}

// AccountingInfo says whether usage is recorded, and how many records
// the writer dropped because the disk could not keep up.
type AccountingInfo struct {
	Enabled bool  `json:"enabled"`
	Dropped int64 `json:"dropped,omitempty"`
}

// KeyInfo is a key's limits beside its live use.
type KeyInfo struct {
	ID                 string  `json:"id"`
	Name               string  `json:"name"`
	Connector          string  `json:"connector,omitempty"`
	ConcurrentRequests int     `json:"concurrent_requests,omitempty"`
	RequestsPerSecond  float64 `json:"requests_per_second,omitempty"`
	Burst              int     `json:"burst,omitempty"`
	Inflight           int     `json:"inflight,omitempty"`
	TokensPerHour      int64   `json:"tokens_per_hour,omitempty"`
	TokensPerDay       int64   `json:"tokens_per_day,omitempty"`
	HourUsed           int64   `json:"hour_used,omitempty"`
	DayUsed            int64   `json:"day_used,omitempty"`
	HourResetsMillis   int64   `json:"hour_resets_ms,omitempty"`
	DayResetsMillis    int64   `json:"day_resets_ms,omitempty"`
}

// ServerInfo is one inference server (Kind "configured") or connector
// attachment (Kind "connector"): the edge's admission beside the server's
// own report.
type ServerInfo struct {
	Name           string                  `json:"name"`
	Kind           string                  `json:"kind"`
	Models         []string                `json:"models,omitempty"`
	Admitted       int                     `json:"admitted"`
	Queued         int                     `json:"queued"`
	MaxConcurrency int                     `json:"max_concurrency"`
	QueueSize      int                     `json:"queue_size"`
	Health         []HealthInfo            `json:"health,omitempty"`
	Metrics        *backendmetrics.Reading `json:"metrics,omitempty"`
}

// ModelInfo is how a configured model picks among its servers, and
// whether session affinity applies to it (PLAN §20).
type ModelInfo struct {
	Name     string `json:"name"`
	Strategy string `json:"strategy"`
	Affinity bool   `json:"affinity,omitempty"`
}

// HealthInfo is a model's backend on this server in passive-health
// cooldown.
type HealthInfo struct {
	Backend             string `json:"backend"`
	Model               string `json:"model"`
	CooldownUntilMillis int64  `json:"cooldown_until_ms"`
}

// StatsSource assembles a Stats reply. The daemon implements it; the
// handler only parses the request and encodes the result.
type StatsSource interface {
	// logsAfter < 0 asks for no log records.
	Stats(since, logsAfter int64) Stats
	Inflight() int
}

// marshalStats keeps ordered prefixes of the live collections. The history
// and log ring already budget their own output.
func marshalStats(st *Stats) ([]byte, error) {
	base := *st
	base.Stats.Series, base.Recent, base.Logs = nil, nil, nil
	base.Keys, base.Servers, base.Connectors, base.Requests, base.Models = nil, nil, nil, nil, nil
	envelope, err := json.Marshal(base)
	if err != nil {
		return nil, err
	}
	// Reserve space for omitted_rows and array delimiters.
	left := MaxStatsReply - len(envelope) - 256
	st.Stats.Series = fitRows(st.Stats.Series, "series", &left, &st.OmittedRows)
	st.Recent = fitRows(st.Recent, "recent", &left, &st.OmittedRows)
	st.Logs = fitRows(st.Logs, "logs", &left, &st.OmittedRows)
	st.Requests = fitRows(st.Requests, "requests", &left, &st.OmittedRows)
	st.Keys = fitRows(st.Keys, "keys", &left, &st.OmittedRows)
	st.Servers = fitRows(st.Servers, "servers", &left, &st.OmittedRows)
	st.Models = fitRows(st.Models, "models", &left, &st.OmittedRows)
	st.Connectors = fitRows(st.Connectors, "connectors", &left, &st.OmittedRows)
	if len(st.OmittedRows) > 0 {
		st.Stats.Truncated = true
	}
	return json.Marshal(st)
}

func fitRows[T any](rows []T, name string, left *int, omitted *[]string) []T {
	for i := range rows {
		b, err := json.Marshal(rows[i])
		if err != nil {
			return rows // marshalStats propagates the encoding error.
		}
		if len(b)+1 > *left {
			*omitted = append(*omitted, name)
			return rows[:i]
		}
		*left -= len(b) + 1
	}
	return rows
}
