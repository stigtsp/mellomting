package topview

import (
	"net/netip"
	"regexp"
	"strings"
	"unicode/utf8"

	"mellomting/internal/adminapi"
	"mellomting/internal/agent"
)

// Redactor blacks out identifying text for screenshots and screen
// sharing, keeping the first character so rows can still be told apart:
// every IP literal wherever it appears, and every key id, name and agent
// namespace and attached agent's name it has learned, as whole words, so
// a namespace inside a model name goes too.
type Redactor struct {
	names map[string]bool
}

// NewRedactor knows no names yet.
func NewRedactor() *Redactor { return &Redactor{names: map[string]bool{}} }

var (
	ipv4 = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}\b`)
	ipv6 = regexp.MustCompile(`[0-9A-Fa-f]{0,4}(?::[0-9A-Fa-f]{0,4}){2,7}(?:%[0-9A-Za-z._-]+)?`)
	// word is what a learned name is matched against: a run of the
	// characters names are made of, so "team-a/llama" is two words.
	word      = regexp.MustCompile(`[A-Za-z0-9_.@-]+`)
	seqSuffix = regexp.MustCompile(`-[0-9]+$`)
)

// Learn records every key's id, name and namespace and every attached
// agent's name.
func (r *Redactor) Learn(keys []adminapi.KeyInfo, agents []agent.Record) {
	for _, k := range keys {
		r.Key(k.ID, k.Name, k.Agent)
	}
	for _, a := range agents {
		r.Key(a.Name, a.KeyName, a.Namespace)
	}
}

// Key records names to black out.
func (r *Redactor) Key(names ...string) {
	for _, s := range names {
		if s != "" {
			r.names[s] = true
		}
	}
}

// Apply returns s with every address and learned name blacked out.
func (r *Redactor) Apply(s string) string {
	s = ipv4.ReplaceAllStringFunc(s, maskAddr)
	s = ipv6.ReplaceAllStringFunc(s, maskAddr)
	if len(r.names) == 0 {
		return s
	}
	return word.ReplaceAllStringFunc(s, func(w string) string {
		if r.names[w] {
			return Mask(w)
		}
		// An agent's name is agent-<key>-<n>, and usage history folds
		// it to agent-<key>: an attachment that has since gone, or the
		// fold, still names a known key.
		// Both readings are checked, so a name that itself ends in
		// -<digits> cannot hide behind the sequence number.
		if rest, ok := strings.CutPrefix(w, "agent-"); ok && (r.names[rest] || r.names[seqSuffix.ReplaceAllString(rest, "")]) {
			return Mask(w)
		}
		return w
	})
}

// Mask keeps the first character of s and blacks out the rest, one cell
// for each, so a column keeps its width.
func Mask(s string) string {
	_, n := utf8.DecodeRuneInString(s)
	return s[:n] + strings.Repeat("█", utf8.RuneCountInString(s[n:]))
}

// maskAddr masks lit if it is an address; the patterns also match
// version numbers and the like, which stay.
func maskAddr(lit string) string {
	if _, err := netip.ParseAddr(lit); err != nil {
		return lit
	}
	return Mask(lit)
}
