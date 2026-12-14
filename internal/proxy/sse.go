package proxy

import (
	"bufio"
	"bytes"
	"errors"
	"io"
)

// SSE re-emission with explicit bounds (PLAN §24).
//
// Mellomting parses the SSE framing only far enough to bound each event
// and to observe response-ID events for Responses affinity (PLAN §21.2);
// every parsed event is re-emitted verbatim, so unknown events and fields
// pass through unchanged (PLAN §24). The parser buffers one event at a time.

const (
	// maxSSELine bounds a single SSE line (PLAN §24).
	maxSSELine = 256 * 1024
	// maxSSEEvent bounds the aggregated size of one event.
	maxSSEEvent = 1024 * 1024
)

var (
	errStreamPanic = errors.New("stream reader panicked")
	// ErrSSELineTooLarge: a single line exceeded maxSSELine.
	ErrSSELineTooLarge = errors.New("sse line too large")
	// ErrSSEEventTooLarge: an event exceeded maxSSEEvent.
	ErrSSEEventTooLarge = errors.New("sse event too large")
)

// sseParser reads one event at a time from an SSE stream.
type sseParser struct {
	br      *bufio.Reader
	event   []byte
	afterCR bool
}

func newSSEParser(r io.Reader) *sseParser {
	return &sseParser{br: bufio.NewReader(r)}
}

// nextEvent normalizes SSE line endings to LF and keeps the terminating
// blank line. Clean EOF flushes a final partial event. Other errors discard it.
// The returned slice belongs to the parser until the next call.
func (p *sseParser) nextEvent() (event []byte, err error) {
	defer func() {
		if recover() != nil {
			event, err = nil, errStreamPanic
		}
		// A large tool argument should not reserve its peak size for the rest
		// of the stream. Reuse the common small event buffers.
		if cap(event) <= p.br.Size() {
			p.event = event[:0]
		}
	}()
	event = p.event
	lineStart := 0
	for {
		_, err := p.br.Peek(1)
		if err != nil {
			if err != io.EOF || len(event) == 0 {
				return nil, err
			}
			if len(event) > lineStart && len(event)+2 > maxSSEEvent {
				return nil, ErrSSEEventTooLarge
			}
			return event, nil
		}

		// Inspect only bytes already available. Waiting for a full buffer would
		// delay the first event from a slowly generating backend.
		block, _ := p.br.Peek(p.br.Buffered())
		// A bare CR terminates the line immediately. Waiting for an
		// optional LF here would delay an event until the next write.
		if p.afterCR {
			p.afterCR = false
			if block[0] == '\n' {
				_, _ = p.br.Discard(1)
				continue
			}
		}
		n := bytes.IndexAny(block, "\r\n")
		if n < 0 {
			n = len(block)
		}
		if len(event)-lineStart+n > maxSSELine {
			return nil, ErrSSELineTooLarge
		}
		event = append(event, block[:n]...)
		if n == len(block) {
			_, _ = p.br.Discard(n)
			continue
		}
		p.afterCR = block[n] == '\r'
		_, _ = p.br.Discard(n + 1)

		if lineStart == len(event) {
			if len(event) == 0 {
				continue // ignore empty events
			}
			return append(event, '\n'), nil
		}
		// Reserve room for both the line ending and the final blank line.
		if len(event)+2 > maxSSEEvent {
			return nil, ErrSSEEventTooLarge
		}
		event = append(event, '\n')
		lineStart = len(event)
	}
}

// dataField extracts the data of an event (SSE semantics: multiple data
// lines joined with \n). A single data line borrows the event buffer.
func dataField(event []byte) []byte {
	event = bytes.TrimRight(event, "\n")
	if line, ok := bytes.CutPrefix(event, []byte("data:")); ok && bytes.IndexByte(line, '\n') < 0 {
		return bytes.TrimPrefix(line, []byte(" "))
	}
	var joined bytes.Buffer
	for line := range bytes.SplitSeq(event, []byte("\n")) {
		if data, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if joined.Len() > 0 {
				joined.WriteByte('\n')
			}
			joined.Write(bytes.TrimPrefix(data, []byte(" ")))
		}
	}
	return joined.Bytes()
}
