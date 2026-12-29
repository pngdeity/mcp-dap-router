package workflow

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/pngdeity/mcp-dap-router/internal/core"
	"github.com/pngdeity/mcp-dap-router/internal/shell/adapter"
	"github.com/pngdeity/mcp-dap-router/internal/shell/dapwire"
	"github.com/pngdeity/mcp-dap-router/internal/shell/router"
)

func startCapFakeAdapter(t *testing.T, caps map[string]any) *Service {
	t.Helper()
	c1, c2 := net.Pipe()
	sc := dapwire.NewConn(c2)
	go func() {
		defer sc.Close()
		var seq int32
		next := func() int32 {
			seq++
			return seq
		}
		for {
			env, _, err := sc.ReadEnvelope()
			if err != nil {
				return
			}
			switch env.Command {
			case "initialize":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", caps)
				_ = sc.WriteRaw(resp)
				ev, _ := dapwire.BuildEvent(next(), "initialized", nil)
				_ = sc.WriteRaw(ev)
			case "launch":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
				_ = sc.WriteRaw(resp)
			case "configurationDone":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
				_ = sc.WriteRaw(resp)
				ev, _ := dapwire.BuildEvent(next(), "stopped", map[string]any{
					"reason":           "breakpoint",
					"threadId":         1,
					"hitBreakpointIds": []int32{7, 8},
				})
				_ = sc.WriteRaw(ev)
			case "stackTrace":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
					"stackFrames": []map[string]any{{"id": 0, "name": "main", "line": 12, "column": 1}},
				})
				_ = sc.WriteRaw(resp)
			case "setExceptionBreakpoints":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
					"breakpoints": []map[string]any{{"id": 9, "verified": true}},
				})
				_ = sc.WriteRaw(resp)
			case "exceptionInfo":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
					"exceptionId": "System.InvalidOperationException",
					"description": "boom",
					"breakMode":   "unhandled",
					"details": map[string]any{
						"typeName":   "InvalidOperationException",
						"message":    "boom",
						"stackTrace": "at Program.ThrowSample()",
					},
				})
				_ = sc.WriteRaw(resp)
			case "disassemble":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
					"instructions": []map[string]any{
						{"address": "0x1000", "instruction": "nop", "symbol": "main"},
					},
				})
				_ = sc.WriteRaw(resp)
			case "disconnect":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
				_ = sc.WriteRaw(resp)
				return
			default:
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
				_ = sc.WriteRaw(resp)
			}
		}
	}()

	r := router.New()
	t.Cleanup(func() { r.CloseAll(context.Background()) })
	return New(r, func(BackendConfig) (adapter.Backend, error) {
		return &adapter.PipeBackend{RWC: c1, ID: "capfake"}, nil
	})
}

