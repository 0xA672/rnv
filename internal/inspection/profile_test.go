package inspection

import (
	"context"
	"regexp"
	"strings"
	"testing"
)

// keepWitnesses returns, for every keep rule, a line the rule must match. It is
// the oracle for the gate: a witness that the gate suppresses is a result the
// filter would silently lose.
func keepWitnesses(t *testing.T) map[string]string {
	t.Helper()
	return map[string]string{
		"rustc-error":            "error[E0425]: cannot find value `x` in this scope",
		"rustc-warning":          "warning: unused variable: `x`",
		"cargo-verdict":          "Finished `dev` profile [unoptimized + debuginfo] target(s) in 12.34s",
		"go-build-error":         "pkg/file.go:12:3: undefined: x",
		"file-line-error":        "src/main.c:12:5: error: expected ';'",
		"file-line-warning":      "src/main.c:14:5: warning: unused variable",
		"msbuild-diagnostic":     "Program.cs(12,5): error CS0103: name does not exist",
		"compiler-error":         "error: something broke",
		"compiler-warning":       "warning: something odd",
		"linker-error":           "undefined reference to `foo'",
		"warnings-summary":       "3 warnings generated",
		"segfault":               "Segmentation fault",
		"make-verdict":           "make: *** [Makefile:12: all] Error 2",
		"ninja-verdict":          "ninja: build stopped: subcommand failed.",
		"ninja-error":            "ninja: error: unknown target 'x'",
		"cmake-error":            "CMake Error at CMakeLists.txt:12:",
		"gradle-verdict":         "BUILD FAILED",
		"gradle-failure":         "FAILURE: Build failed with an exception.",
		"gradle-what-went-wrong": "> What went wrong",
		"maven-error":            "[ERROR] Failed to execute goal",
		"maven-tests":            "Tests run: 12, Failures: 1",
		"go-panic":               "panic: runtime error: index out of range",
		"go-test-failure":        "--- FAIL: TestThing (0.01s)",
		"go-test-package":        "FAIL\texample.com/pkg\t0.02s",
		"go-test-ok":             "ok  \texample.com/pkg\t0.02s",
		"go-test-result":         "test result: FAILED. 11 passed; 1 failed; 0 ignored",
		"pytest-failures":        "=================================== FAILURES ===================================",
		"pytest-failed":          "FAILED tests/test_x.py::test_a - AssertionError",
		"pytest-summary":         "=========================== short test summary info ===========================",
		"jest-summary":           "Tests:       1 failed, 11 passed, 12 total",
		"bench-criterion-header": "Benchmarking parse/1024",
		"bench-criterion-line":   "time:   [1.2345 µs 1.2400 µs 1.2460 µs]",
		"bench-go-line":          "BenchmarkParse-8   \t1000000\t       1024 ns/op",
		"bench-go-unit":          "  Parse\t1000000\t       1024 ns/op",
		"bench-go-meta":          "goos: linux",
		"github-error":           "##[error]Process completed with exit code 1",
		"github-command":         "::error file=src/app.ts,line=12::boom",
		"npm-error":              "npm ERR! code ELIFECYCLE",
		"java-exception":         "Exception in thread \"main\" java.lang.RuntimeException",
		"timeout":                "timed out after 30s",
		"assertion":              "assertion failed: x == y",
		"process-exit":           "Process completed with exit code 1",
	}
}

// TestProfileGateCoversEveryKeepRule is the soundness invariant for the
// classifier's prefilter: every keep rule must pin at least one gate needle, so
// a line matching it always reaches the rule.
func TestProfileGateCoversEveryKeepRule(t *testing.T) {
	keepMaskOnce.Do(initKeepMasks)
	witnesses := keepWitnesses(t)
	if len(witnesses) != len(keepRules) {
		t.Fatalf("witness table has %d entries, keepRules has %d: every rule needs one", len(witnesses), len(keepRules))
	}
	for i, r := range keepRules {
		w, ok := witnesses[r.name]
		if !ok {
			t.Fatalf("no witness for keep rule %q", r.name)
		}
		if !r.re.MatchString(w) {
			t.Errorf("witness for %q does not match the rule: %q", r.name, w)
		}
		if keepMasks[i] == 0 {
			t.Errorf("keep rule %q (%s) pins no gate needle; add one to keepNeedles", r.name, r.re.String())
		}
		if !keepGate.Match([]byte(w)) {
			t.Errorf("gate suppresses the witness for %q: %q", r.name, w)
		}
		if got := matchKeep([]byte(w)); got == nil {
			t.Errorf("matchKeep found nothing for the witness of %q: %q", r.name, w)
		} else if !keepRules[i].re.MatchString(w) {
			t.Errorf("matchKeep returned %q for the witness of %q", got.name, r.name)
		}
	}
}

