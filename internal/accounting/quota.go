package accounting

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"sync"
	"time"
)

// Quota holds per-key fixed UTC token windows (PLAN §39-40). State is
// updated synchronously at settlement, independently of the JSONL writer,
// so an accounting-disk stall never disables live quota enforcement
// (PLAN §42).
type Quota struct {
	mu     sync.Mutex
	states map[string]*keyQuota
	clock  func() time.Time
}

// keyQuota is one key's current-hour and current-day token totals.
type keyQuota struct {
	hourKey int64 // UTC hour window start (unix)
	hour    int64 // tokens settled in the current hour
	dayKey  int64 // UTC day window start (unix)
	day     int64 // tokens settled in the current day
}

// NewQuota builds an empty quota tracker using the real clock.
func NewQuota() *Quota { return &Quota{} }

// WindowLimit exposes the token window limits configured on a key.
type WindowLimit struct {
	TokensPerHour int64
	TokensPerDay  int64
}

// satAdd adds two token counts without wrapping: the result saturates at
// MaxInt64 so overflow can never make a quota counter negative or defeat
// a comparison (PLAN §39). A negative addend is corrupt input (e.g. a
// JSONL line written by a pre-fix binary, FIX-07/N4); it is added as-is
// but the result is floored at 0 — never wrapped to MaxInt64 by the
// `a > math.MaxInt64-b` guard, which overflows when b is negative.
func satAdd(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	s := a + b
	if s < 0 {
		return 0
	}
	return s
}

