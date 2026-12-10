// Package update lets rnv update its own binary. It is the single place that
// knows how the binary is distributed (a public Go module) and how to replace
// a running executable on each platform.
package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// proxyRequestTimeout bounds a single module-proxy request. The caller's
// --timeout covers the whole command; this keeps one unresponsive probe from
// consuming that entire budget.
const proxyRequestTimeout = 30 * time.Second

// maxProxyBody caps how much of a proxy response is read. The @latest and .info
// documents are a few hundred bytes; anything larger is a misbehaving proxy.
const maxProxyBody = 1 << 20

// ModulePath is the public module that ships the rnv binary. `go install`
// resolves versions from it; keeping the path here means update never
// hardcodes a version or a prebuilt-asset URL that could drift from the repo.
const ModulePath = "github.com/0xA672/rnv"

// InstallPath is the module path of the executable subdirectory.
const InstallPath = ModulePath + "/cmd/rnv"

// ErrNotSelfUpgrade is returned when the running binary was not installed with
// `go install` into a module-aware location, where in-place self-upgrade is
// safe. Callers report it as guidance, not a failure.
var ErrNotSelfUpgrade = errors.New("binary was not installed via `go install`; self-upgrade is not safe")

// StateKind names the outcome of an update operation. Every user-visible
// outcome is exactly one kind, so callers switch on it instead of decoding a
// combination of boolean fields.
type StateKind int

const (
	// StateUnknown is the zero value: no version was resolved, because the
	// operation failed before a target was known.
	StateUnknown StateKind = iota
	// StateCheckedUpToDate means the target is not newer than the running
	// version; Err carries the reason. Nothing to install.
	StateCheckedUpToDate
	// StateUpdateAvailable means a newer version exists (Check only).
	StateUpdateAvailable
	// StateInstalled means the running binary was replaced.
	StateInstalled
	// StateNotNewer means Update found nothing newer to install.
	StateNotNewer
	// StateDryRun means Update reported the install command without running it.
	StateDryRun
)

// String renders the kind for diagnostics and tests.
func (k StateKind) String() string {
	switch k {
	case StateCheckedUpToDate:
		return "up-to-date"
	case StateUpdateAvailable:
		return "update-available"
	case StateInstalled:
		return "installed"
	case StateNotNewer:
		return "not-newer"
	case StateDryRun:
		return "dry-run"
	default:
		return "unknown"
	}
}

// State describes the result of an update operation (or check). The Kind field
// is authoritative; the remaining fields are its payload.
type State struct {
	// Kind is the outcome. It is never inferred from the other fields.
	Kind StateKind
	// Current is the version embedded in the running binary.
	Current string
	// Target is the version that would be (or was) installed.
	Target string
	// InstallCmd, when non-empty, is the exact go command that performed or
	// would perform the install.
	InstallCmd string
	// Err carries the reason a check found nothing newer (StateCheckedUpToDate
	// only). Operational failures are returned as errors, not as states.
	Err error
}

// Checker reports the newest published version of ModulePath.
type Checker interface {
	Latest(ctx context.Context) (string, error)
	// Get verifies that a specific version exists in the proxy. An empty or
	// unknown version yields an error.
	Get(ctx context.Context, version string) error
}

// Updater applies an in-place binary update.
type Updater interface {
	Apply(ctx context.Context, target string) error
}

// App performs update operations against a checker and an updater.
type App struct {
	// Current is the running binary's version (from the cli package).
	Current string
	// Checker resolves available versions.
	Checker Checker
	// Updater installs a version in place.
	Updater Updater
	// DryRun, when true, makes Update report the action without applying it.
	DryRun bool
	// GoEnv runs `go env` for the keys given, returning newline-joined values.
	// Nil means the real toolchain is invoked.
	GoEnv func(ctx context.Context, keys ...string) (string, error)
	// SelfUpgrade overrides the self-upgrade safety check. Nil means the real
	// check (IsSelfUpgrade) is used; tests inject a deterministic answer.
	SelfUpgrade func(ctx context.Context) bool
}

