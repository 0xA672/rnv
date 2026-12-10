package update

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// fixedChecker returns a predetermined "latest" version and accepts any
// explicit target.
type fixedChecker struct{ v string }

func (c *fixedChecker) Latest(ctx context.Context) (string, error)    { return c.v, nil }
func (c *fixedChecker) Get(ctx context.Context, version string) error { return nil }

// fakeUpdater records Apply calls.
type fakeUpdater struct {
	applyErr error
	targets  []string
}

// alwaysSelfUpgrade stands in for the real directory check in tests that only
// exercise resolution and installation logic.
func alwaysSelfUpgrade(context.Context) bool { return true }

func (u *fakeUpdater) Apply(ctx context.Context, target string) error {
	u.targets = append(u.targets, target)
	return u.applyErr
}

func TestUpdateResolvesLatestWhenNoTarget(t *testing.T) {
	up := &fakeUpdater{}
	app := &App{Current: "0.1.0", Checker: &fixedChecker{v: "0.2.0"}, Updater: up, SelfUpgrade: alwaysSelfUpgrade}
	st, err := app.Update(context.Background(), "")
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if st.Target != "0.2.0" {
		t.Fatalf("target = %q, want 0.2.0", st.Target)
	}
	if st.Kind != StateInstalled {
		t.Fatalf("Kind = %d, want StateInstalled", st.Kind)
	}
	if len(up.targets) != 1 || up.targets[0] != "0.2.0" {
		t.Fatalf("updater targets = %v, want [0.2.0]", up.targets)
	}
	if st.InstallCmd == "" {
		t.Fatal("InstallCmd empty, want a go install command")
	}
}

func TestUpdateExplicitTargetIgnoredLatest(t *testing.T) {
	up := &fakeUpdater{}
	app := &App{Current: "0.1.0", Checker: &fixedChecker{v: "9.9.9"}, Updater: up, SelfUpgrade: alwaysSelfUpgrade}
	st, err := app.Update(context.Background(), "0.5.0")
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if st.Target != "0.5.0" {
		t.Fatalf("target = %q, want 0.5.0 (explicit target must win)", st.Target)
	}
}

// TestUpdateNotNewerSkipsInstall pins the semantics of asking for the version
// already running: report, do not reinstall.
func TestUpdateNotNewerSkipsInstall(t *testing.T) {
	up := &fakeUpdater{}
	app := &App{Current: "0.2.0", Checker: &fixedChecker{v: "9.9.9"}, Updater: up, SelfUpgrade: alwaysSelfUpgrade}
	st, err := app.Update(context.Background(), "0.2.0")
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if st.Kind != StateNotNewer {
		t.Fatalf("Kind = %d, want StateNotNewer", st.Kind)
	}
	if len(up.targets) != 0 {
		t.Fatalf("updater called for a non-newer target: %v", up.targets)
	}
}

// TestUpdateRefusesForeignBinary covers the check the package is named for: a
// binary outside the go install directory would be silently bypassed.
func TestUpdateRefusesForeignBinary(t *testing.T) {
	up := &fakeUpdater{}
	app := &App{
		Current:     "0.1.0",
		Checker:     &fixedChecker{v: "0.2.0"},
		Updater:     up,
		SelfUpgrade: func(context.Context) bool { return false },
	}
	_, err := app.Update(context.Background(), "")
	if !errors.Is(err, ErrNotSelfUpgrade) {
		t.Fatalf("err = %v, want ErrNotSelfUpgrade", err)
	}
	if len(up.targets) != 0 {
		t.Fatalf("updater called on a non-self-upgradable binary: %v", up.targets)
	}
}

func TestCheckNoNewerVersion(t *testing.T) {
	app := &App{Current: "0.1.0", Checker: &fixedChecker{v: "0.1.0"}, Updater: &fakeUpdater{}}
	st, err := app.Check(context.Background(), "")
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if st.Kind != StateCheckedUpToDate {
		t.Fatalf("Kind = %d, want StateCheckedUpToDate", st.Kind)
	}
	if st.Err == nil {
		t.Fatal("st.Err = nil, want a no-newer-version error")
	}
	if !strings.Contains(st.Err.Error(), "no newer version") {
		t.Fatalf("st.Err = %v, want 'no newer version'", st.Err)
	}
}

