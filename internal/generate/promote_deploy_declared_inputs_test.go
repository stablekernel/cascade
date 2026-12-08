package generate

import (
	"testing"

	"github.com/stablekernel/cascade/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// declaredInputDeployConfig is a two-environment manifest with one no-inputs
// local deploy, the shape writeSingleDeployWith and writeProdDeployWith emit
// the single and prod deploy jobs for.
func declaredInputDeployConfig() *config.TrunkConfig {
	return &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev", "prod"),
		Deploys: []config.DeployConfig{
			{Name: "app", Workflow: ".github/workflows/deploy.yaml"},
		},
	}
}

// TestPromoteGenerator_SingleDeployJob_InputGating mirrors the promote
// rollback jobs' declared-input guard (#698) onto the single (no declared
// inputs) deploy job (#706): GitHub Actions rejects a reusable-workflow call
// that passes an input the callee does not declare, and writeSingleDeployWith
// threaded environment and sha unconditionally. Every with: input is now
// gated on the callee's declared workflow_call inputs through the same shared
// declaredCallbackInputs helper the rollback jobs and the hotfix lanes use,
// with the cross-repo fallback to the standard callback contract
// (environment/sha/dry_run), so a local callee that declares none of the
// contract inputs gets no with: block and one that declares only some of them
// receives those alone.
func TestPromoteGenerator_SingleDeployJob_InputGating(t *testing.T) {
	t.Run("environment only", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment")
		job := generatedJobFromDir(t, declaredInputDeployConfig(), dir, "deploy-app")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a callee declaring environment must receive a with: block")
		assert.Equal(t, "${{ needs.preflight.outputs.target_env }}", with["environment"],
			"the single deploy job must thread preflight's target environment")
		assert.NotContains(t, with, "sha",
			"the single deploy job must not pass the sha input a callee does not declare")
		assert.NotContains(t, with, "image_tag",
			"the single deploy job must not pass the image_tag input a callee does not declare")
		assert.NotContains(t, with, "dry_run",
			"the single deploy job must not pass the dry_run input a callee does not declare")
	})

	t.Run("environment and sha", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment", "sha")
		job := generatedJobFromDir(t, declaredInputDeployConfig(), dir, "deploy-app")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a callee declaring the contract inputs must receive a with: block")
		assert.Equal(t, "${{ needs.preflight.outputs.target_env }}", with["environment"])
		assert.Equal(t, "${{ needs.preflight.outputs.source_sha }}", with["sha"],
			"the single deploy job must thread preflight's source SHA when the callee declares sha")
	})

	t.Run("declared image inputs keep their preflight sources", func(t *testing.T) {
		// image_tag and image_digest were already gated on the parsed local
		// callee (deployHasInput); the shared declared-inputs set is that same
		// parse, so both keep threading from preflight's source_image_*
		// outputs for a callee that declares them.
		dir := writeHotfixDeployStub(t, "environment", "sha", "image_tag", "image_digest")
		job := generatedJobFromDir(t, declaredInputDeployConfig(), dir, "deploy-app")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a callee declaring the image inputs must receive a with: block")
		assert.Equal(t, "${{ needs.preflight.outputs.source_image_tag }}", with["image_tag"],
			"a declared image_tag keeps its preflight source on the single deploy job")
		assert.Equal(t, "${{ needs.preflight.outputs.source_image_digest }}", with["image_digest"],
			"a declared image_digest keeps its preflight source on the single deploy job")
	})

	t.Run("no declared inputs means no with block", func(t *testing.T) {
		dir := writeHotfixDeployStub(t)
		job := generatedJobFromDir(t, declaredInputDeployConfig(), dir, "deploy-app")

		// Assert the key is absent outright: a bare "with:" header with no
		// entries would parse as nil and slip past a map type assertion.
		assert.NotContains(t, job, "with",
			"a callee declaring no inputs must not receive a with: block GitHub would reject at parse")
	})

	t.Run("unreadable local callee emits no with block", func(t *testing.T) {
		// No deploy.yaml exists under the base directory, so the callee's
		// inputs cannot be discovered and nothing is threaded.
		job := generatedJobFromDir(t, declaredInputDeployConfig(), t.TempDir(), "deploy-app")

		assert.NotContains(t, job, "with",
			"an unreadable local callee must not receive a with: block GitHub would reject at parse")
	})

	t.Run("cross-repo callee falls back to the standard contract", func(t *testing.T) {
		cfg := declaredInputDeployConfig()
		cfg.Deploys[0].Workflow = "org/satellite/.github/workflows/deploy.yaml@v1"
		job := generatedJobFromDir(t, cfg, "", "deploy-app")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a cross-repo callee is assumed to declare the contract inputs")
		assert.Equal(t, "${{ needs.preflight.outputs.target_env }}", with["environment"])
		assert.Equal(t, "${{ needs.preflight.outputs.source_sha }}", with["sha"])
		assert.NotContains(t, with, "dry_run",
			"a cross-repo callee gets dry_run only when the manifest opts in with supports_dry_run")
	})

	t.Run("cross-repo callee opted in with supports_dry_run receives dry_run", func(t *testing.T) {
		cfg := declaredInputDeployConfig()
		cfg.Deploys[0].Workflow = "org/satellite/.github/workflows/deploy.yaml@v1"
		cfg.Deploys[0].SupportsDryRun = true
		job := generatedJobFromDir(t, cfg, "", "deploy-app")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a cross-repo callee is assumed to declare the contract inputs")
		assert.Equal(t, "${{ needs.preflight.outputs.target_env }}", with["environment"])
		assert.Equal(t, "${{ needs.preflight.outputs.source_sha }}", with["sha"])
		assert.Equal(t, "${{ github.event.inputs.dry_run == 'true' }}", with["dry_run"],
			"a cross-repo callee is assumed to declare dry_run and receives the passthrough")
	})

	t.Run("retry shims re-invoke the same gated with block", func(t *testing.T) {
		// A no-inputs deploy with retries re-invokes the callback through
		// writeSingleDeployWith in every retry shim, so the shims must carry
		// the same declared-input gating as the base job.
		dir := writeHotfixDeployStub(t, "environment")
		cfg := declaredInputDeployConfig()
		cfg.Deploys[0].Retries = 1
		job := generatedJobFromDir(t, cfg, dir, "deploy-app-retry-1")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "the retry shim must thread the declared environment")
		assert.Equal(t, "${{ needs.preflight.outputs.target_env }}", with["environment"])
		assert.NotContains(t, with, "sha",
			"the retry shim must not pass the sha input a callee does not declare")
	})
}

