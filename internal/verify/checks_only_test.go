package verify

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/stablekernel/cascade/internal/config"
	"github.com/stablekernel/cascade/internal/generate"
)

// configTrunk aliases the manifest trunk config for readable test tables.
type configTrunk = config.TrunkConfig

// boolPtr is the package-local pointer helper for the *bool config fields.
func boolPtr(v bool) *bool { return &v }

// checksOnlyTrunk returns the shared checks-only body: inert build/deploy
// callbacks plus the custom action folder unset, so the reduced plan is the
// only surface under test.
func checksOnlyTrunk() *config.TrunkConfig {
	return &config.TrunkConfig{
		TrunkBranch: "main",
		ChecksOnly:  true,
		// The checks-only contract refuses the built-in default pin: the
		// generated checks need a CLI that supports the mode.
		CLIVersion: "beta",
		Builds: []config.BuildConfig{
			{Name: "app", Workflow: ".github/workflows/build.yaml"},
		},
		Deploys: []config.DeployConfig{
			{Name: "cdk", Workflow: ".github/workflows/deploy.yaml"},
		},
		DriftCheck:    &config.DriftCheckConfig{},
		ValidateCheck: &config.ValidateCheckConfig{},
	}
}

// fullTrunk returns the ordinary full-set manifest the repo previously
// generated from, for the transition tests.
func fullTrunk() *config.TrunkConfig {
	return &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev", "prod"),
		Builds: []config.BuildConfig{
			{Name: "image", Workflow: ".github/workflows/build.yaml", Triggers: []string{"src/**"}},
		},
		Deploys: []config.DeployConfig{
			{Name: "app", Workflow: ".github/workflows/deploy.yaml", Triggers: []string{"src/**"}, DependsOn: []string{"image"}},
		},
	}
}

// writeTrunkManifest replaces the manifest body in dir with cfg.
func writeTrunkManifest(t *testing.T, dir string, cfg *config.TrunkConfig) {
	t.Helper()
	manifest := map[string]any{config.DefaultManifestKey: config.CICDFile{Config: cfg}}
	body, err := yaml.Marshal(manifest)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".github", "manifest.yaml"), body, 0o644))
}

// checksOnlyRepo stages a checks-only manifest with the given lanes enabled
// and materializes exactly the planned files. The manifest also carries the
// inert build/deploy callbacks a real adoption would keep, so the reduced
// plan is proven against a realistic body.
func checksOnlyRepo(t *testing.T, enable func(*configTrunk)) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755))

	stub := "name: Build\non:\n  workflow_call:\n    inputs:\n      environment:\n        type: string\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".github", "workflows", "build.yaml"), []byte(stub), 0o644))
	// The declared deploy callback is inert under checks-only, but a realistic
	// repo keeps the stub on disk; the transition-back test relies on it.
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".github", "workflows", "deploy.yaml"), []byte(stub), 0o644))

	cfg := checksOnlyTrunk()
	enable(cfg)
	writeTrunkManifest(t, dir, cfg)

	planned, err := generate.Plan(generate.PlanOptions{
		ConfigPath: filepath.Join(dir, ".github", "manifest.yaml"),
	})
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

// TestRun_ChecksOnly_CleanTreeIsClean proves a freshly generated checks-only
// tree verifies with no drift and no orphan, including a stray UNMARKED action
// left in .github/actions: unmarked files are never cascade's business.
func TestRun_ChecksOnly_CleanTreeIsClean(t *testing.T) {
	t.Parallel()
	dir := checksOnlyRepo(t, func(c *configTrunk) {
		c.DriftCheck.Enabled = true
		c.ValidateCheck.Enabled = boolPtr(true)
	})

	// A user's own composite action (no cascade marker) is never an orphan.
	unmarked := filepath.Join(dir, ".github", "actions", "user-own", "action.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(unmarked), 0o755))
	require.NoError(t, os.WriteFile(unmarked, []byte("name: User Own\nruns:\n  using: composite\n"), 0o644))

	var out, errOut bytes.Buffer
	require.NoError(t, Run(opts(dir), &out, &errOut))
	assert.Contains(t, out.String(), "no drift")
}

// TestRun_ChecksOnly_StaleActionAlone_ReportsOrphan reproduces the #732 issue
// probe: a manage-release action left from a full installation is a
// marker-bearing file the reduced plan no longer carries, so verify must fail
// on it even though no workflow file drifted.
func TestRun_ChecksOnly_StaleActionAlone_ReportsOrphan(t *testing.T) {
	t.Parallel()
	dir := checksOnlyRepo(t, func(c *configTrunk) {
		c.DriftCheck.Enabled = true
	})

	stale := filepath.Join(dir, ".github", "actions", "manage-release", "action.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(stale), 0o755))
	require.NoError(t, os.WriteFile(stale, []byte(generate.GeneratedFileMarker+"\nname: 'Manage Release'\n"), 0o644))

	var out, errOut bytes.Buffer
	err := Run(opts(dir), &out, &errOut)
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrDrift), "stale manage-release action must be drift, got %v", err)
	assert.Contains(t, errOut.String(), "orphaned")
	assert.Contains(t, errOut.String(), filepath.ToSlash(stale))
}

