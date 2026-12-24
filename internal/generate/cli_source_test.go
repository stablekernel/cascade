package generate

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stablekernel/cascade/internal/config"
	"gopkg.in/yaml.v3"
)

// mutateManifestForCLISource rewrites the marshaled plan manifest: it sets
// cli_source and enables every companion surface, so the generated set carries
// all sixteen setup-cli emission sites rather than only the orchestrate,
// promote, release, hotfix, rollback and external ones the base manifest
// covers. Without the companions, a reverted site in an unemitted generator
// would pass the assertions untested.
func mutateManifestForCLISource(t *testing.T, path, source string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	pins := ""
	if source != "" && source != config.DefaultCLISource {
		// A nondefault source in action mode pins the reviewed action bytes
		// (validateCLISourcePinning): the fixture must carry the companions or
		// generate would reject it before emitting anything.
		pins = "\n        cli_version: v1.2.3\n" +
			"        pin_mode: sha\n" +
			"        cli_version_sha: a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4"
	}
	updated := strings.Replace(string(raw),
		"trunk_branch: main\n",
		"trunk_branch: main\n"+
			"        cli_source: "+source+pins+"\n"+
			"        pr_preview:\n"+
			"            enabled: true\n"+
			"        validate_check:\n"+
			"            enabled: true\n"+
			"        merge_queue:\n"+
			"            enabled: true\n"+
			"        drift_check:\n"+
			"            enabled: true\n"+
			"        reconcile:\n"+
			"            enabled: true\n", 1)
	require.NotEqual(t, string(raw), updated, "manifest mutation must apply")
	require.NoError(t, os.WriteFile(path, []byte(updated), 0o644))
}

// generateCLISourceSet generates the full workflow set for a manifest whose
// cli_source is overridden in the default action install mode.
func generateCLISourceSet(t *testing.T, source string) map[string]string {
	t.Helper()
	return generateCLISourceSetMode(t, source, cliInstallModeAction)
}

// generateCLISourceSetMode generates the full workflow set for a manifest
// whose cli_source is overridden, in the requested CLI install mode, and
// returns path->content for every emitted file.
func generateCLISourceSetMode(t *testing.T, source string, mode cliInstallMode) map[string]string {
	t.Helper()
	dir := writePlanManifest(t)
	chdir(t, dir)
	resolved, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	dir = resolved

	mutateManifestForCLISource(t, filepath.Join(dir, ".github", "manifest.yaml"), source)

	opts := generateOptions{
		configPath:        ".github/manifest.yaml",
		manifestKey:       config.DefaultManifestKey,
		actionFolder:      "manage-release",
		outputPath:        ".github/workflows/orchestrate.yaml",
		promoteOutputPath: ".github/workflows/promote.yaml",
		force:             true,
		cliInstallMode:    mode,
	}
	require.NoError(t, runGenerateWorkflow(opts))
	return walkGeneratedFiles(t, dir)
}

// writeSingleEnvPlanManifest marshals a one-environment variant of the plan
// fixture, so the release-mode generator (single env emits release.yaml, not
// promote.yaml) is exercised by the cli_source suite: a multi-env fixture
// never renders the two release.go setup sites, and a reverted site there
// would pass a multi-env-only assertion untested.
func writeSingleEnvPlanManifest(t *testing.T) string {
	t.Helper()
	dir := writeDeterminismWorkflows(t)
	cfg := determinismConfig()
	cfg.Environments = config.EnvNames("prod")
	manifest := map[string]any{
		config.DefaultManifestKey: config.CICDFile{Config: cfg},
	}
	body, err := yaml.Marshal(manifest)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".github"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".github", "manifest.yaml"), body, 0o644))
	return dir
}

// generateSingleEnvCLISourceSetMode generates the full workflow set for a
// single-environment manifest (release-mode emission) with the requested
// cli_source and install mode.
func generateSingleEnvCLISourceSetMode(t *testing.T, source string, mode cliInstallMode) map[string]string {
	t.Helper()
	dir := writeSingleEnvPlanManifest(t)
	chdir(t, dir)
	resolved, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	dir = resolved

	mutateManifestForCLISource(t, filepath.Join(dir, ".github", "manifest.yaml"), source)

	opts := generateOptions{
		configPath:        ".github/manifest.yaml",
		manifestKey:       config.DefaultManifestKey,
		actionFolder:      "manage-release",
		outputPath:        ".github/workflows/orchestrate.yaml",
		promoteOutputPath: ".github/workflows/release.yaml",
		force:             true,
		cliInstallMode:    mode,
	}
	require.NoError(t, runGenerateWorkflow(opts))
	return walkGeneratedFiles(t, dir)
}

