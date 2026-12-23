package generate

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stablekernel/cascade/internal/config"
	"github.com/stablekernel/cascade/internal/hotfix"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// threeEnvHotfixConfig returns a 3-environment manifest config suitable for
// exercising the hotfix generator. The first env ("dev") is the build target and
// is excluded from the hotfix target choices; "test" and "prod" are targets.
func threeEnvHotfixConfig() *config.TrunkConfig {
	return &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev", "test", "prod"),
		Builds: []config.BuildConfig{
			{Name: "app", Workflow: ".github/workflows/build.yaml"},
		},
		Deploys: []config.DeployConfig{
			{Name: "service", Workflow: ".github/workflows/deploy.yaml"},
		},
	}
}

func TestHotfixGenerator_Enabled(t *testing.T) {
	// Two or more environments enables the hotfix workflow.
	assert.True(t, NewHotfixGenerator(&config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev", "prod"),
	}, "").Enabled(), "2 envs should enable the hotfix workflow")

	assert.True(t, NewHotfixGenerator(threeEnvHotfixConfig(), "").Enabled(), "3 envs should enable")

	// Below two environments emits nothing.
	assert.False(t, NewHotfixGenerator(&config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev"),
	}, "").Enabled(), "1 env should not enable")

	assert.False(t, NewHotfixGenerator(&config.TrunkConfig{
		TrunkBranch: "main",
	}, "").Enabled(), "0 envs should not enable")

	// Nil config reports disabled rather than panicking.
	assert.False(t, NewHotfixGenerator(nil, "").Enabled(), "nil config should not enable")
}

// TestHotfixGenerator_Threshold_EmitsNothingBelowTwoEnvs confirms the Q1
// generation threshold: with a single env the generator gate is closed.
func TestHotfixGenerator_Threshold_EmitsNothingBelowTwoEnvs(t *testing.T) {
	oneEnv := &config.TrunkConfig{TrunkBranch: "main", Environments: config.EnvNames("dev")}
	assert.False(t, NewHotfixGenerator(oneEnv, "").Enabled())

	zeroEnv := &config.TrunkConfig{TrunkBranch: "main"}
	assert.False(t, NewHotfixGenerator(zeroEnv, "").Enabled())
}

func TestHotfixGenerator_Triggers(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	assert.Contains(t, content, "name: Cascade Hotfix")
	assert.Contains(t, content, "workflow_dispatch:")
	assert.Contains(t, content, "pull_request:")
	assert.Contains(t, content, "types: [closed]")
	assert.Contains(t, content, "branches:")
	// Single-component env branches are single-segment (env/staging); the
	// finalize trigger scopes to env/* and must not carry the broader env/**.
	assert.Contains(t, content, "'env/*'")
	assert.NotContains(t, content, "'env/**'")

	// Dispatch inputs.
	assert.Contains(t, content, "commit:")
	assert.Contains(t, content, "target_env:")
	assert.Contains(t, content, "pr_number:")
	assert.Contains(t, content, "dry_run:")

	// target_env choice options list non-first envs, not the build target.
	assert.Contains(t, content, "- test")
	assert.Contains(t, content, "- prod")
	assert.NotContains(t, content, "- dev")
}

// TestHotfixGenerator_FinalizeTriggerScopedToComponent guards that the finalize
// pull_request trigger's branch filter is scoped to the component the workflow
// serves, restoring per-component isolation. A single-component workflow's env
// branches are single-segment (env/staging), so its finalize trigger is env/*.
// A per-component workflow's env branches are two-segment (env/api/staging), so
// its finalize trigger is env/<component>/** - matching only its own component's
// env branches at any depth and never a sibling's. An unscoped env/** would fire
// every component's finalize on any component's resolution PR, spawning spurious
// cross-component runs.
func TestHotfixGenerator_FinalizeTriggerScopedToComponent(t *testing.T) {
	single, err := NewHotfixGenerator(threeEnvHotfixConfig(), "").Generate()
	require.NoError(t, err)
	assert.Contains(t, single, "      - 'env/*'",
		"single-component finalize trigger must scope to env/*, matching env/staging")
	assert.NotContains(t, single, "env/**",
		"single-component finalize trigger must not use the broad env/** filter")

	api, err := NewHotfixGenerator(threeEnvHotfixConfig(), "", WithHotfixComponentName("api")).Generate()
	require.NoError(t, err)
	assert.Contains(t, api, "      - 'env/api/**'",
		"the api component finalize trigger must scope to env/api/**, matching env/api/staging")
	assert.NotContains(t, api, "      - 'env/**'",
		"the api component finalize trigger must not use the unscoped env/** filter that matches sibling components")
	assert.NotContains(t, api, "env/web/",
		"the api component finalize trigger must not reference a sibling component's env namespace")

	web, err := NewHotfixGenerator(threeEnvHotfixConfig(), "", WithHotfixComponentName("web")).Generate()
	require.NoError(t, err)
	assert.Contains(t, web, "      - 'env/web/**'",
		"the web component finalize trigger must scope to env/web/**, matching env/web/staging")
	assert.NotContains(t, web, "      - 'env/**'",
		"the web component finalize trigger must not use the unscoped env/** filter that matches sibling components")
	assert.NotContains(t, web, "'env/api/",
		"the web component finalize trigger must not reference a sibling component's env namespace")
}

// TestHotfixGenerator_CommitInputAcceptsMultiple guards that the dispatch
// `commit` input documents comma-delimited multi-commit hotfixes, so an operator
// can hand the workflow a stack of trunk fixes to cherry-pick as one chain.
func TestHotfixGenerator_CommitInputAcceptsMultiple(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	assert.Contains(t, content, "comma",
		"the commit input description must advertise comma-delimited multi-commit input")
	assert.Contains(t, content,
		"description: 'Trunk commit SHA(s) to hotfix, comma-delimited (must be on trunk)'",
		"the commit input must carry the multi-commit description verbatim")
}

// TestHotfixGenerator_PlanJobChainOutputs guards that the plan job exposes the
// per-env chain outputs the apply job consumes: the bottom-up env_sequence plus
// each target env's commit list, no-op flag, and base SHA.
func TestHotfixGenerator_PlanJobChainOutputs(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	planJob := extractJobSection(t, content, "plan:")
	require.NotEmpty(t, planJob, "plan job section should be present")

	assert.Contains(t, planJob, "env_sequence: ${{ steps.plan.outputs.env_sequence }}",
		"plan job must expose the env_sequence chain order")

	// The single-flight gate and orphan self-heal only run when --repo wires a
	// real gh-backed checker; the plan job must pass the repository slug and carry
	// contents: write so the self-heal force-push to origin can land.
	assert.Contains(t, planJob, `--repo "${{ github.repository }}"`,
		"plan job must pass --repo so the single-flight gate runs with a real checker")
	assert.Contains(t, planJob, "contents: write",
		"plan job must carry contents: write so the orphan self-heal can force-push env/<env>")
	for _, key := range []string{
		"commits_test: ${{ steps.plan.outputs.commits_test }}",
		"no_op_test: ${{ steps.plan.outputs.no_op_test }}",
		"base_test: ${{ steps.plan.outputs.base_test }}",
		"commits_prod: ${{ steps.plan.outputs.commits_prod }}",
		"no_op_prod: ${{ steps.plan.outputs.no_op_prod }}",
		"base_prod: ${{ steps.plan.outputs.base_prod }}",
	} {
		assert.Contains(t, planJob, key, "plan job must expose per-env chain output %q", key)
	}
}

// TestHotfixGenerator_ApplyLoopsEnvSequence guards that the apply job walks the
// planner's env_sequence, cherry-picking each env's commits from the statically
// baked per-env outputs.
func TestHotfixGenerator_ApplyLoopsEnvSequence(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	applyJob := extractJobSection(t, content, "apply:")
	require.NotEmpty(t, applyJob, "apply job section should be present")

	assert.Contains(t, applyJob, "ENV_SEQUENCE: ${{ needs.plan.outputs.env_sequence }}",
		"apply job must consume the planner's env_sequence")
	assert.Contains(t, applyJob, `for env in $(echo "$ENV_SEQUENCE" | tr ',' '\n')`,
		"apply job must loop over the env_sequence")
	assert.Contains(t, applyJob, "git cherry-pick -x",
		"apply job must cherry-pick each commit with -x")
	assert.Contains(t, applyJob, "COMMITS_TEST: ${{ needs.plan.outputs.commits_test }}",
		"apply job must wire the per-env commit list into the cherry-pick step env")
	assert.Contains(t, applyJob, `test) COMMITS="$COMMITS_TEST"`,
		"apply job must resolve the per-env commit list via a case statement")
}

// TestHotfixGenerator_ConflictHaltsChain guards that the conflict path's
// resolution PR body tells the operator which env was resolved, which envs still
// pending, and how to re-engage the chain after merge.
func TestHotfixGenerator_ConflictHaltsChain(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	assert.Contains(t, content, "This resolves %s.",
		"conflict PR body must state which env the PR resolves")
	assert.Contains(t, content, "Environments still pending: %s.",
		"conflict PR body must list the envs the halted chain has not reached")
	assert.Contains(t, content, "After merge, re-engage the hotfix workflow targeting %s.",
		"conflict PR body must tell the operator how to resume the chain")
}

func TestHotfixGenerator_Concurrency(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	// The finalize (pull_request close) path keys on a per-repository constant so
	// concurrent per-environment finalize runs queue instead of racing on the
	// shared manifest blob SHA. The apply (dispatch) path stays keyed per target
	// environment so unrelated cherry-picks still run in parallel.
	assert.Contains(t, content,
		"github.event_name == 'pull_request' && format('hotfix-finalize-{0}', github.repository)",
		"finalize must use a per-repository concurrency group so writes queue")
	assert.Contains(t, content, "format('hotfix-{0}', github.event.inputs.target_env)",
		"the dispatch path must stay keyed per target environment")
	assert.Contains(t, content, "cancel-in-progress: false")
}

func TestHotfixGenerator_Permissions(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)
	assert.Contains(t, content, "contents: write")
	assert.Contains(t, content, "pull-requests: write")
	assert.Contains(t, content, "actions: read")
	// issues: write is required so the apply job can call `gh label create` to
	// seed the cascade-hotfix and cascade-hotfix-conflict labels. Without it
	// GitHub returns HTTP 403, the || true swallows it silently, and the
	// subsequent `gh pr create --label` hard-fails.
	assert.Contains(t, content, "issues: write")
}

func TestHotfixGenerator_Jobs(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	assert.Contains(t, content, "  plan:")
	assert.Contains(t, content, "  apply:")
	assert.Contains(t, content, "  check:")
	assert.Contains(t, content, "  finalize:")
	// Build and deploy jobs are emitted per configured callback.
	assert.Contains(t, content, "build-app:")
	assert.Contains(t, content, "deploy-service:")

	// plan runs cascade hotfix plan; finalize runs cascade hotfix finalize.
	assert.Contains(t, content, "cascade hotfix plan")
	assert.Contains(t, content, "cascade hotfix finalize")

	// check job runs the lint validity gate.
	assert.Contains(t, content, "cascade lint --json")
}

func TestHotfixGenerator_ConflictPath(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	assert.Contains(t, content, "cascade-hotfix-conflict")
	assert.Contains(t, content, "--force-with-lease")
	assert.Contains(t, content, "Cascade-Hotfix-Target:")
	assert.Contains(t, content, "Cascade-Hotfix-Source:")
	assert.Contains(t, content, "Cascade-Hotfix-Base:")
}

// TestHotfixGenerator_SourceTrailerCarriesFullCommitSet guards the multi-commit
// patch-accumulation fix: the resolution PR's Cascade-Hotfix-Source trailer must
// carry the whole per-env $COMMITS set so the post-merge finalize records every
// cherry-picked commit, not just the first. Stamping only the first commit (the
// old $FIRST_COMMIT trailer) dropped the rest from state.<env>.patches.
func TestHotfixGenerator_SourceTrailerCarriesFullCommitSet(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	// The trailer interpolates the full comma-joined per-env commit set.
	assert.Contains(t, content, `Cascade-Hotfix-Source: %s\n`,
		"the Source trailer must be a printf field")
	assert.Contains(t, content, `"$env" "$COMMITS" "$BASE"`,
		"the Source trailer must carry the full per-env $COMMITS set, not just the first commit")
	assert.NotContains(t, content, `"$env" "$FIRST_COMMIT" "$BASE"`,
		"the Source trailer must not stamp only the first commit")

	// The context job recovers the whole Source value (it strips the prefix and
	// keeps the comma-joined remainder) and the finalize job passes it straight
	// to --fix-sha, which the command splits back into the full set.
	assert.Contains(t, content, `sed 's/^Cascade-Hotfix-Source:[[:space:]]*//'`,
		"the context job must keep the whole Source value, not a single field")
	assert.Contains(t, content, `--fix-sha "$FIX_SHA"`,
		"the finalize job must forward the recovered (possibly comma-joined) fix-sha set")
}

func TestHotfixGenerator_CleanPath(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	assert.Contains(t, content, "--label cascade-hotfix")
	assert.Contains(t, content, "gh pr merge --squash --delete-branch \"$BRANCH\"")
}

// TestHotfixGenerator_CleanPathPATMerge guards the structural fix where the
// clean cherry-pick path merged with `gh pr merge --auto`. GitHub auto-merge
// completes the merge as github-actions[bot] under GITHUB_TOKEN, and merges
// authored by GITHUB_TOKEN do not emit pull_request events, so the
// pull_request(closed) finalize chain never fired and state was never recorded
// after a hotfix. The clean path must instead poll until the resolution PR is
// mergeable (so a protected env branch with a required check still gates the
// merge) and then merge with the configured state token, which is trigger
// capable and reaches the finalize chain.
func TestHotfixGenerator_CleanPathPATMerge(t *testing.T) {
	cfg := threeEnvHotfixConfig()
	cfg.StateToken = "${{ secrets.CASCADE_BOT_TOKEN }}"
	gen := NewHotfixGenerator(cfg, "")
	content, err := gen.Generate()
	require.NoError(t, err)

	// The clean path no longer relies on auto-merge, which suppresses the
	// finalize trigger.
	assert.NotContains(t, content, "gh pr merge --auto",
		"clean path must not use auto-merge; it suppresses the pull_request finalize trigger")

	// The merge step authenticates with the configured state token so the
	// merge actor is trigger capable and finalize is reachable.
	assert.Contains(t, content, "GH_TOKEN: ${{ secrets.CASCADE_BOT_TOKEN }}",
		"the clean-path merge step must authenticate with the configured state token")

	// A poll-until-mergeable construct gates the merge so a protected env
	// branch with a required check still blocks until the check is green.
	assert.Contains(t, content, "gh pr view \"$BRANCH\" --json mergeable",
		"the clean path must poll PR mergeability before merging")
	assert.Contains(t, content, "gh pr merge --squash --delete-branch \"$BRANCH\"",
		"the clean path must squash-merge once the PR is mergeable")
}

// TestHotfixGenerator_CleanPathMergeDefaultsToGitHubToken confirms that when no
// state token is configured the merge step degrades to the default
// GITHUB_TOKEN expression, matching the state-write token plumbing used by the
// release and promote generators.
func TestHotfixGenerator_CleanPathMergeDefaultsToGitHubToken(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	assert.NotContains(t, content, "gh pr merge --auto")
	assert.Contains(t, content, "GH_TOKEN: ${{ secrets.GITHUB_TOKEN }}")
}

