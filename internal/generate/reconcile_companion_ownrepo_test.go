package generate

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stablekernel/cascade/internal/config"
)

// ownRepoReconcileConfig builds the TrunkConfig cascade's own self-heal
// companion is generated from: reconcile enabled, sha pin mode (so the emitted
// action refs are SHA-pinned like the committed workflow), and the
// trigger-capable state token that carries the branch write.
func ownRepoReconcileConfig() *config.TrunkConfig {
	return &config.TrunkConfig{
		TrunkBranch: "main",
		PinMode:     config.PinModeSHA,
		StateToken:  "${{ secrets.CASCADE_STATE_TOKEN }}",
		Reconcile:   &config.ReconcileConfig{Enabled: true},
	}
}

// TestReconcileGenerator_OwnRepoCompanion_StableSelector is the regression test
// for the self-install defect: cascade's own companion must install the latest
// NON-prerelease release, never the newest tag (which can be an rc or a draft).
// It fails before the own-repo variant exists and passes after.
func TestReconcileGenerator_OwnRepoCompanion_StableSelector(t *testing.T) {
	content, err := NewReconcileGenerator(ownRepoReconcileConfig(), t.TempDir(), WithOwnRepo()).GenerateCompanion()
	require.NoError(t, err)

	// The install selector filters out prereleases and drafts.
	assert.Contains(t, content, "--exclude-pre-releases")
	assert.Contains(t, content, "--exclude-drafts")

	// It must NOT install via an unfiltered `-L 1` selector that would pick up
	// the newest rc or draft tag.
	assert.NotContains(t, content, "gh release list -R stablekernel/cascade -L 1 --json",
		"own-repo companion must not install the newest tag unfiltered")

	// The versioned asset glob is preserved.
	assert.Contains(t, content, "cascade_*_linux_amd64.tar.gz")
}

// TestReconcileGenerator_OwnRepoCompanion_ScansBothTrees proves the own-repo
// companion diffs the composite-action tree as well as the workflow tree, since
// cascade governs pins in both, and wires the own-repo reconcile invocation.
func TestReconcileGenerator_OwnRepoCompanion_ScansBothTrees(t *testing.T) {
	content, err := NewReconcileGenerator(ownRepoReconcileConfig(), t.TempDir(), WithOwnRepo()).GenerateCompanion()
	require.NoError(t, err)

	assert.Contains(t, content, "-- .github/workflows/ .github/actions/",
		"own-repo companion must scan both the workflow and composite-action trees")
	assert.Contains(t, content, "cascade reconcile --own-repo --action-pins internal/generate/action_pins.yaml \"${args[@]}\"")
	assert.Contains(t, content, "--changed-file")

	// The commit stages the manifest-first allowlist rather than a blanket add.
	assert.Contains(t, content, "git add internal/generate/action_pins.yaml '.github/workflows/*.yaml'")
	assert.NotContains(t, content, "git add -A\n")
}

// TestReconcileGenerator_OwnRepoCompanion_SecurityPosture asserts the own-repo
// companion keeps the same trusted-metadata, same-repo-only, state-token posture
// as the emitted user companion.
func TestReconcileGenerator_OwnRepoCompanion_SecurityPosture(t *testing.T) {
	content, err := NewReconcileGenerator(ownRepoReconcileConfig(), t.TempDir(), WithOwnRepo()).GenerateCompanion()
	require.NoError(t, err)

	assert.True(t, strings.HasPrefix(content, OwnRepoGeneratedFileMarker),
		"own-repo companion must carry the distinct own-repo generated marker")
	assert.NotContains(t, content, GeneratedFileMarker,
		"own-repo companion must not carry the plain marker, so verify's orphan scan skips it")
	assert.Contains(t, content, "on:\n  workflow_run:")
	assert.Contains(t, content, `workflows: ["PR Validation"]`)
	assert.Contains(t, content, "permissions: {}")
	assert.Contains(t, content, "if: github.event.workflow_run.event == 'pull_request'")

	// Trusted-metadata PR resolution, never off the fork-controlled artifact.
	assert.Contains(t, content, "const run = context.payload.workflow_run;")
	assert.Contains(t, content, "prNumber = run.pull_requests[0].number;")

	// Same-repo only: a fork head is skipped, never handed the write token.
	assert.Contains(t, content, "the self-heal push is same-repo only")

	// The branch write uses the trigger-capable state token, not the default one.
	assert.Contains(t, content, "token: ${{ secrets.CASCADE_STATE_TOKEN }}")

	// A pinned release binary, never a build off the PR head tree.
	assert.NotContains(t, content, "go run")
	assert.NotContains(t, content, "go build")
}