// TestPromoteGenerator_ProdDeployJob_InputGating applies the same guard to the
// prod deployment job (deploy-<name>-prod), which threaded environment and sha
// unconditionally before #706. The prod job's sources differ - the final
// environment is a generate-time literal and the SHA is preflight's prod_sha -
// but the declared-inputs rule is the one every deploy lane shares.
func TestPromoteGenerator_ProdDeployJob_InputGating(t *testing.T) {
	t.Run("environment only", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment")
		job := generatedJobFromDir(t, declaredInputDeployConfig(), dir, "deploy-app-prod")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a callee declaring environment must receive a with: block")
		assert.Equal(t, "prod", with["environment"],
			"the prod deploy job must thread the final environment as the generate-time literal")
		assert.NotContains(t, with, "sha",
			"the prod deploy job must not pass the sha input a callee does not declare")
	})

	t.Run("environment and sha", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment", "sha")
		job := generatedJobFromDir(t, declaredInputDeployConfig(), dir, "deploy-app-prod")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a callee declaring the contract inputs must receive a with: block")
		assert.Equal(t, "prod", with["environment"])
		assert.Equal(t, "${{ needs.preflight.outputs.prod_sha }}", with["sha"],
			"the prod deploy job must thread preflight's prod SHA when the callee declares sha")
	})

	t.Run("declared image_tag keeps the prod_version source", func(t *testing.T) {
		// The prod path threads image_tag from preflight's prod_version (there
		// is no prod image_digest output, so image_digest is never threaded
		// there, declared or not).
		dir := writeHotfixDeployStub(t, "environment", "sha", "image_tag", "image_digest")
		job := generatedJobFromDir(t, declaredInputDeployConfig(), dir, "deploy-app-prod")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a callee declaring the image inputs must receive a with: block")
		assert.Equal(t, "${{ needs.preflight.outputs.prod_version }}", with["image_tag"],
			"a declared image_tag keeps its prod_version source on the prod deploy job")
		assert.NotContains(t, with, "image_digest",
			"the prod path has no image_digest source and must not thread it")
	})

	t.Run("no declared inputs means no with block", func(t *testing.T) {
		dir := writeHotfixDeployStub(t)
		job := generatedJobFromDir(t, declaredInputDeployConfig(), dir, "deploy-app-prod")

		assert.NotContains(t, job, "with",
			"a callee declaring no inputs must not receive a with: block GitHub would reject at parse")
	})

	t.Run("unreadable local callee emits no with block", func(t *testing.T) {
		job := generatedJobFromDir(t, declaredInputDeployConfig(), t.TempDir(), "deploy-app-prod")

		assert.NotContains(t, job, "with",
			"an unreadable local callee must not receive a with: block GitHub would reject at parse")
	})

	t.Run("cross-repo callee falls back to the standard contract", func(t *testing.T) {
		cfg := declaredInputDeployConfig()
		cfg.Deploys[0].Workflow = "org/satellite/.github/workflows/deploy.yaml@v1"
		job := generatedJobFromDir(t, cfg, "", "deploy-app-prod")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a cross-repo callee is assumed to declare the contract inputs")
		assert.Equal(t, "prod", with["environment"])
		assert.Equal(t, "${{ needs.preflight.outputs.prod_sha }}", with["sha"])
		assert.NotContains(t, with, "dry_run",
			"a cross-repo callee gets dry_run only when the manifest opts in with supports_dry_run")
	})

	t.Run("cross-repo callee opted in with supports_dry_run receives dry_run", func(t *testing.T) {
		cfg := declaredInputDeployConfig()
		cfg.Deploys[0].Workflow = "org/satellite/.github/workflows/deploy.yaml@v1"
		cfg.Deploys[0].SupportsDryRun = true
		job := generatedJobFromDir(t, cfg, "", "deploy-app-prod")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a cross-repo callee is assumed to declare the contract inputs")
		assert.Equal(t, "prod", with["environment"])
		assert.Equal(t, "${{ needs.preflight.outputs.prod_sha }}", with["sha"])
		assert.Equal(t, "${{ github.event.inputs.dry_run == 'true' }}", with["dry_run"],
			"a cross-repo callee is assumed to declare dry_run and receives the passthrough")
	})
}

