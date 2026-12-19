// Package cli implements Runventory's command line interface.
package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/0xA672/rnv/internal/cache"
	"github.com/0xA672/rnv/internal/discovery"
	"github.com/0xA672/rnv/internal/fsutil"
	"github.com/0xA672/rnv/internal/github"
	"github.com/0xA672/rnv/internal/inspection"
	"github.com/0xA672/rnv/internal/report"
	"github.com/0xA672/rnv/internal/retrieval"
	"github.com/0xA672/rnv/internal/update"
)

// Exit codes. Retrieval success and CI success are separate concepts.
//
// ExitInterrupted follows the Unix convention of 128+SIGINT so scripts can tell
// a user interrupt apart from a genuine network or API failure.
const (
	ExitOK          = 0
	ExitFailure     = 1
	ExitUsage       = 2
	ExitAuth        = 3
	ExitUnavailable = 4
	ExitNetwork     = 5
	ExitIncomplete  = 6
	ExitInterrupted = 130
)

// App holds the injectable parts of the CLI.
type App struct {
	Stdout io.Writer
	Stderr io.Writer
	// IsTerminal reports whether a writer is a terminal (color support).
	IsTerminal func(io.Writer) bool
	// Getwd supplies the working directory used for git discovery.
	Getwd func() (string, error)
	// GitRunner runs git commands; nil uses the git executable.
	GitRunner discovery.GitRunner
	// TokenRunner resolves `gh auth token`; nil uses the real CLI.
	TokenRunner github.TokenRunner
	// HTTPClient overrides the API transport.
	HTTPClient *http.Client
	// Now overrides the clock.
	Now func() time.Time

	verbose      bool
	quiet        bool
	forceRefresh bool
	// profile is the rendered view selected by --profile. ProfileFull (the
	// compatibility default) renders no diagnostics section at all.
	profile inspection.Profile
	// jobsCachedAt is when the job metadata serving this run was cached. Zero
	// means it came from the network.
	jobsCachedAt time.Time
	// persistLineIndex, when set, records a sparse line index that a scan
	// established for an otherwise un-indexed cached log, so the next scan of
	// that log takes the indexed split. Nil outside the logs command.
	persistLineIndex func(jobID, size int64, index []inspection.LineIndexEntry, hash uint64)
}

// New returns an App writing to stdout and stderr.
func New(stdout, stderr io.Writer) *App {
	return &App{
		Stdout:     stdout,
		Stderr:     stderr,
		IsTerminal: defaultIsTerminal,
		Getwd:      os.Getwd,
		Now:        time.Now,
	}
}

// Run executes a command line and returns the process exit code.
func Run(args []string, stdout, stderr io.Writer) int {
	return RunContext(context.Background(), args, stdout, stderr)
}

// RunContext executes a command line with a cancellable context.
func RunContext(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return New(stdout, stderr).RunContext(ctx, args)
}

