package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// sourceServer is one inference server in the operator-facing source
// schema (D11). The url is the OpenAI-compatible base URL and api_key_file
// is an optional credential file (PLAN §17); the file value itself is never
// logged, only the path is configuration.
type sourceServer struct {
	Namespace  string `yaml:"namespace,omitempty"`
	URL        string `yaml:"url"`
	APIKeyFile string `yaml:"api_key_file"`
	// RelayUpstreamErrors appends this server's sanitized error message
	// to the client-facing error (see Backend.RelayUpstreamErrors). A
	// pointer, because it defaults on: an explicit false, for a server
	// not trusted with its clients, must be told from unset.
	RelayUpstreamErrors *bool `yaml:"relay_upstream_errors"`
	// Admission limits (PLAN §22), shared by every model on this
	// server. Pointers, because an explicit zero is a statement: a zero
	// queue means "never wait", and a zero cap or wait is an error, not
	// a request for the default.
	MaxConcurrency *int      `yaml:"max_concurrency"`
	QueueSize      *int      `yaml:"queue_size"`
	QueueTimeout   *Duration `yaml:"queue_timeout"`
	// RequestTimeout replaces the bound a non-streaming call waits on,
	// which otherwise follows the types of the server's models: 30s on
	// a decision-only server, 30m elsewhere (SYSTEMONE_PLAN §D14). A
	// pointer, so show-effective prints it only when written.
	RequestTimeout *Duration `yaml:"request_timeout,omitempty"`
	// Metrics false stops `top` from reading this server's own load
	// report (PLAN §43.2). Absent means on, except on a server that
	// serves only decision models, which publish no report.
	Metrics *bool `yaml:"metrics,omitempty"`
}

// relay resolves relay_upstream_errors: on unless the operator turned it
// off (PLAN §43).
func (s sourceServer) relay() bool {
	return s.RelayUpstreamErrors == nil || *s.RelayUpstreamErrors
}

// serverSettings is one server's fully resolved admission limits and
// timeouts: what every backend generated from that server runs with.
type serverSettings struct {
	conc, queue    int
	wait           Duration
	headerTimeout  Duration
	requestTimeout Duration
	// noMetrics stops top reading the server's load report.
	noMetrics bool
}

// resolveServers resolves every server's admission limits and timeouts
// against the defaults and the types of the models it serves
// (SYSTEMONE_PLAN §D11). The timeouts have no configuration key; they
// are resolved here, where normalization builds each server's backends
// and knows which models reference the server.
func resolveServers(doc sourceDoc) (map[string]serverSettings, []string) {
	// A server takes the decision timeouts only when every model
	// routed to it is a decision model. A server shared by decision
	// and generation models keeps the generation timeouts: the smaller
	// bounds would cut a generation call off. An empty type defaults
	// to generation (applyDefaults), so it counts as generation here.
	decisionOnly := make(map[string]bool, len(doc.Servers))
	for _, m := range doc.Models {
		for _, server := range m.Servers {
			decisionOnly[server] = true
		}
	}
	for _, publicName := range sortedModelKeys(doc.Models) {
		sm := doc.Models[publicName]
		if sm.Type == "decision" {
			continue
		}
		for _, server := range sm.Servers {
			decisionOnly[server] = false
		}
	}

	var errs []string
	out := make(map[string]serverSettings, len(doc.Servers))
	for _, name := range slices.Sorted(maps.Keys(doc.Servers)) {
		s := doc.Servers[name]
		conc, queue, wait := defaultMaxConcurrency, defaultBackendQueueSize, Duration(defaultQueueTimeout)
		if s.MaxConcurrency != nil {
			conc = *s.MaxConcurrency
		}
		if s.QueueSize != nil {
			queue = *s.QueueSize
		}
		header, request := Duration(defaultHeaderTimeout), Duration(defaultRequestTimeout)
		if decisionOnly[name] {
			header, request = Duration(decisionHeaderTimeout), Duration(decisionRequestTimeout)
		}
		// An explicit request bound (§D14). A decision server's header
		// bound is its request bound, as the defaults are; on any server
		// the header bound never exceeds the request bound.
		if s.RequestTimeout != nil {
			request = *s.RequestTimeout
			if d := request.Duration(); d <= 0 || d > defaultRequestTimeout {
				errs = append(errs, fmt.Sprintf("servers.%s.request_timeout: must be > 0 and at most %s, got %s", name, defaultRequestTimeout, d))
			}
			if decisionOnly[name] {
				header = request
			} else {
				header = min(header, request)
			}
		}
		// A queue wait must not outlive the request it is waiting to
		// send, so the bound is the server's own request timeout, not
		// the generation constant. The default wait is lowered to that
		// bound when it exceeds it (a decision server's 30s), rather
		// than refused; only a wait the operator wrote above the bound
		// is an error.
		if s.QueueTimeout != nil {
			wait = *s.QueueTimeout
			if d := wait.Duration(); d <= 0 || d > request.Duration() {
				errs = append(errs, fmt.Sprintf("servers.%s.queue_timeout: must be > 0 and at most the server's request timeout (%s), got %s", name, request.Duration(), d))
			}
		} else if defaultQueueTimeout > request.Duration() {
			wait = request
		}
		if conc < 1 || conc > maxServerConcurrency {
			errs = append(errs, fmt.Sprintf("servers.%s.max_concurrency: must be between 1 and %d, got %d", name, maxServerConcurrency, conc))
		}
		if queue < 0 || queue > maxServerQueueSize {
			errs = append(errs, fmt.Sprintf("servers.%s.queue_size: must be between 0 and %d, got %d", name, maxServerQueueSize, queue))
		}
		// A decision server publishes no load report, so a decision-only
		// server is not read unless the operator asks for it.
		noMetrics := decisionOnly[name]
		if s.Metrics != nil {
			noMetrics = !*s.Metrics
		}
		out[name] = serverSettings{conc: conc, queue: queue, wait: wait, headerTimeout: header, requestTimeout: request, noMetrics: noMetrics}
	}
	return out, errs
}

