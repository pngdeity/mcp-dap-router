package workflow

import (
	"context"
	"encoding/base64"
	"encoding/binary"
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

func requireDelve(t *testing.T) string {
	t.Helper()
	p, err := adapter.ResolveDelvePath("")
	if err != nil {
		t.Skipf("dlv not available: %v", err)
	}
	return p
}

func buildGoFixture(t *testing.T) (srcAbs, binPath string) {
	t.Helper()
	srcAbs, err := filepath.Abs(filepath.Join("..", "..", "..", "testdata", "go", "helloworld", "main.go"))
	if err != nil {
		t.Fatalf("abs go src: %v", err)
	}
	binPath = filepath.Join(t.TempDir(), "helloworld")
	out, err := exec.Command("go", "build", "-trimpath=false", "-gcflags=all=-N -l", "-o", binPath, srcAbs).CombinedOutput()
	if err != nil {
		t.Fatalf("go build %s failed: %v\n%s", srcAbs, err, out)
	}
	return srcAbs, binPath
}

func TestDelveSingleSessionEndToEnd(t *testing.T) {
	dlvPath := requireDelve(t)
	srcAbs, binPath := buildGoFixture(t)

	r := router.New()
	svc := New(r, nil)
	defer r.CloseAll(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Break at line 13 (`fmt.Printf(...)`) where both p and sum are initialized.
	res, err := svc.Launch(ctx, LaunchParams{
		Debugger:    "delve",
		Mode:        "binary",
		Path:        binPath,
		DelvePath:   dlvPath,
		Breakpoints: []BreakpointSpec{{File: srcAbs, Line: 13}},
		FullContext: true,
	})
	if err != nil {
		t.Fatalf("Launch delve: %v", err)
	}
	if res.Terminated || res.TopFrame == nil || res.Context == nil {
		t.Fatalf("expected live stop with full context, got %+v", res)
	}
	if res.TopFrame.Line != 13 {
		t.Fatalf("expected stop at line 13, got line %d (%s)", res.TopFrame.Line, res.TopFrame.Name)
	}
	if len(res.TopFrame.Snippet) == 0 {
		t.Fatalf("expected non-empty source snippet on top frame: %+v", res.TopFrame)
	}

	// Expand struct variable `p` via Service.Variables.
	var pRef core.VirtualID
	for _, sc := range res.Context.Scopes {
		for _, v := range sc.Variables {
			if v.Name == "p" {
				pRef = v.VariablesReference
			}
		}
	}
	if pRef == 0 {
		t.Fatalf("expected expandable variablesReference for struct p:\n%s", res.Context.FormatText())
	}
	varsRes, err := svc.Variables(ctx, VariablesParams{
		SessionID:          FlexInt(res.SessionID),
		VariablesReference: FlexInt(pRef),
	})
	if err != nil {
		t.Fatalf("Variables(p): %v", err)
	}
	var gotX, gotY bool
	for _, v := range varsRes.Variables {
		if v.Name == "X" && v.Value == "6" {
			gotX = true
		}
		if v.Name == "Y" && v.Value == "7" {
			gotY = true
		}
	}
	if !gotX || !gotY {
		t.Fatalf("expected p.X=6 and p.Y=7, got %+v", varsRes.Variables)
	}

	oldFrame := FlexInt(res.TopFrame.ID)
	evalRes, err := svc.Evaluate(ctx, EvaluateParams{
		SessionID:  FlexInt(res.SessionID),
		Expression: "sum * 2",
		FrameID:    &oldFrame,
	})
	if err != nil || evalRes.Result != "26" {
		t.Fatalf("Evaluate sum*2: res=%+v err=%v", evalRes, err)
	}

	// Restart bumps epoch, rejects oldFrame with ErrStaleEpoch, and re-hits line 13.
	restarted, err := svc.Restart(ctx, RestartParams{
		SessionID:   FlexInt(res.SessionID),
		FullContext: true,
	})
	if err != nil {
		t.Fatalf("Restart delve: %v", err)
	}
	if restarted.Epoch <= res.Epoch {
		t.Fatalf("expected epoch bump on Restart: %d -> %d", res.Epoch, restarted.Epoch)
	}
	if _, err := svc.Evaluate(ctx, EvaluateParams{
		SessionID:  FlexInt(res.SessionID),
		Expression: "sum",
		FrameID:    &oldFrame,
	}); !errors.Is(err, core.ErrStaleEpoch) {
		t.Fatalf("expected ErrStaleEpoch for pre-restart frame handle, got %v", err)
	}
	newFrame := FlexInt(restarted.TopFrame.ID)
	evalAfter, err := svc.Evaluate(ctx, EvaluateParams{
		SessionID:  FlexInt(res.SessionID),
		Expression: "sum",
		FrameID:    &newFrame,
	})
	if err != nil || evalAfter.Result != "13" {
		t.Fatalf("Evaluate after restart: res=%+v err=%v", evalAfter, err)
	}

	cont, err := svc.Continue(ctx, ContinueParams{SessionID: FlexInt(res.SessionID)})
	if err != nil || !cont.Terminated {
		t.Fatalf("expected delve session to terminate on continue, got res=%+v err=%v", cont, err)
	}
}

func TestDelveConditionalWatchpointReadMemoryAndEnvEndToEnd(t *testing.T) {
	dlvPath := requireDelve(t)
	tmp := t.TempDir()
	src := filepath.Join(tmp, "main.go")
	bin := filepath.Join(tmp, "m1dlv")
	code := `package main

import (
	"fmt"
	"os"
)

func main() {
	envVal := os.Getenv("MCP_DAP_TEST_ENV")
	buf := []byte{0x44, 0x33, 0x22, 0x11}
	var watched uint32 = 0x11223344
	sum := 0
	for i := 0; i < 10; i++ {
		sum += i
	}
	watched = 0x55667788
	fmt.Println(envVal, sum, watched, buf)
}
`
	if err := os.WriteFile(src, []byte(code), 0o600); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	if out, err := exec.Command("go", "build", "-trimpath=false", "-gcflags=all=-N -l", "-o", bin, src).CombinedOutput(); err != nil {
		t.Fatalf("go build m1dlv: %v\n%s", err, out)
	}
	bpLine := lineOf(t, code, "sum += i")

	r := router.New()
	svc := New(r, nil)
	defer r.CloseAll(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	res, err := svc.Launch(ctx, LaunchParams{
		Debugger:  "delve",
		Mode:      "binary",
		Path:      bin,
		DelvePath: dlvPath,
		Env:       map[string]string{"MCP_DAP_TEST_ENV": "hello_dlv"},
		Breakpoints: []BreakpointSpec{{
			File:      src,
			Line:      FlexInt(bpLine),
			Condition: "i == 6",
		}},
		FullContext: true,
	})
	if err != nil {
		t.Fatalf("Launch delve: %v", err)
	}
	if res.Terminated || res.TopFrame == nil || res.Context == nil {
		t.Fatalf("expected live stop with context, got %+v", res)
	}
	sid := FlexInt(res.SessionID)
	fvid := FlexInt(res.TopFrame.ID)

	evalI, err := svc.Evaluate(ctx, EvaluateParams{SessionID: sid, Expression: "i", FrameID: &fvid})
	if err != nil || evalI.Result != "6" {
		t.Fatalf("expected conditional stop at i == 6, got res=%+v err=%v", evalI, err)
	}
	evalEnv, err := svc.Evaluate(ctx, EvaluateParams{SessionID: sid, Expression: "envVal", FrameID: &fvid})
	if err != nil || !strings.Contains(evalEnv.Result, "hello_dlv") {
		t.Fatalf("expected MCP_DAP_TEST_ENV=hello_dlv, got res=%+v err=%v", evalEnv, err)
	}

	// ReadMemory using the memoryReference surfaced on slice variable buf.
	// Delve v1.28.0 registers opaque memoryReference tokens for slices and strings.
	var memRef string
	for _, sc := range res.Context.Scopes {
		for _, v := range sc.Variables {
			if v.Name == "buf" && v.MemoryReference != "" {
				memRef = v.MemoryReference
			}
		}
	}
	if memRef == "" {
		t.Fatalf("expected non-empty MemoryReference on slice variable buf:\n%s", res.Context.FormatText())
	}
	mem, err := svc.ReadMemory(ctx, ReadMemoryParams{SessionID: sid, MemoryReference: memRef, Count: 4})
	if err != nil {
		t.Fatalf("ReadMemory(buf=%s): %v", memRef, err)
	}
	if err != nil {
		t.Fatalf("ReadMemory(watched=%s): %v", memRef, err)
	}
	raw, err := base64.StdEncoding.DecodeString(mem.DataBase64)
	if err != nil || len(raw) != 4 {
		t.Fatalf("unexpected readMemory bytes: len=%d err=%v mem=%+v", len(raw), err, mem)
	}
	if got := binary.LittleEndian.Uint32(raw); got != 0x11223344 || mem.HexDump == "" {
		t.Fatalf("expected 0x11223344 from ReadMemory, got 0x%08x dump=%q", got, mem.HexDump)
	}

	// Set a write watchpoint on watched and continue until it mutates.
	info, err := svc.DataBreakpointInfo(ctx, DataBreakpointInfoParams{
		SessionID: sid,
		Name:      "watched",
		FrameID:   &fvid,
	})
	if err != nil || !info.Available || info.DataID == "" {
		t.Fatalf("DataBreakpointInfo(watched): %+v err=%v", info, err)
	}
	if _, err := svc.SetDataBreakpoints(ctx, SetDataBreakpointsParams{
		SessionID:   sid,
		Breakpoints: []DataBreakpointSpec{{DataID: info.DataID, AccessType: "write"}},
	}); err != nil {
		t.Fatalf("SetDataBreakpoints(watched): %v", err)
	}
	wpStop, err := svc.Continue(ctx, ContinueParams{SessionID: sid})
	if err != nil || wpStop.Terminated || wpStop.TopFrame == nil {
		t.Fatalf("expected watchpoint stop on watched mutation, got res=%+v err=%v", wpStop, err)
	}
	wpFrame := FlexInt(wpStop.TopFrame.ID)
	afterEval, err := svc.Evaluate(ctx, EvaluateParams{SessionID: sid, Expression: "watched", FrameID: &wpFrame})
	if err != nil || (!strings.Contains(afterEval.Result, "1432778632") && !strings.Contains(strings.ToLower(afterEval.Result), "55667788")) {
		t.Fatalf("expected watched == 0x55667788 after watchpoint stop (line %d reason %q), got res=%+v err=%v",
			wpStop.TopFrame.Line, wpStop.Reason, afterEval, err)
	}
	if _, err := svc.Stop(ctx, StopParams{SessionID: sid}); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}
