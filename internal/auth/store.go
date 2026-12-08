package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"

	"mellomting/internal/config"
	"mellomting/internal/securefile"
)

// Errors returned by Store.Lookup. The distinction between "unknown" and
// "known but disabled/expired" is internal; callers map them to HTTP
// codes but never echo the reason beyond the chosen message.
var (
	ErrUnknownKey = fmt.Errorf("unknown API key")
	ErrDisabled   = fmt.Errorf("API key is disabled")
	ErrExpired    = fmt.Errorf("API key is expired")
)

// KeyLimits is the per-key rate/concurrency and token budget from PLAN §26,
// enforced by the limiter and accounting packages (PLAN §34-40).
type KeyLimits struct {
	RequestsPerSecond  float64 `yaml:"requests_per_second"`
	Burst              int     `yaml:"burst"`
	ConcurrentRequests int     `yaml:"concurrent_requests"`
	TokensPerHour      int64   `yaml:"tokens_per_hour"`
	TokensPerDay       int64   `yaml:"tokens_per_day"`
}

// DefaultConcurrentRequests is the per-key in-flight bound applied to a key
// that sets no concurrency limit. PLAN §35 requires that a single key cannot
// occupy the whole process, so "no limits block" must not mean "may hold every
// inflight slot". The default is far below the max_inflight_requests default,
// so one key starves nobody; an operator wanting effectively unbounded
// concurrency sets an explicit high value. 0 means unset: the decoded field
// cannot tell an explicit 0 from an absent one.
const DefaultConcurrentRequests = 8

// Key is one record of the users file (PLAN §26).
type Key struct {
	ID         string     `yaml:"id"`
	Name       string     `yaml:"name"`
	SecretHash string     `yaml:"secret_hash"`
	Enabled    bool       `yaml:"enabled"`
	ExpiresAt  *time.Time `yaml:"expires_at"`
	Models     []string   `yaml:"models,omitempty"`
	Limits     KeyLimits  `yaml:"limits,omitempty"`
	// Connector makes this a connector key (PLAN §104): it may attach a
	// daemon (an attach section) and register models under this namespace, and
	// may do nothing else. A connector key has no model ACL; a client key
	// has no namespace.
	Connector string `yaml:"connector,omitempty"`
	// Agent is Connector under the feature's former name: ParseUsers moves
	// it there, so a users file written before the rename still loads,
	// and the file is written back with connector.
	Agent string `yaml:"agent,omitempty"`
	// Register, on a connector key, is the allowlist of advertised ids its
	// connectors may register, each optionally under an alias (PLAN §104.4).
	// Absent: every advertised id, under the namespace.
	Register []ConnectorModel `yaml:"register,omitempty"`
}

// ConnectorModel is one register entry: the id the connector's server advertises
// (and receives upstream) and the optional public alias.
type ConnectorModel struct {
	ID string `yaml:"id"`
	As string `yaml:"as,omitempty"`
}

// IsConnector reports whether this is a connector key (PLAN §104).
func (k *Key) IsConnector() bool { return k.Connector != "" }

// Allows reports whether the key may use the public model (PLAN §31).
// The "*" wildcard is explicit and easy to spot in review (PLAN §77).
//
// An entry ending in "/*" grants every model under that namespace
// (PLAN §104): "exp1/*" allows "exp1/qwen" but not "exp1" or "exp10/x".
// A connector key allows no model at all.
func (k *Key) Allows(model string) bool {
	if k.IsConnector() {
		return false
	}
	for _, m := range k.Models {
		if m == model || m == config.ModelWildcard {
			return true
		}
		if prefix, ok := strings.CutSuffix(m, config.ModelPrefixWildcardSuffix); ok && prefix != "" {
			if rest, ok := strings.CutPrefix(model, prefix+"/"); ok && rest != "" {
				return true
			}
		}
	}
	return false
}

// UsersFile is the on-disk key store (PLAN §26, §77). The daemon treats
// it as read-only.
type UsersFile struct {
	Version int   `yaml:"version"`
	Keys    []Key `yaml:"keys"`
}

// EmptyUsers is the canonical empty key store written by init and
// systemd provisioning. It is explicitly valid (T-M10) and authenticates
// nobody until an operator creates a key.
const EmptyUsers = `# Mellomting API keys. Managed by ` + "`" + `mellomting key
# create|list|enable|disable|revoke` + "`" + ` — do not edit by hand.
version: 1
keys: []
`

