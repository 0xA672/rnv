package cli

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/0xA672/rnv/internal/cache"
	"github.com/0xA672/rnv/internal/discovery"
	"github.com/0xA672/rnv/internal/fsm"
	"github.com/0xA672/rnv/internal/github"
)

// The wait subscription's state machine, made explicit.
//
// The loop used to be two nested for-loops whose state ("we have no run yet",
// "we have a run that is still running") lived in control flow. Naming the states
// makes the lifecycle inspectable — `--verbose` traces every transition — and
// makes an impossible move (reporting before the run is terminal) an error rather
// than an ordering bug. The states are the user-facing truth of `rnv wait`:
//
//	resolving → awaiting-run → awaiting-completion → reporting → done
//	                  ↑                 ↑
//	                  └── no-run ───────┘ still-running (self)
const (
	waitResolving          = "resolving"
	waitAwaitingRun        = "awaiting-run"
	waitAwaitingCompletion = "awaiting-completion"
	waitReporting          = "reporting"
	waitDone               = "done"
)

// Events fired into the wait machine.
const (
	waitEventNoRun        = "no-run"        // no matching run yet; keep polling
	waitEventRunRunning   = "run-running"   // a run appeared, still executing
	waitEventRunComplete  = "run-complete"  // a run appeared already finished
	waitEventStillRunning = "still-running" // polling: run still executing
	waitEventCompleted    = "completed"     // polling: run reached a terminal status
	waitEventReported     = "reported"      // the report was written
)

// waitEdges is the complete wait lifecycle as data. Read it as the spec: a wait
// only reports from a terminal run, and only ends after reporting.
var waitEdges = []fsm.Edge[string, string]{
	{From: waitResolving, Event: waitEventNoRun, To: waitAwaitingRun},
	{From: waitResolving, Event: waitEventRunRunning, To: waitAwaitingCompletion},
	{From: waitResolving, Event: waitEventRunComplete, To: waitReporting},
	{From: waitAwaitingRun, Event: waitEventNoRun, To: waitAwaitingRun},
	{From: waitAwaitingRun, Event: waitEventRunRunning, To: waitAwaitingCompletion},
	{From: waitAwaitingRun, Event: waitEventRunComplete, To: waitReporting},
	{From: waitAwaitingCompletion, Event: waitEventStillRunning, To: waitAwaitingCompletion},
	{From: waitAwaitingCompletion, Event: waitEventCompleted, To: waitReporting},
	{From: waitReporting, Event: waitEventReported, To: waitDone},
}