// sourceModel is one compact public model in the source schema (D11). The
// servers list names inference servers in replica order; upstream_model is
// an optional alias that defaults to the public map key (D12).
type sourceModel struct {
	Type          string      `yaml:"type"`
	Strategy      string      `yaml:"strategy"`
	Policy        ModelPolicy `yaml:"policy"`
	Servers       []string    `yaml:"servers"`
	UpstreamModel string      `yaml:"upstream_model"`
}

// sourceDoc is the operator-facing source configuration (D11): the sole
// accepted source form. The development-era backends: form and the
// shelved qualifiers: form are rejected as unknown fields by the strict decoder
// (PLAN §28, §88). The normalized runtime Config (D12) is produced from a
// separate unexported type, so no source-only state leaks into the public
// Config value.
type sourceDoc struct {
	Version    int        `yaml:"version"`
	Server     Server     `yaml:"server"`
	Auth       Auth       `yaml:"auth"`
	Security   Security   `yaml:"security"`
	Logging    Logging    `yaml:"logging"`
	Accounting Accounting `yaml:"accounting"`
	Limits     Limits     `yaml:"limits"`
	Shutdown   Shutdown   `yaml:"shutdown"`
	Responses  Responses  `yaml:"responses"`
	Retry      Retry      `yaml:"retry"`
	Routing    Routing    `yaml:"routing,omitempty"`
	// Connectors is a pointer so that a section given with its defaults
	// counts as given when both names are.
	Connectors *Connectors `yaml:"connectors,omitempty"`
	// Agents is connectors under the feature's former name, read so a
	// configuration written before the rename still loads.
	Agents  *Connectors             `yaml:"agents,omitempty"`
	Attach  *Attach                 `yaml:"attach,omitempty"`
	Servers map[string]sourceServer `yaml:"servers"`
	Models  map[string]sourceModel  `yaml:"models"`
}

// defaultBackendName derives the synthetic internal backend name for a
// (public model, server) pair (D12 step 3): "auto-" + server name + "-" +
// the first 12 lowercase hex characters of
// sha256(publicModel + "\x00" + serverName).
func defaultBackendName(publicModel, server string) string {
	sum := sha256.Sum256([]byte(publicModel + "\x00" + server))
	return "auto-" + server + "-" + hex.EncodeToString(sum[:])[:12]
}

// normalizeSource applies the deterministic D12 normalization: it turns
// the operator source document into the normalized runtime Config with
// synthetic internal backends. It fails closed on models without servers,
// on missing or duplicate server references and on generated-name collisions.
func normalizeSource(doc sourceDoc) (*Config, error) {
	return normalizeSourceWith(doc, defaultBackendName)
}

