package cli

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/0xA672/rnv/internal/inspection"
)

// Version is the tool version reported by --version.
const Version = "0.3.1"

// Command identifies a CLI subcommand. Making this a named type means the
// valid set is discoverable from the type rather than from reading the
// parser, and a new command is added by extending the constants rather than
// by hunting for string comparisons in the dispatch.
type Command string

const (
	CommandShow   Command = "show"
	CommandJobs   Command = "jobs"
	CommandJob    Command = "job"
	CommandLogs   Command = "logs"
	CommandExport Command = "export"
	CommandCache  Command = "cache"
	CommandHelp   Command = "help"
	CommandUpdate Command = "update"
	// CommandWait subscribes to a run: it waits for a run to appear, then for it
	// to finish, then reports. In CLI terms a subscription is polling with good
	// manners; there is no webhook receiver.
	CommandWait Command = "wait"
	// CommandDoctor diagnoses the environment rnv depends on.
	CommandDoctor Command = "doctor"
	// CommandCompletion prints a shell completion script.
	CommandCompletion Command = "completion"
)

// commandAliases maps accepted command words to the command they mean, so a
// script written against one spelling keeps working when the canonical name
// changes.
var commandAliases = map[string]Command{
	"follow":    CommandWait,
	"subscribe": CommandWait,
}

// Format is the output format for reports and summaries.
type Format string

const (
	FormatText Format = "text"
	FormatJSON Format = "json"
	FormatLLM  Format = "llm"
)

// FindingsScope controls which logs are scanned for heuristic error lines.
type FindingsScope string

const (
	// FindingsFailedOnly scans only failed jobs' logs (the default).
	FindingsFailedOnly FindingsScope = "failed"
	// FindingsAllJobs scans every retrieved log regardless of conclusion.
	FindingsAllJobs FindingsScope = "all"
)

// Options is the parsed command line.
type Options struct {
	Command    Command
	Positional []string

	RunID   int64
	Attempt int

	Repo     string
	Branch   string
	Commit   string
	Workflow string
	Event    string

	Failed bool
	Job    string

	Grep   string
	GrepRe *regexp.Regexp
	// GrepLiteral is set when --grep has no metacharacters, so scanning can use
	// a byte search instead of the regexp engine.
	GrepLiteral  []byte
	ContextLines int
	Limit        int

	Stdout bool
	NoLogs bool

	Format Format
	Out    string
	Force  bool

	Refresh bool
	Check   bool
	NoColor bool
	Plain   bool
	Verbose bool
	// Quiet suppresses non-error stderr notes (wait heartbeats, cache-age
	// notices). Errors and hints still print: quiet is about chatter, not about
	// failing silently.
	Quiet    bool
	Help     bool
	ShowVer  bool
	Timeout  time.Duration
	CacheDir string
	Token    string
	BaseURL  string

	Concurrency int
	MaxLogBytes int64
	// MaxSize and MaxAge bound `cache prune`; zero disables that bound.
	MaxSize int64
	MaxAge  time.Duration
	// Findings selects which logs are scanned for heuristic findings:
	// FindingsFailedOnly (the default) or FindingsAllJobs.
	Findings FindingsScope

	// Profile selects the rendered view of the logs: results (the outcome
	// stream), bench (benchmark numbers plus failures), progress (results plus
	// trajectory) or full (every line, the compatibility default). Keep and
	// Drop are the user's own special-needs rules; a line matching Keep is never
	// dropped.
	Profile   inspection.Profile
	KeepRules []*regexp.Regexp
	DropRules []*regexp.Regexp
	// MaxOutputBytes caps a rendered report so it fits a context window;
	// truncation is always announced on stderr. Zero means no cap.
	MaxOutputBytes int64
	// PollInterval is how often `wait` re-checks the API.
	PollInterval time.Duration
	// Shell is the target shell for `completion` (bash, zsh, fish, powershell).
	Shell string

	// Update flags. Target is the explicit version for `update --target`;
	// when empty, `update` resolves the latest published version. Latest is
	// the `--latest` shortcut that is equivalent to a bare `update`.
	Target string
	Latest bool

	// seen records the flags given explicitly, so per-command validation can
	// tell "not specified" from "specified with a zero value".
	seen map[string]bool
}

