// Command verify runs every verification check the project has, and is the
// single entry point for deciding whether the repository is in a good state.
//
// It is the successor to the shell script that occupied the repository root.
// The script worked, but three things about it made maintenance harder than it
// needed to be, and all three are what this program is shaped around:
//
//   - What counts as a pass was an inline `grep -qF` against a string literal
//     at each call site. That is easy to get subtly wrong, and a wrong
//     expectation makes a check pass vacuously. Here every check declares its
//     expectation as data, in one table, next to its name and description.
//   - There was no way to run part of the suite. A single TLC run can take
//     longer than everything else combined, so re-running a Tier 2 change used
//     to mean waiting on Tier 1. `-tier` and `-name` fix that, and a skipped
//     check is reported as SKIP rather than quietly omitted, so a partial run
//     cannot be mistaken for a full one.
//   - A failed run printed the last five lines of output, which is usually not
//     where the error is. Failures here print the lines that actually matched
//     the diagnostic patterns, and -v streams everything.
//
// The checks are deliberately not parallelised. The expensive part is TLC, its
// runs are already configured to use several worker threads, and running two of
// them at once would contend for the same cores while producing interleaved
// output that is harder to read than a sequence.
package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Expectation describes what a passing run looks like.
type Expectation struct {
	// Contains is a substring the tool must print. Empty means only the exit
	// status is checked.
	Contains string
	// Absent, when non-empty, is a substring the tool must NOT print. It exists
	// because one run has both a success string and an error string that would
	// otherwise both appear: TLC prints the completion banner and then the
	// violated-invariant report when a negative control fires.
	Absent string
	// Detail is a regex whose first capture group is reported as the check's
	// summary line, for surfacing a statistic such as the state count.
	Detail *regexp.Regexp
	// NonZeroExit requires the command to exit with a non-zero status.
	//
	// This is not a permissive option, it is a correctness one. TLC exits 12
	// when it finds an invariant violation, so a negative control that
	// successfully finds its counterexample reports failure to the shell - that
	// is, the run working correctly looks identical to the run crashing. The
	// check must therefore assert the non-zero status, and the Contains/Absent
	// pair above is what distinguishes "violated the intended invariant" from
	// "exited non-zero for some other reason".
	NonZeroExit bool
}

// Check is one verification step.
type Check struct {
	Name string // short identifier, used by -name
	Tier int
	Desc string
	// Skip explains why a check is deferred. A non-empty value marks the check
	// as SKIP: not run, and not counted as a pass.
	Skip string
	// Dir is the working directory, relative to the repository root.
	Dir  string
	Argv []string
	// Env entries are appended to the inherited environment.
	Env []string
	// CleanupDirs are removed after the check exits (e.g. Apalache temp out-dir).
	CleanupDirs []string
	// Expect is what a pass looks like.
	Expect Expectation
}

