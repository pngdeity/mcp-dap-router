package workflow

import (
	"context"
	"fmt"
	"strings"
	"time"
)

const (
	defaultProbeMaxFrames = 10
	defaultProbeMaxVars   = 50
	probeCleanupTimeout   = 5 * time.Second
)

// ProbeParams configures a one-shot headless inspection run: launch, attach,
// or open a core dump, apply breakpoints or exception filters, wait for the
// first stop, capture bounded stack/scopes/locals and optional expression
// evaluations, and always stop or detach before returning.
type ProbeParams struct {
	Debugger         string            `json:"debugger,omitempty"`
	Mode             string            `json:"mode,omitempty"`
	Path             string            `json:"path,omitempty"`
	CoreFilePath     string            `json:"coreFilePath,omitempty"`
	Cwd              string            `json:"cwd,omitempty"`
	Env              map[string]string `json:"env,omitempty"`
	Args             []string          `json:"args,omitempty"`
	ProcessID        FlexInt           `json:"processId,omitempty"`
	Host             string            `json:"host,omitempty"`
	Port             string            `json:"port,omitempty"`
	Target           string            `json:"target,omitempty"`
	Breakpoints      []BreakpointSpec  `json:"breakpoints,omitempty"`
	ExceptionFilters []string          `json:"exceptionFilters,omitempty"`
	StopOnEntry      bool              `json:"stopOnEntry,omitempty"`
	Expressions      []string          `json:"expressions,omitempty"`
	FrameIndex       *FlexInt          `json:"frameIndex,omitempty"`
	FrameName        string            `json:"frameName,omitempty"`
	MaxFrames        FlexInt           `json:"maxFrames,omitempty"`
	MaxVarsPerScope  FlexInt           `json:"maxVarsPerScope,omitempty"`
	GDBPath          string            `json:"gdbPath,omitempty"`
	LLDBPath         string            `json:"lldbPath,omitempty"`
	DelvePath        string            `json:"delvePath,omitempty"`
	PythonPath       string            `json:"pythonPath,omitempty"`
	JSDebugPath      string            `json:"jsDebugPath,omitempty"`
	BashBinaryPath   string            `json:"bashBinaryPath,omitempty"`
	BashAdapterPath  string            `json:"bashAdapterPath,omitempty"`
	NodePath         string            `json:"nodePath,omitempty"`
	NetCoreDbgPath   string            `json:"netcoredbgPath,omitempty"`
	BunDAPPath       string            `json:"bunDapPath,omitempty"`
	BunPath          string            `json:"bunPath,omitempty"`
	JDWPDAPPath      string            `json:"jdwpDapPath,omitempty"`
	JavaPath         string            `json:"javaPath,omitempty"`
}

// ProbeEvaluation records the outcome of one expression evaluated at the probe stop.
type ProbeEvaluation struct {
	Expression string `json:"expression"`
	Result     string `json:"result,omitempty"`
	Type       string `json:"type,omitempty"`
	Error      string `json:"error,omitempty"`
}

// ProbeResult is the bounded snapshot returned by Service.Probe.
type ProbeResult struct {
	AdapterID          string               `json:"adapterId,omitempty"`
	Mode               string               `json:"mode"`
	Reason             string               `json:"reason,omitempty"`
	Terminated         bool                 `json:"terminated,omitempty"`
	Message            string               `json:"message,omitempty"`
	SelectedFrameIndex int                  `json:"selectedFrameIndex,omitempty"`
	Frames             []FrameView          `json:"frames,omitempty"`
	Scopes             []ScopeView          `json:"scopes,omitempty"`
	TruncatedScopes    []string             `json:"truncatedScopes,omitempty"`
	Exception          *ExceptionInfoResult `json:"exception,omitempty"`
	Evaluations        []ProbeEvaluation    `json:"evaluations,omitempty"`
	Output             []string             `json:"output,omitempty"`
}

