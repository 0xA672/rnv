package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/0xA672/rnv/internal/cache"
	"github.com/0xA672/rnv/internal/discovery"
	"github.com/0xA672/rnv/internal/github"
	"github.com/0xA672/rnv/internal/report"
)

// doctorCheck is one environment probe with an explicit, bounded outcome.
//
// The status vocabulary is deliberately small and textual ("ok", "warn", "fail")
// so color is decoration and a piped transcript stays readable, matching every
// other status in rnv.
type doctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
	Hint   string `json:"hint,omitempty"`
}

const (
	checkOK   = "ok"
	checkWarn = "warn"
	checkFail = "fail"
)

// doctorReport is the whole diagnosis: the probes in a fixed order plus the
// counts, so a machine consumer reads one document and a human reads a table.
type doctorReport struct {
	Checks  []doctorCheck `json:"checks"`
	OK      bool          `json:"ok"`
	Summary doctorSummary `json:"summary"`
	Version string        `json:"version"`
	Runtime string        `json:"runtime"`
	Profile string        `json:"default_profile,omitempty"`
	Poll    string        `json:"poll_interval,omitempty"`
}

type doctorSummary struct {
	OK   int `json:"ok"`
	Warn int `json:"warn"`
	Fail int `json:"fail"`
}

// cmdDoctor diagnoses the environment rnv depends on: the toolchain, git, the
// repository, the token, the API and the cache. It runs before anything that
// would fail on a broken environment so the broken piece is reported as a check
// instead of as the command's own error.
//
// Exit code 0 means every hard requirement passed (warnings are advisory);
// ExitFailure means at least one check failed and the hint on that line names the
// fix.
func (a *App) cmdDoctor(ctx context.Context, opt Options) int {
	dir, getwdErr := a.Getwd()
	checks := make([]doctorCheck, 0, 6)

	checks = append(checks, doctorCheck{
		Name:   "version",
		Status: checkOK,
		Detail: fmt.Sprintf("rnv %s (%s %s/%s)", Version, runtime.Version(), runtime.GOOS, runtime.GOARCH),
	})

	// git: the runner is the injectable seam, so the check exercises the same
	// path real discovery uses.
	gitCheck := doctorCheck{Name: "git", Status: checkOK}
	if out, err := a.gitRunner()(ctx, dir, "--version"); err != nil {
		gitCheck.Status = checkFail
		gitCheck.Detail = "git is not runnable"
		gitCheck.Hint = "install git, or pass --repo owner/name so discovery needs no checkout"
	} else {
		gitCheck.Detail = strings.TrimSpace(firstLine(out))
	}
	checks = append(checks, gitCheck)

	// repository: --repo wins, otherwise the checkout's remotes.
	repoCheck := doctorCheck{Name: "repository", Status: checkOK}
	var repo github.Repo
	if opt.Repo != "" {
		parsed, err := discovery.ParseRepoSpec(opt.Repo)
		if err != nil {
			repoCheck.Status = checkFail
			repoCheck.Detail = err.Error()
			repoCheck.Hint = "pass --repo owner/name"
		} else {
			repo = parsed
			repoCheck.Detail = repo.String() + " (--repo)"
		}
	} else if getwdErr != nil {
		repoCheck.Status = checkFail
		repoCheck.Detail = "cannot determine working directory: " + getwdErr.Error()
	} else if detected, source, err := discovery.DetectRepo(ctx, dir, a.gitRunner()); err != nil {
		repoCheck.Status = checkFail
		repoCheck.Detail = err.Error()
		repoCheck.Hint = "run rnv inside a git checkout, or pass --repo owner/name"
	} else {
		repo = detected
		repoCheck.Detail = repo.String() + " (" + source + ")"
	}
	checks = append(checks, repoCheck)

	// token: never printed, only its source and what its absence implies.
	creds := github.ResolveCredentials(ctx, opt.Token, a.tokenRunner())
	tokenCheck := doctorCheck{Name: "token", Status: checkOK, Detail: string(creds.Source)}
	if creds.Token == "" {
		tokenCheck.Status = checkWarn
		tokenCheck.Detail = "no token (unauthenticated, 60 requests/hour)"
		tokenCheck.Hint = "set GH_TOKEN or GITHUB_TOKEN for private repositories and higher limits"
	}
	checks = append(checks, tokenCheck)

	// api: one free /rate_limit request proves reachability and reports budget.
	apiCheck := doctorCheck{Name: "api", Status: checkOK}
	client := a.newClient(opt, creds)
	base := client.BaseURL
	if base == "" {
		base = github.DefaultBaseURL
	}
	if rl, err := client.RateLimit(ctx); err != nil {
		apiCheck.Status = checkFail
		apiCheck.Detail = base + " unreachable: " + doctorErrText(err)
		apiCheck.Hint = doctorErrHint(err)
	} else {
		apiCheck.Detail = fmt.Sprintf("%s reachable; %d/%d requests remaining", base, rl.Remaining, rl.Limit)
		if !rl.Reset.IsZero() {
			apiCheck.Detail += " (resets " + doctorReset(rl.Reset, a.now()) + ")"
		}
		if rl.Limit > 0 && rl.Remaining == 0 {
			apiCheck.Status = checkWarn
			apiCheck.Hint = "the rate limit is exhausted; wait for the reset or set GH_TOKEN for a higher limit"
		}
	}
	checks = append(checks, apiCheck)

	// cache: the directory must exist or be creatable and writable; its size is
	// informational, because a big cache is not a problem rnv cannot fix.
	cacheCheck := doctorCheck{Name: "cache", Status: checkOK}
	cacheDir, dirErr := cache.DefaultDir(opt.CacheDir)
	if dirErr != nil {
		cacheCheck.Status = checkFail
		cacheCheck.Detail = dirErr.Error()
		cacheCheck.Hint = "set --cache-dir or RNV_CACHE_DIR to a writable path"
	} else if err := probeWritable(cacheDir); err != nil {
		cacheCheck.Status = checkFail
		cacheCheck.Detail = cacheDir + ": " + err.Error()
		cacheCheck.Hint = "set --cache-dir or RNV_CACHE_DIR to a writable path"
	} else if info, err := cache.New(cacheDir).Info(); err != nil {
		cacheCheck.Status = checkWarn
		cacheCheck.Detail = cacheDir + " (writable; size unavailable: " + err.Error() + ")"
	} else {
		cacheCheck.Detail = fmt.Sprintf("%s (writable, %d run(s), %s)", cacheDir, info.Runs, humanBytes(info.Bytes))
		if info.Errors > 0 {
			detail := fmt.Sprintf(" (%d unreadable entry(ies))", info.Errors)
			cacheCheck.Detail += detail
		}
	}
	checks = append(checks, cacheCheck)

	rep := doctorReport{
		Checks:  checks,
		Version: Version,
		Runtime: runtime.Version(),
		Profile: string(opt.Profile),
		Poll:    opt.PollInterval.String(),
	}
	for _, c := range checks {
		switch c.Status {
		case checkOK:
			rep.Summary.OK++
		case checkWarn:
			rep.Summary.Warn++
		default:
			rep.Summary.Fail++
		}
	}
	rep.OK = rep.Summary.Fail == 0

	if opt.Format == FormatJSON {
		data, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			a.errorf("rnv: cannot render JSON: %v", err)
			return ExitFailure
		}
		fmt.Fprintf(a.Stdout, "%s\n", data)
	} else {
		a.printDoctor(rep, opt)
	}
	if rep.Summary.Fail > 0 {
		return ExitFailure
	}
	return ExitOK
}

