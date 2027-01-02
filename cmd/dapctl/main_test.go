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
	lastEnv       map[string]string
	lastHost      string
	lastPort      string
	lastTarget    string
	lastProgram   string
	sawFuncBPCall bool
	lastFuncBPs   []any
	lastLineBPs   []map[string]any
	lastBPSource  map[string]any
	lastDataBPs   []map[string]any
	lastDataInfo  map[string]any
	lastReadMem   map[string]any
	lastSourceReq map[string]any
}

func startTestDaemon(t *testing.T) (string, *fakeState, func()) {
	t.Helper()
	st := &fakeState{}
	factory := func(cfg workflow.BackendConfig) (adapter.Backend, error) {
		st.mu.Lock()
		st.lastCwd = cfg.Cwd
		st.lastEnv = cfg.Env
		st.lastHost = cfg.Host
		st.lastPort = cfg.Port
		st.lastTarget = cfg.RemoteTarget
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
					sendResp(env.Seq, env.Command, map[string]any{
						"supportsConfigurationDoneRequest":  true,
						"supportsConditionalBreakpoints":    true,
						"supportsHitConditionalBreakpoints": true,
						"supportsLogPoints":                 true,
						"supportsDataBreakpoints":           true,
						"supportsDataBreakpointBytes":       true,
						"supportsReadMemoryRequest":         true,
					})
					sendEvent("initialized", nil)
				case "launch", "attach":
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
				case "setBreakpoints":
					var req struct {
						Arguments struct {
							Source      map[string]any   `json:"source"`
							Breakpoints []map[string]any `json:"breakpoints"`
						} `json:"arguments"`
					}
					_ = json.Unmarshal(raw, &req)
					st.mu.Lock()
					st.lastBPSource = req.Arguments.Source
					st.lastLineBPs = req.Arguments.Breakpoints
					st.mu.Unlock()
					respBPs := make([]map[string]any, 0, len(req.Arguments.Breakpoints))
					for i, bp := range req.Arguments.Breakpoints {
						respBPs = append(respBPs, map[string]any{"id": i + 1, "verified": true, "line": bp["line"]})
					}
					sendResp(env.Seq, env.Command, map[string]any{"breakpoints": respBPs})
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
				case "dataBreakpointInfo":
					var req struct {
						Arguments map[string]any `json:"arguments"`
					}
					_ = json.Unmarshal(raw, &req)
					st.mu.Lock()
					st.lastDataInfo = req.Arguments
					st.mu.Unlock()
					sendResp(env.Seq, env.Command, map[string]any{
						"dataId":      "watch:magic",
						"description": "magic (4 bytes)",
						"accessTypes": []string{"read", "write", "readWrite"},
						"canPersist":  true,
					})
				case "setDataBreakpoints":
					var req struct {
						Arguments struct {
							Breakpoints []map[string]any `json:"breakpoints"`
						} `json:"arguments"`
					}
					_ = json.Unmarshal(raw, &req)
					st.mu.Lock()
					st.lastDataBPs = req.Arguments.Breakpoints
					st.mu.Unlock()
					respBPs := make([]map[string]any, 0, len(req.Arguments.Breakpoints))
					for i := range req.Arguments.Breakpoints {
						respBPs = append(respBPs, map[string]any{"id": 50 + i, "verified": true})
					}
					sendResp(env.Seq, env.Command, map[string]any{"breakpoints": respBPs})
				case "readMemory":
					var req struct {
						Arguments map[string]any `json:"arguments"`
					}
					_ = json.Unmarshal(raw, &req)
					st.mu.Lock()
					st.lastReadMem = req.Arguments
					st.mu.Unlock()
					sendResp(env.Seq, env.Command, map[string]any{
						"address": "0x1000",
						"data":    "RDMiEQ==",
					})
				case "configurationDone":
					sendResp(env.Seq, env.Command, nil)
					sendEvent("stopped", map[string]any{"reason": "entry", "threadId": 1})
				case "continue":
					sendResp(env.Seq, env.Command, map[string]any{"allThreadsContinued": true})
					sendEvent("stopped", map[string]any{"reason": "breakpoint", "threadId": 1})
				case "stackTrace":
					sendResp(env.Seq, env.Command, map[string]any{
						"stackFrames": []map[string]any{{
							"id": 0, "name": "main", "line": 2, "column": 1,
							"source": map[string]any{"name": "virtual.js", "sourceReference": 42},
						}},
					})
				case "source":
					var req struct {
						Arguments map[string]any `json:"arguments"`
					}
					_ = json.Unmarshal(raw, &req)
					st.mu.Lock()
					st.lastSourceReq = req.Arguments
					st.mu.Unlock()
					sendResp(env.Seq, env.Command, map[string]any{
						"content":  "line1\nline2\nline3\nline4\n",
						"mimeType": "text/javascript",
					})
				case "scopes":
					sendResp(env.Seq, env.Command, map[string]any{
						"scopes": []map[string]any{{"name": "Locals", "variablesReference": 7}},
					})
				case "variables":
					sendResp(env.Seq, env.Command, map[string]any{
						"variables": []map[string]any{
							{"name": "count", "value": "99", "type": "int", "variablesReference": 0},
							{"name": "extra", "value": "100", "type": "int", "variablesReference": 0},
						},
					})
				case "evaluate":
					var req struct {
						Arguments struct {
							Expression string `json:"expression"`
						} `json:"arguments"`
					}
					_ = json.Unmarshal(raw, &req)
					sendResp(env.Seq, env.Command, map[string]any{"result": "eval:" + req.Arguments.Expression, "type": "string"})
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

func TestCLIMilestone1FlagsAndSubcommands(t *testing.T) {
	sock, st, cleanup := startTestDaemon(t)
	defer cleanup()

	ctx := context.Background()
	var stdout, stderr bytes.Buffer

	// Invalid --env without '=' must fail loudly.
	if err := run(ctx, []string{"launch", "--socket", sock, "--no-autospawn", "--path", "/tmp/a", "--env", "NOEQUALS"}, &stdout, &stderr); err == nil {
		t.Fatal("expected error for --env without '='")
	}

	// launch with repeatable --env overrides.
	if err := run(ctx, []string{
		"launch", "--socket", sock, "--no-autospawn",
		"--path", "/tmp/prog", "--env", "FOO=bar", "--env", "EMPTY=", "--stop-on-entry", "--json",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("launch --env: %v (stderr=%s)", err, stderr.String())
	}
	st.mu.Lock()
	gotEnv := st.lastEnv
	st.mu.Unlock()
	if gotEnv["FOO"] != "bar" || gotEnv["EMPTY"] != "" || len(gotEnv) != 2 {
		t.Fatalf("unexpected launch env: %#v", gotEnv)
	}

	// Conditional / hit-condition / logpoint bp flags.
	stdout.Reset()
	if err := run(ctx, []string{
		"bp", "--socket", sock, "--session", "1",
		"--file", "/tmp/a.c", "--lines", "10",
		"--condition", "x > 5", "--hit-condition", ">=2", "--log-message", "hi {x}",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("bp conditional: %v", err)
	}
	st.mu.Lock()
	lineBPs := st.lastLineBPs
	st.mu.Unlock()
	if len(lineBPs) != 1 || lineBPs[0]["condition"] != "x > 5" || lineBPs[0]["hitCondition"] != ">=2" || lineBPs[0]["logMessage"] != "hi {x}" {
		t.Fatalf("unexpected conditional bp payload: %#v", lineBPs)
	}

	// data-bp-info, data-bp, and data-bp --clear.
	stdout.Reset()
	if err := run(ctx, []string{
		"data-bp-info", "--socket", sock, "--session", "1", "--name", "magic", "--as-address", "--bytes", "4",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("data-bp-info: %v", err)
	}
	if !strings.Contains(stdout.String(), "watch:magic") {
		t.Fatalf("unexpected data-bp-info output: %q", stdout.String())
	}

	stdout.Reset()
	if err := run(ctx, []string{
		"data-bp", "--socket", sock, "--session", "1", "--data-id", "watch:magic", "--access-type", "write",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("data-bp: %v", err)
	}
	st.mu.Lock()
	dbps := st.lastDataBPs
	st.mu.Unlock()
	if len(dbps) != 1 || dbps[0]["dataId"] != "watch:magic" || dbps[0]["accessType"] != "write" {
		t.Fatalf("unexpected data-bp payload: %#v", dbps)
	}

	stdout.Reset()
	if err := run(ctx, []string{"data-bp", "--socket", sock, "--session", "1", "--clear"}, &stdout, &stderr); err != nil {
		t.Fatalf("data-bp --clear: %v", err)
	}
	st.mu.Lock()
	cleared := st.lastDataBPs
	st.mu.Unlock()
	if len(cleared) != 0 {
		t.Fatalf("expected cleared data breakpoints, got %#v", cleared)
	}

	// read-memory formats base64 payload 0x44 0x33 0x22 0x11 into hex dump.
	stdout.Reset()
	if err := run(ctx, []string{
		"read-memory", "--socket", sock, "--session", "1", "--memory-ref", "0x1000", "--count", "4",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("read-memory: %v", err)
	}
	if !strings.Contains(stdout.String(), "44 33 22 11") || !strings.Contains(stdout.String(), "D3\"") {
		t.Fatalf("unexpected read-memory output: %q", stdout.String())
	}

	// Remote attach with --host and --port.
	stdout.Reset()
	if err := run(ctx, []string{
		"attach", "--socket", sock, "--no-autospawn", "--debugger", "delve",
		"--host", "127.0.0.1", "--port", "2345", "--stop-on-entry",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("attach remote: %v", err)
	}
	st.mu.Lock()
	gotHost, gotPort := st.lastHost, st.lastPort
	st.mu.Unlock()
	if gotHost != "127.0.0.1" || gotPort != "2345" {
		t.Fatalf("unexpected remote attach config: host=%q port=%q", gotHost, gotPort)
	}
}

func TestCLISourceAndSourceRefBreakpoint(t *testing.T) {
	sock, st, cleanup := startTestDaemon(t)
	defer cleanup()

	ctx := context.Background()
	var stdout, stderr bytes.Buffer

	if err := run(ctx, []string{
		"launch", "--socket", sock, "--no-autospawn",
		"--path", "/tmp/virtual.js", "--stop-on-entry", "--json",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("launch: %v (stderr=%s)", err, stderr.String())
	}
	var launchRes workflow.StopResult
	if err := json.Unmarshal(stdout.Bytes(), &launchRes); err != nil {
		t.Fatalf("decode launch json: %v", err)
	}
	if launchRes.TopFrame == nil || launchRes.TopFrame.SourceReference == 0 {
		t.Fatalf("expected virtual SourceReference on topFrame, got %+v", launchRes.TopFrame)
	}
	srcRef := scopeRefString(launchRes.TopFrame.SourceReference)

	// Text output for windowed source.
	stdout.Reset()
	if err := run(ctx, []string{
		"source", "--socket", sock, "--session", "1",
		"--source-ref", srcRef, "--start-line", "2", "--line-count", "2",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("source text: %v", err)
	}
	out := stdout.String()
	if !strings.Contains(out, "[text/javascript]") || !strings.Contains(out, "lines 2-3 of 4 (truncated)") || !strings.Contains(out, "2: line2") || !strings.Contains(out, "3: line3") {
		t.Fatalf("unexpected source text output: %q", out)
	}
	st.mu.Lock()
	rawRef, _ := st.lastSourceReq["sourceReference"].(float64)
	st.mu.Unlock()
	if rawRef != 42 {
		t.Fatalf("expected raw sourceReference=42 on wire, got %#v", st.lastSourceReq)
	}

	// JSON output for source.
	stdout.Reset()
	if err := run(ctx, []string{
		"source", "--socket", sock, "--session", "1",
		"--source-ref", srcRef, "--start-line", "2", "--line-count", "2", "--json",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("source json: %v", err)
	}
	var srcRes workflow.SourceResult
	if err := json.Unmarshal(stdout.Bytes(), &srcRes); err != nil {
		t.Fatalf("decode source json: %v", err)
	}
	if srcRes.StartLine != 2 || srcRes.EndLine != 3 || srcRes.TotalLines != 4 || !srcRes.Truncated {
		t.Fatalf("unexpected source json: %+v", srcRes)
	}

	// Breakpoint using --source-ref.
	stdout.Reset()
	if err := run(ctx, []string{
		"bp", "--socket", sock, "--session", "1",
		"--source-ref", srcRef, "--lines", "3",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("bp --source-ref: %v", err)
	}
	st.mu.Lock()
	bpSrcRef, _ := st.lastBPSource["sourceReference"].(float64)
	st.mu.Unlock()
	if bpSrcRef != 42 {
		t.Fatalf("expected raw source.sourceReference=42 in setBreakpoints, got %#v", st.lastBPSource)
	}
}

func TestCLIAdaptersAndVersionWithoutDaemon(t *testing.T) {
	ctx := context.Background()
	var stdout, stderr bytes.Buffer

	if err := run(ctx, []string{"adapters"}, &stdout, &stderr); err != nil {
		t.Fatalf("adapters: %v", err)
	}
	if !strings.Contains(stdout.String(), "Debug adapters (") {
		t.Fatalf("unexpected adapters output: %q", stdout.String())
	}

	stdout.Reset()
	if err := run(ctx, []string{"adapters", "--json"}, &stdout, &stderr); err != nil {
		t.Fatalf("adapters --json: %v", err)
	}
	var res workflow.AdaptersResult
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("decode adapters json: %v", err)
	}
	if res.Total != 9 || len(res.Adapters) != 9 {
		t.Fatalf("expected 9 adapters in json output, got %+v", res)
	}

	stdout.Reset()
	if err := run(ctx, []string{"version"}, &stdout, &stderr); err != nil {
		t.Fatalf("version: %v", err)
	}
	if !strings.HasPrefix(stdout.String(), "dapctl ") {
		t.Fatalf("unexpected version output: %q", stdout.String())
	}

	stdout.Reset()
	if err := run(ctx, []string{"version", "--json"}, &stdout, &stderr); err != nil {
		t.Fatalf("version --json: %v", err)
	}
	var v struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &v); err != nil || v.Version == "" {
		t.Fatalf("unexpected version json: %q err=%v", stdout.String(), err)
	}

	stdout.Reset()
	if err := run(ctx, []string{"--version"}, &stdout, &stderr); err != nil {
		t.Fatalf("--version: %v", err)
	}
	if !strings.HasPrefix(stdout.String(), "dapctl ") {
		t.Fatalf("unexpected --version output: %q", stdout.String())
	}
}

func TestCLIProbeViaSocketAndExpressions(t *testing.T) {
	sock, st, cleanup := startTestDaemon(t)
	defer cleanup()

	ctx := context.Background()
	var stdout, stderr bytes.Buffer

	if err := run(ctx, []string{
		"probe", "--socket", sock, "--no-autospawn",
		"--path", "/tmp/prog", "--break", "/tmp/a.c:10",
		"--condition", "i == 42", "--expr", "count+1",
		"--max-vars", "1", "--json",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("probe: %v (stderr=%s)", err, stderr.String())
	}
	var res workflow.ProbeResult
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("decode probe json: %v (raw=%s)", err, stdout.String())
	}
	if res.Mode != "launch" || len(res.Frames) != 1 {
		t.Fatalf("unexpected probe result: %+v", res)
	}
	if len(res.Scopes) != 1 || len(res.Scopes[0].Variables) != 1 || len(res.TruncatedScopes) != 1 || res.TruncatedScopes[0] != "Locals" {
		t.Fatalf("expected truncated Locals scope (max-vars=1), got scopes=%+v truncated=%v", res.Scopes, res.TruncatedScopes)
	}
	if len(res.Evaluations) != 1 || res.Evaluations[0].Result != "eval:count+1" {
		t.Fatalf("unexpected probe evaluations: %+v", res.Evaluations)
	}
	st.mu.Lock()
	bps := st.lastLineBPs
	st.mu.Unlock()
	if len(bps) != 1 || bps[0]["condition"] != "i == 42" {
		t.Fatalf("expected condition applied to probe breakpoint, got %#v", bps)
	}

	// Probe must leave 0 active sessions on the daemon.
	stdout.Reset()
	if err := run(ctx, []string{"sessions", "--socket", sock, "--json"}, &stdout, &stderr); err != nil {
		t.Fatalf("sessions after probe: %v", err)
	}
	if strings.TrimSpace(stdout.String()) != "[]" {
		t.Fatalf("expected 0 active sessions after probe, got %s", stdout.String())
	}

	// --frame-name selects frame 0 ("main") and --frame-index 5 fails out of range.
	stdout.Reset()
	if err := run(ctx, []string{
		"probe", "--socket", sock, "--no-autospawn",
		"--path", "/tmp/prog", "--frame-name", "main", "--expr", "count", "--json",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("probe --frame-name: %v", err)
	}
	if err := run(ctx, []string{
		"probe", "--socket", sock, "--no-autospawn",
		"--path", "/tmp/prog", "--frame-index", "5", "--json",
	}, &stdout, &stderr); err == nil || !strings.Contains(err.Error(), "out of range") {
		t.Fatalf("expected out of range error for --frame-index 5, got %v", err)
	}
}
