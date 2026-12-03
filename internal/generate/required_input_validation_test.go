package generate

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stablekernel/cascade/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeCallbackStubRequiredInputs writes a reusable callback workflow whose
// workflow_call inputs are declared with the caller-chosen required flag
// (required: true entries carry no default, so ParseWorkflowRequiredInputs
// counts them) into .github/workflows/<filename> under a fresh temp repo
// layout, returning the base directory the generators read the callee from.
// The input order is sorted for a deterministic stub.
func writeCallbackStubRequiredInputs(t *testing.T, filename, displayName string, required map[string]bool) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755))
	names := make([]string, 0, len(required))
	for name := range required {
		names = append(names, name)
	}
	sort.Strings(names)
	var inputs strings.Builder
	for _, name := range names {
		if required[name] {
			fmt.Fprintf(&inputs, "      %s:\n        required: true\n        type: string\n", name)
		} else {
			fmt.Fprintf(&inputs, "      %s:\n        required: false\n        type: string\n", name)
		}
	}
	stub := fmt.Sprintf(`name: %s
on:
  workflow_call:
    inputs:
%s
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - run: 'true'
`, displayName, inputs.String())
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".github", "workflows", filename), []byte(stub), 0o644))
	return dir
}

// writeBuildStubRequiredInputs writes a build callback stub whose workflow_call
// inputs are declared with the caller-chosen required flag.
func writeBuildStubRequiredInputs(t *testing.T, required map[string]bool) string {
	t.Helper()
	return writeCallbackStubRequiredInputs(t, "build.yaml", "Build", required)
}

// requiredInputManifestConfig returns a builds-only manifest with one build
// whose callback workflow is the on-disk stub and whose manifest inputs are
// the given map.
func requiredInputManifestConfig(inputs map[string]interface{}) *config.TrunkConfig {
	return &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev", "test", "prod"),
		Builds: []config.BuildConfig{
			{Name: "app", Workflow: ".github/workflows/build.yaml", Inputs: inputs},
		},
	}
}

// TestGenerator_ValidateRequiredInputs_CountsManifestInputs guards the
// providability rules for required callback inputs: a required input the
// manifest passes under the build's inputs: counts as providable (the
// generator threads it through the callback's with: block), a required input
// that is neither standard nor manifest-passed still fails with the same
// message, and a required input colliding with a standard name behaves as
// before (the standard wiring satisfies it and is not duplicated).
func TestGenerator_ValidateRequiredInputs_CountsManifestInputs(t *testing.T) {
	t.Run("required_operator_input_passed_by_manifest_passes", func(t *testing.T) {
		// The callback requires both the standard environment and an operator
		// input the manifest passes; generation must succeed and thread it.
		dir := writeBuildStubRequiredInputs(t, map[string]bool{
			"environment":     true,
			"release_channel": true,
		})
		cfg := requiredInputManifestConfig(map[string]interface{}{
			"release_channel": "canary",
		})

		content, err := NewGenerator(cfg, dir).Generate()
		require.NoError(t, err,
			"a required input the manifest passes under the build's inputs: is providable and must not fail generation")

		buildJob := extractJobSection(t, content, "build-app:")
		require.NotEmpty(t, buildJob, "build job section should be present")
		assert.Contains(t, buildJob, "      release_channel: 'canary'",
			"the manifest-passed input must actually be threaded to the callback")
	})

	t.Run("required_input_neither_passed_nor_standard_fails_with_same_message", func(t *testing.T) {
		dir := writeBuildStubRequiredInputs(t, map[string]bool{
			"environment": true,
			"flavor":      true,
		})
		// The manifest passes an unrelated input; flavor is neither standard
		// nor manifest-passed, so validation must fail exactly as before.
		cfg := requiredInputManifestConfig(map[string]interface{}{
			"release_channel": "canary",
		})

		_, err := NewGenerator(cfg, dir).Generate()
		require.Error(t, err)
		assert.Equal(t,
			"required input validation failed:\n  - Build (app) requires input 'flavor' but it cannot be provided (not a standard input and no dependency outputs it)",
			err.Error(),
			"a required input that is neither standard nor manifest-passed must fail with the unchanged message")
	})

	t.Run("required_input_colliding_with_standard_name_behaves_as_before", func(t *testing.T) {
		// sha is a standard input the generator always wires when the callee
		// declares it, so a required sha passes with or without a manifest
		// input of the same name, and the manifest value must not duplicate or
		// override the standard wiring.
		dir := writeBuildStubRequiredInputs(t, map[string]bool{
			"environment": true,
			"sha":         true,
		})
		cfg := requiredInputManifestConfig(map[string]interface{}{
			"sha": "operators-own-sha",
		})

		content, err := NewGenerator(cfg, dir).Generate()
		require.NoError(t, err,
			"a required input colliding with a standard name is satisfied by the standard wiring, as before")

		buildJob := extractJobSection(t, content, "build-app:")
		require.NotEmpty(t, buildJob, "build job section should be present")
		assert.Contains(t, buildJob, "      sha: ${{ needs.setup.outputs.head_sha }}",
			"the standard sha wiring must satisfy the required input")
		assert.NotContains(t, buildJob, "operators-own-sha",
			"a manifest input sharing a standard input's name must not duplicate it")
		assert.Equal(t, 1, strings.Count(buildJob, "      sha:"),
			"the sha input must appear exactly once in the with: block")
	})
}

