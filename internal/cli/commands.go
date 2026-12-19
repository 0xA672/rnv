package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/0xA672/rnv/internal/cache"
	"github.com/0xA672/rnv/internal/discovery"
	"github.com/0xA672/rnv/internal/github"
	"github.com/0xA672/rnv/internal/inspection"
	"github.com/0xA672/rnv/internal/lifecycle"
	"github.com/0xA672/rnv/internal/report"
	"github.com/0xA672/rnv/internal/retrieval"
)

// cmdShow inspects the selected run and prints a summary.
func (a *App) cmdShow(ctx context.Context, opt Options, client *github.Client, store *cache.Store, resolved discovery.Resolved, jobs []github.Job) int {
	var (
		results   []retrieval.JobResult
		res       *retrieval.Result
		findings  map[int64][]inspection.Finding
		truncated map[int64]int
		blocks    map[int64][]inspection.Block
		filtering map[int64]inspection.ProfileStats
	)
	if !opt.NoLogs {
		var err error
		res, findings, truncated, blocks, filtering, err = a.retrieveWithFindings(ctx, opt, client, store, resolved, jobs)
		if err != nil {
			return a.fail(err)
		}
		results = res.Jobs
	}
	rep := a.buildReportWithProfile(resolved, jobs, results, findings, truncated, blocks, filtering)
	if !a.jobsCachedAt.IsZero() && opt.Format == FormatText && !a.quiet {
		age := time.Since(a.jobsCachedAt)
		if age < 0 {
			age = 0
		}
		// A cache hit is why the run printed instantly; saying so makes the
		// --refresh decision the hint in fail() points at concrete.
		a.errorf("rnv: job metadata cached %s ago; --refresh to re-fetch",
			age.Round(time.Minute))
	}
	// A run that is still executing is a different situation from a finished one:
	// logs may be partial and the conclusion is not final yet. Naming the next
	// command turns "why is it incomplete?" into one step.
	if run := resolved.Selection.Run; !run.Complete() && !opt.NoLogs && !a.quiet {
		a.errorf("rnv: run #%d is still %s; `rnv wait` blocks until it finishes and reports the outcome",
			runNumberOf(run), statusLabel(run))
	}
	if code := a.writeReport(rep, opt); code != ExitOK {
		return code
	}
	if code := a.checkIncomplete(res); code != ExitOK {
		return code
	}
	return a.checkConclusion(resolved, jobs, opt)
}

// cmdJobs lists jobs without retrieving logs.
func (a *App) cmdJobs(_ context.Context, opt Options, _ *github.Client, _ *cache.Store, resolved discovery.Resolved, jobs []github.Job) int {
	if opt.Failed {
		filtered, err := discovery.SelectJobs(jobs, discovery.JobFilter{FailedOnly: true})
		if err != nil {
			return a.fail(err)
		}
		if len(filtered) == 0 {
			fmt.Fprintf(a.Stdout, "run #%d has no failed jobs\n", runNumberOf(resolved.Selection.Run))
			fmt.Fprintf(a.Stdout, "%s\n", report.Style{Color: a.useColor(opt)}.Dim("All jobs passed or were skipped; use `rnv jobs` for the full list."))
			return a.checkConclusion(resolved, jobs, opt)
		}
		jobs = filtered
	}
	rep := a.buildReport(resolved, jobs, nil, nil, nil)
	if opt.Format == FormatJSON {
		data, err := json.MarshalIndent(rep.Jobs, "", "  ")
		if err != nil {
			a.errorf("rnv: %v", err)
			return ExitFailure
		}
		fmt.Fprintf(a.Stdout, "%s\n", data)
		return a.checkConclusion(resolved, jobs, opt)
	}
	if opt.Format == FormatLLM {
		rep.WriteLLM(a.Stdout)
		return a.checkConclusion(resolved, jobs, opt)
	}

	st := report.Style{Color: a.useColor(opt)}
	run := resolved.Selection.Run
	fmt.Fprintf(a.Stdout, "Run #%d attempt %d in %s — %s (%s)\n\n",
		runNumberOf(run), run.Attempt, resolved.Repo, run.WorkflowLabel(), orUnknown(string(run.Conclusion)))
	var passed, failed, cancelled, skipped, other int
	for _, j := range jobs {
		badge := st.StatusBadge(string(j.Conclusion), string(j.Status))
		line := fmt.Sprintf("  %s %s", badge, j.Name)
		if steps := j.FailedSteps(); len(steps) > 0 {
			names := make([]string, 0, len(steps))
			for _, s := range steps {
				names = append(names, s.Name)
			}
			line += "   failed steps: " + strings.Join(names, ", ")
		}
		fmt.Fprintln(a.Stdout, line)
		switch {
		case j.Conclusion == lifecycle.ConclusionSuccess:
			// A genuine success only: a skipped job never ran, so it must not
			// inflate the passed count.
			passed++
		case j.Conclusion.Failed():
			failed++
		case j.Conclusion == lifecycle.ConclusionCancelled:
			cancelled++
		case j.Conclusion == lifecycle.ConclusionSkipped:
			skipped++
		default:
			other++
		}
	}
	fmt.Fprintf(a.Stdout, "\n%d jobs: %s passed, %s failed, %s cancelled, %s skipped, %s other\n",
		len(jobs),
		st.Good(fmt.Sprint(passed)), st.Bad(fmt.Sprint(failed)),
		st.Warn(fmt.Sprint(cancelled)), st.Dim(fmt.Sprint(skipped)), fmt.Sprint(other))
	if failed > 0 {
		fmt.Fprintf(a.Stdout, "%s\n", st.Dim("Inspect failures with `rnv logs --failed`; save the whole run with `rnv export`."))
	} else {
		fmt.Fprintf(a.Stdout, "%s\n", st.Dim("Inspect a log with `rnv logs --job <name>`; save the whole run with `rnv export`."))
	}
	return a.checkConclusion(resolved, jobs, opt)
}

