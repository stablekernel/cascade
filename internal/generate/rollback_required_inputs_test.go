package generate

import (
	"testing"

	"github.com/stablekernel/cascade/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// standaloneRollbackConfig is a two-environment manifest, the smallest shape
// that emits the standalone rollback workflow, with one local deploy.
func standaloneRollbackConfig() *config.TrunkConfig {
	return &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev", "prod"),
		Deploys: []config.DeployConfig{
			{Name: "app", Workflow: ".github/workflows/deploy.yaml"},
		},
	}
}

// TestRollbackGenerator_RejectsUnpassableRequiredInputs guards #710: the
// standalone rollback workflow's deploy jobs pass only environment, sha and
// dry_run, so a callee that requires any other input must fail generation
// instead of producing a rollback call GitHub rejects at dispatch. Before
// #710 this lane had no required-input check at all.
func TestRollbackGenerator_RejectsUnpassableRequiredInputs(t *testing.T) {
	t.Run("required image_tag fails", func(t *testing.T) {
		dir := writePromoteDeployStubRequired(t, map[string]bool{
			"environment": true,
			"image_tag":   true,
		})

		_, err := NewRollbackGenerator(standaloneRollbackConfig(), dir).Generate()
		require.Error(t, err)
		assert.Contains(t, err.Error(),
			"deploy-app requires input 'image_tag' but the rollback workflow's deploy jobs pass only environment, sha and dry_run")
	})

	t.Run("required operator input fails even when the manifest declares it", func(t *testing.T) {
		// The rollback deploy jobs never thread the deploy's inputs: values,
		// so declaring the input in the manifest does not supply it here.
		dir := writePromoteDeployStubRequired(t, map[string]bool{"cluster": true})
		cfg := standaloneRollbackConfig()
		cfg.Deploys[0].Inputs = map[string]interface{}{"cluster": "blue"}

		_, err := NewRollbackGenerator(cfg, dir).Generate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "deploy-app requires input 'cluster'")
	})

	t.Run("every unpassable input is named in one error", func(t *testing.T) {
		dir := writePromoteDeployStubRequired(t, map[string]bool{
			"cluster":      true,
			"image_digest": true,
		})

		_, err := NewRollbackGenerator(standaloneRollbackConfig(), dir).Generate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "requires input 'cluster'")
		assert.Contains(t, err.Error(), "requires input 'image_digest'")
	})

	t.Run("required contract inputs generate and are passed", func(t *testing.T) {
		dir := writePromoteDeployStubRequired(t, map[string]bool{
			"environment": true,
			"sha":         true,
			"dry_run":     true,
			"image_tag":   false,
		})

		content, err := NewRollbackGenerator(standaloneRollbackConfig(), dir).Generate()
		require.NoError(t, err)
		with, ok := generatedJobFromContent(t, content, "deploy-app")["with"].(map[string]interface{})
		require.True(t, ok, "the rollback deploy job must pass a with: block")
		for _, input := range []string{"environment", "sha", "dry_run"} {
			assert.Contains(t, with, input)
		}
		assert.NotContains(t, with, "image_tag")
	})

	t.Run("no environments emits no deploy job, so nothing is refused", func(t *testing.T) {
		dir := writePromoteDeployStubRequired(t, map[string]bool{"cluster": true})
		cfg := standaloneRollbackConfig()
		cfg.Environments = config.EnvNames()

		_, err := NewRollbackGenerator(cfg, dir).Generate()
		require.NoError(t, err)
	})

	t.Run("cross-repo callee cannot be read, so it generates", func(t *testing.T) {
		cfg := standaloneRollbackConfig()
		cfg.Deploys[0].Workflow = "org/satellite/.github/workflows/deploy.yaml@v1"

		_, err := NewRollbackGenerator(cfg, t.TempDir()).Generate()
		require.NoError(t, err)
	})
}
