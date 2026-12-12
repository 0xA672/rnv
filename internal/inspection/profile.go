package inspection

// Profile filtering: results versus trajectory.
//
// A build log interleaves two streams. Trajectory is per-unit progress
// ("Compiling foo v0.1.0", "[ 37%] Building CXX object", "> Task :compileJava"):
// it is true only while the build runs and carries no decision. Results are the
// durable, decision-relevant residue of the run: diagnostics (errors and
// warnings, as whole blocks), verdicts and summaries, test and benchmark
// outcomes, and the provenance the report layer already emits.
//
// This file classifies both. Keep rules are severity-led ("error:", "warning:",
// "file:line:col:", "--- FAIL:", benchmark units) or verdict-shaped ("Finished",
// "test result:", "make: ***", "Error 2"); progress rules are verb-plus-unit,
// anchored at line start. The default report profile drops progress and keeps
// results, and every profile is a rendering view: the cached log and the
// exported jobs/*.log stay verbatim, and ProfileFull always recovers everything.
//
// Two invariants drive the implementation:
//
//   - Keep beats drop. A line matching any keep rule is never dropped, and once
//     a keep line opens a block nothing inside that block is dropped either, so
//     a failing test's captured stdout survives whatever it happens to contain.
//   - Blocks, not lines. A rustc diagnostic is a block: keeping only
//     "error[E0425]: ..." would lose the "--> src/lib.rs:12:5", the snippet and
//     the help line. Retention is therefore block-scoped, and the shapes are
//     named after the tools that produce them.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"regexp/syntax"
	"strings"
	"sync"
)

// Profile selects which classes of a log end up in a rendered artifact.
type Profile string

const (
	// ProfileFull renders every line, which is the behaviour before profiles
	// existed and the escape hatch that always recovers everything.
	ProfileFull Profile = "full"
	// ProfileResults keeps diagnostics, verdicts, test and benchmark outcomes.
	ProfileResults Profile = "results"
	// ProfileBench keeps benchmark outcomes plus failures and verdicts.
	ProfileBench Profile = "bench"
	// ProfileProgress keeps results and progress lines: rebuild and slow-build
	// diagnosis, where "which unit recompiled" is the question.
	ProfileProgress Profile = "progress"
)

// ParseProfile validates a --profile value.
func ParseProfile(s string) (Profile, error) {
	p := Profile(strings.ToLower(strings.TrimSpace(s)))
	switch p {
	case ProfileFull, ProfileResults, ProfileBench, ProfileProgress:
		return p, nil
	}
	return "", fmt.Errorf("--profile must be results, bench, progress or full, got %q", s)
}

// String returns the wire form.
func (p Profile) String() string { return string(p) }

// BlockKind classifies a retained block. The names describe what the block is,
// not which tool produced it, so a renderer needs no ecosystem knowledge.
type BlockKind string

const (
	KindError    BlockKind = "error"
	KindWarning  BlockKind = "warning"
	KindVerdict  BlockKind = "verdict"
	KindTest     BlockKind = "test"
	KindBench    BlockKind = "bench"
	KindProgress BlockKind = "progress"
	// KindKeep is a line retained by a user-supplied --keep rule.
	KindKeep BlockKind = "keep"
)

// retainedBy reports whether this profile keeps kind. It is the single place
// that decides what "results" means, so a new profile is one arm here rather
// than a scattered set of conditions.
func (p Profile) retainedBy(kind BlockKind) bool {
	if p == ProfileFull {
		return true
	}
	switch kind {
	case KindError, KindVerdict, KindTest:
		return true
	case KindWarning:
		// bench is the original use case: benchmark numbers plus the failures
		// that explain a bad one, without the warning noise of a full build.
		return p != ProfileBench
	case KindBench:
		return true
	case KindKeep:
		return true
	case KindProgress:
		return p == ProfileProgress
	}
	return p == ProfileProgress
}

// keepsProgress reports whether trajectory lines are rendered by this profile.
func (p Profile) keepsProgress() bool { return p == ProfileProgress || p == ProfileFull }

