// Package workflow implements transport-agnostic, agent-ergonomic debugging
// macro-operations on top of internal/shell/router. Both the MCP frontend and
// the Unix-socket dapctl daemon share this single Service.
package workflow

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/pngdeity/mcp-dap-router/internal/core"
	"github.com/pngdeity/mcp-dap-router/internal/protocol/dap"
	"github.com/pngdeity/mcp-dap-router/internal/shell/adapter"
	"github.com/pngdeity/mcp-dap-router/internal/shell/dapwire"
	"github.com/pngdeity/mcp-dap-router/internal/shell/router"
)

const defaultOpTimeout = 30 * time.Second

// BreakpointSpec specifies a line or function breakpoint.
type BreakpointSpec struct {
	File     string  `json:"file,omitempty"`
	Line     FlexInt `json:"line,omitempty"`
	Function string  `json:"function,omitempty"`
}

// LaunchParams configures starting a debug session.
type LaunchParams struct {
	Debugger        string           `json:"debugger,omitempty"`
	Mode            string           `json:"mode"`
	Path            string           `json:"path"`
	Cwd             string           `json:"cwd,omitempty"`
	Args            []string         `json:"args,omitempty"`
	Breakpoints     []BreakpointSpec `json:"breakpoints,omitempty"`
	StopOnEntry     bool             `json:"stopOnEntry,omitempty"`
	FullContext     bool             `json:"fullContext,omitempty"`
	GDBPath         string           `json:"gdbPath,omitempty"`
	DelvePath       string           `json:"delvePath,omitempty"`
	Port            string           `json:"port,omitempty"`
	BashBinaryPath  string           `json:"bashBinaryPath,omitempty"`
	BashAdapterPath string           `json:"bashAdapterPath,omitempty"`
	NodePath        string           `json:"nodePath,omitempty"`
	NetCoreDbgPath  string           `json:"netcoredbgPath,omitempty"`
}

// AttachParams configures attaching to a live process.
type AttachParams struct {
	Debugger       string           `json:"debugger,omitempty"`
	ProcessID      FlexInt          `json:"processId"`
	Path           string           `json:"path,omitempty"`
	Breakpoints    []BreakpointSpec `json:"breakpoints,omitempty"`
	StopOnEntry    bool             `json:"stopOnEntry,omitempty"`
	FullContext    bool             `json:"fullContext,omitempty"`
	GDBPath        string           `json:"gdbPath,omitempty"`
	DelvePath      string           `json:"delvePath,omitempty"`
	Port           string           `json:"port,omitempty"`
	NetCoreDbgPath string           `json:"netcoredbgPath,omitempty"`
}

// CoreParams configures post-mortem core dump debugging.
type CoreParams struct {
	Debugger     string  `json:"debugger,omitempty"`
	CoreFilePath string  `json:"coreFilePath"`
	Path         string  `json:"path,omitempty"`
	ProcessID    FlexInt `json:"processId,omitempty"`
	FullContext  bool    `json:"fullContext,omitempty"`
	GDBPath      string  `json:"gdbPath,omitempty"`
	DelvePath    string  `json:"delvePath,omitempty"`
}

// ContextParams requests threads, stack frames, scopes, and variables.
type ContextParams struct {
	SessionID FlexInt  `json:"sessionId"`
	ThreadID  FlexInt  `json:"threadId,omitempty"`
	FrameID   *FlexInt `json:"frameId,omitempty"`
	MaxFrames FlexInt  `json:"maxFrames,omitempty"`
}

// StepParams requests stepping over/in/out.
type StepParams struct {
	SessionID   FlexInt `json:"sessionId"`
	Mode        string  `json:"mode"`
	ThreadID    FlexInt `json:"threadId,omitempty"`
	FullContext bool    `json:"fullContext,omitempty"`
}

// ContinueParams resumes execution until the next stop or termination.
type ContinueParams struct {
	SessionID   FlexInt `json:"sessionId"`
	ThreadID    FlexInt `json:"threadId,omitempty"`
	FullContext bool    `json:"fullContext,omitempty"`
}

// PauseParams requests pausing a running target.
type PauseParams struct {
	SessionID FlexInt `json:"sessionId"`
	ThreadID  FlexInt `json:"threadId,omitempty"`
}

// EvaluateParams evaluates an expression in a virtualized frame.
type EvaluateParams struct {
	SessionID  FlexInt  `json:"sessionId"`
	Expression string   `json:"expression"`
	FrameID    *FlexInt `json:"frameId,omitempty"`
	Context    string   `json:"context,omitempty"`
}

// BreakpointParams sets line or function breakpoints (replacing per-file or
// function list per DAP semantics, tracked per session).
type BreakpointParams struct {
	SessionID FlexInt  `json:"sessionId"`
	File      string   `json:"file,omitempty"`
	Lines     []int    `json:"lines,omitempty"`
	Functions []string `json:"functions,omitzero"`
}

// SetVariableParams mutates a variable inside a virtualized variable container.
type SetVariableParams struct {
	SessionID          FlexInt `json:"sessionId"`
	VariablesReference FlexInt `json:"variablesReference"`
	Name               string  `json:"name"`
	Value              string  `json:"value"`
}

// InfoParams queries metadata for a session.
type InfoParams struct {
	SessionID FlexInt `json:"sessionId"`
	Type      string  `json:"type"`
}

// StopParams terminates or detaches one session.
type StopParams struct {
	SessionID FlexInt `json:"sessionId"`
	Detach    bool    `json:"detach,omitempty"`
}

// FrameView is a client-visible stack frame carrying only VirtualIDs.
type FrameView struct {
	ID      core.VirtualID `json:"id"`
	Name    string         `json:"name"`
	File    string         `json:"file,omitempty"`
	Line    int64          `json:"line"`
	Column  int64          `json:"column"`
	Subtle  bool           `json:"subtle,omitempty"`
	Snippet []string       `json:"snippet,omitempty"`
}

// VariableView is a client-visible variable carrying only VirtualIDs.
type VariableView struct {
	Name               string         `json:"name"`
	Value              string         `json:"value"`
	Type               string         `json:"type,omitempty"`
	Hint               string         `json:"hint,omitempty"`
	VariablesReference core.VirtualID `json:"variablesReference,omitempty"`
}

// ScopeView groups variables for a frame.
type ScopeView struct {
	Name               string         `json:"name"`
	VariablesReference core.VirtualID `json:"variablesReference"`
	Variables          []VariableView `json:"variables,omitempty"`
}

// ContextResult is an atomic snapshot of thread, stack, scopes, variables, and output.
type ContextResult struct {
	SessionID core.ServerID  `json:"sessionId"`
	Epoch     core.Epoch     `json:"epoch"`
	ThreadID  core.VirtualID `json:"threadId"`
	Frames    []FrameView    `json:"frames"`
	Scopes    []ScopeView    `json:"scopes,omitempty"`
	Output    []string       `json:"output,omitempty"`
}