// RunContext executes a parsed command line.
func (a *App) RunContext(ctx context.Context, args []string) int {
	opt, err := ParseArgs(args)
	if err != nil {
		a.errorf("rnv: %v", err)
		a.errorf("run `rnv --help` for usage")
		return ExitUsage
	}
	if opt.Help || opt.Command == CommandHelp {
		fmt.Fprint(a.Stdout, Usage())
		return ExitOK
	}
	if opt.ShowVer {
		fmt.Fprintf(a.Stdout, "rnv %s\n", Version)
		return ExitOK
	}
	a.verbose = opt.Verbose
	a.quiet = opt.Quiet
	a.forceRefresh = opt.Refresh
	a.profile = opt.Profile

	if opt.Command == CommandCache {
		return a.runCache(opt)
	}

	// The deadline must cover `update` too: a proxy that accepts the connection
	// and never answers would otherwise hang the command with no exit code.
	//
	// `wait` is the exception: its job is to block until a run finishes, so the
	// global 120s default would kill a legitimate wait. --timeout given
	// explicitly still bounds it, and the per-request timeout (set on the client
	// from the same value) keeps applying either way.
	if opt.Timeout > 0 && (opt.Command != CommandWait || opt.flagSeen("timeout")) {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opt.Timeout)
		defer cancel()
	}

	if opt.Command == CommandUpdate {
		return a.runUpdate(ctx, opt)
	}

	// doctor diagnoses the environment, so it must run before anything that would
	// fail on a broken environment (cache dir, credentials, API). It reports those
	// as checks with hints instead of as the command's own error.
	if opt.Command == CommandDoctor {
		return a.cmdDoctor(ctx, opt)
	}

	// completion only prints a script; it needs no repository, store or network.
	if opt.Command == CommandCompletion {
		return a.runCompletion(opt)
	}

	store, err := a.openStore(opt)
	if err != nil {
		a.errorf("rnv: %v", err)
		return ExitFailure
	}

	creds := github.ResolveCredentials(ctx, opt.Token, a.tokenRunner())
	a.debugf("authentication source: %s", creds.Source)
	if creds.Token == "" {
		// Without a token the API allows 60 requests an hour, which usually
		// surfaces as a rate-limit (network) failure. Naming the real cause here
		// saves the user from chasing connectivity.
		a.errorf("rnv: no GitHub token found (set GH_TOKEN or GITHUB_TOKEN); " +
			"requests are unauthenticated and limited to 60 per hour")
	}

	client := a.newClient(opt, creds)

	// `wait` resolves the run itself: "no run matches yet" is a wait condition
	// there, not the error every other command treats it as.
	if opt.Command == CommandWait {
		return a.cmdWait(ctx, opt, client, store)
	}

	dir, err := a.Getwd()
	if err != nil {
		a.errorf("rnv: cannot determine working directory: %v", err)
		return ExitFailure
	}

	resolved, err := discovery.Resolve(ctx, client, discovery.Request{
		Dir:          dir,
		RepoOverride: opt.Repo,
		Branch:       opt.Branch,
		Commit:       opt.Commit,
		Workflow:     opt.Workflow,
		Event:        opt.Event,
		Failed:       opt.Failed,
		RunID:        opt.RunID,
		Attempt:      opt.Attempt,
		Cache:        store,
	}, a.gitRunner())
	if err != nil {
		return a.fail(err)
	}
	a.debugf("selected run %d attempt %d (%s)", resolved.Selection.Run.ID, resolved.Selection.Run.Attempt, resolved.Selection.Reason)

	jobs, err := a.loadJobs(ctx, client, store, resolved)
	if err != nil {
		return a.fail(err)
	}
	if len(jobs) == 0 {
		a.errorf("rnv: run %d has no jobs", resolved.Selection.Run.ID)
		if !opt.NoLogs {
			return ExitUnavailable
		}
		// `--no-logs` asked for metadata only and there is none: the listing is
		// complete and empty, not a failed retrieval. Fall through to the
		// command so each format still emits a valid document (`"jobs": []`).
		switch opt.Command {
		case CommandShow:
			return a.cmdShow(ctx, opt, client, store, resolved, jobs)
		case CommandJobs:
			return a.cmdJobs(ctx, opt, client, store, resolved, jobs)
		default:
			return a.checkConclusion(resolved, jobs, opt)
		}
	}

	switch opt.Command {
	case CommandShow:
		return a.cmdShow(ctx, opt, client, store, resolved, jobs)
	case CommandJobs:
		return a.cmdJobs(ctx, opt, client, store, resolved, jobs)
	case CommandJob:
		return a.cmdJob(ctx, opt, client, store, resolved, jobs)
	case CommandLogs:
		return a.cmdLogs(ctx, opt, client, store, resolved, jobs)
	case CommandExport:
		return a.cmdExport(ctx, opt, client, store, resolved, jobs)
	default:
		a.errorf("rnv: unsupported command %q", opt.Command)
		return ExitUsage
	}
}

func (a *App) openStore(opt Options) (*cache.Store, error) {
	dir, err := cache.DefaultDir(opt.CacheDir)
	if err != nil {
		return nil, err
	}
	return cache.New(dir), nil
}

