package connector

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mellomting/internal/routing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// What the edge sends is what the connector logs, and a routing error
// reaches the connector only as its sentinel's text.
func TestRefusalRoundTrip(t *testing.T) {
	ref := &refusal{Reason: reasonNoModels}
	ref.addModel("m1", routeRefusal(fmt.Errorf("lab/m1: %w", routing.ErrStaticModel)))
	ref.addModel("m2", routeRefusal(fmt.Errorf("owner k-secret: %w", routing.ErrModelOwned)))
	ref.addModel("m3", routeRefusal(fmt.Errorf("anything else from k-secret")))
	var got *refusal
	sendRefusal(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || r.URL.Path != refusedPath {
			t.Fatalf("%s %s", r.Method, r.URL.Path)
		}
		var err error
		if got, err = readRefusal(httptest.NewRecorder(), r); err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
	}), nil, ref)
	want := "no servable models: m1: model name is configured statically; m2: model name is served by another connector key; m3: not registered"
	if got == nil || got.String() != want {
		t.Fatalf("got %v\nwant %s", got, want)
	}
	if strings.Contains(got.String(), "k-secret") {
		t.Fatalf("wrapped error text reached the connector: %s", got)
	}
}

// The connector logs a refusal, so what it accepts is bounded and printable.
func TestReadRefusalBounds(t *testing.T) {
	read := func(body string) (*refusal, error) {
		r := httptest.NewRequest(http.MethodPost, refusedPath, strings.NewReader(body))
		return readRefusal(httptest.NewRecorder(), r)
	}
	var models []string
	for i := range maxRefusedModels + 5 {
		models = append(models, fmt.Sprintf(`{"model":"m%d","error":"e"}`, i))
	}
	ref, err := read(`{"reason":"bad\u001b[2J\nthing ` + strings.Repeat("x", 500) + `","models":[` + strings.Join(models, ",") + `]}`)
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(ref.Reason, "\x1b\n") || len(ref.Reason) > maxRefusalText || !strings.HasPrefix(ref.Reason, "bad[2Jthing x") {
		t.Fatalf("reason %q", ref.Reason)
	}
	if len(ref.Models) != maxRefusedModels {
		t.Fatalf("%d models kept", len(ref.Models))
	}
	if _, err := read(`{"reason":"` + strings.Repeat("x", maxRefusalBytes) + `"}`); err == nil {
		t.Fatal("an oversized refusal was accepted")
	}
	if _, err := read(`{"reason":"\u0007"}`); err == nil {
		t.Fatal("a refusal with no printable reason was accepted")
	}
}

// A connector that does not know the path, or does not answer, does not hold
// the edge's close up: it ignores the answer, and stops waiting when the
// connection closes.
func TestSendRefusalGivesUp(t *testing.T) {
	notFound := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("404 page not found"))}, nil
	})
	sendRefusal(notFound, nil, &refusal{Reason: reasonNoModels})

	hang := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	closed := make(chan struct{})
	time.AfterFunc(20*time.Millisecond, func() { close(closed) })
	start := time.Now()
	sendRefusal(hang, closed, &refusal{Reason: reasonNoModels})
	if d := time.Since(start); d > refuseTimeout/2 {
		t.Fatalf("waited %v after the connection closed", d)
	}
}