// cmdJob inspects one job in detail.
func (a *App) cmdJob(ctx context.Context, opt Options, client *github.Client, store *cache.Store, resolved discovery.Resolved, jobs []github.Job) int {
	selected, err := discovery.SelectJobs(jobs, discovery.JobFilter{Name: opt.Job})
	if err != nil {
		return a.fail(err)
	}
	job := selected[0]
	res, findings, truncated, blocks, filtering, err := a.retrieveWithFindings(ctx, opt, client, store, resolved, selected)
	if err != nil {
		return a.fail(err)
	}
	if len(res.Jobs) == 0 {
		// Retrieval is expected to return one result per selected job; a missing
		// result is a bug, but an index panic would exit 2 and read as a usage
		// error to scripts.
		return a.fail(fmt.Errorf("retrieval returned no result for job %s", job.Name))
	}
	rep := a.buildReportWithProfile(resolved, selected, res.Jobs, findings, truncated, blocks, filtering)
	jobReport := rep.Jobs[0]

	if opt.Format == FormatJSON {
		data, err := json.MarshalIndent(jobReport, "", "  ")
		if err != nil {
			a.errorf("rnv: %v", err)
			return ExitFailure
		}
		fmt.Fprintf(a.Stdout, "%s\n", data)
	} else if opt.Format == FormatLLM {
		rep.WriteLLM(a.Stdout)
	} else {
		a.printJobDetail(ctx, job, jobReport, res.Jobs[0].Path, opt, rep.Diagnostics, filtering[job.ID])
	}

	if code := a.checkIncomplete(res); code != ExitOK {
		return code
	}
	return a.checkConclusion(resolved, selected, opt)
}