// RepoRoot is resolved once; every check path is relative to it.
func repoRoot() (string, error) {
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", fmt.Errorf("locate repository root (is this inside a git repo?): %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// tlc invokes TLC on one model configuration.
//
// This deliberately does NOT pass -cleanup, though the shell script it replaces
// did. TLC's -cleanup deletes the state directory at the start of a run, so if
// two runs of the same model overlap - which happens whenever this tool runs
// alongside a human or another agent checking a model by hand, exactly the
// workflow this repository is in - one deletes the other's state directory
// mid-run and the run dies with "TLC threw an unexpected exception" (exit 255).
// That failure is indistinguishable from a broken model, which makes it a bad
// trade for the tidiness it buys. Instead main() removes any state directories
// once, before the checks start, and a check that leaves one behind is harmless
// because .gitignore covers it.
//
// The JDK_JAVA_OPTIONS override is mandatory on this host: the inherited value
// sets -XX:+UseG1GC, which collides with TLC's own -XX:+UseParallelGC request
// and makes the JVM abort with "Multiple garbage collectors selected".
func tlc(jar, dir, cfg, module string, expect Expectation) Check {
	return Check{
		Tier:   1,
		Dir:    dir,
		Argv:   []string{"java", "-cp", jar, "tlc2.TLC", "-config", cfg, "-workers", "4", "-nowarning", module},
		Env:    []string{"JDK_JAVA_OPTIONS=-Djava.util.prefs.userRoot=" + filepath.Join(os.Getenv("HOME"), ".config/java")},
		Expect: expect,
	}
}

// cleanTLC is the expectation for a model that must check without error.
func cleanTLC() Expectation {
	return Expectation{
		Contains: "Model checking completed. No error has been found.",
		Detail:   regexp.MustCompile(`([0-9,]+ states generated)`),
	}
}

// violatedTLC is the expectation for a negative control: the run must report
// the named invariant as violated, and must exit non-zero because that is what
// TLC does when an invariant fails. Checking both halves is what stops a
// control passing for the wrong reason - a crash, a parse error, or an
// unrelated invariant firing would all print "violated" somewhere, but none of
// them would print the specific invariant this control is about.
func violatedTLC(invariant string) Expectation {
	return Expectation{
		Contains:    fmt.Sprintf("Invariant %s is violated.", invariant),
		Detail:      regexp.MustCompile(`([0-9,]+ states generated)`),
		NonZeroExit: true,
	}
}

// checks builds the table. It is a function rather than a variable so that the
// jar path and root are resolved at call time.
func checks(root, jar string) []Check {
	// Tier 0: the Go tree builds and its tests pass.
	tier0 := []Check{
		{
			Name: "go-build", Tier: 0,
			Desc:   "the module compiles",
			Dir:    ".",
			Argv:   []string{"go", "build", "./..."},
			Expect: Expectation{},
		},
		{
			Name: "go-test", Tier: 0,
			Desc:   "unit tests pass, including the Functional Core purity boundary and the Tier 2 contract conformance",
			Dir:    ".",
			Argv:   []string{"go", "test", "./..."},
			Expect: Expectation{Contains: "ok", Absent: "FAIL"},
		},
	}

	// Tier 2: the Z3 proof, and the assertion that the proof is about this code.
	tier2 := []Check{
		{
			Name: "z3-id-mapping", Tier: 2,
			Desc:   "injectivity, reversibility and the supporting obligations are discharged",
			Dir:    ".",
			Argv:   []string{"uv", "run", "--with", "z3-solver", "python", "verify/z3/id_mapping.py"},
			Expect: Expectation{Contains: "All Tier 2 obligations discharged."}},
		{
			Name: "contract-conformance", Tier: 2,
			Desc:   "the proved constants and behaviours match internal/core",
			Dir:    ".",
			Argv:   []string{"go", "test", "./internal/contract/"},
			Expect: Expectation{Contains: "github.com/pngdeity/mcp-dap-router/internal/contract", Absent: "FAIL"},
		},
	}

	// Tier 1: the lifecycle and boundary models.
	lifecycle := "spec/lifecycle"
	boundary := "spec/boundary"
	apalacheBin := filepath.Join(root, "bin", "apalache", "bin", "apalache-mc")
	apalacheCheck := Check{
		Tier: 1,
		Name: "lifecycle-apalache",
		Desc: "lifecycle model checks clean symbolically in Apalache at MaxRequests=2 (length 6)",
		Dir:  lifecycle,
		Env:  []string{"JDK_JAVA_OPTIONS=-Djava.util.prefs.userRoot=" + filepath.Join(os.Getenv("HOME"), ".config/java")},
		Expect: Expectation{
			Contains: "The outcome is: NoError",
			Detail:   regexp.MustCompile(`(Checker reports no error up to computation length [0-9]+)`),
		},
	}
	if _, err := os.Stat(apalacheBin); err != nil {
		apalacheCheck.Skip = fmt.Sprintf("%s is missing (see CONTRIBUTING.md)", apalacheBin)
	} else {
		outDir, mkErr := os.MkdirTemp("", "apalache-lifecycle-*")
		if mkErr != nil {
			apalacheCheck.Skip = fmt.Sprintf("could not create temp out-dir: %v", mkErr)
		} else {
			apalacheCheck.Argv = []string{
				apalacheBin, "check",
				"--cinit=CInit",
				"--inv=SafetyInvariants",
				"--length=6",
				"--no-deadlock",
				"--out-dir=" + outDir,
				"DapLifecycleApalache.tla",
			}
			apalacheCheck.CleanupDirs = []string{outDir}
		}
	}
	tier1 := []Check{
		func() Check {
			c := tlc(jar, lifecycle, "DapLifecycle.cfg", "DapLifecycle.tla", cleanTLC())
			c.Name = "lifecycle-clean"
			c.Desc = "lifecycle model checks clean under the full invariant set and OutboxDrains liveness"
			return c
		}(),
		func() Check {
			c := tlc(jar, lifecycle, "DapLifecycleOrphanControl.cfg", "DapLifecycleOrphanControl.tla", violatedTLC("NoOrphanResponses"))
			c.Name = "lifecycle-orphan-control"
			c.Desc = "unissued orphan injection violates NoOrphanResponses (lifecycle non-vacuity control)"
			return c
		}(),
		apalacheCheck,
		func() Check {
			c := tlc(jar, boundary, "BoundaryCustody.cfg", "BoundaryCustody.tla", cleanTLC())
			c.Name = "custody-clean"
			c.Desc = "boundary custody model checks clean"
			return c
		}(),
		func() Check {
			c := tlc(jar, boundary, "BoundaryCustodyDefect.cfg", "BoundaryCustody.tla", violatedTLC("DefectState"))
			c.Name = "custody-defect-reachable"
			c.Desc = "the custody defect is reachable (non-vacuity witness for the next control)"
			return c
		}(),
		func() Check {
			c := tlc(jar, boundary, "BoundaryCustodyOrphan.cfg", "BoundaryCustody.tla", violatedTLC("CustodyOrphanOk"))
			c.Name = "custody-orphan-reachable"
			c.Desc = "the orphan state is reachable (positive control)"
			return c
		}(),
		func() Check {
			c := tlc(jar, boundary, "BoundaryCustodyFixed.cfg", "BoundaryCustodyFixed.tla", cleanTLC())
			c.Name = "custody-fix-holds"
			c.Desc = "the stated fix makes the defect unreachable"
			return c
		}(),
		func() Check {
			c := tlc(jar, boundary, "BoundaryCustodyConcurrent.cfg", "BoundaryCustodyConcurrent.tla", cleanTLC())
			c.Name = "custody-concurrent-holds"
			c.Desc = "concurrent pending[seq] waiter custody holds with interleaved cancellations"
			return c
		}(),
	}

	all := make([]Check, 0, len(tier0)+len(tier1)+len(tier2))
	all = append(all, tier0...)
	all = append(all, tier2...)
	all = append(all, tier1...)
	sort.SliceStable(all, func(i, j int) bool { return all[i].Tier < all[j].Tier })
	return all
}

// outcome is the result of running one check.
type outcome struct {
	check  Check
	status string // PASS, FAIL, SKIP
	detail string
	output string
}

// run executes one check and decides whether it passed.
func run(root string, c Check) outcome {
	defer func() {
		for _, d := range c.CleanupDirs {
			_ = os.RemoveAll(d)
		}
	}()
	if c.Skip != "" {
		return outcome{check: c, status: "SKIP", detail: c.Skip}
	}

	// #nosec G204 -- commands are statically constructed by the verification driver.
	cmd := exec.Command(c.Argv[0], c.Argv[1:]...)
	cmd.Dir = filepath.Join(root, c.Dir)
	cmd.Env = append(os.Environ(), c.Env...)
	// Run in its own process group so a cancel signal reaches java's children
	// rather than orphaning a JVM holding the state directory.
	cmd.SysProcAttr = sysProcAttr()

	combined, err := cmd.CombinedOutput()
	text := string(combined)

	if expectErr := matches(c.Expect, text); expectErr != nil {
		detail := expectErr.Error()
		if err != nil {
			detail = fmt.Sprintf("%s; %v", detail, err)
		}
		return outcome{check: c, status: "FAIL", detail: detail, output: text}
	}
	// The output matched. Whether that is enough depends on which direction the
	// check runs in, and a negative control is the inverse case: its success is
	// reported by the tool as a failure.
	if c.Expect.NonZeroExit {
		if err == nil {
			return outcome{check: c, status: "FAIL",
				detail: "expected a non-zero exit (the invariant should have been violated), but the command succeeded",
				output: text}
		}
	} else if err != nil {
		// The output matched but the process still failed: a check whose
		// expectation is satisfied must also exit zero.
		return outcome{check: c, status: "FAIL",
			detail: fmt.Sprintf("output matched but the command failed: %v", err), output: text}
	}

	detail := ""
	if c.Expect.Detail != nil {
		if m := c.Expect.Detail.FindStringSubmatch(text); len(m) > 1 {
			detail = m[1]
		}
	}
	return outcome{check: c, status: "PASS", detail: detail, output: text}
}

// matches reports whether output satisfies the expectation.
func matches(e Expectation, output string) error {
	if e.Contains != "" && !strings.Contains(output, e.Contains) {
		return fmt.Errorf("expected output to contain %q", e.Contains)
	}
	if e.Absent != "" && strings.Contains(output, e.Absent) {
		return fmt.Errorf("expected output NOT to contain %q", e.Absent)
	}
	return nil
}

// diagnostics pulls the lines that actually explain a failure, since a tool's
// last five lines are rarely where the error is.
var diagnostic = regexp.MustCompile(`(?i)(error|violat|FAIL|--- FAIL|panic|cannot|not found|expected)`)

func printDiagnostics(output string) {
	lines := strings.Split(strings.TrimRight(output, "\n"), "\n")
	var picked []string
	for _, ln := range lines {
		if diagnostic.MatchString(ln) {
			picked = append(picked, strings.TrimRight(ln, " \t"))
		}
	}
	if len(picked) == 0 {
		// Nothing matched; fall back to the tail so there is something to read.
		if len(lines) > 8 {
			lines = lines[len(lines)-8:]
		}
		picked = lines
	}
	const maxLines = 12
	if len(picked) > maxLines {
		picked = picked[:maxLines]
	}
	for _, ln := range picked {
		fmt.Printf("          %s\n", ln)
	}
}

func main() {
	var (
		tier    = flag.Int("tier", -1, "run only checks in this tier (-1 runs all)")
		name    = flag.String("name", "", "run only the check with this name")
		list    = flag.Bool("list", false, "list the checks and exit without running them")
		verbose = flag.Bool("v", false, "stream subprocess output as it is produced")
	)
	flag.Parse()

	root, err := repoRoot()
	if err != nil {
		fmt.Fprintf(os.Stderr, "verify: %v\n", err)
		os.Exit(1)
	}
	jar := filepath.Join(root, "bin", "tla2tools.jar")

	if _, statErr := os.Stat(jar); statErr != nil {
		fmt.Fprintf(os.Stderr, "verify: %s is missing; TLA+ checks cannot run\n", jar)
		fmt.Fprintf(os.Stderr, "verify: it is vendored but git-ignored, so a fresh clone must re-fetch it\n")
		// Not fatal: the Go and Z3 checks are still meaningful without it.
	}

	all := checks(root, jar)

	// Remove stale TLC state directories once, before anything runs. See the
	// comment on tlc() for why this is done here rather than with -cleanup.
	removeStateDirs(root)

	if *list {
		for _, c := range all {
			marker := "      "
			if c.Skip != "" {
				marker = "SKIP  "
			}
			fmt.Printf("%s tier %d  %-26s %s\n", marker, c.Tier, c.Name, c.Desc)
			if c.Skip != "" {
				fmt.Printf("            reason: %s\n", c.Skip)
			}
		}
		return
	}

	selected := all
	if *tier >= 0 {
		selected = filter(selected, func(c Check) bool { return c.Tier == *tier })
	}
	if *name != "" {
		selected = filter(selected, func(c Check) bool { return c.Name == *name })
	}
	filtered := *tier >= 0 || *name != ""

	var (
		passed, failed, skipped int
		failures                []string
		lastTier                = -1
	)
	for _, c := range selected {
		if c.Tier != lastTier {
			fmt.Printf("\n=== Tier %d ===\n", c.Tier)
			lastTier = c.Tier
		}
		if *verbose && c.Skip == "" {
			fmt.Printf("  >> %s\n", strings.Join(c.Argv, " "))
		}
		res := run(root, c)
		switch res.status {
		case "PASS":
			passed++
			fmt.Printf("  PASS  %-26s %s\n", res.check.Name, res.check.Desc)
			if res.detail != "" {
				fmt.Printf("          %s\n", res.detail)
			}
		case "SKIP":
			skipped++
			fmt.Printf("  SKIP  %-26s %s\n", res.check.Name, res.check.Desc)
			fmt.Printf("          reason: %s\n", strings.TrimSpace(res.detail))
		default:
			failed++
			failures = append(failures, res.check.Name)
			fmt.Printf("  FAIL  %-26s %s\n", res.check.Name, res.check.Desc)
			fmt.Printf("          %s\n", res.detail)
			printDiagnostics(res.output)
			if *verbose {
				fmt.Printf("          --- full output ---\n")
				for _, ln := range strings.Split(strings.TrimRight(res.output, "\n"), "\n") {
					fmt.Printf("          %s\n", ln)
				}
			}
		}
	}

	fmt.Printf("\n=== Summary ===\n")
	fmt.Printf("  %d passed, %d failed, %d skipped\n", passed, failed, skipped)
	if failed > 0 {
		fmt.Printf("  failed: %s\n", strings.Join(failures, ", "))
		fmt.Printf("\n  a proof is only as good as the failure it would have caught; run a failing\n")
		fmt.Printf("  check with -v to see the tool's own account before changing anything.\n")
		os.Exit(1)
	}

	// A filtered run that selected nothing runnable is not evidence of health, so
	// it must not exit zero. An unfiltered run with nothing runnable is simply
	// the current state of an unfinished project, and says so.
	if skipped > 0 && passed == 0 && filtered {
		fmt.Printf("\n  every selected check was skipped; this run verified nothing\n")
		os.Exit(2)
	}
	if passed == 0 {
		fmt.Printf("\n  no checks could run yet; nothing was verified\n")
	}
}

func filter(in []Check, keep func(Check) bool) []Check {
	out := make([]Check, 0, len(in))
	for _, c := range in {
		if keep(c) {
			out = append(out, c)
		}
	}
	return out
}

// removeStateDirs deletes any TLC state directories under spec/ before a run.
//
// It is best-effort: a directory that cannot be removed is not a reason to
// refuse to verify anything, and .gitignore already covers these paths.
func removeStateDirs(root string) {
	specDir := filepath.Join(root, "spec")
	entries, err := os.ReadDir(specDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		_ = os.RemoveAll(filepath.Join(specDir, e.Name(), "states"))
	}
	_ = os.RemoveAll(filepath.Join(specDir, "states"))
}