// applyJobGHToken extracts the apply job's job-level GH_TOKEN expression from a
// generated hotfix workflow. It parses the workflow as YAML so the assertion
// targets the job-level env value rather than any step-level override, isolating
// the actor that authors the resolution PR via gh pr create.
func applyJobGHToken(t *testing.T, content string) string {
	t.Helper()
	var wf struct {
		Jobs map[string]struct {
			Env map[string]string `yaml:"env"`
		} `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(content), &wf))
	apply, ok := wf.Jobs["apply"]
	require.True(t, ok, "apply job must be present")
	return apply.Env["GH_TOKEN"]
}

// TestHotfixGenerator_ApplyCreatesPRWithStateToken guards the structural fix for
// the protected-env-branch deadlock. The apply job opens the resolution PR with
// gh pr create, which authenticates with the job-level GH_TOKEN. When that token
// is the default GITHUB_TOKEN the PR is authored by github-actions[bot], and a
// bot-authored PR does not trigger on: pull_request workflows. The env-branch
// required check then can only post via on: workflow_run after the hotfix run
// finishes, but the apply job will not finish until the PR merges, the PR cannot
// merge until the check posts, and the check cannot post until the apply job
// finishes: a deadlock. Authoring the PR with the trigger-capable state token
// fires on: pull_request so the required check posts on PR open, independent of
// the apply job, breaking the cycle.
func TestHotfixGenerator_ApplyCreatesPRWithStateToken(t *testing.T) {
	cfg := threeEnvHotfixConfig()
	cfg.StateToken = "${{ secrets.CASCADE_BOT_TOKEN }}"
	gen := NewHotfixGenerator(cfg, "")
	content, err := gen.Generate()
	require.NoError(t, err)

	// The apply job's job-level GH_TOKEN, which gh pr create uses to author the
	// resolution PR, must be the configured state token, not bare GITHUB_TOKEN.
	assert.Equal(t, "${{ secrets.CASCADE_BOT_TOKEN }}", applyJobGHToken(t, content),
		"the apply job must author the resolution PR with the trigger-capable state token so on: pull_request fires and the env-branch required check posts on PR open")
}

// TestHotfixGenerator_ApplyTokenDefaultsToGitHubToken confirms back-compat: when
// no state token is configured the apply job's GH_TOKEN degrades to the default
// GITHUB_TOKEN expression, matching the token plumbing used elsewhere. Post-hotfix
// automation (the env-branch check firing on PR open and the finalize chain)
// requires a configured state_token, consistent with the merge step's caveat.
func TestHotfixGenerator_ApplyTokenDefaultsToGitHubToken(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	assert.Equal(t, "${{ secrets.GITHUB_TOKEN }}", applyJobGHToken(t, content),
		"with no state token configured the apply job must fall back to GITHUB_TOKEN")
}

// TestHotfixGenerator_SeedsLabels guards the regression where the apply job ran
// `gh pr create --label cascade-hotfix[-conflict]` without ever creating those
// labels. `gh pr create --label X` hard-fails when label X does not exist, so
// both the clean and conflict resolution PR paths broke. The apply job must seed
// both labels before the cherry-pick step opens any PR.
func TestHotfixGenerator_SeedsLabels(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	// Both labels the resolution PRs reference must be created in the workflow.
	assert.Contains(t, content, "gh label create cascade-hotfix ",
		"apply job must seed the clean-path label so gh pr create --label does not hard-fail")
	assert.Contains(t, content, "gh label create cascade-hotfix-conflict ",
		"apply job must seed the conflict-path label so gh pr create --label does not hard-fail")

	// The seed must run before the cherry-pick step that opens the labeled PRs.
	seedIdx := strings.Index(content, "gh label create cascade-hotfix ")
	cherryPickIdx := strings.Index(content, "Cherry-pick and open resolution PR")
	require.NotEqual(t, -1, seedIdx, "label seed step must be present")
	require.NotEqual(t, -1, cherryPickIdx, "cherry-pick step must be present")
	assert.Less(t, seedIdx, cherryPickIdx,
		"the label seed step must appear before the cherry-pick/open-PR step")
}

// TestHotfixGenerator_ApplyJobCarriesNoProtectionPrescription guards the
// ownership boundary in the generated hotfix workflow: cascade never probes a
// branch's protection, never infers a missing-check warning, and never prints
// a PUT recipe. Which checks block a merge is the repository owner's decision;
// the plan job's only protection-adjacent output is the planner's neutral
// notice. Covers both the single-component and per-component fanned-out paths.
func TestHotfixGenerator_ApplyJobCarriesNoProtectionPrescription(t *testing.T) {
	banned := []string{
		"Check branch protection", // the old probe step name
		"PROT_PATH",               // protection API probe shell variable
		"required_status_checks",  // inferred-check inspection
		"hotfix-check",            // prescribed check name
		"-X PUT",                  // prescribed write recipe
		"::warning::Branch",       // inferred missing-check warning
	}
	for _, tc := range []struct {
		name      string
		component string
	}{
		{name: "single"},
		{name: "component", component: "api"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gen *HotfixGenerator
			if tc.component == "" {
				gen = NewHotfixGenerator(threeEnvHotfixConfig(), "")
			} else {
				gen = NewHotfixGenerator(threeEnvHotfixConfig(), "", WithHotfixComponentName(tc.component))
			}
			content, err := gen.Generate()
			require.NoError(t, err)

			for _, bannedStr := range banned {
				assert.NotContains(t, content, bannedStr,
					"generated hotfix workflow must not carry branch-protection prescription %q", bannedStr)
			}

			// Positive control: the apply job is still fully wired - the
			// cherry-pick machinery and label seeding remain, so the absences
			// above reflect removal of the prescription step, not truncated
			// generation.
			assert.Contains(t, content, "Cherry-pick and open resolution PRs")
			assert.Contains(t, content, "gh label create cascade-hotfix ")
		})
	}
}

func TestHotfixGenerator_Q6ProtectionSuggestions(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)
	assert.Contains(t, content, "protection_suggestions")
}

// TestHotfixGenerator_ProdGatingEnvironment guards the environment-protection
// wiring on the merged-hotfix deploy path. The deploy and rollback jobs invoke
// the configured callback as reusable-workflow (uses:) calls, and GitHub
// Actions forbids a job-level environment: key on such a job (#137), so the
// target environment is threaded as the callback-contract environment input
// and the protection rules are enforced by the environment: key the callback
// declares on its own job - the same contract the promote and rollback deploy
// calls rely on.
func TestHotfixGenerator_ProdGatingEnvironment(t *testing.T) {
	dir := writeHotfixDeployStub(t, "environment", "sha")
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), dir)
	content, err := gen.Generate()
	require.NoError(t, err)

	// The run-time-resolved target environment must reach the deploy and
	// rollback calls as the environment input, so a callback that binds its own
	// job to ${{ inputs.environment }} applies the env's protection rules.
	for _, jobID := range []string{"deploy-service", "rollback-service"} {
		block := jobBlock(t, content, jobID)
		assert.Contains(t, block, "environment: ${{ needs.context.outputs.target_env }}",
			"%s must thread the target environment to the callback", jobID)
		assert.False(t, hasJobLevelEnvironment(block),
			"%s is a uses: job and must not carry a job-level environment: key GitHub rejects:\n%s", jobID, block)
	}
}

func TestHotfixGenerator_DryRunSafety(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	// apply job is skipped on dry-run; plan forwards --dry-run.
	assert.Contains(t, content, "dry_run != 'true'")
	assert.Contains(t, content, "--dry-run")
}

func TestHotfixGenerator_MergedLabelGate(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	assert.Contains(t, content, "github.event.pull_request.merged == true")
	assert.Contains(t, content, "'cascade-hotfix')")
}

func TestHotfixGenerator_ValidYAML(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	var parsed map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(content), &parsed), "emitted workflow must be valid YAML")
	assert.Contains(t, parsed, "jobs")
	assert.Contains(t, parsed, "on")
	assert.Contains(t, parsed, "permissions")
}

// TestHotfixGenerator_SetupCLIPassesToken asserts that the setup-cli step
// passes github.token so that gh release download can authenticate on a cold
// tool-cache. Without the token: input the composite action's GH_TOKEN is
// empty and gh exits non-zero.
func TestHotfixGenerator_SetupCLIPassesToken(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	assert.Contains(t, content, "token: ${{ github.token }}",
		"setup-cli step must pass github.token so gh release download succeeds on a cold cache")
}

// TestHotfixGenerator_PinModeSHA confirms third-party action refs route through
// the shared pin helper rather than emitting a raw @v4.
func TestHotfixGenerator_PinModeSHA(t *testing.T) {
	cfg := threeEnvHotfixConfig()
	cfg.PinMode = config.PinModeSHA
	gen := NewHotfixGenerator(cfg, "")
	content, err := gen.Generate()
	require.NoError(t, err)

	assert.Contains(t, content, "uses: actions/checkout@9c091bb21b7c1c1d1991bb908d89e4e9dddfe3e0")
	assert.NotContains(t, content, "uses: actions/checkout@v4")
}

// TestHotfixGeneratorE2E exercises the manifest -> parse -> generate path: a
// 3-env manifest enables the hotfix workflow; a single-env manifest disables it.
func TestHotfixGeneratorE2E(t *testing.T) {
	tmpDir := t.TempDir()
	manifestPath := filepath.Join(tmpDir, "manifest.yaml")

	manifest := `ci:
  config:
    trunk_branch: main
    environments:
      - dev
      - test
      - prod
`
	require.NoError(t, os.WriteFile(manifestPath, []byte(manifest), 0644))

	cfg, err := config.ParseWithKey(manifestPath, "ci")
	require.NoError(t, err)

	gen := NewHotfixGenerator(cfg, tmpDir)
	require.True(t, gen.Enabled(), "3-env manifest should enable the hotfix workflow")
	content, err := gen.Generate()
	require.NoError(t, err)
	assert.Contains(t, content, "name: Cascade Hotfix")
	assert.Contains(t, content, "cascade hotfix plan")
	assert.Contains(t, content, "- test")
	assert.Contains(t, content, "- prod")

	// Single-env manifest reports disabled: nothing is emitted.
	single := `ci:
  config:
    trunk_branch: main
    environments:
      - dev
`
	require.NoError(t, os.WriteFile(manifestPath, []byte(single), 0644))
	singleCfg, err := config.ParseWithKey(manifestPath, "ci")
	require.NoError(t, err)
	assert.False(t, NewHotfixGenerator(singleCfg, tmpDir).Enabled(), "single-env manifest emits nothing")
}

// TestHotfixGenerator_ContextEmitsNonEmptyRollbackSHA guards the rollback_sha
// wiring regression: the context job formerly emitted an empty `rollback_sha=`,
// so the rollback-<deploy> gate (which requires a non-empty rollback_sha) never fired.
// The context job must check out the repo and read the target env's pre-hotfix
// state SHA from the manifest via yq, then emit it as the rollback_sha output.
func TestHotfixGenerator_ContextEmitsNonEmptyRollbackSHA(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	contextJob := extractJobSection(t, content, "context:")
	require.NotEmpty(t, contextJob, "context job section should be present")

	// The context job must check out the repo so the manifest is on disk for yq.
	assert.Contains(t, contextJob, "actions/checkout",
		"context job must check out the repo to read the manifest")

	// It must read the target env's pre-hotfix state SHA from the manifest.
	assert.Contains(t, contextJob, "yq eval",
		"context job must read the rollback SHA from the manifest via yq")
	assert.Contains(t, contextJob, ".state.",
		"context job must read .state.<env>.sha from the manifest")
	assert.Contains(t, contextJob, ".sha",
		"context job must read the state sha field")

	// The empty placeholder echo must be gone, replaced by a non-empty assignment.
	assert.NotContains(t, contextJob, `echo "rollback_sha="`,
		"context job must not emit an empty rollback_sha placeholder")
	assert.Contains(t, contextJob, "rollback_sha=${ROLLBACK_SHA}",
		"context job must emit the resolved rollback SHA as its output")
}

// TestHotfixGenerator_RollbackJobGatedCorrectly confirms the rollback job exists
// and is gated on a non-empty rollback_sha and a failed deploy, mirroring the
// promote workflow's rollback shape.
func TestHotfixGenerator_RollbackJobGatedCorrectly(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	assert.Contains(t, content, "  rollback-service:",
		"a rollback job must be emitted per deploy")
	assert.Contains(t, content,
		"if: always() && needs.context.outputs.rollback_sha != '' && needs.deploy-service.result == 'failure'",
		"rollback job must be gated on a non-empty rollback_sha and a failed deploy")
}

// TestHotfixGenerator_DeployAndRollbackInvokeConfiguredWorkflow guards #678:
// the hotfix deploy and rollback jobs must invoke the configured deploy
// workflow as reusable-workflow calls instead of echoing the deploy they stand
// in for and succeeding. The deploy runs the callback on the merged hotfix
// commit; the rollback re-invokes the same callback keyed on the pre-hotfix
// (N-1) SHA the context job resolved from the manifest.
func TestHotfixGenerator_DeployAndRollbackInvokeConfiguredWorkflow(t *testing.T) {
	dir := writeHotfixDeployStub(t, "environment", "sha", "dry_run")
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), dir)
	content, err := gen.Generate()
	require.NoError(t, err)

	deploy := jobBlock(t, content, "deploy-service")
	assert.Contains(t, deploy, "uses: ./.github/workflows/deploy.yaml",
		"the deploy job must invoke the configured deploy workflow")
	assert.Contains(t, deploy, "with:",
		"the deploy job must thread the callback contract inputs")
	assert.Contains(t, deploy, "environment: ${{ needs.context.outputs.target_env }}",
		"the deploy job must thread the run-time-resolved target environment")
	assert.Contains(t, deploy, "sha: ${{ github.event.pull_request.merge_commit_sha }}",
		"the deploy job must thread the merged hotfix commit")

	rollback := jobBlock(t, content, "rollback-service")
	assert.Contains(t, rollback, "uses: ./.github/workflows/deploy.yaml",
		"the rollback job must re-invoke the configured deploy workflow")
	assert.Contains(t, rollback, "environment: ${{ needs.context.outputs.target_env }}",
		"the rollback job must thread the run-time-resolved target environment")
	assert.Contains(t, rollback, "sha: ${{ needs.context.outputs.rollback_sha }}",
		"the rollback job must key the re-deploy on the pre-hotfix N-1 SHA")

	// The placeholder scaffolding must be gone: a green hotfix run deploys.
	assert.NotContains(t, content, `echo "deploy service`,
		"the deploy job must not be a placeholder echo")
	assert.NotContains(t, content, `echo "rollback service`,
		"the rollback job must not be a placeholder echo")
}

// TestHotfixGenerator_DeployThreadsDryRun guards the dry_run half of the
// callback contract on the hotfix deploy path (#678): a callee that declares
// the dry_run input receives it, exactly as it receives environment and sha.
// The deploy lane only runs on the merged resolution pull request, where
// github.event.inputs is empty, so the null-safe == 'true' comparison forwards
// a real boolean false - and a callee that declares dry_run required: true
// still gets its input instead of failing the reusable-workflow dispatch.
func TestHotfixGenerator_DeployThreadsDryRun(t *testing.T) {
	dir := writeHotfixDeployStub(t, "environment", "sha", "dry_run")
	content, err := NewHotfixGenerator(threeEnvHotfixConfig(), dir).Generate()
	require.NoError(t, err)

	for _, jobID := range []string{"deploy-service", "rollback-service"} {
		block := jobBlock(t, content, jobID)
		assert.Contains(t, block, "dry_run: ${{ github.event.inputs.dry_run == 'true' }}",
			"%s must thread the contract dry_run input to a callee that declares it", jobID)
	}
}