// TestGenerator_ValidateRequiredInputs_RejectsMatrixKeyedManifestInputs guards
// the matrix-less half of the conditional matrix-keyed exclusion in the
// manifest-input counting: a build that declares no matrix has no matrix
// context at run time, and the hotfix lane leaves such a value out of its
// with: block, so a required input whose manifest value references the matrix
// context still fails generation with the unchanged message, while a plain
// literal that merely contains the text "matrix" counts as providable exactly
// like any other manifest-passed input. (The with-matrix half, where both
// surfaces fan out and the value counts, is pinned by
// TestGenerator_ValidateRequiredInputs_MatrixKeyedManifestInputCountsWithMatrix.)
func TestGenerator_ValidateRequiredInputs_RejectsMatrixKeyedManifestInputs(t *testing.T) {
	t.Run("required_matrix_keyed_manifest_input_fails_with_same_message", func(t *testing.T) {
		// The manifest passes the required image keyed on the matrix context;
		// validation must reject it exactly as main does, with the unchanged
		// message, rather than counting the matrix-keyed value as providable.
		dir := writeBuildStubRequiredInputs(t, map[string]bool{
			"environment": true,
			"image":       true,
		})
		cfg := requiredInputManifestConfig(map[string]interface{}{
			"image": "img-${{ matrix.os }}",
		})

		_, err := NewGenerator(cfg, dir).Generate()
		require.Error(t, err,
			"a required input satisfied only by a matrix-keyed manifest value must fail generation, as on main")
		assert.Equal(t,
			"required input validation failed:\n  - Build (app) requires input 'image' but it cannot be provided (not a standard input and no dependency outputs it)",
			err.Error(),
			"the matrix-keyed exclusion must fail with the unchanged message")
	})

	t.Run("required_input_from_literal_containing_matrix_text_passes", func(t *testing.T) {
		// The manifest passes a plain literal that merely contains the text
		// "matrix"; it references no matrix context, so it counts as providable
		// and threads like any other manifest-passed input.
		dir := writeBuildStubRequiredInputs(t, map[string]bool{
			"environment": true,
			"image":       true,
		})
		cfg := requiredInputManifestConfig(map[string]interface{}{
			"image": "ci/matrix.yaml",
		})

		content, err := NewGenerator(cfg, dir).Generate()
		require.NoError(t, err,
			"a manifest-passed literal that merely contains the text 'matrix' must not be mistaken for a matrix-keyed value")

		buildJob := extractJobSection(t, content, "build-app:")
		require.NotEmpty(t, buildJob, "build job section should be present")
		assert.Contains(t, buildJob, "      image: 'ci/matrix.yaml'",
			"the literal manifest-passed input must actually be threaded to the callback")
	})
}

