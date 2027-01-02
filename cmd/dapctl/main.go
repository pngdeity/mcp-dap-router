//go:build unix

// Command dapctl is a CLI client for one-shot debug snapshots (`probe`) and
// interactive sessions over the shared mcp-dap-router Unix-socket daemon.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/pngdeity/mcp-dap-router/internal/shell/daemon"
	"github.com/pngdeity/mcp-dap-router/internal/shell/router"
	"github.com/pngdeity/mcp-dap-router/internal/shell/workflow"
	"github.com/pngdeity/mcp-dap-router/internal/version"
)

const defaultClientTimeout = 60 * time.Second

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout, os.Stderr); err != nil {
		if errors.Is(err, errUsage) {
			os.Exit(2)
		}
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
}

var errUsage = fmt.Errorf("usage")

func run(ctx context.Context, argv []string, stdout, stderr io.Writer) error {
	if len(argv) < 1 {
		usage(stderr)
		return errUsage
	}
	sub := argv[0]
	args := argv[1:]
	if sub == "-h" || sub == "--help" || sub == "help" {
		usage(stderr)
		return nil
	}
	if sub == "--version" || sub == "-version" || sub == "-v" {
		_, err := fmt.Fprintf(stdout, "dapctl %s\n", version.Info())
		return err
	}

	dispatch := map[string]func(context.Context, []string, io.Writer, io.Writer) error{
		"daemon":         cmdDaemon,
		"adapters":       cmdAdapters,
		"version":        cmdVersion,
		"probe":          cmdProbe,
		"launch":         cmdLaunch,
		"attach":         cmdAttach,
		"core":           cmdCore,
		"sessions":       cmdSessions,
		"context":        cmdContext,
		"vars":           cmdVars,
		"step":           cmdStep,
		"continue":       cmdContinue,
		"pause":          cmdPause,
		"eval":           cmdEval,
		"bp":             cmdBP,
		"set-var":        cmdSetVar,
		"info":           cmdInfo,
		"source":         cmdSource,
		"exception-bp":   cmdExceptionBP,
		"exception-info": cmdExceptionInfo,
		"disassemble":    cmdDisassemble,
		"data-bp-info":   cmdDataBPInfo,
		"data-bp":        cmdDataBP,
		"read-memory":    cmdReadMemory,
		"restart":        cmdRestart,
		"stop":           cmdStop,
		"shutdown":       cmdShutdown,
	}
	fn, ok := dispatch[sub]
	if !ok {
		_, _ = fmt.Fprintf(stderr, "unknown subcommand %q\n\n", sub)
		usage(stderr)
		return errUsage
	}
	if err := fn(ctx, args, stdout, stderr); err != nil {
		return fmt.Errorf("dapctl %s: %w", sub, err)
	}
	return nil
}

func usage(w io.Writer) {
	_, _ = fmt.Fprintln(w, `usage: dapctl <command> [flags]

commands:
  probe           one-shot snapshot (launch/attach/core, break, capture, exit cleanly)
  daemon          run foreground Unix-socket daemon
  adapters        check which local debug adapters are installed and ready
  version         print version information
  launch          start a new debug session (auto-spawns daemon unless --no-autospawn)
  attach          attach to a live process (auto-spawns daemon unless --no-autospawn)
  core            open a post-mortem core dump (auto-spawns daemon unless --no-autospawn)
  sessions        list active sessions
  context         inspect frames, source snippets, scopes, variables, and output
  vars            expand child variables for a virtualized variablesReference
  step            step over, in, or out
  continue        resume execution until next stop
  pause           pause a running session
  eval            evaluate an expression in a virtualized frame
  bp              set line or function breakpoints (pass --functions "" to clear)
  set-var         update a variable inside a virtualized variablesReference
  info            query threads, breakpoints, sources, modules, or capabilities
  source          fetch source contents for a virtualized sourceReference or path
  exception-bp    configure exception breakpoint filters (capability-gated)
  exception-info  inspect exception details on a stopped thread (capability-gated)
  disassemble     disassemble instructions around a memory reference (capability-gated)
  data-bp-info    query watchpoint / data breakpoint support (capability-gated)
  data-bp         set or clear data breakpoints / watchpoints (capability-gated)
  read-memory     read debuggee memory and print hex+ASCII dump (capability-gated)
  restart         restart a launched session in place, bumping its epoch
  stop            terminate or detach a session
  shutdown        stop the daemon`)
}

func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

func withClientTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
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

func printOut(w io.Writer, asJSON bool, v any, text string) error {
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}
	_, err := fmt.Fprintln(w, text)
	return err
}

func callerCwd() string {
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return cwd
}

func resolveClientPath(cwd, p string) string {
	if p == "" || filepath.IsAbs(p) || cwd == "" {
		return p
	}
	return filepath.Join(cwd, p)
}