// Block is one retained unit of output: a diagnostic with its snippet, a verdict
// line, a failing test's captured output, or a benchmark table.
type Block struct {
	Kind BlockKind `json:"kind"`
	// Start is the 1-based line number of Lines[0] in the source log.
	Start int `json:"start_line"`
	// Lines are verbatim log lines, in order.
	Lines []string `json:"lines"`
	// Repeat counts further consecutive identical blocks collapsed into this
	// one, so a warning printed once per crate is reported ("×37") instead of
	// repeated 37 times.
	Repeat int `json:"repeat,omitempty"`
}

// Text returns the block's lines joined by newlines.
func (b Block) Text() string { return strings.Join(b.Lines, "\n") }

// ProfileStats is what a filtered render filtered, so the artifact can say so
// instead of silently looking complete.
type ProfileStats struct {
	// TotalLines is the number of lines scanned (a prefix of the log when the
	// scan stopped at a cap or on cancellation).
	TotalLines int `json:"total_lines"`
	// KeptLines counts lines that reached the artifact.
	KeptLines int `json:"kept_lines"`
	// Blocks counts emitted blocks before duplicate collapsing.
	Blocks int `json:"blocks"`
	// DroppedProgress counts trajectory lines that the profile omitted.
	DroppedProgress int `json:"dropped_progress"`
	// DroppedOther counts non-result lines that the profile omitted.
	DroppedOther int `json:"dropped_other"`
	// Collapsed counts identical blocks folded into their predecessor.
	Collapsed int `json:"collapsed"`
	// WarningsSuppressed counts warning blocks past the unique-warning cap.
	WarningsSuppressed int `json:"warnings_suppressed"`
	// BlocksCapped counts blocks closed early at the per-block line cap.
	BlocksCapped int `json:"blocks_capped"`
	// LinesCapped counts retained lines past the per-log cap.
	LinesCapped int `json:"lines_capped"`
	// TruncatedLines counts lines longer than the line limit, which were
	// retained and classified on a prefix only.
	TruncatedLines int `json:"truncated_lines"`
}

// Omitted reports how many scanned lines the profile did not render.
func (s ProfileStats) Omitted() int { return s.DroppedProgress + s.DroppedOther + s.LinesCapped }

// Filtered reports whether the render differs from the source log.
func (s ProfileStats) Filtered() bool {
	return s.Omitted() > 0 || s.Collapsed > 0 || s.WarningsSuppressed > 0 || s.BlocksCapped > 0
}

// ProfileOptions configures a filtered render.
type ProfileOptions struct {
	// Profile selects the class set. The zero value means ProfileFull, matching
	// the compatibility default everywhere.
	Profile Profile
	// Keep holds user-supplied "special needs" patterns: a line matching any of
	// them is retained regardless of class. Keep beats drop.
	Keep []*regexp.Regexp
	// Drop holds user-supplied patterns whose lines are dropped unless a keep
	// rule matched first and unless the line is inside an open block.
	Drop []*regexp.Regexp
	// MaxWarnings caps retained warning blocks (0 selects defaultMaxWarnings, a
	// negative value disables the cap).
	MaxWarnings int
	// MaxLine bounds a retained line, matching the scanners' line limit.
	MaxLine int
	// MaxKeptLines caps how many result lines one log contributes (0 selects
	// defaultMaxKeptLines, negative disables the cap).
	MaxKeptLines int
}

const (
	// defaultMaxWarnings is how many distinct warnings a filtered artifact
	// keeps before it summarises the rest: a log with 500 unique warnings has a
	// systemic cause, and the 500 lines do not help an agent more than the count.
	defaultMaxWarnings = 100
	// defaultMaxKeptLines bounds one log's contribution so a pathological
	// "result" block cannot turn a filtered artifact into the whole log.
	defaultMaxKeptLines = 50000
	// blockLineCap bounds one block. A section block (a failing test's captured
	// output, a panic trace) would otherwise be able to absorb an entire log;
	// at the cap the block closes and classification resumes, so retention stays
	// bounded without losing the block that follows.
	blockLineCap = 2000
)

// blockShape is how a keep line grows into a block. The three shapes cover the
// ecosystems rnv reads; a new tool is a rule pointing at one of them, never a
// new mechanism.
type blockShape uint8

const (
	// shapeLine is a self-contained result line: the next line starts something
	// else.
	shapeLine blockShape = iota
	// shapeDiagnostic continues while its lines are indented (rustc's "-->",
	// gcc's caret, the snippet gutter, "note:"/"help:") and ends at a blank line
	// or the next top-level message.
	shapeDiagnostic
	// shapeSection absorbs everything until the next result block starts, which
	// is what a failing test's captured stdout or a panic trace needs.
	shapeSection
)

