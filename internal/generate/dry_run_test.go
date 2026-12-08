package generate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stablekernel/cascade/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPromote_SupportsDryRun_SingleDeploy verifies that a deploy callback with
// supports_dry_run: true is invoked (not skipped) during a dry-run promote and
// receives dry_run: ${{ github.event.inputs.dry_run == 'true' }} in its with:
// block. The callback stub declares dry_run, because the passthrough is emitted
// for a callee that declares the input (the declared-inputs rule the hotfix
// lanes follow since #696); supports_dry_run alone controls the job's if: skip
// guard, not the with: block.
func TestPromote_SupportsDryRun_SingleDeploy(t *testing.T) {
	dir := writeHotfixDeployStub(t, "environment", "sha", "dry_run")
	cfg := &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev", "prod"),
		Deploys: []config.DeployConfig{
			{
				Name:           "app",
				Workflow:       ".github/workflows/deploy.yaml",
				SupportsDryRun: true,
			},
		},
	}

	gen := NewPromoteGenerator(cfg, dir)
	content, err := gen.Generate()
	require.NoError(t, err)

	// The job must NOT gate on dry_run != 'true'; the callback runs regardless.
	assert.NotContains(t, content,
		"github.event.inputs.dry_run != 'true' && contains(fromJSON(needs.preflight.outputs.deploys_to_run), 'app')",
		"supports_dry_run deploy should not be skipped by dry_run guard")

	// The job's if: condition should only check deploys_to_run (no dry_run gate).
	assert.Contains(t, content,
		"contains(fromJSON(needs.preflight.outputs.deploys_to_run), 'app')",
		"supports_dry_run deploy must still be gated on deploys_to_run")

	// dry_run must be forwarded in the with: block, coerced to a real boolean so
	// the reusable callback's boolean dry_run input accepts it on every trigger.
	assert.Contains(t, content,
		"dry_run: ${{ github.event.inputs.dry_run == 'true' }}",
		"supports_dry_run deploy must receive coerced dry_run input")

	// The bare (uncoerced) form must not appear in the with: block; it renders as
	// an empty string on push/schedule/workflow_run and fails boolean validation.
	jobSection := extractJobSection(t, content, "deploy-app:")
	assert.NotContains(t, jobSection,
		"dry_run: ${{ github.event.inputs.dry_run }}\n",
		"supports_dry_run deploy must not forward the uncoerced dry_run value")
}

// TestPromote_NoSupportsDryRun_SingleDeploy verifies that a deploy callback
// without supports_dry_run keeps the existing skip behavior (dry_run != 'true'
// guard on the job's if:), and that a callee not declaring dry_run receives no
// dry_run input: the with: passthrough follows the callee's declared inputs
// (#698), so an undeclared dry_run is never passed even when the manifest sets
// supports_dry_run (see TestPromote_DryRunPassthrough_FollowsDeclaredInputs).
func TestPromote_NoSupportsDryRun_SingleDeploy(t *testing.T) {
	dir := writeHotfixDeployStub(t, "environment", "sha")
	cfg := &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev", "prod"),
		Deploys: []config.DeployConfig{
			{
				Name:     "app",
				Workflow: ".github/workflows/deploy.yaml",
				// SupportsDryRun intentionally omitted (false).
			},
		},
	}

	gen := NewPromoteGenerator(cfg, dir)
	content, err := gen.Generate()
	require.NoError(t, err)

	// Standard deploy must still be guarded by the dry_run condition.
	assert.Contains(t, content,
		"github.event.inputs.dry_run != 'true' && contains(fromJSON(needs.preflight.outputs.deploys_to_run), 'app')",
		"non-supports_dry_run deploy must keep the dry_run skip guard")

	// dry_run must NOT appear in the with: block for a callee that does not
	// declare it. (Check within the deploy-app job block only to avoid false
	// matches.)
	jobSection := extractJobSection(t, content, "deploy-app:")
	assert.NotContains(t, jobSection,
		"dry_run: ${{",
		"a callee that does not declare dry_run must not receive the dry_run input")
}