// Check reports whether a newer version than Current is available.
func (a *App) Check(ctx context.Context, want string) (State, error) {
	target := want
	if target == "" {
		latest, err := a.Checker.Latest(ctx)
		if err != nil {
			return State{}, fmt.Errorf("resolve latest version: %w", err)
		}
		target = latest
	}
	st := State{Current: a.Current, Target: target}
	// Equal or older target is not an error: nothing to do.
	if !IsNewer(target, a.Current) {
		st.Kind = StateCheckedUpToDate
		st.Err = fmt.Errorf("no newer version (current %s, target %s)", a.Current, target)
		return st, nil
	}
	st.Kind = StateUpdateAvailable
	return st, nil
}

// IsNewer reports whether target is strictly newer than current.
func IsNewer(target, current string) bool {
	return compareVersions(target, current) > 0
}

// Update installs the target version in place. When want is empty, the latest
// published version is used. A dry run reports the command without applying.
//
// An explicit target that is not newer than the running version is refused with
// StateNotNewer rather than reinstalled: `rnv update <same version>` should not
// pay for a full rebuild. A deliberate downgrade is still possible with
// `go install <module>@<version>` by hand.
func (a *App) Update(ctx context.Context, want string) (State, error) {
	target := want
	if target == "" {
		latest, err := a.Checker.Latest(ctx)
		if err != nil {
			return State{}, fmt.Errorf("resolve latest version: %w", err)
		}
		target = latest
	}
	cmd := "go install " + InstallPath + "@" + target
	st := State{Current: a.Current, Target: target, InstallCmd: cmd}
	if !IsNewer(target, a.Current) {
		st.Kind = StateNotNewer
		return st, nil
	}
	if err := a.requireGo(ctx); err != nil {
		return st, err
	}
	if !a.selfUpgrade(ctx) {
		return st, ErrNotSelfUpgrade
	}
	if a.DryRun {
		st.Kind = StateDryRun
		return st, nil
	}
	if err := a.Updater.Apply(ctx, target); err != nil {
		// The target was resolved and newer, but nothing was installed.
		st.Kind = StateUpdateAvailable
		return st, err
	}
	st.Kind = StateInstalled
	return st, nil
}

// selfUpgrade reports whether an in-place replace would change the binary the
// user actually invokes.
func (a *App) selfUpgrade(ctx context.Context) bool {
	if a.SelfUpgrade != nil {
		return a.SelfUpgrade(ctx)
	}
	return IsSelfUpgrade(ctx, a.GoEnv)
}

// requireGo fails early with actionable guidance when the go toolchain is not
// available for the install step.
func (a *App) requireGo(ctx context.Context) error {
	if _, err := exec.LookPath("go"); err != nil {
		return errors.New("`go` not found on PATH; install the Go toolchain or update manually")
	}
	return nil
}

// parseVersion splits v into core (major.minor.patch), pre-release and build
// metadata. The core is padded to three components so "v1" and "v1.0.0" compare
// equal.
func parseVersion(v string) (core [3]int, pre, build string) {
	s := strings.TrimPrefix(v, "v")
	if i := strings.IndexByte(s, '+'); i >= 0 {
		build = s[i+1:]
		s = s[:i]
	}
	if i := strings.IndexByte(s, '-'); i >= 0 {
		pre = s[i+1:]
		s = s[:i]
	}
	for i, part := range strings.Split(s, ".") {
		if i > 2 {
			break
		}
		core[i] = atoi(part)
	}
	return core, pre, build
}

