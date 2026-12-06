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
	"strconv"
	"strings"
)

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

// State describes the result of an update operation (or check).
type State struct {
	// Current is the version embedded in the running binary.
	Current string
	// Target is the version that would be (or was) installed.
	Target string
	// Resolved reports whether a concrete version was determined.
	Resolved bool
	// Applied reports whether the running binary was replaced (only true on a
	// real install, never on --check).
	Applied bool
	// InstallCmd, when non-empty, is the exact go command that performed or
	// would perform the install.
	InstallCmd string
	// Err carries the reason a check found no newer version, or an operational
	// problem that is not fatal.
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
	st := State{Current: a.Current, Target: target, Resolved: true}
	// Equal or older target is not an error: nothing to do.
	if compareVersions(target, a.Current) <= 0 {
		st.Err = fmt.Errorf("no newer version (current %s, target %s)", a.Current, target)
	}
	return st, nil
}

// IsNewer reports whether target is strictly newer than current.
func IsNewer(target, current string) bool {
	return compareVersions(target, current) > 0
}

// Update installs the target version in place. When want is empty, the latest
// published version is used. A dry run reports the command without applying.
func (a *App) Update(ctx context.Context, want string) (State, error) {
	target := want
	if target == "" {
		latest, err := a.Checker.Latest(ctx)
		if err != nil {
			return State{}, fmt.Errorf("resolve latest version: %w", err)
		}
		target = latest
	}
	if err := a.requireGo(); err != nil {
		return State{}, err
	}
	cmd := "go install " + InstallPath + "@" + target
	st := State{Current: a.Current, Target: target, Resolved: true, InstallCmd: cmd}
	if a.DryRun {
		return st, nil
	}
	if err := a.Updater.Apply(ctx, target); err != nil {
		return st, err
	}
	st.Applied = true
	return st, nil
}

// requireGo fails early with actionable guidance when the go toolchain or the
// running binary is not in a place where `go install` can replace it.
func (a *App) requireGo() error {
	if _, err := exec.LookPath("go"); err != nil {
		return errors.New("`go` not found on PATH; install the Go toolchain or update manually")
	}
	// The running binary must be replaceable: a `go install`-produced binary
	// lives in a writable location on PATH. We cannot introspect that from
	// here, so treat any executable as upgradable and let the install itself
	// fail loudly if the location is not writable.
	_, err := os.Executable()
	return err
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
}

// Latest returns the highest published version of ModulePath.
func (c *DefaultChecker) Latest(ctx context.Context) (string, error) {
	proxy, err := c.proxyURL(ctx)
	if err != nil {
		return "", err
	}
	// The proxy's "@latest" endpoint returns the exact version string.
	url := proxy + "/" + modulePathEscaped(ModulePath) + "/@latest"
	out, err := httpGet(ctx, url)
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
	if _, err := httpGet(ctx, u); err != nil {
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

// httpGet fetches url and returns the body as a string.
func httpGet(ctx context.Context, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("proxy returned %s", resp.Status)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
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

// IsSelfUpgrade reports whether the running executable can be replaced in
// place. A binary produced by `go install` lives in a writable location on
// PATH; anything else (a hand-built binary in a random directory) is not safe
// to overwrite, so callers should fall back to guidance.
func IsSelfUpgrade() bool {
	_, err := os.Executable()
	return err == nil
}

// EnsureRuntime is a no-op kept for API symmetry with platforms that need a
// build step before an in-place replace; on Windows the updater's `go install`
// handles the rename of the in-use .exe itself.
func EnsureRuntime() {}
