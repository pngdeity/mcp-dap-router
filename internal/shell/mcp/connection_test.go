package mcpserver

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/pngdeity/mcp-dap-router/internal/shell/adapter"
	"github.com/pngdeity/mcp-dap-router/internal/shell/dapwire"
	"github.com/pngdeity/mcp-dap-router/internal/shell/router"
	"github.com/pngdeity/mcp-dap-router/internal/shell/workflow"
)

type recordingConn struct {
	mu      sync.Mutex
	written []string
}

func (r *recordingConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (r *recordingConn) Write(_ context.Context, msg jsonrpc.Message) error {
	b, err := jsonrpc.EncodeMessage(msg)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.written = append(r.written, string(b))
	r.mu.Unlock()
	return nil
}

func (r *recordingConn) Close() error      { return nil }
func (r *recordingConn) SessionID() string { return "rec" }

func TestSerializedConnConcurrentWritesNeverCorrupt(t *testing.T) {
	rec := &recordingConn{}
	sc := &SerializedConn{inner: rec}

	const workers = 20
	const perWorker = 25
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				if (id+i)%2 == 0 {
					if err := sc.EmitNotification(context.Background(), DAPEventMethod, router.RouterEvent{
						ServerID: 1,
						Epoch:    1,
						Event:    "stopped",
						Seq:      uint64(id*100 + i),
					}); err != nil {
						t.Errorf("EmitNotification: %v", err)
					}
				} else {
					raw, _ := json.Marshal(map[string]any{"worker": id, "i": i})
					req := &jsonrpc.Request{Method: "notifications/message", Params: raw}
					if err := sc.Write(context.Background(), req); err != nil {
						t.Errorf("Write: %v", err)
					}
				}
			}
		}(w)
	}
	wg.Wait()

	rec.mu.Lock()
	defer rec.mu.Unlock()
	want := workers * perWorker
	if len(rec.written) != want {
		t.Fatalf("expected %d frames, got %d", want, len(rec.written))
	}
	seenDAP := 0
	for i, raw := range rec.written {
		var obj map[string]any
		if err := json.Unmarshal([]byte(raw), &obj); err != nil {
			t.Fatalf("frame %d corrupted JSON: %v raw=%q", i, err, raw)
		}
		if obj["method"] == DAPEventMethod {
			seenDAP++
		}
	}
	if seenDAP == 0 {
		t.Fatal("expected notifications/dap/event frames on wire")
	}
}