// compareVersions orders Go module versions the way the proxy does: by numeric
// major.minor.patch, then a pre-release sorts before its release (v1.0.0-rc.1 <
// v1.0.0), pre-releases compare by their dot-separated fields (digits numerically,
// identifiers lexicographically, and a pre-release always below the bare release),
// and build metadata is ignored.
func compareVersions(a, b string) int {
	ca, prea, _ := parseVersion(a)
	cb, preb, _ := parseVersion(b)
	for i := 0; i < 3; i++ {
		if ca[i] != cb[i] {
			return cmpInt(ca[i], cb[i])
		}
	}
	if prea == preb {
		return 0
	}
	// A version without pre-release metadata is newer than one with it.
	if prea == "" {
		return 1
	}
	if preb == "" {
		return -1
	}
	fa := strings.Split(prea, ".")
	fb := strings.Split(preb, ".")
	for i := 0; i < len(fa) && i < len(fb); i++ {
		if fa[i] == fb[i] {
			continue
		}
		na, erra := strconv.Atoi(fa[i])
		nb, errb := strconv.Atoi(fb[i])
		switch {
		case erra == nil && errb == nil:
			return cmpInt(na, nb)
		case erra == nil:
			// Numeric fields sort before alphanumeric ones.
			return -1
		case errb == nil:
			return 1
		default:
			return cmpStr(fa[i], fb[i])
		}
	}
	return cmpInt(len(fa), len(fb))
}

func cmpStr(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

func atoi(s string) int {
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			break
		}
		n = n*10 + int(r-'0')
	}
	return n
}

func cmpInt(a, b int) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

// DefaultChecker resolves the latest published version by asking the Go module
// proxy for the highest tagged release of ModulePath.
type DefaultChecker struct {
	// GoEnv runs `go env` with the given keys and returns the newline-joined
	// values. Overridable for tests.
	GoEnv func(ctx context.Context, keys ...string) (string, error)
	// ProxyURL is the module proxy to query. When empty, it is read from
	// `go env GOPROXY` (first entry).
	ProxyURL string
	// Client is the HTTP client used for proxy requests. When nil a client with
	// proxyRequestTimeout is used; callers may inject one for tests.
	Client *http.Client
}

// httpClient returns the client to use, defaulting to one bounded by
// proxyRequestTimeout so an unresponsive proxy cannot hang the command.
func (c *DefaultChecker) httpClient() *http.Client {
	if c.Client != nil {
		return c.Client
	}
	return &http.Client{Timeout: proxyRequestTimeout}
}

// Latest returns the highest published version of ModulePath.
func (c *DefaultChecker) Latest(ctx context.Context) (string, error) {
	proxy, err := c.proxyURL(ctx)
	if err != nil {
		return "", err
	}
	// The proxy's "@latest" endpoint returns the exact version string.
	url := proxy + "/" + modulePathEscaped(ModulePath) + "/@latest"
	out, err := httpGet(ctx, c.httpClient(), url)
	if err != nil {
		return "", fmt.Errorf("query module proxy: %w", err)
	}
	var doc struct {
		Version string `json:"Version"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		return "", fmt.Errorf("parse proxy response: %w", err)
	}
	if doc.Version == "" {
		return "", errors.New("module proxy returned no version (is the module tagged?)")
	}
	return doc.Version, nil
}

// Get verifies that version exists by fetching its .info document from the
// proxy; the proxy returns 404/410 for unknown or retracted-published versions.
func (c *DefaultChecker) Get(ctx context.Context, version string) error {
	proxy, err := c.proxyURL(ctx)
	if err != nil {
		return err
	}
	v := strings.TrimPrefix(version, "v")
	if v == "" {
		return fmt.Errorf("invalid version %q", version)
	}
	u := fmt.Sprintf("%s/%s/@v/%s.info", proxy, modulePathEscaped(ModulePath), v)
	if _, err := httpGet(ctx, c.httpClient(), u); err != nil {
		return fmt.Errorf("version %q: %w", version, err)
	}
	return nil
}

func (c *DefaultChecker) proxyURL(ctx context.Context) (string, error) {
	if c.ProxyURL != "" {
		return c.ProxyURL, nil
	}
	if c.GoEnv == nil {
		return "", errors.New("no proxy URL configured")
	}
	raw, err := c.GoEnv(ctx, "GOPROXY")
	if err != nil {
		return "", err
	}
	entries := strings.Split(strings.TrimSpace(raw), ",")
	if len(entries) == 0 || entries[0] == "" {
		return "", errors.New("empty GOPROXY")
	}
	return strings.TrimSuffix(entries[0], "/"), nil
}

// parseLatestVersion is kept for tests that exercise the JSON shape directly.
func parseLatestVersion(jsonOut string) string {
	var doc struct {
		Version string `json:"Version"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &doc); err != nil {
		return ""
	}
	return doc.Version
}

