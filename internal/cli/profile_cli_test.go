package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0xA672/rnv/internal/github"
)

// profileServer is a fake API whose one job log mixes trajectory, diagnostics,
// a failing test and a benchmark, so every profile has something to select.
func profileServer() *ghServer {
	gh := newGHServer()
	gh.runs = []github.Run{waitRun(300, 300, "completed", "failure")}
	gh.jobs = []github.Job{
		{ID: 10, Name: "build", Status: "completed", Conclusion: "success"},
		{ID: 11, Name: "bench", Status: "completed", Conclusion: "success"},
	}
	gh.logs = map[int64]string{
		10: strings.Join([]string{
			"   Compiling demo v0.1.0",
			"warning: unused variable: `x`",
			" --> src/lib.rs:5:9",
			"",
			"   Fresh inner v0.2.0",
			"error: could not compile `demo` (bin \"demo\") due to 1 previous error",
			"",
			"--- FAIL: TestParse (0.01s)",
			"    parse_test.go:14: unexpected output",
			"",
		}, "\n"),
		11: strings.Join([]string{
			"     Running benches/parse.rs",
			"goos: linux",
			"BenchmarkParse-8   \t1000000\t       1024 ns/op",
			"PASS",
			"ok  \texample.com/bench\t1.5s",
		}, "\n"),
	}
	return gh
}

// TestProfileFlagPerCommand pins the per-command validation: a flag a command
// cannot act on is a usage error, never silently ignored.
func TestProfileFlagPerCommand(t *testing.T) {
	cases := []struct {
		args []string
		want int
	}{
		{[]string{"jobs", "--profile", "results"}, ExitUsage},
		{[]string{"cache", "info", "--profile", "results"}, ExitUsage},
		{[]string{"update", "--profile", "results", "--check"}, ExitUsage},
		{[]string{"jobs", "--keep", "x"}, ExitUsage},
		{[]string{"cache", "prune", "--drop", "x"}, ExitUsage},
		{[]string{"--profile", "results"}, ExitOK},
	}
	for _, tc := range cases {
		opt, err := ParseArgs(tc.args)
		if tc.want == ExitUsage {
			if err == nil {
				t.Errorf("%v accepted; profile flags do not apply there (command=%q)", tc.args, opt.Command)
			}
			continue
		}
		if err != nil {
			t.Errorf("%v rejected: %v", tc.args, err)
		}
	}
}