func parseBreaks(cwd, raw string) ([]workflow.BreakpointSpec, error) {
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
		out = append(out, workflow.BreakpointSpec{
			File: resolveClientPath(cwd, item[:idx]),
			Line: workflow.FlexInt(ln),
		})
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

func flagWasSet(fs *flag.FlagSet, name string) bool {
	set := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			set = true
		}
	})
	return set
}

func cmdDaemon(ctx context.Context, args []string, _, stderr io.Writer) error {
	fs := newFlagSet("daemon", stderr)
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
	_, _ = fmt.Fprintf(stderr, "dapctl daemon listening at %s\n", srv.SocketPath())
	return srv.Serve(sigCtx)
}

func cmdAdapters(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("adapters", stderr)
	timeout := fs.Duration("timeout", 15*time.Second, "adapter probe timeout")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := withClientTimeout(ctx, *timeout)
	defer cancel()
	res := workflow.ProbeAdapters(ctx)
	return printOut(stdout, *asJSON, res, res.FormatText())
}

func cmdVersion(_ context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("version", stderr)
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	d := version.Get()
	return printOut(stdout, *asJSON, d, "dapctl "+version.Info())
}

func parseEnvFlags(entries []string) (map[string]string, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(entries))
	for _, item := range entries {
		idx := strings.IndexByte(item, '=')
		if idx <= 0 {
			return nil, fmt.Errorf("invalid --env %q (expected KEY=VALUE)", item)
		}
		out[item[:idx]] = item[idx+1:]
	}
	return out, nil
}

func parseProbeFlags(args []string, stderr io.Writer) (params workflow.ProbeParams, sock string, useDaemon, noAutoSpawn, asJSON bool, timeout time.Duration, err error) {
	fs := newFlagSet("probe", stderr)
	sockFlag := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path (runs in-process when omitted)")
	debugger := fs.String("debugger", "gdb", "debugger: gdb, lldb, delve, python, node, bun, bash, or dotnet")
	mode := fs.String("mode", "binary", "launch mode: binary, source, module, or test")
	path := fs.String("path", "", "program path (.dll for dotnet)")
	coreFile := fs.String("core", "", "core dump file path")
	cwdFlag := fs.String("cwd", "", "working directory for target (defaults to caller cwd)")
	var envFlags stringSliceFlag
	fs.Var(&envFlags, "env", "environment variable override KEY=VALUE (repeatable)")
	progArgs := fs.String("args", "", "comma-separated program arguments")
	var repeatArgs stringSliceFlag
	fs.Var(&repeatArgs, "arg", "program argument (repeatable; preserves commas)")
	pid := fs.Int("pid", 0, "process ID for attach mode")
	host := fs.String("host", "", "remote debug server host")
	port := fs.String("port", "", "remote debug server port")
	target := fs.String("target", "", "remote debug target (e.g. host:port)")
	breaks := fs.String("break", "", "comma-separated file:line or function breakpoints")
	condition := fs.String("condition", "", "optional condition applied to --break specs")
	hitCondition := fs.String("hit-condition", "", "optional hit condition applied to --break specs")
	var excFilters stringSliceFlag
	fs.Var(&excFilters, "exception-filter", "exception breakpoint filter (repeatable)")
	stopEntry := fs.Bool("stop-on-entry", false, "stop at program entry")
	var exprs stringSliceFlag
	fs.Var(&exprs, "expr", "expression to evaluate at stop (repeatable)")
	frameIndex := fs.Int("frame-index", 0, "0-based stack frame index to inspect and evaluate in")
	frameName := fs.String("frame-name", "", "substring matching stack frame function name to inspect and evaluate in")
	maxFrames := fs.Int("max-frames", 10, "maximum stack frames to capture")
	maxVars := fs.Int("max-vars", 50, "maximum variables per scope to capture")
	gdbPath := fs.String("gdb", "", "path to gdb executable")
	lldbPath := fs.String("lldb", "", "path to lldb-dap executable")
	delvePath := fs.String("delve", "", "path to dlv executable")
	pythonPath := fs.String("python", "", "path to python interpreter with debugpy")
	jsDebugPath := fs.String("js-debug", "", "path to vscode-js-debug dapDebugServer.js")
	nodePath := fs.String("node", "", "path to node executable")
	bashBinary := fs.String("bash-binary", "", "path to shell-debug-adapter executable")
	bashAdapter := fs.String("bash-adapter", "", "path to vscode-bash-debug out/bashDebug.js")
	netcoredbg := fs.String("netcoredbg", "", "path to netcoredbg executable")
	bunDAP := fs.String("bun-dap", "", "path to bun-dap executable")
	bunPath := fs.String("bun", "", "path to bun executable")
	jdwpDAP := fs.String("jdwp-dap", "", "path to jdwp-dap executable")
	javaPath := fs.String("java", "", "path to java executable")
	timeoutFlag := fs.Duration("timeout", defaultClientTimeout, "probe timeout")
	noAutoSpawnFlag := fs.Bool("no-autospawn", false, "do not auto-start daemon when --socket is set")
	asJSONFlag := fs.Bool("json", false, "output JSON")

	if err = fs.Parse(args); err != nil {
		return params, "", false, false, false, 0, err
	}
	envMap, err := parseEnvFlags(envFlags)
	if err != nil {
		return params, "", false, false, false, 0, err
	}
	cwd := *cwdFlag
	if cwd == "" {
		cwd = callerCwd()
	} else if !filepath.IsAbs(cwd) {
		cwd = resolveClientPath(callerCwd(), cwd)
	}
	bps, err := parseBreaks(cwd, *breaks)
	if err != nil {
		return params, "", false, false, false, 0, err
	}
	if *condition != "" || *hitCondition != "" {
		for i := range bps {
			if *condition != "" {
				bps[i].Condition = *condition
			}
			if *hitCondition != "" {
				bps[i].HitCondition = *hitCondition
			}
		}
	}
	launchArgs := splitCSV(*progArgs)
	if len(repeatArgs) > 0 {
		launchArgs = append([]string(nil), repeatArgs...)
	}

	params = workflow.ProbeParams{
		Debugger:         *debugger,
		Mode:             *mode,
		Path:             resolveClientPath(cwd, *path),
		CoreFilePath:     resolveClientPath(cwd, *coreFile),
		Cwd:              cwd,
		Env:              envMap,
		Args:             launchArgs,
		ProcessID:        workflow.FlexInt(*pid),
		Host:             *host,
		Port:             *port,
		Target:           *target,
		Breakpoints:      bps,
		ExceptionFilters: append([]string(nil), excFilters...),
		StopOnEntry:      *stopEntry,
		Expressions:      append([]string(nil), exprs...),
		FrameName:        *frameName,
		MaxFrames:        workflow.FlexInt(*maxFrames),
		MaxVarsPerScope:  workflow.FlexInt(*maxVars),
		GDBPath:          *gdbPath,
		LLDBPath:         *lldbPath,
		DelvePath:        *delvePath,
		PythonPath:       *pythonPath,
		JSDebugPath:      *jsDebugPath,
		NodePath:         *nodePath,
		BashBinaryPath:   *bashBinary,
		BashAdapterPath:  *bashAdapter,
		NetCoreDbgPath:   *netcoredbg,
		BunDAPPath:       *bunDAP,
		BunPath:          *bunPath,
		JDWPDAPPath:      *jdwpDAP,
		JavaPath:         *javaPath,
	}
	if flagWasSet(fs, "frame-index") {
		fi := workflow.FlexInt(*frameIndex)
		params.FrameIndex = &fi
	}
	return params, *sockFlag, flagWasSet(fs, "socket"), *noAutoSpawnFlag, *asJSONFlag, *timeoutFlag, nil
}

