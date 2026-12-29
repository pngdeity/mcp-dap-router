package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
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

func TestStartDebuggingSpawnsChildSessionAndInheritsBreakpoints(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var mu sync.Mutex
	spawnCount := 0
	childSawBP := false
	childSawCfg := false
	startDebugRespOK := make(chan bool, 1)

	r := router.New()
	t.Cleanup(func() { r.CloseAll(context.Background()) })
	subID, evCh := r.Subscribe()
	defer r.Unsubscribe(subID)

	svc := New(r, func(BackendConfig) (adapter.Backend, error) {
		mu.Lock()
		spawnCount++
		isParent := spawnCount == 1
		mu.Unlock()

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
				env, raw, err := sc.ReadEnvelope()
				if err != nil {
					return
				}
				if env.Type == "response" && env.Command == "startDebugging" {
					startDebugRespOK <- env.Success
					continue
				}
				switch env.Command {
				case "initialize":
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
						"supportsConfigurationDoneRequest": true,
					})
					_ = sc.WriteRaw(resp)
					ev, _ := dapwire.BuildEvent(next(), "initialized", nil)
					_ = sc.WriteRaw(ev)
				case "launch":
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
					_ = sc.WriteRaw(resp)
				case "attach":
					if !isParent {
						var req struct {
							Arguments map[string]any `json:"arguments"`
						}
						_ = json.Unmarshal(raw, &req)
						if b, ok := req.Arguments["child"].(bool); ok && b {
							mu.Lock()
							childSawCfg = true
							mu.Unlock()
						}
					}
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
					_ = sc.WriteRaw(resp)
				case "setBreakpoints":
					if !isParent {
						var req struct {
							Arguments struct {
								Source struct {
									Path string `json:"path"`
								} `json:"source"`
								Breakpoints []struct {
									Line int `json:"line"`
								} `json:"breakpoints"`
							} `json:"arguments"`
						}
						_ = json.Unmarshal(raw, &req)
						if req.Arguments.Source.Path == "/tmp/parent.c" && len(req.Arguments.Breakpoints) == 1 && req.Arguments.Breakpoints[0].Line == 17 {
							mu.Lock()
							childSawBP = true
							mu.Unlock()
						}
					}
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
						"breakpoints": []map[string]any{{"id": 1, "verified": true, "line": 17}},
					})
					_ = sc.WriteRaw(resp)
				case "configurationDone":
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
					_ = sc.WriteRaw(resp)
					if isParent {
						req, _ := dapwire.BuildRequest(next(), "startDebugging", map[string]any{
							"request":       "attach",
							"configuration": map[string]any{"child": true},
						})
						_ = sc.WriteRaw(req)
					}
					ev, _ := dapwire.BuildEvent(next(), "stopped", map[string]any{"reason": "entry", "threadId": 1})
					_ = sc.WriteRaw(ev)
				case "stackTrace":
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
						"stackFrames": []map[string]any{{"id": 0, "name": "main", "line": 17, "column": 1}},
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
		return &adapter.PipeBackend{RWC: c1, ID: "childtest"}, nil
	})

	parent, err := svc.Launch(ctx, LaunchParams{
		Debugger:    "gdb",
		Mode:        "binary",
		Path:        "/tmp/parent",
		Breakpoints: []BreakpointSpec{{File: "/tmp/parent.c", Line: 17}},
		StopOnEntry: true,
	})
	if err != nil {
		t.Fatalf("Launch parent: %v", err)
	}

	select {
	case ok := <-startDebugRespOK:
		if !ok {
			t.Fatal("parent received success=false for startDebugging")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for startDebugging response on parent")
	}

	var childEvent router.RouterEvent
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-evCh:
			if ev.Event == "child_session_started" {
				childEvent = ev
				goto gotChild
			}
		case <-deadline:
			t.Fatal("timed out waiting for child_session_started event")
		}
	}