// TestPromote_SupportsDryRun_ProdDeploy verifies the same semantics for the
// cascade-mode prod deploy job (deploy-<name>-prod).
func TestPromote_SupportsDryRun_ProdDeploy(t *testing.T) {
	cfg := &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev", "prod"),
		Deploys: []config.DeployConfig{
			{
				Name:           "app",
				Workflow:       ".github/workflows/deploy.yaml",
				SupportsDryRun: true,
			},
		},
	}

	gen := NewPromoteGenerator(cfg, "")
	content, err := gen.Generate()
	require.NoError(t, err)

	// Prod deploy job must not gate on dry_run != 'true'.
	assert.NotContains(t, content,
		"github.event.inputs.dry_run != 'true' && needs.preflight.outputs.has_prod_deployment == 'true'",
		"supports_dry_run prod deploy should not be skipped by dry_run guard")

	assert.Contains(t, content,
		"needs.preflight.outputs.has_prod_deployment == 'true'",
		"prod deploy must still gate on has_prod_deployment")
}

// TestPromote_SupportsDryRun_NormalRunUnaffected verifies that in a non-dry-run
// promote, a supports_dry_run callback is still invoked (its if: doesn't exclude
// normal runs) and that dry_run: false would be forwarded.
func TestPromote_SupportsDryRun_NormalRunUnaffected(t *testing.T) {
	cfg := &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev", "prod"),
		Deploys: []config.DeployConfig{
			{
				Name:           "app",
				Workflow:       ".github/workflows/deploy.yaml",
				SupportsDryRun: true,
			},
		},
	}

	gen := NewPromoteGenerator(cfg, "")
	content, err := gen.Generate()
	require.NoError(t, err)

	// The if: condition must not contain 'false' or any expression that would
	// block a normal (non-dry-run) promote. Specifically, it must not add extra
	// conditions that exclude runs when dry_run is '' or 'false'.
	jobSection := extractJobSection(t, content, "deploy-app:")
	assert.NotContains(t, jobSection, "dry_run != 'true'",
		"supports_dry_run deploy if: must not block normal (non-dry-run) runs")
}