// TestHotfixGenerator_DeployInputGating mirrors the hotfix build path's GM3
// guard for deploys: GitHub Actions rejects a reusable-workflow call that
// passes an input the callee does not declare, so each with: input is gated on
// the callee's declared workflow_call inputs. A callee declaring no contract
// input gets no with: block; a callee declaring only some of them receives
// those alone.
func TestHotfixGenerator_DeployInputGating(t *testing.T) {
	t.Run("no declared inputs", func(t *testing.T) {
		dir := writeHotfixDeployStub(t)
		content, err := NewHotfixGenerator(threeEnvHotfixConfig(), dir).Generate()
		require.NoError(t, err)

		for _, jobID := range []string{"deploy-service", "rollback-service"} {
			block := jobBlock(t, content, jobID)
			assert.NotContains(t, block, "with:",
				"%s must not pass inputs a callee declaring none accepts:\n%s", jobID, block)
		}
	})

	t.Run("environment only", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment")
		content, err := NewHotfixGenerator(threeEnvHotfixConfig(), dir).Generate()
		require.NoError(t, err)

		for _, jobID := range []string{"deploy-service", "rollback-service"} {
			block := jobBlock(t, content, jobID)
			assert.Contains(t, block, "environment: ${{ needs.context.outputs.target_env }}",
				"%s must thread the declared environment input", jobID)
			assert.NotContains(t, block, "      sha:",
				"%s must not pass the sha input a callee does not declare:\n%s", jobID, block)
			assert.NotContains(t, block, "      dry_run:",
				"%s must not pass the dry_run input a callee does not declare:\n%s", jobID, block)
		}
	})

	t.Run("sha and dry_run only", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "sha", "dry_run")
		content, err := NewHotfixGenerator(threeEnvHotfixConfig(), dir).Generate()
		require.NoError(t, err)

		for _, jobID := range []string{"deploy-service", "rollback-service"} {
			block := jobBlock(t, content, jobID)
			assert.Contains(t, block, "sha:",
				"%s must thread the declared sha input", jobID)
			assert.Contains(t, block, "dry_run:",
				"%s must thread the declared dry_run input", jobID)
			assert.NotContains(t, block, "      environment:",
				"%s must not pass the environment input a callee does not declare:\n%s", jobID, block)
		}
	})

	t.Run("cross-repo callback gets the contract inputs", func(t *testing.T) {
		cfg := threeEnvHotfixConfig()
		cfg.Deploys[0].Workflow = "org/satellite/.github/workflows/deploy.yaml@v1"
		// A cross-repo callee cannot be parsed locally, so the caller falls
		// back to the standard callback contract: environment and sha, and
		// dry_run only when the manifest opts in with supports_dry_run.
		content, err := NewHotfixGenerator(cfg, "").Generate()
		require.NoError(t, err)

		deploy := jobBlock(t, content, "deploy-service")
		assert.Contains(t, deploy, "uses: org/satellite/.github/workflows/deploy.yaml@v1")
		assert.Contains(t, deploy, "environment: ${{ needs.context.outputs.target_env }}")
		assert.Contains(t, deploy, "sha: ${{ github.event.pull_request.merge_commit_sha }}")
		assert.NotContains(t, deploy, "dry_run:", "a cross-repo callee gets dry_run only when the manifest opts in with supports_dry_run")

		rollback := jobBlock(t, content, "rollback-service")
		assert.Contains(t, rollback, "uses: org/satellite/.github/workflows/deploy.yaml@v1")
		assert.Contains(t, rollback, "sha: ${{ needs.context.outputs.rollback_sha }}")
		assert.NotContains(t, rollback, "dry_run:", "a cross-repo callee gets dry_run only when the manifest opts in with supports_dry_run")
	})

	t.Run("cross-repo callee opted in with supports_dry_run receives dry_run", func(t *testing.T) {
		cfg := threeEnvHotfixConfig()
		cfg.Deploys[0].Workflow = "org/satellite/.github/workflows/deploy.yaml@v1"
		cfg.Deploys[0].SupportsDryRun = true
		content, err := NewHotfixGenerator(cfg, "").Generate()
		require.NoError(t, err)

		deploy := jobBlock(t, content, "deploy-service")
		assert.Contains(t, deploy, "uses: org/satellite/.github/workflows/deploy.yaml@v1")
		assert.Contains(t, deploy, "environment: ${{ needs.context.outputs.target_env }}")
		assert.Contains(t, deploy, "sha: ${{ github.event.pull_request.merge_commit_sha }}")
		assert.Contains(t, deploy, "dry_run: ${{ github.event.inputs.dry_run == 'true' }}")

		rollback := jobBlock(t, content, "rollback-service")
		assert.Contains(t, rollback, "uses: org/satellite/.github/workflows/deploy.yaml@v1")
		assert.Contains(t, rollback, "sha: ${{ needs.context.outputs.rollback_sha }}")
		assert.Contains(t, rollback, "dry_run: ${{ github.event.inputs.dry_run == 'true' }}")
	})

	t.Run("declared operator input threads through the context matrix", func(t *testing.T) {
		// #697: a manifest-declared deploy input the callee declares must ride
		// the one-entry matrix the context job resolves for the run-time target
		// environment, because env_inputs key on that environment and no
		// generation-time value exists.
		dir := writeHotfixDeployStub(t, "environment", "sha", "replicas")
		cfg := threeEnvHotfixConfig()
		cfg.Deploys[0].Inputs = map[string]interface{}{"replicas": 2}
		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		for _, jobID := range []string{"deploy-service", "rollback-service"} {
			block := jobBlock(t, content, jobID)
			assert.Contains(t, block, "      replicas: ${{ matrix.replicas }}",
				"%s must thread the declared operator input from its matrix entry", jobID)
			assert.Contains(t, block,
				"        include: ${{ fromJSON(needs.context.result == 'success' && needs.context.outputs.deploy_service_matrix || '[]') }}",
				"%s must fan out on the context job's one-entry matrix", jobID)
			assert.Contains(t, block, "      environment: ${{ matrix.environment }}",
				"%s must thread the contract environment from the matrix entry", jobID)
		}
	})

	t.Run("matrix include survives the dispatch path's skipped context job", func(t *testing.T) {
		// The hotfix file carries two triggers: workflow_dispatch runs the
		// plan/apply jobs and pull_request(closed) runs the context/build/
		// deploy/rollback/finalize chain. The context job is skipped on the
		// dispatch path, and a runner that still evaluates every job's
		// strategy there (act v0.2.99's plan executor does, before any if:
		// gate) sees the skipped job's outputs unresolved - act leaves them
		// as the raw "${{ steps.ctx.outputs... }}" text, which fromJSON
		// rejects ("invalid character '$'"), and the raw include scalar then
		// fails the matrix decode fatally. The include expression must
		// therefore stay evaluable on both paths: guard on
		// needs.context.result so a skipped (or failed) context job yields
		// '[]' - a zero-entry matrix that leaves the job skipped exactly as
		// its if: gate already decided - while a succeeded context job
		// threads the real one-entry matrix unchanged. (On GitHub the guard
		// is a no-op: the deploy job's needs gate and the rollback job's
		// rollback_sha output gate both mean the matrix is evaluated only
		// after the context job succeeded.)
		dir := writeHotfixDeployStub(t, "environment", "sha", "replicas")
		cfg := threeEnvHotfixConfig()
		cfg.Deploys[0].Inputs = map[string]interface{}{"replicas": 2}
		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		for _, jobID := range []string{"deploy-service", "rollback-service"} {
			block := jobBlock(t, content, jobID)
			assert.Contains(t, block, "needs.context.result == 'success'",
				"%s must guard the matrix on the context job's result so the skipped-context dispatch path stays evaluable", jobID)
			assert.Contains(t, block, "|| '[]') }}",
				"%s must fall back to an empty matrix when the context job did not succeed", jobID)
			assert.Equal(t, 1, strings.Count(block, "include:"),
				"%s must carry exactly one include line", jobID)
		}
	})

	t.Run("undeclared operator input keeps today's output shape", func(t *testing.T) {
		// A callee that does not declare the operator input must not drag the
		// matrix machinery into the workflow: the input is dropped exactly as
		// before, and the deploy/rollback jobs stay byte-shaped like today.
		dir := writeHotfixDeployStub(t, "environment", "sha")
		cfg := threeEnvHotfixConfig()
		cfg.Deploys[0].Inputs = map[string]interface{}{"replicas": 2}
		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		deploy := jobBlock(t, content, "deploy-service")
		assert.NotContains(t, deploy, "replicas:",
			"an operator input the callee does not declare must not be threaded")
		assert.NotContains(t, deploy, "strategy:",
			"no matrix is needed when nothing threads through it")
		assert.NotContains(t, content, "deploy_service_matrix",
			"the context job must not emit a matrix output nothing consumes")
		assert.NotContains(t, content, "DEFAULT_INPUTS_",
			"no input JSON is routed when no matrix is built")
		assert.Contains(t, deploy, "environment: ${{ needs.context.outputs.target_env }}",
			"the environment line keeps today's form without a matrix")
	})

	t.Run("passthrough operator input stays verbatim without a matrix", func(t *testing.T) {
		// A pure passthrough expression (${{ vars.x }}) resolves at run time by
		// GitHub Actions and does not depend on the target environment, so it
		// emits verbatim in with: and never enters the matrix JSON.
		dir := writeHotfixDeployStub(t, "environment", "region")
		cfg := threeEnvHotfixConfig()
		cfg.Deploys[0].Inputs = map[string]interface{}{
			"region": "${{ vars.DEPLOY_REGION }}",
		}
		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		for _, jobID := range []string{"deploy-service", "rollback-service"} {
			block := jobBlock(t, content, jobID)
			assert.Contains(t, block, "      region: ${{ vars.DEPLOY_REGION }}",
				"%s must emit the passthrough expression verbatim", jobID)
			assert.NotContains(t, block, "strategy:",
				"%s needs no matrix for a passthrough-only input", jobID)
			assert.Contains(t, block, "environment: ${{ needs.context.outputs.target_env }}",
				"%s keeps today's environment line without a matrix", jobID)
		}
		assert.NotContains(t, content, "DEFAULT_INPUTS_SERVICE",
			"a passthrough input must not enter the matrix JSON")
	})

	t.Run("operator input named like a cascade-owned input is dropped", func(t *testing.T) {
		// The lanes' own sha wiring is load-bearing (the merge commit on the
		// deploy lane, the pre-hotfix N-1 SHA on the rollback lane), so an
		// operator wiring `sha` under inputs: cannot override it; the value
		// is dropped exactly as before #697 (when operator inputs were not
		// threaded at all) and the standard line threads once.
		dir := writeHotfixDeployStub(t, "environment", "sha")
		cfg := threeEnvHotfixConfig()
		cfg.Deploys[0].Inputs = map[string]interface{}{"sha": "operators-own-sha"}
		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		deploy := jobBlock(t, content, "deploy-service")
		assert.Contains(t, deploy, "sha: ${{ github.event.pull_request.merge_commit_sha }}",
			"the standard sha wiring must keep threading the merge commit")
		assert.NotContains(t, deploy, "operators-own-sha",
			"an operator input sharing a cascade-owned name must be dropped, not threaded")
		assert.Equal(t, 1, strings.Count(deploy, "      sha:"),
			"the sha input must appear exactly once in the with: block")

		rollback := jobBlock(t, content, "rollback-service")
		assert.Contains(t, rollback, "sha: ${{ needs.context.outputs.rollback_sha }}",
			"the rollback lane must keep threading the pre-hotfix SHA; an operator-wired sha would break the rollback")
		assert.Equal(t, 1, strings.Count(rollback, "      sha:"),
			"the rollback lane's sha input must appear exactly once")
	})

	t.Run("operator-wired image_tag does not duplicate the lane's line", func(t *testing.T) {
		// image_tag is cascade-owned on these lanes (build output on the
		// deploy lane, manifest state on the rollback lane), so an
		// operator-wired value is dropped and the lane's line threads once -
		// emitting both would duplicate the mapping key and GitHub would
		// reject the whole workflow.
		dir := writeHotfixBuildStubOutputs(t,
			[]string{"environment", "sha"},
			[]string{"image_tag", "artifact_id"},
		)
		writeHotfixCallbackStub(t, dir, "deploy.yaml", "environment", "sha", "image_tag")
		cfg := threeEnvHotfixConfig()
		cfg.Deploys[0].DependsOn = []string{"app"}
		cfg.Deploys[0].Inputs = map[string]interface{}{"image_tag": "operators-own-tag"}
		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		deploy := jobBlock(t, content, "deploy-service")
		assert.Contains(t, deploy, "      image_tag: ${{ needs.build-app.outputs.image_tag }}",
			"the deploy lane's build-output image_tag must keep threading")
		assert.NotContains(t, deploy, "operators-own-tag",
			"an operator-wired image_tag must be dropped, not threaded beside the lane's")
		assert.Equal(t, 1, strings.Count(deploy, "      image_tag:"),
			"the image_tag input must appear exactly once in the with: block")

		rollback := jobBlock(t, content, "rollback-service")
		assert.Contains(t, rollback, "      image_tag: ${{ needs.context.outputs.rollback_image_tag }}",
			"the rollback lane's state-sourced image_tag must keep threading")
		assert.Equal(t, 1, strings.Count(rollback, "      image_tag:"),
			"the rollback lane's image_tag must appear exactly once")
	})

	t.Run("byte-identical when the operator input is undeclared", func(t *testing.T) {
		// The hard #697 constraint: an operator input the callee does not
		// declare changes nothing at all - the output is byte-identical to a
		// manifest that declares no deploy inputs in the first place.
		dir := writeHotfixDeployStub(t, "environment", "sha")

		withInputs := threeEnvHotfixConfig()
		withInputs.Deploys[0].Inputs = map[string]interface{}{"replicas": 2}
		got, err := NewHotfixGenerator(withInputs, dir).Generate()
		require.NoError(t, err)

		withoutInputs := threeEnvHotfixConfig()
		want, err := NewHotfixGenerator(withoutInputs, dir).Generate()
		require.NoError(t, err)

		assert.Equal(t, want, got,
			"a deploy whose operator input the callee does not declare must generate byte-identical output to a deploy with no inputs at all")
	})
}

// hotfixDeployInputConfig returns the three-env hotfix config with the service
// deploy's operator inputs and env_inputs set to the given maps, the shared
// fixture for the #697 deploy-input threading tests.
func hotfixDeployInputConfig(inputs map[string]interface{}, envInputs map[string]map[string]interface{}) *config.TrunkConfig {
	cfg := threeEnvHotfixConfig()
	cfg.Deploys[0].Inputs = inputs
	cfg.Deploys[0].EnvInputs = envInputs
	return cfg
}

