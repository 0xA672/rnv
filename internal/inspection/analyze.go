package inspection

// Single-pass analysis: findings and profile blocks in one read.
//
// The report path needs both streams of a job log — heuristic findings and, when
// a profile other than full is selected, the retained result blocks. Producing
// them with two passes meant reading (and gating, and classifying) every line
// twice and opening the file twice. Analyze fuses them into one scan: one pass,
// one open, one line scanner, and the same findings and blocks the separate
// entry points produce. The parity test (TestAnalyzeMatchesSeparatePasses) is
// what keeps the two paths from drifting: Analyze is an optimization, not a
// second definition of "finding" or "result".

import (
	"context"
	"errors"
	"io"
	"strings"
)

// AnalysisOptions configures one fused pass over a log.
type AnalysisOptions struct {
	// Findings enables heuristic finding extraction. When false the gated
	// classifier is skipped entirely: a caller that only wants blocks on a green
	// job should not pay for findings it will not read.
	Findings bool
	// MaxFindings caps the findings (0 selects the historical default of 200, a
	// negative value means uncapped). Lines past the cap are still classified for
	// blocks; only finding extraction stops, so the cap cannot hide a result.
	MaxFindings int
	// Profile configures the block extraction. An empty or full profile extracts
	// no blocks and only counts lines, matching Blocks.
	Profile ProfileOptions
	// MaxLine bounds a scanned line, as in the other scanners.
	MaxLine int
}

// Analysis is what one fused pass produced.
type Analysis struct {
	Findings []Finding
	// TruncatedLines counts lines longer than the line limit, for the honest
	// "matched on a prefix only" note.
	TruncatedLines int
	// Blocks are the retained result blocks, in log order. Empty for ProfileFull.
	Blocks []Block
	// Stats is the profile accounting (or the line counts for ProfileFull).
	Stats ProfileStats
}

// Analyze scans r once and returns both the findings and the profile blocks.
//
// Cancellation is checked on the same amortized cadence as the other scans, and a
// read failure returns what was produced up to it rather than discarding it.
func Analyze(ctx context.Context, r io.Reader, opt AnalysisOptions) (Analysis, error) {
	var out Analysis
	if opt.MaxLine <= 0 {
		opt.MaxLine = DefaultMaxLineBytes
	}
	if opt.Profile.Profile == "" {
		opt.Profile.Profile = ProfileFull
	}
	maxFindings := opt.MaxFindings
	if opt.Findings && maxFindings == 0 {
		maxFindings = 200
	}
	if opt.Findings {
		patternMaskOnce.Do(initPatternMasks)
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}

	// The profile side runs in the same loop: a full profile only counts lines,
	// any other profile classifies them through the explicit state machine.
	var prof *profileScan
	if opt.Profile.Profile != ProfileFull {
		prof = &profileScan{opt: opt.Profile, state: stateOutside, emit: func(b Block) error {
			out.Blocks = append(out.Blocks, b)
			return nil
		}}
		if prof.opt.MaxLine <= 0 {
			prof.opt.MaxLine = opt.MaxLine
		}
	}

	masks := patternMasks
	sc := newLineScanner(r, opt.MaxLine)
	n := 0
	for {
		text, truncated, err := sc.nextBytes()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if prof != nil {
				_ = prof.closeBlock()
				out.Stats = prof.snapshot()
			}
			return out, err
		}
		n++
		if truncated {
			out.TruncatedLines++
		}
		if err := ctxDone(ctx, n); err != nil {
			if prof != nil {
				_ = prof.closeBlock()
				out.Stats = prof.snapshot()
			}
			return out, err
		}

		if opt.Findings && (maxFindings < 0 || len(out.Findings) < maxFindings) {
			if hit := gateMask(text); hit != 0 {
				for i, p := range patterns {
					if hit&masks[i] == 0 {
						continue
					}
					if !p.re.Match(text) {
						continue
					}
					// Collapse consecutive identical findings, as the separate scan
					// does; the trimmed text is built only after the dedupe test.
					if k := len(out.Findings); k > 0 && trimEqual(out.Findings[k-1].Text, text) {
						break
					}
					out.Findings = append(out.Findings, Finding{Kind: p.kind, Line: n, Text: strings.TrimSpace(string(text))})
					break
				}
			}
		}

		if prof != nil {
			if err := prof.feed(n, text, truncated); err != nil {
				return out, err
			}
		} else {
			out.Stats.TotalLines++
			out.Stats.KeptLines++
			if truncated {
				out.Stats.TruncatedLines++
			}
		}
	}

	if prof != nil {
		if err := prof.endOfInput(); err != nil {
			return out, err
		}
		out.Stats = prof.snapshot()
	}
	return out, nil
}

// feed accepts one already-scanned line: it updates the counters and classifies
// the line. The standalone scan loop and the fused analysis loop share it so the
// two can never count the same log differently.
func (c *profileScan) feed(n int, text []byte, truncated bool) error {
	c.stats.TotalLines++
	if truncated {
		c.stats.TruncatedLines++
	}
	return c.line(n, text)
}

// snapshot copies the scan's accumulated stats, including transition counts.
func (c *profileScan) snapshot() ProfileStats {
	s := c.stats
	s.Transitions = c.events
	return s
}
