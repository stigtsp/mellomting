package topview

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"mellomting/internal/topview/term"
)

// attn is one thing holding traffic back or going wrong. score orders
// them: losing accounting records first, then a server out of rotation;
// below those, a request queued weighs as two refused or failed per
// minute: a queue is a whole server's backlog, a refusal one client.
type attn struct {
	score float64
	text  string
	st    term.Style
	id    string // kind:id of the item whose detail it opens, or what it is about
}

// attention lists what an operator should look at, worst first.
func attention(m *Model) []attn {
	var out []attn
	add := func(score float64, st term.Style, id, format string, args ...any) {
		out = append(out, attn{score: score, text: fmt.Sprintf(format, args...), st: st, id: id})
	}
	if d := m.St.Global.Accounting.Dropped; d > 0 {
		add(1e7, bad, "accounting", "accounting dropped %d records since start: the disk did not keep up", d)
	}
	now := m.now()
	gpuSaid := map[string]bool{}
	for _, s := range servers(m) {
		sn := m.serverT(s.name)
		// A host's GPUs once, under its server or, running several,
		// its own name. ECC errors rank just below a server out of
		// rotation; held clocks above an engine queue of 25: the
		// queue is often the throttle's doing.
		if t, st := m.gpuTrouble(s.name); t != "" {
			who, key := sn, s.name
			if h := m.hostOf(&s); h != nil && len(h.servers) > 1 {
				who, key = m.hostT(h.label), h.id
			}
			if !gpuSaid[key] {
				gpuSaid[key] = true
				score := 50.0
				if st == bad {
					score = 5e5
				}
				add(score, st, "backend:"+s.name, "%s: %s", who, t)
			}
		}
		if d, model := cooldown(s, now); d > 0 {
			add(1e6+d.Seconds(), bad, "backend:"+s.name, "%s: %s in cooldown, not routed there for %s more", sn, m.modelT(model), elapsed(d))
		}
		if s.queued > 0 {
			if s.queueMax > 0 {
				add(2*float64(s.queued), warn, "backend:"+s.name, "%s edge queue %d/%d: max_concurrency %d reached", sn, s.queued, s.queueMax, s.max)
			} else {
				add(2*float64(s.queued), warn, "backend:"+s.name, "%s: %d queued at the edge, max_concurrency %d reached", sn, s.queued, s.max)
			}
		}
		if r := s.metrics; r != nil && r.HasQueue && r.Waiting > 0 {
			add(2*r.Waiting, warn, "backend:"+s.name, "%s %s queueing %.0f (%.0f running, KV %.0f%%)",
				sn, engineName(r.Engine), r.Waiting, r.Running, r.KVPercent)
		}
		h := m.get("server", s.name)
		if n := m.perMin(h, failed); n > 0 {
			// The class is from the whole window: buckets count
			// failures by status, not by class.
			class, _ := dominant(h.errors)
			add(n, bad, "backend:"+s.name, "%s failed %s/min (5m: mostly %s)", sn, num(n), class)
		}
	}
	for _, k := range keyRows(m) {
		h := m.get("key", k.id)
		n := m.perMin(h, refused)
		if n <= 0 {
			continue
		}
		reason, _ := m.refusalReason(h, 60)
		limit := limitName(reason)
		if ki := m.keyInfo(k.id); ki != nil {
			switch reason {
			case "key_concurrency":
				limit = fmt.Sprintf("%s (%d)", limit, ki.ConcurrentRequests)
			case "key_rate":
				limit = fmt.Sprintf("%s (%s)", limit, num(ki.RequestsPerSecond))
			}
		}
		add(n, bad, "key:"+k.id, "%s refused %s/min by %s", m.nameT(k.name), num(n), limit)
	}
	// Refusals no key is to blame for: the daemon-wide limits and
	// unauthenticated requests.
	if counts := m.globalRefusals(60); len(counts) > 0 {
		for reason, n := range counts {
			switch reason {
			case "global_inflight", "global_rate", "source_rate":
				add(n, bad, "global:"+reason, "%s refused %s/min", limitName(reason), num(n))
			case "auth":
				add(n/10, dim, "auth", "%s/min refused with a bad or missing key", num(n))
			}
		}
	}
	for i := range m.St.Keys {
		k := &m.St.Keys[i]
		for _, q := range []struct {
			name                string
			used, limit, resets int64
		}{{"tokens_per_hour", k.HourUsed, k.TokensPerHour, k.HourResetsMillis}, {"tokens_per_day", k.DayUsed, k.TokensPerDay, k.DayResetsMillis}} {
			if q.limit <= 0 || float64(q.used) < 0.9*float64(q.limit) {
				continue
			}
			l := fmt.Sprintf("%s at %.0f%% of %s", m.nameT(k.Name), 100*float64(q.used)/float64(q.limit), q.name)
			if q.resets > 0 {
				l += ", resets " + time.UnixMilli(q.resets).In(m.Loc).Format("15:04")
			}
			add(50, warn, "key:"+k.ID, "%s", l)
		}
	}
	// The log's errors and warnings of the last five minutes; auth
	// rejections are left out, as the line above covers them. Enter on
	// one opens the log at that level.
	errs, warns, lastErr, lastWarn := m.logProblems(5 * time.Minute)
	if errs > 0 {
		add(100+float64(errs), bad, "logs:error", "log: %d errors in 5m, latest %q", errs, lastErr)
	}
	if warns > 0 {
		add(float64(warns)/2, warn, "logs:warn", "log: %d warnings in 5m, latest %q", warns, lastWarn)
	}
	slices.SortStableFunc(out, func(a, b attn) int {
		if c := cmp.Compare(b.score, a.score); c != 0 {
			return c
		}
		return strings.Compare(a.text, b.text)
	})
	if len(out) == 0 {
		return []attn{{text: "nothing held back", st: good}}
	}
	return out
}

// globalRefusals counts refusals by reason over the last n seconds.
func (m *Model) globalRefusals(n int) map[string]float64 {
	order := m.St.Stats.RefusalOrder
	out := map[string]float64{}
	for i := range n {
		b := m.global.at(m.seq - int64(i))
		if b == nil || b.Refusals == nil {
			continue
		}
		for j, c := range b.Refusals {
			if c > 0 && j < len(order) {
				out[string(order[j])] += float64(c)
			}
		}
	}
	return out
}

// target is the row whose detail an Attention line opens: its key or
// server, or the line itself when it names none.
func (f *frame) target(r row) row {
	if r.kind != "attn" {
		return r
	}
	kind, id, _ := strings.Cut(r.ref, ":")
	switch kind {
	case "key":
		name := keyName(f.m, id)
		return row{id: r.ref, kind: kind, name: name, shown: f.m.nameT(name)}
	case "backend":
		return row{id: r.ref, kind: kind, name: id, shown: f.m.serverT(id)}
	}
	return r
}

// attnDetail explains an Attention line that names no key or server.
func attnDetail(r row) []line {
	out := []line{{{r.name, r.st}}}
	why := ""
	switch kind, _, _ := strings.Cut(r.ref, ":"); kind {
	case "accounting":
		why = "the accounting writer's queue was full, so records were dropped; usage history and token quotas undercount them. See accounting in OPERATIONS."
	case "global":
		why = "a daemon-wide limit in the server section refused these, whichever key sent them."
	case "auth":
		why = "requests with a bad, disabled, expired or missing key; check the client's configuration."
	}
	if why != "" {
		out = append(out, plain("%s", why))
	}
	return out
}
