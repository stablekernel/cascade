package generate

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stablekernel/cascade/internal/config"
)

// The plain → own → plain reverse transition (#749). A tree generated with
// --own-repo carries the managed own companion (pin-reconcile.yaml), an ACTIVE
// workflow_run listener that adopts pins and pushes. Plain generation never
// plans that file, so the reverse switch used to leave it active behind a
// clean verify while the plain plan restored the active adopting downstream
// companion: two writers for one pin event. The guard refuses that state
// (fail-closed, explicit retirement, never an auto-delete) in Plan — and
// therefore in generate-workflow, plan and verify, none of which --allow-orphans
// can waive — until the operator retires the own companion explicitly.

// treeDigest walks every file under dir and folds relpath and bytes into one
// sha256, so a refused run can be proven to have changed nothing at all.
func treeDigest(t *testing.T, dir string) string {
	t.Helper()
	h := sha256.New()
	require.NoError(t, filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(dir, path)
		require.NoError(t, rerr)
		body, rerr := os.ReadFile(path) //nolint:gosec // test fixture tree.
		require.NoError(t, rerr)
		_, werr := io.WriteString(h, rel+"\x00")
		require.NoError(t, werr)
		h.Write(body)
		_, werr = io.WriteString(h, "\x00")
		require.NoError(t, werr)
		return nil
	}))
	return hex.EncodeToString(h.Sum(nil))
}

// TestRefuseLingeringOwnRepoCompanion_OwnershipByMarker pins the ownership
// semantics of the guard: only a file at the companion path that carries the
// own-repo provenance marker is managed; absence and foreign content are both
// silent, and the workflow text is never read as configuration.
func TestRefuseLingeringOwnRepoCompanion_OwnershipByMarker(t *testing.T) {
	t.Run("absent companion is silent", func(t *testing.T) {
		assert.NoError(t, RefuseLingeringOwnRepoCompanion(t.TempDir()))
	})

	t.Run("marked own companion is refused with retirement guidance", func(t *testing.T) {
		dir := t.TempDir()
		ownPath := filepath.Join(dir, OwnRepoCompanionPath)
		require.NoError(t, os.MkdirAll(filepath.Dir(ownPath), 0o755))
		require.NoError(t, os.WriteFile(ownPath,
			[]byte(OwnRepoGeneratedFileMarker+"\nname: Pin Reconcile\n"), 0o644))

		err := RefuseLingeringOwnRepoCompanion(dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), OwnRepoCompanionPath)
		assert.Contains(t, err.Error(), "Retire the own companion explicitly",
			"the refusal must name the explicit retirement step")
		assert.Contains(t, err.Error(), "does not delete it automatically",
			"the refusal must rule out an automatic delete")
	})

	t.Run("a foreign workflow at the companion path is not cascade-managed", func(t *testing.T) {
		dir := t.TempDir()
		ownPath := filepath.Join(dir, OwnRepoCompanionPath)
		require.NoError(t, os.MkdirAll(filepath.Dir(ownPath), 0o755))
		require.NoError(t, os.WriteFile(ownPath,
			[]byte("name: User Own Workflow\non: workflow_dispatch\n"), 0o644))
		assert.NoError(t, RefuseLingeringOwnRepoCompanion(dir),
			"a hand-written workflow at the same path is outside the managed surface")
	})

	t.Run("the refusal names the companion by its full path", func(t *testing.T) {
		dir := t.TempDir()
		ownPath := filepath.Join(dir, OwnRepoCompanionPath)
		require.NoError(t, os.MkdirAll(filepath.Dir(ownPath), 0o755))
		require.NoError(t, os.WriteFile(ownPath,
			[]byte(OwnRepoGeneratedFileMarker+"\nname: Pin Reconcile\n"), 0o644))

		err := RefuseLingeringOwnRepoCompanion(dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), dir,
			"the refusal must carry the FULL path of the file it found: the guard can fire for a base directory "+
				"that is not the process working directory, and a bare file name would send the operator to "+
				"delete the wrong repository's companion")
		assert.Contains(t, err.Error(), ownPath,
			"the delete instruction must name the companion by the path the guard actually read")
	})
}

