package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// These tests run the built binary end to end and prove that --dry-run gates
// the state-mutation paths. The temp dir is deliberately not a git repo: if
// the dry-run guard is bypassed, the command rewrites the manifest on disk
// and then fails attempting a real commit and push, so the assertions below
// catch both the mutation and the non-zero exit.

// TestOrchestrateFinalize_DryRunDoesNotMutateState proves that
// `orchestrate finalize --dry-run` writes no state: the manifest stays
// byte-identical, the command exits 0, and the dry-run preview is printed.
func TestOrchestrateFinalize_DryRunDoesNotMutateState(t *testing.T) {
	tmpDir := t.TempDir()
	manifestPath := filepath.Join(tmpDir, ".github", "manifest.yaml")
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0o755); err != nil {
		t.Fatalf("creating .github dir: %v", err)
	}

	manifest := `ci:
  config:
    trunk_branch: main
    environments: [dev, test, prod]
  state:
    dev:
      sha: abc123
      version: v1.0.0-rc.0
`
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o644); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}
	before, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("reading manifest: %v", err)
	}

	stdout, stderr, err := runCLIIn(tmpDir,
		"orchestrate", "finalize",
		"--config", manifestPath,
		"--environment", "dev",
		"--version", "v1.2.3",
		"--deploy-results", "app:success",
		"--dry-run",
	)
	if err != nil {
		t.Fatalf("dry-run finalize must not fail: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	after, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("re-reading manifest: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("dry-run finalize mutated the manifest on disk:\nbefore:\n%s\nafter:\n%s", before, after)
	}

	combined := stdout + stderr
	if !strings.Contains(combined, "Would update state") {
		t.Errorf("expected dry-run preview output, got:\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
}

// TestExternalUpdate_DryRunDoesNotMutateState proves that
// `external update --dry-run` writes no state: the manifest stays
// byte-identical, the command exits 0, and the dry-run preview is printed.
func TestExternalUpdate_DryRunDoesNotMutateState(t *testing.T) {
	tmpDir := t.TempDir()
	manifestPath := filepath.Join(tmpDir, "manifest.yaml")

	manifest := `ci:
  config:
    trunk_branch: main
    environments: [dev, test, prod]
    external:
      - repo: org/cdk-infra
        deploys:
          - name: cdk
            workflow: .github/workflows/deploy-cdk.yaml
  state:
    dev:
      sha: abc123
`
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o644); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}
	before, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("reading manifest: %v", err)
	}

	stdout, stderr, err := runCLIIn(tmpDir,
		"external", "update",
		"--config", manifestPath,
		"--source-repo", "org/cdk-infra",
		"--deploy-name", "cdk",
		"--environment", "dev",
		"--sha", "deadbeef",
		"--dry-run",
	)
	if err != nil {
		t.Fatalf("dry-run external update must not fail: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	after, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("re-reading manifest: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("dry-run external update mutated the manifest on disk:\nbefore:\n%s\nafter:\n%s", before, after)
	}

	combined := stdout + stderr
	if !strings.Contains(combined, "Would commit and push") {
		t.Errorf("expected dry-run preview output, got:\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
}

// runCLIInEnv runs the test binary like runCLIIn but with extra environment
// variables appended, so a test can point GITHUB_API_URL at a local recording
// server and prove no API mutation leaves the process.
func runCLIInEnv(dir string, env []string, args ...string) (string, string, error) {
	bin, err := filepath.Abs("./cascade-test")
	if err != nil {
		return "", "", err
	}
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	return stdout.String(), stderr.String(), err
}

// newRecordingGitHubAPI starts a GitHub-shaped test server that answers read
// requests with plausible bodies (so a leaked mutation flow proceeds far
// enough to attempt its write) and records every non-GET request. The second
// return value lists the recorded mutations.
func newRecordingGitHubAPI(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var mutations []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			switch {
			case strings.Contains(r.URL.Path, "/releases/tags/"):
				_, _ = w.Write([]byte(`{"id":1,"tag_name":"v1.2.3","draft":true,"url":"u","html_url":"h"}`))
			case strings.Contains(r.URL.Path, "/git/refs/tags"):
				_, _ = w.Write([]byte(`[]`))
			case strings.Contains(r.URL.Path, "/releases"):
				_, _ = w.Write([]byte(`[]`))
			default:
				_, _ = w.Write([]byte(`{}`))
			}
			return
		}

		mu.Lock()
		mutations = append(mutations, r.Method+" "+r.URL.Path)
		mu.Unlock()

		switch r.Method {
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			_, _ = w.Write([]byte(`{"id":1,"tag_name":"v1.2.3","draft":false,"url":"u","html_url":"h"}`))
		}
	}))
	t.Cleanup(srv.Close)

	recorded := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), mutations...)
	}
	return srv, recorded
}

