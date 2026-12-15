// Package config loads, normalizes, and validates Mellomting configuration.
//
// Configuration files are trusted local inputs but are still parsed
// defensively (PLAN §28): size-bounded, alias- and custom-tag-free YAML,
// strict known-field decoding, and fail-closed validation. Every limit
// has a finite default (PLAN §9.1).
package config

import (
	"fmt"
	"net"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	// DefaultConfigPath is the default main configuration path.
	DefaultConfigPath = "/etc/mellomting/config.yaml"
	// DefaultUsersFile is the API-key store (PLAN §26) of the system
	// configuration; others default to users.yaml beside themselves.
	DefaultUsersFile = "/etc/mellomting/users.yaml"
	// DefaultPepperFile is the HMAC pepper (PLAN §27) of the system
	// configuration; others default to auth.pepper beside themselves.
	DefaultPepperFile = "/etc/mellomting/auth.pepper"
	// DefaultAccountingPath is the default usage JSONL path (PLAN §76).
	DefaultAccountingPath = "/var/log/mellomting/usage.jsonl"
	// DefaultAdminSocket is the admin socket a proxy opens when its
	// configuration names none: the runtime directory the systemd unit
	// creates (RuntimeDirectory=mellomting). Left unset, it is given up
	// with a warning where that directory is missing or not writable; a
	// live listener on it, or any path the operator wrote, must bind.
	DefaultAdminSocket = "/run/mellomting/admin.sock"
	// AdminSocketDisabled is the server.admin_socket value that turns the
	// socket, and the tracking behind it, off.
	AdminSocketDisabled = "disabled"
	// DefaultUnixSocketMode is the default Unix socket mode (PLAN §8.1);
	// listen.mode may be omitted and defaults to this.
	DefaultUnixSocketMode = "0660"

	// MaxFileBytes bounds the size of a configuration file (PLAN §28).
	MaxFileBytes = 1 << 20
)

// Config is the normalized runtime configuration (PLAN §76). It is not the
// operator-facing source schema (D11): Parse decodes the source document
// (sourceDoc) and deterministically normalizes it (D12) into this value.
// Backends here are the synthetic internal backends derived from the
// operator's servers; the source form is rejected and no source-only state
// is retained.
type Config struct {
	Version    int                `yaml:"version"`
	Server     Server             `yaml:"server"`
	Auth       Auth               `yaml:"auth"`
	Security   Security           `yaml:"security"`
	Logging    Logging            `yaml:"logging"`
	Accounting Accounting         `yaml:"accounting"`
	Limits     Limits             `yaml:"limits"`
	Shutdown   Shutdown           `yaml:"shutdown"`
	Responses  Responses          `yaml:"responses"`
	Retry      Retry              `yaml:"retry"`
	Routing    Routing            `yaml:"routing,omitempty"`
	Connectors Connectors         `yaml:"connectors,omitempty"`
	Attach     *Attach            `yaml:"attach,omitempty"`
	Backends   map[string]Backend `yaml:"backends"`
	Models     map[string]Model   `yaml:"models"`

	warnings []string
}

// Warnings identifies deprecated keys and settings that may need operator attention.
func (c *Config) Warnings() []string { return c.warnings }

// Responses bounds the in-memory Responses API affinity table (PLAN §21).
// The mapping is cleared on restart; it is not persisted in v1.
type Responses struct {
	AffinityTTL        Duration `yaml:"affinity_ttl"`
	MaxAffinityEntries int      `yaml:"max_affinity_entries"`
}

// Retry bounds conservative pre-stream retries and fallbacks
// (PLAN §23). max_attempts is the total number of attempts a request may
// make across all backends; the default of 1 means "no retry unless
// explicitly enabled".
type Retry struct {
	MaxAttempts    int      `yaml:"max_attempts"`
	InitialBackoff Duration `yaml:"initial_backoff"`
	MaxBackoff     Duration `yaml:"max_backoff"`
	// Jitter enables full jitter on the exponential backoff. A nil
	// pointer means the default (true).
	Jitter *bool `yaml:"jitter,omitempty"`
}

// JitterEnabled reports whether backoff jitter is on (default true).
func (r Retry) JitterEnabled() bool { return r.Jitter == nil || *r.Jitter }

// Routing holds what steers replica choice beyond a model's strategy.
type Routing struct {
	// SessionAffinity keeps a conversation on one replica of a
	// least-inflight model, by the session ID the client sends
	// (docs/SESSION_AFFINITY.md). A nil pointer means the default (on);
	// false is the operator's way to stop client input steering routing.
	SessionAffinity *bool `yaml:"session_affinity,omitempty"`
}