// TestProfileValueValidation rejects an unknown profile at parse time, so a typo
// cannot silently render the unfiltered artifact.
func TestProfileValueValidation(t *testing.T) {
	_, err := ParseArgs([]string{"--profile", "everything"})
	if err == nil {
		t.Fatal("unknown --profile accepted")
	}
	for _, want := range []string{"results", "bench", "progress", "full"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
}

// TestProfileAndGrepAreExclusive: grep already filters lines, so combining the
// two would make the result depend on which filter ran first.
func TestProfileAndGrepAreExclusive(t *testing.T) {
	if _, err := ParseArgs([]string{"logs", "--grep", "error", "--profile", "results"}); err == nil {
		t.Fatal("--grep with --profile accepted")
	}
	if _, err := ParseArgs([]string{"logs", "--grep", "error"}); err != nil {
		t.Fatalf("--grep alone rejected: %v", err)
	}
}

// TestKeepImpliesResultsProfile: asking for a keep/drop rule is asking for a
// filter, so the rule must not be silently inert under the full profile.
func TestKeepImpliesResultsProfile(t *testing.T) {
	opt, err := ParseArgs([]string{"--keep", "boom"})
	if err != nil {
		t.Fatal(err)
	}
	if opt.Profile != "results" {
		t.Errorf("profile = %q, want results when a keep rule is given", opt.Profile)
	}
	if len(opt.KeepRules) != 1 {
		t.Errorf("keep rules = %d, want 1", len(opt.KeepRules))
	}
	// An explicit profile wins over the implication.
	opt, err = ParseArgs([]string{"--profile", "full", "--keep", "boom"})
	if err != nil {
		t.Fatal(err)
	}
	if opt.Profile != "full" {
		t.Errorf("explicit --profile full was overridden to %q", opt.Profile)
	}
	// Repeated rules accumulate.
	opt, err = ParseArgs([]string{"--drop", "a", "--drop", "b"})
	if err != nil {
		t.Fatal(err)
	}
	if len(opt.DropRules) != 2 {
		t.Errorf("drop rules = %d, want 2", len(opt.DropRules))
	}
}

// TestLogsProfileFiltersProgress is the `rnv logs --profile results` contract:
// trajectory is omitted, results survive, and stderr says what was omitted.
func TestLogsProfileFiltersProgress(t *testing.T) {
	e := newEnvWithServer(t, profileServer())
	code, out, errOut := e.run("logs", "--job", "build", "--profile", "results")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	for _, want := range []string{
		"warning: unused variable: `x`",
		"--> src/lib.rs:5:9",
		"error: could not compile",
		"--- FAIL: TestParse",
		"unexpected output",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in filtered output:\n%s", want, out)
		}
	}
	for _, unwanted := range []string{"Compiling demo", "Fresh inner"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("trajectory %q survived the results profile:\n%s", unwanted, out)
		}
	}
	// The accounting is on stderr, and stdout stays pipeable.
	if !strings.Contains(errOut, "profile results kept") || !strings.Contains(errOut, "omitted") {
		t.Errorf("stderr does not account for the filter: %s", errOut)
	}
	if !strings.Contains(errOut, "--profile full") {
		t.Errorf("stderr does not name the recovery path: %s", errOut)
	}
	if strings.Contains(out, "profile results kept") {
		t.Errorf("accounting leaked onto stdout:\n%s", out)
	}

	// The default is still the raw log: compatibility is the point.
	code, raw, _ := e.run("logs", "--job", "build")
	if code != ExitOK {
		t.Fatalf("exit = %d", code)
	}
	if !strings.Contains(raw, "Compiling demo") {
		t.Errorf("default logs output is filtered:\n%s", raw)
	}

	// And --profile progress brings trajectory back without losing results.
	code, mixed, _ := e.run("logs", "--job", "build", "--profile", "progress")
	if code != ExitOK {
		t.Fatalf("exit = %d", code)
	}
	if !strings.Contains(mixed, "Compiling demo") || !strings.Contains(mixed, "error: could not compile") {
		t.Errorf("progress profile lost lines:\n%s", mixed)
	}
}

// TestLogsProfileBenchKeepsNumbers checks the original use case end to end.
func TestLogsProfileBenchKeepsNumbers(t *testing.T) {
	e := newEnvWithServer(t, profileServer())
	code, out, errOut := e.run("logs", "--job", "bench", "--profile", "bench")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	if !strings.Contains(out, "1024 ns/op") {
		t.Errorf("benchmark number missing:\n%s", out)
	}
	if !strings.Contains(out, "goos: linux") {
		t.Errorf("benchmark metadata missing:\n%s", out)
	}
	if strings.Contains(out, "Running benches") {
		t.Errorf("progress leaked into the bench profile:\n%s", out)
	}
}

// TestLogsProfileUserRules checks that --keep/--drop reach the renderer.
func TestLogsProfileUserRules(t *testing.T) {
	e := newEnvWithServer(t, profileServer())
	code, out, _ := e.run("logs", "--job", "build", "--profile", "results", "--keep", "Compiling")
	if code != ExitOK {
		t.Fatalf("exit = %d", code)
	}
	if !strings.Contains(out, "Compiling demo") {
		t.Errorf("--keep did not retain the progress line:\n%s", out)
	}

	code, out, _ = e.run("logs", "--job", "build", "--profile", "results", "--drop", "step 1")
	if code != ExitOK {
		t.Fatalf("exit = %d", code)
	}
	if !strings.Contains(out, "unused variable") {
		t.Errorf("a drop rule suppressed a keep line, which the invariant forbids:\n%s", out)
	}
}

// TestShowLLMProfileDiagnostics is the agent hand-off: the report carries the
// verdict, verbatim diagnostics with file:line, the failing test and the
// provenance, and not the trajectory.
func TestShowLLMProfileDiagnostics(t *testing.T) {
	e := newEnvWithServer(t, profileServer())
	code, out, errOut := e.run("--format", "llm", "--profile", "results")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	for _, want := range []string{
		"## Identity",
		"## Conclusion",
		"## Diagnostics (profile: results)",
		"### build line 2 (warning)",
		"--> src/lib.rs:5:9",
		"### bench line",
		"1024 ns/op",
		"## Retrieval completeness",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in the evidence document:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Compiling demo") {
		t.Errorf("trajectory leaked into the evidence document:\n%s", out)
	}
	if strings.Contains(out, "Running benches") {
		t.Errorf("bench progress leaked into the evidence document:\n%s", out)
	}

	// The default (full) report is unchanged: no diagnostics section.
	code, plain, _ := e.run("--format", "llm")
	if code != ExitOK {
		t.Fatalf("exit = %d", code)
	}
	if strings.Contains(plain, "## Diagnostics") {
		t.Errorf("the default report grew a diagnostics section:\n%s", plain)
	}
}

