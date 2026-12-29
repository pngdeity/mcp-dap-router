package workflow

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pngdeity/mcp-dap-router/internal/core"
	"github.com/pngdeity/mcp-dap-router/internal/shell/adapter"
	"github.com/pngdeity/mcp-dap-router/internal/shell/router"
)

func requireDotNetAndNetCoreDbg(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("dotnet"); err != nil {
		t.Skip("dotnet SDK not found in PATH")
	}
	ncd, err := adapter.ResolveNetCoreDbgPath("")
	if err != nil {
		t.Skipf("netcoredbg not available: %v", err)
	}
	return ncd
}

func buildDotNetFixture(t *testing.T) (srcAbs, dllPath string) {
	t.Helper()
	projDir, err := filepath.Abs(filepath.Join("..", "..", "..", "testdata", "dotnet", "helloworld"))
	if err != nil {
		t.Fatalf("abs projDir: %v", err)
	}
	csproj := filepath.Join(projDir, "HelloWorld.csproj")
	srcAbs = filepath.Join(projDir, "Program.cs")
	outDir := t.TempDir()
	cmd := exec.Command("dotnet", "build", csproj, "-c", "Debug", "-o", outDir, "--nologo")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("dotnet build failed: %v\n%s", err, out)
	}
	return srcAbs, filepath.Join(outDir, "HelloWorld.dll")
}