// TestReverseTransition_PlainOwnPlainRequiresExplicitRetirement replays the
// exact reverse switch across all four source/install combinations (default and
// custom cli_source x action and binary install): the second plain generation
// must refuse with zero tree changes (--force included), the plan must refuse
// consistently, and after the operator's explicit retirement the plain output
// must be valid, single-writer, and plan-readback clean.
func TestReverseTransition_PlainOwnPlainRequiresExplicitRetirement(t *testing.T) {
	sources := []string{"", "acme/cascade"}
	modes := []string{"", "binary"}
	for _, source := range sources {
		for _, mode := range modes {
			name := "default-source/action-mode"
			switch {
			case source != "" && mode == "binary":
				name = "custom-source/binary-mode"
			case source != "":
				name = "custom-source/action-mode"
			case mode == "binary":
				name = "default-source/binary-mode"
			}
			t.Run(name, func(t *testing.T) {
				dir := reconcilePairingFixture(t, source)
				chdir(t, dir)
				manifest := filepath.Join(dir, ".github", "manifest.yaml")

				run := func(ownRepo bool) error {
					return runGenerateWorkflow(generateOptions{
						configPath:        ".github/manifest.yaml",
						manifestKey:       config.DefaultManifestKey,
						actionFolder:      "manage-release",
						outputPath:        ".github/workflows/orchestrate.yaml",
						promoteOutputPath: ".github/workflows/promote.yaml",
						force:             true,
						ownRepo:           ownRepo,
						cliInstallMode:    parseMode(t, mode),
						cliInstall:        mode,
					})
				}
				planPlain := func() error {
					_, err := Plan(PlanOptions{ConfigPath: manifest, CLIInstall: mode})
					return err
				}
				ownPath := filepath.Join(dir, OwnRepoCompanionPath)

				// Seed the plain tree, then switch to own: the own companion
				// appears and is the only adopter.
				require.NoError(t, run(false))
				require.NoError(t, run(true))
				_, err := os.Stat(ownPath)
				require.NoError(t, err, "the own switch must materialize the own companion")

				// Reverse switch: the plain generation REFUSES, with --force,
				// and changes nothing on disk.
				before := treeDigest(t, dir)
				err = run(false)
				require.Error(t, err, "the plain reverse switch must refuse while the own companion lingers")
				assert.Contains(t, err.Error(), OwnRepoCompanionPath)
				assert.Contains(t, err.Error(), "Retire the own companion explicitly")
				assert.Equal(t, before, treeDigest(t, dir),
					"the refused run must be a no-op: zero writes, --force included")

				// Plan refuses the same state, so verify cannot pass the tree
				// as clean either.
				err = planPlain()
				require.Error(t, err, "the plain plan must refuse the same reverse state")
				assert.Contains(t, err.Error(), OwnRepoCompanionPath)

				// Explicit retirement (the operator's own action — cascade
				// never deletes the file) unblocks the transition.
				require.NoError(t, os.Remove(ownPath))
				require.NoError(t, run(false))

				// The plain output is valid and single-writer: the adopting
				// companion is active, the own companion is gone, and every
				// planned file reads back exactly what was written.
				planned, err := Plan(PlanOptions{ConfigPath: manifest, CLIInstall: mode})
				require.NoError(t, err)
				wrote := walkGeneratedFiles(t, dir)
				var companion string
				for _, f := range planned {
					if f.Path == ".github/workflows/cascade-reconcile-companion.yaml" {
						companion = f.Content
					}
					if filepath.IsAbs(f.Path) {
						continue // the composite action, asserted via its plan bytes below
					}
					got, ok := wrote[f.Path]
					require.True(t, ok, "plain generate must write %s", f.Path)
					assert.Equal(t, f.Content, got, "plain output must read back clean at %s", f.Path)
				}
				require.NotEmpty(t, companion)
				assert.Contains(t, companion, "contents: write",
					"the restored plain companion is the single active adopting writer")
				_, err = os.Stat(ownPath)
				require.True(t, os.IsNotExist(err), "the own companion must stay retired")
				for _, f := range planned {
					if f.Path == OwnRepoCompanionPath {
						t.Errorf("plain plan must not emit %s", OwnRepoCompanionPath)
					}
				}

				// The switch stays repeatable: re-owning after the retirement
				// regenerates the own companion cleanly.
				require.NoError(t, run(true))
				_, err = os.Stat(ownPath)
				require.NoError(t, err)
			})
		}
	}
}

// parseMode maps the test's install-mode spelling to the generator mode.
func parseMode(t *testing.T, s string) cliInstallMode {
	t.Helper()
	m, err := parseCLIInstallMode(s)
	require.NoError(t, err)
	return m
}

