package proxy

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

var benchChatBody = []byte(`{"model":"qwen-coder","messages":[{"role":"user","content":"summarize the meeting"}],"stream":true,"max_tokens":512,"temperature":0.7}`)

// BenchmarkShallowParseAndRewrite measures the per-request request JSON
// rewrite: the shallow parse plus the model rewrite before forwarding
// (PLAN §87).
func BenchmarkShallowParseAndRewrite(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		fields, _, _, err := shallowParse(benchChatBody)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := encodeOutbound(fields, "Up/qwen-coder"); err != nil {
			b.Fatal(err)
		}
	}
}

var benchSSEStream = func() []byte {
	var sb strings.Builder
	for range 100 {
		sb.WriteString("data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"token stream \"}}]}\n\n")
	}
	return []byte(sb.String())
}()

// BenchmarkSSEParse measures the SSE parse step of streaming a response
// (PLAN §87): event boundary detection and framing for a 100-event
// stream.
func BenchmarkSSEParse(b *testing.B) {
	src := benchSSEStream
	b.ReportAllocs()
	for b.Loop() {
		p := newSSEParser(bytes.NewReader(src))
		for {
			_, err := p.nextEvent()
			if err == io.EOF {
				break
			}
			if err != nil {
				b.Fatal(err)
			}
		}
	}
}

// BenchmarkAffinityPutEmpty is the baseline: Put into an affinity table
// that never evicts (FIX-16 comparison point).
func BenchmarkAffinityPutEmpty(b *testing.B) {
	a := newAffinity(time.Hour, 1<<30)
	keys := make([]string, 1024)
	for i := range keys {
		keys[i] = fmt.Sprintf("resp_%d", i)
	}
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		a.Put("K", keys[i%len(keys)], "b1", "gen-1")
	}
}

// BenchmarkAffinityPutFull measures Put on a full affinity table at the
// MaxAffinityEntries bound (FIX-16): eviction must be bounded work rather
// than two full-table scans per Put (the review measured a 1712× cliff
// against the empty case).
func BenchmarkAffinityPutFull(b *testing.B) {
	a := newAffinity(time.Hour, 10000)
	keys := make([]string, 10000)
	for i := range keys {
		keys[i] = fmt.Sprintf("resp_%d", i)
	}
	for i := range 10000 {
		a.Put("K", keys[i], "b1", "gen-1")
	}
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		a.Put("K", keys[i%len(keys)], "b1", "gen-1")
	}
}

func BenchmarkSSELargeEvent(b *testing.B) {
	for _, size := range []int{4096, maxSSELine} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			src := []byte("data: " + strings.Repeat("x", size-len("data: ")) + "\n\n")
			b.SetBytes(int64(len(src)))
			b.ReportAllocs()
			for b.Loop() {
				event, err := newSSEParser(bytes.NewReader(src)).nextEvent()
				if err != nil || len(event) != len(src) {
					b.Fatalf("read %d bytes: %v", len(event), err)
				}
			}
		})
	}
}
