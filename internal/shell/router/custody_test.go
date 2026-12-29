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

func TestReverseRequestRejectsUnsupportedWithoutBlockingPump(t *testing.T) {
	clientEnd, serverEnd := net.Pipe()
	sc := dapwire.NewConn(serverEnd)
	defer sc.Close()

	gotRevResp := make(chan dapwire.Envelope, 1)
	go func() {
		// Send an unsolicited runInTerminal reverse request first.
		req, _ := dapwire.BuildRequest(77, "runInTerminal", map[string]any{"args": []string{"echo", "hi"}})
		_ = sc.WriteRaw(req)
		for {
			env, _, err := sc.ReadEnvelope()
			if err != nil {
				return
			}
			switch env.Type {
			case "response":
				if env.Command == "runInTerminal" {
					gotRevResp <- env
				}
			case "request":
				resp, _ := dapwire.BuildResponse(88, env.Seq, env.Command, true, "", map[string]any{
					"threads": []map[string]any{{"id": 1, "name": "main"}},
				})
				_ = sc.WriteRaw(resp)
			}
		}
	}()

	r := New()
	defer r.CloseAll(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	sid, _, err := r.Spawn(ctx, &adapter.PipeBackend{RWC: clientEnd, ID: "rev"}, nil)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	if _, err := r.Call(ctx, sid, "threads", nil); err != nil {
		t.Fatalf("threads call failed: %v", err)
	}

	select {
	case env := <-gotRevResp:
		if env.Success || env.RequestSeq != 77 {
			t.Fatalf("expected failed response to reverse req seq 77, got %+v", env)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for reverse request rejection response")
	}
}

func TestSlowReverseRequestDoesNotStallPump(t *testing.T) {
	clientEnd, serverEnd := net.Pipe()
	sc := dapwire.NewConn(serverEnd)
	defer sc.Close()

	revStarted := make(chan struct{})
	revRelease := make(chan struct{})
	gotRevResp := make(chan dapwire.Envelope, 1)

	go func() {
		req, _ := dapwire.BuildRequest(55, "startDebugging", map[string]any{"request": "attach", "configuration": map[string]any{}})
		_ = sc.WriteRaw(req)
		for {
			env, _, err := sc.ReadEnvelope()
			if err != nil {
				return
			}
			switch env.Type {
			case "response":
				if env.Command == "startDebugging" {
					gotRevResp <- env
				}
			case "request":
				resp, _ := dapwire.BuildResponse(56, env.Seq, env.Command, true, "", map[string]any{
					"threads": []map[string]any{{"id": 1, "name": "main"}},
				})
				_ = sc.WriteRaw(resp)
			}
		}
	}()

	r := New()
	defer r.CloseAll(context.Background())
	r.SetReverseRequestHandler(func(ctx context.Context, req ReverseRequest) (any, error) {
		close(revStarted)
		select {
		case <-revRelease:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	sid, _, err := r.Spawn(ctx, &adapter.PipeBackend{RWC: clientEnd, ID: "slow-rev"}, nil)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	<-revStarted
	// While startDebugging handler is blocked, normal Call must still complete immediately.
	if _, err := r.Call(ctx, sid, "threads", nil); err != nil {
		t.Fatalf("pump stalled during slow reverse request: %v", err)
	}
	close(revRelease)

	select {
	case env := <-gotRevResp:
		if !env.Success || env.RequestSeq != 55 {
			t.Fatalf("expected successful startDebugging response for seq 55, got %+v", env)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for unblocked reverse request response")
	}
}
