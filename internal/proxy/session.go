package proxy

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
)

// maxSessionID bounds a client's session identifier. It is only hashed,
// so its characters do not matter.
const maxSessionID = 256

// sessionHeaders are the headers coding agents put their session in when
// they talk to an OpenAI-compatible server, in the order they are read
// (docs/SESSION_AFFINITY.md): opencode's routing header and its session
// ID (both the root session, which its sub-agents share), then Codex's
// and pi's, then Goose's.
var sessionHeaders = []string{"X-Session-Affinity", "X-Session-Id", "Session-Id", "Agent-Session-Id"}

// sessionID returns the client's session identifier: the body's
// prompt_cache_key, OpenAI's field for exactly this, when it is a
// non-empty string, else the first session header present. A value too
// long is no session, not a reason to read the next source.
func sessionID(r *http.Request, fields map[string]json.RawMessage) string {
	if raw, ok := fields["prompt_cache_key"]; ok {
		var s string
		if json.Unmarshal(raw, &s) == nil && s != "" {
			return boundedSession(s)
		}
	}
	for _, h := range sessionHeaders {
		if v := r.Header.Get(h); v != "" {
			return boundedSession(v)
		}
	}
	return ""
}

func boundedSession(s string) string {
	if len(s) > maxSessionID {
		return ""
	}
	return s
}

// sessionDigest is what routing ranks replicas by: keyed, so the
// placement cannot be predicted or the session recovered without the
// edge's secret, and scoped by API key, so two keys that use the same
// session ID do not share a placement.
func sessionDigest(key []byte, keyID, session string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(keyID))
	m.Write([]byte{0})
	m.Write([]byte(session))
	return m.Sum(nil)
}

// connectorToken is the session token sent to an attached connector: equal for
// one session, and derived from the digest under the edge's key, so the
// connector learns neither the session ID, nor the key, nor the edge's
// placement.
func connectorToken(key, digest []byte) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte("agent-token\x00")) // the former name: changing it would move every session
	m.Write(digest)
	return hex.EncodeToString(m.Sum(nil)[:16])
}