func cmdProbe(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	params, sock, useDaemon, noAutoSpawn, asJSON, timeout, err := parseProbeFlags(args, stderr)
	if err != nil {
		return err
	}
	ctx, cancel := withClientTimeout(ctx, timeout)
	defer cancel()

	var res *workflow.ProbeResult
	if useDaemon {
		if err := maybeAutoSpawn(ctx, sock, noAutoSpawn); err != nil {
			return err
		}
		var out workflow.ProbeResult
		if err := daemon.Call(ctx, sock, "probe", params, &out); err != nil {
			return err
		}
		res = &out
	} else {
		r := router.New()
		defer r.CloseAll(context.Background())
		svc := workflow.New(r, nil)
		res, err = svc.Probe(ctx, params)
		if err != nil {
			return err
		}
	}
	return printOut(stdout, asJSON, res, res.FormatText())
}

func cmdLaunch(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("launch", stderr)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	debugger := fs.String("debugger", "gdb", "debugger: gdb, lldb, delve, python, node, bun, bash, or dotnet")
	mode := fs.String("mode", "binary", "launch mode: binary, source, module, or test")
	path := fs.String("path", "", "program path (.dll for dotnet)")
	cwdFlag := fs.String("cwd", "", "working directory for target (defaults to caller cwd)")
	var envFlags stringSliceFlag
	fs.Var(&envFlags, "env", "environment variable override KEY=VALUE (repeatable)")
	progArgs := fs.String("args", "", "comma-separated program arguments")
	var repeatArgs stringSliceFlag
	fs.Var(&repeatArgs, "arg", "program argument (repeatable; preserves commas)")
	breaks := fs.String("break", "", "comma-separated file:line or function breakpoints")
	stopEntry := fs.Bool("stop-on-entry", false, "stop at program entry")
	full := fs.Bool("full", false, "return full context on stop")
	gdbPath := fs.String("gdb", "", "path to gdb executable")
	lldbPath := fs.String("lldb", "", "path to lldb-dap executable")
	delvePath := fs.String("delve", "", "path to dlv executable")
	pythonPath := fs.String("python", "", "path to python interpreter with debugpy")
	jsDebugPath := fs.String("js-debug", "", "path to vscode-js-debug dapDebugServer.js")
	nodePath := fs.String("node", "", "path to node executable")
	port := fs.String("port", "", "loopback port for delve DAP")
	bashBinary := fs.String("bash-binary", "", "path to shell-debug-adapter executable")
	bashAdapter := fs.String("bash-adapter", "", "path to vscode-bash-debug out/bashDebug.js")
	netcoredbg := fs.String("netcoredbg", "", "path to netcoredbg executable")
	bunDAP := fs.String("bun-dap", "", "path to bun-dap executable")
	bunPath := fs.String("bun", "", "path to bun executable")
	jdwpDAP := fs.String("jdwp-dap", "", "path to jdwp-dap executable")
	javaPath := fs.String("java", "", "path to java executable")
	timeout := fs.Duration("timeout", defaultClientTimeout, "client RPC timeout")
	noAutoSpawn := fs.Bool("no-autospawn", false, "do not auto-start daemon if socket is unreachable")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	envMap, err := parseEnvFlags(envFlags)
	if err != nil {
		return err
	}
	ctx, cancel := withClientTimeout(ctx, *timeout)
	defer cancel()
	if err := maybeAutoSpawn(ctx, *sock, *noAutoSpawn); err != nil {
		return err
	}
	cwd := *cwdFlag
	if cwd == "" {
		cwd = callerCwd()
	} else if !filepath.IsAbs(cwd) {
		cwd = resolveClientPath(callerCwd(), cwd)
	}
	bps, err := parseBreaks(cwd, *breaks)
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
		Path:            resolveClientPath(cwd, *path),
		Cwd:             cwd,
		Env:             envMap,
		Args:            launchArgs,
		Breakpoints:     bps,
		StopOnEntry:     *stopEntry,
		FullContext:     *full,
		GDBPath:         *gdbPath,
		LLDBPath:        *lldbPath,
		DelvePath:       *delvePath,
		PythonPath:      *pythonPath,
		JSDebugPath:     *jsDebugPath,
		NodePath:        *nodePath,
		Port:            *port,
		BashBinaryPath:  *bashBinary,
		BashAdapterPath: *bashAdapter,
		NetCoreDbgPath:  *netcoredbg,
		BunDAPPath:      *bunDAP,
		BunPath:         *bunPath,
		JDWPDAPPath:     *jdwpDAP,
		JavaPath:        *javaPath,
	}, &res)
	if err != nil {
		return err
	}
	return printOut(stdout, *asJSON, res, res.FormatText())
}