// SessionAffinityEnabled reports whether session affinity is on.
func (r Routing) SessionAffinityEnabled() bool {
	return r.SessionAffinity == nil || *r.SessionAffinity
}

// Connectors controls self-registering backends (PLAN §104): daemons
// with an attach section that dial in with a connector key, attach over the
// ingress listener, and serve the models their inference server
// advertises under the key's namespace. Disabled by default: the attach
// path is a 404 unless an operator turns it on.
type Connectors struct {
	Enabled bool `yaml:"enabled"`
	// MaxAttachments bounds concurrently attached connectors across all
	// keys; each one holds a connection and a slot pool.
	MaxAttachments int `yaml:"max_attachments,omitempty"`
	// MaxAttachmentsPerKey bounds one connector key's share, so one
	// (possibly stolen) key cannot take every slot.
	MaxAttachmentsPerKey int `yaml:"max_attachments_per_key,omitempty"`
	// MaxConcurrency is each attachment's admission cap, the connector
	// counterpart of a server's max_concurrency.
	MaxConcurrency int `yaml:"max_concurrency,omitempty"`
	// MaxModels bounds how many models one attachment may register.
	MaxModels int `yaml:"max_models,omitempty"`
	// QueueSize and QueueTimeout bound the requests waiting for an
	// attachment's admission slot, like a server's queue_size and
	// queue_timeout.
	QueueSize    int      `yaml:"queue_size,omitempty"`
	QueueTimeout Duration `yaml:"queue_timeout,omitempty"`
	// StreamIdleTimeout is the longest an attachment's stream may go
	// without an event, the connector counterpart of a server's
	// stream_idle_timeout: a server that pauses running requests under
	// memory pressure (SGLang retraction) can be silent for minutes.
	StreamIdleTimeout Duration `yaml:"stream_idle_timeout,omitempty"`
	// MaxQuotaTokens is the most one request to an attached model may
	// count against a client key's token quota. A connector reports its
	// own usage and chooses its response bytes, so the byte bound alone
	// still let one padded response spend a whole budget (PLAN §104.7).
	MaxQuotaTokens int64 `yaml:"max_quota_tokens,omitempty"`
}

// Shutdown controls graceful shutdown (PLAN §74).
type Shutdown struct {
	GracePeriod Duration `yaml:"grace_period"`
}

// Duration wraps time.Duration for strict YAML parsing (PLAN §28):
// values must carry an explicit unit, e.g. "30s".
type Duration time.Duration

// Duration returns the wrapped time.Duration.
func (d Duration) Duration() time.Duration { return time.Duration(d) }

// MarshalYAML renders a duration with its unit (e.g. "30s") so
// `config show-effective` stays human-readable.
func (d Duration) MarshalYAML() (any, error) {
	return time.Duration(d).String(), nil
}

// UnmarshalYAML decodes a strict duration scalar from YAML.
func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	var s string
	if err := node.Decode(&s); err != nil {
		return fmt.Errorf("malformed duration: value must be a string with a unit, e.g. 30s")
	}
	parsed, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("malformed duration %q: must be a number with a unit, e.g. 30s", s)
	}
	*d = Duration(parsed)
	return nil
}