// FormatText renders ProbeResult concisely for CLI or MCP text responses.
func (r *ProbeResult) FormatText() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Probe (%s", r.Mode)
	if r.AdapterID != "" {
		fmt.Fprintf(&b, ", %s", r.AdapterID)
	}
	b.WriteByte(')')
	if r.Terminated {
		b.WriteString(": terminated")
		if r.Message != "" {
			fmt.Fprintf(&b, " (%s)", r.Message)
		}
	} else if r.Reason != "" {
		fmt.Fprintf(&b, ": stopped (%s)", r.Reason)
	}
	if r.Exception != nil {
		b.WriteString("\n\n")
		b.WriteString(r.Exception.FormatText())
	}
	writeProbeFrames(&b, r.Frames)
	writeProbeScopes(&b, r.Scopes, r.TruncatedScopes)
	writeProbeEvaluations(&b, r.Evaluations)
	writeProbeOutput(&b, r.Output)
	return strings.TrimRight(b.String(), "\n")
}

func writeProbeFrames(b *strings.Builder, frames []FrameView) {
	if len(frames) == 0 {
		return
	}
	b.WriteString("\n\nStack trace:\n")
	for _, f := range frames {
		loc := ""
		if f.File != "" {
			loc = fmt.Sprintf(" (%s:%d)", f.File, f.Line)
		} else if f.Line > 0 {
			loc = fmt.Sprintf(" (line %d)", f.Line)
		}
		fmt.Fprintf(b, "  %s%s\n", f.Name, loc)
	}
	for _, f := range frames {
		if len(f.Snippet) == 0 {
			continue
		}
		header := f.File
		if header == "" && f.SourceReference != 0 {
			header = fmt.Sprintf("[src %d]", f.SourceReference)
		}
		fmt.Fprintf(b, "\nSource (%s:%d):\n", header, f.Line)
		for _, sl := range f.Snippet {
			fmt.Fprintf(b, "  %s\n", sl)
		}
		break
	}
}

func writeProbeScopes(b *strings.Builder, scopes []ScopeView, truncated []string) {
	for _, sc := range scopes {
		fmt.Fprintf(b, "\nScope %s:\n", sc.Name)
		for _, v := range sc.Variables {
			typ := ""
			if v.Type != "" {
				typ = " (" + v.Type + ")"
			}
			fmt.Fprintf(b, "  %s%s = %s\n", v.Name, typ, v.Value)
		}
	}
	if len(truncated) > 0 {
		fmt.Fprintf(b, "\nTruncated scopes: %s\n", strings.Join(truncated, ", "))
	}
}

func writeProbeEvaluations(b *strings.Builder, evals []ProbeEvaluation) {
	if len(evals) == 0 {
		return
	}
	b.WriteString("\nEvaluations:\n")
	for _, ev := range evals {
		if ev.Error != "" {
			fmt.Fprintf(b, "  %s => ERROR: %s\n", ev.Expression, ev.Error)
			continue
		}
		if ev.Type != "" {
			fmt.Fprintf(b, "  %s => %s (%s)\n", ev.Expression, ev.Result, ev.Type)
		} else {
			fmt.Fprintf(b, "  %s => %s\n", ev.Expression, ev.Result)
		}
	}
}

func writeProbeOutput(b *strings.Builder, output []string) {
	if len(output) == 0 {
		return
	}
	b.WriteString("\nOutput:\n")
	for _, line := range output {
		b.WriteString("  " + line)
		if !strings.HasSuffix(line, "\n") {
			b.WriteByte('\n')
		}
	}
}