gotChild:
	if childEvent.ParentID != parent.SessionID {
		t.Fatalf("expected child_session_started ParentID=%d, got %+v", parent.SessionID, childEvent)
	}
	if r.ParentID(childEvent.ServerID) != parent.SessionID {
		t.Fatalf("Router.ParentID(%d) = %d, want %d", childEvent.ServerID, r.ParentID(childEvent.ServerID), parent.SessionID)
	}

	mu.Lock()
	sawBP, sawCfg := childSawBP, childSawCfg
	mu.Unlock()
	if !sawBP || !sawCfg {
		t.Fatalf("expected child to receive inherited BP and config: sawBP=%t sawCfg=%t", sawBP, sawCfg)
	}
}

func TestUnsupportedReverseRequestRejectedCleanly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	rejCh := make(chan struct {
		success bool
		message string
	}, 1)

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
			if env.Type == "response" && env.Command == "runInTerminal" {
				rejCh <- struct {
					success bool
					message string
				}{success: env.Success, message: env.Message}
				continue
			}
			switch env.Command {
			case "initialize":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
					"supportsConfigurationDoneRequest": true,
				})
				_ = sc.WriteRaw(resp)
				ev, _ := dapwire.BuildEvent(next(), "initialized", nil)
				_ = sc.WriteRaw(ev)
			case "configurationDone":
				req, _ := dapwire.BuildRequest(next(), "runInTerminal", map[string]any{
					"args": []string{"echo", "hi"},
				})
				_ = sc.WriteRaw(req)
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
				_ = sc.WriteRaw(resp)
				ev, _ := dapwire.BuildEvent(next(), "stopped", map[string]any{"reason": "entry", "threadId": 1})
				_ = sc.WriteRaw(ev)
			case "stackTrace":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
					"stackFrames": []map[string]any{{"id": 0, "name": "main", "line": 1, "column": 1}},
				})
				_ = sc.WriteRaw(resp)
			case "evaluate":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{"result": "42"})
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
		return &adapter.PipeBackend{RWC: c1, ID: "revrej"}, nil
	})

	res, err := svc.Launch(ctx, LaunchParams{Mode: "binary", Path: "/tmp/a", StopOnEntry: true})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	select {
	case rej := <-rejCh:
		if rej.success || !strings.Contains(rej.message, "runInTerminal") {
			t.Fatalf("unexpected runInTerminal rejection: %+v", rej)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for runInTerminal rejection")
	}
	ev, err := svc.Evaluate(ctx, EvaluateParams{SessionID: FlexInt(res.SessionID), Expression: "40+2"})
	if err != nil || ev.Result != "42" {
		t.Fatalf("subsequent Evaluate failed after reverse request rejection: res=%+v err=%v", ev, err)
	}
}