func (a *App) tokenRunner() github.TokenRunner {
	if a.TokenRunner != nil {
		return a.TokenRunner
	}
	// Only try the GitHub CLI when it is actually installed.
	if _, err := exec.LookPath("gh"); err != nil {
		return nil
	}
	return github.ExecTokenRunner
}

func (a *App) newClient(opt Options, creds github.Credentials) *github.Client {
	c := github.NewClient(creds.Token)
	if opt.BaseURL != "" {
		c.BaseURL = opt.BaseURL
	}
	if a.HTTPClient != nil {
		// An injected client's transport policy (including its timeout) belongs
		// to the injector, so it is used as-is.
		c.HTTP = a.HTTPClient
	} else if opt.Timeout > 0 {
		// --timeout sets the overall context deadline in RunContext, which
		// always fires at or before this per-request bound. Raising the
		// transport timeout still matters: the client default would otherwise
		// abort a single slow log download before the larger overall budget
		// could allow it to finish.
		c.HTTP.Timeout = opt.Timeout
	}
	c.Logf = func(format string, args ...any) { a.debugf(format, args...) }
	return c
}

func (a *App) gitRunner() discovery.GitRunner {
	if a.GitRunner != nil {
		return a.GitRunner
	}
	return execGit
}

func execGit(ctx context.Context, dir string, args ...string) (string, error) {
	full := append([]string{"-C", dir}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return string(out), fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(string(exitErr.Stderr)))
		}
		return string(out), fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return string(out), nil
}

// loadJobs returns job metadata, consulting the cache for completed runs.
func (a *App) loadJobs(ctx context.Context, c *github.Client, store *cache.Store, resolved discovery.Resolved) ([]github.Job, error) {
	run := resolved.Selection.Run
	if !a.refreshMostRecent() && run.Complete() {
		if jobs, cachedAt, ok, err := store.LoadJobsWithTime(resolved.Repo, run.ID, run.Attempt); err == nil && ok {
			a.debugf("using cached job metadata for run %d", run.ID)
			a.jobsCachedAt = cachedAt
			return jobs, nil
		} else if err != nil {
			// The store reports corruption deliberately; refetching is the right
			// recovery, but discarding the diagnosis leaves it invisible.
			a.debugf("cached job metadata unreadable, refetching: %v", err)
		}
	}
	jobs, err := c.ListJobs(ctx, resolved.Repo, run.ID, run.Attempt)
	if err != nil {
		return nil, err
	}
	if run.Complete() {
		// Only completed runs have final job metadata; the store enforces this
		// as well, so a future caller cannot bypass it.
		if err := store.SaveJobs(resolved.Repo, run, jobs); err != nil {
			a.debugf("could not cache job metadata: %v", err)
		}
	}
	return jobs, nil
}

func (a *App) refreshMostRecent() bool { return a.forceRefresh }

// retrievalHintDelay is how long a retrieval may run silently before stderr
// mentions it: shorter than a user's "is it stuck?" threshold, longer than the
// cache-hit case that needs no message at all.
const retrievalHintDelay = 800 * time.Millisecond

// beginRetrieval schedules one "still retrieving" line on stderr if a
// retrieval is still running after retrievalHintDelay, and returns a stop
// function the caller invokes when it ends. Interactive stderr only: stdout
// stays byte-identical for `--format json|llm`, and non-interactive consumers
// (scripts, CI) get no extra chatter.
func (a *App) beginRetrieval(n int) (stop func()) {
	if a.verbose || a.IsTerminal == nil || !a.IsTerminal(a.Stderr) {
		return func() {}
	}
	t := time.AfterFunc(retrievalHintDelay, func() {
		// Not errorf: that flushes stdout, and a timer goroutine must never race
		// the command that owns that writer.
		fmt.Fprintf(a.Stderr, "rnv: retrieving %d job log(s)...\n", n)
	})
	return func() { t.Stop() }
}

