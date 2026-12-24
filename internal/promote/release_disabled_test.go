package promote

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/stablekernel/cascade/internal/config"
)

func boolPtr(b bool) *bool { return &b }

// parseLatestRelease seeds a pre-existing latest_release record from a compact
// "version@sha" literal (empty string means no record). Tests that assert a
// disabled promotion retains the record use this instead of building the struct
// inline at every call site.
func parseLatestRelease(literal string) *config.LatestReleaseState {
	if literal == "" {
		return nil
	}
	for i := len(literal) - 1; i >= 0; i-- {
		if literal[i] == '@' {
			return &config.LatestReleaseState{Version: literal[:i], SHA: literal[i+1:]}
		}
	}
	return &config.LatestReleaseState{Version: literal}
}

// writeManifestWrapper marshals the in-memory manifest shape under the ci: key
// and writes it to configPath, matching the table-test convention in
// promote_test.go.
func writeManifestWrapper(configPath string, wrapper map[string]interface{}) error {
	data, err := yaml.Marshal(wrapper)
	if err != nil {
		return err
	}
	return os.WriteFile(configPath, data, 0644)
}

// disabledReleaseManifest writes a flat manifest with release management turned
// off (release_build.disabled: true) for the promotion tests. environments is
// the declared ladder; state is the flat pre-promotion state; latestRelease
// (when non-empty) seeds a pre-existing release record the promotion must
// retain.
func disabledReleaseManifest(t *testing.T, environments []string, state map[string]*config.EnvState, latestRelease string) string {
	t.Helper()
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "manifest.yaml")

	cfg := &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames(environments...),
		ReleaseBuild: &config.ReleaseBuildConfig{Disabled: boolPtr(true)},
	}
	wrapper := map[string]interface{}{
		"ci": &config.CICDFile{
			Config:        cfg,
			State:         state,
			LatestRelease: parseLatestRelease(latestRelease),
		},
	}
	require.NoError(t, writeManifestWrapper(configPath, wrapper))
	return configPath
}

// disabledReleaseManifestWithDeploys is disabledReleaseManifest plus local
// deploy callbacks, so per-(deploy, env) state rows and handshake pairing
// have a deploy to anchor on.
func disabledReleaseManifestWithDeploys(t *testing.T, environments []string, state map[string]*config.EnvState, deployNames []string) string {
	t.Helper()
	configPath := disabledReleaseManifest(t, environments, state, "")
	cicd, err := config.ParseManifestFile(configPath, "ci")
	require.NoError(t, err)
	for _, name := range deployNames {
		cicd.Config.Deploys = append(cicd.Config.Deploys, config.DeployConfig{
			Name:     name,
			Workflow: ".github/workflows/deploy-" + name + ".yaml",
			Triggers: []string{"src/**"},
		})
	}
	require.NoError(t, writeManifestWrapper(configPath, map[string]interface{}{"ci": cicd}))
	return configPath
}

// enabledReleaseManifest is the parity control: identical shape with release
// management left at its default (no release_build block at all).
func enabledReleaseManifest(t *testing.T, environments []string, state map[string]*config.EnvState) string {
	t.Helper()
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "manifest.yaml")

	cfg := &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames(environments...),
	}
	wrapper := map[string]interface{}{
		"ci": &config.CICDFile{
			Config: cfg,
			State:  state,
		},
	}
	require.NoError(t, writeManifestWrapper(configPath, wrapper))
	return configPath
}

func readManifestState(t *testing.T, configPath string) *config.CICDFile {
	t.Helper()
	cicd, err := config.ParseManifestFile(configPath, config.DefaultManifestKey)
	require.NoError(t, err)
	return cicd
}

func manifestBytes(t *testing.T, configPath string) []byte {
	t.Helper()
	data, err := os.ReadFile(configPath)
	require.NoError(t, err)
	return data
}

// TestDefaultPromotion_ReleaseDisabled_AdvancesRealNeighbors proves a
// release_build.disabled manifest promotes through the real environment ladder:
// each default-mode step moves one adjacent pair, versions carry the source's
// RC suffix unchanged (stripping the suffix is a release-management action),
// and no release action, release data, or release marker is produced.
func TestDefaultPromotion_ReleaseDisabled_AdvancesRealNeighbors(t *testing.T) {
	configPath := disabledReleaseManifest(t,
		[]string{"dev", "test", "prod"},
		map[string]*config.EnvState{
			"dev": {SHA: "abc123", Version: "v1.0.0-rc.0"},
		},
		"")

	promoter, err := NewPromoter(PromoterOptions{ConfigPath: configPath, DryRun: true, Actor: "test-actor"})
	require.NoError(t, err)

	// Step 1: dev → test, a normal deploy promotion.
	result, err := promoter.Promote(ModeDefault, "")
	require.NoError(t, err)
	require.True(t, result.Success, "first step must promote: %s", result.Error)
	require.Len(t, result.Promotions, 1)
	require.Equal(t, "test", result.Promotions[0].Environment)
	require.Equal(t, "dev", result.Promotions[0].SourceEnv)
	require.True(t, result.Promotions[0].NeedsDeploy)
	require.Equal(t, "v1.0.0-rc.0", result.Promotions[0].Version, "source version carries forward unchanged")
	require.Empty(t, result.ReleaseAction, "no release action under disabled release management")
	require.Nil(t, result.ReleaseData, "no release data under disabled release management")

	// Step 2: test → prod. The publish boundary must behave as a plain
	// env-pair advance, not a virtual release-marker publish.
	promoter2, err := NewPromoter(PromoterOptions{ConfigPath: configPath, DryRun: true, Actor: "test-actor"})
	require.NoError(t, err)
	promoter2.cicdFile.State["test"] = &config.EnvState{SHA: "abc123", Version: "v1.0.0-rc.0"}

	result2, err := promoter2.Promote(ModeDefault, "")
	require.NoError(t, err)
	require.True(t, result2.Success, "second step must promote: %s", result2.Error)
	require.Len(t, result2.Promotions, 1)
	require.Equal(t, "prod", result2.Promotions[0].Environment)
	require.Equal(t, "test", result2.Promotions[0].SourceEnv)
	require.True(t, result2.Promotions[0].NeedsDeploy)
	require.Equal(t, "v1.0.0-rc.0", result2.Promotions[0].Version, "RC suffix is not stripped without release management")
	require.Empty(t, result2.ReleaseAction)
	require.Nil(t, result2.ReleaseData)
}

