package acme

import (
	"encoding/json"
	"math"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func zeroRnd(time.Duration) time.Duration { return 0 }

func TestRenewalTime90d(t *testing.T) {
	nb := t0
	na := nb.Add(90 * 24 * time.Hour)
	got := RenewalTime(nb, na, nil, zeroRnd)
	if want := na.Add(-30 * 24 * time.Hour); !got.Equal(want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestRenewalTime6d(t *testing.T) {
	na := t0.Add(144 * time.Hour)
	got := RenewalTime(t0, na, nil, zeroRnd)
	if want := na.Add(-72 * time.Hour); !got.Equal(want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestRenewalTimeARIPicksInWindow(t *testing.T) {
	na := t0.Add(90 * 24 * time.Hour)
	w := &Window{Start: na.Add(-40 * 24 * time.Hour), End: na.Add(-38 * 24 * time.Hour)}
	rnd := func(d time.Duration) time.Duration {
		if d != 2*24*time.Hour {
			t.Errorf("rnd asked for %v", d)
		}
		return d / 2
	}
	got := RenewalTime(t0, na, w, rnd)
	if want := w.Start.Add(24 * time.Hour); !got.Equal(want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestRenewalTimeARIClamp(t *testing.T) {
	na := t0.Add(90 * 24 * time.Hour)
	w := &Window{Start: na.Add(-2 * 24 * time.Hour), End: na.Add(-24 * time.Hour)}
	got := RenewalTime(t0, na, w, zeroRnd)
	if want := na.Add(-9 * 24 * time.Hour); !got.Equal(want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestRenewalTimeARIPast(t *testing.T) {
	na := t0.Add(90 * 24 * time.Hour)
	w := &Window{Start: t0.Add(24 * time.Hour), End: t0.Add(48 * time.Hour)}
	got := RenewalTime(t0, na, w, zeroRnd)
	if !got.Equal(w.Start) {
		t.Fatalf("got %v want %v", got, w.Start)
	}
}

func TestRenewalTimeARIInvertedIgnored(t *testing.T) {
	na := t0.Add(90 * 24 * time.Hour)
	w := &Window{Start: t0.Add(48 * time.Hour), End: t0.Add(24 * time.Hour)}
	got := RenewalTime(t0, na, w, zeroRnd)
	if want := na.Add(-30 * 24 * time.Hour); !got.Equal(want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestBackoffSchedule(t *testing.T) {
	for n, want := range map[int]time.Duration{
		-1: 0, 0: 0,
		1: 10 * time.Minute, 2: time.Hour, 3: 6 * time.Hour,
		4: 24 * time.Hour, 9: 24 * time.Hour, 1 << 30: 24 * time.Hour,
	} {
		if got := Backoff(n); got != want {
			t.Errorf("Backoff(%d) = %v want %v", n, got, want)
		}
	}
}

func ago(ds ...time.Duration) []time.Time {
	var out []time.Time
	for _, d := range ds {
		out = append(out, t0.Add(-d))
	}
	return out
}

func TestCeilings(t *testing.T) {
	m := time.Minute
	t.Run("per domain hour", func(t *testing.T) {
		d := Attempts{Orders: ago(50*m, 30*m, 10*m)}
		at, ok := Allowed(t0, d, []Attempts{d})
		if ok || !at.Equal(t0.Add(10*m)) {
			t.Fatalf("got %v %v", at, ok)
		}
		d.Orders = ago(61*m, 30*m, 10*m)
		if _, ok := Allowed(t0, d, []Attempts{d}); !ok {
			t.Fatal("two orders in the hour should pass")
		}
	})
	t.Run("per domain day", func(t *testing.T) {
		var d Attempts
		for i := 0; i < 10; i++ {
			d.Orders = append(d.Orders, t0.Add(-time.Duration(2+i*2)*time.Hour))
		}
		// oldest is 20h old: frees at 24h.
		at, ok := Allowed(t0, d, []Attempts{d})
		if ok || !at.Equal(t0.Add(4*time.Hour)) {
			t.Fatalf("got %v %v", at, ok)
		}
	})
	t.Run("across domains", func(t *testing.T) {
		var all []Attempts
		for i := 0; i < 10; i++ {
			all = append(all, Attempts{Orders: ago(time.Duration(5+i) * m)})
		}
		mine := Attempts{}
		all = append(all, mine)
		at, ok := Allowed(t0, mine, all)
		// oldest is 14m old: frees at +46m.
		if ok || !at.Equal(t0.Add(46*m)) {
			t.Fatalf("got %v %v", at, ok)
		}
		if _, ok := Allowed(t0, mine, all[1:]); !ok {
			t.Fatal("nine orders should pass")
		}
	})
	t.Run("next attempt and latest rule wins", func(t *testing.T) {
		d := Attempts{NextAttempt: t0.Add(2 * time.Hour), Orders: ago(50*m, 30*m, 10*m)}
		at, ok := Allowed(t0, d, []Attempts{d})
		if ok || !at.Equal(t0.Add(2*time.Hour)) {
			t.Fatalf("got %v %v", at, ok)
		}
	})
	t.Run("clear", func(t *testing.T) {
		d := Attempts{NextAttempt: t0.Add(-time.Minute)}
		if _, ok := Allowed(t0, d, nil); !ok {
			t.Fatal("expected allowed")
		}
	})
}

func TestRetryAfterWins(t *testing.T) {
	a := Attempts{}.Failed(t0, 3*time.Hour, false)
	if a.Failures != 1 || a.NextAttempt.Before(t0.Add(3*time.Hour)) {
		t.Fatalf("got %+v", a)
	}
	b := Attempts{}.Failed(t0, time.Minute, false)
	if !b.NextAttempt.Equal(t0.Add(10 * time.Minute)) {
		t.Fatalf("backoff should win over a short Retry-After: %v", b.NextAttempt)
	}
}

func TestRetryAfterCapped(t *testing.T) {
	a := Attempts{}.Failed(t0, 90*24*time.Hour, false)
	if want := t0.Add(7 * 24 * time.Hour); !a.NextAttempt.Equal(want) {
		t.Fatalf("got %v want %v", a.NextAttempt, want)
	}
}

func TestOperatorClassDaily(t *testing.T) {
	a := Attempts{}.Failed(t0, 0, true)
	if !a.NextAttempt.Equal(t0.Add(24 * time.Hour)) {
		t.Fatalf("got %v", a.NextAttempt)
	}
	b := Attempts{}.Failed(t0, 48*time.Hour, true)
	if !b.NextAttempt.Equal(t0.Add(48 * time.Hour)) {
		t.Fatalf("Retry-After must still win: %v", b.NextAttempt)
	}
}

func TestOperatorClass(t *testing.T) {
	const p = "urn:ietf:params:acme:error:"
	for _, s := range []string{"unauthorized", "rejectedIdentifier", "caa", "badCSR", "externalAccountRequired", "accountDeactivated", "invalidContact", "unsupportedContact"} {
		if !OperatorClass(p + s) {
			t.Errorf("%s should be operator class", s)
		}
	}
	for _, s := range []string{p + "rateLimited", p + "serverInternal", p + "", "unauthorized", "urn:other:unauthorized", ""} {
		if OperatorClass(s) {
			t.Errorf("%q should not be operator class", s)
		}
	}
}

func TestFailedAndSucceeded(t *testing.T) {
	a := Attempts{Orders: ago(30*time.Hour, time.Hour)}
	a = a.Failed(t0, 0, false).Failed(t0, 0, false)
	if a.Failures != 2 || !a.NextAttempt.Equal(t0.Add(time.Hour)) {
		t.Fatalf("got %+v", a)
	}
	if len(a.Orders) != 1 {
		t.Fatalf("orders older than 24h must be pruned: %v", a.Orders)
	}
	s := a.Succeeded()
	if s.Failures != 0 || !s.NextAttempt.IsZero() || len(s.Orders) != 1 {
		t.Fatalf("got %+v", s)
	}
}

func TestOrdered(t *testing.T) {
	a := Attempts{Orders: ago(30*time.Hour, time.Hour)}.Ordered(t0)
	if len(a.Orders) != 2 || !a.Orders[1].Equal(t0) {
		t.Fatalf("got %v", a.Orders)
	}
	// Must not alias the caller's slice.
	b := Attempts{Orders: make([]time.Time, 1, 8)}
	_ = b.Ordered(t0)
	if len(b.Orders) != 1 {
		t.Fatal("receiver changed")
	}
}

func TestNextARICheck(t *testing.T) {
	justUnder := func(d time.Duration) time.Duration { return d - 1 }
	if got := NextARICheck(t0, 0, zeroRnd); !got.Equal(t0.Add(6 * time.Hour)) {
		t.Fatalf("got %v", got)
	}
	got := NextARICheck(t0, 0, justUnder)
	if lo, hi := t0.Add(6*time.Hour), t0.Add(6*time.Hour+30*time.Minute); got.Before(lo) || got.After(hi) {
		t.Fatalf("got %v", got)
	}
	if got := NextARICheck(t0, 5*time.Minute, justUnder); !got.Equal(t0.Add(time.Hour)) {
		t.Fatalf("got %v", got)
	}
	if got := NextARICheck(t0, 3*time.Hour, justUnder); !got.Equal(t0.Add(3 * time.Hour)) {
		t.Fatalf("got %v", got)
	}
	if got := NextARICheck(t0, 72*time.Hour, justUnder); !got.Equal(t0.Add(24 * time.Hour)) {
		t.Fatalf("got %v", got)
	}
}

func TestAttemptsJSON(t *testing.T) {
	b, err := json.Marshal(Attempts{Failures: 1, NextAttempt: t0, Orders: []time.Time{t0}})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"failures", "next_attempt", "orders"} {
		if _, ok := m[k]; !ok {
			t.Errorf("missing %q in %s", k, b)
		}
	}
}

func TestCeilingPastLimit(t *testing.T) {
	m := time.Minute
	d := Attempts{Orders: ago(55*m, 45*m, 35*m, 25*m, 5*m)}
	all := []Attempts{d}
	// Three must age out before fewer than 3 remain: the 35m-old one, at +25m.
	at, ok := Allowed(t0, d, all)
	if ok || !at.Equal(t0.Add(25*m)) {
		t.Fatalf("got %v %v", at, ok)
	}
	if _, ok := Allowed(at.Add(-time.Nanosecond), d, all); ok {
		t.Fatal("allowed a moment early")
	}
	if _, ok := Allowed(at, d, all); !ok {
		t.Fatal("not allowed at the computed instant")
	}
}

func TestFailedThenAllowed(t *testing.T) {
	a := Attempts{}.Failed(t0, 0, false)
	at, ok := Allowed(t0, a, []Attempts{a})
	if ok || !at.Equal(t0.Add(10*time.Minute)) {
		t.Fatalf("got %v %v", at, ok)
	}
	if _, ok := Allowed(at.Add(-time.Second), a, []Attempts{a}); ok {
		t.Fatal("allowed early")
	}
	if _, ok := Allowed(at, a, []Attempts{a}); !ok {
		t.Fatal("not allowed at now+10m")
	}
}

func TestRetryAfterKeptApart(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	a := Attempts{}.Failed(t0, 2*time.Hour, false)
	if !a.RetryAfter.Equal(t0.Add(2 * time.Hour)) {
		t.Fatalf("RetryAfter = %v", a.RetryAfter)
	}
	a = a.Succeeded()
	if !a.RetryAfter.Equal(t0.Add(2 * time.Hour)) {
		t.Fatal("clearing the backoff cleared the CA's Retry-After")
	}
	if at, ok := Allowed(t0.Add(time.Hour), a, []Attempts{a}); ok || !at.Equal(t0.Add(2*time.Hour)) {
		t.Fatalf("Allowed = %v %v, want the CA's Retry-After", at, ok)
	}
	if _, ok := Allowed(t0.Add(2*time.Hour), a, []Attempts{a}); !ok {
		t.Fatal("refused after the CA's Retry-After passed")
	}
	// A later failure without Retry-After never shortens it.
	b := a.Failed(t0.Add(time.Minute), 0, false)
	if !b.RetryAfter.Equal(t0.Add(2 * time.Hour)) {
		t.Fatal("RetryAfter shortened")
	}
}

func TestAttemptsBounded(t *testing.T) {
	a := Attempts{
		Orders:      []time.Time{t0.Add(-time.Hour), t0.Add(30 * time.Minute), t0.Add(48 * time.Hour)},
		RetryAfter:  t0.Add(30 * 24 * time.Hour),
		NextAttempt: t0.Add(365 * 24 * time.Hour),
	}
	got, changed := a.Bounded(t0)
	if !changed {
		t.Fatal("changed = false")
	}
	// The order two days ahead may be real: it still counts, from now.
	if len(got.Orders) != 3 || !got.Orders[1].Equal(t0.Add(30*time.Minute)) || !got.Orders[2].Equal(t0) {
		t.Errorf("orders = %v, want the one two days ahead moved to now", got.Orders)
	}
	if !got.RetryAfter.Equal(t0.Add(maxRetryAfter)) {
		t.Errorf("RetryAfter = %v, want clamped to %v", got.RetryAfter, t0.Add(maxRetryAfter))
	}
	if !got.NextAttempt.Equal(t0.Add(maxRetryAfter)) {
		t.Errorf("NextAttempt = %v, want clamped to %v", got.NextAttempt, t0.Add(maxRetryAfter))
	}
	if _, changed := got.Bounded(t0); changed {
		t.Error("a bounded record changed again")
	}
}

func TestFailedSaturates(t *testing.T) {
	a := Attempts{Failures: math.MaxInt32}.Failed(t0, 0, false)
	if a.Failures != math.MaxInt32 || !a.NextAttempt.Equal(t0.Add(Backoff(len(backoffSteps)))) {
		t.Fatalf("attempts = %+v, want the count held and the last backoff step", a)
	}
}

// A lost record waits an hour, as if the hourly ceiling were reached.
func TestLost(t *testing.T) {
	a := Lost(t0)
	if at, ok := Allowed(t0.Add(59*time.Minute), a, []Attempts{a}); ok || !at.Equal(t0.Add(time.Hour)) {
		t.Fatalf("allowed at %v (%v), want %v", at, ok, t0.Add(time.Hour))
	}
	if _, ok := Allowed(t0.Add(time.Hour), a, []Attempts{a}); !ok {
		t.Fatal("still refused after the hour")
	}
}
