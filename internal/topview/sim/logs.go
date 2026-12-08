package sim

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"mellomting/internal/logging"
	"mellomting/internal/stats"
)

// The simulated daemon's log: the lines a real one writes, with the
// fields cmd/mellomting/serve.go, connector/edge.go, httpapi and the proxy
// give them, at simulated times.

func (s *Sim) logAt(t time.Time, level slog.Level, msg string, args ...any) {
	rec := slog.NewRecord(t, level, msg, 0)
	rec.Add(args...)
	_ = s.log.Handle(context.Background(), rec)
}

func newLog() (*logging.Ring, slog.Handler) {
	ring := logging.NewRing()
	l, _ := logging.NewWithRing(io.Discard, "info", "json", ring)
	return ring, l.Handler()
}

// startupLogs are the lines before the five-minute window: startup, a
// users reload, and a connector that reconnected.
func (s *Sim) startupLogs() {
	t := s.started
	at := func(d time.Duration) time.Time { return t.Add(d) }
	s.logAt(at(0), slog.LevelInfo, "configuration loaded", "path", "/etc/mellomting/config.yaml", "origin", "system")
	s.logAt(at(3*time.Millisecond), slog.LevelInfo, "admin socket ready", "address", "/run/mellomting/admin.sock")
	s.logAt(at(9*time.Millisecond), slog.LevelInfo, "accounting enabled", "path", "/var/log/mellomting/usage.jsonl",
		"fsync", "interval", "queue_size", 4096)
	s.logAt(at(9*time.Millisecond), slog.LevelInfo, "connectors enabled", "max_attachments", 16, "max_concurrency", 24, "max_models", 64)
	s.logAt(at(10*time.Millisecond), slog.LevelInfo, "configuration loaded", "backends", 6, "models", 4, "keys", 5,
		"accounting_enabled", true)
	s.logAt(at(14*time.Millisecond), slog.LevelInfo, "sandbox enforced", "backend", "landlock", "mode", "required",
		"kernel_abi", 8, "applied_abi", 8, "ipc_scoped", true, "rules", []string{"read /etc/mellomting/users.yaml",
			"write /var/log/mellomting/usage.jsonl", "connect tcp 8000", "connect tcp 11434"})
	s.logAt(at(15*time.Millisecond), slog.LevelInfo, "mellomting ready", "version", "1.4.0", "network", "tcp",
		"address", "0.0.0.0:8443", "tls", true, "backends", 6, "models", 4)
	s.logAt(at(41*time.Second), slog.LevelInfo, "connector attached", "connector", "connector-lab-3", "key", "lab", "namespace", "lab",
		"remote", "203.0.113.24", "models", "chat-large", "max_concurrency", 24, "discovery_ms", 212)
	end := s.now.Add(-time.Minute)
	s.logAt(end.Add(-90*time.Minute), slog.LevelInfo, "users reloaded", "keys", 5)
	s.logAt(end.Add(-6*time.Minute), slog.LevelWarn, "connector model discovery failed", "connector", "connector-lab-3", "key", "lab",
		"remote", "203.0.113.24", "error", "GET /v1/models: context deadline exceeded", "max_models", 64)
	s.logAt(end.Add(-6*time.Minute+20*time.Second), slog.LevelInfo, "connector detached", "connector", "connector-lab-3", "key", "lab",
		"remote", "203.0.113.24", "reason", "connection closed or lost", "attached_for", "17h0m0s", "requests", 48211, "failures", 3,
		"open_streams", 0)
	s.logAt(end.Add(-6*time.Minute+23*time.Second), slog.LevelInfo, "connector attached", "connector", "connector-lab-6", "key", "lab",
		"namespace", "lab", "remote", "203.0.113.24", "models", "chat-large", "max_concurrency", 24, "discovery_ms", 340)
	for i := range 3 {
		s.logAt(end.Add(time.Duration(-5+i)*time.Second), slog.LevelWarn, "auth rejected", "class", "unknown_key",
			"remote", "203.0.113.50", "suppressed", 0)
	}
}

var simBackend = map[string]string{
	"chat-large/gpu1": "auto-gpu1-6a1d0c3e9b27", "chat-fast/gpu1": "auto-gpu1-0f9e8d7c6b5a",
	"embed-small/gpu2": "auto-gpu2-1f2e3d4c5b6a", "embed-small/edge2": "auto-edge2-9a8b7c6d5e4f",
	"local-30b/ollama1": "auto-ollama1-3c4d5e6f7a8b",
}

// accessLog writes a finished request's access line, as the proxy does.
func (s *Sim) accessLog(smp stats.Sample) {
	s.reqs++
	k := keyByID(smp.KeyID)
	backend := simBackend[smp.Model+"/"+smp.Server]
	if backend == "" {
		backend = smp.Server
	}
	endpoint := "POST /v1/chat/completions"
	if strings.HasPrefix(smp.Model, "embed") {
		endpoint = "POST /v1/embeddings"
	}
	class, usage := smp.ErrorClass, "exact"
	if class == "" {
		class = "ok"
	}
	if smp.Status >= 400 {
		usage = "none"
	}
	s.logAt(s.now.Add(time.Duration(s.reqs%997)*time.Millisecond), slog.LevelInfo, logging.AccessMsg,
		"request_id", fmt.Sprintf("req-%08x", 0x5e000000+s.reqs), "key_id", smp.KeyID, "key_name", smp.KeyName,
		"remote", k.remote, "user_agent", k.ua, "endpoint", endpoint, "public_model", smp.Model, "backend", backend,
		"status", smp.Status, "duration_ms", smp.Duration.Milliseconds(), "bytes_in", smp.BytesIn, "bytes_out", smp.BytesOut,
		"tokens_in", smp.TokensIn, "tokens_out", smp.TokensOut, "tokens_total", smp.TokensIn+smp.TokensOut,
		"usage_status", usage, "retry_count", smp.Retries, "queue_ms", 0, "error_class", class)
}

func keyByID(id string) key {
	for _, k := range keys {
		if k.id == id {
			return k
		}
	}
	return key{}
}
