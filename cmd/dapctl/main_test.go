//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pngdeity/mcp-dap-router/internal/shell/adapter"
	"github.com/pngdeity/mcp-dap-router/internal/shell/daemon"
	"github.com/pngdeity/mcp-dap-router/internal/shell/dapwire"
	"github.com/pngdeity/mcp-dap-router/internal/shell/router"
	"github.com/pngdeity/mcp-dap-router/internal/shell/workflow"
)

type fakeState struct {
	mu            sync.Mutex
	lastCwd       string
	lastProgram   string
	sawFuncBPCall bool
	lastFuncBPs   []any
}

func startTestDaemon(t *testing.T) (string, *fakeState, func()) {
	t.Helper()
	st := &fakeState{}
	factory := func(cfg workflow.BackendConfig) (adapter.Backend, error) {
		st.mu.Lock()
		st.lastCwd = cfg.Cwd
		st.mu.Unlock()
		c1, c2 := net.Pipe()
		sc := dapwire.NewConn(c2)
		go func() {
			defer sc.Close()
			var evSeq int32 = 100
			var respSeq int32 = 1
			sendResp := func(reqSeq int32, cmd string, body any) {
				respSeq++
				b, _ := dapwire.BuildResponse(respSeq, reqSeq, cmd, true, "", body)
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
					sendResp(env.Seq, env.Command, map[string]any{"supportsConfigurationDoneRequest": true})
					sendEvent("initialized", nil)
				case "launch":
					var req struct {
						Arguments map[string]any `json:"arguments"`
					}
					_ = json.Unmarshal(raw, &req)
					if p, ok := req.Arguments["program"].(string); ok {
						st.mu.Lock()
						st.lastProgram = p
						st.mu.Unlock()
					}
					sendResp(env.Seq, env.Command, nil)
				case "setFunctionBreakpoints":
					var req struct {
						Arguments struct {
							Breakpoints []any `json:"breakpoints"`
						} `json:"arguments"`
					}
					_ = json.Unmarshal(raw, &req)
					st.mu.Lock()
					st.sawFuncBPCall = true
					st.lastFuncBPs = req.Arguments.Breakpoints
					st.mu.Unlock()
					sendResp(env.Seq, env.Command, map[string]any{"breakpoints": []any{}})
				case "configurationDone":
					sendResp(env.Seq, env.Command, nil)
					sendEvent("stopped", map[string]any{"reason": "entry", "threadId": 1})
				case "stackTrace":
					sendResp(env.Seq, env.Command, map[string]any{
						"stackFrames": []map[string]any{{"id": 0, "name": "main", "line": 1, "column": 1}},
					})
				case "scopes":
					sendResp(env.Seq, env.Command, map[string]any{
						"scopes": []map[string]any{{"name": "Locals", "variablesReference": 7}},
					})
				case "variables":
					sendResp(env.Seq, env.Command, map[string]any{
						"variables": []map[string]any{{"name": "count", "value": "99", "type": "int", "variablesReference": 0}},
					})
				case "disconnect":
					sendResp(env.Seq, env.Command, nil)
					return
				default:
					sendResp(env.Seq, env.Command, nil)
				}
			}
		}()
		return &adapter.PipeBackend{RWC: c1, ID: "fake", Cwd: cfg.Cwd}, nil
	}

	sock := filepath.Join(t.TempDir(), "dapctl.sock")
	srv := daemon.New(workflow.New(router.New(), factory), sock)
	if err := srv.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	return sock, st, func() {
		cancel()
		<-done
	}
}

func TestParseBreaksResolvesRelativePaths(t *testing.T) {
	bps, err := parseBreaks("/work/proj", "src/main.c:12,/abs/a.c:5,MyFunc")
	if err != nil {
		t.Fatalf("parseBreaks: %v", err)
	}
	if len(bps) != 3 {
		t.Fatalf("expected 3 breakpoints, got %+v", bps)
	}
	if bps[0].File != "/work/proj/src/main.c" || bps[0].Line != 12 {
		t.Fatalf("unexpected relative bp: %+v", bps[0])
	}
	if bps[1].File != "/abs/a.c" || bps[1].Line != 5 {
		t.Fatalf("unexpected abs bp: %+v", bps[1])
	}
	if bps[2].Function != "MyFunc" {
		t.Fatalf("unexpected func bp: %+v", bps[2])
	}
	if _, err := parseBreaks("/work", "bad.c:abc"); err == nil {
		t.Fatal("expected error for invalid line number")
	}
}