// printDoctor renders the checks as a fixed-width table. Status words are textual
// so the table is readable without color; the hint is indented under its check so
// the fix travels with the problem.
func (a *App) printDoctor(rep doctorReport, opt Options) {
	st := report.Style{Color: a.useColor(opt)}
	fmt.Fprintf(a.Stdout, "%s\n\n", st.Bold("rnv doctor"))
	for _, c := range rep.Checks {
		label := "OK"
		painted := st.Good(label)
		switch c.Status {
		case checkWarn:
			label = "WARN"
			painted = st.Warn(label)
		case checkFail:
			label = "FAIL"
			painted = st.Bad(label)
		}
		_ = label
		fmt.Fprintf(a.Stdout, "  %-5s %-11s %s\n", painted, c.Name, c.Detail)
		if c.Hint != "" {
			fmt.Fprintf(a.Stdout, "  %-5s %-11s %s\n", "", "", st.Dim("hint: "+c.Hint))
		}
	}
	summary := fmt.Sprintf("%d ok, %d warn, %d fail", rep.Summary.OK, rep.Summary.Warn, rep.Summary.Fail)
	if rep.OK {
		fmt.Fprintf(a.Stdout, "\n  %s\n", st.Good("ready")+" ("+summary+")")
	} else {
		fmt.Fprintf(a.Stdout, "\n  %s\n", st.Bad("not ready")+" ("+summary+"); fix the failing check(s) above")
	}
	fmt.Fprintf(a.Stdout, "  %s\n", st.Dim(fmt.Sprintf("defaults: profile=%s poll=%s timeout=%s", rep.Profile, rep.Poll, timeoutLabel(opt))))
}

// firstLine returns the first line of s, so a multi-line git banner does not
// break the table. Git for Windows prints a CRLF line ending, which TrimSpace
// in the caller removes.
func firstLine(s string) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		return s[:i]
	}
	return s
}

// probeWritable creates and removes a probe file in dir, creating the directory
// if needed. It is the actual capability being checked: a directory can exist and
// still be read-only (a locked-down cache dir, a network share).
func probeWritable(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".doctor-*")
	if err != nil {
		return err
	}
	name := f.Name()
	_ = f.Close()
	if err := os.Remove(name); err != nil {
		return err
	}
	return nil
}

// doctorErrText renders a GitHub error for the table, keeping the typed kind so
// "rate limited" is distinguishable from "network".
func doctorErrText(err error) string {
	var ge *github.Error
	if errors.As(err, &ge) {
		if ge.Message != "" {
			return ge.Kind.String() + ": " + ge.Message
		}
		return ge.Kind.String()
	}
	return err.Error()
}

// doctorErrHint turns the failure into an actionable next step.
func doctorErrHint(err error) string {
	switch {
	case github.IsKind(err, github.KindAuth):
		return "the token was rejected; check GH_TOKEN or GITHUB_TOKEN"
	case github.IsKind(err, github.KindRateLimit):
		return "the API rate limit is exhausted; wait for the reset or set GH_TOKEN"
	case errors.Is(err, context.DeadlineExceeded):
		return "increase --timeout, or check that the API host is reachable from this machine"
	default:
		return "check connectivity to the API host, or pass --base-url for a proxy"
	}
}

// doctorReset renders how long until the rate limit resets, relative to the
// injected clock so the output is deterministic in tests.
func doctorReset(reset, now time.Time) string {
	d := reset.Sub(now)
	if d <= 0 {
		return "now"
	}
	if d >= time.Minute {
		return "in " + d.Round(time.Second).String()
	}
	return "in " + d.Round(time.Second).String()
}

// now returns the App clock, falling back to the wall clock when unset.
func (a *App) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// timeoutLabel describes the effective deadline, so a doctor report explains why
// a later command might time out even though everything here is fine.
func timeoutLabel(opt Options) string {
	if opt.Timeout <= 0 {
		return "none"
	}
	return opt.Timeout.String()
}
