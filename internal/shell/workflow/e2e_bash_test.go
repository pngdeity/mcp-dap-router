package workflow

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pngdeity/mcp-dap-router/internal/shell/adapter"
	"github.com/pngdeity/mcp-dap-router/internal/shell/dapwire"
	"github.com/pngdeity/mcp-dap-router/internal/shell/router"
)

func TestBashAdapterLiveEndToEnd(t *testing.T) {
	binPath := os.Getenv("SHELL_DEBUG_ADAPTER_PATH")
	adapterPath := os.Getenv("VSCODE_BASH_DEBUG_PATH")
	if binPath == "" && adapterPath == "" {
		t.Skip("set SHELL_DEBUG_ADAPTER_PATH (spec-compliant binary emitting initialized event) or VSCODE_BASH_DEBUG_PATH to run live Bash E2E")
	}

	scriptAbs, err := filepath.Abs(filepath.Join("..", "..", "..", "testdata", "bash", "hello.sh"))
	if err != nil {
		t.Fatalf("abs script: %v", err)
	}

	r := router.New()
	svc := New(r, nil)
	defer r.CloseAll(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	res, err := svc.Launch(ctx, LaunchParams{
		Debugger:        "bash",
		Mode:            "source",
		Path:            scriptAbs,
		BashBinaryPath:  binPath,
		BashAdapterPath: adapterPath,
		StopOnEntry:     true,
	})
	if err != nil {
		t.Fatalf("Launch bash: %v", err)
	}
	if res.SessionID == 0 {
		t.Fatalf("expected non-zero sessionId, got %+v", res)
	}
	if !res.Terminated {
		if _, err := svc.Step(ctx, StepParams{SessionID: FlexInt(res.SessionID), Mode: "over"}); err != nil {
			t.Fatalf("Step bash: %v", err)
		}
		if _, err := svc.Stop(ctx, StopParams{SessionID: FlexInt(res.SessionID)}); err != nil {
			t.Fatalf("Stop bash: %v", err)
		}
	}
}

func TestBashWorkflowArgsAndLifecycle(t *testing.T) {
	c1, c2 := net.Pipe()
	sc := dapwire.NewConn(c2)
	var sawLaunchArgs map[string]any
	go func() {
		defer sc.Close()
		seq := int32(0)
		next := func() int32 {
			seq++
			return seq
		}
		for {
			env, raw, err := sc.ReadEnvelope()
			if err != nil {
				return
			}
			switch env.Command {
			case "initialize":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
					"supportsConfigurationDoneRequest": true,
				})
				_ = sc.WriteRaw(resp)
				ev, _ := dapwire.BuildEvent(next(), "initialized", nil)
				_ = sc.WriteRaw(ev)
			case "launch":
				var req struct {
					Arguments map[string]any `json:"arguments"`
				}
				_ = json.Unmarshal(raw, &req)
				sawLaunchArgs = req.Arguments
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
				_ = sc.WriteRaw(resp)
			case "configurationDone":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
				_ = sc.WriteRaw(resp)
				ev, _ := dapwire.BuildEvent(next(), "stopped", map[string]any{
					"reason":            "entry",
					"threadId":          1,
					"allThreadsStopped": true,
				})
				_ = sc.WriteRaw(ev)
			case "stackTrace":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
					"stackFrames": []map[string]any{
						{"id": 1, "name": "hello.sh", "line": 4, "column": 1, "source": map[string]any{"name": "hello.sh", "path": "/tmp/hello.sh"}},
					},
				})
				_ = sc.WriteRaw(resp)
			case "scopes":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
					"scopes": []map[string]any{
						{"name": "Locals", "variablesReference": 10},
					},
				})
				_ = sc.WriteRaw(resp)
			case "variables":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
					"variables": []map[string]any{
						{"name": "sum", "value": "42", "type": "string"},
					},
				})
				_ = sc.WriteRaw(resp)
			case "evaluate":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
					"result": "42",
					"type":   "string",
				})
				_ = sc.WriteRaw(resp)
			case "next":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
				_ = sc.WriteRaw(resp)
				ev, _ := dapwire.BuildEvent(next(), "terminated", nil)
				_ = sc.WriteRaw(ev)
			case "disconnect":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
				_ = sc.WriteRaw(resp)
				return
			}
		}
	}()

	bashMeta := &adapter.BashBackend{BinaryPath: "/mock/shell-debug-adapter"}
	launchArgs, err := bashMeta.LaunchArgs("source", "/tmp/hello.sh", true, []string{"--flag"})
	if err != nil {
		t.Fatalf("BashBackend.LaunchArgs: %v", err)
	}

	r := router.New()
	svc := New(r, func(BackendConfig) (adapter.Backend, error) {
		return &adapter.PipeBackend{RWC: c1, ID: bashMeta.AdapterID()}, nil
	})
	defer r.CloseAll(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Exercise LaunchArgs shape separately since PipeBackend constructs its own launch map.
	if launchArgs["type"] != "bash" || launchArgs["stopOnEntry"] != true {
		t.Fatalf("unexpected BashBackend launch args: %#v", launchArgs)
	}

	res, err := svc.Launch(ctx, LaunchParams{
		Debugger:    "bash",
		Mode:        "source",
		Path:        "/tmp/hello.sh",
		StopOnEntry: true,
		FullContext: true,
	})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if res.Terminated || res.TopFrame == nil || res.TopFrame.Line != 4 {
		t.Fatalf("unexpected launch stop: %+v", res)
	}
	if sawLaunchArgs["program"] != "/tmp/hello.sh" {
		t.Fatalf("expected fake adapter to receive program, got %#v", sawLaunchArgs)
	}
	evRes, err := svc.Evaluate(ctx, EvaluateParams{
		SessionID:  FlexInt(res.SessionID),
		Expression: "$sum",
	})
	if err != nil || !strings.Contains(evRes.Result, "42") {
		t.Fatalf("Evaluate: res=%+v err=%v", evRes, err)
	}
	stepRes, err := svc.Step(ctx, StepParams{
		SessionID: FlexInt(res.SessionID),
		Mode:      "over",
	})
	if err != nil || !stepRes.Terminated {
		t.Fatalf("Step to termination: res=%+v err=%v", stepRes, err)
	}
}
