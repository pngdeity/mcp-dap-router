package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

// DebugpyBackend runs Microsoft's debugpy DAP adapter (`python -m debugpy.adapter`)
// over stdio, or connects directly to a remote `debugpy.listen` / subprocess
// `startDebugging` endpoint when RemoteAddr is set.
type DebugpyBackend struct {
	PythonPath string
	Cwd        string
	Env        map[string]string
	RemoteAddr string
	JustMyCode *bool

	mu     sync.Mutex
	stream *procRWC
}

var (
	_ Backend              = (*DebugpyBackend)(nil)
	_ ChildBackendProvider = (*DebugpyBackend)(nil)
)

// ResolveDebugpyPython locates a Python interpreter with debugpy installed,
// preferring explicit config, DEBUGPY_PYTHON, repo-local bin/debugpy-venv,
// and finally PATH interpreters that can import debugpy.
func ResolveDebugpyPython(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if env := os.Getenv("DEBUGPY_PYTHON"); env != "" {
		return env, nil
	}
	if cand, ok := walkUpForFile("bin", "debugpy-venv", "bin", "python"); ok {
		return cand, nil
	}
	for _, name := range []string{"python3", "python"} {
		p, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		if probeDebugpy(p) {
			return p, nil
		}
	}
	return "", fmt.Errorf("adapter: debugpy not found; set pythonPath, DEBUGPY_PYTHON, or install debugpy into bin/debugpy-venv")
}

func probeDebugpy(pythonPath string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	// #nosec G204 -- pythonPath is resolved via PATH to check whether debugpy is importable.
	return exec.CommandContext(ctx, pythonPath, "-c", "import debugpy").Run() == nil
}

// Spawn either dials RemoteAddr directly (remote attach or subprocess child) or
// starts `<python> -m debugpy.adapter` over stdio.
func (b *DebugpyBackend) Spawn(ctx context.Context, stderr io.Writer) (io.ReadWriteCloser, error) {
	if b.RemoteAddr != "" {
		dialer := net.Dialer{Timeout: 5 * time.Second}
		conn, err := dialer.DialContext(ctx, "tcp", b.RemoteAddr)
		if err != nil {
			return nil, fmt.Errorf("adapter: dial remote debugpy %s: %w", b.RemoteAddr, err)
		}
		p := &procRWC{conn: conn}
		b.mu.Lock()
		b.stream = p
		b.mu.Unlock()
		return p, nil
	}
	pyPath, err := ResolveDebugpyPython(b.PythonPath)
	if err != nil {
		return nil, err
	}
	// #nosec G204 -- pyPath is a user-configured or repo-local Python interpreter running debugpy.adapter.
	// Use context.Background() so child lifetime is owned by Close(), not the RPC timeout.
	cmd := exec.CommandContext(context.Background(), pyPath, "-m", "debugpy.adapter")
	if stderr == nil {
		stderr = io.Discard
	}
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("adapter: debugpy stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("adapter: debugpy stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("adapter: start debugpy: %w", err)
	}
	p := &procRWC{r: stdout, w: stdin, cmd: cmd}
	b.mu.Lock()
	b.stream = p
	b.mu.Unlock()
	return p, nil
}

// ChildBackend constructs a TCP-connected DebugpyBackend for a `startDebugging`
// subprocess notification carrying `configuration.connect.{host,port}`.
func (*DebugpyBackend) ChildBackend(cfg map[string]any) (Backend, error) {
	rawConn, ok := cfg["connect"]
	if !ok {
		return nil, fmt.Errorf("adapter: debugpy startDebugging missing connect object")
	}
	connMap, ok := rawConn.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("adapter: debugpy startDebugging connect is not an object")
	}
	host, _ := connMap["host"].(string)
	if host == "" {
		host = "127.0.0.1"
	}
	portStr, err := parsePortString(connMap["port"])
	if err != nil {
		return nil, fmt.Errorf("adapter: debugpy startDebugging invalid port: %w", err)
	}
	return &DebugpyBackend{
		RemoteAddr: net.JoinHostPort(host, portStr),
	}, nil
}

