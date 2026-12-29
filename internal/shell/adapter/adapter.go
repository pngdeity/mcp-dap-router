// Package adapter encapsulates spawning, configuring, and tearing down
// concrete Debug Adapter Protocol (DAP) servers behind a transport-agnostic
// io.ReadWriteCloser contract.
package adapter

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Backend abstracts debugger-specific process lifecycle and DAP launch/attach
// argument construction. Transport modality (stdio vs TCP) is hidden behind
// Spawn's io.ReadWriteCloser return value.
type Backend interface {
	Spawn(ctx context.Context, stderr io.Writer) (io.ReadWriteCloser, error)
	Close() error
	AdapterID() string
	LaunchAfterConfiguration() bool
	LaunchArgs(mode, programPath string, stopOnEntry bool, programArgs []string) (map[string]any, error)
	AttachArgs(processID int, programPath string, stopOnEntry bool) (map[string]any, error)
	CoreArgs(programPath, coreFilePath string) (map[string]any, error)
	CoreRequestType() string
}

// procRWC combines a DAP transport stream with idempotent child process cleanup.
type procRWC struct {
	r      io.ReadCloser
	w      io.WriteCloser
	conn   io.ReadWriteCloser
	cmd    *exec.Cmd
	once   sync.Once
	closeE error
}

func (p *procRWC) Read(b []byte) (int, error) {
	if p.conn != nil {
		return p.conn.Read(b)
	}
	return p.r.Read(b)
}

func (p *procRWC) Write(b []byte) (int, error) {
	if p.conn != nil {
		return p.conn.Write(b)
	}
	return p.w.Write(b)
}

func (p *procRWC) Close() error {
	p.once.Do(func() {
		if p.conn != nil {
			_ = p.conn.Close()
		}
		if p.w != nil {
			_ = p.w.Close()
		}
		if p.r != nil {
			_ = p.r.Close()
		}
		if p.cmd != nil && p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
			p.closeE = p.cmd.Wait()
		}
	})
	return p.closeE
}

// ChildBackendProvider is optionally implemented by parent backends whose
// startDebugging child sessions must connect back to an adapter-managed TCP
// endpoint rather than spawning a fresh adapter process.
type ChildBackendProvider interface {
	ChildBackend(cfg map[string]any) (Backend, error)
}

// DelegatingBackend is optionally implemented by bootstrap/coordinator adapters
// (such as vscode-js-debug) whose execution and stopped events occur on a
// spawned startDebugging child session rather than on the parent connection.
type DelegatingBackend interface {
	DelegatesToChild() bool
}

