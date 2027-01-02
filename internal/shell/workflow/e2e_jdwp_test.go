package workflow

import (
	"bufio"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pngdeity/mcp-dap-router/internal/shell/adapter"
	"github.com/pngdeity/mcp-dap-router/internal/shell/router"
)

func requireJavaAndJDWPDAP(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not found in PATH")
	}
	if _, err := exec.LookPath("java"); err != nil {
		t.Skip("java not found in PATH")
	}
	binPath, err := adapter.ResolveJDWPDAPPath("")
	if err != nil {
		t.Skipf("jdwp-dap not available: %v", err)
	}
	return binPath
}

func compileJavaFixture(t *testing.T, name, src string) (dir, srcPath string) {
	t.Helper()
	dir = t.TempDir()
	srcPath = filepath.Join(dir, name)
	if err := os.WriteFile(srcPath, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("javac", "-g", "-d", dir, srcPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("javac failed: %v\n%s", err, out)
	}
	return dir, srcPath
}

func TestJDWPLaunchAndProbeEndToEnd(t *testing.T) {
	jdwpDAPPath := requireJavaAndJDWPDAP(t)

	// 1. Launch + breakpoint + Evaluate + Step + Continue.
	launchSrc := `public class JdwpApp {
    static int compute(int x) {
        int doubled = x * 2;
        int total = doubled + 7;
        return total;
    }
    public static void main(String[] args) {
        System.out.println("JAVA_OUT=" + compute(5));
    }
}
`
	dir, srcPath := compileJavaFixture(t, "JdwpApp.java", launchSrc)

	r := router.New()
	svc := New(r, nil)
	defer r.CloseAll(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	res, err := svc.Launch(ctx, LaunchParams{
		Debugger:    "java",
		Mode:        "binary",
		Path:        filepath.Join(dir, "JdwpApp.class"),
		Cwd:         dir,
		JDWPDAPPath: jdwpDAPPath,
		Breakpoints: []BreakpointSpec{{File: srcPath, Line: 4}},
		FullContext: true,
	})
	if err != nil {
		t.Fatalf("Launch java: %v", err)
	}
	if res.Terminated || res.TopFrame == nil || res.TopFrame.Line != 4 {
		t.Fatalf("expected stop at JdwpApp.java:4, got %+v", res)
	}
	fvid := FlexInt(res.TopFrame.ID)
	evalRes, err := svc.Evaluate(ctx, EvaluateParams{
		SessionID:  FlexInt(res.SessionID),
		Expression: "doubled",
		FrameID:    &fvid,
	})
	if err != nil || evalRes.Result != "10" {
		t.Fatalf("Evaluate(doubled): res=%+v err=%v", evalRes, err)
	}
	stepRes, err := svc.Step(ctx, StepParams{SessionID: FlexInt(res.SessionID), Mode: "over"})
	if err != nil || stepRes.Terminated || stepRes.TopFrame == nil || stepRes.TopFrame.Line != 5 {
		t.Fatalf("Step over: res=%+v err=%v", stepRes, err)
	}
	contRes, err := svc.Continue(ctx, ContinueParams{SessionID: FlexInt(res.SessionID)})
	if err != nil || !contRes.Terminated {
		t.Fatalf("Continue: res=%+v err=%v", contRes, err)
	}
	if joined := strings.Join(contRes.Output, "\n"); !strings.Contains(joined, "JAVA_OUT=17") {
		t.Fatalf("expected JAVA_OUT=17, got %q", joined)
	}

	// 2. One-shot Probe attach against a live suspend=n JVM + clean detach.
	loopSrc := `public class JdwpLoop {
    public static void main(String[] args) throws Exception {
        String token = "LIVE-TOK-99";
        for (int i = 0; i < 40; i++) {
            int cur = i * 3;
            if (cur < 0) System.out.println(token + cur);
            Thread.sleep(100);
        }
        System.out.println("LOOP_DONE");
    }
}
`
	loopDir, loopSrcPath := compileJavaFixture(t, "JdwpLoop.java", loopSrc)
	cmd := exec.Command("java", "-agentlib:jdwp=transport=dt_socket,server=y,suspend=n,address=127.0.0.1:0", "-cp", loopDir, "JdwpLoop")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}()

	br := bufio.NewReader(stdout)
	port := ""
	for {
		line, rerr := br.ReadString('\n')
		if rerr != nil {
			t.Fatalf("reading JDWP port: %v", rerr)
		}
		const prefix = "Listening for transport dt_socket at address:"
		if idx := strings.Index(line, prefix); idx >= 0 {
			raw := strings.TrimSpace(line[idx+len(prefix):])
			if _, p, ok := strings.Cut(raw, ":"); ok {
				raw = p
			}
			if _, perr := strconv.Atoi(raw); perr != nil {
				t.Fatalf("bad JDWP port %q: %v", raw, perr)
			}
			port = raw
			break
		}
	}
	var outBuf strings.Builder
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		b, _ := io.ReadAll(br)
		outBuf.Write(b)
	}()

	probeRes, err := svc.Probe(ctx, ProbeParams{
		Debugger:    "java",
		Host:        "127.0.0.1",
		Port:        port,
		Cwd:         loopDir,
		JDWPDAPPath: jdwpDAPPath,
		Breakpoints: []BreakpointSpec{{File: loopSrcPath, Line: 5}},
		Expressions: []string{"token", "i"},
	})
	if err != nil {
		t.Fatalf("Probe java attach: %v", err)
	}
	if probeRes.Terminated || probeRes.Reason != "breakpoint" {
		t.Fatalf("expected breakpoint stop from probe, got %+v", probeRes)
	}
	foundTok := false
	for _, ev := range probeRes.Evaluations {
		if ev.Expression == "token" && ev.Result == `"LIVE-TOK-99"` {
			foundTok = true
		}
	}
	if !foundTok {
		t.Fatalf("expected token evaluation in probe result, got %+v", probeRes.Evaluations)
	}

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	select {
	case werr := <-waitCh:
		if werr != nil {
			t.Fatalf("attached JVM failed after probe detach: %v", werr)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("attached JVM appears hung after probe detach")
	}
	<-readDone
	if !strings.Contains(outBuf.String(), "LOOP_DONE") {
		t.Fatalf("expected LOOP_DONE in JVM output, got %q", outBuf.String())
	}
}
