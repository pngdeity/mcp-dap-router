package workflow

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pngdeity/mcp-dap-router/internal/core"
	"github.com/pngdeity/mcp-dap-router/internal/shell/router"
)

func requireGDBAndGCC(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("gdb"); err != nil {
		t.Skip("gdb not found in PATH")
	}
	if _, err := exec.LookPath("gcc"); err != nil {
		t.Skip("gcc not found in PATH")
	}
}

func compileC(t *testing.T, relSrc string) (srcAbs, binPath string) {
	t.Helper()
	srcAbs, err := filepath.Abs(filepath.Join("..", "..", "..", relSrc))
	if err != nil {
		t.Fatalf("abs src: %v", err)
	}
	binPath = filepath.Join(t.TempDir(), "prog")
	out, err := exec.Command("gcc", "-g", "-O0", "-o", binPath, srcAbs).CombinedOutput()
	if err != nil {
		t.Fatalf("gcc %s failed: %v\n%s", srcAbs, err, out)
	}
	return srcAbs, binPath
}

func TestGDBSingleSessionEndToEnd(t *testing.T) {
	requireGDBAndGCC(t)
	srcAbs, binPath := compileC(t, "testdata/c/frames/main.c")

	r := router.New()
	svc := New(r, nil)
	defer r.CloseAll(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	res, err := svc.Launch(ctx, LaunchParams{
		Debugger:    "gdb",
		Mode:        "binary",
		Path:        binPath,
		Breakpoints: []BreakpointSpec{{File: srcAbs, Line: 30}},
	})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if res.Terminated {
		t.Fatalf("program terminated unexpectedly before breakpoint")
	}
	if res.SessionID == 0 || res.ThreadID == 0 || res.TopFrame == nil || res.TopFrame.ID == 0 {
		t.Fatalf("expected virtualized non-zero IDs, got %+v", res)
	}
	if res.TopFrame.Line != 30 {
		t.Fatalf("expected stop at line 30, got line %d (%s)", res.TopFrame.Line, res.TopFrame.Name)
	}

	ctxRes, err := svc.Context(ctx, ContextParams{
		SessionID: FlexInt(res.SessionID),
	})
	if err != nil {
		t.Fatalf("Context: %v", err)
	}
	if len(ctxRes.Frames) < 3 {
		t.Fatalf("expected nested frames, got %d: %+v", len(ctxRes.Frames), ctxRes.Frames)
	}
	if len(ctxRes.Frames[0].Snippet) == 0 {
		t.Fatalf("expected source snippet on top frame, got %+v", ctxRes.Frames[0])
	}
	var localRef core.VirtualID
	foundLocal := false
	for _, sc := range ctxRes.Scopes {
		for _, v := range sc.Variables {
			if v.Name == "local" {
				foundLocal = true
				localRef = v.VariablesReference
			}
		}
	}
	if !foundLocal {
		t.Fatalf("expected local variable in scopes: %s", ctxRes.FormatText())
	}
	if localRef == 0 {
		t.Fatalf("expected expandable variablesReference for struct local: %s", ctxRes.FormatText())
	}
	varsRes, err := svc.Variables(ctx, VariablesParams{
		SessionID:          FlexInt(res.SessionID),
		VariablesReference: FlexInt(localRef),
	})
	if err != nil {
		t.Fatalf("Variables(local): %v", err)
	}
	foundX := false
	for _, v := range varsRes.Variables {
		if v.Name == "x" && strings.Contains(v.Value, "13") {
			foundX = true
		}
	}
	if !foundX {
		t.Fatalf("expected local.x=13 from Variables(), got %+v", varsRes.Variables)
	}

	// Evaluate in top frame (GDB raw frameId=0 behind non-zero VirtualID).
	fvid := FlexInt(ctxRes.Frames[0].ID)
	evalRes, err := svc.Evaluate(ctx, EvaluateParams{
		SessionID:  FlexInt(res.SessionID),
		Expression: "local.x",
		FrameID:    &fvid,
	})
	if err != nil {
		t.Fatalf("Evaluate local.x: %v", err)
	}
	if !strings.Contains(evalRes.Result, "13") {
		t.Fatalf("expected local.x == 13, got %q", evalRes.Result)
	}

	stepRes, err := svc.Step(ctx, StepParams{
		SessionID: FlexInt(res.SessionID),
		Mode:      "over",
	})
	if err != nil {
		t.Fatalf("Step over: %v", err)
	}
	if stepRes.Terminated || stepRes.TopFrame == nil || stepRes.TopFrame.Line != 31 {
		t.Fatalf("expected step to line 31, got %+v", stepRes)
	}

	if _, err := svc.Stop(ctx, StopParams{SessionID: FlexInt(res.SessionID)}); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestGDBMultiSessionIsolationEndToEnd(t *testing.T) {
	requireGDBAndGCC(t)
	helloSrc, helloBin := compileC(t, "testdata/c/helloworld/main.c")
	framesSrc, framesBin := compileC(t, "testdata/c/frames/main.c")

	r := router.New()
	svc := New(r, nil)
	defer r.CloseAll(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	s1, err := svc.Launch(ctx, LaunchParams{
		Debugger:    "gdb",
		Mode:        "binary",
		Path:        helloBin,
		Breakpoints: []BreakpointSpec{{File: helloSrc, Line: 5}},
	})
	if err != nil {
		t.Fatalf("Launch s1: %v", err)
	}
	s2, err := svc.Launch(ctx, LaunchParams{
		Debugger:    "gdb",
		Mode:        "binary",
		Path:        framesBin,
		Breakpoints: []BreakpointSpec{{File: framesSrc, Line: 30}},
	})
	if err != nil {
		t.Fatalf("Launch s2: %v", err)
	}

	if s1.SessionID == s2.SessionID {
		t.Fatalf("expected distinct session IDs")
	}
	if s1.ThreadID == s2.ThreadID || s1.TopFrame.ID == s2.TopFrame.ID {
		t.Fatalf("expected distinct VirtualIDs across two real GDB sessions: s1=%+v s2=%+v", s1, s2)
	}

	// Stop session 1 and assert its frame handle no longer resolves while session 2 keeps working.
	if _, err := svc.Stop(ctx, StopParams{SessionID: FlexInt(s1.SessionID)}); err != nil {
		t.Fatalf("Stop s1: %v", err)
	}
	if _, err := r.Resolve(s1.TopFrame.ID, core.KindFrame); err == nil {
		t.Fatal("expected s1 handle to stop resolving after Stop")
	}

	fvid2 := FlexInt(s2.TopFrame.ID)
	eval2, err := svc.Evaluate(ctx, EvaluateParams{
		SessionID:  FlexInt(s2.SessionID),
		Expression: "local.x",
		FrameID:    &fvid2,
	})
	if err != nil {
		t.Fatalf("s2 Evaluate after s1 stopped: %v", err)
	}
	if !strings.Contains(eval2.Result, "13") {
		t.Fatalf("expected s2 local.x == 13, got %q", eval2.Result)
	}

	step2, err := svc.Step(ctx, StepParams{SessionID: FlexInt(s2.SessionID), Mode: "over"})
	if err != nil {
		t.Fatalf("s2 Step after s1 stopped: %v", err)
	}
	if step2.TopFrame == nil || step2.TopFrame.Line != 31 {
		t.Fatalf("expected s2 at line 31, got %+v", step2)
	}
}

func TestGDBAttachEndToEnd(t *testing.T) {
	requireGDBAndGCC(t)
	tmp := t.TempDir()
	src := filepath.Join(tmp, "sleeper.c")
	bin := filepath.Join(tmp, "sleeper")
	code := `#include <unistd.h>
#ifdef __linux__
#include <sys/prctl.h>
#endif
int marker = 77;
int main(void) {
#ifdef __linux__
    prctl(PR_SET_PTRACER, PR_SET_PTRACER_ANY, 0, 0, 0);
#endif
    while (1) {
        usleep(10000);
    }
    return 0;
}
`
	if err := os.WriteFile(src, []byte(code), 0o600); err != nil {
		t.Fatalf("write sleeper.c: %v", err)
	}
	if out, err := exec.Command("gcc", "-g", "-O0", "-o", bin, src).CombinedOutput(); err != nil {
		t.Fatalf("gcc sleeper.c: %v\n%s", err, out)
	}

	child := exec.Command(bin)
	if err := child.Start(); err != nil {
		t.Fatalf("start sleeper: %v", err)
	}
	defer func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	}()
	time.Sleep(50 * time.Millisecond)

	r := router.New()
	svc := New(r, nil)
	defer r.CloseAll(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	res, err := svc.Attach(ctx, AttachParams{
		Debugger:    "gdb",
		ProcessID:   FlexInt(child.Process.Pid),
		Path:        bin,
		StopOnEntry: true,
	})
	if err != nil {
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "operation not permitted") || strings.Contains(msg, "ptrace") || strings.Contains(msg, "permission denied") {
			t.Skipf("host ptrace policy disallows attach: %v", err)
		}
		t.Fatalf("Attach: %v", err)
	}
	if res.SessionID == 0 || res.ThreadID == 0 {
		t.Fatalf("expected virtualized IDs on attach, got %+v", res)
	}
	ev, err := svc.Evaluate(ctx, EvaluateParams{
		SessionID:  FlexInt(res.SessionID),
		Expression: "marker",
	})
	if err != nil || !strings.Contains(ev.Result, "77") {
		t.Fatalf("Attach evaluate marker: res=%+v err=%v", ev, err)
	}
	if _, err := svc.Stop(ctx, StopParams{SessionID: FlexInt(res.SessionID), Detach: true}); err != nil {
		t.Fatalf("Detach: %v", err)
	}
}

func TestGDBRestartBumpsEpochAndRejectsStaleHandles(t *testing.T) {
	requireGDBAndGCC(t)
	srcAbs, binPath := compileC(t, "testdata/c/frames/main.c")

	r := router.New()
	svc := New(r, nil)
	defer r.CloseAll(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	first, err := svc.Launch(ctx, LaunchParams{
		Debugger:    "gdb",
		Mode:        "binary",
		Path:        binPath,
		Breakpoints: []BreakpointSpec{{File: srcAbs, Line: 30}},
	})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	oldFrame := FlexInt(first.TopFrame.ID)

	restarted, err := svc.Restart(ctx, RestartParams{
		SessionID: FlexInt(first.SessionID),
	})
	if err != nil {
		t.Fatalf("Restart: %v", err)
	}
	if restarted.Epoch <= first.Epoch {
		t.Fatalf("expected epoch bump: %d -> %d", first.Epoch, restarted.Epoch)
	}
	if _, err := svc.Evaluate(ctx, EvaluateParams{
		SessionID:  FlexInt(first.SessionID),
		Expression: "local.x",
		FrameID:    &oldFrame,
	}); !errors.Is(err, core.ErrStaleEpoch) {
		t.Fatalf("expected ErrStaleEpoch for pre-restart handle, got %v", err)
	}
	newFrame := FlexInt(restarted.TopFrame.ID)
	evalRes, err := svc.Evaluate(ctx, EvaluateParams{
		SessionID:  FlexInt(first.SessionID),
		Expression: "local.x",
		FrameID:    &newFrame,
	})
	if err != nil || !strings.Contains(evalRes.Result, "13") {
		t.Fatalf("Evaluate after restart failed: res=%+v err=%v", evalRes, err)
	}
}