// TestPromote_DryRunPassthrough_FollowsDeclaredInputs guards the dry_run half of
// #698: the with: dry_run passthrough is emitted based on the callee's declared
// workflow_call inputs - the same rule the hotfix deploy lanes follow since
// #696 - not on supports_dry_run, so a promote never passes a dry_run input
// GitHub would reject at parse. supports_dry_run keeps its own separate role:
// it decides whether the deploy job is skipped during a dry-run promote (the
// if: guard), which the tests above pin.
func TestPromote_DryRunPassthrough_FollowsDeclaredInputs(t *testing.T) {
	newCfg := func(workflow string, supportsDryRun bool) *config.TrunkConfig {
		return &config.TrunkConfig{
			TrunkBranch:  "main",
			Environments: config.EnvNames("dev", "prod"),
			Deploys: []config.DeployConfig{
				{
					Name:           "app",
					Workflow:       workflow,
					SupportsDryRun: supportsDryRun,
				},
			},
		}
	}

	t.Run("undeclared dry_run is never passed, even with supports_dry_run", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment", "sha")
		content, err := NewPromoteGenerator(newCfg(".github/workflows/deploy.yaml", true), dir).Generate()
		require.NoError(t, err)

		for _, jobKey := range []string{"deploy-app:", "deploy-app-prod:"} {
			section := extractJobSection(t, content, jobKey)
			require.NotEmptyf(t, section, "%s section should be present", jobKey)
			assert.NotContainsf(t, section, "dry_run: ${{",
				"%s must not pass the dry_run input a callee does not declare", jobKey)
		}
	})

	t.Run("declared dry_run is passed without supports_dry_run", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment", "sha", "dry_run")
		content, err := NewPromoteGenerator(newCfg(".github/workflows/deploy.yaml", false), dir).Generate()
		require.NoError(t, err)

		for _, jobKey := range []string{"deploy-app:", "deploy-app-prod:"} {
			section := extractJobSection(t, content, jobKey)
			require.NotEmptyf(t, section, "%s section should be present", jobKey)
			assert.Containsf(t, section, "dry_run: ${{ github.event.inputs.dry_run == 'true' }}",
				"%s must thread the declared dry_run input", jobKey)
		}
	})

	t.Run("matrix deploy threads declared dry_run", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment", "sha", "dry_run", "region")
		cfg := newCfg(".github/workflows/deploy.yaml", false)
		cfg.Deploys[0].Inputs = map[string]interface{}{"region": "eu"}
		content, err := NewPromoteGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		section := extractJobSection(t, content, "deploy-app:")
		require.NotEmpty(t, section, "deploy-app section should be present")
		assert.Contains(t, section, "dry_run: ${{ github.event.inputs.dry_run == 'true' }}",
			"the matrix deploy path must thread the declared dry_run input")
	})

	t.Run("matrix deploy with undeclared dry_run passes nothing, even with supports_dry_run", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment", "sha", "region")
		cfg := newCfg(".github/workflows/deploy.yaml", true)
		cfg.Deploys[0].Inputs = map[string]interface{}{"region": "eu"}
		content, err := NewPromoteGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		section := extractJobSection(t, content, "deploy-app:")
		require.NotEmpty(t, section, "deploy-app section should be present")
		assert.NotContains(t, section, "dry_run: ${{",
			"the matrix deploy path must not pass the dry_run input a callee does not declare")
	})

	t.Run("manifest-wired dry_run wins over the passthrough, no duplicate key", func(t *testing.T) {
		// An operator wiring dry_run under inputs: threads it from the matrix
		// entry; the declared-inputs passthrough must stay silent so the
		// with: block never carries a duplicate mapping key (the same guard
		// environment and sha use).
		dir := writeHotfixDeployStub(t, "environment", "sha", "dry_run", "region")
		cfg := newCfg(".github/workflows/deploy.yaml", false)
		cfg.Deploys[0].Inputs = map[string]interface{}{
			"region":  "eu",
			"dry_run": "false",
		}
		job := generatedJobFromDir(t, cfg, dir, "deploy-app")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "deploy-app must pass inputs to the callback")
		assert.Equal(t, "${{ matrix.dry_run }}", with["dry_run"],
			"the manifest-wired dry_run threads from the matrix entry, and yaml.v3 rejects a duplicate key outright")
	})

	t.Run("cross-repo callee falls back to the standard contract", func(t *testing.T) {
		content, err := NewPromoteGenerator(
			newCfg("org/satellite/.github/workflows/deploy.yaml@v1", false), "").Generate()
		require.NoError(t, err)

		for _, jobKey := range []string{"deploy-app:", "deploy-app-prod:"} {
			section := extractJobSection(t, content, jobKey)
			require.NotEmptyf(t, section, "%s section should be present", jobKey)
			assert.NotContainsf(t, section, "dry_run: ${{",
				"%s must not pass dry_run to a cross-repo callee that has not opted in with supports_dry_run", jobKey)
		}
	})

	t.Run("cross-repo callee opted in with supports_dry_run receives dry_run", func(t *testing.T) {
		content, err := NewPromoteGenerator(
			newCfg("org/satellite/.github/workflows/deploy.yaml@v1", true), "").Generate()
		require.NoError(t, err)

		for _, jobKey := range []string{"deploy-app:", "deploy-app-prod:"} {
			section := extractJobSection(t, content, jobKey)
			require.NotEmptyf(t, section, "%s section should be present", jobKey)
			assert.Containsf(t, section, "dry_run: ${{ github.event.inputs.dry_run == 'true' }}",
				"%s must thread the contract dry_run input a cross-repo callee is assumed to declare", jobKey)
		}
	})
}