func TestMCPServerEndToEndAndToolList(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	svc := workflow.New(router.New(), nil)
	srv := New(svc)

	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	nt := &NotifyTransport{Inner: serverTransport}

	ss, err := srv.MCPServer().Connect(ctx, nt, nil)
	if err != nil {
		t.Fatalf("server Connect: %v", err)
	}
	defer ss.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.1.0"}, nil)
	cs, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client Connect: %v", err)
	}
	defer cs.Close()

	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	found := make(map[string]bool)
	for _, tool := range tools.Tools {
		found[tool.Name] = true
		if tool.InputSchema == nil {
			t.Errorf("tool %q missing InputSchema", tool.Name)
		}
		if tool.OutputSchema == nil {
			t.Errorf("tool %q missing OutputSchema (required for Code Mode)", tool.Name)
		}
		if tool.Annotations == nil {
			t.Errorf("tool %q missing Annotations", tool.Name)
		} else if tool.Name == "debug_evaluate" {
			if tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint {
				t.Errorf("debug_evaluate must set DestructiveHint=true, got %+v", tool.Annotations)
			}
			if tool.Annotations.ReadOnlyHint {
				t.Errorf("debug_evaluate must set ReadOnlyHint=false, got %+v", tool.Annotations)
			}
			if tool.Annotations.IdempotentHint {
				t.Errorf("debug_evaluate must set IdempotentHint=false, got %+v", tool.Annotations)
			}
		}
	}
	wantTools := []string{
		"debug_launch", "debug_attach", "debug_core", "debug_probe", "debug_sessions", "debug_adapters",
		"debug_context", "debug_variables", "debug_step", "debug_continue", "debug_pause",
		"debug_evaluate", "debug_breakpoint", "debug_set_variable", "debug_info", "debug_source",
		"debug_exception_breakpoints", "debug_exception_info", "debug_disassemble",
		"debug_data_breakpoint_info", "debug_data_breakpoints", "debug_read_memory",
		"debug_restart", "debug_stop",
	}
	for _, want := range wantTools {
		if !found[want] {
			t.Errorf("missing expected tool %q", want)
		}
	}
	if len(found) != len(wantTools) {
		t.Errorf("expected %d tools, got %d: %v", len(wantTools), len(found), found)
	}

	prompts, err := cs.ListPrompts(ctx, nil)
	if err != nil {
		t.Fatalf("ListPrompts: %v", err)
	}
	foundPrompts := make(map[string]bool)
	for _, p := range prompts.Prompts {
		foundPrompts[p.Name] = true
	}
	for _, want := range []string{"debug-session", "debug-polyglot"} {
		if !foundPrompts[want] {
			t.Errorf("missing expected prompt %q", want)
		}
	}

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "debug_sessions",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("CallTool debug_sessions: %v", err)
	}
	if len(res.Content) == 0 {
		t.Fatal("expected content in debug_sessions result")
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected TextContent, got %T", res.Content[0])
	}
	txt := tc.Text
	if !strings.Contains(txt, "No active sessions") {
		t.Fatalf("unexpected debug_sessions output: %q", txt)
	}
	if res.StructuredContent == nil {
		t.Fatal("expected StructuredContent in debug_sessions result")
	}

	adRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "debug_adapters",
		Arguments: map[string]any{},
	})
	if err != nil || adRes.IsError {
		t.Fatalf("CallTool debug_adapters failed: res=%+v err=%v", adRes, err)
	}
	if len(adRes.Content) == 0 {
		t.Fatal("expected content in debug_adapters result")
	}
	adTC, ok := adRes.Content[0].(*mcp.TextContent)
	if !ok || !strings.Contains(adTC.Text, "Debug adapters (") {
		t.Fatalf("unexpected debug_adapters output: %#v", adRes.Content[0])
	}
	if adRes.StructuredContent == nil {
		t.Fatal("expected StructuredContent in debug_adapters result")
	}

	// Emit a custom notifications/dap/event frame concurrently with a tool call.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := nt.EmitDAPEvent(ctx, router.RouterEvent{ServerID: 1, Epoch: 1, Event: "stopped", Seq: 1}); err != nil {
			t.Errorf("EmitDAPEvent: %v", err)
		}
	}()
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "debug_sessions", Arguments: map[string]any{}}); err != nil {
		t.Fatalf("concurrent CallTool: %v", err)
	}
	wg.Wait()
}