// FormatText renders ContextResult cleanly for CLI or MCP text responses.
func (c *ContextResult) FormatText() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Session %d (epoch %d), thread %d\n", c.SessionID, c.Epoch, c.ThreadID)
	if len(c.Frames) > 0 {
		b.WriteString("\nStack trace:\n")
		for _, f := range c.Frames {
			loc := ""
			if f.File != "" {
				loc = fmt.Sprintf(" (%s:%d)", f.File, f.Line)
			} else if f.Line > 0 {
				loc = fmt.Sprintf(" (line %d)", f.Line)
			}
			note := ""
			if f.Subtle {
				note = " (runtime)"
			}
			fmt.Fprintf(&b, "  [frame %d] %s%s%s\n", f.ID, f.Name, loc, note)
		}
		for _, f := range c.Frames {
			if len(f.Snippet) > 0 {
				fmt.Fprintf(&b, "\nSource (%s:%d):\n", f.File, f.Line)
				for _, sl := range f.Snippet {
					fmt.Fprintf(&b, "  %s\n", sl)
				}
				break
			}
		}
	}
	for _, sc := range c.Scopes {
		fmt.Fprintf(&b, "\nScope %s [ref %d]:\n", sc.Name, sc.VariablesReference)
		for _, v := range sc.Variables {
			typ := ""
			if v.Type != "" {
				typ = " (" + v.Type + ")"
			}
			hint := ""
			if v.Hint != "" {
				hint = " [" + v.Hint + "]"
			}
			ref := ""
			if v.VariablesReference != 0 {
				ref = fmt.Sprintf(" [ref %d]", v.VariablesReference)
			}
			fmt.Fprintf(&b, "  %s%s = %s%s%s\n", v.Name, typ, v.Value, hint, ref)
		}
	}
	if len(c.Output) > 0 {
		b.WriteString("\nOutput:\n")
		for _, line := range c.Output {
			b.WriteString("  " + line)
			if !strings.HasSuffix(line, "\n") {
				b.WriteByte('\n')
			}
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// StopResult describes the outcome of Launch, Attach, Core, Step, or Continue.
type StopResult struct {
	SessionID        core.ServerID    `json:"sessionId"`
	Epoch            core.Epoch       `json:"epoch"`
	AdapterID        string           `json:"adapterId,omitempty"`
	Reason           string           `json:"reason,omitempty"`
	Terminated       bool             `json:"terminated,omitempty"`
	ThreadID         core.VirtualID   `json:"threadId,omitempty"`
	HitBreakpointIDs []core.VirtualID `json:"hitBreakpointIds,omitempty"`
	TopFrame         *FrameView       `json:"topFrame,omitempty"`
	Context          *ContextResult   `json:"context,omitempty"`
	Output           []string         `json:"output,omitempty"`
	Message          string           `json:"message,omitempty"`
}

// FormatText renders StopResult concisely.
func (s *StopResult) FormatText() string {
	var b strings.Builder
	if s.Context != nil {
		fmt.Fprintf(&b, "Stopped (%s)", s.Reason)
		if len(s.HitBreakpointIDs) > 0 {
			fmt.Fprintf(&b, " [bps %v]", s.HitBreakpointIDs)
		}
		b.WriteByte('\n')
		b.WriteString(s.Context.FormatText())
		return b.String()
	}
	if s.Terminated {
		fmt.Fprintf(&b, "Session %d terminated", s.SessionID)
		if s.Message != "" {
			fmt.Fprintf(&b, ": %s", s.Message)
		}
	} else {
		fmt.Fprintf(&b, "Session %d (epoch %d) stopped", s.SessionID, s.Epoch)
		if s.Reason != "" {
			fmt.Fprintf(&b, " (%s)", s.Reason)
		}
		if len(s.HitBreakpointIDs) > 0 {
			fmt.Fprintf(&b, " [bps %v]", s.HitBreakpointIDs)
		}
		if s.ThreadID != 0 {
			fmt.Fprintf(&b, " thread %d", s.ThreadID)
		}
		if s.TopFrame != nil {
			fmt.Fprintf(&b, " at [frame %d] %s", s.TopFrame.ID, s.TopFrame.Name)
			if s.TopFrame.File != "" {
				fmt.Fprintf(&b, " (%s:%d)", s.TopFrame.File, s.TopFrame.Line)
			}
			if len(s.TopFrame.Snippet) > 0 {
				b.WriteString("\nSource:\n")
				for _, sl := range s.TopFrame.Snippet {
					fmt.Fprintf(&b, "  %s\n", sl)
				}
			}
		}
	}
	if len(s.Output) > 0 {
		b.WriteString("\nOutput:\n")
		for _, line := range s.Output {
			b.WriteString("  " + line)
			if !strings.HasSuffix(line, "\n") {
				b.WriteByte('\n')
			}
		}
	}
	return b.String()
}

// EvaluateResult holds the result of an expression evaluation.
type EvaluateResult struct {
	SessionID          core.ServerID  `json:"sessionId"`
	Result             string         `json:"result"`
	Type               string         `json:"type,omitempty"`
	VariablesReference core.VirtualID `json:"variablesReference,omitempty"`
}

// FormatText renders EvaluateResult.
func (e *EvaluateResult) FormatText() string {
	if e.Type != "" {
		return fmt.Sprintf("%s (%s)", e.Result, e.Type)
	}
	return e.Result
}

// BreakpointView holds one verified breakpoint with its VirtualID.
type BreakpointView struct {
	ID       core.VirtualID `json:"id,omitempty"`
	Verified bool           `json:"verified"`
	Line     int64          `json:"line,omitempty"`
	Message  string         `json:"message,omitempty"`
}

// BreakpointsResult reports updated breakpoints.
type BreakpointsResult struct {
	SessionID   core.ServerID    `json:"sessionId"`
	Breakpoints []BreakpointView `json:"breakpoints"`
}

// FormatText renders BreakpointsResult.
func (br *BreakpointsResult) FormatText() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Session %d breakpoints (%d):", br.SessionID, len(br.Breakpoints))
	for _, bp := range br.Breakpoints {
		status := "unverified"
		if bp.Verified {
			status = "verified"
		}
		fmt.Fprintf(&b, "\n  [bp %d] line %d (%s)", bp.ID, bp.Line, status)
		if bp.Message != "" {
			fmt.Fprintf(&b, ": %s", bp.Message)
		}
	}
	return b.String()
}

// SetVariableResult holds the updated value after setVariable.
type SetVariableResult struct {
	SessionID          core.ServerID  `json:"sessionId"`
	Value              string         `json:"value"`
	Type               string         `json:"type,omitempty"`
	VariablesReference core.VirtualID `json:"variablesReference,omitempty"`
}

// FormatText renders SetVariableResult.
func (r *SetVariableResult) FormatText() string {
	if r.Type != "" {
		return fmt.Sprintf("%s (%s)", r.Value, r.Type)
	}
	return r.Value
}

// ExceptionBreakpointParams configures DAP exception breakpoint filters.
type ExceptionBreakpointParams struct {
	SessionID FlexInt  `json:"sessionId"`
	Filters   []string `json:"filters"`
}

// ExceptionInfoParams requests details about the exception that stopped a thread.
type ExceptionInfoParams struct {
	SessionID FlexInt `json:"sessionId"`
	ThreadID  FlexInt `json:"threadId,omitempty"`
}

// ExceptionInfoResult holds formatted exception details.
type ExceptionInfoResult struct {
	SessionID   core.ServerID `json:"sessionId"`
	ExceptionID string        `json:"exceptionId"`
	Description string        `json:"description,omitempty"`
	BreakMode   string        `json:"breakMode,omitempty"`
	TypeName    string        `json:"typeName,omitempty"`
	Message     string        `json:"message,omitempty"`
	StackTrace  string        `json:"stackTrace,omitempty"`
}

// FormatText renders ExceptionInfoResult concisely.
func (r *ExceptionInfoResult) FormatText() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Exception %s", r.ExceptionID)
	if r.BreakMode != "" {
		fmt.Fprintf(&b, " (%s)", r.BreakMode)
	}
	if r.TypeName != "" && r.TypeName != r.ExceptionID {
		fmt.Fprintf(&b, "\n  type: %s", r.TypeName)
	}
	if r.Description != "" {
		fmt.Fprintf(&b, "\n  description: %s", r.Description)
	}
	if r.Message != "" {
		fmt.Fprintf(&b, "\n  message: %s", r.Message)
	}
	if r.StackTrace != "" {
		fmt.Fprintf(&b, "\n  stack:\n%s", r.StackTrace)
	}
	return b.String()
}

// DisassembleParams requests disassembled instructions around a memory reference.
type DisassembleParams struct {
	SessionID         FlexInt `json:"sessionId"`
	MemoryReference   string  `json:"memoryReference"`
	Offset            FlexInt `json:"offset,omitempty"`
	InstructionOffset FlexInt `json:"instructionOffset,omitempty"`
	InstructionCount  FlexInt `json:"instructionCount,omitempty"`
	ResolveSymbols    bool    `json:"resolveSymbols,omitempty"`
}

// InstructionView holds one disassembled instruction.
type InstructionView struct {
	Address     string `json:"address"`
	Bytes       string `json:"bytes,omitempty"`
	Instruction string `json:"instruction"`
	Symbol      string `json:"symbol,omitempty"`
	File        string `json:"file,omitempty"`
	Line        int64  `json:"line,omitempty"`
}

// DisassembleResult holds disassembled instructions for a session.
type DisassembleResult struct {
	SessionID    core.ServerID     `json:"sessionId"`
	Instructions []InstructionView `json:"instructions"`
}

// FormatText renders DisassembleResult concisely.
func (r *DisassembleResult) FormatText() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Session %d disassembly (%d instructions):", r.SessionID, len(r.Instructions))
	for _, ins := range r.Instructions {
		loc := ""
		if ins.Symbol != "" {
			loc = " <" + ins.Symbol + ">"
		} else if ins.File != "" && ins.Line > 0 {
			loc = fmt.Sprintf(" (%s:%d)", ins.File, ins.Line)
		}
		fmt.Fprintf(&b, "\n  %s: %s%s", ins.Address, ins.Instruction, loc)
	}
	return b.String()
}

