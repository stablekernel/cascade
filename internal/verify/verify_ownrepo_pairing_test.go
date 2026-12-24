package verify

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stablekernel/cascade/internal/config"
	"github.com/stablekernel/cascade/internal/generate"
	"gopkg.in/yaml.v3"
)

// The own-repo reconcile pairing contract, verified through the real verify
// engine: a repo generated with --own-repo AND reconcile.enabled carries three
// distinct files with exactly ONE adopter — the dedicated own companion
// pin-reconcile.yaml. The downstream detector stays fully active and read-only;
// the downstream companion is INERT (read-only no-op with a neutral note), so
// a wrong-writer swap in either direction — the own companion's bytes OR the
// plain plan's ACTIVE adopting companion bytes — into the downstream companion
// path must be reported as real drift, and restoring the inert bytes must
// clear it.

// newOwnRepoReconcileRepo builds a repo whose manifest enables reconcile, then
// materializes the full --own-repo plan into it, so verify reads back exactly
// what generate-workflow --own-repo would have written.
func newOwnRepoReconcileRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755))

	stubs := map[string]string{
		".github/workflows/image-build.yaml": "" +
			"name: Image Build\non:\n  workflow_call:\n    inputs:\n      os:\n        type: string\n",
		".github/workflows/bundle-build.yaml": "" +
			"name: Bundle Build\non:\n  workflow_call:\n    inputs:\n      image:\n        type: string\n",
		".github/workflows/deploy.yaml": "" +
			"name: Deploy\non:\n  workflow_call:\n    inputs:\n      environment:\n        type: string\n",
	}
	for path, body := range stubs {
		require.NoError(t, os.WriteFile(filepath.Join(dir, path), []byte(body), 0o644))
	}

	cfg := &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev", "staging", "prod"),
		Builds: []config.BuildConfig{
			{Name: "image", Workflow: ".github/workflows/image-build.yaml", Triggers: []string{"src/**"}},
		},
		Deploys: []config.DeployConfig{
			{Name: "app", Workflow: ".github/workflows/deploy.yaml", Triggers: []string{"src/**"}, DependsOn: []string{"image"}},
		},
		Reconcile: &config.ReconcileConfig{Enabled: true},
	}
	manifest := map[string]any{config.DefaultManifestKey: config.CICDFile{Config: cfg}}
	body, err := yaml.Marshal(manifest)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".github", "manifest.yaml"), body, 0o644))

	po := planOpts(dir)
	po.OwnRepo = true
	planned, err := generate.Plan(po)
	require.NoError(t, err)
	for _, p := range planned {
		path := p.Path
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(p.Content), 0o644))
	}
	return dir
}

// TestRun_OwnRepoReconcilePairing_WrongCompanionSwapIsDrift pins the listener
// pairing: the downstream companion must listen to the generated "Cascade
// Reconcile Check" detector, the own companion to "PR Validation", and a
// wrong-companion swap between the two paths is drift, not a clean tree.
func TestRun_OwnRepoReconcilePairing_WrongCompanionSwapIsDrift(t *testing.T) {
	dir := newOwnRepoReconcileRepo(t)

	// The fixture was generated with --own-repo, so verify must run in the
	// same mode or the deliberate own-repo differences read as spurious drift.
	opts := opts(dir)
	opts.OwnRepo = true

	companionPath := filepath.Join(dir, ".github", "workflows", "cascade-reconcile-companion.yaml")
	ownPath := filepath.Join(dir, generate.OwnRepoCompanionPath)

	companionBytes, err := os.ReadFile(companionPath) //nolint:gosec // fixed test fixture path.
	require.NoError(t, err)
	ownBytes, err := os.ReadFile(ownPath) //nolint:gosec // fixed test fixture path.
	require.NoError(t, err)

	// Positive control: exactly one listener per event across the three files,
	// the two companions byte-distinct, and the downstream companion inert —
	// read-only, no adopting invocation, with the neutral pairing note.
	assert.Contains(t, string(companionBytes), "name: Cascade Reconcile Companion\n")
	assert.Contains(t, string(companionBytes), "workflows: [\"Cascade Reconcile Check\"]\n")
	assert.NotContains(t, string(companionBytes), "PR Validation")
	assert.Contains(t, string(companionBytes), "INERT ON CASCADE'S OWN REPOSITORY")
	assert.NotContains(t, string(companionBytes), "contents: write")
	assert.NotContains(t, string(companionBytes), "          cascade reconcile")
	assert.Contains(t, string(ownBytes), "name: Pin Reconcile\n")
	assert.Contains(t, string(ownBytes), "workflows: [\"PR Validation\"]\n")
	assert.Contains(t, string(ownBytes), "          cascade reconcile --own-repo")
	assert.NotContains(t, string(ownBytes), "Cascade Reconcile Check")
	assert.NotEqual(t, string(companionBytes), string(ownBytes),
		"the downstream companion and the own companion must never share bytes")

	// Clean tree: no drift.
	require.NoError(t, Run(opts, os.Stdout, os.Stderr))

	// Mutation: the duplicate-writer bug — the own companion's bytes written
	// to the downstream companion path. Both listeners would fire on
	// "PR Validation" and both could push; verify must refuse the tree.
	require.NoError(t, os.WriteFile(companionPath, ownBytes, 0o644))
	var stdout, stderr strings.Builder
	err = Run(opts, &stdout, &stderr)
	require.Error(t, err, "a PR Validation listener in the downstream companion path must be verify drift")
	assert.ErrorIs(t, err, ErrDrift)
	assert.Contains(t, stderr.String(), ".github/workflows/cascade-reconcile-companion.yaml",
		"drift must name the wrong companion file")

	// Restore the correct downstream companion: verify is clean again.
	require.NoError(t, os.WriteFile(companionPath, companionBytes, 0o644))
	require.NoError(t, Run(opts, os.Stdout, os.Stderr))
}

