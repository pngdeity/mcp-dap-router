package router

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/pngdeity/mcp-dap-router/internal/protocol/dap"
	"github.com/pngdeity/mcp-dap-router/internal/shell/adapter"
	"github.com/pngdeity/mcp-dap-router/internal/shell/dapwire"
)

func TestHangingAdapterTimeoutAndCrashUnblocksWaiters(t *testing.T) {
	t.Run("timeout sends best-effort cancel and returns DeadlineExceeded", func(t *testing.T) {
		clientEnd, serverEnd := net.Pipe()
		sc := dapwire.NewConn(serverEnd)
		defer sc.Close()

		gotCancel := make(chan int32, 1)
		go func() {
			for {
				env, _, err := sc.ReadEnvelope()
				if err != nil {
					return
				}
				if env.Command == "cancel" {
					body, _ := dapwire.DecodeBody[map[string]any](env)
					_ = body
					gotCancel <- env.Seq
				}
				// Intentionally never answer evaluate.
			}
		}()

		r := New()
		sid, _, err := r.Spawn(context.Background(), &adapter.PipeBackend{RWC: clientEnd, ID: "hang"}, nil)
		if err != nil {
			t.Fatalf("Spawn: %v", err)
		}
		defer r.CloseAll(context.Background())

		yes := true
		_ = r.SetCapabilities(sid, dap.Capabilities{SupportsCancelRequest: &yes})

		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		_, err = r.Call(ctx, sid, "evaluate", map[string]any{"expression": "spin()"})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got %v", err)
		}
		select {
		case <-gotCancel:
		case <-time.After(1 * time.Second):
			t.Fatal("expected best-effort DAP cancel request on timeout")
		}
	})

	t.Run("adapter crash mid-request immediately unblocks waiter", func(t *testing.T) {
		clientEnd, serverEnd := net.Pipe()
		sc := dapwire.NewConn(serverEnd)

		go func() {
			_, _, _ = sc.ReadEnvelope()
			// Crash immediately without replying.
			_ = sc.Close()
		}()

		r := New()
		sid, _, err := r.Spawn(context.Background(), &adapter.PipeBackend{RWC: clientEnd, ID: "crash"}, nil)
		if err != nil {
			t.Fatalf("Spawn: %v", err)
		}
		defer r.CloseAll(context.Background())

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, err = r.Call(ctx, sid, "evaluate", map[string]any{"expression": "boom"})
		if !errors.Is(err, ErrAdapterCrashed) {
			t.Fatalf("expected ErrAdapterCrashed, got %v", err)
		}
	})

	t.Run("half-closed stdout with open stdin returns ErrAdapterCrashed instead of hanging", func(t *testing.T) {
		inR, inW, err := os.Pipe()
		if err != nil {
			t.Fatalf("os.Pipe in: %v", err)
		}
		outR, outW, err := os.Pipe()
		if err != nil {
			_ = inR.Close()
			_ = inW.Close()
			t.Fatalf("os.Pipe out: %v", err)
		}
		defer inR.Close()
		defer inW.Close()
		rwc := &splitRWC{r: outR, w: inW}

		r := New()
		sid, _, err := r.Spawn(context.Background(), &adapter.PipeBackend{RWC: rwc, ID: "halfclose"}, nil)
		if err != nil {
			t.Fatalf("Spawn: %v", err)
		}
		defer r.CloseAll(context.Background())

		// Close stdout only while stdin remains open & writable.
		_ = outW.Close()
		// Wait briefly for pump() to observe EOF and mark server dead.
		deadline := time.Now().Add(1 * time.Second)
		for time.Now().Before(deadline) {
			if info, ierr := r.Info(sid); ierr == nil && info.Phase == PhaseCrashed {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		_, err = r.Call(ctx, sid, "evaluate", map[string]any{"expression": "x"})
		if !errors.Is(err, ErrAdapterCrashed) {
			t.Fatalf("expected ErrAdapterCrashed immediately, got %v", err)
		}
	})

	t.Run("wedged stdin cancel does not block timeout return", func(t *testing.T) {
		inR, inW, err := os.Pipe()
		if err != nil {
			t.Fatalf("os.Pipe in: %v", err)
		}
		outR, outW, err := os.Pipe()
		if err != nil {
			_ = inR.Close()
			_ = inW.Close()
			t.Fatalf("os.Pipe out: %v", err)
		}
		defer inR.Close()
		defer outW.Close()
		rwc := &splitRWC{r: outR, w: inW}

		r := New()
		sid, _, err := r.Spawn(context.Background(), &adapter.PipeBackend{RWC: rwc, ID: "wedged"}, nil)
		if err != nil {
			t.Fatalf("Spawn: %v", err)
		}
		yes := true
		_ = r.SetCapabilities(sid, dap.Capabilities{SupportsCancelRequest: &yes})

		// First call times out; close pipes after verifying timely return.
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		_, err = r.Call(ctx, sid, "evaluate", map[string]any{"expression": "hang"})
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got %v", err)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("timeout path blocked for %v", elapsed)
		}
		r.CloseAll(context.Background())
	})
}

type splitRWC struct {
	r io.ReadCloser
	w io.WriteCloser
}

func (s *splitRWC) Read(p []byte) (int, error)  { return s.r.Read(p) }
func (s *splitRWC) Write(p []byte) (int, error) { return s.w.Write(p) }
func (s *splitRWC) Close() error {
	_ = s.w.Close()
	return s.r.Close()
}
