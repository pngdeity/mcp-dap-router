package workflow

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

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