func TestCapabilityGatedOpsAndHitBreakpointIDs(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Session with full capabilities enabled.
	svcFull := startCapFakeAdapter(t, map[string]any{
		"supportsConfigurationDoneRequest": true,
		"supportsExceptionInfoRequest":     true,
		"supportsExceptionFilterOptions":   true,
		"supportsDisassembleRequest":       true,
		"exceptionBreakpointFilters": []map[string]any{
			{"filter": "all", "label": "All Exceptions"},
		},
	})
	res, err := svcFull.Launch(ctx, LaunchParams{Mode: "binary", Path: "/tmp/a", StopOnEntry: true})
	if err != nil {
		t.Fatalf("Launch full: %v", err)
	}
	if len(res.HitBreakpointIDs) != 2 || res.HitBreakpointIDs[0] == res.HitBreakpointIDs[1] {
		t.Fatalf("expected 2 distinct virtualized hitBreakpointIds, got %+v", res.HitBreakpointIDs)
	}
	if !strings.Contains(res.FormatText(), "bps") {
		t.Fatalf("expected FormatText to include hit breakpoint IDs, got %q", res.FormatText())
	}

	capsText, err := svcFull.Info(ctx, InfoParams{SessionID: FlexInt(res.SessionID), Type: "capabilities"})
	if err != nil || !strings.Contains(capsText, "supportsDisassembleRequest: true") || !strings.Contains(capsText, "exceptionBreakpointFilters: all") {
		t.Fatalf("unexpected capabilities info: %q err=%v", capsText, err)
	}

	exBP, err := svcFull.SetExceptionBreakpoints(ctx, ExceptionBreakpointParams{
		SessionID: FlexInt(res.SessionID),
		Filters:   []string{"all"},
	})
	if err != nil || len(exBP.Breakpoints) != 1 || !exBP.Breakpoints[0].Verified {
		t.Fatalf("SetExceptionBreakpoints: %+v err=%v", exBP, err)
	}

	exInfo, err := svcFull.ExceptionInfo(ctx, ExceptionInfoParams{SessionID: FlexInt(res.SessionID)})
	if err != nil || exInfo.ExceptionID != "System.InvalidOperationException" || !strings.Contains(exInfo.FormatText(), "boom") {
		t.Fatalf("ExceptionInfo: %+v err=%v", exInfo, err)
	}

	dis, err := svcFull.Disassemble(ctx, DisassembleParams{
		SessionID:       FlexInt(res.SessionID),
		MemoryReference: "0x1000",
		ResolveSymbols:  true,
	})
	if err != nil || len(dis.Instructions) != 1 || !strings.Contains(dis.FormatText(), "0x1000: nop <main>") {
		t.Fatalf("Disassemble: %+v err=%v", dis, err)
	}

	// Session with no optional capabilities advertised: must fail loudly.
	svcMin := startCapFakeAdapter(t, map[string]any{
		"supportsConfigurationDoneRequest": true,
	})
	resMin, err := svcMin.Launch(ctx, LaunchParams{Mode: "binary", Path: "/tmp/b", StopOnEntry: true})
	if err != nil {
		t.Fatalf("Launch min: %v", err)
	}
	if _, err := svcMin.SetExceptionBreakpoints(ctx, ExceptionBreakpointParams{
		SessionID: FlexInt(resMin.SessionID),
		Filters:   []string{"all"},
	}); err == nil {
		t.Fatal("expected capability error for SetExceptionBreakpoints")
	}
	if _, err := svcMin.ExceptionInfo(ctx, ExceptionInfoParams{SessionID: FlexInt(resMin.SessionID)}); err == nil {
		t.Fatal("expected capability error for ExceptionInfo")
	}
	if _, err := svcMin.Disassemble(ctx, DisassembleParams{SessionID: FlexInt(resMin.SessionID), MemoryReference: "0x1000"}); err == nil {
		t.Fatal("expected capability error for Disassemble")
	}
}

