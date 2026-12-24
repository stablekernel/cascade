package generate

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stablekernel/cascade/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// draftStatusWorkflows lays down the reusable-workflow stubs the draft-status
// manifests reference, returning the base directory the generator reads.
func draftStatusWorkflows(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".github/workflows"), 0o755))
	build := `
name: Build
on:
  workflow_call:
    inputs:
      environment:
        type: string
      sha:
        type: string
    outputs:
      artifact_id:
        value: test
`
	deploy := `
name: Deploy
on:
  workflow_call:
    inputs:
      environment:
        type: string
      sha:
        type: string
      artifact_id:
        type: string
`
	for path, body := range map[string]string{
		".github/workflows/build.yaml":  build,
		".github/workflows/deploy.yaml": deploy,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, path), []byte(body), 0o644))
	}
	return dir
}

// draftStatusConfig builds a minimal framework-managed orchestrate config for
// the draft-status tests. deploys selects whether the manifest carries deploy
// callbacks; retries sets the deploy's retry ladder length; firstEnv is the
// first configured environment.
func draftStatusConfig(t *testing.T, deploys bool, retries int, firstEnv string) *config.TrunkConfig {
	t.Helper()
	cfg := &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames(firstEnv, "prod"),
		Builds: []config.BuildConfig{
			{Name: "app", Workflow: ".github/workflows/build.yaml", Triggers: []string{"src/**"}},
		},
	}
	if deploys {
		cfg.Deploys = []config.DeployConfig{
			{Name: "app", Workflow: ".github/workflows/deploy.yaml", Triggers: []string{"src/**"}, DependsOn: []string{"app"}, Retries: retries},
		}
	}
	return cfg
}

// manageReleaseEnvironment returns the environment input the generated
// finalize job hands to the Manage Release step. The draft status line
// ("## Status: Deployed to <env>") is derived from exactly this value, so it
// is the seam the #730 fix gates on positive deploy evidence.
func manageReleaseEnvironment(t *testing.T, cfg *config.TrunkConfig) string {
	t.Helper()
	dir := draftStatusWorkflows(t)
	content, err := NewGenerator(cfg, dir).Generate()
	require.NoError(t, err)
	step := findStep(t, content, "Manage Release")
	with, ok := step["with"].(map[string]interface{})
	require.True(t, ok, "Manage Release step has no with: block")
	env, ok := with["environment"].(string)
	require.True(t, ok, "Manage Release environment input must be a string, got %T", with["environment"])
	return env
}

// TestGeneratedDraftStatus_NoDeploys_NeverClaimsEnvironment is the #730
// regression gate: the finalize job runs with always()-style needs after
// successful setup, so a manifest with zero deploy callbacks still reaches
// Manage Release on every run. Nothing in such a run can prove a deployment,
// so the draft must keep the prerelease placeholder — which the manage-release
// status formatter renders as no "## Status:" line at all — instead of
// claiming the first configured environment.
func TestGeneratedDraftStatus_NoDeploys_NeverClaimsEnvironment(t *testing.T) {
	cfg := draftStatusConfig(t, false, 0, "dev")

	assert.Equal(t, "prerelease", manageReleaseEnvironment(t, cfg),
		"with no deploy callbacks there is no deployment evidence, so the draft must not claim an environment")
}

// TestGeneratedDraftStatus_SuccessfulDeploy_ClaimsEnvironment proves the
// positive case: with a deploy configured and no retry ladder, the environment
// input claims the dispatch environment exactly when that deploy's ladder
// effectively succeeded and no deploy genuinely failed or was cancelled, and
// falls through to the prerelease placeholder otherwise (for example when a
// failed required build skipped the deploy).
func TestGeneratedDraftStatus_SuccessfulDeploy_ClaimsEnvironment(t *testing.T) {
	cfg := draftStatusConfig(t, true, 0, "dev")

	assert.Equal(t,
		"${{ (needs.deploy-app.result == 'success' && !contains(fromJSON('[\"failure\", \"cancelled\"]'), needs.deploy-app.result)) && (github.event.inputs.environment || 'dev') || 'prerelease' }}",
		manageReleaseEnvironment(t, cfg),
		"the environment claim must be gated on the deploy's effective success and the absence of a genuine failure or cancellation")
}

