package promote

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/stablekernel/cascade/internal/config"
)

// deployOnlyRefusalHarness builds a disabled manifest (optionally with local
// deploy callbacks and seeded state), runs the preflight with the handshake
// flag, and returns the Run result or error. state seeds every declared env
// with the given revision triple; pass a map missing an environment to model
// a virgin target.
func deployOnlyRefusalHarness(t *testing.T, modify func(*config.TrunkConfig), force, rollbackOnFailure bool, state map[string]*config.EnvState) (*PreflightResult, error) {
	t.Helper()
	if state == nil {
		state = map[string]*config.EnvState{
			"dev":  {SHA: "1010", Version: "v1.0.0-rc.2"},
			"test": {SHA: "1111", Version: "v1.0.0-rc.1"},
			"prod": {SHA: "1212", Version: "v1.0.0-rc.0"},
		}
	}
	configPath := disabledReleaseManifestWithDeploys(t, []string{"dev", "test", "prod"}, state, []string{"app"})
	cicd, err := config.ParseManifestFile(configPath, "ci")
	require.NoError(t, err)
	if modify != nil {
		modify(cicd.Config)
	}
	pf := NewPreflighter(PreflighterOptions{
		Config:              cicd,
		Mode:                ModeDefault,
		Force:               force,
		RollbackOnFailure:   rollbackOnFailure,
		RequireDeployOnlyV1: true,
	}, WithExecutableHash(func() (string, error) { return "cli-hash-1", nil }))
	return pf.Run()
}

// TestPreflight_DeployOnlyHandshake_RefusesExternalDeployLanes proves the
// runtime refusal of external deploy lanes: the deploy-only graph binds every
// hop to a local pair with its own revision and rollback identity, which the
// external config does not carry, so the preflight refuses before planning
// any callback. An external block with no deploy lanes is not a deploy
// source: the handshake accepts it.
func TestPreflight_DeployOnlyHandshake_RefusesExternalDeployLanes(t *testing.T) {
	_, err := deployOnlyRefusalHarness(t, func(c *config.TrunkConfig) {
		c.External = []config.ExternalRepoConfig{{Repo: "org/infra", Deploys: []config.ExternalDeployConfig{{Name: "cdk"}}}}
	}, false, true, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "external deploy lanes")

	_, err = deployOnlyRefusalHarness(t, func(c *config.TrunkConfig) {
		c.External = []config.ExternalRepoConfig{{Repo: "org/infra"}}
	}, false, true, nil)
	require.NoError(t, err)
}

// TestPreflight_DeployOnlyHandshake_RefusesForce proves force has no sound
// per-hop representation: the plan sequences its hops behind barriers a
// failure blocks, so a forced run is refused instead of skipping a failed
// hop's barrier.
func TestPreflight_DeployOnlyHandshake_RefusesForce(t *testing.T) {
	_, err := deployOnlyRefusalHarness(t, nil, true, true, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "--force")
}

// TestPreflight_DeployOnlyHandshake_RefusesRolloutStrategy proves a rollout
// strategy (matrix-only fail-fast/max-parallel semantics) is refused, while a
// default-valued rollout block is a no-op and stays allowed.
func TestPreflight_DeployOnlyHandshake_RefusesRolloutStrategy(t *testing.T) {
	mp := 2
	_, err := deployOnlyRefusalHarness(t, func(c *config.TrunkConfig) {
		c.Deploys[0].Rollout = &config.RolloutConfig{MaxParallel: mp}
	}, false, true, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "rollout strategy")

	ff := true
	_, err = deployOnlyRefusalHarness(t, func(c *config.TrunkConfig) {
		c.Deploys[0].Rollout = &config.RolloutConfig{FailFast: &ff}
	}, false, true, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "rollout strategy")

	_, err = deployOnlyRefusalHarness(t, func(c *config.TrunkConfig) {
		c.Deploys[0].Rollout = &config.RolloutConfig{}
	}, false, true, nil)
	require.NoError(t, err)
}