// TestRun_OwnRepoReconcilePairing_ActiveDownstreamCompanionLingerIsDrift pins
// the no-lingering-writer guarantee: a tree that previously carried the ACTIVE
// adopting downstream companion (a plain-mode regen) must read as drift under
// verify --own-repo until the inert bytes land — the stale active writer can
// never pass unnoticed.
func TestRun_OwnRepoReconcilePairing_ActiveDownstreamCompanionLingerIsDrift(t *testing.T) {
	dir := newOwnRepoReconcileRepo(t)
	opts := opts(dir)
	opts.OwnRepo = true

	companionPath := filepath.Join(dir, ".github", "workflows", "cascade-reconcile-companion.yaml")
	inertBytes, err := os.ReadFile(companionPath) //nolint:gosec // fixed test fixture path.
	require.NoError(t, err)

	// The ACTIVE adopting companion bytes come from the plain plan (no
	// --own-repo): the write side own-repo mode must never carry. The plain
	// plan refuses while the managed own companion is present (#749), so the
	// companion is moved aside for the render and restored afterwards — the
	// refusal is the reverse-transition guard doing its job, not a fixture
	// error.
	ownPath := filepath.Join(dir, generate.OwnRepoCompanionPath)
	ownBytes, err := os.ReadFile(ownPath) //nolint:gosec // fixed test fixture path.
	require.NoError(t, err)
	require.NoError(t, os.Remove(ownPath))
	plainPlanned, planErr := generate.Plan(planOpts(dir))
	require.NoError(t, os.WriteFile(ownPath, ownBytes, 0o644))
	require.NoError(t, planErr)
	var activeBytes string
	for _, f := range plainPlanned {
		if f.Path == ".github/workflows/cascade-reconcile-companion.yaml" {
			activeBytes = f.Content
		}
	}
	require.NotEmpty(t, activeBytes)
	require.Contains(t, activeBytes, "contents: write")
	require.Contains(t, activeBytes, "          cascade reconcile")
	require.NotEqual(t, activeBytes, string(inertBytes))

	// A stale active writer left on the own-repo tree is drift, named.
	require.NoError(t, os.WriteFile(companionPath, []byte(activeBytes), 0o644))
	var stdout, stderr strings.Builder
	err = Run(opts, &stdout, &stderr)
	require.Error(t, err, "an active downstream writer left on an own-repo tree must be verify drift")
	assert.ErrorIs(t, err, ErrDrift)
	assert.Contains(t, stderr.String(), ".github/workflows/cascade-reconcile-companion.yaml")

	// Landing the inert bytes (what the own-repo regen writes) clears it.
	require.NoError(t, os.WriteFile(companionPath, inertBytes, 0o644))
	require.NoError(t, Run(opts, os.Stdout, os.Stderr))
}