// TestGeneratedDraftStatus_RetryRescue_CountsAsSuccess proves a rescued retry
// counts as positive deploy evidence: with a retry ladder configured, the
// environment claim's success clause must cover every shim in the ladder, so a
// base attempt that failed and was rescued still reports the deployment.
func TestGeneratedDraftStatus_RetryRescue_CountsAsSuccess(t *testing.T) {
	cfg := draftStatusConfig(t, true, 2, "dev")

	// Exact grouped form, not a substring scan: a bare "a || b && c" would let
	// a successful base attempt short-circuit the whole chain to literal true
	// (&& binds tighter than ||), so the success disjunction must be one
	// parenthesized unit and the evidence one unit overall. This exact
	// equality kills a base-only-success mutation, which substring checks
	// let through because the retry terms still appeared in the veto.
	const ladder = "needs.deploy-app.result == 'success' || needs.deploy-app-retry-1.result == 'success' || needs.deploy-app-retry-2.result == 'success'"
	const veto = "(contains(fromJSON('[\"failure\", \"cancelled\"]'), needs.deploy-app.result) && !(needs.deploy-app-retry-1.result == 'success' || needs.deploy-app-retry-2.result == 'success'))"
	assert.Equal(t,
		"${{ (("+ladder+") && !"+veto+") && (github.event.inputs.environment || 'dev') || 'prerelease' }}",
		manageReleaseEnvironment(t, cfg),
		"the environment claim must gate on the whole grouped retry ladder, never collapsing to a bare boolean when one attempt succeeded")
}

// TestGeneratedDraftStatus_NoEnvironments_PrereleasePlaceholder keeps the
// pre-existing no-environment behavior pinned: a repo with no environments has
// always used the prerelease placeholder, and the evidence gate must not
// perturb it.
func TestGeneratedDraftStatus_NoEnvironments_PrereleasePlaceholder(t *testing.T) {
	cfg := &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: []config.EnvironmentEntry{},
		Builds: []config.BuildConfig{
			{Name: "app", Workflow: ".github/workflows/build.yaml", Triggers: []string{"src/**"}},
		},
		Deploys: []config.DeployConfig{
			{Name: "app", Workflow: ".github/workflows/deploy.yaml", Triggers: []string{"src/**"}},
		},
	}

	assert.Equal(t, "prerelease", manageReleaseEnvironment(t, cfg),
		"the no-environment placeholder must stay exactly prerelease")
}

// TestGeneratedDraftStatus_ExternalRelease_SameEvidenceGate proves the
// external-release path (update by callback output tag) shares the same
// evidence gate on the environment input: the status formatter renders the
// claim from this value on every mode, so the external tag lookup must not
// bypass the positive-evidence requirement.
func TestGeneratedDraftStatus_ExternalRelease_SameEvidenceGate(t *testing.T) {
	cfg := draftStatusConfig(t, true, 0, "dev")
	// The tag reference must be unambiguous: with build and deploy both named
	// app, "app.version" is ambiguous and config.Validate rejects it (the
	// generator alone would silently pick one). Give the build its own name,
	// point the deploy's depends_on at it, and reference an output the build
	// actually declares (artifact_id, per draftStatusWorkflows) so validation
	// passes and the emitted tag is the exact needs.<job>.outputs.<output>
	// expression.
	cfg.Builds[0].Name = "builder"
	cfg.Deploys[0].DependsOn = []string{"builder"}
	cfg.ReleaseBuild = &config.ReleaseBuildConfig{Tag: "builder.artifact_id"}

	// The fixture must be valid: an ambiguous or unknown callback reference is
	// a configuration error, not something the draft-status gate should paper
	// over.
	require.Empty(t, config.Validate(cfg),
		"the external-release fixture must validate cleanly; an ambiguous tag (build and deploy sharing a name) is rejected, not silently resolved")

	env := manageReleaseEnvironment(t, cfg)
	assert.Contains(t, env, "needs.deploy-app.result == 'success'",
		"the external-release path must gate the environment claim on the same positive deploy evidence")
	assert.Contains(t, env, "|| 'prerelease'",
		"the external-release path must keep the prerelease fallback")
	content, err := NewGenerator(cfg, draftStatusWorkflows(t)).Generate()
	require.NoError(t, err)
	assert.NotContains(t, content, "needs..outputs", "an unknown callback reference must never emit an empty job ID")
	// The emitted release tag must dereference exactly the declared callback
	// output via the build callback's job ID (config.JobID prefixes the type:
	// build-builder), never a bare or empty job ID.
	assert.Contains(t, content, "tag: ${{ needs.build-builder.outputs.artifact_id }}",
		"the external tag must come from the declared build callback output via its exact job ID")
	assert.NotContains(t, content, "needs.builder.outputs",
		"the unprefixed callback name is not the job ID and must never appear in the tag reference")
}