// TestReconcileGenerator_UserCompanion_UnchangedByOwnRepoVariant proves the
// own-repo option does not leak into the default user emission: the user
// companion still installs via setup-cli and scans only the workflows tree.
func TestReconcileGenerator_UserCompanion_UnchangedByOwnRepoVariant(t *testing.T) {
	content, err := NewReconcileGenerator(reconcileConfig(), t.TempDir()).GenerateCompanion()
	require.NoError(t, err)

	assert.Contains(t, content, "setup-cli@", "user companion still installs via setup-cli")
	assert.NotContains(t, content, "--exclude-pre-releases",
		"user companion must not carry the own-repo install selector")
	assert.NotContains(t, content, "--own-repo", "user companion must not run own-repo reconcile")
	assert.NotContains(t, content, "-- .github/workflows/ .github/actions/",
		"user companion scans only the workflows tree, not the composite-action tree")
	assert.Contains(t, content, `workflows: ["Cascade Reconcile Check"]`)
}

// TestReconcileGenerator_OwnRepoCompanion_Actionlint runs actionlint over the
// generated own-repo companion. Skipped when actionlint is not installed.
func TestReconcileGenerator_OwnRepoCompanion_Actionlint(t *testing.T) {
	bin, err := exec.LookPath("actionlint")
	if err != nil {
		t.Skip("actionlint not installed")
	}

	companion, err := NewReconcileGenerator(ownRepoReconcileConfig(), t.TempDir(), WithOwnRepo()).GenerateCompanion()
	require.NoError(t, err)

	dir := t.TempDir()
	wfDir := filepath.Join(dir, ".github", "workflows")
	require.NoError(t, os.MkdirAll(wfDir, 0755))
	path := filepath.Join(wfDir, "pin-reconcile.yaml")
	require.NoError(t, os.WriteFile(path, []byte(companion), 0644))

	gitInit := exec.Command("git", "init", "-q")
	gitInit.Dir = dir
	require.NoError(t, gitInit.Run(), "git init for actionlint project root")

	cmd := exec.Command(bin, "-shellcheck=", path)
	cmd.Dir = dir
	out, runErr := cmd.CombinedOutput()
	assert.NoError(t, runErr, "actionlint reported issues:\n%s", string(out))
}

// TestOwnRepoReconcileCompanionMatchesCommitted is the ongoing drift lock: the
// generated own-repo companion must equal the committed pin-reconcile.yaml
// byte-for-byte, so a future hand-edit of that file fails the suite. The lock
// is manifest-aware: the render comes from the repository's own manifest (key
// ci), so a custom cli_source re-addresses the companion's install step and
// the committed file must match THAT render — regenerating with
// UPDATE_GOLDEN=1 can never restore upstream bytes against a custom source.
// For the default source the render is the historical bytes, so a clean tree
// stays clean.
func TestOwnRepoReconcileCompanionMatchesCommitted(t *testing.T) {
	root := filepath.Dir(repoGitHubDir(t))
	manifestPath := filepath.Join(root, ".github", "manifest.yaml")
	cfg, err := config.ParseWithKey(manifestPath, "ci")
	require.NoErrorf(t, err, "parsing the repository's own manifest %s", manifestPath)

	companion := OwnRepoCompanionContent(cfg, root)

	committedPath := filepath.Join(repoGitHubDir(t), "workflows", "pin-reconcile.yaml")

	if os.Getenv("UPDATE_GOLDEN") == "1" {
		require.NoError(t, os.WriteFile(committedPath, []byte(companion), 0644))
		t.Logf("updated %s from the generator (manifest cli_source=%s)", committedPath, cfg.GetCLISource())
		return
	}

	committed, err := os.ReadFile(committedPath) //nolint:gosec // fixed path under the repo's own .github tree.
	require.NoError(t, err)
	assert.Equal(t, string(committed), companion,
		"pin-reconcile.yaml drifted from the own-repo generator; regenerate with UPDATE_GOLDEN=1")
}

