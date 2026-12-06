package update

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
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

func (u *fakeUpdater) Apply(ctx context.Context, target string) error {
	u.targets = append(u.targets, target)
	return u.applyErr
}

func TestUpdateResolvesLatestWhenNoTarget(t *testing.T) {
	up := &fakeUpdater{}
	app := &App{Current: "0.1.0", Checker: &fixedChecker{v: "0.2.0"}, Updater: up}
	st, err := app.Update(context.Background(), "")
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if st.Target != "0.2.0" {
		t.Fatalf("target = %q, want 0.2.0", st.Target)
	}
	if !st.Applied {
		t.Fatal("Applied = false, want true")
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
	app := &App{Current: "0.1.0", Checker: &fixedChecker{v: "9.9.9"}, Updater: up}
	st, err := app.Update(context.Background(), "0.5.0")
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if st.Target != "0.5.0" {
		t.Fatalf("target = %q, want 0.5.0 (explicit target must win)", st.Target)
	}
}

func TestCheckNoNewerVersion(t *testing.T) {
	app := &App{Current: "0.1.0", Checker: &fixedChecker{v: "0.1.0"}, Updater: &fakeUpdater{}}
	st, err := app.Check(context.Background(), "")
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if st.Err == nil {
		t.Fatal("st.Err = nil, want a no-newer-version error")
	}
	if !strings.Contains(st.Err.Error(), "no newer version") {
		t.Fatalf("st.Err = %v, want 'no newer version'", st.Err)
	}
	if st.Applied {
		t.Fatal("Applied = true on a Check, want false")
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
