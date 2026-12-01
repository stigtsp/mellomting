package acme

import (
	"math"
	"slices"
	"strings"
	"time"
)

// The schedule and ceilings below keep Mellomting well inside the CA's rate
// limits whatever goes wrong; the design spec's "Not flooding the CA" is the
// rationale. All functions are pure so the policy can be tested with fixed
// times.
const (
	// day is the rolling window of the daily ceiling, the retention of
	// recorded orders and the operator-class retry; they move together.
	day = 24 * time.Hour

	shortLived = 240 * time.Hour // below this, renew at half life instead of two thirds

	maxRetryAfter = 7 * 24 * time.Hour // a malformed value must not park a domain for good

	// maxFutureOrder is how far ahead of the clock a recorded order may
	// be; anything later was written while the clock ran ahead.
	maxFutureOrder = time.Hour

	hourlyPerDomain = 3
	dailyPerDomain  = 10
	hourlyTotal     = 10

	ariDefault = 6 * time.Hour
	ariJitter  = 30 * time.Minute
	ariMin     = time.Hour
	ariMax     = day
)

var backoffSteps = [...]time.Duration{10 * time.Minute, time.Hour, 6 * time.Hour, 24 * time.Hour}

// Window is the renewal window the CA suggests through ARI.
type Window struct {
	Start, End time.Time
}

// RenewalTime returns when a certificate should be renewed. rnd(d) must
// return a duration in [0, d). With a usable ARI window the time is a random
// point inside it; otherwise one third of the lifetime before expiry, or one
// half for short-lived certificates. Either way it is never later than one
// tenth of the lifetime before expiry. If notAfter is not after notBefore
// the result is not meaningful and callers renew now. A time in the past is returned as is;
// callers treat it as now.
func RenewalTime(notBefore, notAfter time.Time, ari *Window, rnd func(time.Duration) time.Duration) time.Time {
	life := notAfter.Sub(notBefore)
	var t time.Time
	switch {
	case ari != nil && ari.End.After(ari.Start):
		t = ari.Start.Add(rnd(ari.End.Sub(ari.Start)))
	case life < shortLived:
		t = notAfter.Add(-life / 2)
	default:
		t = notAfter.Add(-life / 3)
	}
	if latest := notAfter.Add(-life / 10); t.After(latest) {
		t = latest
	}
	return t
}

// NextARICheck returns when to fetch the ARI window again: ariDefault plus
// up to ariJitter, or the CA's Retry-After clamped to [ariMin, ariMax].
func NextARICheck(now time.Time, retryAfter time.Duration, jitter func(time.Duration) time.Duration) time.Time {
	if retryAfter <= 0 {
		return now.Add(ariDefault + jitter(ariJitter))
	}
	return now.Add(min(max(retryAfter, ariMin), ariMax))
}

// Attempts is the persisted per-domain issuance record (attempts.json).
type Attempts struct {
	Failures    int         `json:"failures"`
	NextAttempt time.Time   `json:"next_attempt"`
	Orders      []time.Time `json:"orders"`
	// RetryAfter is the CA's own Retry-After, kept apart from NextAttempt so
	// that clearing the backoff on the operator's request leaves it alone.
	RetryAfter time.Time `json:"retry_after,omitzero"`
}

// Backoff returns the wait after the nth consecutive failure: the nth of
// backoffSteps, the last repeating.
func Backoff(failures int) time.Duration {
	if failures <= 0 {
		return 0
	}
	return backoffSteps[min(failures, len(backoffSteps))-1]
}

// Ordered records an order placed at now and drops orders older than day.
// The receiver is not modified.
func (a Attempts) Ordered(now time.Time) Attempts {
	a.Orders = append(pruned(a.Orders, now), now)
	return a
}

// Failed records a failed attempt. The next attempt waits for the backoff
// step, or a day for errors that need the operator, and never less than the
// CA's Retry-After (capped at maxRetryAfter).
func (a Attempts) Failed(now time.Time, retryAfter time.Duration, operator bool) Attempts {
	// Saturates: past the last backoff step the count changes nothing.
	if a.Failures < math.MaxInt32 {
		a.Failures++
	}
	wait := Backoff(a.Failures)
	if operator {
		wait = day
	}
	if retryAfter > 0 {
		a.RetryAfter = later(a.RetryAfter, now.Add(min(retryAfter, maxRetryAfter)))
	}
	wait = max(wait, min(retryAfter, maxRetryAfter))
	a.NextAttempt = now.Add(wait)
	a.Orders = pruned(a.Orders, now)
	return a
}