func (a *App) retrieve(ctx context.Context, opt Options, c *github.Client, store *cache.Store, resolved discovery.Resolved, jobs []github.Job) (*retrieval.Result, error) {
	stop := a.beginRetrieval(len(jobs))
	defer stop()
	return retrieval.Fetch(ctx, c, store, resolved.Repo, resolved.Selection.Run, jobs, retrieval.Options{
		Concurrency: opt.Concurrency,
		Refresh:     opt.Refresh,
		MaxLogBytes: opt.MaxLogBytes,
		Logf:        func(format string, args ...any) { a.debugf(format, args...) },
	})
}

// retrieveWithFindings retrieves logs and scans each one for findings as soon as
// it is committed, so the scan overlaps the remaining downloads instead of
// costing a second full pass over the logs afterwards. The same scan produces
// the profile's retained blocks when a profile other than full is selected.
func (a *App) retrieveWithFindings(ctx context.Context, opt Options, c *github.Client, store *cache.Store, resolved discovery.Resolved, jobs []github.Job) (*retrieval.Result, map[int64][]inspection.Finding, map[int64]int, map[int64][]inspection.Block, map[int64]inspection.ProfileStats, error) {
	stop := a.beginRetrieval(len(jobs))
	defer stop()
	scan := newFindingsScan(ctx, opt)
	res, err := retrieval.Fetch(ctx, c, store, resolved.Repo, resolved.Selection.Run, jobs, retrieval.Options{
		Concurrency: opt.Concurrency,
		Refresh:     opt.Refresh,
		MaxLogBytes: opt.MaxLogBytes,
		Logf:        func(format string, args ...any) { a.debugf(format, args...) },
		OnResult:    scan.add,
	})
	// Wait even on failure, or the scheduler goroutines outlive the call.
	findings, truncated, blocks, filtering := scan.waitWithBlocks()
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	return res, findings, truncated, blocks, filtering, nil
}

// buildReport assembles a report from retrieval results.
func (a *App) buildReport(resolved discovery.Resolved, jobs []github.Job, results []retrieval.JobResult, findings map[int64][]inspection.Finding, truncated map[int64]int) *report.Report {
	return a.buildReportWithProfile(resolved, jobs, results, findings, truncated, nil, nil)
}

// buildReportWithProfile is buildReport plus the profile render: the retained
// result blocks and the filtering accounting.
func (a *App) buildReportWithProfile(resolved discovery.Resolved, jobs []github.Job, results []retrieval.JobResult, findings map[int64][]inspection.Finding, truncated map[int64]int, blocks map[int64][]inspection.Block, filtering map[int64]inspection.ProfileStats) *report.Report {
	in := report.Input{
		Resolved:       resolved,
		Jobs:           jobs,
		Results:        results,
		Findings:       findings,
		TruncatedLines: truncated,
		Diagnostics:    blocks,
		Filtering:      filtering,
	}
	if a.profile != "" && a.profile != inspection.ProfileFull {
		in.Profile = string(a.profile)
	}
	if a.Now != nil {
		in.Now = a.Now()
	}
	return report.Build(in)
}

