package workflow

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pngdeity/mcp-dap-router/internal/shell/adapter"
	"github.com/pngdeity/mcp-dap-router/internal/shell/dapwire"
	"github.com/pngdeity/mcp-dap-router/internal/shell/router"
)

func probeFakeFactory(t *testing.T, stopOnException bool, varCount int, failEval bool) (BackendFactory, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var sawExcFilters []string
	return func(cfg BackendConfig) (adapter.Backend, error) {
		c1, c2 := net.Pipe()
		sc := dapwire.NewConn(c2)
		go func() {
			defer sc.Close()
			var evSeq int32 = 100
			var respSeq int32 = 1
			sendResp := func(reqSeq int32, cmd string, ok bool, msg string, body any) {
				respSeq++
				b, _ := dapwire.BuildResponse(respSeq, reqSeq, cmd, ok, msg, body)
				_ = sc.WriteRaw(b)
			}
			sendEvent := func(name string, body any) {
				evSeq++
				b, _ := dapwire.BuildEvent(evSeq, name, body)
				_ = sc.WriteRaw(b)
			}
			for {
				env, raw, err := sc.ReadEnvelope()
				if err != nil {
					return
				}
				switch env.Command {
				case "initialize":
					sendResp(env.Seq, env.Command, true, "", map[string]any{
						"supportsConfigurationDoneRequest": true,
						"supportsExceptionInfoRequest":     true,
						"supportsExceptionFilterOptions":   true,
						"exceptionBreakpointFilters":       []map[string]any{{"filter": "uncaught", "label": "Uncaught"}},
					})
					sendEvent("initialized", nil)
				case "launch", "attach":
					sendResp(env.Seq, env.Command, true, "", nil)
				case "setExceptionBreakpoints":
					var req struct {
						Arguments struct {
							Filters []string `json:"filters"`
						} `json:"arguments"`
					}
					_ = json.Unmarshal(raw, &req)
					mu.Lock()
					sawExcFilters = append([]string(nil), req.Arguments.Filters...)
					mu.Unlock()
					sendResp(env.Seq, env.Command, true, "", map[string]any{"breakpoints": []any{}})
				case "configurationDone":
					sendResp(env.Seq, env.Command, true, "", nil)
					if stopOnException {
						sendEvent("stopped", map[string]any{"reason": "exception", "threadId": 1})
					} else {
						sendEvent("stopped", map[string]any{"reason": "breakpoint", "threadId": 1})
					}
				case "exceptionInfo":
					sendResp(env.Seq, env.Command, true, "", map[string]any{
						"exceptionId": "RuntimeError",
						"description": "boom",
						"breakMode":   "unhandled",
						"details":     map[string]any{"typeName": "RuntimeError", "message": "boom"},
					})
				case "stackTrace":
					sendResp(env.Seq, env.Command, true, "", map[string]any{
						"stackFrames": []map[string]any{{"id": 0, "name": "work", "line": 42, "column": 1}},
					})
				case "scopes":
					sendResp(env.Seq, env.Command, true, "", map[string]any{
						"scopes": []map[string]any{{"name": "Locals", "variablesReference": 7}},
					})
				case "variables":
					vars := make([]map[string]any, 0, varCount)
					for i := 0; i < varCount; i++ {
						vars = append(vars, map[string]any{"name": "v" + string(rune('a'+(i%26))), "value": "1", "type": "int"})
					}
					sendResp(env.Seq, env.Command, true, "", map[string]any{"variables": vars})
				case "evaluate":
					var req struct {
						Arguments struct {
							Expression string `json:"expression"`
						} `json:"arguments"`
					}
					_ = json.Unmarshal(raw, &req)
					if failEval && req.Arguments.Expression == "bad" {
						sendResp(env.Seq, env.Command, false, "cannot evaluate bad", nil)
					} else {
						sendResp(env.Seq, env.Command, true, "", map[string]any{"result": "42", "type": "int"})
					}
				case "disconnect":
					sendResp(env.Seq, env.Command, true, "", nil)
					return
				default:
					sendResp(env.Seq, env.Command, true, "", nil)
				}
			}
		}()
		return &adapter.PipeBackend{RWC: c1, ID: "probe-fake", Cwd: cfg.Cwd}, nil
	}, &sawExcFilters
}

