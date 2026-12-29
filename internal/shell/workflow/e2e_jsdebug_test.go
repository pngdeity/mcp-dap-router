package workflow

import (
	"context"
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

func requireJSDebugAndNode(t *testing.T) string {
	t.Helper()
	jsDebugPath, err := adapter.ResolveJSDebugPath("")
	if err != nil {
		t.Skipf("vscode-js-debug not available: %v", err)
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not found in PATH")
	}
	return jsDebugPath
}

func TestJSDebugNodeEndToEnd(t *testing.T) {
	jsDebugPath := requireJSDebugAndNode(t)
	tmp := t.TempDir()
	src := filepath.Join(tmp, "app.js")
	code := `function main() {
  const envVal = process.env.MCP_DAP_TEST_ENV || "";
  const box = { x: 6, y: 7 };
  let sum = 0;
  for (let i = 0; i < 10; i++) {
    sum += i;
  }
  console.log(envVal, sum, box);
}
main();
`
	if err := os.WriteFile(src, []byte(code), 0o600); err != nil {
		t.Fatalf("write app.js: %v", err)
	}
	bpLine := lineOf(t, code, "sum += i;")

	r := router.New()
	svc := New(r, nil)
	defer r.CloseAll(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	res, err := svc.Launch(ctx, LaunchParams{
		Debugger:    "node",
		Mode:        "source",
		Path:        src,
		JSDebugPath: jsDebugPath,
		Env:         map[string]string{"MCP_DAP_TEST_ENV": "hello_node"},
		Breakpoints: []BreakpointSpec{{
			File:      src,
			Line:      FlexInt(bpLine),
			Condition: "i === 6",
		}},
		FullContext: true,
	})
	if err != nil {
		t.Fatalf("Launch node: %v", err)
	}
	if res.Terminated || res.TopFrame == nil || res.Context == nil {
		t.Fatalf("expected live stop with context, got %+v", res)
	}
	sid := FlexInt(res.SessionID)
	fvid := FlexInt(res.TopFrame.ID)

	evalI, err := svc.Evaluate(ctx, EvaluateParams{SessionID: sid, Expression: "i", FrameID: &fvid})
	if err != nil || strings.TrimSpace(evalI.Result) != "6" {
		t.Fatalf("expected i === 6, got res=%+v err=%v", evalI, err)
	}
	evalEnv, err := svc.Evaluate(ctx, EvaluateParams{SessionID: sid, Expression: "envVal", FrameID: &fvid})
	if err != nil || !strings.Contains(evalEnv.Result, "hello_node") {
		t.Fatalf("expected MCP_DAP_TEST_ENV=hello_node, got res=%+v err=%v", evalEnv, err)
	}
	evalSum, err := svc.Evaluate(ctx, EvaluateParams{SessionID: sid, Expression: "sum * 2", FrameID: &fvid})
	if err != nil || strings.TrimSpace(evalSum.Result) != "30" {
		t.Fatalf("expected sum * 2 == 30, got res=%+v err=%v", evalSum, err)
	}

	// Expand object `box` via Variables.
	var boxRef core.VirtualID
	for _, sc := range res.Context.Scopes {
		for _, v := range sc.Variables {
			if v.Name == "box" {
				boxRef = v.VariablesReference
			}
		}
	}
	if boxRef == 0 {
		t.Fatalf("expected expandable variablesReference for object box:\n%s", res.Context.FormatText())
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
		if v.Name == "x" && v.Value == "6" {
			gotX = true
		}
		if v.Name == "y" && v.Value == "7" {
			gotY = true
		}
	}
	if !gotX || !gotY {
		t.Fatalf("expected box.x=6 and box.y=7, got %+v", varsRes.Variables)
	}

	if _, err := svc.Step(ctx, StepParams{SessionID: sid, Mode: "over"}); err != nil {
		t.Fatalf("Step over: %v", err)
	}
	if _, err := svc.Stop(ctx, StopParams{SessionID: sid}); err != nil {
		t.Fatalf("Stop node: %v", err)
	}
	if remaining := svc.ListSessions(); len(remaining) != 0 {
		t.Fatalf("expected parent js-debug bootstrap session cleaned up, remaining=%+v", remaining)
	}
}

func TestJSDebugSourceMapEndToEnd(t *testing.T) {
	jsDebugPath := requireJSDebugAndNode(t)
	tmp := t.TempDir()
	tsSrc := filepath.Join(tmp, "app.ts")
	jsSrc := filepath.Join(tmp, "app.js")
	mapSrc := filepath.Join(tmp, "app.js.map")

	// app.ts has 2 header comment lines so line 4 in app.ts corresponds to line 2 in app.js.
	tsCode := `// TypeScript source
// line offset comment
function compute(n: number): number {
  return n * 2;
}
console.log(compute(21));
`
	jsCode := `function compute(n) {
  return n * 2;
}
console.log(compute(21));
//# sourceMappingURL=app.js.map
`
	// VLQ mappings: line 0 -> (0,0,2,0)=AAEA; line 1 -> (0,0,+1,0)=AACA; line 2 -> AACA; line 3 -> AACA.
	mapJSON := `{"version":3,"file":"app.js","sources":["app.ts"],"names":[],"mappings":"AAEA;AACA;AACA;AACA"}`

	if err := os.WriteFile(tsSrc, []byte(tsCode), 0o600); err != nil {
		t.Fatalf("write app.ts: %v", err)
	}
	if err := os.WriteFile(jsSrc, []byte(jsCode), 0o600); err != nil {
		t.Fatalf("write app.js: %v", err)
	}
	if err := os.WriteFile(mapSrc, []byte(mapJSON), 0o600); err != nil {
		t.Fatalf("write app.js.map: %v", err)
	}

	r := router.New()
	svc := New(r, nil)
	defer r.CloseAll(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	res, err := svc.Launch(ctx, LaunchParams{
		Debugger:    "node",
		Mode:        "source",
		Path:        jsSrc,
		JSDebugPath: jsDebugPath,
		Breakpoints: []BreakpointSpec{{
			File: tsSrc,
			Line: 4,
		}},
		StopOnEntry: true,
		FullContext: true,
	})
	if err != nil {
		t.Fatalf("Launch source-mapped node: %v", err)
	}
	sid := FlexInt(res.SessionID)
	if _, err := svc.SetBreakpoints(ctx, BreakpointParams{
		SessionID: sid,
		File:      tsSrc,
		Lines:     []int{4},
	}); err != nil {
		t.Fatalf("SetBreakpoints(app.ts:4): %v", err)
	}
	res, err = svc.Continue(ctx, ContinueParams{SessionID: sid, FullContext: true})
	if err != nil {
		t.Fatalf("Continue source-mapped node: %v", err)
	}
	if res.Terminated || res.TopFrame == nil {
		t.Fatalf("expected live stop on app.ts:4, got %+v", res)
	}
	if !strings.HasSuffix(res.TopFrame.File, "app.ts") || res.TopFrame.Line != 4 {
		t.Fatalf("expected stop mapped back to app.ts:4, got %s:%d", res.TopFrame.File, res.TopFrame.Line)
	}
	fvid := FlexInt(res.TopFrame.ID)
	ev, err := svc.Evaluate(ctx, EvaluateParams{SessionID: sid, Expression: "n * 2", FrameID: &fvid})
	if err != nil || strings.TrimSpace(ev.Result) != "42" {
		t.Fatalf("Evaluate(n * 2) in source-mapped frame: res=%+v err=%v", ev, err)
	}
	if _, err := svc.Stop(ctx, StopParams{SessionID: sid}); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestPolyglotNodeAndPythonIsolationEndToEnd(t *testing.T) {
	jsDebugPath := requireJSDebugAndNode(t)
	pyPath := requireDebugpy(t)
	tmp := t.TempDir()

	jsSrc := filepath.Join(tmp, "worker.js")
	jsCode := `const tag = "node-worker";
const n = 21;
console.log(tag, n * 2);
`
	pySrc := filepath.Join(tmp, "worker.py")
	pyCode := `tag = "python-worker"
n = 13
print(tag, n * 2)
`
	if err := os.WriteFile(jsSrc, []byte(jsCode), 0o600); err != nil {
		t.Fatalf("write worker.js: %v", err)
	}
	if err := os.WriteFile(pySrc, []byte(pyCode), 0o600); err != nil {
		t.Fatalf("write worker.py: %v", err)
	}

	r := router.New()
	svc := New(r, nil)
	defer r.CloseAll(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()

	jsRes, err := svc.Launch(ctx, LaunchParams{
		Debugger:    "node",
		Mode:        "source",
		Path:        jsSrc,
		JSDebugPath: jsDebugPath,
		Breakpoints: []BreakpointSpec{{File: jsSrc, Line: FlexInt(lineOf(t, jsCode, "console.log"))}},
	})
	if err != nil {
		t.Fatalf("Launch node: %v", err)
	}
	pyRes, err := svc.Launch(ctx, LaunchParams{
		Debugger:    "python",
		Mode:        "source",
		Path:        pySrc,
		PythonPath:  pyPath,
		Breakpoints: []BreakpointSpec{{File: pySrc, Line: FlexInt(lineOf(t, pyCode, "print("))}},
	})
	if err != nil {
		t.Fatalf("Launch python: %v", err)
	}

	if jsRes.SessionID == pyRes.SessionID || jsRes.ThreadID == pyRes.ThreadID || jsRes.TopFrame.ID == pyRes.TopFrame.ID {
		t.Fatalf("expected disjoint VirtualIDs across node and python: js=%+v py=%+v", jsRes, pyRes)
	}

	// Stopping node must not disturb python.
	if _, err := svc.Stop(ctx, StopParams{SessionID: FlexInt(jsRes.SessionID)}); err != nil {
		t.Fatalf("Stop node: %v", err)
	}
	if _, err := r.Resolve(jsRes.TopFrame.ID, core.KindFrame); err == nil {
		t.Fatal("expected stopped node frame handle to fail resolution")
	}

	pyFrame := FlexInt(pyRes.TopFrame.ID)
	pyEval, err := svc.Evaluate(ctx, EvaluateParams{
		SessionID:  FlexInt(pyRes.SessionID),
		Expression: "n * 2",
		FrameID:    &pyFrame,
	})
	if err != nil || strings.TrimSpace(pyEval.Result) != "26" {
		t.Fatalf("python Evaluate after node stop failed: res=%+v err=%v", pyEval, err)
	}
	if _, err := svc.Stop(ctx, StopParams{SessionID: FlexInt(pyRes.SessionID)}); err != nil {
		t.Fatalf("Stop python: %v", err)
	}
}

func TestJSDebugVirtualSourceRequestEndToEnd(t *testing.T) {
	jsDebugPath := requireJSDebugAndNode(t)
	tmp := t.TempDir()
	host := filepath.Join(tmp, "host.js")
	code := `const vm = require("vm");
const src = [
  "function calc(a, b) {",
  "  debugger;",
  "  const total = a + b;",
  "  return total * 2;",
  "}",
  "calc(19, 23);",
].join("\n");
const result = vm.runInNewContext(src, {}, { filename: "virtual-calc.js" });
console.log("result=" + result);
`
	if err := os.WriteFile(host, []byte(code), 0o600); err != nil {
		t.Fatalf("write host.js: %v", err)
	}

	r := router.New()
	svc := New(r, nil)
	defer r.CloseAll(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	res, err := svc.Launch(ctx, LaunchParams{
		Debugger:    "node",
		Mode:        "source",
		Path:        host,
		JSDebugPath: jsDebugPath,
		StopOnEntry: true,
	})
	if err != nil {
		t.Fatalf("Launch host.js: %v", err)
	}
	sid := FlexInt(res.SessionID)

	// Continue to the `debugger;` statement inside the vm.runInNewContext virtual script.
	res, err = svc.Continue(ctx, ContinueParams{SessionID: sid, FullContext: true})
	if err != nil {
		t.Fatalf("Continue to debugger;: %v", err)
	}
	if res.Terminated || res.TopFrame == nil {
		t.Fatalf("expected live stop inside virtual-calc.js, got %+v", res)
	}
	srcVID := res.TopFrame.SourceReference
	if srcVID == 0 {
		t.Fatalf("expected positive virtual SourceReference on frame, got %+v", res.TopFrame)
	}
	if b, err := r.Resolve(srcVID, core.KindSource); err != nil || b.Server != res.SessionID || b.DAP <= 0 {
		t.Fatalf("expected valid KindSource binding for %d, got %+v err=%v", srcVID, b, err)
	}
	if _, err := r.Resolve(srcVID, core.KindFrame); err == nil {
		t.Fatalf("expected KindFrame resolve on source handle %d to fail", srcVID)
	}
	snipText := strings.Join(res.TopFrame.Snippet, "\n")
	if !strings.Contains(snipText, "debugger;") || !strings.Contains(snipText, "const total = a + b;") {
		t.Fatalf("expected virtual source snippet auto-populated via DAP source, got %q", snipText)
	}

	// Full source fetch.
	fullSrc, err := svc.Source(ctx, SourceParams{
		SessionID:       sid,
		SourceReference: FlexInt(srcVID),
	})
	if err != nil {
		t.Fatalf("Source(full): %v", err)
	}
	if fullSrc.TotalLines < 6 || fullSrc.Truncated || !strings.Contains(fullSrc.Content, "return total * 2;") {
		t.Fatalf("unexpected full virtual source: %+v", fullSrc)
	}

	// Windowed source fetch.
	winSrc, err := svc.Source(ctx, SourceParams{
		SessionID:       sid,
		SourceReference: FlexInt(srcVID),
		StartLine:       2,
		LineCount:       3,
	})
	if err != nil {
		t.Fatalf("Source(window): %v", err)
	}
	if winSrc.StartLine != 2 || winSrc.EndLine != 4 || winSrc.TotalLines != fullSrc.TotalLines || !winSrc.Truncated {
		t.Fatalf("unexpected windowed source metadata: %+v", winSrc)
	}
	if !strings.Contains(winSrc.Content, "debugger;") || !strings.Contains(winSrc.Content, "return total * 2;") || strings.Contains(winSrc.Content, "calc(19, 23)") {
		t.Fatalf("unexpected windowed source content: %q", winSrc.Content)
	}

	// Set a breakpoint in the virtual source on line 4 (`return total * 2;`).
	bpRes, err := svc.SetBreakpoints(ctx, BreakpointParams{
		SessionID:       sid,
		SourceReference: FlexInt(srcVID),
		Lines:           []int{4},
	})
	if err != nil {
		t.Fatalf("SetBreakpoints(sourceReference): %v", err)
	}
	if len(bpRes.Breakpoints) != 1 || !bpRes.Breakpoints[0].Verified {
		t.Fatalf("expected verified breakpoint in virtual source, got %+v", bpRes)
	}

	// Continue to line 4 and verify evaluation + session-scoped KindSource survival.
	res, err = svc.Continue(ctx, ContinueParams{SessionID: sid, FullContext: true})
	if err != nil {
		t.Fatalf("Continue to line 4: %v", err)
	}
	if res.Terminated || res.TopFrame == nil || res.TopFrame.Line != 4 {
		t.Fatalf("expected stop at virtual-calc.js:4, got %+v", res)
	}
	fvid := FlexInt(res.TopFrame.ID)
	ev, err := svc.Evaluate(ctx, EvaluateParams{SessionID: sid, Expression: "total", FrameID: &fvid})
	if err != nil || strings.TrimSpace(ev.Result) != "42" {
		t.Fatalf("Evaluate(total): res=%+v err=%v", ev, err)
	}
	if _, err := svc.Source(ctx, SourceParams{SessionID: sid, SourceReference: FlexInt(srcVID)}); err != nil {
		t.Fatalf("expected KindSource handle to survive Continue, got %v", err)
	}

	if _, err := svc.Stop(ctx, StopParams{SessionID: sid}); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, err := r.Resolve(srcVID, core.KindSource); err == nil {
		t.Fatalf("expected source handle invalidated after Stop")
	}
}