func (a *App) fail(err error) int {
	code := exitCodeFor(err)
	a.errorf("rnv: %v", err)
	// A switch, not a chain of ifs: a joined error would otherwise print every
	// hint it happens to satisfy at once.
	switch {
	case errors.Is(err, discovery.ErrNoMatchingRun):
		a.errorf("hint: the commit may not be pushed or CI did not run for it yet; `rnv wait` blocks until a run appears, or try --branch, --workflow, --event, or pass a run ID")
	case errors.Is(err, discovery.ErrNoMatchingJob):
		a.errorf("hint: list job names with `rnv jobs`")
	case errors.Is(err, discovery.ErrNoGitHubRemote):
		a.errorf("hint: run rnv inside a git checkout, or pass --repo owner/name")
	case errors.Is(err, discovery.ErrGitUnavailable):
		a.errorf("hint: git is required to detect the repository; install git or pass --repo owner/name")
	case errors.Is(err, discovery.ErrAmbiguousRun):
		a.errorf("hint: pass a run ID, or narrow the selection with --workflow, --event or --branch")
	case errors.Is(err, discovery.ErrAmbiguousRepo):
		a.errorf("hint: several GitHub remotes match; pass --repo owner/name")
	case errors.Is(err, context.Canceled):
		a.errorf("hint: operation cancelled")
	case errors.Is(err, context.DeadlineExceeded):
		a.errorf("hint: raise --timeout for slow downloads, or run `rnv doctor` to check connectivity")
	case github.IsKind(err, github.KindRateLimit):
		var ge *github.Error
		if errors.As(err, &ge) && ge.RetryAfter > 0 {
			a.errorf("hint: the limit resets in %s; a token raises the budget and `rnv doctor` shows the remaining requests", ge.RetryAfter.Round(time.Second))
		} else {
			a.errorf("hint: set GH_TOKEN for a higher rate limit, and run `rnv doctor` to see the remaining budget")
		}
	case github.IsKind(err, github.KindNetwork):
		a.errorf("hint: run `rnv doctor` to check connectivity to the API host")
	case github.IsKind(err, github.KindAuth):
		a.errorf("hint: check GH_TOKEN or GITHUB_TOKEN, or run `rnv doctor` to see which credential source was used")
	}
	// A near-miss job name is only useful after the listing above, so it is
	// reported as its own line rather than folded into the error text.
	var suggest interface{ Suggestion() string }
	if errors.As(err, &suggest) {
		if s := suggest.Suggestion(); s != "" {
			a.errorf("rnv: did you mean %q?", s)
		}
	}
	return code
}

func exitCodeFor(err error) int {
	var ge *github.Error
	if errors.As(err, &ge) {
		switch ge.Kind {
		case github.KindAuth:
			return ExitAuth
		case github.KindNotFound:
			return ExitUnavailable
		case github.KindNetwork, github.KindRateLimit:
			return ExitNetwork
		default:
			return ExitFailure
		}
	}
	switch {
	case errors.Is(err, discovery.ErrNoMatchingRun), errors.Is(err, discovery.ErrNoMatchingJob):
		return ExitUnavailable
	case errors.Is(err, discovery.ErrAmbiguousRun):
		// Ambiguity is an environmental condition, not a bad invocation: the
		// requested run exists, it just cannot be singled out unambiguously.
		return ExitUnavailable
	case errors.Is(err, context.Canceled):
		// An interrupt is not a network failure, and scripts need to tell the
		// two apart.
		return ExitInterrupted
	case errors.Is(err, context.DeadlineExceeded):
		return ExitNetwork
	case errors.Is(err, discovery.ErrGitUnavailable):
		return ExitUsage
	case errors.Is(err, discovery.ErrNoGitHubRemote), errors.Is(err, discovery.ErrAmbiguousRepo):
		// Environmental, like ErrNoMatchingRun: the invocation was well formed,
		// the checkout just does not identify one repository.
		return ExitUnavailable
	default:
		return ExitFailure
	}
}

