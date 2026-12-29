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

// JSDebugBackend runs Microsoft's vscode-js-debug standalone DAP server
// (`node dapDebugServer.js <port> 127.0.0.1`) bound strictly to loopback TCP.
// The parent connection acts as a delegating coordinator that spawns child
// target sessions via `startDebugging`.
type JSDebugBackend struct {
	JSDebugPath string
	NodePath    string
	Port        string
	Cwd         string
	Env         map[string]string
	InspectHost string
	InspectPort int
	RemoteAddr  string

	isChildConn bool
	mu          sync.Mutex
	listenAddr  string
	stream      *procRWC
}

var (
	_ Backend              = (*JSDebugBackend)(nil)
	_ ChildBackendProvider = (*JSDebugBackend)(nil)
	_ DelegatingBackend    = (*JSDebugBackend)(nil)
)

// ResolveJSDebugPath locates vscode-js-debug's dapDebugServer.js using explicit
// configuration, JS_DEBUG_PATH, or a repo-local bin/js-debug install.
func ResolveJSDebugPath(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if env := os.Getenv("JS_DEBUG_PATH"); env != "" {
		return env, nil
	}
	if cand, ok := walkUpForFile("bin", "js-debug", "src", "dapDebugServer.js"); ok {
		return cand, nil
	}
	return "", fmt.Errorf("adapter: dapDebugServer.js not found; set jsDebugPath, JS_DEBUG_PATH, or fetch vscode-js-debug into bin/js-debug/")
}

// Spawn either dials the parent's existing dapDebugServer.js listener (for a
// `startDebugging` child connection) or starts a new loopback-only server.
func (b *JSDebugBackend) Spawn(ctx context.Context, stderr io.Writer) (io.ReadWriteCloser, error) {
	if b.isChildConn && b.RemoteAddr != "" {
		dialer := net.Dialer{Timeout: 5 * time.Second}
		conn, err := dialer.DialContext(ctx, "tcp", b.RemoteAddr)
		if err != nil {
			return nil, fmt.Errorf("adapter: dial js-debug child %s: %w", b.RemoteAddr, err)
		}
		p := &procRWC{conn: conn}
		b.mu.Lock()
		b.stream = p
		b.mu.Unlock()
		return p, nil
	}

	serverJS, err := ResolveJSDebugPath(b.JSDebugPath)
	if err != nil {
		return nil, err
	}
	nodePath := b.NodePath
	if nodePath == "" {
		nodePath = "node"
	}
	listen, err := delveListenAddress(b.Port)
	if err != nil {
		return nil, fmt.Errorf("adapter: invalid js-debug port: %w", err)
	}
	_, portStr, err := net.SplitHostPort(listen)
	if err != nil {
		return nil, err
	}
	if stderr == nil {
		stderr = io.Discard
	}
	// #nosec G204 -- nodePath and serverJS are user-configured or repo-local js-debug parameters.
	// Use context.Background() so child lifetime is owned by Close(), not the RPC timeout.
	cmd := exec.CommandContext(context.Background(), nodePath, serverJS, portStr, "127.0.0.1")
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdout.Close()
		return nil, fmt.Errorf("adapter: start js-debug: %w", err)
	}

	addr, err := waitJSDebugListenAddr(ctx, stdout, cmd)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = stdout.Close()
		_ = cmd.Wait()
		return nil, err
	}

	dialer := net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = stdout.Close()
		_ = cmd.Wait()
		return nil, fmt.Errorf("adapter: dial js-debug %s: %w", addr, err)
	}

	p := &procRWC{conn: conn, r: stdout, cmd: cmd}
	b.mu.Lock()
	b.listenAddr = addr
	b.stream = p
	b.mu.Unlock()
	return p, nil
}