// keepRule is one class of result line.
type keepRule struct {
	name  string
	kind  BlockKind
	shape blockShape
	re    *regexp.Regexp
}

// keepRules is ordered: the first match wins, so a specific diagnostic pattern
// precedes the generic "error:" fallback. Every rule pins at least one
// keepNeedle, which is what lets the gate skip the whole set for a line that
// cannot match any of them (see TestProfileGateCoversEveryKeepRule).
var keepRules = []keepRule{
	// Rust / cargo. A rustc diagnostic is the canonical block: message,
	// location, snippet, note and help.
	{"rustc-error", KindError, shapeDiagnostic, regexp.MustCompile(`^error(\[E\d+\])?: `)},
	{"rustc-warning", KindWarning, shapeDiagnostic, regexp.MustCompile(`^warning: `)},
	{"cargo-verdict", KindVerdict, shapeLine, regexp.MustCompile(`^\s*Finished `)},

	// gcc / clang / tsc / javac / go: severity-led "file:line[:col]:" lines.
	{"go-build-error", KindError, shapeDiagnostic, regexp.MustCompile(`^[^\s:]+\.go:\d+(:\d+)?: `)},
	{"file-line-error", KindError, shapeDiagnostic, regexp.MustCompile(`^[^:\s]+:\d+(:\d+)?: (fatal )?error: `)},
	{"file-line-warning", KindWarning, shapeDiagnostic, regexp.MustCompile(`^[^:\s]+:\d+(:\d+)?: warning: `)},
	{"msbuild-diagnostic", KindError, shapeDiagnostic, regexp.MustCompile(`^\S+\(\d+,\d+\): (error|warning) `)},
	{"compiler-error", KindError, shapeDiagnostic, regexp.MustCompile(`(?i)^\s*(fatal )?error: `)},
	{"compiler-warning", KindWarning, shapeDiagnostic, regexp.MustCompile(`(?i)^\s*(fatal )?warning: `)},
	{"linker-error", KindError, shapeLine, regexp.MustCompile(`(?i)(undefined reference to|multiple definition of)`)},
	{"warnings-summary", KindVerdict, shapeLine, regexp.MustCompile(`^\d+ warnings? (and \d+ errors? )?(generated|emitted)`)},
	{"segfault", KindError, shapeLine, regexp.MustCompile(`(?i)segmentation fault`)},

	// make / cmake / ninja / gradle / maven verdicts.
	{"make-verdict", KindVerdict, shapeLine, regexp.MustCompile(`^make(\[\d+\])?: \*\*\*`)},
	{"ninja-verdict", KindVerdict, shapeLine, regexp.MustCompile(`^ninja: build stopped`)},
	{"ninja-error", KindError, shapeDiagnostic, regexp.MustCompile(`^ninja: error: `)},
	{"cmake-error", KindError, shapeDiagnostic, regexp.MustCompile(`^CMake Error`)},
	{"gradle-verdict", KindVerdict, shapeLine, regexp.MustCompile(`^BUILD (FAILED|SUCCESSFUL)`)},
	{"gradle-failure", KindError, shapeSection, regexp.MustCompile(`^FAILURE: Build failed`)},
	{"gradle-what-went-wrong", KindError, shapeSection, regexp.MustCompile(`^> What went wrong`)},
	{"maven-error", KindError, shapeDiagnostic, regexp.MustCompile(`^\[ERROR\] `)},
	{"maven-tests", KindTest, shapeLine, regexp.MustCompile(`^Tests run: \d+, Failures: `)},

	// Test runners: Go, cargo, pytest, jest.
	{"go-panic", KindError, shapeSection, regexp.MustCompile(`^(panic: |fatal error: )`)},
	{"go-test-failure", KindTest, shapeSection, regexp.MustCompile(`^--- FAIL: \S`)},
	{"go-test-package", KindTest, shapeLine, regexp.MustCompile(`^FAIL\b`)},
	{"go-test-ok", KindVerdict, shapeLine, regexp.MustCompile(`^ok\s+\S+`)},
	{"go-test-result", KindTest, shapeLine, regexp.MustCompile(`^test result: `)},
	{"pytest-failures", KindTest, shapeSection, regexp.MustCompile(`^=+ FAILURES =+$`)},
	{"pytest-failed", KindTest, shapeLine, regexp.MustCompile(`^(FAILED|ERROR) `)},
	{"pytest-summary", KindTest, shapeLine, regexp.MustCompile(`^=+ short test summary info =+$`)},
	{"jest-summary", KindTest, shapeLine, regexp.MustCompile(`^(Tests|Test Suites):\s+\d`)},

	// Benchmarks: criterion blocks and Go's BenchmarkX-N lines.
	{"bench-criterion-header", KindBench, shapeSection, regexp.MustCompile(`^Benchmarking `)},
	{"bench-criterion-line", KindBench, shapeLine, regexp.MustCompile(`^(time|thrpt|slope|mean|median|R²):\s+`)},
	{"bench-go-line", KindBench, shapeLine, regexp.MustCompile(`^Benchmark\S+-\d+\s`)},
	{"bench-go-unit", KindBench, shapeLine, regexp.MustCompile(`^\s+\S+\s+\d+\s+[\d.]+\s+ns/op`)},
	{"bench-go-meta", KindBench, shapeLine, regexp.MustCompile(`^(goos|goarch|pkg|cpu): `)},

	// Runner annotations, npm, JVM, and the generic failure vocabulary.
	{"github-error", KindError, shapeLine, regexp.MustCompile(`^##\[error\]`)},
	{"github-command", KindError, shapeLine, regexp.MustCompile(`::error( |::)`)},
	{"npm-error", KindError, shapeLine, regexp.MustCompile(`(?i)^npm ERR!`)},
	{"java-exception", KindError, shapeDiagnostic, regexp.MustCompile(`^\s*Exception in thread |^\s*Caused by: `)},
	{"timeout", KindError, shapeLine, regexp.MustCompile(`(?i)^\s*(timed out|timeout)( after|:|$)`)},
	{"assertion", KindError, shapeLine, regexp.MustCompile(`(?i)^\s*assert(ion)?(error| failed)`)},
	{"process-exit", KindVerdict, shapeLine, regexp.MustCompile(`(?i)process completed with exit code \d+`)},
}

