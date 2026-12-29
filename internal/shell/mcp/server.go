// Package mcpserver exposes workflow.Service as a thin MCP server with a
// serialized Connection wrapper for emitting notifications/dap/event frames
// and explicit ServerSession routing on every tool call.
package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/pngdeity/mcp-dap-router/internal/core"
	"github.com/pngdeity/mcp-dap-router/internal/shell/router"
	"github.com/pngdeity/mcp-dap-router/internal/shell/workflow"
)

// DAPEventMethod is the custom MCP notification method emitted for backend DAP events.
const DAPEventMethod = "notifications/dap/event"

// ErrNotConnected is returned when EmitNotification is called before Connect.
var ErrNotConnected = errors.New("mcpserver: transport not connected")

// SerializedConn wraps an mcp.Connection so SDK responses and custom
// notifications/dap/event frames share a single write mutex and can never
// interleave on the wire.
type SerializedConn struct {
	inner   mcp.Connection
	writeMu sync.Mutex
	closed  bool
}

var _ mcp.Connection = (*SerializedConn)(nil)

// Read delegates to the underlying connection.
func (c *SerializedConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	return c.inner.Read(ctx)
}

// Write serializes all outbound JSON-RPC messages through writeMu.
func (c *SerializedConn) Write(ctx context.Context, msg jsonrpc.Message) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed {
		return errors.New("mcpserver: connection closed")
	}
	return c.inner.Write(ctx, msg)
}

// EmitNotification writes a custom JSON-RPC notification under writeMu.
func (c *SerializedConn) EmitNotification(ctx context.Context, method string, params any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return c.Write(ctx, &jsonrpc.Request{
		Method: method,
		Params: raw,
	})
}

// Close closes the underlying connection.
func (c *SerializedConn) Close() error {
	c.writeMu.Lock()
	c.closed = true
	c.writeMu.Unlock()
	return c.inner.Close()
}

// SessionID delegates to the underlying connection.
func (c *SerializedConn) SessionID() string {
	return c.inner.SessionID()
}

// NotifyTransport wraps any mcp.Transport to capture its SerializedConn so the
// server can emit notifications/dap/event frames outside the SDK's built-in methods.
type NotifyTransport struct {
	Inner mcp.Transport

	mu   sync.Mutex
	conn *SerializedConn
}

var _ mcp.Transport = (*NotifyTransport)(nil)

// Connect wraps the inner connection in a SerializedConn.
func (t *NotifyTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	inner, err := t.Inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	sc := &SerializedConn{inner: inner}
	t.mu.Lock()
	t.conn = sc
	t.mu.Unlock()
	return sc, nil
}

// Conn returns the active SerializedConn, or nil if not yet connected.
func (t *NotifyTransport) Conn() *SerializedConn {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.conn
}

// EmitDAPEvent writes a notifications/dap/event frame on the connected transport.
func (t *NotifyTransport) EmitDAPEvent(ctx context.Context, ev router.RouterEvent) error {
	c := t.Conn()
	if c == nil {
		return ErrNotConnected
	}
	return c.EmitNotification(ctx, DAPEventMethod, ev)
}

// Server owns the MCP server and its shared workflow.Service.
type Server struct {
	mcp *mcp.Server
	svc *workflow.Service

	mu     sync.Mutex
	owners map[core.ServerID]*mcp.ServerSession
}

// New constructs an MCP server exposing workflow.Service tools.
func New(svc *workflow.Service) *Server {
	s := &Server{
		svc:    svc,
		owners: make(map[core.ServerID]*mcp.ServerSession),
		mcp: mcp.NewServer(&mcp.Implementation{
			Name:    "mcp-dap-router",
			Version: "0.1.0",
		}, nil),
	}
	s.registerTools()
	s.registerPrompts()
	return s
}

func (s *Server) recordOwner(sid core.ServerID, c caller) {
	if c.session == nil || sid == 0 {
		return
	}
	s.mu.Lock()
	s.owners[sid] = c.session
	s.mu.Unlock()
	if parent := s.svc.Router().ParentID(sid); parent != 0 && parent != sid {
		s.mu.Lock()
		if s.owners[parent] == nil {
			s.owners[parent] = c.session
		}
		s.mu.Unlock()
	}
}

func (s *Server) clearOwner(sid core.ServerID) {
	s.mu.Lock()
	delete(s.owners, sid)
	s.mu.Unlock()
}