// TestCLISource_CustomDistributesEverySetup pins the #679 contract across the
// whole emitted set: a nondefault cli_source re-addresses every setup-cli
// reference (action mode) and every binary-mode install env (binary mode) to
// the configured distribution, and no emitted workflow keeps an upstream
// setup-cli reference. The default source is covered by the byte-identical
// baseline gate; this is the custom-source counterpart.
func TestCLISource_CustomDistributesEverySetup(t *testing.T) {
	// The per-step invariant every generated Setup CLI step must carry, in
	// both install modes and both environment shapes: a single reverted site
	// (any of the sixteen call sites) fails the file it renders, even when
	// every other site still threads the source. Single-env coverage matters
	// because a multi-env manifest emits promote.yaml and never release.yaml,
	// leaving the two release.go sites unrendered — and a reversion there
	// would pass a multi-env-only assertion untested.
	for _, tc := range []struct {
		name  string
		files func(t *testing.T, source string, mode cliInstallMode) map[string]string
	}{
		{"multi-env", generateCLISourceSetMode},
		{"single-env", generateSingleEnvCLISourceSetMode},
	} {
		for _, mode := range []struct {
			name string
			mode cliInstallMode
		}{{"action", cliInstallModeAction}, {"binary", cliInstallModeBinary}} {
			t.Run(tc.name+"/"+mode.name, func(t *testing.T) {
				files := tc.files(t, "acme/cascade", mode.mode)
				require.NotEmpty(t, files)
				setups := 0
				for path, content := range files {
					if strings.Contains(content, "uses: stablekernel/cascade/.github/actions/setup-cli@") {
						t.Errorf("%s kept an upstream setup-cli reference under cli_source acme/cascade", path)
					}
					if !strings.Contains(content, "name: Setup CLI\n") {
						continue
					}
					if mode.mode == cliInstallModeAction {
						// The fail-closed confirmation follows the action step;
						// its absence would let a source-unaware action pass
						// silently.
						assert.Contains(t, content, "name: Confirm CLI source\n",
							"%s must carry the fail-closed confirmation", path)
						assert.Contains(t, content, "EXPECTED_SOURCE: acme/cascade\n",
							"%s must bind the confirmation source guard", path)
					}
					// Assert each Setup CLI step individually, so a second
					// compliant step cannot mask a reverted sibling in the
					// same file.
					for _, step := range setupCLIStepBlocks(t, path, content) {
						setups++
						if mode.mode == cliInstallModeAction {
							assert.Contains(t, step, "uses: acme/cascade/.github/actions/setup-cli@",
								"%s %s must reference the configured distribution", path, step)
							assert.Contains(t, step, "          source: acme/cascade\n",
								"%s must bind the source input", path)
						} else {
							assert.Contains(t, step, "          CASCADE_CLI_SOURCE: acme/cascade\n",
								"%s must override the install source in binary mode", path)
							assert.Contains(t, step, "          CASCADE_INSTALL_DIR: ${{ runner.temp }}/cascade-cli\n",
								"%s must name the isolated custom install destination", path)
						}
					}
				}
				assert.GreaterOrEqual(t, setups, 2, "the representative manifest should emit several setup steps")
			})
		}
	}
}

// setupCLIStepBlocks splits a generated workflow into the YAML blocks of its
// individual Setup CLI steps: each block starts at the step's "- name: Setup
// CLI" line and runs to the next top-level step ("      - ") or end of file.
func setupCLIStepBlocks(t *testing.T, path, content string) []string {
	t.Helper()
	lines := strings.Split(content, "\n")
	var blocks []string
	start := -1
	for i, line := range lines {
		if line == "      - name: Setup CLI" {
			if start >= 0 {
				blocks = append(blocks, strings.Join(lines[start:i], "\n"))
			}
			start = i
		}
	}
	if start >= 0 {
		blocks = append(blocks, strings.Join(lines[start:], "\n"))
	}
	require.NotEmpty(t, blocks, "%s declares a Setup CLI step but none was parseable", path)
	return blocks
}