// TestManageReleaseDelete_DryRunDoesNotMutate proves that
// `manage-release --action delete --dry-run` issues NO delete (or any other
// mutating) request: the recording server sees only reads, the command exits
// 0, and a dry-run preview is printed. This is a data-safety regression test:
// before the fix the command deleted the real release under --dry-run.
func TestManageReleaseDelete_DryRunDoesNotMutate(t *testing.T) {
	srv, recorded := newRecordingGitHubAPI(t)

	stdout, stderr, err := runCLIInEnv(t.TempDir(),
		[]string{"GITHUB_API_URL=" + srv.URL, "GITHUB_TOKEN=test-token"},
		"manage-release",
		"--action", "delete",
		"--repo", "owner/repo",
		"--environment", "prod",
		"--tag", "v1.2.3",
		"--dry-run",
	)
	if err != nil {
		t.Fatalf("dry-run manage-release delete must not fail: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	if muts := recorded(); len(muts) > 0 {
		t.Fatalf("dry-run manage-release delete issued real API mutations: %v", muts)
	}

	combined := stdout + stderr
	if !strings.Contains(combined, "Dry run") {
		t.Errorf("expected dry-run preview output, got:\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
}

// TestManageReleasePublish_DryRunDoesNotMutate proves that
// `manage-release --action publish --dry-run` issues NO publish PATCH, tag
// create, or tag delete: only reads reach the recording server, the command
// exits 0, and a dry-run preview is printed.
func TestManageReleasePublish_DryRunDoesNotMutate(t *testing.T) {
	srv, recorded := newRecordingGitHubAPI(t)

	stdout, stderr, err := runCLIInEnv(t.TempDir(),
		[]string{"GITHUB_API_URL=" + srv.URL, "GITHUB_TOKEN=test-token"},
		"manage-release",
		"--action", "publish",
		"--repo", "owner/repo",
		"--environment", "prod",
		"--sha", "abc123",
		"--tag", "v1.2.3",
		"--dry-run",
	)
	if err != nil {
		t.Fatalf("dry-run manage-release publish must not fail: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	if muts := recorded(); len(muts) > 0 {
		t.Fatalf("dry-run manage-release publish issued real API mutations: %v", muts)
	}

	combined := stdout + stderr
	if !strings.Contains(combined, "Dry run") {
		t.Errorf("expected dry-run preview output, got:\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
}

// TestBranchProtectionApply_DryRunDoesNotMutate proves that
// `branch-protection --apply --dry-run` issues NO protection PUT: the
// recording server sees no requests, the command exits 0, and a dry-run
// preview is printed. Before the fix the command PUT live branch protection
// under --dry-run.
func TestBranchProtectionApply_DryRunDoesNotMutate(t *testing.T) {
	srv, recorded := newRecordingGitHubAPI(t)

	tmpDir := t.TempDir()
	manifestPath := filepath.Join(tmpDir, "manifest.yaml")
	manifest := `ci:
  config:
    trunk_branch: main
    environments: [dev, test, prod]
  state:
    dev:
      sha: abc123
`
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o644); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}

	stdout, stderr, err := runCLIIn(tmpDir,
		"branch-protection",
		"--config", manifestPath,
		"--apply",
		"--repo", "owner/repo",
		"--token", "test-token",
		"--api-url", srv.URL,
		"--dry-run",
	)
	if err != nil {
		t.Fatalf("dry-run branch-protection --apply must not fail: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	if muts := recorded(); len(muts) > 0 {
		t.Fatalf("dry-run branch-protection --apply issued real API mutations: %v", muts)
	}

	combined := stdout + stderr
	if !strings.Contains(combined, "Dry run") {
		t.Errorf("expected dry-run preview output, got:\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
}

// TestBranchProtectionApply_AmbiguousRequiredCheckArgvRefused proves the
// argv-collision guard: pflag consumes the next token as a value-taking flag's
// value even when it starts with '-', so `--required-check --dry-run` (space
// form) silently records the switch as a context and skips it. The command
// must fail closed before any request instead of applying the wrong
// replacement set, the wrong branch or the wrong repository. The bound
// spelling --required-check=<context> is unambiguous and keeps working.
func TestBranchProtectionApply_AmbiguousRequiredCheckArgvRefused(t *testing.T) {
	srv, recorded := newRecordingGitHubAPI(t)

	manifestPath := filepath.Join(t.TempDir(), "manifest.yaml")
	manifest := `ci:
  config:
    trunk_branch: main
    environments: [dev, test, prod]
  state:
    dev:
      sha: abc123
`
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o644); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}

	// Each argv is ambiguous in the exact way the guard exists for: the token
	// after a bare --required-check is option-shaped, so pflag consumed it as
	// the context value and dropped the switch it spelled. Valid repo/token
	// inputs come first, so without the guard these runs would PUT the wrong
	// replacement set (or to the wrong repository) and exit 0. The recorded
	// server must see nothing, the process must exit non-zero, and the message
	// must point at the unambiguous = form.
	ambiguous := [][]string{
		{"--repo", "owner/repo", "--apply", "--required-check", "--dry-run"},
		{"--repo", "owner/repo", "--apply", "--required-check", "CI", "--required-check", "--dry-run=true"},
		{"--repo", "owner/repo", "--apply", "--required-check", "CI", "--required-check", "--branch=next"},
		{"--repo", "owner/repo", "--apply", "--required-check", "CI", "--required-check", "--repo=fixture/other"},
	}
	for _, extra := range ambiguous {
		stdout, stderr, err := runCLIInEnv(t.TempDir(),
			[]string{"GITHUB_API_URL=" + srv.URL, "GITHUB_TOKEN=test-token"},
			append([]string{"branch-protection", "--config", manifestPath, "--api-url", srv.URL}, extra...)...)
		if err == nil {
			t.Errorf("ambiguous argv %v must fail, got success:\nstdout:\n%s\nstderr:\n%s", extra, stdout, stderr)
		}
		if muts := recorded(); len(muts) > 0 {
			t.Errorf("ambiguous argv %v reached the API: %v", extra, muts)
		}
		if !strings.Contains(stderr, "ambiguous arguments") {
			t.Errorf("ambiguous argv %v must name the ambiguity without echoing any submitted value, got stderr:\n%s", extra, stderr)
		}
	}
}

// TestBranchProtectionApply_AmbiguousValueFlagsRefused proves the guard
// generalizes past the bare --required-check form: every value-taking switch
// (long or short) consumes the next token as its value even when that token is
// itself option-shaped, so `--output --required-check=security` silently
// renames the output file and drops that reviewed context — a partial
// replacement PUT that looks like success. Rejection must happen before any
// write or HTTP call, must leave no file behind, and the diagnostic must stay
// static: a mistyped token (here a fake token value) must never be echoed
// back. The -- token terminator and lone "-" are not ambiguous.
func TestBranchProtectionApply_AmbiguousValueFlagsRefused(t *testing.T) {
	srv, recorded := newRecordingGitHubAPI(t)

	manifestPath := filepath.Join(t.TempDir(), "manifest.yaml")
	manifest := `ci:
  config:
    trunk_branch: main
    environments: [dev, test, prod]
  state:
    dev:
      sha: abc123
`
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o644); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}

	// Each argv swallows a bound --required-check (or --dry-run) behind a
	// value-taking switch in either order. Without the guard every one of
	// these PUTs an incomplete replacement set (or targets the wrong
	// repository/branch) and exits 0.
	ambiguous := [][]string{
		{"--apply", "--required-check", "CI", "-o", "--required-check=security", "--repo", "owner/repo"},
		{"--apply", "--required-check", "CI", "--output", "--required-check=security", "--repo", "owner/repo"},
		{"--apply", "--required-check", "CI", "--repo", "--required-check=security"},
		{"--apply", "--required-check", "CI", "--branch", "--required-check=security", "--repo", "owner/repo"},
		{"--apply", "--required-check", "CI", "-c", "--required-check=security", "--repo", "owner/repo"},
		{"--apply", "--required-check", "CI", "--output", "--dry-run", "--repo", "owner/repo"},
	}
	for _, extra := range ambiguous {
		runDir := t.TempDir()
		stdout, stderr, err := runCLIInEnv(runDir,
			[]string{"GITHUB_API_URL=" + srv.URL, "GITHUB_TOKEN=test-token"},
			append([]string{"branch-protection", "--config", manifestPath, "--api-url", srv.URL}, extra...)...)
		if err == nil {
			t.Errorf("ambiguous argv %v must fail, got success:\nstdout:\n%s\nstderr:\n%s", extra, stdout, stderr)
		}
		if muts := recorded(); len(muts) > 0 {
			t.Errorf("ambiguous argv %v reached the API: %v", extra, muts)
		}
		entries, rerr := os.ReadDir(runDir)
		if rerr != nil {
			t.Fatalf("reading run directory: %v", rerr)
		}
		if len(entries) != 0 {
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Errorf("ambiguous argv %v must refuse before any file write, found %v", extra, names)
		}
	}

	// The credential-disclosure control: the same refusal with a fake token
	// value must leave that value out of both streams entirely, and the
	// explicit bound form followed by an option-shaped switch is still
	// refused (reverse order).
	const sentinel = "FAKE_SENTINEL_728"
	stdout, stderr, err := runCLIInEnv(t.TempDir(),
		[]string{"GITHUB_API_URL=" + srv.URL, "GITHUB_TOKEN=test-token"},
		"branch-protection", "--config", manifestPath, "--api-url", srv.URL,
		"--apply", "--required-check", "CI", "--repo", "owner/repo", "--token="+sentinel,
		"--required-check", "--dry-run",
	)
	if err == nil {
		t.Errorf("ambiguous argv with fake token must fail, got success:\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if muts := recorded(); len(muts) > 0 {
		t.Errorf("ambiguous argv with fake token reached the API: %v", muts)
	}
	if strings.Contains(stdout+stderr, sentinel) {
		t.Errorf("refusal diagnostics leaked the submitted token value:\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}

	// The documented stdout sentinel is not ambiguous: --output - emits to
	// stdout exactly as before the guard existed.
	emitStdout, emitStderr, err := runCLIInEnv(t.TempDir(),
		[]string{"GITHUB_API_URL=" + srv.URL, "GITHUB_TOKEN=test-token"},
		"branch-protection", "--config", manifestPath, "--output", "-",
	)
	if err != nil {
		t.Fatalf("--output - must keep emitting to stdout: %v\nstdout:\n%s\nstderr:\n%s", err, emitStdout, emitStderr)
	}
	if !strings.Contains(emitStdout, `"protection": null`) {
		t.Errorf("--output - must carry the default payload to stdout, got:\n%s", emitStdout)
	}
	if muts := recorded(); len(muts) > 0 {
		t.Errorf("emit path issued API mutations: %v", muts)
	}
}

// TestBranchProtectionApply_AmbiguousArgvBeforePositionalDiagnostics proves
// the guard's ordering contract: the ambiguity scan runs inside the Args
// check, before Cobra's positional diagnostics, and regardless of how many
// contexts parsed. The failure mode is a swallowed value, so the parsed set
// cannot decide whether to scan, and the stray positional token (here a fake
// token value) must be refused with a static diagnostic — never echoed the
// way Cobra's default NoArgs error echoes it ("unknown command ..."), and
// never with a file or request left behind.
func TestBranchProtectionApply_AmbiguousArgvBeforePositionalDiagnostics(t *testing.T) {
	srv, recorded := newRecordingGitHubAPI(t)

	manifestPath := filepath.Join(t.TempDir(), "manifest.yaml")
	manifest := `ci:
  config:
    trunk_branch: main
    environments: [dev, test, prod]
  state:
    dev:
      sha: abc123
`
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o644); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}

	const sentinel = "FAKE_SENTINEL_728"
	// Each argv leaves the sentinel as a stray positional (or as a consumed
	// option-shaped value), with valid apply inputs present so only the
	// argument guard can fail them. Before any parsed check and after a valid
	// one, with the separate and the bound token spelling: all refused before
	// any write or HTTP call, none echoing the sentinel.
	ambiguous := [][]string{
		{"--apply", "--dry-run", "--required-check", "--token", sentinel, "--repo", "owner/repo"},
		{"--apply", "--required-check", "--token", sentinel, "--repo", "owner/repo"},
		{"--apply", "--required-check", "CI", "--required-check", "--token", sentinel, "--repo", "owner/repo"},
		{"--apply", "--required-check", "CI", "--required-check", "--token=" + sentinel, "--repo", "owner/repo"},
		// A stray positional after a cleanly parsed check: the ambiguity scan
		// passes, and the positional refusal must still stay static.
		{"--apply", "--required-check", "CI", sentinel, "--repo", "owner/repo"},
	}
	for _, extra := range ambiguous {
		runDir := t.TempDir()
		stdout, stderr, err := runCLIInEnv(runDir,
			[]string{"GITHUB_API_URL=" + srv.URL, "GITHUB_TOKEN=test-token"},
			append([]string{"branch-protection", "--config", manifestPath, "--api-url", srv.URL}, extra...)...)
		if err == nil {
			t.Errorf("ambiguous argv %v must fail, got success:\nstdout:\n%s\nstderr:\n%s", extra, stdout, stderr)
		}
		if muts := recorded(); len(muts) > 0 {
			t.Errorf("ambiguous argv %v reached the API: %v", extra, muts)
		}
		if strings.Contains(stdout+stderr, sentinel) {
			t.Errorf("argv %v must be refused with a static diagnostic that never echoes the stray token:\nstdout:\n%s\nstderr:\n%s", extra, stdout, stderr)
		}
		entries, rerr := os.ReadDir(runDir)
		if rerr != nil {
			t.Fatalf("reading run directory: %v", rerr)
		}
		if len(entries) != 0 {
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Errorf("ambiguous argv %v must refuse before any file write, found %v", extra, names)
		}
	}
}

// TestBranchProtectionApply_NoCheckOutputCollisionRefused proves the guard
// runs even when zero contexts parsed: with no --required-check in play the
// old gated scan never ran, so `--apply -o --required-check=security` wrote a
// file literally named "--required-check=security" (and emit-only exited 0
// having written it) before the apply refusal. The scan now refuses every
// such collision — emit, apply and dry-run modes, short and long output
// spellings — before any write or HTTP call.
func TestBranchProtectionApply_NoCheckOutputCollisionRefused(t *testing.T) {
	srv, recorded := newRecordingGitHubAPI(t)

	manifestPath := filepath.Join(t.TempDir(), "manifest.yaml")
	manifest := `ci:
  config:
    trunk_branch: main
    environments: [dev, test, prod]
  state:
    dev:
      sha: abc123
`
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o644); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}

	// No --required-check parses in any of these: the swallowed bound check is
	// the output value itself. Without the unconditional scan the apply cases
	// wrote the payload to that literal path before refusing, and the
	// emit-only case exited 0.
	collisions := [][]string{
		{"--output", "--required-check=security", "--repo", "owner/repo"},
		{"-o", "--required-check=security", "--repo", "owner/repo"},
		{"--apply", "--token", "test-token", "--repo", "owner/repo", "--output", "--required-check=security"},
		{"--apply", "--token", "test-token", "--repo", "owner/repo", "-o", "--required-check=security"},
		{"--apply", "--dry-run", "--token", "test-token", "--repo", "owner/repo", "--output", "--required-check=security"},
	}
	for _, extra := range collisions {
		runDir := t.TempDir()
		stdout, stderr, err := runCLIInEnv(runDir,
			[]string{"GITHUB_API_URL=" + srv.URL, "GITHUB_TOKEN=test-token"},
			append([]string{"branch-protection", "--config", manifestPath, "--api-url", srv.URL}, extra...)...)
		if err == nil {
			t.Errorf("output collision %v must fail, got success:\nstdout:\n%s\nstderr:\n%s", extra, stdout, stderr)
		}
		if muts := recorded(); len(muts) > 0 {
			t.Errorf("output collision %v reached the API: %v", extra, muts)
		}
		entries, rerr := os.ReadDir(runDir)
		if rerr != nil {
			t.Fatalf("reading run directory: %v", rerr)
		}
		if len(entries) != 0 {
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Errorf("output collision %v must refuse before any file write, found %v", extra, names)
		}
	}
}

// TestBranchProtectionApply_BoundRequiredCheckFormStillApplies proves the
// guard keeps the unambiguous bound form working end to end: two
// --required-check=<context> flags apply exactly those contexts, and an
// ordinary --dry-run still previews without error.
func TestBranchProtectionApply_BoundRequiredCheckFormStillApplies(t *testing.T) {
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading request body: %v", err)
		}
		gotBody = body
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"url":"u"}`))
	}))
	defer srv.Close()

	manifestPath := filepath.Join(t.TempDir(), "manifest.yaml")
	manifest := `ci:
  config:
    trunk_branch: main
    environments: [dev, test, prod]
  state:
    dev:
      sha: abc123
`
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o644); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}

	stdout, stderr, err := runCLIInEnv(t.TempDir(),
		[]string{"GITHUB_API_URL=" + srv.URL, "GITHUB_TOKEN=test-token"},
		"branch-protection", "--config", manifestPath,
		// The bound spelling is unambiguous even for a context that genuinely
		// begins with '-': --prefix must survive into the exact PUT body
		// alongside ordinary names, never be treated as a switch.
		"--apply", "--required-check=--prefix", "--required-check=ci/validate", "--required-check=e2e/integration",
		"--repo", "owner/repo", "--api-url", srv.URL,
	)
	if err != nil {
		t.Fatalf("bound-form apply must succeed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	var sent struct {
		RequiredStatusChecks struct {
			Contexts []string `json:"contexts"`
		} `json:"required_status_checks"`
	}
	if err := json.Unmarshal(gotBody, &sent); err != nil {
		t.Fatalf("decoding PUT body: %v\nbody:\n%s", err, gotBody)
	}
	// BuildReviewed deduplicates and sorts; '-' sorts before alphanumerics.
	want := []string{"--prefix", "ci/validate", "e2e/integration"}
	if !reflect.DeepEqual(want, sent.RequiredStatusChecks.Contexts) {
		t.Errorf("applied contexts mismatch:\nwant: %v\ngot:  %v", want, sent.RequiredStatusChecks.Contexts)
	}

	// The ordinary dry-run control: unchanged behavior with a bound form.
	srv2, recorded2 := newRecordingGitHubAPI(t)
	stdout, stderr, err = runCLIInEnv(t.TempDir(),
		[]string{"GITHUB_API_URL=" + srv2.URL, "GITHUB_TOKEN=test-token"},
		"branch-protection", "--config", manifestPath,
		"--apply", "--required-check=ci/validate", "--api-url", srv2.URL, "--repo", "owner/repo", "--dry-run",
	)
	if err != nil {
		t.Fatalf("bound-form dry-run must not fail: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if muts := recorded2(); len(muts) > 0 {
		t.Fatalf("bound-form dry-run issued real API mutations: %v", muts)
	}
	if !strings.Contains(stdout+stderr, "Dry run") {
		t.Errorf("expected dry-run preview output, got:\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
}

// TestBranchProtectionApply_AmbiguousArgvBeforeVerbRefused proves the guard
// covers the tokens an operator writes BEFORE the subcommand name. Cobra
// hands those flags to this command's parser too, so `cascade --required-check
// --dry-run branch-protection --apply` is parsed by this flag set exactly like
// the post-verb spelling: pflag consumes --dry-run as the context and the
// apply PUTs the wrong replacement set. The refusal must happen before any
// write or HTTP call, in both orderings, and must never echo a mistyped
// token-shaped value. A pre-verb bound spelling stays valid.
func TestBranchProtectionApply_AmbiguousArgvBeforeVerbRefused(t *testing.T) {
	srv, recorded := newRecordingGitHubAPI(t)

	manifestPath := filepath.Join(t.TempDir(), "manifest.yaml")
	manifest := `ci:
  config:
    trunk_branch: main
    environments: [dev, test, prod]
  state:
    dev:
      sha: abc123
`
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o644); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}

	const sentinel = "FAKE_SENTINEL_728"
	// Pre-verb ambiguous pairs: the option-shaped token after a value-taking
	// switch is consumed as its value before the verb is ever reached. The
	// last case writes the root-level --dry-run boolean before the verb, which
	// is a legitimate root flag — as a control it must keep working.
	ambiguous := [][]string{
		{"--required-check", "--dry-run", "branch-protection", "--config", manifestPath, "--api-url", srv.URL, "--apply", "--repo", "owner/repo"},
		{"-o", "--required-check=security", "branch-protection", "--config", manifestPath, "--api-url", srv.URL, "--apply", "--required-check", "ci", "--repo", "owner/repo"},
		{"--required-check", "--token=" + sentinel, "branch-protection", "--config", manifestPath, "--api-url", srv.URL, "--apply", "--repo", "owner/repo"},
	}
	for _, extra := range ambiguous {
		runDir := t.TempDir()
		stdout, stderr, err := runCLIInEnv(runDir,
			[]string{"GITHUB_API_URL=" + srv.URL, "GITHUB_TOKEN=test-token"},
			extra...)
		if err == nil {
			t.Errorf("pre-verb ambiguous argv %v must fail, got success:\nstdout:\n%s\nstderr:\n%s", extra, stdout, stderr)
		}
		if muts := recorded(); len(muts) > 0 {
			t.Errorf("pre-verb ambiguous argv %v reached the API: %v", extra, muts)
		}
		if strings.Contains(stdout+stderr, sentinel) {
			t.Errorf("argv %v must be refused with a static diagnostic that never echoes the stray token:\nstdout:\n%s\nstderr:\n%s", extra, stdout, stderr)
		}
		entries, rerr := os.ReadDir(runDir)
		if rerr != nil {
			t.Fatalf("reading run directory: %v", rerr)
		}
		if len(entries) != 0 {
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Errorf("pre-verb ambiguous argv %v must refuse before any file write, found %v", extra, names)
		}
	}

	// Valid pre-verb bound spelling: both contexts apply exactly as spelled.
	var gotBody []byte
	applySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			body, rerr := io.ReadAll(r.Body)
			if rerr != nil {
				t.Errorf("reading PUT body: %v", rerr)
			}
			gotBody = body
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"url":"u"}`))
	}))
	defer applySrv.Close()
	_, _, applyErr := runCLIInEnv(t.TempDir(),
		[]string{"GITHUB_API_URL=" + applySrv.URL, "GITHUB_TOKEN=test-token"},
		"--required-check=security", "branch-protection", "--config", manifestPath,
		"--api-url", applySrv.URL, "--apply", "--required-check", "ci", "--repo", "owner/repo",
	)
	if applyErr != nil {
		t.Fatalf("pre-verb bound check must keep applying: %v", applyErr)
	}
	var sent struct {
		RequiredStatusChecks struct {
			Contexts []string `json:"contexts"`
		} `json:"required_status_checks"`
	}
	if err := json.Unmarshal(gotBody, &sent); err != nil {
		t.Fatalf("decoding PUT body: %v\nbody:\n%s", err, gotBody)
	}
	want := []string{"ci", "security"}
	if !reflect.DeepEqual(want, sent.RequiredStatusChecks.Contexts) {
		t.Errorf("pre-verb bound contexts mismatch:\nwant: %v\ngot:  %v", want, sent.RequiredStatusChecks.Contexts)
	}

	// Root boolean flags before the verb are not value takers: --dry-run must
	// still reach the command as a preview, not be swallowed as a context.
	previewSrv, previewRecorded := newRecordingGitHubAPI(t)
	previewOut, previewErrOut, previewErr := runCLIInEnv(t.TempDir(),
		[]string{"GITHUB_API_URL=" + previewSrv.URL, "GITHUB_TOKEN=test-token"},
		"--dry-run", "branch-protection", "--config", manifestPath,
		"--api-url", previewSrv.URL, "--apply", "--required-check=ci", "--repo", "owner/repo",
	)
	if previewErr != nil {
		t.Fatalf("root --dry-run before the verb must keep previewing: %v\nstdout:\n%s\nstderr:\n%s", previewErr, previewOut, previewErrOut)
	}
	if muts := previewRecorded(); len(muts) > 0 {
		t.Errorf("root --dry-run preview issued real API mutations: %v", muts)
	}
	if !strings.Contains(previewOut+previewErrOut, "Dry run") {
		t.Errorf("expected dry-run preview output, got:\nstdout:\n%s\nstderr:\n%s", previewOut, previewErrOut)
	}
}

// byte-identical, no commit or push is attempted (the temp dir is not a git
// repo, so a leaked mutation fails loudly), and the dry-run preview prints.
// The gate exists in the command; this test is what keeps it from being
// deleted silently.
func TestPromoteFinalize_DryRunDoesNotMutateState(t *testing.T) {
	tmpDir := t.TempDir()
	manifestPath := filepath.Join(tmpDir, "manifest.yaml")
	manifest := `ci:
  config:
    trunk_branch: main
    environments: [dev, test, prod]
  state:
    dev:
      sha: abc123
      version: v1.0.0-rc.0
`
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o644); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}
	before, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("reading manifest: %v", err)
	}

	stdout, stderr, err := runCLIIn(tmpDir,
		"promote", "finalize",
		"--config", manifestPath,
		"--promotion-result", `{"success":true,"final_env":"dev","promotions":[{"environment":"dev","version":"v1.2.3","sha":"abc123"}]}`,
		"--commit-push",
		"--dry-run",
	)
	if err != nil {
		t.Fatalf("dry-run promote finalize must not fail: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	after, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("re-reading manifest: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("dry-run promote finalize mutated the manifest on disk:\nbefore:\n%s\nafter:\n%s", before, after)
	}

	combined := stdout + stderr
	if !strings.Contains(combined, "Dry run") {
		t.Errorf("expected dry-run preview output, got:\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
}