func (s *Server) ownerOf(sid core.ServerID) *mcp.ServerSession {
	cur := sid
	for i := 0; i < 16 && cur != 0; i++ {
		s.mu.Lock()
		owner := s.owners[cur]
		s.mu.Unlock()
		if owner != nil {
			return owner
		}
		parent := s.svc.Router().ParentID(cur)
		if parent == 0 || parent == cur {
			return nil
		}
		cur = parent
	}
	return nil
}

func (s *Server) canSeeSession(sid core.ServerID, sess *mcp.ServerSession) bool {
	if sess == nil {
		return true
	}
	owner := s.ownerOf(sid)
	return owner == nil || owner == sess
}

func (s *Server) checkOwner(sid workflow.FlexInt, c caller) error {
	if c.session == nil {
		return nil
	}
	n := sid.Int64()
	if n <= 0 || n > math.MaxUint16 {
		return nil
	}
	owner := s.ownerOf(core.ServerID(n))
	if owner != nil && owner != c.session {
		return fmt.Errorf("session %d belongs to a different MCP client session", n)
	}
	return nil
}

// MCPServer returns the underlying SDK server.
func (s *Server) MCPServer() *mcp.Server { return s.mcp }

// Run connects over baseTransport wrapped in a NotifyTransport, forwards
// router events as notifications/dap/event, and blocks until the session ends.
func (s *Server) Run(ctx context.Context, baseTransport mcp.Transport) error {
	nt := &NotifyTransport{Inner: baseTransport}
	session, err := s.mcp.Connect(ctx, nt, nil)
	if err != nil {
		return err
	}
	defer func() { _ = session.Close() }()

	subID, ch := s.svc.Router().Subscribe()
	defer s.svc.Router().Unsubscribe(subID)

	runCtx, stopRun := context.WithCancel(ctx)
	defer stopRun()
	go func() {
		<-runCtx.Done()
		_ = session.Close()
	}()

	fwdDone := make(chan struct{})
	go func() {
		defer close(fwdDone)
		for {
			select {
			case ev, ok := <-ch:
				if !ok {
					return
				}
				if !s.canSeeSession(ev.ServerID, session) {
					continue
				}
				_ = nt.EmitDAPEvent(runCtx, ev)
			case <-runCtx.Done():
				return
			}
		}
	}()

	err = session.Wait()
	stopRun()
	<-fwdDone
	return err
}

func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: text}},
	}
}

func errResult(err error) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}},
		IsError: true,
	}
}

// caller identifies the MCP session making a tool call explicitly rather than
// relying on unexported context keys inside the SDK.
type caller struct {
	session *mcp.ServerSession
}

func callerFromRequest(req *mcp.CallToolRequest) caller {
	if req == nil {
		return caller{}
	}
	return caller{session: req.Session}
}