// Server is the listen and HTTP limit configuration (PLAN §8, §9).
type Server struct {
	Listen Listen `yaml:"listen"`
	// Hosts are the DNS names the ingress is served under: the names ACME
	// obtains certificates for, and the names a static certificate must
	// cover. Not a Host-header filter: a client is identified by its key.
	Hosts                   []string `yaml:"hosts,omitempty"`
	TLS                     TLS      `yaml:"tls,omitempty"`
	MaxHeaderBytes          int      `yaml:"max_header_bytes"`
	MaxBodyBytes            int      `yaml:"max_body_bytes"`
	MaxResponseBytes        int      `yaml:"max_response_bytes"`
	MaxInflightRequests     int      `yaml:"max_inflight_requests"`
	MaxBufferedRequestBytes int      `yaml:"max_buffered_request_bytes"`
	// MaxConnections caps concurrently accepted connections at the
	// listener so a flood of idle sockets cannot exhaust fds (T-L15,
	// PLAN §9.1). Excess connections are closed immediately.
	MaxConnections int `yaml:"max_connections"`

	ReadHeaderTimeout  Duration `yaml:"read_header_timeout"`
	ReadBodyTimeout    Duration `yaml:"read_body_timeout"`
	IdleTimeout        Duration `yaml:"idle_timeout"`
	StreamIdleTimeout  Duration `yaml:"stream_idle_timeout"`
	StreamWriteTimeout Duration `yaml:"stream_write_timeout"`

	// AllowPlaintextNonLoopback opts in to a plaintext non-loopback TCP
	// listener when TLS is not configured (PLAN §8.2).
	AllowPlaintextNonLoopback bool `yaml:"allow_plaintext_non_loopback,omitempty"`

	// AdminSocket is a Unix socket serving the live-request view that
	// `mellomting top` reads (PLAN §43). It is separate from the
	// ingress on purpose: what it exposes — every caller's address,
	// user agent and token use — must not be readable by the clients
	// the ingress serves. Created 0600, so only the service account
	// and root can open it. Unset, a proxy opens DefaultAdminSocket;
	// AdminSocketDisabled turns it off. Use Config.AdminSocketPath to
	// read it.
	AdminSocket string `yaml:"admin_socket,omitempty"`

	// ModelsCompat makes /v1/models and health answer in another
	// engine's dialect for clients that only read that dialect
	// (MODEL_METADATA_DESIGN §4). "" (the default) or ModelsCompatVLLM.
	ModelsCompat string `yaml:"models_compat,omitempty"`

	// TrustedProxies lists the peers whose forwarded client address the
	// ingress may believe (PLAN §18.1). Each entry is a CIDR, or the
	// literal "unix" for the peer of a Unix-socket listener, which has
	// no address of its own — the reverse proxy is whoever may open the
	// socket. Empty (the default) means X-Forwarded-For is ignored
	// entirely and the socket peer is the client.
	//
	// This governs per-source pre-auth rate limiting and the address in
	// operator logs. It never affects authentication or authorization,
	// which depend on the API key alone.
	TrustedProxies []string `yaml:"trusted_proxies,omitempty"`

	// Root answers GET / on any ingress. Unset, / is like every other
	// path outside the allow-list: authentication runs first, so 401
	// without a valid key and 404 with one.
	Root *Root `yaml:"root,omitempty"`
}

// Root is the response to GET /: a redirect or a fixed text, never both.
type Root struct {
	Redirect string `yaml:"redirect,omitempty"` // absolute https URL
	Text     string `yaml:"text,omitempty"`
}

// MaxRootText bounds Root.Text so the response stays a small constant.
// docs/CONFIGURATION.md states it.
const MaxRootText = 64 << 10

// TrustedProxyUnix is the TrustedProxies entry naming the peer of a
// Unix-socket listener.
const TrustedProxyUnix = "unix"

// Listen selects the ingress listener (PLAN §8.1).
type Listen struct {
	Network string `yaml:"network"` // "unix" or "tcp"
	Address string `yaml:"address"`
	// Mode is the Unix socket mode, e.g. "0660". Optional; defaults to
	// DefaultUnixSocketMode for network unix.
	Mode string `yaml:"mode,omitempty"`
}

// UnmarshalYAML takes the mapping or a one-line form: an absolute path is
// a unix socket, anything else a TCP host:port.
func (l *Listen) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode {
		type plain Listen
		return decodeStrict(node, "server.listen", (*plain)(l))
	}
	var addr string
	if err := node.Decode(&addr); err != nil {
		return fmt.Errorf("server.listen: must be host:port, an absolute socket path, or a mapping")
	}
	if strings.HasPrefix(addr, "/") {
		*l = Listen{Network: "unix", Address: addr}
		return nil
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return fmt.Errorf("server.listen: %q must be host:port or an absolute socket path", addr)
	}
	*l = Listen{Network: "tcp", Address: addr}
	return nil
}

// TLS is native listener TLS (PLAN §67). Either a static keypair
// (cert_file and key_file, together) or ACME, not both. A keypair is loaded
// before the sandbox is applied (PLAN §57 step 9) and reloaded only by a
// restart. ACME obtains and renews certificates itself over HTTP-01.
type TLS struct {
	CertFile string `yaml:"cert_file,omitempty"`
	KeyFile  string `yaml:"key_file,omitempty"`
	ACME     *ACME  `yaml:"acme,omitempty"`
}

