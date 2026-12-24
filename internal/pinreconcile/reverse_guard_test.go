package pinreconcile

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stablekernel/cascade/internal/generate"
)

// The plain → own → plain reverse transition (#749), seen from the reconcile
// command: a plain reconcile in a tree that still carries the managed own
// companion would adopt pins and then regenerate every workflow WITHOUT the
// own-repo contract — restoring the active adopting downstream companion
// beside the still-active own writer. The refusal must land before any write,
// so the manifest and the tree stay byte-identical, and the adopted-pin replay
// only becomes possible after the explicit retirement.

func TestRun_RefusesPlainReconcileWhileOwnCompanionPresent(t *testing.T) {
	dir := writeReconcileTestRepo(t)

	changed := "dependabot-bump.yaml"
	require.NoError(t, os.WriteFile(filepath.Join(dir, changed),
		[]byte("      - uses: actions/checkout@"+testNewCheckoutSHA+" # v6.0.0\n"), 0o644))

	// The managed own companion from a previous --own-repo generation.
	ownPath := filepath.Join(dir, generate.OwnRepoCompanionPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(ownPath), 0o755))
	require.NoError(t, os.WriteFile(ownPath,
		[]byte(generate.OwnRepoGeneratedFileMarker+"\nname: Pin Reconcile\n"), 0o644))

	manifestPath := filepath.Join(dir, ".github", "manifest.yaml")
	manifestBefore, err := os.ReadFile(manifestPath) //nolint:gosec // fixed test fixture path.
	require.NoError(t, err)

	ok, err := Run(Options{Root: dir, ChangedFiles: []string{changed}})
	require.Error(t, err, "a plain reconcile beside the own companion must refuse")
	assert.False(t, ok)
	assert.Contains(t, err.Error(), generate.OwnRepoCompanionPath)
	assert.Contains(t, err.Error(), "Retire the own companion explicitly")

	// Zero writes: the manifest is byte-identical and nothing was generated.
	manifestAfter, err := os.ReadFile(manifestPath) //nolint:gosec // fixed test fixture path.
	require.NoError(t, err)
	assert.Equal(t, manifestBefore, manifestAfter, "the refused run must not touch the manifest")
	_, err = os.Stat(filepath.Join(dir, ".github", "workflows", "orchestrate.yaml"))
	assert.True(t, os.IsNotExist(err), "the refused run must not regenerate any workflow")

	// A foreign workflow at the companion path is not cascade-managed: the
	// marker owns the surface, the file text is never read as configuration.
	require.NoError(t, os.WriteFile(ownPath,
		[]byte("name: User Own Workflow\non: workflow_dispatch\n"), 0o644))
	defer func() { _ = os.Remove(ownPath) }()
	ok, err = Run(Options{Root: dir, ChangedFiles: []string{changed}})
	require.NoError(t, err, "a foreign file at the companion path must not gate the run")
	assert.True(t, ok)
}

func TestRun_AdoptedPinReplayAfterExplicitRetirement(t *testing.T) {
	dir := writeReconcileTestRepo(t)

	changed := "dependabot-bump.yaml"
	require.NoError(t, os.WriteFile(filepath.Join(dir, changed),
		[]byte("      - uses: actions/checkout@"+testNewCheckoutSHA+" # v6.0.0\n"), 0o644))

	ownPath := filepath.Join(dir, generate.OwnRepoCompanionPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(ownPath), 0o755))
	require.NoError(t, os.WriteFile(ownPath,
		[]byte(generate.OwnRepoGeneratedFileMarker+"\nname: Pin Reconcile\n"), 0o644))

	_, err := Run(Options{Root: dir, ChangedFiles: []string{changed}})
	require.Error(t, err, "the replay must be blocked until the retirement")

	// Explicit retirement (delete and commit the removal — never cascade's
	// own action), then the adopted-pin replay proceeds and converges.
	require.NoError(t, os.Remove(ownPath))
	ok, err := Run(Options{Root: dir, ChangedFiles: []string{changed}})
	require.NoError(t, err)
	require.True(t, ok, "after the retirement the pin adoption must replay")

	manifestBytes, err := os.ReadFile(filepath.Join(dir, ".github", "manifest.yaml")) //nolint:gosec // fixed test fixture path.
	require.NoError(t, err)
	assert.Contains(t, string(manifestBytes), testNewCheckoutSHA+" # v6.0.0",
		"the adopted pin must land in the manifest")

	// The replay is a second-pass no-op, the loop-termination guarantee.
	ok, err = Run(Options{Root: dir, ChangedFiles: []string{changed}})
	require.NoError(t, err)
	assert.False(t, ok, "a converged tree must report no change")
}

