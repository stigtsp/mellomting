package connector_test

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"mellomting/internal/auth"
	"mellomting/internal/config"
	"mellomting/internal/connector"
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

// watchRouted fails if model stops being routed within d.
func watchRouted(t *testing.T, e *edge, model string, d time.Duration) {
	t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if !e.router.Has(model) {
			t.Fatalf("%s lost its route while the replacement was refused", model)
		}
	}
}

// Draining the working attachment frees no slot at the edge's request
// limit, so a model change refused there waits.
func TestModelChangeWaitsForBusyEdge(t *testing.T) {
	shortTimings(t)
	e := newEdgeWith(t, config.Connectors{},
		map[string]auth.Key{"gpu": {Connector: "lab"}, "alice": {Models: []string{"lab/*"}}}, edgeOptions{maxInflight: 1})
	be := newSlowStreamer(t, 20, 100*time.Millisecond, "m1") // 2 s
	e.runConnector(t, "gpu", be.URL)
	waitFor(t, "m1", func() bool { return e.router.Has("lab/m1") })
	stream := startStream(t, e, "alice", "lab/m1")
	be.setModels("m1", "m2")
	watchRouted(t, e, "lab/m1", 1500*time.Millisecond)
	if !streamResult(t, stream) {
		t.Fatal("stream cut")
	}
	waitFor(t, "m2 once the edge has room", func() bool { return e.router.Has("lab/m2") })
}

// Nor where the refusal is for attachments that are draining already.
func TestModelChangeWaitsForDrains(t *testing.T) {
	shortTimings(t)
	e := newEdge(t, config.Connectors{MaxAttachments: 4, MaxAttachmentsPerKey: 1},
		map[string]auth.Key{"gpu": {Connector: "lab"}, "alice": {Models: []string{"lab/*"}}})
	be := newSlowStreamer(t, 35, 100*time.Millisecond, "m1") // 3.5 s
	e.runConnector(t, "gpu", be.URL)
	waitFor(t, "m1", func() bool { return e.router.Has("lab/m1") })
	first := startStream(t, e, "alice", "lab/m1")
	be.setModels("m1", "m2")
	waitFor(t, "m2", func() bool { return e.router.Has("lab/m1") && e.router.Has("lab/m2") })
	be.setModels("m1", "m2", "m3")
	watchRouted(t, e, "lab/m1", 1500*time.Millisecond)
	if !streamResult(t, first) {
		t.Fatal("stream cut")
	}
	waitFor(t, "m3 once the first attachment is gone", func() bool { return e.router.Has("lab/m3") })
}

// Stopping the connector while a replacement attachment is settling
// drains that one too: the edge routes to it already.
func TestStopDrainsSettlingAttachment(t *testing.T) {
	t.Cleanup(connector.SetTimingsForTest(500 * time.Millisecond)) // acceptSettle among them
	e := newEdge(t, config.Connectors{}, map[string]auth.Key{"gpu": {Connector: "lab"}, "alice": {Models: []string{"lab/*"}}})
	be := newSlowStreamer(t, 10, 100*time.Millisecond, "m1")
	stop := e.runConnector(t, "gpu", be.URL)
	waitFor(t, "m1", func() bool { return e.router.Has("lab/m1") })
	be.setModels("m1", "m2")
	waitFor(t, "m2", func() bool { return e.router.Has("lab/m2") })
	stream := startStream(t, e, "alice", "lab/m2")
	stop()
	if !streamResult(t, stream) {
		t.Fatal("a graceful stop cut a stream on the new attachment")
	}
}
