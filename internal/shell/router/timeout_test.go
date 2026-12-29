package router

import (
	"context"
	"errors"
	"net"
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
}