// continuationRules are lines that belong to the diagnostic block above them.
// They are only consulted while a block is open, so they need no gate: a
// top-level match here would never start a block on its own.
var continuationRules = []*regexp.Regexp{
	// rustc: "--> file:line:col", "123 | code", "   | ^^^", "= help: ...",
	// "note: ...", "help: ...". The leading-space rule covers the gutter and the
	// snippet; the explicit ones cover rustc's column-0 note and help lines.
	regexp.MustCompile(`^\s`),
	regexp.MustCompile(`^(note|help): `),
	regexp.MustCompile(`^=+ ?(note|help|warning|remark): `),
	// A go test failure's captured output separator and the trailing summary.
	regexp.MustCompile(`^---- \S+ ----$`),
	regexp.MustCompile(`^failures:$`),
}

// keepNeedles is a superset of the literal fragments every keep rule must
// contain, compared ASCII case-insensitively. A line containing none of them
// cannot be a result line, so the classifier skips forty regular expressions
// for the overwhelming majority of CI output.
//
// Keeping the list a superset is a correctness invariant, not a heuristic:
// TestProfileGateCoversEveryKeepRule derives each rule's required needles the
// way initPatternMasks does and fails when a rule pins none of them, so adding a
// rule without extending the gate cannot silently lose results.
//
// Needles for (?i) patterns avoid s and k, whose Unicode fold orbits (ſ and the
// Kelvin sign) are outside ASCII folding; "asser" covers "assertion" and
// "assert".
var keepNeedles = [][]byte{
	[]byte("err"), // rustc-error, file-line-error, compiler-error, maven-error,
	//                                 github-error, github-command, npm-error, pytest-failed
	[]byte("warn"),      // rustc-warning, file-line-warning, compiler-warning, warnings-summary
	[]byte("fail"),      // go-test-failure, go-test-package, pytest-failed, gradle-failure
	[]byte("pani"),      // go-panic
	[]byte("except"),    // java-exception
	[]byte("caused"),    // java-exception
	[]byte("egment"),    // segfault ("segmentation fault")
	[]byte("time"),      // timeout, and "timed out"
	[]byte("asser"),     // assertion
	[]byte("make"),      // make-verdict
	[]byte("cmake"),     // cmake-error
	[]byte("ninja"),     // ninja-verdict, ninja-error
	[]byte("build"),     // gradle-verdict, ninja-verdict ("build stopped")
	[]byte("test"),      // go-test-result, maven-tests, jest-summary
	[]byte("bench"),     // bench-criterion-header, bench-go-line
	[]byte("time:"),     // bench-criterion-line
	[]byte("thrpt"),     // bench-criterion-line
	[]byte("ok"),        // go-test-ok
	[]byte("finish"),    // cargo-verdict
	[]byte("exit code"), // process-exit
	[]byte(".go:"),      // go-build-error
	[]byte("ns/op"),     // bench-go-unit
	[]byte("goos"),      // bench-go-meta
	[]byte("pkg:"),      // bench-go-meta
	[]byte("cpu:"),      // bench-go-meta
	[]byte("summary"),   // pytest-summary
	[]byte("undefin"),   // linker-error ("undefined reference to")
	[]byte("multipl"),   // linker-error ("multiple definition of")
	[]byte("wrong"),     // gradle-what-went-wrong
}