func TestServerRunForwardsRouterEventsAsNotifications(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	r := router.New()
	svc := workflow.New(r, nil)
	srv := New(svc)

	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	runDone := make(chan error, 1)
	go func() {
		runDone <- srv.Run(ctx, serverTransport)
	}()

	gotEvent := make(chan string, 1)
	rawClientConn, err := clientTransport.Connect(ctx)
	if err != nil {
		t.Fatalf("client Connect: %v", err)
	}
	defer rawClientConn.Close()

	// Send initialize request manually on raw connection so we can inspect
	// custom notifications/dap/event frames on the wire directly.
	initParams, _ := json.Marshal(map[string]any{
		"protocolVersion": "2026-07-28",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "raw-test", "version": "0.1.0"},
	})
	initID, err := jsonrpc.MakeID(float64(1))
	if err != nil {
		t.Fatalf("MakeID: %v", err)
	}
	if err := rawClientConn.Write(ctx, &jsonrpc.Request{
		ID:     initID,
		Method: "initialize",
		Params: initParams,
	}); err != nil {
		t.Fatalf("write initialize: %v", err)
	}

	// Read messages until initialize response arrives.
	if _, err := rawClientConn.Read(ctx); err != nil {
		t.Fatalf("read initialize response: %v", err)
	}
	if err := rawClientConn.Write(ctx, &jsonrpc.Request{Method: "notifications/initialized"}); err != nil {
		t.Fatalf("write notifications/initialized: %v", err)
	}

	// Start a reader goroutine waiting for notifications/dap/event.
	go func() {
		for {
			msg, err := rawClientConn.Read(ctx)
			if err != nil {
				return
			}
			if req, ok := msg.(*jsonrpc.Request); ok && req.Method == DAPEventMethod {
				gotEvent <- string(req.Params)
				return
			}
		}
	}()

	// Trigger a live router event via a short-lived pipe backend that emits stopped.
	c1, c2 := net.Pipe()
	defer c2.Close()
	_, _, err = r.Spawn(ctx, &adapter.PipeBackend{RWC: c1, ID: "evtest"}, nil)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	frame, err := dapwire.BuildEvent(1, "stopped", map[string]any{
		"reason":           "breakpoint",
		"threadId":         99,
		"hitBreakpointIds": []int{7},
	})
	if err != nil {
		t.Fatalf("BuildEvent: %v", err)
	}
	if err := dapwire.NewConn(c2).WriteRaw(frame); err != nil {
		t.Fatalf("WriteRaw: %v", err)
	}

	select {
	case params := <-gotEvent:
		if !strings.Contains(params, `"stopped"`) {
			t.Fatalf("unexpected DAP event notification payload: %s", params)
		}
		var ev struct {
			ThreadID int64 `json:"threadId"`
			Body     struct {
				ThreadId         int32   `json:"threadId"`
				HitBreakpointIds []int32 `json:"hitBreakpointIds"`
			} `json:"body"`
		}
		if err := json.Unmarshal([]byte(params), &ev); err != nil {
			t.Fatalf("unmarshal notification params: %v", err)
		}
		if ev.Body.ThreadId == 0 || ev.Body.ThreadId == 99 || int64(ev.Body.ThreadId) != ev.ThreadID {
			t.Fatalf("raw threadId leaked in notification: %+v raw=%s", ev, params)
		}
		if len(ev.Body.HitBreakpointIds) != 1 || ev.Body.HitBreakpointIds[0] == 0 || ev.Body.HitBreakpointIds[0] == 7 {
			t.Fatalf("raw hitBreakpointIds leaked in notification: %+v raw=%s", ev, params)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for notifications/dap/event from Server.Run")
	}
	cancel()
	_ = rawClientConn.Close()
	r.CloseAll(context.Background())
	<-runDone
}

func startMinimalFakeDAPAdapter(t *testing.T) adapter.Backend {
	t.Helper()
	c1, c2 := net.Pipe()
	sc := dapwire.NewConn(c2)
	go func() {
		defer sc.Close()
		seq := int32(0)
		next := func() int32 {
			seq++
			return seq
		}
		for {
			env, _, err := sc.ReadEnvelope()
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
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
				_ = sc.WriteRaw(resp)
			case "configurationDone":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
				_ = sc.WriteRaw(resp)
				ev, _ := dapwire.BuildEvent(next(), "stopped", map[string]any{"reason": "entry", "threadId": 1})
				_ = sc.WriteRaw(ev)
			case "stackTrace":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
					"stackFrames": []map[string]any{{"id": 0, "name": "main", "line": 1, "column": 1}},
				})
				_ = sc.WriteRaw(resp)
			case "disconnect":
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
				_ = sc.WriteRaw(resp)
				return
			default:
				resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
				_ = sc.WriteRaw(resp)
			}
		}
	}()
	return &adapter.PipeBackend{RWC: c1, ID: "fake"}
}