// TestDropNeverSuppressesAKeep is the filter's floor: no drop rule, no progress
// classification and no preamble of trajectory may remove a line a keep rule
// matched. It mirrors TestGateNeverSuppressesAMatch: the invariant is proven for
// every keep class, not for one example.
func TestDropNeverSuppressesAKeep(t *testing.T) {
	witnesses := keepWitnesses(t)
	for _, r := range keepRules {
		w := witnesses[r.name]
		if !r.re.MatchString(w) {
			t.Fatalf("witness for %q does not match the rule", r.name)
		}
		content := "Compiling foo v0.1.0\nFresh bar v0.2.0\n" + w + "\nFresh baz v0.3.0\n"
		blocks, stats, err := Blocks(context.Background(), strings.NewReader(content), ProfileOptions{
			Profile: ProfileResults,
			// A drop rule that matches every line is the strongest possible
			// pressure on the invariant.
			Drop: []*regexp.Regexp{regexp.MustCompile(`.`)},
		})
		if err != nil {
			t.Fatalf("%s: %v", r.name, err)
		}
		got := joinBlocks(blocks)
		if !strings.Contains(got, w) {
			t.Errorf("%s: drop rule suppressed the keep line %q (blocks: %q)", r.name, w, got)
		}
		if strings.Contains(got, "Compiling foo") {
			t.Errorf("%s: a dropped progress line survived: %q", r.name, got)
		}
		// The two trajectory lines before the witness are omitted whichever
		// rule claims them, and the accounting must say so.
		if stats.Omitted() < 2 {
			t.Errorf("%s: omitted %d lines, want at least the 2 progress lines", r.name, stats.Omitted())
		}
	}
}

// TestBlocksKeepWholeDiagnostic proves block retention on the canonical rustc
// shape: the message alone is not the result, so losing the location, snippet
// and help line would be a data loss the line-wise filter would cause.
func TestBlocksKeepWholeDiagnostic(t *testing.T) {
	content := strings.Join([]string{
		"   Compiling demo v0.1.0",
		"error[E0425]: cannot find value `x` in this scope",
		" --> src/main.rs:2:5",
		"  |",
		"2 |     x",
		"  |     ^ not found in this scope",
		"  |",
		"help: consider using `y`",
		"",
		"warning: unused variable: `z`",
		" --> src/main.rs:5:9",
		"",
		"error: could not compile `demo` (bin \"demo\") due to 2 previous errors",
	}, "\n")

	blocks, stats, err := Blocks(context.Background(), strings.NewReader(content), ProfileOptions{Profile: ProfileResults})
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 3 {
		t.Fatalf("got %d blocks, want 3: %+v", len(blocks), blocks)
	}
	if got := strings.Join(blocks[0].Lines, "\n"); !strings.Contains(got, "--> src/main.rs:2:5") ||
		!strings.Contains(got, "help: consider using `y`") {
		t.Errorf("first block lost its location or help line: %q", got)
	}
	if blocks[0].Kind != KindError {
		t.Errorf("first block kind = %s, want error", blocks[0].Kind)
	}
	if blocks[1].Kind != KindWarning {
		t.Errorf("warning block kind = %s", blocks[1].Kind)
	}
	if got := strings.Join(blocks[2].Lines, "\n"); !strings.HasPrefix(got, "error: could not compile") {
		t.Errorf("verdict block = %q", got)
	}
	if blocks[0].Start != 2 {
		t.Errorf("first block starts at line %d, want 2", blocks[0].Start)
	}
	if stats.DroppedProgress != 1 || stats.DroppedOther != 2 {
		t.Errorf("stats = %+v, want 1 progress and 2 blank lines dropped", stats)
	}
}