// TestHotfixGenerator_DeployMatrixPreflight guards the context job's half of
// the #697 deploy-input threading: the context step becomes a preflight for
// the deploy lane, building promote's DEFAULT_INPUTS/ENV_INPUTS JSON at
// generation time, routing it through step env: (the injection-hardened
// pattern), and resolving the one matrix entry for the run-time target
// environment with jq on TARGET_ENV. state.* refs resolve at generation time
// through SetState exactly as promote resolves them.
func TestHotfixGenerator_DeployMatrixPreflight(t *testing.T) {
	t.Run("context emits the matrix output and env-routed input JSON", func(t *testing.T) {
		dir := writeHotfixDeployStub(t, "environment", "sha", "replicas")
		cfg := hotfixDeployInputConfig(
			map[string]interface{}{"replicas": 2},
			map[string]map[string]interface{}{
				"test": {"replicas": 4},
				"prod": {"replicas": 6},
			},
		)
		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		contextJob := extractJobSection(t, content, "context:")
		require.NotEmpty(t, contextJob, "context job section should be present")

		// The context job exposes the matrix as an output the deploy and
		// rollback jobs fan out on.
		assert.Contains(t, contextJob, "deploy_service_matrix: ${{ steps.ctx.outputs.deploy_service_matrix }}",
			"the context job must expose the deploy matrix as an output")

		// The input JSON rides env: indirection, never a shell quote literal,
		// mirroring promote's Build Deploy Matrices step.
		assert.Contains(t, contextJob, `DEFAULT_INPUTS_SERVICE: '{"replicas":2}'`,
			"the default inputs must route through env: as serialized JSON")
		assert.Contains(t, contextJob, `ENV_INPUTS_SERVICE: '{"prod":{"replicas":6},"test":{"replicas":4}}'`,
			"the env_inputs must route through env: keyed per environment (sorted keys, json.Marshal order)")

		// The script merges the default inputs with the resolved target
		// environment's override and appends the environment key, then emits
		// the one-entry matrix.
		for _, line := range []string{
			`DEFAULT_INPUTS="$DEFAULT_INPUTS_SERVICE"`,
			`ENV_INPUTS="$ENV_INPUTS_SERVICE"`,
			`ENV_OVERRIDE=$(echo "$ENV_INPUTS" | jq -c --arg env "$TARGET_ENV" '.[$env] // {}')`,
			`RESOLVED=$(echo "$DEFAULT_INPUTS" | jq -c --argjson override "$ENV_OVERRIDE" '. + $override')`,
			`RESOLVED=$(echo "$RESOLVED" | jq -c --arg env "$TARGET_ENV" '. + {environment: $env}')`,
			`MATRIX_SERVICE="[$RESOLVED]"`,
			`echo "deploy_service_matrix=${MATRIX_SERVICE}"`,
		} {
			assert.Contains(t, contextJob, line,
				"the context step must resolve the one-entry matrix the promote way: %q", line)
		}
	})

	t.Run("state refs resolve into the env payload at generation time", func(t *testing.T) {
		// A ${{ state.<env>.<field> }} reference resolves at generation time
		// against the named environment, exactly as promote resolves the same
		// deploy input: the default-level state ref seeds every env entry of
		// the ENV_INPUTS payload, so the run-time merge selects the already
		// resolved value.
		dir := writeHotfixDeployStub(t, "environment", "sha", "prev")
		cfg := hotfixDeployInputConfig(
			map[string]interface{}{"prev": "${{ state.prod.version }}"},
			nil,
		)
		gen := NewHotfixGenerator(cfg, dir)
		gen.SetState(map[string]*config.EnvState{
			"prod": {Version: "v2.0.0"},
		})
		content, err := gen.Generate()
		require.NoError(t, err)

		contextJob := extractJobSection(t, content, "context:")
		require.NotEmpty(t, contextJob, "context job section should be present")
		assert.Contains(t, contextJob, `DEFAULT_INPUTS_SERVICE: '{}'`,
			"a default-level state ref must not sit in the default payload (promote moves it to the env entries)")
		assert.Contains(t, contextJob, `ENV_INPUTS_SERVICE: '{"dev":{"prev":"v2.0.0"},"prod":{"prev":"v2.0.0"},"test":{"prev":"v2.0.0"}}'`,
			"the resolved state ref must seed every env entry of the payload (sorted keys, json.Marshal order)")

		deploy := jobBlock(t, content, "deploy-service")
		assert.Contains(t, deploy, "      prev: ${{ matrix.prev }}",
			"the state-ref input must thread from the matrix entry")
		assert.NotContains(t, content, "state.prod.version",
			"the raw state reference must not survive into the emitted workflow")
	})

	t.Run("unresolved state ref keeps the raw expression like promote", func(t *testing.T) {
		// The matrix payload is promote's: an unresolved state ref keeps the
		// raw expression rather than failing generation, and the surviving
		// ${{ state.* }} text fails loudly when GitHub parses the workflow.
		// (The hotfix build lane fails generation instead; the deploy lane
		// deliberately matches promote, its oracle for this payload.)
		dir := writeHotfixDeployStub(t, "environment", "sha", "prev")
		cfg := hotfixDeployInputConfig(
			map[string]interface{}{"prev": "${{ state.prod.version }}"},
			nil,
		)
		gen := NewHotfixGenerator(cfg, dir)
		gen.SetState(map[string]*config.EnvState{})
		_, err := gen.Generate()
		require.NoError(t, err,
			"an unresolved state ref on the deploy matrix path must keep promote's keep-raw semantics, not fail generation")

		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)
		assert.Contains(t, content, "state.prod.version",
			"the raw state reference must stay visible in the payload rather than being silently dropped")
	})

	t.Run("env-inputs-only key threads without a default", func(t *testing.T) {
		// A key that exists only under env_inputs (no inputs: default) still
		// threads: the matrix entry carries the resolved target env's value.
		dir := writeHotfixDeployStub(t, "environment", "sha", "replicas")
		cfg := hotfixDeployInputConfig(
			nil,
			map[string]map[string]interface{}{
				"test": {"replicas": 4},
				"prod": {"replicas": 6},
			},
		)
		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		deploy := jobBlock(t, content, "deploy-service")
		assert.Contains(t, deploy, "      replicas: ${{ matrix.replicas }}",
			"an env-inputs-only key must thread from the matrix entry")
		contextJob := extractJobSection(t, content, "context:")
		assert.Contains(t, contextJob, `DEFAULT_INPUTS_SERVICE: '{}'`,
			"no default payload keys exist for an env-inputs-only input")
	})

	t.Run("matrix-referencing input is left out", func(t *testing.T) {
		// The hotfix deploy's matrix is a synthetic one-entry construct; an
		// operator value referencing ${{ matrix.* }} - whole, embedded, or
		// deeper inside an expression - has no leg set to resolve against
		// (promote substitutes per promotion; hotfix has none), so it is left
		// out rather than threaded as a literal the callback would receive
		// verbatim. A threadable key beside it still rides the matrix, which
		// keeps this assertion non-vacuous: the payload exists and must not
		// carry the dropped key.
		dir := writeHotfixDeployStub(t, "environment", "sha", "os", "image", "runner", "replicas")
		cfg := hotfixDeployInputConfig(
			map[string]interface{}{
				"os":       "${{ matrix.os }}",
				"image":    "img-${{ matrix.os }}",
				"runner":   "${{ format('{0}', matrix.os) }}",
				"replicas": 2,
			},
			nil,
		)
		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		deploy := jobBlock(t, content, "deploy-service")
		assert.NotContains(t, deploy, "matrix.os",
			"a matrix-referencing operator value must not be threaded in any form")
		assert.Contains(t, deploy, "      replicas: ${{ matrix.replicas }}",
			"a non-matrix-referencing key beside the dropped ones must still thread")

		contextJob := extractJobSection(t, content, "context:")
		require.NotEmpty(t, contextJob, "context job section should be present")
		assert.Contains(t, contextJob, `"replicas":2`,
			"the threadable key rides the payload (this is what makes the os assertions below meaningful)")
		for _, dropped := range []string{`"os"`, `"image"`, `"runner"`, `matrix.os`} {
			assert.NotContains(t, contextJob, dropped,
				"a matrix-referencing value must not ride the matrix JSON: %q", dropped)
		}
	})

	t.Run("needs-referencing input is left out", func(t *testing.T) {
		// Both lanes need only `context` in common (the deploy lane adds the
		// builds, the rollback lane the failing deploy), so a needs.build-*
		// reference resolves on one lane but not the other, where actionlint
		// rejects it. Such values are dropped on both lanes, the same filter
		// the hotfix build lane applies.
		dir := writeHotfixDeployStub(t, "environment", "sha", "upstream", "fix", "note")
		cfg := hotfixDeployInputConfig(
			map[string]interface{}{
				"upstream": "${{ needs.build-app.outputs.image_tag }}",
				"fix":      "sha-${{ needs.setup.outputs.fix_sha }}",
				"note":     "needs.setup",
			},
			nil,
		)
		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		for _, jobID := range []string{"deploy-service", "rollback-service"} {
			block := jobBlock(t, content, jobID)
			assert.NotContains(t, block, "needs.build-app.outputs.image_tag",
				"%s must not thread a build-output reference; the rollback lane cannot resolve it", jobID)
			assert.NotContains(t, block, "needs.setup.outputs.fix_sha",
				"%s must not thread a needs reference to a job not in its needs list", jobID)
			assert.NotContains(t, block, "      upstream:",
				"%s must leave the needs-referencing input out entirely", jobID)
			assert.NotContains(t, block, "      fix:",
				"%s must leave the embedded needs-referencing input out entirely", jobID)
			// A literal merely containing the text "needs.setup" is not a
			// needs reference; on the deploy lane it rides the matrix like
			// any other literal (the build lane renders it verbatim instead).
			assert.Contains(t, block, "      note: ${{ matrix.note }}",
				"a literal merely containing the text needs.setup is not a needs reference and must thread (via the matrix, like every deploy literal)", jobID)
		}
		assert.NotContains(t, content, "needs.build-app.outputs.image_tag",
			"a needs reference must not survive anywhere in the emitted workflow")
		assert.NotContains(t, content, "needs.setup.outputs.fix_sha",
			"an embedded needs reference must not survive anywhere either")
		contextJob := extractJobSection(t, content, "context:")
		assert.Contains(t, contextJob, `"note":"needs.setup"`,
			"the literal rides the matrix payload verbatim")
	})

	t.Run("passthrough needs a default; env-only passthroughs drop", func(t *testing.T) {
		// Only a passthrough whose inputs: default is itself a passthrough
		// threads (the default value, verbatim). An env_inputs-only
		// passthrough has no generation-time value that is correct for the
		// run-time-resolved target environment, and passing another
		// environment's expression would be silently wrong, so those keys -
		// and a passthrough override of a literal default - drop entirely.
		dir := writeHotfixDeployStub(t, "environment", "sha", "region", "role", "flavor")
		cfg := hotfixDeployInputConfig(
			map[string]interface{}{"region": "${{ vars.DEPLOY_REGION }}"},
			map[string]map[string]interface{}{
				"test": {"role": "${{ vars.TEST_ROLE }}"},
				"prod": {"role": "${{ vars.PROD_ROLE }}", "flavor": "${{ vars.PROD_FLAVOR }}"},
			},
		)
		cfg.Deploys[0].Inputs["flavor"] = "literal-default"
		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		deploy := jobBlock(t, content, "deploy-service")
		assert.Contains(t, deploy, "      region: ${{ vars.DEPLOY_REGION }}",
			"a default-level passthrough threads its default verbatim")
		assert.NotContains(t, deploy, "role:",
			"an env_inputs-only passthrough must drop: no generation-time value is correct for the resolved target env")
		assert.NotContains(t, deploy, "flavor: ${{ vars.PROD_FLAVOR }}",
			"a passthrough override of a non-passthrough default must drop rather than emit another env's expression")
		assert.NotContains(t, deploy, "TEST_ROLE",
			"no other environment's passthrough expression may leak onto the hotfix lane")
		assert.NotContains(t, deploy, "PROD_ROLE",
			"no other environment's passthrough expression may leak onto the hotfix lane")

		// The literal-default key with a passthrough override drops as a
		// whole (not even the literal threads), so nothing duplicates or
		// half-threads it.
		assert.NotContains(t, deploy, "flavor:",
			"a key with a passthrough override and a literal default drops entirely rather than half-threading")
	})

	t.Run("component scope keeps the flat reads for matrix inputs", func(t *testing.T) {
		// The matrix payload derives from the manifest's inputs/env_inputs, so
		// a component-scoped hotfix workflow resolves it exactly like the
		// single-component one (only the state reads are component-scoped).
		dir := writeHotfixDeployStub(t, "environment", "sha", "replicas")
		cfg := hotfixDeployInputConfig(
			map[string]interface{}{"replicas": 2},
			map[string]map[string]interface{}{"test": {"replicas": 4}},
		)
		content, err := NewHotfixGenerator(cfg, dir, WithHotfixComponentName("api")).Generate()
		require.NoError(t, err)

		deploy := jobBlock(t, content, "deploy-service")
		assert.Contains(t, deploy, "      replicas: ${{ matrix.replicas }}",
			"the component-scoped deploy must thread the matrix input the same way")
		assert.Contains(t, deploy,
			"        include: ${{ fromJSON(needs.context.result == 'success' && needs.context.outputs.deploy_service_matrix || '[]') }}",
			"the component-scoped deploy must fan out on the same matrix")
	})
}

// TestHotfixGenerator_DeployThreadsImageRefs guards the image half of #697:
// the deploy lane threads image_tag/image_digest from the depends_on build
// jobs' workflow_call outputs (orchestrate's direct-dependency rule), and the
// rollback lane reads the N-1 image refs from live manifest state in the
// context job (version for the tag, the first non-empty builds artifact_id
// for the digest, promote's first-non-empty rule).
func TestHotfixGenerator_DeployThreadsImageRefs(t *testing.T) {
	t.Run("deploy lane threads build outputs", func(t *testing.T) {
		dir := writeHotfixBuildStubOutputs(t,
			[]string{"environment", "sha"},
			[]string{"image_tag", "artifact_id"},
		)
		writeHotfixCallbackStub(t, dir, "deploy.yaml", "environment", "sha", "image_tag", "image_digest")
		cfg := threeEnvHotfixConfig()
		cfg.Deploys[0].DependsOn = []string{"app"}
		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		deploy := jobBlock(t, content, "deploy-service")
		assert.Contains(t, deploy, "      image_tag: ${{ needs.build-app.outputs.image_tag }}",
			"the deploy lane must thread image_tag from the depends_on build's output")
		assert.Contains(t, deploy, "      image_digest: ${{ needs.build-app.outputs.artifact_id }}",
			"the deploy lane must thread image_digest from the depends_on build's artifact_id output")
	})

	t.Run("rollback lane threads manifest-state refs", func(t *testing.T) {
		dir := writeHotfixBuildStubOutputs(t,
			[]string{"environment", "sha"},
			[]string{"image_tag", "artifact_id"},
		)
		writeHotfixCallbackStub(t, dir, "deploy.yaml", "environment", "sha", "image_tag", "image_digest")
		cfg := threeEnvHotfixConfig()
		cfg.Deploys[0].DependsOn = []string{"app"}
		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		rollback := jobBlock(t, content, "rollback-service")
		assert.Contains(t, rollback, "      image_tag: ${{ needs.context.outputs.rollback_image_tag }}",
			"the rollback lane must thread the N-1 image tag from the context job")
		assert.Contains(t, rollback, "      image_digest: ${{ needs.context.outputs.rollback_image_digest }}",
			"the rollback lane must thread the N-1 image digest from the context job")

		contextJob := extractJobSection(t, content, "context:")
		require.NotEmpty(t, contextJob, "context job section should be present")
		assert.Contains(t, contextJob, "rollback_image_tag: ${{ steps.ctx.outputs.rollback_image_tag }}",
			"the context job must expose the N-1 image tag output")
		assert.Contains(t, contextJob, "rollback_image_digest: ${{ steps.ctx.outputs.rollback_image_digest }}",
			"the context job must expose the N-1 image digest output")
		// The tag read mirrors the rollback_sha read; the digest read is
		// promote's first-non-empty rule over the sorted build names.
		assert.Contains(t, contextJob, `ROLLBACK_IMAGE_TAG=$(yq eval ".$MANIFEST_KEY.state.${TARGET_ENV}.version // \"\"" "$MANIFEST_FILE")`,
			"the context step must read the N-1 version as the rollback image tag")
		assert.Contains(t, contextJob, `ROLLBACK_IMAGE_DIGEST=$(yq eval "[.$MANIFEST_KEY.state.${TARGET_ENV}.builds // {} | to_entries | sort_by(.key) | .[].value.artifact_id // \"\" | select(. != \"\")] | .[0] // \"\"" "$MANIFEST_FILE")`,
			"the context step must read the first non-empty build artifact_id as the rollback image digest, tolerating an env with no builds map")
		assert.Contains(t, contextJob, `echo "rollback_image_tag=${ROLLBACK_IMAGE_TAG}"`,
			"the N-1 image tag must be emitted as a context output")
		assert.Contains(t, contextJob, `echo "rollback_image_digest=${ROLLBACK_IMAGE_DIGEST}"`,
			"the N-1 image digest must be emitted as a context output")
	})

	t.Run("component scope reads the component state subtree", func(t *testing.T) {
		dir := writeHotfixBuildStubOutputs(t,
			[]string{"environment", "sha"},
			[]string{"image_tag", "artifact_id"},
		)
		writeHotfixCallbackStub(t, dir, "deploy.yaml", "environment", "sha", "image_tag", "image_digest")
		cfg := threeEnvHotfixConfig()
		cfg.Deploys[0].DependsOn = []string{"app"}
		content, err := NewHotfixGenerator(cfg, dir, WithHotfixComponentName("api")).Generate()
		require.NoError(t, err)

		contextJob := extractJobSection(t, content, "context:")
		require.NotEmpty(t, contextJob, "context job section should be present")
		assert.Contains(t, contextJob, `ROLLBACK_IMAGE_TAG=$(yq eval ".$MANIFEST_KEY.state.components.api.${TARGET_ENV}.version // \"\"" "$MANIFEST_FILE")`,
			"the component-scoped context job must read the component's own state subtree for the tag")
		assert.Contains(t, contextJob, `ROLLBACK_IMAGE_DIGEST=$(yq eval "[.$MANIFEST_KEY.state.components.api.${TARGET_ENV}.builds // {} | to_entries | sort_by(.key) | .[].value.artifact_id // \"\" | select(. != \"\")] | .[0] // \"\"" "$MANIFEST_FILE")`,
			"the component-scoped context job must read the component's own builds for the digest")
		assert.NotContains(t, contextJob, `state.${TARGET_ENV}.version`,
			"the component-scoped read must not fall back to the flat state path")
	})

	t.Run("build without outputs leaves the deploy lane without image inputs", func(t *testing.T) {
		// No depends_on build declares the outputs, so the deploy lane has no
		// source and must omit the inputs; the rollback lane still threads the
		// manifest-state refs, which need no build output.
		dir := writeHotfixBuildStub(t, "environment", "sha")
		writeHotfixCallbackStub(t, dir, "deploy.yaml", "environment", "sha", "image_tag", "image_digest")
		cfg := threeEnvHotfixConfig()
		cfg.Deploys[0].DependsOn = []string{"app"}
		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		deploy := jobBlock(t, content, "deploy-service")
		assert.NotContains(t, deploy, "image_tag:",
			"the deploy lane must not reference an output the build does not declare")
		assert.NotContains(t, deploy, "image_digest:",
			"the deploy lane must not reference an artifact_id the build does not declare")

		rollback := jobBlock(t, content, "rollback-service")
		assert.Contains(t, rollback, "      image_tag: ${{ needs.context.outputs.rollback_image_tag }}",
			"the rollback lane still threads the state-sourced image tag")
		assert.Contains(t, rollback, "      image_digest: ${{ needs.context.outputs.rollback_image_digest }}",
			"the rollback lane still threads the state-sourced image digest")
	})

	t.Run("image inputs gated on declaration", func(t *testing.T) {
		// The build declares the outputs but the callee declares neither image
		// input, so nothing threads and the context job emits neither rollback
		// image output.
		dir := writeHotfixBuildStubOutputs(t,
			[]string{"environment", "sha"},
			[]string{"image_tag", "artifact_id"},
		)
		writeHotfixCallbackStub(t, dir, "deploy.yaml", "environment", "sha")
		cfg := threeEnvHotfixConfig()
		cfg.Deploys[0].DependsOn = []string{"app"}
		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		for _, jobID := range []string{"deploy-service", "rollback-service"} {
			block := jobBlock(t, content, jobID)
			assert.NotContains(t, block, "image_tag:",
				"%s must not pass the image_tag input a callee does not declare", jobID)
			assert.NotContains(t, block, "image_digest:",
				"%s must not pass the image_digest input a callee does not declare", jobID)
		}
		contextJob := extractJobSection(t, content, "context:")
		assert.NotContains(t, contextJob, "rollback_image_tag",
			"the context job must not emit a rollback image output nothing consumes")
		assert.NotContains(t, contextJob, "rollback_image_digest",
			"the context job must not emit a rollback image output nothing consumes")
	})

	t.Run("image_digest alone threads without image_tag", func(t *testing.T) {
		// The two image inputs gate independently, mirroring promote's
		// additive image_digest threading.
		dir := writeHotfixBuildStubOutputs(t,
			[]string{"environment", "sha"},
			[]string{"image_tag", "artifact_id"},
		)
		writeHotfixCallbackStub(t, dir, "deploy.yaml", "environment", "sha", "image_digest")
		cfg := threeEnvHotfixConfig()
		cfg.Deploys[0].DependsOn = []string{"app"}
		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		deploy := jobBlock(t, content, "deploy-service")
		assert.Contains(t, deploy, "      image_digest: ${{ needs.build-app.outputs.artifact_id }}",
			"a callee declaring only image_digest must still receive it")
		assert.NotContains(t, deploy, "image_tag:",
			"a callee not declaring image_tag must not receive it")

		rollback := jobBlock(t, content, "rollback-service")
		assert.Contains(t, rollback, "      image_digest: ${{ needs.context.outputs.rollback_image_digest }}",
			"the rollback lane threads image_digest alone too")
		assert.NotContains(t, rollback, "image_tag:",
			"the rollback lane must not thread an undeclared image_tag")

		contextJob := extractJobSection(t, content, "context:")
		assert.Contains(t, contextJob, "rollback_image_digest: ${{ steps.ctx.outputs.rollback_image_digest }}",
			"the context job emits only the digest output")
		assert.NotContains(t, contextJob, "rollback_image_tag",
			"the context job must not emit an unconsumed tag output")
	})

	t.Run("cross-repo build is assumed to declare artifact_id only", func(t *testing.T) {
		// A cross-repo build cannot be parsed locally, so the deploy lane
		// assumes the callback contract's artifact_id output (crossRepoOutputs)
		// and threads image_digest but not image_tag, which no contract
		// output backs.
		dir := writeHotfixDeployStub(t, "environment", "sha", "image_tag", "image_digest")
		cfg := threeEnvHotfixConfig()
		cfg.Builds[0].Workflow = "org/satellite/.github/workflows/build.yaml@v1"
		cfg.Deploys[0].DependsOn = []string{"app"}
		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		deploy := jobBlock(t, content, "deploy-service")
		assert.Contains(t, deploy, "      image_digest: ${{ needs.build-app.outputs.artifact_id }}",
			"the assumed artifact_id output backs image_digest for a cross-repo build")
		assert.NotContains(t, deploy, "image_tag: ${{ needs.build-app.outputs.image_tag }}",
			"no assumed output backs image_tag for a cross-repo build")
	})
}