func (s *Service) startProbeTarget(ctx context.Context, p ProbeParams) (stopRes *StopResult, probeMode string, detach bool, err error) {
	switch {
	case p.CoreFilePath != "":
		stopRes, err = s.Core(ctx, CoreParams{
			Debugger:     p.Debugger,
			CoreFilePath: p.CoreFilePath,
			Path:         p.Path,
			ProcessID:    p.ProcessID,
			FullContext:  false,
			GDBPath:      p.GDBPath,
			LLDBPath:     p.LLDBPath,
			DelvePath:    p.DelvePath,
		})
		return stopRes, "core", false, err

	case p.ProcessID > 0 || strings.TrimSpace(p.Port) != "" || strings.TrimSpace(p.Target) != "":
		stopRes, err = s.Attach(ctx, AttachParams{
			Debugger:         p.Debugger,
			ProcessID:        p.ProcessID,
			Host:             p.Host,
			Port:             p.Port,
			Target:           p.Target,
			Path:             p.Path,
			Breakpoints:      p.Breakpoints,
			ExceptionFilters: p.ExceptionFilters,
			StopOnEntry:      p.StopOnEntry,
			FullContext:      false,
			GDBPath:          p.GDBPath,
			LLDBPath:         p.LLDBPath,
			DelvePath:        p.DelvePath,
			PythonPath:       p.PythonPath,
			JSDebugPath:      p.JSDebugPath,
			NodePath:         p.NodePath,
			NetCoreDbgPath:   p.NetCoreDbgPath,
			BunDAPPath:       p.BunDAPPath,
			BunPath:          p.BunPath,
			JDWPDAPPath:      p.JDWPDAPPath,
			JavaPath:         p.JavaPath,
		})
		return stopRes, "attach", true, err

	default:
		stopRes, err = s.Launch(ctx, LaunchParams{
			Debugger:         p.Debugger,
			Mode:             p.Mode,
			Path:             p.Path,
			Cwd:              p.Cwd,
			Env:              p.Env,
			Args:             p.Args,
			Breakpoints:      p.Breakpoints,
			ExceptionFilters: p.ExceptionFilters,
			StopOnEntry:      p.StopOnEntry,
			FullContext:      false,
			GDBPath:          p.GDBPath,
			LLDBPath:         p.LLDBPath,
			DelvePath:        p.DelvePath,
			PythonPath:       p.PythonPath,
			JSDebugPath:      p.JSDebugPath,
			Port:             p.Port,
			BashBinaryPath:   p.BashBinaryPath,
			BashAdapterPath:  p.BashAdapterPath,
			NodePath:         p.NodePath,
			NetCoreDbgPath:   p.NetCoreDbgPath,
			BunDAPPath:       p.BunDAPPath,
			BunPath:          p.BunPath,
			JDWPDAPPath:      p.JDWPDAPPath,
			JavaPath:         p.JavaPath,
		})
		return stopRes, "launch", false, err
	}
}

func boundProbeScopes(scopes []ScopeView, maxVars int) ([]ScopeView, []string) {
	if len(scopes) == 0 || maxVars <= 0 {
		return scopes, nil
	}
	var truncated []string
	out := make([]ScopeView, len(scopes))
	for i, sc := range scopes {
		out[i] = sc
		if len(sc.Variables) > maxVars {
			out[i].Variables = append([]VariableView(nil), sc.Variables[:maxVars]...)
			truncated = append(truncated, sc.Name)
		}
	}
	return out, truncated
}

func selectProbeFrame(frames []FrameView, idx *FlexInt, name string) (FrameView, int, error) {
	trimmed := strings.TrimSpace(name)
	if len(frames) == 0 {
		if trimmed != "" || idx != nil {
			return FrameView{}, 0, fmt.Errorf("probe frame selection requested but no stack frames are available")
		}
		return FrameView{}, 0, nil
	}
	if trimmed != "" {
		needle := strings.ToLower(trimmed)
		names := make([]string, 0, len(frames))
		for i, f := range frames {
			names = append(names, f.Name)
			if strings.Contains(strings.ToLower(f.Name), needle) {
				return f, i, nil
			}
		}
		return FrameView{}, 0, fmt.Errorf("probe frameName %q not found in frames [%s]", trimmed, strings.Join(names, ", "))
	}
	if idx != nil {
		n := idx.Int()
		if n < 0 || n >= len(frames) {
			return FrameView{}, 0, fmt.Errorf("probe frameIndex %d out of range (0..%d)", n, len(frames)-1)
		}
		return frames[n], n, nil
	}
	return frames[0], 0, nil
}

