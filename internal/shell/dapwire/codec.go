// Package dapwire implements Content-Length framing and typed envelope
// encoding/decoding for the Debug Adapter Protocol (DAP).
package dapwire

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
)

// MaxMessageBytes caps the size of a single DAP JSON payload.
const MaxMessageBytes = 64 << 20

// ErrInvalidHeader indicates a malformed DAP framing header.
var ErrInvalidHeader = errors.New("dapwire: invalid DAP header")

// Envelope captures the common fields shared across DAP requests, responses,
// and events while keeping Body raw for typed decoding into internal/protocol/dap.
type Envelope struct {
	Seq        int32           `json:"seq"`
	Type       string          `json:"type"`
	Command    string          `json:"command,omitempty"`
	Arguments  json.RawMessage `json:"arguments,omitempty"`
	RequestSeq int32           `json:"request_seq,omitempty"`
	Success    bool            `json:"success,omitempty"`
	Message    string          `json:"message,omitempty"`
	Event      string          `json:"event,omitempty"`
	Body       json.RawMessage `json:"body,omitempty"`
}

// Conn frames DAP messages over a bidirectional byte stream.
// Reads must be driven by a single goroutine; writes are mutex-serialized.
type Conn struct {
	rwc     io.ReadWriteCloser
	reader  *bufio.Reader
	writeMu sync.Mutex
	logW    io.Writer
	logMu   sync.Mutex
	closeO  sync.Once
	closeE  error
}

// NewConn wraps rwc in a framed DAP connection.
func NewConn(rwc io.ReadWriteCloser) *Conn {
	return &Conn{
		rwc:    rwc,
		reader: bufio.NewReaderSize(rwc, 64*1024),
	}
}

// SetLogger configures an optional protocol-level message logger.
func (c *Conn) SetLogger(w io.Writer) {
	c.logMu.Lock()
	c.logW = w
	c.logMu.Unlock()
}

func (c *Conn) logLine(dir string, payload []byte) {
	c.logMu.Lock()
	w := c.logW
	c.logMu.Unlock()
	if w != nil {
		_, _ = fmt.Fprintf(w, "%s: %s\n", dir, payload)
	}
}

// ReadRaw reads one Content-Length framed JSON message.
func (c *Conn) ReadRaw() (json.RawMessage, error) {
	contentLength := -1
	for {
		line, err := c.reader.ReadString('\n')
		if err != nil {
			return nil, err
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			break
		}
		name, val, ok := strings.Cut(trimmed, ":")
		if !ok {
			return nil, fmt.Errorf("%w: %q", ErrInvalidHeader, trimmed)
		}
		if strings.EqualFold(strings.TrimSpace(name), "Content-Length") {
			n, err := strconv.Atoi(strings.TrimSpace(val))
			if err != nil || n < 0 || n > MaxMessageBytes {
				return nil, fmt.Errorf("%w: Content-Length=%q", ErrInvalidHeader, strings.TrimSpace(val))
			}
			contentLength = n
		}
	}
	if contentLength < 0 {
		return nil, fmt.Errorf("%w: missing Content-Length", ErrInvalidHeader)
	}
	buf := make([]byte, contentLength)
	if _, err := io.ReadFull(c.reader, buf); err != nil {
		return nil, err
	}
	c.logLine("RECV", buf)
	return json.RawMessage(buf), nil
}

// ReadEnvelope reads one DAP message and parses its common envelope fields.
func (c *Conn) ReadEnvelope() (Envelope, json.RawMessage, error) {
	raw, err := c.ReadRaw()
	if err != nil {
		return Envelope{}, nil, err
	}
	var env Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return Envelope{}, raw, fmt.Errorf("dapwire: decode envelope: %w", err)
	}
	return env, raw, nil
}

// WriteRaw writes one Content-Length framed JSON payload, serialized with a mutex.
func (c *Conn) WriteRaw(payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if _, err := fmt.Fprintf(c.rwc, "Content-Length: %d\r\n\r\n", len(payload)); err != nil {
		return err
	}
	if _, err := c.rwc.Write(payload); err != nil {
		return err
	}
	c.logLine("SENT", payload)
	return nil
}

// BuildRequest encodes a DAP request frame with the given sequence number,
// command, and optional arguments.
func BuildRequest(seq int32, command string, args any) ([]byte, error) {
	frame := map[string]any{
		"seq":     seq,
		"type":    "request",
		"command": command,
	}
	if args != nil {
		frame["arguments"] = args
	}
	return json.Marshal(frame)
}

// BuildResponse encodes a DAP response frame (used by fake adapters and tests).
func BuildResponse(seq, requestSeq int32, command string, success bool, msg string, body any) ([]byte, error) {
	frame := map[string]any{
		"seq":         seq,
		"type":        "response",
		"request_seq": requestSeq,
		"command":     command,
		"success":     success,
	}
	if msg != "" {
		frame["message"] = msg
	}
	if body != nil {
		frame["body"] = body
	}
	return json.Marshal(frame)
}

// BuildEvent encodes a DAP event frame (used by fake adapters and tests).
func BuildEvent(seq int32, event string, body any) ([]byte, error) {
	frame := map[string]any{
		"seq":   seq,
		"type":  "event",
		"event": event,
	}
	if body != nil {
		frame["body"] = body
	}
	return json.Marshal(frame)
}

// DecodeBody unmarshals an envelope's Body into T.
func DecodeBody[T any](env Envelope) (T, error) {
	var out T
	if len(env.Body) == 0 {
		return out, nil
	}
	if err := json.Unmarshal(env.Body, &out); err != nil {
		return out, fmt.Errorf("dapwire: decode body for %s%s: %w", env.Command, env.Event, err)
	}
	return out, nil
}

// Close closes the underlying stream once.
func (c *Conn) Close() error {
	c.closeO.Do(func() {
		c.closeE = c.rwc.Close()
	})
	return c.closeE
}
