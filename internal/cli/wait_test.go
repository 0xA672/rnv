package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/0xA672/rnv/internal/github"
	"github.com/0xA672/rnv/internal/lifecycle"
)

// newEnvWithServer builds a test environment around a caller-supplied fake API,
// so a test can script run status transitions and log content.
func newEnvWithServer(t *testing.T, gh *ghServer) *testEnv {
	t.Helper()
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	srv := httptest.NewServer(gh)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	return &testEnv{t: t, gh: gh, srv: srv, cacheDir: filepath.Join(dir, "cache"), workDir: dir}
}

// waitServer is a fake API with one job whose log mixes trajectory with results,
// so a filtered render has something to filter and something to keep.
func waitServer(runs ...github.Run) *ghServer {
	gh := newGHServer()
	gh.runs = runs
	gh.jobs = []github.Job{
		{ID: 10, Name: "build", Status: "completed", Conclusion: "success"},
	}
	gh.logs = map[int64]string{
		10: strings.Join([]string{
			"   Compiling demo v0.1.0",
			"warning: unused variable: `x`",
			" --> src/lib.rs:5:9",
			"",
			"Finished `dev` profile [unoptimized + debuginfo] target(s) in 1.20s",
		}, "\n") + "\n",
	}
	return gh
}

// waitRun is a run for the current checkout (commit abcdef1234567890, branch main).
func waitRun(id, number int64, status lifecycle.Status, conclusion lifecycle.Conclusion) github.Run {
	return github.Run{
		ID: id, RunNumber: number, Attempt: 1, WorkflowID: 9, Name: "CI",
		Path: ".github/workflows/ci.yml", HeadSHA: "abcdef1234567890",
		HeadBranch: "main", Event: "push",
		Status: status, Conclusion: conclusion,
		CreatedAt: time.Date(2026, 1, 3, 10, 0, 0, 0, time.UTC),
	}
}

// TestWaitReportsCompletedRunImmediately pins the idempotent case: a run that is
// already finished must report without waiting a poll interval, so scripts can
// call `rnv wait` unconditionally after a push.
func TestWaitReportsCompletedRunImmediately(t *testing.T) {
	gh := waitServer(waitRun(200, 200, "completed", "success"))
	e := newEnvWithServer(t, gh)

	start := time.Now()
	code, out, errOut := e.run("wait", "--format", "llm")
	elapsed := time.Since(start)
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("wait took %s for a completed run; it should not poll", elapsed)
	}
	for _, want := range []string{
		"# CI run evidence",
		"conclusion: success",
		"## Diagnostics (profile: results)",
		"warning: unused variable: `x`",
		"--> src/lib.rs:5:9",
		"Finished `dev` profile",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in output:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Compiling demo") {
		t.Errorf("trajectory leaked into the default wait render:\n%s", out)
	}
	// The filter accounting is part of the artifact, not a silent omission.
	if !strings.Contains(out, "## Filtering") || !strings.Contains(out, "dropped_progress: 1") {
		t.Errorf("filtering accounting missing:\n%s", out)
	}
}

