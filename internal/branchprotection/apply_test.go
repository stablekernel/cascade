package branchprotection

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stablekernel/cascade/internal/config"
	"github.com/stablekernel/cascade/internal/globals"
)

// parseManifest parses the manifest at path so a test can compare the applied
// body against BuildReviewed's output for the same config.
func parseManifest(t *testing.T, path string) *config.TrunkConfig {
	t.Helper()
	cfg, err := config.ParseWithKey(path, config.DefaultManifestKey)
	require.NoError(t, err)
	return cfg
}

// TestReviewedProtection_PutsReviewedBody is the faithful hermetic proof of the
// reconciled apply path: with an explicit operator-reviewed complete
// replacement set, the REAL command hits the exact branch-protection endpoint
// with the Bearer token, sends only the .protection object (never the
// operator_todo guidance), carries the retained defaults and the exact
// contexts, and honors --api-url.
//
// The act+gitea e2e harness cannot host this. Gitea does not implement GitHub's
// PUT /repos/{owner}/{repo}/branches/{branch}/protection; its branch-protection
// API is a different endpoint and JSON shape (/api/v1/repos/{owner}/{repo}/
// branch_protections). The same divergence is already acknowledged in the release
// package's isGitHubHost helper. So this mock-server integration test, not an act
// scenario, is the correct hermetic coverage for the apply.
func TestReviewedProtection_PutsReviewedBody(t *testing.T) {
	manifest := writeManifest(t)

	var (
		gotMethod string
		gotPath   string
		gotAuth   string
		gotAccept string
		gotBody   []byte
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		gotBody = body
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"url":"https://example/protection"}`))
	}))
	defer srv.Close()

	cmd := NewCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{
		"--config", manifest,
		"--apply",
		"--required-check", "ci/orchestrate",
		"--required-check", "e2e / integration",
		"--token", "scoped-pat",
		"--repo", "octo/repo",
		"--branch", "main",
		"--api-url", srv.URL,
	})
	require.NoError(t, cmd.Execute())

	// Correct verb and endpoint.
	assert.Equal(t, http.MethodPut, gotMethod)
	assert.Equal(t, "/repos/octo/repo/branches/main/protection", gotPath)

	// Scoped token is sent as a Bearer credential.
	assert.Equal(t, "Bearer scoped-pat", gotAuth)
	assert.Equal(t, "application/vnd.github+json", gotAccept)

	// The request body is exactly the reviewed Protection object, never the
	// wrapper or the operator_todo guidance. Unmarshaling into the strict
	// Protection type and re-comparing against BuildReviewed proves shape and
	// content, including the exact supplied contexts and the retained defaults.
	var sentProtection Protection
	require.NoError(t, json.Unmarshal(gotBody, &sentProtection))

	cfg := parseManifest(t, manifest)
	want, err := BuildReviewed(cfg, "main", []string{"ci/orchestrate", "e2e / integration"})
	require.NoError(t, err)
	assert.Equal(t, *want.Protection, sentProtection)

	// The guidance key must not leak into the PUT body.
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(gotBody, &raw))
	assert.NotContains(t, raw, "operator_todo")
	assert.Contains(t, raw, "required_status_checks")

	// Confirmation is printed; the JSON wrapper is not dumped to stdout on apply.
	assert.Contains(t, out.String(), "applied branch protection to octo/repo/branches/main")
	assert.NotContains(t, out.String(), "operator_todo")
}

// TestReviewedProtection_EmitMatchesTheAppliedBody proves the emitted reviewed
// payload and the body the apply PUTs agree, without routing either side
// through the payload builder: the emission (stdout and --output) is decoded as
// an independent JSON document, the fake GitHub's captured PUT body is decoded
// the same way, and the two are compared to each other and to a literal two
// context expectation. An apply path that dropped or rewrote a reviewed context
// (for example truncating the replacement set when --output is also set) fails
// here even though the emission and the builder still agree with each other.
func TestReviewedProtection_EmitMatchesTheAppliedBody(t *testing.T) {
	manifest := writeManifest(t)

	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		gotBody = body
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"url":"https://example/protection"}`))
	}))
	defer srv.Close()

	// Fresh command per invocation: emit to stdout, emit to --output, then apply
	// with --output also set, so the apply+output path is the one under test.
	run := func(extra ...string) string {
		cmd := NewCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(append([]string{
			"--config", manifest,
			"--required-check", "ci",
			"--required-check", "e2e",
		}, extra...))
		require.NoError(t, cmd.Execute())
		return out.String()
	}

	emitted := run()
	outPath := filepath.Join(t.TempDir(), "payload.json")
	run("--output", outPath)
	file, err := os.ReadFile(outPath)
	require.NoError(t, err)
	// A fresh path for the combined run: reusing outPath would let a skipped
	// apply-mode write hide behind the emit-only record above, since that file
	// already holds a complete wrapper. Only a write performed by THIS
	// combined run can satisfy the after-apply read below.
	combinedPath := filepath.Join(t.TempDir(), "combined.json")
	applied := run("--output", combinedPath, "--apply", "--token", "scoped-pat", "--repo", "octo/repo", "--branch", "main", "--api-url", srv.URL)
	require.Contains(t, applied, "applied branch protection", "the apply must have completed")

	require.NotEmpty(t, gotBody, "the apply must have sent a body")

	// Independent decode of all three documents: no payload builder involved.
	// The PUT body is the bare protection object; the emission is the wrapper
	// whose "protection" member is that object.
	var emittedWrapper, fileWrapper map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(emitted), &emittedWrapper))
	require.NoError(t, json.Unmarshal(file, &fileWrapper))
	var emittedProtection, fileProtection, putBody any
	require.NoError(t, json.Unmarshal(emittedWrapper["protection"], &emittedProtection))
	require.NoError(t, json.Unmarshal(fileWrapper["protection"], &fileProtection))
	require.NoError(t, json.Unmarshal(gotBody, &putBody))

	// The applied body is exactly the reviewed protection the operator could
	// have read on stdout or in the output file before applying.
	assert.Equal(t, emittedProtection, putBody,
		"the PUT body must be exactly the protection the emission showed")
	assert.Equal(t, fileProtection, putBody,
		"the --output record must be exactly the protection the apply sent")

	// Re-read the combined-mode record AFTER the apply from the path only the
	// combined run wrote: --apply --output writes the file too, so a skipped or
	// emptied rewrite on that path (for example an emptied wrapper) must fail
	// here, not hide behind the pre-apply emit-only record.
	afterApply, err := os.ReadFile(combinedPath)
	require.NoError(t, err)
	var afterWrapper map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(afterApply, &afterWrapper))
	var afterProtection any
	require.NoError(t, json.Unmarshal(afterWrapper["protection"], &afterProtection))
	assert.Equal(t, putBody, afterProtection,
		"the --output record after apply must still be exactly the protection the apply sent")

	// The guidance key must not leak into the PUT body.
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(gotBody, &raw))
	assert.NotContains(t, raw, "operator_todo")
	assert.Contains(t, raw, "required_status_checks")

	// The two literal reviewed contexts survive to the API unchanged: no
	// truncation, no reordering beyond the sorted emission, no rewriting.
	var sent struct {
		RequiredStatusChecks struct {
			Contexts []string `json:"contexts"`
		} `json:"required_status_checks"`
	}
	require.NoError(t, json.Unmarshal(gotBody, &sent))
	assert.Equal(t, []string{"ci", "e2e"}, sent.RequiredStatusChecks.Contexts,
		"the applied replacement set must carry both reviewed contexts exactly")
}