var (
	keepMaskOnce sync.Once
	// keepMasks[i] is the needle mask every match of keepRules[i] must satisfy.
	keepMasks []uint32
	keepGate  *automaton
)

// initKeepMasks derives the per-rule needle masks and compiles the gate.
func initKeepMasks() {
	keepGate = buildGateAutomaton(keepNeedles)
	masks := make([]uint32, len(keepRules))
	for i, r := range keepRules {
		masks[i] = allNeedles
		tree, err := syntax.Parse(r.re.String(), syntax.Perl)
		if err != nil {
			continue
		}
		if m := requiredNeedleMask(tree, keepNeedles); m != 0 {
			masks[i] = m
		}
	}
	keepMasks = masks
}

// matchKeep returns the first keep rule matching text, or nil. The gate makes a
// line that cannot be a result cost one automaton pass instead of forty regexp
// evaluations, and the per-rule mask runs only the rules the line could match.
func matchKeep(text []byte) *keepRule {
	if len(keepRules) == 0 {
		return nil
	}
	keepMaskOnce.Do(initKeepMasks)
	if keepGate == nil {
		return nil
	}
	hit := keepGate.MatchIDs(text)
	if hit == 0 {
		return nil
	}
	for i := range keepRules {
		if hit&keepMasks[i] == 0 {
			continue
		}
		if keepRules[i].re.Match(text) {
			return &keepRules[i]
		}
	}
	return nil
}

// isContinuation reports whether text belongs to the open diagnostic block
// rather than starting a new one.
func isContinuation(text []byte) bool {
	for _, re := range continuationRules {
		if re.Match(text) {
			return true
		}
	}
	return false
}

// progressVerbs are the leading tokens of trajectory lines. A progress line is
// verb plus unit and is anchored at the start of the line, so a first-token
// lookup is exactly the shape progress has — and it costs one map hit instead of
// a regexp per verb.
var progressVerbs = map[string]bool{
	"compiling":   true,
	"fresh":       true,
	"checking":    true,
	"downloading": true,
	"downloaded":  true,
	"uploading":   true,
	"updating":    true,
	"blocking":    true,
	"doc-tests":   true,
	"running":     true,
	"ignored":     true,
	"installing":  true,
	"building":    true,
	"linking":     true,
	"generating":  true,
	"scanning":    true,
	"entering":    true,
	"leaving":     true,
	"configuring": true,
	"detecting":   true,
	"collecting":  true,
	"resolving":   true,
	"preparing":   true,
	"fetching":    true,
	"pulling":     true,
	"extracting":  true,
	"waiting":     true,
	"sending":     true,
	"removing":    true,
	"step":        true,
	"pushing":     true,
	"cloning":     true,
	"unpacking":   true,
}

// progressNeedles are the shape rules that are not verb-led.
var progressNeedles = []*regexp.Regexp{
	regexp.MustCompile(`^\[?\s*\d+%`),         // "[ 37%] Building", "37%|"
	regexp.MustCompile(`^> (Task|Configure)`), // Gradle
	regexp.MustCompile(`^go: \w+ `),           // "go: downloading ..."
	regexp.MustCompile(`^npm (WARN|http|notice)`),
	regexp.MustCompile(`^Requirement already satisfied`),
	regexp.MustCompile(`^-- `),       // "-- Entering directory"
	regexp.MustCompile(`^\[INFO\] `), // Maven build chatter
	regexp.MustCompile(`^\s*\+ `),    // traced shell command echoes
}

