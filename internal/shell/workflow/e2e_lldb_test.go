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

func requireLLDBAndCC(t *testing.T) string {
	t.Helper()
	lldbPath, err := adapter.ResolveLLDBDAPPath("")
	if err != nil {
		t.Skipf("lldb-dap not available: %v", err)
	}
	if _, err := exec.LookPath("gcc"); err != nil {
		t.Skip("gcc not found in PATH")
	}
	return lldbPath
}

func TestLLDBSingleSessionEnvConditionalWatchpointAndReadMemoryEndToEnd(t *testing.T) {
	lldbPath := requireLLDBAndCC(t)
	tmp := t.TempDir()
	src := filepath.Join(tmp, "lldb_m2.c")
	bin := filepath.Join(tmp, "lldb_m2")
	code := `#include <stdio.h>
#include <stdlib.h>

volatile unsigned int magic = 0x11223344u;

int main(void) {
    const char *env_val = getenv("MCP_DAP_TEST_ENV");
    const char *path_val = getenv("PATH");
    int sum = 0;
    for (int i = 0; i < 10; i++) {
        sum += i;
    }
    magic = 0x55667788u;
    printf("%s %s %d %u\n", env_val ? env_val : "", path_val ? "ok" : "missing", sum, magic);
    return 0;
}
`
	if err := os.WriteFile(src, []byte(code), 0o600); err != nil {
		t.Fatalf("write lldb_m2.c: %v", err)
	}
	if out, err := exec.Command("gcc", "-g", "-O0", "-o", bin, src).CombinedOutput(); err != nil {
		t.Fatalf("gcc lldb_m2.c: %v\n%s", err, out)
	}
	bpLine := lineOf(t, code, "sum += i;")

	r := router.New()
	svc := New(r, nil)
	defer r.CloseAll(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	res, err := svc.Launch(ctx, LaunchParams{
		Debugger: "lldb",
		Mode:     "binary",
		Path:     bin,
		LLDBPath: lldbPath,
		Env:      map[string]string{"MCP_DAP_TEST_ENV": "hello_lldb"},
		Breakpoints: []BreakpointSpec{{
			File:      src,
			Line:      FlexInt(bpLine),
			Condition: "i == 7",
		}},
		FullContext: true,
	})
	if err != nil {
		t.Fatalf("Launch lldb: %v", err)
	}
	if res.Terminated || res.TopFrame == nil || res.Context == nil {
		t.Fatalf("expected live stop on conditional breakpoint, got %+v", res)
	}
	sid := FlexInt(res.SessionID)
	fvid := FlexInt(res.TopFrame.ID)

	evalI, err := svc.Evaluate(ctx, EvaluateParams{SessionID: sid, Expression: "i", FrameID: &fvid})
	if err != nil || strings.TrimSpace(evalI.Result) != "7" {
		t.Fatalf("expected conditional stop at i == 7, got res=%+v err=%v", evalI, err)
	}
	evalEnv, err := svc.Evaluate(ctx, EvaluateParams{SessionID: sid, Expression: "env_val", FrameID: &fvid})
	if err != nil || !strings.Contains(evalEnv.Result, "hello_lldb") {
		t.Fatalf("expected MCP_DAP_TEST_ENV=hello_lldb, got res=%+v err=%v", evalEnv, err)
	}
	evalPath, err := svc.Evaluate(ctx, EvaluateParams{SessionID: sid, Expression: "path_val != 0", FrameID: &fvid})
	if err != nil || (!strings.Contains(evalPath.Result, "true") && !strings.Contains(evalPath.Result, "1")) {
		t.Fatalf("expected inherited PATH to remain non-NULL, got res=%+v err=%v", evalPath, err)
	}

	// ReadMemory on &magic.
	addrEval, err := svc.Evaluate(ctx, EvaluateParams{SessionID: sid, Expression: "&magic", FrameID: &fvid})
	if err != nil {
		t.Fatalf("Evaluate(&magic): %v", err)
	}
	memRef := addrEval.MemoryReference
	if memRef == "" {
		for _, tok := range strings.Fields(addrEval.Result) {
			if strings.HasPrefix(tok, "0x") {
				memRef = tok
				break
			}
		}
	}
	mem, err := svc.ReadMemory(ctx, ReadMemoryParams{SessionID: sid, MemoryReference: memRef, Count: 4})
	if err != nil {
		t.Fatalf("ReadMemory(&magic=%s): %v", memRef, err)
	}
	raw, err := base64.StdEncoding.DecodeString(mem.DataBase64)
	if err != nil || len(raw) != 4 {
		t.Fatalf("unexpected readMemory bytes: len=%d err=%v mem=%+v", len(raw), err, mem)
	}
	if got := binary.LittleEndian.Uint32(raw); got != 0x11223344 || mem.HexDump == "" {
		t.Fatalf("expected 0x11223344 from ReadMemory, got 0x%08x dump=%q", got, mem.HexDump)
	}

	// Disassemble at TopFrame.InstructionPointerReference.
	if res.TopFrame.InstructionPointerReference == "" {
		t.Fatalf("expected InstructionPointerReference on lldb top frame: %+v", res.TopFrame)
	}
	dis, err := svc.Disassemble(ctx, DisassembleParams{
		SessionID:        sid,
		MemoryReference:  res.TopFrame.InstructionPointerReference,
		InstructionCount: 4,
		ResolveSymbols:   true,
	})
	if err != nil || len(dis.Instructions) == 0 {
		t.Fatalf("Disassemble failed: res=%+v err=%v", dis, err)
	}

	// Data watchpoint on &magic. Pass explicit byte length only when the adapter
	// advertises supportsDataBreakpointBytes (LLVM 23.1.7 lldb-dap computes "0 bytes"
	// with asAddress=true, while older Ubuntu lldb-dap omits supportsDataBreakpointBytes).
	caps, err := r.Capabilities(res.SessionID)
	if err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	if boolCap(caps.SupportsDataBreakpoints) {
		var watchBytes FlexInt
		if boolCap(caps.SupportsDataBreakpointBytes) {
			watchBytes = 4
		}
		wpInfo, err := svc.DataBreakpointInfo(ctx, DataBreakpointInfoParams{
			SessionID: sid,
			Name:      "&magic",
			FrameID:   &fvid,
			Bytes:     watchBytes,
		})
		if err != nil || !wpInfo.Available || wpInfo.DataID == "" {
			t.Fatalf("DataBreakpointInfo(&magic): %+v err=%v", wpInfo, err)
		}
		if _, err := svc.SetDataBreakpoints(ctx, SetDataBreakpointsParams{
			SessionID:   sid,
			Breakpoints: []DataBreakpointSpec{{DataID: wpInfo.DataID, AccessType: "write"}},
		}); err != nil {
			t.Fatalf("SetDataBreakpoints(&magic): %v", err)
		}
		wpStop, err := svc.Continue(ctx, ContinueParams{SessionID: sid})
		if err != nil || wpStop.Terminated || wpStop.TopFrame == nil {
			t.Fatalf("expected watchpoint stop on magic mutation, got res=%+v err=%v", wpStop, err)
		}
		wpFrame := FlexInt(wpStop.TopFrame.ID)
		afterMagic, err := svc.Evaluate(ctx, EvaluateParams{SessionID: sid, Expression: "magic", FrameID: &wpFrame})
		if err != nil || (!strings.Contains(afterMagic.Result, "1432778632") && !strings.Contains(strings.ToLower(afterMagic.Result), "55667788")) {
			t.Fatalf("expected magic == 0x55667788 after watchpoint stop, got res=%+v err=%v", afterMagic, err)
		}
	}

	// Restart bumps epoch and invalidates pre-restart handles.
	restarted, err := svc.Restart(ctx, RestartParams{SessionID: sid})
	if err != nil {
		t.Fatalf("Restart lldb: %v", err)
	}
	if restarted.Epoch <= res.Epoch {
		t.Fatalf("expected epoch bump: %d -> %d", res.Epoch, restarted.Epoch)
	}
	if _, err := svc.Evaluate(ctx, EvaluateParams{SessionID: sid, Expression: "i", FrameID: &fvid}); !errors.Is(err, core.ErrStaleEpoch) {
		t.Fatalf("expected ErrStaleEpoch for pre-restart frame handle, got %v", err)
	}
	if _, err := svc.Stop(ctx, StopParams{SessionID: sid}); err != nil {
		t.Fatalf("Stop lldb: %v", err)
	}
}