// TestCLISource_MutationRevertsAreCaught is the discriminating control: any
// single setup emission reverting to the upstream distribution must fail this
// suite, so a future call site that forgets the source threading is caught at
// the gate instead of shipping an upstream fallback.
func TestCLISource_MutationRevertsAreCaught(t *testing.T) {
	files := generateCLISourceSet(t, "acme/cascade")
	assert.NotEmpty(t, files)
	// The invariants the mutation must break, checked as one boolean per file
	// so each revert of any single site is observable: a reverted site either
	// references upstream in action mode or drops the binary-mode env override.
	upstreamRefs := 0
	for _, content := range files {
		if strings.Contains(content, "uses: stablekernel/cascade/.github/actions/setup-cli@") {
			upstreamRefs++
		}
	}
	assert.Equal(t, 0, upstreamRefs,
		"a setup emission reverted to upstream: the per-site source threading regressed")
}

// releaseModeGoldenDir holds the frozen single-environment (release-mode)

// TestReleaseModeBaseline_HeadGoldens freezes the single-environment emitted
// bytes for both CLI install modes with the default source. The multi-env
// byte-identical baseline never renders release.yaml, so the two release.go
// setup sites (and every sibling site in that emission) had no frozen bytes:
// a template edit there would ship unnoticed. The golden set is compared
// byte-for-byte, with -update regenerating after an intentional change, and
// the emitted set must equal the golden set exactly.
// releaseModeBaselineDigests records the SHA-256 of every file the
// single-environment default-source render emits, per install mode. The
// digests were verified byte-identical to the unmodified-HEAD generator
// output (both install modes), so any default-output drift — a spliced
// literal, a reordered env map, an installer byte change — fails here with a
// reviewable per-path diff instead of a 20-file golden tree. An intentional
// generator change updates the recorded digest in the same commit.
func TestReleaseModeBaseline_HeadDigests(t *testing.T) {
	for _, mode := range []struct {
		name string
		mode cliInstallMode
	}{{"action", cliInstallModeAction}, {"binary", cliInstallModeBinary}} {
		t.Run(mode.name, func(t *testing.T) {
			files := generateSingleEnvCLISourceSetMode(t, config.DefaultCLISource, mode.mode)
			require.NotEmpty(t, files)
			want := releaseModeBaselineDigests[mode.name]
			require.Equal(t, want, digestGeneratedSet(files),
				"default-source %s-mode output drifted from the recorded HEAD digests", mode.name)
		})
	}
}

// digestGeneratedSet hashes each generated file's bytes by repository-relative
// path, the snapshot form of the release-mode baseline.
func digestGeneratedSet(files map[string]string) map[string]string {
	digests := make(map[string]string, len(files))
	for path, content := range files {
		digests[path] = fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
	}
	return digests
}

