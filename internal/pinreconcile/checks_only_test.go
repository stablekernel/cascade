package pinreconcile

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeChecksOnlyReconcileRepo lays out a checks-only repo: the manifest sets
// checks_only with one enabled lane and carries a stale checkout pin, so an
// adoption would be relevant and the regenerate step would have real work.
func writeChecksOnlyReconcileRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, ".github", "workflows", "build.yaml"),
		[]byte("name: Build\non:\n  workflow_call:\n"), 0o644))

	manifest := "ci:\n" +
		"  config:\n" +
		"    trunk_branch: main\n" +
		"    checks_only: true\n" +
		"    cli_version: v9.9.9-local\n" +
		"    pin_mode: sha\n" +
		"    action_pins:\n" +
		"      actions/checkout: " + testOldCheckoutSHA + " # v5.0.0\n" +
		"    validate_check:\n" +
		"      enabled: true\n"
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, ".github", "manifest.yaml"), []byte(manifest), 0o644))
	return dir
}

// TestRun_RefusesChecksOnlyManifest pins the ownership boundary: a checks-only
// manifest installs no writer set, so the regenerate step behind reconcile has
// nothing legitimate to update. Adopting a pin would rewrite the manifest and
// then regenerate through the raw write path, bypassing the checks-only
// ownership preflight and clobbering a retained callback that
// generate-workflow itself refuses to touch. Refuse before the manifest is
// mutated; the read-only --check detector is a separate mode and stays
// available.
func TestRun_RefusesChecksOnlyManifest(t *testing.T) {
	dir := writeChecksOnlyReconcileRepo(t)
	manifestPath := filepath.Join(dir, ".github", "manifest.yaml")
	before, err := os.ReadFile(manifestPath)
	require.NoError(t, err)

	changed := "dependabot-bump.yaml"
	require.NoError(t, os.WriteFile(filepath.Join(dir, changed),
		[]byte("      - uses: actions/checkout@"+testNewCheckoutSHA+" # v6.0.0\n"), 0o644))

	ok, err := Run(Options{Root: dir, ChangedFiles: []string{changed}})
	require.Error(t, err, "checks-only manifests must refuse pin adoption")
	assert.False(t, ok)
	assert.Contains(t, err.Error(), "checks_only")

	after, err := os.ReadFile(manifestPath)
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after), "the manifest must be byte-identical after the refusal")
}
