package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDoctorOK checks the happy path: every probe reports, the table renders with
// textual status words, and the command succeeds.
func TestDoctorOK(t *testing.T) {
	e := newTestEnv(t)
	code, out, errOut := e.run("doctor")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	for _, want := range []string{
		"rnv doctor", "version", "git", "repository", "owner/repo", "token", "api",
		"reachable", "58/60 requests remaining", "cache", "ready",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in doctor output:\n%s", want, out)
		}
	}
	if strings.Contains(out, "rnv: ") {
		t.Errorf("doctor wrote an error prefix on the happy path:\n%s", out)
	}
	if strings.Contains(errOut, "no GitHub token") {
		t.Errorf("doctor leaked the ordinary no-token warning into stderr: %s", errOut)
	}
}

// TestDoctorJSON pins the machine form: checks with status/detail/hint and counts.
func TestDoctorJSON(t *testing.T) {
	e := newTestEnv(t)
	code, out, errOut := e.run("doctor", "--format", "json")
	if code != ExitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut)
	}
	var doc struct {
		Checks []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
			Detail string `json:"detail"`
			Hint   string `json:"hint"`
		} `json:"checks"`
		OK      bool `json:"ok"`
		Summary struct {
			OK   int `json:"ok"`
			Warn int `json:"warn"`
			Fail int `json:"fail"`
		} `json:"summary"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	if !doc.OK || doc.Summary.Fail != 0 {
		t.Errorf("doc = %#v", doc)
	}
	names := map[string]string{}
	for _, c := range doc.Checks {
		names[c.Name] = c.Status
	}
	for _, want := range []string{"version", "git", "repository", "token", "api", "cache"} {
		if _, ok := names[want]; !ok {
			t.Errorf("missing check %q in %v", want, names)
		}
	}
	if names["git"] != "ok" || names["api"] != "ok" || names["repository"] != "ok" {
		t.Errorf("unexpected statuses: %v", names)
	}
	// No token in the test environment is a warning, not a failure.
	if names["token"] != "warn" {
		t.Errorf("token check = %q, want warn", names["token"])
	}
	if doc.Summary.Warn != 1 || doc.Summary.OK != 5 {
		t.Errorf("summary = %#v", doc.Summary)
	}
}

// TestDoctorUnreachableAPIFails checks that a broken network is reported as a
// failed check with a hint, and that the exit code reflects it.
func TestDoctorUnreachableAPIFails(t *testing.T) {
	e := newTestEnv(t)
	code, out, errOut := e.run("doctor", "--base-url", "http://127.0.0.1:1", "--timeout", "5s")
	if code != ExitFailure {
		t.Fatalf("exit = %d, want %d\nstderr: %s", code, ExitFailure, errOut)
	}
	if !strings.Contains(out, "FAIL") || !strings.Contains(out, "api") {
		t.Errorf("doctor did not report the api check as failed:\n%s", out)
	}
	if !strings.Contains(out, "hint:") {
		t.Errorf("no hint for the failed check:\n%s", out)
	}
	if !strings.Contains(out, "not ready") {
		t.Errorf("summary does not say not ready:\n%s", out)
	}
}

// TestDoctorUnwritableCacheFails points the cache at a file, which cannot be a
// directory, so the writability probe is what fails rather than a later command.
func TestDoctorUnwritableCacheFails(t *testing.T) {
	e := newTestEnv(t)
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := e.run("doctor", "--cache-dir", blocker)
	if code != ExitFailure {
		t.Fatalf("exit = %d, want %d\nstderr: %s", code, ExitFailure, errOut)
	}
	if !strings.Contains(out, "FAIL") || !strings.Contains(out, "cache") {
		t.Errorf("cache check not reported as failed:\n%s", out)
	}
	if !strings.Contains(out, "--cache-dir") {
		t.Errorf("no fix hint for the cache failure:\n%s", out)
	}
}

// TestDoctorFormatLLMRejected: doctor has no narrative document, so llm is a
// usage error rather than a silent downgrade to text.
func TestDoctorFormatLLMRejected(t *testing.T) {
	if _, err := ParseArgs([]string{"doctor", "--format", "llm"}); err == nil {
		t.Fatal("doctor --format llm accepted")
	}
}

// TestCompletionScriptsCoverTheLiveTables derives the expected vocabulary from
// the real command and flag tables, so a new command or flag cannot be missing
// from completions without failing here.
func TestCompletionScriptsCoverTheLiveTables(t *testing.T) {
	cmds, flags := completionWords()
	if len(cmds) == 0 || len(flags) == 0 {
		t.Fatal("completion vocabulary is empty")
	}
	for _, shell := range completionShells {
		script := completionScript(shell)
		if script == "" {
			t.Fatalf("no script generated for %s", shell)
		}
		if !strings.Contains(script, "rnv") {
			t.Errorf("%s script does not mention rnv", shell)
		}
		for _, word := range cmds {
			if !strings.Contains(script, word) {
				t.Errorf("%s script is missing command %q", shell, word)
			}
		}
		// Not every layout lists every flag verbatim (fish strips the leading --),
		// but the flag names must all be present.
		for _, f := range flags {
			name := strings.TrimPrefix(f, "--")
			if !strings.Contains(script, name) {
				t.Errorf("%s script is missing flag %q", shell, name)
			}
		}
	}
}

// TestCompletionCommand covers the CLI surface: each supported shell emits a
// script on stdout, and an unknown shell is a usage error naming the valid ones.
func TestCompletionCommand(t *testing.T) {
	e := newTestEnv(t)
	for _, shell := range completionShells {
		code, out, errOut := e.run("completion", shell)
		if code != ExitOK {
			t.Fatalf("%s: exit = %d, stderr = %s", shell, code, errOut)
		}
		if !strings.Contains(out, "rnv") {
			t.Errorf("%s: script does not mention rnv:\n%s", shell, out)
		}
	}
	code, _, errOut := e.run("completion", "tcsh")
	if code != ExitUsage {
		t.Errorf("unknown shell exit = %d, want %d", code, ExitUsage)
	}
	if !strings.Contains(errOut, "bash") || !strings.Contains(errOut, "powershell") {
		t.Errorf("error does not list the supported shells: %s", errOut)
	}
}

// TestCompletionNeedsNoEnvironment: completion runs before store, git and API
// setup, so it works outside a repository and with no token.
func TestCompletionNeedsNoEnvironment(t *testing.T) {
	e := newTestEnv(t)
	code, out, _ := e.run("completion", "bash")
	if code != ExitOK || out == "" {
		t.Fatalf("exit = %d, out = %q", code, out)
	}
	if strings.Contains(out, "rnv: ") {
		t.Errorf("completion wrote diagnostics:\n%s", out)
	}
}
