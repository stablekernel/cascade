package generate

import (
	"strings"
	"testing"

	"github.com/stablekernel/cascade/internal/config"
	"github.com/stretchr/testify/assert"
)

// hasWarningLike reports whether any warning in the list contains every given
// fragment, so a test can assert one specific warning fired without coupling
// to the whole list (Validate appends several unrelated notes).
func hasWarningLike(warnings []string, fragments ...string) bool {
outer:
	for _, w := range warnings {
		for _, frag := range fragments {
			if !strings.Contains(w, frag) {
				continue outer
			}
		}
		return true
	}
	return false
}

// hazardDeployCfg returns a two-environment manifest with one local deploy,
// the shape both rollback lanes call, with the caller-chosen supports_dry_run.
func hazardDeployCfg(supportsDryRun bool) *config.TrunkConfig {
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

// TestGenerator_Validate_WarnsOnDryRunOptInWithoutDeclaredInput guards the
// dry_run hazard warning (#706): a callback that opts into dry-run emulation
// (supports_dry_run) while its local workflow does not declare the dry_run
// input can never receive the signal - GitHub rejects an undeclared input, so
// the passthrough stays silent - and a dry-run dispatch runs it exactly like a
// real one. The warning names the callback and its workflow and says what to
// do; a declaring callee, a cross-repo callee (the standard contract assumes
// it declares dry_run), and an undeclaring callee that never opted in all
// stay silent.
func TestGenerator_Validate_WarnsOnDryRunOptInWithoutDeclaredInput(t *testing.T) {
	t.Run("opted-in deploy without declared dry_run warns", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment", "sha")
		warnings := NewGenerator(hazardDeployCfg(true), dir).Validate()

		assert.True(t, hasWarningLike(warnings,
			"deploy app", "supports_dry_run", "does not declare a dry_run input"),
			"expected a dry_run opt-in warning naming the deploy and its undeclared input, got: %v", warnings)
	})

	t.Run("opted-in validate without declared dry_run warns", func(t *testing.T) {
		dir := t.TempDir()
		writeHotfixCallbackStub(t, dir, "validate.yaml", "environment")
		cfg := &config.TrunkConfig{
			TrunkBranch:  "main",
			Environments: config.EnvNames("dev", "prod"),
			Validate: &config.ValidateConfig{
				Workflow:       ".github/workflows/validate.yaml",
				SupportsDryRun: boolPtr(true),
			},
		}

		warnings := NewGenerator(cfg, dir).Validate()

		assert.True(t, hasWarningLike(warnings,
			"validate", "supports_dry_run", "does not declare a dry_run input"),
			"expected a dry_run opt-in warning naming the validate callback, got: %v", warnings)
	})

	t.Run("declaring callee stays silent", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment", "sha", "dry_run")
		warnings := NewGenerator(hazardDeployCfg(true), dir).Validate()

		assert.False(t, hasWarningLike(warnings, "does not declare a dry_run input"),
			"a callee that declares dry_run has no hazard, got: %v", warnings)
	})

	t.Run("cross-repo callee stays silent", func(t *testing.T) {
		cfg := hazardDeployCfg(true)
		cfg.Deploys[0].Workflow = "org/satellite/.github/workflows/deploy.yaml@v1"

		warnings := NewGenerator(cfg, "").Validate()

		assert.False(t, hasWarningLike(warnings, "does not declare a dry_run input"),
			"a cross-repo callee is assumed to declare the contract inputs, got: %v", warnings)
	})

	t.Run("undeclaring callee that never opted in stays silent", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment")
		warnings := NewGenerator(hazardDeployCfg(false), dir).Validate()

		assert.False(t, hasWarningLike(warnings, "does not declare a dry_run input"),
			"the hazard is the opt-in the callee cannot honor, not the absent declaration alone, got: %v", warnings)
	})
}

// TestGenerator_Validate_WarnsOnRollbackLaneWithoutDeclaredSha guards the
// rollback-sha hazard warning (#706): a deploy callback whose local workflow
// does not declare the sha input cannot receive the rollback target SHA - the
// rollback with: blocks gate on the callee's declared inputs - so the promote
// rollback jobs and the standalone rollback workflow re-invoke it with the
// environment alone and the callee redeploys whatever ref its own logic
// resolves. A declaring callee and a cross-repo callee stay silent, and no
// warning fires when no rollback lane exists (zero environments). An
// external-block deploy whose workflow lives in the primary repo gets a
// promote rollback job, so it warns on the same shape.
func TestGenerator_Validate_WarnsOnRollbackLaneWithoutDeclaredSha(t *testing.T) {
	t.Run("local deploy without declared sha warns", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment", "dry_run")
		warnings := NewGenerator(hazardDeployCfg(false), dir).Validate()

		assert.True(t, hasWarningLike(warnings,
			"deploy app", "does not declare a sha input", "rollback"),
			"expected a rollback-sha warning naming the deploy and the rollback lanes, got: %v", warnings)
	})

	t.Run("declaring callee stays silent", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment", "sha")
		warnings := NewGenerator(hazardDeployCfg(false), dir).Validate()

		assert.False(t, hasWarningLike(warnings, "does not declare a sha input"),
			"a callee that declares sha can be keyed to the rollback target, got: %v", warnings)
	})

	t.Run("cross-repo callee stays silent", func(t *testing.T) {
		cfg := hazardDeployCfg(false)
		cfg.Deploys[0].Workflow = "org/satellite/.github/workflows/deploy.yaml@v1"

		warnings := NewGenerator(cfg, "").Validate()

		assert.False(t, hasWarningLike(warnings, "does not declare a sha input"),
			"a cross-repo callee is assumed to declare the contract inputs, got: %v", warnings)
	})

	t.Run("zero environments stays silent", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment")
		cfg := hazardDeployCfg(false)
		cfg.Environments = config.EnvNames()

		warnings := NewGenerator(cfg, dir).Validate()

		assert.False(t, hasWarningLike(warnings, "does not declare a sha input"),
			"with no environments no rollback lane calls the deploy, got: %v", warnings)
	})

	t.Run("external-block local workflow without declared sha warns", func(t *testing.T) {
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

		warnings := NewGenerator(cfg, dir).Validate()

		assert.True(t, hasWarningLike(warnings,
			"deploy cdk", "does not declare a sha input", "rollback"),
			"an external-block local callee gets a promote rollback job, so the hazard applies, got: %v", warnings)
	})

	t.Run("external-block cross-repo workflow stays silent", func(t *testing.T) {
		cfg := &config.TrunkConfig{
			TrunkBranch:  "main",
			Environments: config.EnvNames("dev", "prod"),
			External: []config.ExternalRepoConfig{{
				Repo: "example/satellite-cdk",
				Ref:  "main",
				Deploys: []config.ExternalDeployConfig{
					{Name: "cdk", Workflow: "example/satellite-cdk/.github/workflows/deploy.yaml"},
				},
			}},
		}

		warnings := NewGenerator(cfg, "").Validate()

		assert.False(t, hasWarningLike(warnings, "does not declare a sha input"),
			"a cross-repo external-block callee is assumed to declare the contract inputs, got: %v", warnings)
	})
}
