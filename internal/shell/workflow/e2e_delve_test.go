package workflow

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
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