func TestConditionalLogpointDataBPAndReadMemoryCapabilityGating(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Minimal adapter with NONE of the optional Milestone 1 capabilities.
	svcMin := startCapFakeAdapter(t, map[string]any{"supportsConfigurationDoneRequest": true})
	minRes, err := svcMin.Launch(ctx, LaunchParams{Mode: "binary", Path: "/tmp/min", StopOnEntry: true})
	if err != nil {
		t.Fatalf("Launch min: %v", err)
	}
	minSID := FlexInt(minRes.SessionID)
	if _, err := svcMin.SetBreakpoints(ctx, BreakpointParams{SessionID: minSID, File: "/tmp/a.c", Lines: []int{10}, Condition: "x==1"}); err == nil {
		t.Fatal("expected conditional breakpoint rejection")
	}
	if _, err := svcMin.SetBreakpoints(ctx, BreakpointParams{SessionID: minSID, File: "/tmp/a.c", Lines: []int{10}, HitCondition: ">=2"}); err == nil {
		t.Fatal("expected hitCondition rejection")
	}
	if _, err := svcMin.SetBreakpoints(ctx, BreakpointParams{SessionID: minSID, File: "/tmp/a.c", Lines: []int{10}, LogMessage: "val={x}"}); err == nil {
		t.Fatal("expected logMessage rejection")
	}
	if _, err := svcMin.DataBreakpointInfo(ctx, DataBreakpointInfoParams{SessionID: minSID, Name: "x"}); err == nil {
		t.Fatal("expected DataBreakpointInfo rejection")
	}
	if _, err := svcMin.SetDataBreakpoints(ctx, SetDataBreakpointsParams{SessionID: minSID, Breakpoints: []DataBreakpointSpec{{DataID: "d1"}}}); err == nil {
		t.Fatal("expected SetDataBreakpoints rejection")
	}
	if _, err := svcMin.ReadMemory(ctx, ReadMemoryParams{SessionID: minSID, MemoryReference: "0x1000", Count: 4}); err == nil {
		t.Fatal("expected ReadMemory rejection")
	}

	// Adapter with all Milestone 1 capabilities EXCEPT supportsDataBreakpointBytes.
	var mu sync.Mutex
	var lastDataInfo map[string]any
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
			env, raw, err := sc.ReadEnvelope()
			if err != nil {
				return
			}
			switch env.Command {
			case "initialize":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
					"supportsConfigurationDoneRequest":  true,
					"supportsConditionalBreakpoints":    true,
					"supportsHitConditionalBreakpoints": true,
					"supportsLogPoints":                 true,
					"supportsDataBreakpoints":           true,
					"supportsReadMemoryRequest":         true,
				})
				_ = sc.WriteRaw(resp)
				ev, _ := dapwire.BuildEvent(next(), "initialized", nil)
				_ = sc.WriteRaw(ev)
			case "configurationDone":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
				_ = sc.WriteRaw(resp)
				ev, _ := dapwire.BuildEvent(next(), "stopped", map[string]any{"reason": "entry", "threadId": 1})
				_ = sc.WriteRaw(ev)
			case "stackTrace":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
					"stackFrames": []map[string]any{{"id": 0, "name": "main", "line": 10, "column": 1}},
				})
				_ = sc.WriteRaw(resp)
			case "scopes":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
					"scopes": []map[string]any{{"name": "Locals", "variablesReference": 9}},
				})
				_ = sc.WriteRaw(resp)
			case "variables":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
					"variables": []map[string]any{{"name": "x", "value": "1", "variablesReference": 0}},
				})
				_ = sc.WriteRaw(resp)
			case "setBreakpoints":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
					"breakpoints": []map[string]any{{"id": 3, "verified": true, "line": 10}},
				})
				_ = sc.WriteRaw(resp)
			case "dataBreakpointInfo":
				var req struct {
					Arguments map[string]any `json:"arguments"`
				}
				_ = json.Unmarshal(raw, &req)
				mu.Lock()
				lastDataInfo = req.Arguments
				mu.Unlock()
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
					"dataId":      "wp:x",
					"description": "x write",
					"accessTypes": []string{"write", "readWrite"},
					"canPersist":  false,
				})
				_ = sc.WriteRaw(resp)
			case "setDataBreakpoints":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
					"breakpoints": []map[string]any{{"id": 4, "verified": true}},
				})
				_ = sc.WriteRaw(resp)
			case "readMemory":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
					"address":         "0x2000",
					"data":            "RDMiEQ==",
					"unreadableBytes": 4,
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
	svcFull := New(r, func(BackendConfig) (adapter.Backend, error) {
		return &adapter.PipeBackend{RWC: c1, ID: "m1full"}, nil
	})
	fullRes, err := svcFull.Launch(ctx, LaunchParams{Mode: "binary", Path: "/tmp/full", StopOnEntry: true, FullContext: true})
	if err != nil {
		t.Fatalf("Launch full: %v", err)
	}
	sid := FlexInt(fullRes.SessionID)

	if _, err := svcFull.SetBreakpoints(ctx, BreakpointParams{
		SessionID:    sid,
		File:         "/tmp/a.c",
		Lines:        []int{10},
		Condition:    "x == 1",
		HitCondition: ">=2",
		LogMessage:   "hit {x}",
	}); err != nil {
		t.Fatalf("SetBreakpoints conditional: %v", err)
	}
	bpInfo, err := svcFull.Info(ctx, InfoParams{SessionID: sid, Type: "breakpoints"})
	if err != nil || !strings.Contains(bpInfo, "when x == 1") || !strings.Contains(bpInfo, "hit >=2") || !strings.Contains(bpInfo, "log hit {x}") {
		t.Fatalf("unexpected Info(breakpoints): %q err=%v", bpInfo, err)
	}

	// supportsDataBreakpointBytes is false, so asAddress/bytes must be rejected.
	if _, err := svcFull.DataBreakpointInfo(ctx, DataBreakpointInfoParams{SessionID: sid, Name: "0x2000", AsAddress: true}); err == nil {
		t.Fatal("expected supportsDataBreakpointBytes rejection for asAddress")
	}
	if _, err := svcFull.DataBreakpointInfo(ctx, DataBreakpointInfoParams{SessionID: sid, Name: "x", Bytes: 4}); err == nil {
		t.Fatal("expected supportsDataBreakpointBytes rejection for bytes")
	}

	// Explicit frameId (raw 0 behind VirtualID) and variablesReference (raw 9 behind VirtualID).
	frameVID := FlexInt(fullRes.TopFrame.ID)
	scopeVID := FlexInt(fullRes.Context.Scopes[0].VariablesReference)
	di, err := svcFull.DataBreakpointInfo(ctx, DataBreakpointInfoParams{
		SessionID:          sid,
		Name:               "x",
		FrameID:            &frameVID,
		VariablesReference: &scopeVID,
	})
	if err != nil || !di.Available || di.DataID != "wp:x" {
		t.Fatalf("DataBreakpointInfo: %+v err=%v", di, err)
	}
	mu.Lock()
	gotFrame, hasFrame := lastDataInfo["frameId"].(float64)
	gotRef, hasRef := lastDataInfo["variablesReference"].(float64)
	mu.Unlock()
	if !hasFrame || gotFrame != 0 || !hasRef || gotRef != 9 {
		t.Fatalf("expected raw frameId=0 and variablesReference=9, got %#v", lastDataInfo)
	}

	// Invalid accessType rejected.
	if _, err := svcFull.SetDataBreakpoints(ctx, SetDataBreakpointsParams{
		SessionID:   sid,
		Breakpoints: []DataBreakpointSpec{{DataID: "wp:x", AccessType: "execute"}},
	}); err == nil {
		t.Fatal("expected invalid accessType error")
	}
	dbpRes, err := svcFull.SetDataBreakpoints(ctx, SetDataBreakpointsParams{
		SessionID:   sid,
		Breakpoints: []DataBreakpointSpec{{DataID: "wp:x", AccessType: "write"}},
	})
	if err != nil || len(dbpRes.Breakpoints) != 1 || !dbpRes.Breakpoints[0].Verified {
		t.Fatalf("SetDataBreakpoints: %+v err=%v", dbpRes, err)
	}

	mem, err := svcFull.ReadMemory(ctx, ReadMemoryParams{SessionID: sid, MemoryReference: "0x2000", Count: 4})
	if err != nil || mem.ByteCount != 4 || mem.UnreadableBytes != 4 || !strings.Contains(mem.HexDump, "44 33 22 11") {
		t.Fatalf("ReadMemory: %+v err=%v", mem, err)
	}
}

