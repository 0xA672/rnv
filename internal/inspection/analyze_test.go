package inspection

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"regexp/syntax"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestAnalyzeMatchesSeparatePasses is the parity contract for the fused scan: it
// is an optimization over two reads, not a second definition of "finding" or
// "result". Any drift between Analyze and StreamErrors+Blocks fails here.
func TestAnalyzeMatchesSeparatePasses(t *testing.T) {
	logs := map[string][]byte{
		"synth":   synthLog(64 << 10),
		"crafted": []byte(craftedAnalysisLog()),
		"empty":   nil,
	}
	for name, data := range logs {
		for _, profile := range []Profile{ProfileResults, ProfileBench, ProfileProgress} {
			// Separate passes.
			findings, fstats, err := StreamErrorsWithStats(context.Background(), bytes.NewReader(data), 50, DefaultMaxLineBytes)
			if err != nil {
				t.Fatalf("%s/%s: findings: %v", name, profile, err)
			}
			popt := ProfileOptions{Profile: profile, MaxLine: DefaultMaxLineBytes}
			blocks, bstats, err := Blocks(context.Background(), bytes.NewReader(data), popt)
			if err != nil {
				t.Fatalf("%s/%s: blocks: %v", name, profile, err)
			}

			// Fused pass.
			an, err := Analyze(context.Background(), bytes.NewReader(data), AnalysisOptions{
				Findings:    true,
				MaxFindings: 50,
				Profile:     popt,
				MaxLine:     DefaultMaxLineBytes,
			})
			if err != nil {
				t.Fatalf("%s/%s: analyze: %v", name, profile, err)
			}

			if len(an.Findings) != len(findings) {
				t.Fatalf("%s/%s: analyze found %d findings, separate scan found %d", name, profile, len(an.Findings), len(findings))
			}
			for i := range findings {
				if an.Findings[i] != findings[i] {
					t.Errorf("%s/%s: finding %d differs: %+v vs %+v", name, profile, i, an.Findings[i], findings[i])
				}
			}
			if an.TruncatedLines != fstats.TruncatedLines {
				t.Errorf("%s/%s: truncated = %d, want %d", name, profile, an.TruncatedLines, fstats.TruncatedLines)
			}
			if len(an.Blocks) != len(blocks) {
				t.Fatalf("%s/%s: analyze produced %d blocks, separate scan produced %d", name, profile, len(an.Blocks), len(blocks))
			}
			for i := range blocks {
				if an.Blocks[i].Kind != blocks[i].Kind || an.Blocks[i].Start != blocks[i].Start ||
					an.Blocks[i].Repeat != blocks[i].Repeat || strings.Join(an.Blocks[i].Lines, "\n") != strings.Join(blocks[i].Lines, "\n") {
					t.Errorf("%s/%s: block %d differs:\n%+v\nvs\n%+v", name, profile, i, an.Blocks[i], blocks[i])
				}
			}
			if an.Stats != bstats {
				t.Errorf("%s/%s: stats differ: %+v vs %+v", name, profile, an.Stats, bstats)
			}
		}
	}
}