// TestHotfixGenerator_DeployRequiredInputCheck guards the #697 generate-time
// check, the hotfix port of promote's validateRequiredInputs: a deploy whose
// callback declares a required input no hotfix lane can supply fails
// generation with a message naming the deploy and the input.
func TestHotfixGenerator_DeployRequiredInputCheck(t *testing.T) {
	t.Run("required input no lane supplies fails generation", func(t *testing.T) {
		dir := writeHotfixDeployStubRequired(t, map[string]bool{
			"environment": true,
			"zone":        true,
		})
		cfg := threeEnvHotfixConfig()
		_, err := NewHotfixGenerator(cfg, dir).Generate()
		require.Error(t, err,
			"a required input nothing supplies must fail generation instead of emitting a dispatch GitHub would reject")
		assert.Contains(t, err.Error(), "deploy-service requires input 'zone'",
			"the error must name the deploy and the input")
		assert.Contains(t, err.Error(), "cannot be provided in the hotfix workflow",
			"the error must say which workflow cannot provide it")
		assert.Contains(t, err.Error(), "required input validation failed",
			"the error keeps promote's validation-failed framing")
	})

	t.Run("required operator input passed by the manifest passes", func(t *testing.T) {
		dir := writeHotfixDeployStubRequired(t, map[string]bool{
			"environment": true,
			"zone":        true,
		})
		cfg := hotfixDeployInputConfig(map[string]interface{}{"zone": "us-east-1"}, nil)
		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err,
			"a required input the manifest passes under inputs: is supplied by the matrix and must generate")
		deploy := jobBlock(t, content, "deploy-service")
		assert.Contains(t, deploy, "      zone: ${{ matrix.zone }}",
			"the required operator input must actually be threaded")
	})

	t.Run("required operator input passed only by env_inputs passes", func(t *testing.T) {
		dir := writeHotfixDeployStubRequired(t, map[string]bool{
			"environment": true,
			"zone":        true,
		})
		cfg := hotfixDeployInputConfig(nil, map[string]map[string]interface{}{
			"test": {"zone": "us-test-1"},
			"prod": {"zone": "us-prod-1"},
		})
		_, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err,
			"a required input the manifest passes under env_inputs: is supplied by the matrix and must generate")
	})

	t.Run("required image inputs fail on the deploy lane with no producing build", func(t *testing.T) {
		// No depends_on build declares the image_tag / artifact_id outputs,
		// so the deploy lane has no source for either input and omits the
		// with: lines. The rollback lane still reads both refs from manifest
		// state, but that is not enough: both lanes call the callback, so a
		// required input must be suppliable on each, and the deploy lane's
		// dispatch would fail - generation must refuse and name the lane.
		dir := writeHotfixBuildStub(t, "environment", "sha")
		writeHotfixDeployStubRequiredIn(t, dir, map[string]bool{
			"environment":  true,
			"image_tag":    true,
			"image_digest": true,
		})
		cfg := threeEnvHotfixConfig()
		cfg.Deploys[0].DependsOn = []string{"app"}
		_, err := NewHotfixGenerator(cfg, dir).Generate()
		require.Error(t, err,
			"the rollback lane's manifest-state reads do not help the deploy lane: a required image input with no depends_on build declaring the output must fail generation")
		assert.Contains(t, err.Error(),
			"deploy-service requires input 'image_tag' but the hotfix deploy lane cannot supply it",
			"the error must name the deploy, the input, and the lane that cannot supply it")
		assert.Contains(t, err.Error(),
			"depends_on build's declared image_tag output",
			"the error must say where the deploy lane sources image_tag")
		assert.Contains(t, err.Error(),
			"deploy-service requires input 'image_digest' but the hotfix deploy lane cannot supply it",
			"the digest divergence must be reported too")
		assert.Contains(t, err.Error(),
			"depends_on build's declared artifact_id output",
			"the error must say where the deploy lane sources image_digest")
		assert.Contains(t, err.Error(), "required input validation failed",
			"the error keeps promote's validation-failed framing")
	})

	t.Run("required image inputs pass when a depends_on build outputs them", func(t *testing.T) {
		// The depends_on build declares the image_tag / artifact_id outputs,
		// so the deploy lane threads both from the build job's outputs while
		// the rollback lane keeps its manifest-state source: every lane that
		// calls the callback supplies the inputs, so generation succeeds.
		dir := writeHotfixBuildStubOutputs(t, []string{"environment", "sha"}, []string{"image_tag", "artifact_id"})
		writeHotfixDeployStubRequiredIn(t, dir, map[string]bool{
			"environment":  true,
			"image_tag":    true,
			"image_digest": true,
		})
		cfg := threeEnvHotfixConfig()
		cfg.Deploys[0].DependsOn = []string{"app"}
		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err,
			"with a depends_on build declaring the outputs, both hotfix lanes supply the required image inputs and generation must succeed")

		deploy := jobBlock(t, content, "deploy-service")
		assert.Contains(t, deploy, "      image_tag: ${{ needs.build-app.outputs.image_tag }}",
			"the deploy lane is the lane that was starving image_tag; it must now thread the build's output")
		assert.Contains(t, deploy, "      image_digest: ${{ needs.build-app.outputs.artifact_id }}",
			"the deploy lane must thread the build's artifact_id as image_digest")
		rollback := jobBlock(t, content, "rollback-service")
		assert.Contains(t, rollback, "      image_tag: ${{ needs.context.outputs.rollback_image_tag }}",
			"the rollback lane keeps its manifest-state source for image_tag")
		assert.Contains(t, rollback, "      image_digest: ${{ needs.context.outputs.rollback_image_digest }}",
			"the rollback lane keeps its manifest-state source for image_digest")
	})

	t.Run("required contract inputs pass", func(t *testing.T) {
		dir := writeHotfixDeployStubRequired(t, map[string]bool{
			"environment": true,
			"sha":         true,
			"dry_run":     true,
		})
		_, err := NewHotfixGenerator(threeEnvHotfixConfig(), dir).Generate()
		require.NoError(t, err,
			"the contract inputs are supplied by both lanes and must not fail generation")
	})

	t.Run("required passthrough input passes", func(t *testing.T) {
		dir := writeHotfixDeployStubRequired(t, map[string]bool{
			"environment": true,
			"region":      true,
		})
		cfg := hotfixDeployInputConfig(map[string]interface{}{"region": "${{ vars.DEPLOY_REGION }}"}, nil)
		_, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err,
			"a required input supplied as a verbatim passthrough must not fail generation")
	})

	t.Run("matrix-referencing input is not suppliable", func(t *testing.T) {
		// The hotfix deploy matrix is synthetic; a ${{ matrix.* }} value has
		// no leg to resolve against, so it cannot supply a required input.
		dir := writeHotfixDeployStubRequired(t, map[string]bool{
			"environment": true,
			"os":          true,
		})
		cfg := hotfixDeployInputConfig(map[string]interface{}{"os": "${{ matrix.os }}"}, nil)
		_, err := NewHotfixGenerator(cfg, dir).Generate()
		require.Error(t, err,
			"a required input whose only manifest value references matrix.* has no hotfix source and must fail generation")
		assert.Contains(t, err.Error(), "deploy-service requires input 'os'",
			"the error must name the deploy and the input")
	})

	t.Run("cross-repo deploy is not checked", func(t *testing.T) {
		// A cross-repo callee cannot be parsed locally, so its required-input
		// set is unknowable and the check skips it, mirroring promote.
		dir := writeHotfixDeployStubRequired(t, map[string]bool{"environment": true})
		cfg := threeEnvHotfixConfig()
		cfg.Deploys[0].Workflow = "org/satellite/.github/workflows/deploy.yaml@v1"
		_, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err,
			"a cross-repo deploy callback cannot be parsed and must not fail the check")
	})

	t.Run("available list names the manifest-declared inputs", func(t *testing.T) {
		dir := writeHotfixDeployStubRequired(t, map[string]bool{
			"environment": true,
			"zone":        true,
			"flavor":      true,
		})
		cfg := hotfixDeployInputConfig(map[string]interface{}{"zone": "us-east-1"}, nil)
		_, err := NewHotfixGenerator(cfg, dir).Generate()
		require.Error(t, err)
		assert.Contains(t, err.Error(),
			"(available: environment, sha, dry_run, image_tag, image_digest, zone)",
			"the error's available list must include the manifest-declared inputs")
	})
}

// writeHotfixBuildStubOutputs stages a reusable build-callback workflow
// declaring the given workflow_call inputs and outputs into a temp repo
// layout, returning the base directory. The outputs matter to the hotfix
// deploy lane, which sources image_tag/image_digest from the depends_on
// builds' declared outputs; each declared output is emitted by the stub job
// so actionlint resolves the caller's needs.<build>.outputs.<name> references
// under full strictness.
func writeHotfixBuildStubOutputs(t *testing.T, inputNames, outputNames []string) string {
	t.Helper()
	dir := t.TempDir()
	writeHotfixCallbackStubOutputs(t, dir, "build.yaml", inputNames, outputNames)
	return dir
}

// writeHotfixCallbackStubOutputs writes a reusable callback workflow declaring
// the given input names and workflow_call output names at
// .github/workflows/<name> under dir. Inputs render exactly like
// writeHotfixCallbackStub (dry_run as boolean); each output is declared on the
// workflow_call block, mapped from the stub job's outputs, and emitted by a
// step so the stub is a valid, resolvable callee.
func writeHotfixCallbackStubOutputs(t *testing.T, dir, name string, inputNames, outputNames []string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755))
	var inputs strings.Builder
	for _, in := range inputNames {
		typ := "string"
		if in == "dry_run" {
			typ = "boolean"
		}
		fmt.Fprintf(&inputs, "      %s:\n        required: false\n        type: %s\n", in, typ)
	}
	var callOutputs, jobOutputs, echoStep strings.Builder
	for _, out := range outputNames {
		fmt.Fprintf(&callOutputs, "      %s:\n        description: stub output\n        value: ${{ jobs.callback.outputs.%s }}\n", out, out)
		fmt.Fprintf(&jobOutputs, "        %s: ${{ steps.stub.outputs.%s }}\n", out, out)
		fmt.Fprintf(&echoStep, "          echo \"%s=stub-%s\" >> \"$GITHUB_OUTPUT\"\n", out, out)
	}
	callOutputsBlock := ""
	if len(outputNames) > 0 {
		callOutputsBlock = "    outputs:\n" + callOutputs.String()
	}
	jobOutputsBlock := ""
	echoBlock := ""
	if len(outputNames) > 0 {
		jobOutputsBlock = "    outputs:\n" + jobOutputs.String()
		echoBlock = "      - id: stub\n        run: |\n" + echoStep.String()
	}
	stub := fmt.Sprintf(`name: Callback
on:
  workflow_call:
    inputs:
%s
%sjobs:
  callback:
    runs-on: ubuntu-latest
%s    steps:
%s      - run: 'true'
`, inputs.String(), callOutputsBlock, jobOutputsBlock, echoBlock)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".github", "workflows", name), []byte(stub), 0o644))
}

// writeHotfixDeployStubRequired writes a deploy-callback stub whose
// workflow_call inputs carry the caller-chosen required flags into a temp repo
// layout, returning the base directory. required: true entries carry no
// default, so ParseWorkflowRequiredInputs counts them; dry_run renders as a
// boolean input like writeHotfixCallbackStub.
func writeHotfixDeployStubRequired(t *testing.T, required map[string]bool) string {
	t.Helper()
	dir := t.TempDir()
	writeHotfixDeployStubRequiredIn(t, dir, required)
	return dir
}

// writeHotfixDeployStubRequiredIn writes the required-flag deploy-callback
// stub into an existing base directory, so a test can stage build and deploy
// stubs in one repo layout.
func writeHotfixDeployStubRequiredIn(t *testing.T, dir string, required map[string]bool) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755))
	names := make([]string, 0, len(required))
	for name := range required {
		names = append(names, name)
	}
	sort.Strings(names)
	var inputs strings.Builder
	for _, name := range names {
		typ := "string"
		if name == "dry_run" {
			typ = "boolean"
		}
		if required[name] {
			fmt.Fprintf(&inputs, "      %s:\n        required: true\n        type: %s\n", name, typ)
		} else {
			fmt.Fprintf(&inputs, "      %s:\n        required: false\n        type: %s\n", name, typ)
		}
	}
	stub := fmt.Sprintf(`name: Deploy
on:
  workflow_call:
    inputs:
%s
jobs:
  deploy:
    runs-on: ubuntu-latest
    steps:
      - run: 'true'
`, inputs.String())
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".github", "workflows", "deploy.yaml"), []byte(stub), 0o644))
}

// TestHotfixGenerator_ActionlintDeployInputs is the #697 feature-matrix proof
// under actionlint: a hotfix deploy whose callback declares image_tag as
// REQUIRED, the manifest threading operator inputs (a literal and a vars
// passthrough) plus env_inputs, against a build callback that declares the
// image_tag/artifact_id outputs. actionlint validates the emitted call end to
// end -- the one-entry matrix on a uses: job under the pull_request (closed)
// event, the matrix.* with: references, the needs.build-*.outputs.* image
// references, and the context step's jq/yq script under shellcheck -- so the
// generated workflow is the shape GitHub accepts.
func TestHotfixGenerator_ActionlintDeployInputs(t *testing.T) {
	bin, err := exec.LookPath("actionlint")
	if err != nil {
		t.Skip("actionlint not installed")
	}

	dir := writeHotfixBuildStubOutputs(t,
		[]string{"environment", "sha"},
		[]string{"image_tag", "artifact_id"},
	)
	writeHotfixDeployStubRequiredIn(t, dir, map[string]bool{
		"environment": true,
		"image_tag":   true,
		"replicas":    false,
		"region":      false,
	})
	cfg := threeEnvHotfixConfig()
	cfg.Deploys[0].DependsOn = []string{"app"}
	cfg.Deploys[0].Inputs = map[string]interface{}{
		"replicas": 2,
		"region":   "${{ vars.DEPLOY_REGION }}",
	}
	cfg.Deploys[0].EnvInputs = map[string]map[string]interface{}{
		"test": {"replicas": 4},
		"prod": {"replicas": 6},
	}
	gen := NewHotfixGenerator(cfg, dir)
	content, err := gen.Generate()
	require.NoError(t, err)

	wfPath := filepath.Join(dir, ".github", "workflows", "cascade-hotfix.yaml")
	require.NoError(t, os.WriteFile(wfPath, []byte(content), 0644))

	// Initialize the temp dir as its own git repository so actionlint's
	// reusable-workflow resolution stays scoped to it.
	gitInit := exec.Command("git", "init", "-q")
	gitInit.Dir = dir
	require.NoError(t, gitInit.Run(), "git init for actionlint project root")

	cmd := exec.Command(bin, wfPath)
	cmd.Dir = dir
	out, runErr := cmd.CombinedOutput()
	assert.NoError(t, runErr, "actionlint reported issues:\n%s", string(out))
}

// TestHotfixGenerator_DeployCallbackSecretsAndPermissions verifies the hotfix
// deploy and rollback caller jobs honor the same per-callback opt-ins the
// orchestrate and promote callers emit: an explicit secrets config and a
// permissions map land on both caller jobs scoped to that callback.
func TestHotfixGenerator_DeployCallbackSecretsAndPermissions(t *testing.T) {
	dir := writeHotfixDeployStub(t, "environment", "sha")
	cfg := threeEnvHotfixConfig()
	cfg.Deploys[0].Secrets = &config.SecretsConfig{Map: map[string]string{"DEPLOY_TOKEN": "GH_DEPLOY_TOKEN"}}
	cfg.Deploys[0].Permissions = map[string]string{"id-token": "write"}
	content, err := NewHotfixGenerator(cfg, dir).Generate()
	require.NoError(t, err)

	for _, jobID := range []string{"deploy-service", "rollback-service"} {
		block := jobBlock(t, content, jobID)
		assert.Contains(t, block, "permissions:\n      id-token: write",
			"%s must carry the callback's permissions", jobID)
		assert.Contains(t, block, "secrets:\n      DEPLOY_TOKEN: ${{ secrets.GH_DEPLOY_TOKEN }}",
			"%s must carry the callback's explicit secrets map", jobID)
	}
}