func waitJSDebugListenAddr(ctx context.Context, stdout io.Reader, _ *exec.Cmd) (string, error) {
	type result struct {
		addr string
		err  error
	}
	ready := make(chan result, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if addr, ok := strings.CutPrefix(line, "Debug server listening at "); ok {
				host, port, err := net.SplitHostPort(addr)
				ip := net.ParseIP(host)
				if err != nil || ip == nil || !ip.IsLoopback() {
					ready <- result{err: fmt.Errorf("adapter: invalid js-debug listen address %q", addr)}
					return
				}
				if _, err := delveListenAddress(port); err != nil || port == "0" {
					ready <- result{err: fmt.Errorf("adapter: invalid js-debug listen port %q", port)}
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
	select {
	case r := <-ready:
		return r.addr, r.err
	case <-timeout.C:
		return "", fmt.Errorf("adapter: js-debug startup timed out")
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// ChildBackend returns a child connection backend dialing the parent server's
// loopback TCP endpoint without spawning another Node process.
func (b *JSDebugBackend) ChildBackend(_ map[string]any) (Backend, error) {
	b.mu.Lock()
	addr := b.listenAddr
	b.mu.Unlock()
	if addr == "" {
		return nil, fmt.Errorf("adapter: js-debug parent server has no listening address")
	}
	return &JSDebugBackend{
		RemoteAddr:  addr,
		isChildConn: true,
	}, nil
}

// DelegatesToChild returns true for the parent coordinator connection and false
// for child target connections.
func (b *JSDebugBackend) DelegatesToChild() bool {
	return !b.isChildConn
}

// Close closes the TCP stream and terminates the server process idempotently.
func (b *JSDebugBackend) Close() error {
	b.mu.Lock()
	p := b.stream
	b.stream = nil
	b.mu.Unlock()
	if p == nil {
		return nil
	}
	return p.Close()
}

// AdapterID returns the DAP adapter identifier for vscode-js-debug Node sessions.
func (*JSDebugBackend) AdapterID() string { return "pwa-node" }

// LaunchAfterConfiguration reports whether js-debug expects launch after configurationDone.
func (*JSDebugBackend) LaunchAfterConfiguration() bool { return false }

// CoreRequestType returns the DAP request command used for js-debug.
func (*JSDebugBackend) CoreRequestType() string { return "launch" }

// LaunchArgs constructs pwa-node launch arguments for a JS/TS entry file.
func (b *JSDebugBackend) LaunchArgs(mode, programPath string, stopOnEntry bool, programArgs []string) (map[string]any, error) {
	if mode != "source" && mode != "binary" {
		return nil, fmt.Errorf("adapter: unsupported launch mode for js-debug: %s", mode)
	}
	absProgram, err := filepath.Abs(programPath)
	if err != nil {
		return nil, fmt.Errorf("adapter: abs path %q: %w", programPath, err)
	}
	cwd := b.Cwd
	if cwd == "" {
		cwd = filepath.Dir(absProgram)
	}
	args := map[string]any{
		"type":          "pwa-node",
		"request":       "launch",
		"name":          "Node Launch",
		"program":       absProgram,
		"cwd":           cwd,
		"stopOnEntry":   stopOnEntry,
		"sourceMaps":    true,
		"console":       "internalConsole",
		"outputCapture": "std",
		"skipFiles":     []string{"<node_internals>/**"},
	}
	if len(b.Env) > 0 {
		args["env"] = cloneEnv(b.Env)
	}
	if len(programArgs) > 0 {
		args["args"] = programArgs
	}
	return args, nil
}

// AttachArgs constructs pwa-node attach arguments for a remote inspector port or local PID.
func (b *JSDebugBackend) AttachArgs(processID int, _ string, _ bool) (map[string]any, error) {
	args := map[string]any{
		"type":       "pwa-node",
		"request":    "attach",
		"sourceMaps": true,
		"skipFiles":  []string{"<node_internals>/**"},
	}
	if b.Cwd != "" {
		args["cwd"] = b.Cwd
	}
	if !b.isChildConn && (b.InspectPort > 0 || b.RemoteAddr != "") {
		host := b.InspectHost
		port := b.InspectPort
		if b.RemoteAddr != "" {
			h, pStr, err := net.SplitHostPort(b.RemoteAddr)
			if err != nil {
				return nil, fmt.Errorf("adapter: invalid js-debug remote inspector address %q: %w", b.RemoteAddr, err)
			}
			p, err := strconv.Atoi(pStr)
			if err != nil || p <= 0 || p > 65535 {
				return nil, fmt.Errorf("adapter: invalid js-debug remote inspector port %q", pStr)
			}
			host = h
			port = p
		}
		if host == "" {
			host = "127.0.0.1"
		}
		args["address"] = host
		args["port"] = port
		return args, nil
	}
	if processID <= 0 {
		return nil, fmt.Errorf("adapter: js-debug attach requires processId > 0 or remote inspector host/port")
	}
	args["processId"] = processID
	return args, nil
}

// CoreArgs reports that js-debug does not support core dump debugging.
func (*JSDebugBackend) CoreArgs(_, _ string) (map[string]any, error) {
	return nil, fmt.Errorf("adapter: js-debug does not support core dump debugging")
}