// TestPromote_ValidateRequiredInputs_CountsDeclaredDryRunPassthrough mirrors
// the orchestrate validation/emission agreement (#684) for promote: the dry_run
// passthrough is emitted for a callee that declares dry_run (#698), so a
// callee declaring dry_run required: true must pass promote's required-input
// validation instead of being rejected as unprovidable.
func TestPromote_ValidateRequiredInputs_CountsDeclaredDryRunPassthrough(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".github/workflows"), 0755))
	deployWorkflow := `
name: Deploy
on:
  workflow_call:
    inputs:
      environment:
        required: false
        type: string
      sha:
        required: false
        type: string
      dry_run:
        required: true
        type: boolean
`
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, ".github/workflows/deploy.yaml"), []byte(deployWorkflow), 0644))

	cfg := &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev", "prod"),
		Deploys: []config.DeployConfig{
			{Name: "app", Workflow: ".github/workflows/deploy.yaml"},
		},
	}

	content, err := NewPromoteGenerator(cfg, dir).Generate()
	require.NoError(t, err,
		"a required dry_run on a callee that declares it is satisfied by the passthrough")

	section := extractJobSection(t, content, "deploy-app:")
	require.NotEmpty(t, section, "deploy-app section should be present")
	assert.Contains(t, section, "dry_run: ${{ github.event.inputs.dry_run == 'true' }}",
		"the dry_run passthrough must actually be threaded to the callback")
}

// TestOrchestrate_SupportsDryRun_WithInputPassthrough verifies that the
// orchestrate generator passes a coerced dry_run value to a deploy callback that
// declares supports_dry_run: true, given the workflow file declares a dry_run
// boolean input.
func TestOrchestrate_SupportsDryRun_WithInputPassthrough(t *testing.T) {
	tmpDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, ".github/workflows"), 0755))

	deployWorkflow := `
name: Deploy
on:
  workflow_call:
    inputs:
      environment:
        type: string
      dry_run:
        type: boolean
`
	require.NoError(t, os.WriteFile(
		filepath.Join(tmpDir, ".github/workflows/deploy.yaml"),
		[]byte(deployWorkflow), 0644,
	))

	cfg := &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev"),
		Deploys: []config.DeployConfig{
			{
				Name:           "app",
				Workflow:       ".github/workflows/deploy.yaml",
				SupportsDryRun: true,
			},
		},
	}

	gen := NewGenerator(cfg, tmpDir)
	content, err := gen.Generate()
	require.NoError(t, err)

	// dry_run must be forwarded in the with: block to the deploy job using the
	// null-safe github.event.inputs accessor, coerced to a real boolean. The bare
	// (uncoerced) form renders empty on push/schedule/workflow_run, which is
	// invalid for a boolean callback input and fails the reusable-workflow dispatch.
	assert.Contains(t, content,
		"dry_run: ${{ github.event.inputs.dry_run == 'true' }}",
		"orchestrate generator must pass coerced dry_run to a supports_dry_run callback")

	// The uncoerced form must not appear in the with: block.
	assert.NotContains(t, content,
		"dry_run: ${{ github.event.inputs.dry_run }}\n",
		"orchestrate generator must not forward the uncoerced dry_run value")
}