// TestSectionBlockAbsorbsCapturedStdout is the "keep beats drop" rule at block
// granularity: a failing test's captured output is part of the result even when
// it is full of lines the progress classifier would otherwise drop.
func TestSectionBlockAbsorbsCapturedStdout(t *testing.T) {
	content := strings.Join([]string{
		"=== RUN   TestBuild",
		"--- FAIL: TestBuild (0.02s)",
		"    build_test.go:12: invoking build",
		"        Compiling inner v0.1.0",
		"        Fresh helper v0.2.0",
		"        [ 37%] Building CXX object",
		"    build_test.go:14: unexpected output",
		"",
		"test result: FAILED. 0 passed; 1 failed",
	}, "\n")

	blocks, _, err := Blocks(context.Background(), strings.NewReader(content), ProfileOptions{Profile: ProfileResults})
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 2 {
		t.Fatalf("got %d blocks, want 2: %+v", len(blocks), blocks)
	}
	got := strings.Join(blocks[0].Lines, "\n")
	for _, want := range []string{"Compiling inner", "Fresh helper", "[ 37%] Building CXX object", "unexpected output"} {
		if !strings.Contains(got, want) {
			t.Errorf("captured stdout lost %q:\n%s", want, got)
		}
	}
	if blocks[1].Kind != KindTest {
		t.Errorf("second block kind = %s, want test", blocks[1].Kind)
	}
}

// TestProfileDropsProgress checks the default direction: trajectory is omitted
// and the verdict survives, with honest counts.
func TestProfileDropsProgress(t *testing.T) {
	content := strings.Join([]string{
		"   Compiling libc v0.2.147",
		"   Compiling demo v0.1.0",
		"    Finished `dev` profile [unoptimized + debuginfo] target(s) in 2.10s",
	}, "\n")
	blocks, stats, err := Blocks(context.Background(), strings.NewReader(content), ProfileOptions{Profile: ProfileResults})
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 1 || !strings.HasPrefix(strings.TrimSpace(blocks[0].Lines[0]), "Finished") {
		t.Fatalf("blocks = %+v, want the Finished verdict only", blocks)
	}
	if stats.DroppedProgress != 2 || stats.Omitted() != 2 {
		t.Errorf("stats = %+v, want 2 omitted progress lines", stats)
	}
	if !stats.Filtered() {
		t.Errorf("stats report no filtering: %+v", stats)
	}

	// The progress profile keeps trajectory plus results.
	blocks, stats, err = Blocks(context.Background(), strings.NewReader(content), ProfileOptions{Profile: ProfileProgress})
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 3 {
		t.Fatalf("progress profile: %d blocks, want 3: %+v", len(blocks), blocks)
	}
	if stats.DroppedProgress != 0 {
		t.Errorf("progress profile dropped %d progress lines", stats.DroppedProgress)
	}
}

