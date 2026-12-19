package cli

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/0xA672/rnv/internal/update"
)

// startProxyLatest serves a module-proxy @latest endpoint returning want.
func startProxyLatest(t *testing.T, want string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/@latest") {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{"Version":"` + want + `"}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// newUpdateApp builds an App with unavailable gh/token and a proxy server the
// update checker can resolve a "latest" from. It returns the app and the
// captured stdout so callers can assert on output.
func newUpdateApp(t *testing.T, proxy *httptest.Server, workDir string) (*App, *strings.Builder) {
	t.Helper()
	out := &strings.Builder{}
	errOut := &strings.Builder{}
	app := New(out, errOut)
	app.Getwd = func() (string, error) { return workDir, nil }
	app.IsTerminal = func(io.Writer) bool { return false }
	app.Now = func() time.Time { return time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC) }
	app.TokenRunner = func(context.Context, string, ...string) (string, error) {
		return "", errors.New("gh unavailable")
	}
	if proxy != nil {
		t.Setenv("GOPROXY", proxy.URL)
	}
	return app, out
}

// TestUpdateCheckReportsLatest runs `rnv update --check` with no target and
// asserts the proxy version is resolved and reported as available. The check
// path never runs `go install`, so it is safe end to end.
func TestUpdateCheckReportsLatest(t *testing.T) {
	// The embedded Version is 0.3.1, so the proxy must return something newer.
	srv := startProxyLatest(t, "0.4.0")
	app, out := newUpdateApp(t, srv, t.TempDir())
	code := app.RunContext(context.Background(), []string{"update", "--check", "--no-color"})
	if code != ExitOK {
		t.Fatalf("update --check exit = %d, want %d", code, ExitOK)
	}
	if !strings.Contains(out.String(), "0.4.0") {
		t.Fatalf("output missing target 0.4.0:\n%s", out.String())
	}
}

// TestUpdateCheckUpToDate reports no update when latest equals current.
func TestUpdateCheckUpToDate(t *testing.T) {
	srv := startProxyLatest(t, Version)
	app, out := newUpdateApp(t, srv, t.TempDir())
	code := app.RunContext(context.Background(), []string{"update", "--check", "--no-color"})
	if code != ExitOK {
		t.Fatalf("update --check exit = %d, want %d", code, ExitOK)
	}
	if !strings.Contains(out.String(), "already up to date") {
		t.Fatalf("output missing 'already up to date':\n%s", out.String())
	}
}

// TestUpdateUnknownTargetFails asserts that installing a version the proxy does
// not know about is rejected at the proxy step with a clean failure, not a
// confusing `go install` error.
func TestUpdateUnknownTargetFails(t *testing.T) {
	// The proxy knows 0.4.0 only; 9.9.9 gets a 404 on its .info fetch.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/@v/9.9.9.info"):
			http.Error(w, "not found", http.StatusNotFound)
		case strings.HasSuffix(r.URL.Path, "/@latest"):
			w.Write([]byte(`{"Version":"v0.4.0"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	app, out := newUpdateApp(t, srv, t.TempDir())
	code := app.RunContext(context.Background(), []string{"update", "9.9.9", "--no-color"})
	if code != ExitFailure {
		t.Fatalf("update 9.9.9 exit = %d, want %d", code, ExitFailure)
	}
	// The failure is reported on stderr; stdout stays empty.
	if out.String() != "" {
		t.Fatalf("stdout should be empty on failure, got:\n%s", out.String())
	}
}

// TestUpdateRejectsTargetAndLatest asserts the mutual exclusion of --target and
// --latest is enforced at parse time.
func TestUpdateRejectsTargetAndLatest(t *testing.T) {
	e := newTestEnv(t)
	code, _, errOut := e.run("update", "--target", "0.2.0", "--latest")
	if code != ExitUsage {
		t.Fatalf("update --target --latest exit = %d, want %d (stderr %s)", code, ExitUsage, errOut)
	}
	if !strings.Contains(errOut, "mutually exclusive") {
		t.Fatalf("stderr missing 'mutually exclusive': %s", errOut)
	}
}

// TestUpdateRejectsBadVersion asserts a malformed version argument is rejected
// at parse time, proving `update` is a real command (not a run ID).
func TestUpdateRejectsBadVersion(t *testing.T) {
	e := newTestEnv(t)
	code, _, errOut := e.run("update", "--check", "--target", "garbage!!")
	if code != ExitUsage {
		t.Fatalf("update --target garbage!! exit = %d, want %d (stderr %s)", code, ExitUsage, errOut)
	}
	if !strings.Contains(errOut, "invalid version") {
		t.Fatalf("stderr missing 'invalid version': %s", errOut)
	}
}

// TestUpdateUsesExpectedInstallPath guards the module path the install command
// is built from, so a typo in it fails loudly.
func TestUpdateUsesExpectedInstallPath(t *testing.T) {
	if !strings.HasSuffix(update.InstallPath, "/cmd/rnv") {
		t.Fatalf("InstallPath = %q, want suffix /cmd/rnv", update.InstallPath)
	}
	if update.ModulePath != "github.com/0xA672/rnv" {
		t.Fatalf("ModulePath = %q", update.ModulePath)
	}
}