// TestHotfixGenerator_DeployInlineRunRejected pins the #678 acceptance
// criterion "inline-run deploys keep a steps job that runs the configured
// command" against the manifest schema that actually exists: inline run: and
// shell: deploy callbacks were removed (#161) and validation rejects them
// while requiring workflow:, so every deploy that reaches the hotfix
// generator - through generate-workflow, Plan, or a resolved component - is a
// reusable-workflow callback and the deploy/rollback lanes above are the only
// emission paths. If validation ever stops rejecting run:, this test goes red
// and the inline lane must be re-added before the echo placeholder can return.
func TestHotfixGenerator_DeployInlineRunRejected(t *testing.T) {
	cfg := threeEnvHotfixConfig()
	cfg.Deploys[0].Workflow = ""
	cfg.Deploys[0].Run = "./scripts/deploy.sh"

	errs := config.Validate(cfg)
	require.NotEmpty(t, errs, "a run:-configured deploy must be rejected")
	joined := strings.Join(errs, "\n")
	assert.Contains(t, joined, "inline run: callbacks are no longer supported",
		"the inline-run rejection must fire for deploys")
	assert.Contains(t, joined, "deploys[0]: workflow is required",
		"the workflow-is-required rejection must fire for deploys")

	// The component fan-out resolves each component's config and validates it
	// with the same rules, so a component-level inline-run deploy cannot slip
	// past the root check either.
	compCfg := threeEnvHotfixConfig()
	compCfg.Builds[0].Workflow = ""
	compCfg.Builds[0].Run = "./scripts/build.sh"
	errs = config.Validate(compCfg)
	require.NotEmpty(t, errs, "a run:-configured build must be rejected")
	joined = strings.Join(errs, "\n")
	assert.Contains(t, joined, "inline run: callbacks are no longer supported",
		"the inline-run rejection must fire for builds")
}

// hotfixFlagInvocation captures a single `cascade hotfix <subcommand> --flag`
// pairing parsed from the generated workflow, for cross-checking against the
// real cobra command tree.
type hotfixFlagInvocation struct {
	subcommand string
	flag       string
	line       string
}