// VariablesParams requests child variables for a virtualized variablesReference.
type VariablesParams struct {
	SessionID          FlexInt `json:"sessionId"`
	VariablesReference FlexInt `json:"variablesReference"`
	Filter             string  `json:"filter,omitempty"`
	Start              FlexInt `json:"start,omitempty"`
	Count              FlexInt `json:"count,omitempty"`
}

// VariablesResult holds expanded child variables with virtualized references.
type VariablesResult struct {
	SessionID          core.ServerID  `json:"sessionId"`
	VariablesReference core.VirtualID `json:"variablesReference"`
	Variables          []VariableView `json:"variables"`
}

// FormatText renders VariablesResult concisely.
func (r *VariablesResult) FormatText() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Session %d variables [ref %d] (%d):", r.SessionID, r.VariablesReference, len(r.Variables))
	for _, v := range r.Variables {
		typ := ""
		if v.Type != "" {
			typ = " (" + v.Type + ")"
		}
		hint := ""
		if v.Hint != "" {
			hint = " [" + v.Hint + "]"
		}
		ref := ""
		if v.VariablesReference != 0 {
			ref = fmt.Sprintf(" [ref %d]", v.VariablesReference)
		}
		fmt.Fprintf(&b, "\n  %s%s = %s%s%s", v.Name, typ, v.Value, hint, ref)
	}
	return b.String()
}

// RestartParams restarts a launched session in place, bumping its epoch.
type RestartParams struct {
	SessionID   FlexInt `json:"sessionId"`
	FullContext bool    `json:"fullContext,omitempty"`
}

type sessionMeta struct {
	mode                string
	program             string
	backendCfg          BackendConfig
	launchCmd           string
	launchArgs          map[string]any
	explicitStopOnEntry bool
	lineBPs             map[string][]int
	funcBPs             []string
}

// BackendConfig carries resolved backend options into a BackendFactory.
type BackendConfig struct {
	Debugger        string
	Mode            string
	Cwd             string
	ProcessID       int
	GDBPath         string
	DelvePath       string
	Port            string
	BashBinaryPath  string
	BashAdapterPath string
	NodePath        string
	NetCoreDbgPath  string
}

// BackendFactory constructs an adapter.Backend for a requested session.
type BackendFactory func(cfg BackendConfig) (adapter.Backend, error)

// Service exposes multi-session debugging workflows over a router.Router.
type Service struct {
	router  *router.Router
	factory BackendFactory
	stderr  io.Writer

	mu   sync.Mutex
	meta map[core.ServerID]*sessionMeta
}

// New creates a Service backed by r. If factory is nil, DefaultBackendFactory is used.
func New(r *router.Router, factory BackendFactory) *Service {
	if r == nil {
		r = router.New()
	}
	if factory == nil {
		factory = DefaultBackendFactory
	}
	return &Service{
		router:  r,
		factory: factory,
		stderr:  io.Discard,
		meta:    make(map[core.ServerID]*sessionMeta),
	}
}

// Router returns the underlying Router for event subscription or inspection.
func (s *Service) Router() *router.Router { return s.router }

// DefaultBackendFactory constructs GDB, Delve, or Bash backends.
func DefaultBackendFactory(cfg BackendConfig) (adapter.Backend, error) {
	name := strings.ToLower(strings.TrimSpace(cfg.Debugger))
	if name == "" {
		name = "gdb"
	}
	switch name {
	case "gdb":
		gdbPath := cfg.GDBPath
		if gdbPath == "" {
			var err error
			gdbPath, err = exec.LookPath("gdb")
			if err != nil {
				return nil, fmt.Errorf("GDB not found in PATH; install GDB 14+ or specify gdbPath")
			}
		}
		var sysroot string
		if runtime.GOOS == "linux" && (cfg.Mode == "attach" || cfg.Mode == "core") && cfg.ProcessID > 0 {
			sysroot = fmt.Sprintf("/proc/%d/root", cfg.ProcessID)
		}
		return &adapter.GDBBackend{GDBPath: gdbPath, Sysroot: sysroot, Cwd: cfg.Cwd}, nil
	case "delve", "dlv":
		return &adapter.DelveBackend{DelvePath: cfg.DelvePath, Port: cfg.Port, Cwd: cfg.Cwd}, nil
	case "bash", "sh":
		return &adapter.BashBackend{
			BinaryPath:  cfg.BashBinaryPath,
			AdapterPath: cfg.BashAdapterPath,
			NodePath:    cfg.NodePath,
			Cwd:         cfg.Cwd,
		}, nil
	case "dotnet", "netcoredbg", "coreclr", "csharp", "cs":
		return &adapter.NetCoreDbgBackend{
			NetCoreDbgPath: cfg.NetCoreDbgPath,
			Cwd:            cfg.Cwd,
		}, nil
	default:
		return nil, fmt.Errorf("unsupported debugger %q (expected gdb, delve, bash, or dotnet)", cfg.Debugger)
	}
}

func ptr[T any](v T) *T { return &v }

func toServerID(id FlexInt) (core.ServerID, error) {
	n := id.Int64()
	if n <= 0 || n > math.MaxUint16 {
		return 0, fmt.Errorf("invalid sessionId %d (must be 1..%d)", n, math.MaxUint16)
	}
	return core.ServerID(n), nil
}

func withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, defaultOpTimeout)
}

// Launch starts a new debug session in source or binary mode.
func (s *Service) Launch(ctx context.Context, p LaunchParams) (*StopResult, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	if p.Mode == "" {
		p.Mode = "binary"
	}
	if p.Path == "" {
		return nil, fmt.Errorf("path is required for launch")
	}
	if p.Cwd != "" {
		if !filepath.IsAbs(p.Path) {
			p.Path = filepath.Join(p.Cwd, p.Path)
		}
		if len(p.Breakpoints) > 0 {
			resolved := make([]BreakpointSpec, len(p.Breakpoints))
			copy(resolved, p.Breakpoints)
			for i := range resolved {
				if resolved[i].File != "" && !filepath.IsAbs(resolved[i].File) {
					resolved[i].File = filepath.Join(p.Cwd, resolved[i].File)
				}
			}
			p.Breakpoints = resolved
		}
	}
	bCfg := BackendConfig{
		Debugger:        p.Debugger,
		Mode:            p.Mode,
		Cwd:             p.Cwd,
		GDBPath:         p.GDBPath,
		DelvePath:       p.DelvePath,
		Port:            p.Port,
		BashBinaryPath:  p.BashBinaryPath,
		BashAdapterPath: p.BashAdapterPath,
		NodePath:        p.NodePath,
		NetCoreDbgPath:  p.NetCoreDbgPath,
	}
	b, err := s.factory(bCfg)
	if err != nil {
		return nil, err
	}
	stopOnEntry := p.StopOnEntry || len(p.Breakpoints) == 0
	args, err := b.LaunchArgs(p.Mode, p.Path, stopOnEntry, p.Args)
	if err != nil {
		return nil, err
	}
	return s.startSession(ctx, b, bCfg, p.Mode, p.Path, "launch", args, p.Breakpoints, p.StopOnEntry, p.FullContext)
}

// Attach starts a new session attached to an existing process ID.
func (s *Service) Attach(ctx context.Context, p AttachParams) (*StopResult, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	if p.ProcessID <= 0 {
		return nil, fmt.Errorf("processId must be > 0")
	}
	bCfg := BackendConfig{
		Debugger:       p.Debugger,
		Mode:           "attach",
		ProcessID:      p.ProcessID.Int(),
		GDBPath:        p.GDBPath,
		DelvePath:      p.DelvePath,
		Port:           p.Port,
		NetCoreDbgPath: p.NetCoreDbgPath,
	}
	b, err := s.factory(bCfg)
	if err != nil {
		return nil, err
	}
	stopOnEntry := p.StopOnEntry || len(p.Breakpoints) == 0
	args, err := b.AttachArgs(p.ProcessID.Int(), p.Path, stopOnEntry)
	if err != nil {
		return nil, err
	}
	return s.startSession(ctx, b, bCfg, "attach", p.Path, "attach", args, p.Breakpoints, p.StopOnEntry, p.FullContext)
}

// Core opens a core dump in a new debug session.
func (s *Service) Core(ctx context.Context, p CoreParams) (*StopResult, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	if p.CoreFilePath == "" {
		return nil, fmt.Errorf("coreFilePath is required")
	}
	bCfg := BackendConfig{
		Debugger:  p.Debugger,
		Mode:      "core",
		ProcessID: p.ProcessID.Int(),
		GDBPath:   p.GDBPath,
		DelvePath: p.DelvePath,
	}
	b, err := s.factory(bCfg)
	if err != nil {
		return nil, err
	}
	args, err := b.CoreArgs(p.Path, p.CoreFilePath)
	if err != nil {
		return nil, err
	}
	return s.startSession(ctx, b, bCfg, "core", p.Path, b.CoreRequestType(), args, nil, true, p.FullContext)
}

