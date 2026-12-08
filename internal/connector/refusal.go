package connector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"mellomting/internal/routing"
)

// When the edge drops an attachment it cannot use (nothing the key may
// register, or discovery failed), the connector would otherwise see only a
// closed connection, and its operator would have to read the edge's log
// to learn why. After the upgrade the edge is the HTTP/2 client, so it
// tells the connector with one request before closing: refusedPath, which
// the connector answers itself and never relays. The request is optional in
// both directions: an older connector answers 404, an older edge never sends
// it, and either way the connection just closes as before.
const refusedPath = "/v1/agent/refused" // a wire name; see AttachPath

// Bounds on a refusal: the connector logs it, so what an edge sends must not
// flood that log.
const (
	maxRefusalBytes  = 4096
	maxRefusedModels = 16
	maxRefusalText   = 160
	refuseTimeout    = 2 * time.Second
)

// refusal is why the edge dropped an attachment. Its texts are the edge's
// own fixed messages and the connector's own model ids; never another key's
// name or anything a client sent.
type refusal struct {
	Reason string         `json:"reason"`
	Models []refusedModel `json:"models,omitempty"`
}

type refusedModel struct {
	Model string `json:"model"`
	Error string `json:"error"`
}

// String is the refusal as one log value.
func (r *refusal) String() string {
	var b strings.Builder
	b.WriteString(r.Reason)
	for i, m := range r.Models {
		if i == 0 {
			b.WriteString(": ")
		} else {
			b.WriteString("; ")
		}
		b.WriteString(m.Model + ": " + m.Error)
	}
	return b.String()
}

// addModel records why one advertised model was not registered, up to
// the bound.
func (r *refusal) addModel(model, why string) {
	if len(r.Models) < maxRefusedModels {
		r.Models = append(r.Models, refusedModel{Model: model, Error: why})
	}
}

// routeRefusal is the text sent for a routing table refusal: the
// sentinel's own message, so nothing else an error wraps reaches the
// connector.
func routeRefusal(err error) string {
	for _, s := range []error{routing.ErrStaticModel, routing.ErrModelOwned} {
		if errors.Is(err, s) {
			return s.Error()
		}
	}
	return "not registered"
}

// sendRefusal tells the connector why the edge is dropping the attachment.
// It waits at most refuseTimeout, or until the connection closes, and
// ignores the answer: the caller closes the connection whatever happens.
func sendRefusal(rt http.RoundTripper, closed <-chan struct{}, r *refusal) {
	body, err := json.Marshal(r)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), refuseTimeout)
	defer cancel()
	go func() {
		select {
		case <-closed:
			cancel()
		case <-ctx.Done():
		}
	}()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://connector.invalid"+refusedPath, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := rt.RoundTrip(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
	_ = resp.Body.Close()
}

// readRefusal decodes a refusal on the connector, bounded and reduced to
// printable text, since the connector logs it.
func readRefusal(w http.ResponseWriter, req *http.Request) (*refusal, error) {
	var r refusal
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, maxRefusalBytes)).Decode(&r); err != nil {
		return nil, err
	}
	r.Reason = printable(r.Reason)
	if r.Reason == "" {
		return nil, errors.New("refusal without a reason")
	}
	r.Models = r.Models[:min(len(r.Models), maxRefusedModels)]
	for i := range r.Models {
		r.Models[i] = refusedModel{Model: printable(r.Models[i].Model), Error: printable(r.Models[i].Error)}
	}
	return &r, nil
}

// printable keeps the printable ASCII of s, up to maxRefusalText bytes.
func printable(s string) string {
	b := make([]byte, 0, min(len(s), maxRefusalText))
	for i := 0; i < len(s) && len(b) < maxRefusalText; i++ {
		if c := s[i]; c >= 0x20 && c < 0x7f {
			b = append(b, c)
		}
	}
	return string(b)
}