func cmdAttach(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("attach", stderr)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	debugger := fs.String("debugger", "gdb", "debugger: gdb, lldb, delve, python, node, bun, dotnet, or java")
	pid := fs.Int("pid", 0, "process ID")
	host := fs.String("host", "", "remote debug server host")
	port := fs.String("port", "", "remote debug server port")
	target := fs.String("target", "", "remote debug target (e.g. host:port)")
	path := fs.String("path", "", "optional executable path")
	stopEntry := fs.Bool("stop-on-entry", false, "stop immediately after attach")
	full := fs.Bool("full", false, "return full context on stop")
	gdbPath := fs.String("gdb", "", "path to gdb executable")
	lldbPath := fs.String("lldb", "", "path to lldb-dap executable")
	delvePath := fs.String("delve", "", "path to dlv executable")
	pythonPath := fs.String("python", "", "path to python interpreter with debugpy")
	jsDebugPath := fs.String("js-debug", "", "path to vscode-js-debug dapDebugServer.js")
	nodePath := fs.String("node", "", "path to node executable")
	netcoredbg := fs.String("netcoredbg", "", "path to netcoredbg executable")
	bunDAP := fs.String("bun-dap", "", "path to bun-dap executable")
	bunPath := fs.String("bun", "", "path to bun executable")
	jdwpDAP := fs.String("jdwp-dap", "", "path to jdwp-dap executable")
	javaPath := fs.String("java", "", "path to java executable")
	timeout := fs.Duration("timeout", defaultClientTimeout, "client RPC timeout")
	noAutoSpawn := fs.Bool("no-autospawn", false, "do not auto-start daemon if socket is unreachable")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := withClientTimeout(ctx, *timeout)
	defer cancel()
	if err := maybeAutoSpawn(ctx, *sock, *noAutoSpawn); err != nil {
		return err
	}
	cwd := callerCwd()
	var res workflow.StopResult
	err := daemon.Call(ctx, *sock, "attach", workflow.AttachParams{
		Debugger:       *debugger,
		ProcessID:      workflow.FlexInt(*pid),
		Host:           *host,
		Port:           *port,
		Target:         *target,
		Path:           resolveClientPath(cwd, *path),
		StopOnEntry:    *stopEntry,
		FullContext:    *full,
		GDBPath:        *gdbPath,
		LLDBPath:       *lldbPath,
		DelvePath:      *delvePath,
		PythonPath:     *pythonPath,
		JSDebugPath:    *jsDebugPath,
		NodePath:       *nodePath,
		NetCoreDbgPath: *netcoredbg,
		BunDAPPath:     *bunDAP,
		BunPath:        *bunPath,
		JDWPDAPPath:    *jdwpDAP,
		JavaPath:       *javaPath,
	}, &res)
	if err != nil {
		return err
	}
	return printOut(stdout, *asJSON, res, res.FormatText())
}