func walkUpForFile(relParts ...string) (string, bool) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", false
	}
	dir := cwd
	for {
		cand := filepath.Join(append([]string{dir}, relParts...)...)
		if st, serr := os.Stat(cand); serr == nil && !st.IsDir() {
			return cand, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

// mergeProcessEnv copies the current process environment and applies overrides.
// Required for GDB native DAP, whose launch.py calls inf.clear_env() whenever
// an env map is passed.
func mergeProcessEnv(overrides map[string]string) map[string]string {
	merged := make(map[string]string, len(overrides)+32)
	for _, entry := range os.Environ() {
		if k, v, ok := strings.Cut(entry, "="); ok {
			merged[k] = v
		}
	}
	for k, v := range overrides {
		merged[k] = v
	}
	return merged
}

func cloneEnv(env map[string]string) map[string]string {
	if len(env) == 0 {
		return nil
	}
	out := make(map[string]string, len(env))
	for k, v := range env {
		out[k] = v
	}
	return out
}

// GDBBackend runs GDB 14+ in native DAP mode (`gdb -i dap`) over stdio.
type GDBBackend struct {
	GDBPath     string
	ToolLogPath string
	Sysroot     string
	Cwd         string
	Env         map[string]string
	Target      string // optional remote target (e.g., "127.0.0.1:1234" or extended-remote)

	majorVer int
	mu       sync.Mutex
	stream   *procRWC
}

var _ Backend = (*GDBBackend)(nil)

// Spawn launches GDB in native DAP mode over stdio.
func (g *GDBBackend) Spawn(ctx context.Context, stderr io.Writer) (io.ReadWriteCloser, error) {
	gdbPath := g.GDBPath
	if gdbPath == "" {
		gdbPath = "gdb"
	}
	args := gdbStartupArgs(g.Sysroot)
	args = append([]string{"-iex", "set style enabled off"}, args...)
	if g.ToolLogPath != "" {
		if err := prepareGDBLog(g.ToolLogPath); err != nil {
			return nil, fmt.Errorf("adapter: unsafe GDB log path: %w", err)
		}
		args = append([]string{"-iex", "set debug dap-log-file " + g.ToolLogPath}, args...)
	}
	g.majorVer = detectGDBMajorVersion(ctx, gdbPath)
	// #nosec G204 -- gdbPath and args are user-configured debugger launch parameters.
	// Use context.Background() so the child lifetime is owned by Close(), not the RPC timeout.
	cmd := exec.CommandContext(context.Background(), gdbPath, args...)
	if stderr == nil {
		stderr = io.Discard
	}
	cmd.Stderr = stderr

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("adapter: gdb stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("adapter: gdb stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("adapter: start gdb: %w (is GDB 14+ installed?)", err)
	}

	p := &procRWC{r: stdout, w: stdin, cmd: cmd}
	g.mu.Lock()
	g.stream = p
	g.mu.Unlock()
	return p, nil
}

// Close terminates the spawned GDB process idempotently.
func (g *GDBBackend) Close() error {
	g.mu.Lock()
	p := g.stream
	g.stream = nil
	g.mu.Unlock()
	if p == nil {
		return nil
	}
	return p.Close()
}

// AdapterID returns the DAP adapter identifier for GDB.
func (*GDBBackend) AdapterID() string { return "gdb" }

// LaunchAfterConfiguration is true only for GDB 14/15, where configurationDone
// runs immediately. GDB 16+ (including GDB 18) defers launch until
// configurationDone, so launch must be issued first.
func (g *GDBBackend) LaunchAfterConfiguration() bool {
	return g.majorVer > 0 && g.majorVer < 16
}

// LaunchArgs constructs GDB DAP launch arguments.
func (g *GDBBackend) LaunchArgs(mode, programPath string, stopOnEntry bool, programArgs []string) (map[string]any, error) {
	if mode == "source" {
		return nil, fmt.Errorf("adapter: GDB does not support 'source' mode; compile with -g -O0 and use 'binary'")
	}
	if mode != "binary" {
		return nil, fmt.Errorf("adapter: unsupported launch mode for gdb: %s", mode)
	}
	cwd := g.Cwd
	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("adapter: getwd: %w", err)
		}
	}
	args := map[string]any{
		"program":                         programPath,
		"cwd":                             cwd,
		"stopAtBeginningOfMainSubprogram": stopOnEntry,
	}
	if len(g.Env) > 0 {
		args["env"] = mergeProcessEnv(g.Env)
	}
	if len(programArgs) > 0 {
		args["args"] = programArgs
	}
	return args, nil
}

// CoreRequestType returns the DAP request command used to load core dumps in GDB.
func (*GDBBackend) CoreRequestType() string { return "attach" }

// CoreArgs constructs GDB DAP attach arguments for a core dump.
func (*GDBBackend) CoreArgs(programPath, coreFilePath string) (map[string]any, error) {
	args := map[string]any{"coreFile": coreFilePath}
	if programPath != "" {
		args["program"] = programPath
	}
	return args, nil
}

// AttachArgs constructs GDB DAP attach arguments for a live process ID or remote target.
func (g *GDBBackend) AttachArgs(processID int, programPath string, _ bool) (map[string]any, error) {
	args := map[string]any{}
	if g.Target != "" && processID <= 0 {
		args["target"] = g.Target
	} else {
		args["pid"] = processID
	}
	if programPath != "" {
		args["program"] = programPath
	}
	return args, nil
}

func gdbStartupArgs(sysroot string) []string {
	args := []string{"-nx", "-iex", "set auto-load off", "-i", "dap"}
	if sysroot != "" {
		args = append([]string{"-iex", "set sysroot " + sysroot}, args...)
	}
	return args
}

