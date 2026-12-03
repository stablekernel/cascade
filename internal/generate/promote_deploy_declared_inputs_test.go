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
		assert.Equal(t, "${{ github.event.inputs.dry_run == 'true' }}", with["dry_run"],
			"a cross-repo callee is assumed to declare dry_run and receives the passthrough")
	})
}