func TestMCPMultiClientSessionIsolation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	r := router.New()
	defer r.CloseAll(context.Background())
	svc := workflow.New(r, func(workflow.BackendConfig) (adapter.Backend, error) {
		return startMinimalFakeDAPAdapter(t), nil
	})
	srv := New(svc)

	stA, ctA := mcp.NewInMemoryTransports()
	stB, ctB := mcp.NewInMemoryTransports()

	ssA, err := srv.MCPServer().Connect(ctx, stA, nil)
	if err != nil {
		t.Fatalf("connect server A: %v", err)
	}
	defer ssA.Close()
	ssB, err := srv.MCPServer().Connect(ctx, stB, nil)
	if err != nil {
		t.Fatalf("connect server B: %v", err)
	}
	defer ssB.Close()

	clientA := mcp.NewClient(&mcp.Implementation{Name: "client-a", Version: "0.1.0"}, nil)
	csA, err := clientA.Connect(ctx, ctA, nil)
	if err != nil {
		t.Fatalf("connect client A: %v", err)
	}
	defer csA.Close()

	clientB := mcp.NewClient(&mcp.Implementation{Name: "client-b", Version: "0.1.0"}, nil)
	csB, err := clientB.Connect(ctx, ctB, nil)
	if err != nil {
		t.Fatalf("connect client B: %v", err)
	}
	defer csB.Close()

	// Client A launches session 1.
	launchRes, err := csA.CallTool(ctx, &mcp.CallToolParams{
		Name: "debug_launch",
		Arguments: map[string]any{
			"debugger":    "gdb",
			"mode":        "binary",
			"path":        "/tmp/fake",
			"stopOnEntry": true,
		},
	})
	if err != nil || launchRes.IsError {
		t.Fatalf("clientA debug_launch failed: res=%+v err=%v", launchRes, err)
	}

	// Client B must not see client A's session.
	sessB, err := csB.CallTool(ctx, &mcp.CallToolParams{Name: "debug_sessions", Arguments: map[string]any{}})
	if err != nil || sessB.IsError {
		t.Fatalf("clientB debug_sessions failed: res=%+v err=%v", sessB, err)
	}
	tc, ok := sessB.Content[0].(*mcp.TextContent)
	if !ok || !strings.Contains(tc.Text, "No active sessions") {
		t.Fatalf("expected clientB to see no sessions, got %#v", sessB.Content[0])
	}

	// Client B must be rejected on debug_context, debug_source, and debug_stop for session 1.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"debug_context", map[string]any{"sessionId": 1}},
		{"debug_source", map[string]any{"sessionId": 1, "path": "/tmp/fake.c"}},
		{"debug_stop", map[string]any{"sessionId": 1}},
	} {
		res, err := csB.CallTool(ctx, &mcp.CallToolParams{Name: tc.name, Arguments: tc.args})
		if err != nil || !res.IsError {
			t.Fatalf("expected clientB %s on A's session to return IsError, got res=%+v err=%v", tc.name, res, err)
		}
	}

	// Client A can still inspect and stop its own session.
	ctxA, err := csA.CallTool(ctx, &mcp.CallToolParams{Name: "debug_context", Arguments: map[string]any{"sessionId": 1}})
	if err != nil || ctxA.IsError {
		t.Fatalf("expected clientA debug_context to succeed, got res=%+v err=%v", ctxA, err)
	}
	stopA, err := csA.CallTool(ctx, &mcp.CallToolParams{Name: "debug_stop", Arguments: map[string]any{"sessionId": 1}})
	if err != nil || stopA.IsError {
		t.Fatalf("expected clientA debug_stop to succeed, got res=%+v err=%v", stopA, err)
	}
}

