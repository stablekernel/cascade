package promote

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stablekernel/cascade/internal/config"
)

// disabledComponentManifestLadder writes a manifest whose root ladder is
// rootEnvs and whose "chart" component (release_build.disabled) declares
// chartEnvs with a local deploy callback. chart's recorded component state is
// exactly chartState; pass a map missing an environment (or carrying an
// explicit null row, modeled as a nil *EnvState) to model a destination the
// chart never promoted into. Root state is seeded with dev/test/prod rows so
// only the component subtree's own gap can matter.
func disabledComponentManifestLadder(t *testing.T, rootEnvs, chartEnvs []string, chartState map[string]*config.EnvState) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "manifest.yaml")

	rootState := ""
	for _, env := range rootEnvs {
		ver := map[string]string{"dev": "v1.0.0-rc.2", "test": "v1.0.0-rc.1", "prod": "v1.0.0-rc.0"}[env]
		sha := map[string]string{"dev": "1010", "test": "1111", "prod": "1212"}[env]
		rootState += "    " + env + ": {sha: \"" + sha + "\", version: " + ver + "}\n"
	}
	chartEnvList := ""
	for _, env := range chartEnvs {
		if chartEnvList != "" {
			chartEnvList += ", "
		}
		chartEnvList += env
	}
	rootEnvList := ""
	for _, env := range rootEnvs {
		if rootEnvList != "" {
			rootEnvList += ", "
		}
		rootEnvList += env
	}
	chartRows := ""
	for env, row := range chartState {
		if row == nil {
			chartRows += "        " + env + ": null\n"
			continue
		}
		chartRows += "        " + env + ": {sha: \"" + row.SHA + "\", version: " + row.Version + "}\n"
	}

	manifest := `ci:
  config:
    trunk_branch: main
    environments: [` + rootEnvList + `]
    release_build:
      disabled: true
    deploys:
      - name: chart
        workflow: .github/workflows/deploy-chart.yaml
        triggers: ["services/chart/**"]
    components:
      chart:
        path: services/chart
        environments: [` + chartEnvList + `]
        release_build:
          disabled: true
  state:
` + rootState + `    components:
      chart:
` + chartRows
	require.NoError(t, os.WriteFile(path, []byte(manifest), 0o644))
	return path
}

// componentMissingPriorPreflighter parses path, overlays and resolves the chart
// component exactly as the promote CLI does, and returns the preflighter for a
// deploy-only handshake preflight over chart's default ladder.
func componentMissingPriorPreflighter(t *testing.T, path string, rollbackOnFailure bool) *Preflighter {
	t.Helper()
	cicd, err := config.ParseManifestFile(path, config.DefaultManifestKey)
	require.NoError(t, err)
	require.NoError(t, overlayComponentState(cicd, path, config.DefaultManifestKey, "chart"))
	require.NoError(t, applyResolvedComponentConfig(cicd, "chart"))
	return NewPreflighter(PreflighterOptions{
		Config:              cicd,
		Mode:                ModeDefault,
		RollbackOnFailure:   rollbackOnFailure,
		RequireDeployOnlyV1: true,
	}, WithExecutableHash(func() (string, error) { return "cli-hash-1", nil }))
}

// assertMissingPriorHop walks the planned promotions and returns the hop whose
// destination is env.
func missingPriorHop(result *PreflightResult, env string) *EnvPromotion {
	for i := range result.PromotionResult.Promotions {
		if result.PromotionResult.Promotions[i].Environment == env {
			return &result.PromotionResult.Promotions[i]
		}
	}
	return nil
}