// TestPreflight_DeployOnlyHandshake_RefusesAmbiguousIdentifiers proves two
// deploys (or environments) that fold to the same env var key are refused
// before planning: their result variables would collide.
func TestPreflight_DeployOnlyHandshake_RefusesAmbiguousIdentifiers(t *testing.T) {
	_, err := deployOnlyRefusalHarness(t, func(c *config.TrunkConfig) {
		c.Deploys[0].Name = "app-b"
		c.Deploys[0].Workflow = ".github/workflows/deploy-app-b.yaml"
		c.Deploys = append(c.Deploys, config.DeployConfig{
			Name:     "app_b",
			Workflow: ".github/workflows/deploy-app_b.yaml",
			Triggers: []string{"src/**"},
		})
	}, false, true, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "is ambiguous")

	_, err = deployOnlyRefusalHarness(t, func(c *config.TrunkConfig) {
		c.Environments = config.EnvNames("dev", "x-y", "x_y")
	}, false, true, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "is ambiguous")
}

// TestPreflight_DeployOnlyHandshake_RefusesComposedPairKeyCollision proves
// the runtime refusal of two (deploy, destination) pairs whose
// independently distinct keys compose the same result variable: deploy
// "api" in "b--c" and deploy "api--b" in "c" both fold to API__B__C, so the
// pairs would share one DEPLOY_RESULT and one rollback key. The refusal
// fires before any callback is planned; the same pairs over unambiguous
// destinations plan cleanly.
func TestPreflight_DeployOnlyHandshake_RefusesComposedPairKeyCollision(t *testing.T) {
	_, err := deployOnlyRefusalHarness(t, func(c *config.TrunkConfig) {
		c.Deploys[0].Name = "api"
		c.Deploys[0].Workflow = ".github/workflows/deploy-api.yaml"
		c.Deploys = append(c.Deploys, config.DeployConfig{
			Name: "api--b", Workflow: ".github/workflows/deploy-api--b.yaml", Triggers: []string{"src/**"},
		})
		c.Environments = config.EnvNames("dev", "b--c", "c")
	}, false, true, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "API__B__C")

	_, err = deployOnlyRefusalHarness(t, func(c *config.TrunkConfig) {
		c.Deploys[0].Name = "api"
		c.Deploys[0].Workflow = ".github/workflows/deploy-api.yaml"
		c.Deploys = append(c.Deploys, config.DeployConfig{
			Name: "api--b", Workflow: ".github/workflows/deploy-api--b.yaml", Triggers: []string{"src/**"},
		})
		c.Environments = config.EnvNames("dev", "b", "c")
	}, false, true, map[string]*config.EnvState{
		"dev": {SHA: "1010", Version: "v1.0.0-rc.2"},
		"b":   {SHA: "1111", Version: "v1.0.0-rc.1"},
		"c":   {SHA: "1212", Version: "v1.0.0-rc.0"},
	})
	require.NoError(t, err)
}

// TestPreflight_DeployOnlyHandshake_RefusesReservedOverrides proves an
// operator-wired environment or sha input is refused: it would override the
// per-hop identity the graph binds with one static value on every hop.
func TestPreflight_DeployOnlyHandshake_RefusesReservedOverrides(t *testing.T) {
	for _, reserved := range []string{"environment", "sha"} {
		_, err := deployOnlyRefusalHarness(t, func(c *config.TrunkConfig) {
			c.Deploys[0].Inputs = map[string]interface{}{reserved: "static"}
		}, false, true, nil)
		require.Error(t, err, reserved)
		require.Contains(t, err.Error(), "would override the per-hop", reserved)
	}
}

// TestPreflight_DeployOnlyHandshake_RefusesRollbackRequiredVirginPair proves
// an operator requesting rollback-on-failure over a planned pair with no
// recorded pre-operation revision is refused with the explicit opt-out,
// instead of the graph silently skipping the rollback. With rollback
// explicitly off the same virgin pair plans cleanly.
func TestPreflight_DeployOnlyHandshake_RefusesRollbackRequiredVirginPair(t *testing.T) {
	virgin := map[string]*config.EnvState{
		"dev":  {SHA: "1010", Version: "v1.0.0-rc.2"},
		"test": {SHA: "1111", Version: "v1.0.0-rc.1"},
	}
	_, err := deployOnlyRefusalHarness(t, nil, false, true, virgin)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no recorded pre-operation revision")
	require.Contains(t, err.Error(), "rollback_on_failure=false")

	result, err := deployOnlyRefusalHarness(t, nil, false, false, virgin)
	require.NoError(t, err)
	require.True(t, result.DeployOnlyV1)
}