func (s *Server) registerTools() {
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "debug_launch",
		Description: "Spawn a new isolated DAP debug session (gdb, lldb, delve, python/debugpy, node/js-debug, bash, or dotnet/netcoredbg) and run to entry or first breakpoint. Returns virtualized session/thread/frame IDs.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in workflow.LaunchParams) (*mcp.CallToolResult, any, error) {
		return s.handleLaunch(ctx, callerFromRequest(req), in)
	})

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "debug_attach",
		Description: "Attach a new isolated DAP debug session (gdb, lldb, delve, python/debugpy, node/js-debug, or dotnet/netcoredbg) to a live process ID or remote target (host/port/target).",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in workflow.AttachParams) (*mcp.CallToolResult, any, error) {
		return s.handleAttach(ctx, callerFromRequest(req), in)
	})

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "debug_core",
		Description: "Open a post-mortem core dump in a new isolated DAP debug session (gdb, lldb, or delve).",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in workflow.CoreParams) (*mcp.CallToolResult, any, error) {
		return s.handleCore(ctx, callerFromRequest(req), in)
	})

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "debug_sessions",
		Description: "List all active DAP adapter sessions, their lifecycle phase, epoch, stop state, and dropped orphan response count.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		return s.handleSessions(ctx, callerFromRequest(req))
	})

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "debug_context",
		Description: "Inspect stack frames, source snippets, scopes, local variables, and captured output for a session. All returned IDs are VirtualIDs.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in workflow.ContextParams) (*mcp.CallToolResult, any, error) {
		return s.handleContext(ctx, callerFromRequest(req), in)
	})

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "debug_variables",
		Description: "Expand child variables inside a virtualized variablesReference container (structs, arrays, maps, objects, or expensive scopes).",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in workflow.VariablesParams) (*mcp.CallToolResult, any, error) {
		return s.handleVariables(ctx, callerFromRequest(req), in)
	})

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "debug_step",
		Description: "Step over, in, or out in a session and wait for the next stop or termination.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in workflow.StepParams) (*mcp.CallToolResult, any, error) {
		return s.handleStep(ctx, callerFromRequest(req), in)
	})

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "debug_continue",
		Description: "Continue execution in a session and wait for the next stop or termination.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in workflow.ContinueParams) (*mcp.CallToolResult, any, error) {
		return s.handleContinue(ctx, callerFromRequest(req), in)
	})

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "debug_pause",
		Description: "Pause execution of a running session.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in workflow.PauseParams) (*mcp.CallToolResult, any, error) {
		return s.handlePause(ctx, callerFromRequest(req), in)
	})

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "debug_evaluate",
		Description: "Evaluate an expression in a virtualized frame (explicitly preserving 0-based backend frame IDs such as GDB frame 0).",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in workflow.EvaluateParams) (*mcp.CallToolResult, any, error) {
		return s.handleEvaluate(ctx, callerFromRequest(req), in)
	})

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "debug_breakpoint",
		Description: "Set line breakpoints for a file (or virtual sourceReference) and/or function breakpoints in a session, including optional condition, hitCondition, and logMessage (capability-gated).",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in workflow.BreakpointParams) (*mcp.CallToolResult, any, error) {
		return s.handleBreakpoint(ctx, callerFromRequest(req), in)
	})

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "debug_set_variable",
		Description: "Modify a variable inside a virtualized variablesReference container.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in workflow.SetVariableParams) (*mcp.CallToolResult, any, error) {
		return s.handleSetVariable(ctx, callerFromRequest(req), in)
	})

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "debug_info",
		Description: "Query threads, breakpoints, sources, modules, or capabilities for a session.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in workflow.InfoParams) (*mcp.CallToolResult, any, error) {
		return s.handleInfo(ctx, callerFromRequest(req), in)
	})

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "debug_source",
		Description: "Fetch source contents via DAP source request for a virtualized sourceReference handle and/or path (supports startLine/lineCount windowing).",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in workflow.SourceParams) (*mcp.CallToolResult, any, error) {
		return s.handleSource(ctx, callerFromRequest(req), in)
	})

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "debug_exception_breakpoints",
		Description: "Configure exception breakpoint filters on a session (capability-gated).",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in workflow.ExceptionBreakpointParams) (*mcp.CallToolResult, any, error) {
		return s.handleExceptionBreakpoints(ctx, callerFromRequest(req), in)
	})

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "debug_exception_info",
		Description: "Fetch exception details for a thread stopped on an exception (capability-gated).",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in workflow.ExceptionInfoParams) (*mcp.CallToolResult, any, error) {
		return s.handleExceptionInfo(ctx, callerFromRequest(req), in)
	})

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "debug_disassemble",
		Description: "Disassemble instructions around a memoryReference when supported by the adapter (capability-gated).",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in workflow.DisassembleParams) (*mcp.CallToolResult, any, error) {
		return s.handleDisassemble(ctx, callerFromRequest(req), in)
	})

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "debug_data_breakpoint_info",
		Description: "Query whether a variable, expression, or address supports a watchpoint / data breakpoint (capability-gated).",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in workflow.DataBreakpointInfoParams) (*mcp.CallToolResult, any, error) {
		return s.handleDataBreakpointInfo(ctx, callerFromRequest(req), in)
	})

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "debug_data_breakpoints",
		Description: "Replace all watchpoints / data breakpoints on a session (capability-gated).",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in workflow.SetDataBreakpointsParams) (*mcp.CallToolResult, any, error) {
		return s.handleDataBreakpoints(ctx, callerFromRequest(req), in)
	})

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "debug_read_memory",
		Description: "Read raw bytes from debuggee memory around a memoryReference and return a hex+ASCII dump (capability-gated).",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in workflow.ReadMemoryParams) (*mcp.CallToolResult, any, error) {
		return s.handleReadMemory(ctx, callerFromRequest(req), in)
	})

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "debug_restart",
		Description: "Restart a launched session in place, bumping its epoch so all previous VirtualIDs fail with ErrStaleEpoch while re-applying tracked breakpoints.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in workflow.RestartParams) (*mcp.CallToolResult, any, error) {
		return s.handleRestart(ctx, callerFromRequest(req), in)
	})

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "debug_stop",
		Description: "Terminate or detach one session without disturbing any other active session.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in workflow.StopParams) (*mcp.CallToolResult, any, error) {
		return s.handleStop(ctx, callerFromRequest(req), in)
	})
}