// --findings values: which retrieved logs are scanned for error lines.
// These aliases keep existing call sites compiling while the typed constants
// above are the canonical names.
const (
	FindingsFailed = string(FindingsFailedOnly)
	FindingsAll    = string(FindingsAllJobs)
)

var boolFlags = map[string]bool{
	"failed":   true,
	"refresh":  true,
	"force":    true,
	"stdout":   true,
	"no-color": true,
	"plain":    true,
	"no-logs":  true,
	"check":    true,
	"verbose":  true,
	"quiet":    true,
	"help":     true,
	"version":  true,
	"latest":   true,
}

var valueFlags = map[string]bool{
	"repo":             true,
	"branch":           true,
	"commit":           true,
	"workflow":         true,
	"event":            true,
	"job":              true,
	"grep":             true,
	"context":          true,
	"limit":            true,
	"attempt":          true,
	"format":           true,
	"out":              true,
	"target":           true,
	"output":           true,
	"timeout":          true,
	"cache-dir":        true,
	"token":            true,
	"base-url":         true,
	"concurrency":      true,
	"max-log-bytes":    true,
	"findings":         true,
	"max-size":         true,
	"max-age":          true,
	"profile":          true,
	"keep":             true,
	"drop":             true,
	"poll-interval":    true,
	"max-output-bytes": true,
}

var commands = map[string]bool{
	"show":       true,
	"jobs":       true,
	"job":        true,
	"logs":       true,
	"export":     true,
	"cache":      true,
	"help":       true,
	"update":     true,
	"wait":       true,
	"follow":     true,
	"subscribe":  true,
	"doctor":     true,
	"completion": true,
}

// ParseArgs parses command-line arguments. Flags and positionals may be
// interleaved; "--" ends flag parsing.
func ParseArgs(args []string) (Options, error) {
	opt := Options{
		Timeout:     120 * time.Second,
		Concurrency: 4,
		MaxLogBytes: 256 << 20,
		Findings:    FindingsFailedOnly,
		// GitHub-friendly: one status request every 15 seconds is well inside
		// the authenticated rate limit even for a long run.
		PollInterval: 15 * time.Second,
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			opt.Positional = append(opt.Positional, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "--") {
			name := strings.TrimPrefix(a, "--")
			val := ""
			hasVal := false
			if eq := strings.IndexByte(name, '='); eq >= 0 {
				name, val, hasVal = name[:eq], name[eq+1:], true
			}
			switch {
			case boolFlags[name]:
				b := true
				if hasVal {
					parsed, err := strconv.ParseBool(val)
					if err != nil {
						return opt, fmt.Errorf("flag --%s expects true or false, got %q", name, val)
					}
					b = parsed
				}
				if err := setBool(&opt, name, b); err != nil {
					return opt, err
				}
				opt.mark(name)
			case valueFlags[name]:
				if !hasVal {
					if i+1 >= len(args) {
						return opt, fmt.Errorf("flag --%s needs a value", name)
					}
					i++
					val = args[i]
				}
				if val == "" {
					// Both `--flag=` and `--flag ""` must be rejected. An empty
					// value either clears a setting whose default then silently
					// applies (`--out`), or (for --grep) selects raw-log output
					// instead of a search, which is a mode change rather than a
					// pattern that matches every line.
					return opt, fmt.Errorf("flag --%s needs a non-empty value", name)
				}
				if err := setValue(&opt, name, val); err != nil {
					return opt, err
				}
				opt.mark(name)
			default:
				return opt, fmt.Errorf("unknown flag --%s", name)
			}
			continue
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			switch {
			case a == "-h":
				opt.Help = true
			case a == "-o":
				if i+1 >= len(args) {
					return opt, fmt.Errorf("flag -o needs a value")
				}
				i++
				opt.Out = args[i]
				opt.mark("out")
			case strings.HasPrefix(a, "-o="):
				val := strings.TrimPrefix(a, "-o=")
				if val == "" {
					return opt, fmt.Errorf("flag -o needs a value")
				}
				opt.Out = val
				opt.mark("out")
			case strings.HasPrefix(a, "-o") && len(a) > 2:
				// Attached form, symmetric with --out=PATH: -olog.txt.
				opt.Out = a[2:]
				opt.mark("out")
			default:
				return opt, fmt.Errorf("unknown flag %s", a)
			}
			continue
		}
		if commands[a] && opt.Command == "" {
			opt.Command = Command(a)
			continue
		}
		opt.Positional = append(opt.Positional, a)
	}
	if err := opt.normalize(); err != nil {
		return opt, err
	}
	return opt, nil
}

