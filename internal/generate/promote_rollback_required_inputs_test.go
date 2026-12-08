package generate

import (
	"testing"

	"github.com/stablekernel/cascade/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writePromoteDeployStubRequired writes a reusable deploy-callback workflow
// whose workflow_call inputs carry the caller-chosen required flag, returning
// the base directory the promote generator reads the callee from.
func writePromoteDeployStubRequired(t *testing.T, required map[string]bool) string {
	t.Helper()
	return writeCallbackStubRequiredInputs(t, "deploy.yaml", "Deploy", required)
}

// rollbackRequiredInputConfig is a two-environment manifest with one local
// deploy, the shape writeRollbackJobs emits a rollback-<name> job for.
func rollbackRequiredInputConfig() *config.TrunkConfig {
	return &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev", "prod"),
		Deploys: []config.DeployConfig{
			{Name: "app", Workflow: ".github/workflows/deploy.yaml"},
		},
	}
}

// TestPromoteGenerator_RollbackRejectsRequiredImageInputs guards the
// generate-time refusal for a promote rollback callee that requires
// image_tag or image_digest (#698). The rollback with: block threads neither
// input - preflight resolves no image tag for the rollback target, so the
// value the rollback lanes used to pass was a commit SHA where the callee
// declared a tag, and now nothing is passed at all (#664 tracks giving
// rollback a real source) - and GitHub rejects a reusable-workflow call that
// omits a required input, so a callee that requires either input produces a
// rollback job that can never dispatch. Generation must refuse that shape
// when (and only when) a rollback job will be emitted, which is
// writeRollbackJobs' own condition: at least one environment and at least one
// deploy, local or external-block.
func TestPromoteGenerator_RollbackRejectsRequiredImageInputs(t *testing.T) {
	t.Run("required image_tag fails when rollback jobs are emitted", func(t *testing.T) {
		dir := writePromoteDeployStubRequired(t, map[string]bool{
			"environment": false,
			"sha":         false,
			"image_tag":   true,
		})

		_, err := NewPromoteGenerator(rollbackRequiredInputConfig(), dir).Generate()
		require.Error(t, err)
		assert.Contains(t, err.Error(),
			"deploy-app requires input 'image_tag' but the promote rollback jobs have no source for it yet (#664)")
	})

	t.Run("required image_digest fails when rollback jobs are emitted", func(t *testing.T) {
		dir := writePromoteDeployStubRequired(t, map[string]bool{
			"environment":  false,
			"sha":          false,
			"image_digest": true,
		})

		_, err := NewPromoteGenerator(rollbackRequiredInputConfig(), dir).Generate()
		require.Error(t, err)
		assert.Contains(t, err.Error(),
			"deploy-app requires input 'image_digest' but the promote rollback jobs have no source for it yet (#664)")
	})

	t.Run("no environments emits no rollback job, so a required image_tag generates", func(t *testing.T) {
		// writeRollbackJobs skips emission entirely when there are no
		// environments (its needs: would reference deploy jobs that do not
		// exist), so no rollback call exists to starve of image_tag. The
		// deploy lanes are unaffected by this check either way.
		dir := writePromoteDeployStubRequired(t, map[string]bool{
			"environment": false,
			"sha":         false,
			"image_tag":   true,
		})

		cfg := rollbackRequiredInputConfig()
		cfg.Environments = config.EnvNames()

		_, err := NewPromoteGenerator(cfg, dir).Generate()
		require.NoError(t, err)
	})

	t.Run("optional image_tag generates; rollback omits it, deploy still threads it", func(t *testing.T) {
		dir := writePromoteDeployStubRequired(t, map[string]bool{
			"environment": false,
			"sha":         false,
			"image_tag":   false,
		})

		content, err := NewPromoteGenerator(rollbackRequiredInputConfig(), dir).Generate()
		require.NoError(t, err)

		// The rollback job exists, carries the contract pair, and omits the
		// optional image_tag: the callee's default applies there.
		rollback := generatedJobFromContent(t, content, "rollback-app")
		with, ok := rollback["with"].(map[string]interface{})
		require.True(t, ok, "a callee declaring the contract inputs must receive a with: block")
		assert.NotContains(t, with, "image_tag",
			"rollback has no preflight-resolved image tag to thread")

		// The deploy lane is unaffected: it still threads preflight's
		// source_image_tag because the callee declares image_tag.
		deploy := generatedJobFromContent(t, content, "deploy-app")
		deployWith, ok := deploy["with"].(map[string]interface{})
		require.True(t, ok, "the deploy job must thread a with: block")
		assert.Equal(t, "${{ needs.preflight.outputs.source_image_tag }}", deployWith["image_tag"],
			"the deploy lane keeps its image_tag source; only the rollback lane has none")
	})

	t.Run("external-block deploy with a local workflow requiring image_tag fails", func(t *testing.T) {
		// An external-block deploy may reference a workflow that lives in the
		// primary repo (.github/...); that callee is readable locally, and
		// neither its deploy jobs nor its rollback job pass image_tag, so its
		// required inputs count (#710).
		dir := writePromoteDeployStubRequired(t, map[string]bool{
			"environment": false,
			"image_tag":   true,
		})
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

		_, err := NewPromoteGenerator(cfg, dir).Generate()
		require.Error(t, err)
		assert.Contains(t, err.Error(),
			"deploy-cdk requires input 'image_tag' but the external-block deploy and rollback jobs pass only environment, sha and dry_run")
	})

	t.Run("cross-repo callee cannot be inspected, so it generates", func(t *testing.T) {
		// A cross-repo callee's workflow cannot be read locally, so its
		// required inputs are unknown; the standard contract assumed for it
		// (environment/sha/dry_run) carries no image input, so nothing is
		// refused and the contract pair threads exactly as before.
		cfg := rollbackRequiredInputConfig()
		cfg.Deploys[0].Workflow = "org/satellite/.github/workflows/deploy.yaml@v1"

		job := generatedJobFromDir(t, cfg, "", "rollback-app")
		with, ok := job["with"].(map[string]interface{})
		require.True(t, ok, "a cross-repo callee is assumed to declare the contract inputs")
		assert.NotContains(t, with, "image_tag")
	})
}