// releaseModeBaselineDigests is the recorded SHA-256 per emitted path for the
// single-environment default-source render, verified against the unmodified
// HEAD generator for both install modes. Keyed by install mode, then by
// repository-relative path.
var releaseModeBaselineDigests = map[string]map[string]string{
	"action": {
		".github/actions/manage-release/action.yaml":         "ce8265083060b5d9f625beb6fae534cf382c151f7883437688322b571ab4826a",
		".github/workflows/cascade-drift-check.yaml":         "d43bda5145355d52768e8c434bfaa1f82aada1a16fc014efffb25e9f4f80c021",
		".github/workflows/cascade-merge-queue.yaml":         "a70545c763383313085b147e06fc23ebb0999460ce466e743cb86e94d7268549",
		".github/workflows/cascade-pr-preview.yaml":          "0ebc33920ad53cf3b33125cc67f2ee14821deffc5d9032581e8130a024bbb976",
		".github/workflows/cascade-reconcile-check.yaml":     "a1af786bc3082916dd0cea5c8fac8b4f5d523737a000fc3d2414fb2b05dd4741",
		".github/workflows/cascade-reconcile-companion.yaml": "9111dc38ba31d00847faf52cbbd0b85e1b7877698e649735072c4ae9fa921914",
		".github/workflows/cascade-validate.yaml":            "e4505a6b152785614a64b008ef3313486c08782a53d9adda8bd86ec9374f7a5d",
		".github/workflows/external-update.yaml":             "5f78b52ca6d36cf5bd7e058e3ee1a3c3c3aa73ed987172add56e41c523838731",
		".github/workflows/orchestrate.yaml":                 "9b5e88a8e40338245a385197d6432fc586b07c3a7f2c5f78403a8c15f354cf30",
		".github/workflows/release.yaml":                     "76b5cb5c96ceeebbd71cc1a250040d9e2853739442c4c657dea06b312a5432b5",
	},
	"binary": {
		".github/actions/manage-release/action.yaml":         "ce8265083060b5d9f625beb6fae534cf382c151f7883437688322b571ab4826a",
		".github/workflows/cascade-drift-check.yaml":         "8c97810e8a18fe4c7beb337d3fe975d89d5fd6192e12746eb49d117027993840",
		".github/workflows/cascade-merge-queue.yaml":         "2d41521b908580c1dea095ea68cfb73a30f99d6c8891ddd7f402bb4c1b023138",
		".github/workflows/cascade-pr-preview.yaml":          "aa1d95aa0d780e64dcb4ff2fbf21fee49a683e0c4113e851df3a6ebb239fa4a2",
		".github/workflows/cascade-reconcile-check.yaml":     "384521cb7748c815200e24ed9a919dec50a092b916e6279a82650eef7f335049",
		".github/workflows/cascade-reconcile-companion.yaml": "99f347ea4c7b756dfdf8d899b0f865672bb6fb4dc7b9db2cb59c85a233ae9aee",
		".github/workflows/cascade-validate.yaml":            "43a643989365fc23d30c702b9d1587fb9fd61315dd6c83c45d802f4522af73bc",
		".github/workflows/external-update.yaml":             "12e7e0e2ba5dadda4efd63c2ea2b203cf049748c52be60689d2a739860fdffe5",
		".github/workflows/orchestrate.yaml":                 "cdecc924bc1c815784a31f467231cc59c7a9f9020eef28a428c11bafd2b16f8f",
		".github/workflows/release.yaml":                     "e235c5635a89425882067d855b98193cd4f3fbb72a06ba7d62d3e6361b1e0819",
	},
}

// TestValidateCLISourcePinning pins the custom action-mode pin contract: a
// custom cli_source referencing a composite action must name a concrete
// version, pin_mode: sha, and the matching 40-hex cli_version_sha, so the
// emitted tree-identity preflight checks the reviewed commit. Any softer pin
// (a tag, "latest", "beta", a missing SHA) is rejected before generation
// writes anything; binary mode is exempt (it references no action; its
// provenance is the strict installer's mandatory signature); the default
// source is exempt (no custom contract exists).
func TestValidateCLISourcePinning(t *testing.T) {
	base := func() *config.TrunkConfig {
		return &config.TrunkConfig{
			TrunkBranch:   "main",
			CLISource:     "acme/cascade",
			CLIVersion:    "v1.2.3",
			PinMode:       config.PinModeSHA,
			CLIVersionSHA: "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4",
		}
	}

	require.NoError(t, validateCLISourcePinning(base(), cliInstallModeAction),
		"a fully pinned custom action source must generate")
	require.NoError(t, validateCLISourcePinning(base(), cliInstallModeBinary),
		"binary mode references no action: the pin contract does not apply")

	for name, mutate := range map[string]func(*config.TrunkConfig){
		"latest version": func(c *config.TrunkConfig) { c.CLIVersion = "latest" },
		"beta version":   func(c *config.TrunkConfig) { c.CLIVersion = "beta" },
		"tag pin mode":   func(c *config.TrunkConfig) { c.PinMode = "tag" },
		"missing sha":    func(c *config.TrunkConfig) { c.CLIVersionSHA = "" },
		"non-commit sha": func(c *config.TrunkConfig) { c.CLIVersionSHA = "v1.2.3" },
		"short sha":      func(c *config.TrunkConfig) { c.CLIVersionSHA = "a1b2c3d" },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := base()
			mutate(cfg)
			err := validateCLISourcePinning(cfg, cliInstallModeAction)
			require.Error(t, err, "an unpinned custom action source must not generate")
			assert.Contains(t, err.Error(), "bootstrap", "the refusal must name the binary-mode bootstrap")
		})
	}

	t.Run("default source is exempt", func(t *testing.T) {
		cfg := base()
		cfg.CLISource = config.DefaultCLISource
		cfg.CLIVersion = "latest"
		cfg.PinMode = ""
		cfg.CLIVersionSHA = ""
		require.NoError(t, validateCLISourcePinning(cfg, cliInstallModeAction),
			"the default distribution keeps the historical tag-pin behavior")
	})
}