func cmdCore(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("core", stderr)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	debugger := fs.String("debugger", "gdb", "debugger: gdb, lldb, or delve")
	coreFile := fs.String("core", "", "core dump file path")
	path := fs.String("path", "", "optional executable path")
	lldbPath := fs.String("lldb", "", "path to lldb-dap executable")
	full := fs.Bool("full", false, "return full context on stop")
	timeout := fs.Duration("timeout", defaultClientTimeout, "client RPC timeout")
	noAutoSpawn := fs.Bool("no-autospawn", false, "do not auto-start daemon if socket is unreachable")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := withClientTimeout(ctx, *timeout)
	defer cancel()
	if err := maybeAutoSpawn(ctx, *sock, *noAutoSpawn); err != nil {
		return err
	}
	cwd := callerCwd()
	var res workflow.StopResult
	err := daemon.Call(ctx, *sock, "core", workflow.CoreParams{
		Debugger:     *debugger,
		CoreFilePath: resolveClientPath(cwd, *coreFile),
		Path:         resolveClientPath(cwd, *path),
		LLDBPath:     *lldbPath,
		FullContext:  *full,
	}, &res)
	if err != nil {
		return err
	}
	return printOut(stdout, *asJSON, res, res.FormatText())
}

func cmdSessions(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("sessions", stderr)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	timeout := fs.Duration("timeout", defaultClientTimeout, "client RPC timeout")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := withClientTimeout(ctx, *timeout)
	defer cancel()
	var sessions []router.SessionInfo
	if err := daemon.Call(ctx, *sock, "sessions", nil, &sessions); err != nil {
		return err
	}
	if *asJSON {
		return printOut(stdout, true, sessions, "")
	}
	if len(sessions) == 0 {
		_, err := fmt.Fprintln(stdout, "No active sessions.")
		return err
	}
	for _, s := range sessions {
		parentNote := ""
		if s.ParentID != 0 {
			parentNote = fmt.Sprintf(" parent=%d", s.ParentID)
		}
		if _, err := fmt.Fprintf(stdout, "session %d (epoch %d, %s)%s: phase=%s stopped=%t orphans=%d\n",
			s.ServerID, s.Epoch, s.AdapterID, parentNote, s.Phase, s.Stopped, s.OrphanDrops); err != nil {
			return err
		}
	}
	return nil
}

func cmdContext(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("context", stderr)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	thread := fs.Int64("thread", 0, "virtual thread ID")
	frame := fs.Int64("frame", 0, "virtual frame ID")
	timeout := fs.Duration("timeout", defaultClientTimeout, "client RPC timeout")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := withClientTimeout(ctx, *timeout)
	defer cancel()
	p := workflow.ContextParams{
		SessionID: workflow.FlexInt(*session),
		ThreadID:  workflow.FlexInt(*thread),
	}
	if flagWasSet(fs, "frame") {
		fv := workflow.FlexInt(*frame)
		p.FrameID = &fv
	}
	var res workflow.ContextResult
	if err := daemon.Call(ctx, *sock, "context", p, &res); err != nil {
		return err
	}
	return printOut(stdout, *asJSON, res, res.FormatText())
}