// mark records that a flag was given explicitly.
func (o *Options) mark(name string) {
	if name == "output" {
		name = "out" // alias for --out
	}
	if o.seen == nil {
		o.seen = map[string]bool{}
	}
	o.seen[name] = true
}

// maxContextLines bounds --context. The streaming filter keeps that many lines
// before each match, so an unbounded value is a memory request, not a display
// preference; no real log inspection needs more than this.
const maxContextLines = 1000

// commandOnlyFlags maps each command-specific flag to the commands that honour
// it; every other flag is global. Silently ignoring a flag the command cannot
// use turns a misused invocation into a successful exit, which is exactly what
// script authors cannot afford.
var commandOnlyFlags = []struct {
	name    string
	applies []Command
}{
	{"job", []Command{CommandLogs, CommandExport, CommandJob, CommandWait}},
	{"grep", []Command{CommandLogs}},
	{"context", []Command{CommandLogs}},
	{"latest", []Command{CommandUpdate}},
	{"limit", []Command{CommandLogs}},
	{"stdout", []Command{CommandLogs}},
	{"out", []Command{CommandExport}},
	{"force", []Command{CommandExport}},
	{"no-logs", []Command{CommandShow}},
	{"findings", []Command{CommandShow, CommandJob, CommandExport, CommandWait}},
	{"max-size", []Command{CommandCache}},
	{"max-age", []Command{CommandCache}},
	{"target", []Command{CommandUpdate}},
	// The profile selects a rendered view of the logs, so it only applies where
	// logs are rendered. `jobs` and `cache` answer questions about metadata and
	// would silently ignore it.
	{"profile", []Command{CommandShow, CommandJob, CommandLogs, CommandExport, CommandWait}},
	{"keep", []Command{CommandShow, CommandJob, CommandLogs, CommandExport, CommandWait}},
	{"drop", []Command{CommandShow, CommandJob, CommandLogs, CommandExport, CommandWait}},
	{"max-output-bytes", []Command{CommandShow, CommandJob, CommandExport, CommandWait}},
	{"poll-interval", []Command{CommandWait}},
	{"quiet", []Command{CommandWait, CommandShow, CommandExport}},
}

// validateFlags rejects command-specific flags given to a command that cannot
// act on them.
func (o *Options) validateFlags() error {
	for _, f := range commandOnlyFlags {
		if !o.seen[f.name] {
			continue
		}
		applies := false
		labels := make([]string, 0, len(f.applies))
		for _, cmd := range f.applies {
			labels = append(labels, string(cmd))
			if cmd == o.Command {
				applies = true
			}
		}
		if !applies {
			return fmt.Errorf("--%s does not apply to %q; it applies to: %s",
				f.name, o.Command, strings.Join(labels, ", "))
		}
	}
	return nil
}

// flagSeen reports whether a flag was given explicitly, which is how a command
// distinguishes "not specified" from "specified with the default value" (the
// `wait` deadline depends on exactly that).
func (o Options) flagSeen(name string) bool { return o.seen[name] }

func setBool(opt *Options, name string, v bool) error {
	switch name {
	case "failed":
		opt.Failed = v
	case "refresh":
		opt.Refresh = v
	case "force":
		opt.Force = v
	case "stdout":
		opt.Stdout = v
	case "no-color":
		opt.NoColor = v
	case "plain":
		opt.Plain = v
	case "no-logs":
		opt.NoLogs = v
	case "check":
		opt.Check = v
	case "verbose":
		opt.Verbose = v
	case "quiet":
		opt.Quiet = v
	case "help":
		opt.Help = v
	case "version":
		opt.ShowVer = v
	case "latest":
		opt.Latest = v
	default:
		return fmt.Errorf("unknown flag --%s", name)
	}
	return nil
}