// declaredInputMatrixDeployConfig is a two-environment manifest whose deploy
// wires manifest inputs, the shape that takes promote's matrix path (and, with
// retries, the per-environment fan-out).
func declaredInputMatrixDeployConfig(retries int) *config.TrunkConfig {
	return &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev", "staging", "prod"),
		Deploys: []config.DeployConfig{
			{
				Name:     "app",
				Workflow: ".github/workflows/deploy.yaml",
				Triggers: []string{"src/**"},
				Retries:  retries,
				Inputs:   map[string]interface{}{"cluster": "dev-eks"},
			},
		},
	}
}

// TestPromoteGenerator_MatrixDeployJob_InputGating applies the declared-inputs
// rule to the matrix deploy path (#706): the per-promotion environment was
// auto-passed whenever the manifest did not wire environment itself, and sha
// was keyed on the local parse (deployHasInput), which silently dropped sha for
// a cross-repo callee whose workflow cannot be read. Both now key on the shared
// declaredCallbackInputs set - the same rule every deploy lane follows - so a
// local callee that declares neither gets neither, and a cross-repo callee
// receives the full contract pair (environment/sha/dry_run) the fallback
// assumes it declares.
func TestPromoteGenerator_MatrixDeployJob_InputGating(t *testing.T) {
	t.Run("declared environment and sha thread from the matrix entry", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment", "sha", "cluster")
		job := generatedJobFromDir(t, declaredInputMatrixDeployConfig(0), dir, "deploy-app")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a callee declaring the contract inputs must receive a with: block")
		assert.Equal(t, "${{ matrix.environment }}", with["environment"],
			"a declaring callee receives the per-promotion environment from the matrix entry")
		assert.Equal(t, "${{ matrix.sha }}", with["sha"],
			"a declaring callee receives the per-promotion sha from the matrix entry")
		assert.Equal(t, "${{ matrix.cluster }}", with["cluster"],
			"the manifest-wired input keeps threading from the matrix entry")
	})

	t.Run("undeclared environment is not auto-passed", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "sha", "cluster")
		job := generatedJobFromDir(t, declaredInputMatrixDeployConfig(0), dir, "deploy-app")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a callee declaring sha and the manifest input must receive a with: block")
		assert.NotContains(t, with, "environment",
			"the matrix path must not auto-pass the environment input a callee does not declare")
		assert.Equal(t, "${{ matrix.sha }}", with["sha"])
	})

	t.Run("undeclared wired inputs are dropped", func(t *testing.T) {
		// The manifest wires cluster and a vars passthrough, but the callee
		// declares neither: both must be dropped, exactly as orchestrate's
		// renderOperatorInputs drops them, so the call never passes an input
		// GitHub would reject at parse.
		dir := writeHotfixDeployStub(t, "environment", "sha")
		cfg := declaredInputMatrixDeployConfig(0)
		cfg.Deploys[0].Inputs["bucket"] = "${{ vars.DEPLOY_BUCKET }}"
		job := generatedJobFromDir(t, cfg, dir, "deploy-app")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a callee declaring the contract inputs must receive a with: block")
		assert.Equal(t, "${{ matrix.environment }}", with["environment"])
		assert.Equal(t, "${{ matrix.sha }}", with["sha"])
		assert.NotContains(t, with, "cluster",
			"an undeclared wired input must not thread from the matrix entry")
		assert.NotContains(t, with, "bucket",
			"an undeclared passthrough input must not be emitted verbatim")
	})

	t.Run("declared wired inputs still thread", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment", "sha", "cluster", "bucket")
		cfg := declaredInputMatrixDeployConfig(0)
		cfg.Deploys[0].Inputs["bucket"] = "${{ vars.DEPLOY_BUCKET }}"
		job := generatedJobFromDir(t, cfg, dir, "deploy-app")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a callee declaring the wired inputs must receive a with: block")
		assert.Equal(t, "${{ matrix.cluster }}", with["cluster"],
			"a declared wired input keeps threading from the matrix entry")
		assert.Equal(t, "${{ vars.DEPLOY_BUCKET }}", with["bucket"],
			"a declared passthrough input keeps threading verbatim")
	})

	t.Run("cross-repo callee receives the contract pair", func(t *testing.T) {
		cfg := declaredInputMatrixDeployConfig(0)
		cfg.Deploys[0].Workflow = "org/satellite/.github/workflows/deploy.yaml@v1"
		job := generatedJobFromDir(t, cfg, "", "deploy-app")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a cross-repo callee is assumed to declare the contract inputs")
		assert.Equal(t, "${{ matrix.environment }}", with["environment"],
			"a cross-repo callee is assumed to declare environment")
		assert.Equal(t, "${{ matrix.sha }}", with["sha"],
			"a cross-repo callee is assumed to declare sha; the local-parse lookup never saw it")
		assert.NotContains(t, with, "dry_run",
			"a cross-repo callee gets dry_run only when the manifest opts in with supports_dry_run")
		assert.Equal(t, "${{ matrix.cluster }}", with["cluster"])
	})

	t.Run("cross-repo callee opted in with supports_dry_run receives dry_run", func(t *testing.T) {
		cfg := declaredInputMatrixDeployConfig(0)
		cfg.Deploys[0].Workflow = "org/satellite/.github/workflows/deploy.yaml@v1"
		cfg.Deploys[0].SupportsDryRun = true
		job := generatedJobFromDir(t, cfg, "", "deploy-app")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a cross-repo callee is assumed to declare the contract inputs")
		assert.Equal(t, "${{ matrix.environment }}", with["environment"],
			"a cross-repo callee is assumed to declare environment")
		assert.Equal(t, "${{ matrix.sha }}", with["sha"],
			"a cross-repo callee is assumed to declare sha; the local-parse lookup never saw it")
		assert.Equal(t, "${{ github.event.inputs.dry_run == 'true' }}", with["dry_run"],
			"a cross-repo callee is assumed to declare dry_run and receives the passthrough")
		assert.Equal(t, "${{ matrix.cluster }}", with["cluster"])
	})
}