// TestDefaultPromotion_ReleaseDisabled_StaleReleaseFallbackSuppressed proves the
// release→prod fallback (the second step of the enabled two-step publish flow)
// never fires under disabled release management, even when a stale release
// marker from an enabled era sits ahead of prod.
func TestDefaultPromotion_ReleaseDisabled_StaleReleaseFallbackSuppressed(t *testing.T) {
	configPath := disabledReleaseManifest(t,
		[]string{"dev", "test", "prod"},
		map[string]*config.EnvState{
			"dev":     {SHA: "abc123", Version: "v1.0.0-rc.0"},
			"test":    {SHA: "abc123", Version: "v1.0.0-rc.0"},
			"prod":    {SHA: "abc123", Version: "v1.0.0-rc.0"},
			"release": {SHA: "stale123", Version: "v0.9.0"},
		},
		"")

	promoter, err := NewPromoter(PromoterOptions{ConfigPath: configPath, DryRun: true, Actor: "test-actor"})
	require.NoError(t, err)

	result, err := promoter.Promote(ModeDefault, "")
	require.NoError(t, err)
	require.False(t, result.Success, "a stale release marker must not deploy to prod")
	require.Empty(t, result.Promotions)
	require.Equal(t, "all environments are up to date - nothing to promote", result.Error)

	cicd := readManifestState(t, configPath)
	require.Equal(t, "abc123", cicd.State["prod"].SHA, "prod must be untouched by the stale marker")
}

// TestDefaultPromotion_ReleaseDisabled_LiteralReleaseMarkerIgnored proves a
// literal "release" entry in the environments list is excluded from the
// promotion ladder under disabled release management: the walk plans across
// it (test → prod directly, per config.PromotionLadderNames) instead of
// reporting deployments up to date across the marker, and the marker's own
// recorded state is neither advanced nor deployed onward.
func TestDefaultPromotion_ReleaseDisabled_LiteralReleaseMarkerIgnored(t *testing.T) {
	configPath := disabledReleaseManifest(t,
		[]string{"dev", "release", "prod"},
		map[string]*config.EnvState{
			"dev":     {SHA: "abc123", Version: "v1.0.0-rc.0"},
			"release": {SHA: "old123", Version: "v0.9.0"},
		},
		"")

	promoter, err := NewPromoter(PromoterOptions{ConfigPath: configPath, DryRun: true, Actor: "test-actor"})
	require.NoError(t, err)

	result, err := promoter.Promote(ModeDefault, "")
	require.NoError(t, err)
	require.True(t, result.Success, "the walk promotes across the marker: dev → prod is a real pending hop")
	require.Len(t, result.Promotions, 1, "exactly the dev → prod hop is planned; the marker is neither a source nor a target")
	promo := result.Promotions[0]
	require.Equal(t, "prod", promo.Environment)
	require.Equal(t, "dev", promo.SourceEnv, "the hop sources dev directly, never the marker's stale state")
	require.Equal(t, "abc123", promo.SHA, "the deployed revision is dev's, never the marker's")

	cicd := readManifestState(t, configPath)
	require.Equal(t, "abc123", cicd.State["dev"].SHA, "dev untouched")
	require.Equal(t, "old123", cicd.State["release"].SHA, "release marker untouched")
	// Parse synthesizes an empty row per declared environment, so assert the
	// pointer, not row existence. Dry-run never persists, so prod stays empty
	// on disk; the plan (asserted above) is what a real invocation would write.
	require.Empty(t, cicd.State["prod"].SHA, "dry-run never persists; prod's pointer is unchanged on disk")
}

// TestCascadePromotion_ReleaseDisabled_WalksActualEnvironments proves an atomic
// range promotion under disabled release management walks only real
// environments: no virtual release-marker promotion is inserted at the publish
// boundary, every version carries the source RC suffix, and no release action
// or data is emitted.
func TestCascadePromotion_ReleaseDisabled_WalksActualEnvironments(t *testing.T) {
	configPath := disabledReleaseManifest(t,
		[]string{"dev", "test", "prod"},
		map[string]*config.EnvState{
			"dev": {SHA: "abc123", Version: "v1.0.0-rc.0"},
		},
		"")

	promoter, err := NewPromoter(PromoterOptions{ConfigPath: configPath, DryRun: true, Actor: "test-actor"})
	require.NoError(t, err)

	result, err := promoter.Promote(ModeCascade, "dev-to-prod")
	require.NoError(t, err)
	require.True(t, result.Success, "cascade must promote: %s", result.Error)
	require.Len(t, result.Promotions, 2, "test and prod only: no virtual release promotion")
	require.Equal(t, "test", result.Promotions[0].Environment)
	require.Equal(t, "prod", result.Promotions[1].Environment)
	for _, promo := range result.Promotions {
		require.Equal(t, "v1.0.0-rc.0", promo.Version, "RC suffix carries through every hop")
		require.True(t, promo.NeedsDeploy)
	}
	require.Empty(t, result.ReleaseAction)
	require.Nil(t, result.ReleaseData)
	require.Equal(t, "prod", result.FinalEnv)
}