func (a *App) runCache(opt Options) int {
	dir, err := cache.DefaultDir(opt.CacheDir)
	if err != nil {
		a.errorf("rnv: %v", err)
		return ExitFailure
	}
	store := cache.New(dir)
	st := report.Style{Color: a.useColor(opt)}
	action := "info"
	if len(opt.Positional) > 0 {
		action = opt.Positional[0]
	}
	switch action {
	case "clear":
		// Measure first: "cleared" is a much better message with the amount.
		prev, prevErr := store.Info()
		if err := store.Clear(); err != nil {
			a.errorf("rnv: %v", err)
			return ExitFailure
		}
		fmt.Fprintf(a.Stdout, "%s at %s\n", st.Good("cleared cache"), dir)
		if prevErr == nil && (prev.Files > 0 || prev.Bytes > 0) {
			fmt.Fprintf(a.Stdout, "freed %s in %d file(s)\n", humanBytes(prev.Bytes), prev.Files)
		}
		return ExitOK
	case "prune":
		res, err := store.Prune(cache.PruneOptions{MaxBytes: opt.MaxSize, MaxAge: opt.MaxAge})
		if err != nil {
			a.errorf("rnv: %v", err)
			return ExitFailure
		}
		fmt.Fprintf(a.Stdout, "%s at %s\n", st.Bold("pruned cache"), dir)
		fmt.Fprintf(a.Stdout, "runs:    %d removed (%d files, %s)\n", res.Runs, res.Files, humanBytes(res.Bytes))
		if res.Orphans > 0 {
			fmt.Fprintf(a.Stdout, "orphans: %d log bodies without a record (%s)\n", res.Orphans, humanBytes(res.OrphanBytes))
		}
		if res.Skipped > 0 {
			fmt.Fprintf(a.Stdout, "skipped: %d entr(ies) that could not be pruned\n", res.Skipped)
		}
		switch {
		case opt.MaxSize == 0 && opt.MaxAge == 0:
			fmt.Fprintf(a.Stdout, "%s\n", st.Dim("No bound given: no runs were evicted by age or size (orphan bodies are still swept)."))
		case res.Runs == 0:
			fmt.Fprintf(a.Stdout, "%s\n", st.Dim("Nothing to evict: the cache is already within the bound."))
		}
		return ExitOK
	default:
		info, err := store.Info()
		if err != nil {
			a.errorf("rnv: %v", err)
			return ExitFailure
		}
		if opt.Format == FormatJSON {
			return a.writeCacheInfoJSON(info)
		}
		fmt.Fprintf(a.Stdout, "%s %s\n", st.Bold("cache:"), info.Root)
		fmt.Fprintf(a.Stdout, "runs:  %d\n", info.Runs)
		fmt.Fprintf(a.Stdout, "files: %d\n", info.Files)
		fmt.Fprintf(a.Stdout, "size:  %s\n", humanBytes(info.Bytes))
		if info.Errors > 0 {
			fmt.Fprintf(a.Stdout, "unreadable: %d entr(ies) skipped\n", info.Errors)
		}
		// Attribution only on request: it is a full walk, and the summary above
		// is the answer for everyone else.
		if opt.Verbose {
			if sizes, err := repoBreakdown(dir); err == nil && len(sizes) > 0 {
				sort.Slice(sizes, func(i, j int) bool { return sizes[i].Bytes > sizes[j].Bytes })
				fmt.Fprintf(a.Stdout, "\nper repository:\n")
				for _, s := range sizes {
					fmt.Fprintf(a.Stdout, "  %s: %d runs, %d files, %s\n", s.Repo, s.Runs, s.Files, humanBytes(s.Bytes))
				}
			}
		}
		printf := func(format string, args ...any) { fmt.Fprintf(a.Stdout, format, args...) }
		if info.Runs == 0 && info.Files == 0 {
			printf("\n%s\n", st.Dim("Nothing cached yet: run `rnv` to populate it."))
		} else {
			printf("\n%s\n", st.Dim("Reclaim space with `rnv cache prune --max-age 168h` or `--max-size <bytes>`."))
		}
		return ExitOK
	}
}

// repoSize is one repository's footprint in the cache.
type repoSize struct {
	Repo  string
	Runs  int
	Files int
	Bytes int64
}

// repoBreakdown sizes every repository directory under the version root. It
// is a full walk, so it runs only for `cache info --verbose`, where attribution
// matters more than latency. Repo names are the sanitized on-disk forms
// (non-canonical names carry a digest suffix by design).
func repoBreakdown(root string) ([]repoSize, error) {
	runsDir := filepath.Join(root, cache.Version)
	owners, err := os.ReadDir(runsDir)
	if err != nil {
		return nil, err
	}
	var out []repoSize
	for _, owner := range owners {
		if !owner.IsDir() {
			continue
		}
		repos, err := os.ReadDir(filepath.Join(runsDir, owner.Name()))
		if err != nil {
			continue
		}
		for _, repo := range repos {
			if !repo.IsDir() {
				continue
			}
			dir := filepath.Join(runsDir, owner.Name(), repo.Name())
			entries, err := os.ReadDir(dir)
			if err != nil {
				continue
			}
			runs := 0
			for _, e := range entries {
				if e.IsDir() {
					runs++
				}
			}
			files, size, err := fsutil.DirSize(dir)
			if err != nil {
				continue
			}
			out = append(out, repoSize{Repo: owner.Name() + "/" + repo.Name(), Runs: runs, Files: files, Bytes: size})
		}
	}
	return out, nil
}

