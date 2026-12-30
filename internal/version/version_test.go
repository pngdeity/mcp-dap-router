package version

import "testing"

func TestVersionHelpers(t *testing.T) {
	origV, origC, origD := Version, Commit, Date
	defer func() {
		Version, Commit, Date = origV, origC, origD
	}()

	Version, Commit, Date = "v0.1.0", "abc1234", "2026-12-30T00:00:00Z"
	if got := Short(); got != "0.1.0" {
		t.Fatalf("Short() = %q, want 0.1.0", got)
	}
	if got := Info(); got != "0.1.0 (abc1234, 2026-12-30T00:00:00Z)" {
		t.Fatalf("Info() = %q", got)
	}
	d := Get()
	if d.Version != "0.1.0" || d.Commit != "abc1234" || d.Date != "2026-12-30T00:00:00Z" {
		t.Fatalf("Get() = %+v", d)
	}

	Version, Commit, Date = "0.2.0", "deadbeef", ""
	if got := Info(); got != "0.2.0 (deadbeef)" {
		t.Fatalf("Info() commit-only = %q", got)
	}

	Version, Commit, Date = "0.2.0", "", "2026-12-30"
	if got := Info(); got != "0.2.0 (2026-12-30)" {
		t.Fatalf("Info() date-only = %q", got)
	}

	Version, Commit, Date = "dev", "", ""
	if got := Short(); got == "" {
		t.Fatal("Short() returned empty string for dev")
	}
}
