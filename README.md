# Runventory (`rnv`)

**Retrieve. Inspect. Preserve.**

Runventory is a small command-line tool for retrieving, inspecting and preserving CI
execution logs. It removes the navigation between *something failed* and *here is what
happened*, and it keeps the original logs intact for later investigation or for AI agents.

The initial provider is GitHub Actions. The implementation uses the GitHub REST API
directly; the GitHub CLI is **not** a runtime dependency.

---

## Install

Requirements: Go 1.22+. `rnv` runs entirely from the Go standard library, so a single
`go install` is all you need.

```bash
# Install into $GOBIN (default: $HOME/go/bin) and add it to your PATH
go install github.com/0xA672/rnv/cmd/rnv@latest

# Or build a binary directly (go.mod pins the version, so @latest is equivalent)
go build -o rnv github.com/0xA672/rnv/cmd/rnv
```

Verify:

```bash
# Verify
rnv --version
rnv --help
```

Later, keep it current with `rnv update` (see [Updating](#updating)).

### Your first run

```bash
# Public repos: nothing else to do — just run
rnv
rnv --failed

# Private repos: wire up a token from the GitHub CLI you already use (one line)
export GH_TOKEN=$(gh auth token)
rnv --failed
```

Public repositories work with **no token at all**. For private ones, `GH_TOKEN` is
enough — `rnv` reads it automatically (full priority: `--token` > `GH_TOKEN` >
`GITHUB_TOKEN` > `gh auth token`). Make it permanent by adding the export to your
shell rc or CI environment.


> **Windows:** the binary is named `rnv.exe`.
>
> Prebuilt binaries are attached to each GitHub release as platform-specific
> zips (`rnv-linux-amd64.zip`, `rnv-darwin-arm64.zip`, `rnv-windows-amd64.zip`),
> each containing a binary named `rnv` (or `rnv.exe`). Download, extract,
> `chmod +x` where applicable, then run as `rnv`. Or use the module proxy:
> `go install github.com/0xA672/rnv/cmd/rnv@v0.3.1`.

Other options:

- **From a checkout:** `git clone https://github.com/0xA672/rnv && cd rnv && go build ./cmd/rnv`
- **No Go at all:** grab a prebuilt binary from the [latest release](https://github.com/0xA672/rnv/releases/latest), or
  build on CI (`go build -o rnv ./cmd/rnv` takes seconds — it is stdlib only).

Dependencies: `git` is required for run discovery (it resolves the current branch/commit).
`gh` is optional — only used as a last-resort token source. Public repos work with no
token at all.

---

## Updating

`rnv update` upgrades the binary in place. It resolves versions from the public
Go module proxy and applies the change with `go install`, so no release assets
are needed.

```bash
rnv update            # install the latest published version
rnv update v0.3.0     # install a specific version
rnv update --check    # report whether an update is available (no install)
```

- Requires `go` on PATH. The running process keeps the old version until the
  next `rnv` is started; the command prints the new version once done.
- The running binary must live in the directory `go install` writes to (`GOBIN`,
  or `$GOPATH/bin`); otherwise the install would replace a different file than
  the one being run, so `rnv update` refuses and prints the exact `go install`
  command to run instead. Symlinked launchers are resolved on both sides.
- A target that is not newer than the running version installs nothing and says
  so (`already up to date`, or `X is not newer than Y; nothing installed` with
  the manual downgrade command). Self-upgrade never downgrades by accident.
- `--check` never touches the binary: it exits `0` and prints whether an update
  is available, which makes it the agent-friendly form.
- `--target` accepts a `v` prefix or none (`v0.3.0` and `0.3.0` both work).
- `--timeout` bounds the whole command, including `go install`; a proxy that
  accepts the connection and never answers cannot hang it, and each proxy
  request is separately capped (30 s) so one unresponsive probe cannot consume
  the entire budget.

---

## Build

```bash
go build ./cmd/rnv        # produces ./rnv (rnv.exe on Windows)
go test ./...
```

No third-party dependencies: everything is Go standard library.

CI runs `go build`, `go vet`, a `gofmt` check and `go test ./...` on Linux and
Windows, plus `go test -race ./...` with `CGO_ENABLED=1`. The race detector needs
cgo, which a local `CGO_ENABLED=0` shell cannot provide, so that job exists in
`.github/workflows/ci.yml` rather than being skipped everywhere — the chunked
scans, ordered drains and parallel retrieval are exactly what it is for.

---

## Quick start

```bash
# Inspect the most relevant run for the current branch and commit
rnv

# Inspect the latest failed run
rnv --failed

# Inspect a specific run (and a specific attempt)
rnv 123456789
rnv 123456789 --attempt 2

# List jobs, inspect one job
rnv jobs
rnv job test-windows

# Print logs, search them, filter failures
rnv logs
rnv logs --failed
rnv logs --job test-windows
rnv logs --grep 'error' --context 10

# Results instead of trajectory: diagnostics, verdicts, test and bench numbers
rnv logs --profile results
rnv --format llm --profile results

# Subscribe to a run: wait for it to appear, finish, then report
rnv wait --check --format llm
rnv wait 123456789 --poll-interval 30s

# Write a complete report
rnv export
rnv export --failed -o ./failure-report/
rnv export --job test-windows -o ./windows.log
rnv export --refresh --force

# Structured output
rnv --format json
rnv --format llm
```

Flags may appear before or after the command (`rnv logs --failed` and
`rnv --failed logs` are equivalent). `--` ends flag parsing.

---

## Run discovery

Without a run ID, selection works like this:

1. Resolve the repository: `--repo` wins, otherwise remotes are inspected with the
   preference order `origin`, `upstream`, then a single GitHub remote. Several distinct
   GitHub remotes without `origin`/`upstream` is an error, not a guess — `origin` is
   not assumed to be the intended repository.
2. Resolve the target commit: `--commit` (any git revision), otherwise the current
   `HEAD` of the working directory.
3. Fetch candidate workflow runs from GitHub (`head_sha`, `branch`, `event`).
   Listing is shaped to keep the common case to one request: the first page asks
   for 30 runs, which is what a commit- or branch-scoped query needs. If more are
   required, pages are either walked in `Link` order or — when `total_count`
   makes the page count exact — fetched concurrently and reassembled in page
   order. No page is ever requested speculatively.
4. Filter locally by branch, event, workflow (name, file name, or path) and commit.
   A commit matches only itself; short SHAs match the full SHA as a prefix.
5. Prefer the most recent run by `created_at`.
6. If two runs remain equally recent, `rnv` refuses to guess and lists the candidates
   with their IDs.

The selected run never comes from a different branch or commit than requested. If the
current commit has no run, `rnv` reports that instead of showing an unrelated run.

`--failed` means “restrict to failures”. It selects the latest *failed* run when
choosing a run, and failed jobs when a command selects jobs (`logs`, `export`, `jobs`).
`rnv` without `--failed` still reports the failure conclusion and failed steps.

Attempts are first-class: `--attempt N` selects one attempt, and metadata, jobs and
logs are all scoped to that attempt. Logs from different attempts are never mixed.

---

## Authentication

Resolution order:

1. `--token`
2. `GH_TOKEN`
3. `GITHUB_TOKEN`
4. `gh auth token` — only when `gh` is installed (optional, last resort)

Unauthenticated access works for public repositories (see also *Install* above).
Tokens are never printed, never
written into reports or logs, and are dropped when a log download redirects to a
different host. Authentication failures report the source that was used and how to fix
it (exit code 3).

---

## Retrieval semantics

Logs are fetched per job from the job log endpoint, following redirects to short-lived
download URLs. Responses that are ZIP archives are unpacked with strict entry validation.

Archive entry handling is deterministic and documented: entries are concatenated in
archive order, and a single newline is inserted only when the previous entry does not
already end with one. Nothing else is rewritten — no headers, no line removal, no
whitespace changes — so a single-entry archive (the normal GitHub case) is stored exactly
as provided.

Log content is streamed to its final cache file in one pass. Memory use is independent of
log size, and `--max-log-bytes` is enforced on the *extracted* content as well as on the
downloaded payload, so a small archive that expands past the cap is rejected rather than
materialized.

Every job gets an independent retrieval state:

| State | Meaning |
|---|---|
| `complete` | the full available log was retrieved |
| `partial` | retrieval succeeded but content may be incomplete (e.g. job still running) |
| `missing` | the server has no log (expired retention or none produced) |
| `failed` | retrieval was attempted and failed (network, size cap, unsafe archive) |

The report's overall status is `complete` when every job is complete, `partial` when at
least one log was retrieved, and `failed` when none were. This is tracked separately from
the CI conclusion: a failed CI run with complete logs is a complete retrieval.

Other rules:

- An empty log is a successful retrieval of empty content (`0` lines), not a failure.
- An unsuccessful download is never treated as an empty log.
- A file that cannot be fully retrieved is reported by name and reason.
- Downloads and extracted content are streamed to disk, bounded by `--max-log-bytes`
  (default 256 MiB) at both stages.
- Bounded concurrency (`--concurrency`, 1–8, default 4) for both log downloads and the
  export worker pool, plus bounded retries; server `Retry-After` / `X-RateLimit-Reset`
  guidance is respected, but a wait longer than the cap becomes a rate-limit error instead
  of hanging.
- Only a `complete` cache record counts as a cache hit; partial, missing, failed and
  unknown states are fetched again.
- One job's failure never aborts the others: download errors, store errors and unsafe
  archives are recorded per job.

---

## Output

- Terminal summaries, `--format json` and `--format llm` go to **stdout**.
- Progress, warnings, truncation notices and diagnostics go to **stderr**, so stdout
  stays pipeable.
- Color is used only on a terminal, is disabled by `--no-color`, `--plain` or `NO_COLOR`,
  and never carries meaning on its own: every status has a textual label (`PASS`, `FAIL`,
  `SKIP`, `CANCEL`, `RUN`, `QUEUE`, …).
- `--grep` uses RE2 syntax via Go's regexp package. Matches are prefixed
  `job:line:`, context lines `job:line-`.
- `--limit N` caps printed lines. Truncation is always announced on stderr with the
  number of lines shown, the total and the full log location. Filtered output never
  replaces the preserved log.
- `--context N` is bounded at 1000 lines. It sizes the per-match sample held in memory, so
  an unbounded value would be a memory request rather than a display preference.
- A retrieved log with no content prints nothing on stdout and says so on stderr, so an
  empty job is distinguishable from a silent failure.

---

## Profiles: results versus trajectory

Every build log interleaves two streams, and only one of them is a *result*.

- **Trajectory** is per-unit progress: `Compiling foo v0.1.0`, `Fresh bar v0.2.0`,
  `[ 37%] Building CXX object …`, `> Task :compileJava`, `go: downloading …`. It is true
  only while the build runs, and it carries no decision.
- **Results** are what is still true when the process exits: diagnostics (errors *and*
  warnings, kept as whole blocks with their `--> file:line:col`, snippet and `help:`),
  verdicts (`Finished \`dev\` profile in 12.34s`, `error: could not compile`,
  `make: *** … Error 2`, `ninja: build stopped`, `BUILD FAILED`, `test result:`), test and
  benchmark outcomes (failing test names with their captured output, `ns/op`,
  criterion `time: [...]`), and the provenance the report already emits.

`--profile` selects which of those a *rendered* view contains:

| Profile | Keeps | Drops |
|---|---|---|
| `full` (default) | every line | nothing — the raw log view |
| `results` | diagnostics, warnings, verdicts, test and bench outcomes | progress and other chatter |
| `progress` | results plus progress lines | other chatter |
| `bench` | benchmark numbers, failures, verdicts | warnings, progress, other chatter |

The rules that make the filter trustworthy:

- **Keep beats drop.** A line matched by a keep rule is never dropped, and once a keep
  line opens a block nothing inside that block is dropped either — so a failing test's
  captured stdout survives whatever it happens to contain. `TestDropNeverSuppressesAKeep`
  proves it for every keep class, and `TestProfileGateCoversEveryKeepRule` proves the
  fast-path gate cannot hide a rule.
- **Blocks, not lines.** A rustc diagnostic is a block: keeping `error[E0425]: …` without
  its location, snippet and help line would be data loss.
- **Bounded and counted.** Identical consecutive results collapse to one block with a
  `×N` count, unique warnings are capped, oversized blocks are split, and the artifact
  states exactly what it omitted.
- **A view, never the evidence.** Retrieval, findings, the cache and `export`'s verbatim
  `jobs/*.log` are untouched. `--profile full` always recovers every byte, and the
  filtering note names that escape hatch.

```bash
rnv logs --profile results           # diagnostics only
rnv --format llm --profile results   # agent hand-off: verdict + file:line + failures
rnv logs --profile bench             # benchmark tables and what failed
rnv --keep 'MY HARNESS' --drop 'noise'   # project-specific rules (a line kept is never dropped)
rnv --format llm --profile results --max-output-bytes 256KiB   # fit a context window
```

`rnv wait` defaults to `results`; every other command defaults to `full`, so nothing that
worked before changes shape. Truncation of a capped report is announced on stderr.

`rnv job <name> --profile results` shows the retained result blocks for one job instead
of the raw log tail, with the same filtering accounting.

---

## Diagnosing the environment (`rnv doctor`)

`rnv doctor` answers "why is rnv not working?" in one command. It runs before anything
that would fail on a broken environment, so each problem is a check with a hint rather
than the command's own error:

```text
  OK    version     rnv 0.1.1 (go1.27.5 windows/amd64)
  OK    git         git version 2.43.0
  OK    repository  owner/project (origin)
  WARN  token       no token (unauthenticated, 60 requests/hour)
                    hint: set GH_TOKEN or GITHUB_TOKEN for private repositories and higher limits
  OK    api         https://api.github.com reachable; 58/60 requests remaining
  OK    cache       /home/me/.cache/rnv (writable, 3 run(s), 12.4 MiB)

  ready (5 ok, 1 warn)
```

- Checks: `version`, `git`, `repository` (`--repo` or the checkout's remotes), `token`
  (source only — never the token), `api` (one free `GET /rate_limit` request: proves
  reachability and reports the remaining budget), `cache` (a real create/remove probe,
  not just `stat`).
- Exit `0` when every hard requirement passes (warnings are advisory), `1` when a check
  fails; `--format json` emits the checks with `status`/`detail`/`hint` for scripts.

## Shell completion (`rnv completion`)

```bash
eval "$(rnv completion bash)"
rnv completion zsh  > "${fpath[1]}/_rnv"
rnv completion fish > ~/.config/fish/completions/rnv.fish
rnv completion powershell | Out-String | Invoke-Expression
```

The script is generated from the live command and flag tables, so a new flag appears in
completions without a second list to update; a test asserts every command word and flag
name is present in every shell's script. Without an argument the shell follows `$SHELL`
(or PowerShell on Windows).

## Quiet and hints

- `--quiet` (wait, show, export) suppresses non-error stderr notes — wait heartbeats,
  cache-age notices, in-progress hints. Errors and hints still print: quiet is about
  chatter, not about failing silently.
- `rnv` on a run that is still executing says so and names `rnv wait`, the command that
  blocks until it finishes.
- A "no run matches" failure names `rnv wait`; a rate limit names the reset time and
  `rnv doctor`; network and authentication failures point at `rnv doctor`.
- `rnv wait` prints a heartbeat on interactive stderr each poll: elapsed time and the
  age of the run's last server-side update, so a quiet run and a wedged one look
  different.

---

## Waiting for a run

`rnv wait` (aliases `follow`, `subscribe`) is polling with good manners: a webhook
receiver would be a different product surface.

```bash
rnv wait                            # the run for this commit or branch
rnv wait 123456789                  # one specific run
rnv wait --failed --format llm      # wait for the latest failed run, emit evidence
rnv wait --check                    # exit 1 if the run failed, 0 if it passed
rnv wait --poll-interval 30s --timeout 45m
```

Semantics:

1. The run is resolved with the same selection flags every other command uses
   (`--repo/--branch/--commit/--workflow/--event/--failed/--attempt`, or an explicit ID).
2. If no run matches *yet* — the just-pushed case — it keeps polling until one appears.
3. It then polls the run's status until it is terminal, reporting transitions on stderr
   (interactive stderr only, so a piped invocation stays byte-identical for `json`/`llm`).
4. On completion it retrieves, rescans and reports with `results` as the default profile,
   reusing the same `retrieveWithFindings → buildReport → writeReport` path as `rnv`.

Rules:

- **Idempotent.** An already-completed run reports immediately, so a script can call
  `rnv wait` unconditionally after pushing.
- **No deadline by default.** The global `--timeout` default (120s) would kill a
  legitimate wait, so `wait` has no overall deadline unless `--timeout` is given
  explicitly; the per-request timeout still applies, so a hung connection cannot block it.
- Ctrl-C exits `130` (interrupted); an explicit deadline expires with `5` (network).
- One status request per interval through the client's existing rate-limit handling:
  `Retry-After` and `X-RateLimit-Reset` are honoured, and a wait longer than the cap
  becomes a rate-limit error rather than a hang.

```bash
rnv wait --format llm | agent      # the whole hand-off: verdict, diagnostics, provenance
```

---

## Report layout

```text
ci-report/
├── summary.md      derived: human summary
├── metadata.json   derived: versioned structured metadata
├── full.log        derived: concatenation with per-job headers
└── jobs/
    ├── test-linux.log    verbatim download
    ├── test-windows.log  verbatim download
    └── clippy.log        verbatim download
```

`metadata.json` is versioned (`"schema_version": 1`) and distinguishes retrieval status
from conclusion:

```json
{
  "schema_version": 1,
  "repository": "owner/project",
  "run_id": 123456,
  "attempt": 1,
  "commit": "abc1234…",
  "conclusion": "failure",
  "retrieval": { "status": "complete", "retrieved_jobs": 3, "total_jobs": 3 },
  "jobs": [
    {
      "name": "test-windows",
      "conclusion": "failure",
      "log_status": "complete",
      "log_file": "jobs/test-windows.log"
    }
  ]
}
```

Export rules:

- Files under `jobs/` are the authoritative evidence and are never rewritten. They are
  written from a stream, so exporting a large run does not buffer logs in memory.
- With a profile other than `full`, `metadata.json` and `summary.md` also carry the
  retained result blocks and the filtering accounting. Both are additive fields
  (`"profile"`, `"diagnostics"`, `"filtering"`), so `schema_version` stays `1` and an
  existing consumer keeps working; the job logs themselves are never filtered.
- `summary.md`, `metadata.json` and `full.log` are derived and say so; `full.log` is
  streamed from the exported job files rather than built in memory.
- Job names are slugified to safe file names; suffix collisions are resolved by probing
  the used-name set, so two jobs can never share a file.
- `metadata.json` never references a log file that was not written: if a log cannot be
  read while exporting, its `log_file` and finding sources are removed and the job is
  reported as unavailable.
- The whole directory is assembled in a sibling temporary directory, `metadata.json` is
  written last, and the result is moved into place with a single rename, so an
  interrupted export never looks complete. Abandoned staging directories older than
  24 hours are swept on the next export.
- An existing target is refused unless `--force` is given. Replacement renames the old
  report aside first, then moves the new one in, and always refuses targets that are the
  working directory, its ancestors, a filesystem root, or a protected path such as the
  cache directory.
- `rnv export --job <name> -o path.log` writes a single raw log; without the `.log`
  suffix it writes a directory. Missing parent directories are created.
- Exported files are created `0600` and directories `0700`.

---

## Inspection

- Failed jobs and steps are always identified from run metadata.
- Findings are heuristics (GitHub annotations, compiler/test/make/npm/panic patterns,
  non-zero exits, timeouts). They are labeled *heuristic, not exhaustive*, carry a line
  number, and reference their source log file. They are a convenience, never a diagnosis.
- `rnv job <name>` prints metadata, steps, findings and a labeled log tail.

---

## Cache

Default location: the OS user cache directory (`%LocalAppData%\rnv` on Windows,
`~/.cache/rnv` on Linux, `~/Library/Caches/rnv` on macOS). Override with
`RNV_CACHE_DIR` or `--cache-dir`.

```text
<cache>/v3/<owner>/<repo>/<run-id>-<attempt>/
├── run.json
├── jobs.json
└── jobs/<job-id>.log + <job-id>.json
```

Alongside the run tree sit three auxiliary entries: `v3/index.json` (a run-size snapshot
that `prune` and `info` use as an accelerator), `trash/` (run directories a prune has
detached but not yet deleted) and `tmp/` (in-flight download staging). The index is only
trusted when its path set matches the run directories actually on disk; otherwise the
cache is walked.

- Run and job metadata is cached only for completed runs, so in-progress data is never
  stale.
- Logs are cached per job and per attempt. Cache hits read only the record and check that
  the body exists, so a hit never loads the log into memory.
- `--refresh` bypasses caches and re-downloads.
- Negative results (missing/failed logs) are not cached, so they are retried next time.
- Cache files are `0600` and directories `0700`, matching the sensitivity of CI logs.
- `rnv cache info` prints location, run count, file count and size. The size includes
  `trash/` and `tmp/`, so it matches what the disk holds even after a failed deletion.
- `rnv cache prune` evicts the oldest runs to satisfy `--max-size` / `--max-age`, drops
  log bodies that have no record, and clears staging entries once they are provably
  abandoned (`trash/` after an hour, `tmp/` after a day). Without a bound it only sweeps.
- `rnv cache clear` removes only `<cache>/v3` (plus the staging directories), and refuses
  to run when the cache directory is a filesystem root or contains the working directory.
- Path components are case-folded, keep Unicode letters and digits, and gain a short
  digest suffix whenever the transform is lossy or the name would exceed the component
  limit, so a user-supplied `--repo Owner/Repo` finds the entries written under the API's
  canonical casing and no two distinct names can share a directory. Windows device names
  (`NUL`, `CON`, `COM1`, …) are prefixed rather than used. Bumping the layout version
  invalidates entries written by an older layout.

---

## Known limitations

- Content hashes are not stored yet, so refresh cannot skip unchanged downloads and
  integrity cannot be verified offline.
- Export log reads and writes overlap with bounded concurrency; `full.log` assembly is
  serial by construction because it concatenates in report order.
- Directory replacement is atomic at the rename boundary but not crash-atomic: a power
  loss can leave a staging directory (swept later) and, on Windows, a brief window where
  the target is absent. Directory fsync is best effort and unsupported on Windows.
- `--grep`, findings extraction and `job`'s log tail stream: they read the selected log
  incrementally and hold only the context window, so their memory does not grow with log
  size. A single line longer than 1 MiB is matched on its prefix and reported; patterns
  match within one line, which is also how matches are reported (`job:line:`).

---

## Performance

The hot paths are streaming scans, and they are built to stay that way:

- **Findings extraction** runs on every retrieved log. Lines are scanned as bytes
  (no per-line string allocation) and passed through an Aho–Corasick prefilter
  built from the pattern set: a line that cannot match any pattern costs one
  allocation-free pass with no regular expression evaluation. On a synthetic
  16 MiB CI log this is ~400 MB/s at ~230 allocations per scan, against ~5 MB/s
  and ~324,000 allocations for a naive per-pattern scan. The prefilter's needle
  set is verified to be a superset of what every pattern needs
  (`TestGateNeverSuppressesAMatch`, `TestGateNeverSuppressesAnyMatch`), so it
  changes throughput only, never findings.
- **`--grep` / `--limit`** scan bytes as well and convert a line to a string only
  when that line can still reach the output; `--limit` on a clean log allocates
  only for the lines it prints.
- **`job`'s log tail** reads backward from the end in bounded chunks, so its cost
  scales with the tail, not the log.
- **Log retrieval** opens the downloaded payload once for the common plain-log
  case: the ZIP decision is made from the bytes the download already streamed
  rather than by re-opening and re-reading the temporary file.
- **Metadata listing** (runs and jobs) returns in page order whether pages are
  walked serially or fetched concurrently.
- **`--grep` pattern shapes** are recognized rather than guessed at: a pattern that is
  nothing but a top-level alternation of plain literals (`error|fail|panic|timeout`) is
  matched by vectorized byte search instead of the engine, and a pattern with a literal
  prefix gets a byte-search fast reject before the engine runs. Both are derived
  structurally from the parsed regexp (`regexp/syntax`), so anything with a group, anchor,
  class, quantifier or case-fold flag stays with the engine. Tests cross-check both paths
  against `regexp` line by line, so they change throughput only.
- **A plain literal with no `--context`** takes a block scanner: the log is searched with
  `bytes.Index` and only the lines that contain the literal are materialized. A line that
  does not contain it is never converted, never matched, and never allocated for — the
  per-line scanner is bypassed entirely. Tests drive both implementations over the same
  content (including literals straddling block boundaries and lines longer than the scan
  limit) and require identical matches and stats.
- **Error extraction reads a large log once**: pieces are found with probe reads and each
  piece counts its own lines, so the merge renumbers findings instead of paying for a
  counting pass over the whole file first.
- **Chunked scans are self-indexing**: when an un-indexed cached log has to be counted, the
  sparse line index that pass establishes is fingerprinted and recorded in the cache, so
  the next scan of that log resolves boundaries with a few probe reads instead of another
  full pass. A fingerprint over the size, the head and tail bytes and every entry is
  verified before any entry is trusted; a mismatch falls back to a counting split.
- **`logs --grep` overlaps downloads and scans**: each job's log is scanned as it lands
  while the remaining logs keep downloading, and results are still printed in job order,
  so wall-clock is about `max(download, scan)` instead of their sum.
- **`--context` is bounded in bytes, not only in lines**: a large window scales the
  per-line limit down so the context ring stays inside a fixed budget, and lines longer
  than that limit are evaluated on their prefix and reported like any other truncated line.
- **Log-sized copies** share one pooled 256 KiB buffer instead of allocating per job or
  per archive entry, and `metadata.json` is streamed through the JSON encoder into its
  staging file rather than marshaled whole.
- **`cache info` / `cache prune`** answer from the run snapshot when it matches the run
  directories on disk, falling back to a walk otherwise.
- **Profile rendering reads each log once**: findings and retained result blocks are
  produced by one fused pass (`inspection.Analyze`) instead of one pass per consumer, so
  a `--profile results` report reads, gates and classifies a job log exactly once. A
  parity test pins the fused output byte-for-byte against the separate scans.
- **Trajectory classification is allocation-free and mostly regexp-free**: the leading
  verb of a line is a map lookup over a stack buffer (no allocation), and the remaining
  progress-shape rules are dispatched by the trimmed line's first byte, so an ordinary
  log line runs no regular expression at all (`BenchmarkIsProgress`: 0 allocs/op; the
  first-byte sets are derived structurally from each pattern by a test).
- `go test ./internal/inspection -bench .` exercises these paths.

---

## Exit codes

| Code | Meaning |
|---|---|
| 0 | operation completed successfully |
| 1 | general operational failure |
| 2 | invalid arguments or configuration |
| 3 | authentication or authorization failure |
| 4 | run or logs unavailable |
| 5 | network or API failure (including rate limits) |
| 6 | incomplete retrieval |
| 130 | interrupted by SIGINT (Ctrl-C), following the Unix 128+signal convention |

A successfully retrieved failed CI run exits `0`. Use `--check` to exit `1` when the CI
conclusion is unsuccessful. Retrieval incompleteness (6) is reported ahead of `--check`.

- `rnv update` self-installs from the public Go module proxy via `go install`,
  so it is only trustworthy when the proxy is reachable and the module is
  published; `--check` lets an agent verify an available version before
  installing it.

---

## Security

- CI logs are untrusted data: `rnv` displays and stores them, and never executes
  downloaded scripts or binaries.
- Nothing is uploaded anywhere.
- Archive entries are validated against absolute paths, drive letters, `..` traversal,
  symlinks, entry counts and size caps.
- Tokens are not printed and not included in reports; diagnostics avoid leaking private
  repository details beyond the repository you asked about.
- Exported logs may contain secrets echoed by CI. Treat report directories as sensitive.
- `rnv update` replaces the binary from the public module proxy; it inherits `go install`
  trust (proxy + module signing is out of scope). Verify the version with `rnv update
  --check` or a specific `--target` before installing.

---

## Architecture

| Package | Responsibility |
|---|---|
| `cmd/rnv` | entry point, signal handling |
| `internal/cli` | argument parsing, command dispatch, exit codes |
| `internal/github` | REST client, credentials, pagination, retries, log download |
| `internal/lifecycle` | run, job and step states and conclusions (the execution state machine) |
| `internal/discovery` | remote parsing, git context, run and job selection |
| `internal/retrieval` | log acquisition, ZIP handling, completeness tracking |
| `internal/archive` | defensive ZIP reading |
| `internal/inspection` | grep/context filtering, heuristic error extraction |
| `internal/report` | terminal, JSON, Markdown and LLM output, export |
| `internal/update` | self-update: version resolution via the module proxy, in-place `go install` |
| `internal/cache` | deterministic local cache |
| `internal/fsutil` | atomic writes, directory statistics |

---

## State machines

Runventory models several concepts as explicit state machines. Centralising the
vocabulary means a new value from GitHub's API is handled in one place rather
than in the dozen sites that previously compared raw strings.

### Execution lifecycle (`internal/lifecycle`)

GitHub Actions models execution as two independent axes:

| Axis | Type | Values |
|---|---|---|
| Phase | `lifecycle.Status` | `queued`, `in_progress`, `completed`, `waiting`, `pending`, `requested` |
| Outcome | `lifecycle.Conclusion` | `success`, `failure`, `timed_out`, `cancelled`, `skipped`, `neutral`, `action_required`, `startup_failure` |

A run, job or step always has a Status. A Conclusion is set only once Status
reaches `completed`. The lifecycle package provides:

- `Status.Complete()`, `Running()`, `Pending()` — phase queries
- `Conclusion.Failed()`, `Succeeded()`, `Done()` — outcome queries
- `ConclusionLabel(conclusion, status)` — the single entry point for badge text (`PASS`, `FAIL`, `SKIP`, `CANCEL`, `RUN`, `QUEUE`, …)
- `Color(conclusion, status)` — centralised ANSI palette

Every other package derives labels, colors, exit codes and selection policies
from these primitives instead of comparing raw strings.

### Retrieval state (`internal/retrieval`)

Retrieval outcomes are independent of CI outcomes: a failed CI run with
complete logs is a complete retrieval. Per-job states:

| State | Meaning |
|---|---|
| `Complete` | the full available log was retrieved |
| `Partial` | retrieval succeeded but content may be incomplete |
| `Missing` | the server has no log for the job |
| `Failed` | retrieval was attempted and failed |

The aggregate status is derived by `retrieval.OverallState` — a single source
of truth shared by `Result.summarize` and the report builder.

### Self-update state (`internal/update`)

`update.StateKind` names every user-visible outcome of `rnv update`, so the CLI
switches on one field instead of decoding booleans:

| Kind | Meaning | Payload |
|---|---|---|
| `StateUnknown` | nothing was resolved (the operation failed first) | — |
| `StateCheckedUpToDate` | the target is not newer than the running version | `Err` carries the reason |
| `StateUpdateAvailable` | a newer version exists (`--check`) | `Target` |
| `StateInstalled` | the binary was replaced | `Target`, `InstallCmd` |
| `StateNotNewer` | apply found nothing newer; nothing installed | `Target` |
| `StateDryRun` | the install command was reported, not run | `InstallCmd` |

Operational failures are error returns, not states, and a failure to resolve the
version is what maps to exit code 5 (network); a failed install keeps exit 1.

### Explicit transition tables (`internal/fsm`)

Several behaviours are transition tables rather than control flow. `internal/fsm`
is a small generic machine: named states, an event-keyed edge table, a trace hook
and validation that no declared state is unreachable.

- **Log classifier** (`internal/inspection/profile.go`). States `outside`, `line`,
  `diagnostic`, `section`; events `open-line`, `open-diagnostic`, `open-section`,
  `extend`, `end`, `drop`, `close`. The table is the specification: a diagnostic
  or a section absorbs continuation lines, a blank line ends a block but extends a
  section, opening a new block never discards the old one, and an impossible move
  is a returned error instead of a misclassified log. `ProfileStats.Transitions`
  counts the events so a scan's behaviour is observable, and `--verbose` can print
  them.
- **Wait subscription** (`internal/cli/wait.go`). States `resolving`,
  `awaiting-run`, `awaiting-completion`, `reporting`, `done`; events `no-run`,
  `run-running`, `run-complete`, `still-running`, `completed`, `reported`. A
  subscription may only report a terminal run, which is an edge in the table
  rather than an ordering assumption in a loop. `rnv wait --verbose` traces every
  transition (`wait: resolving --no-run--> awaiting-run`).

Both tables are validated for reachability at start and have a test that walks
every legal edge plus the illegal ones.

### CLI types (`internal/cli`)

Commands, formats and findings scope are named types rather than raw strings:

| Type | Values |
|---|---|
| `Command` | `show`, `jobs`, `job`, `logs`, `export`, `wait` (`follow`, `subscribe`), `doctor`, `completion`, `cache`, `help`, `update` |
| `Format` | `text`, `json`, `llm` |
| `FindingsScope` | `failed`, `all` |

### Authentication (`internal/github`)

`AuthSource` records where the token came from: `flag`, `GH_TOKEN`,
`GITHUB_TOKEN`, `gh auth token`, or `none`. The resolution order is encoded in
the constants rather than in a comment.

---

## Testing

```bash
go test ./...
go vet ./...
```

Coverage includes remote parsing, run selection (including ambiguity and no-substitution),
job selection, JSON schema shape, log filtering, error extraction, archive traversal,
symlink rejection and cap enforcement against forged archive sizes, cache invalidation,
ZIP log downloads behind redirects, rate limits, missing logs, partial retrieval,
cancellation and CLI exit codes. Integration tests use `httptest` servers and never touch
real GitHub.

Property-style tests guard the parts where an optimization could silently change
behaviour: the findings prefilter is checked against every pattern's witness and against
generated content (the gated scan must equal an ungated reference scan), the streaming
filter is compared to the in-memory filter across context and cap extremes, and
pagination tests assert page order under concurrent page fetches. `go test -race ./...`
is expected to pass.

---

## Non-goals

Workflow creation/modification/reruns/cancellation, CI configuration editing, automatic
code fixing, remote AI diagnosis, a full GitHub CLI replacement, and multi-provider
support in this release. GitLab CI, Azure Pipelines, Jenkins, live log following, a TUI,
and MCP integration are future work and deliberately not started.