// TestOrchestrate_DryRunPassthrough_FollowsDeclaredInputs guards orchestrate's
// half of the declared-inputs rule (#706): standardWithInputLines threads the
// dry_run passthrough for a callback that declares the input - the same rule
// promote (#705) and the hotfix lanes (#696) follow - not for one that merely
// sets supports_dry_run, so orchestrate never passes a dry_run input GitHub
// would reject at parse. supports_dry_run keeps its own separate role on
// promote (the deploy jobs' if: guards); orchestrate has no generator-side
// dry-run skip for a callback, so there the opt-in affects nothing.
func TestOrchestrate_DryRunPassthrough_FollowsDeclaredInputs(t *testing.T) {
	newCfg := func(workflow string, supportsDryRun bool) *config.TrunkConfig {
		return &config.TrunkConfig{
			TrunkBranch:  "main",
			Environments: config.EnvNames("dev"),
			Deploys: []config.DeployConfig{
				{
					Name:           "app",
					Workflow:       workflow,
					SupportsDryRun: supportsDryRun,
				},
			},
		}
	}

	t.Run("undeclared dry_run is never passed, even with supports_dry_run", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment")
		content, err := NewGenerator(newCfg(".github/workflows/deploy.yaml", true), dir).Generate()
		require.NoError(t, err)

		deploySection := extractJobSection(t, content, "deploy-app:")
		require.NotEmpty(t, deploySection, "deploy-app section should be present")
		assert.NotContains(t, deploySection, "dry_run: ${{",
			"orchestrate must not pass the dry_run input a callee does not declare")
	})

	t.Run("declared dry_run is passed without supports_dry_run", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment", "dry_run")
		content, err := NewGenerator(newCfg(".github/workflows/deploy.yaml", false), dir).Generate()
		require.NoError(t, err)

		deploySection := extractJobSection(t, content, "deploy-app:")
		require.NotEmpty(t, deploySection, "deploy-app section should be present")
		assert.Contains(t, deploySection, "dry_run: ${{ github.event.inputs.dry_run == 'true' }}",
			"a callee that declares dry_run receives the passthrough regardless of the opt-in")
	})

	t.Run("cross-repo callee falls back to the standard contract", func(t *testing.T) {
		content, err := NewGenerator(
			newCfg("org/satellite/.github/workflows/deploy.yaml@v1", false), "").Generate()
		require.NoError(t, err)

		deploySection := extractJobSection(t, content, "deploy-app:")
		require.NotEmpty(t, deploySection, "deploy-app section should be present")
		assert.NotContains(t, deploySection, "dry_run: ${{",
			"a cross-repo callee gets dry_run only when the manifest opts in with supports_dry_run")
	})

	t.Run("cross-repo callee opted in with supports_dry_run receives dry_run", func(t *testing.T) {
		content, err := NewGenerator(
			newCfg("org/satellite/.github/workflows/deploy.yaml@v1", true), "").Generate()
		require.NoError(t, err)

		deploySection := extractJobSection(t, content, "deploy-app:")
		require.NotEmpty(t, deploySection, "deploy-app section should be present")
		assert.Contains(t, deploySection, "dry_run: ${{ github.event.inputs.dry_run == 'true' }}",
			"a cross-repo callee is assumed to declare dry_run under the standard contract")
	})
}

// TestOrchestrate_BuildCallback_ThreadsDeclaredDryRun pins that the build
// callbacks receive the declared dry_run passthrough too (#706 review finding
// 4): standardWithInputLines is shared by every orchestrate callback type, so
// a build (or validate) callback that declares dry_run gets the same null-safe
// passthrough a deploy callback does, and one that does not declare it never
// receives the input.
func TestOrchestrate_BuildCallback_ThreadsDeclaredDryRun(t *testing.T) {
	newCfg := func() *config.TrunkConfig {
		return &config.TrunkConfig{
			TrunkBranch:  "main",
			Environments: config.EnvNames("dev"),
			Builds: []config.BuildConfig{
				{Name: "app", Workflow: ".github/workflows/build.yaml", Triggers: []string{"src/**"}},
			},
		}
	}

	t.Run("declared dry_run threads to the build callback", func(t *testing.T) {
		dir := writeHotfixBuildStub(t, "environment", "sha", "dry_run")
		content, err := NewGenerator(newCfg(), dir).Generate()
		require.NoError(t, err)

		buildSection := extractJobSection(t, content, "build-app:")
		require.NotEmpty(t, buildSection, "build-app section should be present")
		assert.Contains(t, buildSection, "dry_run: ${{ github.event.inputs.dry_run == 'true' }}",
			"a build callback that declares dry_run receives the same passthrough a deploy callback does")
	})

	t.Run("undeclared dry_run is not passed to the build callback", func(t *testing.T) {
		dir := writeHotfixBuildStub(t, "environment", "sha")
		content, err := NewGenerator(newCfg(), dir).Generate()
		require.NoError(t, err)

		buildSection := extractJobSection(t, content, "build-app:")
		require.NotEmpty(t, buildSection, "build-app section should be present")
		assert.NotContains(t, buildSection, "dry_run: ${{",
			"a build callback that does not declare dry_run must not receive the input")
	})
}