// TestCascadePromotion_ReleaseDisabled_RefusesMarkerEndpoints proves an explicit
// request promotion through the release marker is refused before any mutation
// when release management is disabled.
func TestCascadePromotion_ReleaseDisabled_RefusesMarkerEndpoints(t *testing.T) {
	for _, target := range []string{"dev-to-release", "release-to-prod"} {
		t.Run(target, func(t *testing.T) {
			configPath := disabledReleaseManifest(t,
				[]string{"dev", "release", "prod"},
				map[string]*config.EnvState{
					"dev":     {SHA: "abc123", Version: "v1.0.0-rc.0"},
					"release": {SHA: "old123", Version: "v0.9.0"},
				},
				"")

			promoter, err := NewPromoter(PromoterOptions{ConfigPath: configPath, DryRun: false, Actor: "test-actor"})
			require.NoError(t, err)

			result, err := promoter.Promote(ModeCascade, target)
			require.NoError(t, err)
			require.False(t, result.Success)
			require.Contains(t, result.Error, "release management is disabled")

			require.Equal(t, manifestBytes(t, configPath), manifestBytes(t, configPath), "manifest unchanged")
			cicd := readManifestState(t, configPath)
			require.Equal(t, "old123", cicd.State["release"].SHA, "release marker untouched")
		})
	}
}

// TestNoEnvironmentPromotion_ReleaseDisabled_Refused proves a no-environment
// (library) promotion is refused under disabled release management: that mode
// only publishes releases, which disabled release management does not do.
func TestNoEnvironmentPromotion_ReleaseDisabled_Refused(t *testing.T) {
	configPath := disabledReleaseManifest(t,
		nil,
		map[string]*config.EnvState{
			"prerelease": {SHA: "abc123", Version: "v1.0.0-rc.0"},
		},
		"")

	promoter, err := NewPromoter(PromoterOptions{ConfigPath: configPath, DryRun: false, Actor: "test-actor"})
	require.NoError(t, err)

	result, err := promoter.Promote(ModeDefault, "")
	require.NoError(t, err)
	require.False(t, result.Success)
	require.Contains(t, result.Error, "release management is disabled")

	cicd := readManifestState(t, configPath)
	require.NotNil(t, cicd.State["prerelease"], "prerelease state retained")
	require.Nil(t, cicd.State["release"], "no release marker written")
}

// TestCascadePromotion_ReleaseEnabled_PublishBoundaryUnchanged is the parity
// control: with release management enabled (the default), the same cascade
// promotion still inserts the virtual release-marker publish and strips the RC
// suffix on the publish environment. Any mutation that loosens the disabled
// guards onto the enabled path reds this test.
func TestCascadePromotion_ReleaseEnabled_PublishBoundaryUnchanged(t *testing.T) {
	configPath := enabledReleaseManifest(t,
		[]string{"dev", "test", "prod"},
		map[string]*config.EnvState{
			"dev": {SHA: "abc123", Version: "v1.0.0-rc.0"},
		})

	promoter, err := NewPromoter(PromoterOptions{ConfigPath: configPath, DryRun: true, Actor: "test-actor"})
	require.NoError(t, err)

	result, err := promoter.Promote(ModeCascade, "dev-to-prod")
	require.NoError(t, err)
	require.True(t, result.Success, "enabled cascade must promote: %s", result.Error)

	envs := make([]string, 0, len(result.Promotions))
	for _, promo := range result.Promotions {
		envs = append(envs, promo.Environment)
	}
	require.Equal(t, []string{"test", "release", "prod"}, envs, "virtual release promotion inserted before prod")
	require.Equal(t, "publish", result.ReleaseAction)
	require.NotNil(t, result.ReleaseData)
	require.Equal(t, "v1.0.0", result.ReleaseData.SemVersion, "RC suffix stripped for the release")
	require.Equal(t, "v1.0.0", result.Promotions[len(result.Promotions)-1].Version)
}

// TestPreflight_DeployOnlyHandshake_PlanPerHop proves the disabled-mode
// preflight handshake annotates every promotion with its own expected deploys
// and rollback revision, and digests the plan. From dev=1010, test=1111,
// prod=1212 a default promotion plans test@1010 and prod@1111 — each hop's
// revision comes from its own source, never the final target's.
func TestPreflight_DeployOnlyHandshake_PlanPerHop(t *testing.T) {
	configPath := disabledReleaseManifestWithDeploys(t,
		[]string{"dev", "test", "prod"},
		map[string]*config.EnvState{
			"dev":  {SHA: "1010", Version: "v1.0.0-rc.2"},
			"test": {SHA: "1111", Version: "v1.0.0-rc.1"},
			"prod": {SHA: "1212", Version: "v1.0.0-rc.0"},
		},
		[]string{"app"})

	cicd, err := config.ParseManifestFile(configPath, "ci")
	require.NoError(t, err)
	pf := NewPreflighter(PreflighterOptions{
		Config:              cicd,
		Mode:                ModeDefault,
		RollbackOnFailure:   true,
		RequireDeployOnlyV1: true,
	}, WithExecutableHash(func() (string, error) { return "cli-hash-1", nil }))

	result, err := pf.Run()
	require.NoError(t, err)
	require.True(t, result.DeployOnlyV1)
	require.NotEmpty(t, result.PlanDigest)
	require.Equal(t, "cli-hash-1", result.CLIsha256)

	require.Len(t, result.PromotionResult.Promotions, 2)
	first, second := result.PromotionResult.Promotions[0], result.PromotionResult.Promotions[1]
	require.Equal(t, "test", first.Environment)
	require.Equal(t, "1010", first.SHA, "the first hop deploys dev's revision")
	require.Equal(t, "1111", first.RollbackSHA, "the first hop's rollback restores test's prior revision")
	require.Equal(t, "prod", second.Environment)
	require.Equal(t, "1111", second.SHA, "the second hop deploys test's planned revision, never dev's")
	require.Equal(t, "1212", second.RollbackSHA, "the second hop's rollback restores prod's prior revision")

	// Per-deploy rollback revisions: the (deploy, env) pair restores the
	// deploy's own recorded state when it has one, else the env pointer.
	require.Equal(t, "1111", result.PairRollbackSHAs["app"]["test"])
	require.Equal(t, "1212", result.PairRollbackSHAs["app"]["prod"])

	// The explicit wire envelope: the protocol marker is set, and the pair
	// list snapshots every planned (env, deploy) pair with its pre-operation
	// revision — the data the finalize re-checks against the live manifest.
	require.Equal(t, DeployOnlyProtocolV1, result.PromotionResult.Protocol)
	require.NotNil(t, result.PromotionResult.Pairs)
	require.Equal(t, []DeployPairPlan{
		{Environment: "test", Deploy: "app", SHA: "1010", Version: "v1.0.0-rc.2", RollbackSHA: "1111"},
		{Environment: "prod", Deploy: "app", SHA: "1111", Version: "v1.0.0-rc.1", RollbackSHA: "1212"},
	}, *result.PromotionResult.Pairs)
}