func (s *Server) registerPrompts() {
	s.mcp.AddPrompt(&mcp.Prompt{
		Name:        "debug-session",
		Description: "Step-by-step interactive debugging workflow using mcp-dap-router (gdb, lldb, delve, python, node, bash, or dotnet).",
		Arguments: []*mcp.PromptArgument{
			{Name: "debugger", Description: "Target debugger (gdb, lldb, delve, python, node, bash, or dotnet)", Required: true},
			{Name: "target", Description: "Executable, .dll, or script path", Required: true},
		},
	}, func(_ context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		dbg := req.Params.Arguments["debugger"]
		target := req.Params.Arguments["target"]
		text := fmt.Sprintf(
			"Debug %s with %s using mcp-dap-router:\n"+
				"1. Call debug_launch (debugger=%q, path=%q, fullContext=true, breakpoints=[...]).\n"+
				"2. Check session capabilities via debug_info (type=\"capabilities\") before exception/disassembly calls.\n"+
				"3. Always pass the returned virtualized sessionId, threadId, frameId, variablesReference, and sourceReference values back.\n"+
				"4. Use debug_step / debug_continue / debug_evaluate to isolate the root cause.\n"+
				"5. Call debug_stop when finished.",
			target, dbg, dbg, target,
		)
		return &mcp.GetPromptResult{
			Description: "Interactive debugging session workflow",
			Messages: []*mcp.PromptMessage{
				{Role: "user", Content: &mcp.TextContent{Text: text}},
			},
		}, nil
	})

	s.mcp.AddPrompt(&mcp.Prompt{
		Name:        "debug-polyglot",
		Description: "Multi-session debugging across heterogeneous runtimes (for example C/GDB and .NET/netcoredbg).",
	}, func(_ context.Context, _ *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		text := "When debugging multiple processes or runtimes simultaneously:\n" +
			"1. Launch each target with debug_launch; each receives an isolated ServerID, Epoch, and disjoint VirtualIDs.\n" +
			"2. Inspect active sessions with debug_sessions before issuing commands.\n" +
			"3. Stopping or crashing one session never invalidates VirtualIDs belonging to another session.\n" +
			"4. Stop every session cleanly with debug_stop when finished."
		return &mcp.GetPromptResult{
			Description: "Polyglot multi-session debugging guidance",
			Messages: []*mcp.PromptMessage{
				{Role: "user", Content: &mcp.TextContent{Text: text}},
			},
		}, nil
	})
}

func (s *Server) handleLaunch(ctx context.Context, c caller, in workflow.LaunchParams) (*mcp.CallToolResult, any, error) {
	res, err := s.svc.Launch(ctx, in)
	if err != nil {
		return errResult(err), nil, nil
	}
	s.recordOwner(res.SessionID, c)
	return textResult(res.FormatText()), nil, nil
}

func (s *Server) handleAttach(ctx context.Context, c caller, in workflow.AttachParams) (*mcp.CallToolResult, any, error) {
	res, err := s.svc.Attach(ctx, in)
	if err != nil {
		return errResult(err), nil, nil
	}
	s.recordOwner(res.SessionID, c)
	return textResult(res.FormatText()), nil, nil
}

func (s *Server) handleCore(ctx context.Context, c caller, in workflow.CoreParams) (*mcp.CallToolResult, any, error) {
	res, err := s.svc.Core(ctx, in)
	if err != nil {
		return errResult(err), nil, nil
	}
	s.recordOwner(res.SessionID, c)
	return textResult(res.FormatText()), nil, nil
}

