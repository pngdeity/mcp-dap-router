package router

import (
	"context"
	"net"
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
}