func detectGDBMajorVersion(ctx context.Context, gdbPath string) int {
	out, err := exec.CommandContext(ctx, gdbPath, "--version").Output()
	if err != nil {
		return 0
	}
	line, _, _ := strings.Cut(string(out), "\n")
	for _, f := range strings.Fields(line) {
		major, _, ok := strings.Cut(f, ".")
		if !ok {
			continue
		}
		if n, err := strconv.Atoi(major); err == nil {
			return n
		}
	}
	return 0
}

func prepareGDBLog(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("GDB log path must be absolute")
	}
	for _, c := range path {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && !strings.ContainsRune("/._-", c) {
			return fmt.Errorf("GDB log path contains unsupported characters")
		}
	}
	dir, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return err
	}
	if !dir.IsDir() || dir.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("GDB log parent directory must be private (mode 0700)")
	}
	return nil
}

// DelveBackend runs `dlv dap` bound strictly to loopback TCP, or connects
// directly to a remote `dlv dap --headless` server when RemoteAddr is set.
type DelveBackend struct {
	DelvePath  string
	Port       string // optional numeric port; empty or "0" selects an ephemeral port
	Cwd        string
	Env        map[string]string
	RemoteAddr string // optional host:port for remote DAP attach

	mu     sync.Mutex
	stream *procRWC
}

var _ Backend = (*DelveBackend)(nil)

// ResolveDelvePath locates the dlv executable using explicit configuration,
// DELVE_PATH, PATH, or a repo-local bin/dlv install.
func ResolveDelvePath(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if env := os.Getenv("DELVE_PATH"); env != "" {
		return env, nil
	}
	if p, err := exec.LookPath("dlv"); err == nil {
		return p, nil
	}
	if cand, ok := walkUpForFile("bin", "dlv"); ok {
		return cand, nil
	}
	return "", fmt.Errorf("adapter: dlv not found; set delvePath, DELVE_PATH, install on PATH, or fetch into bin/dlv")
}

// Spawn launches Delve in DAP mode on a loopback TCP port, or dials RemoteAddr
// directly without spawning a subprocess when RemoteAddr is configured.
func (b *DelveBackend) Spawn(ctx context.Context, stderr io.Writer) (io.ReadWriteCloser, error) {
	if b.RemoteAddr != "" {
		dialer := net.Dialer{Timeout: 5 * time.Second}
		conn, err := dialer.DialContext(ctx, "tcp", b.RemoteAddr)
		if err != nil {
			return nil, fmt.Errorf("adapter: dial remote delve %s: %w", b.RemoteAddr, err)
		}
		p := &procRWC{conn: conn}
		b.mu.Lock()
		b.stream = p
		b.mu.Unlock()
		return p, nil
	}
	listen, err := delveListenAddress(b.Port)
	if err != nil {
		return nil, err
	}
	dlvPath, err := ResolveDelvePath(b.DelvePath)
	if err != nil {
		return nil, err
	}
	if stderr == nil {
		stderr = io.Discard
	}
	// #nosec G204 -- dlvPath and listen are user-configured loopback debugger parameters.
	// Use context.Background() so the child lifetime is owned by Close(), not the RPC timeout.
	cmd := exec.CommandContext(context.Background(), dlvPath, "dap", "--listen", listen)
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdout.Close()
		return nil, fmt.Errorf("adapter: start dlv: %w", err)
	}

	type result struct {
		addr string
		err  error
	}
	ready := make(chan result, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			if addr, ok := strings.CutPrefix(scanner.Text(), "DAP server listening at: "); ok {
				host, port, err := net.SplitHostPort(addr)
				ip := net.ParseIP(host)
				if err != nil || ip == nil || !ip.IsLoopback() {
					ready <- result{err: fmt.Errorf("adapter: invalid delve listen address %q", addr)}
					return
				}
				if _, err := delveListenAddress(port); err != nil || port == "0" {
					ready <- result{err: fmt.Errorf("adapter: invalid delve listen port %q", port)}
					return
				}
				ready <- result{addr: addr}
				_, _ = io.Copy(io.Discard, stdout)
				return
			}
		}
		err := scanner.Err()
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		ready <- result{err: err}
	}()

	timeout := time.NewTimer(10 * time.Second)
	defer timeout.Stop()
	var addr string
	select {
	case r := <-ready:
		if r.err != nil {
			_ = cmd.Process.Kill()
			_ = stdout.Close()
			_ = cmd.Wait()
			return nil, r.err
		}
		addr = r.addr
	case <-timeout.C:
		_ = cmd.Process.Kill()
		_ = stdout.Close()
		_ = cmd.Wait()
		return nil, fmt.Errorf("adapter: delve startup timed out")
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		_ = stdout.Close()
		_ = cmd.Wait()
		return nil, ctx.Err()
	}

	dialer := net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = stdout.Close()
		_ = cmd.Wait()
		return nil, fmt.Errorf("adapter: dial delve %s: %w", addr, err)
	}

	p := &procRWC{conn: conn, r: stdout, cmd: cmd}
	b.mu.Lock()
	b.stream = p
	b.mu.Unlock()
	return p, nil
}

