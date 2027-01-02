package workflow

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/pngdeity/mcp-dap-router/internal/shell/adapter"
)

const adapterProbeTimeout = 3 * time.Second

// AdapterStatus reports local availability, version, and install guidance for
// one supported DAP backend.
type AdapterStatus struct {
	Name      string   `json:"name"`
	Aliases   []string `json:"aliases,omitempty"`
	Runtimes  string   `json:"runtimes"`
	Available bool     `json:"available"`
	Path      string   `json:"path,omitempty"`
	Version   string   `json:"version,omitempty"`
	Error     string   `json:"error,omitempty"`
	Install   string   `json:"install,omitempty"`
	EnvVars   []string `json:"envVars,omitempty"`
}

// AdaptersResult summarizes local readiness across all supported debug adapters.
type AdaptersResult struct {
	Adapters []AdapterStatus `json:"adapters"`
	Ready    int             `json:"ready"`
	Total    int             `json:"total"`
}

// FormatText renders AdaptersResult cleanly for CLI and chat-mode MCP output.
func (r *AdaptersResult) FormatText() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Debug adapters (%d/%d ready):", r.Ready, r.Total)
	for _, a := range r.Adapters {
		status := "missing"
		if a.Available {
			status = "ok"
		}
		fmt.Fprintf(&b, "\n  [%s] %-7s (%s)", status, a.Name, a.Runtimes)
		if a.Version != "" {
			fmt.Fprintf(&b, " — %s", a.Version)
		}
		if a.Path != "" {
			fmt.Fprintf(&b, " [%s]", a.Path)
		}
		if !a.Available {
			if a.Error != "" {
				fmt.Fprintf(&b, "\n          reason: %s", a.Error)
			}
			if a.Install != "" {
				fmt.Fprintf(&b, "\n          install: %s", a.Install)
			}
		}
	}
	return b.String()
}

// Adapters probes which local debug adapter backends are installed and ready.
func (*Service) Adapters(ctx context.Context) *AdaptersResult {
	return ProbeAdapters(ctx)
}

// ProbeAdapters checks all nine supported DAP backends using the same
// discovery rules as DefaultBackendFactory without mutating state or spawning
// persistent processes.
func ProbeAdapters(ctx context.Context) *AdaptersResult {
	if ctx == nil {
		ctx = context.Background()
	}
	statuses := []AdapterStatus{
		probeGDB(ctx),
		probeLLDB(ctx),
		probeDelve(ctx),
		probePython(ctx),
		probeNode(ctx),
		probeBun(ctx),
		probeDotnet(ctx),
		probeJava(ctx),
		probeBash(ctx),
	}
	ready := 0
	for _, st := range statuses {
		if st.Available {
			ready++
		}
	}
	return &AdaptersResult{
		Adapters: statuses,
		Ready:    ready,
		Total:    len(statuses),
	}
}

func firstNonEmptyLine(raw []byte) string {
	for _, ln := range strings.Split(string(raw), "\n") {
		if t := strings.TrimSpace(ln); t != "" {
			return t
		}
	}
	return ""
}

func runProbeOutput(ctx context.Context, bin string, args ...string) ([]byte, error) {
	pctx, cancel := context.WithTimeout(ctx, adapterProbeTimeout)
	defer cancel()
	// #nosec G204 -- probing locally resolved debug adapter executable for version.
	cmd := exec.CommandContext(pctx, bin, args...)
	return cmd.CombinedOutput()
}