func TestDotNetSingleSessionEndToEnd(t *testing.T) {
	ncdPath := requireDotNetAndNetCoreDbg(t)
	srcAbs, dllPath := buildDotNetFixture(t)

	r := router.New()
	svc := New(r, nil)
	defer r.CloseAll(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Break inside Compute at `var box = new ResultBox` (line 28) where sum & product are set.
	res, err := svc.Launch(ctx, LaunchParams{
		Debugger:       "dotnet",
		Mode:           "binary",
		Path:           dllPath,
		NetCoreDbgPath: ncdPath,
		Breakpoints:    []BreakpointSpec{{File: srcAbs, Line: 28}},
		FullContext:    true,
	})
	if err != nil {
		t.Fatalf("Launch dotnet: %v", err)
	}
	if res.Terminated {
		t.Fatalf("dotnet fixture terminated unexpectedly before breakpoint (output: %v)", res.Output)
	}
	if res.SessionID == 0 || res.ThreadID == 0 || res.TopFrame == nil || res.TopFrame.ID == 0 {
		t.Fatalf("expected virtualized non-zero IDs, got %+v", res)
	}
	if res.TopFrame.Line != 28 {
		t.Fatalf("expected stop at line 28, got line %d (%s)", res.TopFrame.Line, res.TopFrame.Name)
	}
	if res.Context == nil {
		t.Fatalf("expected FullContext populated")
	}
	if len(res.TopFrame.Snippet) == 0 {
		t.Fatalf("expected non-empty source snippet on .NET top frame: %+v", res.TopFrame)
	}

	foundSum, foundProduct := false, false
	for _, sc := range res.Context.Scopes {
		for _, v := range sc.Variables {
			if v.Name == "sum" && strings.Contains(v.Value, "13") {
				foundSum = true
			}
			if v.Name == "product" && strings.Contains(v.Value, "42") {
				foundProduct = true
			}
		}
	}
	if !foundSum || !foundProduct {
		t.Fatalf("expected sum=13 and product=42 in locals, got:\n%s", res.Context.FormatText())
	}

	fvid := FlexInt(res.TopFrame.ID)
	evalRes, err := svc.Evaluate(ctx, EvaluateParams{
		SessionID:  FlexInt(res.SessionID),
		Expression: "a + b",
		FrameID:    &fvid,
	})
	if err != nil {
		t.Fatalf("Evaluate a + b: %v", err)
	}
	if !strings.Contains(evalRes.Result, "13") {
		t.Fatalf("expected a + b == 13, got %q", evalRes.Result)
	}

	stepRes, err := svc.Step(ctx, StepParams{
		SessionID:   FlexInt(res.SessionID),
		Mode:        "over",
		FullContext: true,
	})
	if err != nil {
		t.Fatalf("Step over: %v", err)
	}
	if stepRes.Terminated || stepRes.TopFrame == nil || stepRes.TopFrame.Line <= 28 {
		t.Fatalf("expected step to advance past line 28, got %+v", stepRes)
	}
	// Expand structured `box` object created on line 28 via Service.Variables.
	var boxRef core.VirtualID
	if stepRes.Context != nil {
		for _, sc := range stepRes.Context.Scopes {
			for _, v := range sc.Variables {
				if v.Name == "box" {
					boxRef = v.VariablesReference
				}
			}
		}
	}
	if boxRef == 0 {
		t.Fatalf("expected expandable variablesReference for box after stepping past line 28:\n%s", stepRes.FormatText())
	}
	boxVars, err := svc.Variables(ctx, VariablesParams{
		SessionID:          FlexInt(res.SessionID),
		VariablesReference: FlexInt(boxRef),
	})
	if err != nil || len(boxVars.Variables) == 0 {
		t.Fatalf("Variables(box): res=%+v err=%v", boxVars, err)
	}

	contRes, err := svc.Continue(ctx, ContinueParams{
		SessionID: FlexInt(res.SessionID),
	})
	if err != nil {
		t.Fatalf("Continue: %v", err)
	}
	if !contRes.Terminated {
		t.Fatalf("expected program to terminate on continue, got %+v", contRes)
	}
	joined := strings.Join(contRes.Output, "\n")
	if !strings.Contains(joined, "DOTNET_RESULT sum=13 product=42 label=pair-6-7") {
		t.Fatalf("expected captured stdout DOTNET_RESULT, got %q", joined)
	}
}

func TestPolyglotGDBAndDotNetMultiSessionIsolationEndToEnd(t *testing.T) {
	requireGDBAndGCC(t)
	ncdPath := requireDotNetAndNetCoreDbg(t)

	cSrc, cBin := compileC(t, "testdata/c/frames/main.c")
	csSrc, csDLL := buildDotNetFixture(t)

	r := router.New()
	svc := New(r, nil)
	defer r.CloseAll(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()

	// Session A: C under GDB native DAP.
	resC, err := svc.Launch(ctx, LaunchParams{
		Debugger:    "gdb",
		Mode:        "binary",
		Path:        cBin,
		Breakpoints: []BreakpointSpec{{File: cSrc, Line: 30}},
		FullContext: true,
	})
	if err != nil {
		t.Fatalf("Launch C/GDB: %v", err)
	}

	// Session B: .NET/C# under netcoredbg in the SAME router.
	resCS, err := svc.Launch(ctx, LaunchParams{
		Debugger:       "dotnet",
		Mode:           "binary",
		Path:           csDLL,
		NetCoreDbgPath: ncdPath,
		Breakpoints:    []BreakpointSpec{{File: csSrc, Line: 28}},
		FullContext:    true,
	})
	if err != nil {
		t.Fatalf("Launch .NET/netcoredbg: %v", err)
	}

	if resC.SessionID == resCS.SessionID {
		t.Fatalf("expected distinct ServerIDs, both %d", resC.SessionID)
	}
	if resC.ThreadID == resCS.ThreadID {
		t.Fatalf("expected disjoint thread VirtualIDs, both %d", resC.ThreadID)
	}
	if resC.TopFrame == nil || resCS.TopFrame == nil || resC.TopFrame.ID == resCS.TopFrame.ID {
		t.Fatalf("expected disjoint frame VirtualIDs: C=%+v CS=%+v", resC.TopFrame, resCS.TopFrame)
	}

	// Disjoint variable-scope VirtualIDs across both runtimes.
	scopeSet := make(map[core.VirtualID]string)
	for _, sc := range resC.Context.Scopes {
		scopeSet[sc.VariablesReference] = "c"
	}
	for _, sc := range resCS.Context.Scopes {
		if owner, dup := scopeSet[sc.VariablesReference]; dup {
			t.Fatalf("scope VirtualID collision %d between %s and dotnet", sc.VariablesReference, owner)
		}
	}

	// Interleaved evaluations across C and .NET using virtualized frame IDs.
	cFrame := FlexInt(resC.TopFrame.ID)
	csFrame := FlexInt(resCS.TopFrame.ID)

	evalC, err := svc.Evaluate(ctx, EvaluateParams{
		SessionID:  FlexInt(resC.SessionID),
		Expression: "local.x",
		FrameID:    &cFrame,
	})
	if err != nil || !strings.Contains(evalC.Result, "13") {
		t.Fatalf("C eval failed: res=%+v err=%v", evalC, err)
	}
	evalCS, err := svc.Evaluate(ctx, EvaluateParams{
		SessionID:  FlexInt(resCS.SessionID),
		Expression: "sum * 2",
		FrameID:    &csFrame,
	})
	if err != nil || !strings.Contains(evalCS.Result, "26") {
		t.Fatalf(".NET eval failed: res=%+v err=%v", evalCS, err)
	}

	// Stop Session A (GDB) and prove Session B (.NET) remains completely unaffected.
	if _, err := svc.Stop(ctx, StopParams{SessionID: FlexInt(resC.SessionID)}); err != nil {
		t.Fatalf("Stop C/GDB: %v", err)
	}

	infoCS, err := r.Info(resCS.SessionID)
	if err != nil || infoCS.Phase != router.PhaseLive {
		t.Fatalf("expected .NET session to remain live after stopping GDB, got %+v err=%v", infoCS, err)
	}

	evalCS2, err := svc.Evaluate(ctx, EvaluateParams{
		SessionID:  FlexInt(resCS.SessionID),
		Expression: "product",
		FrameID:    &csFrame,
	})
	if err != nil || !strings.Contains(evalCS2.Result, "42") {
		t.Fatalf(".NET eval after GDB stop failed: res=%+v err=%v", evalCS2, err)
	}

	contCS, err := svc.Continue(ctx, ContinueParams{SessionID: FlexInt(resCS.SessionID)})
	if err != nil || !contCS.Terminated {
		t.Fatalf("expected .NET session to finish cleanly, got res=%+v err=%v", contCS, err)
	}
}

func TestDotNetExceptionInfoEndToEnd(t *testing.T) {
	ncdPath := requireDotNetAndNetCoreDbg(t)
	_, dllPath := buildDotNetFixture(t)

	r := router.New()
	svc := New(r, nil)
	defer r.CloseAll(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Launch stopped at entry so we can inspect capabilities and set exception filters before throwing.
	res, err := svc.Launch(ctx, LaunchParams{
		Debugger:       "dotnet",
		Mode:           "binary",
		Path:           dllPath,
		Args:           []string{"throw"},
		NetCoreDbgPath: ncdPath,
		StopOnEntry:    true,
	})
	if err != nil {
		t.Fatalf("Launch dotnet throw: %v", err)
	}
	caps, err := r.Capabilities(res.SessionID)
	if err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	if len(caps.ExceptionBreakpointFilters) == 0 || caps.SupportsExceptionInfoRequest == nil || !*caps.SupportsExceptionInfoRequest {
		t.Skipf("netcoredbg did not advertise exception filters/info: filters=%d", len(caps.ExceptionBreakpointFilters))
	}

	// Enable the first advertised filter (typically "all" or "user-unhandled").
	filter := caps.ExceptionBreakpointFilters[0].Filter
	if _, err := svc.SetExceptionBreakpoints(ctx, ExceptionBreakpointParams{
		SessionID: FlexInt(res.SessionID),
		Filters:   []string{filter},
	}); err != nil {
		t.Fatalf("SetExceptionBreakpoints(%q): %v", filter, err)
	}

	cont, err := svc.Continue(ctx, ContinueParams{SessionID: FlexInt(res.SessionID)})
	if err != nil {
		t.Fatalf("Continue to exception: %v", err)
	}
	if cont.Terminated {
		t.Fatalf("expected stop on thrown InvalidOperationException, got terminated (output: %v)", cont.Output)
	}
	exInfo, err := svc.ExceptionInfo(ctx, ExceptionInfoParams{
		SessionID: FlexInt(res.SessionID),
		ThreadID:  FlexInt(cont.ThreadID),
	})
	if err != nil {
		t.Fatalf("ExceptionInfo: %v", err)
	}
	if !strings.Contains(exInfo.FormatText(), "InvalidOperationException") && !strings.Contains(exInfo.FormatText(), "boom from dotnet") {
		t.Fatalf("expected InvalidOperationException details, got %q", exInfo.FormatText())
	}
}