func TestProbeTruncationExceptionFiltersEvalIsolationAndCleanup(t *testing.T) {
	factory, excFilters := probeFakeFactory(t, true, 12, true)
	r := router.New()
	svc := New(r, factory)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := svc.Probe(ctx, ProbeParams{
		Debugger:         "gdb",
		Mode:             "binary",
		Path:             "/tmp/fake",
		ExceptionFilters: []string{"uncaught"},
		Expressions:      []string{"good", "bad"},
		MaxFrames:        5,
		MaxVarsPerScope:  4,
	})
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if len(r.ListSessions()) != 0 {
		t.Fatalf("expected 0 active sessions after Probe, got %+v", r.ListSessions())
	}
	if len(*excFilters) != 1 || (*excFilters)[0] != "uncaught" {
		t.Fatalf("expected exception filter 'uncaught' before configurationDone, got %v", *excFilters)
	}
	if res.Exception == nil || res.Exception.ExceptionID != "RuntimeError" {
		t.Fatalf("expected ExceptionInfo captured on exception stop, got %+v", res.Exception)
	}
	if len(res.Scopes) != 1 || len(res.Scopes[0].Variables) != 4 {
		t.Fatalf("expected Locals truncated to 4 vars, got %+v", res.Scopes)
	}
	if len(res.TruncatedScopes) != 1 || res.TruncatedScopes[0] != "Locals" {
		t.Fatalf("expected TruncatedScopes=[Locals], got %v", res.TruncatedScopes)
	}
	if len(res.Evaluations) != 2 {
		t.Fatalf("expected 2 evaluations, got %+v", res.Evaluations)
	}
	if res.Evaluations[0].Result != "42" || res.Evaluations[0].Error != "" {
		t.Fatalf("expected first eval success=42, got %+v", res.Evaluations[0])
	}
	if !strings.Contains(res.Evaluations[1].Error, "cannot evaluate bad") {
		t.Fatalf("expected second eval error captured without failing Probe, got %+v", res.Evaluations[1])
	}
	if text := res.FormatText(); !strings.Contains(text, "Truncated scopes: Locals") || !strings.Contains(text, "bad => ERROR:") {
		t.Fatalf("unexpected FormatText:\n%s", text)
	}
}