func setValue(opt *Options, name, val string) error {
	switch name {
	case "repo":
		opt.Repo = val
	case "branch":
		opt.Branch = val
	case "commit":
		opt.Commit = val
	case "workflow":
		opt.Workflow = val
	case "event":
		opt.Event = val
	case "job":
		opt.Job = val
	case "grep":
		opt.Grep = val
	case "context":
		n, err := strconv.Atoi(val)
		if err != nil || n < 0 {
			return fmt.Errorf("--context expects a non-negative integer, got %q", val)
		}
		if n > maxContextLines {
			return fmt.Errorf("--context is limited to %d lines, got %d", maxContextLines, n)
		}
		opt.ContextLines = n
	case "limit":
		n, err := strconv.Atoi(val)
		if err != nil || n < 0 {
			return fmt.Errorf("--limit expects a non-negative integer, got %q", val)
		}
		opt.Limit = n
	case "attempt":
		n, err := strconv.Atoi(val)
		if err != nil || n < 1 {
			return fmt.Errorf("--attempt expects a positive integer, got %q", val)
		}
		opt.Attempt = n
	case "format":
		opt.Format = Format(strings.ToLower(val))
	case "out", "output":
		opt.Out = val
	case "target":
		// A target is a version identifier; accept it as given and let the
		// update checker validate it against the proxy. Empty is caught by the
		// flag-value guard, not here.
		opt.Target = val
	case "findings":
		v := strings.ToLower(val)
		if v != string(FindingsAllJobs) && v != string(FindingsFailedOnly) {
			return fmt.Errorf("--findings expects %q or %q, got %q", FindingsFailedOnly, FindingsAllJobs, val)
		}
		opt.Findings = FindingsScope(v)
	case "max-size":
		n, err := parseByteSize(val)
		if err != nil {
			return fmt.Errorf("--max-size: %w", err)
		}
		opt.MaxSize = n
	case "max-age":
		d, err := time.ParseDuration(val)
		if err != nil || d <= 0 {
			return fmt.Errorf("--max-age expects a duration such as 24h, got %q", val)
		}
		opt.MaxAge = d
	case "timeout":
		d, err := parseDuration(val)
		if err != nil {
			return err
		}
		opt.Timeout = d
	case "cache-dir":
		opt.CacheDir = val
	case "token":
		opt.Token = val
	case "base-url":
		opt.BaseURL = strings.TrimRight(val, "/")
	case "concurrency":
		n, err := strconv.Atoi(val)
		if err != nil || n < 1 || n > 8 {
			return fmt.Errorf("--concurrency expects an integer from 1 to 8, got %q", val)
		}
		opt.Concurrency = n
	case "max-log-bytes":
		n, err := strconv.ParseInt(val, 10, 64)
		if err != nil || n <= 0 {
			return fmt.Errorf("--max-log-bytes expects a positive integer, got %q", val)
		}
		opt.MaxLogBytes = n
	case "profile":
		p, err := inspection.ParseProfile(val)
		if err != nil {
			return err
		}
		opt.Profile = p
	case "keep":
		re, err := compileRule("keep", val)
		if err != nil {
			return err
		}
		opt.KeepRules = append(opt.KeepRules, re)
	case "drop":
		re, err := compileRule("drop", val)
		if err != nil {
			return err
		}
		opt.DropRules = append(opt.DropRules, re)
	case "poll-interval":
		d, err := parseDuration(val)
		if err != nil {
			return err
		}
		if d < time.Millisecond {
			return fmt.Errorf("--poll-interval expects at least 1ms, got %q", val)
		}
		opt.PollInterval = d
	case "max-output-bytes":
		n, err := parseByteSize(val)
		if err != nil {
			return fmt.Errorf("--max-output-bytes: %w", err)
		}
		opt.MaxOutputBytes = n
	default:
		return fmt.Errorf("unknown flag --%s", name)
	}
	return nil
}