// TestPromoteGenerator_PerEnvDeployJob_InputGating applies the same rule to the
// per-environment fan-out (#626's shape): the job stands for one environment,
// so the environment input is the literal, and every input keys on the callee's
// declared workflow_call inputs through the shared declaredCallbackInputs set.
func TestPromoteGenerator_PerEnvDeployJob_InputGating(t *testing.T) {
	t.Run("declared environment threads as the literal", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment", "sha", "cluster")
		job := generatedJobFromDir(t, declaredInputMatrixDeployConfig(1), dir, "deploy-app-to-staging")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a callee declaring the contract inputs must receive a with: block")
		assert.Equal(t, "staging", with["environment"],
			"a declaring callee receives the literal environment the job stands for")
		assert.Equal(t, "${{ fromJSON(needs.preflight.outputs.deploy_app_inputs_staging).sha }}", with["sha"])
		assert.Equal(t, "${{ fromJSON(needs.preflight.outputs.deploy_app_inputs_staging).cluster }}", with["cluster"])
	})

	t.Run("undeclared environment is not auto-passed", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "sha", "cluster")
		job := generatedJobFromDir(t, declaredInputMatrixDeployConfig(1), dir, "deploy-app-to-staging")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a callee declaring sha and the manifest input must receive a with: block")
		assert.NotContains(t, with, "environment",
			"the per-environment path must not auto-pass the environment input a callee does not declare")
		assert.Equal(t, "${{ fromJSON(needs.preflight.outputs.deploy_app_inputs_staging).sha }}", with["sha"])
	})

	t.Run("undeclared wired inputs are dropped", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment", "sha")
		cfg := declaredInputMatrixDeployConfig(1)
		cfg.Deploys[0].Inputs["bucket"] = "${{ vars.DEPLOY_BUCKET }}"
		job := generatedJobFromDir(t, cfg, dir, "deploy-app-to-staging")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a callee declaring the contract inputs must receive a with: block")
		assert.Equal(t, "staging", with["environment"])
		assert.Equal(t, "${{ fromJSON(needs.preflight.outputs.deploy_app_inputs_staging).sha }}", with["sha"])
		assert.NotContains(t, with, "cluster",
			"an undeclared wired input must not thread from the per-environment JSON")
		assert.NotContains(t, with, "bucket",
			"an undeclared passthrough input must not be emitted verbatim")
	})

	t.Run("declared wired inputs still thread", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment", "sha", "cluster", "bucket")
		cfg := declaredInputMatrixDeployConfig(1)
		cfg.Deploys[0].Inputs["bucket"] = "${{ vars.DEPLOY_BUCKET }}"
		job := generatedJobFromDir(t, cfg, dir, "deploy-app-to-staging")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a callee declaring the wired inputs must receive a with: block")
		assert.Equal(t, "${{ fromJSON(needs.preflight.outputs.deploy_app_inputs_staging).cluster }}", with["cluster"],
			"a declared wired input keeps threading from the per-environment JSON")
		assert.Equal(t, "${{ vars.DEPLOY_BUCKET }}", with["bucket"],
			"a declared passthrough input keeps threading verbatim")
	})

	t.Run("cross-repo callee receives the contract pair", func(t *testing.T) {
		cfg := declaredInputMatrixDeployConfig(1)
		cfg.Deploys[0].Workflow = "org/satellite/.github/workflows/deploy.yaml@v1"
		job := generatedJobFromDir(t, cfg, "", "deploy-app-to-staging")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a cross-repo callee is assumed to declare the contract inputs")
		assert.Equal(t, "staging", with["environment"],
			"a cross-repo callee is assumed to declare environment")
		assert.Equal(t, "${{ fromJSON(needs.preflight.outputs.deploy_app_inputs_staging).sha }}", with["sha"],
			"a cross-repo callee is assumed to declare sha; the local-parse lookup never saw it")
		assert.NotContains(t, with, "dry_run",
			"a cross-repo callee gets dry_run only when the manifest opts in with supports_dry_run")
		assert.Equal(t, "${{ fromJSON(needs.preflight.outputs.deploy_app_inputs_staging).cluster }}", with["cluster"],
			"the cross-repo fallback seeds the manifest-wired inputs as declared, so cross-repo wiring is unchanged")
	})

	t.Run("cross-repo callee opted in with supports_dry_run receives dry_run", func(t *testing.T) {
		cfg := declaredInputMatrixDeployConfig(1)
		cfg.Deploys[0].Workflow = "org/satellite/.github/workflows/deploy.yaml@v1"
		cfg.Deploys[0].SupportsDryRun = true
		job := generatedJobFromDir(t, cfg, "", "deploy-app-to-staging")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a cross-repo callee is assumed to declare the contract inputs")
		assert.Equal(t, "staging", with["environment"],
			"a cross-repo callee is assumed to declare environment")
		assert.Equal(t, "${{ fromJSON(needs.preflight.outputs.deploy_app_inputs_staging).sha }}", with["sha"],
			"a cross-repo callee is assumed to declare sha; the local-parse lookup never saw it")
		assert.Equal(t, "${{ github.event.inputs.dry_run == 'true' }}", with["dry_run"],
			"a cross-repo callee is assumed to declare dry_run and receives the passthrough")
		assert.Equal(t, "${{ fromJSON(needs.preflight.outputs.deploy_app_inputs_staging).cluster }}", with["cluster"],
			"the cross-repo fallback seeds the manifest-wired inputs as declared, so cross-repo wiring is unchanged")
	})
}