func TestCLILaunchCwdFrameZeroVarsRestartAndClearFuncBP(t *testing.T) {
	sock, st, cleanup := startTestDaemon(t)
	defer cleanup()

	ctx := context.Background()
	var stdout, stderr bytes.Buffer

	// Launch with explicit --cwd and relative --path.
	customCwd := filepath.Join(t.TempDir(), "app")
	if err := run(ctx, []string{
		"launch", "--socket", sock, "--no-autospawn",
		"--cwd", customCwd, "--path", "./bin/prog", "--stop-on-entry", "--full", "--json",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("launch: %v (stderr=%s)", err, stderr.String())
	}
	var launchRes workflow.StopResult
	if err := json.Unmarshal(stdout.Bytes(), &launchRes); err != nil {
		t.Fatalf("decode launch json: %v", err)
	}
	st.mu.Lock()
	gotCwd, gotProg := st.lastCwd, st.lastProgram
	st.mu.Unlock()
	if gotCwd != customCwd || gotProg != filepath.Join(customCwd, "bin/prog") {
		t.Fatalf("daemon received cwd=%q program=%q, want cwd=%q program=%q", gotCwd, gotProg, customCwd, filepath.Join(customCwd, "bin/prog"))
	}

	// Explicit --frame 0 must NOT silently fall back to the default frame.
	stdout.Reset()
	stderr.Reset()
	if err := run(ctx, []string{"context", "--socket", sock, "--session", "1", "--frame", "0"}, &stdout, &stderr); err == nil || !strings.Contains(err.Error(), "unknown virtual id") {
		t.Fatalf("expected context --frame 0 to reject unknown virtual id, got %v", err)
	}
	if err := run(ctx, []string{"eval", "--socket", sock, "--session", "1", "--frame", "0", "--expr", "1"}, &stdout, &stderr); err == nil || !strings.Contains(err.Error(), "unknown virtual id") {
		t.Fatalf("expected eval --frame 0 to reject unknown virtual id, got %v", err)
	}

	// vars subcommand expands a virtualized scope reference.
	if len(launchRes.Context.Scopes) == 0 {
		t.Fatal("expected scopes in launch full context")
	}
	scopeRef := launchRes.Context.Scopes[0].VariablesReference
	stdout.Reset()
	if err := run(ctx, []string{"vars", "--socket", sock, "--session", "1", "--ref", scopeRefString(scopeRef)}, &stdout, &stderr); err != nil {
		t.Fatalf("vars: %v", err)
	}
	if !strings.Contains(stdout.String(), "count (int) = 99") {
		t.Fatalf("unexpected vars output: %q", stdout.String())
	}

	// bp --functions "" explicitly clears function breakpoints.
	stdout.Reset()
	if err := run(ctx, []string{"bp", "--socket", sock, "--session", "1", "--functions", ""}, &stdout, &stderr); err != nil {
		t.Fatalf("bp clear functions: %v", err)
	}
	st.mu.Lock()
	sawClear, nBPs := st.sawFuncBPCall, len(st.lastFuncBPs)
	st.mu.Unlock()
	if !sawClear || nBPs != 0 {
		t.Fatalf("expected empty setFunctionBreakpoints call, saw=%t len=%d", sawClear, nBPs)
	}

	// restart bumps epoch from 1 to 2.
	stdout.Reset()
	if err := run(ctx, []string{"restart", "--socket", sock, "--session", "1", "--json"}, &stdout, &stderr); err != nil {
		t.Fatalf("restart: %v", err)
	}
	var restartRes workflow.StopResult
	if err := json.Unmarshal(stdout.Bytes(), &restartRes); err != nil {
		t.Fatalf("decode restart json: %v", err)
	}
	if restartRes.Epoch <= launchRes.Epoch {
		t.Fatalf("expected epoch bump on restart: %d -> %d", launchRes.Epoch, restartRes.Epoch)
	}

	// sessions --json reports the live session.
	stdout.Reset()
	if err := run(ctx, []string{"sessions", "--socket", sock, "--json"}, &stdout, &stderr); err != nil {
		t.Fatalf("sessions: %v", err)
	}
	if !strings.Contains(stdout.String(), `"serverId": 1`) {
		t.Fatalf("unexpected sessions json: %q", stdout.String())
	}
}

func scopeRefString[T ~int64](v T) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestCLITimeoutExpiresOnSilentDaemon(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "silent.sock")
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	go func() {
		conn, aerr := ln.Accept()
		if aerr == nil {
			time.Sleep(500 * time.Millisecond)
			_ = conn.Close()
		}
	}()

	var stdout, stderr bytes.Buffer
	start := time.Now()
	err = run(context.Background(), []string{"sessions", "--socket", sock, "--timeout", "100ms"}, &stdout, &stderr)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("CLI did not honor --timeout: took %v", time.Since(start))
	}
}