// TestGenerator_ValidateRequiredInputs_RejectsNonContextNeedsManifestInputs
// guards the needs exclusion in the manifest-input counting: a required input
// whose manifest value references `needs.<job>.*` other than `needs.context.*`
// still fails generation with the unchanged message, mirroring the hotfix
// lane's drop of the same references (the hotfix build job's only need is
// `context`, so its with: block never carries the input and the dispatch
// would fail at run time for the missing required input), while a
// `needs.context.*` value and a plain literal that merely contains the text
// count as providable exactly like any other manifest-passed input.
func TestGenerator_ValidateRequiredInputs_RejectsNonContextNeedsManifestInputs(t *testing.T) {
	t.Run("required_non_context_needs_manifest_input_fails_with_same_message", func(t *testing.T) {
		// The manifest passes the required upstream input as a needs.setup
		// reference; validation must reject it with the unchanged message,
		// because the hotfix build job (needs: context only) leaves the
		// reference out of its with: block.
		dir := writeBuildStubRequiredInputs(t, map[string]bool{
			"environment": true,
			"upstream":    true,
		})
		cfg := requiredInputManifestConfig(map[string]interface{}{
			"upstream": "${{ needs.setup.outputs.head_sha }}",
		})

		_, err := NewGenerator(cfg, dir).Generate()
		require.Error(t, err,
			"a required input satisfied only by a non-context needs manifest value must fail generation")
		assert.Equal(t,
			"required input validation failed:\n  - Build (app) requires input 'upstream' but it cannot be provided (not a standard input and no dependency outputs it)",
			err.Error(),
			"the needs exclusion must fail with the unchanged message")
	})

	t.Run("required_needs_context_manifest_input_counts", func(t *testing.T) {
		// `needs.context.*` threads in the hotfix build job (context is its
		// only need), so it counts as providable and threads like any other
		// manifest-passed input.
		dir := writeBuildStubRequiredInputs(t, map[string]bool{
			"environment": true,
			"fix":         true,
		})
		cfg := requiredInputManifestConfig(map[string]interface{}{
			"fix": "${{ needs.context.outputs.fix_sha }}",
		})

		content, err := NewGenerator(cfg, dir).Generate()
		require.NoError(t, err,
			"a required input passed as a needs.context manifest value is providable and must not fail generation")

		buildJob := extractJobSection(t, content, "build-app:")
		require.NotEmpty(t, buildJob, "build job section should be present")
		assert.Contains(t, buildJob, "      fix: '${{ needs.context.outputs.fix_sha }}'",
			"the needs.context manifest-passed input must actually be threaded to the callback")
	})

	t.Run("required_input_from_literal_containing_needs_text_passes", func(t *testing.T) {
		// The manifest passes a plain literal that merely contains the text
		// "needs.setup"; it references no needs context, so it counts as
		// providable and threads like any other manifest-passed input.
		dir := writeBuildStubRequiredInputs(t, map[string]bool{
			"environment": true,
			"upstream":    true,
		})
		cfg := requiredInputManifestConfig(map[string]interface{}{
			"upstream": "needs.setup",
		})

		content, err := NewGenerator(cfg, dir).Generate()
		require.NoError(t, err,
			"a manifest-passed literal that merely contains the text 'needs.setup' must not be mistaken for a needs reference")

		buildJob := extractJobSection(t, content, "build-app:")
		require.NotEmpty(t, buildJob, "build job section should be present")
		assert.Contains(t, buildJob, "      upstream: 'needs.setup'",
			"the literal manifest-passed input must actually be threaded to the callback")
	})
}