// TestOrchestrate_SupportsDryRun_CoercedNotBare verifies the orchestrate
// generator emits the boolean-coerced dry_run passthrough and never the bare
// uncoerced expression inside a with: block.
func TestOrchestrate_SupportsDryRun_CoercedNotBare(t *testing.T) {
	tmpDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, ".github/workflows"), 0755))

	deployWorkflow := `
name: Deploy
on:
  workflow_call:
    inputs:
      environment:
        type: string
      dry_run:
        type: boolean
`
	require.NoError(t, os.WriteFile(
		filepath.Join(tmpDir, ".github/workflows/deploy.yaml"),
		[]byte(deployWorkflow), 0644,
	))

	cfg := &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev"),
		Deploys: []config.DeployConfig{
			{
				Name:           "app",
				Workflow:       ".github/workflows/deploy.yaml",
				SupportsDryRun: true,
			},
		},
	}

	gen := NewGenerator(cfg, tmpDir)
	content, err := gen.Generate()
	require.NoError(t, err)

	assert.Contains(t, content,
		"dry_run: ${{ github.event.inputs.dry_run == 'true' }}",
		"orchestrate must forward the coerced dry_run value")
	assert.NotContains(t, content,
		"dry_run: ${{ github.event.inputs.dry_run }}\n",
		"orchestrate must not forward the bare dry_run value in a with: block")
}

// TestOrchestrate_DispatchInputs_BooleanCoercion verifies that a boolean
// dispatch_input forwarded into a callback with: block is coerced
// (NAME: ${{ inputs.NAME == 'true' }}) while a string dispatch_input stays bare
// (NAME: ${{ inputs.NAME }}).
func TestOrchestrate_DispatchInputs_BooleanCoercion(t *testing.T) {
	tmpDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, ".github/workflows"), 0755))

	deployWorkflow := `
name: Deploy
on:
  workflow_call:
    inputs:
      environment:
        type: string
      verbose:
        type: boolean
      region:
        type: string
`
	require.NoError(t, os.WriteFile(
		filepath.Join(tmpDir, ".github/workflows/deploy.yaml"),
		[]byte(deployWorkflow), 0644,
	))

	cfg := &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev"),
		Deploys: []config.DeployConfig{
			{
				Name:     "app",
				Workflow: ".github/workflows/deploy.yaml",
			},
		},
		DispatchInputs: map[string]config.DispatchInput{
			"verbose": {Type: config.DispatchInputTypeBoolean},
			"region":  {Type: config.DispatchInputTypeString},
		},
	}

	gen := NewGenerator(cfg, tmpDir)
	content, err := gen.Generate()
	require.NoError(t, err)

	// Boolean dispatch input must be coerced to a real boolean.
	assert.Contains(t, content,
		"verbose: ${{ inputs.verbose == 'true' }}",
		"boolean dispatch_input must be coerced in the callback with: block")
	assert.NotContains(t, content,
		"verbose: ${{ inputs.verbose }}\n",
		"boolean dispatch_input must not be forwarded uncoerced")

	// String dispatch input stays bare.
	assert.Contains(t, content,
		"region: ${{ inputs.region }}",
		"string dispatch_input must be forwarded verbatim")
	assert.NotContains(t, content,
		"region: ${{ inputs.region == 'true' }}",
		"string dispatch_input must not be coerced")
}

// extractJobSection returns the YAML lines for a named job block, stopping at
// the next top-level job or end of file. Used to scope assertions to one job.
func extractJobSection(t *testing.T, content, jobKey string) string {
	t.Helper()
	lines := strings.Split(content, "\n")
	start := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		// Top-level job keys are indented with exactly two spaces.
		if strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "   ") {
			key := strings.TrimSpace(strings.SplitN(line, ":", 2)[0]) + ":"
			if key == jobKey {
				start = i
			} else if start >= 0 {
				return strings.Join(lines[start:i], "\n")
			}
		}
	}
	if start >= 0 {
		return strings.Join(lines[start:], "\n")
	}
	return ""
}