// externalDeployInputGatingConfig is a two-environment manifest with one
// external-block deploy, the shape writeExternalDeployJobs emits deploy-<name>
// and deploy-<name>-prod jobs for. A local workflow path makes the callee
// readable from the primary repo; a cross-repo path keeps the standard
// contract fallback.
func externalDeployInputGatingConfig(workflow string) *config.TrunkConfig {
	return &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev", "prod"),
		External: []config.ExternalRepoConfig{{
			Repo: "example/satellite-cdk",
			Ref:  "main",
			Deploys: []config.ExternalDeployConfig{
				{Name: "cdk", Workflow: workflow},
			},
		}},
	}
}

// TestPromoteGenerator_ExternalDeployJob_InputGating applies the declared-inputs
// rule to the external-block deploy jobs (#706): writeExternalDeployJobs threaded
// environment and sha unconditionally, which is right for a cross-repo callee
// (the standard contract) but wrong for an external-block deploy that references
// a workflow living in the primary repo - that callee is readable locally, so
// its declared inputs must gate the call like any other local deploy.
func TestPromoteGenerator_ExternalDeployJob_InputGating(t *testing.T) {
	t.Run("local-workflow external deploy is gated on its declared inputs", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment")
		job := generatedJobFromDir(t, externalDeployInputGatingConfig(".github/workflows/deploy.yaml"), dir, "deploy-cdk")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a local callee declaring environment must receive a with: block")
		assert.Equal(t, "${{ needs.preflight.outputs.target_env }}", with["environment"])
		assert.NotContains(t, with, "sha",
			"the local callee does not declare sha, so the external deploy job must not pass it")
	})

	t.Run("local-workflow external prod deploy is gated on its declared inputs", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "sha")
		job := generatedJobFromDir(t, externalDeployInputGatingConfig(".github/workflows/deploy.yaml"), dir, "deploy-cdk-prod")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a local callee declaring sha must receive a with: block")
		assert.Equal(t, "${{ needs.preflight.outputs.prod_sha }}", with["sha"])
		assert.NotContains(t, with, "environment",
			"the local callee does not declare environment, so the external prod deploy job must not pass it")
	})

	t.Run("local-workflow external deploy with no declared inputs gets no with block", func(t *testing.T) {
		dir := writeHotfixDeployStub(t)
		job := generatedJobFromDir(t, externalDeployInputGatingConfig(".github/workflows/deploy.yaml"), dir, "deploy-cdk")

		assert.NotContains(t, job, "with",
			"a local callee declaring no inputs must not receive a with: block GitHub would reject at parse")
	})

	t.Run("unreadable local-workflow external deploy gets no with block", func(t *testing.T) {
		job := generatedJobFromDir(t, externalDeployInputGatingConfig(".github/workflows/deploy.yaml"), t.TempDir(), "deploy-cdk")

		assert.NotContains(t, job, "with",
			"an unreadable local callee must not receive a with: block GitHub would reject at parse")
	})

	t.Run("cross-repo external deploy keeps the standard contract", func(t *testing.T) {
		job := generatedJobFromDir(t, externalDeployInputGatingConfig("org/satellite/.github/workflows/deploy.yaml"), "", "deploy-cdk")

		assert.Equal(t, "org/satellite/.github/workflows/deploy.yaml@main", job["uses"],
			"a cross-repo external deploy is called at the declared ref")
		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a cross-repo callee is assumed to declare the contract inputs")
		assert.Equal(t, "${{ needs.preflight.outputs.target_env }}", with["environment"])
		assert.Equal(t, "${{ needs.preflight.outputs.source_sha }}", with["sha"])
		assert.NotContains(t, with, "dry_run",
			"a cross-repo callee gets dry_run only when the manifest opts in with supports_dry_run")
	})
}