// divergentRootManifest is the stale-pin manifest the divergent-root tests
// use: the same single-environment shape as writeReconcileTestRepo, plus an
// active reconcile lane so the plain plan would restore the adopting
// companion beside the lingering own writer.
func divergentRootManifest() string {
	return "ci:\n" +
		"  config:\n" +
		"    trunk_branch: main\n" +
		"    environments: [prod]\n" +
		"    pin_mode: sha\n" +
		"    action_pins:\n" +
		"      actions/checkout: " + testOldCheckoutSHA + " # v5.0.0\n" +
		"    builds:\n" +
		"      - name: app\n" +
		"        workflow: .github/workflows/build.yaml\n" +
		"        triggers: [\"src/**\"]\n" +
		"    reconcile:\n" +
		"      enabled: true\n"
}

// digestTree hashes every file under dir, keyed by the path relative to dir,
// so a refused run can be proven byte-identical across the whole tree rather
// than only on the manifest.
func digestTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(dir, path)
		if rerr != nil {
			return rerr
		}
		body, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		sum := sha256.Sum256(body)
		out[rel] = hex.EncodeToString(sum[:])
		return nil
	})
	require.NoError(t, err)
	return out
}

// The scan-root guard resolves the companion against the scan root, while the
// regenerate resolves every planned file against the manifest's own base
// directory. When the manifest sits outside the scan root the two diverge and
// a root-only guard adopts pins and only then refuses at the regenerate —
// leaving the manifest mutated, and (after the retirement) a retry that exits
// 0 without regenerating the stale workflows. Both divergent layouts are
// pinned here: the manifest base as an ANCESTOR of the scan root (reconcile
// run from inside .github with -c manifest.yaml) and as a DESCENDANT
// (--config service/.github/manifest.yaml from the parent).
func TestRun_GuardsManifestDestinationWhenRootsDiverge(t *testing.T) {
	t.Run("manifest base is an ancestor of the scan root", func(t *testing.T) {
		repo := writeReconcileTestRepo(t)
		// Same layout as the shared fixture, plus an active reconcile lane so
		// the plain plan really would restore the adopting companion.
		require.NoError(t, os.WriteFile(filepath.Join(repo, ".github", "manifest.yaml"),
			[]byte(divergentRootManifest()), 0o644))
		root := filepath.Join(repo, ".github")
		changed := "workflows/bump.yaml"
		require.NoError(t, os.WriteFile(filepath.Join(root, changed),
			[]byte("      - uses: actions/checkout@"+testNewCheckoutSHA+" # v6.0.0\n"), 0o644))

		// The regenerate anchors at the repo root: the companion lingers there.
		ownPath := filepath.Join(repo, generate.OwnRepoCompanionPath)
		require.NoError(t, os.MkdirAll(filepath.Dir(ownPath), 0o755))
		require.NoError(t, os.WriteFile(ownPath,
			[]byte(generate.OwnRepoGeneratedFileMarker+"\nname: Pin Reconcile\n"), 0o644))

		before := digestTree(t, repo)
		ok, err := Run(Options{
			Root:         root,
			ManifestPath: filepath.Join(root, "manifest.yaml"),
			ChangedFiles: []string{changed},
		})
		require.Error(t, err, "a manifest base above the scan root must refuse before any write")
		assert.False(t, ok)
		assert.Contains(t, err.Error(), generate.OwnRepoCompanionPath)
		assert.Contains(t, err.Error(), "Retire the own companion explicitly")
		assert.Equal(t, before, digestTree(t, repo),
			"the refusal must leave every file byte-identical — pins are never adopted first")
	})

	t.Run("manifest base is a descendant of the scan root", func(t *testing.T) {
		root := t.TempDir()
		manifestPath := filepath.Join(root, "service", ".github", "manifest.yaml")
		require.NoError(t, os.MkdirAll(filepath.Join(root, "service", ".github", "workflows"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, "service", ".github", "workflows", "build.yaml"),
			[]byte("name: Build\non:\n  workflow_call:\n"), 0o644))
		require.NoError(t, os.WriteFile(manifestPath, []byte(divergentRootManifest()), 0o644))

		changed := "bump.yaml"
		require.NoError(t, os.WriteFile(filepath.Join(root, changed),
			[]byte("      - uses: actions/checkout@"+testNewCheckoutSHA+" # v6.0.0\n"), 0o644))

		ownPath := filepath.Join(root, "service", generate.OwnRepoCompanionPath)
		require.NoError(t, os.MkdirAll(filepath.Dir(ownPath), 0o755))
		require.NoError(t, os.WriteFile(ownPath,
			[]byte(generate.OwnRepoGeneratedFileMarker+"\nname: Pin Reconcile\n"), 0o644))

		before := digestTree(t, root)
		ok, err := Run(Options{Root: root, ManifestPath: manifestPath, ChangedFiles: []string{changed}})
		require.Error(t, err, "a manifest base below the scan root must refuse before any write")
		assert.False(t, ok)
		assert.Contains(t, err.Error(), generate.OwnRepoCompanionPath)
		assert.Contains(t, err.Error(), "Retire the own companion explicitly")
		assert.Equal(t, before, digestTree(t, root),
			"the refusal must leave every file byte-identical — pins are never adopted first")
	})
}

