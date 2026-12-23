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
//   - OwnRepo: the reconcile companion must stay the self-hosted variant
//     (self-install from the configured distribution). A mode-less Plan would
//     emit the downstream third-party companion, silently re-addressing
//     cascade's own self-install to another distribution.
//   - Install mode: --cli-install is a generator flag, not a manifest key, so
//     the mode is detected from the tree's existing generated orchestrate
//     output. A binary-mode tree must regenerate binary-mode; an action-mode
//     tree action-mode. A flip would rewrite every workflow's install path
//     behind the reconcile bump.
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

		// Pre-existing generated output declares the tree's install mode:
		// binary mode carries a Setup CLI step with no setup-cli uses.
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".github", "workflows", "orchestrate.yaml"),
			[]byte("name: Orchestrate\njobs:\n  setup:\n    steps:\n      - name: Setup CLI\n        run: echo pre-existing\n"), 0o644))

		handWritten := filepath.Join(".github", "workflows", "hand-written.yaml")
		require.NoError(t, os.WriteFile(filepath.Join(dir, handWritten),
			[]byte("      - uses: actions/checkout@"+ownRepoNewCheckoutSHA+" # v8.0.0\n"), 0o644))

		changed, err := RunOwnRepo(OwnRepoOptions{Root: dir, ActionPinsPath: pinsPath, ChangedFiles: []string{handWritten}})
		require.NoError(t, err)
		require.True(t, changed)

		orchestrate, err := os.ReadFile(filepath.Join(dir, ".github", "workflows", "orchestrate.yaml"))
		require.NoError(t, err)
		require.NotContains(t, string(orchestrate), "setup-cli@",
			"a binary-mode tree must regenerate binary-mode, not flip to the composite action")

		companion, err := os.ReadFile(filepath.Join(dir, ".github", "workflows", "cascade-reconcile-companion.yaml"))
		require.NoError(t, err)
		require.Contains(t, string(companion), generate.OwnRepoGeneratedFileMarker,
			"cascade's own reconcile companion must stay the self-hosted variant")
		require.Contains(t, string(companion), "CASCADE_CLI_SOURCE: acme/cascade",
			"the self-hosted companion must install from the configured distribution")
	})

	t.Run("action-mode tree stays action-mode", func(t *testing.T) {
		dir, pinsPath := writeOwnRepoTestRepo(t)
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".github", "workflows", "orchestrate.yaml"),
			[]byte("name: Orchestrate\njobs:\n  setup:\n    steps:\n      - name: Setup CLI\n        uses: acme/cascade/.github/actions/setup-cli@a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4\n"), 0o644))

		handWritten := filepath.Join(".github", "workflows", "hand-written.yaml")
		require.NoError(t, os.WriteFile(filepath.Join(dir, handWritten),
			[]byte("      - uses: actions/checkout@"+ownRepoNewCheckoutSHA+" # v8.0.0\n"), 0o644))

		changed, err := RunOwnRepo(OwnRepoOptions{Root: dir, ActionPinsPath: pinsPath, ChangedFiles: []string{handWritten}})
		require.NoError(t, err)
		require.True(t, changed)

		orchestrate, err := os.ReadFile(filepath.Join(dir, ".github", "workflows", "orchestrate.yaml"))
		require.NoError(t, err)
		require.Contains(t, string(orchestrate), "setup-cli@",
			"an action-mode tree must regenerate action-mode, not flip to the binary script")
	})
}