// externalBlockRequiredInputConfig is a manifest with one external-block
// deploy whose callee lives in the primary repo, so it is read locally.
func externalBlockRequiredInputConfig(envs ...string) *config.TrunkConfig {
	return &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames(envs...),
		External: []config.ExternalRepoConfig{{
			Repo: "example/satellite-cdk",
			Ref:  "main",
			Deploys: []config.ExternalDeployConfig{
				{Name: "cdk", Workflow: ".github/workflows/deploy.yaml"},
			},
		}},
	}
}

// TestPromoteGenerator_ExternalBlockRejectsUnpassableRequiredInputs guards
// #710: external-block deploy jobs pass only environment, sha and dry_run, so
// a local callee that requires any other input, an operator input such as
// cluster or an image input, must fail generation instead of producing a
// deploy call GitHub rejects at dispatch.
func TestPromoteGenerator_ExternalBlockRejectsUnpassableRequiredInputs(t *testing.T) {
	t.Run("required operator input fails, naming the deploy and the input", func(t *testing.T) {
		dir := writePromoteDeployStubRequired(t, map[string]bool{
			"environment": true,
			"sha":         true,
			"cluster":     true,
		})

		_, err := NewPromoteGenerator(externalBlockRequiredInputConfig("dev", "prod"), dir).Generate()
		require.Error(t, err)
		assert.Contains(t, err.Error(),
			"deploy-cdk requires input 'cluster' but the external-block deploy and rollback jobs pass only environment, sha and dry_run")
	})

	t.Run("deploy jobs emit without environments, so the refusal still applies", func(t *testing.T) {
		// writeExternalDeployJobs emits whenever an external block exists,
		// unlike the rollback jobs, so the check does not depend on them.
		dir := writePromoteDeployStubRequired(t, map[string]bool{"cluster": true})

		_, err := NewPromoteGenerator(externalBlockRequiredInputConfig(), dir).Generate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "deploy-cdk requires input 'cluster'")
	})

	t.Run("required contract inputs generate and are passed", func(t *testing.T) {
		dir := writePromoteDeployStubRequired(t, map[string]bool{
			"environment": true,
			"sha":         true,
			"dry_run":     true,
			"cluster":     false,
		})

		content, err := NewPromoteGenerator(externalBlockRequiredInputConfig("dev", "prod"), dir).Generate()
		require.NoError(t, err)
		for _, job := range []string{"deploy-cdk", "deploy-cdk-prod", "rollback-cdk"} {
			with, ok := generatedJobFromContent(t, content, job)["with"].(map[string]interface{})
			require.True(t, ok, "%s must pass a with: block", job)
			for _, input := range []string{"environment", "sha", "dry_run"} {
				assert.Contains(t, with, input, "%s must pass the required %s", job, input)
			}
			assert.NotContains(t, with, "cluster", "%s passes no operator inputs", job)
		}
	})

	t.Run("cross-repo callee cannot be read, so it generates", func(t *testing.T) {
		cfg := externalBlockRequiredInputConfig("dev", "prod")
		cfg.External[0].Deploys[0].Workflow = "example/satellite-cdk/.github/workflows/deploy.yaml"

		_, err := NewPromoteGenerator(cfg, t.TempDir()).Generate()
		require.NoError(t, err)
	})
}
