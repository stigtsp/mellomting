package sim

import (
	"cmp"
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"time"

	"mellomting/internal/adminapi"
	"mellomting/internal/inflight"
)

// Stream feeds the interactive viewer the same full and request-only frames
// as the admin socket. Request identities survive the one-second history tick.
func (s *Sim) Stream(ctx context.Context, since, logsAfter int64, emit func(adminapi.Stats)) error {
	first, err := s.Stats(ctx, since, logsAfter)
	if err != nil {
		return err
	}
	start := time.UnixMilli(first.NowMillis)
	if s.clock != nil {
		start = s.clock()
	}
	flow := traffic{requests: first.Requests, recent: first.Recent,
		rng: rand.New(rand.NewPCG(s.seed, uint64(start.UnixNano()))), now: start}
	wallStart := time.Now()
	send := func(st adminapi.Stats) {
		st.NowMillis = flow.now.UnixMilli()
		st.Requests = slices.Clone(flow.requests)
		slices.SortStableFunc(st.Requests, func(a, b inflight.Record) int { return cmp.Compare(b.AgeMillis, a.AgeMillis) })
		st.Recent = slices.Clone(flow.recent)
		st.Global.Inflight = len(st.Requests)
		if !st.LiveOnly {
			since = st.Stats.Seq
			if n := len(st.Logs); n > 0 {
				logsAfter = int64(st.Logs[n-1].Seq)
			}
		}
		emit(st)
	}
	send(first)
	nextHistory := start.Truncate(time.Second).Add(time.Second)
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		now := start.Add(time.Since(wallStart))
		changed := flow.advance(now)
		if !now.Before(nextHistory) {
			send(s.snapshotAt(now, since, logsAfter))
			nextHistory = now.Truncate(time.Second).Add(time.Second)
		} else if changed {
			send(adminapi.Stats{LiveOnly: true})
		}
	}
	return ctx.Err()
}

type traffic struct {
	requests []inflight.Record
	recent   []inflight.Finished
	rng      *rand.Rand
	now      time.Time
	model    string
	burst    int
	serial   uint64
}

// Each burst visits a few requests on one model. Requests on other models
// age without advancing; the viewer lights its indicators from those deltas.
func (f *traffic) advance(now time.Time) bool {
	elapsed := now.Sub(f.now).Milliseconds()
	f.now = now
	for i := range f.requests {
		f.requests[i].AgeMillis += elapsed
		f.requests[i].PhaseMillis += elapsed
	}
	if f.burst == 0 {
		if f.rng.IntN(4) == 0 {
			return false
		}
		f.model = f.requests[f.rng.IntN(len(f.requests))].Model
		f.burst = 1 + f.rng.IntN(5)
	}
	f.burst--
	var candidates []int
	for i, r := range f.requests {
		if r.Model == f.model {
			candidates = append(candidates, i)
		}
	}
	count := 1 + f.rng.IntN(min(3, len(candidates)))
	for i := range count {
		j := i + f.rng.IntN(len(candidates)-i)
		candidates[i], candidates[j] = candidates[j], candidates[i]
		r := &f.requests[candidates[i]]
		switch r.Phase {
		case inflight.PhaseReading:
			r.Phase = inflight.PhaseQueued
		case inflight.PhaseQueued:
			r.Phase = inflight.PhaseWaiting
		case inflight.PhaseWaiting:
			r.Phase = inflight.PhaseStreaming
			if r.Model == "embed-small" {
				r.Phase = inflight.PhaseSending
			}
			r.TTFBMillis = r.AgeMillis
			r.BytesOut += int64(8 + f.rng.IntN(96))
		case inflight.PhaseStreaming:
			r.BytesOut += int64(16 + f.rng.IntN(320))
			if f.rng.IntN(9) != 0 {
				continue
			}
			r.Phase = inflight.PhaseSending
		case inflight.PhaseSending:
			done := inflight.Finished{RequestID: r.RequestID, KeyID: r.KeyID, KeyName: r.KeyName, Model: r.Model,
				Server: r.Backend, Endpoint: r.Endpoint, Status: 200, ErrorClass: "ok", UserAgent: r.UserAgent,
				DurationMillis: r.AgeMillis, TTFBMillis: r.TTFBMillis, BytesOut: r.BytesOut, FinishedMillis: now.UnixMilli(),
				TokensIn: r.BytesIn / 4, TokensOut: r.BytesOut / 4}
			if r.Model == "embed-small" {
				done.TokensOut = 0
			}
			if len(f.recent) < inflight.RecentCap {
				f.recent = append(f.recent, inflight.Finished{})
			}
			copy(f.recent[1:], f.recent)
			f.recent[0] = done
			f.serial++
			r.RequestID = fmt.Sprintf("sim-%x-%x", now.UnixMilli(), f.serial)
			r.Phase = inflight.PhaseReading
			r.BytesIn = int64(512 + f.rng.IntN(8192))
			r.AgeMillis, r.TTFBMillis, r.BytesOut, r.Tokens = 0, 0, 0, 0
		}
		r.PhaseMillis = 0
	}
	return true
}
