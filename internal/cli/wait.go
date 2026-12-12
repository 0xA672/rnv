package cli

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/0xA672/rnv/internal/cache"
	"github.com/0xA672/rnv/internal/discovery"
	"github.com/0xA672/rnv/internal/github"
)

// cmdWait is the subscription command: it waits for a run to appear, then for it
// to finish, then reports. In CLI terms a subscription is polling with good
// manners — the run is resolved with the same selection flags every other command
// uses, and the wait is one status request per interval through the client's
// existing rate-limit handling (Retry-After and X-RateLimit-Reset included).
//
// It is idempotent: an already-completed run reports immediately, so a script can
// call it unconditionally after pushing.
func (a *App) cmdWait(ctx context.Context, opt Options, client *github.Client, store *cache.Store) int {
	dir, err := a.Getwd()
	if err != nil {
		a.errorf("rnv: cannot determine working directory: %v", err)
		return ExitFailure
	}
	req := discovery.Request{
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
	}

	resolved, code := a.waitForRun(ctx, opt, client, req)
	if code != ExitOK {
		return code
	}
	// waitForCompletion returns the refreshed run: a struct argument is a copy, so
	// the polled status and conclusion must come back to the caller.
	resolved, code = a.waitForCompletion(ctx, opt, client, resolved)
	if code != ExitOK {
		return code
	}

	jobs, err := a.loadJobs(ctx, client, store, resolved)
	if err != nil {
		return a.fail(err)
	}
	if len(jobs) == 0 {
		a.errorf("rnv: run %d has no jobs", resolved.Selection.Run.ID)
		return ExitUnavailable
	}
	a.debugf("selected run %d attempt %d (%s)", resolved.Selection.Run.ID,
		resolved.Selection.Run.Attempt, resolved.Selection.Reason)

	// The report is the same one `rnv` prints; only the default profile differs,
	// because the point of waiting is the outcome, not the trajectory.
	if opt.Job != "" {
		return a.cmdJob(ctx, opt, client, store, resolved, jobs)
	}
	return a.cmdShow(ctx, opt, client, store, resolved, jobs)
}

// waitForRun resolves the run, treating "no run matches yet" as a wait condition
// rather than an error: the just-pushed case is exactly what this command is for.
func (a *App) waitForRun(ctx context.Context, opt Options, client *github.Client, req discovery.Request) (discovery.Resolved, int) {
	announced := false
	for {
		resolved, err := discovery.Resolve(ctx, client, req, a.gitRunner())
		if err == nil {
			return resolved, ExitOK
		}
		if !errors.Is(err, discovery.ErrNoMatchingRun) {
			return discovery.Resolved{}, a.fail(err)
		}
		if !announced {
			a.waitNote("rnv: no run matches yet%s; polling every %s for up to %s",
				waitTarget(req), opt.PollInterval, waitDeadlineLabel(opt))
			announced = true
		}
		if !a.sleep(ctx, opt.PollInterval) {
			return discovery.Resolved{}, a.fail(ctx.Err())
		}
	}
}

// waitForCompletion polls the run until it reaches a terminal status, reporting
// status transitions (and only transitions: a per-poll heartbeat is noise).
func (a *App) waitForCompletion(ctx context.Context, opt Options, client *github.Client, resolved discovery.Resolved) (discovery.Resolved, int) {
	run := resolved.Selection.Run
	if run.Complete() {
		return resolved, ExitOK
	}
	a.waitNote("rnv: run #%d is %s; waiting (poll every %s)", runNumberOf(run), statusLabel(run), opt.PollInterval)
	last := run.Status
	for !resolved.Selection.Run.Complete() {
		if !a.sleep(ctx, opt.PollInterval) {
			return resolved, a.fail(ctx.Err())
		}
		// attempt 0 follows the latest attempt, which is what a subscription
		// means when the run is retried while we wait.
		updated, err := client.GetRun(ctx, resolved.Repo, run.ID, 0)
		if err != nil {
			return resolved, a.fail(err)
		}
		resolved.Selection.Run = updated
		if updated.Status != last {
			a.waitNote("rnv: run #%d is %s", runNumberOf(updated), statusLabel(updated))
			last = updated.Status
		}
	}
	a.waitNote("rnv: run #%d finished: %s", runNumberOf(resolved.Selection.Run), resolved.Selection.Run.Conclusion.Label())
	return resolved, ExitOK
}

// sleep waits for d unless ctx is done first, in which case it reports false. A
// ticker-free implementation keeps cancellation immediate: Ctrl-C must not wait
// out a poll interval.
func (a *App) sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		d = time.Millisecond
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// waitNote writes a waiting message to stderr. Waiting chatter is interactive:
// stdout stays byte-identical for scripts, and a non-interactive consumer that
// asked for a document gets no extra lines unless --verbose asked for them.
func (a *App) waitNote(format string, args ...any) {
	if !a.verbose && (a.IsTerminal == nil || !a.IsTerminal(a.Stderr)) {
		return
	}
	a.errorf(format, args...)
}

// waitTarget describes what is being waited for, from the selection flags, so the
// message names the commit, branch or run the user actually asked about.
func waitTarget(req discovery.Request) string {
	switch {
	case req.RunID != 0:
		return fmt.Sprintf(" (run %d)", req.RunID)
	case req.Commit != "" && req.Branch != "":
		return fmt.Sprintf(" (branch %s, commit %s)", req.Branch, req.Commit)
	case req.Branch != "":
		return fmt.Sprintf(" (branch %s)", req.Branch)
	case req.Workflow != "":
		return fmt.Sprintf(" (workflow %s)", req.Workflow)
	}
	return ""
}

// waitDeadlineLabel names the deadline so a blocked wait is diagnosable.
func waitDeadlineLabel(opt Options) string {
	if opt.flagSeen("timeout") && opt.Timeout > 0 {
		return opt.Timeout.String()
	}
	return "no deadline"
}

// statusLabel is the short human form of a run's phase. The lifecycle package owns
// the vocabulary, so a new status still produces a readable label.
func statusLabel(run github.Run) string {
	if run.Conclusion.Done() {
		return string(run.Conclusion)
	}
	return string(run.Status)
}
