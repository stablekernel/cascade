package branchprotection

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// minimalManifest is a hand-written manifest with validate, two builds, and a
// deploy so the integration path exercises the report end to end.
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

// TestCommand_EmitsAdvisoryReport runs the REAL branch-protection command
// against a temp manifest, captures stdout, and asserts the emitted JSON parses
// with a null protection body.
//
// This change emits no workflow and no schema field, so a Docker e2e/scenarios
// scenario (testcontainers + gitea + act over committed workflow fixtures) does
// not fit. This Go integration test follows the verify_clean_test.go precedent of
// driving the real command path instead.
func TestCommand_EmitsAdvisoryReport(t *testing.T) {
	path := writeManifest(t)

	cmd := NewCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--config", path})
	require.NoError(t, cmd.Execute())

	var p Payload
	require.NoError(t, json.Unmarshal(out.Bytes(), &p))
	assert.Nil(t, p.Protection)
	assert.NotEmpty(t, p.OperatorTodo.Note)

	var generic map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(out.Bytes(), &generic))
	assert.Equal(t, "null", string(generic["protection"]),
		"protection must be present as a literal null, never an object")
}

// TestCommand_WritesToOutputFile confirms --output writes the report to a file.
func TestCommand_WritesToOutputFile(t *testing.T) {
	path := writeManifest(t)
	outPath := filepath.Join(t.TempDir(), "branch-protection.json")

	cmd := NewCommand()
	cmd.SetArgs([]string{"--config", path, "--output", outPath})
	require.NoError(t, cmd.Execute())

	data, err := os.ReadFile(outPath)
	require.NoError(t, err)

	var p Payload
	require.NoError(t, json.Unmarshal(data, &p))
	assert.Nil(t, p.Protection)
}

// TestCommand_ApplyRefused proves the legacy --apply flag exits nonzero with
// migration guidance, before any output, file write, token read or network call.
// The token value must never appear in any output.
func TestCommand_ApplyRefused(t *testing.T) {
	const secret = "super-secret-token-value"

	manifest := writeManifest(t)
	outPath := filepath.Join(t.TempDir(), "branch-protection.json")

	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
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
		"--token", secret,
		"--repo", "octo/repo",
		"--branch", "main",
		"--api-url", srv.URL,
		"--output", outPath,
	})
	err := cmd.Execute()
	require.Error(t, err, "the removed apply mode must be refused")

	assert.False(t, called, "the refusal must happen before any network call")

	// No JSON payload was emitted to stdout and no file was written: the refusal
	// precedes the report, so a caller cannot mistake the run for a success.
	assert.NotContains(t, out.String(), `"protection"`)
	_, statErr := os.Stat(outPath)
	assert.True(t, os.IsNotExist(statErr), "refusal must precede any file write")

	// Migration guidance is actionable; the secret is never echoed.
	assert.Contains(t, err.Error(), "--apply")
	assert.Contains(t, err.Error(), "removed")
	assert.NotContains(t, out.String()+err.Error(), secret)
}

// TestCommand_NoApply_MakesNoRequest proves the default path is advisory: with
// no --apply flag cascade emits the JSON wrapper to stdout and never calls the
// API, even when the legacy --api-url flag is provided.
func TestCommand_NoApply_MakesNoRequest(t *testing.T) {
	manifest := writeManifest(t)

	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	const secret = "ambient-secret-token"
	t.Setenv("GITHUB_TOKEN", secret)

	cmd := NewCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--config", manifest, "--api-url", srv.URL})
	require.NoError(t, cmd.Execute())

	assert.False(t, called, "default path must not call the API")

	var p Payload
	require.NoError(t, json.Unmarshal(out.Bytes(), &p))
	assert.Nil(t, p.Protection)
	assert.NotContains(t, out.String(), secret,
		"an ambient token must never be read or echoed by the advisory path")
}