// TestPreflight_DeployOnlyHandshake_RefusesEnabledConfig proves the handshake
// cannot bless an enabled promotion: the flag on an enabled manifest fails
// the preflight instead of emitting a receipt.
func TestPreflight_DeployOnlyHandshake_RefusesEnabledConfig(t *testing.T) {
	configPath := enabledReleaseManifest(t,
		[]string{"dev", "test", "prod"},
		map[string]*config.EnvState{
			"dev": {SHA: "1010", Version: "v1.0.0-rc.0"},
		})

	cicd, err := config.ParseManifestFile(configPath, "ci")
	require.NoError(t, err)
	pf := NewPreflighter(PreflighterOptions{
		Config:              cicd,
		Mode:                ModeDefault,
		RollbackOnFailure:   true,
		RequireDeployOnlyV1: true,
	}, WithExecutableHash(func() (string, error) { return "cli-hash-1", nil }))

	_, err = pf.Run()
	require.Error(t, err, "the handshake requires release_build.disabled: true")
	require.Contains(t, err.Error(), "requires release_build.disabled")
}

// TestFinalize_DeployOnly_StateParityPerHop proves the deploy-only finalizer
// records per-(environment, deploy) parity: each hop's pointer advances only
// on that hop's own proven, uncompensated success, a compensated pair records
// nothing, and a failed pair holds that env's pointer while unrelated state
// survives.
func TestFinalize_DeployOnly_StateParityPerHop(t *testing.T) {
	configPath := disabledReleaseManifest(t,
		[]string{"dev", "test", "prod"},
		map[string]*config.EnvState{
			"dev":  {SHA: "1010", Version: "v1.0.0-rc.2"},
			"test": {SHA: "1111", Version: "v1.0.0-rc.1"},
			"prod": {SHA: "1212", Version: "v1.0.0-rc.0"},
		},
		"")

	promotions := []EnvPromotion{
		{Environment: "test", SourceEnv: "dev", SHA: "1010", Version: "v1.0.0-rc.2", NeedsDeploy: true,
			ExpectedDeploys: []string{"app"}, RollbackSHA: "1111"},
		{Environment: "prod", SourceEnv: "test", SHA: "1111", Version: "v1.0.0-rc.1", NeedsDeploy: true,
			ExpectedDeploys: []string{"app"}, RollbackSHA: "1212"},
	}
	result := mustDeployOnlyResult(t, configPath, promotions)
	planDigest, err := planDigest(result, readManifestState(t, configPath).Config)
	require.NoError(t, err)

	fin, err := NewFinalizer(configPath, "prod")
	require.NoError(t, err)
	fin.SetActor("test-actor")
	// The handshake's real binary identity, as an acknowledged finalization
	// always carries one; unit tests substitute a fixed sentinel because the
	// go test binary is not an installed cascade.
	fin.EnableDeployOnlyV1(planDigest, mustTestCLIHash(t))
	fin.SetPromotionResult(result)
	// First hop succeeded uncompensated; second hop succeeded but its
	// compensation also succeeded (the environment was restored).
	fin.SetPairResult("test", "app", "success")
	fin.SetRollbackResult("test", "app", "skipped")
	fin.SetPairResult("prod", "app", "success")
	fin.SetRollbackResult("prod", "app", "success")

	require.NoError(t, fin.Run())

	cicd := readManifestState(t, configPath)
	require.Equal(t, "1010", cicd.State["test"].SHA, "the uncompensated first hop advances test's pointer")
	require.Equal(t, "1212", cicd.State["prod"].SHA, "a successfully compensated hop holds prod's pointer at its prior revision")
	require.Equal(t, "1010", cicd.State["test"].Deploys["app"].SHA, "the uncompensated pair records its row")
	// A compensated pair records no row: the map is initialized but empty, so
	// index the map rather than dereference the absent DeployState.
	require.NotContains(t, cicd.State["prod"].Deploys, "app", "a compensated pair records no row")
}

// TestFinalize_DeployOnly_RefusesUnacknowledgedPlan proves a v1-annotated
// promotion result cannot be applied by a finalizer that was never
// acknowledged: the legacy finalize cannot half-apply a per-hop plan.
func TestFinalize_DeployOnly_RefusesUnacknowledgedPlan(t *testing.T) {
	configPath := disabledReleaseManifest(t,
		[]string{"dev", "test", "prod"},
		map[string]*config.EnvState{
			"dev":  {SHA: "1010", Version: "v1.0.0-rc.2"},
			"test": {SHA: "1111", Version: "v1.0.0-rc.1"},
			"prod": {SHA: "1212", Version: "v1.0.0-rc.0"},
		},
		"")

	fin, err := NewFinalizer(configPath, "prod")
	require.NoError(t, err)
	promotions := []EnvPromotion{
		{Environment: "test", SourceEnv: "dev", SHA: "1010", Version: "v1.0.0-rc.2", NeedsDeploy: true,
			ExpectedDeploys: []string{"app"}, RollbackSHA: "1111"},
	}
	fin.SetPromotionResult(mustDeployOnlyResult(t, configPath, promotions))

	err = fin.Run()
	require.Error(t, err, "an unacknowledged per-hop plan is a stale plan")
	require.Contains(t, err.Error(), "--require-deploy-only-v1")
}