// EmptyUsersBytes returns the canonical empty users-file bytes.
func EmptyUsersBytes() []byte { return []byte(EmptyUsers) }

// LoadUsers reads and validates the users file.
func LoadUsers(path string) (*UsersFile, error) {
	data, err := securefile.Read(path, 1<<20)
	if err != nil {
		return nil, err
	}
	return ParseUsers(data)
}

// ParseUsers validates users-file bytes without touching the filesystem.
func ParseUsers(data []byte) (*UsersFile, error) {
	// The users file gets the same alias/anchor/merge-key rejection as the
	// config file (T-M9): a wildcard ACL must be explicit and easy to spot
	// in review, not hidden inside a `<<:` merge key (PLAN §77).
	if err := config.CheckYAMLTree(data); err != nil {
		return nil, fmt.Errorf("users file: %v", err)
	}
	// A trailing second YAML document must fail, not be silently dropped
	// by the strict decode below (FIX-14): CLI and daemon agree because
	// both go through LoadUsers.
	if err := config.CheckSingleDocument(data); err != nil {
		return nil, fmt.Errorf("users file: %v", err)
	}
	var uf UsersFile
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(&uf); err != nil {
		return nil, err
	}
	for i := range uf.Keys {
		k := &uf.Keys[i]
		if k.Agent == "" {
			continue
		}
		if k.Connector != "" {
			return nil, fmt.Errorf("key %s: agent is the former name of connector; give only connector", k.ID)
		}
		k.Connector, k.Agent = k.Agent, ""
	}
	if err := validateUsers(&uf); err != nil {
		return nil, err
	}
	return &uf, nil
}

func validateUsers(uf *UsersFile) error {
	if uf.Version != 1 {
		return fmt.Errorf("users file version %d is not supported (want 1)", uf.Version)
	}
	// An empty key list is valid (T-M10): a single-key deployment must be
	// able to revoke its last key through the CLI. An empty store serves
	// no keys at all, so the daemon fails closed (every request is 401)
	// until an operator adds a key again.
	seen := make(map[string]bool, len(uf.Keys))
	for i := range uf.Keys {
		k := &uf.Keys[i]
		if !isLowerHex(k.ID, 16) {
			return fmt.Errorf("key %d: invalid id", i)
		}
		if seen[k.ID] {
			return fmt.Errorf("duplicate key id %q", k.ID)
		}
		seen[k.ID] = true
		if k.Name == "" {
			return fmt.Errorf("key %s: name is required", k.ID)
		}
		// D18: the name is the key's username segment; a hand-edited users
		// file with a name outside the grammar fails closed.
		if !usernamePattern.MatchString(k.Name) {
			return fmt.Errorf("key %s: name is not a valid username", k.ID)
		}
		if _, err := ParseHashValue(k.SecretHash); err != nil {
			return fmt.Errorf("key %s: %v", k.ID, err)
		}
		if k.Connector != "" {
			if err := config.ValidateConnectorNamespace(k.Connector); err != nil {
				return fmt.Errorf("key %s: %v", k.ID, err)
			}
			if len(k.Models) != 0 {
				return fmt.Errorf("key %s: a connector key has no models list", k.ID)
			}
			if err := ValidateRegister(k.Connector, k.Register); err != nil {
				return fmt.Errorf("key %s: %v", k.ID, err)
			}
		} else {
			if len(k.Models) == 0 {
				return fmt.Errorf("key %s: models list must not be empty", k.ID)
			}
			if len(k.Register) != 0 {
				return fmt.Errorf("key %s: only a connector key has a register list", k.ID)
			}
		}
		if err := validateLimits(&k.Limits); err != nil {
			return fmt.Errorf("key %s: %v", k.ID, err)
		}
	}
	return nil
}