// cacheInfoJSON is the machine-readable form of `cache info`. Field names are
// short because this document exists to be polled by scripts.
type cacheInfoJSON struct {
	Cache string `json:"cache"`
	Runs  int    `json:"runs"`
	Files int    `json:"files"`
	Bytes int64  `json:"bytes"`
}

// writeCacheInfoJSON emits the cache summary as a JSON document on stdout.
// Socket-free and one line per field on purpose: a monitor can parse it without
// depending on the text layout.
func (a *App) writeCacheInfoJSON(info cache.Info) int {
	data, err := json.MarshalIndent(cacheInfoJSON{
		Cache: info.Root,
		Runs:  info.Runs,
		Files: info.Files,
		Bytes: info.Bytes,
	}, "", "  ")
	if err != nil {
		a.errorf("rnv: cannot render JSON: %v", err)
		return ExitFailure
	}
	fmt.Fprintf(a.Stdout, "%s\n", data)
	return ExitOK
}

// runUpdate implements `rnv update`. It resolves the target version (explicit
// --target / positional, or the latest published) and either reports the action
// (--check) or applies an in-place self-upgrade via `go install`.
func (a *App) runUpdate(ctx context.Context, opt Options) int {
	goEnv := func(ctx context.Context, keys ...string) (string, error) {
		cmdArgs := append([]string{"env"}, keys...)
		out, err := exec.CommandContext(ctx, "go", cmdArgs...).Output()
		if err != nil {
			return "", fmt.Errorf("go env: %w", err)
		}
		return string(out), nil
	}
	checker := &update.DefaultChecker{GoEnv: goEnv}
	updater := &update.DefaultUpdater{
		Go: func(ctx context.Context, args ...string) error {
			cmd := exec.CommandContext(ctx, "go", args...)
			cmd.Stdout = a.Stdout
			cmd.Stderr = a.Stderr
			if err := cmd.Run(); err != nil {
				return fmt.Errorf("go %s: %w", strings.Join(args, " "), err)
			}
			return nil
		},
	}
	app := &update.App{
		Current: Version,
		Checker: checker,
		Updater: updater,
		GoEnv:   goEnv,
	}

	// When the user named an exact version, make sure the proxy actually has
	// it before paying for the install: a typo fails at the proxy with a clear
	// message instead of a confusing `go install` error.
	if opt.Target != "" && !opt.Check {
		if err := checker.Get(ctx, opt.Target); err != nil {
			a.errorf("rnv: %v", err)
			return ExitFailure
		}
	}
	st := report.Style{Color: a.useColor(opt)}

	var state update.State
	var err error
	if opt.Check {
		state, err = app.Check(ctx, opt.Target)
	} else {
		state, err = app.Update(ctx, opt.Target)
	}

	switch {
	case errors.Is(err, update.ErrNotSelfUpgrade):
		a.errorf("rnv: %v", err)
		a.errorf("rnv: update manually with: go install %s", installTarget(state))
		return ExitFailure
	case err != nil:
		a.errorf("rnv: %v", err)
		// Failing to resolve a version at all is a network/proxy failure; a
		// failed install keeps the local-build failure code.
		if state.Kind == update.StateUnknown {
			return ExitNetwork
		}
		return ExitFailure
	}

	switch state.Kind {
	case update.StateCheckedUpToDate:
		fmt.Fprintf(a.Stdout, "%s: already up to date (%s)\n", st.Bold("rnv"), st.Dim(state.Current))
		return ExitOK
	case update.StateUpdateAvailable:
		fmt.Fprintf(a.Stdout, "%s: %s -> %s available\n", st.Bold("rnv"), st.Dim(state.Current), st.Good(state.Target))
		fmt.Fprintf(a.Stdout, "%s\n", st.Dim("run `rnv update"+versionSuffix(state.Target)+"` to install"))
		return ExitOK
	case update.StateInstalled:
		fmt.Fprintf(a.Stdout, "%s: installed %s\n", st.Bold("rnv"), st.Good(state.Target))
		fmt.Fprintf(a.Stdout, "%s\n", st.Dim("the running binary is the old version; start a new `rnv` process to use "+state.Target))
		return ExitOK
	case update.StateNotNewer:
		if state.Target == "" || state.Target == state.Current {
			fmt.Fprintf(a.Stdout, "%s: already up to date (%s)\n", st.Bold("rnv"), st.Dim(state.Current))
			return ExitOK
		}
		fmt.Fprintf(a.Stdout, "%s: %s is not newer than %s; nothing installed\n",
			st.Bold("rnv"), state.Target, st.Dim(state.Current))
		fmt.Fprintf(a.Stdout, "%s\n", st.Dim("to install an older version deliberately: go install "+installTarget(state)))
		return ExitOK
	case update.StateDryRun:
		fmt.Fprintf(a.Stdout, "%s: %s (command: %s)\n", st.Bold("rnv"), st.Dim("dry-run, nothing installed"), state.InstallCmd)
		return ExitOK
	}
	a.errorf("rnv: unexpected update state %s", state.Kind)
	return ExitFailure
}

