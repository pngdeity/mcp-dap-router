package adapter

import (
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
)

// BunBackend runs the standalone bun-dap DAP server over stdio for debugging
// Bun scripts, TypeScript files, and `bun test` suites.
type BunBackend struct {
	BunDAPPath  string
	BunPath     string // optional Bun executable override passed as DAP launch runtime
	Cwd         string
	Env         map[string]string
	InspectHost string
	InspectPort int
	RemoteURL   string // optional ws://, wss://, ws+unix://, or host:port attach target

	mu     sync.Mutex
	stream *procRWC
}

var _ Backend = (*BunBackend)(nil)

// ResolveBunDAPPath locates the bun-dap binary using explicit configuration,
// BUN_DAP_PATH, PATH, or a repo-local bin/bun-dap install.
func ResolveBunDAPPath(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if env := os.Getenv("BUN_DAP_PATH"); env != "" {
		return env, nil
	}
	if p, err := exec.LookPath("bun-dap"); err == nil {
		return p, nil
	}
	if cand, ok := walkUpForFile("bin", "bun-dap"); ok {
		return cand, nil
	}
	return "", fmt.Errorf("adapter: bun-dap not found; set bunDapPath, BUN_DAP_PATH, install on PATH, or run go install github.com/pngdeity/bun-dap/cmd/bun-dap@latest")
}

// Spawn launches bun-dap over stdio.
func (b *BunBackend) Spawn(_ context.Context, stderr io.Writer) (io.ReadWriteCloser, error) {
	binPath, err := ResolveBunDAPPath(b.BunDAPPath)
	if err != nil {
		return nil, err
	}
	// #nosec G204 -- binPath is a user-configured or PATH-resolved bun-dap executable.
	// Use context.Background() so child lifetime is owned by Close(), not the RPC timeout.
	cmd := exec.CommandContext(context.Background(), binPath)
	if stderr == nil {
		stderr = io.Discard
	}
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("adapter: bun-dap stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("adapter: bun-dap stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("adapter: start bun-dap: %w", err)
	}
	p := &procRWC{r: stdout, w: stdin, cmd: cmd}
	b.mu.Lock()
	b.stream = p
	b.mu.Unlock()
	return p, nil
}

// Close terminates the spawned bun-dap process idempotently.
func (b *BunBackend) Close() error {
	b.mu.Lock()
	p := b.stream
	b.stream = nil
	b.mu.Unlock()
	if p == nil {
		return nil
	}
	return p.Close()
}

// AdapterID returns the DAP adapter identifier for Bun.
func (*BunBackend) AdapterID() string { return "bun" }

// LaunchAfterConfiguration reports whether bun-dap expects launch after configurationDone.
func (*BunBackend) LaunchAfterConfiguration() bool { return false }

// CoreRequestType returns the DAP request command used for core dump requests.
func (*BunBackend) CoreRequestType() string { return "launch" }

// LaunchArgs constructs bun-dap DAP launch arguments for a script or test file.
func (b *BunBackend) LaunchArgs(mode, programPath string, stopOnEntry bool, programArgs []string) (map[string]any, error) {
	if mode != "source" && mode != "binary" && mode != "test" {
		return nil, fmt.Errorf("adapter: unsupported launch mode for bun: %s (expected source, binary, or test)", mode)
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
		"program":     absProgram,
		"cwd":         cwd,
		"stopOnEntry": stopOnEntry,
	}
	if mode == "test" {
		args["mode"] = "test"
	}
	if b.BunPath != "" {
		args["runtime"] = b.BunPath
	}
	if len(b.Env) > 0 {
		args["env"] = cloneEnv(b.Env)
	}
	if len(programArgs) > 0 {
		args["args"] = programArgs
	}
	return args, nil
}

// AttachArgs constructs bun-dap DAP attach arguments for a WebSocket URL or host/port.
func (b *BunBackend) AttachArgs(_ int, _ string, stopOnEntry bool) (map[string]any, error) {
	args := map[string]any{
		"stopOnEntry": stopOnEntry,
	}
	if b.RemoteURL != "" {
		if strings.HasPrefix(b.RemoteURL, "ws://") ||
			strings.HasPrefix(b.RemoteURL, "wss://") ||
			strings.HasPrefix(b.RemoteURL, "ws+unix://") {
			args["url"] = b.RemoteURL
			return args, nil
		}
		host, portStr, err := net.SplitHostPort(b.RemoteURL)
		if err != nil {
			return nil, fmt.Errorf("adapter: invalid bun attach target %q: %w", b.RemoteURL, err)
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port <= 0 || port > 65535 {
			return nil, fmt.Errorf("adapter: invalid bun attach port %q", portStr)
		}
		if host == "" {
			host = "127.0.0.1"
		}
		args["host"] = host
		args["port"] = port
		return args, nil
	}
	if b.InspectPort > 0 {
		host := b.InspectHost
		if host == "" {
			host = "127.0.0.1"
		}
		args["host"] = host
		args["port"] = b.InspectPort
		return args, nil
	}
	return nil, fmt.Errorf("adapter: bun attach requires a WebSocket URL (ws://, wss://, ws+unix://) or host/port rather than an OS PID")
}

// CoreArgs reports that the Bun backend does not support core dump debugging.
func (*BunBackend) CoreArgs(_, _ string) (map[string]any, error) {
	return nil, fmt.Errorf("adapter: bun backend does not support core dump debugging")
}