// Succeeded clears the failure schedule; Retry uses it too. Orders stay,
// since the ceilings count successful orders, and so does the CA's
// RetryAfter, which only time clears.
func (a Attempts) Succeeded() Attempts {
	a.Failures = 0
	a.NextAttempt = time.Time{}
	return a
}

// Bounded moves order times later than maxFutureOrder from now back to now,
// and clamps NextAttempt and RetryAfter to maxRetryAfter from now, reporting
// whether anything changed. Each, written while the clock ran ahead, would
// otherwise block issuance for as long as it ran ahead once the clock is
// corrected, and acme retry clears neither the orders nor RetryAfter. The
// orders are kept, not dropped: they may be real, and still count.
func (a Attempts) Bounded(now time.Time) (Attempts, bool) {
	changed := false
	orders := make([]time.Time, 0, len(a.Orders))
	for _, o := range a.Orders {
		if o.After(now.Add(maxFutureOrder)) {
			o, changed = now, true
		}
		orders = append(orders, o)
	}
	a.Orders = orders
	limit := now.Add(maxRetryAfter)
	if a.RetryAfter.After(limit) {
		a.RetryAfter, changed = limit, true
	}
	if a.NextAttempt.After(limit) {
		a.NextAttempt, changed = limit, true
	}
	return a, changed
}

// Lost is the record that stands in for one that is missing or unreadable:
// the last attempt failed at now, and the domain's hourly ceiling is full,
// so a record that was corrupted, or deleted and replaced, waits an hour
// instead of forgetting the orders it held.
func Lost(now time.Time) Attempts {
	a := Attempts{}.Failed(now, 0, false)
	for range hourlyPerDomain {
		a.Orders = append(a.Orders, now)
	}
	return a
}

// Allowed reports whether an order may be placed for domain now and, when it
// may not, the earliest time every rule would permit it: the backoff
// schedule, the CA's Retry-After, the domain's hourly and daily ceilings,
// and the hourly ceiling across all domains. all holds every domain's
// record, including domain's own. When allowed, the returned time is now.
func Allowed(now time.Time, domain Attempts, all []Attempts) (time.Time, bool) {
	at := later(domain.NextAttempt, domain.RetryAfter)
	at = later(at, ceiling(domain.Orders, now, time.Hour, hourlyPerDomain))
	at = later(at, ceiling(domain.Orders, now, day, dailyPerDomain))
	var total []time.Time
	for _, a := range all {
		total = append(total, a.Orders...)
	}
	at = later(at, ceiling(total, now, time.Hour, hourlyTotal))
	if !at.After(now) {
		return now, true
	}
	return at, false
}

// ceiling returns when the count of orders within a rolling window drops
// below limit, or the zero time if it already is.
func ceiling(orders []time.Time, now time.Time, window time.Duration, limit int) time.Time {
	in := slices.DeleteFunc(slices.Clone(orders), func(o time.Time) bool {
		return !o.After(now.Add(-window))
	})
	if len(in) < limit {
		return time.Time{}
	}
	slices.SortFunc(in, time.Time.Compare)
	return in[len(in)-limit].Add(window)
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func pruned(orders []time.Time, now time.Time) []time.Time {
	out := make([]time.Time, 0, len(orders)+1)
	for _, o := range orders {
		if o.After(now.Add(-day)) {
			out = append(out, o)
		}
	}
	return out
}

const problemPrefix = "urn:ietf:params:acme:error:"

// OperatorClass reports whether an ACME problem type is one retrying will not
// fix, so the domain goes straight to the daily schedule.
func OperatorClass(problemType string) bool {
	s, ok := strings.CutPrefix(problemType, problemPrefix)
	if !ok {
		return false
	}
	switch s {
	case "unauthorized", "rejectedIdentifier", "caa", "badCSR",
		"externalAccountRequired", "accountDeactivated",
		"invalidContact", "unsupportedContact":
		return true
	}
	return false
}