// ValidateRegister checks a connector key's register list (PLAN §104.4):
// valid ids and aliases, no id listed twice, and no two entries sharing
// a public name. An empty list is valid and means "every advertised id".
func ValidateRegister(ns string, reg []ConnectorModel) error {
	if len(reg) > config.MaxConnectorRegister {
		return fmt.Errorf("register: at most %d entries, got %d", config.MaxConnectorRegister, len(reg))
	}
	ids := make(map[string]bool, len(reg))
	names := make(map[string]string, len(reg))
	for _, r := range reg {
		public, err := config.ConnectorRegisteredName(ns, r.ID, r.As)
		if err != nil {
			return err
		}
		if ids[r.ID] {
			return fmt.Errorf("register: id %q listed twice", r.ID)
		}
		ids[r.ID] = true
		if prev, ok := names[public]; ok {
			return fmt.Errorf("register: %q and %q would both be served as %q", prev, r.ID, public)
		}
		names[public] = r.ID
	}
	return nil
}

// validateLimits rejects malformed per-key limits. Limits fail closed at the
// key-store boundary: a negative value is a configuration error (0 and above
// are the only valid inputs), never a signal to drop or weaken a bound. In
// particular a negative requests_per_second must never flow into
// limiter.NewBucket as an "unlimited" bucket (T-X8).
func validateLimits(l *KeyLimits) error {
	if l.ConcurrentRequests < 0 {
		return fmt.Errorf("limits.concurrent_requests must be >= 0, got %d", l.ConcurrentRequests)
	}
	if !config.FiniteRate(l.RequestsPerSecond) {
		return fmt.Errorf("limits.requests_per_second must be finite, got %v", l.RequestsPerSecond)
	}
	if l.RequestsPerSecond < 0 {
		return fmt.Errorf("limits.requests_per_second must be >= 0, got %v", l.RequestsPerSecond)
	}
	if l.Burst < 0 {
		return fmt.Errorf("limits.burst must be >= 0, got %d", l.Burst)
	}
	if l.TokensPerHour < 0 {
		return fmt.Errorf("limits.tokens_per_hour must be >= 0, got %d", l.TokensPerHour)
	}
	if l.TokensPerDay < 0 {
		return fmt.Errorf("limits.tokens_per_day must be >= 0, got %d", l.TokensPerDay)
	}
	return nil
}

// LoadPepper reads the HMAC pepper file (PLAN §27). A single trailing
// newline is tolerated. An empty pepper is rejected: fail closed.
func LoadPepper(path string) ([]byte, error) {
	data, err := securefile.Read(path, 4096)
	if err != nil {
		return nil, err
	}
	pepper := strings.TrimRight(string(data), "\r\n")
	if err := ValidatePepper([]byte(pepper)); err != nil {
		return nil, err
	}
	return []byte(pepper), nil
}

// PepperBytes is the HMAC pepper entropy before base64 encoding
// (PLAN §27). It is defined once: an installer and an init that disagree
// about it would leave one deployment weaker than the other with nothing
// failing.
const PepperBytes = 64

// GeneratePepper returns PepperBytes of entropy from r, already
// validated. Pass nil for crypto/rand; tests pass a deterministic
// source.
func GeneratePepper(r io.Reader) ([]byte, error) {
	if r == nil {
		r = rand.Reader
	}
	b := make([]byte, PepperBytes)
	if _, err := io.ReadFull(r, b); err != nil {
		return nil, fmt.Errorf("generate pepper: %w", err)
	}
	if err := ValidatePepper(b); err != nil {
		return nil, err
	}
	return b, nil
}

// EncodePepper renders pepper bytes as the on-disk file content: one
// base64 line plus a newline, which LoadPepper trims.
func EncodePepper(pepper []byte) string {
	return base64.StdEncoding.EncodeToString(pepper) + "\n"
}

// ValidatePepper checks pepper bytes without writing them to disk.
func ValidatePepper(pepper []byte) error {
	if len(pepper) < 16 {
		return fmt.Errorf("pepper too short (minimum 16 bytes)")
	}
	return nil
}

// Store is the in-memory, read-only key table used by the daemon.
type Store struct {
	byID      map[string]*Key
	pepper    []byte
	dummyHash []byte
	now       func() time.Time
}

