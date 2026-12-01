package acme

import (
	"net/http"
	"strconv"
	"strings"

	"mellomting/internal/httpapi"
)

const (
	challengePrefix = "/.well-known/acme-challenge/"
	maxTokenLen     = 256
	msgUseHTTPS     = "This API is served over HTTPS only. Use https://.\n"
)

// Challenges reports the key authorization for a pending HTTP-01 challenge.
type Challenges interface {
	KeyAuth(domain, token string) (string, bool)
}

// NormalizeHost lower-cases a Host header value and strips its port and one
// trailing dot, so it can be compared with a configured domain.
func NormalizeHost(h string) string {
	h = strings.ToLower(h)
	if strings.HasPrefix(h, "[") {
		if i := strings.IndexByte(h, ']'); i > 0 {
			h = h[1:i]
		}
	} else if i := strings.LastIndexByte(h, ':'); i >= 0 && strings.IndexByte(h, ':') == i {
		h = h[:i]
	}
	return strings.TrimSuffix(h, ".")
}

// HTTPHandler serves the plain-HTTP port: pending HTTP-01 challenges,
// robots.txt, and a redirect to HTTPS for everything else. domains are
// validated lower-case names; the first is the redirect target for a Host
// that names none of them, so the Location never contains attacker text.
func HTTPHandler(domains []string, ingressPort int, ch Challenges) http.Handler {
	known := make(map[string]bool, len(domains))
	for _, d := range domains {
		known[d] = true
	}
	suffix := ""
	if ingressPort > 0 && ingressPort != 443 {
		suffix = ":" + strconv.Itoa(ingressPort)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		text := func(code int, body string) {
			h.Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(code)
			if r.Method != http.MethodHead {
				_, _ = w.Write([]byte(body))
			}
		}
		// Only origin-form targets: a proxy-style request has nothing to
		// do with this listener, and its Host would be meaningless.
		if r.Method == http.MethodConnect || !strings.HasPrefix(r.RequestURI, "/") {
			text(http.StatusBadRequest, "bad request\n")
			return
		}
		// A client never sends '#' in a target; copied into Location it
		// would start a fragment and change what the redirect means.
		if strings.Contains(r.RequestURI, "#") {
			text(http.StatusBadRequest, "bad request\n")
			return
		}
		host := NormalizeHost(r.Host)
		path := r.URL.Path

		switch {
		case strings.HasPrefix(path, challengePrefix):
			if r.Method != http.MethodGet {
				h.Set("Allow", "GET")
				text(http.StatusMethodNotAllowed, "method not allowed\n")
				return
			}
			token := path[len(challengePrefix):]
			if known[host] && validToken(token) {
				if ka, ok := ch.KeyAuth(host, token); ok {
					text(http.StatusOK, ka)
					return
				}
			}
			text(http.StatusNotFound, "not found\n")
		case path == "/robots.txt" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
			text(http.StatusOK, httpapi.RobotsTxt)
		case strings.HasPrefix(path, "/v1/"):
			// Refuse rather than redirect: a client sending its key over
			// plain HTTP must not be silently carried into working.
			text(http.StatusForbidden, msgUseHTTPS)
		case r.Method == http.MethodGet || r.Method == http.MethodHead:
			if !known[host] {
				host = domains[0]
			}
			loc := "https://" + host + suffix + r.URL.EscapedPath()
			if r.URL.RawQuery != "" {
				loc += "?" + r.URL.RawQuery
			}
			h.Set("Location", loc)
			w.WriteHeader(http.StatusPermanentRedirect)
		default:
			h.Set("Allow", "GET, HEAD")
			text(http.StatusMethodNotAllowed, "method not allowed\n")
		}
	})
}

// validToken accepts only base64url characters, which is all RFC 8555
// allows in a token, before the value reaches any lookup.
func validToken(t string) bool {
	if t == "" || len(t) > maxTokenLen {
		return false
	}
	for i := 0; i < len(t); i++ {
		c := t[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}