// TestAnalyzeFindingsCapDoesNotHideBlocks pins the cap semantics: past the finding
// cap, extraction stops but classification continues, so a result after the 50th
// finding is still rendered.
func TestAnalyzeFindingsCapDoesNotHideBlocks(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&b, "error: boom %d\n\n", i)
	}
	b.WriteString("Finished `dev` profile in 1.00s\n")
	an, err := Analyze(context.Background(), strings.NewReader(b.String()), AnalysisOptions{
		Findings:    true,
		MaxFindings: 50,
		Profile:     ProfileOptions{Profile: ProfileResults},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(an.Findings) != 50 {
		t.Fatalf("findings = %d, want the cap of 50", len(an.Findings))
	}
	got := joinBlocks(an.Blocks)
	if !strings.Contains(got, "Finished `dev` profile in 1.00s") {
		t.Errorf("a result after the findings cap was lost:\n%s", got)
	}
}

// TestAnalyzeWithoutFindingsSkipsExtraction checks the green-job fast path: the
// caller that does not want findings gets none, and the blocks are still complete.
func TestAnalyzeWithoutFindingsSkipsExtraction(t *testing.T) {
	content := craftedAnalysisLog()
	an, err := Analyze(context.Background(), strings.NewReader(content), AnalysisOptions{
		Findings: false,
		Profile:  ProfileOptions{Profile: ProfileResults},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(an.Findings) != 0 {
		t.Errorf("findings = %d, want 0 when extraction is disabled", len(an.Findings))
	}
	blocks, _, err := Blocks(context.Background(), strings.NewReader(content), ProfileOptions{Profile: ProfileResults})
	if err != nil {
		t.Fatal(err)
	}
	if joinBlocks(an.Blocks) != joinBlocks(blocks) {
		t.Errorf("blocks differ with findings disabled:\n%s\nvs\n%s", joinBlocks(an.Blocks), joinBlocks(blocks))
	}
}

// craftedAnalysisLog mixes trajectory, diagnostics, a failing test, a benchmark
// and consecutive duplicates, so the parity tests exercise every classifier path.
func craftedAnalysisLog() string {
	return strings.Join([]string{
		"   Compiling demo v0.1.0",
		"warning: unused variable: `x`",
		" --> src/lib.rs:5:9",
		"",
		"warning: unused variable: `x`",
		" --> src/lib.rs:5:9",
		"",
		"error[E0425]: cannot find value `y` in this scope",
		" --> src/main.rs:2:5",
		"  |",
		"2 |     y",
		"  |     ^ not found in this scope",
		"",
		"---- FAIL: TestParse ----",
		"    parse_test.go:14: unexpected output",
		"        Compiling inner v0.2.0",
		"",
		"--- FAIL: TestParse (0.01s)",
		"    parse_test.go:14: unexpected output",
		"",
		"goos: linux",
		"BenchmarkParse-8   \t1000000\t       1024 ns/op",
		"test result: FAILED. 0 passed; 1 failed",
		"make: *** [Makefile:2: all] Error 2",
		"   Fresh inner v0.2.0",
		"",
	}, "\n")
}

// TestIsProgressAllocationFree pins the hot-path property: classifying a line as
// trajectory must not allocate, so the profile scan over a large log is dominated
// by line scanning rather than garbage.
func TestIsProgressAllocationFree(t *testing.T) {
	lines := [][]byte{
		[]byte("   Compiling demo v0.1.0"),
		[]byte("[ 37%] Building CXX object CMakeFiles/x.dir/main.cpp.o"),
		[]byte("error: could not compile `demo` due to 1 previous error"),
		[]byte("an ordinary log line of the sort that dominates a real build log"),
		[]byte(""),
		[]byte("> Task :compileJava"),
	}
	for _, line := range lines {
		allocs := testing.AllocsPerRun(1000, func() {
			_ = isProgress(line)
		})
		if allocs != 0 {
			t.Errorf("isProgress(%q) allocated %.1f time(s) per call, want 0", line, allocs)
		}
	}
}

// TestProgressShapeGateIsSound derives the possible first bytes of every shape
// rule structurally from its regexp and requires the declared gate to cover them
// (after the leading-whitespace trim isProgress applies). A new rule whose gate is
// wrong fails here instead of silently never matching.
func TestProgressShapeGateIsSound(t *testing.T) {
	trimmed := [256]bool{' ': true, '\t': true, '\r': true, '\n': true, '\f': true, '\v': true}
	witnesses := map[string]string{
		"percent":       "37%|███ 3/8",
		"gradle-task":   "> Task :compileJava",
		"go-progress":   "go: downloading github.com/x/y v1.2.3",
		"npm-progress":  "npm http fetch GET 200 https://registry.npmjs.org/x",
		"pip-satisfied": "Requirement already satisfied: urllib3",
		"make-enter":    "-- Entering directory '/build'",
		"maven-info":    "[INFO] Scanning for projects...",
		"shell-echo":    "+ go build ./...",
	}
	if len(witnesses) != len(progressShapes) {
		t.Fatalf("witness table has %d entries, progressShapes has %d: every rule needs one", len(witnesses), len(progressShapes))
	}
	for i, shape := range progressShapes {
		w, ok := witnesses[shape.name]
		if !ok {
			t.Fatalf("no witness for progress shape %q", shape.name)
		}
		if !shape.re.MatchString(w) {
			t.Errorf("witness for %q does not match its rule: %q", shape.name, w)
		}
		if !isProgress([]byte(w)) {
			t.Errorf("isProgress(%q) = false for shape %q", w, shape.name)
		}
		// The structurally derived first bytes (minus whitespace the trim removes)
		// must be declared, or the gate would skip the rule.
		derived := firstBytesOf(shape.re)
		for b := 0; b < 256; b++ {
			if !derived[b] || trimmed[b] {
				continue
			}
			if strings.IndexByte(shape.first, byte(b)) < 0 {
				t.Errorf("shape %q can start with %q, which its declared first-byte set %q does not cover",
					shape.name, byte(b), shape.first)
			}
		}
		// The dispatch bit table must route the witness to the rule.
		tb := bytes.TrimLeft([]byte(w), " \t")
		if progressFirst[tb[0]]&(1<<uint(i)) == 0 {
			t.Errorf("progressFirst[%q] does not route %q to rule %q", tb[0], w, shape.name)
		}
	}
}

// firstBytesOf returns the set of bytes a regexp can start with, derived from its
// parse tree rather than from a hand table: literals, character classes,
// alternation and the empty-matching repetition forms are all walked.
func firstBytesOf(re *regexp.Regexp) (set [256]bool) {
	tree, err := syntax.Parse(re.String(), syntax.Perl)
	if err != nil {
		return set
	}
	var add func(*syntax.Regexp)
	add = func(n *syntax.Regexp) {
		switch n.Op {
		case syntax.OpLiteral:
			if len(n.Rune) > 0 && n.Rune[0] < utf8.RuneSelf {
				set[byte(n.Rune[0])] = true
			}
		case syntax.OpCharClass:
			for i := 0; i+1 < len(n.Rune); i += 2 {
				lo, hi := n.Rune[i], n.Rune[i+1]
				if lo < 0 {
					lo = 0
				}
				if hi > 255 {
					hi = 255
				}
				for r := lo; r <= hi; r++ {
					set[byte(r)] = true
				}
			}
		case syntax.OpAnyChar, syntax.OpAnyCharNotNL:
			for i := range set {
				set[i] = true
			}
		case syntax.OpCapture:
			add(n.Sub[0])
		case syntax.OpConcat:
			for _, sub := range n.Sub {
				add(sub)
				if !matchesEmpty(sub) {
					break
				}
			}
		case syntax.OpAlternate:
			for _, sub := range n.Sub {
				add(sub)
			}
		case syntax.OpPlus:
			add(n.Sub[0])
		case syntax.OpRepeat:
			add(n.Sub[0])
		case syntax.OpStar, syntax.OpQuest:
			add(n.Sub[0])
		}
	}
	add(tree)
	return set
}

// matchesEmpty reports whether a parsed regexp can match the empty string, which
// is what lets a concatenation's first-byte set continue past it.
func matchesEmpty(n *syntax.Regexp) bool {
	switch n.Op {
	case syntax.OpEmptyMatch, syntax.OpBeginText, syntax.OpEndText, syntax.OpBeginLine,
		syntax.OpEndLine, syntax.OpWordBoundary, syntax.OpNoWordBoundary:
		return true
	case syntax.OpQuest, syntax.OpStar:
		return true
	case syntax.OpRepeat:
		return n.Min == 0
	case syntax.OpAlternate:
		for _, sub := range n.Sub {
			if matchesEmpty(sub) {
				return true
			}
		}
		return false
	case syntax.OpConcat:
		for _, sub := range n.Sub {
			if !matchesEmpty(sub) {
				return false
			}
		}
		return true
	case syntax.OpCapture, syntax.OpPlus:
		return matchesEmpty(n.Sub[0])
	}
	return false
}
