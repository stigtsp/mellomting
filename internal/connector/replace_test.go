package connector_test

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"mellomting/internal/auth"
	"mellomting/internal/config"
)

// A request queued on an attachment that begins draining moves to its
// replacement at once, rather than waiting out a stream that will not
// free a slot it could use.
func TestQueuedRequestLeavesDrainingAttachment(t *testing.T) {
	t.Run("replaced while attached", func(t *testing.T) { testQueuedRequestMoves(t, config.Connectors{MaxConcurrency: 1}) })
	// At the cap the replacement attaches only after the first one drains.
	t.Run("replaced at the cap", func(t *testing.T) {
		testQueuedRequestMoves(t, config.Connectors{MaxConcurrency: 1, MaxAttachments: 4, MaxAttachmentsPerKey: 1})
	})
}

func testQueuedRequestMoves(t *testing.T, limits config.Connectors) {
	shortTimings(t)
	e := newEdgeWith(t, limits,
		map[string]auth.Key{"gpu": {Connector: "lab"}, "alice": {Models: []string{"lab/*"}}},
		edgeOptions{extraYAML: "  queue_timeout: 30s"})
	be := newSlowStreamer(t, 35, 100*time.Millisecond, "m1") // 3.5 s
	e.runConnector(t, "gpu", be.URL)
	waitFor(t, "m1", func() bool { return e.router.Has("lab/m1") })
	first := startStream(t, e, "alice", "lab/m1")

	req, _ := http.NewRequest("POST", e.url.String()+"/v1/chat/completions", strings.NewReader(chat("lab/m1", true)))
	req.Header.Set("Authorization", "Bearer "+e.keys["alice"])
	req.Header.Set("Content-Type", "application/json")
	status := make(chan int, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			status <- 0
			return
		}
		status <- resp.StatusCode // headers: it was admitted
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}()
	waitFor(t, "the second request to queue", func() bool {
		s := e.registry.Snapshot()
		return len(s) == 1 && s[0].Queued == 1
	})
	be.setModels("m1", "m2")
	select {
	case got := <-status:
		if got != http.StatusOK {
			t.Fatalf("queued request: status %d", got)
		}
	case <-first:
		t.Fatal("the queued request waited for the draining attachment's stream")
	case <-time.After(20 * time.Second):
		t.Fatal("the queued request never got an answer")
	}
	if !streamResult(t, first) {
		t.Fatal("the stream on the draining attachment was cut")
	}
}
