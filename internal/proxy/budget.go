package proxy

import (
	"sync"
	"sync/atomic"
)

// budget is a process-wide weighted byte budget for buffered inference
// requests (PLAN §12.1).
//
// A request that must be inspected (shallow parse + rewrite) peaks at
// well above its raw body size: decoding into a map[string]json.RawMessage
// and re-encoding costs ~13× the body for adversarial shapes (a body of
// many short keys), so a request of n body bytes reserves budgetWeight*n
// (T-X12). Requests that cannot acquire the budget quickly receive a
// bounded overload error instead of waiting (PLAN §12.1).
//
// Each key may also hold no more than its share. Without it, two keys
// at the default per-key concurrency could hold every reservation with
// max_body_bytes requests and leave every other key at 503.
type budget struct {
	total int64
	mu    sync.Mutex
	used  int64
	byKey map[string]int64 // only keys holding a reservation
}

// budgetWeight is the multiplier applied to a request body size when
// reserving the byte budget (T-X12). The measured decode+re-encode peak
// is ~13× body for many-short-key shapes; 16 is a conservative power of
// two that keeps the aggregate bound (MaxBufferedRequestBytes ×
// MaxInflightRequests) meaningful.
const budgetWeight = 16

func newBudget(total int64) *budget {
	return &budget{total: total, byKey: map[string]int64{}}
}

// Acquire reserves weight (budgetWeight * bodyBytes) for key, or reports
// overload when the budget or the key's share of it cannot take it.
// share <= 0 or >= total leaves the key bounded by the budget alone.
func (b *budget) Acquire(key string, share, bodyBytes int64) bool {
	if bodyBytes > b.total/budgetWeight {
		return false
	}
	weight := bodyBytes * budgetWeight
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.used+weight > b.total {
		return false
	}
	if share > 0 && share < b.total && b.byKey[key]+weight > share {
		return false
	}
	b.used += weight
	b.byKey[key] += weight
	return true
}

// Release returns part or all of key's reservation.
func (b *budget) Release(key string, bodyBytes int64) {
	weight := bodyBytes * budgetWeight
	b.mu.Lock()
	defer b.mu.Unlock()
	b.used -= weight
	if b.byKey[key] -= weight; b.byKey[key] <= 0 {
		delete(b.byKey, key)
	}
}

// keyShare is the part of a total budget one key may hold: the fraction
// of the in-flight slots its concurrency limit lets it occupy. A key
// allowed as many requests as the server admits, or an unbounded one,
// gets the whole budget. The share is never less than one maxBody
// request: below that, a low-concurrency key could send no large or
// chunked body even to an idle server.
func keyShare(total, maxBody int64, keyConcurrency, maxInflight int) int64 {
	if keyConcurrency <= 0 || maxInflight <= 0 || keyConcurrency >= maxInflight {
		return 0
	}
	return max(total/int64(maxInflight)*int64(keyConcurrency), maxBody*budgetWeight)
}

// A reservation starts with one dispatch owner. Each outgoing body, including
// a transport rewind, holds another reference until its asynchronous Close.
type bodyReservation struct {
	refs   atomic.Int64
	owner  sync.Once
	budget *budget
	key    string
	bytes  int64
}

func (b *budget) reservation(key string) *bodyReservation {
	r := &bodyReservation{budget: b, key: key}
	r.refs.Store(1)
	return r
}

func (r *bodyReservation) retain() func() {
	r.refs.Add(1)
	return r.drop
}

func (r *bodyReservation) drop() {
	if r.refs.Add(-1) == 0 && r.bytes > 0 {
		r.budget.Release(r.key, r.bytes)
	}
}

func (r *bodyReservation) finish() { r.owner.Do(r.drop) }