// isValidVersionArg reports whether s looks like a Go module version: an
// optional "v" prefix followed by digits and dots (e.g. "v0.1.0", "0.3.0",
// "v1.2.3-rc.1"). It is deliberately permissive: the proxy is the authority
// on what a valid version is, and a wrong version fails cleanly there.
func isValidVersionArg(s string) bool {
	if s == "" {
		return false
	}
	rest := s
	if strings.HasPrefix(rest, "v") {
		rest = rest[1:]
	}
	if rest == "" {
		return false
	}
	// The core must begin with a digit; the remainder may carry semver
	// pre-release/build suffixes.
	if rest[0] < '0' || rest[0] > '9' {
		return false
	}
	for i := 0; i < len(rest); i++ {
		r := rest[i]
		switch {
		case r == '.' || r == '-' || r == '+':
		case r >= '0' && r <= '9':
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		default:
			return false
		}
	}
	return true
}

func parseDuration(v string) (time.Duration, error) {
	if secs, err := strconv.Atoi(v); err == nil {
		if secs <= 0 {
			return 0, fmt.Errorf("--timeout expects a positive duration, got %q", v)
		}
		return time.Duration(secs) * time.Second, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("--timeout expects a duration such as 90s or 5m, got %q", v)
	}
	return d, nil
}

// sizeUnits maps a --max-size suffix to its multiplier. Every suffix is a
// power of 1024: the tool reports sizes with humanBytes (KiB/MiB/GiB), so the
// input side uses the same scale instead of mixing decimal and binary units.
var sizeUnits = map[string]int64{
	"":    1,
	"b":   1,
	"k":   1 << 10,
	"ki":  1 << 10,
	"kb":  1 << 10,
	"kib": 1 << 10,
	"m":   1 << 20,
	"mi":  1 << 20,
	"mb":  1 << 20,
	"mib": 1 << 20,
	"g":   1 << 30,
	"gi":  1 << 30,
	"gb":  1 << 30,
	"gib": 1 << 30,
	"t":   1 << 40,
	"ti":  1 << 40,
	"tb":  1 << 40,
	"tib": 1 << 40,
}

// parseByteSize parses a byte count with an optional unit: "1000000000",
// "512MiB", "1.5GiB", "10M". The unit is binary throughout, and a bare number
// is bytes.
func parseByteSize(v string) (int64, error) {
	s := strings.TrimSpace(v)
	if s == "" {
		return 0, fmt.Errorf("invalid size %q: use bytes or a unit like 10MiB", v)
	}
	i := 0
	for i < len(s) && (s[i] >= '0' && s[i] <= '9' || s[i] == '.') {
		i++
	}
	num, unit := s[:i], strings.ToLower(strings.TrimSpace(s[i:]))
	mult, ok := sizeUnits[unit]
	if num == "" || !ok {
		return 0, fmt.Errorf("invalid size %q: use bytes or a unit like 10MiB", v)
	}
	// ParseFloat accepts "1.5" and "1e9" alike; a bare power-of-ten literal with
	// no unit is still exact in float64 for every realistic cache size.
	n, err := strconv.ParseFloat(num, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid size %q: use bytes or a unit like 10MiB", v)
	}
	bytes := n * float64(mult)
	if bytes > float64(math.MaxInt64) {
		return 0, fmt.Errorf("size %q is too large", v)
	}
	return int64(bytes), nil
}

// compileRule validates one --keep/--drop pattern. The value is a RE2 pattern,
// the same dialect as --grep, so a user has one syntax to learn.
func compileRule(flag, val string) (*regexp.Regexp, error) {
	re, err := regexp.Compile(val)
	if err != nil {
		return nil, fmt.Errorf("invalid --%s pattern: %w", flag, err)
	}
	return re, nil
}

