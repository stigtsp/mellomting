package topview

import (
	"net/netip"
	"regexp"
	"strings"
	"unicode/utf8"

	"mellomting/internal/adminapi"
	"mellomting/internal/connector"
)

// Redactor hides identifying text for screenshots and screen sharing,
// keeping the first character so rows can still be told apart. Each
// field is masked for what it is, where it is drawn: a key's id and
// name, a connector's name and namespace always; a server only when it is
// a connector; a model only in its namespace prefix. Matching names in
// arbitrary text instead would also mask a server, a log message or a
// key hint that shares a word with a key. Two scans remain for text no
// field describes: every IP literal wherever it appears, and, in text
// from outside whose fields top cannot classify (a user agent, an
// unfamiliar log field), every name it has learned.
type Redactor struct {
	names map[string]bool // key ids and names, namespaces
	ns    map[string]bool // connector namespaces
}

// NewRedactor knows no names yet.
func NewRedactor() *Redactor {
	return &Redactor{names: map[string]bool{}, ns: map[string]bool{}}
}

var (
	ipv4 = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}\b`)
	ipv6 = regexp.MustCompile(`[0-9A-Fa-f]{0,4}(?::[0-9A-Fa-f]{0,4}){2,7}(?:%[0-9A-Za-z._-]+)?`)
	// word is what a learned name is matched against: a run of the
	// characters names are made of, so "team-a/llama" is two words.
	word      = regexp.MustCompile(`[A-Za-z0-9_.@-]+`)
	seqSuffix = regexp.MustCompile(`-[0-9]+$`)
)

// Learn records key ids, names and connector namespaces.
func (r *Redactor) Learn(keys []adminapi.KeyInfo, connectors []connector.Record) {
	for _, k := range keys {
		r.Key(k.ID, k.Name)
		r.Namespace(k.Connector)
	}
	for _, a := range connectors {
		r.Key(a.KeyName)
		r.Namespace(a.Namespace)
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

// Namespace records a connector key's namespace, which prefixes the names
// of the models its connectors serve.
func (r *Redactor) Namespace(ns string) {
	if ns != "" {
		r.ns[ns] = true
		r.names[ns] = true
	}
}

// connectorName recognizes connector-<key>-<n> and usage history's connector-<key>
// for a known key. Both readings are checked, so a key name that itself ends
// in -<digits> cannot hide behind the sequence number.
func (r *Redactor) connectorName(s string) bool {
	rest, ok := strings.CutPrefix(s, "connector-")
	return ok && (r.names[rest] || r.names[seqSuffix.ReplaceAllString(rest, "")])
}

// Server masks a server's name if it is a connector's, which carries its
// key's name; a configured server's name is the operator's own. Every
// attachment's backend, and usage history's fold of it, starts connector-
// (configured backends start auto-), so this needs nothing learned and
// holds for a connector key gone before top started. A configured server
// the operator named connector-... is masked too: the error that hides.
func (r *Redactor) Server(s string) string {
	if strings.HasPrefix(s, "connector-") {
		return Mask(s)
	}
	return s
}

// Served learns from a model a connector served, named as the connector key's
// namespace/model, that namespace.
func (r *Redactor) Served(model, backend string) {
	if !strings.HasPrefix(backend, "connector-") {
		return
	}
	if ns, _, ok := strings.Cut(model, "/"); ok {
		r.Namespace(ns)
	}
}

// Model masks a model name's namespace prefix, the connector key's.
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
		if r.names[w] || r.connectorName(w) {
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