func (s *Server) handleExceptionBreakpoints(ctx context.Context, c caller, in workflow.ExceptionBreakpointParams) (*mcp.CallToolResult, any, error) {
	if err := s.checkOwner(in.SessionID, c); err != nil {
		return errResult(err), nil, nil
	}
	res, err := s.svc.SetExceptionBreakpoints(ctx, in)
	if err != nil {
		return errResult(err), nil, nil
	}
	return textResult(res.FormatText()), nil, nil
}

func (s *Server) handleExceptionInfo(ctx context.Context, c caller, in workflow.ExceptionInfoParams) (*mcp.CallToolResult, any, error) {
	if err := s.checkOwner(in.SessionID, c); err != nil {
		return errResult(err), nil, nil
	}
	res, err := s.svc.ExceptionInfo(ctx, in)
	if err != nil {
		return errResult(err), nil, nil
	}
	return textResult(res.FormatText()), nil, nil
}

func (s *Server) handleDisassemble(ctx context.Context, c caller, in workflow.DisassembleParams) (*mcp.CallToolResult, any, error) {
	if err := s.checkOwner(in.SessionID, c); err != nil {
		return errResult(err), nil, nil
	}
	res, err := s.svc.Disassemble(ctx, in)
	if err != nil {
		return errResult(err), nil, nil
	}
	return textResult(res.FormatText()), nil, nil
}

func (s *Server) handleDataBreakpointInfo(ctx context.Context, c caller, in workflow.DataBreakpointInfoParams) (*mcp.CallToolResult, any, error) {
	if err := s.checkOwner(in.SessionID, c); err != nil {
		return errResult(err), nil, nil
	}
	res, err := s.svc.DataBreakpointInfo(ctx, in)
	if err != nil {
		return errResult(err), nil, nil
	}
	return textResult(res.FormatText()), nil, nil
}

func (s *Server) handleDataBreakpoints(ctx context.Context, c caller, in workflow.SetDataBreakpointsParams) (*mcp.CallToolResult, any, error) {
	if err := s.checkOwner(in.SessionID, c); err != nil {
		return errResult(err), nil, nil
	}
	res, err := s.svc.SetDataBreakpoints(ctx, in)
	if err != nil {
		return errResult(err), nil, nil
	}
	return textResult(res.FormatText()), nil, nil
}

func (s *Server) handleReadMemory(ctx context.Context, c caller, in workflow.ReadMemoryParams) (*mcp.CallToolResult, any, error) {
	if err := s.checkOwner(in.SessionID, c); err != nil {
		return errResult(err), nil, nil
	}
	res, err := s.svc.ReadMemory(ctx, in)
	if err != nil {
		return errResult(err), nil, nil
	}
	return textResult(res.FormatText()), nil, nil
}

func (s *Server) handleSessions(_ context.Context, c caller) (*mcp.CallToolResult, any, error) {
	all := s.svc.ListSessions()
	var b strings.Builder
	count := 0
	for _, info := range all {
		if !s.canSeeSession(info.ServerID, c.session) {
			continue
		}
		count++
		parentNote := ""
		if info.ParentID != 0 {
			parentNote = fmt.Sprintf(" parent=%d", info.ParentID)
		}
		fmt.Fprintf(&b, "session %d (epoch %d, %s)%s: phase=%s stopped=%t orphans=%d\n",
			info.ServerID, info.Epoch, info.AdapterID, parentNote, info.Phase, info.Stopped, info.OrphanDrops)
	}
	if count == 0 {
		return textResult("No active sessions."), nil, nil
	}
	return textResult(strings.TrimRight(b.String(), "\n")), nil, nil
}

func (s *Server) handleContext(ctx context.Context, c caller, in workflow.ContextParams) (*mcp.CallToolResult, any, error) {
	if err := s.checkOwner(in.SessionID, c); err != nil {
		return errResult(err), nil, nil
	}
	res, err := s.svc.Context(ctx, in)
	if err != nil {
		return errResult(err), nil, nil
	}
	return textResult(res.FormatText()), nil, nil
}

func (s *Server) handleVariables(ctx context.Context, c caller, in workflow.VariablesParams) (*mcp.CallToolResult, any, error) {
	if err := s.checkOwner(in.SessionID, c); err != nil {
		return errResult(err), nil, nil
	}
	res, err := s.svc.Variables(ctx, in)
	if err != nil {
		return errResult(err), nil, nil
	}
	return textResult(res.FormatText()), nil, nil
}

