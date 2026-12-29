package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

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
	}
	for _, want := range []string{
		"debug_launch", "debug_attach", "debug_core", "debug_sessions",
		"debug_context", "debug_step", "debug_continue", "debug_pause",
		"debug_evaluate", "debug_breakpoint", "debug_set_variable", "debug_info",
		"debug_exception_breakpoints", "debug_exception_info", "debug_disassemble", "debug_stop",
	} {
		if !found[want] {
			t.Errorf("missing expected tool %q", want)
		}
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