// newWaitMachine builds the wait machine with a trace callback. The trace is how
// the hidden state machine becomes visible: --verbose prints each transition.
func newWaitMachine(trace func(from, event, to string)) (*fsm.Machine[string, string], error) {
	m, err := fsm.New("wait", waitResolving, waitEdges)
	if err != nil {
		return nil, err
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	m.SetTrace(trace)
	return m, nil
}

// cmdWait is the subscription command: it waits for a run to appear, then for it
// to finish, then reports. In CLI terms a subscription is polling with good
// manners — the run is resolved with the same selection flags every other command
// uses, and the wait is one status request per interval through the client's
// existing rate-limit handling (Retry-After and X-RateLimit-Reset included).
//
// It is idempotent: an already-completed run reports immediately, so a script can
// call it unconditionally after pushing.
func (a *App) cmdWait(ctx context.Context, opt Options, client *github.Client, store *cache.Store) int {
	machine, err := newWaitMachine(func(from, event, to string) {
		a.debugf("wait: %s --%s--> %s", from, event, to)
	})
	if err != nil {
		a.errorf("rnv: internal error: %v", err)
		return ExitFailure
	}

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

	resolved, code := a.waitForRun(ctx, opt, client, req, machine)
	if code != ExitOK {
		return code
	}
	// waitForCompletion returns the refreshed run: a struct argument is a copy, so
	// the polled status and conclusion must come back to the caller.
	resolved, code = a.waitForCompletion(ctx, opt, client, resolved, machine)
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
	var rc int
	if opt.Job != "" {
		rc = a.cmdJob(ctx, opt, client, store, resolved, jobs)
	} else {
		rc = a.cmdShow(ctx, opt, client, store, resolved, jobs)
	}
	// The wait is over once the report has been produced, whatever the report's
	// own exit code says (--check turning a failed conclusion into exit 1 is an
	// outcome, not a wait failure).
	if _, err := machine.Fire(waitEventReported); err != nil {
		a.errorf("rnv: internal error: %v", err)
		return ExitFailure
	}
	a.debugf("wait: finished in state %s", machine.State())
	return rc
}

// waitForRun resolves the run, treating "no run matches yet" as a wait condition
// rather than an error: the just-pushed case is exactly what this command is for.
func (a *App) waitForRun(ctx context.Context, opt Options, client *github.Client, req discovery.Request, machine *fsm.Machine[string, string]) (discovery.Resolved, int) {
	announced := false
	for {
		resolved, err := discovery.Resolve(ctx, client, req, a.gitRunner())
		if err == nil {
			ev := waitEventRunRunning
			if resolved.Selection.Run.Complete() {
				ev = waitEventRunComplete
			}
			if _, err := machine.Fire(ev); err != nil {
				a.errorf("rnv: internal error: %v", err)
				return discovery.Resolved{}, ExitFailure
			}
			return resolved, ExitOK
		}
		if !errors.Is(err, discovery.ErrNoMatchingRun) {
			return discovery.Resolved{}, a.fail(err)
		}
		if _, err := machine.Fire(waitEventNoRun); err != nil {
			a.errorf("rnv: internal error: %v", err)
			return discovery.Resolved{}, ExitFailure
		}
		if !announced {
			a.waitNote("rnv: no run matches yet%s; polling every %s for %s",
				waitTarget(req), opt.PollInterval, waitDeadlineLabel(opt))
			announced = true
		}
		if !a.sleep(ctx, opt.PollInterval) {
			return discovery.Resolved{}, a.fail(ctx.Err())
		}
	}
}

// waitForCompletion polls the run until it reaches a terminal status, reporting
// status transitions and a heartbeat. The heartbeat is what answers "is it stuck?"
// while a long build runs: a delta of elapsed time and the age of the last server
// update, so a quiet run and a wedged one look different.
func (a *App) waitForCompletion(ctx context.Context, opt Options, client *github.Client, resolved discovery.Resolved, machine *fsm.Machine[string, string]) (discovery.Resolved, int) {
	run := resolved.Selection.Run
	if run.Complete() {
		return resolved, ExitOK
	}
	start := a.now()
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
		if updated.Complete() {
			if _, err := machine.Fire(waitEventCompleted); err != nil {
				a.errorf("rnv: internal error: %v", err)
				return resolved, ExitFailure
			}
			break
		}
		if _, err := machine.Fire(waitEventStillRunning); err != nil {
			a.errorf("rnv: internal error: %v", err)
			return resolved, ExitFailure
		}
		if updated.Status != last {
			a.waitNote("rnv: run #%d is %s", runNumberOf(updated), statusLabel(updated))
			last = updated.Status
		}
		a.waitHeartbeat(updated, a.now().Sub(start))
	}
	a.waitNote("rnv: run #%d finished: %s", runNumberOf(resolved.Selection.Run), resolved.Selection.Run.Conclusion.Label())
	return resolved, ExitOK
}

// waitHeartbeat prints the elapsed wait and the age of the run's last server-side
// update. A run whose updated_at keeps moving is alive; one that has not changed
// for minutes is worth investigating, and the two lines differ visibly.
func (a *App) waitHeartbeat(run github.Run, elapsed time.Duration) {
	if a.quiet || (!a.verbose && (a.IsTerminal == nil || !a.IsTerminal(a.Stderr))) {
		return
	}
	line := fmt.Sprintf("rnv: run #%d is %s (%s elapsed", runNumberOf(run), statusLabel(run), roundDuration(elapsed))
	if !run.UpdatedAt.IsZero() {
		age := a.now().Sub(run.UpdatedAt)
		if age < 0 {
			age = 0
		}
		line += fmt.Sprintf(", last update %s ago", roundDuration(age))
	}
	a.errorf("%s)", line)
}

// roundDuration renders a duration for a human: whole seconds, or the duration
// itself below a second so a fast test run does not read "0s elapsed".
func roundDuration(d time.Duration) string {
	if d < time.Second {
		return d.Round(time.Millisecond).String()
	}
	return d.Round(time.Second).String()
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
// --quiet silences it even interactively.
func (a *App) waitNote(format string, args ...any) {
	if a.quiet {
		return
	}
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
