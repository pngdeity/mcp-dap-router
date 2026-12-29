// Command dapctl is a thin, zero-context-tax CLI client driving the shared
// mcp-dap-router Unix-socket daemon.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/pngdeity/mcp-dap-router/internal/shell/daemon"
	"github.com/pngdeity/mcp-dap-router/internal/shell/router"
	"github.com/pngdeity/mcp-dap-router/internal/shell/workflow"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	sub := os.Args[1]
	args := os.Args[2:]
	ctx := context.Background()

	var err error
	switch sub {
	case "daemon":
		err = cmdDaemon(ctx, args)
	case "launch":
		err = cmdLaunch(ctx, args)
	case "attach":
		err = cmdAttach(ctx, args)
	case "core":
		err = cmdCore(ctx, args)
	case "sessions":
		err = cmdSessions(ctx, args)
	case "context":
		err = cmdContext(ctx, args)
	case "step":
		err = cmdStep(ctx, args)
	case "continue":
		err = cmdContinue(ctx, args)
	case "pause":
		err = cmdPause(ctx, args)
	case "eval":
		err = cmdEval(ctx, args)
	case "bp":
		err = cmdBP(ctx, args)
	case "set-var":
		err = cmdSetVar(ctx, args)
	case "info":
		err = cmdInfo(ctx, args)
	case "exception-bp":
		err = cmdExceptionBP(ctx, args)
	case "exception-info":
		err = cmdExceptionInfo(ctx, args)
	case "disassemble":
		err = cmdDisassemble(ctx, args)
	case "stop":
		err = cmdStop(ctx, args)
	case "shutdown":
		err = cmdShutdown(ctx, args)
	case "-h", "--help", "help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n\n", sub)
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "dapctl %s: %v\n", sub, err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage: dapctl <command> [flags]

