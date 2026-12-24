package pinreconcile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stablekernel/cascade/internal/generate"
	"github.com/stretchr/testify/require"
)

const (
	ownRepoHeader = "# SINGLE SOURCE OF TRUTH for every third-party action version cascade pins.\n" +
		"#\n" +
		"# This header must survive a full re-marshal of the file.\n"

	ownRepoOldCheckoutSHA = "1111111111111111111111111111111111111111"
	ownRepoNewCheckoutSHA = "2222222222222222222222222222222222222222"
	ownRepoOldUploadSHA   = "3333333333333333333333333333333333333333"
	ownRepoNewUploadSHA   = "4444444444444444444444444444444444444444"
)

// writeOwnRepoTestRepo lays out a minimal cascade-shaped repo: a disk
// action_pins.yaml (with a header comment block) carrying stale SHAs for
// actions/checkout and actions/upload-artifact, a build workflow stub, and a
// two-environment manifest so regenerate produces both orchestrate.yaml and
// promote.yaml. It returns the repo root and the action_pins.yaml path.
func writeOwnRepoTestRepo(t *testing.T) (dir, pinsPath string) {
	t.Helper()
	dir = t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "internal", "generate"), 0o755))

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, ".github", "workflows", "build.yaml"),
		[]byte("name: Build\non:\n  workflow_call:\n"), 0o644))

	manifest := "ci:\n" +
		"  config:\n" +
		"    trunk_branch: main\n" +
		"    environments: [dev, prod]\n" +
		"    pin_mode: sha\n" +
		"    builds:\n" +
		"      - name: app\n" +
		"        workflow: .github/workflows/build.yaml\n" +
		"        triggers: [\"src/**\"]\n" +
		"    deploys: []\n"
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, ".github", "manifest.yaml"), []byte(manifest), 0o644))

	pinsPath = filepath.Join(dir, "internal", "generate", "action_pins.yaml")
	pinsYAML := ownRepoHeader +
		"actions:\n" +
		"  actions/checkout:        { tag: v7, sha: " + ownRepoOldCheckoutSHA + ", version: v7.0.0, emit: true }\n" +
		"  actions/upload-artifact: { tag: v7, sha: " + ownRepoOldUploadSHA + ", version: v7.0.1, emit: true }\n"
	require.NoError(t, os.WriteFile(pinsPath, []byte(pinsYAML), 0o644))

	return dir, pinsPath
}

// TestRunOwnRepo_AdoptsWorkflowAndCompositeActionBumps proves the own-repo
// mode: a bump landing in a hand-written workflow AND one landing only in a
// composite action are both adopted into the on-disk action_pins.yaml (a full
// re-marshal, since cascade owns that file), its header survives, and every
// regenerated file (not just orchestrate.yaml) agrees with the adopted pins.
func TestRunOwnRepo_AdoptsWorkflowAndCompositeActionBumps(t *testing.T) {
	dir, pinsPath := writeOwnRepoTestRepo(t)

	handWritten := filepath.Join(".github", "workflows", "hand-written.yaml")
	require.NoError(t, os.WriteFile(filepath.Join(dir, handWritten),
		[]byte("      - uses: actions/checkout@"+ownRepoNewCheckoutSHA+" # v8.0.0\n"), 0o644))

	compositeAction := filepath.Join(".github", "actions", "setup-cli", "action.yaml")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".github", "actions", "setup-cli"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, compositeAction),
		[]byte("runs:\n  using: composite\n  steps:\n    - uses: actions/upload-artifact@"+ownRepoNewUploadSHA+" # v8.0.1\n"), 0o644))

	changed, err := RunOwnRepo(OwnRepoOptions{
		Root:           dir,
		ActionPinsPath: pinsPath,
		ChangedFiles:   []string{handWritten, compositeAction},
	})
	require.NoError(t, err)
	require.True(t, changed)

	pinsBytes, err := os.ReadFile(pinsPath)
	require.NoError(t, err)
	pins := string(pinsBytes)

	require.Contains(t, pins, ownRepoNewCheckoutSHA, "the workflow bump must be adopted")
	require.Contains(t, pins, ownRepoNewUploadSHA, "the composite-action bump must be adopted, not just the workflow one")
	require.Contains(t, pins, "This header must survive a full re-marshal of the file.",
		"the header comment block must survive the re-marshal")

	for _, workflow := range []string{"orchestrate.yaml", "promote.yaml"} {
		content, err := os.ReadFile(filepath.Join(dir, ".github", "workflows", workflow))
		require.NoError(t, err)

		want := map[string]generate.ActionPinEntry{
			"actions/checkout": {SHA: ownRepoNewCheckoutSHA, Version: "v8.0.0", Emit: true},
		}
		mismatches := generate.ScanUsesForPinDrift(workflow, string(content), want)
		require.Emptyf(t, mismatches, "%s must carry the adopted pin cleanly", workflow)
	}
}

