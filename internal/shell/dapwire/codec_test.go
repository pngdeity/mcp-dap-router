package dapwire

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
)

type bufRWC struct {
	bytes.Buffer
	closed bool
}

func (b *bufRWC) Close() error {
	b.closed = true
	return nil
}

func TestFramingRoundTripAndFragmentation(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	w := NewConn(c1)
	r := NewConn(c2)

	payload, err := BuildRequest(1, "evaluate", map[string]any{"expression": "x", "frameId": 0})
	if err != nil {
		t.Fatalf("BuildRequest: %v", err)
	}

	errCh := make(chan error, 1)
	go func() {
		// Write one byte at a time to simulate fragmented reads.
		framed := fmt.Sprintf("Content-Type: application/vscode-jsonrpc; charset=utf-8\r\nContent-Length: %d\r\n\r\n%s", len(payload), payload)
		for i := 0; i < len(framed); i++ {
			if _, err := c1.Write([]byte{framed[i]}); err != nil {
				errCh <- err
				return
			}
		}
		errCh <- nil
	}()

	env, raw, err := r.ReadEnvelope()
	if err != nil {
		t.Fatalf("ReadEnvelope: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("writer: %v", err)
	}
	if env.Seq != 1 || env.Type != "request" || env.Command != "evaluate" {
		t.Fatalf("unexpected envelope: %+v", env)
	}
	if !bytes.Contains(raw, []byte(`"frameId":0`)) {
		t.Fatalf("expected frameId:0 in raw frame, got %s", raw)
	}
	var args map[string]any
	if err := json.Unmarshal(env.Arguments, &args); err != nil {
		t.Fatalf("unmarshal envelope.Arguments: %v", err)
	}
	if args["expression"] != "x" {
		t.Fatalf("expected arguments.expression == x, got %#v", args)
	}
	if v, ok := args["frameId"].(float64); !ok || v != 0 {
		t.Fatalf("expected arguments.frameId == 0, got %#v", args["frameId"])
	}
	_ = w
}

func TestInvalidHeaders(t *testing.T) {
	cases := []struct {
		name string
		wire string
	}{
		{"missing colon", "BadHeaderLine\r\n\r\n{}"},
		{"missing content-length", "X-Other: 1\r\n\r\n{}"},
		{"negative length", "Content-Length: -5\r\n\r\n"},
		{"non-numeric length", "Content-Length: abc\r\n\r\n"},
		{"oversized length", fmt.Sprintf("Content-Length: %d\r\n\r\n", MaxMessageBytes+1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := &bufRWC{}
			b.WriteString(tc.wire)
			c := NewConn(b)
			_, err := c.ReadRaw()
			if !errors.Is(err, ErrInvalidHeader) {
				t.Fatalf("expected ErrInvalidHeader, got %v", err)
			}
		})
	}
}

func TestConcurrentWritesAreSerialized(t *testing.T) {
	c1, c2 := net.Pipe()
	w := NewConn(c1)
	r := NewConn(c2)

	const n = 40
	var wg sync.WaitGroup
	for i := 1; i <= n; i++ {
		wg.Add(1)
		go func(seq int32) {
			defer wg.Done()
			msg, err := BuildRequest(seq, "threads", nil)
			if err != nil {
				t.Errorf("BuildRequest(%d): %v", seq, err)
				return
			}
			if err := w.WriteRaw(msg); err != nil {
				t.Errorf("WriteRaw(%d): %v", seq, err)
			}
		}(int32(i))
	}

	seen := make(map[int32]bool, n)
	for i := 0; i < n; i++ {
		env, _, err := r.ReadEnvelope()
		if err != nil {
			t.Fatalf("ReadEnvelope #%d: %v", i, err)
		}
		seen[env.Seq] = true
	}
	wg.Wait()
	_ = w.Close()
	_ = r.Close()
	if len(seen) != n {
		t.Fatalf("expected %d unique seqs, got %d", n, len(seen))
	}
	if err := w.Close(); err != nil {
		t.Fatalf("second Close should be idempotent, got %v", err)
	}
}

func TestDecodeBodyAndEOF(t *testing.T) {
	b := &bufRWC{}
	c := NewConn(b)
	if _, err := c.ReadRaw(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF, got %v", err)
	}
	env := Envelope{Command: "evaluate", Body: json.RawMessage(`{"result":"42"}`)}
	var body struct {
		Result string `json:"result"`
	}
	body, err := DecodeBody[struct {
		Result string `json:"result"`
	}](env)
	if err != nil || body.Result != "42" {
		t.Fatalf("DecodeBody: %+v err=%v", body, err)
	}
}