func parseGDBMajor(line string) int {
	// Handles both "GNU gdb (GDB) 14.1" and
	// "GNU gdb (Ubuntu 15.0.50-0ubuntu1) 15.0.50.20240403-git".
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

func probeGDB(ctx context.Context) AdapterStatus {
	st := AdapterStatus{
		Name:     "gdb",
		Runtimes: "C, C++, Rust",
		Install:  "apt install gdb | brew install gdb (GDB 14+ required for native DAP)",
	}
	p, err := exec.LookPath("gdb")
	if err != nil {
		st.Error = "gdb not found in PATH"
		return st
	}
	st.Path = p
	out, err := runProbeOutput(ctx, p, "--version")
	line := firstNonEmptyLine(out)
	st.Version = line
	if err != nil {
		st.Error = fmt.Sprintf("gdb --version failed: %v", err)
		return st
	}
	major := parseGDBMajor(line)
	if major > 0 && major < 14 {
		st.Error = fmt.Sprintf("GDB %d detected; GDB 14+ is required for native DAP (-i dap)", major)
		return st
	}
	st.Available = true
	return st
}

func probeLLDB(ctx context.Context) AdapterStatus {
	st := AdapterStatus{
		Name:     "lldb",
		Aliases:  []string{"lldb-dap"},
		Runtimes: "C, C++, Rust, Swift",
		Install:  "apt install lldb | xcode-select --install (macOS)",
		EnvVars:  []string{"LLDB_DAP_PATH"},
	}
	p, err := adapter.ResolveLLDBDAPPath("")
	if err != nil {
		st.Error = err.Error()
		return st
	}
	st.Path = p
	if out, vErr := runProbeOutput(ctx, p, "--version"); vErr == nil {
		st.Version = firstNonEmptyLine(out)
	}
	st.Available = true
	return st
}

func probeDelve(ctx context.Context) AdapterStatus {
	st := AdapterStatus{
		Name:     "delve",
		Aliases:  []string{"dlv"},
		Runtimes: "Go",
		Install:  "go install github.com/go-delve/delve/cmd/dlv@latest",
		EnvVars:  []string{"DELVE_PATH"},
	}
	p, err := adapter.ResolveDelvePath("")
	if err != nil {
		st.Error = err.Error()
		return st
	}
	st.Path = p
	if out, vErr := runProbeOutput(ctx, p, "version"); vErr == nil {
		for _, ln := range strings.Split(string(out), "\n") {
			t := strings.TrimSpace(ln)
			if strings.HasPrefix(t, "Version:") {
				st.Version = t
				break
			}
		}
		if st.Version == "" {
			st.Version = firstNonEmptyLine(out)
		}
	}
	st.Available = true
	return st
}

func probePython(ctx context.Context) AdapterStatus {
	st := AdapterStatus{
		Name:     "python",
		Aliases:  []string{"debugpy", "py"},
		Runtimes: "Python",
		Install:  "python3 -m pip install debugpy (or uv pip install debugpy)",
		EnvVars:  []string{"DEBUGPY_PYTHON"},
	}
	p, err := adapter.ResolveDebugpyPython("")
	if err != nil {
		st.Error = err.Error()
		return st
	}
	st.Path = p
	if out, vErr := runProbeOutput(ctx, p, "-c", "import debugpy; print('debugpy', debugpy.__version__)"); vErr == nil {
		st.Version = firstNonEmptyLine(out)
	}
	st.Available = true
	return st
}

func probeNode(ctx context.Context) AdapterStatus {
	st := AdapterStatus{
		Name:     "node",
		Aliases:  []string{"js", "javascript", "ts", "typescript", "js-debug", "pwa-node"},
		Runtimes: "Node.js, TypeScript",
		Install:  "install node 20+ and extract js-debug-dap from github.com/microsoft/vscode-js-debug/releases into bin/js-debug",
		EnvVars:  []string{"JS_DEBUG_PATH"},
	}
	jsPath, jsErr := adapter.ResolveJSDebugPath("")
	nodePath, nodeErr := exec.LookPath("node")
	if nodeErr == nil {
		if out, vErr := runProbeOutput(ctx, nodePath, "--version"); vErr == nil {
			st.Version = "node " + firstNonEmptyLine(out)
		}
	}
	if jsErr != nil && nodeErr != nil {
		st.Error = fmt.Sprintf("node not found in PATH; %v", jsErr)
		return st
	}
	if nodeErr != nil {
		st.Path = jsPath
		st.Error = "node not found in PATH"
		return st
	}
	if jsErr != nil {
		st.Path = nodePath
		st.Error = jsErr.Error()
		return st
	}
	st.Path = jsPath
	st.Available = true
	return st
}

func probeBun(ctx context.Context) AdapterStatus {
	st := AdapterStatus{
		Name:     "bun",
		Aliases:  []string{"bun-dap"},
		Runtimes: "Bun, TypeScript, JavaScript",
		Install:  "install bun (https://bun.sh) and bun-dap (go install github.com/pngdeity/bun-dap/cmd/bun-dap@latest)",
		EnvVars:  []string{"BUN_DAP_PATH"},
	}
	dapPath, dapErr := adapter.ResolveBunDAPPath("")
	bunPath, bunErr := exec.LookPath("bun")
	var vers []string
	if bunErr == nil {
		if out, vErr := runProbeOutput(ctx, bunPath, "--version"); vErr == nil {
			vers = append(vers, "bun "+firstNonEmptyLine(out))
		}
	}
	if dapErr == nil {
		if out, vErr := runProbeOutput(ctx, dapPath, "--version"); vErr == nil {
			vers = append(vers, firstNonEmptyLine(out))
		}
	}
	st.Version = strings.Join(vers, ", ")
	if dapErr != nil && bunErr != nil {
		st.Error = fmt.Sprintf("bun not found in PATH; %v", dapErr)
		return st
	}
	if bunErr != nil {
		st.Path = dapPath
		st.Error = "bun not found in PATH"
		return st
	}
	if dapErr != nil {
		st.Path = bunPath
		st.Error = dapErr.Error()
		return st
	}
	st.Path = dapPath
	st.Available = true
	return st
}

func probeJava(ctx context.Context) AdapterStatus {
	st := AdapterStatus{
		Name:     "java",
		Aliases:  []string{"jdwp", "jvm", "kotlin"},
		Runtimes: "Java, Kotlin, JVM (JDWP)",
		Install:  "install a JDK (java) and jdwp-dap (go install github.com/pngdeity/jdwp-dap/cmd/jdwp-dap@latest)",
		EnvVars:  []string{"JDWP_DAP_PATH"},
	}
	dapPath, dapErr := adapter.ResolveJDWPDAPPath("")
	javaPath, javaErr := exec.LookPath("java")
	var vers []string
	if javaErr == nil {
		if out, vErr := runProbeOutput(ctx, javaPath, "-version"); vErr == nil {
			for _, line := range strings.Split(string(out), "\n") {
				line = strings.TrimSpace(line)
				if line != "" && !strings.HasPrefix(line, "NOTE:") {
					vers = append(vers, line)
					break
				}
			}
		}
	}
	if dapErr == nil {
		if out, vErr := runProbeOutput(ctx, dapPath, "--version"); vErr == nil {
			vers = append(vers, firstNonEmptyLine(out))
		}
	}
	st.Version = strings.Join(vers, ", ")
	if dapErr != nil && javaErr != nil {
		st.Error = fmt.Sprintf("java not found in PATH; %v", dapErr)
		return st
	}
	if javaErr != nil {
		st.Path = dapPath
		st.Error = "java not found in PATH"
		return st
	}
	if dapErr != nil {
		st.Path = javaPath
		st.Error = dapErr.Error()
		return st
	}
	st.Path = dapPath
	st.Available = true
	return st
}

func probeDotnet(ctx context.Context) AdapterStatus {
	st := AdapterStatus{
		Name:     "dotnet",
		Aliases:  []string{"netcoredbg", "coreclr", "csharp", "cs"},
		Runtimes: ".NET, C#",
		Install:  "extract netcoredbg from github.com/Samsung/netcoredbg/releases into bin/netcoredbg or PATH",
		EnvVars:  []string{"NETCOREDBG_PATH"},
	}
	p, err := adapter.ResolveNetCoreDbgPath("")
	if err != nil {
		st.Error = err.Error()
		return st
	}
	st.Path = p
	if out, vErr := runProbeOutput(ctx, p, "--version"); vErr == nil {
		st.Version = firstNonEmptyLine(out)
	}
	st.Available = true
	return st
}

func probeBash(_ context.Context) AdapterStatus {
	st := AdapterStatus{
		Name:     "bash",
		Aliases:  []string{"sh"},
		Runtimes: "Bash, sh",
		Install:  "install shell-debug-adapter on PATH or set SHELL_DEBUG_ADAPTER / BASH_DEBUG_ADAPTER",
		EnvVars:  []string{"SHELL_DEBUG_ADAPTER", "BASH_DEBUG_ADAPTER"},
	}
	if env := os.Getenv("SHELL_DEBUG_ADAPTER"); env != "" {
		st.Path = env
		st.Available = true
		return st
	}
	if p, err := exec.LookPath("shell-debug-adapter"); err == nil {
		st.Path = p
		st.Available = true
		return st
	}
	if env := os.Getenv("BASH_DEBUG_ADAPTER"); env != "" {
		if _, err := exec.LookPath("node"); err != nil {
			st.Path = env
			st.Error = "BASH_DEBUG_ADAPTER is set but node was not found in PATH"
			return st
		}
		st.Path = env
		st.Available = true
		return st
	}
	st.Error = "neither shell-debug-adapter nor BASH_DEBUG_ADAPTER found"
	return st
}