// maxProgressToken bounds the first-token lookup: a "line" whose first token is
// longer than any verb cannot be a progress line, and the slice must not grow
// with a pathological prefix.
const maxProgressToken = 24

// isProgress reports whether text is trajectory: a progress verb plus its unit,
// an ecosystem progress shape, or a percentage line.
func isProgress(text []byte) bool {
	t := bytes.TrimLeft(text, " \t")
	if len(t) == 0 {
		return false
	}
	// First token, ASCII-lowercased, without allocating: the verb set is small
	// and every key is ASCII.
	n := 0
	for n < len(t) && n < maxProgressToken && t[n] != ' ' && t[n] != '\t' {
		n++
	}
	if n > 0 && n <= maxProgressToken {
		var buf [maxProgressToken]byte
		token := buf[:n]
		for i := 0; i < n; i++ {
			token[i] = asciiFold[t[i]]
		}
		// A trailing colon is part of the shape ("> Task :") and not of a verb.
		if progressVerbs[string(token)] {
			return true
		}
	}
	for _, re := range progressNeedles {
		if re.Match(t) {
			return true
		}
	}
	return false
}

// isBlank reports whether text carries no content once spaces and tabs are
// stripped. A whitespace-only line separates diagnostics exactly like an empty
// one.
func isBlank(text []byte) bool {
	for _, c := range text {
		if c != ' ' && c != '\t' && c != '\r' {
			return false
		}
	}
	return true
}

// KeptLine is one retained line in a streamed filtered render.
type KeptLine struct {
	// Number is the 1-based line number in the source log.
	Number int
	Text   string
	Kind   BlockKind
	// Repeat, set on the line that closes a block, counts identical consecutive
	// blocks collapsed into it.
	Repeat int
}

// Blocks scans r and returns the retained blocks in log order.
//
// It is the report path's entry point: blocks keep their line numbers so a
// rendered diagnostic still points at the source log. ProfileFull is not
// filtered at all and returns no blocks; callers render the log itself instead.
func Blocks(ctx context.Context, r io.Reader, opt ProfileOptions) ([]Block, ProfileStats, error) {
	if opt.Profile == "" {
		opt.Profile = ProfileFull
	}
	if opt.Profile == ProfileFull {
		stats, err := countLines(ctx, r, opt.MaxLine)
		return nil, stats, err
	}
	var out []Block
	stats, err := scanProfile(ctx, r, opt, func(b Block) error {
		out = append(out, b)
		return nil
	})
	return out, stats, err
}

// StreamProfile scans r and delivers each retained line in log order, so a
// caller can print a filtered log without holding it in memory.
func StreamProfile(ctx context.Context, r io.Reader, opt ProfileOptions, emit func(KeptLine) error) (ProfileStats, error) {
	if opt.Profile == "" {
		opt.Profile = ProfileFull
	}
	if opt.Profile == ProfileFull {
		// Nothing is filtered: copy the stream, byte for byte.
		return streamAll(ctx, r, opt.MaxLine, emit)
	}
	return scanProfile(ctx, r, opt, func(b Block) error {
		for i, line := range b.Lines {
			kl := KeptLine{Number: b.Start + i, Text: line, Kind: b.Kind}
			if i == len(b.Lines)-1 {
				kl.Repeat = b.Repeat
			}
			if err := emit(kl); err != nil {
				return err
			}
		}
		return nil
	})
}

// countLines reports the line count of an unfiltered scan, which is the honest
// denominator for a profile statistic that did not filter anything.
func countLines(ctx context.Context, r io.Reader, maxLine int) (ProfileStats, error) {
	var stats ProfileStats
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	sc := newLineScanner(r, maxLine)
	n := 0
	for {
		_, truncated, err := sc.nextBytes()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return stats, err
		}
		n++
		if truncated {
			stats.TruncatedLines++
		}
		if err := ctxDone(ctx, n); err != nil {
			return stats, err
		}
	}
	stats.TotalLines = n
	stats.KeptLines = n
	return stats, nil
}

