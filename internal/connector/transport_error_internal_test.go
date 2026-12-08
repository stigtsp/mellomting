package connector

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"testing"
)

// goAwayConnector waits for the edge's first request, then sends a GOAWAY
// that leaves it in flight, with the given debug bytes, and hangs up:
// the transport fails that request with an error quoting the debug data.
func goAwayConnector(t *testing.T, debug []byte) *trackedConn {
	t.Helper()
	edge, connector := net.Pipe()
	t.Cleanup(func() { _ = edge.Close(); _ = connector.Close() })
	go func() {
		defer connector.Close()
		go func() { _, _ = connector.Write(frame(0x4, 0)) }()               // empty SETTINGS
		if _, err := io.ReadFull(connector, make([]byte, 24)); err != nil { // preface
			return
		}
		hdr := make([]byte, 9)
		for {
			if _, err := io.ReadFull(connector, hdr); err != nil {
				return
			}
			n := int(hdr[0])<<16 | int(hdr[1])<<8 | int(hdr[2])
			if _, err := io.ReadFull(connector, make([]byte, n)); err != nil {
				return
			}
			if hdr[3] == 0x1 { // HEADERS: the request
				break
			}
		}
		go func() { _, _ = io.Copy(io.Discard, connector) }()
		payload := make([]byte, 8, 8+len(debug))
		binary.BigEndian.PutUint32(payload, 1)       // last stream: the request
		binary.BigEndian.PutUint32(payload[4:], 0x1) // PROTOCOL_ERROR
		payload = append(payload, debug...)
		h := []byte{byte(len(payload) >> 16), byte(len(payload) >> 8), byte(len(payload)), 0x7, 0, 0, 0, 0, 0}
		_, _ = connector.Write(append(h, payload...))
	}()
	return newTrackedConn(edge, nil)
}

// What a connector puts in a GOAWAY reaches neither the edge's log nor the
// refusal it echoes: discover's error is the edge's own words.
func TestDiscoverGoAwayDebugNotQuoted(t *testing.T) {
	for _, size := range []int{8 << 10, 1<<20 - 64} {
		debug := bytes.Repeat([]byte("connector-debug-"), size/12)
		tr := newEdgeTransport(goAwayConnector(t, debug), func() {}, nil)
		_, err := discover(tr, 10, nil)
		if err == nil {
			t.Fatalf("debug %d: discover succeeded", size)
		}
		if msg := err.Error(); strings.Contains(msg, "connector-debug") || len(msg) > 128 {
			t.Fatalf("debug %d: error quotes the connector (%d bytes): %.200s", size, len(msg), msg)
		}
	}
}

func TestTransportErrorKeepsGoAwayCode(t *testing.T) {
	err := transportError("GET /v1/models", errString(`http2: server sent GOAWAY and closed the connection; LastStreamID=0, ErrCode=PROTOCOL_ERROR, debug="x"`))
	if got, want := err.Error(), "GET /v1/models: connector sent GOAWAY (PROTOCOL_ERROR)"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	err = transportError("GET /v1/models", errString(`http2: server sent GOAWAY; ErrCode=evil"stuff, debug="x"`))
	if got, want := err.Error(), "GET /v1/models: connector sent GOAWAY (unknown)"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

type errString string

func (e errString) Error() string { return string(e) }

// A frame larger than the protocol minimum is a connection error, so a
// GOAWAY cannot carry a megabyte of debug data into the edge's memory.
func TestEdgeTransportFrameSize(t *testing.T) {
	tr := newEdgeTransport(newTrackedConn(nil, nil), func() {}, nil)
	if got := tr.HTTP2.MaxReadFrameSize; got != 16<<10 {
		t.Fatalf("MaxReadFrameSize = %d, want %d", got, 16<<10)
	}
}