// TestHotfixGenerator_RequiredManifestBuildInputGenerates guards the hotfix
// lane for the same manifest: a build callback that requires an operator input
// the manifest passes must generate (the hotfix build job has no required-input
// validator, and it threads the manifest input through the shared
// renderOperatorInputs rules).
func TestHotfixGenerator_RequiredManifestBuildInputGenerates(t *testing.T) {
	dir := writeBuildStubRequiredInputs(t, map[string]bool{
		"environment":     true,
		"sha":             false,
		"release_channel": true,
	})
	cfg := requiredInputManifestConfig(map[string]interface{}{
		"release_channel": "canary",
	})

	content, err := NewHotfixGenerator(cfg, dir).Generate()
	require.NoError(t, err,
		"the hotfix lane must generate for the same manifest the orchestrate generator accepts")

	buildJob := extractJobSection(t, content, "build-app:")
	require.NotEmpty(t, buildJob, "hotfix build job section should be present")
	assert.Contains(t, buildJob, "      release_channel: 'canary'",
		"the hotfix build job must thread the manifest-passed input to the callback")
}

// writeDeployStubRequiredInputs writes a deploy callback stub whose
// workflow_call inputs carry the caller-chosen required flags, the deploy
// counterpart of writeBuildStubRequiredInputs.
func writeDeployStubRequiredInputs(t *testing.T, required map[string]bool) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755))
	names := make([]string, 0, len(required))
	for name := range required {
		names = append(names, name)
	}
	sort.Strings(names)
	var inputs strings.Builder
	for _, name := range names {
		if required[name] {
			fmt.Fprintf(&inputs, "      %s:\n        required: true\n        type: string\n", name)
		} else {
			fmt.Fprintf(&inputs, "      %s:\n        required: false\n        type: string\n", name)
		}
	}
	stub := fmt.Sprintf(`name: Deploy
on:
  workflow_call:
    inputs:
%s
jobs:
  deploy:
    runs-on: ubuntu-latest
    steps:
      - run: 'true'
`, inputs.String())
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".github", "workflows", "deploy.yaml"), []byte(stub), 0o644))
	return dir
}

// TestGenerator_ValidateRequiredInputs_CountsMatrixDimensions guards the
// dimension half of the validation/emission agreement (#684): a callback that
// marks a declared matrix dimension required: true must pass generation,
// because writeWithInputs threads that dimension as ${{ matrix.<key> }} -- and
// since the hotfix build job fans out on the same matrix (#683), the same
// manifest's hotfix build job threads it too, so admitting the manifest can
// no longer break the hotfix dispatch. A required input naming a dimension the
// build does not declare still fails with the unchanged message.
func TestGenerator_ValidateRequiredInputs_CountsMatrixDimensions(t *testing.T) {
	t.Run("required_declared_dimension_passes_and_threads", func(t *testing.T) {
		dir := writeBuildStubRequiredInputs(t, map[string]bool{
			"environment": true,
			"os":          true,
		})
		cfg := requiredInputManifestConfig(nil)
		cfg.Builds[0].Matrix = &config.MatrixConfig{
			Dimensions: map[string][]string{"os": {"linux", "darwin"}},
		}

		content, err := NewGenerator(cfg, dir).Generate()
		require.NoError(t, err,
			"a required input naming a declared matrix dimension is satisfied by the dimension threading and must not fail generation")

		buildJob := extractJobSection(t, content, "build-app:")
		require.NotEmpty(t, buildJob, "build job section should be present")
		assert.Contains(t, buildJob, "      os: ${{ matrix.os }}",
			"the dimension must actually be threaded to the callback")

		// The hotfix lane must generate for the same manifest and thread the
		// dimension too (#683): counting the dimension as providable is safe
		// only because both surfaces carry it.
		hotfix, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err,
			"the hotfix lane must generate for the same manifest the orchestrate generator accepts")
		hotfixJob := extractJobSection(t, hotfix, "build-app:")
		require.NotEmpty(t, hotfixJob, "hotfix build job section should be present")
		assert.Contains(t, hotfixJob, "      os: ${{ matrix.os }}",
			"the hotfix build job must thread the dimension per leg")
	})

	t.Run("required_dimension_undeclared_in_matrix_fails_with_same_message", func(t *testing.T) {
		// The callback requires arch, but the build's matrix declares only os;
		// nothing threads arch, so validation must fail exactly as before.
		dir := writeBuildStubRequiredInputs(t, map[string]bool{
			"environment": true,
			"arch":        true,
		})
		cfg := requiredInputManifestConfig(nil)
		cfg.Builds[0].Matrix = &config.MatrixConfig{
			Dimensions: map[string][]string{"os": {"linux", "darwin"}},
		}

		_, err := NewGenerator(cfg, dir).Generate()
		require.Error(t, err,
			"a required input naming no declared dimension, standard input, or manifest input must still fail")
		assert.Equal(t,
			"required input validation failed:\n  - Build (app) requires input 'arch' but it cannot be provided (not a standard input and no dependency outputs it)",
			err.Error(),
			"the dimension counting must not widen validation beyond declared dimensions")
	})
}