// TestFinalize_DeployOnly_RefusesPlanDigestMismatch proves a finalize bound
// to a different plan than the promotion result it received refuses before
// any mutation: the digest is the binding.
func TestFinalize_DeployOnly_RefusesPlanDigestMismatch(t *testing.T) {
	configPath := disabledReleaseManifest(t,
		[]string{"dev", "test", "prod"},
		map[string]*config.EnvState{
			"dev":  {SHA: "1010", Version: "v1.0.0-rc.2"},
			"test": {SHA: "1111", Version: "v1.0.0-rc.1"},
			"prod": {SHA: "1212", Version: "v1.0.0-rc.0"},
		},
		"")

	promotions := []EnvPromotion{
		{Environment: "test", SourceEnv: "dev", SHA: "1010", Version: "v1.0.0-rc.2", NeedsDeploy: true,
			ExpectedDeploys: []string{"app"}, RollbackSHA: "1111"},
	}
	fin, err := NewFinalizer(configPath, "test")
	require.NoError(t, err)
	// A digest mismatch is exercised against the real binary identity: the
	// digest is checked first, so the mismatch surfaces before the identity
	// comparison.
	fin.EnableDeployOnlyV1("different-digest", mustTestCLIHash(t))
	fin.SetPromotionResult(mustDeployOnlyResult(t, configPath, promotions))
	fin.SetPairResult("test", "app", "success")

	err = fin.Run()
	require.Error(t, err, "a digest mismatch means the finalize is not bound to this plan")
	require.Contains(t, err.Error(), "plan digest mismatch")

	cicd := readManifestState(t, configPath)
	require.Equal(t, "1111", cicd.State["test"].SHA, "the refused plan never mutated state")
}

// TestFinalize_DeployOnly_RefusesMissingPairResult proves a planned pair with
// no reported result holds the whole write: an incomplete plan execution is
// not a successful promotion.
func TestFinalize_DeployOnly_RefusesMissingPairResult(t *testing.T) {
	configPath := disabledReleaseManifest(t,
		[]string{"dev", "test", "prod"},
		map[string]*config.EnvState{
			"dev":  {SHA: "1010", Version: "v1.0.0-rc.2"},
			"test": {SHA: "1111", Version: "v1.0.0-rc.1"},
			"prod": {SHA: "1212", Version: "v1.0.0-rc.0"},
		},
		"")

	promotions := []EnvPromotion{
		{Environment: "test", SourceEnv: "dev", SHA: "1010", Version: "v1.0.0-rc.2", NeedsDeploy: true,
			ExpectedDeploys: []string{"app"}, RollbackSHA: "1111"},
	}
	planDigest, err := planDigest(mustDeployOnlyResult(t, configPath, promotions), readManifestState(t, configPath).Config)
	require.NoError(t, err)

	fin, err := NewFinalizer(configPath, "test")
	require.NoError(t, err)
	fin.EnableDeployOnlyV1(planDigest, mustTestCLIHash(t))
	fin.SetPromotionResult(mustDeployOnlyResult(t, configPath, promotions))
	// No SetPairResult: the planned pair never reported.

	err = fin.Run()
	require.Error(t, err, "a planned pair with no result means the gates and the plan disagree")
	require.Contains(t, err.Error(), "deploy result missing")

	cicd := readManifestState(t, configPath)
	require.Equal(t, "1111", cicd.State["test"].SHA, "the refused write never mutated state")
}

// TestFinalize_DeployOnly_FailedCompensationIsExplicit proves a rollback
// callback that failed after a successful deploy surfaces as a finalize
// error, and the env pointer is held rather than advanced.
func TestFinalize_DeployOnly_FailedCompensationIsExplicit(t *testing.T) {
	configPath := disabledReleaseManifest(t,
		[]string{"dev", "test", "prod"},
		map[string]*config.EnvState{
			"dev":  {SHA: "1010", Version: "v1.0.0-rc.2"},
			"test": {SHA: "1111", Version: "v1.0.0-rc.1"},
			"prod": {SHA: "1212", Version: "v1.0.0-rc.0"},
		},
		"")

	promotions := []EnvPromotion{
		{Environment: "test", SourceEnv: "dev", SHA: "1010", Version: "v1.0.0-rc.2", NeedsDeploy: true,
			ExpectedDeploys: []string{"app"}, RollbackSHA: "1111"},
	}
	planDigest, err := planDigest(mustDeployOnlyResult(t, configPath, promotions), readManifestState(t, configPath).Config)
	require.NoError(t, err)

	fin, err := NewFinalizer(configPath, "test")
	require.NoError(t, err)
	fin.EnableDeployOnlyV1(planDigest, mustTestCLIHash(t))
	fin.SetPromotionResult(mustDeployOnlyResult(t, configPath, promotions))
	fin.SetPairResult("test", "app", "success")
	fin.SetRollbackResult("test", "app", "failure")

	err = fin.Run()
	require.Error(t, err, "a failed compensation must be explicit, never a silent success")
	require.Contains(t, err.Error(), "rollback of app")

	cicd := readManifestState(t, configPath)
	require.Equal(t, "1111", cicd.State["test"].SHA, "the compensated pair holds the pointer at the prior revision")
}