// TestReverseTransition_ReconcileDisabledConfigIsNotGated pins the permitted
// unenforced config: a plain manifest without a reconcile lane plans and
// generates beside a lingering own companion without refusal — the guard only
// fires for a plain plan that restores the active adopting companion.
func TestReverseTransition_ReconcileDisabledConfigIsNotGated(t *testing.T) {
	dir := writePlanManifest(t) // determinism config, no reconcile lane
	chdir(t, dir)

	ownPath := filepath.Join(dir, OwnRepoCompanionPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(ownPath), 0o755))
	require.NoError(t, os.WriteFile(ownPath,
		[]byte(OwnRepoGeneratedFileMarker+"\nname: Pin Reconcile\n"), 0o644))

	planned, err := Plan(PlanOptions{ConfigPath: filepath.Join(dir, ".github", "manifest.yaml")})
	require.NoError(t, err, "a manifest with no reconcile lane must plan beside the own companion")
	for _, f := range planned {
		if f.Path == ".github/workflows/cascade-reconcile-companion.yaml" {
			t.Errorf("a manifest without reconcile.enabled must not plan the companion")
		}
	}

	require.NoError(t, runGenerateWorkflow(generateOptions{
		configPath:        ".github/manifest.yaml",
		manifestKey:       config.DefaultManifestKey,
		actionFolder:      "manage-release",
		outputPath:        ".github/workflows/orchestrate.yaml",
		promoteOutputPath: ".github/workflows/promote.yaml",
		force:             true,
	}), "plain generation without a reconcile lane must not be gated by the own companion")
}

// TestReverseTransition_GuardsManifestBaseDirectoryOnItsOwn pins the
// base-directory check independently of the current-directory check: with
// -c config/cascade.yaml the guard's base directory is config/ while the
// process working directory stays the repo root, and ONLY the base directory
// carries the managed own companion. The current-directory check is silent in
// that layout, so a regression that drops the base-directory check would
// adopt over the companion without refusal — this test is what kills that
// mutation.
func TestReverseTransition_GuardsManifestBaseDirectoryOnItsOwn(t *testing.T) {
	dir := reconcilePairingFixture(t, "")
	chdir(t, dir)

	// Divergent layout: the manifest lives in config/, so the guard's base
	// directory is dir/config while the process working directory stays dir.
	manifestBytes, err := os.ReadFile(filepath.Join(dir, ".github", "manifest.yaml"))
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "config", ".github", "workflows"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config", "cascade.yaml"), manifestBytes, 0o644))
	for _, stub := range []string{"image-build.yaml", "bundle-build.yaml", "deploy.yaml"} {
		body, err := os.ReadFile(filepath.Join(dir, ".github", "workflows", stub))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config", ".github", "workflows", stub), body, 0o644))
	}
	require.NoError(t, os.Remove(filepath.Join(dir, ".github", "manifest.yaml")))

	// The managed own companion from a previous --own-repo generation, ONLY
	// at the manifest base directory — the working directory's companion path
	// stays empty, so the current-directory check is silent here.
	baseOwn := filepath.Join(dir, "config", OwnRepoCompanionPath)
	require.NoError(t, os.WriteFile(baseOwn,
		[]byte(OwnRepoGeneratedFileMarker+"\nname: Pin Reconcile\n"), 0o644))

	run := func() error {
		return runGenerateWorkflow(generateOptions{
			configPath:        "config/cascade.yaml",
			manifestKey:       config.DefaultManifestKey,
			actionFolder:      "manage-release",
			outputPath:        ".github/workflows/orchestrate.yaml",
			promoteOutputPath: ".github/workflows/promote.yaml",
			force:             true,
		})
	}

	before := treeDigest(t, dir)
	err = run()
	require.Error(t, err, "plain generation must refuse when the companion lingers at the manifest base directory")
	assert.Contains(t, err.Error(), baseOwn,
		"the refusal must name the companion by its full path so the operator retires the right file")
	assert.Equal(t, before, treeDigest(t, dir), "the refused generation must be a no-op, --force included")

	// Explicit retirement unblocks the divergent-layout generation.
	require.NoError(t, os.Remove(baseOwn))
	require.NoError(t, run(), "after the retirement the divergent-layout plain generation must succeed")
}