// TestPreflight_DeployOnly_MissingComponentDestinationState_PlansWithoutPrior
// reproduces the component-ladder nil prior state: a chart component declaring
// [dev test prod] over a root ladder [dev prod] has no recorded state for test
// (the parser seeds root environments only, internal/config/parse.go), and
// chart's first dev->test promotion must plan cleanly with an EMPTY prior
// identity, not panic on the unrecorded destination. With rollback off the
// missing prior is normal first-promotion behavior; the pair carries no
// rollback revision and nothing is invented for it.
func TestPreflight_DeployOnly_MissingComponentDestinationState_PlansWithoutPrior(t *testing.T) {
	path := disabledComponentManifestLadder(t,
		[]string{"dev", "prod"}, []string{"dev", "test", "prod"},
		map[string]*config.EnvState{
			"dev": {SHA: "2020", Version: "chart-0.1.0-rc.0"},
		})

	pf := componentMissingPriorPreflighter(t, path, false)
	result, err := pf.Run()
	require.NoError(t, err)
	require.True(t, result.CanProceed, "the first promotion into an unrecorded destination is a valid plan")
	require.True(t, result.DeployOnlyV1)

	hop := missingPriorHop(result, "test")
	require.NotNil(t, hop, "the plan must advance chart into test")
	assert.Empty(t, hop.RollbackSHA, "missing prior means no prior identity: the rollback revision stays empty, never invented")
	assert.Empty(t, hop.RollbackVersion)
	if got := result.PairRollbackSHAs["chart"]["test"]; got != "" {
		assert.Empty(t, got, "the pair's recorded rollback revision must be empty for an unrecorded destination")
	}
}

// TestPreflight_DeployOnly_MissingComponentDestinationState_ExplicitNullRow is
// the equal-ladder variant: root and chart declare the same [dev test prod]
// ladder, and chart's test row is an explicit null. The overlay must leave the
// destination stateless (not inherit the root's seeded row as a prior), and the
// same first promotion must plan without a panic.
func TestPreflight_DeployOnly_MissingComponentDestinationState_ExplicitNullRow(t *testing.T) {
	path := disabledComponentManifestLadder(t,
		[]string{"dev", "test", "prod"}, []string{"dev", "test", "prod"},
		map[string]*config.EnvState{
			"dev":  {SHA: "2020", Version: "chart-0.1.0-rc.0"},
			"test": nil,
		})

	pf := componentMissingPriorPreflighter(t, path, false)
	result, err := pf.Run()
	require.NoError(t, err)
	require.True(t, result.CanProceed)
	require.True(t, result.DeployOnlyV1)

	hop := missingPriorHop(result, "test")
	require.NotNil(t, hop)
	assert.Empty(t, hop.RollbackSHA, "an explicit null component row is a missing prior, never the root row's identity")
	assert.Empty(t, hop.RollbackVersion)
}

// TestPreflight_DeployOnly_MissingComponentDestinationState_RollbackRefusal
// keeps the refusal arm of the contract over the same missing destination:
// with rollback-on-failure requested, the unrecorded prior is a refusal with
// the explicit opt-out, not a silent skip and not a panic.
func TestPreflight_DeployOnly_MissingComponentDestinationState_RollbackRefusal(t *testing.T) {
	path := disabledComponentManifestLadder(t,
		[]string{"dev", "prod"}, []string{"dev", "test", "prod"},
		map[string]*config.EnvState{
			"dev": {SHA: "2020", Version: "chart-0.1.0-rc.0"},
		})

	pf := componentMissingPriorPreflighter(t, path, true)
	_, err := pf.Run()
	require.Error(t, err)
	require.Contains(t, err.Error(), "no recorded pre-operation revision")
	require.Contains(t, err.Error(), "rollback_on_failure=false")
}

// TestPreflight_DeployOnly_MissingComponentDestinationState_DivergedGuard
// covers the same nil-destination family in the patch-containment guard: the
// walk's destination check must treat an unrecorded destination as
// non-diverged (nothing to contain) instead of dereferencing the missing row.
func TestPreflight_DeployOnly_MissingComponentDestinationState_DivergedGuard(t *testing.T) {
	// The dev->test hop with no test row runs the divergence guard twice:
	// once for the source (recorded) and once for the destination (missing).
	path := disabledComponentManifestLadder(t,
		[]string{"dev", "prod"}, []string{"dev", "test", "prod"},
		map[string]*config.EnvState{
			"dev": {SHA: "2020", Version: "chart-0.1.0-rc.0", Ref: "env/dev", BaseSHA: "1010", Patches: []string{"abcd"}},
		})

	pf := componentMissingPriorPreflighter(t, path, false)
	result, err := pf.Run()
	require.NoError(t, err, "a diverged source over an unrecorded destination must not panic on the destination check")
	require.True(t, result.CanProceed)
}
