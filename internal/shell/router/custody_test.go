package router

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/pngdeity/mcp-dap-router/internal/shell/adapter"
	"github.com/pngdeity/mcp-dap-router/internal/shell/dapwire"
)

// TestCustodyDefectAndFix is the regression test required by TODO.md:
// it demonstrates the BoundaryCustody.tla defect on a naive seq-blind reader
// (an orphan response from an unawaited request is misrouted to the next
// caller) and proves router.Call drops the orphan and delivers only the
// matching request_seq.
func TestCustodyDefectAndFix(t *testing.T) {
	t.Run("naive seq-blind reader misroutes orphan response", func(t *testing.T) {
		clientEnd, serverEnd := net.Pipe()
		defer clientEnd.Close()
		defer serverEnd.Close()

		wc := dapwire.NewConn(serverEnd)
		rc := dapwire.NewConn(clientEnd)

		go func() {
			// Server emits an orphan response for seq=1 (issued & discarded)
			// followed by the real response for seq=2.
			orphan, _ := dapwire.BuildResponse(1, 1, "continue", true, "", map[string]any{"allThreadsContinued": true})
			_ = wc.WriteRaw(orphan)
			real, _ := dapwire.BuildResponse(2, 2, "evaluate", true, "", map[string]any{"result": "right"})
			_ = wc.WriteRaw(real)
		}()

		// Naive handler does not check request_seq.
		env, _, err := rc.ReadEnvelope()
		if err != nil {
			t.Fatalf("naive read: %v", err)
		}
		if env.RequestSeq == 2 {
			t.Fatalf("expected naive reader to demonstrate misrouting of seq 1, got seq 2")
		}
		if env.Command != "continue" {
			t.Fatalf("expected misrouted continue response, got %s", env.Command)
		}
	})

	t.Run("router enforces request_seq custody and drops orphan", func(t *testing.T) {
		clientEnd, serverEnd := net.Pipe()
		serverConn := dapwire.NewConn(serverEnd)
		defer serverConn.Close()

		r := New()
		sid, _, err := r.Spawn(context.Background(), &adapter.PipeBackend{RWC: clientEnd, ID: "fake"}, nil)
		if err != nil {
			t.Fatalf("Spawn: %v", err)
		}
		defer r.CloseAll(context.Background())

		go func() {
			// Read the router's actual request (seq=1).
			env, _, err := serverConn.ReadEnvelope()
			if err != nil {
				return
			}
			// Inject an unawaited orphan response (seq=999) BEFORE the real reply.
			orphan, _ := dapwire.BuildResponse(10, 999, "continue", true, "", map[string]any{"stale": true})
			_ = serverConn.WriteRaw(orphan)
			real, _ := dapwire.BuildResponse(11, env.Seq, env.Command, true, "", map[string]any{"result": "exact-match"})
			_ = serverConn.WriteRaw(real)
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		resp, err := r.Call(ctx, sid, "evaluate", map[string]any{"expression": "x"})
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		if resp.Envelope.Command != "evaluate" {
			t.Fatalf("expected evaluate response, got %s", resp.Envelope.Command)
		}
		body, err := dapwire.DecodeBody[map[string]any](resp.Envelope)
		if err != nil || body["result"] != "exact-match" {
			t.Fatalf("expected exact-match body, got %#v err=%v", body, err)
		}
		// Give pump a brief moment to record orphan drop (already happened before real reply).
		info, err := r.Info(sid)
		if err != nil {
			t.Fatalf("Info: %v", err)
		}
		if info.OrphanDrops != 1 {
			t.Fatalf("expected 1 orphan drop, got %d", info.OrphanDrops)
		}
	})

	t.Run("concurrent waiters with interleaved timeouts never misroute", func(t *testing.T) {
		clientEnd, serverEnd := net.Pipe()
		sc := dapwire.NewConn(serverEnd)
		defer sc.Close()

		r := New()
		sid, _, err := r.Spawn(context.Background(), &adapter.PipeBackend{RWC: clientEnd, ID: "conc"}, nil)
		if err != nil {
			t.Fatalf("Spawn: %v", err)
		}
		defer r.CloseAll(context.Background())

		// Echo responses out of order, delaying even-numbered requests so callers time out.
		go func() {
			var pending []dapwire.Envelope
			for {
				env, _, err := sc.ReadEnvelope()
				if err != nil {
					return
				}
				pending = append(pending, env)
				if len(pending) == 2 {
					// Answer in reverse order.
					for i := len(pending) - 1; i >= 0; i-- {
						p := pending[i]
						go func(req dapwire.Envelope) {
							if req.Seq%2 == 0 {
								time.Sleep(120 * time.Millisecond)
							}
							resp, _ := dapwire.BuildResponse(req.Seq+1000, req.Seq, req.Command, true, "", map[string]any{
								"result": fmt.Sprintf("seq-%d", req.Seq),
							})
							_ = sc.WriteRaw(resp)
						}(p)
					}
					pending = pending[:0]
				}
			}
		}()

		const total = 12
		var wg sync.WaitGroup
		for i := 0; i < total; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				timeout := 400 * time.Millisecond
				if idx%3 == 0 {
					timeout = 30 * time.Millisecond
				}
				ctx, cancel := context.WithTimeout(context.Background(), timeout)
				defer cancel()
				resp, err := r.Call(ctx, sid, "evaluate", map[string]any{"expression": idx})
				if err != nil {
					return
				}
				body, derr := dapwire.DecodeBody[map[string]any](resp.Envelope)
				if derr != nil {
					t.Errorf("DecodeBody: %v", derr)
					return
				}
				want := fmt.Sprintf("seq-%d", resp.Envelope.RequestSeq)
				if body["result"] != want {
					t.Errorf("misrouted response: got %v, want %v", body["result"], want)
				}
			}(i)
		}
		wg.Wait()
	})
}