// TestRunOwnRepo_ConvergedTreeIsNoOp mirrors Run's idempotency guarantee for
// the own-repo mode: re-running against an already-adopted tree changes nothing.
func TestRunOwnRepo_ConvergedTreeIsNoOp(t *testing.T) {
	dir, pinsPath := writeOwnRepoTestRepo(t)

	handWritten := filepath.Join(".github", "workflows", "hand-written.yaml")
	require.NoError(t, os.WriteFile(filepath.Join(dir, handWritten),
		[]byte("      - uses: actions/checkout@"+ownRepoNewCheckoutSHA+" # v8.0.0\n"), 0o644))

	opts := OwnRepoOptions{Root: dir, ActionPinsPath: pinsPath, ChangedFiles: []string{handWritten}}

	changed, err := RunOwnRepo(opts)
	require.NoError(t, err)
	require.True(t, changed)

	before, err := os.ReadFile(pinsPath)
	require.NoError(t, err)

	changed, err = RunOwnRepo(opts)
	require.NoError(t, err)
	require.False(t, changed, "a converged tree must report no change")

	after, err := os.ReadFile(pinsPath)
	require.NoError(t, err)
	require.Equal(t, before, after, "a no-op pass must not rewrite action_pins.yaml")
}

// TestRunOwnRepo_RegenerateRetainsModeAndOwnRepo proves the regenerate inside
// RunOwnRepo cannot flip either surface that makes cascade's own tree its own:
//
//   - OwnRepo pairing: the reconcile lane emits THREE distinct writers — the
//     downstream detector and its workflow_run companion (workflow_run on the
//     generated "Cascade Reconcile Check" detector, never the self-hosted
//     variant) plus the dedicated own companion pin-reconcile.yaml, the only
//     self-hosted writer. A regenerate that rendered the self-hosted bytes
//     into cascade-reconcile-companion.yaml would create two writers both
//     listening to "PR Validation" and both able to push.
//   - Install mode: --cli-install is a generator flag, not a manifest key, so
//     the mode reaches the regenerate explicitly via OwnRepoOptions.CLIInstall
//     (exactly what the generated own-repo companion passes through
//     --cli-install). A binary-mode regenerate must produce binary-mode output;
//     an action-mode regenerate action-mode. A flip would rewrite every
//     workflow's install path behind the reconcile bump.
func TestRunOwnRepo_RegenerateRetainsModeAndOwnRepo(t *testing.T) {
	// The base fixture manifest already carries pin_mode: sha; the custom
	// source adds its companions (a pinned custom action source is required
	// by validateCLISourcePinning).
	customPins := "\n    cli_source: acme/cascade\n" +
		"    cli_version: v1.2.3\n" +
		"    cli_version_sha: a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4"

	t.Run("binary-mode tree stays binary-mode and self-hosted", func(t *testing.T) {
		dir, pinsPath := writeOwnRepoTestRepo(t)
		// The manifest opts into the custom distribution (pinned) and the
		// reconcile lane, whose companion carries the install step.
		manifestPath := filepath.Join(dir, ".github", "manifest.yaml")
		raw, err := os.ReadFile(manifestPath)
		require.NoError(t, err)
		updated := strings.Replace(string(raw), "    pin_mode: sha\n",
			"    pin_mode: sha"+customPins+"\n    reconcile:\n      enabled: true\n", 1)
		require.NoError(t, os.WriteFile(manifestPath, []byte(updated), 0o644))

		handWritten := filepath.Join(".github", "workflows", "hand-written.yaml")
		require.NoError(t, os.WriteFile(filepath.Join(dir, handWritten),
			[]byte("      - uses: actions/checkout@"+ownRepoNewCheckoutSHA+" # v8.0.0\n"), 0o644))

		// The mode is passed explicitly, as the generated own-repo companion
		// does through --cli-install; it is never inferred from the tree.
		changed, err := RunOwnRepo(OwnRepoOptions{Root: dir, ActionPinsPath: pinsPath, ChangedFiles: []string{handWritten}, CLIInstall: "binary"})
		require.NoError(t, err)
		require.True(t, changed)

		orchestrate, err := os.ReadFile(filepath.Join(dir, ".github", "workflows", "orchestrate.yaml"))
		require.NoError(t, err)
		require.NotContains(t, string(orchestrate), "setup-cli@",
			"a binary-mode tree must regenerate binary-mode, not flip to the composite action")

		companion, err := os.ReadFile(filepath.Join(dir, ".github", "workflows", "cascade-reconcile-companion.yaml"))
		require.NoError(t, err)
		require.NotContains(t, string(companion), generate.OwnRepoGeneratedFileMarker,
			"the downstream companion must stay downstream, never the self-hosted variant")
		require.Contains(t, string(companion), "workflows: [\"Cascade Reconcile Check\"]\n",
			"the downstream companion must stay a workflow_run listener on the generated detector")

		// The self-hosted variant lives only in the dedicated own companion: a
		// custom distribution re-addresses ITS self-install, and the explicit
		// binary mode must survive the regenerate there too.
		own, err := os.ReadFile(filepath.Join(dir, ".github", "workflows", "pin-reconcile.yaml"))
		require.NoError(t, err)
		require.Contains(t, string(own), generate.OwnRepoGeneratedFileMarker,
			"cascade's own reconcile companion must stay the self-hosted variant")
		require.Contains(t, string(own), "CASCADE_CLI_SOURCE: acme/cascade",
			"the self-hosted companion must install from the configured distribution")
		require.Contains(t, string(own), "--cli-install=binary",
			"a binary-mode regenerate must keep the own companion's reconcile in binary mode")
	})

	t.Run("action-mode tree stays action-mode", func(t *testing.T) {
		dir, pinsPath := writeOwnRepoTestRepo(t)
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".github", "workflows", "orchestrate.yaml"),
			[]byte("name: Orchestrate\njobs:\n  setup:\n    steps:\n      - name: Setup CLI\n        uses: acme/cascade/.github/actions/setup-cli@a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4\n"), 0o644))

		handWritten := filepath.Join(".github", "workflows", "hand-written.yaml")
		require.NoError(t, os.WriteFile(filepath.Join(dir, handWritten),
			[]byte("      - uses: actions/checkout@"+ownRepoNewCheckoutSHA+" # v8.0.0\n"), 0o644))

		changed, err := RunOwnRepo(OwnRepoOptions{Root: dir, ActionPinsPath: pinsPath, ChangedFiles: []string{handWritten}, CLIInstall: "action"})
		require.NoError(t, err)
		require.True(t, changed)

		orchestrate, err := os.ReadFile(filepath.Join(dir, ".github", "workflows", "orchestrate.yaml"))
		require.NoError(t, err)
		require.Contains(t, string(orchestrate), "setup-cli@",
			"an action-mode regenerate must stay action-mode, not flip to the binary script")
	})
}