func (s *Server) handleStep(ctx context.Context, c caller, in workflow.StepParams) (*mcp.CallToolResult, any, error) {
	if err := s.checkOwner(in.SessionID, c); err != nil {
		return errResult(err), nil, nil
	}
	res, err := s.svc.Step(ctx, in)
	if err != nil {
		return errResult(err), nil, nil
	}
	return textResult(res.FormatText()), nil, nil
}

func (s *Server) handleContinue(ctx context.Context, c caller, in workflow.ContinueParams) (*mcp.CallToolResult, any, error) {
	if err := s.checkOwner(in.SessionID, c); err != nil {
		return errResult(err), nil, nil
	}
	res, err := s.svc.Continue(ctx, in)
	if err != nil {
		return errResult(err), nil, nil
	}
	return textResult(res.FormatText()), nil, nil
}

func (s *Server) handlePause(ctx context.Context, c caller, in workflow.PauseParams) (*mcp.CallToolResult, any, error) {
	if err := s.checkOwner(in.SessionID, c); err != nil {
		return errResult(err), nil, nil
	}
	msg, err := s.svc.Pause(ctx, in)
	if err != nil {
		return errResult(err), nil, nil
	}
	return textResult(msg), nil, nil
}

func (s *Server) handleEvaluate(ctx context.Context, c caller, in workflow.EvaluateParams) (*mcp.CallToolResult, any, error) {
	if err := s.checkOwner(in.SessionID, c); err != nil {
		return errResult(err), nil, nil
	}
	res, err := s.svc.Evaluate(ctx, in)
	if err != nil {
		return errResult(err), nil, nil
	}
	return textResult(res.FormatText()), nil, nil
}

func (s *Server) handleBreakpoint(ctx context.Context, c caller, in workflow.BreakpointParams) (*mcp.CallToolResult, any, error) {
	if err := s.checkOwner(in.SessionID, c); err != nil {
		return errResult(err), nil, nil
	}
	res, err := s.svc.SetBreakpoints(ctx, in)
	if err != nil {
		return errResult(err), nil, nil
	}
	return textResult(res.FormatText()), nil, nil
}

func (s *Server) handleSetVariable(ctx context.Context, c caller, in workflow.SetVariableParams) (*mcp.CallToolResult, any, error) {
	if err := s.checkOwner(in.SessionID, c); err != nil {
		return errResult(err), nil, nil
	}
	res, err := s.svc.SetVariable(ctx, in)
	if err != nil {
		return errResult(err), nil, nil
	}
	return textResult(res.FormatText()), nil, nil
}

func (s *Server) handleInfo(ctx context.Context, c caller, in workflow.InfoParams) (*mcp.CallToolResult, any, error) {
	if err := s.checkOwner(in.SessionID, c); err != nil {
		return errResult(err), nil, nil
	}
	msg, err := s.svc.Info(ctx, in)
	if err != nil {
		return errResult(err), nil, nil
	}
	return textResult(msg), nil, nil
}

func (s *Server) handleSource(ctx context.Context, c caller, in workflow.SourceParams) (*mcp.CallToolResult, any, error) {
	if err := s.checkOwner(in.SessionID, c); err != nil {
		return errResult(err), nil, nil
	}
	res, err := s.svc.Source(ctx, in)
	if err != nil {
		return errResult(err), nil, nil
	}
	return textResult(res.FormatText()), nil, nil
}

func (s *Server) handleRestart(ctx context.Context, c caller, in workflow.RestartParams) (*mcp.CallToolResult, any, error) {
	if err := s.checkOwner(in.SessionID, c); err != nil {
		return errResult(err), nil, nil
	}
	res, err := s.svc.Restart(ctx, in)
	if err != nil {
		return errResult(err), nil, nil
	}
	return textResult(res.FormatText()), nil, nil
}

func (s *Server) handleStop(ctx context.Context, c caller, in workflow.StopParams) (*mcp.CallToolResult, any, error) {
	if err := s.checkOwner(in.SessionID, c); err != nil {
		return errResult(err), nil, nil
	}
	msg, err := s.svc.Stop(ctx, in)
	if err != nil {
		return errResult(err), nil, nil
	}
	if n := in.SessionID.Int64(); n > 0 && n <= math.MaxUint16 {
		s.clearOwner(core.ServerID(n))
	}
	return textResult(msg), nil, nil
}