func cmdVars(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("vars", stderr)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	ref := fs.Int64("ref", 0, "virtual variablesReference")
	filter := fs.String("filter", "", "optional filter: indexed or named")
	start := fs.Int64("start", 0, "start index for paging")
	count := fs.Int64("count", 0, "max child variables to fetch")
	timeout := fs.Duration("timeout", defaultClientTimeout, "client RPC timeout")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := withClientTimeout(ctx, *timeout)
	defer cancel()
	var res workflow.VariablesResult
	if err := daemon.Call(ctx, *sock, "variables", workflow.VariablesParams{
		SessionID:          workflow.FlexInt(*session),
		VariablesReference: workflow.FlexInt(*ref),
		Filter:             *filter,
		Start:              workflow.FlexInt(*start),
		Count:              workflow.FlexInt(*count),
	}, &res); err != nil {
		return err
	}
	return printOut(stdout, *asJSON, res, res.FormatText())
}

func cmdStep(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("step", stderr)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	mode := fs.String("mode", "over", "step mode: over, in, or out")
	full := fs.Bool("full", false, "return full context on stop")
	timeout := fs.Duration("timeout", defaultClientTimeout, "client RPC timeout")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := withClientTimeout(ctx, *timeout)
	defer cancel()
	var res workflow.StopResult
	if err := daemon.Call(ctx, *sock, "step", workflow.StepParams{
		SessionID:   workflow.FlexInt(*session),
		Mode:        *mode,
		FullContext: *full,
	}, &res); err != nil {
		return err
	}
	return printOut(stdout, *asJSON, res, res.FormatText())
}

func cmdContinue(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("continue", stderr)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	full := fs.Bool("full", false, "return full context on stop")
	timeout := fs.Duration("timeout", defaultClientTimeout, "client RPC timeout")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := withClientTimeout(ctx, *timeout)
	defer cancel()
	var res workflow.StopResult
	if err := daemon.Call(ctx, *sock, "continue", workflow.ContinueParams{
		SessionID:   workflow.FlexInt(*session),
		FullContext: *full,
	}, &res); err != nil {
		return err
	}
	return printOut(stdout, *asJSON, res, res.FormatText())
}

func cmdPause(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("pause", stderr)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	thread := fs.Int64("thread", 0, "virtual thread ID")
	timeout := fs.Duration("timeout", defaultClientTimeout, "client RPC timeout")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := withClientTimeout(ctx, *timeout)
	defer cancel()
	var res map[string]string
	if err := daemon.Call(ctx, *sock, "pause", workflow.PauseParams{
		SessionID: workflow.FlexInt(*session),
		ThreadID:  workflow.FlexInt(*thread),
	}, &res); err != nil {
		return err
	}
	return printOut(stdout, *asJSON, res, res["message"])
}

func cmdEval(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("eval", stderr)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	expr := fs.String("expr", "", "expression to evaluate")
	frame := fs.Int64("frame", 0, "virtual frame ID")
	timeout := fs.Duration("timeout", defaultClientTimeout, "client RPC timeout")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := withClientTimeout(ctx, *timeout)
	defer cancel()
	p := workflow.EvaluateParams{
		SessionID:  workflow.FlexInt(*session),
		Expression: *expr,
	}
	if flagWasSet(fs, "frame") {
		fv := workflow.FlexInt(*frame)
		p.FrameID = &fv
	}
	var res workflow.EvaluateResult
	if err := daemon.Call(ctx, *sock, "evaluate", p, &res); err != nil {
		return err
	}
	return printOut(stdout, *asJSON, res, res.FormatText())
}

func cmdBP(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("bp", stderr)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	sourceRef := fs.Int64("source-ref", 0, "virtual sourceReference for in-memory/generated sources")
	file := fs.String("file", "", "source file path")
	linesRaw := fs.String("lines", "", "comma-separated line numbers")
	funcsRaw := fs.String("functions", "", "comma-separated function names (pass \"\" explicitly to clear)")
	condition := fs.String("condition", "", "optional breakpoint condition expression")
	hitCondition := fs.String("hit-condition", "", "optional breakpoint hit count condition")
	logMessage := fs.String("log-message", "", "optional non-stopping logpoint message")
	timeout := fs.Duration("timeout", defaultClientTimeout, "client RPC timeout")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := withClientTimeout(ctx, *timeout)
	defer cancel()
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
	var funcs []string
	if flagWasSet(fs, "functions") {
		funcs = splitCSV(*funcsRaw)
		if funcs == nil {
			funcs = []string{}
		}
	}
	var res workflow.BreakpointsResult
	if err := daemon.Call(ctx, *sock, "breakpoint", workflow.BreakpointParams{
		SessionID:       workflow.FlexInt(*session),
		SourceReference: workflow.FlexInt(*sourceRef),
		File:            resolveClientPath(callerCwd(), *file),
		Lines:           lines,
		Functions:       funcs,
		Condition:       *condition,
		HitCondition:    *hitCondition,
		LogMessage:      *logMessage,
	}, &res); err != nil {
		return err
	}
	return printOut(stdout, *asJSON, res, res.FormatText())
}