type fakeDelegatingBackend struct {
	*adapter.PipeBackend
	isChild     bool
	childCreate func() (adapter.Backend, error)
}

func (f *fakeDelegatingBackend) DelegatesToChild() bool { return !f.isChild }
func (f *fakeDelegatingBackend) ChildBackend(_ map[string]any) (adapter.Backend, error) {
	return f.childCreate()
}

func TestDelegatingBackendLaunchReturnsChildAndStopCleansParent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	makeChild := func() (adapter.Backend, error) {
		c1, c2 := net.Pipe()
		sc := dapwire.NewConn(c2)
		go func() {
			defer sc.Close()
			seq := int32(0)
			next := func() int32 { seq++; return seq }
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
				case "configurationDone":
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
					_ = sc.WriteRaw(resp)
					ev, _ := dapwire.BuildEvent(next(), "stopped", map[string]any{"reason": "breakpoint", "threadId": 1})
					_ = sc.WriteRaw(ev)
				case "stackTrace":
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
						"stackFrames": []map[string]any{{"id": 0, "name": "childMain", "line": 4, "column": 1}},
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
		return &fakeDelegatingBackend{
			PipeBackend: &adapter.PipeBackend{RWC: c1, ID: "pwa-node"},
			isChild:     true,
		}, nil
	}

	r := router.New()
	t.Cleanup(func() { r.CloseAll(context.Background()) })
	svc := New(r, func(BackendConfig) (adapter.Backend, error) {
		p1, p2 := net.Pipe()
		sc := dapwire.NewConn(p2)
		go func() {
			defer sc.Close()
			seq := int32(0)
			next := func() int32 { seq++; return seq }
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
				case "configurationDone":
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
					_ = sc.WriteRaw(resp)
					req, _ := dapwire.BuildRequest(next(), "startDebugging", map[string]any{
						"request":       "launch",
						"configuration": map[string]any{"__pendingTargetId": "target-1"},
					})
					_ = sc.WriteRaw(req)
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
		return &fakeDelegatingBackend{
			PipeBackend: &adapter.PipeBackend{RWC: p1, ID: "pwa-node"},
			childCreate: makeChild,
		}, nil
	})

	res, err := svc.Launch(ctx, LaunchParams{
		Debugger:    "node",
		Mode:        "source",
		Path:        "/tmp/app.js",
		Breakpoints: []BreakpointSpec{{File: "/tmp/app.js", Line: 4}},
	})
	if err != nil {
		t.Fatalf("delegated Launch: %v", err)
	}
	if res.TopFrame == nil || res.TopFrame.Name != "childMain" {
		t.Fatalf("expected delegated stop on childMain, got %+v", res)
	}
	if r.ParentID(res.SessionID) == 0 {
		t.Fatalf("expected delegated child session %d to have a parent", res.SessionID)
	}
	if _, err := svc.Restart(ctx, RestartParams{SessionID: FlexInt(res.SessionID)}); err == nil || !strings.Contains(err.Error(), "delegated") {
		t.Fatalf("expected clear error restarting delegated child session, got %v", err)
	}
	if _, err := svc.Stop(ctx, StopParams{SessionID: FlexInt(res.SessionID)}); err != nil {
		t.Fatalf("Stop delegated child: %v", err)
	}
	if remaining := svc.ListSessions(); len(remaining) != 0 {
		t.Fatalf("expected parent bootstrap session cleaned up, remaining=%+v", remaining)
	}
}

func TestSourceRequestVirtualizesAndEnforcesKindEpochAndIsolation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var mu sync.Mutex
	var lastSourceArgs map[string]any
	var lastSetBPSource map[string]any
	setBPCalls := 0
	var setBPWithRefOnRestart bool

	makeBackend := func(id string) adapter.Backend {
		c1, c2 := net.Pipe()
		sc := dapwire.NewConn(c2)
		go func() {
			defer sc.Close()
			seq := int32(0)
			next := func() int32 { seq++; return seq }
			for {
				env, raw, err := sc.ReadEnvelope()
				if err != nil {
					return
				}
				switch env.Command {
				case "initialize":
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
						"supportsConfigurationDoneRequest": true,
						"supportsLoadedSourcesRequest":     true,
					})
					_ = sc.WriteRaw(resp)
					ev, _ := dapwire.BuildEvent(next(), "initialized", nil)
					_ = sc.WriteRaw(ev)
				case "configurationDone":
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
					_ = sc.WriteRaw(resp)
					ev, _ := dapwire.BuildEvent(next(), "stopped", map[string]any{"reason": "entry", "threadId": 1})
					_ = sc.WriteRaw(ev)
				case "continue":
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{"allThreadsContinued": true})
					_ = sc.WriteRaw(resp)
					ev, _ := dapwire.BuildEvent(next(), "stopped", map[string]any{"reason": "step", "threadId": 1})
					_ = sc.WriteRaw(ev)
				case "stackTrace":
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
						"stackFrames": []map[string]any{{
							"id": 0, "name": "virtualFn", "line": 3, "column": 1,
							"source": map[string]any{"name": "gen.js", "sourceReference": 42},
						}},
					})
					_ = sc.WriteRaw(resp)
				case "loadedSources":
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
						"sources": []map[string]any{
							{"name": "gen.js", "sourceReference": 42},
							{"path": "/disk.js", "sourceReference": 0},
						},
					})
					_ = sc.WriteRaw(resp)
				case "source":
					var req struct {
						Arguments map[string]any `json:"arguments"`
					}
					_ = json.Unmarshal(raw, &req)
					mu.Lock()
					lastSourceArgs = req.Arguments
					mu.Unlock()
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
						"content":  "line1\nline2\nconst answer = 42;\nline4\nline5\n",
						"mimeType": "text/javascript",
					})
					_ = sc.WriteRaw(resp)
				case "setBreakpoints":
					var req struct {
						Arguments struct {
							Source      map[string]any   `json:"source"`
							Breakpoints []map[string]any `json:"breakpoints"`
						} `json:"arguments"`
					}
					_ = json.Unmarshal(raw, &req)
					mu.Lock()
					setBPCalls++
					lastSetBPSource = req.Arguments.Source
					if setBPCalls > 1 && req.Arguments.Source["sourceReference"] != nil {
						setBPWithRefOnRestart = true
					}
					mu.Unlock()
					respBPs := make([]map[string]any, 0, len(req.Arguments.Breakpoints))
					for i, bp := range req.Arguments.Breakpoints {
						respBPs = append(respBPs, map[string]any{
							"id":       10 + i,
							"verified": true,
							"line":     bp["line"],
							"source":   map[string]any{"name": "gen.js", "sourceReference": 42},
						})
					}
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{"breakpoints": respBPs})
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
		return &adapter.PipeBackend{RWC: c1, ID: id}
	}

	r := router.New()
	t.Cleanup(func() { r.CloseAll(context.Background()) })
	svc := New(r, func(BackendConfig) (adapter.Backend, error) {
		return makeBackend("src-fake"), nil
	})

	s1Res, err := svc.Launch(ctx, LaunchParams{Mode: "source", Path: "/tmp/a.js", StopOnEntry: true, FullContext: true})
	if err != nil {
		t.Fatalf("Launch s1: %v", err)
	}
	s2Res, err := svc.Launch(ctx, LaunchParams{Mode: "source", Path: "/tmp/b.js", StopOnEntry: true})
	if err != nil {
		t.Fatalf("Launch s2: %v", err)
	}
	sid1 := FlexInt(s1Res.SessionID)
	sid2 := FlexInt(s2Res.SessionID)

	srcVID := s1Res.TopFrame.SourceReference
	if srcVID == 0 || srcVID == 42 {
		t.Fatalf("expected virtualized SourceReference != 0 and != 42, got %d", srcVID)
	}
	if !strings.Contains(strings.Join(s1Res.TopFrame.Snippet, "\n"), "const answer = 42;") {
		t.Fatalf("expected auto-populated snippet from DAP source, got %+v", s1Res.TopFrame.Snippet)
	}

	info, err := svc.Info(ctx, InfoParams{SessionID: sid1, Type: "sources"})
	if err != nil {
		t.Fatalf("Info(sources): %v", err)
	}
	if !strings.Contains(info, "[src ") || !strings.Contains(info, "gen.js") || strings.Contains(info, "] /disk.js") {
		t.Fatalf("unexpected Info(sources) output: %q", info)
	}

	// Windowed Source request sends raw 42 in both fields.
	srcRes, err := svc.Source(ctx, SourceParams{
		SessionID:       sid1,
		SourceReference: FlexInt(srcVID),
		StartLine:       2,
		LineCount:       2,
	})
	if err != nil {
		t.Fatalf("Source windowed: %v", err)
	}
	if srcRes.StartLine != 2 || srcRes.EndLine != 3 || srcRes.TotalLines != 5 || !srcRes.Truncated || srcRes.MimeType != "text/javascript" {
		t.Fatalf("unexpected SourceResult: %+v", srcRes)
	}
	mu.Lock()
	gotTopRef, _ := lastSourceArgs["sourceReference"].(float64)
	nestedSrc, _ := lastSourceArgs["source"].(map[string]any)
	gotNestedRef, _ := nestedSrc["sourceReference"].(float64)
	mu.Unlock()
	if gotTopRef != 42 || gotNestedRef != 42 {
		t.Fatalf("expected raw sourceReference=42 in both arguments and arguments.source, got %#v", lastSourceArgs)
	}

	// Path-only source request succeeds; missing both fails.
	if _, err := svc.Source(ctx, SourceParams{SessionID: sid1, Path: "/disk.js"}); err != nil {
		t.Fatalf("Source(path only): %v", err)
	}
	if _, err := svc.Source(ctx, SourceParams{SessionID: sid1}); err == nil {
		t.Fatal("expected error when both sourceReference and path are omitted")
	}

	// Cross-session isolation, KindMismatch, and unknown ID rejection.
	if _, err := svc.Source(ctx, SourceParams{SessionID: sid2, SourceReference: FlexInt(srcVID)}); err == nil || !strings.Contains(err.Error(), "belongs to session") {
		t.Fatalf("expected cross-session isolation error, got %v", err)
	}
	if _, err := svc.Source(ctx, SourceParams{SessionID: sid1, SourceReference: FlexInt(s1Res.TopFrame.ID)}); !errors.Is(err, router.ErrKindMismatch) {
		t.Fatalf("expected ErrKindMismatch for frame handle, got %v", err)
	}
	if _, err := svc.Source(ctx, SourceParams{SessionID: sid1, SourceReference: 999999}); !errors.Is(err, core.ErrUnknownID) {
		t.Fatalf("expected ErrUnknownID for bogus handle, got %v", err)
	}
	if _, err := svc.Source(ctx, SourceParams{SessionID: sid1, SourceReference: -5}); !errors.Is(err, core.ErrUnknownID) {
		t.Fatalf("expected ErrUnknownID for negative handle, got %v", err)
	}

	// SetBreakpoints with SourceReference sends raw 42 and is NOT replayed on Restart.
	bpRes, err := svc.SetBreakpoints(ctx, BreakpointParams{
		SessionID:       sid1,
		SourceReference: FlexInt(srcVID),
		Lines:           []int{3},
	})
	if err != nil {
		t.Fatalf("SetBreakpoints(sourceRef): %v", err)
	}
	if len(bpRes.Breakpoints) != 1 || bpRes.Breakpoints[0].SourceReference != srcVID {
		t.Fatalf("expected breakpoint SourceReference=%d, got %+v", srcVID, bpRes)
	}
	mu.Lock()
	bpRawRef, _ := lastSetBPSource["sourceReference"].(float64)
	mu.Unlock()
	if bpRawRef != 42 {
		t.Fatalf("expected raw source.sourceReference=42 in setBreakpoints, got %#v", lastSetBPSource)
	}

	// KindSource survives Continue (session-scoped).
	if _, err := svc.Continue(ctx, ContinueParams{SessionID: sid1}); err != nil {
		t.Fatalf("Continue: %v", err)
	}
	if _, err := svc.Source(ctx, SourceParams{SessionID: sid1, SourceReference: FlexInt(srcVID)}); err != nil {
		t.Fatalf("expected KindSource handle valid after Continue, got %v", err)
	}

	// Restart bumps epoch, retires old srcVID with ErrStaleEpoch, and does NOT replay sourceReference BP.
	if _, err := svc.Restart(ctx, RestartParams{SessionID: sid1}); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	if _, err := svc.Source(ctx, SourceParams{SessionID: sid1, SourceReference: FlexInt(srcVID)}); !errors.Is(err, core.ErrStaleEpoch) {
		t.Fatalf("expected ErrStaleEpoch after Restart, got %v", err)
	}
	mu.Lock()
	replayed := setBPWithRefOnRestart
	mu.Unlock()
	if replayed {
		t.Fatal("sourceReference breakpoint was replayed across Restart")
	}
}
