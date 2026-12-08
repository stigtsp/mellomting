package config

import (
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"reflect"
)

// maxAttachServers bounds attach.backends: each one holds a connection to
// the edge.
const maxAttachServers = 16

// Attach makes the daemon a connector (PLAN §104): it dials an edge with a
// connector key and serves the edge's requests from local inference servers,
// one attachment per server, and does nothing else.
type Attach struct {
	// Edge is the proxy's base URL.
	Edge string `yaml:"edge"`
	// KeyFile holds the connector key.
	KeyFile string `yaml:"key_file"`
	// Servers are the local inference servers' base URLs.
	Servers []string `yaml:"backends"`
	// BackendKeyFile holds a bearer token for the local servers.
	BackendKeyFile string `yaml:"backend_key_file,omitempty"`
	// CAFile holds the PEM CAs the edge is verified with, instead of the
	// system roots.
	CAFile string `yaml:"ca_file,omitempty"`
	// InsecureEdge allows a plain http edge off loopback, which sends the
	// connector key unencrypted.
	InsecureEdge bool `yaml:"insecure_edge,omitempty"`
	// Metrics false refuses the edge's requests for the local servers'
	// load reports (PLAN §104): the connector's operator may not want the
	// edge's to see them. Absent means on.
	Metrics *bool `yaml:"metrics,omitempty"`
	// GPUs false keeps the host's GPU figures (from nvidia-smi, when it
	// is on PATH) out of those reports. Absent means on with metrics.
	GPUs *bool `yaml:"gpus,omitempty"`
	// MaxConcurrency is the requests each server takes at once, sent to
	// the edge, which admits no more than that or its own
	// connectors.max_concurrency. 0 asks each server: SGLang and llama.cpp
	// say; vLLM and Ollama do not, and then the edge's setting holds.
	MaxConcurrency int `yaml:"max_concurrency,omitempty"`
}

// MetricsEnabled reports whether the edge may read the local servers'
// load reports.
func (a *Attach) MetricsEnabled() bool { return a.Metrics == nil || *a.Metrics }

// GPUsEnabled reports whether the connector reads its host's GPUs for the
// edge: they travel with the load reports, so never without them.
func (a *Attach) GPUsEnabled() bool { return a.MetricsEnabled() && (a.GPUs == nil || *a.GPUs) }

// ServesClients reports whether the daemon runs the proxy: it does
// unless it attaches, and a daemon that attaches does nothing else.
func (c *Config) ServesClients() bool { return c.Attach == nil }

// AdminSocketPath is the admin socket to open: server.admin_socket, or
// DefaultAdminSocket for a proxy that leaves it unset, or "" when it is
// disabled and for a daemon that attaches.
func (c *Config) AdminSocketPath() string {
	switch {
	case c.Server.AdminSocket == AdminSocketDisabled:
		return ""
	case c.Server.AdminSocket != "":
		return c.Server.AdminSocket
	case c.ServesClients():
		return DefaultAdminSocket
	}
	return ""
}

// AdminSocketDefaulted reports a proxy whose admin socket nobody chose.
// Only that one may be given up when it cannot be bound: a path the
// operator wrote, DefaultAdminSocket included, must work.
func (c *Config) AdminSocketDefaulted() bool {
	return c.ServesClients() && c.Server.AdminSocket == ""
}

// attachExcludes rejects every section a daemon that attaches would
// ignore, so none is configured in the belief that it applies. Logging,
// the sandbox modes and the shutdown grace period apply to both roles.
func attachExcludes(doc sourceDoc) []string {
	if doc.Attach == nil {
		return nil
	}
	sections := []struct {
		name string
		v    any
	}{
		{"server", doc.Server}, {"auth", doc.Auth}, {"accounting", doc.Accounting},
		{"limits", doc.Limits}, {"responses", doc.Responses}, {"retry", doc.Retry}, {"routing", doc.Routing},
		{"connectors", doc.connectors()}, {"backends", doc.Servers}, {"models", doc.Models},
		{"security.backend_network", doc.Security.BackendNetwork},
	}
	var errs []string
	for _, sec := range sections {
		if !reflect.ValueOf(sec.v).IsZero() {
			errs = append(errs, sec.name+": does not apply with attach, which serves no clients")
		}
	}
	return errs
}

