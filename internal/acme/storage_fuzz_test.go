package acme

import (
	"testing"
	"time"
)

func FuzzLoadAttempts(f *testing.F) {
	f.Add([]byte(`{"failures":1,"next_attempt":"2026-12-01T12:00:00Z","orders":["2026-12-01T11:00:00Z"]}`))
	f.Add([]byte(`{"failures":-5,"orders":null}`))
	f.Add([]byte(`[`))
	f.Fuzz(func(t *testing.T, b []byte) {
		now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		a, err := parseAttempts(b, now)
		if err != nil {
			// A refusal comes with the safe Lost value.
			if a.Failures != 1 || !a.NextAttempt.After(now) || len(a.Orders) != hourlyPerDomain {
				t.Fatalf("unsafe value on error: %+v", a)
			}
		}
	})
}

func FuzzLoadCertMeta(f *testing.F) {
	f.Add([]byte(`{"not_after":"2027-01-01T00:00:00Z","ari":{"Start":"2026-12-20T00:00:00Z","End":"2026-12-21T00:00:00Z"},"renew_at":"2026-12-20T12:00:00Z"}`))
	f.Add([]byte(`null`))
	f.Add([]byte{0xff, 0x00})
	f.Fuzz(func(t *testing.T, b []byte) {
		_, _ = parseCertMeta(b)
	})
}