func (a *App) printJobDetail(ctx context.Context, job github.Job, jr report.Job, logPath string, opt Options, diags []report.Diagnostic, stats inspection.ProfileStats) {
	st := report.Style{Color: a.useColor(opt)}
	printf := func(format string, args ...any) { fmt.Fprintf(a.Stdout, format, args...) }

	printf("Job: %s\n", jr.Name)
	printf("  %-10s %d\n", "ID:", jr.ID)
	printf("  %-10s %s (%s)\n", "Status:", jr.Status, st.StatusBadge(jr.Conclusion, jr.Status))
	printf("  %-10s %s — %d lines, %s\n", "Log:", jr.LogStatus, jr.LogLines, humanBytes(jr.LogBytes))
	if jr.LogCached {
		printf("  %-10s yes\n", "Cached:")
	}
	if jr.LogReason != "" {
		printf("  %-10s %s\n", "Note:", jr.LogReason)
	}

	printf("\n%s\n", "Steps")
	if len(job.Steps) == 0 {
		printf("  (no steps recorded)\n")
	}
	for _, s := range job.Steps {
		printf("  %s %s\n", st.StatusBadge(string(s.Conclusion), string(s.Status)), s.Name)
	}

	if len(jr.Findings) > 0 {
		printf("\n%s\n", "Findings (heuristic, not exhaustive)")
		for _, f := range jr.Findings {
			printf("  line %d (%s) %s\n", f.Line, f.Kind, truncateText(f.Text, 160))
		}
	}

	// With a profile selected, the detail view shows the retained result blocks —
	// the same content the report carries — instead of the raw log tail, and says
	// what the filter omitted. --profile full keeps the tail.
	if opt.Profile != "" && opt.Profile != inspection.ProfileFull {
		printf("\n%s\n", "Results (profile: "+string(opt.Profile)+")")
		if len(diags) == 0 {
			printf("  %s\n", st.Dim("none retained"))
		}
		const maxLines = 60
		shown := 0
		for _, d := range diags {
			if shown >= maxLines {
				printf("  %s\n", st.Dim("… more results retained; use `rnv --format llm` or `rnv export`"))
				break
			}
			printf("  %s\n", st.Dim(fmt.Sprintf("line %d (%s)", d.StartLine, d.Kind)))
			for _, line := range d.Lines {
				if shown >= maxLines {
					break
				}
				printf("    %s\n", truncateText(reportOneLine(line), 240))
				shown++
			}
			if d.Repeat > 0 && shown < maxLines {
				printf("    %s\n", st.Dim(fmt.Sprintf("… repeated %d more time(s)", d.Repeat)))
			}
		}
		if note := profileNote(report.OneLine(jr.Name), opt.Profile, stats, logPath); note != "" {
			printf("  %s\n", st.Dim(note))
		}
		return
	}

	if jr.LogStatus == string(report.LogStatusComplete) || jr.LogStatus == string(report.LogStatusPartial) {
		a.printLogTail(ctx, logPath, 20)
	}
}

// reportOneLine neutralizes control characters in a rendered log line without
// collapsing its content, so a terminal escape in a CI log cannot repaint the
// detail view.
func reportOneLine(s string) string { return report.OneLine(s) }

// printLogTail prints the last n lines of a job log with an explicit label. The
// tail is read backward in bounded chunks, so a large log costs only its tail.
func (a *App) printLogTail(ctx context.Context, logPath string, n int) {
	if logPath == "" {
		return
	}
	f, err := os.Open(logPath)
	if err != nil {
		return
	}
	defer f.Close()
	lines, err := inspection.TailLinesContext(ctx, f, n, inspection.DefaultMaxLineBytes)
	if err != nil || len(lines) == 0 {
		return
	}
	fmt.Fprintf(a.Stdout, "\nLog tail (last %d lines)\n", len(lines))
	for _, ln := range lines {
		fmt.Fprintf(a.Stdout, "  %s\n", ln.Text)
	}
}

// findingsScan extracts findings from logs as they land. Fetch calls add from
// its download workers, so the scan overlaps the remaining downloads instead of
// waiting for every log to reach disk and then re-reading them all: the disk
// pass disappears and the scan cost hides inside the network wait.
type findingsScan struct {
	ctx context.Context
	opt Options
	mu  sync.Mutex
	out map[int64][]inspection.Finding
	// truncated records, per job, how many lines were too long to match whole,
	// so a report can qualify a "no errors" conclusion instead of implying a
	// clean log when content was hidden past the line limit.
	truncated map[int64]int
	// blocks and filtering carry the profile render: the retained result blocks
	// per job and what the profile omitted. Both are empty under --profile full,
	// which renders metadata only.
	blocks    map[int64][]inspection.Block
	filtering map[int64]inspection.ProfileStats
	wg        sync.WaitGroup
	sem       chan struct{}
}

func newFindingsScan(ctx context.Context, opt Options) *findingsScan {
	return &findingsScan{
		ctx:       ctx,
		opt:       opt,
		out:       make(map[int64][]inspection.Finding),
		truncated: make(map[int64]int),
		blocks:    make(map[int64][]inspection.Block),
		filtering: make(map[int64]inspection.ProfileStats),
		sem:       make(chan struct{}, findingsParallelism(opt)),
	}
}