// TestOwnRepoCompanionCustomSourceReaddressesInstall locks the custom-source
// fork requirement: with a nondefault cli_source the own-repo companion must
// re-address its install step to the configured distribution (strict custom
// install, mandatory signature verification) and must never leave the
// upstream downloads behind. The default render keeps the historical bytes.
func TestOwnRepoCompanionCustomSourceReaddressesInstall(t *testing.T) {
	custom := *ownRepoReconcileConfig()
	custom.CLISource = "acme/cascade"
	content := OwnRepoCompanionContent(&custom, t.TempDir())

	// The upstream distribution must not appear in any download or listing.
	assert.NotContains(t, content, "-R "+config.DefaultCLISource,
		"a custom cli_source must never leave the upstream release downloads behind")
	assert.NotContains(t, content, "gh release list -R "+config.DefaultCLISource)

	// The custom install contract is present and mandatory: the configured
	// slug, the install destination, and the pinned-verifier signature gate.
	assert.Contains(t, content, "CASCADE_CLI_SOURCE: acme/cascade")
	assert.Contains(t, content, "CASCADE_INSTALL_DIR: /usr/local/bin")
	assert.Contains(t, content, "COSIGN_BIN",
		"the custom companion must verify with the pinned verifier, not an ambient PATH cosign")
	assert.Contains(t, content, "verify-blob",
		"the custom companion must run keyless signature verification")

	// The default render is the historical bytes: the upstream slug stays.
	def := OwnRepoCompanionContent(ownRepoReconcileConfig(), t.TempDir())
	assert.Contains(t, def, "gh release list -R "+config.DefaultCLISource,
		"the default companion keeps the historical upstream install")
	assert.NotContains(t, def, "COSIGN_BIN")
}

// TestOwnRepoGeneratePlansCompanionIndependentOfReconcile locks the plan
// contract: own-repo mode plans cascade's own companion (pin-reconcile.yaml)
// even when the manifest plans no downstream reconcile lane, and the
// downstream companions stay gated on reconcile.enabled. Plan, generate and
// verify must agree on one file set.
func TestOwnRepoGeneratePlansCompanionIndependentOfReconcile(t *testing.T) {
	baseDir := t.TempDir()
	// A manifest with no reconcile lane: own-repo mode must still plan
	// cascade's own companion, and must not plan the downstream pair.
	manifest := filepath.Join(baseDir, "manifest.yaml")
	require.NoError(t, os.WriteFile(manifest, []byte(`ci:
  config:
    trunk_branch: main
    pin_mode: sha
    state_token: ${{ secrets.CASCADE_STATE_TOKEN }}
`), 0o644))

	planned, err := Plan(PlanOptions{ConfigPath: manifest, OwnRepo: true})
	require.NoError(t, err)

	paths := make([]string, 0, len(planned))
	for _, f := range planned {
		paths = append(paths, f.Path)
	}
	assert.Contains(t, paths, OwnRepoCompanionPath,
		"own-repo plan must include cascade's own companion regardless of reconcile.enabled")
	assert.NotContains(t, paths, ".github/workflows/cascade-reconcile-check.yaml",
		"a manifest with no reconcile lane must not plan the downstream detector")
	assert.NotContains(t, paths, ".github/workflows/cascade-reconcile-companion.yaml",
		"a manifest with no reconcile lane must not plan the downstream companion")

	// The planned companion content is exactly what the own-repo generator
	// renders from the same manifest (and, for the default source, what the
	// drift lock compares to).
	for _, f := range planned {
		if f.Path == OwnRepoCompanionPath {
			cfg, cerr := config.ParseWithKey(manifest, "ci")
			require.NoError(t, cerr)
			assert.Equal(t, OwnRepoCompanionContent(cfg, baseDir), f.Content)
		}
	}
}