func (o *Options) normalize() error {
	if o.Command == "" {
		o.Command = CommandShow
	}
	if alias, ok := commandAliases[string(o.Command)]; ok {
		o.Command = alias
	}
	if !commands[string(o.Command)] {
		return fmt.Errorf("unknown command %q", o.Command)
	}
	if o.Format == "" {
		o.Format = FormatText
	}
	switch o.Format {
	case FormatText, FormatJSON, FormatLLM:
	default:
		return fmt.Errorf("--format must be text, json or llm, got %q", o.Format)
	}

	// The compatibility default is `full` everywhere, so nothing that existed
	// before profiles existed changes shape. `wait` defaults to `results`: its
	// whole point is handing an agent the outcome, not the trajectory.
	if o.Profile == "" {
		if o.Command == CommandWait {
			o.Profile = inspection.ProfileResults
		} else {
			o.Profile = inspection.ProfileFull
		}
	}
	// Asking for a --keep/--drop rule is asking for a filter, so it selects the
	// results profile rather than being silently inert under `full`.
	if !o.seen["profile"] && (len(o.KeepRules) > 0 || len(o.DropRules) > 0) {
		o.Profile = inspection.ProfileResults
	}

	pos := o.Positional
	switch o.Command {
	case CommandShow, CommandWait:
		if len(pos) > 0 {
			if o.RunID != 0 {
				return fmt.Errorf("run ID given twice")
			}
			id, err := strconv.ParseInt(pos[0], 10, 64)
			if err != nil || id <= 0 {
				// A non-numeric first argument is almost always the user typing a
				// command word (e.g. `rnv help` or `rnv h`) without a run ID, or an
				// unknown subcommand. Point at --help instead of a raw parse error.
				return fmt.Errorf("invalid run ID %q (expected a positive number); run `rnv --help` for usage", pos[0])
			}
			o.RunID = id
			pos = pos[1:]
		}
		if len(pos) > 0 {
			return fmt.Errorf("unexpected argument %q", pos[0])
		}
	case CommandJob:
		if len(pos) > 0 {
			if o.Job != "" {
				return fmt.Errorf("job given twice")
			}
			o.Job = pos[0]
			pos = pos[1:]
		}
		if o.Job == "" {
			return fmt.Errorf("job requires a name or ID: rnv job test-windows")
		}
		if len(pos) > 0 {
			return fmt.Errorf("unexpected argument %q", pos[0])
		}
	case CommandJobs, CommandLogs, CommandExport:
		if len(pos) > 0 {
			return fmt.Errorf("unexpected argument %q", pos[0])
		}
	case CommandHelp:
		// `rnv help` (optionally `rnv help <cmd>`) prints usage; a trailing
		// command word is accepted but not validated, mirroring `git help`.
	case CommandDoctor:
		if len(pos) > 0 {
			return fmt.Errorf("unexpected argument %q", pos[0])
		}
		if o.Format == FormatLLM {
			return fmt.Errorf("--format llm is not supported for doctor; use text or json")
		}
	case CommandCompletion:
		if len(pos) > 1 {
			return fmt.Errorf("completion takes at most one shell (bash, zsh, fish or powershell)")
		}
		if len(pos) == 1 {
			o.Shell = strings.ToLower(pos[0])
		}
	case CommandUpdate:
		// `rnv update [version]` — an explicit positional version is equivalent
		// to `--target <version>`. At most one positional is accepted.
		if len(pos) > 1 {
			return fmt.Errorf("update takes at most one version argument")
		}
		if len(pos) == 1 {
			if o.Target != "" {
				return fmt.Errorf("version given twice (argument and --target)")
			}
			if !isValidVersionArg(pos[0]) {
				return fmt.Errorf("invalid version %q (expected e.g. v0.1.0 or 0.2.0)", pos[0])
			}
			o.Target = pos[0]
		}
		if o.Target != "" && o.Latest {
			return fmt.Errorf("--target and --latest are mutually exclusive")
		}
		// A --target value is validated too, not just a positional version.
		if o.Target != "" && !isValidVersionArg(o.Target) {
			return fmt.Errorf("invalid version %q (expected e.g. v0.1.0 or 0.2.0)", o.Target)
		}
	case CommandCache:
		if len(pos) > 1 {
			return fmt.Errorf("cache takes at most one action (info, clear or prune)")
		}
		if len(pos) == 1 {
			switch pos[0] {
			case "info", "clear", "prune":
			default:
				return fmt.Errorf("unknown cache action %q (expected info, clear or prune)", pos[0])
			}
			o.Positional = pos
		} else {
			o.Positional = []string{"info"}
		}
		if o.Positional[0] != "prune" {
			if o.seen["max-size"] || o.seen["max-age"] {
				return fmt.Errorf("--max-size and --max-age only apply to `cache prune`")
			}
		}
		// `cache` is text-only except for the summary document: a monitor can
		// poll `cache info --format json` without scraping the text layout.
		if o.Format != FormatText {
			if o.Format != FormatJSON {
				return fmt.Errorf("--format %s is not supported for cache; use text, or json for `cache info`", o.Format)
			}
			if o.Positional[0] != "info" {
				return fmt.Errorf("--format json is supported for `cache info` only")
			}
		}
	}

	if o.Grep != "" {
		re, err := regexp.Compile(o.Grep)
		if err != nil {
			return fmt.Errorf("invalid --grep pattern: %w", err)
		}
		o.GrepRe = re
		// QuoteMeta is identity exactly when the pattern has no metacharacters,
		// so the byte search is a provable substitute for the regexp.
		if regexp.QuoteMeta(o.Grep) == o.Grep {
			o.GrepLiteral = []byte(o.Grep)
		}
	}
	if o.Command == CommandExport && o.Out == "" {
		o.Out = "ci-report"
	}
	if o.Command == CommandLogs && o.Format != FormatText {
		return fmt.Errorf("logs supports text output only")
	}
	// --grep already filters lines, so combining it with a profile would make the
	// result depend on which filter ran first. Rejected here, after the pattern is
	// compiled, so the check sees the real --grep value.
	if o.seen["profile"] && o.GrepRe != nil {
		return fmt.Errorf("--profile and --grep are mutually exclusive: --grep already filters lines")
	}
	if o.Plain {
		o.NoColor = true
	}
	if err := o.validateFlags(); err != nil {
		return err
	}
	return nil
}