// Close closes the Delve connection and terminates the process idempotently.
func (b *DelveBackend) Close() error {
	b.mu.Lock()
	p := b.stream
	b.stream = nil
	b.mu.Unlock()
	if p == nil {
		return nil
	}
	return p.Close()
}

// AdapterID returns the DAP adapter identifier for Delve.
func (*DelveBackend) AdapterID() string { return "go" }

// LaunchAfterConfiguration reports whether Delve expects launch after configurationDone.
func (*DelveBackend) LaunchAfterConfiguration() bool { return false }

// CoreRequestType returns the DAP request command used to load core dumps in Delve.
func (*DelveBackend) CoreRequestType() string { return "launch" }

// LaunchArgs constructs Delve DAP launch arguments.
func (b *DelveBackend) LaunchArgs(mode, programPath string, stopOnEntry bool, programArgs []string) (map[string]any, error) {
	var dlvMode string
	switch mode {
	case "source":
		dlvMode = "debug"
	case "binary":
		dlvMode = "exec"
	default:
		return nil, fmt.Errorf("adapter: unsupported launch mode for delve: %s", mode)
	}
	args := map[string]any{
		"request":     "launch",
		"mode":        dlvMode,
		"program":     programPath,
		"stopOnEntry": stopOnEntry,
	}
	if b.Cwd != "" {
		args["cwd"] = b.Cwd
	}
	if len(b.Env) > 0 {
		args["env"] = cloneEnv(b.Env)
	}
	if len(programArgs) > 0 {
		args["args"] = programArgs
	}
	return args, nil
}

// CoreArgs constructs Delve DAP launch arguments for a core dump.
func (*DelveBackend) CoreArgs(programPath, coreFilePath string) (map[string]any, error) {
	return map[string]any{
		"request":      "launch",
		"mode":         "core",
		"program":      programPath,
		"coreFilePath": coreFilePath,
	}, nil
}

// AttachArgs constructs Delve DAP attach arguments for a live process ID or remote server.
func (b *DelveBackend) AttachArgs(processID int, programPath string, stopOnEntry bool) (map[string]any, error) {
	if b.RemoteAddr != "" && processID <= 0 {
		args := map[string]any{
			"request":     "attach",
			"mode":        "remote",
			"stopOnEntry": stopOnEntry,
		}
		if programPath != "" {
			args["program"] = programPath
		}
		return args, nil
	}
	args := map[string]any{
		"request":     "attach",
		"mode":        "local",
		"processId":   processID,
		"stopOnEntry": stopOnEntry,
	}
	if programPath != "" {
		args["program"] = programPath
	}
	return args, nil
}

func delveListenAddress(port string) (string, error) {
	if port == "" {
		port = "0"
	}
	port = strings.TrimPrefix(port, ":")
	if port == "" {
		return "", fmt.Errorf("adapter: delve port must be numeric (0-65535)")
	}
	for _, c := range port {
		if c < '0' || c > '9' {
			return "", fmt.Errorf("adapter: delve port must be numeric (0-65535)")
		}
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return "", fmt.Errorf("adapter: invalid delve port: %w", err)
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(int(n))), nil
}