// TestProfileFullIsVerbatim pins the compatibility default: the full profile
// streams the source bytes unchanged.
func TestProfileFullIsVerbatim(t *testing.T) {
	content := "   Compiling a v1\nnoise line\nerror: boom\n\n\nlast\n"
	var got strings.Builder
	stats, err := StreamProfile(context.Background(), strings.NewReader(content), ProfileOptions{Profile: ProfileFull}, func(l KeptLine) error {
		got.WriteString(l.Text)
		got.WriteString("\n")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.String() != content {
		t.Errorf("full profile rewrote the log:\n got %q\nwant %q", got.String(), content)
	}
	if stats.TotalLines != 6 || stats.DroppedProgress != 0 || stats.DroppedOther != 0 {
		t.Errorf("stats = %+v", stats)
	}
}

// TestStreamProfileMatchesBlocks is the parity test between the two entry
// points: the line stream is exactly the concatenation of the blocks, so
// `logs --profile` and the report cannot disagree about what a result is.
func TestStreamProfileMatchesBlocks(t *testing.T) {
	content := strings.Join([]string{
		"   Compiling demo v0.1.0",
		"warning: unused variable: `x`",
		" --> src/main.rs:5:9",
		"",
		"--- FAIL: TestA (0.01s)",
		"    Compiling inner",
		"",
		"test result: FAILED. 0 passed; 1 failed",
		"",
		"Finished `dev` profile in 1.0s",
	}, "\n")
	for _, profile := range []Profile{ProfileResults, ProfileProgress, ProfileBench} {
		blocks, bstats, err := Blocks(context.Background(), strings.NewReader(content), ProfileOptions{Profile: profile})
		if err != nil {
			t.Fatalf("%s: %v", profile, err)
		}
		var stream strings.Builder
		stats, err := StreamProfile(context.Background(), strings.NewReader(content), ProfileOptions{Profile: profile}, func(l KeptLine) error {
			stream.WriteString(l.Text)
			stream.WriteString("\n")
			return nil
		})
		if err != nil {
			t.Fatalf("%s: %v", profile, err)
		}
		if got, want := stream.String(), joinBlocks(blocks)+"\n"; !blocksMatch(got, want) {
			t.Errorf("%s: stream and blocks disagree:\nstream: %q\nblocks: %q", profile, got, want)
		}
		if stats.TotalLines != bstats.TotalLines || stats.DroppedProgress != bstats.DroppedProgress || stats.KeptLines != bstats.KeptLines {
			t.Errorf("%s: stats disagree: stream %+v blocks %+v", profile, stats, bstats)
		}
	}
}

// blocksMatch compares two rendered renders tolerantly: a trailing newline is
// rendering, not content.
func blocksMatch(a, b string) bool { return strings.TrimRight(a, "\n") == strings.TrimRight(b, "\n") }

// TestProfileCollapsesRepeatedBlocks checks the dedupe and warning-cap rules: a
// warning repeated per crate is one block with a count, and past the cap the
// suppression is counted rather than silent.
func TestProfileCollapsesRepeatedBlocks(t *testing.T) {
	var lines []string
	for i := 0; i < 5; i++ {
		lines = append(lines, "warning: unused variable: `x`", " --> src/lib.rs:5:9", "")
	}
	blocks, stats, err := Blocks(context.Background(), strings.NewReader(strings.Join(lines, "\n")), ProfileOptions{Profile: ProfileResults})
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 1 {
		t.Fatalf("got %d blocks, want 1 collapsed block: %+v", len(blocks), blocks)
	}
	if blocks[0].Repeat != 4 {
		t.Errorf("repeat = %d, want 4", blocks[0].Repeat)
	}
	if stats.Collapsed != 4 {
		t.Errorf("collapsed = %d, want 4", stats.Collapsed)
	}
	if blocks[0].Start != 1 {
		t.Errorf("collapsed block starts at %d, want the first occurrence (1)", blocks[0].Start)
	}

	// Distinct warnings are distinct results and are never collapsed.
	var distinct []string
	for _, name := range []string{"a", "b", "c"} {
		distinct = append(distinct, "warning: unused variable: `"+name+"`", "")
	}
	blocks, _, err = Blocks(context.Background(), strings.NewReader(strings.Join(distinct, "\n")), ProfileOptions{Profile: ProfileResults})
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 3 {
		t.Fatalf("got %d blocks, want 3 distinct warnings", len(blocks))
	}

	// The cap counts what it suppresses.
	var many []string
	for i := 0; i < 10; i++ {
		many = append(many, "warning: unused variable: `v"+string(rune('a'+i))+"`", "")
	}
	blocks, stats, err = Blocks(context.Background(), strings.NewReader(strings.Join(many, "\n")), ProfileOptions{
		Profile:     ProfileResults,
		MaxWarnings: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 3 {
		t.Fatalf("got %d blocks, want the cap of 3", len(blocks))
	}
	if stats.WarningsSuppressed != 7 {
		t.Errorf("suppressed = %d, want 7", stats.WarningsSuppressed)
	}

	// bench is the profile that drops warnings: its point is numbers, not noise.
	blocks, stats, err = Blocks(context.Background(), strings.NewReader("warning: unused variable: `x`\n"), ProfileOptions{Profile: ProfileBench})
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 0 {
		t.Errorf("bench profile kept a warning block: %+v", blocks)
	}
	if stats.DroppedOther != 1 {
		t.Errorf("bench profile stats = %+v", stats)
	}
}

// TestProfileKeepsBenchmarks pins the original use case: benchmark numbers are
// results in both the results and bench profiles.
func TestProfileKeepsBenchmarks(t *testing.T) {
	content := strings.Join([]string{
		"goos: linux",
		"goarch: amd64",
		"pkg: example.com/bench",
		"cpu: Intel",
		"BenchmarkParse-8   \t1000000\t       1024 ns/op",
		"PASS",
		"ok  \texample.com/bench\t1.5s",
	}, "\n")
	for _, profile := range []Profile{ProfileResults, ProfileBench} {
		blocks, _, err := Blocks(context.Background(), strings.NewReader(content), ProfileOptions{Profile: profile})
		if err != nil {
			t.Fatalf("%s: %v", profile, err)
		}
		got := joinBlocks(blocks)
		if !strings.Contains(got, "1024 ns/op") {
			t.Errorf("%s: benchmark line lost:\n%s", profile, got)
		}
		if !strings.Contains(got, "goos: linux") {
			t.Errorf("%s: benchmark metadata lost:\n%s", profile, got)
		}
	}
}

// TestUserKeepBeatsProfileSelection checks the escape hatch: a --keep rule
// retains a line the profile would classify away (here a warning under bench).
func TestUserKeepBeatsProfileSelection(t *testing.T) {
	content := "warning: unused variable: `x`\n   Compiling a v1\n"
	blocks, _, err := Blocks(context.Background(), strings.NewReader(content), ProfileOptions{
		Profile: ProfileBench,
		Keep:    []*regexp.Regexp{regexp.MustCompile(`unused variable`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := joinBlocks(blocks); !strings.Contains(got, "unused variable") {
		t.Errorf("--keep did not retain the warning: %q", got)
	}
	if strings.Contains(joinBlocks(blocks), "Compiling") {
		t.Errorf("--keep leaked a progress line: %q", joinBlocks(blocks))
	}
}

// TestProfileBlockCapBoundsSections proves a section block cannot absorb an
// unbounded log: retention continues after the cap instead of stopping.
func TestProfileBlockCapBoundsSections(t *testing.T) {
	var lines []string
	lines = append(lines, "--- FAIL: TestBig (0.01s)")
	for i := 0; i < blockLineCap+50; i++ {
		lines = append(lines, "    output line")
	}
	lines = append(lines, "test result: FAILED. 0 passed; 1 failed")
	blocks, stats, err := Blocks(context.Background(), strings.NewReader(strings.Join(lines, "\n")), ProfileOptions{Profile: ProfileResults})
	if err != nil {
		t.Fatal(err)
	}
	if stats.BlocksCapped == 0 {
		t.Errorf("no block was capped: %+v", stats)
	}
	if len(blocks) < 2 {
		t.Fatalf("got %d blocks, want the capped section plus the verdict", len(blocks))
	}
	last := blocks[len(blocks)-1]
	if !strings.HasPrefix(last.Lines[0], "test result:") {
		t.Errorf("last block = %q, want the verdict", last.Lines[0])
	}
	if stats.KeptLines > 2*blockLineCap {
		t.Errorf("kept %d lines, which is more than two capped sections", stats.KeptLines)
	}
}

// TestProfileDeterministic pins determinism: the same log yields the same blocks
// and the same statistics on every scan.
func TestProfileDeterministic(t *testing.T) {
	content := strings.Join([]string{
		"   Compiling a v1",
		"warning: unused variable: `x`",
		"",
		"   Compiling b v1",
		"error: boom",
		" --> src/x.rs:1:1",
		"",
		"Finished `dev` profile in 1s",
	}, "\n")
	first, firstStats, err := Blocks(context.Background(), strings.NewReader(content), ProfileOptions{Profile: ProfileResults})
	if err != nil {
		t.Fatal(err)
	}
	second, secondStats, err := Blocks(context.Background(), strings.NewReader(content), ProfileOptions{Profile: ProfileResults})
	if err != nil {
		t.Fatal(err)
	}
	if joinBlocks(first) != joinBlocks(second) {
		t.Errorf("blocks differ between scans:\n%q\n%q", joinBlocks(first), joinBlocks(second))
	}
	if firstStats != secondStats {
		t.Errorf("stats differ: %+v %+v", firstStats, secondStats)
	}
}

func TestParseProfile(t *testing.T) {
	for _, s := range []string{"results", "bench", "progress", "full", " RESULTS "} {
		if _, err := ParseProfile(s); err != nil {
			t.Errorf("ParseProfile(%q) = %v, want nil", s, err)
		}
	}
	for _, s := range []string{"", "everything", "res"} {
		if _, err := ParseProfile(s); err == nil {
			t.Errorf("ParseProfile(%q) accepted an unknown profile", s)
		}
	}
}

// TestProgressClassificationNameTheVerbsN otAThing guards the verb table against
// the shapes it is meant to cover: an ecosystem's progress verb must classify as
// trajectory, and a result line must not.
func TestProgressClassificationNamesTheVerbs(t *testing.T) {
	progress := []string{
		"Compiling foo v0.1.0",
		"   Fresh bar v0.2.0",
		"   Checking baz v0.3.0",
		"Downloading crates ...",
		"Updating crates.io index",
		"Blocking waiting for file lock on package cache",
		"Running unittests src/lib.rs",
		"go: downloading github.com/x/y v1.2.3",
		"[ 37%] Building CXX object CMakeFiles/x.dir/main.cpp.o",
		"Scanning dependencies of target x",
		"> Task :compileJava",
		"Step 3/10 : Run tests",
		"Collecting requests==2.31.0",
		"Requirement already satisfied: urllib3",
		"npm http fetch GET 200 https://registry.npmjs.org/x",
		"-- Entering directory '/build'",
		"37%|███       | 3/8 [00:01<00:02]",
	}
	for _, line := range progress {
		if !isProgress([]byte(line)) {
			t.Errorf("classified as a result, want progress: %q", line)
		}
	}
	results := []string{
		"error: could not compile `demo` due to 1 previous error",
		"Finished `dev` profile [unoptimized + debuginfo] target(s) in 2.10s",
		"test result: ok. 12 passed; 0 failed",
		"make: *** [Makefile:2: all] Error 2",
		"src/main.c:12:5: error: expected ';'",
	}
	for _, line := range results {
		if isProgress([]byte(line)) {
			t.Errorf("classified as progress, want a result: %q", line)
		}
	}
}

// joinBlocks renders blocks for assertions.
func joinBlocks(blocks []Block) string {
	var parts []string
	for _, b := range blocks {
		parts = append(parts, strings.Join(b.Lines, "\n"))
	}
	return strings.Join(parts, "\n")
}

// TestClassifierTransitionTableIsValid walks the declared classifier machine:
// every state must be reachable from the initial "outside" state, so the table
// documents transitions that actually exist rather than aspirational edges.
func TestClassifierTransitionTableIsValid(t *testing.T) {
	m, err := newClassifierMachine(nil)
	if err != nil {
		t.Fatalf("classifier machine: %v", err)
	}
	if err := m.Validate(); err != nil {
		t.Fatalf("classifier table has unreachable states: %v", err)
	}
	if m.State() != stateOutside {
		t.Errorf("initial state = %v, want outside", m.State())
	}
	// Every line-firing event must be reachable from the initial state by some
	// sequence of events, otherwise a scan could hit an undefined transition.
	for _, ev := range []profileEvent{eventOpenLine, eventOpenDiagnostic, eventOpenSection, eventExtend, eventEnd, eventDrop, eventClose} {
		if !reachableEvent(t, stateOutside, ev) {
			t.Errorf("event %v is not reachable from the initial state", ev)
		}
	}
}

// reachableEvent reports whether some sequence of events from the initial state
// fires want. It walks the declared table breadth-first from stateOutside, so the
// answer is derived from the table rather than from a parallel list.
func reachableEvent(t *testing.T, start profileState, want profileEvent) bool {
	t.Helper()
	seen := map[profileState]bool{start: true}
	queue := []profileState{start}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, e := range classifierEdges {
			if e.From != cur {
				continue
			}
			if e.Event == want {
				return true
			}
			if !seen[e.To] {
				seen[e.To] = true
				queue = append(queue, e.To)
			}
		}
	}
	return false
}

// TestClassifierTransitionsAreCounted feeds a log that exercises every event and
// asserts the stats expose what the machine did, so the state machine's work is
// observable instead of hidden in the loop.
func TestClassifierTransitionsAreCounted(t *testing.T) {
	content := strings.Join([]string{
		"",
		"   Compiling demo v0.1.0",
		"error[E0425]: cannot find value `x` in this scope",
		" --> src/main.rs:2:5",
		"",
		"warning: unused variable: `z`",
		"",
		"--- FAIL: TestParse (0.01s)",
		"    parse_test.go:14: unexpected output",
		"",
		"test result: FAILED. 0 passed; 1 failed",
	}, "\n")
	_, stats, err := Blocks(context.Background(), strings.NewReader(content), ProfileOptions{Profile: ProfileResults})
	if err != nil {
		t.Fatal(err)
	}
	// Line by line: blank → drop; Compiling → drop; error → open-diagnostic;
	// " -->" → extend; blank → end; warning → open-diagnostic; blank → end;
	// "--- FAIL" → open-section; captured output → extend; blank inside the
	// section → extend; "test result:" → open-line; EOF closes the line block.
	want := map[profileEvent]int{
		eventDrop:           2,
		eventOpenDiagnostic: 2,
		eventOpenSection:    1,
		eventOpenLine:       1,
		eventExtend:         3,
		eventEnd:            2,
		eventClose:          1,
	}
	for ev, n := range want {
		if got := stats.Transitions[ev]; got != n {
			t.Errorf("transition %s fired %d time(s), want %d (all: %v)", ev, got, n, stats.TransitionCounts())
		}
	}
	names := stats.TransitionCounts()
	if names["open-diagnostic"] == 0 || names["drop"] == 0 || names["extend"] == 0 {
		t.Errorf("named transition counts = %v", names)
	}
}