// TestRun_AfterRetirementRetryRegeneratesDivergentDestination is the
// end-to-end answer to the divergent-root half-applied state: before the
// destination guard, the first run adopted pins and refused at the
// regenerate, so a post-retirement retry saw converged pins and exited 0
// without regenerating the stale workflows. The guard makes the first run a
// clean refusal, and the retry really regenerates the manifest destination
// and converges.
func TestRun_AfterRetirementRetryRegeneratesDivergentDestination(t *testing.T) {
	root := t.TempDir()
	manifestPath := filepath.Join(root, "service", ".github", "manifest.yaml")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "service", ".github", "workflows"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "service", ".github", "workflows", "build.yaml"),
		[]byte("name: Build\non:\n  workflow_call:\n"), 0o644))
	require.NoError(t, os.WriteFile(manifestPath, []byte(divergentRootManifest()), 0o644))

	changed := "bump.yaml"
	require.NoError(t, os.WriteFile(filepath.Join(root, changed),
		[]byte("      - uses: actions/checkout@"+testNewCheckoutSHA+" # v6.0.0\n"), 0o644))

	ownPath := filepath.Join(root, "service", generate.OwnRepoCompanionPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(ownPath), 0o755))
	require.NoError(t, os.WriteFile(ownPath,
		[]byte(generate.OwnRepoGeneratedFileMarker+"\nname: Pin Reconcile\n"), 0o644))

	opts := Options{Root: root, ManifestPath: manifestPath, ChangedFiles: []string{changed}}
	before := digestTree(t, root)
	_, err := Run(opts)
	require.Error(t, err, "the first pass must refuse cleanly, adopting nothing")
	assert.Equal(t, before, digestTree(t, root), "the refused first pass must write nothing")

	// Explicit retirement (delete and commit the removal — never cascade's
	// own action), then the retry regenerates the manifest destination.
	require.NoError(t, os.Remove(ownPath))
	ok, err := Run(opts)
	require.NoError(t, err)
	require.True(t, ok, "after the retirement the retry must really regenerate")

	manifestBytes, err := os.ReadFile(manifestPath)
	require.NoError(t, err)
	assert.Contains(t, string(manifestBytes), testNewCheckoutSHA+" # v6.0.0",
		"the adopted pin must land in the manifest")

	// The regenerated orchestrate carries the adopted pin cleanly — the stale
	// a-pinned workflow the broken sequence left behind is really replaced.
	orchestrate, err := os.ReadFile(filepath.Join(root, "service", ".github", "workflows", "orchestrate.yaml"))
	require.NoError(t, err, "the retry must regenerate the manifest destination")
	want := map[string]generate.ActionPinEntry{
		"actions/checkout": {SHA: testNewCheckoutSHA, Version: "v6.0.0", Emit: true},
	}
	mismatches := generate.ScanUsesForPinDrift("orchestrate.yaml", string(orchestrate), want)
	require.Empty(t, mismatches, "the regenerated orchestrate.yaml must carry the adopted pin cleanly")

	// The manifest reference embeds the baseDir-relative spelling of the
	// config the regenerate was given (an absolute --config embeds the
	// repo-relative form), so a later verify invoked with the same spelling
	// reads the same file instead of reporting the reference as drift.
	assert.Contains(t, string(orchestrate), `MANIFEST_FILE=".github/manifest.yaml"`,
		"the regenerate must embed the baseDir-relative manifest path")

	// The loop-termination guarantee holds at the divergent destination too.
	ok, err = Run(opts)
	require.NoError(t, err)
	assert.False(t, ok, "a converged tree must report no change")
}

