//go:build unix

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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

func TestListenDoesNotClobberLiveDaemon(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "live.sock")
	srv1 := New(workflow.New(router.New(), fakeWorkflowFactory()), sock)
	if err := srv1.Listen(); err != nil {
		t.Fatalf("srv1.Listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- srv1.Serve(ctx) }()

	srv2 := New(workflow.New(router.New(), fakeWorkflowFactory()), sock)
	if err := srv2.Listen(); !errors.Is(err, ErrAlreadyListening) {
		t.Fatalf("srv2.Listen = %v, want ErrAlreadyListening", err)
	}

	// srv1 must remain healthy and reachable.
	if err := Call(ctx, sock, "ping", nil, nil); err != nil {
		t.Fatalf("srv1 ping failed after second Listen attempt: %v", err)
	}
	_ = Call(ctx, sock, "shutdown", nil, nil)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("srv1 did not shut down cleanly")
	}
}

func TestEnsureRunningConcurrentStampede(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "stampede.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Build a tiny helper command via mcp-dap-router binary? Use `go` isn't needed:
	// spawn this test's own binary? Simpler: pre-build dapctl into TempDir once.
	bin := filepath.Join(t.TempDir(), "dapctl")
	if out, err := exec.Command("go", "build", "-o", bin, "../../../cmd/dapctl").CombinedOutput(); err != nil {
		t.Fatalf("build dapctl: %v\n%s", err, out)
	}
	var spawns atomic.Int32
	spawnFn := func(s string) (*exec.Cmd, error) {
		spawns.Add(1)
		return exec.CommandContext(context.Background(), bin, "daemon", "--socket", s), nil
	}

	const goroutines = 8
	var wg sync.WaitGroup
	errs := make(chan error, goroutines)
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- EnsureRunning(ctx, sock, spawnFn)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent EnsureRunning error: %v", err)
		}
	}
	if got := spawns.Load(); got != 1 {
		t.Fatalf("expected exactly 1 daemon spawn under lock, got %d", got)
	}
	if err := Call(ctx, sock, "shutdown", nil, nil); err != nil {
		t.Fatalf("shutdown: %v", err)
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

func TestCallHonorsContextDeadline(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "silent.sock")
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	accepted := make(chan net.Conn, 1)
	go func() {
		conn, aerr := ln.Accept()
		if aerr == nil {
			accepted <- conn
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = Call(ctx, sock, "ping", nil, nil)
	elapsed := time.Since(start)
	if conn := <-accepted; conn != nil {
		_ = conn.Close()
	}
	if err == nil {
		t.Fatal("expected timeout error from silent daemon")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Call ignored context deadline; took %v", elapsed)
	}
}

type blockingSpawnBackend struct {
	id      string
	onSpawn func(ctx context.Context) error
}

func (b *blockingSpawnBackend) AdapterID() string              { return b.id }
func (b *blockingSpawnBackend) CoreRequestType() string        { return "launch" }
func (b *blockingSpawnBackend) LaunchAfterConfiguration() bool { return false }
func (b *blockingSpawnBackend) LaunchArgs(string, string, bool, []string) (map[string]any, error) {
	return map[string]any{}, nil
}
func (b *blockingSpawnBackend) AttachArgs(int, string, bool) (map[string]any, error) {
	return map[string]any{}, nil
}
func (b *blockingSpawnBackend) CoreArgs(string, string) (map[string]any, error) {
	return map[string]any{}, nil
}
func (b *blockingSpawnBackend) Spawn(ctx context.Context, _ io.Writer) (io.ReadWriteCloser, error) {
	if err := b.onSpawn(ctx); err != nil {
		return nil, err
	}
	return nil, errors.New("unexpected nil rwc")
}
func (b *blockingSpawnBackend) Close() error { return nil }

func TestDaemonPropagatesClientDeadline(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "deadline.sock")
	var (
		mu              sync.Mutex
		observedRem     time.Duration
		observedHadDead bool
		canceledShort   = make(chan struct{}, 1)
		callCount       atomic.Int32
	)
	factory := func(workflow.BackendConfig) (adapter.Backend, error) {
		n := callCount.Add(1)
		return &blockingSpawnBackend{
			id: "deadline-test",
			onSpawn: func(ctx context.Context) error {
				if n == 1 {
					<-ctx.Done()
					canceledShort <- struct{}{}
					return ctx.Err()
				}
				if dl, ok := ctx.Deadline(); ok {
					mu.Lock()
					observedHadDead = true
					observedRem = time.Until(dl)
					mu.Unlock()
				}
				return errors.New("done-long")
			},
		}, nil
	}

	srv := New(workflow.New(router.New(), factory), sock)
	if err := srv.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	srvCtx, srvCancel := context.WithCancel(context.Background())
	defer srvCancel()
	done := make(chan error, 1)
	go func() { done <- srv.Serve(srvCtx) }()

	// (a) Short client deadline (250ms) cancels server-side Spawn promptly.
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer shortCancel()
	start := time.Now()
	err := Call(shortCtx, sock, "launch", workflow.LaunchParams{Mode: "binary", Path: "/tmp/hang"}, nil)
	if err == nil {
		t.Fatal("expected error for short deadline launch")
	}
	if time.Since(start) > 1500*time.Millisecond {
		t.Fatalf("short deadline took too long: %v", time.Since(start))
	}
	select {
	case <-canceledShort:
	case <-time.After(time.Second):
		t.Fatal("server-side Spawn context was not canceled by short client deadline")
	}

	// (b) Long client deadline (45s) reaches server without being clamped to 30s defaultOpTimeout.
	longCtx, longCancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer longCancel()
	_ = Call(longCtx, sock, "launch", workflow.LaunchParams{Mode: "binary", Path: "/tmp/long"}, nil)
	mu.Lock()
	hadDead, rem := observedHadDead, observedRem
	mu.Unlock()
	if !hadDead {
		t.Fatal("expected server-side Spawn to observe a deadline")
	}
	if rem <= 35*time.Second {
		t.Fatalf("expected remaining deadline > 35s (not clamped to 30s defaultOpTimeout), got %v", rem)
	}

	_ = Call(context.Background(), sock, "shutdown", nil, nil)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("daemon did not shut down cleanly")
	}
}