// BashBackend supports either the standalone Go shell-debug-adapter binary
// (BinaryPath) or the Node.js vscode-bash-debug adapter (AdapterPath).
type BashBackend struct {
	BinaryPath  string // optional path to shell-debug-adapter binary
	AdapterPath string // optional path to vscode-bash-debug out/bashDebug.js
	NodePath    string
	BashPath    string
	CatPath     string
	MkfifoPath  string
	PkillPath   string
	Cwd         string
	Env         map[string]string

	mu     sync.Mutex
	stream *procRWC
}

var _ Backend = (*BashBackend)(nil)

// Spawn launches the configured Bash debug adapter over stdio.
func (b *BashBackend) Spawn(_ context.Context, stderr io.Writer) (io.ReadWriteCloser, error) {
	var cmd *exec.Cmd
	switch {
	case b.BinaryPath != "":
		// #nosec G204 -- BinaryPath is a user-configured bash debug adapter binary.
		cmd = exec.CommandContext(context.Background(), b.BinaryPath)
	case b.AdapterPath != "":
		info, err := os.Stat(b.AdapterPath)
		if err != nil || info.IsDir() {
			return nil, fmt.Errorf("adapter: invalid bash adapter path %q", b.AdapterPath)
		}
		nodePath := b.NodePath
		if nodePath == "" {
			nodePath = "node"
		}
		// #nosec G204 -- nodePath and AdapterPath are user-configured bash debug adapter parameters.
		cmd = exec.CommandContext(context.Background(), nodePath, b.AdapterPath)
	default:
		return nil, fmt.Errorf("adapter: bash backend requires BinaryPath (shell-debug-adapter) or AdapterPath (vscode-bash-debug)")
	}
	if stderr == nil {
		stderr = io.Discard
	}
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("adapter: start bash adapter: %w", err)
	}
	p := &procRWC{r: stdout, w: stdin, cmd: cmd}
	b.mu.Lock()
	b.stream = p
	b.mu.Unlock()
	return p, nil
}

// Close terminates the spawned Bash debug adapter idempotently.
func (b *BashBackend) Close() error {
	b.mu.Lock()
	p := b.stream
	b.stream = nil
	b.mu.Unlock()
	if p == nil {
		return nil
	}
	return p.Close()
}

// AdapterID returns the DAP adapter identifier for Bash.
func (*BashBackend) AdapterID() string { return "bashdb" }

// LaunchAfterConfiguration reports whether Bash expects launch after configurationDone.
func (*BashBackend) LaunchAfterConfiguration() bool { return false }

// CoreRequestType returns the DAP request command used for Bash.
func (*BashBackend) CoreRequestType() string { return "launch" }

// LaunchArgs constructs DAP launch arguments for the configured Bash adapter.
func (b *BashBackend) LaunchArgs(mode, programPath string, stopOnEntry bool, programArgs []string) (map[string]any, error) {
	if mode != "source" && mode != "binary" {
		return nil, fmt.Errorf("adapter: unsupported launch mode for bash: %s", mode)
	}
	if b.BinaryPath != "" {
		args := map[string]any{
			"type":        "bash",
			"program":     programPath,
			"stopOnEntry": stopOnEntry,
		}
		if b.Cwd != "" {
			args["cwd"] = b.Cwd
		}
		if len(b.Env) > 0 {
			args["env"] = cloneEnv(b.Env)
		}
		if len(programArgs) > 0 {
			args["args"] = programArgs
		}
		return args, nil
	}
	bashPath := b.BashPath
	if bashPath == "" {
		bashPath = "/bin/bash"
	}
	catPath := b.CatPath
	if catPath == "" {
		catPath = "cat"
	}
	mkfifoPath := b.MkfifoPath
	if mkfifoPath == "" {
		mkfifoPath = "mkfifo"
	}
	pkillPath := b.PkillPath
	if pkillPath == "" {
		pkillPath = "pkill"
	}
	args := map[string]any{
		"type":         "bashdb",
		"program":      programPath,
		"pathBash":     bashPath,
		"pathCat":      catPath,
		"pathMkfifo":   mkfifoPath,
		"pathPkill":    pkillPath,
		"terminalKind": "debugConsole",
	}
	if b.Cwd != "" {
		args["cwd"] = b.Cwd
	}
	if len(b.Env) > 0 {
		args["env"] = cloneEnv(b.Env)
	}
	if stopOnEntry {
		args["stopOnEntry"] = true
	}
	if len(programArgs) > 0 {
		args["args"] = programArgs
	}
	return args, nil
}