// parseHotfixInvocations scans the generated workflow for every
// `cascade hotfix <subcommand> ...` invocation and the long-form flags it
// passes, returning one entry per (subcommand, flag) pair. It handles the
// shell line-continuation style the generator emits (a leading verb line such
// as `cascade hotfix finalize \` followed by `  --flag "..." \` lines).
func parseHotfixInvocations(content string) []hotfixFlagInvocation {
	var (
		invocations []hotfixFlagInvocation
		current     string
	)
	invokeRe := regexp.MustCompile(`cascade hotfix (\S+)`)
	flagRe := regexp.MustCompile(`(?:^|\s)--([a-zA-Z][a-zA-Z0-9-]*)`)

	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(raw)

		if m := invokeRe.FindStringSubmatch(line); m != nil {
			current = m[1]
			// A verb line can also carry flags on the same physical line.
			for _, fm := range flagRe.FindAllStringSubmatch(line, -1) {
				invocations = append(invocations, hotfixFlagInvocation{
					subcommand: current,
					flag:       fm[1],
					line:       line,
				})
			}
			continue
		}

		if current == "" {
			continue
		}

		flags := flagRe.FindAllStringSubmatch(line, -1)
		if len(flags) == 0 {
			// A line with no flags that does not continue the command ends it.
			if !strings.HasSuffix(line, `\`) {
				current = ""
			}
			continue
		}
		for _, fm := range flags {
			invocations = append(invocations, hotfixFlagInvocation{
				subcommand: current,
				flag:       fm[1],
				line:       line,
			})
		}
		if !strings.HasSuffix(line, `\`) {
			current = ""
		}
	}
	return invocations
}

// subcommandByName returns the named direct subcommand of root, or nil.
func subcommandByName(root *cobra.Command, name string) *cobra.Command {
	for _, c := range root.Commands() {
		if c.Name() == name {
			return c
		}
	}
	return nil
}

// TestHotfixGenerator_EmittedFlagsExistOnCommands is a regression guard against
// the whole class of "generated workflow passes a flag the CLI does not define"
// bug: for every `cascade hotfix <subcommand> --flag` the generated YAML emits,
// the flag must be a real registered flag on that subcommand's cobra command.
// It builds the command tree from the same constructor the CLI wires up, so the
// check tracks the real flag set rather than a hand-maintained list.
func TestHotfixGenerator_EmittedFlagsExistOnCommands(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	root := hotfix.NewCommand()

	invocations := parseHotfixInvocations(content)
	require.NotEmpty(t, invocations, "expected to parse at least one cascade hotfix invocation")

	// Sanity: the bug-prone subcommands are actually exercised by the workflow.
	seen := map[string]bool{}
	for _, inv := range invocations {
		seen[inv.subcommand] = true
	}
	assert.True(t, seen["plan"], "workflow should invoke cascade hotfix plan")
	assert.True(t, seen["finalize"], "workflow should invoke cascade hotfix finalize")

	for _, inv := range invocations {
		sub := subcommandByName(root, inv.subcommand)
		require.NotNilf(t, sub, "generated workflow invokes unknown subcommand %q (line: %s)", inv.subcommand, inv.line)
		assert.NotNilf(t, sub.Flags().Lookup(inv.flag),
			"generated `cascade hotfix %s` passes --%s, which is not a registered flag on that command (line: %s)",
			inv.subcommand, inv.flag, inv.line)
	}
}

// TestHotfixGenerator_FinalizeRequiredFlags asserts the finalize invocation
// supplies every flag the command marks required, threaded from upstream job
// outputs and the workflow context.
func TestHotfixGenerator_FinalizeRequiredFlags(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	for _, flag := range []string{"--target-env", "--merge-sha", "--fix-sha", "--base-sha"} {
		assert.Contains(t, content, flag,
			"finalize invocation must pass the required %s flag", flag)
	}
	// The retired alias must not reappear.
	assert.NotContains(t, content, "cascade hotfix finalize \\\n            --sha ",
		"finalize must not pass the nonexistent --sha flag")

	// The plan job must expose fix_sha as a job output (the planner emits it),
	// matching the planner's GHA output key.
	assert.Contains(t, content, "fix_sha: ${{ steps.plan.outputs.fix_sha }}",
		"plan job must expose fix_sha as a job output")

	// On the merged-PR finalize path the plan job does not run, so fix-sha and
	// base-sha are recovered by the context job (from the resolution PR-body
	// trailers) and finalize consumes them via needs.context.outputs.
	assert.Contains(t, content, "fix_sha: ${{ steps.ctx.outputs.fix_sha }}",
		"context job must expose fix_sha for finalize to consume")
	assert.Contains(t, content, "needs.context.outputs.fix_sha",
		"finalize must thread fix-sha from the context job output")
	assert.Contains(t, content, "needs.context.outputs.base_sha",
		"finalize must thread base-sha from the context job output")
}

// TestHotfixGenerator_PlanJobOutputsMatchPlannerKeys guards the plan job's
// declared outputs against the GHA output keys the planner actually writes:
// referencing a steps.plan.outputs.<key> that the CLI never sets silently
// yields an empty value at runtime.
func TestHotfixGenerator_PlanJobOutputsMatchPlannerKeys(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	// Keys the planner emits via writePlanGHAOutput.
	refRe := regexp.MustCompile(`steps\.plan\.outputs\.([a-zA-Z0-9_]+)`)
	plannerKeys := map[string]bool{
		"target_env": true, "fix_sha": true, "branch": true, "base_sha": true,
		"no_op": true, "branch_created": true, "hotfix_version_candidate": true,
		"conflict_expected": true, "dry_run": true,
		"protection_suggestions": true, "protection_suggestions_text": true,
		// Chain keys emitted by chainGHAOutputs for the target envs (test, prod).
		"env_sequence": true, "env_count": true,
		"commits_test": true, "no_op_test": true, "conflict_expected_test": true, "base_test": true,
		"commits_prod": true, "no_op_prod": true, "conflict_expected_prod": true, "base_prod": true,
	}
	for _, m := range refRe.FindAllStringSubmatch(content, -1) {
		assert.Truef(t, plannerKeys[m[1]],
			"plan job references steps.plan.outputs.%s, which the planner never sets", m[1])
	}
}

// TestHotfixGenerator_Actionlint runs actionlint over the generated workflow
// when the binary is available on PATH. It is skipped otherwise so the unit
// suite stays hermetic.
func TestHotfixGenerator_Actionlint(t *testing.T) {
	bin, err := exec.LookPath("actionlint")
	if err != nil {
		t.Skip("actionlint not installed")
	}

	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	dir := t.TempDir()
	wfDir := filepath.Join(dir, ".github", "workflows")
	require.NoError(t, os.MkdirAll(wfDir, 0755))
	wfPath := filepath.Join(wfDir, "cascade-hotfix.yaml")
	require.NoError(t, os.WriteFile(wfPath, []byte(content), 0644))

	// actionlint resolves local reusable-workflow refs (`uses: ./...`) against the
	// enclosing git repository root, discovered via `git rev-parse --show-toplevel`
	// from the linted file's directory. t.TempDir() can sit inside this repository,
	// which would make actionlint resolve `./.github/workflows/<x>.yaml` against the
	// real repo root rather than the temp dir. Initialize the temp dir as its own
	// git repository so it becomes the project root and resolution stays scoped to
	// the stubs written below.
	gitInit := exec.Command("git", "init", "-q")
	gitInit.Dir = dir
	require.NoError(t, gitInit.Run(), "git init for actionlint project root")

	// The generated workflow may reference local reusable workflows via
	// `uses: ./.github/workflows/<x>.yaml`. actionlint resolves those `./`-prefixed
	// refs against the filesystem and validates that the referenced workflows are
	// well-formed workflow_call workflows. Write a minimal valid stub for every
	// such reference the generator emits so resolution stays honest (rather than
	// suppressing the workflow-call check) and the test tracks fixture changes.
	writeReusableWorkflowStubs(t, dir, content)

	cmd := exec.Command(bin, wfPath)
	cmd.Dir = dir
	out, runErr := cmd.CombinedOutput()
	assert.NoError(t, runErr, "actionlint reported issues:\n%s", string(out))
}

// TestHotfixGenerator_ActionlintNonContextNeedsInputDropped runs actionlint
// over a generated hotfix workflow carrying the PR #681 review example: a
// manifest build input `upstream: ${{ needs.setup.outputs.head_sha }}` whose
// callee declares `upstream`. The hotfix build job's only need is `context`,
// so threading the reference would emit a job id the job cannot resolve and
// actionlint rejects; with the needs filter in place the input is dropped and
// the emitted workflow must be actionlint-clean. The callee stub declares
// `upstream` (and the threaded inputs) so the reference really would render
// absent the drop, keeping the guard falsifiable: reverting the filter turns
// this red on actionlint's unresolved-needs report.
func TestHotfixGenerator_ActionlintNonContextNeedsInputDropped(t *testing.T) {
	bin, err := exec.LookPath("actionlint")
	if err != nil {
		t.Skip("actionlint not installed")
	}

	// The same directory serves as both the callee the generator reads and
	// the actionlint project root, so the real stub (not a generic one)
	// validates the with: block under full strictness.
	dir := writeHotfixBuildStub(t, "environment", "sha", "upstream", "region")
	// The hotfix deploy and rollback jobs also call the configured deploy
	// callback (#678); stage it declaring the contract inputs so actionlint
	// resolves the deploy.yaml reference and validates its with: block too.
	writeHotfixCallbackStub(t, dir, "deploy.yaml", "environment", "sha", "dry_run")
	cfg := threeEnvHotfixConfig()
	cfg.Builds[0].Inputs = map[string]interface{}{
		"upstream": "${{ needs.setup.outputs.head_sha }}",
		"region":   "us-east-1",
	}
	gen := NewHotfixGenerator(cfg, dir)
	content, err := gen.Generate()
	require.NoError(t, err)

	wfPath := filepath.Join(dir, ".github", "workflows", "cascade-hotfix.yaml")
	require.NoError(t, os.WriteFile(wfPath, []byte(content), 0644))

	// Initialize the temp dir as its own git repository so actionlint's
	// reusable-workflow resolution stays scoped to it (t.TempDir() can sit
	// inside this repository otherwise).
	gitInit := exec.Command("git", "init", "-q")
	gitInit.Dir = dir
	require.NoError(t, gitInit.Run(), "git init for actionlint project root")

	cmd := exec.Command(bin, wfPath)
	cmd.Dir = dir
	out, runErr := cmd.CombinedOutput()
	assert.NoError(t, runErr, "actionlint reported issues:\n%s", string(out))
}

// reusableWorkflowStub is a minimal valid workflow_call reusable workflow that
// satisfies actionlint's resolution of local `uses: ./...` references. It
// declares the union of inputs the hotfix generator passes to its reusable
// callbacks (build: environment/sha/target_env; deploy and rollback:
// environment/sha/dry_run), so actionlint can validate every call site's
// `with:` block against the called workflow's declared inputs under full
// strictness.
const reusableWorkflowStub = `name: Stub
on:
  workflow_call:
    inputs:
      environment:
        required: false
        type: string
      sha:
        required: false
        type: string
      target_env:
        required: false
        type: string
      dry_run:
        required: false
        type: boolean
jobs:
  stub:
    runs-on: ubuntu-latest
    steps:
      - run: 'true'
`

// writeReusableWorkflowStubs scans the generated workflow content for local
// reusable-workflow references of the form `uses: ./.github/workflows/<x>.yaml`
// and writes a minimal valid stub workflow at each referenced path under root,
// so actionlint can resolve and validate every call site.
func writeReusableWorkflowStubs(t *testing.T, root, content string) {
	t.Helper()

	const marker = "uses: ./"
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		idx := strings.Index(trimmed, marker)
		if idx < 0 {
			continue
		}
		ref := strings.Fields(trimmed[idx+len("uses: "):])[0]
		// ref is like "./.github/workflows/build.yaml"; strip the leading "./".
		rel := strings.TrimPrefix(ref, "./")
		stubPath := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(stubPath), 0755))
		require.NoError(t, os.WriteFile(stubPath, []byte(reusableWorkflowStub), 0644))
	}
}

// TestHotfixGenerator_PlanAndFinalizePassConfig guards the regression where the
// plan and finalize invocations ran without --config and resolved the manifest
// from an implicit default that does not exist in the runner. Both CLI calls
// must thread the explicit manifest path so they parse the same config the
// workflow was generated from. The assertions are scoped per job so a --config
// that appears only in one job cannot mask a missing flag in the other.
func TestHotfixGenerator_PlanAndFinalizePassConfig(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	planJob := extractJobSection(t, content, "plan:")
	require.NotEmpty(t, planJob, "plan job section should be present")
	assert.Contains(t, planJob, "cascade hotfix plan",
		"plan job should invoke cascade hotfix plan")
	assert.Contains(t, planJob, "--config ",
		"plan job must pass --config so the verb parses the generated manifest")

	finalizeJob := extractJobSection(t, content, "finalize:")
	require.NotEmpty(t, finalizeJob, "finalize job section should be present")
	assert.Contains(t, finalizeJob, "cascade hotfix finalize",
		"finalize job should invoke cascade hotfix finalize")
	assert.Contains(t, finalizeJob, "--config ",
		"finalize job must pass --config so the verb parses the generated manifest")
}

// TestHotfixGenerator_ApplyMaterializesAbsentEnvBranch guards the first-hotfix
// regression where the apply job branched from origin/env/<env>, a remote ref
// that does not exist until an env branch has been pushed. The plan verb creates
// env/<env> only locally, so the first hotfix into an environment must
// materialize and push it from the validated base SHA before cherry-picking.
func TestHotfixGenerator_ApplyMaterializesAbsentEnvBranch(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	applyJob := extractJobSection(t, content, "apply:")
	require.NotEmpty(t, applyJob, "apply job section should be present")

	// The hotfix branch must be cut from the per-env validated base SHA, not from
	// a remote-tracking ref that may not exist on a first hotfix.
	assert.Contains(t, applyJob, `git switch -c "$BRANCH" "$BASE"`,
		"apply job must branch the hotfix from the per-env validated BASE")
	assert.NotContains(t, applyJob, `git switch -c "$BRANCH" "origin/env/${env}"`,
		"apply job must not branch from origin/env/<env>, which is absent on a first hotfix")

	// When the remote env branch is absent the apply job must create and push it
	// at the per-env base so the resolution PR has a base to target.
	assert.Contains(t, applyJob, `refs/remotes/origin/env/${env}`,
		"apply job must probe for the remote env branch before relying on it")
	assert.Contains(t, applyJob, `git push origin "${BASE}:refs/heads/env/${env}"`,
		"apply job must push env/<env> at the per-env base when it is absent")
}

// TestHotfixGenerator_ApplySkippedOnNoOp guards that the apply job does not run
// when the planner reports a no-op (the fix is already contained in the target
// state SHA): there is nothing to cherry-pick, and attempting one would fail.
// The gate depends on the plan job exposing no_op as a job output.
func TestHotfixGenerator_ApplySkippedOnNoOp(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	planJob := extractJobSection(t, content, "plan:")
	require.NotEmpty(t, planJob, "plan job section should be present")
	assert.Contains(t, planJob, "no_op: ${{ steps.plan.outputs.no_op }}",
		"plan job must expose no_op so the single-env plan path stays available")

	// no_op is now per-env; the job-level gate checks env_sequence non-empty, and
	// per-env no-ops are skipped inside the loop when that env's COMMITS is empty.
	applyJob := extractJobSection(t, content, "apply:")
	require.NotEmpty(t, applyJob, "apply job section should be present")
	assert.Contains(t, applyJob, "needs.plan.outputs.env_sequence != ''",
		"apply job must skip when the plan reports no envs to process")
}

// TestHotfixGenerator_FinalizeWritesStateWithStateToken guards the trunk
// branch-protection block on the finalize state write. The finalize step runs
// `cascade hotfix finalize`, which performs a Contents REST API write to the
// trunk manifest. Authored by the default GITHUB_TOKEN (github-actions[bot]) that
// write is rejected by trunk's require-pull-request rule with a 409. The state
// token is an admin PAT configured to bypass that rule (enforce_admins=false),
// exactly as the promote and orchestrate finalize state writes do. The step's
// GH_TOKEN must therefore carry the configured state token, not bare
// GITHUB_TOKEN.
func TestHotfixGenerator_FinalizeWritesStateWithStateToken(t *testing.T) {
	cfg := threeEnvHotfixConfig()
	cfg.StateToken = "${{ secrets.CASCADE_BOT_TOKEN }}"
	gen := NewHotfixGenerator(cfg, "")
	content, err := gen.Generate()
	require.NoError(t, err)

	finalizeJob := extractJobSection(t, content, "finalize:")
	require.NotEmpty(t, finalizeJob, "finalize job section should be present")

	// The Contents API write that finalize performs against the protected trunk
	// must authenticate with the trigger-capable state token, mirroring promote.
	assert.Contains(t, finalizeJob, "GH_TOKEN: ${{ secrets.CASCADE_BOT_TOKEN }}",
		"finalize must write trunk state with the state token so it bypasses trunk's require-PR protection; bare GITHUB_TOKEN is blocked with a 409")
	assert.NotContains(t, finalizeJob, "GH_TOKEN: ${{ secrets.GITHUB_TOKEN }}",
		"finalize GH_TOKEN must not be the bot GITHUB_TOKEN when a state token is configured")
}

// TestHotfixGenerator_FinalizeStateTokenDefaultsToGitHubToken confirms back-compat:
// with no state token configured the finalize step's GH_TOKEN degrades to the
// default GITHUB_TOKEN expression, matching the token plumbing used by the apply,
// merge, promote, and orchestrate state writes. A repo with a protected trunk
// must configure a bypass-capable state_token for finalize to succeed there.
func TestHotfixGenerator_FinalizeStateTokenDefaultsToGitHubToken(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	finalizeJob := extractJobSection(t, content, "finalize:")
	require.NotEmpty(t, finalizeJob, "finalize job section should be present")
	assert.Contains(t, finalizeJob, "GH_TOKEN: ${{ secrets.GITHUB_TOKEN }}",
		"with no state token configured the finalize GH_TOKEN must fall back to GITHUB_TOKEN")
}

// TestHotfixGenerator_FinalizeFetchesEnvBranches guards that the finalize job
// fetches the env/* branches before running the verb. finalize cross-checks the
// merge SHA against the env-branch tip; without the fetch the branch is absent
// from the fresh checkout and the verb fails resolving it.
func TestHotfixGenerator_FinalizeFetchesEnvBranches(t *testing.T) {
	gen := NewHotfixGenerator(threeEnvHotfixConfig(), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	finalizeJob := extractJobSection(t, content, "finalize:")
	require.NotEmpty(t, finalizeJob, "finalize job section should be present")
	assert.Contains(t, finalizeJob, "Fetch env branches and tags",
		"finalize job must fetch env branches before the env-branch tip cross-check")
	assert.Contains(t, finalizeJob, "refs/heads/env/*:refs/remotes/origin/env/*",
		"finalize job must fetch the env/* refs into remote-tracking refs")
}

// writeHotfixBuildStub writes a reusable build-callback workflow declaring the
// given input names into a temp repo layout, returning the base directory the
// hotfix generator reads the callee from. The declared inputs are exactly the
// with: surface the generator may thread, so each subtest controls what the
// callee accepts.
func writeHotfixBuildStub(t *testing.T, inputNames ...string) string {
	t.Helper()
	dir := t.TempDir()
	writeHotfixCallbackStub(t, dir, "build.yaml", inputNames...)
	return dir
}

// writeHotfixCallbackStub writes a reusable callback workflow declaring the
// given input names at .github/workflows/<name> under dir. The declared inputs
// are exactly the with: surface the generator may thread, so each caller
// controls what the callee accepts. dry_run renders as a boolean input, the
// type the callback contract and the generator's null-safe == 'true' passthrough
// produce.
func writeHotfixCallbackStub(t *testing.T, dir, name string, inputNames ...string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755))
	var inputs strings.Builder
	for _, in := range inputNames {
		typ := "string"
		if in == "dry_run" {
			typ = "boolean"
		}
		fmt.Fprintf(&inputs, "      %s:\n        required: false\n        type: %s\n", in, typ)
	}
	stub := fmt.Sprintf(`name: Callback
on:
  workflow_call:
    inputs:
%s
jobs:
  callback:
    runs-on: ubuntu-latest
    steps:
      - run: 'true'
`, inputs.String())
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".github", "workflows", name), []byte(stub), 0o644))
}

// writeHotfixDeployStub writes a reusable deploy-callback workflow declaring
// the given input names into a temp repo layout, returning the base directory
// the hotfix generator reads the callee from. Mirrors writeHotfixBuildStub.
func writeHotfixDeployStub(t *testing.T, inputNames ...string) string {
	t.Helper()
	dir := t.TempDir()
	writeHotfixCallbackStub(t, dir, "deploy.yaml", inputNames...)
	return dir
}

// TestHotfixGenerator_BuildThreadsEnvironmentInput guards the build-callback
// `environment` wiring: a hotfix build job must pass
// `environment: ${{ needs.context.outputs.target_env }}` when the callee
// declares the standard contract's `environment` input (the same input
// orchestrate threads to the same callback), or a callee declaring it as
// required fails the reusable-workflow dispatch at runtime with "Input
// required and not supplied: environment". The declared-input gating must hold
// in both directions: a callee declaring only `sha` gets no environment line
// (GitHub Actions rejects an input the callee does not declare), and a
// cross-repo callee (unparsable locally, so the standard contract is assumed)
// receives the standard environment/sha wiring.
func TestHotfixGenerator_BuildThreadsEnvironmentInput(t *testing.T) {
	t.Run("declares_environment_gets_it_before_sha", func(t *testing.T) {
		dir := writeHotfixBuildStub(t, "environment", "sha", "dry_run")
		content, err := NewHotfixGenerator(threeEnvHotfixConfig(), dir).Generate()
		require.NoError(t, err)

		buildJob := extractJobSection(t, content, "build-app:")
		require.NotEmpty(t, buildJob, "build job section should be present")

		// Pin the whole with: block so both the wiring and its order are locked:
		// environment first, then sha, matching orchestrate's writeWithInputs
		// ordering for the same callback.
		assert.Contains(t, buildJob,
			"    with:\n      environment: ${{ needs.context.outputs.target_env }}\n      sha: ${{ github.event.pull_request.merge_commit_sha }}\n",
			"a build callback declaring environment must receive the resolved target_env, ordered before sha like orchestrate")

		// The post-merge build path has no dry-run notion (it runs on the merged
		// hotfix PR, not a dispatch), so dry_run must not be threaded even though
		// the callee declares it.
		assert.NotContains(t, buildJob, "dry_run:",
			"the hotfix build job has no dry-run source and must not thread dry_run")
	})

	t.Run("declares_only_sha_omits_environment", func(t *testing.T) {
		dir := writeHotfixBuildStub(t, "sha")
		content, err := NewHotfixGenerator(threeEnvHotfixConfig(), dir).Generate()
		require.NoError(t, err)

		buildJob := extractJobSection(t, content, "build-app:")
		require.NotEmpty(t, buildJob, "build job section should be present")

		assert.Contains(t, buildJob, "      sha: ${{ github.event.pull_request.merge_commit_sha }}",
			"a build callback declaring sha must still receive the merge commit SHA")
		assert.NotContains(t, buildJob, "environment:",
			"a build callback that does not declare environment must not receive it; GitHub Actions rejects an undeclared input")
	})

	t.Run("cross_repo_callback_gets_standard_wiring", func(t *testing.T) {
		// A cross-repo callee cannot be parsed locally, so the hotfix generator
		// seeds its contract from the standard callback inputs
		// (environment/sha/dry_run); the standard wiring must include environment.
		cfg := threeEnvHotfixConfig()
		cfg.Builds[0].Workflow = "stablekernel/cascade-example-artifact-a/.github/workflows/build-shared.yaml@main"

		content, err := NewHotfixGenerator(cfg, "").Generate()
		require.NoError(t, err)

		buildJob := extractJobSection(t, content, "build-app:")
		require.NotEmpty(t, buildJob, "build job section should be present")
		assert.Contains(t, buildJob, "      environment: ${{ needs.context.outputs.target_env }}",
			"a cross-repo build callback must receive the standard contract's environment input")
		assert.Contains(t, buildJob, "      sha: ${{ github.event.pull_request.merge_commit_sha }}",
			"a cross-repo build callback must receive the standard contract's sha input")
	})
}

// TestHotfixGenerator_BuildThreadsOperatorInputs guards the operator-input half
// of the hotfix build wiring: a manifest build's operator-declared inputs: must
// reach the callback's with: block under orchestrate's rules (only inputs the
// callee declares, standard inputs win and are not duplicated, the shared value
// rendering, sorted order), and ${{ state.<env>.* }} references must resolve at
// generation time exactly as orchestrate resolves them. env_inputs are not
// threaded, matching orchestrate's own build callbacks, which do not emit them
// either.
func TestHotfixGenerator_BuildThreadsOperatorInputs(t *testing.T) {
	t.Run("declared_input_emitted_after_standard_inputs", func(t *testing.T) {
		dir := writeHotfixBuildStub(t, "environment", "sha", "dockerfile")
		cfg := threeEnvHotfixConfig()
		cfg.Builds[0].Inputs = map[string]interface{}{
			"dockerfile": "./docker/Dockerfile.prod",
		}
		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		buildJob := extractJobSection(t, content, "build-app:")
		require.NotEmpty(t, buildJob, "build job section should be present")

		// Pin the whole with: block so the operator input lands after the
		// standard inputs, matching orchestrate's writeWithInputs ordering.
		assert.Contains(t, buildJob,
			"    with:\n      environment: ${{ needs.context.outputs.target_env }}\n      sha: ${{ github.event.pull_request.merge_commit_sha }}\n      dockerfile: './docker/Dockerfile.prod'\n",
			"a declared operator input must be threaded after the standard inputs, single-quoted like orchestrate's rendering")
	})

	t.Run("undeclared_input_not_emitted", func(t *testing.T) {
		// GitHub Actions rejects a reusable-workflow call that passes an input
		// the callee does not declare, so an operator input absent from the
		// callee's workflow_call inputs must be dropped, not threaded.
		dir := writeHotfixBuildStub(t, "environment", "sha")
		cfg := threeEnvHotfixConfig()
		cfg.Builds[0].Inputs = map[string]interface{}{
			"dockerfile": "./docker/Dockerfile.prod",
		}
		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		buildJob := extractJobSection(t, content, "build-app:")
		require.NotEmpty(t, buildJob, "build job section should be present")
		assert.NotContains(t, buildJob, "dockerfile:",
			"an operator input the callee does not declare must not be threaded; GitHub Actions rejects undeclared inputs")
	})

	t.Run("operator_input_named_like_standard_not_duplicated", func(t *testing.T) {
		// A standard input (sha) always wins: the operator's same-named input
		// must not duplicate or override it, mirroring orchestrate's seen() skip.
		dir := writeHotfixBuildStub(t, "environment", "sha")
		cfg := threeEnvHotfixConfig()
		cfg.Builds[0].Inputs = map[string]interface{}{
			"sha": "operators-own-sha",
		}
		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		buildJob := extractJobSection(t, content, "build-app:")
		require.NotEmpty(t, buildJob, "build job section should be present")
		assert.Contains(t, buildJob, "      sha: ${{ github.event.pull_request.merge_commit_sha }}",
			"the standard sha wiring must survive an operator input with the same name")
		assert.NotContains(t, buildJob, "operators-own-sha",
			"an operator input sharing a standard input's name must not duplicate it")
		assert.Equal(t, 1, strings.Count(buildJob, "      sha:"),
			"the sha input must appear exactly once in the with: block")
	})

	t.Run("expression_and_literal_render_like_orchestrate", func(t *testing.T) {
		// The same manifest build is generated through both surfaces; the
		// operator-input lines must be byte-identical, proving the hotfix path
		// reuses orchestrate's rendering (passthrough expressions verbatim,
		// literals single-quoted, non-strings via %v) rather than diverging.
		dir := writeHotfixBuildStub(t, "environment", "sha", "region", "dockerfile", "replicas")
		cfg := threeEnvHotfixConfig()
		cfg.Builds[0].Inputs = map[string]interface{}{
			"region":     "${{ vars.DEPLOY_REGION }}",
			"dockerfile": "./docker/Dockerfile.prod",
			"replicas":   3,
		}
		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		hotfixJob := extractJobSection(t, content, "build-app:")
		require.NotEmpty(t, hotfixJob, "hotfix build job section should be present")

		// Orchestrate needs only the build (no deploys) so the same callee stub
		// satisfies its workflow reads.
		orchestrateCfg := &config.TrunkConfig{
			TrunkBranch:  cfg.TrunkBranch,
			Environments: cfg.Environments,
			Builds:       cfg.Builds,
		}
		orchestrate, err := NewGenerator(orchestrateCfg, dir).Generate()
		require.NoError(t, err)
		orchestrateJob := extractJobSection(t, orchestrate, "build-app:")
		require.NotEmpty(t, orchestrateJob, "orchestrate build job section should be present")

		for _, line := range []string{
			"      dockerfile: './docker/Dockerfile.prod'",
			// Passthrough expressions emit single-quoted like literals; quoting is
			// transparent to ${{ }} expressions, which GitHub evaluates inside
			// quoted scalars.
			"      region: '${{ vars.DEPLOY_REGION }}'",
			"      replicas: 3",
		} {
			assert.Contains(t, hotfixJob, line,
				"the hotfix build job must render %q exactly like orchestrate", line)
			assert.Contains(t, orchestrateJob, line,
				"the orchestrate build job must render %q (oracle for the hotfix rendering)", line)
		}
	})

	t.Run("cross_repo_callee_receives_operator_inputs", func(t *testing.T) {
		// A cross-repo callee cannot be parsed locally, so its contract is
		// seeded from the standard inputs plus the operator-declared inputs
		// (mirroring orchestrate's crossRepoInputs); the operator inputs must
		// be threaded, sorted after the standard wiring.
		cfg := threeEnvHotfixConfig()
		cfg.Builds[0].Workflow = "stablekernel/cascade-example-artifact-a/.github/workflows/build-shared.yaml@main"
		cfg.Builds[0].Inputs = map[string]interface{}{
			"region":     "${{ vars.DEPLOY_REGION }}",
			"dockerfile": "./docker/Dockerfile.prod",
		}
		content, err := NewHotfixGenerator(cfg, "").Generate()
		require.NoError(t, err)

		buildJob := extractJobSection(t, content, "build-app:")
		require.NotEmpty(t, buildJob, "build job section should be present")
		assert.Contains(t, buildJob,
			"    with:\n      environment: ${{ needs.context.outputs.target_env }}\n      sha: ${{ github.event.pull_request.merge_commit_sha }}\n      dockerfile: './docker/Dockerfile.prod'\n      region: '${{ vars.DEPLOY_REGION }}'\n",
			"a cross-repo build callback must receive the operator-declared inputs, sorted after the standard wiring")
	})

	t.Run("sorted_order", func(t *testing.T) {
		// Map iteration order must not leak into the with: block; operator
		// inputs emit in sorted key order for deterministic generation.
		dir := writeHotfixBuildStub(t, "environment", "sha", "zeta", "middle", "alpha")
		cfg := threeEnvHotfixConfig()
		cfg.Builds[0].Inputs = map[string]interface{}{
			"zeta":   "z",
			"middle": "m",
			"alpha":  "a",
		}
		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		buildJob := extractJobSection(t, content, "build-app:")
		require.NotEmpty(t, buildJob, "build job section should be present")
		assert.Contains(t, buildJob,
			"    with:\n      environment: ${{ needs.context.outputs.target_env }}\n      sha: ${{ github.event.pull_request.merge_commit_sha }}\n      alpha: 'a'\n      middle: 'm'\n      zeta: 'z'\n",
			"operator inputs must emit in sorted key order after the standard inputs")
	})

	t.Run("matrix_keyed_inputs_left_out", func(t *testing.T) {
		// The hotfix build job runs once with no matrix strategy, so a
		// matrix-keyed operator input -- a whole ${{ matrix.os }} value, an
		// embedded one like img-${{ matrix.os }}, or one referenced deeper in an
		// expression like ${{ format('{0}', matrix.os) }} -- is left out rather
		// than threaded as a reference GitHub resolves to an empty string, as
		// main leaves it out. A non-matrix input beside them still threads,
		// including a plain literal that merely contains the text `matrix.`
		// (ci/matrix.yaml, matrix.build): the filter matches only a matrix
		// reference inside a ${{ ... }} expression, not the raw substring. The
		// callee declares every input here so the omission is proven to come
		// from the matrix filter, not the declared-input gating.
		dir := writeHotfixBuildStub(t, "environment", "sha", "os", "image", "region", "config", "artifact", "runner")
		cfg := threeEnvHotfixConfig()
		cfg.Builds[0].Inputs = map[string]interface{}{
			"os":       "${{ matrix.os }}",
			"image":    "img-${{ matrix.os }}",
			"runner":   "${{ format('{0}', matrix.os) }}",
			"config":   "ci/matrix.yaml",
			"artifact": "matrix.build",
			"region":   "us-east-1",
		}
		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		buildJob := extractJobSection(t, content, "build-app:")
		require.NotEmpty(t, buildJob, "build job section should be present")
		assert.NotContains(t, buildJob, "${{ matrix.os }}",
			"a whole matrix-keyed value must not be threaded; the hotfix build job has no matrix to resolve it")
		assert.NotContains(t, buildJob, "img-${{ matrix.os }}",
			"an embedded matrix-keyed value must not be threaded either")
		assert.NotContains(t, buildJob, "format('{0}', matrix.os)",
			"a matrix reference deeper inside an expression must not be threaded either")
		assert.NotContains(t, buildJob, "      os:",
			"the matrix-keyed os input must be left out of the with: block entirely")
		assert.NotContains(t, buildJob, "      image:",
			"the matrix-keyed image input must be left out of the with: block entirely")
		assert.NotContains(t, buildJob, "      runner:",
			"the matrix-keyed runner input must be left out of the with: block entirely")
		assert.Contains(t, buildJob, "      region: 'us-east-1'",
			"a non-matrix input beside the matrix-keyed ones must still be threaded")
		assert.Contains(t, buildJob, "      config: 'ci/matrix.yaml'",
			"a literal merely containing the text matrix. is not a matrix reference and must thread")
		assert.Contains(t, buildJob, "      artifact: 'matrix.build'",
			"a literal merely containing the text matrix. is not a matrix reference and must thread")
	})

	t.Run("non_context_needs_inputs_left_out", func(t *testing.T) {
		// The hotfix build job's only need is `context`, so a `needs.<job>.*`
		// reference other than `needs.context.*` -- a whole
		// ${{ needs.setup.outputs.head_sha }} value, an embedded one like
		// sha-${{ needs.setup.outputs.head_sha }}, or one referenced deeper in
		// an expression like ${{ format('{0}', needs.setup.outputs.head_sha) }}
		// -- is left out rather than threaded as a job id the build job cannot
		// resolve (actionlint rejects the reference there), as main leaves it
		// out and lets the callee's default apply. A `needs.context.*`
		// reference still threads: `context` is the build job's need, so GitHub
		// resolves it. A non-needs input beside them still threads, including a
		// plain literal that merely contains the text `needs.setup`: the filter
		// matches only a needs reference inside a ${{ ... }} expression, not the
		// raw substring. The callee declares every input here so the omission
		// is proven to come from the needs filter, not the declared-input
		// gating.
		dir := writeHotfixBuildStub(t, "environment", "sha", "upstream", "fix", "runner", "note", "region")
		cfg := threeEnvHotfixConfig()
		cfg.Builds[0].Inputs = map[string]interface{}{
			"upstream": "${{ needs.setup.outputs.head_sha }}",
			"fix":      "sha-${{ needs.setup.outputs.fix_sha }}",
			"runner":   "${{ format('{0}', needs.setup.outputs.head_sha) }}",
			"note":     "needs.setup",
			"region":   "us-east-1",
		}
		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		buildJob := extractJobSection(t, content, "build-app:")
		require.NotEmpty(t, buildJob, "build job section should be present")
		assert.NotContains(t, buildJob, "${{ needs.setup.outputs.head_sha }}",
			"a whole needs.setup reference must not be threaded; the hotfix build job's only need is context, so actionlint rejects it")
		assert.NotContains(t, buildJob, "sha-${{ needs.setup.outputs.fix_sha }}",
			"an embedded needs.setup reference must not be threaded either")
		assert.NotContains(t, buildJob, "format('{0}', needs.setup.outputs.head_sha)",
			"a needs.setup reference deeper inside an expression must not be threaded either")
		assert.NotContains(t, buildJob, "      upstream:",
			"the needs-referencing upstream input must be left out of the with: block entirely")
		assert.NotContains(t, buildJob, "      fix:",
			"the needs-referencing fix input must be left out of the with: block entirely")
		assert.NotContains(t, buildJob, "      runner:",
			"the needs-referencing runner input must be left out of the with: block entirely")
		assert.Contains(t, buildJob, "      note: 'needs.setup'",
			"a literal merely containing the text needs.setup is not a needs reference and must thread")
		assert.Contains(t, buildJob, "      region: 'us-east-1'",
			"a non-needs input beside the needs-referencing ones must still be threaded")
	})

	t.Run("needs_context_references_still_thread", func(t *testing.T) {
		// `context` is the hotfix build job's only need, so a `needs.context.*`
		// reference threads like any other passthrough expression -- whole or
		// embedded -- and GitHub resolves it at run time against the context
		// job's real outputs (fix_sha is one).
		dir := writeHotfixBuildStub(t, "environment", "sha", "fix", "tag")
		cfg := threeEnvHotfixConfig()
		cfg.Builds[0].Inputs = map[string]interface{}{
			"fix": "${{ needs.context.outputs.fix_sha }}",
			"tag": "v${{ needs.context.outputs.base_sha }}",
		}
		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		buildJob := extractJobSection(t, content, "build-app:")
		require.NotEmpty(t, buildJob, "build job section should be present")
		assert.Contains(t, buildJob, "      fix: '${{ needs.context.outputs.fix_sha }}'",
			"a whole needs.context reference must still thread; context is the hotfix build job's need")
		assert.Contains(t, buildJob, "      tag: 'v${{ needs.context.outputs.base_sha }}'",
			"an embedded needs.context reference must still thread too")
	})

	t.Run("state_reference_resolves_like_orchestrate", func(t *testing.T) {
		// A ${{ state.<env>.* }} reference names its own environment and
		// resolves at generation time from the manifest state, regardless of
		// which environment the hotfix targets at run time. The same manifest
		// build is generated through both surfaces with the same state; the
		// resolved line must be byte-identical, proving the hotfix path reuses
		// orchestrate's resolution rather than a hotfix-specific one.
		dir := writeHotfixBuildStub(t, "environment", "sha", "prev")
		cfg := threeEnvHotfixConfig()
		cfg.Builds[0].Inputs = map[string]interface{}{
			"prev": "${{ state.prod.sha }}",
		}
		state := map[string]*config.EnvState{
			"prod": {SHA: "cafef00d"},
		}

		hotfixGen := NewHotfixGenerator(cfg, dir)
		hotfixGen.SetState(state)
		content, err := hotfixGen.Generate()
		require.NoError(t, err)
		hotfixJob := extractJobSection(t, content, "build-app:")
		require.NotEmpty(t, hotfixJob, "hotfix build job section should be present")

		// Orchestrate needs only the build (no deploys) so the same callee stub
		// satisfies its workflow reads.
		orchestrateCfg := &config.TrunkConfig{
			TrunkBranch:  cfg.TrunkBranch,
			Environments: cfg.Environments,
			Builds:       cfg.Builds,
		}
		orchestrateGen := NewGenerator(orchestrateCfg, dir)
		orchestrateGen.SetState(state)
		orchestrate, err := orchestrateGen.Generate()
		require.NoError(t, err)
		orchestrateJob := extractJobSection(t, orchestrate, "build-app:")
		require.NotEmpty(t, orchestrateJob, "orchestrate build job section should be present")

		assert.Contains(t, hotfixJob, "      prev: 'cafef00d'",
			"the hotfix build job must resolve the state reference to its manifest value")
		assert.Contains(t, orchestrateJob, "      prev: 'cafef00d'",
			"the orchestrate build job must render the same resolved value (oracle for the hotfix resolution)")
		assert.NotContains(t, hotfixJob, "state.prod.sha",
			"the raw state reference must not survive into the emitted hotfix workflow")
	})

	t.Run("unresolved_state_reference_fails_like_orchestrate", func(t *testing.T) {
		// A state reference with no matching value in the manifest state fails
		// generation with orchestrate's existing error, per the resolveInputValue
		// contract: state is not a GitHub Actions runtime context, so emitting
		// the dead ref would produce a workflow GitHub Actions rejects at parse
		// time. The hotfix surface inherits the same failure instead of a
		// hotfix-specific one.
		dir := writeHotfixBuildStub(t, "environment", "sha", "prev")
		cfg := threeEnvHotfixConfig()
		cfg.Builds[0].Inputs = map[string]interface{}{
			"prev": "${{ state.prod.sha }}",
		}
		hotfixGen := NewHotfixGenerator(cfg, dir)
		hotfixGen.SetState(map[string]*config.EnvState{})
		_, err := hotfixGen.Generate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unresolved prior-state reference",
			"an unresolved state reference must fail with orchestrate's existing error")
		assert.Contains(t, err.Error(), "prev",
			"the failing input must be named in the error")
	})
}

// TestHotfixGenerator_BuildFansOutOnMatrix guards the matrix half of the hotfix
// build wiring (#683): a manifest build declaring matrix: must fan the hotfix
// build job out across its dimensions the way orchestrate's build job does --
// the same strategy block (sorted dimensions, max-parallel, fail-fast) and the
// same dimension threading into the with: block, ordered after the standard
// inputs like orchestrate's standardWithInputLines -- and a matrix-keyed
// operator input must resolve per leg instead of being dropped. A build
// without matrix: keeps today's shape: no strategy block, and matrix-keyed
// operator inputs still left out (there is no matrix to resolve them, so
// threading one would pass a reference GitHub resolves to an empty string).
func TestHotfixGenerator_BuildFansOutOnMatrix(t *testing.T) {
	matrixBuild := func() *config.TrunkConfig {
		cfg := threeEnvHotfixConfig()
		cfg.Builds[0].Matrix = &config.MatrixConfig{
			Dimensions: map[string][]string{
				"os": {"linux", "darwin"},
			},
			MaxParallel: 2,
			FailFast:    boolPtr(false),
		}
		return cfg
	}

	t.Run("strategy_block_matches_orchestrate", func(t *testing.T) {
		// The same matrix build generates through both surfaces; the strategy
		// block must be identical, proving the hotfix lane fans out on the
		// build's matrix exactly as orchestrate does rather than running the
		// build once on the merged hotfix (#683).
		dir := writeHotfixBuildStub(t, "environment", "sha", "os")
		cfg := matrixBuild()

		hotfix, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)
		hotfixJob := extractJobSection(t, hotfix, "build-app:")
		require.NotEmpty(t, hotfixJob, "hotfix build job section should be present")

		orchestrateCfg := &config.TrunkConfig{
			TrunkBranch:  cfg.TrunkBranch,
			Environments: cfg.Environments,
			Builds:       cfg.Builds,
		}
		orchestrate, err := NewGenerator(orchestrateCfg, dir).Generate()
		require.NoError(t, err)
		orchestrateJob := extractJobSection(t, orchestrate, "build-app:")
		require.NotEmpty(t, orchestrateJob, "orchestrate build job section should be present")

		strategyBlock := "    strategy:\n      matrix:\n        os: [\"linux\", \"darwin\"]\n      max-parallel: 2\n      fail-fast: false\n"
		assert.Contains(t, hotfixJob, strategyBlock,
			"a hotfix build job must carry the build's strategy block")
		assert.Contains(t, orchestrateJob, strategyBlock,
			"the orchestrate build job carries the same strategy block (oracle for the hotfix emission)")
	})

	t.Run("declared_dimension_threads_after_standard_inputs", func(t *testing.T) {
		// A dimension the callback declares arrives as ${{ matrix.<key> }},
		// after the standard inputs, mirroring orchestrate's
		// standardWithInputLines ordering (environment, sha, then dimensions).
		// A callback declaring the dimension as required fails the
		// reusable-workflow dispatch without it, so the threading is load
		// bearing, not cosmetic.
		dir := writeHotfixBuildStub(t, "environment", "sha", "os")
		cfg := matrixBuild()

		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		buildJob := extractJobSection(t, content, "build-app:")
		require.NotEmpty(t, buildJob, "build job section should be present")
		assert.Contains(t, buildJob,
			"    with:\n      environment: ${{ needs.context.outputs.target_env }}\n      sha: ${{ github.event.pull_request.merge_commit_sha }}\n      os: ${{ matrix.os }}\n",
			"a declared matrix dimension must thread after the standard inputs, like orchestrate's with: ordering")
	})

	t.Run("undeclared_dimension_not_threaded", func(t *testing.T) {
		// GitHub Actions rejects a reusable-workflow call passing an input the
		// callee does not declare, so a dimension the callback leaves undeclared
		// is silently skipped -- the same gate orchestrate's
		// standardWithInputLines applies.
		dir := writeHotfixBuildStub(t, "environment", "sha")
		cfg := matrixBuild()

		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		buildJob := extractJobSection(t, content, "build-app:")
		require.NotEmpty(t, buildJob, "build job section should be present")
		assert.Contains(t, buildJob, "        os: [\"linux\", \"darwin\"]",
			"the strategy block is still emitted; only the with: threading is gated")
		assert.NotContains(t, buildJob, "${{ matrix.os }}",
			"a dimension the callee does not declare must not be threaded; GitHub Actions rejects undeclared inputs")
	})

	t.Run("matrix_keyed_operator_inputs_resolve_per_leg", func(t *testing.T) {
		// With a matrix declared, a matrix-keyed operator input resolves per
		// leg on real GitHub, exactly as it does in orchestrate's build job for
		// the same manifest, so it threads under the shared renderOperatorInputs
		// rules instead of being dropped: a whole ${{ matrix.os }} value, an
		// embedded one like img-${{ matrix.os }}, and one referenced deeper
		// inside an expression all render like orchestrate's. A literal that
		// merely contains the text (ci/matrix.yaml) threads as before.
		dir := writeHotfixBuildStub(t, "environment", "sha", "os", "image", "runner", "config")
		cfg := matrixBuild()
		cfg.Builds[0].Inputs = map[string]interface{}{
			"image":  "img-${{ matrix.os }}",
			"runner": "${{ format('{0}', matrix.os) }}",
			"config": "ci/matrix.yaml",
		}

		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		buildJob := extractJobSection(t, content, "build-app:")
		require.NotEmpty(t, buildJob, "build job section should be present")
		assert.Contains(t, buildJob, "      image: 'img-${{ matrix.os }}'",
			"an embedded matrix-keyed operator input must thread now that the job fans out")
		// yamlSingleQuote doubles the inner quotes, the same rendering
		// orchestrate's writeWithInputs produces for the same value.
		assert.Contains(t, buildJob, "      runner: '${{ format(''{0}'', matrix.os) }}'",
			"a matrix reference deeper inside an expression must thread too")
		assert.Contains(t, buildJob, "      config: 'ci/matrix.yaml'",
			"a literal merely containing the text matrix. keeps threading")
	})

	t.Run("matrixless_build_gets_no_strategy_block", func(t *testing.T) {
		// A build without matrix: keeps today's single hotfix build job: no
		// strategy block is emitted, so the emitted shape for matrix-less
		// builds is unchanged.
		dir := writeHotfixBuildStub(t, "environment", "sha")
		cfg := threeEnvHotfixConfig()

		content, err := NewHotfixGenerator(cfg, dir).Generate()
		require.NoError(t, err)

		buildJob := extractJobSection(t, content, "build-app:")
		require.NotEmpty(t, buildJob, "build job section should be present")
		assert.NotContains(t, buildJob, "strategy:",
			"a build without matrix: must not gain a strategy block")
	})
}

// TestHotfixGenerator_FinalizeRecordsBuildArtifacts pins #707: the finalize
// job needs every build job and passes each build's result, and the
// artifact_id of each build whose callback declares that output, so cascade
// hotfix finalize records the image the hotfix built. A build without the
// output gets no artifact flag: its job has no such output, and GitHub
// rejects the expression.
func TestHotfixGenerator_FinalizeRecordsBuildArtifacts(t *testing.T) {
	dir := writeHotfixBuildStubOutputs(t,
		[]string{"environment", "sha"},
		[]string{"image_tag", "artifact_id"},
	)
	writeHotfixCallbackStub(t, dir, "worker.yaml", "environment", "sha")
	cfg := threeEnvHotfixConfig()
	cfg.Builds = append(cfg.Builds, config.BuildConfig{Name: "worker", Workflow: ".github/workflows/worker.yaml"})
	content, err := NewHotfixGenerator(cfg, dir).Generate()
	require.NoError(t, err)

	finalize := content[strings.Index(content, "  finalize:\n"):]
	assert.Contains(t, finalize, "needs: [context, deploy-service, build-app, build-worker]")
	for _, b := range []string{"app", "worker"} {
		assert.Contains(t, finalize, fmt.Sprintf(`--build-result "%s=${{ needs.build-%s.result }}"`, b, b))
	}
	assert.Contains(t, finalize, `--build-artifact "app=${{ needs.build-app.outputs.artifact_id }}"`)
	assert.NotContains(t, finalize, "needs.build-worker.outputs",
		"a build whose callback declares no artifact_id must get no artifact flag")
}

// TestHotfixGenerator_FinalizeWithoutBuildsPassesNoArtifacts checks a
// manifest with no builds keeps finalize's needs and flags unchanged.
func TestHotfixGenerator_FinalizeWithoutBuildsPassesNoArtifacts(t *testing.T) {
	cfg := threeEnvHotfixConfig()
	cfg.Builds = nil
	content, err := NewHotfixGenerator(cfg, "").Generate()
	require.NoError(t, err)

	finalize := content[strings.Index(content, "  finalize:\n"):]
	assert.NotContains(t, finalize, "--build-artifact")
	assert.NotContains(t, finalize, "--build-result")
	assert.Contains(t, finalize, "needs: [context, deploy-service]")
}