// TestWaitForRunToAppearAndFinish covers the just-pushed case end to end: no run
// matches, one appears, it finishes, and the report is produced.
func TestWaitForRunToAppearAndFinish(t *testing.T) {
	gh := waitServer() // no runs yet
	e := newEnvWithServer(t, gh)

	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(40 * time.Millisecond)
		gh.mu.Lock()
		gh.runs = append(gh.runs, waitRun(200, 200, "in_progress", ""))
		gh.mu.Unlock()
		time.Sleep(40 * time.Millisecond)
		gh.mu.Lock()
		gh.runs[0].Status = "completed"
		gh.runs[0].Conclusion = "success"
		gh.mu.Unlock()
	}()

	code, out, errOut := e.run("wait", "--poll-interval", "2ms", "--timeout", "30s", "--format", "json")
	<-done
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	var doc struct {
		RunID      int64  `json:"run_id"`
		Conclusion string `json:"conclusion"`
		Profile    string `json:"profile"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	if doc.RunID != 200 || doc.Conclusion != "success" {
		t.Fatalf("doc = %#v", doc)
	}
	if doc.Profile != "results" {
		t.Errorf("profile = %q, want the wait default (results)", doc.Profile)
	}
}

// TestWaitReportsFailureWithCheck checks the exit-code contract: --check turns a
// failed conclusion into exit 1 after the wait completes.
func TestWaitReportsFailureWithCheck(t *testing.T) {
	gh := waitServer(waitRun(201, 201, "completed", "failure"))
	gh.jobs = []github.Job{{ID: 10, Name: "build", Status: "completed", Conclusion: "failure"}}
	e := newEnvWithServer(t, gh)

	code, out, errOut := e.run("wait", "--check", "--poll-interval", "2ms", "--timeout", "30s")
	if code != ExitFailure {
		t.Fatalf("exit = %d, want %d (--check on a failed run)\nstderr: %s", code, ExitFailure, errOut)
	}
	if !strings.Contains(out, "#201") {
		t.Errorf("report does not name the run:\n%s", out)
	}
	if !strings.Contains(errOut, "--check") {
		t.Errorf("stderr does not explain the exit code: %s", errOut)
	}
}

// TestWaitDeadlineExpiry proves an explicitly bounded wait gives up rather than
// hanging, and that it reports as a network-class failure.
func TestWaitDeadlineExpiry(t *testing.T) {
	gh := waitServer(waitRun(202, 202, "in_progress", ""))
	e := newEnvWithServer(t, gh)

	start := time.Now()
	code, _, errOut := e.run("wait", "--poll-interval", "2ms", "--timeout", "40ms")
	if code != ExitNetwork {
		t.Fatalf("exit = %d, want %d (deadline exceeded)\nstderr: %s", code, ExitNetwork, errOut)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("deadline took %s to fire", elapsed)
	}
}

// TestWaitCancelledMidPoll pins Ctrl-C: an interrupt while waiting exits 130 and
// does not wait out the poll interval.
func TestWaitCancelledMidPoll(t *testing.T) {
	gh := waitServer(waitRun(203, 203, "in_progress", ""))
	e := newEnvWithServer(t, gh)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	code, _, errOut := e.runCtx(ctx, "wait", "--poll-interval", "5ms")
	if code != ExitInterrupted {
		t.Fatalf("exit = %d, want %d (interrupted)\nstderr: %s", code, ExitInterrupted, errOut)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("cancellation took %s to act", elapsed)
	}
}

// TestWaitAliases proves the accepted spellings mean the same command.
func TestWaitAliases(t *testing.T) {
	for _, word := range []string{"wait", "follow", "subscribe"} {
		opt, err := ParseArgs([]string{word})
		if err != nil {
			t.Fatalf("%s: %v", word, err)
		}
		if opt.Command != CommandWait {
			t.Errorf("%s parsed as %q, want %q", word, opt.Command, CommandWait)
		}
		if opt.Profile != "results" {
			t.Errorf("%s default profile = %q, want results", word, opt.Profile)
		}
		if opt.PollInterval <= 0 {
			t.Errorf("%s poll interval = %s", word, opt.PollInterval)
		}
	}
}

// TestWaitPollIntervalValidation rejects an interval that would busy-loop the API.
func TestWaitPollIntervalValidation(t *testing.T) {
	if _, err := ParseArgs([]string{"wait", "--poll-interval", "0s"}); err == nil {
		t.Error("--poll-interval 0s accepted")
	}
	if _, err := ParseArgs([]string{"wait", "--poll-interval", "15s"}); err != nil {
		t.Errorf("--poll-interval 15s rejected: %v", err)
	}
}

// TestWaitMachineLifecycle walks the declared wait table: every state is reachable
// from the initial one, the documented walk arrives at done, and an impossible
// move (reporting before the run is terminal) is an error rather than an ordering
// bug in the loop.
func TestWaitMachineLifecycle(t *testing.T) {
	var trace []string
	m, err := newWaitMachine(func(from, ev, to string) {
		trace = append(trace, from+"--"+ev+"-->"+to)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatalf("wait table has unreachable states: %v", err)
	}
	// The no-run-yet path: resolving → awaiting-run (self) → awaiting-completion
	// (self) → reporting → done.
	steps := []string{waitEventNoRun, waitEventNoRun, waitEventRunRunning, waitEventStillRunning, waitEventCompleted, waitEventReported}
	for _, ev := range steps {
		if _, err := m.Fire(ev); err != nil {
			t.Fatalf("fire %q from %s: %v", ev, m.State(), err)
		}
	}
	if m.State() != waitDone {
		t.Fatalf("state = %s, want %s", m.State(), waitDone)
	}
	if !m.Terminal(waitDone) {
		t.Error("done should have no outgoing edge")
	}
	if len(trace) != len(steps) {
		t.Errorf("trace has %d entries, want %d", len(trace), len(steps))
	}
	// Reporting before the run is terminal is not a legal move: a subscription may
	// only report a finished run.
	fresh, err := newWaitMachine(nil)
	if err != nil {
		t.Fatal(err)
	}
	fresh.Fire(waitEventNoRun)
	if _, err := fresh.Fire(waitEventCompleted); err == nil {
		t.Error("completed accepted while still awaiting-run")
	}
	if _, err := fresh.Fire(waitEventReported); err == nil {
		t.Error("reported accepted while still awaiting-run")
	}
}

// TestWaitHeartbeatVisibleWhenInteractive: the heartbeat is the interactive signal
// that answers "is it stuck?", and --quiet silences it.
func TestWaitHeartbeatVisibleWhenInteractive(t *testing.T) {
	gh := waitServer(waitRun(210, 210, "in_progress", ""))
	e := newEnvWithServer(t, gh)
	go func() {
		time.Sleep(40 * time.Millisecond)
		gh.mu.Lock()
		gh.runs[0].Status = "completed"
		gh.runs[0].Conclusion = "success"
		gh.mu.Unlock()
	}()
	code, _, errOut := e.runInteractive("wait", "--poll-interval", "2ms", "--timeout", "30s")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	if !strings.Contains(errOut, "elapsed") {
		t.Errorf("no heartbeat in interactive stderr:\n%s", errOut)
	}
	if !strings.Contains(errOut, "waiting") {
		t.Errorf("no waiting note in interactive stderr:\n%s", errOut)
	}

	// --quiet silences the chatter but not the report on stdout.
	gh2 := waitServer(waitRun(211, 211, "in_progress", ""))
	e2 := newEnvWithServer(t, gh2)
	go func() {
		time.Sleep(30 * time.Millisecond)
		gh2.mu.Lock()
		gh2.runs[0].Status = "completed"
		gh2.runs[0].Conclusion = "success"
		gh2.mu.Unlock()
	}()
	code, out, errOut := e2.runInteractive("wait", "--quiet", "--poll-interval", "2ms", "--timeout", "30s", "--format", "json")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	if strings.Contains(errOut, "elapsed") || strings.Contains(errOut, "waiting") {
		t.Errorf("--quiet did not silence wait chatter:\n%s", errOut)
	}
	if !strings.Contains(out, `"run_id": 211`) {
		t.Errorf("--quiet suppressed stdout too:\n%s", out)
	}
}

// TestWaitVerboseTracesTransitions: the hidden state machine is observable under
// --verbose, which is what "explicit" buys the user.
func TestWaitVerboseTracesTransitions(t *testing.T) {
	gh := waitServer(waitRun(212, 212, "completed", "success"))
	e := newEnvWithServer(t, gh)
	code, _, errOut := e.run("wait", "--verbose", "--format", "json")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	for _, want := range []string{
		"wait: resolving --run-complete--> reporting",
		"wait: reporting --reported--> done",
		"wait: finished in state done",
	} {
		if !strings.Contains(errOut, want) {
			t.Errorf("missing trace %q in stderr:\n%s", want, errOut)
		}
	}
}

// TestNoRunHintMentionsWait: after a push, "no run yet" is the common failure, and
// the hint names the command that blocks until one appears.
func TestNoRunHintMentionsWait(t *testing.T) {
	gh := waitServer() // no runs at all
	e := newEnvWithServer(t, gh)
	code, _, errOut := e.run()
	if code != ExitUnavailable {
		t.Fatalf("exit = %d, want %d\nstderr: %s", code, ExitUnavailable, errOut)
	}
	if !strings.Contains(errOut, "rnv wait") {
		t.Errorf("no-run hint does not mention rnv wait:\n%s", errOut)
	}
}

// TestShowInProgressHint: an unfinished run is reported with the next step, and
// --quiet silences the hint.
func TestShowInProgressHint(t *testing.T) {
	gh := waitServer(waitRun(213, 213, "in_progress", ""))
	e := newEnvWithServer(t, gh)
	code, out, errOut := e.run("--format", "text")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	if !strings.Contains(errOut, "still in_progress") || !strings.Contains(errOut, "rnv wait") {
		t.Errorf("no in-progress hint:\n%s", errOut)
	}
	if strings.Contains(out, "still in_progress") {
		t.Errorf("hint leaked onto stdout:\n%s", out)
	}

	gh2 := waitServer(waitRun(214, 214, "in_progress", ""))
	e2 := newEnvWithServer(t, gh2)
	code, _, quietErr := e2.run("--quiet", "--format", "text")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, quietErr)
	}
	if strings.Contains(quietErr, "still in_progress") {
		t.Errorf("--quiet did not silence the in-progress hint:\n%s", quietErr)
	}
}

// TestFailHintsAreSmarter checks the failure vocabulary directly: a rate limit
// names the reset and doctor, a network failure points at doctor, an auth failure
// points at the credential sources.
func TestFailHintsAreSmarter(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want []string
	}{
		{"rate-limit-with-delay", &github.Error{Kind: github.KindRateLimit, RetryAfter: 5 * time.Second}, []string{"resets in 5s", "rnv doctor"}},
		{"rate-limit", &github.Error{Kind: github.KindRateLimit}, []string{"GH_TOKEN", "rnv doctor"}},
		{"network", &github.Error{Kind: github.KindNetwork}, []string{"rnv doctor"}},
		{"auth", &github.Error{Kind: github.KindAuth}, []string{"GH_TOKEN", "credential source"}},
	}
	for _, tc := range cases {
		var out, errOut bytes.Buffer
		app := New(&out, &errOut)
		app.fail(tc.err)
		for _, want := range tc.want {
			if !strings.Contains(errOut.String(), want) {
				t.Errorf("%s: hint output %q missing %q", tc.name, errOut.String(), want)
			}
		}
	}
}