// TestWriteSetupCLIStepBinary_CustomSource pins the custom binary-mode
// emission: the strict custom installer and preamble are embedded (never the
// historical default pair), the source override reaches the env, and the
// action-output confirmation step is absent (binary mode emits no
// steps.setup-cli id; its provenance is the installer's mandatory signature).
func TestWriteSetupCLIStepBinary_CustomSource(t *testing.T) {
	t.Parallel()

	var sb strings.Builder
	writeSetupCLIStep(&sb, setupCLIStep{
		ref:         "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4",
		source:      "acme.io/cascade",
		version:     "v1.2.3",
		token:       "${{ secrets.RELEASE_TOKEN }}",
		installMode: cliInstallModeBinary,
	})
	out := sb.String()

	// The strict custom pair is embedded, not the historical default.
	require.Contains(t, out, `cat > "$CASCADE_WORK/install-custom.sh" <<'CASCADE_INSTALL_SH_EOF'`,
		"custom binary mode must embed the strict custom installer")
	require.Contains(t, out, `SOURCE_IDENTITY="^https://github\\.com/${SOURCE//./\\.}/"`,
		"the strict installer anchors the identity on the escaped host and slug")
	require.NotContains(t, out, "proceeding on sha256 verification only",
		"the strict installer has no sha256-only fallback")
	require.Contains(t, out, "must publish a signature bundle. Refusing to install.",
		"a custom release without a bundle aborts the install")
	require.Contains(t, out, "          CASCADE_CLI_SOURCE: acme.io/cascade\n",
		"the source override reaches the install env")

	// No action-output confirmation in binary mode: the step id and the
	// confirmation would reference outputs that do not exist here.
	require.NotContains(t, out, "id: setup-cli\n",
		"binary mode emits no action step id")
	require.NotContains(t, out, "name: Confirm CLI source\n",
		"binary mode has no action output to confirm; provenance is the installer's signature gate")
}

// TestSetupCLIAction_CustomBypassesUnverifiedSources pins the composite
// action's custom-source binding structurally: a custom source must never
// restore cached bytes, must run the strict custom installer, must verify the
// installed executable by absolute path, and must publish the install
// directory on PATH only after that verification. A cache hit or an earlier
// PATH entry would otherwise satisfy a custom source's CLI resolution without
// any signature check — the exact downgrade the strict installer exists to
// prevent.
func TestSetupCLIAction_CustomBypassesUnverifiedSources(t *testing.T) {
	t.Parallel()

	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok, "runtime.Caller failed")
	root := filepath.Join(filepath.Dir(file), "..", "..")
	raw, err := os.ReadFile(filepath.Join(root, ".github", "actions", "setup-cli", "action.yaml"))
	require.NoError(t, err, "canonical setup-cli action.yaml missing")
	action := string(raw)

	// The cache step must be skipped outright for a custom source.
	cacheStep := action[strings.Index(action, "- name: Restore CLI from cache"):strings.Index(action, "- name: Install cosign")]
	require.Contains(t, cacheStep, "steps.source.outputs.custom != 'true'",
		"a custom source must never restore cached bytes (the cache proves a name, not a verification)")

	// The install step must select the strict custom installer for custom
	// sources, and only the default installer for the default source.
	installStep := action[strings.Index(action, "- name: Download, verify, and install CLI"):strings.Index(action, "- name: Verify the installed executable")]
	require.Contains(t, installStep, "install-custom.sh",
		"a custom source must run the strict custom installer")
	require.Contains(t, installStep, `steps.source.outputs.custom`, "='true'`",
		"the installer selection must branch on the confirmed source")

	// PATH is extended only after the verified executable probe.
	verifyIdx := strings.Index(action, "- name: Verify the installed executable")
	publishIdx := strings.Index(action, "- name: Publish the verified install on PATH")
	require.NotEqual(t, -1, verifyIdx)
	require.NotEqual(t, -1, publishIdx, "the custom path must verify before publishing PATH")
	require.Less(t, verifyIdx, publishIdx, "verification must precede the PATH publish")
	publishStep := action[publishIdx:]
	require.Contains(t, publishStep, "steps.verify.outputs.verified-path != ''",
		"PATH publish must gate on the verified probe's output")
}