// modulePathEscaped applies Go's module-path escaping for proxy URLs: uppercase
// letters become "!<lowercase>".
func modulePathEscaped(p string) string {
	var b strings.Builder
	for _, r := range p {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte('!')
			b.WriteRune(r + ('a' - 'A'))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// httpGet fetches url and returns the body as a string. The body is bounded by
// maxProxyBody so a hostile or broken proxy cannot exhaust memory.
func httpGet(ctx context.Context, client *http.Client, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("proxy returned %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProxyBody+1))
	if err != nil {
		return "", err
	}
	if len(body) > maxProxyBody {
		return "", fmt.Errorf("proxy response exceeds %d bytes", maxProxyBody)
	}
	return string(body), nil
}

// DefaultUpdater installs a version with `go install`.
type DefaultUpdater struct {
	// Go runs the install command. Overridable for tests.
	Go func(ctx context.Context, args ...string) error
}

// Apply installs the given version in place.
func (u *DefaultUpdater) Apply(ctx context.Context, target string) error {
	if u.Go == nil {
		return errors.New("no go runner configured")
	}
	return u.Go(ctx, "install", InstallPath+"@"+target)
}

// executablePath is os.Executable, overridable so the self-upgrade check can be
// tested against synthetic layouts.
var executablePath = os.Executable

// GoBin resolves the directory `go install` writes binaries into: GOBIN when
// set, otherwise the first GOPATH entry plus "/bin".
func GoBin(ctx context.Context, env func(context.Context, ...string) (string, error)) (string, error) {
	if dir := strings.TrimSpace(os.Getenv("GOBIN")); dir != "" {
		return dir, nil
	}
	if env == nil {
		return "", errors.New("no go env provider configured")
	}
	out, err := env(ctx, "GOBIN", "GOPATH")
	if err != nil {
		return "", err
	}
	// `go env GOBIN GOPATH` prints one line per key, and an unset GOBIN shows up
	// as an empty line, so the split must not trim the leading newline away.
	vals := strings.Split(strings.TrimRight(out, "\r\n"), "\n")
	if len(vals) >= 1 {
		if dir := strings.TrimSpace(vals[0]); dir != "" {
			return dir, nil
		}
	}
	if len(vals) >= 2 {
		gopath := strings.Split(strings.TrimSpace(vals[1]), string(os.PathListSeparator))[0]
		if gopath != "" {
			return filepath.Join(gopath, "bin"), nil
		}
	}
	return "", errors.New("cannot determine the go install directory (GOBIN/GOPATH unset)")
}

// IsSelfUpgrade reports whether the running executable lives in the directory
// `go install` writes to, where replacing it also changes the binary the user
// invokes. Anything else (a hand-built binary in some other directory) would be
// silently bypassed by the install, so callers fall back to guidance. Symlinks
// are resolved on both sides so a linked launcher still matches.
func IsSelfUpgrade(ctx context.Context, env func(context.Context, ...string) (string, error)) bool {
	exe, err := executablePath()
	if err != nil {
		return false
	}
	bin, err := GoBin(ctx, env)
	if err != nil || bin == "" {
		return false
	}
	realExe, err := filepath.EvalSymlinks(exe)
	if err != nil {
		// A running executable normally resolves, but a path that cannot be
		// resolved is still comparable: judge it by its cleaned location.
		realExe = filepath.Clean(exe)
	}
	realBin, err := filepath.EvalSymlinks(bin)
	if err != nil {
		// The install directory may not exist yet; compare cleaned paths.
		realBin = filepath.Clean(bin)
	}
	exeDir := filepath.Dir(filepath.Clean(realExe))
	binDir := filepath.Clean(realBin)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(exeDir, binDir)
	}
	return exeDir == binDir
}

// EnsureRuntime is a no-op kept for API symmetry with platforms that need a
// build step before an in-place replace; on Windows the updater's `go install`
// handles the rename of the in-use .exe itself.
func EnsureRuntime() {}
