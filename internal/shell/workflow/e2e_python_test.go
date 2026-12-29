package workflow

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pngdeity/mcp-dap-router/internal/core"
	"github.com/pngdeity/mcp-dap-router/internal/shell/adapter"
	"github.com/pngdeity/mcp-dap-router/internal/shell/router"
)

func requireDebugpy(t *testing.T) string {
	t.Helper()
	pyPath, err := adapter.ResolveDebugpyPython("")
	if err != nil {
		t.Skipf("debugpy not available: %v", err)
	}
	return pyPath
}

func TestPythonDebugpyEndToEnd(t *testing.T) {
	pyPath := requireDebugpy(t)
	tmp := t.TempDir()
	src := filepath.Join(tmp, "app.py")
	code := `import os

def main():
    env_val = os.environ.get("MCP_DAP_TEST_ENV", "")
    box = {"x": 6, "y": 7}
    total = 0
    for i in range(10):
        total += i
    print(env_val, total, box)

main()
`
	if err := os.WriteFile(src, []byte(code), 0o600); err != nil {
		t.Fatalf("write app.py: %v", err)
	}
	bpLine := lineOf(t, code, "total += i")

	r := router.New()
	svc := New(r, nil)
	defer r.CloseAll(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	res, err := svc.Launch(ctx, LaunchParams{
		Debugger:   "python",
		Mode:       "source",
		Path:       src,
		PythonPath: pyPath,
		Env:        map[string]string{"MCP_DAP_TEST_ENV": "hello_py"},
		Breakpoints: []BreakpointSpec{{
			File:      src,
			Line:      FlexInt(bpLine),
			Condition: "i == 6",
		}},
		FullContext: true,
	})
	if err != nil {
		t.Fatalf("Launch python: %v", err)
	}
	if res.Terminated || res.TopFrame == nil || res.Context == nil {
		t.Fatalf("expected live stop with context, got %+v", res)
	}
	sid := FlexInt(res.SessionID)
	fvid := FlexInt(res.TopFrame.ID)

	evalI, err := svc.Evaluate(ctx, EvaluateParams{SessionID: sid, Expression: "i", FrameID: &fvid})
	if err != nil || strings.TrimSpace(evalI.Result) != "6" {
		t.Fatalf("expected i == 6, got res=%+v err=%v", evalI, err)
	}
	evalEnv, err := svc.Evaluate(ctx, EvaluateParams{SessionID: sid, Expression: "env_val", FrameID: &fvid})
	if err != nil || !strings.Contains(evalEnv.Result, "hello_py") {
		t.Fatalf("expected MCP_DAP_TEST_ENV=hello_py, got res=%+v err=%v", evalEnv, err)
	}
	evalTotal, err := svc.Evaluate(ctx, EvaluateParams{SessionID: sid, Expression: "total * 2", FrameID: &fvid})
	if err != nil || strings.TrimSpace(evalTotal.Result) != "30" {
		t.Fatalf("expected total * 2 == 30 (sum 0..5 = 15), got res=%+v err=%v", evalTotal, err)
	}

	// Expand dict `box` via Variables.
	var boxRef core.VirtualID
	for _, sc := range res.Context.Scopes {
		for _, v := range sc.Variables {
			if v.Name == "box" {
				boxRef = v.VariablesReference
			}
		}
	}
	if boxRef == 0 {
		t.Fatalf("expected expandable variablesReference for dict box:\n%s", res.Context.FormatText())
	}
	varsRes, err := svc.Variables(ctx, VariablesParams{
		SessionID:          sid,
		VariablesReference: FlexInt(boxRef),
	})
	if err != nil {
		t.Fatalf("Variables(box): %v", err)
	}
	var gotX, gotY bool
	for _, v := range varsRes.Variables {
		if strings.Contains(v.Name, "x") && v.Value == "6" {
			gotX = true
		}
		if strings.Contains(v.Name, "y") && v.Value == "7" {
			gotY = true
		}
	}
	if !gotX || !gotY {
		t.Fatalf("expected box['x']=6 and box['y']=7, got %+v", varsRes.Variables)
	}

	if _, err := svc.Step(ctx, StepParams{SessionID: sid, Mode: "over"}); err != nil {
		t.Fatalf("Step over: %v", err)
	}

	// Restart bumps epoch and invalidates pre-restart frame handle.
	restarted, err := svc.Restart(ctx, RestartParams{SessionID: sid})
	if err != nil {
		t.Fatalf("Restart python: %v", err)
	}
	if restarted.Epoch <= res.Epoch {
		t.Fatalf("expected epoch bump: %d -> %d", res.Epoch, restarted.Epoch)
	}
	if _, err := svc.Evaluate(ctx, EvaluateParams{SessionID: sid, Expression: "i", FrameID: &fvid}); !errors.Is(err, core.ErrStaleEpoch) {
		t.Fatalf("expected ErrStaleEpoch for pre-restart frame handle, got %v", err)
	}
	if _, err := svc.Stop(ctx, StopParams{SessionID: sid}); err != nil {
		t.Fatalf("Stop python: %v", err)
	}
}

func TestPythonDebugpySubprocessStartDebuggingEndToEnd(t *testing.T) {
	pyPath := requireDebugpy(t)
	tmp := t.TempDir()
	childSrc := filepath.Join(tmp, "child.py")
	parentSrc := filepath.Join(tmp, "parent.py")

	childCode := `secret = 1234
print("child:", secret)
`
	parentCode := `import subprocess, sys
subprocess.run([sys.executable, ` + `"` + childSrc + `"` + `], check=True)
`
	if err := os.WriteFile(childSrc, []byte(childCode), 0o600); err != nil {
		t.Fatalf("write child.py: %v", err)
	}
	if err := os.WriteFile(parentSrc, []byte(parentCode), 0o600); err != nil {
		t.Fatalf("write parent.py: %v", err)
	}
	childBPLine := lineOf(t, childCode, "print(")

	r := router.New()
	svc := New(r, nil)
	defer r.CloseAll(context.Background())

	subID, evCh := r.Subscribe()
	defer r.Unsubscribe(subID)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	parentRes, err := svc.Launch(ctx, LaunchParams{
		Debugger:   "python",
		Mode:       "source",
		Path:       parentSrc,
		PythonPath: pyPath,
		Breakpoints: []BreakpointSpec{{
			File: childSrc,
			Line: FlexInt(childBPLine),
		}},
		StopOnEntry: true,
	})
	if err != nil {
		t.Fatalf("Launch parent python: %v", err)
	}
	parentSID := parentRes.SessionID

	// Resume parent so it spawns the child subprocess.
	go func() {
		_, _ = svc.Continue(ctx, ContinueParams{SessionID: FlexInt(parentSID)})
	}()

	var childSID core.ServerID
	stoppedServers := make(map[core.ServerID]bool)
	deadline := time.After(20 * time.Second)
	for childSID == 0 || !stoppedServers[childSID] {
		select {
		case ev := <-evCh:
			if ev.Event == "child_session_started" && ev.ParentID == parentSID {
				childSID = ev.ServerID
			}
			// Record stopped events regardless of arrival order because a fast
			// child session can stop after configurationDone but before
			// EmitChildStarted is broadcast.
			if ev.Event == "stopped" {
				stoppedServers[ev.ServerID] = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for debugpy subprocess child (childSID=%d stopped=%t)", childSID, stoppedServers[childSID])
		}
	}

	// Evaluate inside the spawned child Python subprocess frame.
	ctxRes, cerr := svc.Context(ctx, ContextParams{SessionID: FlexInt(childSID)})
	if cerr != nil {
		t.Fatalf("Context(child): %v", cerr)
	}
	var cfid FlexInt
	if len(ctxRes.Frames) > 0 {
		cfid = FlexInt(ctxRes.Frames[0].ID)
	}
	ev, err := svc.Evaluate(ctx, EvaluateParams{
		SessionID:  FlexInt(childSID),
		Expression: "secret",
		FrameID:    &cfid,
	})
	if err != nil || strings.TrimSpace(ev.Result) != "1234" {
		t.Fatalf("Evaluate(secret) in child subprocess: res=%+v err=%v", ev, err)
	}
	_, _ = svc.Stop(ctx, StopParams{SessionID: FlexInt(childSID)})
	_, _ = svc.Stop(ctx, StopParams{SessionID: FlexInt(parentSID)})
}

func TestPythonDebugpyRemoteAttachEndToEnd(t *testing.T) {
	pyPath := requireDebugpy(t)
	tmp := t.TempDir()
	src := filepath.Join(tmp, "remote.py")
	code := `import debugpy
_, port = debugpy.listen(("127.0.0.1", 0))
print(f"PORT={port}", flush=True)
debugpy.wait_for_client()
marker = 42
print(f"DONE={marker}", flush=True)
`
	if err := os.WriteFile(src, []byte(code), 0o600); err != nil {
		t.Fatalf("write remote.py: %v", err)
	}
	bpLine := lineOf(t, code, "DONE=")

	cmd := exec.Command(pyPath, src)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start remote.py: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	portCh := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if p, ok := strings.CutPrefix(sc.Text(), "PORT="); ok {
				portCh <- strings.TrimSpace(p)
				return
			}
		}
	}()

	var port string
	select {
	case port = <-portCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for debugpy.listen port")
	}

	r := router.New()
	svc := New(r, nil)
	defer r.CloseAll(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	res, err := svc.Attach(ctx, AttachParams{
		Debugger:   "python",
		Host:       "127.0.0.1",
		Port:       port,
		PythonPath: pyPath,
		Breakpoints: []BreakpointSpec{{
			File: src,
			Line: FlexInt(bpLine),
		}},
	})
	if err != nil {
		t.Fatalf("Attach debugpy remote (%s): %v", port, err)
	}
	if res.Terminated || res.TopFrame == nil {
		t.Fatalf("expected live stop on remote breakpoint, got %+v", res)
	}
	rfid := FlexInt(res.TopFrame.ID)
	ev, err := svc.Evaluate(ctx, EvaluateParams{
		SessionID:  FlexInt(res.SessionID),
		Expression: "marker",
		FrameID:    &rfid,
	})
	if err != nil || strings.TrimSpace(ev.Result) != "42" {
		t.Fatalf("Evaluate(marker) on remote debugpy: res=%+v err=%v", ev, err)
	}
	if _, err := svc.Stop(ctx, StopParams{SessionID: FlexInt(res.SessionID)}); err != nil {
		t.Fatalf("Stop remote debugpy: %v", err)
	}
}
