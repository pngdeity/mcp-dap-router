package adapter

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// NetCoreDbgBackend runs Samsung's netcoredbg DAP adapter (`--interpreter=vscode`)
// over stdio for debugging .NET / C# / F# assemblies.
type NetCoreDbgBackend struct {
	NetCoreDbgPath string
	DotNetPath     string
	Cwd            string
	Env            map[string]string

	mu     sync.Mutex
	stream *procRWC
}

var _ Backend = (*NetCoreDbgBackend)(nil)

// ResolveNetCoreDbgPath locates the netcoredbg binary using explicit configuration,
// NETCOREDBG_PATH, PATH, or a repo-local bin/netcoredbg/netcoredbg install.
func ResolveNetCoreDbgPath(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if env := os.Getenv("NETCOREDBG_PATH"); env != "" {
		return env, nil
	}
	if p, err := exec.LookPath("netcoredbg"); err == nil {
		return p, nil
	}
	if cwd, err := os.Getwd(); err == nil {
		dir := cwd
		for {
			cand := filepath.Join(dir, "bin", "netcoredbg", "netcoredbg")
			if st, serr := os.Stat(cand); serr == nil && !st.IsDir() {
				return cand, nil
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	return "", fmt.Errorf("adapter: netcoredbg not found; set netcoredbgPath, NETCOREDBG_PATH, install on PATH, or fetch into bin/netcoredbg/")
}

// Spawn starts netcoredbg in VS Code DAP interpreter mode over stdio.
func (b *NetCoreDbgBackend) Spawn(_ context.Context, stderr io.Writer) (io.ReadWriteCloser, error) {
	binPath, err := ResolveNetCoreDbgPath(b.NetCoreDbgPath)
	if err != nil {
		return nil, err
	}
	// #nosec G204 -- binPath is a user-configured or repo-local netcoredbg executable.
	// Use context.Background() so child lifetime is owned by Close(), not the RPC timeout.
	cmd := exec.CommandContext(context.Background(), binPath, "--interpreter=vscode")
	if stderr == nil {
		stderr = io.Discard
	}
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("adapter: netcoredbg stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("adapter: netcoredbg stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("adapter: start netcoredbg: %w", err)
	}
	p := &procRWC{r: stdout, w: stdin, cmd: cmd}
	b.mu.Lock()
	b.stream = p
	b.mu.Unlock()
	return p, nil
}

// Close terminates the spawned netcoredbg process idempotently.
func (b *NetCoreDbgBackend) Close() error {
	b.mu.Lock()
	p := b.stream
	b.stream = nil
	b.mu.Unlock()
	if p == nil {
		return nil
	}
	return p.Close()
}

// AdapterID returns the DAP adapter identifier for .NET CoreCLR debugging.
func (*NetCoreDbgBackend) AdapterID() string { return "coreclr" }

// LaunchAfterConfiguration reports whether netcoredbg expects launch after configurationDone.
func (*NetCoreDbgBackend) LaunchAfterConfiguration() bool { return false }

// CoreRequestType returns the DAP request command used for core dump requests.
func (*NetCoreDbgBackend) CoreRequestType() string { return "attach" }

// LaunchArgs constructs netcoredbg DAP launch arguments for a built .NET assembly (.dll).
func (b *NetCoreDbgBackend) LaunchArgs(mode, programPath string, stopOnEntry bool, programArgs []string) (map[string]any, error) {
	if mode == "source" && !strings.HasSuffix(strings.ToLower(programPath), ".dll") {
		return nil, fmt.Errorf("adapter: netcoredbg does not support 'source' mode; build with 'dotnet build -c Debug' and pass the .dll in 'binary' mode")
	}
	if mode != "binary" && mode != "dll" && !strings.HasSuffix(strings.ToLower(programPath), ".dll") {
		return nil, fmt.Errorf("adapter: unsupported launch mode for netcoredbg: %s", mode)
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
		"name":        ".NET Launch",
		"type":        "coreclr",
		"request":     "launch",
		"program":     absProgram,
		"cwd":         cwd,
		"stopAtEntry": stopOnEntry,
		"console":     "internalConsole",
	}
	if len(b.Env) > 0 {
		args["env"] = cloneEnv(b.Env)
	}
	if len(programArgs) > 0 {
		args["args"] = programArgs
	}
	return args, nil
}

// AttachArgs constructs netcoredbg DAP attach arguments for a live .NET process ID.
func (*NetCoreDbgBackend) AttachArgs(processID int, _ string, _ bool) (map[string]any, error) {
	if processID <= 0 {
		return nil, fmt.Errorf("adapter: attach requires processId > 0")
	}
	return map[string]any{
		"name":      ".NET Attach",
		"type":      "coreclr",
		"request":   "attach",
		"processId": processID,
	}, nil
}

// CoreArgs reports that netcoredbg does not directly debug core dumps.
func (*NetCoreDbgBackend) CoreArgs(_, _ string) (map[string]any, error) {
	return nil, fmt.Errorf("adapter: netcoredbg does not support core dump debugging directly; use dotnet-dump or gdb/lldb")
}
