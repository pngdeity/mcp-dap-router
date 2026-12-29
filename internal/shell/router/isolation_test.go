package router

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/pngdeity/mcp-dap-router/internal/core"
	"github.com/pngdeity/mcp-dap-router/internal/shell/adapter"
	"github.com/pngdeity/mcp-dap-router/internal/shell/dapwire"
)

func startEchoFakeAdapter(t *testing.T, id string) (net.Conn, *dapwire.Conn, chan struct{}) {
	t.Helper()
	clientEnd, serverEnd := net.Pipe()
	sc := dapwire.NewConn(serverEnd)
	stop := make(chan struct{})
	go func() {
		defer sc.Close()
		seq := int32(1)
		for {
			env, _, err := sc.ReadEnvelope()
			if err != nil {
				return
			}
			select {
			case <-stop:
				return
			default:
			}
			seq++
			var body any
			switch env.Command {
			case "threads":
				body = map[string]any{"threads": []map[string]any{{"id": 1, "name": id}}}
			case "disconnect":
				raw, _ := dapwire.BuildResponse(seq, env.Seq, env.Command, true, "", nil)
				_ = sc.WriteRaw(raw)
				return
			default:
				body = map[string]any{"adapter": id}
			}
			raw, _ := dapwire.BuildResponse(seq, env.Seq, env.Command, true, "", body)
			if err := sc.WriteRaw(raw); err != nil {
				return
			}
		}
	}()
	return clientEnd, sc, stop
}

func TestCrossServerIsolationAndStaleEpochs(t *testing.T) {
	r := New()
	defer r.CloseAll(context.Background())

	aConn, aServer, _ := startEchoFakeAdapter(t, "A")
	bConn, _, _ := startEchoFakeAdapter(t, "B")

	sidA, epochA1, err := r.Spawn(context.Background(), &adapter.PipeBackend{RWC: aConn, ID: "adapterA"}, nil)
	if err != nil {
		t.Fatalf("Spawn A: %v", err)
	}
	sidB, _, err := r.Spawn(context.Background(), &adapter.PipeBackend{RWC: bConn, ID: "adapterB"}, nil)
	if err != nil {
		t.Fatalf("Spawn B: %v", err)
	}
	if sidA == sidB {
		t.Fatalf("expected distinct server IDs")
	}

	// Both adapters emit identical DAP IDs (threadId=1, frameId=0, variablesReference=1).
	threadA, err := r.Virtualize(sidA, core.KindThread, 1)
	if err != nil {
		t.Fatalf("Virtualize threadA: %v", err)
	}
	threadB, err := r.Virtualize(sidB, core.KindThread, 1)
	if err != nil {
		t.Fatalf("Virtualize threadB: %v", err)
	}
	frameA, _ := r.Virtualize(sidA, core.KindFrame, 0)
	frameB, _ := r.Virtualize(sidB, core.KindFrame, 0)
	if threadA == threadB || frameA == frameB || threadA == frameA {
		t.Fatalf("expected distinct VirtualIDs, got tA=%d tB=%d fA=%d fB=%d", threadA, threadB, frameA, frameB)
	}

	// Kind mismatch error check.
	if _, err := r.Resolve(threadA, core.KindFrame); !errors.Is(err, ErrKindMismatch) {
		t.Fatalf("expected ErrKindMismatch, got %v", err)
	}

	// BumpEpoch on A tombstones A's handles with ErrStaleEpoch while B stays valid.
	epochA2, err := r.BumpEpoch(sidA)
	if err != nil {
		t.Fatalf("BumpEpoch A: %v", err)
	}
	if epochA2 <= epochA1 {
		t.Fatalf("expected epoch to increase: %d -> %d", epochA1, epochA2)
	}
	if _, err := r.Resolve(threadA, core.KindThread); !errors.Is(err, core.ErrStaleEpoch) {
		t.Fatalf("expected ErrStaleEpoch for A's old handle, got %v", err)
	}
	if _, err := r.Resolve(999999, core.KindThread); !errors.Is(err, core.ErrUnknownID) {
		t.Fatalf("expected ErrUnknownID for bogus handle, got %v", err)
	}
	if b, err := r.Resolve(threadB, core.KindThread); err != nil || b.Server != sidB || b.DAP != 1 {
		t.Fatalf("B's handle should remain valid, got %+v err=%v", b, err)
	}

	// Crash adapter A abruptly by closing its wire end.
	_ = aServer.Close()

	// Wait briefly for pump to observe EOF on A.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		info, _ := r.Info(sidA)
		if info.Phase == PhaseCrashed {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	infoA, _ := r.Info(sidA)
	if infoA.Phase != PhaseCrashed {
		t.Fatalf("expected A phase crashed, got %s", infoA.Phase)
	}

	// Adapter B continues serving normally.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	respB, err := r.Call(ctx, sidB, "threads", nil)
	if err != nil {
		t.Fatalf("expected B to continue working after A crashed, got %v", err)
	}
	if respB.Envelope.Command != "threads" {
		t.Fatalf("unexpected B response: %+v", respB.Envelope)
	}
}
