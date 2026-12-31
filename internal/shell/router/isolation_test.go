package router

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/pngdeity/mcp-dap-router/internal/core"
	"github.com/pngdeity/mcp-dap-router/internal/shell/adapter"
	"github.com/pngdeity/mcp-dap-router/internal/shell/dapwire"
)

func startEchoFakeAdapter(t *testing.T, id string) (net.Conn, *dapwire.Conn) {
	t.Helper()
	clientEnd, serverEnd := net.Pipe()
	sc := dapwire.NewConn(serverEnd)
	go func() {
		defer sc.Close()
		seq := int32(1)
		for {
			env, _, err := sc.ReadEnvelope()
			if err != nil {
				return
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
	return clientEnd, sc
}

func TestCrossServerIsolationAndStaleEpochs(t *testing.T) {
	r := New()
	defer r.CloseAll(context.Background())

	aConn, aServer := startEchoFakeAdapter(t, "A")
	bConn, _ := startEchoFakeAdapter(t, "B")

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

func TestRouterEventBodySanitizesRawBackendIDs(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	r := New()
	defer r.CloseAll(context.Background())

	subID, ch := r.Subscribe()
	defer r.Unsubscribe(subID)

	c1, c2 := net.Pipe()
	defer c2.Close()
	sc := dapwire.NewConn(c2)

	sid, _, err := r.Spawn(ctx, &adapter.PipeBackend{RWC: c1, ID: "sanitize"}, nil)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	events := []struct {
		name string
		body map[string]any
	}{
		{"stopped", map[string]any{"reason": "breakpoint", "threadId": 99, "hitBreakpointIds": []int{7}}},
		{"output", map[string]any{"category": "console", "output": "hi", "variablesReference": 55, "locationReference": 66, "source": map[string]any{"path": "/disk.js", "sourceReference": 0}}},
		{"breakpoint", map[string]any{"reason": "changed", "breakpoint": map[string]any{"id": 12, "verified": true, "source": map[string]any{"path": "/a.c", "sourceReference": 88}}}},
		{"loadedSource", map[string]any{"reason": "new", "source": map[string]any{"name": "virtual.js", "sourceReference": 42, "sources": []map[string]any{{"name": "nested.js", "sourceReference": 43}}}}},
		{"invalidated", map[string]any{"areas": []string{"stacks"}, "threadId": 99, "stackFrameId": 0}},
	}
	for i, ev := range events {
		frame, err := dapwire.BuildEvent(int32(i+1), ev.name, ev.body)
		if err != nil {
			t.Fatalf("BuildEvent(%s): %v", ev.name, err)
		}
		if err := sc.WriteRaw(frame); err != nil {
			t.Fatalf("WriteRaw(%s): %v", ev.name, err)
		}
	}

	// Pre-compute expected virtual IDs by inspecting the router table via Virtualize (idempotent).
	recv := make(map[string]RouterEvent)
	for len(recv) < len(events) {
		select {
		case ev := <-ch:
			recv[ev.Event] = ev
		case <-ctx.Done():
			t.Fatalf("timed out waiting for events, got %d/%d", len(recv), len(events))
		}
	}

	wantThread, _ := r.Virtualize(sid, core.KindThread, 99)
	wantBP7, _ := r.Virtualize(sid, core.KindBreakpoint, 7)
	wantVar55, _ := r.Virtualize(sid, core.KindVariable, 55)
	wantBP12, _ := r.Virtualize(sid, core.KindBreakpoint, 12)
	wantSrc88, _ := r.Virtualize(sid, core.KindSource, 88)
	wantSrc42, _ := r.Virtualize(sid, core.KindSource, 42)
	wantSrc43, _ := r.Virtualize(sid, core.KindSource, 43)
	wantFrame0, _ := r.Virtualize(sid, core.KindFrame, 0)

	var stopped struct {
		ThreadId         int32   `json:"threadId"`
		HitBreakpointIds []int32 `json:"hitBreakpointIds"`
	}
	if err := json.Unmarshal(recv["stopped"].Body, &stopped); err != nil {
		t.Fatalf("unmarshal stopped: %v", err)
	}
	if stopped.ThreadId != int32(wantThread) || stopped.ThreadId == 99 {
		t.Fatalf("stopped.threadId=%d want virtual %d", stopped.ThreadId, wantThread)
	}
	if len(stopped.HitBreakpointIds) != 1 || stopped.HitBreakpointIds[0] != int32(wantBP7) || stopped.HitBreakpointIds[0] == 7 {
		t.Fatalf("stopped.hitBreakpointIds=%v want [%d]", stopped.HitBreakpointIds, wantBP7)
	}

	var output struct {
		VariablesReference int32  `json:"variablesReference"`
		LocationReference  *int32 `json:"locationReference"`
		Source             struct {
			SourceReference *int32 `json:"sourceReference"`
		} `json:"source"`
	}
	if err := json.Unmarshal(recv["output"].Body, &output); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}
	if output.VariablesReference != int32(wantVar55) || output.VariablesReference == 55 {
		t.Fatalf("output.variablesReference=%d want virtual %d", output.VariablesReference, wantVar55)
	}
	if output.LocationReference != nil {
		t.Fatalf("expected output.locationReference cleared, got %v", *output.LocationReference)
	}
	if output.Source.SourceReference != nil {
		t.Fatalf("expected output.source.sourceReference=0 cleared to nil, got %v", *output.Source.SourceReference)
	}

	var bp struct {
		Breakpoint struct {
			ID     int32 `json:"id"`
			Source struct {
				SourceReference *int32 `json:"sourceReference"`
			} `json:"source"`
		} `json:"breakpoint"`
	}
	if err := json.Unmarshal(recv["breakpoint"].Body, &bp); err != nil {
		t.Fatalf("unmarshal breakpoint: %v", err)
	}
	if bp.Breakpoint.ID != int32(wantBP12) || bp.Breakpoint.ID == 12 {
		t.Fatalf("breakpoint.id=%d want virtual %d", bp.Breakpoint.ID, wantBP12)
	}
	if bp.Breakpoint.Source.SourceReference == nil || *bp.Breakpoint.Source.SourceReference != int32(wantSrc88) || *bp.Breakpoint.Source.SourceReference == 88 {
		t.Fatalf("expected breakpoint.source.sourceReference virtualized to %d, got %v", wantSrc88, bp.Breakpoint.Source.SourceReference)
	}

	var ls struct {
		Source struct {
			SourceReference *int32 `json:"sourceReference"`
			Sources         []struct {
				SourceReference *int32 `json:"sourceReference"`
			} `json:"sources"`
		} `json:"source"`
	}
	if err := json.Unmarshal(recv["loadedSource"].Body, &ls); err != nil {
		t.Fatalf("unmarshal loadedSource: %v", err)
	}
	if ls.Source.SourceReference == nil || *ls.Source.SourceReference != int32(wantSrc42) || *ls.Source.SourceReference == 42 {
		t.Fatalf("expected loadedSource.source.sourceReference virtualized to %d, got %v", wantSrc42, ls.Source.SourceReference)
	}
	if len(ls.Source.Sources) != 1 || ls.Source.Sources[0].SourceReference == nil || *ls.Source.Sources[0].SourceReference != int32(wantSrc43) || *ls.Source.Sources[0].SourceReference == 43 {
		t.Fatalf("expected nested loadedSource.source.sources[0].sourceReference virtualized to %d, got %+v", wantSrc43, ls.Source.Sources)
	}

	var inv struct {
		ThreadId     int32 `json:"threadId"`
		StackFrameId int32 `json:"stackFrameId"`
	}
	if err := json.Unmarshal(recv["invalidated"].Body, &inv); err != nil {
		t.Fatalf("unmarshal invalidated: %v", err)
	}
	if inv.ThreadId != int32(wantThread) || inv.ThreadId == 99 {
		t.Fatalf("invalidated.threadId=%d want virtual %d", inv.ThreadId, wantThread)
	}
	if inv.StackFrameId != int32(wantFrame0) || inv.StackFrameId == 0 {
		t.Fatalf("invalidated.stackFrameId=%d want virtual %d", inv.StackFrameId, wantFrame0)
	}
}

func TestRouterRespawnBumpsEpochAndIsolatesSibling(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	r := New()
	defer r.CloseAll(context.Background())

	aConn1, _ := startEchoFakeAdapter(t, "A1")
	bConn, _ := startEchoFakeAdapter(t, "B")

	sidA, epochA1, err := r.Spawn(ctx, &adapter.PipeBackend{RWC: aConn1, ID: "A"}, nil)
	if err != nil {
		t.Fatalf("Spawn A: %v", err)
	}
	sidB, epochB, err := r.Spawn(ctx, &adapter.PipeBackend{RWC: bConn, ID: "B"}, nil)
	if err != nil {
		t.Fatalf("Spawn B: %v", err)
	}

	oldFrameA, err := r.Virtualize(sidA, core.KindFrame, 0)
	if err != nil {
		t.Fatalf("Virtualize A: %v", err)
	}
	frameB, err := r.Virtualize(sidB, core.KindFrame, 0)
	if err != nil {
		t.Fatalf("Virtualize B: %v", err)
	}

	aConn2, _ := startEchoFakeAdapter(t, "A2")
	epochA2, err := r.Respawn(ctx, sidA, &adapter.PipeBackend{RWC: aConn2, ID: "A"}, nil)
	if err != nil {
		t.Fatalf("Respawn A: %v", err)
	}
	if epochA2 <= epochA1 {
		t.Fatalf("expected epoch to increase: %d -> %d", epochA1, epochA2)
	}
	if _, err := r.Resolve(oldFrameA, core.KindFrame); !errors.Is(err, core.ErrStaleEpoch) {
		t.Fatalf("expected ErrStaleEpoch for old A handle, got %v", err)
	}
	newFrameA, err := r.Virtualize(sidA, core.KindFrame, 0)
	if err != nil || newFrameA == oldFrameA {
		t.Fatalf("expected fresh VirtualID after Respawn, old=%d new=%d err=%v", oldFrameA, newFrameA, err)
	}
	if b, err := r.Resolve(newFrameA, core.KindFrame); err != nil || b.Epoch != epochA2 {
		t.Fatalf("expected new handle bound to epoch %d, got %+v err=%v", epochA2, b, err)
	}

	infoB, err := r.Info(sidB)
	if err != nil || infoB.Epoch != epochB {
		t.Fatalf("expected B epoch unchanged (%d), got %+v err=%v", epochB, infoB, err)
	}
	if b, err := r.Resolve(frameB, core.KindFrame); err != nil || b.Server != sidB {
		t.Fatalf("expected B handle valid after A respawn, got %+v err=%v", b, err)
	}
	if _, err := r.Call(ctx, sidA, "threads", nil); err != nil {
		t.Fatalf("expected respawned A to serve requests: %v", err)
	}
}

func waitForEventSeq(t *testing.T, r *Router, sid core.ServerID, after uint64) uint64 {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		cur, err := r.EventCursor(sid)
		if err != nil {
			t.Fatalf("EventCursor: %v", err)
		}
		if cur > after {
			return cur
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for event seq > %d", after)
	return after
}

func TestRouterPerThreadStopAndContinuedEvent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	r := New()
	defer r.CloseAll(context.Background())

	c1, c2 := net.Pipe()
	defer c2.Close()
	sc := dapwire.NewConn(c2)

	sid, _, err := r.Spawn(ctx, &adapter.PipeBackend{RWC: c1, ID: "threads"}, nil)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	seq := int32(0)
	emit := func(name string, body map[string]any) {
		t.Helper()
		cur, err := r.EventCursor(sid)
		if err != nil {
			t.Fatalf("EventCursor: %v", err)
		}
		seq++
		frame, err := dapwire.BuildEvent(seq, name, body)
		if err != nil {
			t.Fatalf("BuildEvent(%s): %v", name, err)
		}
		if err := sc.WriteRaw(frame); err != nil {
			t.Fatalf("WriteRaw(%s): %v", name, err)
		}
		waitForEventSeq(t, r, sid, cur)
	}

	// Stop two threads (10 and 20) and allocate a frame handle.
	emit("stopped", map[string]any{"reason": "breakpoint", "threadId": 10})
	emit("stopped", map[string]any{"reason": "pause", "threadId": 20})
	frame1, err := r.Virtualize(sid, core.KindFrame, 0)
	if err != nil {
		t.Fatalf("Virtualize frame: %v", err)
	}

	// Continue thread 10 only (allThreadsContinued: false): thread 20 remains stopped.
	emit("continued", map[string]any{"threadId": 10, "allThreadsContinued": false})
	stopped, reason, tid, hasTID, _, err := r.CurrentStop(sid)
	if err != nil {
		t.Fatalf("CurrentStop: %v", err)
	}
	if !stopped || !hasTID || tid != 20 || reason != "pause" {
		t.Fatalf("expected server still stopped on thread 20 (pause), got stopped=%t hasTID=%t tid=%d reason=%q", stopped, hasTID, tid, reason)
	}
	if _, err := r.Resolve(frame1, core.KindFrame); err != nil {
		t.Fatalf("expected frame handle to remain valid while thread 20 is stopped, got %v", err)
	}

	// Continue thread 20 (allThreadsContinued: false): now no threads remain stopped.
	emit("continued", map[string]any{"threadId": 20, "allThreadsContinued": false})
	stopped, _, _, _, _, _ = r.CurrentStop(sid)
	if stopped {
		t.Fatal("expected server not stopped after last stopped thread continued")
	}
	if _, err := r.Resolve(frame1, core.KindFrame); !errors.Is(err, core.ErrStaleEpoch) {
		t.Fatalf("expected frame handle tombstoned with ErrStaleEpoch, got %v", err)
	}

	// Stop two threads again, then emit continued with allThreadsContinued: true.
	emit("stopped", map[string]any{"reason": "breakpoint", "threadId": 10})
	emit("stopped", map[string]any{"reason": "pause", "threadId": 20})
	frame2, err := r.Virtualize(sid, core.KindFrame, 1)
	if err != nil {
		t.Fatalf("Virtualize frame2: %v", err)
	}
	emit("continued", map[string]any{"threadId": 10, "allThreadsContinued": true})
	stopped, _, _, _, _, _ = r.CurrentStop(sid)
	if stopped {
		t.Fatal("expected allThreadsContinued=true to clear all stopped threads")
	}
	if _, err := r.Resolve(frame2, core.KindFrame); !errors.Is(err, core.ErrStaleEpoch) {
		t.Fatalf("expected frame2 tombstoned with ErrStaleEpoch, got %v", err)
	}

	// Repeat with allThreadsContinued omitted (defaults to true per DAP spec).
	emit("stopped", map[string]any{"reason": "breakpoint", "threadId": 10})
	emit("stopped", map[string]any{"reason": "pause", "threadId": 20})
	frame3, err := r.Virtualize(sid, core.KindFrame, 2)
	if err != nil {
		t.Fatalf("Virtualize frame3: %v", err)
	}
	emit("continued", map[string]any{"threadId": 10})
	stopped, _, _, _, _, _ = r.CurrentStop(sid)
	if stopped {
		t.Fatal("expected omitted allThreadsContinued to clear all stopped threads")
	}
	if _, err := r.Resolve(frame3, core.KindFrame); !errors.Is(err, core.ErrStaleEpoch) {
		t.Fatalf("expected frame3 tombstoned with ErrStaleEpoch, got %v", err)
	}
}