// ACME configures native certificate issuance (PLAN §68) over HTTP-01,
// one certificate for each of server.hosts.
type ACME struct {
	Email        string `yaml:"email,omitempty"`
	DirectoryURL string `yaml:"directory_url,omitempty"`
	// StorageDir stays empty after parsing: the default depends on where
	// the configuration was found, which serve knows and Parse does not.
	StorageDir string `yaml:"storage_dir,omitempty"`
	EAB        *EAB   `yaml:"eab,omitempty"`
	// CARootFile is a PEM bundle the directory's TLS certificate is
	// verified against instead of the system roots (private CAs).
	CARootFile string `yaml:"ca_root_file,omitempty"`
}

// UnmarshalYAML takes true for every default, or the mapping. false is
// refused rather than read as off: the decoder has already allocated the
// ACME it would leave behind, and a non-nil ACME means on.
func (a *ACME) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode {
		type plain ACME
		return decodeStrict(node, "server.tls.acme", (*plain)(a))
	}
	var on bool
	if node.Tag != "!!bool" || node.Decode(&on) != nil || !on {
		return fmt.Errorf("server.tls.acme: must be true or a mapping; omit it to disable ACME")
	}
	*a = ACME{}
	return nil
}

// EAB is external account binding for CAs that require a pre-registered
// account. MACKeyFile holds the base64url HMAC key.
type EAB struct {
	KeyID      string `yaml:"key_id"`
	MACKeyFile string `yaml:"mac_key_file"`
}

// DefaultACMEDirectory is Let's Encrypt production.
const DefaultACMEDirectory = "https://acme-v02.api.letsencrypt.org/directory"

// MaxHosts bounds server.hosts, and so the certificates and issuance
// traffic one instance manages under ACME. docs/CONFIGURATION.md states
// it.
const MaxHosts = 10

// Auth selects the key store and pepper files (PLAN §26, §27).
type Auth struct {
	UsersFile  string `yaml:"users_file"`
	PepperFile string `yaml:"pepper_file"`
}

// Security holds backend network and sandbox policy (PLAN §16, §55).
type Security struct {
	BackendNetwork BackendNetwork `yaml:"backend_network,omitempty"`
	Landlock       Landlock       `yaml:"landlock"`
	Seccomp        Seccomp        `yaml:"seccomp,omitempty"`
	Seatbelt       Seatbelt       `yaml:"seatbelt,omitempty"`
}

// BackendNetwork restricts where backend connections may go (PLAN §16).
type BackendNetwork struct {
	Mode string `yaml:"mode"` // "loopback-only", "allowed-cidrs", or "any"
	// CIDRs is the allowed address set for mode "allowed-cidrs".
	CIDRs []string `yaml:"cidrs,omitempty"`
}

// Landlock is the sandbox policy on Linux (PLAN §55). It defaults to
// best-effort: the sandbox is containment for a process that is already
// compromised, not the boundary keeping an attacker out, so a host that
// cannot enforce it is served with a warning rather than not served at
// all. A deployment that wants the guarantee sets required.
type Landlock struct {
	Mode       string `yaml:"mode"` // "required", "best-effort", or "disabled"
	MinimumABI int    `yaml:"minimum_abi"`
}

// Seccomp controls the independent Linux post-start syscall allowlist.
type Seccomp struct {
	Mode string `yaml:"mode"`
}

// Seatbelt is the sandbox policy on macOS (PLAN §55), the counterpart
// of Landlock on Linux. Only the one for the running platform is
// consulted, so a configuration can carry both and be served anywhere.
// It defaults to best-effort for the same reason Landlock does.
type Seatbelt struct {
	Mode string `yaml:"mode"` // "required", "best-effort", or "disabled"
}

// Logging configures operational logs (PLAN §43).
type Logging struct {
	Format string `yaml:"format"`
	Level  string `yaml:"level"`
}

// Accounting configures token-usage JSONL recording (PLAN §38-42).
type Accounting struct {
	Enabled           bool     `yaml:"enabled"`
	Path              string   `yaml:"path,omitempty"`
	EnsureStreamUsage *bool    `yaml:"ensure_stream_usage,omitempty"`
	ReplayOnStart     *bool    `yaml:"replay_on_start,omitempty"`
	ReplayMaxBytes    int64    `yaml:"replay_max_bytes,omitempty"`
	QueueSize         int      `yaml:"queue_size,omitempty"`
	Overflow          string   `yaml:"overflow,omitempty"`
	FSync             string   `yaml:"fsync,omitempty"`
	FSyncInterval     Duration `yaml:"fsync_interval,omitempty"`
	// UnknownUsageReservation is the fixed token charge applied to a
	// successful request whose usage is unknown (PLAN §39). It is a
	// conservative total (covers input and output). 0 falls back to the
	// model's configured output cap.
	UnknownUsageReservation int64 `yaml:"unknown_usage_reservation,omitempty"`
}