// Usage returns the help text.
func Usage() string {
	return `Runventory (rnv) — retrieve, inspect and preserve CI run logs.

Usage:
  rnv [flags]                 Inspect the most relevant workflow run
  rnv <run-id>                Inspect a specific run
  rnv jobs                    List jobs of the selected run
  rnv job <name|id>           Inspect one job
  rnv logs [flags]            Print retrieved job logs
  rnv export [flags]          Write a complete report directory
  rnv wait [run-id]           Wait for a run to appear and finish, then report
                              (aliases: follow, subscribe)
  rnv doctor                  Diagnose git, token, API and cache (text or json)
  rnv completion [shell]      Print a shell completion script (bash, zsh, fish,
                              powershell)
  rnv cache [info|clear|prune]  Inspect, clear or prune the local cache
  rnv update [version]        Update rnv itself (latest published by default)
  rnv help                    Print this help text

Examples:
  rnv                                   Summarize the latest run on this branch
  rnv 12345678                          Summarize a specific run
  rnv 12345678 --format json            Machine-readable summary on stdout
  rnv jobs --failed                     List only the jobs that failed
  rnv job test-windows                  Steps, findings and log tail for one job
  rnv logs --failed --limit 200         Read failing logs, capped at 200 lines
  rnv logs --grep "error|timeout"       Search every log for either word
  rnv logs --grep "panic" --context 3   Search with three lines of context
  rnv logs --profile results            Print results only (no build progress)
  rnv job test-windows --profile results  Result blocks instead of the log tail
  rnv export -o /tmp/ci --format llm    Save a report and print it as LLM evidence
  rnv wait --check --format llm          Block until CI finishes, emit evidence,
                                        exit 1 if the run failed
  rnv doctor                            Check git, token, API and cache
  rnv completion bash                   Print bash completion (eval it)
  rnv cache prune --max-age 168h        Drop runs untouched for a week
  rnv update                              Update to the latest published version
  rnv update v0.1.0                       Update to a specific version
  rnv update --check                      Report if an update is available

Selection:
  --repo owner/name      Repository override (default: detected from git)
  --branch <name>        Restrict to a branch (default: current branch)
  --commit <rev>         Restrict to a commit (default: HEAD)
  --workflow <name|file> Restrict to a workflow
  --event <event>        Restrict to an event, e.g. push or pull_request
  --failed               Select the latest failed run / failed jobs
  --attempt <n>          Select a workflow attempt (default: latest)
  --refresh              Ignore cached metadata and logs

Profiles:
  --profile results|bench|progress|full
                         Which rendered view of the logs to produce. results
                         keeps diagnostics (errors and warnings, as whole
                         blocks), verdicts, test outcomes and benchmark numbers;
                         progress adds build progress such as "Compiling ...";
                         bench keeps benchmark numbers plus failures; full keeps
                         every line (the default, and the raw-log view).
  --keep <pattern>       Additional lines to retain (RE2); a kept line is never
                         dropped. May be repeated.
  --drop <pattern>       Lines to omit (RE2), except results a keep rule matched.
                         May be repeated. Giving a rule selects --profile results.
  --max-output-bytes <n> Cap a rendered report so it fits a context window;
                         truncation is announced on stderr. Accepts units (256KiB).

Inspection:
  --job <name|id>        Restrict to one job
  --grep <pattern>       Search log contents line by line (RE2 syntax)
  --context <n>          Lines of context around --grep matches (0-1000)
  --limit <n>            Cap printed lines, 0 meaning no cap (truncation is reported)

Wait:
  rnv wait [run-id]      Resolve the run like every other command, wait until one
                         matching run appears, then until it finishes, then print
                         the report. An already-finished run reports immediately,
                         so scripts can call it unconditionally.
  --poll-interval <dur>  How often to re-check the API (default 15s)
  --timeout <duration>   Overall deadline for the wait; without it the wait has
                         no deadline (each request is still bounded by --timeout's
                         default). Ctrl-C exits 130, a deadline exits 5.
  --check                Exit non-zero when the CI conclusion is unsuccessful

Output:
  --format text|json|llm Output format for show, jobs and export summaries:
                         text is a human summary, json is a machine document on
                         stdout, llm is the full report on stdout with the file
                         summary on stderr
  --no-color, --plain    Disable color
  --stdout               Request stdout explicitly; logs already writes there
  --no-logs              Fetch metadata only (show)
  --check                Exit non-zero when the CI conclusion is unsuccessful
  --verbose              Log retrieval, cache decisions and state-machine
                         transitions to stderr
  --quiet                Suppress non-error stderr notes (wait heartbeats,
                         cache-age and in-progress hints); errors still print

Doctor:
  rnv doctor             Probe version, git, repository, token, API and cache.
                         Each check prints OK/WARN/FAIL, a detail and a hint;
                         text and json are supported. Exits non-zero when a
                         hard requirement fails.

Completion:
  rnv completion [shell] Print a completion script derived from the live command
                         and flag tables; the shell defaults to $SHELL (or
                         powershell on Windows). Supported: bash, zsh, fish,
                         powershell.

Export:
  -o, --out <path>       Target directory (default: ci-report) or .log file
  --force                Replace an existing export target

Cache:
  rnv cache info         Summarize the cache (--format json for a document)
  rnv cache clear        Remove every cached entry
  rnv cache prune        Evict oldest runs and drop orphaned log bodies
  --max-size <size>      Reduce the cache to this size, oldest first: bytes or
                         a unit such as 512MiB or 1.5GiB
  --max-age <duration>   Remove runs not touched for this long, e.g. 168h
  --verbose              With cache info, also break the size down per
                         repository (a full walk)

Update:
  --target <version>     Install a specific version instead of the latest
  --latest               Explicit: install the latest published version

Network:
  --timeout <duration>   Overall deadline for the whole command, e.g. 90s or 10m
                         (default 120s; raise it for slow log downloads). It
                         also caps a single request, so a slow download is not
                         cut short at the transport default.
  --concurrency <n>      Parallel log downloads, 1-8 (default 4)
  --max-log-bytes <n>    Cap on one log, both downloaded and extracted
                         (default 268435456, i.e. 256 MiB)
  --findings <scope>     Which logs are scanned for error lines: failed
                         (default) or all (show, job, export)
  --base-url <url>       GitHub API base URL (default https://api.github.com)
  --token <token>        GitHub token (prefer GH_TOKEN or GITHUB_TOKEN)
  --cache-dir <path>     Cache directory override

Flags that only apply to one command are rejected elsewhere rather than ignored.

Environment:
  GH_TOKEN, GITHUB_TOKEN   GitHub token (gh auth token is used as a fallback)
  RNV_CACHE_DIR            Cache directory (default: OS user cache dir)
  NO_COLOR                 Disable color

Exit codes:
  0   success (--check: CI passed)
  1   runtime failure (--check: CI failed)
  2   usage error
  3   authentication failure
  4   unavailable: no run or job matched, ambiguous selection, no GitHub remote
  5   network, rate limit, or --timeout exceeded
  6   incomplete log retrieval
  130 interrupted (Ctrl-C)
`
}