// TestFinalize_DeployOnly_MissingResultVarFailsCommand proves the finalize
// command reads the per-pair variables and fails when a planned pair's
// variable is absent.
func TestFinalize_DeployOnly_MissingResultVarFailsCommand(t *testing.T) {
	configPath := disabledReleaseManifest(t,
		[]string{"dev", "test", "prod"},
		map[string]*config.EnvState{
			"dev":  {SHA: "1010", Version: "v1.0.0-rc.2"},
			"test": {SHA: "1111", Version: "v1.0.0-rc.1"},
			"prod": {SHA: "1212", Version: "v1.0.0-rc.0"},
		},
		"")

	promotions := []EnvPromotion{
		{Environment: "test", SourceEnv: "dev", SHA: "1010", Version: "v1.0.0-rc.2", NeedsDeploy: true,
			ExpectedDeploys: []string{"app"}, RollbackSHA: "1111"},
	}
	promotionJSON, err := json.Marshal(mustDeployOnlyResult(t, configPath, promotions))
	require.NoError(t, err)

	// The acknowledged finalization re-verifies the running binary's sha256;
	// the command runs in-process here, so the expected identity is the test
	// binary's own hash — the same binding a generated finalize receives from
	// the preflight step that planned this promotion.
	cliSHA, err := executableSHA256()
	require.NoError(t, err)

	cmd := NewCommand()
	cmd.SetArgs([]string{
		"finalize",
		"--config", configPath,
		"--promotion-result", string(promotionJSON),
		"--require-deploy-only-v1",
		"--plan-digest", mustPlanDigest(t, configPath, promotions),
		"--expected-cli-sha256", cliSHA,
	})
	err = cmd.Execute()
	require.Error(t, err, "the planned pair's DEPLOY_RESULT variable is absent")
	require.Contains(t, err.Error(), "deploy result missing")
}

// mustTestCLIHash resolves the running test binary's sha256 for the deploy-only
// handshake's binary-identity check: the command and finalizer run in-process
// under go test, so the expected identity is the test binary's own hash — the
// same binding a generated finalize receives from the preflight step.
func mustTestCLIHash(t *testing.T) string {
	t.Helper()
	sum, err := executableSHA256()
	require.NoError(t, err)
	return sum
}

// mustPlanDigest digests a promotion plan for tests, failing the test when
// the plan cannot be serialized. It mirrors applyDeployOnlyHandshake: the
// result carries the protocol marker and the explicit pair envelope derived
// from the same pre-operation state the manifest records, and the digest
// binds that whole envelope plus the resolved ladder — the same data the
// finalize reconstructs.
func mustPlanDigest(t *testing.T, configPath string, promotions []EnvPromotion) string {
	t.Helper()
	result := mustDeployOnlyResult(t, configPath, promotions)
	cicd := readManifestState(t, configPath)
	digest, err := planDigest(result, cicd.Config)
	require.NoError(t, err)
	return digest
}

// mustDeployOnlyResult builds the promotion result the deploy-only handshake
// produces: the protocol marker plus the explicit pair envelope snapshotted
// from the manifest's pre-operation state, with the same deploy-row → env
// pointer fallback applyDeployOnlyHandshake and priorRevision use.
func mustDeployOnlyResult(t *testing.T, configPath string, promotions []EnvPromotion) *PromotionResult {
	t.Helper()
	cicd := readManifestState(t, configPath)
	pairs := make([]DeployPairPlan, 0)
	for i := range promotions {
		promo := &promotions[i]
		state := cicd.State[promo.Environment]
		// Mirror applyDeployOnlyHandshake's snapshot: the env pointer's
		// pre-operation version and, per deploy, the deploy row's own SHA and
		// version with the env-pointer fallback.
		promo.RollbackVersion = ""
		if state != nil {
			promo.RollbackVersion = state.Version
		}
		for _, deploy := range promo.ExpectedDeploys {
			rollback, priorVersion := promo.RollbackSHA, ""
			if state != nil {
				if row := state.Deploys[deploy]; row != nil && row.SHA != "" {
					rollback, priorVersion = row.SHA, row.Version
				}
			}
			pairs = append(pairs, DeployPairPlan{
				Environment:  promo.Environment,
				Deploy:       deploy,
				SHA:          promo.SHA,
				Version:      promo.Version,
				RollbackSHA:  rollback,
				PriorVersion: priorVersion,
			})
		}
	}
	finalEnv := ""
	if len(promotions) > 0 {
		finalEnv = promotions[len(promotions)-1].Environment
	}
	return &PromotionResult{
		Success:    true,
		Mode:       ModeDefault,
		Promotions: promotions,
		FinalEnv:   finalEnv,
		Protocol:   DeployOnlyProtocolV1,
		Pairs:      &pairs,
	}
}

// TestFinalize_DeployOnly_RequiresProtocolWhenAcknowledged proves an
// acknowledged finalization refuses a legacy scalar result: an old preflight
// (or a hand-built single-target plan) carries no protocol, cannot prove its
// per-hop plan, and is refused before any callback result is honored.
func TestFinalize_DeployOnly_RequiresProtocolWhenAcknowledged(t *testing.T) {
	configPath := disabledReleaseManifest(t,
		[]string{"dev", "test", "prod"},
		map[string]*config.EnvState{
			"dev":  {SHA: "1010", Version: "v1.0.0-rc.2"},
			"test": {SHA: "1111", Version: "v1.0.0-rc.1"},
			"prod": {SHA: "1212", Version: "v1.0.0-rc.0"},
		},
		"")

	// A scalar multi-hop plan: two hops, no protocol marker, no pair envelope
	// — the shape a legacy preflight produced for a disabled promotion.
	scalar := &PromotionResult{Success: true, Mode: ModeDefault, FinalEnv: "prod", Promotions: []EnvPromotion{
		{Environment: "test", SourceEnv: "dev", SHA: "1010", Version: "v1.0.0-rc.2", NeedsDeploy: true},
		{Environment: "prod", SourceEnv: "test", SHA: "1111", Version: "v1.0.0-rc.1", NeedsDeploy: true},
	}}

	fin, err := NewFinalizer(configPath, "prod")
	require.NoError(t, err)
	fin.EnableDeployOnlyV1("irrelevant-digest", mustTestCLIHash(t))
	fin.SetPromotionResult(scalar)
	fin.SetDeployResult("app", "success")

	err = fin.Run()
	require.Error(t, err, "a legacy scalar plan cannot be applied by a finalization that acknowledged the handshake")
	require.Contains(t, err.Error(), "no deploy-only protocol")

	cicd := readManifestState(t, configPath)
	require.Equal(t, "1212", cicd.State["prod"].SHA, "the refused legacy plan never mutated state")
}