func cmdSetVar(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("set-var", stderr)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	ref := fs.Int64("ref", 0, "virtual variablesReference")
	name := fs.String("name", "", "variable name")
	val := fs.String("value", "", "new value expression")
	timeout := fs.Duration("timeout", defaultClientTimeout, "client RPC timeout")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := withClientTimeout(ctx, *timeout)
	defer cancel()
	var res workflow.SetVariableResult
	if err := daemon.Call(ctx, *sock, "set_variable", workflow.SetVariableParams{
		SessionID:          workflow.FlexInt(*session),
		VariablesReference: workflow.FlexInt(*ref),
		Name:               *name,
		Value:              *val,
	}, &res); err != nil {
		return err
	}
	return printOut(stdout, *asJSON, res, res.FormatText())
}

func cmdInfo(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("info", stderr)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	kind := fs.String("type", "threads", "info type: threads, breakpoints, sources, modules, or capabilities")
	timeout := fs.Duration("timeout", defaultClientTimeout, "client RPC timeout")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := withClientTimeout(ctx, *timeout)
	defer cancel()
	var res map[string]string
	if err := daemon.Call(ctx, *sock, "info", workflow.InfoParams{
		SessionID: workflow.FlexInt(*session),
		Type:      *kind,
	}, &res); err != nil {
		return err
	}
	return printOut(stdout, *asJSON, res, res["message"])
}

func cmdSource(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("source", stderr)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	sourceRef := fs.Int64("source-ref", 0, "virtual sourceReference handle")
	path := fs.String("path", "", "optional source path")
	startLine := fs.Int("start-line", 0, "optional 1-based start line")
	lineCount := fs.Int("line-count", 0, "optional maximum number of lines to return")
	timeout := fs.Duration("timeout", defaultClientTimeout, "client RPC timeout")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := withClientTimeout(ctx, *timeout)
	defer cancel()
	var res workflow.SourceResult
	if err := daemon.Call(ctx, *sock, "source", workflow.SourceParams{
		SessionID:       workflow.FlexInt(*session),
		SourceReference: workflow.FlexInt(*sourceRef),
		Path:            resolveClientPath(callerCwd(), *path),
		StartLine:       workflow.FlexInt(*startLine),
		LineCount:       workflow.FlexInt(*lineCount),
	}, &res); err != nil {
		return err
	}
	return printOut(stdout, *asJSON, res, res.FormatText())
}

func cmdExceptionBP(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("exception-bp", stderr)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	filters := fs.String("filters", "", "comma-separated exception breakpoint filter IDs")
	timeout := fs.Duration("timeout", defaultClientTimeout, "client RPC timeout")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := withClientTimeout(ctx, *timeout)
	defer cancel()
	var res workflow.BreakpointsResult
	if err := daemon.Call(ctx, *sock, "exception_breakpoints", workflow.ExceptionBreakpointParams{
		SessionID: workflow.FlexInt(*session),
		Filters:   splitCSV(*filters),
	}, &res); err != nil {
		return err
	}
	return printOut(stdout, *asJSON, res, res.FormatText())
}

func cmdExceptionInfo(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("exception-info", stderr)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	thread := fs.Int64("thread", 0, "virtual thread ID")
	timeout := fs.Duration("timeout", defaultClientTimeout, "client RPC timeout")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := withClientTimeout(ctx, *timeout)
	defer cancel()
	var res workflow.ExceptionInfoResult
	if err := daemon.Call(ctx, *sock, "exception_info", workflow.ExceptionInfoParams{
		SessionID: workflow.FlexInt(*session),
		ThreadID:  workflow.FlexInt(*thread),
	}, &res); err != nil {
		return err
	}
	return printOut(stdout, *asJSON, res, res.FormatText())
}

func cmdDisassemble(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("disassemble", stderr)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	memRef := fs.String("memory-ref", "", "memoryReference (address or symbol expression)")
	offset := fs.Int64("offset", 0, "byte offset")
	instrOffset := fs.Int64("instruction-offset", 0, "instruction offset")
	count := fs.Int("count", 32, "number of instructions")
	resolveSymbols := fs.Bool("resolve-symbols", true, "resolve symbol names")
	timeout := fs.Duration("timeout", defaultClientTimeout, "client RPC timeout")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := withClientTimeout(ctx, *timeout)
	defer cancel()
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
	return printOut(stdout, *asJSON, res, res.FormatText())
}