// installTarget renders the module@version form used in guidance commands.
func installTarget(state update.State) string {
	if state.Target == "" {
		return update.InstallPath
	}
	return update.InstallPath + "@" + state.Target
}

// versionSuffix renders " --target v0.3.0" when a specific target is given, so
// the printed install command is copy-paste ready.
func versionSuffix(target string) string {
	if target == "" {
		return ""
	}
	return " --target " + target
}

// errorf reports a diagnostic on stderr. Notes describe output that may still
// be sitting in the logs command's buffered stdout, so that buffer is flushed
// first: on a merged 2>&1 transcript each note then follows the body it
// belongs to, instead of jumping ahead of it.
func (a *App) errorf(format string, args ...any) {
	if bw, ok := a.Stdout.(*bufio.Writer); ok {
		_ = bw.Flush() // the command's deferred flush reports the real error
	}
	fmt.Fprintf(a.Stderr, format+"\n", args...)
}

func (a *App) debugf(format string, args ...any) {
	if a.verbose {
		fmt.Fprintf(a.Stderr, "rnv: "+format+"\n", args...)
	}
}

// defaultIsTerminal reports whether w is a terminal. A character device is not
// necessarily one: /dev/null (NUL on Windows) is a character device too, and
// coloring a discarded stream is pure noise. Comparing identity rather than the
// name keeps this correct through symlinks and relative paths.
//
// This is a character-device heuristic, not a full isatty: a pty and a real
// console both report as character devices, which is what callers need.
// devNullInfo is resolved once: the device does not change during a run, and the
// terminal check runs for every colored line decision.
var (
	devNullOnce sync.Once
	devNullInfo os.FileInfo
	devNullErr  error
)

func devNullStat() (os.FileInfo, error) {
	devNullOnce.Do(func() { devNullInfo, devNullErr = os.Stat(os.DevNull) })
	return devNullInfo, devNullErr
}

func defaultIsTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	if devNull, err := devNullStat(); err == nil && os.SameFile(info, devNull) {
		return false
	}
	return true
}

// useColor reports whether ANSI color should be emitted.
func (a *App) useColor(opt Options) bool {
	if opt.NoColor || opt.Plain || opt.Format != FormatText {
		return false
	}
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	if a.IsTerminal == nil {
		return false
	}
	return a.IsTerminal(a.Stdout)
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