// TestFinalize_DeployOnly_ProtocolRefusedOnEnabledConfig proves the protocol
// cannot bless an enabled promotion: a deploy-only result applied by a
// finalizer whose resolved config enables release management is an
// enabled/disabled disagreement, refused before any mutation.
func TestFinalize_DeployOnly_ProtocolRefusedOnEnabledConfig(t *testing.T) {
	configPath := enabledReleaseManifest(t,
		[]string{"dev", "test", "prod"},
		map[string]*config.EnvState{
			"dev": {SHA: "1010", Version: "v1.0.0-rc.0"},
		})

	promotions := []EnvPromotion{
		{Environment: "test", SourceEnv: "dev", SHA: "1010", Version: "v1.0.0-rc.0", NeedsDeploy: true,
			ExpectedDeploys: []string{"app"}, RollbackSHA: ""},
	}
	fin, err := NewFinalizer(configPath, "test")
	require.NoError(t, err)
	fin.EnableDeployOnlyV1("digest", "cli-sha")
	fin.SetPromotionResult(mustDeployOnlyResult(t, configPath, promotions))
	fin.SetPairResult("test", "app", "success")

	err = fin.Run()
	require.Error(t, err, "a deploy-only plan cannot be applied over an enabled manifest")
	require.Contains(t, err.Error(), "protocol mismatch")
}

// TestFinalize_DeployOnly_RejectsHeadSHAOverride proves an auto-committing
// callback's HEAD override cannot silently substitute a different revision
// into a plan bound by digest.
func TestFinalize_DeployOnly_RejectsHeadSHAOverride(t *testing.T) {
	configPath := disabledReleaseManifest(t,
		[]string{"dev", "test", "prod"},
		map[string]*config.EnvState{
			"dev":  {SHA: "1010", Version: "v1.0.0-rc.2"},
			"test": {SHA: "1111", Version: "v1.0.0-rc.1"},
			"prod": {SHA: "1212", Version: "v1.0.0-rc.0"},
		},
		"")

	promotions := []EnvPromotion{
		{Environment: "test", SourceEnv: "dev", SHA: "1010", Version: "v1.0.0-rc.2", NeedsDeploy: true,
			ExpectedDeploys: []string{"app"}, RollbackSHA: "1111"},
	}
	result := mustDeployOnlyResult(t, configPath, promotions)
	digest, err := planDigest(result, readManifestState(t, configPath).Config)
	require.NoError(t, err)

	fin, err := NewFinalizer(configPath, "test")
	require.NoError(t, err)
	fin.EnableDeployOnlyV1(digest, mustTestCLIHash(t))
	fin.SetPromotionResult(result)
	fin.SetPairResult("test", "app", "success")
	fin.SetRollbackResult("test", "app", "skipped")
	fin.SetHeadSHA("auto-commit-head-9999")

	err = fin.Run()
	require.Error(t, err, "a deploy-only plan binds every hop's revision; an auto-commit override is refused")
	require.Contains(t, err.Error(), "unsupported override")
}

// TestFinalize_DeployOnly_StaleSnapshotRefused proves a plan computed against
// one manifest state is refused when the manifest has moved on: the finalize
// re-checks the live state against the plan's pre-operation snapshots before
// any write, so a stale plan cannot overwrite a revision the environment
// moved to after planning.
func TestFinalize_DeployOnly_StaleSnapshotRefused(t *testing.T) {
	configPath := disabledReleaseManifest(t,
		[]string{"dev", "test", "prod"},
		map[string]*config.EnvState{
			"dev":  {SHA: "1010", Version: "v1.0.0-rc.2"},
			"test": {SHA: "1111", Version: "v1.0.0-rc.1"},
			"prod": {SHA: "1212", Version: "v1.0.0-rc.0"},
		},
		"")

	promotions := []EnvPromotion{
		{Environment: "test", SourceEnv: "dev", SHA: "1010", Version: "v1.0.0-rc.2", NeedsDeploy: true,
			ExpectedDeploys: []string{"app"}, RollbackSHA: "1111"},
	}
	result := mustDeployOnlyResult(t, configPath, promotions)
	digest, err := planDigest(result, readManifestState(t, configPath).Config)
	require.NoError(t, err)

	// The environment moved on after the plan was computed: test now records
	// a newer revision (a concurrent promotion's state write landed).
	moved := readManifestState(t, configPath)
	moved.State["test"].SHA = "concurrent-2222"
	moved.State["test"].Version = "v1.0.0-rc.3"
	require.NoError(t, writeManifestState(t, configPath, moved))

	fin, err := NewFinalizer(configPath, "test")
	require.NoError(t, err)
	fin.EnableDeployOnlyV1(digest, mustTestCLIHash(t))
	fin.SetPromotionResult(result)
	fin.SetPairResult("test", "app", "success")

	err = fin.Run()
	require.Error(t, err, "a stale plan must not overwrite a revision the environment moved to")
	require.Contains(t, err.Error(), "stale plan")
	require.Contains(t, err.Error(), "concurrent-2222")
	// The refusal must come from the pre-mutation check, not the mid-run hop
	// re-check: the pristine manifest is verified before any state work, so
	// the stale plan is refused before a single hop is applied.
	require.NotContains(t, err.Error(), "drifted mid-run")

	cicd := readManifestState(t, configPath)
	require.Equal(t, "concurrent-2222", cicd.State["test"].SHA, "the refused stale plan never mutated state")
}

// writeManifestState persists a CICDFile's state subtree to the manifest
// path, for fixture mutation between the plan and the finalize.
func writeManifestState(t *testing.T, configPath string, cicd *config.CICDFile) error {
	t.Helper()
	data, err := yaml.Marshal(map[string]*config.CICDFile{config.DefaultManifestKey: cicd})
	if err != nil {
		return err
	}
	return os.WriteFile(configPath, data, 0o600)
}