// TestGenerator_ValidateRequiredInputs_CountsDryRunPassthrough guards the
// dry_run half of the validation/emission agreement (#684): a deploy callback
// that declares dry_run as required must pass generation, because
// standardWithInputLines threads the dry_run passthrough for every declaring
// callee (#706) -- and dry_run is a reserved dispatch-input name, so no
// manifest wiring can satisfy it any other way. The supports_dry_run opt-in
// no longer plays a role in the passthrough (it decides only whether a dry
// run skips the callback), so a required dry_run is satisfied with or without
// the opt-in, and the emitted with: block carries it either way.
func TestGenerator_ValidateRequiredInputs_CountsDryRunPassthrough(t *testing.T) {
	declaringDeployCfg := func(supportsDryRun bool) *config.TrunkConfig {
		return &config.TrunkConfig{
			TrunkBranch:  "main",
			Environments: config.EnvNames("dev", "prod"),
			Deploys: []config.DeployConfig{
				{
					Name:           "app",
					Workflow:       ".github/workflows/deploy.yaml",
					Triggers:       []string{"src/**"},
					SupportsDryRun: supportsDryRun,
				},
			},
		}
	}

	t.Run("required_dry_run_with_opt_in_passes_and_threads", func(t *testing.T) {
		dir := writeDeployStubRequiredInputs(t, map[string]bool{
			"environment": true,
			"dry_run":     true,
		})

		content, err := NewGenerator(declaringDeployCfg(true), dir).Generate()
		require.NoError(t, err,
			"a required dry_run on a declaring callback is satisfied by the passthrough and must not fail generation")

		deployJob := extractJobSection(t, content, "deploy-app:")
		require.NotEmpty(t, deployJob, "deploy job section should be present")
		assert.Contains(t, deployJob, "      dry_run: ${{ github.event.inputs.dry_run == 'true' }}",
			"the dry_run passthrough must actually be threaded to the callback")
	})

	t.Run("required_dry_run_without_opt_in_passes_and_threads", func(t *testing.T) {
		// The callback requires dry_run but the deploy has not opted into
		// dry-run emulation. The passthrough is emitted for a declaring
		// callee (#706), so the required input is satisfied exactly as with
		// the opt-in; the only difference the opt-in makes is whether a dry
		// run skips the job entirely.
		dir := writeDeployStubRequiredInputs(t, map[string]bool{
			"environment": true,
			"dry_run":     true,
		})

		content, err := NewGenerator(declaringDeployCfg(false), dir).Generate()
		require.NoError(t, err,
			"a required dry_run on a declaring callback is satisfied by the passthrough with or without the opt-in")

		deployJob := extractJobSection(t, content, "deploy-app:")
		require.NotEmpty(t, deployJob, "deploy job section should be present")
		assert.Contains(t, deployJob, "      dry_run: ${{ github.event.inputs.dry_run == 'true' }}",
			"the dry_run passthrough must be threaded without the opt-in too")
	})
}