func TestProbeFrameSelection(t *testing.T) {
	factory := func(cfg BackendConfig) (adapter.Backend, error) {
		c1, c2 := net.Pipe()
		sc := dapwire.NewConn(c2)
		go func() {
			defer sc.Close()
			var evSeq int32 = 100
			var respSeq int32 = 1
			sendResp := func(reqSeq int32, cmd string, ok bool, msg string, body any) {
				respSeq++
				b, _ := dapwire.BuildResponse(respSeq, reqSeq, cmd, ok, msg, body)
				_ = sc.WriteRaw(b)
			}
			for {
				env, raw, err := sc.ReadEnvelope()
				if err != nil {
					return
				}
				switch env.Command {
				case "initialize":
					sendResp(env.Seq, env.Command, true, "", map[string]any{"supportsConfigurationDoneRequest": true})
					evSeq++
					ev, _ := dapwire.BuildEvent(evSeq, "initialized", nil)
					_ = sc.WriteRaw(ev)
				case "configurationDone":
					sendResp(env.Seq, env.Command, true, "", nil)
					evSeq++
					ev, _ := dapwire.BuildEvent(evSeq, "stopped", map[string]any{"reason": "pause", "threadId": 1})
					_ = sc.WriteRaw(ev)
				case "stackTrace":
					sendResp(env.Seq, env.Command, true, "", map[string]any{
						"stackFrames": []map[string]any{
							{"id": 0, "name": "clock_nanosleep", "line": 0, "column": 0},
							{"id": 1, "name": "wait_loop", "line": 18, "column": 1},
							{"id": 2, "name": "main", "line": 27, "column": 1},
						},
					})
				case "scopes":
					var req struct {
						Arguments struct {
							FrameID int `json:"frameId"`
						} `json:"arguments"`
					}
					_ = json.Unmarshal(raw, &req)
					if req.Arguments.FrameID == 1 {
						sendResp(env.Seq, env.Command, true, "", map[string]any{
							"scopes": []map[string]any{{"name": "WaitLocals", "variablesReference": 9}},
						})
					} else {
						sendResp(env.Seq, env.Command, true, "", map[string]any{
							"scopes": []map[string]any{{"name": "SleepLocals", "variablesReference": 7}},
						})
					}
				case "variables":
					sendResp(env.Seq, env.Command, true, "", map[string]any{
						"variables": []map[string]any{{"name": "secret", "value": "TOK-OK", "type": "char*"}},
					})
				case "evaluate":
					var req struct {
						Arguments struct {
							FrameID int `json:"frameId"`
						} `json:"arguments"`
					}
					_ = json.Unmarshal(raw, &req)
					if req.Arguments.FrameID == 1 {
						sendResp(env.Seq, env.Command, true, "", map[string]any{"result": "TOK-OK", "type": "char*"})
					} else {
						sendResp(env.Seq, env.Command, false, "wrong frame", nil)
					}
				case "disconnect":
					sendResp(env.Seq, env.Command, true, "", nil)
					return
				default:
					sendResp(env.Seq, env.Command, true, "", nil)
				}
			}
		}()
		return &adapter.PipeBackend{RWC: c1, ID: "probe-frame", Cwd: cfg.Cwd}, nil
	}

	r := router.New()
	svc := New(r, factory)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// By FrameName.
	res, err := svc.Probe(ctx, ProbeParams{
		Debugger:    "gdb",
		Mode:        "binary",
		Path:        "/tmp/fake",
		FrameName:   "wait_loop",
		Expressions: []string{"secret"},
	})
	if err != nil {
		t.Fatalf("Probe FrameName: %v", err)
	}
	if res.SelectedFrameIndex != 1 {
		t.Fatalf("expected SelectedFrameIndex=1, got %d", res.SelectedFrameIndex)
	}
	if len(res.Scopes) != 1 || res.Scopes[0].Name != "WaitLocals" {
		t.Fatalf("expected WaitLocals scope for frame 1, got %+v", res.Scopes)
	}
	if len(res.Evaluations) != 1 || res.Evaluations[0].Result != "TOK-OK" {
		t.Fatalf("expected secret=TOK-OK evaluated in frame 1, got %+v", res.Evaluations)
	}

	// By FrameIndex.
	idx := FlexInt(1)
	resIdx, err := svc.Probe(ctx, ProbeParams{
		Debugger:    "gdb",
		Mode:        "binary",
		Path:        "/tmp/fake",
		FrameIndex:  &idx,
		Expressions: []string{"secret"},
	})
	if err != nil || resIdx.SelectedFrameIndex != 1 || resIdx.Evaluations[0].Result != "TOK-OK" {
		t.Fatalf("Probe FrameIndex: res=%+v err=%v", resIdx, err)
	}

	// Missing FrameName returns clean error and still cleans up.
	if _, err := svc.Probe(ctx, ProbeParams{
		Debugger:  "gdb",
		Mode:      "binary",
		Path:      "/tmp/fake",
		FrameName: "does_not_exist",
	}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not found error for missing frameName, got %v", err)
	}
	if len(r.ListSessions()) != 0 {
		t.Fatalf("expected 0 active sessions after failed FrameName probe, got %+v", r.ListSessions())
	}
}

func TestProbeCleansUpOnContextError(t *testing.T) {
	factory := func(cfg BackendConfig) (adapter.Backend, error) {
		c1, c2 := net.Pipe()
		sc := dapwire.NewConn(c2)
		go func() {
			defer sc.Close()
			var evSeq int32 = 100
			var respSeq int32 = 1
			for {
				env, _, err := sc.ReadEnvelope()
				if err != nil {
					return
				}
				respSeq++
				switch env.Command {
				case "initialize":
					b, _ := dapwire.BuildResponse(respSeq, env.Seq, env.Command, true, "", map[string]any{"supportsConfigurationDoneRequest": true})
					_ = sc.WriteRaw(b)
					evSeq++
					ev, _ := dapwire.BuildEvent(evSeq, "initialized", nil)
					_ = sc.WriteRaw(ev)
				case "configurationDone":
					b, _ := dapwire.BuildResponse(respSeq, env.Seq, env.Command, true, "", nil)
					_ = sc.WriteRaw(b)
					evSeq++
					ev, _ := dapwire.BuildEvent(evSeq, "stopped", map[string]any{"reason": "entry", "threadId": 1})
					_ = sc.WriteRaw(ev)
				case "stackTrace":
					b, _ := dapwire.BuildResponse(respSeq, env.Seq, env.Command, false, "stack failed", nil)
					_ = sc.WriteRaw(b)
				case "disconnect":
					b, _ := dapwire.BuildResponse(respSeq, env.Seq, env.Command, true, "", nil)
					_ = sc.WriteRaw(b)
					return
				default:
					b, _ := dapwire.BuildResponse(respSeq, env.Seq, env.Command, true, "", nil)
					_ = sc.WriteRaw(b)
				}
			}
		}()
		return &adapter.PipeBackend{RWC: c1, ID: "probe-err", Cwd: cfg.Cwd}, nil
	}

	r := router.New()
	svc := New(r, factory)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := svc.Probe(ctx, ProbeParams{Debugger: "gdb", Mode: "binary", Path: "/tmp/fail"}); err == nil {
		t.Fatal("expected Probe error when stackTrace fails")
	}
	if len(r.ListSessions()) != 0 {
		t.Fatalf("expected 0 active sessions after failed Probe, got %+v", r.ListSessions())
	}
}

func TestProbeGDBEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("gdb"); err != nil {
		t.Skip("gdb not found in PATH")
	}
	if _, err := exec.LookPath("cc"); err != nil {
		t.Skip("cc not found in PATH")
	}

	dir := t.TempDir()
	srcPath := filepath.Join(dir, "loop.c")
	binPath := filepath.Join(dir, "loop")
	src := `#include <stdio.h>
int main(void) {
    int acc = 0;
    for (int i = 0; i < 1000; i++) {
        acc += i;
    }
    printf("ACC=%d\n", acc);
    return 0;
}
`
	if err := os.WriteFile(srcPath, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("cc", "-g", "-O0", "-o", binPath, srcPath).CombinedOutput(); err != nil {
		t.Fatalf("compile loop.c: %v\n%s", err, out)
	}

	r := router.New()
	svc := New(r, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	res, err := svc.Probe(ctx, ProbeParams{
		Debugger:    "gdb",
		Mode:        "binary",
		Path:        binPath,
		Cwd:         dir,
		Breakpoints: []BreakpointSpec{{File: srcPath, Line: 5, Condition: "i == 42"}},
		Expressions: []string{"i", "acc"},
	})
	if err != nil {
		t.Fatalf("Probe gdb: %v", err)
	}
	if len(r.ListSessions()) != 0 {
		t.Fatalf("expected 0 sessions left after GDB probe, got %+v", r.ListSessions())
	}
	if res.Terminated || len(res.Frames) == 0 || res.Frames[0].Line != 5 {
		t.Fatalf("expected stop at loop.c:5, got %+v", res)
	}
	if len(res.Evaluations) != 2 || res.Evaluations[0].Result != "42" || res.Evaluations[1].Result != "861" {
		t.Fatalf("expected i=42, acc=861, got %+v", res.Evaluations)
	}
}

func TestProbeBunEndToEnd(t *testing.T) {
	bunDAPPath := requireBunAndBunDAP(t)
	dir := t.TempDir()
	script := filepath.Join(dir, "probe.ts")
	src := `function calc(n: number): number {
  const doubled: number = n * 2;
  const shifted: number = doubled + 7;
  return shifted;
}
console.log(calc(15));
`
	if err := os.WriteFile(script, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	r := router.New()
	svc := New(r, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	res, err := svc.Probe(ctx, ProbeParams{
		Debugger:    "bun",
		Mode:        "source",
		Path:        script,
		Cwd:         dir,
		BunDAPPath:  bunDAPPath,
		Breakpoints: []BreakpointSpec{{File: script, Line: 3}},
		Expressions: []string{"doubled", "n"},
	})
	if err != nil {
		t.Fatalf("Probe bun: %v", err)
	}
	if len(r.ListSessions()) != 0 {
		t.Fatalf("expected 0 sessions left after Bun probe, got %+v", r.ListSessions())
	}
	if res.Terminated || len(res.Frames) == 0 || res.Frames[0].Line != 3 {
		t.Fatalf("expected stop at probe.ts:3, got %+v", res)
	}
	if len(res.Evaluations) != 2 || res.Evaluations[0].Result != "30" || res.Evaluations[1].Result != "15" {
		t.Fatalf("expected doubled=30, n=15, got %+v", res.Evaluations)
	}
}
