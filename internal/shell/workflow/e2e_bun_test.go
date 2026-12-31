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

func requireBunAndBunDAP(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("bun"); err != nil {
		t.Skip("bun not found in PATH")
	}
	binPath, err := adapter.ResolveBunDAPPath("")
	if err != nil {
		t.Skipf("bun-dap not available: %v", err)
	}
	return binPath
}

func TestBunSingleSessionEndToEnd(t *testing.T) {
	bunDAPPath := requireBunAndBunDAP(t)
	dir := t.TempDir()
	script := filepath.Join(dir, "app.ts")
	src := `interface Pair {
  a: number;
  b: number;
}

type Label = {
  tag: string;
  pair: Pair;
};

function compute(x: number): number {
  let acc: number = x * 2;
  const info: Label = { tag: "sum", pair: { a: x, b: acc } };
  const total: number = acc + info.pair.a;
  return total;
}

const out = compute(5);
console.log("BUN_OUT=" + out);
`
	if err := os.WriteFile(script, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	r := router.New()
	svc := New(r, nil)
	defer r.CloseAll(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	res, err := svc.Launch(ctx, LaunchParams{
		Debugger:    "bun",
		Mode:        "source",
		Path:        script,
		Cwd:         dir,
		BunDAPPath:  bunDAPPath,
		Breakpoints: []BreakpointSpec{{File: script, Line: 14}},
		FullContext: true,
	})
	if err != nil {
		t.Fatalf("Launch bun: %v", err)
	}
	if res.Terminated {
		t.Fatalf("bun script terminated before breakpoint (output: %v)", res.Output)
	}
	if res.SessionID == 0 || res.ThreadID == 0 || res.TopFrame == nil || res.TopFrame.ID == 0 {
		t.Fatalf("expected virtualized non-zero IDs, got %+v", res)
	}
	if res.TopFrame.Line != 14 {
		t.Fatalf("expected stop at TS line 14, got line %d", res.TopFrame.Line)
	}
	if res.Context == nil || len(res.TopFrame.Snippet) == 0 {
		t.Fatalf("expected FullContext and snippet, got %+v", res)
	}

	var localRef, infoRef core.VirtualID
	foundAcc := false
	for _, sc := range res.Context.Scopes {
		for _, v := range sc.Variables {
			if v.Name == "acc" && v.Value == "10" {
				foundAcc = true
				localRef = sc.VariablesReference
			}
			if v.Name == "info" {
				infoRef = v.VariablesReference
			}
		}
	}
	if !foundAcc || localRef == 0 || infoRef == 0 {
		t.Fatalf("expected acc=10, localRef, and infoRef in context:\n%s", res.Context.FormatText())
	}

	nested, err := svc.Variables(ctx, VariablesParams{
		SessionID:          FlexInt(res.SessionID),
		VariablesReference: FlexInt(infoRef),
	})
	if err != nil || len(nested.Variables) == 0 {
		t.Fatalf("Variables(info): res=%+v err=%v", nested, err)
	}

	setRes, err := svc.SetVariable(ctx, SetVariableParams{
		SessionID:          FlexInt(res.SessionID),
		VariablesReference: FlexInt(localRef),
		Name:               "acc",
		Value:              "20",
	})
	if err != nil || setRes.Value != "20" {
		t.Fatalf("SetVariable(acc=20): res=%+v err=%v", setRes, err)
	}

	fvid := FlexInt(res.TopFrame.ID)
	evalRes, err := svc.Evaluate(ctx, EvaluateParams{
		SessionID:  FlexInt(res.SessionID),
		Expression: "acc + info.pair.a",
		FrameID:    &fvid,
	})
	if err != nil || evalRes.Result != "25" {
		t.Fatalf("Evaluate(acc + info.pair.a): res=%+v err=%v", evalRes, err)
	}

	stepRes, err := svc.Step(ctx, StepParams{
		SessionID: FlexInt(res.SessionID),
		Mode:      "over",
	})
	if err != nil || stepRes.Terminated || stepRes.TopFrame == nil || stepRes.TopFrame.Line <= 14 {
		t.Fatalf("Step over: res=%+v err=%v", stepRes, err)
	}

	contRes, err := svc.Continue(ctx, ContinueParams{
		SessionID: FlexInt(res.SessionID),
	})
	if err != nil || !contRes.Terminated {
		t.Fatalf("Continue: res=%+v err=%v", contRes, err)
	}
	if joined := strings.Join(contRes.Output, "\n"); !strings.Contains(joined, "BUN_OUT=25") {
		t.Fatalf("expected BUN_OUT=25 after setVariable, got %q", joined)
	}
}

func TestBunTestAndVirtualSourceEndToEnd(t *testing.T) {
	bunDAPPath := requireBunAndBunDAP(t)
	dir := t.TempDir()

	// 1. `bun test` mode with breakpoint inside test callback.
	testFile := filepath.Join(dir, "math.test.ts")
	testSrc := `import { expect, test } from "bun:test";

test("adds numbers", () => {
  const a: number = 2;
  const b: number = 40;
  const sum = a + b;
  expect(sum).toBe(42);
});
`
	if err := os.WriteFile(testFile, []byte(testSrc), 0o600); err != nil {
		t.Fatal(err)
	}

	r := router.New()
	svc := New(r, nil)
	defer r.CloseAll(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	res, err := svc.Launch(ctx, LaunchParams{
		Debugger:    "bun",
		Mode:        "test",
		Path:        testFile,
		Cwd:         dir,
		BunDAPPath:  bunDAPPath,
		Breakpoints: []BreakpointSpec{{File: testFile, Line: 6}},
	})
	if err != nil {
		t.Fatalf("Launch bun test: %v", err)
	}
	if res.Terminated || res.TopFrame == nil {
		t.Fatalf("expected stop inside bun test, got %+v", res)
	}
	fvid := FlexInt(res.TopFrame.ID)
	evalRes, err := svc.Evaluate(ctx, EvaluateParams{
		SessionID:  FlexInt(res.SessionID),
		Expression: "a + b",
		FrameID:    &fvid,
	})
	if err != nil || evalRes.Result != "42" {
		t.Fatalf("Evaluate(a + b): res=%+v err=%v", evalRes, err)
	}
	contRes, err := svc.Continue(ctx, ContinueParams{SessionID: FlexInt(res.SessionID)})
	if err != nil || !contRes.Terminated {
		t.Fatalf("Continue bun test: res=%+v err=%v", contRes, err)
	}

	// 2. Virtual source retrieval via Service.Source (`new Function`).
	evalFile := filepath.Join(dir, "eval.ts")
	evalSrc := `const fn = new Function("x", "debugger; return x * 3;");
console.log("RES=" + fn(7));
`
	if err := os.WriteFile(evalFile, []byte(evalSrc), 0o600); err != nil {
		t.Fatal(err)
	}

	vRes, err := svc.Launch(ctx, LaunchParams{
		Debugger:    "bun",
		Mode:        "source",
		Path:        evalFile,
		Cwd:         dir,
		BunDAPPath:  bunDAPPath,
		StopOnEntry: true,
	})
	if err != nil || vRes.Terminated {
		t.Fatalf("Launch bun virtual source: res=%+v err=%v", vRes, err)
	}
	if _, err := svc.SetExceptionBreakpoints(ctx, ExceptionBreakpointParams{
		SessionID: FlexInt(vRes.SessionID),
		Filters:   []string{"debugger"},
	}); err != nil {
		t.Fatalf("SetExceptionBreakpoints(debugger): %v (vRes=%+v)", err, vRes)
	}
	paused, err := svc.Continue(ctx, ContinueParams{SessionID: FlexInt(vRes.SessionID)})
	if err != nil || paused.Terminated || paused.TopFrame == nil || paused.TopFrame.SourceReference == 0 {
		t.Fatalf("expected stop in virtual source with SourceReference > 0, got res=%+v err=%v", paused, err)
	}
	srcResp, err := svc.Source(ctx, SourceParams{
		SessionID:       FlexInt(vRes.SessionID),
		SourceReference: FlexInt(paused.TopFrame.SourceReference),
	})
	if err != nil || !strings.Contains(srcResp.Content, "return x * 3") {
		t.Fatalf("Source(virtual): res=%+v err=%v", srcResp, err)
	}
	if _, err := svc.Continue(ctx, ContinueParams{SessionID: FlexInt(vRes.SessionID)}); err != nil {
		t.Fatalf("Continue after virtual source: %v", err)
	}
}
