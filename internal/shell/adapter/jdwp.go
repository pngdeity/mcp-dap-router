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

// JDWPBackend runs the standalone jdwp-dap DAP server over stdio for debugging
// Java, Kotlin, Scala, Clojure, and other JVM targets speaking JDWP.
type JDWPBackend struct {
	JDWPDAPPath string
	JavaPath    string // optional java executable override passed to DAP launch
	Cwd         string
	Env         map[string]string
	SourcePaths []string
	Host        string
	Port        int
	RemoteAddr  string // optional host:port JDWP attach target
	JVMArgs     []string

	mu     sync.Mutex
	stream *procRWC
}

var _ Backend = (*JDWPBackend)(nil)

// ResolveJDWPDAPPath locates the jdwp-dap binary using explicit configuration,
// JDWP_DAP_PATH, PATH, or a repo-local bin/jdwp-dap install.
func ResolveJDWPDAPPath(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if env := os.Getenv("JDWP_DAP_PATH"); env != "" {
		return env, nil
	}
	if p, err := exec.LookPath("jdwp-dap"); err == nil {
		return p, nil
	}
	if cand, ok := walkUpForFile("bin", "jdwp-dap"); ok {
		return cand, nil
	}
	return "", fmt.Errorf("adapter: jdwp-dap not found; set jdwpDapPath, JDWP_DAP_PATH, install on PATH, or run go install github.com/pngdeity/jdwp-dap/cmd/jdwp-dap@latest")
}

// Spawn launches jdwp-dap over stdio.
func (b *JDWPBackend) Spawn(_ context.Context, stderr io.Writer) (io.ReadWriteCloser, error) {
	binPath, err := ResolveJDWPDAPPath(b.JDWPDAPPath)
	if err != nil {
		return nil, err
	}
	// #nosec G204 -- binPath is a user-configured or PATH-resolved jdwp-dap executable.
	// Use context.Background() so child lifetime is owned by Close(), not the RPC timeout.
	cmd := exec.CommandContext(context.Background(), binPath)
	if stderr == nil {
		stderr = io.Discard
	}
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("adapter: jdwp-dap stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("adapter: jdwp-dap stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("adapter: start jdwp-dap: %w", err)
	}
	p := &procRWC{r: stdout, w: stdin, cmd: cmd}
	b.mu.Lock()
	b.stream = p
	b.mu.Unlock()
	return p, nil
}

// Close terminates the spawned jdwp-dap process idempotently.
func (b *JDWPBackend) Close() error {
	b.mu.Lock()
	p := b.stream
	b.stream = nil
	b.mu.Unlock()
	if p == nil {
		return nil
	}
	return p.Close()
}

// AdapterID returns the DAP adapter identifier for JVM/JDWP.
func (*JDWPBackend) AdapterID() string { return "java" }

// LaunchAfterConfiguration reports whether jdwp-dap expects launch after configurationDone.
func (*JDWPBackend) LaunchAfterConfiguration() bool { return false }

// CoreRequestType returns the DAP request command used for core dump requests.
func (*JDWPBackend) CoreRequestType() string { return "launch" }

// LaunchArgs constructs jdwp-dap DAP launch arguments for a .jar, .class, or mainClass.
func (b *JDWPBackend) LaunchArgs(mode, programPath string, stopOnEntry bool, programArgs []string) (map[string]any, error) {
	if mode != "source" && mode != "binary" && mode != "test" {
		return nil, fmt.Errorf("adapter: unsupported launch mode for java: %s (expected source, binary, or test)", mode)
	}
	cwd := b.Cwd
	args := map[string]any{
		"stopOnEntry": stopOnEntry,
	}

	switch {
	case strings.HasSuffix(programPath, ".jar"):
		absJar, err := filepath.Abs(programPath)
		if err != nil {
			return nil, fmt.Errorf("adapter: abs path %q: %w", programPath, err)
		}
		if cwd == "" {
			cwd = filepath.Dir(absJar)
		}
		args["jar"] = absJar
	case strings.HasSuffix(programPath, ".class"):
		absClass, err := filepath.Abs(programPath)
		if err != nil {
			return nil, fmt.Errorf("adapter: abs path %q: %w", programPath, err)
		}
		cpDir := filepath.Dir(absClass)
		if cwd == "" {
			cwd = cpDir
		}
		args["classpath"] = cpDir
		args["mainClass"] = strings.TrimSuffix(filepath.Base(absClass), ".class")
	default:
		if cwd == "" {
			var err error
			cwd, err = filepath.Abs(".")
			if err != nil {
				return nil, fmt.Errorf("adapter: resolve cwd: %w", err)
			}
		}
		mainClass := programPath
		if filepath.IsAbs(programPath) {
			if rel, err := filepath.Rel(cwd, programPath); err == nil && !strings.HasPrefix(rel, "..") {
				mainClass = strings.ReplaceAll(rel, string(filepath.Separator), ".")
			}
		}
		args["classpath"] = cwd
		args["mainClass"] = mainClass
	}

	args["cwd"] = cwd
	sourcePaths := make([]string, 0, len(b.SourcePaths)+1)
	if cwd != "" {
		sourcePaths = append(sourcePaths, cwd)
	}
	sourcePaths = append(sourcePaths, b.SourcePaths...)
	if len(sourcePaths) > 0 {
		args["sourcePaths"] = sourcePaths
	}
	if b.JavaPath != "" {
		args["javaPath"] = b.JavaPath
	}
	if len(b.JVMArgs) > 0 {
		args["jvmArgs"] = b.JVMArgs
	}
	if len(b.Env) > 0 {
		args["env"] = cloneEnv(b.Env)
	}
	if len(programArgs) > 0 {
		args["args"] = programArgs
	}
	return args, nil
}

// AttachArgs constructs jdwp-dap DAP attach arguments for a host:port JDWP socket.
func (b *JDWPBackend) AttachArgs(_ int, _ string, stopOnEntry bool) (map[string]any, error) {
	args := map[string]any{
		"stopOnEntry": stopOnEntry,
	}
	var host string
	var port int
	switch {
	case b.RemoteAddr != "":
		h, portStr, err := net.SplitHostPort(b.RemoteAddr)
		if err != nil {
			return nil, fmt.Errorf("adapter: invalid jdwp attach target %q: %w", b.RemoteAddr, err)
		}
		p, err := strconv.Atoi(portStr)
		if err != nil || p <= 0 || p > 65535 {
			return nil, fmt.Errorf("adapter: invalid jdwp attach port %q", portStr)
		}
		host, port = h, p
	case b.Port > 0:
		host, port = b.Host, b.Port
	default:
		return nil, fmt.Errorf("adapter: java/jdwp attach requires host/port or target (JVM must be started with -agentlib:jdwp=...)")
	}
	if host == "" {
		host = "127.0.0.1"
	}
	args["host"] = host
	args["port"] = port
	sourcePaths := make([]string, 0, len(b.SourcePaths)+1)
	if b.Cwd != "" {
		sourcePaths = append(sourcePaths, b.Cwd)
	}
	sourcePaths = append(sourcePaths, b.SourcePaths...)
	if len(sourcePaths) > 0 {
		args["sourcePaths"] = sourcePaths
	}
	return args, nil
}

// CoreArgs reports that the JDWP backend does not support core dump debugging.
func (*JDWPBackend) CoreArgs(_, _ string) (map[string]any, error) {
	return nil, fmt.Errorf("adapter: java/jdwp backend does not support core dump debugging")
}