func TestWorkflowTrustBoundaryAndFastFailAndCore(t *testing.T) {
	t.Run("fast-fail when launch errors before initialized event", func(t *testing.T) {
		c1, c2 := net.Pipe()
		sc := dapwire.NewConn(c2)
		go func() {
			defer sc.Close()
			for {
				env, _, err := sc.ReadEnvelope()
				if err != nil {
					return
				}
				switch env.Command {
				case "initialize":
					resp, _ := dapwire.BuildResponse(1, env.Seq, env.Command, true, "", map[string]any{"supportsConfigurationDoneRequest": true})
					_ = sc.WriteRaw(resp)
				case "launch":
					resp, _ := dapwire.BuildResponse(2, env.Seq, env.Command, false, "missing binary", nil)
					_ = sc.WriteRaw(resp)
					// Never emits initialized event.
				case "disconnect":
					resp, _ := dapwire.BuildResponse(3, env.Seq, env.Command, true, "", nil)
					_ = sc.WriteRaw(resp)
					return
				}
			}
		}()
		r := router.New()
		t.Cleanup(func() { r.CloseAll(context.Background()) })
		svc := New(r, func(BackendConfig) (adapter.Backend, error) {
			return &adapter.PipeBackend{RWC: c1, ID: "failfast"}, nil
		})
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := svc.Launch(ctx, LaunchParams{Mode: "binary", Path: "/nonexistent"})
		if err == nil || !strings.Contains(err.Error(), "missing binary") {
			t.Fatalf("expected immediate 'missing binary' error, got %v", err)
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("fast-fail launch stalled for %v", time.Since(start))
		}
	})

	t.Run("strict handle validation and transactional SetBreakpoints and stale frame on continue", func(t *testing.T) {
		c1, c2 := net.Pipe()
		sc := dapwire.NewConn(c2)
		go func() {
			defer sc.Close()
			var seq int32
			next := func() int32 { seq++; return seq }
			for {
				env, _, err := sc.ReadEnvelope()
				if err != nil {
					return
				}
				switch env.Command {
				case "initialize":
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{"supportsConfigurationDoneRequest": true})
					_ = sc.WriteRaw(resp)
					ev, _ := dapwire.BuildEvent(next(), "initialized", nil)
					_ = sc.WriteRaw(ev)
				case "launch", "configurationDone":
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
					_ = sc.WriteRaw(resp)
					if env.Command == "configurationDone" {
						ev, _ := dapwire.BuildEvent(next(), "stopped", map[string]any{"reason": "entry", "threadId": 1})
						_ = sc.WriteRaw(ev)
					}
				case "continue":
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
					_ = sc.WriteRaw(resp)
					ev, _ := dapwire.BuildEvent(next(), "stopped", map[string]any{"reason": "breakpoint", "threadId": 1})
					_ = sc.WriteRaw(ev)
				case "stackTrace":
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
						"stackFrames": []map[string]any{{"id": 0, "name": "main", "line": 10, "column": 1}},
					})
					_ = sc.WriteRaw(resp)
				case "setBreakpoints":
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, false, "bad source", nil)
					_ = sc.WriteRaw(resp)
				case "disconnect":
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
					_ = sc.WriteRaw(resp)
					return
				default:
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
					_ = sc.WriteRaw(resp)
				}
			}
		}()

		r := router.New()
		t.Cleanup(func() { r.CloseAll(context.Background()) })
		svc := New(r, func(BackendConfig) (adapter.Backend, error) {
			return &adapter.PipeBackend{RWC: c1, ID: "strict"}, nil
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		res, err := svc.Launch(ctx, LaunchParams{Mode: "binary", Path: "/tmp/a", StopOnEntry: true})
		if err != nil {
			t.Fatalf("Launch: %v", err)
		}

		// Explicit frameId: 0 must fail with ErrUnknownID, never silently fall back.
		zero := FlexInt(0)
		if _, err := svc.Context(ctx, ContextParams{SessionID: FlexInt(res.SessionID), FrameID: &zero}); !errors.Is(err, core.ErrUnknownID) {
			t.Fatalf("Context(frameId=0) = %v, want ErrUnknownID", err)
		}
		if _, err := svc.Evaluate(ctx, EvaluateParams{SessionID: FlexInt(res.SessionID), Expression: "1", FrameID: &zero}); !errors.Is(err, core.ErrUnknownID) {
			t.Fatalf("Evaluate(frameId=0) = %v, want ErrUnknownID", err)
		}
		neg := FlexInt(-5)
		if _, err := svc.Context(ctx, ContextParams{SessionID: FlexInt(res.SessionID), ThreadID: neg}); !errors.Is(err, core.ErrUnknownID) {
			t.Fatalf("Context(threadId=-5) = %v, want ErrUnknownID", err)
		}

		// Failed SetBreakpoints must not pollute Info("breakpoints").
		if _, err := svc.SetBreakpoints(ctx, BreakpointParams{SessionID: FlexInt(res.SessionID), File: "/tmp/bad.c", Lines: []int{42}}); err == nil {
			t.Fatal("expected SetBreakpoints failure")
		}
		bpInfo, err := svc.Info(ctx, InfoParams{SessionID: FlexInt(res.SessionID), Type: "breakpoints"})
		if err != nil || strings.Contains(bpInfo, "bad.c") {
			t.Fatalf("failed SetBreakpoints corrupted tracked state: %q err=%v", bpInfo, err)
		}

		// Continue tombstones old frame handles while keeping thread handle valid.
		oldFrame := res.TopFrame.ID
		oldThread := res.ThreadID
		cont, err := svc.Continue(ctx, ContinueParams{SessionID: FlexInt(res.SessionID), ThreadID: FlexInt(oldThread)})
		if err != nil {
			t.Fatalf("Continue: %v", err)
		}
		if cont.TopFrame.ID == oldFrame {
			t.Fatalf("expected fresh frame VirtualID after continue, got same %d", oldFrame)
		}
		oldFV := FlexInt(oldFrame)
		if _, err := svc.Evaluate(ctx, EvaluateParams{SessionID: FlexInt(res.SessionID), Expression: "1", FrameID: &oldFV}); !errors.Is(err, core.ErrStaleEpoch) {
			t.Fatalf("Evaluate(stale frame after continue) = %v, want ErrStaleEpoch", err)
		}
	})

	t.Run("core workflow launches and stops cleanly", func(t *testing.T) {
		svc := startCapFakeAdapter(t, map[string]any{"supportsConfigurationDoneRequest": true})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		res, err := svc.Core(ctx, CoreParams{CoreFilePath: "/tmp/app.core", Path: "/tmp/app"})
		if err != nil {
			t.Fatalf("Core: %v", err)
		}
		if res.SessionID == 0 || res.TopFrame == nil {
			t.Fatalf("unexpected Core result: %+v", res)
		}
		if _, err := svc.Stop(ctx, StopParams{SessionID: FlexInt(res.SessionID)}); err != nil {
			t.Fatalf("Stop core: %v", err)
		}
	})
}

