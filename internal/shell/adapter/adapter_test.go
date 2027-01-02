package adapter

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestDelveListenAddress(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", "127.0.0.1:0", false},
		{"0", "127.0.0.1:0", false},
		{":0", "127.0.0.1:0", false},
		{"4567", "127.0.0.1:4567", false},
		{"0.0.0.0:4567", "", true},
		{"99999", "", true},
		{"abc", "", true},
	}
	for _, tc := range cases {
		got, err := delveListenAddress(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("delveListenAddress(%q) err=%v wantErr=%v", tc.in, err, tc.wantErr)
			continue
		}
		if got != tc.want {
			t.Errorf("delveListenAddress(%q)=%q want %q", tc.in, got, tc.want)
		}
	}
}

func TestGDBBackendArgsAndVersionOrdering(t *testing.T) {
	g := &GDBBackend{}
	if _, err := g.LaunchArgs("source", "/a.c", false, nil); err == nil {
		t.Fatal("expected source mode error for gdb")
	}
	args, err := g.LaunchArgs("binary", "/a.out", true, []string{"x"})
	if err != nil {
		t.Fatalf("LaunchArgs: %v", err)
	}
	if args["program"] != "/a.out" || args["stopAtBeginningOfMainSubprogram"] != true {
		t.Fatalf("unexpected LaunchArgs: %#v", args)
	}
	if g.CoreRequestType() != "attach" {
		t.Fatalf("expected CoreRequestType attach, got %s", g.CoreRequestType())
	}
	attach, err := g.AttachArgs(42, "/a.out", true)
	if err != nil || !reflect.DeepEqual(attach, map[string]any{"pid": 42, "program": "/a.out"}) {
		t.Fatalf("unexpected AttachArgs: %#v err=%v", attach, err)
	}

	g.majorVer = 15
	if !g.LaunchAfterConfiguration() {
		t.Fatal("expected GDB 15 LaunchAfterConfiguration=true")
	}
	g.majorVer = 16
	if g.LaunchAfterConfiguration() {
		t.Fatal("expected GDB 16 LaunchAfterConfiguration=false")
	}
	g.majorVer = 18
	if g.LaunchAfterConfiguration() {
		t.Fatal("expected GDB 18 LaunchAfterConfiguration=false")
	}
	if err := g.Close(); err != nil {
		t.Fatalf("Close before Spawn should be nil, got %v", err)
	}
}

func TestBashBackendModes(t *testing.T) {
	node := &BashBackend{}
	if _, err := node.Spawn(context.Background(), io.Discard); err == nil {
		t.Fatal("expected error when neither BinaryPath nor AdapterPath is set")
	}
	args, err := node.LaunchArgs("source", "/s.sh", true, []string{"a"})
	if err != nil {
		t.Fatalf("node LaunchArgs: %v", err)
	}
	if args["type"] != "bashdb" || args["pathBash"] != "/bin/bash" || args["stopOnEntry"] != true {
		t.Fatalf("unexpected node LaunchArgs: %#v", args)
	}
	if _, err := node.CoreArgs("/s.sh", "/c"); err == nil {
		t.Fatal("expected core error")
	}
	if _, err := node.AttachArgs(1, "", false); err == nil {
		t.Fatal("expected attach error")
	}

	goAdapter := &BashBackend{BinaryPath: "/usr/local/bin/shell-debug-adapter"}
	goArgs, err := goAdapter.LaunchArgs("source", "/s.sh", false, nil)
	if err != nil {
		t.Fatalf("goAdapter LaunchArgs: %v", err)
	}
	if goArgs["type"] != "bash" || goArgs["stopOnEntry"] != false {
		t.Fatalf("unexpected goAdapter LaunchArgs: %#v", goArgs)
	}

	dir := t.TempDir()
	bad := filepath.Join(dir, "nope.js")
	node.AdapterPath = bad
	if _, err := node.Spawn(context.Background(), io.Discard); err == nil || !strings.Contains(err.Error(), "invalid bash adapter path") {
		t.Fatalf("expected invalid path error, got %v", err)
	}
}