// streamAll is the ProfileFull line stream: every line, unmodified.
func streamAll(ctx context.Context, r io.Reader, maxLine int, emit func(KeptLine) error) (ProfileStats, error) {
	var stats ProfileStats
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	sc := newLineScanner(r, maxLine)
	n := 0
	for {
		text, truncated, err := sc.nextBytes()
		if errors.Is(err, io.EOF) {
			return stats, nil
		}
		if err != nil {
			return stats, err
		}
		n++
		stats.TotalLines++
		stats.KeptLines++
		if truncated {
			stats.TruncatedLines++
		}
		if err := ctxDone(ctx, n); err != nil {
			return stats, err
		}
		if err := emit(KeptLine{Number: n, Text: string(text), Kind: KindKeep}); err != nil {
			return stats, err
		}
	}
}

// profileScan holds the classification state machine.
type profileScan struct {
	opt   ProfileOptions
	stats ProfileStats
	emit  func(Block) error

	open  bool
	kind  BlockKind
	shape blockShape
	start int
	lines []string

	// pending is the block awaiting emission: one block of lookahead is what
	// consecutive-duplicate collapsing needs, and it bounds the memory the
	// renderer holds to one block.
	pending *Block

	warnings int
}

// scanProfile runs the state machine over r, emitting retained blocks to sink.
func scanProfile(ctx context.Context, r io.Reader, opt ProfileOptions, sink func(Block) error) (ProfileStats, error) {
	c := &profileScan{opt: opt, emit: sink}
	if c.opt.MaxLine <= 0 {
		c.opt.MaxLine = DefaultMaxLineBytes
	}
	if err := ctx.Err(); err != nil {
		return c.stats, err
	}
	sc := newLineScanner(r, c.opt.MaxLine)
	n := 0
	for {
		text, truncated, err := sc.nextBytes()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			// A read failure still reports what was retained before it, so the
			// artifact is not silently empty.
			_ = c.closeBlock()
			_ = c.flush()
			return c.stats, err
		}
		n++
		c.stats.TotalLines++
		if truncated {
			c.stats.TruncatedLines++
		}
		if err := ctxDone(ctx, n); err != nil {
			_ = c.closeBlock()
			_ = c.flush()
			return c.stats, err
		}
		if err := c.line(n, text); err != nil {
			return c.stats, err
		}
	}
	if err := c.closeBlock(); err != nil {
		return c.stats, err
	}
	if err := c.flush(); err != nil {
		return c.stats, err
	}
	return c.stats, nil
}

// line classifies one source line. The loop re-runs after closing a block so the
// line that ended one block can start the next without being counted twice.
func (c *profileScan) line(n int, text []byte) error {
	for {
		if c.open {
			if c.closeBoundary(text) {
				if err := c.closeBlock(); err != nil {
					return err
				}
				if isBlank(text) {
					// A blank line ends a diagnostic block and is not itself a
					// result; it is formatting, not content.
					c.stats.DroppedOther++
					return nil
				}
				continue
			}
			if c.appendLine(n, text) {
				return nil
			}
			// The block hit its line cap: it was closed and the line re-enters
			// the classifier as a fresh block.
			continue
		}

		if isBlank(text) {
			c.stats.DroppedOther++
			return nil
		}
		if r := matchKeep(text); r != nil && c.opt.Profile.retainedBy(r.kind) {
			c.startBlock(n, r.kind, r.shape, text)
			return nil
		}
		if c.matches(c.opt.Keep, text) {
			c.startBlock(n, KindKeep, shapeLine, text)
			return nil
		}
		if c.matches(c.opt.Drop, text) {
			c.stats.DroppedOther++
			return nil
		}
		progress := isProgress(text)
		if progress && c.opt.Profile.keepsProgress() {
			c.startBlock(n, KindProgress, shapeLine, text)
			return nil
		}
		if c.opt.Profile.keepsProgress() && !progress {
			// The progress profile is results plus trajectory; anything else is
			// neither and is still dropped, so the artifact stays a log of
			// decisions rather than a copy of the raw stream.
			c.stats.DroppedOther++
			return nil
		}
		if progress {
			c.stats.DroppedProgress++
		} else {
			c.stats.DroppedOther++
		}
		return nil
	}
}