// TestRun_CrossRepoReconcileFromOwnCheckoutIsNotGated pins the scan-root
// carve-out: the manifest write and the regenerate anchor at the manifest's
// base directory, never at the scan root, so reconciling ANOTHER repository
// from inside a cascade checkout (whose own tree still carries the managed
// own companion) must succeed. Only the destination the run really writes is
// gated; a companion at the scan root is a different repository's writer.
func TestRun_CrossRepoReconcileFromOwnCheckoutIsNotGated(t *testing.T) {
	own := t.TempDir() // the cascade checkout stand-in
	ownPath := filepath.Join(own, generate.OwnRepoCompanionPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(ownPath), 0o755))
	require.NoError(t, os.WriteFile(ownPath,
		[]byte(generate.OwnRepoGeneratedFileMarker+"\nname: Pin Reconcile\n"), 0o644))

	down := writeReconcileTestRepo(t) // the target repository
	manifestPath := filepath.Join(down, ".github", "manifest.yaml")
	require.NoError(t, os.WriteFile(filepath.Join(down, "bump.yaml"),
		[]byte("      - uses: actions/checkout@"+testNewCheckoutSHA+" # v6.0.0\n"), 0o644))

	ownBefore := digestTree(t, own)
	ok, err := Run(Options{
		Root:         own,
		ManifestPath: manifestPath,
		ChangedFiles: []string{filepath.Join(down, "bump.yaml")},
	})
	require.NoError(t, err, "reconciling another repository must not be gated by the scan root's own companion")
	assert.True(t, ok, "the downstream pin must be adopted")
	assert.Equal(t, ownBefore, digestTree(t, own),
		"the cascade checkout must stay byte-identical: the reconcile writes the manifest destination only")

	manifestBytes, err := os.ReadFile(manifestPath) //nolint:gosec // fixed test fixture path.
	require.NoError(t, err)
	assert.Contains(t, string(manifestBytes), testNewCheckoutSHA+" # v6.0.0",
		"the adopted pin must land in the downstream manifest")
	orchestrate, err := os.ReadFile(filepath.Join(down, ".github", "workflows", "orchestrate.yaml"))
	require.NoError(t, err, "the regenerate must write the downstream destination")
	assert.Contains(t, string(orchestrate), testNewCheckoutSHA,
		"the regenerated downstream workflow must carry the adopted pin")
}