func TestAttachSynthesizesStopWhenAdapterOmitsStoppedEvent(t *testing.T) {
	prevGrace := attachStopGrace
	attachStopGrace = 50 * time.Millisecond
	t.Cleanup(func() { attachStopGrace = prevGrace })

	c1, c2 := net.Pipe()
	sc := dapwire.NewConn(c2)
	go func() {
		defer sc.Close()
		seq := int32(0)
		next := func() int32 {
			seq++
			return seq
		}
		for {
			env, _, err := sc.ReadEnvelope()
			if err != nil {
				return
			}
			switch env.Command {
			case "initialize":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
					"supportsConfigurationDoneRequest": true,
				})
				_ = sc.WriteRaw(resp)
				ev, _ := dapwire.BuildEvent(next(), "initialized", nil)
				_ = sc.WriteRaw(ev)
			case "attach":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
				_ = sc.WriteRaw(resp)
			case "configurationDone":
				// Deliberately omit the initial `stopped` event (matches GDB 17.x attach quirk).
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
				_ = sc.WriteRaw(resp)
			case "threads":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
					"threads": []map[string]any{{"id": 1, "name": "main"}},
				})
				_ = sc.WriteRaw(resp)
			case "stackTrace":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
					"stackFrames": []map[string]any{{"id": 0, "name": "usleep", "line": 12, "column": 1}},
				})
				_ = sc.WriteRaw(resp)
			case "evaluate":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
					"result": "77",
					"type":   "int",
				})
				_ = sc.WriteRaw(resp)
			case "disconnect":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
				_ = sc.WriteRaw(resp)
				return
			default:
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
				_ = sc.WriteRaw(resp)
			}
		}
	}()

	r := router.New()
	t.Cleanup(func() { r.CloseAll(context.Background()) })
	svc := New(r, func(BackendConfig) (adapter.Backend, error) {
		return &adapter.PipeBackend{RWC: c1, ID: "silent-attach"}, nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	start := time.Now()
	res, err := svc.Attach(ctx, AttachParams{
		Debugger:    "gdb",
		ProcessID:   FlexInt(12345),
		Path:        "/tmp/sleeper",
		StopOnEntry: true,
	})
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("Attach took too long: %v", time.Since(start))
	}
	if res.Reason != "attach" || res.ThreadID == 0 || res.TopFrame == nil || res.TopFrame.ID == 0 {
		t.Fatalf("unexpected synthesized attach stop: %+v", res)
	}
	ev, err := svc.Evaluate(ctx, EvaluateParams{
		SessionID:  FlexInt(res.SessionID),
		Expression: "marker",
	})
	if err != nil || ev.Result != "77" {
		t.Fatalf("Evaluate after silent attach: res=%+v err=%v", ev, err)
	}
}