// closeBoundary reports whether text ends the open block.
func (c *profileScan) closeBoundary(text []byte) bool {
	blank := isBlank(text)
	if blank {
		return c.shape != shapeSection
	}
	switch c.shape {
	case shapeLine:
		return true
	case shapeDiagnostic:
		if matchKeep(text) == nil {
			return false
		}
		return !isContinuation(text)
	case shapeSection:
		// A section absorbs captured output, so only a top-level result line
		// ends it: an indented "error:" inside a failing test's stdout is that
		// test's output, not a new block. This also gives each top-level
		// "--- FAIL: TestX" its own block instead of one enormous section.
		if !topLevel(text) {
			return false
		}
		return matchKeep(text) != nil
	}
	return false
}

// topLevel reports whether text starts at column 0, which is how a build tool
// distinguishes its own messages from the output it captured.
func topLevel(text []byte) bool {
	return len(text) > 0 && text[0] != ' ' && text[0] != '\t'
}

// appendLine adds one line to the open block, closing it first when it reached
// the per-block cap. It returns false when the block was closed, so the caller
// re-classifies the line.
func (c *profileScan) appendLine(n int, text []byte) bool {
	if len(c.lines) >= blockLineCap {
		c.stats.BlocksCapped++
		c.closeBlock()
		return false
	}
	if c.maxKept() > 0 && c.stats.KeptLines >= c.maxKept() {
		c.stats.LinesCapped++
		return true
	}
	c.lines = append(c.lines, string(text))
	c.stats.KeptLines++
	return true
}

// maxKept resolves the per-log kept-line cap.
func (c *profileScan) maxKept() int {
	if c.opt.MaxKeptLines == 0 {
		return defaultMaxKeptLines
	}
	return c.opt.MaxKeptLines
}

// startBlock closes any open block and opens a new one with text.
func (c *profileScan) startBlock(n int, kind BlockKind, shape blockShape, text []byte) {
	c.closeBlock()
	if c.maxKept() > 0 && c.stats.KeptLines >= c.maxKept() {
		c.stats.LinesCapped++
		return
	}
	c.open = true
	c.kind = kind
	c.shape = shape
	c.start = n
	c.lines = append(c.lines[:0], string(text))
	c.stats.KeptLines++
}

// closeBlock finishes the open block, if any, and offers it to the emitter.
func (c *profileScan) closeBlock() error {
	if !c.open {
		return nil
	}
	b := Block{Kind: c.kind, Start: c.start, Lines: c.lines}
	c.open = false
	c.kind = ""
	c.shape = shapeLine
	c.lines = nil
	return c.offer(b)
}

// offer emits b unless it duplicates the block still awaiting emission, which
// is how a warning printed once per crate collapses to one block with a count.
func (c *profileScan) offer(b Block) error {
	c.stats.Blocks++
	if c.pending != nil && sameBlock(*c.pending, b) {
		c.pending.Repeat++
		c.stats.Collapsed++
		return nil
	}
	if err := c.emitPending(); err != nil {
		return err
	}
	c.pending = &b
	return nil
}

// emitPending writes the awaiting block, applying the unique-warning cap.
func (c *profileScan) emitPending() error {
	if c.pending == nil {
		return nil
	}
	b := *c.pending
	c.pending = nil
	if b.Kind == KindWarning {
		limit := c.opt.MaxWarnings
		if limit == 0 {
			limit = defaultMaxWarnings
		}
		if limit > 0 && c.warnings >= limit {
			c.stats.WarningsSuppressed++
			return nil
		}
		c.warnings++
	}
	if c.emit == nil {
		return nil
	}
	return c.emit(b)
}

// flush emits the block still awaiting emission at end of input.
func (c *profileScan) flush() error { return c.emitPending() }

// sameBlock reports whether two blocks carry the same result. Text equality is
// the test, not position: the same warning emitted once per crate is one result
// reported 37 times, and its snippet already names the location. The first
// block's line number is kept, so the reference still points at a real line.
func sameBlock(a, b Block) bool {
	if a.Kind != b.Kind || len(a.Lines) != len(b.Lines) {
		return false
	}
	for i := range a.Lines {
		if a.Lines[i] != b.Lines[i] {
			return false
		}
	}
	return true
}

// matches reports whether any user rule matches text.
func (c *profileScan) matches(rules []*regexp.Regexp, text []byte) bool {
	for _, re := range rules {
		if re.Match(text) {
			return true
		}
	}
	return false
}