func cmdDataBPInfo(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("data-bp-info", stderr)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	name := fs.String("name", "", "variable name, expression, or address")
	ref := fs.Int64("ref", 0, "optional virtual variablesReference")
	frame := fs.Int64("frame", 0, "optional virtual frame ID")
	asAddress := fs.Bool("as-address", false, "interpret name as a raw memory address")
	byteCount := fs.Int64("bytes", 0, "watch byte length (when supported)")
	timeout := fs.Duration("timeout", defaultClientTimeout, "client RPC timeout")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := withClientTimeout(ctx, *timeout)
	defer cancel()
	p := workflow.DataBreakpointInfoParams{
		SessionID: workflow.FlexInt(*session),
		Name:      *name,
		AsAddress: *asAddress,
		Bytes:     workflow.FlexInt(*byteCount),
	}
	if flagWasSet(fs, "ref") {
		rv := workflow.FlexInt(*ref)
		p.VariablesReference = &rv
	}
	if flagWasSet(fs, "frame") {
		fv := workflow.FlexInt(*frame)
		p.FrameID = &fv
	}
	var res workflow.DataBreakpointInfoResult
	if err := daemon.Call(ctx, *sock, "data_breakpoint_info", p, &res); err != nil {
		return err
	}
	return printOut(stdout, *asJSON, res, res.FormatText())
}

func cmdDataBP(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("data-bp", stderr)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	dataID := fs.String("data-id", "", "dataId returned by data-bp-info")
	accessType := fs.String("access-type", "", "access type: read, write, or readWrite")
	condition := fs.String("condition", "", "optional watchpoint condition")
	hitCondition := fs.String("hit-condition", "", "optional hit count condition")
	clear := fs.Bool("clear", false, "clear all data breakpoints on the session")
	timeout := fs.Duration("timeout", defaultClientTimeout, "client RPC timeout")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := withClientTimeout(ctx, *timeout)
	defer cancel()
	var bps []workflow.DataBreakpointSpec
	if *clear {
		bps = []workflow.DataBreakpointSpec{}
	} else {
		if *dataID == "" {
			return fmt.Errorf("--data-id is required (or pass --clear)")
		}
		bps = []workflow.DataBreakpointSpec{{
			DataID:       *dataID,
			AccessType:   *accessType,
			Condition:    *condition,
			HitCondition: *hitCondition,
		}}
	}
	var res workflow.BreakpointsResult
	if err := daemon.Call(ctx, *sock, "data_breakpoints", workflow.SetDataBreakpointsParams{
		SessionID:   workflow.FlexInt(*session),
		Breakpoints: bps,
	}, &res); err != nil {
		return err
	}
	return printOut(stdout, *asJSON, res, res.FormatText())
}

func cmdReadMemory(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("read-memory", stderr)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	memRef := fs.String("memory-ref", "", "memoryReference (address or symbol expression)")
	offset := fs.Int64("offset", 0, "byte offset")
	count := fs.Int64("count", 64, "number of bytes to read")
	timeout := fs.Duration("timeout", defaultClientTimeout, "client RPC timeout")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := withClientTimeout(ctx, *timeout)
	defer cancel()
	var res workflow.ReadMemoryResult
	if err := daemon.Call(ctx, *sock, "read_memory", workflow.ReadMemoryParams{
		SessionID:       workflow.FlexInt(*session),
		MemoryReference: *memRef,
		Offset:          workflow.FlexInt(*offset),
		Count:           workflow.FlexInt(*count),
	}, &res); err != nil {
		return err
	}
	return printOut(stdout, *asJSON, res, res.FormatText())
}

func cmdRestart(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("restart", stderr)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	full := fs.Bool("full", false, "return full context on stop")
	timeout := fs.Duration("timeout", defaultClientTimeout, "client RPC timeout")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := withClientTimeout(ctx, *timeout)
	defer cancel()
	var res workflow.StopResult
	if err := daemon.Call(ctx, *sock, "restart", workflow.RestartParams{
		SessionID:   workflow.FlexInt(*session),
		FullContext: *full,
	}, &res); err != nil {
		return err
	}
	return printOut(stdout, *asJSON, res, res.FormatText())
}

func cmdStop(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("stop", stderr)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	session := fs.Int("session", 0, "session ID")
	detach := fs.Bool("detach", false, "detach without terminating")
	timeout := fs.Duration("timeout", defaultClientTimeout, "client RPC timeout")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := withClientTimeout(ctx, *timeout)
	defer cancel()
	var res map[string]string
	if err := daemon.Call(ctx, *sock, "stop", workflow.StopParams{
		SessionID: workflow.FlexInt(*session),
		Detach:    *detach,
	}, &res); err != nil {
		return err
	}
	return printOut(stdout, *asJSON, res, res["message"])
}

func cmdShutdown(ctx context.Context, args []string, _, stderr io.Writer) error {
	fs := newFlagSet("shutdown", stderr)
	sock := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path")
	timeout := fs.Duration("timeout", defaultClientTimeout, "client RPC timeout")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := withClientTimeout(ctx, *timeout)
	defer cancel()
	return daemon.Call(ctx, *sock, "shutdown", nil, nil)
}