// normalizeSourceWith is the injectable normalization helper used to unit
// test the generated-name collision path without mutating package state.
func normalizeSourceWith(doc sourceDoc, backendName func(publicModel, server string) string) (*Config, error) {
	var errs []string
	if doc.Agents != nil {
		if doc.Connectors != nil {
			errs = append(errs, "agents: the former name of connectors; give only connectors")
		}
		doc.Connectors = doc.Agents
	}
	cfg := &Config{
		Version:    doc.Version,
		Server:     doc.Server,
		Auth:       doc.Auth,
		Security:   doc.Security,
		Logging:    doc.Logging,
		Accounting: doc.Accounting,
		Limits:     doc.Limits,
		Shutdown:   doc.Shutdown,
		Responses:  doc.Responses,
		Retry:      doc.Retry,
		Routing:    doc.Routing,
		Connectors: doc.connectors(),
		Attach:     doc.Attach,
		Backends:   make(map[string]Backend, len(doc.Servers)),
		Models:     make(map[string]Model, len(doc.Models)),
	}

	settings, bad := resolveServers(doc)
	errs = append(errs, bad...)

	makeBackend := func(server, upstream string, s sourceServer) Backend {
		st := settings[server]
		return Backend{
			Server:              server,
			BaseURL:             s.URL,
			UpstreamModel:       upstream,
			APIKeyFile:          s.APIKeyFile,
			RelayUpstreamErrors: s.relay(),
			MaxConcurrency:      st.conc,
			QueueSize:           st.queue,
			QueueTimeout:        st.wait,
			HeaderTimeout:       st.headerTimeout,
			RequestTimeout:      st.requestTimeout,
			NoMetrics:           st.noMetrics,
		}
	}
	referenced := make(map[string]bool, len(doc.Servers))
	// With connectors enabled, an edge may serve only attached models; a
	// daemon that attaches serves no clients at all.
	errs = append(errs, attachExcludes(doc)...)
	needModels := !doc.connectors().Enabled && doc.Attach == nil
	if len(doc.Servers) == 0 && needModels {
		errs = append(errs, "servers: at least one server is required")
	}
	if len(doc.Models) == 0 && len(doc.Servers) == 0 && needModels {
		errs = append(errs, "models: at least one model is required")
	}
	for _, publicName := range sortedModelKeys(doc.Models) {
		sm := doc.Models[publicName]
		if len(sm.Servers) == 0 {
			errs = append(errs, fmt.Sprintf("models.%s.servers: at least one server is required", publicName))
			continue
		}
		// The weighted strategies were removed: servers are listed by name
		// with no weight, so they only ever behaved as their unweighted
		// twins. Naming the replacement beats "unsupported strategy".
		if after, ok := strings.CutPrefix(sm.Strategy, "weighted-"); ok {
			errs = append(errs, fmt.Sprintf("models.%s.strategy: %q is not available, since servers carry no weight; use %q", publicName, sm.Strategy, after))
		}
		upstream := sm.UpstreamModel
		if upstream == "" {
			upstream = publicName
		}
		var refs []BackendRef
		seen := make(map[string]bool, len(sm.Servers))
		for _, server := range sm.Servers {
			if seen[server] {
				errs = append(errs, fmt.Sprintf("models.%s.servers: duplicate server %q", publicName, server))
				continue
			}
			seen[server] = true
			s, ok := doc.Servers[server]
			if !ok {
				errs = append(errs, fmt.Sprintf("models.%s.servers: unknown server %q", publicName, server))
				continue
			}
			name := backendName(publicName, server)
			if _, exists := cfg.Backends[name]; exists {
				errs = append(errs, fmt.Sprintf("generated backend name collision: %s", name))
				continue
			}
			cfg.Backends[name] = makeBackend(server, upstream, s)
			refs = append(refs, BackendRef{Name: name})
			referenced[server] = true
		}
		cfg.Models[publicName] = Model{
			Type:     sm.Type,
			Strategy: sm.Strategy,
			Policy:   sm.Policy,
			Backends: refs,
		}
	}

	for server, s := range doc.Servers {
		if referenced[server] {
			if s.Namespace != "" {
				errs = append(errs, fmt.Sprintf("servers.%s.namespace applies only to discovered models", server))
			}
			continue
		}
		ns := s.Namespace
		if ns == "" {
			ns = ConnectorNamespaceWildcard
		}
		if err := ValidateConnectorNamespace(ns); err != nil {
			errs = append(errs, fmt.Sprintf("servers.%s.namespace: %v", server, err))
			continue
		}
		name := backendName("", server)
		if _, exists := cfg.Backends[name]; exists {
			errs = append(errs, "generated backend name collision: "+name)
			continue
		}
		b := makeBackend(server, "", s)
		b.Namespace = ns
		cfg.Backends[name] = b
	}

	if len(errs) > 0 {
		return nil, errors.New(strings.Join(errs, "; "))
	}
	return cfg, nil
}

// sortedModelKeys returns the public model names in UTF-8 bytewise sorted
// order (D12 step: deterministic normalization order).
func sortedModelKeys(models map[string]sourceModel) []string {
	return slices.Sorted(maps.Keys(models))
}

// effectiveServer is the operator-facing projection of one inference
// server for `config show-effective` (D11). It carries the credential path
// but never the credential contents.
type effectiveServer struct {
	Namespace  string `yaml:"namespace,omitempty"`
	URL        string `yaml:"url"`
	APIKeyFile string `yaml:"api_key_file,omitempty"`
	// Not omitempty: with relay on by default, a dropped false would
	// parse back as on.
	RelayUpstreamErrors bool      `yaml:"relay_upstream_errors"`
	MaxConcurrency      int       `yaml:"max_concurrency"`
	QueueSize           int       `yaml:"queue_size"`
	QueueTimeout        Duration  `yaml:"queue_timeout"`
	RequestTimeout      *Duration `yaml:"request_timeout,omitempty"`
	Metrics             *bool     `yaml:"metrics,omitempty"`
}