// TestGenerator_ValidateRequiredInputs_ZeroEnvironmentsRejectsRequiredEnvironment
// guards the false-acceptance half of the validation/emission agreement
// (#684): with zero environments (a release-only manifest) the emitted call
// carries no environment line, so a callback that declares environment as
// required would fail the reusable-workflow dispatch on real GitHub -- today
// generation accepts it. Validation must reject it with the unchanged message
// instead. A callback that does not require environment still generates: the
// absent line is then the callee's own default to fall back on.
func TestGenerator_ValidateRequiredInputs_ZeroEnvironmentsRejectsRequiredEnvironment(t *testing.T) {
	zeroEnvBuildsOnly := func() *config.TrunkConfig {
		return &config.TrunkConfig{
			TrunkBranch: "main",
			Builds: []config.BuildConfig{
				{Name: "app", Workflow: ".github/workflows/build.yaml"},
			},
		}
	}

	t.Run("required_environment_fails_with_same_message", func(t *testing.T) {
		dir := writeBuildStubRequiredInputs(t, map[string]bool{
			"environment": true,
		})

		_, err := NewGenerator(zeroEnvBuildsOnly(), dir).Generate()
		require.Error(t, err,
			"a builds-only zero-environment manifest whose callback requires environment must fail generation: the emitted call carries no environment line")
		assert.Equal(t,
			"required input validation failed:\n  - Build (app) requires input 'environment' but it cannot be provided (not a standard input and no dependency outputs it)",
			err.Error(),
			"the zero-environment rejection must use the unchanged message")
	})

	t.Run("unrequired_environment_still_generates", func(t *testing.T) {
		dir := writeBuildStubRequiredInputs(t, map[string]bool{
			"environment": false,
		})

		content, err := NewGenerator(zeroEnvBuildsOnly(), dir).Generate()
		require.NoError(t, err,
			"a callback that does not require environment still generates with zero environments; the callee's default applies")

		buildJob := extractJobSection(t, content, "build-app:")
		require.NotEmpty(t, buildJob, "build job section should be present")
		assert.NotContains(t, buildJob, "environment:",
			"no environment line is emitted with zero environments, matching the counting")
	})
}

