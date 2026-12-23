package branchprotection

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// minimalManifest is a hand-written manifest with validate, two builds, and a
// deploy so the integration path exercises the full config surface end to end.
const minimalManifest = `ci:
  config:
    trunk_branch: main
    environments:
      - staging
      - production
    validate:
      workflow: .github/workflows/validate.yaml
    builds:
      - name: app
        workflow: .github/workflows/build.yaml
    deploys:
      - name: services
        workflow: .github/workflows/deploy.yaml
`

// writeManifest writes minimalManifest into a temp .github/manifest.yaml and
// returns its path.
func writeManifest(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	ghDir := filepath.Join(dir, ".github")
	require.NoError(t, os.MkdirAll(ghDir, 0o755))
	path := filepath.Join(ghDir, "manifest.yaml")
	require.NoError(t, os.WriteFile(path, []byte(minimalManifest), 0o644))
	return path
}

// runBranchProtection runs the REAL branch-protection command with args and
// returns stdout.
func runBranchProtection(t *testing.T, args ...string) string {
	t.Helper()
	cmd := NewCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	require.NoError(t, cmd.Execute())
	return out.String()
}

// TestCommand_EmitsNullProtectionByDefault runs the REAL branch-protection
// command against a temp manifest and asserts the default emission recommends
// no body: "protection" is null, no generator job name or placeholder leaks
// into the output, and the guidance names the reconciliation flag and the
// no-apply condition.
//
// This change emits no workflow and no schema field, so a Docker e2e/scenarios
// scenario (testcontainers + gitea + act over committed workflow fixtures) does
// not fit. This Go integration test follows the verify_clean_test.go precedent of
// driving the real command path instead.
func TestCommand_EmitsNullProtectionByDefault(t *testing.T) {
	path := writeManifest(t)

	out := runBranchProtection(t, "--config", path)

	var p Payload
	require.NoError(t, json.Unmarshal([]byte(out), &p))
	assert.Nil(t, p.Protection, "default payload must recommend no body")
	assert.NotNil(t, p.OperatorTodo.CompleteTheseContexts)
	assert.Empty(t, p.OperatorTodo.CompleteTheseContexts)

	// No generator job name may appear anywhere in the default emission: not as
	// a required context, not as a completion placeholder.
	assert.NotContains(t, out, "Setup")
	assert.NotContains(t, out, "Finalize")
	assert.NotContains(t, out, "Build (app)")
	assert.NotContains(t, out, innerJobPlaceholder)

	// The guidance must not suggest piping the (null) template into a PUT.
	assert.NotContains(t, out, "jq .protection")
	assert.Contains(t, p.OperatorTodo.Note, "--required-check")
	assert.Contains(t, p.OperatorTodo.Note, "refuse")
}

// TestCommand_RequiredCheckEmitsApplicableBody proves the reconciled emission:
// with an explicit complete replacement set the command emits a real body whose
// contexts are the operator's exact names, and whose defaults ride along for
// review.
func TestCommand_RequiredCheckEmitsApplicableBody(t *testing.T) {
	path := writeManifest(t)

	out := runBranchProtection(t, "--config", path, "--required-check", "ci/orchestrate")

	var p Payload
	require.NoError(t, json.Unmarshal([]byte(out), &p))
	require.NotNil(t, p.Protection)
	assert.Equal(t, []string{"ci/orchestrate"}, p.Protection.RequiredStatusChecks.Contexts)
	assert.True(t, p.Protection.EnforceAdmins)
	assert.Equal(t, 1, p.Protection.RequiredPullRequestReviews.RequiredApprovingReviewCount)
	assert.Contains(t, p.OperatorTodo.Note, "replace")
}

// TestCommand_WritesToOutputFile confirms --output writes the payload to a file,
// in both the default and the reviewed mode.
func TestCommand_WritesToOutputFile(t *testing.T) {
	path := writeManifest(t)
	outPath := filepath.Join(t.TempDir(), "branch-protection.json")

	runBranchProtection(t, "--config", path, "--output", outPath)
	data, err := os.ReadFile(outPath)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"protection": null`)

	reviewedPath := filepath.Join(t.TempDir(), "reviewed.json")
	runBranchProtection(t, "--config", path, "--output", reviewedPath, "--required-check", "ci/orchestrate")
	reviewed, err := os.ReadFile(reviewedPath)
	require.NoError(t, err)
	assert.Contains(t, string(reviewed), `"required_status_checks"`)
	assert.True(t, strings.HasSuffix(string(reviewed), "}\n"), "exactly one trailing newline")
}

// TestCommand_RejectsStrayArguments proves positional arguments are refused.
// Cobra's default argument policy silently ignores extras, so the plausible
// spelling `--required-check ci e2e` would apply a replacement set containing
// only `ci` — a dropped requirement that looks like success. The custom Args
// guard refuses them with a static diagnostic: it must not echo the stray
// token (which may be a mistyped secret) the way Cobra's default NoArgs error
// does, and the ambiguity scan runs before these positional diagnostics so a
// swallowed value is never the thing the diagnostic names. The apply-shaped
// cases carry a valid token, repository and recording server, so argument
// rejection is the ONLY thing that can fail them: if the no-arguments guard
// were bypassed on the apply path, the apply would proceed to a real PUT and
// both the error and the zero-request assertions fail.
func TestCommand_RejectsStrayArguments(t *testing.T) {
	manifest := writeManifest(t)

	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	for _, stray := range [][]string{
		// the dropped-requirement spelling, with everything --apply needs except
		// clean arguments
		{"--apply", "--required-check", "ci", "e2e", "--token", "scoped-pat", "--repo", "octo/repo"},
		{"--required-check", "ci", "e2e"},          // same shape, emit mode
		{"unrelated", "--config", manifest},        // leading positional
		{"--config", manifest, "extra-positional"}, // trailing positional
	} {
		cmd := NewCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(append([]string{"--config", manifest, "--api-url", srv.URL}, stray...))
		err := cmd.Execute()
		assert.Error(t, err, "stray arguments %v must be refused", stray)
		assert.ErrorContainsf(t, err, "unexpected positional arguments",
			"stray arguments %v must be rejected by the argument guard itself with a static diagnostic, not by an unrelated validation failure", stray)
	}
	assert.Zero(t, requests, "no refused invocation may reach the API")
}

// TestCommand_Apply_RejectsInvalidUTF8ContextBeforeHTTP proves a context that
// is not valid UTF-8 never reaches the API: a later JSON encode would silently
// rewrite the invalid bytes (U+FFFD), so the applied name would not match the
// reviewed name. The refusal happens at the payload seam, before any request.
func TestCommand_Apply_RejectsInvalidUTF8ContextBeforeHTTP(t *testing.T) {
	manifest := writeManifest(t)

	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cmd := NewCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{
		"--config", manifest,
		"--apply",
		"--required-check", "test\xff",
		"--token", "scoped-pat",
		"--repo", "octo/repo",
		"--api-url", srv.URL,
	})

	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "UTF-8")
	assert.Zero(t, requests, "an invalid-UTF-8 context must not reach the API")
}