// ParseEdgeURL accepts an absolute http or https URL without credentials,
// query or fragment.
func ParseEdgeURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return nil, fmt.Errorf("scheme must be http or https")
	case u.Host == "":
		return nil, fmt.Errorf("host is missing")
	case u.User != nil:
		return nil, fmt.Errorf("credentials in the URL are not supported")
	case u.RawQuery != "" || u.Fragment != "":
		return nil, fmt.Errorf("query and fragment are not supported")
	}
	return u, nil
}

func validateAttach(a *Attach) []string {
	if a == nil {
		return nil
	}
	var errs []string
	if a.Edge == "" {
		errs = append(errs, "attach.edge: required")
	} else if u, err := ParseEdgeURL(a.Edge); err != nil {
		errs = append(errs, fmt.Sprintf("attach.edge: %v", err))
	} else if u.Scheme == "http" && IsNonLoopbackHost(u.Hostname()) && !a.InsecureEdge {
		errs = append(errs, "attach.edge: must be https, or the connector key travels unencrypted; set attach.insecure_edge to allow it")
	}
	for _, f := range []struct {
		name, path string
		required   bool
	}{
		{"key_file", a.KeyFile, true},
		{"backend_key_file", a.BackendKeyFile, false},
		{"ca_file", a.CAFile, false},
	} {
		switch {
		case f.path == "" && f.required:
			errs = append(errs, "attach."+f.name+": required")
		case f.path != "" && !filepath.IsAbs(f.path):
			errs = append(errs, "attach."+f.name+": must be an absolute path")
		}
	}
	if a.GPUs != nil && *a.GPUs && !a.MetricsEnabled() {
		errs = append(errs, "attach.gpus: true needs attach.metrics, which carries them")
	}
	if a.MaxConcurrency < 0 || a.MaxConcurrency > maxServerConcurrency {
		errs = append(errs, fmt.Sprintf("attach.max_concurrency: must be between 1 and %d, or 0 to ask the backend, got %d", maxServerConcurrency, a.MaxConcurrency))
	}
	switch n := len(a.Servers); {
	case n == 0:
		errs = append(errs, "attach.backends: at least one backend is required")
	case n > maxAttachServers:
		errs = append(errs, fmt.Sprintf("attach.backends: at most %d backends, got %d", maxAttachServers, n))
	}
	seen := make(map[string]bool, len(a.Servers))
	for i, s := range a.Servers {
		if err := checkServerURL(s); err != nil {
			errs = append(errs, fmt.Sprintf("attach.backends[%d]: %v", i, err))
		}
		if seen[s] {
			errs = append(errs, fmt.Sprintf("attach.backends[%d]: %q is listed twice", i, s))
		}
		seen[s] = true
	}
	return errs
}

// checkServerURL applies the base-URL rules of a configured server
// (PLAN §15.1). The backend network mode does not apply: the connector is
// placed next to its servers by whoever installs it.
func checkServerURL(raw string) error {
	u, err := url.Parse(raw)
	switch {
	case err != nil || raw == "":
		return fmt.Errorf("%q is not a valid URL", raw)
	case u.Scheme != "http" && u.Scheme != "https":
		return fmt.Errorf("unsupported scheme %q (want http or https)", u.Scheme)
	case u.User != nil, u.RawQuery != "", u.Fragment != "":
		return fmt.Errorf("userinfo, query strings and fragments are not supported")
	case u.Path != "" && u.Path != "/":
		return fmt.Errorf("path %q must be empty or /", u.Path)
	}
	// A trailing colon splits into a host and an empty port.
	if host, port, err := net.SplitHostPort(u.Host); err == nil && (host == "" || port == "") {
		return fmt.Errorf("host %q is malformed", u.Host)
	}
	if u.Hostname() == "" {
		return fmt.Errorf("host is missing")
	}
	return nil
}