// add schedules a scan for one result. It is called from multiple download
// goroutines, so it takes no shared lock outside the result map.
func (f *findingsScan) add(res retrieval.JobResult) {
	if !res.State.Retrieved() || res.Path == "" {
		return
	}
	// Findings follow --findings (failed jobs by default); the profile render
	// follows the logs themselves, because a warning on a green build is a
	// result too.
	wantFindings := f.opt.Findings == FindingsAllJobs || res.Job.Conclusion.Failed()
	wantBlocks := f.opt.Profile != "" && f.opt.Profile != inspection.ProfileFull
	if !wantFindings && !wantBlocks {
		return
	}
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		f.sem <- struct{}{}
		defer func() { <-f.sem }()
		file, err := os.Open(res.Path)
		if err != nil {
			return
		}
		defer file.Close()
		if wantBlocks {
			// One pass produces both the profile blocks and the findings: a log is
			// read, gated and classified once instead of once per consumer.
			an, err := inspection.Analyze(f.ctx, file, inspection.AnalysisOptions{
				Findings:    wantFindings,
				MaxFindings: 50,
				Profile: inspection.ProfileOptions{
					Profile: f.opt.Profile,
					Keep:    f.opt.KeepRules,
					Drop:    f.opt.DropRules,
					MaxLine: inspection.DefaultMaxLineBytes,
				},
				MaxLine: inspection.DefaultMaxLineBytes,
			})
			if err != nil {
				// A cancelled or failed scan returns partial results; dropping them
				// is right because the command is being abandoned or the read failed.
				return
			}
			f.mu.Lock()
			if len(an.Blocks) > 0 {
				f.blocks[res.Job.ID] = an.Blocks
			}
			// A log with no retained block still filtered something, and the
			// accounting must say so.
			f.filtering[res.Job.ID] = an.Stats
			if len(an.Findings) > 0 {
				f.out[res.Job.ID] = an.Findings
			}
			if an.TruncatedLines > 0 {
				f.truncated[res.Job.ID] = an.TruncatedLines
			}
			f.mu.Unlock()
			return
		}
		var size int64
		if info, statErr := file.Stat(); statErr == nil {
			size = info.Size()
		}
		// A large log is scanned in parallel sections using the cached line index;
		// below the fan-out threshold this is the serial scan. Either way the
		// findings and the truncation count are the same.
		fs, stats, err := inspection.StreamErrorsParallel(f.ctx, file, size, logWorkers(f.opt.Concurrency), 50, inspection.DefaultMaxLineBytes, res.LineIndex, res.LineIndexHash)
		if err != nil {
			// A cancelled or failed scan returns partial results; dropping them is
			// right because the command is being abandoned or the read failed.
			return
		}
		f.mu.Lock()
		if len(fs) > 0 {
			f.out[res.Job.ID] = fs
		}
		// Truncation matters even with no findings: a "clean" log full of over-long
		// lines is exactly the misleading conclusion the count exists to qualify.
		if stats.TruncatedLines > 0 {
			f.truncated[res.Job.ID] = stats.TruncatedLines
		}
		f.mu.Unlock()
	}()
}

// wait blocks until every scheduled scan finished and returns the findings and
// the per-job truncation counts.
func (f *findingsScan) wait() (map[int64][]inspection.Finding, map[int64]int) {
	f.wg.Wait()
	return f.out, f.truncated
}

// waitWithBlocks is wait plus the profile render: the retained blocks per job and
// what the profile omitted.
func (f *findingsScan) waitWithBlocks() (map[int64][]inspection.Finding, map[int64]int, map[int64][]inspection.Block, map[int64]inspection.ProfileStats) {
	f.wg.Wait()
	return f.out, f.truncated, f.blocks, f.filtering
}

// findingsParallelism returns a usable worker count for the findings scan.
func findingsParallelism(opt Options) int {
	n := opt.Concurrency
	if n <= 0 {
		n = 4
	}
	return n
}

// conclusionFailed reports whether a job's conclusion counts as a failure for
// the purpose of selecting logs to scan.
func conclusionFailed(conclusion string) bool {
	return lifecycle.Conclusion(conclusion).Failed()
}