// TestRun_NormalMode_RenamedActionFolder_ReportsOldCopyAsOrphan keeps the
// action scan mode-independent: a full installation that renamed its
// --action-folder strands the old manage-release copy, and verify must report
// it instead of passing falsely clean.
func TestRun_NormalMode_RenamedActionFolder_ReportsOldCopyAsOrphan(t *testing.T) {
	t.Parallel()
	dir := newRepo(t)

	oldAction := filepath.Join(dir, ".github", "actions", "manage-release", "action.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(oldAction), 0o755))
	require.NoError(t, os.WriteFile(oldAction, []byte(generate.GeneratedFileMarker+"\nname: 'Manage Release'\n"), 0o644))

	var out, errOut bytes.Buffer
	err := Run(opts(dir), &out, &errOut)
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrDrift))
	assert.Contains(t, errOut.String(), filepath.ToSlash(oldAction))
}

// TestRun_ChecksOnly_SymlinkedAction_NeverFollowed pins the traversal rule: a
// symlinked action manifest is outside cascade's managed surface and must not
// be read into the orphan scan.
func TestRun_ChecksOnly_SymlinkedAction_NeverFollowed(t *testing.T) {
	t.Parallel()
	dir := checksOnlyRepo(t, func(c *configTrunk) {
		c.DriftCheck.Enabled = true
	})

	outside := filepath.Join(dir, "outside-action.yaml")
	require.NoError(t, os.WriteFile(outside, []byte(generate.GeneratedFileMarker+"\nname: 'Linked'\n"), 0o644))
	linked := filepath.Join(dir, ".github", "actions", "linked", "action.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(linked), 0o755))
	require.NoError(t, os.Symlink(outside, linked))

	var out, errOut bytes.Buffer
	require.NoError(t, Run(opts(dir), &out, &errOut))
	assert.Contains(t, out.String(), "no drift")
}

// TestRun_ChecksOnly_SymlinkedActionsDir_SkippedNotTraversed extends the
// traversal rule to the actions directory itself: a linked .github/actions
// tree is outside cascade's managed surface, so verify skips it instead of
// reading through the link and reporting orphans from a tree cascade does
// not own — and never reports a false clean from inside it either.
func TestRun_ChecksOnly_SymlinkedActionsDir_SkippedNotTraversed(t *testing.T) {
	t.Parallel()
	dir := checksOnlyRepo(t, func(c *configTrunk) {
		c.DriftCheck.Enabled = true
	})

	// A linked actions directory holding a marker-bearing action manifest:
	// scanning through it would report the linked copy as an orphan.
	linkedRoot := filepath.Join(dir, "shared-actions")
	stranded := filepath.Join(linkedRoot, "manage-release", "action.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(stranded), 0o755))
	require.NoError(t, os.WriteFile(stranded, []byte(generate.GeneratedFileMarker+"\nname: 'Manage Release'\n"), 0o644))
	require.NoError(t, os.Symlink(linkedRoot, filepath.Join(dir, ".github", "actions")))

	var out, errOut bytes.Buffer
	require.NoError(t, Run(opts(dir), &out, &errOut))
	assert.NotContains(t, errOut.String(), "manage-release", "a linked actions tree must never be scanned")
}

// TestRun_ChecksOnly_TransitionFromFullSet_ReportsEveryWriter reproduces the
// adoption migration: switching a repo that ran full generation down to
// checks-only strands the orchestrate, promote and action writers, and all of
// them must surface as orphans at once.
func TestRun_ChecksOnly_TransitionFromFullSet_ReportsEveryWriter(t *testing.T) {
	t.Parallel()
	dir := newRepo(t) // full set, planned and materialized

	// Flip the same manifest to checks-only with the drift check enabled, then
	// materialize only the reduced set on top.
	cfg := checksOnlyTrunk()
	cfg.DriftCheck.Enabled = true
	writeTrunkManifest(t, dir, cfg)

	reduced, err := generate.Plan(generate.PlanOptions{
		ConfigPath: filepath.Join(dir, ".github", "manifest.yaml"),
	})
	require.NoError(t, err)
	for _, p := range reduced {
		path := p.Path
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(p.Content), 0o644))
	}

	var out, errOut bytes.Buffer
	err = Run(opts(dir), &out, &errOut)
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrDrift))
	report := errOut.String()
	for _, orphan := range []string{"orchestrate.yaml", "promote.yaml", "actions" + string(os.PathSeparator) + "manage-release"} {
		assert.Contains(t, report, orphan)
	}
	// The reduced set itself stays drift-free: only the stranded writers are
	// reported, and the still-enabled drift check is not among them.
	assert.NotContains(t, report, "cascade-drift-check.yaml")
}

