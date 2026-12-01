package acme

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestCheckIssued(t *testing.T) {
	clock := newFakeClock()
	ca := newFakeCA(t, clock)
	now := clock.Now()
	chain, key, _ := ca.issue("api.example.net", now, now.Add(day90))
	if _, err := checkIssued("api.example.net", chain, key, now); err != nil {
		t.Fatalf("valid certificate refused: %v", err)
	}
	if _, err := checkIssued("llm.example.net", chain, key, now); err == nil {
		t.Fatal("certificate for another name accepted")
	}
	_, otherKey, _ := ca.issue("api.example.net", now, now.Add(day90))
	if _, err := checkIssued("api.example.net", chain, otherKey, now); err == nil {
		t.Fatal("certificate with a mismatched key accepted")
	}
	expired, ekey, _ := ca.issue("api.example.net", now.Add(-2*time.Hour), now.Add(-time.Hour))
	if _, err := checkIssued("api.example.net", expired, ekey, now); err == nil {
		t.Fatal("expired certificate accepted")
	}
	future, fkey, _ := ca.issue("api.example.net", now.Add(time.Hour), now.Add(day90))
	if _, err := checkIssued("api.example.net", future, fkey, now); err != nil {
		t.Fatalf("certificate valid from the future refused: %v", err)
	}
}

func TestPEMRoundTrip(t *testing.T) {
	clock := newFakeClock()
	ca := newFakeCA(t, clock)
	now := clock.Now()
	chain, key, _ := ca.issue("api.example.net", now, now.Add(day90))
	c, err := checkIssued("api.example.net", chain, key, now)
	if err != nil {
		t.Fatal(err)
	}
	chain2, key2, err := pemOf(c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := checkIssued("api.example.net", chain2, key2, now); err != nil {
		t.Fatalf("re-encoded pair does not load: %v", err)
	}
}

func TestCapDetail(t *testing.T) {
	short := "rate limited"
	if got := capDetail(short, 512); got != short {
		t.Fatalf("short detail changed: %q", got)
	}
	long := strings.Repeat("x", 1000)
	if got := capDetail(long, 512); len(got) > 512+len("…") || !strings.HasSuffix(got, "…") {
		t.Fatalf("long detail not capped: %d bytes", len(got))
	}

	link := "https://portal.letsencrypt.org/sfe/v1/unpause?account=123&hostnames=api.example.net"
	s := strings.Repeat("a", 480) + " see " + link + " for more " + strings.Repeat("b", 600)
	got := capDetail(s, 512)
	if !strings.Contains(got, link) {
		t.Fatalf("URL cut: %q", got[470:])
	}
	if len(got) > 512+len(link)+len("…") {
		t.Fatalf("capped detail is %d bytes", len(got))
	}

	// A URL whose scheme straddles the cut is kept whole or not at all.
	s = strings.Repeat("a", 509) + "https://example.net/x " + strings.Repeat("b", 100)
	got = capDetail(s, 512)
	if strings.Contains(got, "htt") && !strings.Contains(got, "https://example.net/x") {
		t.Fatalf("partial scheme left: %q", got[500:])
	}

	// An absurdly long URL is dropped rather than kept.
	s = strings.Repeat("a", 500) + " https://example.net/" + strings.Repeat("p", 10000)
	got = capDetail(s, 512)
	if len(got) > 600 || strings.Contains(got, "https://") {
		t.Fatalf("huge URL kept: %d bytes", len(got))
	}

	// Never splits a multi-byte character.
	s = strings.Repeat("é", 400)
	if got := capDetail(s, 511); !utf8.ValidString(got) {
		t.Fatal("cap split a UTF-8 sequence")
	}
}