// Keys returns the key records without their secret hashes, ordered by
// name, for the admin view.
func (s *Store) Keys() []Key {
	out := make([]Key, 0, len(s.byID))
	for _, k := range s.byID {
		c := *k
		c.SecretHash = ""
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b Key) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// HasID reports membership for pruning reload state; it does not authenticate.
func (s *Store) HasID(id string) bool {
	_, ok := s.byID[id]
	return ok
}

// Active reports whether a key record authenticated earlier is still in
// force unchanged: present, enabled and unexpired, with the same secret
// and the same connector namespace and register list. Attached connectors are
// re-checked against it so revoking, disabling, expiring, rotating or
// re-scoping a connector key detaches its connectors (PLAN §104); a connector
// re-attaches on its own and registers under the new list.
func (s *Store) Active(k *Key) bool {
	cur, ok := s.byID[k.ID]
	if !ok || !cur.Enabled || cur.SecretHash != k.SecretHash || cur.Connector != k.Connector || !slices.Equal(cur.Register, k.Register) {
		return false
	}
	return cur.ExpiresAt == nil || !s.now().After(*cur.ExpiresAt)
}

// NewStore builds a Store from a validated users file and pepper.
func NewStore(uf *UsersFile, pepper []byte) (*Store, error) {
	if len(pepper) == 0 {
		return nil, fmt.Errorf("pepper must not be empty")
	}
	s := &Store{
		byID:   make(map[string]*Key, len(uf.Keys)),
		pepper: pepper,
		now:    time.Now,
	}
	for _, k := range uf.Keys {
		if k.Limits.ConcurrentRequests == 0 {
			// Defaulted here (PLAN §35, T-X8): the store is the boundary
			// between the file and enforcement, so every caller sees it.
			k.Limits.ConcurrentRequests = DefaultConcurrentRequests
		}
		s.byID[k.ID] = &k
	}
	// A per-process random dummy hash equalises timing for unknown key
	// IDs (PLAN §27 step: "perform a dummy HMAC operation").
	s.dummyHash = make([]byte, 32)
	rand.Read(s.dummyHash)
	return s, nil
}

// Lookup authenticates a raw key and returns the enabled, unexpired key
// record (PLAN §27). It never returns the raw key or its secret.
func (s *Store) Lookup(rawKey string) (*Key, error) {
	parsed, err := Parse(rawKey)
	if err != nil {
		// Still run a dummy HMAC to equalise timing across malformed
		// versus unknown inputs.
		hmacSHA256(s.pepper, []byte(dummyHashInput(s)))
		return nil, ErrUnknownKey
	}

	rec, known := s.byID[parsed.ID]
	var stored []byte
	if known {
		stored, err = ParseHashValue(rec.SecretHash)
		if err != nil {
			// Config invariant; fail closed for this request.
			return nil, ErrUnknownKey
		}
	} else {
		stored = s.dummyHash
	}

	got := Hash(s.pepper, parsed.Raw)
	if !known || subtle.ConstantTimeCompare(got, stored) != 1 {
		return nil, ErrUnknownKey
	}
	// D18: a matching hash must also carry the stored key's username.
	if subtle.ConstantTimeCompare([]byte(parsed.Username), []byte(rec.Name)) != 1 {
		return nil, ErrUnknownKey
	}
	if !rec.Enabled {
		return nil, ErrDisabled
	}
	if rec.ExpiresAt != nil && s.now().After(*rec.ExpiresAt) {
		return nil, ErrExpired
	}
	return rec, nil
}

func dummyHashInput(s *Store) string {
	return Prefix + "_0000_" + string(s.dummyHash)
}

// Update mutates the users file under an exclusive lock with an atomic
// replacement (PLAN §29.1): lock, parse, validate, then replace through
// securefile, which owns the temp-file, fsync, and rename mechanics.
func Update(path string, fn func(*UsersFile) error) error {
	lockPath := path + ".lock"
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer func() { _ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) }()

	uf, err := LoadUsers(path)
	if err != nil {
		if os.IsNotExist(err) {
			uf = &UsersFile{Version: 1}
		} else {
			return err
		}
	}
	if err := fn(uf); err != nil {
		return err
	}
	if err := validateUsers(uf); err != nil {
		return err
	}

	out, err := yaml.Marshal(uf)
	if err != nil {
		return err
	}

	// PLAN §29.1: preserve the existing file's ownership and its mode
	// clamped to 0640 (never widened), so a privileged `key create`
	// cannot leave a 0600 root:root file the daemon can no longer read.
	// A fresh file defaults to 0600.
	return securefile.ReplacePreservingOwner(path, 0o600, 0o640, func(w io.Writer) error {
		_, err := w.Write(out)
		return err
	})
}
