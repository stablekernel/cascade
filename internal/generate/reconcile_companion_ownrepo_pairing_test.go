package generate

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stablekernel/cascade/internal/config"
)

// The own-repo reconcile pairing contract: with --own-repo AND
// reconcile.enabled, generation and Plan must emit THREE distinct writers with
// exactly ONE adopter. The dedicated own companion (pin-reconcile.yaml) is the
// only writer: it is the sole workflow_run listener on cascade's own "PR
// Validation" source and the only file carrying `cascade reconcile --own-repo`.
// The downstream detector (cascade-reconcile-check.yaml) stays fully active and
// read-only. The downstream companion (cascade-reconcile-companion.yaml) keeps
// its name and detector listener but is INERT — a read-only no-op with a
// neutral note — because its regenerate would run WITHOUT the own-repo
// contract and silently rewrite cascade's self-hosted release plumbing and
// managed pin manifest. (Threading WithOwnRepo instead rendered the
// pin-reconcile bytes into cascade-reconcile-companion.yaml: two writers both
// listening to "PR Validation" and both able to push, and nothing listening
// to the detector, so a detector hit regenerated the tree twice per PR.)
// Regenerating without --own-repo while pin-reconcile.yaml is still present
// is refused (#749): the plain output would restore the active adopting
// writer beside it, so the reverse switch requires the explicit retirement
// first.

// reconcilePairingFixture writes the production-like determinism fixture with
// reconcile.enabled (and, for a nondefault source, the reviewed-pin
// companions), returning the repo root.
func reconcilePairingFixture(t *testing.T, source string) string {
	t.Helper()
	dir := writePlanManifest(t)
	resolved, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	mutateManifestForCLISource(t, filepath.Join(resolved, ".github", "manifest.yaml"), source)
	return resolved
}

// pairingFiles extracts the three reconcile writers from a path->content map,
// failing if any is missing, so every pairing assertion below reads real bytes.
func pairingFiles(t *testing.T, files map[string]string) (detector, companion, own string) {
	t.Helper()
	detectorPath := ".github/workflows/cascade-reconcile-check.yaml"
	companionPath := ".github/workflows/cascade-reconcile-companion.yaml"
	d, hasD := files[detectorPath]
	c, hasC := files[companionPath]
	o, hasO := files[OwnRepoCompanionPath]
	require.True(t, hasD, "own-repo + reconcile.enabled must emit the downstream detector %s", detectorPath)
	require.True(t, hasC, "own-repo + reconcile.enabled must emit the downstream companion %s", detectorPath)
	require.True(t, hasO, "own-repo must emit cascade's own companion %s", OwnRepoCompanionPath)
	return d, c, o
}