// Admit checks the settled usage against the key's configured windows,
// optionally reserving extra output capacity. It returns false plus a
// machine-readable reason ("tokens_per_hour" or "tokens_per_day") when
// the key is clearly over quota (PLAN §39). A limit of 0 means unlimited.
//
// The reservation is a lookahead, not a hold: nothing is recorded until
// Settle, so N requests admitted concurrently all measure the same
// settled total and can collectively settle up to N x reservation past
// the limit before the next admission sees it. The per-key
// concurrent_requests limit is what bounds N. This is why the contract
// is "clearly over quota" rather than a precise gate — holding
// reservations would need a release on every request exit path, which is
// the failure mode the single deferred settle exists to avoid.
// The reservation comparison is written to avoid overflow: settled +
// reservation > limit is checked as reservation > limit || settled >
// limit - reservation.
func (q *Quota) Admit(keyID string, limits WindowLimit, reservation int64, now time.Time) (ok bool, reason string) {
	if limits.TokensPerHour <= 0 && limits.TokensPerDay <= 0 {
		return true, ""
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	st := q.stateFor(keyID, now)
	if limits.TokensPerHour > 0 && (reservation > limits.TokensPerHour || st.hour > limits.TokensPerHour-reservation) {
		return false, "tokens_per_hour"
	}
	if limits.TokensPerDay > 0 && (reservation > limits.TokensPerDay || st.day > limits.TokensPerDay-reservation) {
		return false, "tokens_per_day"
	}
	return true, ""
}

// Settle adds the settled usage to the key's current windows (PLAN §39).
// Addition saturates so a single bogus value (or many large ones) cannot
// wrap a window counter negative and void the quota.
func (q *Quota) Settle(keyID string, tokens int64, now time.Time) {
	if tokens <= 0 {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	st := q.stateFor(keyID, now)
	st.hour = satAdd(st.hour, tokens)
	st.day = satAdd(st.day, tokens)
}

// Usage reports a key's settled tokens in the current UTC hour and day,
// and when each window resets. It creates no state.
func (q *Quota) Usage(keyID string, now time.Time) (hour, day int64, hourResets, dayResets time.Time) {
	hourResets = now.UTC().Truncate(time.Hour).Add(time.Hour)
	y, m, d := now.UTC().Date()
	dayResets = time.Date(y, m, d+1, 0, 0, 0, 0, time.UTC)
	if q == nil {
		return 0, 0, hourResets, dayResets
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	st, ok := q.states[keyID]
	if !ok {
		return 0, 0, hourResets, dayResets
	}
	at := st.at(now)
	// A window just ahead of now (see at) is the one that is enforced.
	return at.hour, at.day, time.Unix(at.hourKey, 0).UTC().Add(time.Hour), time.Unix(at.dayKey, 0).UTC().AddDate(0, 0, 1)
}

// stateFor returns (creating if needed) the key's quota state, moved to
// the windows that hold now.
func (q *Quota) stateFor(keyID string, now time.Time) *keyQuota {
	if q.states == nil {
		q.states = map[string]*keyQuota{}
	}
	st, ok := q.states[keyID]
	if !ok {
		st = &keyQuota{hourKey: hourKey(now), dayKey: dayKey(now)}
		q.states[keyID] = st
		return st
	}
	*st = st.at(now)
	return st
}

// at is the state as now sees it.
//
// Windows normally only advance. Comparing with != would also roll on an
// EARLIER timestamp, zeroing the counter and handing out a fresh
// quota — and that needs no clock change to happen: Admit and Settle
// each sample time.Now() at the call site and then contend for the
// lock, so a goroutine that sampled just before an hour boundary can
// take the lock after one that sampled just after it. A late or
// backwards-stamped settle lands in the current window, which
// over-counts slightly: the fail-closed direction.
//
// A window further ahead than the next one comes from a clock that ran
// ahead and was set back. It moves back to now with its count, so the key
// waits for the end of this window rather than for the clock to reach that
// one again. A clock that was right and is set back for a while looks
// the same, and there the count is forgotten once it is corrected.
func (st keyQuota) at(now time.Time) keyQuota {
	st.hour, st.hourKey = moveWindow(st.hour, st.hourKey, hourKey(now), 3600)
	st.day, st.dayKey = moveWindow(st.day, st.dayKey, dayKey(now), 86400)
	return st
}

func moveWindow(tokens, key, now, period int64) (int64, int64) {
	switch {
	case now > key:
		return 0, now
	case key > now+period:
		return tokens, now
	}
	return tokens, key
}

// now returns the injected clock time, defaulting to the real time.
func (q *Quota) now() time.Time {
	if q.clock != nil {
		return q.clock()
	}
	return time.Now()
}

// Replay reads the current log and its numbered rotations newest first.
// The budget counts decompressed bytes across all files. Plain files can
// be read from the tail, gzip streams must be read from the beginning.
func (q *Quota) Replay(path string, maxBytes int64) error {
	if maxBytes <= 0 {
		maxBytes = math.MaxInt64
	}
	now := q.now()
	var boundary Record
	// Bound empty rotations too, as in usagehist.
	for i := 0; i <= 64 && maxBytes > 0; i++ {
		name := path
		if i > 0 {
			name = fmt.Sprintf("%s.%d", path, i)
		}
		f, err := os.Open(name)
		compressed := i > 0 && os.IsNotExist(err)
		if compressed {
			f, err = os.Open(name + ".gz")
		}
		if os.IsNotExist(err) {
			if i == 0 {
				continue
			}
			break
		}
		if err != nil {
			return err
		}
		n, newest, err := q.replayFile(f, compressed, maxBytes, now, &boundary)
		_ = f.Close()
		if err != nil {
			return fmt.Errorf("replay %s: %w", f.Name(), err)
		}
		maxBytes -= n
		if !newest.IsZero() && dayKey(newest) < dayKey(now) {
			break
		}
	}
	return nil
}

func (q *Quota) replayFile(f *os.File, compressed bool, budget int64, now time.Time, boundary *Record) (int64, time.Time, error) {
	var newest time.Time
	var src io.Reader = f
	var fragment bool
	if compressed {
		z, err := gzip.NewReader(f)
		if err != nil {
			return 0, newest, err
		}
		defer z.Close()
		src = z
	} else {
		st, err := f.Stat()
		if err != nil {
			return 0, newest, err
		}
		if start := st.Size() - budget; start > 0 {
			// Keep a complete first record when the cut falls on a newline.
			var prev [1]byte
			if _, err := f.ReadAt(prev[:], start-1); err != nil {
				return 0, newest, err
			}
			fragment = prev[0] != '\n'
			src = io.NewSectionReader(f, start, budget)
		}
	}
	r := &io.LimitedReader{R: src, N: budget}
	br := bufio.NewReaderSize(r, maxAccountingLine)
	if fragment {
		for {
			_, err := br.ReadSlice('\n')
			if err == bufio.ErrBufferFull {
				continue
			}
			if err != nil && err != io.EOF {
				return 0, newest, err
			}
			break
		}
	}
	// During copytruncate the old file may end with records already
	// present at the start of the newer one. Keep one boundary record
	// instead of a set that grows with the number of requests.
	newer := *boundary
	first, overlap := true, false
	err := scanBounded(br, func(line []byte) {
		if overlap {
			return
		}
		var rec Record
		if json.Unmarshal(line, &rec) != nil || rec.Time.IsZero() {
			return
		}
		if first {
			*boundary = rec
			first = false
		}
		if rec.RequestID != "" && rec == newer {
			overlap = true
			return
		}
		if rec.Time.After(newest) {
			newest = rec.Time
		}
		q.replayRecord(rec, now)
	})
	return budget - r.N, newest, err
}

// maxAccountingLine caps the length of a single JSONL line read during
// startup replay (Quota.replayFile) and usage reporting (ReportFile), so
// a corrupt or adversarial accounting file can never force an unbounded
// allocation on a startup path (PLAN §22; defence-in-depth, FIX-28).
// Genuine records are far smaller; the cap is generous headroom.
const maxAccountingLine = 1 << 20

// scanBounded iterates br line by line with a hard per-line cap of
// maxAccountingLine bytes, invoking fn for every line that fits.
// Over-long lines are discarded in bounded chunks and skipped, never
// buffered without bound. A non-EOF I/O error is returned.
func scanBounded(br *bufio.Reader, fn func(line []byte)) error {
	for {
		chunk, err := br.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			for err == bufio.ErrBufferFull {
				_, err = br.ReadSlice('\n')
			}
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			continue
		}
		if len(chunk) > 0 {
			if chunk[len(chunk)-1] == '\n' {
				chunk = chunk[:len(chunk)-1]
			}
			fn(chunk)
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

// Restore the charge, including estimates for unknown usage. Legacy
// records only carry total_tokens.
func (q *Quota) replayRecord(r Record, now time.Time) {
	if dayKey(r.Time) != dayKey(now) {
		return
	}
	tokens := r.ChargedTokens
	if tokens == 0 {
		tokens = r.TotalTokens
	}
	if r.KeyID == "" || tokens <= 0 {
		return
	}
	q.mu.Lock()
	st := q.stateFor(r.KeyID, now)
	// A record from an earlier window does not count toward this one.
	if hourKey(r.Time) == st.hourKey {
		st.hour = satAdd(st.hour, tokens)
	}
	st.day = satAdd(st.day, tokens)
	q.mu.Unlock()
}
