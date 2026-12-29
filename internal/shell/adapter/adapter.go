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

// GDBBackend runs GDB 14+ in native DAP mode (`gdb -i dap`) over stdio.
type GDBBackend struct {
	GDBPath     string
	ToolLogPath string
	Sysroot     string

	majorVer int
	mu       sync.Mutex
	stream   *procRWC
}

var _ Backend = (*GDBBackend)(nil)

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
	cmd := exec.Command(gdbPath, args...)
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

func (g *GDBBackend) AdapterID() string { return "gdb" }

// LaunchAfterConfiguration is true only for GDB 14/15, where configurationDone
// runs immediately. GDB 16+ (including GDB 18) defers launch until
// configurationDone, so launch must be issued first.
func (g *GDBBackend) LaunchAfterConfiguration() bool {
	return g.majorVer > 0 && g.majorVer < 16
}

func (g *GDBBackend) LaunchArgs(mode, programPath string, stopOnEntry bool, programArgs []string) (map[string]any, error) {
	if mode == "source" {
		return nil, fmt.Errorf("adapter: GDB does not support 'source' mode; compile with -g -O0 and use 'binary'")
	}
	if mode != "binary" {
		return nil, fmt.Errorf("adapter: unsupported launch mode for gdb: %s", mode)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("adapter: getwd: %w", err)
	}
	args := map[string]any{
		"program":                         programPath,
		"cwd":                             cwd,
		"stopAtBeginningOfMainSubprogram": stopOnEntry,
	}
	if len(programArgs) > 0 {
		args["args"] = programArgs
	}
	return args, nil
}

func (g *GDBBackend) CoreRequestType() string { return "attach" }

func (g *GDBBackend) CoreArgs(programPath, coreFilePath string) (map[string]any, error) {
	args := map[string]any{"coreFile": coreFilePath}
	if programPath != "" {
		args["program"] = programPath
	}
	return args, nil
}

func (g *GDBBackend) AttachArgs(processID int, programPath string, _ bool) (map[string]any, error) {
	args := map[string]any{"pid": processID}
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
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("/._-", c)) {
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

// DelveBackend runs `dlv dap` bound strictly to loopback TCP.
type DelveBackend struct {
	DelvePath string
	Port      string // optional numeric port; empty or "0" selects an ephemeral port

	mu     sync.Mutex
	stream *procRWC
}

var _ Backend = (*DelveBackend)(nil)

func (b *DelveBackend) Spawn(ctx context.Context, stderr io.Writer) (io.ReadWriteCloser, error) {
	listen, err := delveListenAddress(b.Port)
	if err != nil {
		return nil, err
	}
	dlvPath := b.DelvePath
	if dlvPath == "" {
		dlvPath = "dlv"
	}
	if stderr == nil {
		stderr = io.Discard
	}
	cmd := exec.Command(dlvPath, "dap", "--listen", listen)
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

func (b *DelveBackend) AdapterID() string              { return "go" }
func (b *DelveBackend) LaunchAfterConfiguration() bool { return false }
func (b *DelveBackend) CoreRequestType() string        { return "launch" }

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
	if len(programArgs) > 0 {
		args["args"] = programArgs
	}
	return args, nil
}

func (b *DelveBackend) CoreArgs(programPath, coreFilePath string) (map[string]any, error) {
	return map[string]any{
		"request":      "launch",
		"mode":         "core",
		"program":      programPath,
		"coreFilePath": coreFilePath,
	}, nil
}

func (b *DelveBackend) AttachArgs(processID int, programPath string, stopOnEntry bool) (map[string]any, error) {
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

	mu     sync.Mutex
	stream *procRWC
}

var _ Backend = (*BashBackend)(nil)

func (b *BashBackend) Spawn(_ context.Context, stderr io.Writer) (io.ReadWriteCloser, error) {
	var cmd *exec.Cmd
	switch {
	case b.BinaryPath != "":
		cmd = exec.Command(b.BinaryPath)
	case b.AdapterPath != "":
		info, err := os.Stat(b.AdapterPath)
		if err != nil || info.IsDir() {
			return nil, fmt.Errorf("adapter: invalid bash adapter path %q", b.AdapterPath)
		}
		nodePath := b.NodePath
		if nodePath == "" {
			nodePath = "node"
		}
		cmd = exec.Command(nodePath, b.AdapterPath)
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

func (b *BashBackend) AdapterID() string              { return "bashdb" }
func (b *BashBackend) LaunchAfterConfiguration() bool { return false }
func (b *BashBackend) CoreRequestType() string        { return "launch" }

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
	if stopOnEntry {
		args["stopOnEntry"] = true
	}
	if len(programArgs) > 0 {
		args["args"] = programArgs
	}
	return args, nil
}

func (b *BashBackend) CoreArgs(_, _ string) (map[string]any, error) {
	return nil, fmt.Errorf("adapter: bash backend does not support core dump debugging")
}

func (b *BashBackend) AttachArgs(_ int, _ string, _ bool) (map[string]any, error) {
	return nil, fmt.Errorf("adapter: bash backend does not support attach mode")
}

// PipeBackend wraps an in-memory io.ReadWriteCloser for deterministic tests.
type PipeBackend struct {
	RWC                 io.ReadWriteCloser
	ID                  string
	LaunchAfterCfg      bool
	OnClose             func() error
	mu                  sync.Mutex
	closed              bool
}

var _ Backend = (*PipeBackend)(nil)

func (p *PipeBackend) Spawn(_ context.Context, _ io.Writer) (io.ReadWriteCloser, error) {
	if p.RWC == nil {
		return nil, fmt.Errorf("adapter: PipeBackend has nil RWC")
	}
	return p.RWC, nil
}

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

func (p *PipeBackend) AdapterID() string {
	if p.ID != "" {
		return p.ID
	}
	return "pipe"
}

func (p *PipeBackend) LaunchAfterConfiguration() bool { return p.LaunchAfterCfg }
func (p *PipeBackend) CoreRequestType() string        { return "launch" }

func (p *PipeBackend) LaunchArgs(mode, programPath string, stopOnEntry bool, programArgs []string) (map[string]any, error) {
	return map[string]any{
		"mode":        mode,
		"program":     programPath,
		"stopOnEntry": stopOnEntry,
		"args":        programArgs,
	}, nil
}

func (p *PipeBackend) AttachArgs(processID int, programPath string, stopOnEntry bool) (map[string]any, error) {
	return map[string]any{
		"pid":         processID,
		"program":     programPath,
		"stopOnEntry": stopOnEntry,
	}, nil
}

func (p *PipeBackend) CoreArgs(programPath, coreFilePath string) (map[string]any, error) {
	return map[string]any{
		"program":  programPath,
		"coreFile": coreFilePath,
	}, nil
}