// CoreArgs reports that the Bash backend does not support core dump debugging.
func (*BashBackend) CoreArgs(_, _ string) (map[string]any, error) {
	return nil, fmt.Errorf("adapter: bash backend does not support core dump debugging")
}

// AttachArgs reports that the Bash backend does not support attach mode.
func (*BashBackend) AttachArgs(_ int, _ string, _ bool) (map[string]any, error) {
	return nil, fmt.Errorf("adapter: bash backend does not support attach mode")
}

// PipeBackend wraps an in-memory io.ReadWriteCloser for deterministic tests.
type PipeBackend struct {
	RWC            io.ReadWriteCloser
	ID             string
	Cwd            string
	Env            map[string]string
	Target         string
	RemoteAddr     string
	LaunchAfterCfg bool
	OnClose        func() error
	mu             sync.Mutex
	closed         bool
}

var _ Backend = (*PipeBackend)(nil)

// Spawn returns the underlying in-memory ReadWriteCloser.
func (p *PipeBackend) Spawn(_ context.Context, _ io.Writer) (io.ReadWriteCloser, error) {
	if p.RWC == nil {
		return nil, fmt.Errorf("adapter: PipeBackend has nil RWC")
	}
	return p.RWC, nil
}

// Close invokes OnClose (if set) and closes the underlying ReadWriteCloser once.
func (p *PipeBackend) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	fn := p.OnClose
	rwc := p.RWC
	p.mu.Unlock()
	if fn != nil {
		_ = fn()
	}
	if rwc != nil {
		return rwc.Close()
	}
	return nil
}

// AdapterID returns the configured adapter ID or "pipe".
func (p *PipeBackend) AdapterID() string {
	if p.ID != "" {
		return p.ID
	}
	return "pipe"
}

// LaunchAfterConfiguration returns LaunchAfterCfg.
func (p *PipeBackend) LaunchAfterConfiguration() bool { return p.LaunchAfterCfg }

// CoreRequestType returns the DAP request command used for core dump requests.
func (*PipeBackend) CoreRequestType() string { return "launch" }

// LaunchArgs constructs generic launch arguments for test adapters.
func (p *PipeBackend) LaunchArgs(mode, programPath string, stopOnEntry bool, programArgs []string) (map[string]any, error) {
	args := map[string]any{
		"mode":        mode,
		"program":     programPath,
		"stopOnEntry": stopOnEntry,
		"args":        programArgs,
	}
	if p.Cwd != "" {
		args["cwd"] = p.Cwd
	}
	if len(p.Env) > 0 {
		args["env"] = cloneEnv(p.Env)
	}
	return args, nil
}

// AttachArgs constructs generic attach arguments for test adapters.
func (p *PipeBackend) AttachArgs(processID int, programPath string, stopOnEntry bool) (map[string]any, error) {
	args := map[string]any{
		"program":     programPath,
		"stopOnEntry": stopOnEntry,
	}
	if p.Target != "" {
		args["target"] = p.Target
	} else if p.RemoteAddr != "" {
		args["remoteAddr"] = p.RemoteAddr
	} else {
		args["pid"] = processID
	}
	return args, nil
}

// CoreArgs constructs generic core dump arguments for test adapters.
func (*PipeBackend) CoreArgs(programPath, coreFilePath string) (map[string]any, error) {
	return map[string]any{
		"program":  programPath,
		"coreFile": coreFilePath,
	}, nil
}