// TestPRWorkflowEmbedsReconcileDetectorShape locks the reconcile-detector shape
// inside the pr.yaml workflow-drift job. The detector is intentionally NOT a
// standalone generated file: cascade's own detector shares the workflow-drift
// job with the source-built verify step (it runs /tmp/cascade, not a release
// binary, under a set +e advisory frame), so generating the whole multi-purpose
// job would destabilize the required PR gate. Instead this test asserts the
// job carries the reconcile-detector invariants: it scans both governed trees,
// runs `reconcile --check --check-output` over --changed-file args, and uploads
// the pin-reconcile-result artifact.
func TestPRWorkflowEmbedsReconcileDetectorShape(t *testing.T) {
	prPath := filepath.Join(repoGitHubDir(t), "workflows", "pr.yaml")
	raw, err := os.ReadFile(prPath) //nolint:gosec // fixed path under the repo's own .github tree.
	require.NoError(t, err)
	pr := string(raw)

	assert.Contains(t, pr, "-- .github/workflows/ .github/actions/",
		"pr.yaml reconcile detector must scan both governed trees")
	assert.Contains(t, pr, "reconcile --check --check-output pin-reconcile-result.json",
		"pr.yaml must run the read-only reconcile detector")
	assert.Contains(t, pr, "--changed-file", "detector must pass the changed files through")
	assert.Contains(t, pr, "name: pin-reconcile-result",
		"pr.yaml must upload the pin-reconcile-result artifact for the companion")
}

// TestReconcileGenerator_OwnRepoCompanion_CustomSource pins the cli_source
// threading in the own-repo companion: a fork's self-heal installs its own
// distribution's latest stable release and verifies the archive sha256 against
// the release's checksums.txt before installing, instead of the unchecked
// extraction the default (upstream, self-published) path keeps for byte
// compatibility. The proceed condition and latest-stable-only policy are
// shared, so the selector tests above cover both variants.
func TestReconcileGenerator_OwnRepoCompanion_CustomSource(t *testing.T) {
	cfg := ownRepoReconcileConfig()
	cfg.CLISource = "acme/cascade"
	content, err := NewReconcileGenerator(cfg, t.TempDir(), WithOwnRepo()).GenerateCompanion()
	require.NoError(t, err)

	// Latest-stable listing and the embedded install target the configured
	// distribution, never the upstream one: the custom preamble resolves
	// "latest" from $SOURCE, which the step env binds to the configured slug.
	assert.Contains(t, content, `gh release list -R "$SOURCE" -L 1 --exclude-pre-releases --exclude-drafts`)
	assert.Contains(t, content, "CASCADE_CLI_SOURCE: acme/cascade")
	assert.NotContains(t, content, "-R stablekernel/cascade")
	assert.NotContains(t, content, "uses: stablekernel/cascade/.github/actions/setup-cli@")

	// The custom install shares the strict custom installer binary mode uses
	// (heredoc-embedded install-custom.sh): signature verification is mandatory
	// and the identity is anchored on the configured slug — the inline
	// checksum-only path this test previously pinned could install an
	// unverified binary, which is exactly what must not return.
	assert.Contains(t, content, "cat > \"$CASCADE_WORK/install-custom.sh\" <<'CASCADE_INSTALL_SH_EOF'")
	assert.Contains(t, content, "a custom distribution must publish a signature bundle. Refusing to install.")
	assert.Contains(t, content, "cannot fall back to sha256-only")
	assert.Contains(t, content, `--certificate-identity-regexp="$SOURCE_IDENTITY"`)
	// The strict installer derives the identity from the source, so the
	// historical hardcoded upstream identity must be absent.
	assert.NotContains(t, content, `--certificate-identity-regexp='^https://github.com/stablekernel/cascade/'`)

	// The proceed condition is unchanged: the step still gates on the resolve
	// job's verdict.
	assert.Contains(t, content, "if: steps.resolve.outputs.proceed == 'true'")
}