// TestGenerator_EnvironmentInput_FollowsDeclaredInputs guards the environment
// half of orchestrate's declared-inputs rule (#706): standardWithInputLines
// threads the environment contract input only when the callee declares it -
// the same rule sha and the dry_run passthrough follow - so a local callback
// that does not declare environment no longer receives an input GitHub rejects
// at parse. A cross-repo callee is assumed to declare it under the standard
// contract, so it receives the input too. Orchestrate has no unreadable-callee
// fallback: discovery refuses to generate when a local callback cannot be
// read, which the last subtest pins, so there is no silent no-with: path the
// other generators have.
func TestGenerator_EnvironmentInput_FollowsDeclaredInputs(t *testing.T) {
	deployCfg := func(workflow string) *config.TrunkConfig {
		return &config.TrunkConfig{
			TrunkBranch:  "main",
			Environments: config.EnvNames("dev", "prod"),
			Deploys: []config.DeployConfig{
				{Name: "app", Workflow: workflow, Triggers: []string{"src/**"}},
			},
		}
	}

	t.Run("undeclared environment is not passed", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "sha")
		content, err := NewGenerator(deployCfg(".github/workflows/deploy.yaml"), dir).Generate()
		require.NoError(t, err)

		deploySection := extractJobSection(t, content, "deploy-app:")
		require.NotEmpty(t, deploySection, "deploy-app section should be present")
		assert.NotContains(t, deploySection, "environment:",
			"orchestrate must not pass the environment input a callee does not declare")
	})

	t.Run("declared environment is passed", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment", "sha")
		content, err := NewGenerator(deployCfg(".github/workflows/deploy.yaml"), dir).Generate()
		require.NoError(t, err)

		deploySection := extractJobSection(t, content, "deploy-app:")
		require.NotEmpty(t, deploySection, "deploy-app section should be present")
		assert.Contains(t, deploySection, "environment: ${{ github.event.inputs.environment || 'dev' }}",
			"a declaring callee still receives the environment contract input")
	})

	t.Run("cross-repo callee falls back to the standard contract", func(t *testing.T) {
		content, err := NewGenerator(deployCfg("org/satellite/.github/workflows/deploy.yaml@v1"), "").Generate()
		require.NoError(t, err)

		deploySection := extractJobSection(t, content, "deploy-app:")
		require.NotEmpty(t, deploySection, "deploy-app section should be present")
		assert.Contains(t, deploySection, "environment: ${{ github.event.inputs.environment || 'dev' }}",
			"a cross-repo callee is assumed to declare environment under the standard contract")
	})

	t.Run("unreadable local callee fails generation", func(t *testing.T) {
		// Orchestrate's discovery reads every local callback up front and
		// refuses to generate when one cannot be read, so an unreadable
		// callee has no silent no-with: fallback here; the emission-side
		// gating never sees it.
		_, err := NewGenerator(deployCfg(".github/workflows/deploy.yaml"), t.TempDir()).Generate()
		require.Error(t, err,
			"orchestrate must refuse to generate when a local callback cannot be read")
		assert.Contains(t, err.Error(), "reading workflow",
			"the refusal must name the workflow it could not read")
	})
}

// TestGenerator_ValidateRequiredInputs_MatrixKeyedManifestInputCountsWithMatrix
// guards the conditional matrix-keyed exclusion (#684): a manifest input whose
// value references the matrix context counts as providable when the build
// declares a matrix, because both surfaces fan out on that matrix and thread
// the value per leg (the hotfix lane since #683); without a declared matrix
// the hotfix lane leaves the value out (there is no matrix context to resolve
// it), so it stays excluded exactly as before.
func TestGenerator_ValidateRequiredInputs_MatrixKeyedManifestInputCountsWithMatrix(t *testing.T) {
	t.Run("matrix_keyed_value_counts_when_build_declares_matrix", func(t *testing.T) {
		dir := writeBuildStubRequiredInputs(t, map[string]bool{
			"environment": true,
			"image":       true,
		})
		cfg := requiredInputManifestConfig(map[string]interface{}{
			"image": "img-${{ matrix.os }}",
		})
		cfg.Builds[0].Matrix = &config.MatrixConfig{
			Dimensions: map[string][]string{"os": {"linux", "darwin"}},
		}

		content, err := NewGenerator(cfg, dir).Generate()
		require.NoError(t, err,
			"a required input satisfied by a matrix-keyed manifest value counts when the build declares the matrix both surfaces fan out on")

		buildJob := extractJobSection(t, content, "build-app:")
		require.NotEmpty(t, buildJob, "build job section should be present")
		assert.Contains(t, buildJob, "      image: 'img-${{ matrix.os }}'",
			"the matrix-keyed manifest value must actually be threaded to the callback")

		// The hotfix build job fans out on the same matrix (#683), so it must
		// thread the value too: counting it is safe only because it does.
		hotfix, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err,
			"the hotfix lane must generate for the same manifest the orchestrate generator accepts")
		hotfixJob := extractJobSection(t, hotfix, "build-app:")
		require.NotEmpty(t, hotfixJob, "hotfix build job section should be present")
		assert.Contains(t, hotfixJob, "      image: 'img-${{ matrix.os }}'",
			"the hotfix build job must thread the matrix-keyed value per leg")
	})
}