// TestReverseTransition_ReadOnlyModesCrossRepoFromOwnCheckout pins the
// read-only carve-out: --validate-only and --dry-run write nothing, so aiming
// them at ANOTHER repository from inside a cascade checkout (whose own tree
// carries the managed own companion) must succeed. Only the
// current-directory check is skipped, and only in those two modes: a real
// write in the same layout still refuses, because the output lands in the
// current directory beside the active own writer.
func TestReverseTransition_ReadOnlyModesCrossRepoFromOwnCheckout(t *testing.T) {
	own := reconcilePairingFixture(t, "")  // the cascade checkout stand-in
	down := reconcilePairingFixture(t, "") // the target repository
	downManifest := filepath.Join(down, ".github", "manifest.yaml")

	// The cascade checkout still carries the managed own companion.
	ownPath := filepath.Join(own, OwnRepoCompanionPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(ownPath), 0o755))
	require.NoError(t, os.WriteFile(ownPath,
		[]byte(OwnRepoGeneratedFileMarker+"\nname: Pin Reconcile\n"), 0o644))

	chdir(t, own)
	run := func(mode string) error {
		opts := generateOptions{
			configPath:        downManifest,
			manifestKey:       config.DefaultManifestKey,
			actionFolder:      "manage-release",
			outputPath:        ".github/workflows/orchestrate.yaml",
			promoteOutputPath: ".github/workflows/promote.yaml",
			force:             true,
		}
		switch mode {
		case "validate-only":
			opts.validateOnly = true
		case "dry-run":
			opts.dryRun = true
		}
		return runGenerateWorkflow(opts)
	}

	t.Run("validate-only", func(t *testing.T) {
		assert.NoError(t, run("validate-only"),
			"--validate-only writes nothing and must not be gated by the current directory's own companion")
	})
	t.Run("dry-run", func(t *testing.T) {
		assert.NoError(t, run("dry-run"),
			"--dry-run writes nothing and must not be gated by the current directory's own companion")
	})
	t.Run("a real write still refuses", func(t *testing.T) {
		before := treeDigest(t, own)
		err := run("")
		require.Error(t, err, "a real write lands beside the current directory's own writer and must still refuse")
		assert.Contains(t, err.Error(), OwnRepoCompanionPath)
		assert.Equal(t, before, treeDigest(t, own), "the refused write must change nothing, --force included")
	})
}

// TestReverseTransition_GuardsActualWriteDirectory pins the write-destination
// half of the divergent-root review: the write step anchors its workflow paths
// at the process working directory, while the guard follows the manifest base
// directory. With -c config/cascade.yaml the two diverge — the guard checked
// config/.github/workflows and wrote .github/workflows — so a plain --force
// generation beside the companion at the ACTUAL output directory adopted over
// it without refusal. The guard must cover the write destination too, with
// zero tree changes on refusal and a real regeneration after retirement.
func TestReverseTransition_GuardsActualWriteDirectory(t *testing.T) {
	dir := reconcilePairingFixture(t, "")
	chdir(t, dir)

	// Divergent layout: the manifest lives in config/, the write target stays
	// the process working directory's .github/workflows/.
	manifestBytes, err := os.ReadFile(filepath.Join(dir, ".github", "manifest.yaml"))
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "config", ".github", "workflows"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config", "cascade.yaml"), manifestBytes, 0o644))
	for _, stub := range []string{"image-build.yaml", "bundle-build.yaml", "deploy.yaml"} {
		body, err := os.ReadFile(filepath.Join(dir, ".github", "workflows", stub))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config", ".github", "workflows", stub), body, 0o644))
	}
	require.NoError(t, os.Remove(filepath.Join(dir, ".github", "manifest.yaml")))

	// The managed own companion from a previous --own-repo generation, active
	// at the directory the plain write actually targets.
	ownPath := filepath.Join(dir, OwnRepoCompanionPath)
	require.NoError(t, os.WriteFile(ownPath,
		[]byte(OwnRepoGeneratedFileMarker+"\nname: Pin Reconcile\n"), 0o644))

	run := func() error {
		return runGenerateWorkflow(generateOptions{
			configPath:        "config/cascade.yaml",
			manifestKey:       config.DefaultManifestKey,
			actionFolder:      "manage-release",
			outputPath:        ".github/workflows/orchestrate.yaml",
			promoteOutputPath: ".github/workflows/promote.yaml",
			force:             true,
		})
	}

	before := treeDigest(t, dir)
	err = run()
	require.Error(t, err, "plain generation must refuse when the companion lingers at the write destination")
	assert.Contains(t, err.Error(), OwnRepoCompanionPath)
	assert.Contains(t, err.Error(), "Retire the own companion explicitly")
	assert.Equal(t, before, treeDigest(t, dir), "the refused generation must be a no-op, --force included")

	// Explicit retirement unblocks the divergent-layout generation.
	require.NoError(t, os.Remove(ownPath))
	require.NoError(t, run(), "after the retirement the divergent-layout plain generation must succeed")
}