func TestCheckNewerVersionAvailable(t *testing.T) {
	app := &App{Current: "0.1.0", Checker: &fixedChecker{v: "0.2.0"}, Updater: &fakeUpdater{}}
	st, err := app.Check(context.Background(), "")
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if st.Err != nil {
		t.Fatalf("st.Err = %v, want nil (a newer version is available)", st.Err)
	}
	if st.Kind != StateUpdateAvailable {
		t.Fatalf("Kind = %d, want StateUpdateAvailable", st.Kind)
	}
	if st.Target != "0.2.0" {
		t.Fatalf("target = %q, want 0.2.0", st.Target)
	}
}

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int // -1 a<b, 0 equal, 1 a>b
	}{
		{"0.1.0", "0.2.0", -1},
		{"0.2.0", "0.1.0", 1},
		{"1.0.0", "0.9.9", 1},
		{"0.1.0", "0.1.0", 0},
		{"10.0.0", "9.0.0", 1}, // numeric, not lexicographic
		// Pre-release ordering: rc is older than the release it precedes.
		{"v1.0.0-rc.1", "v1.0.0", -1},
		{"v1.0.0", "v1.0.0-rc.1", 1},
		{"v1.0.0-rc.2", "v1.0.0-rc.1", 1},   // numeric pre-release fields
		{"v1.0.0-alpha", "v1.0.0-beta", -1}, // identifier fields are lexicographic
		// The "v" prefix is cosmetic: proxy and tag forms compare equal.
		{"v0.1.0", "0.1.0", 0},
		// Shorter cores pad: v1 == v1.0.0.
		{"v1", "v1.0.0", 0},
		// Build metadata is ignored.
		{"v1.0.0+abc", "v1.0.0", 0},
	}
	for _, c := range cases {
		if got := compareVersions(c.a, c.b); got != c.want {
			t.Fatalf("compareVersions(%q,%q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestDefaultCheckerHitsProxyLatest(t *testing.T) {
	// Serve a proxy @latest endpoint and confirm the checker parses it.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/@latest") {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		fmt.Fprint(w, `{"Version":"v0.3.0"}`)
	}))
	defer srv.Close()

	checker := &DefaultChecker{
		ProxyURL: srv.URL,
	}
	got, err := checker.Latest(context.Background())
	if err != nil {
		t.Fatalf("Latest: %v", err)
	}
	if got != "v0.3.0" {
		t.Fatalf("Latest = %q, want v0.3.0", got)
	}
}

func TestDefaultCheckerNoProxyConfigured(t *testing.T) {
	checker := &DefaultChecker{} // no ProxyURL, no GoEnv
	if _, err := checker.Latest(context.Background()); err == nil {
		t.Fatal("Latest with no proxy/goenv = nil error, want error")
	}
}

func TestDefaultCheckerGetValidVersion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/@v/0.2.0.info") {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		fmt.Fprint(w, `{"Version":"v0.2.0"}`)
	}))
	defer srv.Close()

	checker := &DefaultChecker{ProxyURL: srv.URL}
	// The proxy serves "v0.2.0"; accepting the bare "0.2.0" form is the point.
	if err := checker.Get(context.Background(), "0.2.0"); err != nil {
		t.Fatalf("Get(0.2.0): %v", err)
	}
	if err := checker.Get(context.Background(), "v0.2.0"); err != nil {
		t.Fatalf("Get(v0.2.0): %v", err)
	}
}

func TestDefaultCheckerGetUnknownVersion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `not found: version "v9.9.9" invalid: revision v9.9.9 not found`, http.StatusNotFound)
	}))
	defer srv.Close()

	checker := &DefaultChecker{ProxyURL: srv.URL}
	if err := checker.Get(context.Background(), "9.9.9"); err == nil {
		t.Fatal("Get(9.9.9) with a 404 proxy = nil, want error")
	}
}