func TestPrepareGDBLog(t *testing.T) {
	priv := filepath.Join(t.TempDir(), "priv")
	if err := os.Mkdir(priv, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := prepareGDBLog(filepath.Join(priv, "dap.log")); err != nil {
		t.Fatalf("expected valid log path, got %v", err)
	}
	if err := prepareGDBLog("relative.log"); err == nil {
		t.Fatal("expected relative path rejected")
	}
	if err := prepareGDBLog(filepath.Join(priv, "bad;name.log")); err == nil {
		t.Fatal("expected metachar path rejected")
	}
}

func TestPipeBackendIdempotentClose(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c2.Close()
	closed := 0
	p := &PipeBackend{
		RWC: c1,
		OnClose: func() error {
			closed++
			return nil
		},
	}
	if _, err := p.Spawn(context.Background(), io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if closed != 1 {
		t.Fatalf("expected OnClose called once, got %d", closed)
	}
}

func TestNetCoreDbgBackendArgsAndResolution(t *testing.T) {
	b := &NetCoreDbgBackend{}
	if b.AdapterID() != "coreclr" {
		t.Fatalf("expected AdapterID coreclr, got %s", b.AdapterID())
	}
	if b.LaunchAfterConfiguration() {
		t.Fatal("expected LaunchAfterConfiguration=false")
	}
	if b.CoreRequestType() != "attach" {
		t.Fatalf("expected CoreRequestType attach, got %s", b.CoreRequestType())
	}
	if _, err := b.LaunchArgs("source", "/tmp/Program.cs", false, nil); err == nil {
		t.Fatal("expected source mode error for .cs file")
	}
	args, err := b.LaunchArgs("binary", "/tmp/app/HelloWorld.dll", true, []string{"arg1"})
	if err != nil {
		t.Fatalf("LaunchArgs: %v", err)
	}
	if args["type"] != "coreclr" || args["program"] != "/tmp/app/HelloWorld.dll" || args["cwd"] != "/tmp/app" || args["stopAtEntry"] != true {
		t.Fatalf("unexpected LaunchArgs: %#v", args)
	}
	if _, err := b.AttachArgs(0, "", false); err == nil {
		t.Fatal("expected error for invalid pid")
	}
	attach, err := b.AttachArgs(1234, "", false)
	if err != nil || attach["processId"] != 1234 || attach["type"] != "coreclr" {
		t.Fatalf("unexpected AttachArgs: %#v err=%v", attach, err)
	}
	if _, err := b.CoreArgs("/tmp/app/HelloWorld.dll", "/tmp/core"); err == nil {
		t.Fatal("expected core dump unsupported error")
	}
	got, err := ResolveNetCoreDbgPath("/custom/netcoredbg")
	if err != nil || got != "/custom/netcoredbg" {
		t.Fatalf("ResolveNetCoreDbgPath explicit: got=%q err=%v", got, err)
	}
	t.Setenv("NETCOREDBG_PATH", "/env/netcoredbg")
	got, err = ResolveNetCoreDbgPath("")
	if err != nil || got != "/env/netcoredbg" {
		t.Fatalf("ResolveNetCoreDbgPath env: got=%q err=%v", got, err)
	}
}

func TestBackendCwdOverridesAndResolveDelvePath(t *testing.T) {
	const customCwd = "/tmp/custom-workdir"

	g := &GDBBackend{Cwd: customCwd}
	gArgs, err := g.LaunchArgs("binary", "/a.out", false, nil)
	if err != nil || gArgs["cwd"] != customCwd {
		t.Fatalf("GDB Cwd: got=%#v err=%v", gArgs, err)
	}

	d := &DelveBackend{Cwd: customCwd}
	dArgs, err := d.LaunchArgs("binary", "/app", false, nil)
	if err != nil || dArgs["cwd"] != customCwd {
		t.Fatalf("Delve Cwd: got=%#v err=%v", dArgs, err)
	}

	bNode := &BashBackend{Cwd: customCwd}
	bnArgs, err := bNode.LaunchArgs("source", "/s.sh", false, nil)
	if err != nil || bnArgs["cwd"] != customCwd {
		t.Fatalf("Bash node Cwd: got=%#v err=%v", bnArgs, err)
	}

	bGo := &BashBackend{BinaryPath: "/mock/sda", Cwd: customCwd}
	bgArgs, err := bGo.LaunchArgs("source", "/s.sh", false, nil)
	if err != nil || bgArgs["cwd"] != customCwd {
		t.Fatalf("Bash go Cwd: got=%#v err=%v", bgArgs, err)
	}

	n := &NetCoreDbgBackend{Cwd: customCwd}
	nArgs, err := n.LaunchArgs("binary", "/tmp/app/HelloWorld.dll", false, nil)
	if err != nil || nArgs["cwd"] != customCwd {
		t.Fatalf("NetCoreDbg Cwd: got=%#v err=%v", nArgs, err)
	}

	p := &PipeBackend{Cwd: customCwd}
	pArgs, err := p.LaunchArgs("binary", "/app", false, nil)
	if err != nil || pArgs["cwd"] != customCwd {
		t.Fatalf("PipeBackend Cwd: got=%#v err=%v", pArgs, err)
	}

	got, err := ResolveDelvePath("/custom/dlv")
	if err != nil || got != "/custom/dlv" {
		t.Fatalf("ResolveDelvePath explicit: got=%q err=%v", got, err)
	}
	t.Setenv("DELVE_PATH", "/env/dlv")
	got, err = ResolveDelvePath("")
	if err != nil || got != "/env/dlv" {
		t.Fatalf("ResolveDelvePath env: got=%q err=%v", got, err)
	}
}

func TestBackendEnvAndRemoteAttach(t *testing.T) {
	t.Setenv("MCP_DAP_BASE_ENV", "inherited")
	overrides := map[string]string{"FOO": "bar"}

	g := &GDBBackend{Env: overrides, Target: "127.0.0.1:1234"}
	gLaunch, err := g.LaunchArgs("binary", "/a.out", false, nil)
	if err != nil {
		t.Fatalf("GDB LaunchArgs: %v", err)
	}
	gEnv, ok := gLaunch["env"].(map[string]string)
	if !ok || gEnv["FOO"] != "bar" || gEnv["MCP_DAP_BASE_ENV"] != "inherited" {
		t.Fatalf("expected GDB env merge to preserve inherited env, got %#v", gLaunch["env"])
	}
	gAttach, err := g.AttachArgs(0, "/a.out", false)
	if err != nil || gAttach["target"] != "127.0.0.1:1234" || gAttach["pid"] != nil {
		t.Fatalf("unexpected GDB remote attach args: %#v err=%v", gAttach, err)
	}

	d := &DelveBackend{Env: overrides, RemoteAddr: "127.0.0.1:2345"}
	dLaunch, err := d.LaunchArgs("binary", "/app", false, nil)
	if err != nil {
		t.Fatalf("Delve LaunchArgs: %v", err)
	}
	if dEnv, ok := dLaunch["env"].(map[string]string); !ok || dEnv["FOO"] != "bar" {
		t.Fatalf("unexpected Delve env: %#v", dLaunch["env"])
	}
	dAttach, err := d.AttachArgs(0, "/app", true)
	if err != nil || dAttach["mode"] != "remote" || dAttach["processId"] != nil {
		t.Fatalf("unexpected Delve remote attach args: %#v err=%v", dAttach, err)
	}

	bGo := &BashBackend{BinaryPath: "/mock/sda", Env: overrides}
	bgLaunch, err := bGo.LaunchArgs("source", "/s.sh", false, nil)
	if err != nil {
		t.Fatalf("Bash go LaunchArgs: %v", err)
	}
	if bEnv, ok := bgLaunch["env"].(map[string]string); !ok || bEnv["FOO"] != "bar" {
		t.Fatalf("unexpected Bash go env: %#v", bgLaunch["env"])
	}

	bNode := &BashBackend{Env: overrides}
	bnLaunch, err := bNode.LaunchArgs("source", "/s.sh", false, nil)
	if err != nil {
		t.Fatalf("Bash node LaunchArgs: %v", err)
	}
	if bEnv, ok := bnLaunch["env"].(map[string]string); !ok || bEnv["FOO"] != "bar" {
		t.Fatalf("unexpected Bash node env: %#v", bnLaunch["env"])
	}

	ncd := &NetCoreDbgBackend{Env: overrides}
	nLaunch, err := ncd.LaunchArgs("binary", "/tmp/app/HelloWorld.dll", false, nil)
	if err != nil {
		t.Fatalf("NetCoreDbg LaunchArgs: %v", err)
	}
	if nEnv, ok := nLaunch["env"].(map[string]string); !ok || nEnv["FOO"] != "bar" {
		t.Fatalf("unexpected NetCoreDbg env: %#v", nLaunch["env"])
	}

	// Verify DelveBackend.Spawn dials RemoteAddr directly without spawning dlv.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	accepted := make(chan struct{}, 1)
	go func() {
		conn, aerr := ln.Accept()
		if aerr == nil {
			accepted <- struct{}{}
			_ = conn.Close()
		}
	}()
	remote := &DelveBackend{RemoteAddr: ln.Addr().String()}
	rwc, err := remote.Spawn(context.Background(), io.Discard)
	if err != nil {
		t.Fatalf("Delve remote Spawn: %v", err)
	}
	defer rwc.Close()
	<-accepted
}

func TestLLDBDebugpyAndJSDebugBackends(t *testing.T) {
	overrides := map[string]string{"FOO": "bar"}

	// LLDBBackend
	lldb := &LLDBBackend{Cwd: "/work", Env: overrides, Target: "127.0.0.1:4321"}
	if lldb.AdapterID() != "lldb-dap" || lldb.LaunchAfterConfiguration() || lldb.CoreRequestType() != "attach" {
		t.Fatalf("unexpected LLDB metadata")
	}
	if _, err := lldb.LaunchArgs("source", "/a.c", false, nil); err == nil {
		t.Fatal("expected source mode error for lldb-dap")
	}
	lLaunch, err := lldb.LaunchArgs("binary", "/a.out", true, []string{"--flag"})
	if err != nil {
		t.Fatalf("LLDB LaunchArgs: %v", err)
	}
	if lLaunch["program"] != "/a.out" || lLaunch["cwd"] != "/work" || lLaunch["stopOnEntry"] != true {
		t.Fatalf("unexpected LLDB LaunchArgs: %#v", lLaunch)
	}
	if lEnv, ok := lLaunch["env"].(map[string]string); !ok || lEnv["FOO"] != "bar" {
		t.Fatalf("unexpected LLDB env: %#v", lLaunch["env"])
	}
	lRemoteAttach, err := lldb.AttachArgs(0, "/a.out", true)
	if err != nil || !reflect.DeepEqual(lRemoteAttach["attachCommands"], []string{"gdb-remote 127.0.0.1:4321"}) {
		t.Fatalf("unexpected LLDB remote AttachArgs: %#v err=%v", lRemoteAttach, err)
	}
	lPIDAttach, err := lldb.AttachArgs(55, "/a.out", false)
	if err != nil || lPIDAttach["pid"] != 55 {
		t.Fatalf("unexpected LLDB PID AttachArgs: %#v err=%v", lPIDAttach, err)
	}
	lCore, err := lldb.CoreArgs("/a.out", "/tmp/core")
	if err != nil || lCore["coreFile"] != "/tmp/core" || lCore["program"] != "/a.out" {
		t.Fatalf("unexpected LLDB CoreArgs: %#v err=%v", lCore, err)
	}
	if got, err := ResolveLLDBDAPPath("/custom/lldb-dap"); err != nil || got != "/custom/lldb-dap" {
		t.Fatalf("ResolveLLDBDAPPath explicit: %q %v", got, err)
	}
	t.Setenv("LLDB_DAP_PATH", "/env/lldb-dap")
	if got, err := ResolveLLDBDAPPath(""); err != nil || got != "/env/lldb-dap" {
		t.Fatalf("ResolveLLDBDAPPath env: %q %v", got, err)
	}

	// DebugpyBackend
	py := &DebugpyBackend{Cwd: "/pywork", Env: overrides}
	if py.AdapterID() != "debugpy" || py.LaunchAfterConfiguration() {
		t.Fatalf("unexpected Debugpy metadata")
	}
	pyLaunch, err := py.LaunchArgs("source", "/pywork/app.py", true, []string{"x"})
	if err != nil {
		t.Fatalf("Debugpy LaunchArgs source: %v", err)
	}
	if pyLaunch["console"] != "internalConsole" || pyLaunch["subProcess"] != true || pyLaunch["justMyCode"] != true {
		t.Fatalf("unexpected Debugpy LaunchArgs: %#v", pyLaunch)
	}
	pyMod, err := py.LaunchArgs("module", "pytest", false, []string{"-q"})
	if err != nil || pyMod["module"] != "pytest" {
		t.Fatalf("unexpected Debugpy LaunchArgs module: %#v err=%v", pyMod, err)
	}
	if _, err := py.CoreArgs("/a.py", "/c"); err == nil {
		t.Fatal("expected core error for debugpy")
	}
	child, err := py.ChildBackend(map[string]any{
		"connect": map[string]any{"host": "127.0.0.1", "port": float64(5678)},
	})
	if err != nil {
		t.Fatalf("Debugpy ChildBackend: %v", err)
	}
	pyChild, ok := child.(*DebugpyBackend)
	if !ok || pyChild.RemoteAddr != "127.0.0.1:5678" {
		t.Fatalf("unexpected Debugpy child backend: %#v", child)
	}
	cAttach, err := pyChild.AttachArgs(0, "", false)
	if err != nil || cAttach["request"] != "attach" {
		t.Fatalf("unexpected Debugpy remote AttachArgs: %#v err=%v", cAttach, err)
	}
	if _, err := py.ChildBackend(map[string]any{}); err == nil {
		t.Fatal("expected error for missing connect in Debugpy ChildBackend")
	}
	if _, err := py.ChildBackend(map[string]any{"connect": map[string]any{"port": 99999}}); err == nil {
		t.Fatal("expected error for out-of-range port in Debugpy ChildBackend")
	}

	// JSDebugBackend
	js := &JSDebugBackend{Cwd: "/jswork", Env: overrides, InspectHost: "127.0.0.1", InspectPort: 9229}
	if js.AdapterID() != "pwa-node" || !js.DelegatesToChild() || js.LaunchAfterConfiguration() {
		t.Fatalf("unexpected JSDebug metadata")
	}
	jsLaunch, err := js.LaunchArgs("source", "/jswork/index.js", true, []string{"a"})
	if err != nil {
		t.Fatalf("JSDebug LaunchArgs: %v", err)
	}
	if jsLaunch["type"] != "pwa-node" || jsLaunch["sourceMaps"] != true || jsLaunch["console"] != "internalConsole" || jsLaunch["outputCapture"] != "std" {
		t.Fatalf("unexpected JSDebug LaunchArgs: %#v", jsLaunch)
	}
	jsAttach, err := js.AttachArgs(0, "", false)
	if err != nil || jsAttach["address"] != "127.0.0.1" || jsAttach["port"] != 9229 {
		t.Fatalf("unexpected JSDebug remote AttachArgs: %#v err=%v", jsAttach, err)
	}
	jsRemote := &JSDebugBackend{RemoteAddr: "127.0.0.1:9230"}
	jsRemAttach, err := jsRemote.AttachArgs(0, "", false)
	if err != nil || jsRemAttach["address"] != "127.0.0.1" || jsRemAttach["port"] != 9230 {
		t.Fatalf("unexpected JSDebug RemoteAddr AttachArgs: %#v err=%v", jsRemAttach, err)
	}
	if _, err := js.CoreArgs("/a.js", "/c"); err == nil {
		t.Fatal("expected core error for js-debug")
	}
	if _, err := js.ChildBackend(nil); err == nil {
		t.Fatal("expected ChildBackend error when parent has no listenAddr")
	}
	js.listenAddr = "127.0.0.1:41234"
	jsChildRaw, err := js.ChildBackend(nil)
	if err != nil {
		t.Fatalf("JSDebug ChildBackend: %v", err)
	}
	jsChild, ok := jsChildRaw.(*JSDebugBackend)
	if !ok || jsChild.DelegatesToChild() || jsChild.RemoteAddr != "127.0.0.1:41234" {
		t.Fatalf("unexpected JSDebug child backend: %#v", jsChildRaw)
	}
}

func TestBunBackendArgsAndResolution(t *testing.T) {
	b := &BunBackend{BunPath: "/usr/bin/bun", Env: map[string]string{"FOO": "bar"}}
	if b.AdapterID() != "bun" || b.LaunchAfterConfiguration() || b.CoreRequestType() != "launch" {
		t.Fatalf("unexpected BunBackend metadata")
	}
	if _, err := b.LaunchArgs("module", "/app.ts", false, nil); err == nil {
		t.Fatal("expected unsupported mode error for bun")
	}
	srcArgs, err := b.LaunchArgs("source", "/tmp/work/app.ts", true, []string{"--flag"})
	if err != nil {
		t.Fatalf("LaunchArgs source: %v", err)
	}
	if srcArgs["program"] != "/tmp/work/app.ts" || srcArgs["cwd"] != "/tmp/work" || srcArgs["runtime"] != "/usr/bin/bun" || srcArgs["stopOnEntry"] != true {
		t.Fatalf("unexpected source LaunchArgs: %#v", srcArgs)
	}
	if _, hasMode := srcArgs["mode"]; hasMode {
		t.Fatalf("expected source mode omitted so bun-dap auto-detects tests: %#v", srcArgs)
	}
	if env, ok := srcArgs["env"].(map[string]string); !ok || env["FOO"] != "bar" {
		t.Fatalf("unexpected BunBackend env: %#v", srcArgs["env"])
	}

	testArgs, err := b.LaunchArgs("test", "/tmp/work/a.test.ts", false, nil)
	if err != nil || testArgs["mode"] != "test" {
		t.Fatalf("unexpected test LaunchArgs: %#v err=%v", testArgs, err)
	}

	if _, err := b.AttachArgs(1234, "", false); err == nil {
		t.Fatal("expected error when attaching to Bun by PID without URL/port")
	}
	wsAttach, err := (&BunBackend{RemoteURL: "ws://127.0.0.1:6499/abc"}).AttachArgs(0, "", true)
	if err != nil || wsAttach["url"] != "ws://127.0.0.1:6499/abc" || wsAttach["stopOnEntry"] != true {
		t.Fatalf("unexpected ws AttachArgs: %#v err=%v", wsAttach, err)
	}
	hpAttach, err := (&BunBackend{RemoteURL: "127.0.0.1:6500"}).AttachArgs(0, "", false)
	if err != nil || hpAttach["host"] != "127.0.0.1" || hpAttach["port"] != 6500 {
		t.Fatalf("unexpected host:port AttachArgs: %#v err=%v", hpAttach, err)
	}
	portAttach, err := (&BunBackend{InspectPort: 6501}).AttachArgs(0, "", false)
	if err != nil || portAttach["host"] != "127.0.0.1" || portAttach["port"] != 6501 {
		t.Fatalf("unexpected InspectPort AttachArgs: %#v err=%v", portAttach, err)
	}
	if _, err := b.CoreArgs("/app.ts", "/core"); err == nil {
		t.Fatal("expected core error for bun")
	}

	got, err := ResolveBunDAPPath("/custom/bun-dap")
	if err != nil || got != "/custom/bun-dap" {
		t.Fatalf("ResolveBunDAPPath explicit: %q %v", got, err)
	}
	t.Setenv("BUN_DAP_PATH", "/env/bun-dap")
	got, err = ResolveBunDAPPath("")
	if err != nil || got != "/env/bun-dap" {
		t.Fatalf("ResolveBunDAPPath env: %q %v", got, err)
	}
}

func TestJDWPBackendArgsAndResolution(t *testing.T) {
	b := &JDWPBackend{JavaPath: "/usr/bin/java", Cwd: "/tmp/work", Env: map[string]string{"FOO": "bar"}}
	if b.AdapterID() != "java" || b.LaunchAfterConfiguration() || b.CoreRequestType() != "launch" {
		t.Fatalf("unexpected JDWPBackend metadata")
	}
	if _, err := b.LaunchArgs("module", "/app.jar", false, nil); err == nil {
		t.Fatal("expected unsupported mode error for java")
	}
	jarArgs, err := b.LaunchArgs("binary", "/tmp/work/app.jar", true, []string{"--flag"})
	if err != nil || jarArgs["jar"] != "/tmp/work/app.jar" || jarArgs["cwd"] != "/tmp/work" || jarArgs["javaPath"] != "/usr/bin/java" || jarArgs["stopOnEntry"] != true {
		t.Fatalf("unexpected jar LaunchArgs: %#v err=%v", jarArgs, err)
	}
	clsArgs, err := b.LaunchArgs("binary", "/tmp/work/App.class", false, nil)
	if err != nil || clsArgs["classpath"] != "/tmp/work" || clsArgs["mainClass"] != "App" {
		t.Fatalf("unexpected class LaunchArgs: %#v err=%v", clsArgs, err)
	}
	mainArgs, err := b.LaunchArgs("binary", "/tmp/work/App", false, nil)
	if err != nil || mainArgs["classpath"] != "/tmp/work" || mainArgs["mainClass"] != "App" {
		t.Fatalf("unexpected mainClass LaunchArgs: %#v err=%v", mainArgs, err)
	}
	if _, err := b.AttachArgs(1234, "", false); err == nil {
		t.Fatal("expected error when attaching to JDWP by PID without host/port")
	}
	hpAttach, err := (&JDWPBackend{RemoteAddr: "127.0.0.1:5005", SourcePaths: []string{"/src"}}).AttachArgs(0, "", true)
	if err != nil || hpAttach["host"] != "127.0.0.1" || hpAttach["port"] != 5005 || hpAttach["stopOnEntry"] != true {
		t.Fatalf("unexpected RemoteAddr AttachArgs: %#v err=%v", hpAttach, err)
	}
	portAttach, err := (&JDWPBackend{Port: 5006}).AttachArgs(0, "", false)
	if err != nil || portAttach["host"] != "127.0.0.1" || portAttach["port"] != 5006 {
		t.Fatalf("unexpected Port AttachArgs: %#v err=%v", portAttach, err)
	}
	if _, err := b.CoreArgs("/app.jar", "/core"); err == nil {
		t.Fatal("expected core error for java")
	}
	got, err := ResolveJDWPDAPPath("/custom/jdwp-dap")
	if err != nil || got != "/custom/jdwp-dap" {
		t.Fatalf("ResolveJDWPDAPPath explicit: %q %v", got, err)
	}
	t.Setenv("JDWP_DAP_PATH", "/env/jdwp-dap")
	got, err = ResolveJDWPDAPPath("")
	if err != nil || got != "/env/jdwp-dap" {
		t.Fatalf("ResolveJDWPDAPPath env: %q %v", got, err)
	}
}