// TestReconcileGenerator_OwnRepoCompanion_CarriesExplicitCLIMode proves the
// own-repo reconcile invocation threads the CLI install mode explicitly, never
// inferred from generated output (generated files are targets, never sources).
// The default SOURCE keeps the historical argv in both install modes — the
// pinned default release predates --cli-install — so the default emission is
// byte-identical in action AND binary mode; only a custom-source binary
// companion carries the flag.
func TestReconcileGenerator_OwnRepoCompanion_CarriesExplicitCLIMode(t *testing.T) {
	t.Run("default action emission is byte-identical", func(t *testing.T) {
		content, err := NewReconcileGenerator(ownRepoReconcileConfig(), t.TempDir(), WithOwnRepo()).GenerateCompanion()
		require.NoError(t, err)
		assert.Contains(t, content, "cascade reconcile --own-repo --action-pins internal/generate/action_pins.yaml \"${args[@]}\"")
		assert.NotContains(t, content, "--cli-install=",
			"the default (action) emission must stay byte-identical: no mode flag")
	})

	t.Run("default binary emission is byte-identical to the historical argv", func(t *testing.T) {
		// The pinned default recipient has no --cli-install flag: an unknown
		// flag exits 1 mid-reconcile, so the default-source binary own
		// companion must keep the exact historical invocation (the inherited
		// upstream contract; a binary default tree regenerates as action mode
		// on adoption).
		gen := NewReconcileGenerator(ownRepoReconcileConfig(), t.TempDir(), WithOwnRepo())
		gen.setInstallMode(cliInstallModeBinary)
		content, err := gen.GenerateCompanion()
		require.NoError(t, err)
		assert.Contains(t, content, "cascade reconcile --own-repo --action-pins internal/generate/action_pins.yaml \"${args[@]}\"")
		assert.NotContains(t, content, "cascade reconcile --own-repo --cli-install=",
			"a default-source binary own companion must stay consumable by the pinned default release: no mode flag")
	})

	t.Run("custom binary mode carries the flag explicitly", func(t *testing.T) {
		cfg := ownRepoReconcileConfig()
		cfg.CLISource = "acme/cascade"
		gen := NewReconcileGenerator(cfg, t.TempDir(), WithOwnRepo())
		gen.setInstallMode(cliInstallModeBinary)
		content, err := gen.GenerateCompanion()
		require.NoError(t, err)
		assert.Contains(t, content, "cascade reconcile --own-repo --cli-install=binary --action-pins internal/generate/action_pins.yaml \"${args[@]}\"")
	})
}

// TestOwnRepoCompanionContent_CarriesExplicitCLIMode locks the public write and
// drift-check path: `generate-workflow --own-repo --cli-install=binary` and
// `verify --own-repo --cli-install=binary` both render the companion through
// OwnRepoCompanionContent, so the mode must reach the emitted reconcile
// invocation through the same option tail. The flag is custom-source only: a
// default-source render stays byte-identical in BOTH modes (the pinned default
// release predates the flag), while a custom-source binary render carries it.
func TestOwnRepoCompanionContent_CarriesExplicitCLIMode(t *testing.T) {
	custom := ownRepoReconcileConfig()
	custom.CLISource = "acme/cascade"
	binary := OwnRepoCompanionContent(custom, t.TempDir(), WithCLIInstall("binary"))
	assert.Contains(t, binary, "cascade reconcile --own-repo --cli-install=binary --action-pins internal/generate/action_pins.yaml \"${args[@]}\"")

	defaultBinary := OwnRepoCompanionContent(ownRepoReconcileConfig(), t.TempDir(), WithCLIInstall("binary"))
	assert.Contains(t, defaultBinary, "cascade reconcile --own-repo --action-pins internal/generate/action_pins.yaml \"${args[@]}\"")
	assert.NotContains(t, defaultBinary, "cascade reconcile --own-repo --cli-install=",
		"a default-source binary render must stay consumable by the pinned default release: no mode flag")

	def := OwnRepoCompanionContent(ownRepoReconcileConfig(), t.TempDir())
	assert.Contains(t, def, "cascade reconcile --own-repo --action-pins internal/generate/action_pins.yaml \"${args[@]}\"")
	assert.NotContains(t, def, "--cli-install=", "the default render must stay byte-identical: no mode flag")
}
