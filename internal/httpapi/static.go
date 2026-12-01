package httpapi

import (
	"net/http"
	"strconv"
)

// RobotsTxt asks crawlers to stay away from everything. The ACME port-80
// handler serves the same bytes.
const RobotsTxt = "User-agent: *\nDisallow: /\n"

// serveStatic answers /robots.txt and, when server.root is configured, /.
// Like the health endpoints it runs before admission, rate limiting and
// authentication: the answers are constants from trusted configuration,
// so no per-request state exists for a flood to consume. It reports
// whether it handled the request. Other methods get 405 here rather than
// falling through, where they would meet authentication first.
func (s *Server) serveStatic(w http.ResponseWriter, r *http.Request) bool {
	var (
		body     string
		redirect string
	)
	switch {
	case r.URL.Path == "/robots.txt":
		body = RobotsTxt
	case r.URL.Path == "/" && s.cfg.Server.Root != nil:
		redirect, body = s.cfg.Server.Root.Redirect, s.cfg.Server.Root.Text
	default:
		return false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeErr(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", msgBadMethod)
		return true
	}
	h := w.Header()
	if r.URL.Path == "/" {
		h.Set("Cache-Control", "no-store")
	}
	// The destination is fixed configuration; nothing from the request
	// (Host, query) may reach it, or this becomes an open redirect.
	if redirect != "" {
		h.Set("Location", redirect)
		w.WriteHeader(http.StatusFound)
		return true
	}
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write([]byte(body))
	}
	return true
}