func TestMCPStartDebuggingChildInheritsOwner(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var mu sync.Mutex
	spawnCount := 0

	r := router.New()
	defer r.CloseAll(context.Background())
	svc := workflow.New(r, func(workflow.BackendConfig) (adapter.Backend, error) {
		mu.Lock()
		spawnCount++
		isParent := spawnCount == 1
		mu.Unlock()

		c1, c2 := net.Pipe()
		sc := dapwire.NewConn(c2)
		go func() {
			defer sc.Close()
			seq := int32(0)
			next := func() int32 {
				seq++
				return seq
			}
			for {
				env, _, err := sc.ReadEnvelope()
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
				case "launch", "attach":
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
					_ = sc.WriteRaw(resp)
				case "configurationDone":
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
					_ = sc.WriteRaw(resp)
					if isParent {
						req, _ := dapwire.BuildRequest(next(), "startDebugging", map[string]any{
							"request":       "attach",
							"configuration": map[string]any{"child": true},
						})
						_ = sc.WriteRaw(req)
					}
					ev, _ := dapwire.BuildEvent(next(), "stopped", map[string]any{"reason": "entry", "threadId": 1})
					_ = sc.WriteRaw(ev)
				case "threads":
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
						"threads": []map[string]any{{"id": 1, "name": "main"}},
					})
					_ = sc.WriteRaw(resp)
				case "stackTrace":
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", map[string]any{
						"stackFrames": []map[string]any{{"id": 0, "name": "main", "line": 1, "column": 1}},
					})
					_ = sc.WriteRaw(resp)
				case "disconnect":
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
					_ = sc.WriteRaw(resp)
					return
				default:
					resp, _ := dapwire.BuildResponse(next(), env.Seq, env.Command, true, "", nil)
					_ = sc.WriteRaw(resp)
				}
			}
		}()
		return &adapter.PipeBackend{RWC: c1, ID: "fake"}, nil
	})
	srv := New(svc)

	subID, evCh := r.Subscribe()
	defer r.Unsubscribe(subID)

	stA, ctA := mcp.NewInMemoryTransports()
	stB, ctB := mcp.NewInMemoryTransports()

	ssA, err := srv.MCPServer().Connect(ctx, stA, nil)
	if err != nil {
		t.Fatalf("connect server A: %v", err)
	}
	defer ssA.Close()
	ssB, err := srv.MCPServer().Connect(ctx, stB, nil)
	if err != nil {
		t.Fatalf("connect server B: %v", err)
	}
	defer ssB.Close()

	clientA := mcp.NewClient(&mcp.Implementation{Name: "client-a", Version: "0.1.0"}, nil)
	csA, err := clientA.Connect(ctx, ctA, nil)
	if err != nil {
		t.Fatalf("connect client A: %v", err)
	}
	defer csA.Close()
	clientB := mcp.NewClient(&mcp.Implementation{Name: "client-b", Version: "0.1.0"}, nil)
	csB, err := clientB.Connect(ctx, ctB, nil)
	if err != nil {
		t.Fatalf("connect client B: %v", err)
	}
	defer csB.Close()

	launchRes, err := csA.CallTool(ctx, &mcp.CallToolParams{
		Name: "debug_launch",
		Arguments: map[string]any{
			"debugger":    "gdb",
			"mode":        "binary",
			"path":        "/tmp/parent",
			"stopOnEntry": true,
		},
	})
	if err != nil || launchRes.IsError {
		t.Fatalf("clientA debug_launch failed: res=%+v err=%v", launchRes, err)
	}

	// Wait for child_session_started event.
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-evCh:
			if ev.Event == "child_session_started" {
				goto childReady
			}
		case <-deadline:
			t.Fatal("timed out waiting for child_session_started event")
		}
	}
childReady:

	sessA, err := csA.CallTool(ctx, &mcp.CallToolParams{Name: "debug_sessions", Arguments: map[string]any{}})
	if err != nil || sessA.IsError {
		t.Fatalf("clientA debug_sessions failed: res=%+v err=%v", sessA, err)
	}
	txtA, ok := sessA.Content[0].(*mcp.TextContent)
	if !ok || !strings.Contains(txtA.Text, "session 1") || !strings.Contains(txtA.Text, "session 2") || !strings.Contains(txtA.Text, "parent=1") {
		t.Fatalf("expected clientA to see parent and child with parent=1, got %#v", sessA.Content[0])
	}

	// Client B must not see session 2 or operate on it.
	sessB, err := csB.CallTool(ctx, &mcp.CallToolParams{Name: "debug_sessions", Arguments: map[string]any{}})
	if err != nil || sessB.IsError {
		t.Fatalf("clientB debug_sessions failed: res=%+v err=%v", sessB, err)
	}
	txtB, ok := sessB.Content[0].(*mcp.TextContent)
	if !ok || !strings.Contains(txtB.Text, "No active sessions") {
		t.Fatalf("expected clientB to see no sessions, got %#v", sessB.Content[0])
	}
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"debug_context", map[string]any{"sessionId": 2}},
		{"debug_stop", map[string]any{"sessionId": 2}},
	} {
		res, err := csB.CallTool(ctx, &mcp.CallToolParams{Name: tc.name, Arguments: tc.args})
		if err != nil || !res.IsError {
			t.Fatalf("expected clientB %s on child session 2 to return IsError, got res=%+v err=%v", tc.name, res, err)
		}
	}

	// Client A owns child session 2 and can inspect and stop it.
	ctxA, err := csA.CallTool(ctx, &mcp.CallToolParams{Name: "debug_context", Arguments: map[string]any{"sessionId": 2}})
	if err != nil || ctxA.IsError {
		t.Fatalf("expected clientA debug_context on child session 2 to succeed, got res=%+v err=%v", ctxA, err)
	}
	stopChild, err := csA.CallTool(ctx, &mcp.CallToolParams{Name: "debug_stop", Arguments: map[string]any{"sessionId": 2}})
	if err != nil || stopChild.IsError {
		t.Fatalf("expected clientA debug_stop on child session 2 to succeed, got res=%+v err=%v", stopChild, err)
	}
}