// TestRun_ChecksOnly_TransitionBackToFull_SurfacesDisabledLane pins the
// reverse migration: leaving checks-only with a lane disabled strands that
// check workflow, and verify must report it instead of a false clean.
func TestRun_ChecksOnly_TransitionBackToFull_SurfacesDisabledLane(t *testing.T) {
	t.Parallel()
	dir := checksOnlyRepo(t, func(c *configTrunk) {
		c.DriftCheck.Enabled = true
	})

	// Back to a full manifest with drift_check disabled: the committed
	// cascade-drift-check.yaml is now an orphan.
	cfg := fullTrunk()
	writeTrunkManifest(t, dir, cfg)

	var out, errOut bytes.Buffer
	err := Run(opts(dir), &out, &errOut)
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrDrift))
	assert.Contains(t, errOut.String(), "cascade-drift-check.yaml")
	assert.Contains(t, errOut.String(), "orphaned")
}

// TestRun_ChecksOnly_LinkedManagedPathRefused pins the read-side ownership
// boundary on the verify gate: a managed path that is a symlink (the planned
// file itself, or a directory between the manifest root and it) is outside
// cascade's managed surface, so the bytes behind the link are not what verify
// gates. Reading through the link would report a false clean for an install
// cascade does not actually own, so verify refuses with an operational error
// instead of comparing against it. The orphan scan's skip-links convention
// for entries inside a scanned directory is unchanged and pinned elsewhere.
func TestRun_ChecksOnly_LinkedManagedPathRefused(t *testing.T) {
	t.Run("linked planned file", func(t *testing.T) {
		dir := checksOnlyRepo(t, func(c *configTrunk) {
			c.DriftCheck.Enabled = true
		})
		outside := filepath.Join(t.TempDir(), "drift-outside.yaml")
		// The only lane enabled here is drift_check, so cascade-drift-check.yaml
		// is the planned file on disk to relink.
		require.NoError(t, os.Rename(filepath.Join(dir, ".github", "workflows", "cascade-drift-check.yaml"), outside))
		require.NoError(t, os.Symlink(outside, filepath.Join(dir, ".github", "workflows", "cascade-drift-check.yaml")))

		var out, errOut bytes.Buffer
		err := Run(opts(dir), &out, &errOut)
		require.Error(t, err, "a linked managed file must be refused, not read through")
		assert.Contains(t, err.Error(), "symlink")
	})

	t.Run("linked managed ancestor directory", func(t *testing.T) {
		dir := checksOnlyRepo(t, func(c *configTrunk) {
			c.DriftCheck.Enabled = true
		})
		outside := filepath.Join(t.TempDir(), "workflows")
		require.NoError(t, os.Rename(filepath.Join(dir, ".github", "workflows"), outside))
		require.NoError(t, os.Symlink(outside, filepath.Join(dir, ".github", "workflows")))

		var out, errOut bytes.Buffer
		err := Run(opts(dir), &out, &errOut)
		require.Error(t, err, "a linked managed directory must be refused, not read through")
		assert.Contains(t, err.Error(), "symlink")
	})
}