// Limits holds the global admission limits (PLAN §34).
type Limits struct {
	GlobalRequestsPerSecond float64 `yaml:"global_requests_per_second"`
	GlobalBurst             int     `yaml:"global_burst"`
	// PreauthRequestsPerSecond bounds pre-auth requests per source IP
	// (PLAN §33): a bogus-token flood from one host is throttled before
	// authentication and before it can drain the shared authenticated
	// bucket.
	PreauthRequestsPerSecond float64 `yaml:"preauth_requests_per_second"`
	PreauthBurst             int     `yaml:"preauth_burst"`
	// AuthFailureLogRate bounds invalid-auth warn-line output during a
	// flood (PLAN §33): at most this many lines per second, each
	// carrying the count of suppressed attempts.
	AuthFailureLogRate float64 `yaml:"auth_failure_log_rate"`
}

// ModelsCompatVLLM has /v1/models claim vLLM for generation models and
// carry max_model_len, and serves /health: what opencode's vLLM
// discovery reads (MODEL_METADATA_DESIGN §4). The claim is the
// operator's to make, so it is off by default.
const ModelsCompatVLLM = "vllm"

// DiscoversModels reports whether any configured server supplies live routes.
func (c *Config) DiscoversModels() bool {
	for _, b := range c.Backends {
		if b.Namespace != "" {
			return true
		}
	}
	return false
}

// Backend is one OpenAI-compatible inference server (PLAN §15, §17).
type Backend struct {
	Namespace string `yaml:"-"` // Namespace for live discovery, empty for an explicit mapping.
	// Server names the source server this backend was generated from.
	// Backends sharing a server share its admission: the server is one
	// engine with one capacity, however many public models route to it.
	Server        string `yaml:"-"`
	BaseURL       string `yaml:"base_url"`
	UpstreamModel string `yaml:"upstream_model"`
	// APIKeyFile holds the backend credential, if any (PLAN §17). The
	// file value itself is never logged; only the path is configuration.
	APIKeyFile        string   `yaml:"api_key_file"`
	ConnectTimeout    Duration `yaml:"connect_timeout"`
	HeaderTimeout     Duration `yaml:"header_timeout"`
	RequestTimeout    Duration `yaml:"request_timeout"`
	StreamIdleTimeout Duration `yaml:"stream_idle_timeout"`
	MaxConcurrency    int      `yaml:"max_concurrency"`
	QueueSize         int      `yaml:"queue_size"`
	QueueTimeout      Duration `yaml:"queue_timeout"`
	// NoMetrics stops the daemon reading this backend's server for
	// `top` (backends.<name>.metrics: false).
	NoMetrics bool `yaml:"-"`
	// RelayUpstreamErrors appends this backend's own sanitized error
	// message to the client-facing error it produces (PLAN §43, §72).
	// On by default: without it a client cannot tell an input that is
	// too long from a malformed one, and cannot fix either. An operator
	// turns it off for a backend not trusted with its clients, such as
	// a third-party gateway whose messages name its account. The
	// envelope — status, type, code — never changes, only a status that
	// describes the client's request is relayed, and what is appended
	// is the same bounded, scalar-only diagnostic the debug log carries.
	//
	// Operators set it once per server; normalization resolves the
	// default and copies it onto every backend generated from that
	// server.
	RelayUpstreamErrors bool `yaml:"relay_upstream_errors,omitempty"`
}

// Model is one public model alias (PLAN §13, §19).
type Model struct {
	Type     string       `yaml:"type"` // "generation", "embedding", or "decision"
	Strategy string       `yaml:"strategy"`
	Policy   ModelPolicy  `yaml:"policy"`
	Backends []BackendRef `yaml:"backends"`
}

// ModelPolicy is per-model request policy.
type ModelPolicy struct {
	MaxOutputTokens int `yaml:"max_output_tokens,omitempty"`
	// ContextLength is the window /v1/models advertises, overriding what
	// the servers report (MODEL_METADATA_DESIGN §2); 0 leaves it to
	// them.
	ContextLength int `yaml:"context_length,omitempty"`
}

// BackendRef names one backend a model routes to.
type BackendRef struct {
	Name string `yaml:"name"`
}
