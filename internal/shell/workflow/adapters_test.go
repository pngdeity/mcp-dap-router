package workflow

import (
	"context"
	"strings"
	"testing"
)

func TestParseGDBMajor(t *testing.T) {
	cases := []struct {
		line string
		want int
	}{
		{"GNU gdb (GDB) 13.2", 13},
		{"GNU gdb 14.1", 14},
		{"GNU gdb (Arch Linux) 18.1", 18},
		{"GNU gdb (Ubuntu 15.0.50-0ubuntu1) 15.0.50.20240403-git", 15},
		{"no version here", 0},
	}
	for _, tc := range cases {
		if got := parseGDBMajor(tc.line); got != tc.want {
			t.Errorf("parseGDBMajor(%q) = %d, want %d", tc.line, got, tc.want)
		}
	}
}

func TestProbeAdapters(t *testing.T) {
	res := ProbeAdapters(context.Background())
	if res.Total != 9 || len(res.Adapters) != 9 {
		t.Fatalf("expected 9 adapters, got total=%d len=%d", res.Total, len(res.Adapters))
	}
	if res.Ready < 0 || res.Ready > res.Total {
		t.Fatalf("invalid ready count %d/%d", res.Ready, res.Total)
	}
	seen := make(map[string]bool, len(res.Adapters))
	for _, a := range res.Adapters {
		seen[a.Name] = true
		if a.Runtimes == "" || a.Install == "" {
			t.Errorf("adapter %q missing runtimes or install hint: %+v", a.Name, a)
		}
	}
	for _, want := range []string{"gdb", "lldb", "delve", "python", "node", "bun", "dotnet", "java", "bash"} {
		if !seen[want] {
			t.Errorf("missing expected adapter %q", want)
		}
	}
	txt := res.FormatText()
	if !strings.Contains(txt, "Debug adapters (") {
		t.Fatalf("unexpected FormatText header: %q", txt)
	}
	if !strings.Contains(txt, "[ok]") && !strings.Contains(txt, "[missing]") {
		t.Fatalf("expected status markers in FormatText: %q", txt)
	}
}