// TestOwnRepoReconcilePairing_PlanDistinctListeners is the 4-mode positive
// control (default/custom cli_source x action/binary install): Plan under
// --own-repo + reconcile.enabled must produce three writers with exactly one
// listener each and byte-distinct contents, the inert downstream companion
// must never carry the plain plan's adopting write side, and the read-only
// detector must be byte-identical to the one a non-own-repo plan emits.
func TestOwnRepoReconcilePairing_PlanDistinctListeners(t *testing.T) {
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
				manifest := filepath.Join(dir, ".github", "manifest.yaml")

				planned, err := Plan(PlanOptions{
					ConfigPath: manifest,
					OwnRepo:    true,
					CLIInstall: mode,
				})
				require.NoError(t, err)

				files := make(map[string]string, len(planned))
				for _, f := range planned {
					files[f.Path] = f.Content
				}
				detector, companion, own := pairingFiles(t, files)

				// The detector is the generated "Cascade Reconcile Check" and
				// carries a pull_request trigger.
				assert.Contains(t, detector, "name: Cascade Reconcile Check\n")
				assert.Contains(t, detector, "on:\n  pull_request:\n")

				// The downstream companion keeps its name and its ONLY
				// listener — the generated detector, never cascade's own
				// "PR Validation" source — but its write side is inert on
				// an own-repo tree: read-only, no adopting invocation, no
				// checkout of head files, with the neutral note in place.
				assert.Contains(t, companion, "name: Cascade Reconcile Companion\n")
				assert.Contains(t, companion, "workflows: [\"Cascade Reconcile Check\"]\n")
				assert.NotContains(t, companion, "PR Validation",
					"the downstream companion must stay a workflow_run listener on the detector")
				assert.Contains(t, companion, "INERT ON CASCADE'S OWN REPOSITORY",
					"the inert companion must carry the neutral pairing note")
				assert.NotContains(t, companion, "contents: write",
					"the inert downstream companion must never carry a write permission")
				assert.NotContains(t, companion, "          cascade reconcile",
					"the inert downstream companion must never invoke the adopting reconcile command")
				assert.NotContains(t, companion, actionCheckout,
					"the inert downstream companion must never check out head files to adopt")

				// The dedicated own companion listens ONLY to "PR Validation"
				// and is the ONLY adopter of the three writers.
				assert.Contains(t, own, "name: Pin Reconcile\n")
				assert.Contains(t, own, "workflows: [\"PR Validation\"]\n")
				assert.NotContains(t, own, "Cascade Reconcile Check",
					"the own companion must stay a workflow_run listener on PR Validation")
				assert.Contains(t, own, "          cascade reconcile --own-repo",
					"the own companion must stay the only adopting writer")

				// The two companions are byte-distinct: one writer per event.
				assert.NotEqual(t, companion, own,
					"the downstream companion and the own companion must never share bytes")

				// The own companion entry is exactly what the own-repo
				// generator renders for this manifest and install mode.
				cfg, cerr := config.ParseWithKey(manifest, config.DefaultManifestKey)
				require.NoError(t, cerr)
				assert.Equal(t, OwnRepoCompanionContent(cfg, dir, WithCLIInstall(mode)), own)

				// Downstream contrast: a plan WITHOUT --own-repo emits the
				// ACTIVE adopting companion — the write side own-repo mode
				// must never carry — and the two are byte-distinct. The
				// DETECTOR, by contrast, is byte-identical in both modes: it
				// stays fully active and read-only regardless of --own-repo.
				plain, err := Plan(PlanOptions{ConfigPath: manifest, CLIInstall: mode})
				require.NoError(t, err)
				var plainCompanion, plainDetector string
				for _, f := range plain {
					switch f.Path {
					case ".github/workflows/cascade-reconcile-companion.yaml":
						plainCompanion = f.Content
					case ".github/workflows/cascade-reconcile-check.yaml":
						plainDetector = f.Content
					case OwnRepoCompanionPath:
						t.Errorf("non-own-repo plan must not emit %s", OwnRepoCompanionPath)
					}
				}
				require.NotEmpty(t, plainCompanion, "reconcile.enabled plans the downstream companion without --own-repo too")
				require.NotEmpty(t, plainDetector, "reconcile.enabled plans the downstream detector without --own-repo too")
				assert.Contains(t, plainCompanion, "contents: write",
					"the plain downstream companion is the active adopting writer")
				assert.Contains(t, plainCompanion, "          cascade reconcile",
					"the plain downstream companion invokes the adopting reconcile command")
				assert.NotContains(t, plainCompanion, "INERT ON CASCADE'S OWN REPOSITORY")
				assert.NotEqual(t, plainCompanion, companion,
					"the active downstream companion and the inert own-repo render must never share bytes")
				assert.Equal(t, plainDetector, detector,
					"the read-only detector must be byte-identical with and without --own-repo")
			})
		}
	}
}

