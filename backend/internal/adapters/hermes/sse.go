package hermes

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// DefaultMaxSSEEventBytes caps the maximum accumulated byte length of a single SSE event
// (8 MiB) to bound memory usage on the 8 GB baseline while supporting large tool outputs.
const DefaultMaxSSEEventBytes = 8 << 20

// SSEEvent represents one decoded Server-Sent Event frame.
type SSEEvent struct {
	Event string
	Data  string
	ID    string
	Retry int // milliseconds, 0 if unset
}

// SSEReader parses a W3C Server-Sent Events stream from an io.Reader without bufio.Scanner's
// 64 KiB token limit.
type SSEReader struct {
	r        *bufio.Reader
	maxBytes int
}

// NewSSEReader creates a new SSEReader over r.
func NewSSEReader(r io.Reader) *SSEReader {
	return &SSEReader{
		r:        bufio.NewReaderSize(r, 16*1024),
		maxBytes: DefaultMaxSSEEventBytes,
	}
}

// Next reads and returns the next complete SSEEvent. Returns io.EOF at clean stream end.
func (s *SSEReader) Next() (SSEEvent, error) {
	var (
		ev        SSEEvent
		dataLines []string
		hasField  bool
		totalSize int
	)

	for {
		line, err := s.readLine()
		eof := errors.Is(err, io.EOF)
		if err != nil && !eof {
			return SSEEvent{}, err
		}

		// Empty line dispatches accumulated event (or is ignored if nothing accumulated yet).
		if line == "" {
			if hasField || len(dataLines) > 0 {
				ev.Data = strings.Join(dataLines, "\n")
				return ev, nil
			}
			if eof {
				return SSEEvent{}, io.EOF
			}
			continue
		}

		// Lines starting with ':' are SSE comments / keepalives.
		if !strings.HasPrefix(line, ":") {
			field, value, hasColon := strings.Cut(line, ":")
			if hasColon && strings.HasPrefix(value, " ") {
				value = value[1:]
			}
			totalSize += len(line)
			if totalSize > s.maxBytes {
				return SSEEvent{}, fmt.Errorf("hermes sse: event exceeds max size (%d bytes)", s.maxBytes)
			}
			switch field {
			case "event":
				ev.Event = value
				hasField = true
			case "data":
				dataLines = append(dataLines, value)
				hasField = true
			case "id":
				if !strings.ContainsRune(value, '\x00') {
					ev.ID = value
					hasField = true
				}
			case "retry":
				if ms, perr := strconv.Atoi(value); perr == nil && ms >= 0 {
					ev.Retry = ms
					hasField = true
				}
			}
		}

		if eof {
			if hasField || len(dataLines) > 0 {
				ev.Data = strings.Join(dataLines, "\n")
				return ev, nil
			}
			return SSEEvent{}, io.EOF
		}
	}
}

// readLine reads one line terminated by \r\n, \n, or \r without an arbitrary 64 KiB cap.
func (s *SSEReader) readLine() (string, error) {
	var buf bytes.Buffer
	for {
		b, err := s.r.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) && buf.Len() > 0 {
				return buf.String(), io.EOF
			}
			return "", err
		}
		if b == '\n' {
			return buf.String(), nil
		}
		if b == '\r' {
			if next, perr := s.r.Peek(1); perr == nil && len(next) == 1 && next[0] == '\n' {
				_, _ = s.r.ReadByte()
			}
			return buf.String(), nil
		}
		buf.WriteByte(b)
		if buf.Len() > s.maxBytes {
			return "", fmt.Errorf("hermes sse: line exceeds max size (%d bytes)", s.maxBytes)
		}
	}
}