// TestShowJSONProfileDiagnostics pins the structured form a program reads.
func TestShowJSONProfileDiagnostics(t *testing.T) {
	e := newEnvWithServer(t, profileServer())
	code, out, errOut := e.run("--format", "json", "--profile", "results")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	for _, want := range []string{
		`"profile": "results"`,
		`"kind": "warning"`,
		`"start_line": 2`,
		`"filtering"`,
		`"dropped_progress"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in the JSON document:\n%s", want, out)
		}
	}
}

// TestMaxOutputBytesTruncates proves the context-window cap is bounded and
// announced rather than silent.
func TestMaxOutputBytesTruncates(t *testing.T) {
	e := newEnvWithServer(t, profileServer())
	code, out, errOut := e.run("--format", "llm", "--profile", "results", "--max-output-bytes", "200")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	if len(out) > 400 {
		t.Errorf("output is %d bytes, cap was 200:\n%s", len(out), out)
	}
	if !strings.Contains(errOut, "--max-output-bytes") {
		t.Errorf("truncation was not announced: %s", errOut)
	}
}

// TestProfileFlagAppliesToExport keeps the export path honest: the flag is
// accepted there and the exported summary carries the filtered view.
func TestProfileFlagAppliesToExport(t *testing.T) {
	e := newEnvWithServer(t, profileServer())
	target := filepath.Join(t.TempDir(), "report")
	code, _, errOut := e.run("export", "-o", target, "--profile", "results")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	// The exported summary carries the same filtered view as the printed report.
	summary, err := os.ReadFile(filepath.Join(target, "summary.md"))
	if err != nil {
		t.Fatalf("cannot read summary.md: %v", err)
	}
	if !strings.Contains(string(summary), "## Diagnostics (profile: results)") {
		t.Errorf("exported summary has no diagnostics section:\n%s", summary)
	}
	if strings.Contains(string(summary), "Compiling demo") {
		t.Errorf("trajectory leaked into the exported summary:\n%s", summary)
	}
	// The evidence itself is untouched: jobs/*.log stays verbatim.
	raw, err := os.ReadFile(filepath.Join(target, "jobs", "build.log"))
	if err != nil {
		t.Fatalf("cannot read the exported job log: %v", err)
	}
	if !strings.Contains(string(raw), "Compiling demo") {
		t.Errorf("the verbatim job log was filtered:\n%s", raw)
	}
}

// TestJobProfileDiagnostics is the job detail view under a profile: it shows the
// retained result blocks instead of the raw log tail, and says what was omitted.
func TestJobProfileDiagnostics(t *testing.T) {
	e := newEnvWithServer(t, profileServer())
	code, out, errOut := e.run("job", "build", "--profile", "results")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	for _, want := range []string{
		"Results (profile: results)",
		"warning: unused variable: `x`",
		"error: could not compile",
		"--- FAIL: TestParse",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in the job detail:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Compiling demo") {
		t.Errorf("trajectory leaked into the profile job detail:\n%s", out)
	}
	if strings.Contains(out, "Log tail") {
		t.Errorf("profile job detail still prints the raw tail:\n%s", out)
	}
	if !strings.Contains(out, "profile results kept") {
		t.Errorf("job detail does not account for the filter:\n%s", out)
	}

	// The default profile keeps the established view: raw tail, no results block.
	code, plain, _ := e.run("job", "build")
	if code != ExitOK {
		t.Fatalf("exit = %d", code)
	}
	if !strings.Contains(plain, "Log tail") {
		t.Errorf("default job detail lost the log tail:\n%s", plain)
	}
	if strings.Contains(plain, "Results (profile:") {
		t.Errorf("default job detail grew a results section:\n%s", plain)
	}
}
