package generate

import (
	"testing"

	"github.com/stablekernel/cascade/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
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
		// primary repo (.github/...); that callee is readable locally and
		// gets a rollback job like any other, so its required inputs count.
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
			"deploy-cdk requires input 'image_tag' but the promote rollback jobs have no source for it yet (#664)")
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

// generatedJobFromContent parses an already-rendered workflow document and
// returns one job's body, the content-level counterpart of generatedJobFromDir.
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