// blockedFinalizer builds an acknowledged finalize over configPath with the
// given promotions and pair results.
func blockedFinalizer(t *testing.T, configPath string, promotions []EnvPromotion, results map[string]map[string]string) (*Finalizer, string) {
	t.Helper()
	result := mustDeployOnlyResult(t, configPath, promotions)
	digest, err := planDigest(result, readManifestState(t, configPath).Config)
	require.NoError(t, err)
	fin, err := NewFinalizer(configPath, result.FinalEnv)
	require.NoError(t, err)
	fin.SetActor("test-actor")
	fin.EnableDeployOnlyV1(digest, mustTestCLIHash(t))
	fin.SetPromotionResult(result)
	for env, deploys := range results {
		for deploy, conclusion := range deploys {
			fin.SetPairResult(env, deploy, conclusion)
		}
	}
	return fin, digest
}

// TestFinalize_DeployOnly_BlockedPairHoldsPointer proves a blocked pair —
// selected by the plan but never run because an earlier hop's barrier
// withheld continue — is a recognized conclusion: it holds the environment
// pointer, records nothing, and the run reports failure instead of success.
func TestFinalize_DeployOnly_BlockedPairHoldsPointer(t *testing.T) {
	configPath := disabledReleaseManifestWithDeploys(t,
		[]string{"dev", "test", "prod"},
		map[string]*config.EnvState{
			"dev":  {SHA: "1010", Version: "v1.0.0-rc.2"},
			"test": {SHA: "1111", Version: "v1.0.0-rc.1"},
			"prod": {SHA: "1212", Version: "v1.0.0-rc.0"},
		},
		[]string{"app"})

	promotions := []EnvPromotion{
		{Environment: "test", SourceEnv: "dev", SHA: "1010", Version: "v1.0.0-rc.2", NeedsDeploy: true,
			ExpectedDeploys: []string{"app"}, RollbackSHA: "1111"},
		{Environment: "prod", SourceEnv: "test", SHA: "1111", Version: "v1.0.0-rc.1", NeedsDeploy: true,
			ExpectedDeploys: []string{"app"}, RollbackSHA: "1212"},
	}

	// A failed first hop and a blocked second hop: the run fails on the
	// failed hop and both pointers are held.
	fin, _ := blockedFinalizer(t, configPath, promotions, map[string]map[string]string{
		"test": {"app": "failure"},
		"prod": {"app": "blocked"},
	})
	err := fin.Run()
	require.Error(t, err)
	require.Contains(t, err.Error(), "the promotion did not fully succeed")
	state := readManifestState(t, configPath)
	require.Equal(t, "1111", state.State["test"].SHA, "the failed hop holds the pointer")
	require.Equal(t, "1212", state.State["prod"].SHA, "the blocked hop holds the pointer")
	require.NotContains(t, state.State["prod"].Deploys, "app", "a blocked pair records nothing")

	// A succeeded first hop and a blocked second hop: the proven success is
	// recorded, the blocked pointer is held, and the run still fails.
	configPath2 := disabledReleaseManifestWithDeploys(t,
		[]string{"dev", "test", "prod"},
		map[string]*config.EnvState{
			"dev":  {SHA: "1010", Version: "v1.0.0-rc.2"},
			"test": {SHA: "1111", Version: "v1.0.0-rc.1"},
			"prod": {SHA: "1212", Version: "v1.0.0-rc.0"},
		},
		[]string{"app"})
	fin2, _ := blockedFinalizer(t, configPath2, promotions, map[string]map[string]string{
		"test": {"app": "success"},
		"prod": {"app": "blocked"},
	})
	require.Error(t, fin2.Run())
	state2 := readManifestState(t, configPath2)
	require.Equal(t, "1010", state2.State["test"].SHA, "the succeeded hop records its revision")
	require.Equal(t, "1212", state2.State["prod"].SHA, "the blocked hop still holds its pointer")
	require.NotContains(t, state2.State["prod"].Deploys, "app")
}
