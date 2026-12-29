package daemon

import (
	"context"
	"encoding/json"
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pngdeity/mcp-dap-router/internal/shell/adapter"
	"github.com/pngdeity/mcp-dap-router/internal/shell/dapwire"
	"github.com/pngdeity/mcp-dap-router/internal/shell/router"
	"github.com/pngdeity/mcp-dap-router/internal/shell/workflow"
)

func fakeWorkflowFactory() workflow.BackendFactory {
	return func(cfg workflow.BackendConfig) (adapter.Backend, error) {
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
				case "launch":
					sendResp(env.Seq, env.Command, nil)
					sendEvent("initialized", nil)
				case "configurationDone":
					sendResp(env.Seq, env.Command, nil)
					sendEvent("stopped", map[string]any{"reason": "entry", "threadId": 1})
				case "threads":
					sendResp(env.Seq, env.Command, map[string]any{"threads": []map[string]any{{"id": 1, "name": "main"}}})
				case "stackTrace":
					sendResp(env.Seq, env.Command, map[string]any{
						"stackFrames": []map[string]any{{"id": 0, "name": "main", "line": 10, "column": 1, "source": map[string]any{"name": "main.c", "path": "/tmp/main.c"}}},
					})
				case "scopes":
					sendResp(env.Seq, env.Command, map[string]any{
						"scopes": []map[string]any{{"name": "Locals", "variablesReference": 7, "expensive": false}},
					})
				case "variables":
					sendResp(env.Seq, env.Command, map[string]any{
						"variables": []map[string]any{{"name": "x", "value": "42", "type": "int", "variablesReference": 0}},
					})
				case "evaluate":
					var req struct {
						Arguments map[string]any `json:"arguments"`
					}
					_ = json.Unmarshal(raw, &req)
					if _, ok := req.Arguments["frameId"]; !ok {
						sendResp(env.Seq, env.Command, map[string]any{"result": "MISSING_FRAME_ID"})
					} else {
						sendResp(env.Seq, env.Command, map[string]any{"result": "43", "type": "int", "variablesReference": 0})
					}
				case "next":
					sendResp(env.Seq, env.Command, nil)
					sendEvent("stopped", map[string]any{"reason": "step", "threadId": 1})
				case "disconnect":
					sendResp(env.Seq, env.Command, nil)
					return
				default:
					sendResp(env.Seq, env.Command, nil)
				}
			}
		}()
		return &adapter.PipeBackend{RWC: c1, ID: "fake"}, nil
	}
}

func TestDaemonRoundTripOverUnixSocket(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "dapctl.sock")
	svc := workflow.New(router.New(), fakeWorkflowFactory())
	srv := New(svc, sock)
	if err := srv.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(ctx)
	}()

	var launched workflow.StopResult
	if err := Call(ctx, sock, "launch", workflow.LaunchParams{Mode: "binary", Path: "/tmp/a.out", StopOnEntry: true}, &launched); err != nil {
		t.Fatalf("launch: %v", err)
	}
	if launched.SessionID == 0 || launched.TopFrame == nil || launched.TopFrame.ID == 0 {
		t.Fatalf("expected virtualized session and frame IDs, got %+v", launched)
	}

	var ctxRes workflow.ContextResult
	if err := Call(ctx, sock, "context", workflow.ContextParams{SessionID: workflow.FlexInt(launched.SessionID)}, &ctxRes); err != nil {
		t.Fatalf("context: %v", err)
	}
	if len(ctxRes.Frames) != 1 || len(ctxRes.Scopes) != 1 || len(ctxRes.Scopes[0].Variables) != 1 {
		t.Fatalf("unexpected context: %+v", ctxRes)
	}

	// Ensure frameId: 0 is preserved across virtual ID resolution -> JSON -> fake adapter.
	fvid := workflow.FlexInt(ctxRes.Frames[0].ID)
	var evalRes workflow.EvaluateResult
	if err := Call(ctx, sock, "evaluate", workflow.EvaluateParams{
		SessionID:  workflow.FlexInt(launched.SessionID),
		Expression: "x+1",
		FrameID:    &fvid,
	}, &evalRes); err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if evalRes.Result != "43" {
		t.Fatalf("expected 43 (explicit frameId:0), got %q", evalRes.Result)
	}

	var stepRes workflow.StopResult
	if err := Call(ctx, sock, "step", workflow.StepParams{
		SessionID: workflow.FlexInt(launched.SessionID),
		Mode:      "over",
	}, &stepRes); err != nil {
		t.Fatalf("step: %v", err)
	}
	if stepRes.Reason != "step" {
		t.Fatalf("expected stop reason 'step', got %q", stepRes.Reason)
	}

	var stopMsg map[string]string
	if err := Call(ctx, sock, "stop", workflow.StopParams{SessionID: workflow.FlexInt(launched.SessionID)}, &stopMsg); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if err := Call(ctx, sock, "shutdown", nil, nil); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("daemon did not shut down cleanly")
	}
}

func TestDaemonInfoAndEnsureRunning(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "autospawn.sock")
	svc := workflow.New(router.New(), fakeWorkflowFactory())
	srv := New(svc, sock)
	if err := srv.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()

	// Already running: EnsureRunning must return nil without calling spawnCmd.
	called := false
	if err := EnsureRunning(ctx, sock, func(string) (*exec.Cmd, error) {
		called = true
		return nil, nil
	}); err != nil {
		t.Fatalf("EnsureRunning on live daemon: %v", err)
	}
	if called {
		t.Fatal("expected spawnCmd not called when daemon already responds to ping")
	}

	var launched workflow.StopResult
	if err := Call(ctx, sock, "launch", workflow.LaunchParams{Mode: "binary", Path: "/tmp/a.out", StopOnEntry: true}, &launched); err != nil {
		t.Fatalf("launch: %v", err)
	}
	var infoMsg map[string]string
	if err := Call(ctx, sock, "info", workflow.InfoParams{SessionID: workflow.FlexInt(launched.SessionID), Type: "capabilities"}, &infoMsg); err != nil {
		t.Fatalf("info capabilities: %v", err)
	}
	if !strings.Contains(infoMsg["message"], "supportsConfigurationDoneRequest: true") {
		t.Fatalf("unexpected info message: %q", infoMsg["message"])
	}
	if err := Call(ctx, sock, "shutdown", nil, nil); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("daemon did not shut down cleanly")
	}
}