func (s *Service) startSession(
	ctx context.Context,
	b adapter.Backend,
	bCfg BackendConfig,
	mode, program, launchCmd string,
	launchArgs map[string]any,
	bps []BreakpointSpec,
	explicitStopOnEntry, fullContext bool,
) (*StopResult, error) {
	sid, epoch, err := s.router.Spawn(ctx, b, s.stderr)
	if err != nil {
		return nil, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = s.router.Stop(context.Background(), sid, false)
			s.mu.Lock()
			delete(s.meta, sid)
			s.mu.Unlock()
		}
	}()

	s.mu.Lock()
	s.meta[sid] = &sessionMeta{
		mode:                mode,
		program:             program,
		backendCfg:          bCfg,
		launchCmd:           launchCmd,
		launchArgs:          launchArgs,
		explicitStopOnEntry: explicitStopOnEntry,
		lineBPs:             make(map[string][]int),
	}
	s.mu.Unlock()

	res, err := s.handshakeSession(ctx, sid, epoch, b, mode, launchCmd, launchArgs, bps, explicitStopOnEntry, fullContext)
	if err != nil {
		return nil, err
	}
	cleanup = false
	res.AdapterID = b.AdapterID()
	return res, nil
}

func (s *Service) handshakeSession(
	ctx context.Context,
	sid core.ServerID,
	epoch core.Epoch,
	b adapter.Backend,
	mode, launchCmd string,
	launchArgs map[string]any,
	bps []BreakpointSpec,
	explicitStopOnEntry, fullContext bool,
) (*StopResult, error) {
	initCursor, err := s.router.EventCursor(sid)
	if err != nil {
		return nil, err
	}

	initResp, err := s.router.Call(ctx, sid, string(dap.CommandInitializeRequest), dap.InitializeRequestArguments{
		AdapterID:                b.AdapterID(),
		LinesStartAt1:            ptr(true),
		ColumnsStartAt1:          ptr(true),
		PathFormat:               "path",
		SupportsInvalidatedEvent: ptr(true),
	})
	if err != nil {
		return nil, err
	}
	caps, err := dapwire.DecodeBody[dap.Capabilities](initResp.Envelope)
	if err != nil {
		return nil, err
	}
	_ = s.router.SetCapabilities(sid, caps)

	stopCursor, err := s.router.EventCursor(sid)
	if err != nil {
		return nil, err
	}

	launchDone, err := s.beginLaunchAndAwaitInit(ctx, sid, initCursor, launchCmd, launchArgs, b.LaunchAfterConfiguration())
	if err != nil {
		return nil, err
	}

	// Configure initial breakpoints grouped by file.
	if err := s.applyInitialBreakpoints(ctx, sid, bps); err != nil {
		return nil, err
	}

	if caps.SupportsConfigurationDoneRequest == nil || *caps.SupportsConfigurationDoneRequest {
		if _, err := s.router.Call(ctx, sid, string(dap.CommandConfigurationDoneRequest), dap.ConfigurationDoneArguments{}); err != nil {
			return nil, fmt.Errorf("configurationDone: %w", err)
		}
	}

	if b.LaunchAfterConfiguration() {
		if _, err := s.router.Call(ctx, sid, launchCmd, launchArgs); err != nil {
			return nil, fmt.Errorf("%s: %w", launchCmd, err)
		}
	} else {
		if lerr := <-launchDone; lerr != nil {
			return nil, fmt.Errorf("%s: %w", launchCmd, lerr)
		}
	}

	_ = s.router.MarkLive(sid)

	expectStop := explicitStopOnEntry || len(bps) == 0
	res, err := s.waitForInitialStop(ctx, sid, epoch, b.AdapterID(), mode, stopCursor, fullContext, expectStop)
	if err != nil {
		return nil, fmt.Errorf("waiting for stop: %w", err)
	}

	// If initial stop was entry/attach and user provided breakpoints without
	// explicitly asking to stop on entry, automatically continue to the first breakpoint.
	if !res.Terminated && len(bps) > 0 && !explicitStopOnEntry &&
		(res.Reason == "entry" || (mode == "attach" && res.Reason == "attach")) {
		res, err = s.Continue(ctx, ContinueParams{
			SessionID:   FlexInt(sid),
			ThreadID:    FlexInt(res.ThreadID),
			FullContext: fullContext,
		})
		if err != nil {
			return nil, err
		}
	}
	res.AdapterID = b.AdapterID()
	return res, nil
}

// Restart tears down a launched session's adapter, bumps its epoch in core.Table
// (invalidating all prior handles with core.ErrStaleEpoch), spawns a fresh adapter,
// and re-applies the session's tracked breakpoints.
func (s *Service) Restart(ctx context.Context, p RestartParams) (*StopResult, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	sid, err := toServerID(p.SessionID)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	m := s.meta[sid]
	if m == nil {
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: %d", core.ErrUnknownServer, sid)
	}
	mode := m.mode
	bCfg := m.backendCfg
	launchCmd := m.launchCmd
	launchArgs := m.launchArgs
	explicitStop := m.explicitStopOnEntry
	var savedBPs []BreakpointSpec
	for file, lines := range m.lineBPs {
		for _, ln := range lines {
			savedBPs = append(savedBPs, BreakpointSpec{File: file, Line: FlexInt(ln)})
		}
	}
	for _, fn := range m.funcBPs {
		savedBPs = append(savedBPs, BreakpointSpec{Function: fn})
	}
	s.mu.Unlock()

	if mode == "attach" || mode == "core" {
		return nil, fmt.Errorf("restart is only supported for launched sessions (session %d is %s)", sid, mode)
	}

	b, err := s.factory(bCfg)
	if err != nil {
		return nil, err
	}
	epoch, err := s.router.Respawn(ctx, sid, b, s.stderr)
	if err != nil {
		return nil, err
	}
	return s.handshakeSession(ctx, sid, epoch, b, mode, launchCmd, launchArgs, savedBPs, explicitStop, p.FullContext)
}

func (s *Service) beginLaunchAndAwaitInit(
	ctx context.Context,
	sid core.ServerID,
	initCursor uint64,
	launchCmd string,
	launchArgs map[string]any,
	launchAfterCfg bool,
) (<-chan error, error) {
	// For adapters where launch is deferred until configurationDone (GDB 16+/18+,
	// Delve, netcoredbg, Bash), run launch in a goroutine owning its own
	// pending[seq] waiter so BoundaryCustodyConcurrent holds without deadlocking
	// on configurationDone. Cancel initCtx immediately if launch fails so we
	// never stall waiting for an InitializedEvent that will never arrive.
	var launchDone chan error
	initCtx, initCancel := context.WithCancel(ctx)
	defer initCancel()
	if !launchAfterCfg {
		launchDone = make(chan error, 1)
		sent := make(chan struct{})
		go func() {
			_, lerr := s.router.CallWithReady(ctx, sid, launchCmd, launchArgs, func() { close(sent) })
			launchDone <- lerr
			if lerr != nil {
				initCancel()
			}
		}()
		// Ensure launch/attach bytes are written on the wire before waiting for
		// initialized and issuing configurationDone.
		<-sent
	}

	if _, _, err := s.router.WaitEvent(initCtx, sid, initCursor, func(env dapwire.Envelope) bool {
		return env.Event == string(dap.EventNameInitializedEvent)
	}); err != nil {
		if launchDone != nil {
			select {
			case lerr := <-launchDone:
				if lerr != nil {
					return nil, lerr
				}
			default:
			}
		}
		return nil, fmt.Errorf("waiting for initialized event: %w", err)
	}
	return launchDone, nil
}