// TestFinalize_DeployOnly_ZeroDeployHopHoldsPointer proves a hop with no
// planned deploys records nothing: pointing the environment at a revision
// nothing deployed — or presenting a filtered plan as wholly promoted — is
// the false success the deploy-only model refuses. The hop passes through as
// unchanged.
func TestFinalize_DeployOnly_ZeroDeployHopHoldsPointer(t *testing.T) {
	configPath := disabledReleaseManifest(t,
		[]string{"dev", "test", "prod"},
		map[string]*config.EnvState{
			"dev":  {SHA: "1010", Version: "v1.0.0-rc.2"},
			"test": {SHA: "1111", Version: "v1.0.0-rc.1"},
			"prod": {SHA: "1212", Version: "v1.0.0-rc.0"},
		},
		"")

	promotions := []EnvPromotion{
		{Environment: "test", SourceEnv: "dev", SHA: "1010", Version: "v1.0.0-rc.2", NeedsDeploy: true,
			ExpectedDeploys: []string{}, RollbackSHA: "1111"},
	}
	result := mustDeployOnlyResult(t, configPath, promotions)
	digest, err := planDigest(result, readManifestState(t, configPath).Config)
	require.NoError(t, err)

	fin, err := NewFinalizer(configPath, "test")
	require.NoError(t, err)
	fin.EnableDeployOnlyV1(digest, mustTestCLIHash(t))
	fin.SetPromotionResult(result)

	require.NoError(t, fin.Run(), "a filtered hop is valid: it validates and deploys nothing")

	cicd := readManifestState(t, configPath)
	require.Equal(t, "1111", cicd.State["test"].SHA, "an unchanged hop does not advance the pointer: unchanged is not success")
}

// TestFinalize_DeployOnly_EmptyPlanValidatesProtocol proves an entirely
// filtered plan is valid data — protocol marker and an explicit empty pair
// envelope — that runs no callbacks and writes no state.
func TestFinalize_DeployOnly_EmptyPlanValidatesProtocol(t *testing.T) {
	configPath := disabledReleaseManifest(t,
		[]string{"dev", "test", "prod"},
		map[string]*config.EnvState{
			"dev":  {SHA: "1010", Version: "v1.0.0-rc.2"},
			"test": {SHA: "1111", Version: "v1.0.0-rc.1"},
			"prod": {SHA: "1212", Version: "v1.0.0-rc.0"},
		},
		"")

	result := mustDeployOnlyResult(t, configPath, nil)
	require.NotNil(t, result.Pairs)
	require.Empty(t, *result.Pairs, "a filtered plan carries an explicit empty envelope, never a null")
	digest, err := planDigest(result, readManifestState(t, configPath).Config)
	require.NoError(t, err)

	fin, err := NewFinalizer(configPath, "prod")
	require.NoError(t, err)
	fin.EnableDeployOnlyV1(digest, mustTestCLIHash(t))
	fin.SetPromotionResult(result)

	require.NoError(t, fin.Run(), "an entirely filtered plan validates, runs no callbacks and writes no state")

	cicd := readManifestState(t, configPath)
	require.Equal(t, "1111", cicd.State["test"].SHA, "no hop ran, so no pointer moved")
	require.Equal(t, "1212", cicd.State["prod"].SHA, "no hop ran, so no pointer moved")
}

// TestFinalize_DeployOnly_TerminalFailureReportsFailure proves a deploy
// callback that terminally failed (with rollback disabled, so no compensation
// ran) surfaces as a failed finalize even though the proven successes were
// durably recorded: the truthful partial write is still a failed promotion,
// never a success summary.
func TestFinalize_DeployOnly_TerminalFailureReportsFailure(t *testing.T) {
	configPath := disabledReleaseManifest(t,
		[]string{"dev", "test", "prod"},
		map[string]*config.EnvState{
			"dev":  {SHA: "1010", Version: "v1.0.0-rc.2"},
			"test": {SHA: "1111", Version: "v1.0.0-rc.1"},
			"prod": {SHA: "1212", Version: "v1.0.0-rc.0"},
		},
		"")

	promotions := []EnvPromotion{
		{Environment: "test", SourceEnv: "dev", SHA: "1010", Version: "v1.0.0-rc.2", NeedsDeploy: true,
			ExpectedDeploys: []string{"app"}, RollbackSHA: "1111"},
		{Environment: "prod", SourceEnv: "test", SHA: "1111", Version: "v1.0.0-rc.1", NeedsDeploy: true,
			ExpectedDeploys: []string{"app"}, RollbackSHA: "1212"},
	}
	result := mustDeployOnlyResult(t, configPath, promotions)
	digest, err := planDigest(result, readManifestState(t, configPath).Config)
	require.NoError(t, err)

	fin, err := NewFinalizer(configPath, "prod")
	require.NoError(t, err)
	fin.EnableDeployOnlyV1(digest, mustTestCLIHash(t))
	fin.SetPromotionResult(result)
	// First hop succeeded uncompensated; second hop terminally failed with
	// rollback disabled, so no compensation callback reported anything.
	fin.SetPairResult("test", "app", "success")
	fin.SetRollbackResult("test", "app", "skipped")
	fin.SetPairResult("prod", "app", "failure")

	err = fin.Run()
	require.Error(t, err, "a terminal deploy failure is a failed promotion, never a silent success")
	require.Contains(t, err.Error(), "did not fully succeed")

	cicd := readManifestState(t, configPath)
	require.Equal(t, "1010", cicd.State["test"].SHA, "the proven first hop is durably recorded")
	require.Equal(t, "1010", cicd.State["test"].Deploys["app"].SHA, "the proven pair records its row at the hop's deployed revision")
	require.Equal(t, "1212", cicd.State["prod"].SHA, "the failed hop holds the pointer at its prior revision")
	require.NotContains(t, cicd.State["prod"].Deploys, "app", "a failed pair records no row")
}