// effectiveModel is the fully defaulted operator-facing projection of one
// compact public model (D11, D12).
type effectiveModel struct {
	Type          string      `yaml:"type"`
	Strategy      string      `yaml:"strategy"`
	Policy        ModelPolicy `yaml:"policy,omitempty"`
	Servers       []string    `yaml:"servers"`
	UpstreamModel string      `yaml:"upstream_model,omitempty"`
}

// effectiveDoc is the fully defaulted, server-oriented source projection
// emitted by `config show-effective` (D11). It preserves operator server
// names and replica order, applies the D12 model defaults, and contains no
// synthetic internal backend names.
type effectiveDoc struct {
	Version    int                        `yaml:"version"`
	Server     *Server                    `yaml:"server,omitempty"`
	Auth       *Auth                      `yaml:"auth,omitempty"`
	Security   *Security                  `yaml:"security,omitempty"`
	Logging    *Logging                   `yaml:"logging,omitempty"`
	Accounting *Accounting                `yaml:"accounting,omitempty"`
	Limits     *Limits                    `yaml:"limits,omitempty"`
	Shutdown   *Shutdown                  `yaml:"shutdown,omitempty"`
	Responses  *Responses                 `yaml:"responses,omitempty"`
	Retry      *Retry                     `yaml:"retry,omitempty"`
	Routing    *Routing                   `yaml:"routing,omitempty"`
	Connectors *Connectors                `yaml:"connectors,omitempty"`
	Attach     *Attach                    `yaml:"attach,omitempty"`
	Servers    map[string]effectiveServer `yaml:"servers,omitempty"`
	Models     map[string]effectiveModel  `yaml:"models,omitempty"`
}

// effectiveSource builds the fully defaulted source projection from the
// original operator document and the normalized, defaulted runtime Config.
// It never reconstructs server names or replica order from synthetic
// backend names (D11).
func effectiveSource(doc sourceDoc, cfg *Config) effectiveDoc {
	servers := make(map[string]effectiveServer, len(doc.Servers))
	// parse has already refused out-of-bound limits.
	settings, _ := resolveServers(doc)
	for name, s := range doc.Servers {
		st := settings[name]
		servers[name] = effectiveServer{
			Namespace:           s.Namespace,
			URL:                 s.URL,
			APIKeyFile:          s.APIKeyFile,
			RelayUpstreamErrors: s.relay(),
			MaxConcurrency:      st.conc,
			QueueSize:           st.queue,
			QueueTimeout:        st.wait,
			RequestTimeout:      s.RequestTimeout,
			Metrics:             s.Metrics,
		}
	}

	models := make(map[string]effectiveModel, len(doc.Models))
	for name, sm := range doc.Models {
		m := cfg.Models[name]
		upstream := sm.UpstreamModel
		if upstream == "" {
			upstream = name
		}
		models[name] = effectiveModel{
			Type:          m.Type,
			Strategy:      m.Strategy,
			Policy:        m.Policy,
			Servers:       append([]string(nil), sm.Servers...),
			UpstreamModel: upstream,
		}
	}

	if cfg.Attach != nil {
		// Only what applies to a daemon that attaches (attachExcludes).
		return effectiveDoc{
			Version:  cfg.Version,
			Security: &Security{Landlock: cfg.Security.Landlock, Seatbelt: cfg.Security.Seatbelt},
			Logging:  &cfg.Logging,
			Shutdown: &cfg.Shutdown,
			Attach:   cfg.Attach,
		}
	}
	return effectiveDoc{
		Version:    cfg.Version,
		Server:     &cfg.Server,
		Auth:       &cfg.Auth,
		Security:   &cfg.Security,
		Logging:    &cfg.Logging,
		Accounting: &cfg.Accounting,
		Limits:     &cfg.Limits,
		Shutdown:   &cfg.Shutdown,
		Responses:  &cfg.Responses,
		Retry:      &cfg.Retry,
		Routing:    &cfg.Routing,
		Connectors: effectiveConnectors(cfg.Connectors),
		Servers:    servers,
		Models:     models,
	}
}

// effectiveConnectors omits the connectors block when connectors are disabled, so a
// configuration that never mentions them shows none.
func effectiveConnectors(a Connectors) *Connectors {
	if !a.Enabled {
		return nil
	}
	return &a
}

// connectors is the connectors section, its zero value when absent.
func (d sourceDoc) connectors() Connectors {
	if d.Connectors == nil {
		return Connectors{}
	}
	return *d.Connectors
}
