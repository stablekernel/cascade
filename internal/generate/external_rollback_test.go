package generate

import (
	"testing"

	"github.com/stablekernel/cascade/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// externalRollbackConfig is a primary repo with one local deploy and one
// external deploy in a satellite repo, which is the shape that produces an
// external rollback job.
func externalRollbackConfig() *config.TrunkConfig {
	return &config.TrunkConfig{
		TrunkBranch:  "master",
		Environments: config.EnvNames("dev", "test", "prod"),
		Deploys: []config.DeployConfig{
			{Name: "api", Workflow: ".github/workflows/deploy-api.yaml"},
		},
		External: []config.ExternalRepoConfig{{
			Repo: "example/cdk-infra",
			Ref:  "main",
			Deploys: []config.ExternalDeployConfig{
				{Name: "cdk", Workflow: "example/cdk-infra/.github/workflows/deploy.yaml"},
			},
		}},
	}
}

// generatedJob renders the promote workflow and returns one job's parsed body.
func generatedJob(t *testing.T, cfg *config.TrunkConfig, jobName string) map[string]interface{} {
	t.Helper()
	return generatedJobFromDir(t, cfg, "", jobName)
}

// generatedJobFromDir renders the promote workflow from a generator bound to
// baseDir and returns one job's parsed body. generatedJob is the empty-baseDir
// special case for configs whose deploy callbacks are cross-repo or absent from
// disk; a config whose local callee must be parsed for declared-input gating
// binds the generator to the directory holding the callback stub.
func generatedJobFromDir(t *testing.T, cfg *config.TrunkConfig, baseDir, jobName string) map[string]interface{} {
	t.Helper()

	content, err := NewPromoteGenerator(cfg, baseDir).Generate()
	require.NoError(t, err)

	return generatedJobFromContent(t, content, jobName)
}

// generatedJobFromContent parses an already-rendered workflow document and
// returns one job's parsed body, the single extraction shared by every
// job-lookup helper in this suite.
func generatedJobFromContent(t *testing.T, content, jobName string) map[string]interface{} {
	t.Helper()

	var wf struct {
		Jobs map[string]map[string]interface{} `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(content), &wf), "generated promote workflow must be valid YAML")

	job, ok := wf.Jobs[jobName]
	require.True(t, ok, "generated promote workflow has no %q job (jobs: %v)", jobName, jobKeys(wf.Jobs))
	return job
}

func jobKeys(jobs map[string]map[string]interface{}) []string {
	names := make([]string, 0, len(jobs))
	for n := range jobs {
		names = append(names, n)
	}
	return names
}

// TestPromoteGenerator_ExternalRollbackJob_IsWiredToRollbackSHA pins the wiring
// that carries a rollback to an external deploy: the satellite's deploy workflow
// is re-called at the SHA the target environment held before the failed promote.
//
// The existing coverage for this was assert.Contains against the whole rendered
// document, which cannot distinguish the external rollback job from any other
// job that happens to mention the same string: "rollback-cdk:" and
// "sha: ${{ needs.preflight.outputs.rollback_sha }}" both pass even if they
// appear in unrelated jobs, and both would keep passing if rollback-cdk were
// wired to the wrong SHA entirely. Parsing the document and asserting against
// the job's own body is what makes the claim falsifiable.
func TestPromoteGenerator_ExternalRollbackJob_IsWiredToRollbackSHA(t *testing.T) {
	job := generatedJob(t, externalRollbackConfig(), "rollback-cdk")

	assert.Equal(t, "Rollback cdk (external)", job["name"])

	// The rollback re-calls the satellite's own deploy workflow, pinned to the
	// external repo's declared ref.
	assert.Equal(t, "example/cdk-infra/.github/workflows/deploy.yaml@main", job["uses"],
		"external rollback must call the satellite's deploy workflow at the declared ref")

	with, ok := job["with"].(map[string]interface{})
	require.True(t, ok, "rollback-cdk must pass inputs to the satellite workflow")

	// This is the claim the deleted rollback-with-external scenario asserted in
	// its header and never checked: the external deploy receives the rollback SHA.
	assert.Equal(t, "${{ needs.preflight.outputs.rollback_sha }}", with["sha"],
		"external rollback must hand the satellite the rollback SHA, not the promoted one")
	assert.Equal(t, "${{ needs.preflight.outputs.target_env }}", with["environment"])
}

// TestPromoteGenerator_ExternalRollbackJob_GateIsComplete pins the four
// conditions that must all hold before an external rollback fires. Each is load
// bearing: dropping any one either fires a rollback that should not have (for
// example on a clean promote, or with an empty SHA that would deploy nothing) or
// rolls back a deploy that never succeeded.
func TestPromoteGenerator_ExternalRollbackJob_GateIsComplete(t *testing.T) {
	job := generatedJob(t, externalRollbackConfig(), "rollback-cdk")

	gate, ok := job["if"].(string)
	require.True(t, ok, "rollback-cdk must be gated by an if: condition")

	for _, cond := range []string{
		// Without always(), the gate never evaluates once a sibling deploy fails.
		"always()",
		// The rollback is opt-in per promote.
		"needs.preflight.outputs.rollback_on_failure == 'true'",
		// An empty rollback SHA means the env had no prior state to return to.
		"needs.preflight.outputs.rollback_sha != ''",
		// Only a deploy that actually succeeded needs undoing.
		"needs.deploy-cdk.result == 'success'",
		// The trigger: some deploy in the promote failed.
		"needs.deploy-api.result == 'failure'",
		"needs.deploy-cdk.result == 'failure'",
	} {
		assert.Contains(t, gate, cond, "rollback-cdk gate is missing a required condition")
	}

	needs, ok := job["needs"].([]interface{})
	require.True(t, ok, "rollback-cdk must declare needs")
	assert.Contains(t, needs, "preflight", "rollback-cdk reads preflight outputs, so it must need preflight")
	assert.Contains(t, needs, "deploy-cdk")
	assert.Contains(t, needs, "deploy-api")
}

// TestPromoteGenerator_RollbackJob_InputGating mirrors the hotfix deploy lanes'
// declared-input guard (#696) onto the promote rollback jobs (#698): GitHub
// Actions rejects a reusable-workflow call that passes an input the callee does
// not declare, and writeRollbackJobs threaded environment and sha
// unconditionally. Every with: input is now gated on the callee's declared
// workflow_call inputs, with the same cross-repo fallback to the standard
// callback contract (environment/sha/dry_run) the hotfix and orchestrate
// callers use, so a local callee that declares none of the contract inputs gets
// no with: block and one that declares only some of them receives those alone.
func TestPromoteGenerator_RollbackJob_InputGating(t *testing.T) {
	localDeployConfig := func() *config.TrunkConfig {
		return &config.TrunkConfig{
			TrunkBranch:  "main",
			Environments: config.EnvNames("dev", "prod"),
			Deploys: []config.DeployConfig{
				{Name: "app", Workflow: ".github/workflows/deploy.yaml"},
			},
		}
	}

	t.Run("environment only", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment")
		job := generatedJobFromDir(t, localDeployConfig(), dir, "rollback-app")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a callee declaring environment must receive a with: block")
		assert.Equal(t, "${{ needs.preflight.outputs.target_env }}", with["environment"],
			"rollback must thread the promote's target environment")
		assert.NotContains(t, with, "sha",
			"rollback must not pass the sha input a callee does not declare")
		assert.NotContains(t, with, "image_tag",
			"rollback must not pass the image_tag input a callee does not declare")
	})

	t.Run("environment and sha", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment", "sha")
		job := generatedJobFromDir(t, localDeployConfig(), dir, "rollback-app")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a callee declaring the contract inputs must receive a with: block")
		assert.Equal(t, "${{ needs.preflight.outputs.target_env }}", with["environment"])
		assert.Equal(t, "${{ needs.preflight.outputs.rollback_sha }}", with["sha"],
			"rollback must key the re-deploy on the pre-promote rollback SHA")
		assert.NotContains(t, with, "image_tag",
			"rollback must not pass the image_tag input a callee does not declare")
	})

	t.Run("declared image_tag is not threaded on rollback", func(t *testing.T) {
		// On the deploy paths image_tag carries the promoted artifact's
		// version (preflight's source_image_tag). Preflight resolves no image
		// tag for the rollback target: rollback_sha and changelog_base_sha are
		// both the target env's pre-promote commit SHA, not an artifact tag.
		// Threading either as image_tag would hand the callee a SHA where it
		// declared a tag, so the declared input is left out entirely and the
		// rollback redeploys by sha alone.
		dir := writeHotfixDeployStub(t, "environment", "sha", "image_tag")
		job := generatedJobFromDir(t, localDeployConfig(), dir, "rollback-app")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a callee declaring the contract inputs must receive a with: block")
		assert.Equal(t, "${{ needs.preflight.outputs.rollback_sha }}", with["sha"])
		assert.NotContains(t, with, "image_tag",
			"rollback has no preflight-resolved image tag to thread; a commit SHA is not a tag")
	})

	t.Run("no declared inputs means no with block", func(t *testing.T) {
		dir := writeHotfixDeployStub(t)
		job := generatedJobFromDir(t, localDeployConfig(), dir, "rollback-app")

		// Assert the key is absent outright: a bare "with:" header with no
		// entries would parse as nil and slip past a map type assertion.
		assert.NotContains(t, job, "with",
			"a callee declaring no inputs must not receive a with: block GitHub would reject at parse")
	})

	t.Run("unreadable local callee emits no with block", func(t *testing.T) {
		// No deploy.yaml exists under the base directory, so the callee's
		// inputs cannot be discovered and nothing is threaded.
		job := generatedJobFromDir(t, localDeployConfig(), t.TempDir(), "rollback-app")

		assert.NotContains(t, job, "with",
			"an unreadable local callee must not receive a with: block GitHub would reject at parse")
	})

	t.Run("external-block deploy with a local workflow keeps the local gating", func(t *testing.T) {
		// An external-block deploy may reference a workflow that lives in the
		// primary repo (.github/...); that callee is readable locally, so its
		// declared inputs gate the with: block rather than the cross-repo
		// contract fallback.
		dir := writeHotfixDeployStub(t, "environment")
		cfg := &config.TrunkConfig{
			TrunkBranch:  "main",
			Environments: config.EnvNames("dev", "prod"),
			External: []config.ExternalRepoConfig{{
				Repo: "example/satellite-cdk",
				Ref:  "main",
				Deploys: []config.ExternalDeployConfig{
					{Name: "cdk", Workflow: ".github/workflows/deploy.yaml"},
				},
			}},
		}
		job := generatedJobFromDir(t, cfg, dir, "rollback-cdk")

		assert.Equal(t, "./.github/workflows/deploy.yaml", job["uses"],
			"an external-block deploy with a local workflow path calls it as a local reusable workflow")
		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "the local callee declares environment, so a with: block is emitted")
		assert.Equal(t, "${{ needs.preflight.outputs.target_env }}", with["environment"])
		assert.NotContains(t, with, "sha",
			"the local callee does not declare sha, so the with: block must not pass it")
	})

	t.Run("cross-repo callee falls back to the standard contract", func(t *testing.T) {
		cfg := localDeployConfig()
		cfg.Deploys[0].Workflow = "org/satellite/.github/workflows/deploy.yaml@v1"
		job := generatedJobFromDir(t, cfg, "", "rollback-app")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a cross-repo callee is assumed to declare the contract inputs")
		assert.Equal(t, "${{ needs.preflight.outputs.target_env }}", with["environment"])
		assert.Equal(t, "${{ needs.preflight.outputs.rollback_sha }}", with["sha"])
	})
}

// TestPromoteGenerator_RollbackJob_ThreadsDeclaredDryRun guards the rollback
// half of the dry_run validation/emission agreement (#706): a callee that
// declares dry_run - required or optional - receives the same null-safe
// passthrough on the rollback jobs that the deploy jobs thread, so a required
// dry_run no longer passes generation only to starve the rollback call at
// dispatch (the shape where promote's required-input exemption counted the
// deploy lanes' passthrough while the rollback with: block carried none). The
// passthrough follows the callee's declared workflow_call inputs through the
// shared declaredCallbackInputs rule - the same line the hotfix rollback lanes
// thread - so an undeclared dry_run is never passed, and a cross-repo callee is
// assumed to declare it under the standard contract.
func TestPromoteGenerator_RollbackJob_ThreadsDeclaredDryRun(t *testing.T) {
	t.Run("declared dry_run threads the passthrough", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment", "sha", "dry_run")
		job := generatedJobFromDir(t, rollbackRequiredInputConfig(), dir, "rollback-app")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a callee declaring the contract inputs must receive a with: block")
		assert.Equal(t, "${{ github.event.inputs.dry_run == 'true' }}", with["dry_run"],
			"a declaring callee must receive the same null-safe dry_run passthrough on the rollback lane")
	})

	t.Run("undeclared dry_run is not passed", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment", "sha")
		job := generatedJobFromDir(t, rollbackRequiredInputConfig(), dir, "rollback-app")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a callee declaring the contract inputs must receive a with: block")
		assert.NotContains(t, with, "dry_run",
			"the rollback job must not pass the dry_run input a callee does not declare")
	})

	t.Run("cross-repo callee falls back to the standard contract", func(t *testing.T) {
		cfg := rollbackRequiredInputConfig()
		cfg.Deploys[0].Workflow = "org/satellite/.github/workflows/deploy.yaml@v1"
		job := generatedJobFromDir(t, cfg, "", "rollback-app")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a cross-repo callee is assumed to declare the contract inputs")
		assert.NotContains(t, with, "dry_run",
			"a cross-repo callee gets dry_run only when the manifest opts in with supports_dry_run")
	})

	t.Run("cross-repo callee opted in with supports_dry_run receives dry_run", func(t *testing.T) {
		cfg := rollbackRequiredInputConfig()
		cfg.Deploys[0].Workflow = "org/satellite/.github/workflows/deploy.yaml@v1"
		cfg.Deploys[0].SupportsDryRun = true
		job := generatedJobFromDir(t, cfg, "", "rollback-app")

		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a cross-repo callee is assumed to declare the contract inputs")
		assert.Equal(t, "${{ github.event.inputs.dry_run == 'true' }}", with["dry_run"],
			"a cross-repo callee is assumed to declare dry_run and receives the passthrough")
	})

	t.Run("required dry_run generates and the rollback call carries it", func(t *testing.T) {
		// The site-4 regression: a callee that declares dry_run required with
		// no default passes promote's required-input validation through the
		// dry_run exemption, so the rollback with: block must satisfy the
		// input too - previously the exemption was backed only by the deploy
		// lanes' passthrough, and the rollback call failed its dispatch.
		dir := writePromoteDeployStubRequired(t, map[string]bool{
			"environment": false,
			"sha":         false,
			"dry_run":     true,
		})
		content, err := NewPromoteGenerator(rollbackRequiredInputConfig(), dir).Generate()
		require.NoError(t, err,
			"a required dry_run on a declaring callee is satisfied on every promote lane and must not fail generation")

		rollback := generatedJobFromContent(t, content, "rollback-app")
		with, ok := rollback["with"].(map[string]interface{})
		require.True(t, ok, "the rollback job must thread a with: block")
		assert.Equal(t, "${{ github.event.inputs.dry_run == 'true' }}", with["dry_run"],
			"the rollback call must carry the required dry_run input")

		deploy := generatedJobFromContent(t, content, "deploy-app")
		deployWith, ok := deploy["with"].(map[string]interface{})
		require.True(t, ok, "the deploy job must thread a with: block")
		assert.Equal(t, "${{ github.event.inputs.dry_run == 'true' }}", deployWith["dry_run"],
			"the deploy job keeps its own passthrough; the fix adds the rollback lane's")
	})
}