// TestCommand_Apply_WithoutReconciliationRefusedBeforeHTTP proves the #728
// refusal: --apply with token, repository and even an --output file available,
// but no --required-check, is refused before any network call and the emitted
// file carries "protection": null.
func TestCommand_Apply_WithoutReconciliationRefusedBeforeHTTP(t *testing.T) {
	manifest := writeManifest(t)
	outPath := t.TempDir() + "/payload.json"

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
		"--token", "scoped-pat",
		"--repo", "octo/repo",
		"--api-url", srv.URL,
		"--output", outPath,
	})

	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "refuses to change branch protection")
	assert.Contains(t, err.Error(), "--required-check")
	assert.Zero(t, requests, "an unreconciled apply must not reach the API")

	data, err := os.ReadFile(outPath)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"protection": null`, "the operator's record must show no body was applied")
}

// TestCommand_Apply_DryRunWouldRefuseWithoutReconciliation proves the dry-run
// preview stays successful and no-write when unreconciled, and says the real
// apply would refuse.
func TestCommand_Apply_DryRunWouldRefuseWithoutReconciliation(t *testing.T) {
	manifest := writeManifest(t)

	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// --dry-run is a root-command global flag, so set the package gate the same
	// way the global flag handler does.
	globals.SetDryRun(true)
	t.Cleanup(func() { globals.SetDryRun(false) })

	cmd := NewCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{
		"--config", manifest,
		"--apply",
		"--token", "scoped-pat",
		"--repo", "octo/repo",
		"--api-url", srv.URL,
	})
	require.NoError(t, cmd.Execute(), "the dry-run preview must not fail")

	assert.Zero(t, requests)
	assert.Contains(t, out.String(), "Dry run")
	assert.Contains(t, out.String(), "would refuse")
}

// TestCommand_Apply_DryRunWithReconciliationPreviewsPUT proves a reconciled
// dry-run previews the exact PUT target without sending it.
func TestCommand_Apply_DryRunWithReconciliationPreviewsPUT(t *testing.T) {
	manifest := writeManifest(t)

	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// --dry-run is a root-command global flag, so set the package gate the same
	// way the global flag handler does.
	globals.SetDryRun(true)
	t.Cleanup(func() { globals.SetDryRun(false) })

	cmd := NewCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{
		"--config", manifest,
		"--apply",
		"--required-check", "ci/orchestrate",
		"--token", "scoped-pat",
		"--repo", "octo/repo",
		"--api-url", srv.URL,
	})
	require.NoError(t, cmd.Execute())

	assert.Zero(t, requests)
	assert.Contains(t, out.String(), "Dry run")
	assert.Contains(t, out.String(), "octo/repo/branches/main")
	assert.NotContains(t, out.String(), "would refuse")
}

// TestCommand_Apply_SurfacesForbidden proves a 403 from an under-scoped token is
// surfaced as an error that includes the status and GitHub's own message, rather
// than being swallowed.
func TestCommand_Apply_SurfacesForbidden(t *testing.T) {
	manifest := writeManifest(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"Resource not accessible by personal access token"}`))
	}))
	defer srv.Close()

	cmd := NewCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{
		"--config", manifest,
		"--apply",
		"--required-check", "ci/orchestrate",
		"--token", "under-scoped",
		"--repo", "octo/repo",
		"--api-url", srv.URL,
	})

	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "403")
	assert.Contains(t, err.Error(), "Resource not accessible")
}