func TestModulePathEscaped(t *testing.T) {
	if got := modulePathEscaped("github.com/0xA672/rnv"); got != "github.com/0x!a672/rnv" {
		t.Fatalf("modulePathEscaped = %q, want github.com/0x!a672/rnv", got)
	}
}

// TestGoBinPrefersGOBIN asserts GOBIN wins over GOPATH.
func TestGoBinPrefersGOBIN(t *testing.T) {
	t.Setenv("GOBIN", "/custom/bin")
	env := func(context.Context, ...string) (string, error) {
		t.Fatal("go env must not be consulted when GOBIN is set")
		return "", nil
	}
	got, err := GoBin(context.Background(), env)
	if err != nil {
		t.Fatalf("GoBin: %v", err)
	}
	if got != "/custom/bin" {
		t.Fatalf("GoBin = %q, want /custom/bin", got)
	}
}

// TestGoBinFallsBackToGOPATH covers the empty-GOBIN case, where the install
// directory is the first GOPATH entry plus /bin.
func TestGoBinFallsBackToGOPATH(t *testing.T) {
	t.Setenv("GOBIN", "")
	gopath := t.TempDir()
	env := func(_ context.Context, keys ...string) (string, error) {
		if strings.Join(keys, ",") != "GOBIN,GOPATH" {
			t.Fatalf("keys = %v, want GOBIN,GOPATH", keys)
		}
		return "\n" + gopath + "\n", nil
	}
	got, err := GoBin(context.Background(), env)
	if err != nil {
		t.Fatalf("GoBin: %v", err)
	}
	if want := filepath.Join(gopath, "bin"); got != want {
		t.Fatalf("GoBin = %q, want %q", got, want)
	}
}

// TestGoBinUnresolvable reports an error instead of silently picking a wrong
// directory.
func TestGoBinUnresolvable(t *testing.T) {
	t.Setenv("GOBIN", "")
	env := func(context.Context, ...string) (string, error) { return "\n\n", nil }
	if _, err := GoBin(context.Background(), env); err == nil {
		t.Fatal("GoBin with empty GOBIN/GOPATH = nil error, want error")
	}
}

// TestIsSelfUpgradeMatchesInstallDir pins the real check: a binary living in
// GOBIN is upgradable, one outside it is not.
func TestIsSelfUpgradeMatchesInstallDir(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("GOBIN", bin)
	orig := executablePath
	t.Cleanup(func() { executablePath = orig })

	executablePath = func() (string, error) { return filepath.Join(bin, "rnv"), nil }
	if !IsSelfUpgrade(context.Background(), nil) {
		t.Fatal("IsSelfUpgrade = false for a binary in GOBIN, want true")
	}

	other := t.TempDir()
	executablePath = func() (string, error) { return filepath.Join(other, "rnv"), nil }
	if IsSelfUpgrade(context.Background(), nil) {
		t.Fatal("IsSelfUpgrade = true for a binary outside GOBIN, want false")
	}
}

// TestIsSelfUpgradeExecutableErrorFailsClosed asserts an unresolvable
// executable is not treated as upgradable.
func TestIsSelfUpgradeExecutableErrorFailsClosed(t *testing.T) {
	orig := executablePath
	t.Cleanup(func() { executablePath = orig })
	executablePath = func() (string, error) { return "", errors.New("no executable") }
	if IsSelfUpgrade(context.Background(), nil) {
		t.Fatal("IsSelfUpgrade = true when the executable cannot be resolved, want false")
	}
}

// TestDefaultCheckerRejectsOversizedBody bounds how much a misbehaving proxy
// can push into memory. The handler streams just past the cap and then stalls;
// the client must stop reading and fail rather than absorb the stream.
func TestDefaultCheckerRejectsOversizedBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := make([]byte, 64<<10)
		for written := 0; written <= maxProxyBody; written += len(chunk) {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	checker := &DefaultChecker{ProxyURL: srv.URL}
	if _, err := checker.Latest(context.Background()); err == nil {
		t.Fatal("Latest with an oversized proxy body = nil error, want error")
	}
}