// TestOwnRepoReconcilePairing_GenerateMatchesPlan pins that the generate
// command's own-repo emission and Plan agree byte for byte on the three
// reconcile writers, so verify (which plans) can never disagree with what
// generate wrote.
func TestOwnRepoReconcilePairing_GenerateMatchesPlan(t *testing.T) {
	dir := reconcilePairingFixture(t, "")
	chdir(t, dir)

	require.NoError(t, runGenerateWorkflow(generateOptions{
		configPath:        ".github/manifest.yaml",
		manifestKey:       config.DefaultManifestKey,
		actionFolder:      "manage-release",
		outputPath:        ".github/workflows/orchestrate.yaml",
		promoteOutputPath: ".github/workflows/promote.yaml",
		force:             true,
		ownRepo:           true,
	}))

	planned, err := Plan(PlanOptions{
		ConfigPath: ".github/manifest.yaml",
		OwnRepo:    true,
	})
	require.NoError(t, err)

	generated := walkGeneratedFiles(t, dir)
	for _, f := range planned {
		if f.Path != ".github/workflows/cascade-reconcile-check.yaml" &&
			f.Path != ".github/workflows/cascade-reconcile-companion.yaml" &&
			f.Path != OwnRepoCompanionPath {
			continue
		}
		want, ok := generated[f.Path]
		require.True(t, ok, "generate wrote %s but Plan also emits it", f.Path)
		assert.Equal(t, want, f.Content, "Plan and generate must agree byte for byte on %s", f.Path)
	}
}

// TestOwnRepoReconcilePairing_RegenReplacesActiveDownstreamCompanion proves an
// existing managed ACTIVE downstream companion cannot linger on an own-repo
// tree after a regen: the inert bytes overwrite the same path, the read-only
// detector's bytes are unchanged (it is active in both modes), and the
// own-repo plan — what verify drift-checks — reads back clean.
func TestOwnRepoReconcilePairing_RegenReplacesActiveDownstreamCompanion(t *testing.T) {
	dir := reconcilePairingFixture(t, "")
	chdir(t, dir)
	manifest := ".github/manifest.yaml"

	run := func(ownRepo bool) {
		require.NoError(t, runGenerateWorkflow(generateOptions{
			configPath:        manifest,
			manifestKey:       config.DefaultManifestKey,
			actionFolder:      "manage-release",
			outputPath:        ".github/workflows/orchestrate.yaml",
			promoteOutputPath: ".github/workflows/promote.yaml",
			force:             true,
			ownRepo:           ownRepo,
		}))
	}
	companionPath := ".github/workflows/cascade-reconcile-companion.yaml"
	detectorPath := ".github/workflows/cascade-reconcile-check.yaml"

	// Seed the tree with a plain-mode regen: the downstream companion on disk
	// is the ACTIVE adopting writer.
	run(false)
	active, err := os.ReadFile(companionPath)
	require.NoError(t, err)
	activeDetector, err := os.ReadFile(detectorPath)
	require.NoError(t, err)
	require.Contains(t, string(active), "contents: write",
		"the plain-mode regen must seed the ACTIVE adopting companion")

	// The own-repo regen must replace the active writer in place: the inert
	// bytes land on the same path and cannot linger active unnoticed.
	run(true)
	replaced, err := os.ReadFile(companionPath)
	require.NoError(t, err)
	assert.Contains(t, string(replaced), "INERT ON CASCADE'S OWN REPOSITORY")
	assert.NotContains(t, string(replaced), "contents: write")
	assert.NotContains(t, string(replaced), "          cascade reconcile")
	assert.NotEqual(t, string(active), string(replaced),
		"the own-repo regen must overwrite the active downstream writer")

	// The detector is unchanged by the mode switch: it stays fully active and
	// read-only in both.
	replacedDetector, err := os.ReadFile(detectorPath)
	require.NoError(t, err)
	assert.Equal(t, string(activeDetector), string(replacedDetector))

	// And the own-repo plan — the bytes verify drift-checks — reads back
	// exactly what the regen wrote, so the tree verifies clean.
	planned, err := Plan(PlanOptions{ConfigPath: manifest, OwnRepo: true})
	require.NoError(t, err)
	for _, f := range planned {
		if f.Path == companionPath {
			assert.Equal(t, f.Content, string(replaced))
		}
	}
}