// TestRunOwnRepo_ExplicitModeSurvivesUnrelatedGeneratedWorkflow mirrors the
// downstream regression for the own-repo mode: a legacy orchestrate variant
// carrying an action-mode Setup CLI step must not flip an explicitly binary
// regenerate — the mode is carried through OwnRepoOptions.CLIInstall, never
// scanned out of the tree's generated files.
func TestRunOwnRepo_ExplicitModeSurvivesUnrelatedGeneratedWorkflow(t *testing.T) {
	dir, pinsPath := writeOwnRepoTestRepo(t)

	require.NoError(t, os.WriteFile(filepath.Join(dir, ".github", "workflows", "orchestrate-legacy.yaml"),
		[]byte("name: Legacy\non: workflow_dispatch\njobs:\n  custom:\n    runs-on: ubuntu-latest\n    steps:\n      - name: Setup CLI\n        uses: acme/cascade/.github/actions/setup-cli@a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4\n"), 0o644))

	handWritten := filepath.Join(".github", "workflows", "hand-written.yaml")
	require.NoError(t, os.WriteFile(filepath.Join(dir, handWritten),
		[]byte("      - uses: actions/checkout@"+ownRepoNewCheckoutSHA+" # v8.0.0\n"), 0o644))

	changed, err := RunOwnRepo(OwnRepoOptions{Root: dir, ActionPinsPath: pinsPath, ChangedFiles: []string{handWritten}, CLIInstall: "binary"})
	require.NoError(t, err)
	require.True(t, changed)

	orchestrate, err := os.ReadFile(filepath.Join(dir, ".github", "workflows", "orchestrate.yaml"))
	require.NoError(t, err)
	require.NotContains(t, string(orchestrate), "setup-cli@",
		"an unrelated legacy workflow must not flip an explicitly binary own-repo regenerate to the composite action")
}

// TestRunOwnRepo_InvalidCLIModeFailsBeforeWrite proves the own-repo
// fail-before-write guard: an unrecognized install mode is rejected before the
// adopted ref lands in action_pins.yaml, so a run that could not regenerate in
// the requested mode never leaves a pin change behind.
func TestRunOwnRepo_InvalidCLIModeFailsBeforeWrite(t *testing.T) {
	dir, pinsPath := writeOwnRepoTestRepo(t)

	handWritten := filepath.Join(".github", "workflows", "hand-written.yaml")
	require.NoError(t, os.WriteFile(filepath.Join(dir, handWritten),
		[]byte("      - uses: actions/checkout@"+ownRepoNewCheckoutSHA+" # v8.0.0\n"), 0o644))

	beforePins, err := os.ReadFile(pinsPath)
	require.NoError(t, err)

	changed, err := RunOwnRepo(OwnRepoOptions{Root: dir, ActionPinsPath: pinsPath, ChangedFiles: []string{handWritten}, CLIInstall: "latest"})
	require.Error(t, err)
	require.False(t, changed)
	require.ErrorContains(t, err, "invalid cli install mode")

	afterPins, err := os.ReadFile(pinsPath)
	require.NoError(t, err)
	require.Equal(t, string(beforePins), string(afterPins),
		"an invalid install mode must fail before action_pins.yaml is adopted")
	require.NotContains(t, string(afterPins), ownRepoNewCheckoutSHA,
		"no pin change may survive a rejected regenerate")
}
