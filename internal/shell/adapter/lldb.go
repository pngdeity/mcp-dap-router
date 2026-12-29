package adapter

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
)

// LLDBBackend runs LLVM's native DAP server (`lldb-dap --no-lldbinit`) over
// stdio for debugging C, C++, Rust, Swift, and Objective-C binaries on Unix.
type LLDBBackend struct {
	LLDBPath string
	Cwd      string
	Env      map[string]string
	Target   string // optional remote gdb-remote target (e.g., "127.0.0.1:1234")

	mu     sync.Mutex
	stream *procRWC
}

var _ Backend = (*LLDBBackend)(nil)

// ResolveLLDBDAPPath locates the lldb-dap executable using explicit
// configuration, LLDB_DAP_PATH, PATH candidates, or xcrun on macOS.
func ResolveLLDBDAPPath(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if env := os.Getenv("LLDB_DAP_PATH"); env != "" {
		return env, nil
	}
	for _, name := range []string{"lldb-dap", "lldb-dap-21", "lldb-dap-20", "lldb-dap-19", "lldb-dap-18", "lldb-vscode"} {
		if p, err := exec.LookPath(name); err == nil {
			return p, nil
		}
	}
	if runtime.GOOS == "darwin" {
		if out, err := exec.CommandContext(context.Background(), "xcrun", "-f", "lldb-dap").Output(); err == nil {
			if p := strings.TrimSpace(string(out)); p != "" {
				return p, nil
			}
		}
	}
	return "", fmt.Errorf("adapter: lldb-dap not found; set lldbPath, LLDB_DAP_PATH, or install lldb-dap")
}

// Spawn starts lldb-dap in stdio mode with --no-lldbinit.
func (b *LLDBBackend) Spawn(_ context.Context, stderr io.Writer) (io.ReadWriteCloser, error) {
	binPath, err := ResolveLLDBDAPPath(b.LLDBPath)
	if err != nil {
		return nil, err
	}
	// #nosec G204 -- binPath is a user-configured or PATH-resolved lldb-dap executable.
	// Use context.Background() so child lifetime is owned by Close(), not the RPC timeout.
	cmd := exec.CommandContext(context.Background(), binPath, "--no-lldbinit")
	if stderr == nil {
		stderr = io.Discard
	}
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("adapter: lldb-dap stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("adapter: lldb-dap stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("adapter: start lldb-dap: %w", err)
	}
	p := &procRWC{r: stdout, w: stdin, cmd: cmd}
	b.mu.Lock()
	b.stream = p
	b.mu.Unlock()
	return p, nil
}

// Close terminates the spawned lldb-dap process idempotently.
func (b *LLDBBackend) Close() error {
	b.mu.Lock()
	p := b.stream
	b.stream = nil
	b.mu.Unlock()
	if p == nil {
		return nil
	}
	return p.Close()
}

// AdapterID returns the DAP adapter identifier for lldb-dap.
func (*LLDBBackend) AdapterID() string { return "lldb-dap" }

// LaunchAfterConfiguration reports whether lldb-dap expects launch after configurationDone.
func (*LLDBBackend) LaunchAfterConfiguration() bool { return false }

// CoreRequestType returns the DAP request command used to open core dumps in lldb-dap.
func (*LLDBBackend) CoreRequestType() string { return "attach" }

// LaunchArgs constructs lldb-dap launch arguments for a compiled binary.
func (b *LLDBBackend) LaunchArgs(mode, programPath string, stopOnEntry bool, programArgs []string) (map[string]any, error) {
	if mode == "source" {
		return nil, fmt.Errorf("adapter: lldb-dap does not support 'source' mode; compile with -g -O0 and use 'binary'")
	}
	if mode != "binary" {
		return nil, fmt.Errorf("adapter: unsupported launch mode for lldb-dap: %s", mode)
	}
	cwd := b.Cwd
	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("adapter: getwd: %w", err)
		}
	}
	args := map[string]any{
		"program":     programPath,
		"cwd":         cwd,
		"stopOnEntry": stopOnEntry,
	}
	if len(b.Env) > 0 {
		args["env"] = cloneEnv(b.Env)
	}
	if len(programArgs) > 0 {
		args["args"] = programArgs
	}
	return args, nil
}

// AttachArgs constructs lldb-dap attach arguments for a live process ID or remote gdb-remote target.
func (b *LLDBBackend) AttachArgs(processID int, programPath string, stopOnEntry bool) (map[string]any, error) {
	args := map[string]any{
		"stopOnEntry": stopOnEntry,
	}
	if b.Target != "" && processID <= 0 {
		args["attachCommands"] = []string{"gdb-remote " + b.Target}
	} else if processID > 0 {
		args["pid"] = processID
	} else {
		return nil, fmt.Errorf("adapter: lldb-dap attach requires processId > 0 or remote target")
	}
	if programPath != "" {
		args["program"] = programPath
	}
	return args, nil
}

// CoreArgs constructs lldb-dap attach arguments for a post-mortem core dump.
func (*LLDBBackend) CoreArgs(programPath, coreFilePath string) (map[string]any, error) {
	args := map[string]any{"coreFile": coreFilePath}
	if programPath != "" {
		args["program"] = programPath
	}
	return args, nil
}