func (s *Service) applyInitialBreakpoints(ctx context.Context, sid core.ServerID, bps []BreakpointSpec) error {
	byFile := make(map[string][]int)
	var funcs []string
	for _, bp := range bps {
		if bp.Function != "" {
			funcs = append(funcs, bp.Function)
		} else if bp.File != "" && bp.Line.Int() > 0 {
			byFile[bp.File] = append(byFile[bp.File], bp.Line.Int())
		}
	}
	for file, lines := range byFile {
		if _, err := s.SetBreakpoints(ctx, BreakpointParams{
			SessionID: FlexInt(sid),
			File:      file,
			Lines:     lines,
		}); err != nil {
			return err
		}
	}
	if len(funcs) > 0 {
		if _, err := s.SetBreakpoints(ctx, BreakpointParams{
			SessionID: FlexInt(sid),
			Functions: funcs,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) fetchScopes(ctx context.Context, sid core.ServerID, targetDAPFrame core.DAPID) []ScopeView {
	scResp, err := s.router.Call(ctx, sid, string(dap.CommandScopesRequest), dap.ScopesArguments{
		FrameId: int32(targetDAPFrame),
	})
	if err != nil {
		return nil
	}
	scBody, derr := dapwire.DecodeBody[dap.ScopesResponseBody](scResp.Envelope)
	if derr != nil {
		return nil
	}
	var scopes []ScopeView
	for _, sc := range scBody.Scopes {
		scVID, verr := s.router.Virtualize(sid, core.KindVariable, core.DAPID(sc.VariablesReference))
		if verr != nil {
			continue
		}
		sv := ScopeView{
			Name:               sc.Name,
			VariablesReference: scVID,
		}
		if sc.VariablesReference > 0 && !sc.Expensive {
			sv.Variables = s.fetchVariables(ctx, sid, sc.VariablesReference)
		}
		scopes = append(scopes, sv)
	}
	return scopes
}

func (s *Service) fetchVariables(ctx context.Context, sid core.ServerID, varsRef int32) []VariableView {
	vResp, err := s.router.Call(ctx, sid, string(dap.CommandVariablesRequest), dap.VariablesArguments{
		VariablesReference: varsRef,
	})
	if err != nil {
		return nil
	}
	vBody, err := dapwire.DecodeBody[dap.VariablesResponseBody](vResp.Envelope)
	if err != nil {
		return nil
	}
	vars := make([]VariableView, 0, len(vBody.Variables))
	for _, v := range vBody.Variables {
		vv := VariableView{
			Name:  v.Name,
			Value: v.Value,
			Type:  v.Type,
			Hint:  formatVarHint(v.PresentationHint),
		}
		if v.VariablesReference > 0 {
			if childVID, cerr := s.router.Virtualize(sid, core.KindVariable, core.DAPID(v.VariablesReference)); cerr == nil {
				vv.VariablesReference = childVID
			}
		}
		vars = append(vars, vv)
	}
	return vars
}

var attachStopGrace = time.Second

func (s *Service) waitForInitialStop(
	ctx context.Context,
	sid core.ServerID,
	epoch core.Epoch,
	adapterID, mode string,
	cursor uint64,
	fullContext, expectStop bool,
) (*StopResult, error) {
	if mode != "attach" || !expectStop {
		return s.waitForStop(ctx, sid, epoch, adapterID, cursor, fullContext)
	}
	graceCtx, cancel := context.WithTimeout(ctx, attachStopGrace)
	res, err := s.waitForStop(graceCtx, sid, epoch, adapterID, cursor, fullContext)
	cancel()
	if err == nil {
		return res, nil
	}
	if ctx.Err() != nil {
		return nil, err
	}
	// Some adapters (e.g., GNU GDB 17.x native DAP) attach and suspend the
	// target without emitting an initial `stopped` event. Probe Context to
	// confirm the inferior is already stopped before falling back to wait.
	maxFrames := FlexInt(1)
	if fullContext {
		maxFrames = 0
	}
	ctxRes, cerr := s.Context(ctx, ContextParams{
		SessionID: FlexInt(sid),
		MaxFrames: maxFrames,
	})
	if cerr == nil && len(ctxRes.Frames) > 0 {
		top := ctxRes.Frames[0]
		out := &StopResult{
			SessionID: sid,
			Epoch:     epoch,
			AdapterID: adapterID,
			Reason:    "attach",
			ThreadID:  ctxRes.ThreadID,
			TopFrame:  &top,
			Output:    append(formatOutputs(s.router, sid), ctxRes.Output...),
		}
		if fullContext {
			ctxRes.Output = nil
			out.Context = ctxRes
		}
		return out, nil
	}
	return s.waitForStop(ctx, sid, epoch, adapterID, cursor, fullContext)
}

func (s *Service) waitForStop(ctx context.Context, sid core.ServerID, epoch core.Epoch, adapterID string, cursor uint64, fullContext bool) (*StopResult, error) {
	ev, _, err := s.router.WaitEvent(ctx, sid, cursor, func(e dapwire.Envelope) bool {
		return e.Event == string(dap.EventNameStoppedEvent) || e.Event == string(dap.EventNameTerminatedEvent)
	})
	if err != nil {
		return nil, err
	}

	outputs := formatOutputs(s.router, sid)

	if ev.Event == string(dap.EventNameTerminatedEvent) {
		return &StopResult{
			SessionID:  sid,
			Epoch:      epoch,
			AdapterID:  adapterID,
			Terminated: true,
			Output:     outputs,
			Message:    "program terminated",
		}, nil
	}

	var body dap.StoppedEventBody
	_ = json.Unmarshal(ev.Body, &body)
	var threadVID core.VirtualID
	if body.ThreadId != nil {
		threadVID, _ = s.router.Virtualize(sid, core.KindThread, core.DAPID(*body.ThreadId))
	}
	var hitBPs []core.VirtualID
	for _, bpID := range body.HitBreakpointIds {
		if vid, verr := s.router.Virtualize(sid, core.KindBreakpoint, core.DAPID(bpID)); verr == nil {
			hitBPs = append(hitBPs, vid)
		}
	}

	out := &StopResult{
		SessionID:        sid,
		Epoch:            epoch,
		AdapterID:        adapterID,
		Reason:           body.Reason,
		ThreadID:         threadVID,
		HitBreakpointIDs: hitBPs,
		Output:           outputs,
	}

	if fullContext {
		ctxRes, err := s.Context(ctx, ContextParams{
			SessionID: FlexInt(sid),
			ThreadID:  FlexInt(threadVID),
		})
		if err == nil {
			out.Context = ctxRes
			if len(ctxRes.Frames) > 0 {
				f := ctxRes.Frames[0]
				out.TopFrame = &f
			}
			out.Output = append(out.Output, ctxRes.Output...)
			ctxRes.Output = nil
		}
		return out, nil
	}

	// Compact stop summary: grab only the top frame.
	if threadVID != 0 {
		if ctxRes, err := s.Context(ctx, ContextParams{
			SessionID: FlexInt(sid),
			ThreadID:  FlexInt(threadVID),
			MaxFrames: 1,
		}); err == nil && len(ctxRes.Frames) > 0 {
			f := ctxRes.Frames[0]
			out.TopFrame = &f
			out.Output = append(out.Output, ctxRes.Output...)
		}
	}
	return out, nil
}

// ListSessions returns snapshots of all active router sessions.
func (s *Service) ListSessions() []router.SessionInfo {
	return s.router.ListSessions()
}

func (s *Service) resolveThread(ctx context.Context, sid core.ServerID, threadVID core.VirtualID) (core.DAPID, core.VirtualID, error) {
	if threadVID < 0 {
		return 0, 0, fmt.Errorf("%w: %d", core.ErrUnknownID, threadVID)
	}
	if threadVID > 0 {
		b, err := s.router.Resolve(threadVID, core.KindThread)
		if err != nil {
			return 0, 0, err
		}
		if b.Server != sid {
			return 0, 0, fmt.Errorf("thread handle %d belongs to session %d, not %d", threadVID, b.Server, sid)
		}
		return b.DAP, threadVID, nil
	}
	stopped, _, dapID, has, vid, err := s.router.CurrentStop(sid)
	if err != nil {
		return 0, 0, err
	}
	if stopped && has && vid > 0 {
		return dapID, vid, nil
	}
	resp, err := s.router.Call(ctx, sid, string(dap.CommandThreadsRequest), nil)
	if err != nil {
		return 0, 0, err
	}
	body, err := dapwire.DecodeBody[dap.ThreadsResponseBody](resp.Envelope)
	if err != nil {
		return 0, 0, err
	}
	if len(body.Threads) == 0 {
		return 0, 0, fmt.Errorf("session %d has no threads", sid)
	}
	tid := core.DAPID(body.Threads[0].ID)
	nvid, err := s.router.Virtualize(sid, core.KindThread, tid)
	if err != nil {
		return 0, 0, err
	}
	return tid, nvid, nil
}

// Context fetches threads, stack frames, scopes, and variables, virtualizing
// every DAP identifier through router.
func (s *Service) Context(ctx context.Context, p ContextParams) (*ContextResult, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	sid, err := toServerID(p.SessionID)
	if err != nil {
		return nil, err
	}
	info, err := s.router.Info(sid)
	if err != nil {
		return nil, err
	}
	dapThread, threadVID, err := s.resolveThread(ctx, sid, core.VirtualID(p.ThreadID.Int64()))
	if err != nil {
		return nil, err
	}
	maxFrames := p.MaxFrames.Int()
	if maxFrames <= 0 {
		maxFrames = 20
	}

	stResp, err := s.router.Call(ctx, sid, string(dap.CommandStackTraceRequest), dap.StackTraceArguments{
		ThreadId: int32(dapThread),
		Levels:   ptr(int64(maxFrames)),
	})
	if err != nil {
		return nil, err
	}
	stBody, err := dapwire.DecodeBody[dap.StackTraceResponseBody](stResp.Envelope)
	if err != nil {
		return nil, err
	}

	res := &ContextResult{
		SessionID: sid,
		Epoch:     info.Epoch,
		ThreadID:  threadVID,
		Output:    formatOutputs(s.router, sid),
	}

	var targetDAPFrame core.DAPID
	haveTarget := false
	for i, f := range stBody.StackFrames {
		fvid, err := s.router.Virtualize(sid, core.KindFrame, core.DAPID(f.ID))
		if err != nil {
			return nil, err
		}
		fv := FrameView{
			ID:     fvid,
			Name:   f.Name,
			Line:   f.Line,
			Column: f.Column,
			Subtle: f.PresentationHint == "subtle",
		}
		if f.Source != nil {
			if f.Source.Path != "" {
				fv.File = f.Source.Path
			} else {
				fv.File = f.Source.Name
			}
		}
		res.Frames = append(res.Frames, fv)
		if i == 0 && !haveTarget {
			targetDAPFrame = core.DAPID(f.ID)
			haveTarget = true
		}
	}

	if p.FrameID != nil {
		b, err := s.router.Resolve(core.VirtualID(p.FrameID.Int64()), core.KindFrame)
		if err != nil {
			return nil, err
		}
		if b.Server != sid {
			return nil, fmt.Errorf("frame handle %d belongs to session %d, not %d", p.FrameID.Int64(), b.Server, sid)
		}
		targetDAPFrame = b.DAP
		haveTarget = true
		for i := range res.Frames {
			if res.Frames[i].ID == core.VirtualID(p.FrameID.Int64()) {
				res.Frames[i].Snippet = readSourceSnippet(res.Frames[i].File, res.Frames[i].Line, 3)
				break
			}
		}
	} else if len(res.Frames) > 0 {
		res.Frames[0].Snippet = readSourceSnippet(res.Frames[0].File, res.Frames[0].Line, 3)
	}

	// Skip scopes/variables when only 1 frame was requested for compact summary.
	if maxFrames == 1 && p.FrameID == nil {
		return res, nil
	}

	if haveTarget {
		res.Scopes = s.fetchScopes(ctx, sid, targetDAPFrame)
	}
	return res, nil
}

const (
	maxSnippetFileBytes = 2 << 20
	maxSnippetLineLen   = 200
)

func readSourceSnippet(path string, line int64, radius int) []string {
	if path == "" || line <= 0 || radius < 0 {
		return nil
	}
	st, err := os.Stat(path)
	if err != nil || st.IsDir() || st.Size() > maxSnippetFileBytes {
		return nil
	}
	// #nosec G304 -- reads the debugged source file reported by DAP stackFrame.source.path.
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()

	start := line - int64(radius)
	if start < 1 {
		start = 1
	}
	end := line + int64(radius)

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 256*1024)
	var out []string
	var cur int64
	for sc.Scan() {
		cur++
		if cur < start {
			continue
		}
		if cur > end {
			break
		}
		text := sc.Text()
		if len(text) > maxSnippetLineLen {
			text = text[:maxSnippetLineLen] + "..."
		}
		marker := "  "
		if cur == line {
			marker = "> "
		}
		out = append(out, fmt.Sprintf("%s%d: %s", marker, cur, text))
	}
	return out
}

// Variables expands child variables for a virtualized variablesReference container.
func (s *Service) Variables(ctx context.Context, p VariablesParams) (*VariablesResult, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	sid, err := toServerID(p.SessionID)
	if err != nil {
		return nil, err
	}
	refVID := core.VirtualID(p.VariablesReference.Int64())
	b, err := s.router.Resolve(refVID, core.KindVariable)
	if err != nil {
		return nil, err
	}
	if b.Server != sid {
		return nil, fmt.Errorf("variable handle %d belongs to session %d, not %d", refVID, b.Server, sid)
	}
	args := dap.VariablesArguments{
		VariablesReference: int32(b.DAP),
	}
	switch p.Filter {
	case "":
	case string(dap.VariablesArgumentsFilterIndexed), string(dap.VariablesArgumentsFilterNamed):
		args.Filter = dap.VariablesArgumentsFilter(p.Filter)
	default:
		return nil, fmt.Errorf("invalid variables filter %q (expected indexed or named)", p.Filter)
	}
	if p.Start > 0 {
		args.Start = ptr(p.Start.Int64())
	}
	if p.Count > 0 {
		args.Count = ptr(p.Count.Int64())
	}
	resp, err := s.router.Call(ctx, sid, string(dap.CommandVariablesRequest), args)
	if err != nil {
		return nil, err
	}
	body, err := dapwire.DecodeBody[dap.VariablesResponseBody](resp.Envelope)
	if err != nil {
		return nil, err
	}
	vars := make([]VariableView, 0, len(body.Variables))
	for _, v := range body.Variables {
		vv := VariableView{
			Name:  v.Name,
			Value: v.Value,
			Type:  v.Type,
			Hint:  formatVarHint(v.PresentationHint),
		}
		if v.VariablesReference > 0 {
			if childVID, cerr := s.router.Virtualize(sid, core.KindVariable, core.DAPID(v.VariablesReference)); cerr == nil {
				vv.VariablesReference = childVID
			}
		}
		vars = append(vars, vv)
	}
	return &VariablesResult{
		SessionID:          sid,
		VariablesReference: refVID,
		Variables:          vars,
	}, nil
}

// Step performs step over/in/out and waits for the resulting stop or termination.
func (s *Service) Step(ctx context.Context, p StepParams) (*StopResult, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	sid, err := toServerID(p.SessionID)
	if err != nil {
		return nil, err
	}
	info, err := s.router.Info(sid)
	if err != nil {
		return nil, err
	}
	dapThread, _, err := s.resolveThread(ctx, sid, core.VirtualID(p.ThreadID.Int64()))
	if err != nil {
		return nil, err
	}
	var cmd string
	var args any
	switch p.Mode {
	case "over", "next":
		cmd = string(dap.CommandNextRequest)
		args = dap.NextArguments{ThreadId: int32(dapThread)}
	case "in", "stepIn":
		cmd = string(dap.CommandStepInRequest)
		args = dap.StepInArguments{ThreadId: int32(dapThread)}
	case "out", "stepOut":
		cmd = string(dap.CommandStepOutRequest)
		args = dap.StepOutArguments{ThreadId: int32(dapThread)}
	default:
		return nil, fmt.Errorf("invalid step mode %q (expected over, in, or out)", p.Mode)
	}
	cursor, err := s.router.EventCursor(sid)
	if err != nil {
		return nil, err
	}
	if _, err := s.router.Call(ctx, sid, cmd, args); err != nil {
		return nil, err
	}
	_ = s.router.MarkContinued(sid)
	return s.waitForStop(ctx, sid, info.Epoch, info.AdapterID, cursor, p.FullContext)
}

// Continue resumes execution and waits for the next stop or termination.
func (s *Service) Continue(ctx context.Context, p ContinueParams) (*StopResult, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	sid, err := toServerID(p.SessionID)
	if err != nil {
		return nil, err
	}
	info, err := s.router.Info(sid)
	if err != nil {
		return nil, err
	}
	dapThread, _, err := s.resolveThread(ctx, sid, core.VirtualID(p.ThreadID.Int64()))
	if err != nil {
		return nil, err
	}
	cursor, err := s.router.EventCursor(sid)
	if err != nil {
		return nil, err
	}
	if _, err := s.router.Call(ctx, sid, string(dap.CommandContinueRequest), dap.ContinueArguments{ThreadId: int32(dapThread)}); err != nil {
		return nil, err
	}
	_ = s.router.MarkContinued(sid)
	return s.waitForStop(ctx, sid, info.Epoch, info.AdapterID, cursor, p.FullContext)
}

// Pause requests pausing execution of a thread.
func (s *Service) Pause(ctx context.Context, p PauseParams) (string, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	sid, err := toServerID(p.SessionID)
	if err != nil {
		return "", err
	}
	dapThread, vid, err := s.resolveThread(ctx, sid, core.VirtualID(p.ThreadID.Int64()))
	if err != nil {
		return "", err
	}
	if _, err := s.router.Call(ctx, sid, string(dap.CommandPauseRequest), dap.PauseArguments{ThreadId: int32(dapThread)}); err != nil {
		return "", err
	}
	return fmt.Sprintf("Paused session %d thread %d", sid, vid), nil
}

// Evaluate evaluates expr in the specified virtualized frame, preserving frameId: 0.
func (s *Service) Evaluate(ctx context.Context, p EvaluateParams) (*EvaluateResult, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	sid, err := toServerID(p.SessionID)
	if err != nil {
		return nil, err
	}
	if p.Expression == "" {
		return nil, fmt.Errorf("expression is required")
	}
	evalCtx := p.Context
	if evalCtx == "" {
		// "watch" evaluates expressions across GDB native DAP (where "repl"
		// parses GDB CLI commands), Delve, and Bash adapters.
		evalCtx = "watch"
	}
	args := dap.EvaluateArguments{
		Expression: p.Expression,
		Context:    evalCtx,
	}
	if p.FrameID != nil {
		b, err := s.router.Resolve(core.VirtualID(p.FrameID.Int64()), core.KindFrame)
		if err != nil {
			return nil, err
		}
		if b.Server != sid {
			return nil, fmt.Errorf("frame handle %d belongs to session %d, not %d", p.FrameID.Int64(), b.Server, sid)
		}
		// Explicitly pass pointer so frameId: 0 serializes on the wire (never dropped).
		fid := int32(b.DAP)
		args.FrameId = &fid
	}
	resp, err := s.router.Call(ctx, sid, string(dap.CommandEvaluateRequest), args)
	if err != nil {
		return nil, err
	}
	body, err := dapwire.DecodeBody[dap.EvaluateResponseBody](resp.Envelope)
	if err != nil {
		return nil, err
	}
	out := &EvaluateResult{
		SessionID: sid,
		Result:    body.Result,
		Type:      body.Type,
	}
	if body.VariablesReference > 0 {
		if vid, verr := s.router.Virtualize(sid, core.KindVariable, core.DAPID(body.VariablesReference)); verr == nil {
			out.VariablesReference = vid
		}
	}
	return out, nil
}

// SetBreakpoints sets line breakpoints for a file and/or function breakpoints.
func (s *Service) SetBreakpoints(ctx context.Context, p BreakpointParams) (*BreakpointsResult, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	sid, err := toServerID(p.SessionID)
	if err != nil {
		return nil, err
	}
	out := &BreakpointsResult{SessionID: sid}

	if p.File != "" {
		bps := make([]dap.SourceBreakpoint, 0, len(p.Lines))
		for _, ln := range p.Lines {
			bps = append(bps, dap.SourceBreakpoint{Line: int64(ln)})
		}
		resp, err := s.router.Call(ctx, sid, string(dap.CommandSetBreakpointsRequest), dap.SetBreakpointsArguments{
			Source: dap.Source{
				Name: filepath.Base(p.File),
				Path: p.File,
			},
			Breakpoints: bps,
		})
		if err != nil {
			return nil, err
		}
		body, err := dapwire.DecodeBody[dap.SetBreakpointsResponseBody](resp.Envelope)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		if m := s.meta[sid]; m != nil {
			m.lineBPs[p.File] = append([]int(nil), p.Lines...)
		}
		s.mu.Unlock()
		for _, bp := range body.Breakpoints {
			bv := BreakpointView{Verified: bp.Verified, Message: bp.Message}
			if bp.Line != nil {
				bv.Line = *bp.Line
			}
			if bp.ID != nil {
				if vid, verr := s.router.Virtualize(sid, core.KindBreakpoint, core.DAPID(*bp.ID)); verr == nil {
					bv.ID = vid
				}
			}
			out.Breakpoints = append(out.Breakpoints, bv)
		}
	}

	if p.Functions != nil {
		fbps := make([]dap.FunctionBreakpoint, 0, len(p.Functions))
		for _, fn := range p.Functions {
			fbps = append(fbps, dap.FunctionBreakpoint{Name: fn})
		}
		resp, err := s.router.Call(ctx, sid, string(dap.CommandSetFunctionBreakpointsRequest), dap.SetFunctionBreakpointsArguments{
			Breakpoints: fbps,
		})
		if err != nil {
			return nil, err
		}
		body, err := dapwire.DecodeBody[dap.SetFunctionBreakpointsResponseBody](resp.Envelope)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		if m := s.meta[sid]; m != nil {
			m.funcBPs = append([]string(nil), p.Functions...)
		}
		s.mu.Unlock()
		for _, bp := range body.Breakpoints {
			bv := BreakpointView{Verified: bp.Verified, Message: bp.Message}
			if bp.Line != nil {
				bv.Line = *bp.Line
			}
			if bp.ID != nil {
				if vid, verr := s.router.Virtualize(sid, core.KindBreakpoint, core.DAPID(*bp.ID)); verr == nil {
					bv.ID = vid
				}
			}
			out.Breakpoints = append(out.Breakpoints, bv)
		}
	}

	return out, nil
}

// SetVariable updates a variable inside a virtualized variable container.
func (s *Service) SetVariable(ctx context.Context, p SetVariableParams) (*SetVariableResult, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	sid, err := toServerID(p.SessionID)
	if err != nil {
		return nil, err
	}
	b, err := s.router.Resolve(core.VirtualID(p.VariablesReference.Int64()), core.KindVariable)
	if err != nil {
		return nil, err
	}
	if b.Server != sid {
		return nil, fmt.Errorf("variable handle %d belongs to session %d, not %d", p.VariablesReference.Int64(), b.Server, sid)
	}
	resp, err := s.router.Call(ctx, sid, string(dap.CommandSetVariableRequest), dap.SetVariableArguments{
		VariablesReference: int32(b.DAP),
		Name:               p.Name,
		Value:              p.Value,
	})
	if err != nil {
		return nil, err
	}
	body, err := dapwire.DecodeBody[dap.SetVariableResponseBody](resp.Envelope)
	if err != nil {
		return nil, err
	}
	out := &SetVariableResult{
		SessionID: sid,
		Value:     body.Value,
		Type:      body.Type,
	}
	if body.VariablesReference != nil && *body.VariablesReference > 0 {
		if vid, verr := s.router.Virtualize(sid, core.KindVariable, core.DAPID(*body.VariablesReference)); verr == nil {
			out.VariablesReference = vid
		}
	}
	return out, nil
}

// Info queries threads, breakpoints, sources, or modules for a session.
func (s *Service) Info(ctx context.Context, p InfoParams) (string, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	sid, err := toServerID(p.SessionID)
	if err != nil {
		return "", err
	}
	switch p.Type {
	case "threads", "":
		resp, err := s.router.Call(ctx, sid, string(dap.CommandThreadsRequest), nil)
		if err != nil {
			return "", err
		}
		body, err := dapwire.DecodeBody[dap.ThreadsResponseBody](resp.Envelope)
		if err != nil {
			return "", err
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Session %d threads (%d):", sid, len(body.Threads))
		for _, th := range body.Threads {
			vid, _ := s.router.Virtualize(sid, core.KindThread, core.DAPID(th.ID))
			fmt.Fprintf(&b, "\n  [thread %d] %s", vid, th.Name)
		}
		return b.String(), nil

	case "breakpoints":
		s.mu.Lock()
		m := s.meta[sid]
		var b strings.Builder
		fmt.Fprintf(&b, "Session %d tracked breakpoints:", sid)
		if m != nil {
			for file, lines := range m.lineBPs {
				fmt.Fprintf(&b, "\n  %s: %v", file, lines)
			}
			for _, fn := range m.funcBPs {
				fmt.Fprintf(&b, "\n  func %s", fn)
			}
		}
		s.mu.Unlock()
		return b.String(), nil

	case "sources":
		resp, err := s.router.Call(ctx, sid, string(dap.CommandLoadedSourcesRequest), dap.LoadedSourcesArguments{})
		if err != nil {
			return "", err
		}
		body, err := dapwire.DecodeBody[dap.LoadedSourcesResponseBody](resp.Envelope)
		if err != nil {
			return "", err
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Loaded sources (%d):", len(body.Sources))
		for _, src := range body.Sources {
			if src.Path != "" {
				fmt.Fprintf(&b, "\n  %s", src.Path)
			} else {
				fmt.Fprintf(&b, "\n  %s", src.Name)
			}
		}
		return b.String(), nil

	case "modules":
		resp, err := s.router.Call(ctx, sid, string(dap.CommandModulesRequest), dap.ModulesArguments{})
		if err != nil {
			return "", err
		}
		body, err := dapwire.DecodeBody[dap.ModulesResponseBody](resp.Envelope)
		if err != nil {
			return "", err
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Modules (%d):", len(body.Modules))
		for _, mod := range body.Modules {
			fmt.Fprintf(&b, "\n  %s (%s)", mod.Name, mod.Path)
		}
		return b.String(), nil

	case "capabilities":
		caps, err := s.router.Capabilities(sid)
		if err != nil {
			return "", err
		}
		return formatCapabilities(sid, caps), nil

	default:
		return "", fmt.Errorf("unsupported info type %q (expected threads, breakpoints, sources, modules, or capabilities)", p.Type)
	}
}

func boolCap(p *bool) bool {
	return p != nil && *p
}

func formatCapabilities(sid core.ServerID, caps dap.Capabilities) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Session %d capabilities:", sid)
	fmt.Fprintf(&b, "\n  supportsConfigurationDoneRequest: %t", boolCap(caps.SupportsConfigurationDoneRequest))
	fmt.Fprintf(&b, "\n  supportsCancelRequest: %t", boolCap(caps.SupportsCancelRequest))
	fmt.Fprintf(&b, "\n  supportsSetVariable: %t", boolCap(caps.SupportsSetVariable))
	fmt.Fprintf(&b, "\n  supportsLoadedSourcesRequest: %t", boolCap(caps.SupportsLoadedSourcesRequest))
	fmt.Fprintf(&b, "\n  supportsModulesRequest: %t", boolCap(caps.SupportsModulesRequest))
	fmt.Fprintf(&b, "\n  supportsExceptionInfoRequest: %t", boolCap(caps.SupportsExceptionInfoRequest))
	fmt.Fprintf(&b, "\n  supportsExceptionFilterOptions: %t", boolCap(caps.SupportsExceptionFilterOptions))
	fmt.Fprintf(&b, "\n  supportsDisassembleRequest: %t", boolCap(caps.SupportsDisassembleRequest))
	if len(caps.ExceptionBreakpointFilters) > 0 {
		filters := make([]string, 0, len(caps.ExceptionBreakpointFilters))
		for _, f := range caps.ExceptionBreakpointFilters {
			filters = append(filters, f.Filter)
		}
		fmt.Fprintf(&b, "\n  exceptionBreakpointFilters: %s", strings.Join(filters, ", "))
	}
	return b.String()
}

// SetExceptionBreakpoints configures exception breakpoint filters when supported by the adapter.
func (s *Service) SetExceptionBreakpoints(ctx context.Context, p ExceptionBreakpointParams) (*BreakpointsResult, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	sid, err := toServerID(p.SessionID)
	if err != nil {
		return nil, err
	}
	caps, err := s.router.Capabilities(sid)
	if err != nil {
		return nil, err
	}
	if len(p.Filters) > 0 && len(caps.ExceptionBreakpointFilters) == 0 && !boolCap(caps.SupportsExceptionFilterOptions) {
		return nil, fmt.Errorf("session %d adapter does not advertise exception breakpoint filters", sid)
	}
	filters := p.Filters
	if filters == nil {
		filters = []string{}
	}
	resp, err := s.router.Call(ctx, sid, string(dap.CommandSetExceptionBreakpointsRequest), dap.SetExceptionBreakpointsArguments{
		Filters: filters,
	})
	if err != nil {
		return nil, err
	}
	out := &BreakpointsResult{SessionID: sid}
	if len(resp.Envelope.Body) > 0 {
		body, derr := dapwire.DecodeBody[dap.SetExceptionBreakpointsResponseBody](resp.Envelope)
		if derr == nil {
			for _, bp := range body.Breakpoints {
				bv := BreakpointView{Verified: bp.Verified, Message: bp.Message}
				if bp.Line != nil {
					bv.Line = *bp.Line
				}
				if bp.ID != nil {
					if vid, verr := s.router.Virtualize(sid, core.KindBreakpoint, core.DAPID(*bp.ID)); verr == nil {
						bv.ID = vid
					}
				}
				out.Breakpoints = append(out.Breakpoints, bv)
			}
		}
	}
	return out, nil
}

// ExceptionInfo returns details about the exception that stopped a thread when supported by the adapter.
func (s *Service) ExceptionInfo(ctx context.Context, p ExceptionInfoParams) (*ExceptionInfoResult, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	sid, err := toServerID(p.SessionID)
	if err != nil {
		return nil, err
	}
	caps, err := s.router.Capabilities(sid)
	if err != nil {
		return nil, err
	}
	if !boolCap(caps.SupportsExceptionInfoRequest) {
		return nil, fmt.Errorf("session %d adapter does not support exceptionInfo", sid)
	}
	dapThread, _, err := s.resolveThread(ctx, sid, core.VirtualID(p.ThreadID.Int64()))
	if err != nil {
		return nil, err
	}
	resp, err := s.router.Call(ctx, sid, string(dap.CommandExceptionInfoRequest), dap.ExceptionInfoArguments{
		ThreadId: int32(dapThread),
	})
	if err != nil {
		return nil, err
	}
	body, err := dapwire.DecodeBody[dap.ExceptionInfoResponseBody](resp.Envelope)
	if err != nil {
		return nil, err
	}
	out := &ExceptionInfoResult{
		SessionID:   sid,
		ExceptionID: body.ExceptionId,
		Description: body.Description,
		BreakMode:   string(body.BreakMode),
	}
	if body.Details != nil {
		out.TypeName = body.Details.TypeName
		if out.TypeName == "" {
			out.TypeName = body.Details.FullTypeName
		}
		out.Message = body.Details.Message
		out.StackTrace = body.Details.StackTrace
	}
	return out, nil
}

// Disassemble returns disassembled instructions when supported by the adapter.
func (s *Service) Disassemble(ctx context.Context, p DisassembleParams) (*DisassembleResult, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	sid, err := toServerID(p.SessionID)
	if err != nil {
		return nil, err
	}
	if p.MemoryReference == "" {
		return nil, fmt.Errorf("memoryReference is required")
	}
	caps, err := s.router.Capabilities(sid)
	if err != nil {
		return nil, err
	}
	if !boolCap(caps.SupportsDisassembleRequest) {
		return nil, fmt.Errorf("session %d adapter does not support disassemble", sid)
	}
	count := p.InstructionCount.Int()
	if count <= 0 {
		count = 32
	}
	resp, err := s.router.Call(ctx, sid, string(dap.CommandDisassembleRequest), dap.DisassembleArguments{
		MemoryReference:   p.MemoryReference,
		Offset:            ptr(p.Offset.Int64()),
		InstructionOffset: ptr(p.InstructionOffset.Int64()),
		InstructionCount:  int64(count),
		ResolveSymbols:    ptr(p.ResolveSymbols),
	})
	if err != nil {
		return nil, err
	}
	body, err := dapwire.DecodeBody[dap.DisassembleResponseBody](resp.Envelope)
	if err != nil {
		return nil, err
	}
	out := &DisassembleResult{
		SessionID:    sid,
		Instructions: make([]InstructionView, 0, len(body.Instructions)),
	}
	for _, ins := range body.Instructions {
		iv := InstructionView{
			Address:     ins.Address,
			Bytes:       ins.InstructionBytes,
			Instruction: ins.Instruction,
			Symbol:      ins.Symbol,
		}
		if ins.Line != nil {
			iv.Line = *ins.Line
		}
		if ins.Location != nil {
			if ins.Location.Path != "" {
				iv.File = ins.Location.Path
			} else {
				iv.File = ins.Location.Name
			}
		}
		out.Instructions = append(out.Instructions, iv)
	}
	return out, nil
}

// Stop terminates or detaches a session.
func (s *Service) Stop(ctx context.Context, p StopParams) (string, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	sid, err := toServerID(p.SessionID)
	if err != nil {
		return "", err
	}
	if err := s.router.Stop(ctx, sid, p.Detach); err != nil {
		return "", err
	}
	s.mu.Lock()
	delete(s.meta, sid)
	s.mu.Unlock()
	if p.Detach {
		return fmt.Sprintf("Detached session %d", sid), nil
	}
	return fmt.Sprintf("Stopped session %d", sid), nil
}

func formatOutputs(r *router.Router, sid core.ServerID) []string {
	entries, err := r.DrainOutputs(sid)
	if err != nil || len(entries) == 0 {
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.Category != "" && e.Category != "stdout" && e.Category != "console" {
			out = append(out, fmt.Sprintf("[%s] %s", e.Category, e.Output))
		} else {
			out = append(out, e.Output)
		}
	}
	return out
}

func formatVarHint(h *dap.VariablePresentationHint) string {
	if h == nil {
		return ""
	}
	var parts []string
	if h.Visibility != "" {
		parts = append(parts, h.Visibility)
	}
	if h.Kind != "" {
		parts = append(parts, h.Kind)
	}
	parts = append(parts, h.Attributes...)
	return strings.Join(parts, " ")
}