// Probe runs a one-shot inspection session, captures a bounded snapshot at the
// first stop, and always stops or detaches the session before returning.
func (s *Service) Probe(ctx context.Context, p ProbeParams) (*ProbeResult, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	stopRes, probeMode, detach, err := s.startProbeTarget(ctx, p)
	if err != nil {
		return nil, err
	}
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), probeCleanupTimeout)
		defer stopCancel()
		_, _ = s.Stop(stopCtx, StopParams{
			SessionID: FlexInt(stopRes.SessionID),
			Detach:    detach,
		})
	}()

	res := &ProbeResult{
		AdapterID:  stopRes.AdapterID,
		Mode:       probeMode,
		Reason:     stopRes.Reason,
		Terminated: stopRes.Terminated,
		Message:    stopRes.Message,
		Output:     append([]string(nil), stopRes.Output...),
	}
	if stopRes.Terminated {
		return res, nil
	}

	maxFrames := p.MaxFrames.Int()
	if maxFrames <= 0 {
		maxFrames = defaultProbeMaxFrames
	}
	maxVars := p.MaxVarsPerScope.Int()
	if maxVars <= 0 {
		maxVars = defaultProbeMaxVars
	}

	ctxRes, err := s.Context(ctx, ContextParams{
		SessionID: FlexInt(stopRes.SessionID),
		ThreadID:  FlexInt(stopRes.ThreadID),
		MaxFrames: FlexInt(maxFrames),
	})
	if err != nil {
		return nil, fmt.Errorf("probe context: %w", err)
	}
	selFrame, selIdx, err := selectProbeFrame(ctxRes.Frames, p.FrameIndex, p.FrameName)
	if err != nil {
		return nil, err
	}
	res.SelectedFrameIndex = selIdx
	res.Output = append(res.Output, ctxRes.Output...)

	if selIdx != 0 {
		selVID := FlexInt(selFrame.ID)
		selCtx, serr := s.Context(ctx, ContextParams{
			SessionID: FlexInt(stopRes.SessionID),
			ThreadID:  FlexInt(stopRes.ThreadID),
			FrameID:   &selVID,
			MaxFrames: FlexInt(maxFrames),
		})
		if serr != nil {
			return nil, fmt.Errorf("probe frame context: %w", serr)
		}
		ctxRes = selCtx
		res.Output = append(res.Output, selCtx.Output...)
	}

	res.Frames = ctxRes.Frames
	res.Scopes, res.TruncatedScopes = boundProbeScopes(ctxRes.Scopes, maxVars)

	if strings.EqualFold(stopRes.Reason, "exception") {
		if excRes, eerr := s.ExceptionInfo(ctx, ExceptionInfoParams{
			SessionID: FlexInt(stopRes.SessionID),
			ThreadID:  FlexInt(stopRes.ThreadID),
		}); eerr == nil && excRes != nil {
			res.Exception = excRes
		}
	}

	if len(p.Expressions) > 0 {
		var targetFrameID *FlexInt
		if len(ctxRes.Frames) > 0 {
			fv := FlexInt(selFrame.ID)
			targetFrameID = &fv
		}
		res.Evaluations = make([]ProbeEvaluation, 0, len(p.Expressions))
		for _, expr := range p.Expressions {
			evRes, eerr := s.Evaluate(ctx, EvaluateParams{
				SessionID:  FlexInt(stopRes.SessionID),
				Expression: expr,
				FrameID:    targetFrameID,
			})
			if eerr != nil {
				res.Evaluations = append(res.Evaluations, ProbeEvaluation{
					Expression: expr,
					Error:      eerr.Error(),
				})
				continue
			}
			res.Evaluations = append(res.Evaluations, ProbeEvaluation{
				Expression: expr,
				Result:     evRes.Result,
				Type:       evRes.Type,
			})
		}
	}
	return res, nil
}