// TestCommand_Apply_RequiresToken proves the apply fails fast with a usage error
// when no token is available, before any network call.
func TestCommand_Apply_RequiresToken(t *testing.T) {
	manifest := writeManifest(t)
	t.Setenv("GITHUB_TOKEN", "")

	cmd := NewCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{
		"--config", manifest,
		"--apply",
		"--required-check", "ci/orchestrate",
		"--repo", "octo/repo",
		"--api-url", "http://127.0.0.1:0",
	})

	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--apply requires a token")
}

// TestCommand_Apply_RequiresRepo proves the apply fails fast with a usage error
// when no repository is available, before any network call.
func TestCommand_Apply_RequiresRepo(t *testing.T) {
	manifest := writeManifest(t)
	t.Setenv("GITHUB_REPOSITORY", "")

	cmd := NewCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{
		"--config", manifest,
		"--apply",
		"--required-check", "ci/orchestrate",
		"--token", "scoped-pat",
		"--api-url", "http://127.0.0.1:0",
	})

	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--apply requires a repository")
}

// TestCommand_NoApply_MakesNoRequest proves the default path is unchanged: with no
// --apply flag cascade emits the JSON wrapper to stdout and never calls the API,
// even when an --api-url is provided. The default payload recommends no body.
func TestCommand_NoApply_MakesNoRequest(t *testing.T) {
	manifest := writeManifest(t)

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
	cmd.SetArgs([]string{"--config", manifest, "--api-url", srv.URL})
	require.NoError(t, cmd.Execute())

	assert.False(t, called, "default path must not call the API")

	var p Payload
	require.NoError(t, json.Unmarshal(out.Bytes(), &p))
	assert.Nil(t, p.Protection, "the default payload must recommend no body")
	assert.Contains(t, p.OperatorTodo.Note, "--required-check")
}

// TestCommand_RequiredCheckFlagShapesContexts drives the REAL command with
// repeated --required-check flags and proves exact names are preserved (no
// comma splitting, no trimming), exact duplicates collapse, and the emitted
// order is sorted.
func TestCommand_RequiredCheckFlagShapesContexts(t *testing.T) {
	manifest := writeManifest(t)

	cmd := NewCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{
		"--config", manifest,
		"--required-check", "zeta/check",
		"--required-check", "ci/orchestrate",
		"--required-check", "zeta/check",
	})
	require.NoError(t, cmd.Execute())

	var p Payload
	require.NoError(t, json.Unmarshal(out.Bytes(), &p))
	require.NotNil(t, p.Protection)
	assert.Equal(t, []string{"ci/orchestrate", "zeta/check"}, p.Protection.RequiredStatusChecks.Contexts)
}

// TestCommand_RequiredCheckFlag_RefusesBlankAndPlaceholder proves the flag path
// refuses blank and placeholder entries with a usage error.
func TestCommand_RequiredCheckFlag_RefusesBlankAndPlaceholder(t *testing.T) {
	for _, bad := range []string{"", "   ", "Build (app) / <inner-job>"} {
		manifest := writeManifest(t)

		cmd := NewCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{"--config", manifest, "--required-check", bad})

		err := cmd.Execute()
		assert.Error(t, err, "context %q must be refused", bad)
		assert.Contains(t, err.Error(), "required-check")
	}
}

// TestApplier_RefusesEmptyContexts proves the PUT boundary guard: an applicable
// body with no required status checks would silently drop every existing
// requirement on the branch, so the applier refuses before any HTTP even when
// called directly.
func TestApplier_RefusesEmptyContexts(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	err := newApplier(srv.URL, "test-token").apply(context.Background(), "owner/repo", "main", Protection{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no required status checks")
	assert.Contains(t, err.Error(), "--required-check")
	assert.Zero(t, requests, "an empty replacement set must never reach the API")
}
