package topview

import (
	"net/netip"
	"regexp"
	"strings"
	"unicode/utf8"

	"mellomting/internal/adminapi"
	"mellomting/internal/agent"
)

// Redactor hides identifying text for screenshots and screen sharing,
// keeping the first character so rows can still be told apart. Each
// field is masked for what it is, where it is drawn: a key's id and
// name, an agent's name and namespace always; a server only when it is
// an agent; a model only in its namespace prefix. Matching names in
// arbitrary text instead would also mask a server, a log message or a
// key hint that shares a word with a key. Two scans remain for text no
// field describes: every IP literal wherever it appears, and, in text
// from outside whose fields top cannot classify (a user agent, an
// unfamiliar log field), every name it has learned.
type Redactor struct {
	names  map[string]bool // key ids and names, namespaces
	agents map[string]bool // attached agents' names
	ns     map[string]bool // agent namespaces
}

// NewRedactor knows no names yet.
func NewRedactor() *Redactor {
	return &Redactor{names: map[string]bool{}, agents: map[string]bool{}, ns: map[string]bool{}}
}

var (
	ipv4 = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}\b`)
	ipv6 = regexp.MustCompile(`[0-9A-Fa-f]{0,4}(?::[0-9A-Fa-f]{0,4}){2,7}(?:%[0-9A-Za-z._-]+)?`)
	// word is what a learned name is matched against: a run of the
	// characters names are made of, so "team-a/llama" is two words.
	word      = regexp.MustCompile(`[A-Za-z0-9_.@-]+`)
	seqSuffix = regexp.MustCompile(`-[0-9]+$`)
)

// Learn records every key's id, name and namespace and every attached
// agent's name, key and namespace.
func (r *Redactor) Learn(keys []adminapi.KeyInfo, agents []agent.Record) {
	for _, k := range keys {
		r.Key(k.ID, k.Name)
		r.Namespace(k.Agent)
	}
	for _, a := range agents {
		r.Key(a.KeyName)
		r.Namespace(a.Namespace)
		if a.Name != "" {
			r.agents[a.Name] = true
		}
	}
}

// Key records names to mask.
func (r *Redactor) Key(names ...string) {
	for _, s := range names {
		if s != "" {
			r.names[s] = true
		}
	}
}

// Namespace records an agent key's namespace, which prefixes the names
// of the models its agents serve.
func (r *Redactor) Namespace(ns string) {
	if ns != "" {
		r.ns[ns] = true
		r.names[ns] = true
	}
}

// agentName reports whether s names an agent: one it has seen, or
// agent-<key>-<n> or usage history's fold of it, agent-<key>, for a key
// it knows. Both readings are checked, so a key name that itself ends
// in -<digits> cannot hide behind the sequence number.
func (r *Redactor) agentName(s string) bool {
	if r.agents[s] {
		return true
	}
	rest, ok := strings.CutPrefix(s, "agent-")
	return ok && (r.names[rest] || r.names[seqSuffix.ReplaceAllString(rest, "")])
}

// Server masks a server's name if it is an agent's, which carries its
// key's name; a configured server's name is the operator's own. Every
// attachment's backend, and usage history's fold of it, starts agent-
// (configured backends start auto-), so this needs nothing learned and
// holds for an agent key gone before top started. A configured server
// the operator named agent-... is masked too: the error that hides.
func (r *Redactor) Server(s string) string {
	if strings.HasPrefix(s, "agent-") {
		return Mask(s)
	}
	return s
}

// Served learns from a model an agent served, named as the agent key's
// namespace/model, that namespace.
func (r *Redactor) Served(model, backend string) {
	if !strings.HasPrefix(backend, "agent-") {
		return
	}
	if ns, _, ok := strings.Cut(model, "/"); ok {
		r.Namespace(ns)
	}
}

// Model masks a model name's namespace prefix, the agent key's.
func (r *Redactor) Model(s string) string {
	if ns, rest, ok := strings.Cut(s, "/"); ok && r.ns[ns] {
		return Mask(ns) + "/" + rest
	}
	return s
}

// Addrs masks every IP literal in s.
func Addrs(s string) string {
	s = ipv4.ReplaceAllStringFunc(s, maskAddr)
	return ipv6.ReplaceAllStringFunc(s, maskAddr)
}

// Scan masks every address and every learned name in s, as whole words:
// for text from outside that no field describes.
func (r *Redactor) Scan(s string) string {
	s = Addrs(s)
	if len(r.names) == 0 {
		return s
	}
	return word.ReplaceAllStringFunc(s, func(w string) string {
		if r.names[w] || r.agentName(w) {
			return Mask(w)
		}
		return w
	})
}

// MaskRune stands in for each hidden character: a shade, so the
// redacted text recedes rather than standing out as a solid block.
const MaskRune = '░'

// Mask keeps the first character of s and hides the rest, one cell for
// each, so a column keeps its width.
func Mask(s string) string {
	_, n := utf8.DecodeRuneInString(s)
	return s[:n] + strings.Repeat(string(MaskRune), utf8.RuneCountInString(s[n:]))
}

// maskAddr masks lit if it is an address; the patterns also match
// version numbers and the like, which stay.
func maskAddr(lit string) string {
	if _, err := netip.ParseAddr(lit); err != nil {
		return lit
	}
	return Mask(lit)
}