commands:
  daemon          run foreground Unix-socket daemon
  launch          start a new debug session (auto-spawns daemon unless --no-autospawn)
  attach          attach to a live process (auto-spawns daemon unless --no-autospawn)
  core            open a post-mortem core dump (auto-spawns daemon unless --no-autospawn)
  sessions        list active sessions
  context         inspect frames, scopes, variables, and output
  step            step over, in, or out
  continue        resume execution until next stop
  pause           pause a running session
  eval            evaluate an expression in a virtualized frame
  bp              set line breakpoints in a file
  set-var         update a variable inside a virtualized variablesReference
  info            query threads, breakpoints, sources, modules, or capabilities
  exception-bp    configure exception breakpoint filters (capability-gated)
  exception-info  inspect exception details on a stopped thread (capability-gated)
  disassemble     disassemble instructions around a memory reference (capability-gated)
  stop            terminate or detach a session
  shutdown        stop the daemon`)
}

func daemonSpawnCmd(socketPath string) (*exec.Cmd, error) {
	if self, err := os.Executable(); err == nil {
		sibling := filepath.Join(filepath.Dir(self), "mcp-dap-router")
		if st, serr := os.Stat(sibling); serr == nil && !st.IsDir() {
			// #nosec G204 -- sibling executable co-located with dapctl.
			return exec.CommandContext(context.Background(), sibling, "--daemon", "--socket", socketPath), nil
		}
		if p, lerr := exec.LookPath("mcp-dap-router"); lerr == nil {
			// #nosec G204 -- mcp-dap-router located via PATH.
			return exec.CommandContext(context.Background(), p, "--daemon", "--socket", socketPath), nil
		}
		// #nosec G204 -- re-execs this dapctl binary in daemon mode.
		return exec.CommandContext(context.Background(), self, "daemon", "--socket", socketPath), nil
	}
	p, err := exec.LookPath("mcp-dap-router")
	if err != nil {
		return nil, fmt.Errorf("neither current executable nor mcp-dap-router found: %w", err)
	}
	// #nosec G204 -- mcp-dap-router located via PATH.
	return exec.CommandContext(context.Background(), p, "--daemon", "--socket", socketPath), nil
}

func maybeAutoSpawn(ctx context.Context, socketPath string, noAutoSpawn bool) error {
	if noAutoSpawn {
		return nil
	}
	return daemon.EnsureRunning(ctx, socketPath, daemonSpawnCmd)
}

func printOut(asJSON bool, v any, text string) error {
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}
	fmt.Println(text)
	return nil
}

func parseBreaks(raw string) ([]workflow.BreakpointSpec, error) {
	if raw == "" {
		return nil, nil
	}
	var out []workflow.BreakpointSpec
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		idx := strings.LastIndex(item, ":")
		if idx <= 0 {
			out = append(out, workflow.BreakpointSpec{Function: item})
			continue
		}
		ln, err := strconv.Atoi(item[idx+1:])
		if err != nil || ln <= 0 {
			return nil, fmt.Errorf("invalid breakpoint %q", item)
		}
		out = append(out, workflow.BreakpointSpec{File: item[:idx], Line: workflow.FlexInt(ln)})
	}
	return out, nil
}

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item != "" {
			out = append(out, item)
		}
	}
	return out
}

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ",") }
func (s *stringSliceFlag) Set(val string) error {
	*s = append(*s, val)
	return nil
}

func cmdDaemon(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	svc := workflow.New(router.New(), nil)
	srv := daemon.New(svc, *sock)
	if err := srv.Listen(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "dapctl daemon listening at %s\n", srv.SocketPath())
	return srv.Serve(sigCtx)
}

func cmdLaunch(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("launch", flag.ContinueOnError)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	debugger := fs.String("debugger", "gdb", "debugger: gdb, delve, bash, or dotnet")
	mode := fs.String("mode", "binary", "launch mode: binary or source")
	path := fs.String("path", "", "program path (.dll for dotnet)")
	progArgs := fs.String("args", "", "comma-separated program arguments")
	var repeatArgs stringSliceFlag
	fs.Var(&repeatArgs, "arg", "program argument (repeatable; preserves commas)")
	breaks := fs.String("break", "", "comma-separated file:line or function breakpoints")
	stopEntry := fs.Bool("stop-on-entry", false, "stop at program entry")
	full := fs.Bool("full", false, "return full context on stop")
	gdbPath := fs.String("gdb", "", "path to gdb executable")
	delvePath := fs.String("delve", "", "path to dlv executable")
	port := fs.String("port", "", "loopback port for delve DAP")
	bashBinary := fs.String("bash-binary", "", "path to shell-debug-adapter executable")
	bashAdapter := fs.String("bash-adapter", "", "path to vscode-bash-debug out/bashDebug.js")
	netcoredbg := fs.String("netcoredbg", "", "path to netcoredbg executable")
	noAutoSpawn := fs.Bool("no-autospawn", false, "do not auto-start daemon if socket is unreachable")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := maybeAutoSpawn(ctx, *sock, *noAutoSpawn); err != nil {
		return err
	}
	bps, err := parseBreaks(*breaks)
	if err != nil {
		return err
	}
	launchArgs := splitCSV(*progArgs)
	if len(repeatArgs) > 0 {
		launchArgs = append([]string(nil), repeatArgs...)
	}
	var res workflow.StopResult
	err = daemon.Call(ctx, *sock, "launch", workflow.LaunchParams{
		Debugger:        *debugger,
		Mode:            *mode,
		Path:            *path,
		Args:            launchArgs,
		Breakpoints:     bps,
		StopOnEntry:     *stopEntry,
		FullContext:     *full,
		GDBPath:         *gdbPath,
		DelvePath:       *delvePath,
		Port:            *port,
		BashBinaryPath:  *bashBinary,
		BashAdapterPath: *bashAdapter,
		NetCoreDbgPath:  *netcoredbg,
	}, &res)
	if err != nil {
		return err
	}
	return printOut(*asJSON, res, res.FormatText())
}

func cmdAttach(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("attach", flag.ContinueOnError)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	debugger := fs.String("debugger", "gdb", "debugger: gdb, delve, or dotnet")
	pid := fs.Int("pid", 0, "process ID")
	path := fs.String("path", "", "optional executable path")
	full := fs.Bool("full", false, "return full context on stop")
	netcoredbg := fs.String("netcoredbg", "", "path to netcoredbg executable")
	noAutoSpawn := fs.Bool("no-autospawn", false, "do not auto-start daemon if socket is unreachable")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := maybeAutoSpawn(ctx, *sock, *noAutoSpawn); err != nil {
		return err
	}
	var res workflow.StopResult
	err := daemon.Call(ctx, *sock, "attach", workflow.AttachParams{
		Debugger:       *debugger,
		ProcessID:      workflow.FlexInt(*pid),
		Path:           *path,
		FullContext:    *full,
		NetCoreDbgPath: *netcoredbg,
	}, &res)
	if err != nil {
		return err
	}
	return printOut(*asJSON, res, res.FormatText())
}

func cmdCore(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("core", flag.ContinueOnError)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	debugger := fs.String("debugger", "gdb", "debugger: gdb or delve")
	coreFile := fs.String("core", "", "core dump file path")
	path := fs.String("path", "", "optional executable path")
	full := fs.Bool("full", false, "return full context on stop")
	noAutoSpawn := fs.Bool("no-autospawn", false, "do not auto-start daemon if socket is unreachable")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := maybeAutoSpawn(ctx, *sock, *noAutoSpawn); err != nil {
		return err
	}
	var res workflow.StopResult
	err := daemon.Call(ctx, *sock, "core", workflow.CoreParams{
		Debugger:     *debugger,
		CoreFilePath: *coreFile,
		Path:         *path,
		FullContext:  *full,
	}, &res)
	if err != nil {
		return err
	}
	return printOut(*asJSON, res, res.FormatText())
}

func cmdSessions(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("sessions", flag.ContinueOnError)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var sessions []router.SessionInfo
	if err := daemon.Call(ctx, *sock, "sessions", nil, &sessions); err != nil {
		return err
	}
	if *asJSON {
		return printOut(true, sessions, "")
	}
	if len(sessions) == 0 {
		fmt.Println("No active sessions.")
		return nil
	}
	for _, s := range sessions {
		fmt.Printf("session %d (epoch %d, %s): phase=%s stopped=%t orphans=%d\n",
			s.ServerID, s.Epoch, s.AdapterID, s.Phase, s.Stopped, s.OrphanDrops)
	}
	return nil
}

func cmdContext(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("context", flag.ContinueOnError)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	thread := fs.Int64("thread", 0, "virtual thread ID")
	frame := fs.Int64("frame", 0, "virtual frame ID")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	p := workflow.ContextParams{
		SessionID: workflow.FlexInt(*session),
		ThreadID:  workflow.FlexInt(*thread),
	}
	if *frame > 0 {
		fv := workflow.FlexInt(*frame)
		p.FrameID = &fv
	}
	var res workflow.ContextResult
	if err := daemon.Call(ctx, *sock, "context", p, &res); err != nil {
		return err
	}
	return printOut(*asJSON, res, res.FormatText())
}

func cmdStep(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("step", flag.ContinueOnError)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	mode := fs.String("mode", "over", "step mode: over, in, or out")
	full := fs.Bool("full", false, "return full context on stop")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var res workflow.StopResult
	if err := daemon.Call(ctx, *sock, "step", workflow.StepParams{
		SessionID:   workflow.FlexInt(*session),
		Mode:        *mode,
		FullContext: *full,
	}, &res); err != nil {
		return err
	}
	return printOut(*asJSON, res, res.FormatText())
}

func cmdContinue(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("continue", flag.ContinueOnError)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	full := fs.Bool("full", false, "return full context on stop")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var res workflow.StopResult
	if err := daemon.Call(ctx, *sock, "continue", workflow.ContinueParams{
		SessionID:   workflow.FlexInt(*session),
		FullContext: *full,
	}, &res); err != nil {
		return err
	}
	return printOut(*asJSON, res, res.FormatText())
}

func cmdPause(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("pause", flag.ContinueOnError)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	thread := fs.Int64("thread", 0, "virtual thread ID")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var res map[string]string
	if err := daemon.Call(ctx, *sock, "pause", workflow.PauseParams{
		SessionID: workflow.FlexInt(*session),
		ThreadID:  workflow.FlexInt(*thread),
	}, &res); err != nil {
		return err
	}
	return printOut(*asJSON, res, res["message"])
}

func cmdEval(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("eval", flag.ContinueOnError)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	expr := fs.String("expr", "", "expression to evaluate")
	frame := fs.Int64("frame", 0, "virtual frame ID")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	p := workflow.EvaluateParams{
		SessionID:  workflow.FlexInt(*session),
		Expression: *expr,
	}
	if *frame > 0 {
		fv := workflow.FlexInt(*frame)
		p.FrameID = &fv
	}
	var res workflow.EvaluateResult
	if err := daemon.Call(ctx, *sock, "evaluate", p, &res); err != nil {
		return err
	}
	return printOut(*asJSON, res, res.FormatText())
}

func cmdBP(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("bp", flag.ContinueOnError)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	file := fs.String("file", "", "source file path")
	linesRaw := fs.String("lines", "", "comma-separated line numbers")
	funcsRaw := fs.String("functions", "", "comma-separated function names")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var lines []int
	for _, s := range strings.Split(*linesRaw, ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			return fmt.Errorf("invalid line %q", s)
		}
		lines = append(lines, n)
	}
	var res workflow.BreakpointsResult
	if err := daemon.Call(ctx, *sock, "breakpoint", workflow.BreakpointParams{
		SessionID: workflow.FlexInt(*session),
		File:      *file,
		Lines:     lines,
		Functions: splitCSV(*funcsRaw),
	}, &res); err != nil {
		return err
	}
	return printOut(*asJSON, res, res.FormatText())
}

func cmdSetVar(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("set-var", flag.ContinueOnError)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	ref := fs.Int64("ref", 0, "virtual variablesReference")
	name := fs.String("name", "", "variable name")
	val := fs.String("value", "", "new value expression")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var res workflow.SetVariableResult
	if err := daemon.Call(ctx, *sock, "set_variable", workflow.SetVariableParams{
		SessionID:          workflow.FlexInt(*session),
		VariablesReference: workflow.FlexInt(*ref),
		Name:               *name,
		Value:              *val,
	}, &res); err != nil {
		return err
	}
	return printOut(*asJSON, res, res.FormatText())
}

func cmdInfo(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("info", flag.ContinueOnError)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	kind := fs.String("type", "threads", "info type: threads, breakpoints, sources, modules, or capabilities")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var res map[string]string
	if err := daemon.Call(ctx, *sock, "info", workflow.InfoParams{
		SessionID: workflow.FlexInt(*session),
		Type:      *kind,
	}, &res); err != nil {
		return err
	}
	return printOut(*asJSON, res, res["message"])
}

func cmdExceptionBP(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("exception-bp", flag.ContinueOnError)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	filters := fs.String("filters", "", "comma-separated exception breakpoint filter IDs")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var res workflow.BreakpointsResult
	if err := daemon.Call(ctx, *sock, "exception_breakpoints", workflow.ExceptionBreakpointParams{
		SessionID: workflow.FlexInt(*session),
		Filters:   splitCSV(*filters),
	}, &res); err != nil {
		return err
	}
	return printOut(*asJSON, res, res.FormatText())
}

func cmdExceptionInfo(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("exception-info", flag.ContinueOnError)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	thread := fs.Int64("thread", 0, "virtual thread ID")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var res workflow.ExceptionInfoResult
	if err := daemon.Call(ctx, *sock, "exception_info", workflow.ExceptionInfoParams{
		SessionID: workflow.FlexInt(*session),
		ThreadID:  workflow.FlexInt(*thread),
	}, &res); err != nil {
		return err
	}
	return printOut(*asJSON, res, res.FormatText())
}

func cmdDisassemble(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("disassemble", flag.ContinueOnError)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	memRef := fs.String("memory-ref", "", "memoryReference (address or symbol expression)")
	offset := fs.Int64("offset", 0, "byte offset")
	instrOffset := fs.Int64("instruction-offset", 0, "instruction offset")
	count := fs.Int("count", 32, "number of instructions")
	resolveSymbols := fs.Bool("resolve-symbols", true, "resolve symbol names")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var res workflow.DisassembleResult
	if err := daemon.Call(ctx, *sock, "disassemble", workflow.DisassembleParams{
		SessionID:         workflow.FlexInt(*session),
		MemoryReference:   *memRef,
		Offset:            workflow.FlexInt(*offset),
		InstructionOffset: workflow.FlexInt(*instrOffset),
		InstructionCount:  workflow.FlexInt(*count),
		ResolveSymbols:    *resolveSymbols,
	}, &res); err != nil {
		return err
	}
	return printOut(*asJSON, res, res.FormatText())
}

func cmdStop(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("stop", flag.ContinueOnError)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	detach := fs.Bool("detach", false, "detach without terminating")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var res map[string]string
	if err := daemon.Call(ctx, *sock, "stop", workflow.StopParams{
		SessionID: workflow.FlexInt(*session),
		Detach:    *detach,
	}, &res); err != nil {
		return err
	}
	return printOut(*asJSON, res, res["message"])
}

func cmdShutdown(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("shutdown", flag.ContinueOnError)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return daemon.Call(ctx, *sock, "shutdown", nil, nil)
}