func (a *App) writeReport(rep *report.Report, opt Options) int {
	w := a.Stdout
	cap := &capWriter{w: w, remaining: opt.MaxOutputBytes}
	if opt.MaxOutputBytes > 0 {
		w = cap
	}
	switch opt.Format {
	case FormatJSON:
		data, err := rep.JSON()
		if err != nil {
			a.errorf("rnv: cannot render JSON: %v", err)
			return ExitFailure
		}
		w.Write(data)
	case FormatLLM:
		rep.WriteLLM(w)
	default:
		rep.WriteText(w, report.Style{Color: a.useColor(opt)})
	}
	a.noteOutputCap(cap, opt)
	return ExitOK
}

// capWriter bounds a rendered report so it fits a context window. It reports a
// full write to the caller (the renderer is not asked to stop) and records the
// truncation, which the note then states: a silently truncated artifact is worse
// than a bounded one that says it is bounded.
type capWriter struct {
	w         io.Writer
	remaining int64
	truncated bool
}

func (c *capWriter) Write(p []byte) (int, error) {
	if c.remaining <= 0 {
		c.truncated = true
		return len(p), nil
	}
	if int64(len(p)) > c.remaining {
		n, err := c.w.Write(p[:c.remaining])
		c.remaining -= int64(n)
		c.truncated = true
		if err != nil {
			return n, err
		}
		return len(p), nil
	}
	n, err := c.w.Write(p)
	c.remaining -= int64(n)
	return n, err
}

// noteOutputCap reports a truncation on stderr. The format matters: a truncated
// JSON document is not valid JSON, and saying so is the difference between a
// usable artifact and a confusing parse error downstream.
func (a *App) noteOutputCap(cap *capWriter, opt Options) {
	if cap == nil || !cap.truncated || opt.MaxOutputBytes <= 0 {
		return
	}
	if opt.Format == FormatJSON {
		a.errorf("rnv: output truncated at %d bytes (--max-output-bytes); the document is incomplete and is not valid JSON", opt.MaxOutputBytes)
		return
	}
	a.errorf("rnv: output truncated at %d bytes (--max-output-bytes); raise it or use --format json for the structured document", opt.MaxOutputBytes)
}

func (a *App) checkIncomplete(res *retrieval.Result) int {
	if res == nil || res.Status == retrieval.Complete {
		return ExitOK
	}
	a.errorf("rnv: incomplete retrieval: %s", res.Describe())
	return ExitIncomplete
}

// checkConclusion enforces --check. jobs only feeds the diagnosis: naming the
// failed jobs is what makes a CI exit code actionable from a transcript alone,
// without re-running anything.
func (a *App) checkConclusion(resolved discovery.Resolved, jobs []github.Job, opt Options) int {
	if !opt.Check {
		return ExitOK
	}
	run := resolved.Selection.Run
	if run.Conclusion.Succeeded() {
		return ExitOK
	}
	msg := fmt.Sprintf("rnv: --check: run #%d failed (conclusion: %s",
		runNumberOf(run), orUnknown(string(run.Conclusion)))
	if failed := failedJobNames(jobs); len(failed) > 0 {
		msg += "; failed jobs: " + strings.Join(failed, ", ")
	}
	a.errorf("%s)", msg)
	return ExitFailure
}

// maxNamedFailures caps the failed-job list so a large matrix does not turn one
// diagnostic line into a wall of names. The remainder is counted, not named,
// because the count is known exactly.
const maxNamedFailures = 5

// failedJobNames returns the distinct names of jobs whose conclusion failed, in
// API order, capped at maxNamedFailures.
func failedJobNames(jobs []github.Job) []string {
	var names []string
	seen := make(map[string]bool, len(jobs))
	for _, j := range jobs {
		if !j.Conclusion.Failed() {
			continue
		}
		if seen[j.Name] {
			continue
		}
		seen[j.Name] = true
		if len(names) == maxNamedFailures {
			continue
		}
		names = append(names, j.Name)
	}
	return names
}

func runNumberOf(run github.Run) int64 {
	if run.RunNumber != 0 {
		return run.RunNumber
	}
	return run.ID
}

func orUnknown(s string) string {
	if strings.TrimSpace(s) == "" {
		return "unknown"
	}
	return s
}

func truncateText(s string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	if max == 1 {
		return string(runes[:1])
	}
	return string(runes[:max-1]) + "…"
}