func parsePortString(v any) (string, error) {
	var n int64
	switch p := v.(type) {
	case float64:
		n = int64(p)
	case int:
		n = int64(p)
	case int64:
		n = p
	case json.Number:
		parsed, err := p.Int64()
		if err != nil {
			return "", err
		}
		n = parsed
	case string:
		parsed, err := strconv.ParseInt(p, 10, 64)
		if err != nil {
			return "", err
		}
		n = parsed
	default:
		return "", fmt.Errorf("unexpected port type %T", v)
	}
	if n <= 0 || n > 65535 {
		return "", fmt.Errorf("port %d out of range 1..65535", n)
	}
	return strconv.FormatInt(n, 10), nil
}

// Close closes the debugpy transport and terminates any spawned process idempotently.
func (b *DebugpyBackend) Close() error {
	b.mu.Lock()
	p := b.stream
	b.stream = nil
	b.mu.Unlock()
	if p == nil {
		return nil
	}
	return p.Close()
}

// AdapterID returns the DAP adapter identifier for debugpy.
func (*DebugpyBackend) AdapterID() string { return "debugpy" }

// LaunchAfterConfiguration reports whether debugpy expects launch after configurationDone.
func (*DebugpyBackend) LaunchAfterConfiguration() bool { return false }

// CoreRequestType returns the DAP request command used for debugpy.
func (*DebugpyBackend) CoreRequestType() string { return "launch" }

func (b *DebugpyBackend) justMyCode() bool {
	if b.JustMyCode != nil {
		return *b.JustMyCode
	}
	return true
}

// LaunchArgs constructs debugpy launch arguments for a Python script or module.
func (b *DebugpyBackend) LaunchArgs(mode, programPath string, stopOnEntry bool, programArgs []string) (map[string]any, error) {
	args := map[string]any{
		"request":     "launch",
		"console":     "internalConsole",
		"stopOnEntry": stopOnEntry,
		"subProcess":  true,
		"justMyCode":  b.justMyCode(),
	}
	switch mode {
	case "source", "binary":
		absProgram, err := filepath.Abs(programPath)
		if err != nil {
			return nil, fmt.Errorf("adapter: abs path %q: %w", programPath, err)
		}
		args["program"] = absProgram
		cwd := b.Cwd
		if cwd == "" {
			cwd = filepath.Dir(absProgram)
		}
		args["cwd"] = cwd
	case "module":
		args["module"] = programPath
		if b.Cwd != "" {
			args["cwd"] = b.Cwd
		}
	default:
		return nil, fmt.Errorf("adapter: unsupported launch mode for debugpy: %s", mode)
	}
	if len(b.Env) > 0 {
		args["env"] = cloneEnv(b.Env)
	}
	if len(programArgs) > 0 {
		args["args"] = programArgs
	}
	return args, nil
}

// AttachArgs constructs debugpy attach arguments for a remote listener or local PID.
func (b *DebugpyBackend) AttachArgs(processID int, _ string, _ bool) (map[string]any, error) {
	if b.RemoteAddr != "" && processID <= 0 {
		return map[string]any{
			"request":    "attach",
			"justMyCode": b.justMyCode(),
		}, nil
	}
	if processID <= 0 {
		return nil, fmt.Errorf("adapter: debugpy attach requires processId > 0 or remote host/port")
	}
	return map[string]any{
		"request":    "attach",
		"processId":  processID,
		"justMyCode": b.justMyCode(),
	}, nil
}

// CoreArgs reports that debugpy does not support core dump debugging.
func (*DebugpyBackend) CoreArgs(_, _ string) (map[string]any, error) {
	return nil, fmt.Errorf("adapter: debugpy does not support core dump debugging")
}