// TestPromoteGenerator_ExternalDeployJob_ThreadsDeclaredDryRun extends the
// declared-inputs rule to the external-block deploy jobs' dry_run passthrough
// (#706): deploy-<name> and deploy-<name>-prod thread the same null-safe line
// the rollback lanes use whenever the callee declares the input, through the
// shared declaredCallbackInputs set with the cross-repo fallback. The jobs'
// if: guards always skip dry runs, so the passthrough renders false whenever
// one actually runs - the same shape the standalone rollback's deploy jobs
// carry - which keeps a callee that declares dry_run required satisfied on
// every external-block call (deploy, prod, and rollback alike).
func TestPromoteGenerator_ExternalDeployJob_ThreadsDeclaredDryRun(t *testing.T) {
	t.Run("declared dry_run threads the passthrough on both jobs", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment", "sha", "dry_run")
		cfg := externalDeployInputGatingConfig(".github/workflows/deploy.yaml")

		deploy := generatedJobFromDir(t, cfg, dir, "deploy-cdk")
		with, ok := deploy["with"].(map[string]interface{})
		require.True(t, ok, "a callee declaring the contract inputs must receive a with: block")
		assert.Equal(t, "${{ github.event.inputs.dry_run == 'true' }}", with["dry_run"],
			"the external deploy job must thread the declared dry_run passthrough")

		prod := generatedJobFromDir(t, cfg, dir, "deploy-cdk-prod")
		prodWith, ok := prod["with"].(map[string]interface{})
		require.True(t, ok, "a callee declaring the contract inputs must receive a with: block")
		assert.Equal(t, "${{ github.event.inputs.dry_run == 'true' }}", prodWith["dry_run"],
			"the external prod deploy job must thread the declared dry_run passthrough")
	})

	t.Run("undeclared dry_run is not passed", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment", "sha")
		job := generatedJobFromDir(t, externalDeployInputGatingConfig(".github/workflows/deploy.yaml"), dir, "deploy-cdk")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a callee declaring the contract inputs must receive a with: block")
		assert.NotContains(t, with, "dry_run",
			"the external deploy job must not pass the dry_run input a callee does not declare")
	})

	t.Run("required dry_run generates and every external-block call carries it", func(t *testing.T) {
		// The required-no-default shape on an external-block local callee: the
		// deploy, prod, and rollback calls must all satisfy the input, or one
		// of them fails its dispatch after generation succeeds.
		dir := writeCallbackStubRequiredInputs(t, "deploy.yaml", "Deploy", map[string]bool{
			"environment": false,
			"sha":         false,
			"dry_run":     true,
		})
		content, err := NewPromoteGenerator(externalDeployInputGatingConfig(".github/workflows/deploy.yaml"), dir).Generate()
		require.NoError(t, err,
			"a required dry_run on a declaring callee is satisfied on every external-block lane and must not fail generation")

		for _, jobID := range []string{"deploy-cdk", "deploy-cdk-prod", "rollback-cdk"} {
			job := generatedJobFromContent(t, content, jobID)
			with, ok := job["with"].(map[string]interface{})
			require.Truef(t, ok, "%s must thread a with: block", jobID)
			assert.Equalf(t, "${{ github.event.inputs.dry_run == 'true' }}", with["dry_run"],
				"%s must carry the required dry_run input", jobID)
		}
	})
}
