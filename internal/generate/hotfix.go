package generate

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/stablekernel/cascade/internal/config"
)

// hotfixLabel is the GitHub label applied to clean hotfix resolution PRs.
//
// The literal must stay in sync with hotfixPRLabel in internal/hotfix/plan.go:
// the planner's protection suggestions seed the same label, and the two live in
// separate packages without a shared constant.
const hotfixLabel = "cascade-hotfix"

// hotfixConflictLabel is the GitHub label applied to hotfix resolution PRs
// that require manual conflict resolution.
//
// The literal must stay in sync with hotfixConflictPRLabel in
// internal/hotfix/plan.go.
const hotfixConflictLabel = "cascade-hotfix-conflict"

// HotfixGenerator emits the cascade-hotfix workflow. It cherry-picks a trunk fix
// onto a diverged intermediate environment by replaying the commit on an
// env/<env> integration branch, opening a resolution pull request, and then
// building, deploying, and finalizing the hotfix once that pull request merges.
//
// The workflow carries two triggers in one file: a workflow_dispatch entry that
// plans and applies the cherry-pick, and a pull_request (closed) entry that runs
// the build, deploy, and finalize stages when the resolution pull request merges.
// The clean-path merge runs as the configured state token so the merge is
// trigger capable and the pull_request (closed) chain actually fires; a merge
// authored by the default GITHUB_TOKEN would not emit that event.
//
// This generator is gated on the configured environment count: it emits only
// when two or more environments are declared, because a single-environment
// pipeline has no intermediate target to hotfix onto.
type HotfixGenerator struct {
	installModeHolder
	config  *config.TrunkConfig
	baseDir string
	// state is the manifest state block, threaded via SetState so
	// ${{ state.<env>.<field> }} input references resolve at generation time
	// exactly as orchestrate resolves them.
	state map[string]*config.EnvState

	// componentName, when non-empty, names the component this hotfix workflow is
	// scoped to. It suffixes the workflow name, composes the component identity
	// into the concurrency group, threads --component through the hotfix CLI steps
	// so plan and finalize record state under this component's subtree, and points
	// the context job's raw N-1 state read at state.components.<name>. It is set
	// only via WithHotfixComponentName by the per-component fan-out.
	componentName string
}

// HotfixGeneratorOption configures a HotfixGenerator. Options are additive so new
// per-component capability never breaks the positional constructor signature.
type HotfixGeneratorOption func(*HotfixGenerator)

// WithHotfixComponentName scopes the generated hotfix workflow to a declared
// component so a multi-component manifest emits one distinct cascade-hotfix-<name>.yaml
// per component. It sets the emitted workflow name, threads --component through the
// hotfix CLI steps, composes the component into the concurrency group, and points
// the context job's rollback-SHA read at the component's state subtree.
func WithHotfixComponentName(name string) HotfixGeneratorOption {
	return func(g *HotfixGenerator) { g.componentName = name }
}

// NewHotfixGenerator creates a hotfix-workflow generator bound to the given
// trunk config and repository base directory.
func NewHotfixGenerator(cfg *config.TrunkConfig, baseDir string, opts ...HotfixGeneratorOption) *HotfixGenerator {
	g := &HotfixGenerator{
		config:  cfg,
		baseDir: baseDir,
	}
	for _, opt := range opts {
		opt(g)
	}
	return g
}

// SetState threads the manifest state block into the generator so
// ${{ state.<env>.<field> }} input references resolve at generation time.
func (g *HotfixGenerator) SetState(state map[string]*config.EnvState) {
	g.state = state
}

// writeComponentFlag emits a "--component <name> \" continuation line at the given
// indent when this hotfix workflow is scoped to a component, so the hotfix CLI
// records and reads state under that component's subtree. The single-component
// workflow emits nothing, keeping its CLI invocations byte-identical.
func (g *HotfixGenerator) writeComponentFlag(sb *strings.Builder, indent string) {
	if g.componentName != "" {
		fmt.Fprintf(sb, "%s--component %s \\\n", indent, g.componentName)
	}
}

// envBranchPrefix returns the env-integration-branch name prefix this hotfix
// workflow operates under, mirroring hotfix.EnvBranchName(component, ""):
// single-component yields "env/" (byte-identical to the historical flat form),
// a component yields "env/<component>/" so each component's integration branches
// occupy a disjoint namespace that agrees with the component-aware plan and
// finalize CLI paths. The apply lane appends the ${env} loop variable to form
// the branch, and the context job recovers TARGET_ENV by stripping this prefix
// from the merged resolution PR's base ref.
//
// The literal must stay in sync with hotfix.EnvBranchName in
// internal/hotfix/lifecycle.go, the same cross-package convention the hotfix
// label constants above follow.
func (g *HotfixGenerator) envBranchPrefix() string {
	if g.componentName != "" {
		return "env/" + g.componentName + "/"
	}
	return "env/"
}

// envBranchRef returns the shell expression naming the env integration branch
// for the apply lane's ${env} loop variable: env/${env} single-component
// (byte-identical), env/<component>/${env} for a component.
func (g *HotfixGenerator) envBranchRef() string {
	return g.envBranchPrefix() + "${env}"
}

// finalizeTriggerBranch returns the pull_request(closed) branch filter that gates
// the finalize chain, scoped to the component this workflow serves so a
// resolution PR into one component's env branch never fires a sibling's finalize.
//
// Single-component env branches are single-segment (env/staging), which env/*
// matches exactly; this is byte-identical to the historical single-component
// trigger. A named component's env branches are two-segment (env/<component>/<env>,
// for example env/api/staging), which a GitHub Actions `*` glob will not match
// across the slash, so the component trigger is env/<component>/** - matching that
// component's env branches at any depth and no other component's. An unscoped
// env/** would match every component's env branches and fire spurious
// cross-component finalize runs, breaking per-component isolation.
func (g *HotfixGenerator) finalizeTriggerBranch() string {
	if g.componentName != "" {
		return "env/" + g.componentName + "/**"
	}
	return "env/*"
}

// hotfixBranchPrefix returns the throwaway cherry-pick branch name prefix the
// apply lane pushes to: single-component yields "hotfix/" (byte-identical to the
// historical form), a component yields "hotfix/<component>/" so two components
// cherry-picking the same env at the same source commit push disjoint branches
// and never collide on a shared hotfix/<env>/<sha> ref. It mirrors
// envBranchPrefix so the apply branch namespace tracks the integration-branch
// namespace.
func (g *HotfixGenerator) hotfixBranchPrefix() string {
	if g.componentName != "" {
		return "hotfix/" + g.componentName + "/"
	}
	return "hotfix/"
}

// getStateTokenRef returns the token expression used to merge the clean-path
// resolution PR. It mirrors the release and promote generators: users configure
// the full expression via the state_token config option, and it defaults to the
// GITHUB_TOKEN expression when unset. The clean-path merge must run as this
// actor so the merge emits a pull_request(closed) event and reaches the build,
// deploy, and finalize chain; the default GITHUB_TOKEN does not emit that event,
// so a hotfix into a repo with no configured state token records no state until
// the operator supplies a trigger-capable token here.
func (g *HotfixGenerator) getStateTokenRef() string {
	return resolveStateTokenRef(g.config)
}

// Enabled reports whether the hotfix workflow should be emitted. The workflow is
// emitted only when the manifest declares two or more environments, since the
// first environment is the build target and at least one further environment is
// required as a hotfix target.
func (g *HotfixGenerator) Enabled() bool {
	return g.config != nil && len(g.config.Environments) >= 2
}

// targetEnvs returns the hotfix target environments: every configured
// environment except the first, which is the build target. Callers must gate on
// Enabled() so the slice is non-empty.
func (g *HotfixGenerator) targetEnvs() []string {
	return g.config.EnvironmentNames()[1:]
}

// getCLIRef mirrors the ref-resolution used by the other generators so the
// emitted setup-cli ref tracks config.cli_version. The default (cli_version
// unset or "latest") resolves to config.DefaultCLIVersion, an immutable release
// tag; "beta" is the explicit opt-in escape hatch to the "master" branch.
func (g *HotfixGenerator) getCLIRef() string {
	return cliSetupRef(g.config)
}

// getManifestFilePath returns the repo-relative manifest path for use in the
// generated workflow, matching the release generator's resolution.
func (g *HotfixGenerator) getManifestFilePath() string {
	return relativeManifestPath(g.config, g.baseDir)
}

// Generate renders the cascade-hotfix workflow.
func (g *HotfixGenerator) Generate() (string, error) {
	// The plans are computed once here: the required-input refusal below and
	// the emission below it must agree about which inputs thread, and the
	// callee files are read once per deploy instead of once per consumer.
	plans := g.deployPlans()

	// Refuse up front a deploy whose callback requires an input no hotfix
	// lane can supply (#697): the emitted reusable-workflow call would fail
	// the dispatch at run time instead.
	if err := g.validateDeployRequiredInputs(plans); err != nil {
		return "", err
	}

	var sb strings.Builder

	g.writeHeader(&sb)
	g.writeTriggers(&sb)
	g.writePermissions(&sb)
	g.writeConcurrency(&sb)
	if err := g.writeJobs(&sb, plans); err != nil {
		return "", err
	}

	return sb.String(), nil
}

func (g *HotfixGenerator) writeHeader(sb *strings.Builder) {
	sb.WriteString(GeneratedFileMarker + "\n")
	fmt.Fprintf(sb, "# Regenerate with: cascade generate-workflow --config %s\n", g.getManifestFilePath())
	sb.WriteString("#\n")
	sb.WriteString("# Cascade hotfix workflow.\n")
	sb.WriteString("#\n")
	sb.WriteString("# Cherry-picks a trunk fix onto a diverged intermediate environment. On\n")
	sb.WriteString("# manual dispatch it plans the cherry-pick, replays the commit onto the\n")
	sb.WriteString("# env/<env> integration branch via a hotfix/<env>/<sha> branch, and opens a\n")
	sb.WriteString("# resolution pull request. When that pull request merges it builds, deploys,\n")
	sb.WriteString("# and finalizes the hotfix for the target environment. Clean cherry-picks\n")
	sb.WriteString("# auto-merge; conflicting ones open a labeled pull request for a human to\n")
	sb.WriteString("# resolve locally before the build/deploy stages run.\n")
	sb.WriteString("\n")
}

func (g *HotfixGenerator) writeTriggers(sb *strings.Builder) {
	if g.componentName != "" {
		fmt.Fprintf(sb, "name: Cascade Hotfix (%s)\n\n", g.componentName)
	} else {
		sb.WriteString("name: Cascade Hotfix\n\n")
	}
	sb.WriteString("on:\n")
	sb.WriteString("  workflow_dispatch:\n")
	sb.WriteString("    inputs:\n")
	sb.WriteString("      commit:\n")
	sb.WriteString("        description: 'Trunk commit SHA(s) to hotfix, comma-delimited (must be on trunk)'\n")
	sb.WriteString("        required: true\n")
	sb.WriteString("        type: string\n")
	sb.WriteString("      target_env:\n")
	sb.WriteString("        description: 'Target environment'\n")
	sb.WriteString("        required: true\n")
	sb.WriteString("        type: choice\n")
	sb.WriteString("        options:\n")
	for _, env := range g.targetEnvs() {
		fmt.Fprintf(sb, "          - %s\n", env)
	}
	sb.WriteString("      pr_number:\n")
	sb.WriteString("        description: 'Existing hotfix PR number to replay (optional)'\n")
	sb.WriteString("        required: false\n")
	sb.WriteString("        type: string\n")
	sb.WriteString("      dry_run:\n")
	sb.WriteString("        description: 'Dry run (validate only, mutate nothing)'\n")
	sb.WriteString("        required: false\n")
	sb.WriteString("        type: boolean\n")
	sb.WriteString("        default: false\n")
	sb.WriteString("  pull_request:\n")
	sb.WriteString("    types: [closed]\n")
	sb.WriteString("    branches:\n")
	fmt.Fprintf(sb, "      - '%s'\n", g.finalizeTriggerBranch())
	sb.WriteString("\n")
}

// writePermissions grants the scopes the hotfix workflow needs: contents:write
// to push the cherry-pick branch, issues:write to seed labels via gh label create
// (required before gh pr create --label), pull-requests:write to open the
// resolution PR, and actions:read for workflow introspection.
func (g *HotfixGenerator) writePermissions(sb *strings.Builder) {
	// Default to a least-privilege top-level block: reads only. The apply job
	// carries contents/issues/pull-requests: write to push the cherry-pick branch,
	// seed labels, and open the resolution PR; the finalize job carries contents:
	// write to commit state. A callback's own scopes (e.g. id-token: write for
	// OIDC) are scoped to its caller job via writeCallbackPermissions.
	base := [][2]string{
		{"contents", "read"},
		{"actions", "read"},
	}
	writeTopLevelPermissions(sb, base)
}

// writeConcurrency keys the apply (dispatch) path per target environment, but
// keys the finalize (pull_request close) path on a per-repository constant so
// concurrent per-environment finalize runs QUEUE rather than race.
//
// Each env's finalize commits the manifest to trunk through the Contents API.
// Keyed per base ref, two envs whose resolution PRs close together fall into
// different concurrency groups and PUT in parallel; the second writer's blob SHA
// is stale and GitHub returns 409, dropping that env's state. A per-repo finalize
// group with cancel-in-progress: false serializes those writes instead. This is
// defense-in-depth: the durable fix is the Contents API 409 read-modify-write
// retry in internal/statewrite, which still protects against any other writer
// (orchestrate, promote, rollback) that a manifest-global group cannot serialize.
func (g *HotfixGenerator) writeConcurrency(sb *strings.Builder) {
	sb.WriteString("concurrency:\n")
	if g.componentName != "" {
		// Bake the component identity into both the finalize (per-repo) and apply
		// (per-target-env) lanes so two components' hotfixes into the same env do
		// not collide on one repo-global group, mirroring the promote fan-out's
		// per-component isolation.
		fmt.Fprintf(sb, "  group: ${{ github.event_name == 'pull_request' && format('hotfix-finalize-%s-{0}', github.repository) || format('hotfix-%s-{0}', github.event.inputs.target_env) }}\n", g.componentName, g.componentName)
	} else {
		sb.WriteString("  group: ${{ github.event_name == 'pull_request' && format('hotfix-finalize-{0}', github.repository) || format('hotfix-{0}', github.event.inputs.target_env) }}\n")
	}
	sb.WriteString("  cancel-in-progress: false\n")
	sb.WriteString("\n")
}

func (g *HotfixGenerator) writeJobs(sb *strings.Builder, plans []*hotfixDeployPlan) error {
	sb.WriteString("jobs:\n")
	g.writePlanJob(sb)
	g.writeApplyJob(sb)
	g.writeCheckJob(sb)
	g.writeContextJob(sb, plans)
	if err := g.writeBuildJobs(sb); err != nil {
		return err
	}
	g.writeDeployJobs(sb, plans)
	g.writeFinalizeJob(sb)
	return nil
}

// writePlanJob emits the plan job, run only on manual dispatch. It fetches env
// branches and tags, then runs `cascade hotfix plan` and surfaces the planner's
// branch-protection suggestions as ::notice:: lines.
func (g *HotfixGenerator) writePlanJob(sb *strings.Builder) {
	sb.WriteString("  plan:\n")
	sb.WriteString("    name: Plan Hotfix\n")
	sb.WriteString("    if: github.event_name == 'workflow_dispatch'\n")
	sb.WriteString("    runs-on: ubuntu-latest\n")
	// The plan job runs the single-flight gate via --repo and self-heals an
	// abandoned env branch by force-pushing it back to its recorded base, so it
	// needs contents: write. The single-flight lookup lists hotfix PRs, which
	// requires pull-requests: read on a private repo. actions: read covers
	// workflow introspection. These writes live on the plan job, not at the
	// least-privilege top level.
	writeJobPermissions(sb, "    ", [][2]string{
		{"contents", "write"},
		{"pull-requests", "read"},
		{"actions", "read"},
	})
	sb.WriteString("    outputs:\n")
	sb.WriteString("      branch: ${{ steps.plan.outputs.branch }}\n")
	sb.WriteString("      fix_sha: ${{ steps.plan.outputs.fix_sha }}\n")
	sb.WriteString("      base_sha: ${{ steps.plan.outputs.base_sha }}\n")
	sb.WriteString("      hotfix_version_candidate: ${{ steps.plan.outputs.hotfix_version_candidate }}\n")
	sb.WriteString("      conflict_expected: ${{ steps.plan.outputs.conflict_expected }}\n")
	sb.WriteString("      no_op: ${{ steps.plan.outputs.no_op }}\n")
	sb.WriteString("      env_sequence: ${{ steps.plan.outputs.env_sequence }}\n")
	for _, env := range g.targetEnvs() {
		fmt.Fprintf(sb, "      commits_%s: ${{ steps.plan.outputs.commits_%s }}\n", env, env)
		fmt.Fprintf(sb, "      no_op_%s: ${{ steps.plan.outputs.no_op_%s }}\n", env, env)
		fmt.Fprintf(sb, "      base_%s: ${{ steps.plan.outputs.base_%s }}\n", env, env)
	}
	sb.WriteString("    steps:\n")
	writeActionStep(sb, g.config, "      ", actionCheckout)
	sb.WriteString("        with:\n")
	sb.WriteString("          fetch-depth: 0\n")

	g.writeSetupCLI(sb)
	g.writeFetchEnvBranches(sb)

	sb.WriteString("      - name: Plan hotfix\n")
	sb.WriteString("        id: plan\n")
	sb.WriteString("        env:\n")
	// GH_TOKEN authenticates the single-flight REST API call the planner makes when
	// --repo is set. Without it the lookup may fail on private repos and the plan aborts.
	sb.WriteString("          GH_TOKEN: ${{ github.token }}\n")
	sb.WriteString("          HOTFIX_COMMIT: ${{ github.event.inputs.commit }}\n")
	sb.WriteString("          HOTFIX_TARGET_ENV: ${{ github.event.inputs.target_env }}\n")
	sb.WriteString("          HOTFIX_DRY_RUN: ${{ github.event.inputs.dry_run }}\n")
	sb.WriteString("        run: |\n")
	sb.WriteString("          cascade hotfix plan \\\n")
	fmt.Fprintf(sb, "            --config %s \\\n", g.getManifestFilePath())
	g.writeComponentFlag(sb, "            ")
	sb.WriteString("            --commits \"$HOTFIX_COMMIT\" \\\n")
	sb.WriteString("            --target-env \"$HOTFIX_TARGET_ENV\" \\\n")
	// --repo wires the single-flight PR lookup to a real REST-backed checker.
	// Without it the gate is inert (the no-op checker), which both skips the
	// single-flight protection and, by design, disables orphan self-heal.
	sb.WriteString("            --repo \"${{ github.repository }}\" \\\n")
	sb.WriteString("            --dry-run=\"$HOTFIX_DRY_RUN\" \\\n")
	sb.WriteString("            --gha-output\n")

	// Q6: surface the planner's ready-to-run branch-protection commands.
	// On the --commits (chain) path, protection_suggestions is not emitted by
	// chainGHAOutputs, so this step's if: guard skips it silently. That is the
	// correct behavior: protection suggestions are single-env-plan output only.
	sb.WriteString("      - name: Surface protection suggestions\n")
	sb.WriteString("        if: steps.plan.outputs.protection_suggestions != ''\n")
	sb.WriteString("        env:\n")
	sb.WriteString("          SUGGESTIONS: ${{ steps.plan.outputs.protection_suggestions }}\n")
	sb.WriteString("        run: |\n")
	sb.WriteString("          while IFS= read -r line; do\n")
	sb.WriteString("            [ -z \"$line\" ] && continue\n")
	sb.WriteString("            echo \"::notice::$line\"\n")
	sb.WriteString("          done <<< \"$SUGGESTIONS\"\n")
}

// writeApplyJob emits the apply job, run on dispatch when not a dry-run. It
// walks the bottom-up env_sequence the planner produced, cherry-picking each
// env's still-to-apply commits onto a hotfix/<env>/<sha> branch, opening a
// resolution PR, and merging it before moving to the next env. Each env's commit
// list and base SHA are resolved from statically baked per-env outputs the plan
// job exposes. The job-level GH_TOKEN is the configured state token so every PR
// is authored by a trigger-capable actor: this fires on: pull_request, which lets
// a protected env branch's required check post on PR open rather than only after
// this run finishes. A clean cherry-pick is merged inline (polling until the PR
// is mergeable so the required check still gates the merge) and the loop proceeds
// to the next env. A conflicting cherry-pick opens a labeled PR for local
// resolution and halts the chain: later envs are left untouched until the
// operator resolves the conflict and re-engages the workflow.
func (g *HotfixGenerator) writeApplyJob(sb *strings.Builder) {
	sb.WriteString("  apply:\n")
	sb.WriteString("    name: Apply Hotfix Cherry-Pick\n")
	sb.WriteString("    needs: plan\n")
	// Gate on env_sequence being non-empty: if the planner emitted no envs to
	// process the apply job is a no-op. Per-env idempotency (all commits already
	// present for a given env) is handled inside the loop where COMMITS is empty.
	sb.WriteString("    if: github.event_name == 'workflow_dispatch' && github.event.inputs.dry_run != 'true' && needs.plan.outputs.env_sequence != ''\n")
	sb.WriteString("    runs-on: ubuntu-latest\n")
	// The apply job pushes the cherry-pick branch (contents: write), seeds labels
	// via gh label create (issues: write), and opens the resolution PR
	// (pull-requests: write). These writes live here, not at the top level.
	writeJobPermissions(sb, "    ", [][2]string{
		{"contents", "write"},
		{"issues", "write"},
		{"pull-requests", "write"},
	})
	sb.WriteString("    env:\n")
	// Author every resolution PR with the configured state token so gh pr create
	// runs as a trigger-capable actor. A PR opened under the default GITHUB_TOKEN
	// is authored by github-actions[bot], and a bot-authored PR does not fire
	// on: pull_request workflows; the env-branch required check would then post
	// only via on: workflow_run after this run finishes, deadlocking against the
	// inline merge poll that waits for that check. A PAT-authored PR fires on:
	// pull_request so the check posts on PR open, independent of this job. When no
	// state token is configured this degrades to GITHUB_TOKEN, in which case
	// post-hotfix automation (early check + finalize) requires the operator to
	// supply a trigger-capable state_token.
	fmt.Fprintf(sb, "      GH_TOKEN: %s\n", g.config.GetStateToken())
	// HOTFIX_COMMIT and HOTFIX_TARGET_ENV carry the operator's original dispatch
	// inputs for human-facing messaging (the conflict PR body's re-engage hint).
	// ENV_SEQUENCE is the planner's bottom-up env chain the loop walks.
	sb.WriteString("      HOTFIX_COMMIT: ${{ github.event.inputs.commit }}\n")
	sb.WriteString("      HOTFIX_TARGET_ENV: ${{ github.event.inputs.target_env }}\n")
	sb.WriteString("      ENV_SEQUENCE: ${{ needs.plan.outputs.env_sequence }}\n")
	sb.WriteString("    steps:\n")
	writeMintSteps(sb, g.config, "      ", seamState)
	writeActionStep(sb, g.config, "      ", actionCheckout)
	sb.WriteString("        with:\n")
	sb.WriteString("          fetch-depth: 0\n")

	g.writeSetupCLI(sb)
	g.writeFetchEnvBranches(sb)

	sb.WriteString("      - name: Configure git identity\n")
	sb.WriteString("        run: |\n")
	writeGitConfigSteps(sb, g.config, "          ")

	// Q2: warn (do not fail) when an env branch lacks required-status-check
	// protection, and print the exact command to configure it. The check loops
	// over the whole chain so every env the apply step may touch is reported.
	sb.WriteString("      - name: Check branch protection on env branch\n")
	sb.WriteString("        continue-on-error: true\n")
	sb.WriteString("        run: |\n")
	sb.WriteString("          for env in $(echo \"$ENV_SEQUENCE\" | tr ',' '\\n'); do\n")
	fmt.Fprintf(sb, "            PROT_PATH=\"repos/${{ github.repository }}/branches/%s${env}/protection\"\n", strings.ReplaceAll(g.envBranchPrefix(), "/", "%2F"))
	sb.WriteString("            PROT=$(gh api \"$PROT_PATH\" 2>/dev/null || echo '')\n")
	sb.WriteString("            CHECKS=$(echo \"$PROT\" | jq -r '.required_status_checks.contexts[]? // empty' 2>/dev/null || echo '')\n")
	sb.WriteString("            if [ -z \"$PROT\" ] || [ -z \"$CHECKS\" ]; then\n")
	fmt.Fprintf(sb, "              echo \"::warning::Branch %s has no required status checks; hotfix auto-merge will NOT be gated by required checks.\"\n", g.envBranchRef())
	sb.WriteString("              echo \"::warning::Configure protection: gh api \\\"$PROT_PATH\\\" -X PUT -f required_status_checks.strict=true -F required_status_checks.contexts[]=hotfix-check\"\n")
	sb.WriteString("            fi\n")
	sb.WriteString("          done\n")

	// Seed both resolution-PR labels before any PR is opened. gh pr create
	// --label fails hard on a missing label; seeding here guarantees both the
	// clean and conflict PR paths can open. The `|| true` keeps the step green on
	// a repeated run where the label already exists, matching the seed command
	// the planner surfaces (protectionSuggestions in internal/hotfix/plan.go).
	sb.WriteString("      - name: Ensure hotfix labels exist\n")
	sb.WriteString("        run: |\n")
	fmt.Fprintf(sb, "          gh label create %s --color B60205 --description \"Cascade hotfix resolution PR\" || true\n", hotfixLabel)
	fmt.Fprintf(sb, "          gh label create %s --color D93F0B --description \"Cascade hotfix resolution PR with cherry-pick conflicts\" || true\n", hotfixConflictLabel)

	// Cherry-pick step: loop bottom-up over env_sequence, resolve per-env commit
	// lists and base SHAs from statically baked env vars, cherry-pick all commits
	// for each env, merge the clean PR, then proceed to the next env. On conflict,
	// open a resolution PR and break out of the loop - later envs are NOT touched.
	sb.WriteString("      - name: Cherry-pick and open resolution PRs\n")
	sb.WriteString("        env:\n")
	for _, env := range g.targetEnvs() {
		upper := strings.ToUpper(env)
		fmt.Fprintf(sb, "          COMMITS_%s: ${{ needs.plan.outputs.commits_%s }}\n", upper, env)
		fmt.Fprintf(sb, "          BASE_%s: ${{ needs.plan.outputs.base_%s }}\n", upper, env)
	}
	sb.WriteString("        run: |\n")
	// REMAINING tracks the envs still to process AFTER the current one. The loop
	// strips the current env (always at the front of REMAINING) before the body
	// runs, so on a conflict REMAINING names exactly the envs left untouched.
	sb.WriteString("          REMAINING=\"$ENV_SEQUENCE\"\n")
	sb.WriteString("          for env in $(echo \"$ENV_SEQUENCE\" | tr ',' '\\n'); do\n")
	sb.WriteString("            REMAINING=\"${REMAINING#\"$env\"}\"\n")
	sb.WriteString("            REMAINING=\"${REMAINING#,}\"\n")
	sb.WriteString("            case \"$env\" in\n")
	for _, env := range g.targetEnvs() {
		upper := strings.ToUpper(env)
		fmt.Fprintf(sb, "              %s) COMMITS=\"$COMMITS_%s\"; BASE=\"$BASE_%s\" ;;\n", env, upper, upper)
	}
	sb.WriteString("            esac\n")
	// A no-op env (all requested commits already present) has an empty commit
	// list; skip it and continue the chain to the next env.
	sb.WriteString("            if [ -z \"$COMMITS\" ]; then\n")
	fmt.Fprintf(sb, "              echo \"::notice::%s: all commits already present, skipping\"\n", g.envBranchRef())
	sb.WriteString("              continue\n")
	sb.WriteString("            fi\n")
	sb.WriteString("            FIRST_COMMIT=$(echo \"$COMMITS\" | cut -d',' -f1)\n")
	sb.WriteString("            SHORT_SHA=$(echo \"$FIRST_COMMIT\" | cut -c1-8)\n")
	fmt.Fprintf(sb, "            BRANCH=\"%s${env}/${SHORT_SHA}\"\n", g.hotfixBranchPrefix())
	// Materialize env/<env> at the planner's validated base if origin lacks it,
	// so the resolution PR has a base branch; the plan enforces tip == BASE when
	// the branch already exists, so this is a no-op create in that case.
	fmt.Fprintf(sb, "            if ! git rev-parse --verify --quiet \"refs/remotes/origin/%s\" >/dev/null; then\n", g.envBranchRef())
	fmt.Fprintf(sb, "              git push origin \"${BASE}:refs/heads/%s\"\n", g.envBranchRef())
	fmt.Fprintf(sb, "              git fetch origin \"+refs/heads/%s:refs/remotes/origin/%s\"\n", g.envBranchRef(), g.envBranchRef())
	sb.WriteString("            fi\n")
	sb.WriteString("            git switch -c \"$BRANCH\" \"$BASE\"\n")
	// The PR-body trailers carry the full comma-joined set of applied trunk
	// commits and the base anchor so the post-merge context job can recover every
	// fix SHA (not just the first) and the base SHA. The Source trailer mirrors the
	// per-env $COMMITS list the cherry-pick loop below applies.
	sb.WriteString("            BODY=$(printf 'Cascade-Hotfix-Target: %s\\nCascade-Hotfix-Source: %s\\nCascade-Hotfix-Base: %s\\n' \"$env\" \"$COMMITS\" \"$BASE\")\n")
	sb.WriteString("            CLEAN=true\n")
	sb.WriteString("            CONFLICT_COMMIT=\"\"\n")
	sb.WriteString("            CONFLICTS=\"\"\n")
	sb.WriteString("            for commit in $(echo \"$COMMITS\" | tr ',' '\\n'); do\n")
	sb.WriteString("              if ! git cherry-pick -x \"$commit\"; then\n")
	sb.WriteString("                CLEAN=false\n")
	sb.WriteString("                CONFLICT_COMMIT=\"$commit\"\n")
	sb.WriteString("                CONFLICTS=$(git diff --name-only --diff-filter=U)\n")
	sb.WriteString("                git add -A\n")
	sb.WriteString("                git -c core.editor=true cherry-pick --continue || git commit -m \"hotfix: cherry-pick $(echo \"$commit\" | cut -c1-8) with conflicts\"\n")
	sb.WriteString("                break\n")
	sb.WriteString("              fi\n")
	sb.WriteString("            done\n")
	sb.WriteString("            if $CLEAN; then\n")
	sb.WriteString("              git push origin \"$BRANCH\"\n")
	sb.WriteString("              gh pr create \\\n")
	fmt.Fprintf(sb, "                --base \"%s\" \\\n", g.envBranchRef())
	sb.WriteString("                --head \"$BRANCH\" \\\n")
	fmt.Fprintf(sb, "                --label %s \\\n", hotfixLabel)
	sb.WriteString("                --title \"hotfix(${env}): cherry-pick ${SHORT_SHA}\" \\\n")
	sb.WriteString("                --body \"$BODY\"\n")
	// Poll mergeability for up to ~5 minutes (20 attempts, 15s apart) so a
	// required status check on a protected env branch has time to report, then
	// merge as the state token so the merge is trigger capable and reaches
	// finalize. The merge must complete before the loop advances so each env's
	// state lands before the next env cherry-picks onto it.
	sb.WriteString("              ATTEMPTS=20\n")
	sb.WriteString("              SLEEP=15\n")
	sb.WriteString("              MERGED=false\n")
	sb.WriteString("              for i in $(seq 1 \"$ATTEMPTS\"); do\n")
	sb.WriteString("                STATE=$(gh pr view \"$BRANCH\" --json mergeable,mergeStateStatus -q '.mergeable + \" \" + .mergeStateStatus' 2>/dev/null || echo \"UNKNOWN UNKNOWN\")\n")
	sb.WriteString("                MERGEABLE=$(echo \"$STATE\" | cut -d' ' -f1)\n")
	sb.WriteString("                STATUS=$(echo \"$STATE\" | cut -d' ' -f2)\n")
	sb.WriteString("                echo \"::notice::resolution PR mergeable=$MERGEABLE state=$STATUS (attempt $i/$ATTEMPTS)\"\n")
	sb.WriteString("                if [ \"$MERGEABLE\" = \"MERGEABLE\" ] && [ \"$STATUS\" != \"BLOCKED\" ]; then\n")
	sb.WriteString("                  if gh pr merge --squash --delete-branch \"$BRANCH\"; then\n")
	sb.WriteString("                    MERGED=true\n")
	sb.WriteString("                    break\n")
	sb.WriteString("                  fi\n")
	sb.WriteString("                fi\n")
	sb.WriteString("                sleep \"$SLEEP\"\n")
	sb.WriteString("              done\n")
	sb.WriteString("              if [ \"$MERGED\" != \"true\" ]; then\n")
	sb.WriteString("                echo \"::error::Resolution PR for $BRANCH did not become mergeable within the timeout; merge it manually to run the hotfix finalize chain\"\n")
	sb.WriteString("                exit 1\n")
	sb.WriteString("              fi\n")
	// Re-fetch the env branches so the next env in the chain cherry-picks onto the
	// just-merged tip.
	sb.WriteString("              git fetch origin '+refs/heads/env/*:refs/remotes/origin/env/*' --tags\n")
	sb.WriteString("            else\n")
	fmt.Fprintf(sb, "              echo \"::warning::Cherry-pick conflicted on %s; opening resolution PR and halting chain\"\n", g.envBranchRef())
	sb.WriteString("              git push origin \"$BRANCH\"\n")
	sb.WriteString("              CONFLICT_BODY=$(printf '%s\\n\\nConflicting files:\\n%s\\n\\nThis resolves %s.\\n\\nEnvironments still pending: %s.\\n\\nAfter merge, re-engage the hotfix workflow targeting %s.\\n\\nResolve locally:\\n  git fetch && git switch %s\\n  # resolve conflicts, then\\n  git push --force-with-lease\\n' \"$BODY\" \"$CONFLICTS\" \"$env\" \"$REMAINING\" \"$HOTFIX_TARGET_ENV\" \"$BRANCH\")\n")
	sb.WriteString("              gh pr create \\\n")
	fmt.Fprintf(sb, "                --base \"%s\" \\\n", g.envBranchRef())
	sb.WriteString("                --head \"$BRANCH\" \\\n")
	fmt.Fprintf(sb, "                --label %s \\\n", hotfixConflictLabel)
	sb.WriteString("                --title \"hotfix(${env}): cherry-pick $(echo \"$CONFLICT_COMMIT\" | cut -c1-8) (conflicts)\" \\\n")
	sb.WriteString("                --body \"$CONFLICT_BODY\"\n")
	sb.WriteString("              break\n")
	sb.WriteString("            fi\n")
	sb.WriteString("          done\n")
}

// writeCheckJob emits the lint validity gate that runs while a hotfix PR
// against an env/* branch is open or closing. Full required-status-check
// designation against the open PR is the operator's branch-protection
// responsibility, surfaced by the apply job's protection-warning step.
func (g *HotfixGenerator) writeCheckJob(sb *strings.Builder) {
	sb.WriteString("  check:\n")
	sb.WriteString("    name: Validate Hotfix PR\n")
	sb.WriteString("    if: github.event_name == 'pull_request' && github.event.pull_request.merged != true\n")
	sb.WriteString("    runs-on: ubuntu-latest\n")
	sb.WriteString("    steps:\n")
	writeActionStep(sb, g.config, "      ", actionCheckout)
	sb.WriteString("        with:\n")
	sb.WriteString("          fetch-depth: 0\n")

	g.writeSetupCLI(sb)

	sb.WriteString("      - name: Validate manifest\n")
	sb.WriteString("        run: |\n")
	fmt.Fprintf(sb, "          MANIFEST_FILE=\"%s\"\n", g.getManifestFilePath())
	sb.WriteString("          RESULT=$(cascade lint --json --config \"$MANIFEST_FILE\")\n")
	sb.WriteString("          echo \"$RESULT\"\n")
	sb.WriteString("          VALID=$(echo \"$RESULT\" | jq -r '.valid // false')\n")
	sb.WriteString("          if [[ \"$VALID\" != \"true\" ]]; then\n")
	sb.WriteString("            echo \"$RESULT\" | jq -r '.errors[]? | \"::error::\" + .'\n")
	sb.WriteString("            echo \"::error::Manifest validation failed\"\n")
	sb.WriteString("            exit 1\n")
	sb.WriteString("          fi\n")
	sb.WriteString("          echo \"::notice::Manifest is valid\"\n")
}

// writeContextJob derives the merged-hotfix target environment from the PR base
// ref and recovers the fix and base SHAs from the resolution PR body trailers
// (Cascade-Hotfix-Source / Cascade-Hotfix-Base, stamped by the apply job). It
// exposes these plus a rollback sha as outputs for the build, deploy, and
// finalize stages. The plan job does not run on the pull_request (merged) path,
// so its job outputs are unavailable here; the PR-body trailers are the carrier.
//
// Since #697 the context job doubles as the deploy lane's preflight, the
// hotfix counterpart of promote's preflight for inputs that key on the target
// environment: it builds, per deploy whose operator inputs ride the matrix, a
// one-entry matrix for the resolved target environment from promote's
// generation-time DEFAULT_INPUTS/ENV_INPUTS payload, and it reads the N-1
// image refs (rollback_image_tag / rollback_image_digest) from live manifest
// state alongside the rollback SHA it already resolves.
func (g *HotfixGenerator) writeContextJob(sb *strings.Builder, plans []*hotfixDeployPlan) {
	sb.WriteString("  context:\n")
	sb.WriteString("    name: Hotfix Context\n")
	// The 'cascade-hotfix' literal must match hotfixLabel.
	sb.WriteString("    if: github.event_name == 'pull_request' && github.event.pull_request.merged == true && contains(github.event.pull_request.labels.*.name, 'cascade-hotfix')\n")
	sb.WriteString("    runs-on: ubuntu-latest\n")

	// The N-1 image refs are emitted only when some deploy's callback
	// declares the matching input, so a manifest whose deploys consume no
	// image refs keeps today's outputs block byte-identical. The names pair
	// with a future target_image_tag preflight output for the deploy lane
	// (#664); until then the deploy lane sources its image refs from the
	// depends_on build jobs' outputs instead.
	anyImageTag, anyImageDigest := false, false
	for _, plan := range plans {
		if plan.declared["image_tag"] {
			anyImageTag = true
		}
		if plan.declared["image_digest"] {
			anyImageDigest = true
		}
	}

	sb.WriteString("    outputs:\n")
	sb.WriteString("      target_env: ${{ steps.ctx.outputs.target_env }}\n")
	sb.WriteString("      fix_sha: ${{ steps.ctx.outputs.fix_sha }}\n")
	sb.WriteString("      base_sha: ${{ steps.ctx.outputs.base_sha }}\n")
	sb.WriteString("      rollback_sha: ${{ steps.ctx.outputs.rollback_sha }}\n")
	if anyImageTag {
		sb.WriteString("      rollback_image_tag: ${{ steps.ctx.outputs.rollback_image_tag }}\n")
	}
	if anyImageDigest {
		sb.WriteString("      rollback_image_digest: ${{ steps.ctx.outputs.rollback_image_digest }}\n")
	}
	for i, plan := range plans {
		if !plan.needsMatrix {
			continue
		}
		outputName := strings.ReplaceAll(g.config.Deploys[i].Name, "-", "_")
		fmt.Fprintf(sb, "      deploy_%s_matrix: ${{ steps.ctx.outputs.deploy_%s_matrix }}\n", outputName, outputName)
	}
	sb.WriteString("    steps:\n")
	// The context job reads the target env's pre-hotfix state SHA from the
	// committed manifest, so the repo must be checked out first. fetch-depth: 0
	// matches the other hotfix jobs that need full history available.
	writeActionStep(sb, g.config, "      ", actionCheckout)
	sb.WriteString("        with:\n")
	sb.WriteString("          fetch-depth: 0\n")
	sb.WriteString("      - name: Derive target environment and hotfix SHAs\n")
	sb.WriteString("        id: ctx\n")
	sb.WriteString("        env:\n")
	sb.WriteString("          BASE_REF: ${{ github.event.pull_request.base.ref }}\n")
	sb.WriteString("          PR_BODY: ${{ github.event.pull_request.body }}\n")
	// Route each matrix deploy's serialized input JSON through env:
	// indirection (the injection-hardened pattern promote's Build Deploy
	// Matrices step uses) so operator-authored values never appear inside a
	// shell quote literal in the run script. ${{ state.* }} refs inside the
	// payload were already resolved at generation time, as promote resolves
	// them; passthrough expressions never enter the payload (they emit
	// verbatim in the deploy job's with: block).
	for i, plan := range plans {
		if !plan.needsMatrix {
			continue
		}
		d := &g.config.Deploys[i]
		upper := strings.ToUpper(strings.ReplaceAll(d.Name, "-", "_"))
		defaultJSON, envJSON := matrixInputsJSON(plan.matrixPayload(d), g.config.EnvironmentNames(), g.state)
		fmt.Fprintf(sb, "          DEFAULT_INPUTS_%s: %s\n", upper, yamlSingleQuote(defaultJSON))
		fmt.Fprintf(sb, "          ENV_INPUTS_%s: %s\n", upper, yamlSingleQuote(envJSON))
	}
	sb.WriteString("        run: |\n")
	fmt.Fprintf(sb, "          TARGET_ENV=\"${BASE_REF#%s}\"\n", g.envBranchPrefix())
	// Recover the full comma-joined set of trunk fix commits and the trunk base
	// anchor from the trailers the apply job stamped into the resolution PR body.
	// The Source trailer carries every applied commit, so keeping the whole value
	// (rather than the first field) threads the complete set to finalize. grep
	// tolerates absent trailers (the || true) so the step never hard-fails here;
	// the finalize command enforces that the required SHAs are present.
	sb.WriteString("          FIX_SHA=$(printf '%s\\n' \"$PR_BODY\" | grep -m1 '^Cascade-Hotfix-Source:' | sed 's/^Cascade-Hotfix-Source:[[:space:]]*//' || true)\n")
	sb.WriteString("          BASE_SHA=$(printf '%s\\n' \"$PR_BODY\" | grep -m1 '^Cascade-Hotfix-Base:' | sed 's/^Cascade-Hotfix-Base:[[:space:]]*//' || true)\n")
	// Resolve the auto-rollback target: the target env's state SHA as recorded in
	// the manifest before this hotfix deploys (the N-1 deployment). yq emits "" for
	// an absent env/state so the downstream rollback gate (rollback_sha != '')
	// stays closed until a prior deployment exists. Mirrors the release generator's
	// ".$MANIFEST_KEY.state.<env>.sha" read.
	fmt.Fprintf(sb, "          MANIFEST_FILE=\"%s\"\n", g.getManifestFilePath())
	fmt.Fprintf(sb, "          MANIFEST_KEY=\"%s\"\n", g.config.GetManifestKey())
	// Component-scoped state nests under state.components.<name>.<env>; the
	// single-component form is the flat state.<env>. The read must match the scope
	// the finalize CLI wrote at so auto-rollback resolves this component's own N-1
	// SHA (and cannot read a sibling's).
	if g.componentName != "" {
		fmt.Fprintf(sb, "          ROLLBACK_SHA=$(yq eval \".$MANIFEST_KEY.state.components.%s.${TARGET_ENV}.sha // \\\"\\\"\" \"$MANIFEST_FILE\")\n", g.componentName)
	} else {
		sb.WriteString("          ROLLBACK_SHA=$(yq eval \".$MANIFEST_KEY.state.${TARGET_ENV}.sha // \\\"\\\"\" \"$MANIFEST_FILE\")\n")
	}
	sb.WriteString("          if [ \"$ROLLBACK_SHA\" = \"null\" ]; then ROLLBACK_SHA=\"\"; fi\n")
	// The N-1 image refs read the same live manifest state the rollback SHA
	// does (#697): the tag is the target env's recorded version (the tag the
	// pre-hotfix deployment ran), the digest is the first non-empty build
	// artifact_id in sorted build-name order (promote's first-non-empty rule:
	// artifact_id is per-build but the deploy threads one env-level value).
	// The same component scoping as the SHA read applies.
	if anyImageTag {
		tagExpr := fmt.Sprintf(".$MANIFEST_KEY.state.%s${TARGET_ENV}.version // \\\"\\\"", stateScopePrefix(g.componentName))
		fmt.Fprintf(sb, "          ROLLBACK_IMAGE_TAG=$(yq eval \"%s\" \"$MANIFEST_FILE\")\n", tagExpr)
		sb.WriteString("          if [ \"$ROLLBACK_IMAGE_TAG\" = \"null\" ]; then ROLLBACK_IMAGE_TAG=\"\"; fi\n")
	}
	if anyImageDigest {
		// `// {}` tolerates an env whose state has no builds map at all
		// (to_entries on an explicit empty map yields nothing) instead of
		// relying on the runner's yq version treating a null input the same
		// way.
		digestExpr := fmt.Sprintf("[.$MANIFEST_KEY.state.%s${TARGET_ENV}.builds // {} | to_entries | sort_by(.key) | .[].value.artifact_id // \\\"\\\" | select(. != \\\"\\\")] | .[0] // \\\"\\\"", stateScopePrefix(g.componentName))
		fmt.Fprintf(sb, "          ROLLBACK_IMAGE_DIGEST=$(yq eval \"%s\" \"$MANIFEST_FILE\")\n", digestExpr)
		sb.WriteString("          if [ \"$ROLLBACK_IMAGE_DIGEST\" = \"null\" ]; then ROLLBACK_IMAGE_DIGEST=\"\"; fi\n")
	}
	// Build each matrix deploy's one-entry matrix for the resolved target
	// environment: the default inputs merged with the target env's
	// env_inputs override, the environment key appended last (promote's
	// matrix-entry shape). Exactly one entry exists, so there is no
	// promotions loop to walk.
	for i, plan := range plans {
		if !plan.needsMatrix {
			continue
		}
		d := &g.config.Deploys[i]
		outputName := strings.ReplaceAll(d.Name, "-", "_")
		upper := strings.ToUpper(outputName)
		fmt.Fprintf(sb, "          # Build the one-entry matrix for deploy: %s (resolved target env)\n", d.Name)
		fmt.Fprintf(sb, "          DEFAULT_INPUTS=\"$DEFAULT_INPUTS_%s\"\n", upper)
		fmt.Fprintf(sb, "          ENV_INPUTS=\"$ENV_INPUTS_%s\"\n", upper)
		sb.WriteString("          ENV_OVERRIDE=$(echo \"$ENV_INPUTS\" | jq -c --arg env \"$TARGET_ENV\" '.[$env] // {}')\n")
		sb.WriteString("          RESOLVED=$(echo \"$DEFAULT_INPUTS\" | jq -c --argjson override \"$ENV_OVERRIDE\" '. + $override')\n")
		sb.WriteString("          RESOLVED=$(echo \"$RESOLVED\" | jq -c --arg env \"$TARGET_ENV\" '. + {environment: $env}')\n")
		fmt.Fprintf(sb, "          MATRIX_%s=\"[$RESOLVED]\"\n", upper)
	}
	sb.WriteString("          {\n")
	sb.WriteString("            echo \"target_env=${TARGET_ENV}\"\n")
	sb.WriteString("            echo \"fix_sha=${FIX_SHA}\"\n")
	sb.WriteString("            echo \"base_sha=${BASE_SHA}\"\n")
	sb.WriteString("            echo \"rollback_sha=${ROLLBACK_SHA}\"\n")
	if anyImageTag {
		sb.WriteString("            echo \"rollback_image_tag=${ROLLBACK_IMAGE_TAG}\"\n")
	}
	if anyImageDigest {
		sb.WriteString("            echo \"rollback_image_digest=${ROLLBACK_IMAGE_DIGEST}\"\n")
	}
	for i, plan := range plans {
		if !plan.needsMatrix {
			continue
		}
		outputName := strings.ReplaceAll(g.config.Deploys[i].Name, "-", "_")
		fmt.Fprintf(sb, "            echo \"deploy_%s_matrix=${MATRIX_%s}\"\n", outputName, strings.ToUpper(outputName))
	}
	sb.WriteString("          } >> \"$GITHUB_OUTPUT\"\n")
}

// stateScopePrefix returns the yq path prefix that scopes a state read to this
// generator's component subtree, including the trailing dot: "" for the flat
// state.<env> form, "components.<name>." for a component-scoped workflow.
func stateScopePrefix(componentName string) string {
	if componentName != "" {
		return fmt.Sprintf("components.%s.", componentName)
	}
	return ""
}

// mergedHotfixGuard is the if-condition gating the post-merge stages: the PR
// merged and carried the cascade-hotfix label.
func mergedHotfixGuard() string {
	// The 'cascade-hotfix' literal must match hotfixLabel.
	return "github.event_name == 'pull_request' && github.event.pull_request.merged == true && contains(github.event.pull_request.labels.*.name, 'cascade-hotfix')"
}

// writeBuildJobs emits one build job per configured build, run on the merged
// hotfix commit. With no builds configured a single no-op build job is emitted so
// downstream needs: references resolve.
func (g *HotfixGenerator) writeBuildJobs(sb *strings.Builder) error {
	if len(g.config.Builds) == 0 {
		sb.WriteString("  build:\n")
		sb.WriteString("    name: Build Hotfix (no-op)\n")
		sb.WriteString("    needs: context\n")
		fmt.Fprintf(sb, "    if: %s\n", mergedHotfixGuard())
		sb.WriteString("    runs-on: ubuntu-latest\n")
		sb.WriteString("    steps:\n")
		sb.WriteString("      - name: No builds configured\n")
		sb.WriteString("        run: echo \"No builds configured; skipping build stage\"\n")
		return nil
	}

	for _, b := range g.config.Builds {
		fmt.Fprintf(sb, "  build-%s:\n", b.Name)
		fmt.Fprintf(sb, "    name: Build %s\n", b.Name)
		sb.WriteString("    needs: context\n")
		fmt.Fprintf(sb, "    if: %s\n", mergedHotfixGuard())
		// Fan the hotfix build out on the build's declared matrix, emitting the
		// same strategy block orchestrate emits for the same build (#683):
		// without it a matrix build runs once on the merged hotfix, producing
		// one artifact instead of one per leg, and a matrix-keyed input has no
		// value to resolve. The block is shared (writeStrategyBlock), so the
		// two surfaces cannot drift on dimensions, max-parallel, or fail-fast.
		if b.Matrix != nil && len(b.Matrix.Dimensions) > 0 {
			writeStrategyBlock(sb, b.Matrix)
		}
		if b.Workflow != "" {
			writeCallbackPermissions(sb, "    ", b.Permissions)
			fmt.Fprintf(sb, "    uses: %s\n", normalizeWorkflowPath(b.Workflow))
			// GitHub Actions rejects a reusable-workflow call that passes an input
			// the callee does not declare, so gate each with: input on the callback's
			// declared workflow_call inputs (mirroring the orchestrate writeWithInputs
			// path). A callee that declares none of these inputs gets no with: block.
			declared := declaredCallbackInputs(g.baseDir, config.CallbackTypeBuild, b.Workflow, b.Inputs, false)
			var withLines []string
			// environment threads the resolved target environment, the same input
			// orchestrate passes to the same callback; a callee that declares it as
			// required fails the reusable-workflow dispatch without it. Emitted
			// first so the with: order matches orchestrate's (environment, sha).
			if declared["environment"] {
				withLines = append(withLines, "      environment: ${{ needs.context.outputs.target_env }}")
			}
			if declared["sha"] {
				withLines = append(withLines, "      sha: ${{ github.event.pull_request.merge_commit_sha }}")
			}
			if declared["target_env"] {
				withLines = append(withLines, "      target_env: ${{ needs.context.outputs.target_env }}")
			}
			// Thread each declared matrix dimension's current leg value, the
			// same lines standardWithInputLines emits for orchestrate's build
			// job: gated on the callee declaring a matching input (GitHub
			// Actions rejects an undeclared input), sorted for deterministic
			// output, and ordered after the standard inputs where orchestrate
			// emits them. A callback that declares a dimension as required
			// fails the reusable-workflow dispatch without it.
			if b.Matrix != nil && len(b.Matrix.Dimensions) > 0 {
				dimKeys := make([]string, 0, len(b.Matrix.Dimensions))
				for k := range b.Matrix.Dimensions {
					dimKeys = append(dimKeys, k)
				}
				sort.Strings(dimKeys)
				for _, k := range dimKeys {
					if declared[k] {
						withLines = append(withLines, fmt.Sprintf("      %s: ${{ matrix.%s }}", k, k))
					}
				}
			}
			// Operator-authored inputs from the manifest (inputs:), threaded under
			// the same rules as orchestrate's writeWithInputs: only inputs the
			// callee declares, after the standard inputs above (which win and are
			// not duplicated), rendered by the shared operator-input helper, in
			// sorted order. See hotfixBuildOperatorInputLines for what is
			// deliberately left out.
			operatorLines, err := hotfixBuildOperatorInputLines(&b, declared, seen(withLines), g.state)
			if err != nil {
				return err
			}
			withLines = append(withLines, operatorLines...)
			if len(withLines) > 0 {
				sb.WriteString("    with:\n")
				for _, line := range withLines {
					sb.WriteString(line + "\n")
				}
			}
			// Honor the same opt-in / least-privilege model as the orchestrate and
			// promote callbacks: emit no secrets block unless the build opted in via
			// secrets: inherit or an explicit per-secret map.
			writeSecretsBlock(sb, b.Secrets)
			continue
		}
		// Hotfix build placeholder step: a steps-based job that echoes the build
		// name. Operators replace this scaffold with the real build commands.
		sb.WriteString("    runs-on: ubuntu-latest\n")
		sb.WriteString("    steps:\n")
		writeActionStep(sb, g.config, "      ", actionCheckout)
		sb.WriteString("        with:\n")
		sb.WriteString("          ref: ${{ github.event.pull_request.merge_commit_sha }}\n")
		fmt.Fprintf(sb, "      - name: Run build %s\n", b.Name)
		sb.WriteString("        run: |\n")
		fmt.Fprintf(sb, "          echo \"build %s\"\n", b.Name)
	}
	return nil
}

// hotfixBuildOperatorInputLines renders a hotfix build's manifest-declared
// inputs (inputs:) through the shared operator-input rules
// (renderOperatorInputs, the same helper orchestrate's writeWithInputs uses):
// only inputs the callee declares, standard inputs already emitted by the
// caller win and are not duplicated, passthrough ${{ ... }} expressions and
// literals render identically to orchestrate, and output is sorted. A
// ${{ state.<env>.<field> }} reference resolves at generation time against the
// environment named in the ref, exactly as orchestrate resolves the same
// input for the same callback; the hotfix target environment being chosen at
// run time is irrelevant because the ref names its own environment.
//
// Per-environment inputs (env_inputs:) are not threaded, matching
// orchestrate's own build callbacks, which do not emit env_inputs either.
// Matrix-keyed inputs are left out only when the build declares no matrix,
// and `needs.*` references other than `needs.context.*` are always left out,
// per the rule below.
func hotfixBuildOperatorInputLines(b *config.BuildConfig, declared map[string]bool, skip map[string]struct{}, state map[string]*config.EnvState) ([]string, error) {
	// A matrix-keyed input resolves per leg only when the build declares a
	// matrix, which writeBuildJobs now fans the hotfix build job out on (the
	// same strategy block orchestrate emits, #683); with one declared the
	// input threads under the shared rules, exactly as orchestrate threads it
	// for the same manifest. With no matrix declared there is no matrix
	// context at run time, so a matrix-keyed input is left out rather than
	// passed as a reference GitHub resolves to an empty string. A `needs.*`
	// reference other than `needs.context.*` is left out either way: the
	// hotfix build job's only need is `context`, so a reference like
	// `needs.setup.outputs.head_sha` would render into the with: block as a
	// job the job cannot resolve -- actionlint rejects it there, and on main
	// the input was not passed at all, so the callee's default applied.
	// `needs.context.*` still threads. Only a reference inside a `${{ ... }}`
	// expression counts, under both filters; a literal that merely contains
	// the text (`ci/matrix.yaml`, `matrix.build`, `needs.setup`) still
	// threads.
	noMatrix := b.Matrix == nil || len(b.Matrix.Dimensions) == 0
	threadable := make(map[string]interface{}, len(b.Inputs))
	for name, value := range b.Inputs {
		if s, ok := value.(string); ok && ((noMatrix && referencesMatrixContext(s)) || referencesNeedsContextExcept(s, "context")) {
			continue
		}
		threadable[name] = value
	}
	return renderOperatorInputs(threadable, func(name string) bool { return declared[name] }, skip, state, "hotfix build "+b.Name)
}

// declaredCallbackInputs returns the set of workflow_call inputs a build or
// deploy callback's reusable workflow declares, so a caller emits only inputs
// the callee accepts. A local workflow is parsed from disk under baseDir; a
// cross-repo workflow (org/repo/.github/workflows/file.yaml@ref) cannot be read
// locally, so it falls back to the standard callback contract (environment and
// sha, plus dry_run only when the callback opts in with supports_dry_run) and
// any operator-declared inputs, mirroring the orchestrate generator's
// crossRepoInputs. An unreadable or unparsable local
// callee yields an empty set, so no with: block is emitted rather than an input
// the callee might reject.
//
// The hotfix build and deploy lanes (writeBuildJobs, writeHotfixDeployWith)
// and the promote generator's rollback and dry_run pass-through (#698) share
// this helper so every call site follows one declared-inputs rule.
func declaredCallbackInputs(baseDir string, callbackType string, workflow string, operatorInputs map[string]interface{}, supportsDryRun bool) map[string]bool {
	set := make(map[string]bool)
	if config.IsExternalWorkflow(workflow) {
		for _, name := range crossRepoInputs(callbackType, operatorInputs, supportsDryRun) {
			set[name] = true
		}
		return set
	}
	path := filepath.Join(baseDir, normalizeWorkflowPath(workflow))
	data, err := os.ReadFile(path)
	if err != nil {
		return set
	}
	names, err := ParseWorkflowInputs(data)
	if err != nil {
		return set
	}
	for _, name := range names {
		set[name] = true
	}
	return set
}

// hotfixDeployLane distinguishes the two hotfix lanes that invoke the
// configured deploy callback: the deploy lane runs it on the merged hotfix
// commit, the rollback lane re-invokes it keyed on the pre-hotfix (N-1) SHA.
// They differ only in where the sha and image inputs come from.
type hotfixDeployLane int

const (
	hotfixLaneDeploy hotfixDeployLane = iota
	hotfixLaneRollback
)

// hotfixDeployPlan captures everything the hotfix deploy and rollback lanes
// thread into the configured deploy callback beyond the
// environment/sha/dry_run contract (#697): which operator inputs ride the
// one-entry matrix the context job resolves for the run-time target
// environment, which emit verbatim, and which depends_on build's declared
// workflow_call outputs source the image inputs on the deploy lane.
type hotfixDeployPlan struct {
	// declared is the callee's declared workflow_call inputs, the same set
	// declaredCallbackInputs returns; every with: line is gated on it.
	declared map[string]bool
	// matrixKeys are the sorted operator input keys (from inputs: and
	// env_inputs:) threaded as ${{ matrix.<key> }}: literals and
	// generation-time-resolved state values. Passthrough keys are excluded
	// (they emit verbatim), and so are keys no hotfix lane can resolve (see
	// hotfixDeployInputDrops).
	matrixKeys []string
	// passthroughKeys are the sorted operator input keys whose inputs:
	// default is a pure passthrough expression; they emit verbatim in with:
	// and never enter the matrix JSON. Only a default-level passthrough
	// threads: an env_inputs-only passthrough (or a passthrough override of a
	// non-passthrough default) has no generation-time value that is correct
	// for the run-time-resolved target environment, so it is dropped rather
	// than silently passing another environment's expression.
	passthroughKeys []string
	// needsMatrix is true when at least one matrix key is declared by the
	// callee: only then does the deploy/rollback job fan out on the context
	// job's matrix. A deploy whose operator inputs are all undeclared or
	// passthrough keeps today's matrix-free shape.
	needsMatrix bool
	// imageTagBuild / imageDigestBuild name the build job ("build-<name>")
	// whose callback declares the image_tag / artifact_id workflow_call
	// output the deploy lane sources that input from, or "" when no
	// depends_on build declares it. The rollback lane never uses these: it
	// reads the N-1 refs from manifest state in the context job instead.
	imageTagBuild    string
	imageDigestBuild string
}

// hotfixReservedInputNames are the input names cascade itself threads on the
// hotfix deploy lanes: the callback contract (environment, sha, dry_run) plus
// the image inputs (#697). The lane's own wiring always wins for these names -
// the sha is the merge commit on the deploy lane and the pre-hotfix N-1 SHA on
// the rollback lane, so an operator-wired value would break the lanes' meaning
// - so an operator input carrying one of these names is dropped rather than
// threaded or duplicated. The hotfix build lane applies the same rule through
// renderOperatorInputs' seen() skip, and orchestrate and promote let their
// standard wiring win the same way.
var hotfixReservedInputNames = map[string]struct{}{
	"environment":  {},
	"sha":          {},
	"dry_run":      {},
	"image_tag":    {},
	"image_digest": {},
}

// hotfixDeployInputDrops reports whether an operator input value cannot be
// threaded on the hotfix deploy lanes, either shape:
//
//   - it references the matrix context (whole, embedded, or deeper inside an
//     expression like format('{0}', matrix.os)): the hotfix deploy's matrix is
//     a synthetic one-entry construct, so no leg resolves the placeholder
//     (promote substitutes matrix.environment/sha/version per promotion; the
//     hotfix lane has no promotion), and threading one would pass the literal
//     expression text to the callback. Mirrors the hotfix build lane's
//     no-matrix filter;
//   - it references the needs context for any job other than `context`: both
//     lanes need only `context` in common (the deploy lane adds the builds,
//     the rollback lane the failing deploy), so a needs.build-* reference
//     resolves on one lane but not the other, where actionlint rejects it.
//     The hotfix build lane applies the same filter.
//
// A key with any such value is dropped entirely: passing nothing leaves the
// callee's default visible, which is safer than passing a value the lane
// cannot resolve.
func hotfixDeployInputDrops(value string) bool {
	return referencesMatrixContext(value) || referencesNeedsContextExcept(value, "context")
}

// matrixPayload returns a shallow copy of the deploy whose inputs:/env_inputs:
// maps carry only the matrix keys, so the serialized DEFAULT_INPUTS /
// ENV_INPUTS JSON matches exactly the keys the deploy job threads: values left
// out of the with: block (passthroughs are excluded by the shared payload
// helpers; matrix-context references are filtered here) do not ride the
// payload either. Keys the callee does not declare stay, matching promote's
// payload: a matrix entry may hold unconsumed keys.
func (p *hotfixDeployPlan) matrixPayload(d *config.DeployConfig) *config.DeployConfig {
	keep := make(map[string]struct{}, len(p.matrixKeys))
	for _, k := range p.matrixKeys {
		keep[k] = struct{}{}
	}
	filtered := *d
	if len(d.Inputs) > 0 {
		inputs := make(map[string]interface{}, len(d.Inputs))
		for k, v := range d.Inputs {
			if _, ok := keep[k]; ok {
				inputs[k] = v
			}
		}
		filtered.Inputs = inputs
	}
	if len(d.EnvInputs) > 0 {
		envInputs := make(map[string]map[string]interface{}, len(d.EnvInputs))
		for env, m := range d.EnvInputs {
			filteredEnv := make(map[string]interface{}, len(m))
			for k, v := range m {
				if _, ok := keep[k]; ok {
					filteredEnv[k] = v
				}
			}
			envInputs[env] = filteredEnv
		}
		filtered.EnvInputs = envInputs
	}
	return &filtered
}

// deployPlans computes the emission plan for every configured deploy once, so
// the required-input validation, the context job's preflight emission, and the
// deploy/rollback lanes cannot disagree about which inputs thread (#697).
func (g *HotfixGenerator) deployPlans() []*hotfixDeployPlan {
	plans := make([]*hotfixDeployPlan, 0, len(g.config.Deploys))
	for i := range g.config.Deploys {
		plans = append(plans, g.newHotfixDeployPlan(&g.config.Deploys[i]))
	}
	return plans
}

// newHotfixDeployPlan computes the emission plan for one configured deploy.
// The operator-input classification mirrors the two deploy-input surfaces:
//   - a key is dropped when any of its declared values (inputs: default or an
//     env_inputs override) is unresolvable on the hotfix lanes
//     (hotfixDeployInputDrops) or carries a reserved cascade-owned name
//     (hotfixReservedInputNames: the lanes' own wiring always wins);
//   - a key whose inputs: default is a pure passthrough expression threads
//     verbatim (promote's default-wins rule). A passthrough override without
//     a passthrough default is dropped: no generation-time value is correct
//     for the run-time-resolved target environment, and passing another
//     environment's expression would be silently wrong;
//   - every other key from inputs: or env_inputs: rides the matrix.
func (g *HotfixGenerator) newHotfixDeployPlan(d *config.DeployConfig) *hotfixDeployPlan {
	plan := &hotfixDeployPlan{
		declared: declaredCallbackInputs(g.baseDir, config.CallbackTypeDeploy, d.Workflow, d.Inputs, d.SupportsDryRun),
	}

	// Collect every declared value per key across the default inputs and all
	// env_inputs overrides, so the drop rules see the whole key.
	values := make(map[string][]interface{})
	collect := func(k string, v interface{}) {
		values[k] = append(values[k], v)
	}
	for k, v := range d.Inputs {
		collect(k, v)
	}
	for _, envMap := range d.EnvInputs {
		for k, v := range envMap {
			collect(k, v)
		}
	}

	defaultIsPassthrough := func(k string) bool {
		s, ok := d.Inputs[k].(string)
		return ok && classifyInputValue(s) == inputPassthrough
	}
	anyPassthrough := func(k string) bool {
		for _, v := range values[k] {
			if s, ok := v.(string); ok && classifyInputValue(s) == inputPassthrough {
				return true
			}
		}
		return false
	}

	for k := range values {
		if _, reserved := hotfixReservedInputNames[k]; reserved {
			continue
		}
		dropped := false
		for _, v := range values[k] {
			if s, ok := v.(string); ok && hotfixDeployInputDrops(s) {
				dropped = true
				break
			}
		}
		if dropped {
			continue
		}
		switch {
		case defaultIsPassthrough(k):
			plan.passthroughKeys = append(plan.passthroughKeys, k)
		case anyPassthrough(k):
			// A passthrough override with no passthrough default: dropped
			// (see the method comment).
			continue
		default:
			plan.matrixKeys = append(plan.matrixKeys, k)
		}
	}
	sort.Strings(plan.matrixKeys)
	sort.Strings(plan.passthroughKeys)

	for _, k := range plan.matrixKeys {
		if plan.declared[k] {
			plan.needsMatrix = true
			break
		}
	}

	plan.imageTagBuild = g.deployImageSourceBuild(d, "image_tag")
	plan.imageDigestBuild = g.deployImageSourceBuild(d, "artifact_id")
	return plan
}

// deployImageSourceBuild returns the build job id ("build-<name>") whose
// callback declares the named workflow_call output, searching the deploy's
// depends_on entries in manifest order (orchestrate's direct-dependency rule:
// outputs thread from direct dependencies only), or "" when no depends_on
// build declares it.
func (g *HotfixGenerator) deployImageSourceBuild(d *config.DeployConfig, outputName string) string {
	for _, dep := range d.DependsOn {
		for i := range g.config.Builds {
			if g.config.Builds[i].Name != dep {
				continue
			}
			for _, out := range g.buildCallbackOutputs(&g.config.Builds[i]) {
				if out == outputName {
					return "build-" + dep
				}
			}
		}
	}
	return ""
}

// buildCallbackOutputs returns the workflow_call output names a build's
// callback declares. A local workflow is parsed from disk; a cross-repo
// workflow cannot be read locally, so the callback contract's assumed outputs
// apply (builds declare artifact_id, mirroring orchestrate's crossRepoOutputs).
// An unreadable or unparsable local callback yields an empty set, the same
// leniency declaredCallbackInputs applies to inputs.
func (g *HotfixGenerator) buildCallbackOutputs(b *config.BuildConfig) []string {
	if config.IsExternalWorkflow(b.Workflow) {
		return crossRepoOutputs(config.CallbackTypeBuild)
	}
	path := filepath.Join(g.baseDir, normalizeWorkflowPath(b.Workflow))
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	outputs, err := ParseWorkflowOutputs(data)
	if err != nil {
		return nil
	}
	return outputs
}

// validateDeployRequiredInputs ports promote's validateRequiredInputs to the
// hotfix lanes (#697): a deploy callback that declares a required input a
// hotfix lane cannot supply fails generation with a message naming the
// deploy, the input, and the lane, instead of emitting a reusable-workflow
// dispatch GitHub would reject. writeDeployJobs emits the deploy job and the
// rollback job for every configured deploy, so both lanes call the callback
// and a required input must be suppliable on each:
//   - environment, sha, and dry_run come from the callback contract, which
//     both lanes thread;
//   - every manifest-declared operator input that threads (a matrix key or a
//     passthrough) is serialized into the context job's one-entry matrix and
//     emitted by both lanes;
//   - image_tag and image_digest always reach the rollback lane, which reads
//     the N-1 refs from manifest state in the context job, but reach the
//     deploy lane only when a depends_on build declares the matching
//     workflow_call output (image_tag, artifact_id) - without one the deploy
//     job omits the with: line and a callback requiring the input would fail
//     that lane's dispatch, so the check refuses with a message naming the
//     deploy lane and the output it would source the input from.
//
// The rollback lane supplies everything the deploy lane does (the shared
// contract and operator threading) plus the state-sourced image refs, so an
// input the rollback lane cannot supply is suppliable on no lane at all and
// fails with the union message.
//
// A matrix-context-referencing input value is not suppliable (the synthetic
// matrix resolves no placeholder), and a cross-repo callback cannot be parsed
// locally so the check skips it, mirroring promote.
func (g *HotfixGenerator) validateDeployRequiredInputs(plans []*hotfixDeployPlan) error {
	var errs []string
	for i := range g.config.Deploys {
		d := &g.config.Deploys[i]
		if config.IsExternalWorkflow(d.Workflow) {
			continue
		}
		required, err := g.deployRequiredInputs(d)
		if err != nil || len(required) == 0 {
			// An unreadable or unparsable callee is as unknowable here as it
			// is to declaredCallbackInputs; the check stays silent rather
			// than failing generation for a workflow the input gating already
			// tolerates.
			continue
		}
		plan := plans[i]

		// Per-lane suppliable sets. Both lanes thread the callback contract
		// and every threaded operator input; the image inputs diverge - the
		// rollback lane always reads them from manifest state, the deploy
		// lane threads them only from a depends_on build's declared output.
		threaded := func(name string) bool {
			return slices.Contains(plan.matrixKeys, name) || slices.Contains(plan.passthroughKeys, name)
		}
		rollbackSupplies := func(name string) bool {
			switch name {
			case "environment", "sha", "dry_run", "image_tag", "image_digest":
				return true
			}
			return threaded(name)
		}
		deploySupplies := func(name string) bool {
			switch name {
			case "environment", "sha", "dry_run":
				return true
			case "image_tag":
				return plan.imageTagBuild != ""
			case "image_digest":
				return plan.imageDigestBuild != ""
			}
			return threaded(name)
		}

		// The available list leads with the contract inputs in their emitted
		// order, then the manifest-declared inputs sorted, so the union
		// message reads like promote's.
		names := []string{"environment", "sha", "dry_run", "image_tag", "image_digest"}
		extra := make([]string, 0, len(plan.matrixKeys)+len(plan.passthroughKeys))
		extra = append(extra, plan.matrixKeys...)
		extra = append(extra, plan.passthroughKeys...)
		sort.Strings(extra)
		for _, name := range extra {
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}

		for _, req := range required {
			if rollbackSupplies(req) && deploySupplies(req) {
				continue
			}
			if !rollbackSupplies(req) {
				// The rollback lane supplies everything the deploy lane does,
				// so this input is suppliable on no lane at all.
				errs = append(errs, fmt.Sprintf(
					"deploy-%s requires input '%s' but it cannot be provided in the hotfix workflow (available: %s)",
					d.Name, req, strings.Join(names, ", ")))
				continue
			}
			// Only the deploy lane starves it. Today that is exactly a
			// required image input with no depends_on build declaring the
			// matching output; say where the deploy lane would source it.
			source, n1 := "image_tag", "tag"
			if req == "image_digest" {
				source, n1 = "artifact_id", "digest"
			}
			errs = append(errs, fmt.Sprintf(
				"deploy-%s requires input '%s' but the hotfix deploy lane cannot supply it (the deploy lane threads it only from a depends_on build's declared %s output; the rollback lane reads the N-1 %s from manifest state)",
				d.Name, req, source, n1))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("required input validation failed:\n  - %s", strings.Join(errs, "\n  - "))
	}
	return nil
}

// deployRequiredInputs returns the workflow_call inputs the deploy's callback
// declares as required (required: true with no default), or an error when the
// callback cannot be read or parsed. Callers treat an error as "unknowable"
// and skip the check for that deploy.
func (g *HotfixGenerator) deployRequiredInputs(d *config.DeployConfig) ([]string, error) {
	path := filepath.Join(g.baseDir, normalizeWorkflowPath(d.Workflow))
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseWorkflowRequiredInputs(data)
}

// buildJobNames returns the build job identifiers emitted by writeBuildJobs so
// deploy jobs can declare correct needs: references.
func (g *HotfixGenerator) buildJobNames() []string {
	if len(g.config.Builds) == 0 {
		return []string{"build"}
	}
	names := make([]string, 0, len(g.config.Builds))
	for _, b := range g.config.Builds {
		names = append(names, "build-"+b.Name)
	}
	return names
}

// writeDeployJobs emits one deploy job per configured deploy, each gated on the
// merged-hotfix guard and invoking the configured deploy callback on the merged
// hotfix commit. Each deploy is paired with a rollback job mirroring the
// promote workflow's rollback mechanics: the same callback re-invoked keyed on
// the pre-hotfix (N-1) SHA.
//
// Every configured deploy is a reusable workflow: validation rejects inline
// run:/shell: callbacks and requires workflow: on every deploy (#161), the same
// invariant the promote and rollback generators rely on, so both lanes are
// always uses: calls.
//
// Since #697 both lanes also thread the deploy's operator inputs
// (inputs:/env_inputs:), image_tag, and image_digest: a deploy whose operator
// inputs ride the matrix fans out on the context job's one-entry matrix, the
// deploy lane sources the image refs from the depends_on builds' outputs, and
// the rollback lane reads the N-1 refs from the context job's manifest-state
// outputs. A deploy declaring none of these keeps today's shape byte-for-byte.
func (g *HotfixGenerator) writeDeployJobs(sb *strings.Builder, plans []*hotfixDeployPlan) {
	buildNeeds := g.buildJobNames()
	needsList := append([]string{"context"}, buildNeeds...)
	needsStr := "[" + strings.Join(needsList, ", ") + "]"

	for i, d := range g.config.Deploys {
		plan := plans[i]
		fmt.Fprintf(sb, "  deploy-%s:\n", d.Name)
		fmt.Fprintf(sb, "    name: Deploy %s\n", d.Name)
		fmt.Fprintf(sb, "    needs: %s\n", needsStr)
		fmt.Fprintf(sb, "    if: %s\n", mergedHotfixGuard())
		writeHotfixDeployMatrixStrategy(sb, plan, d.Name)
		// The deploy is a reusable-workflow (uses:) call to the configured
		// callback, the same shape the promote and rollback generators emit
		// for it. GitHub Actions forbids a job-level environment: key on a
		// uses: job, so the target environment is threaded as the
		// callback-contract environment input and org protection rules
		// (manual approval on prod, etc.) are enforced by the environment:
		// key the callback declares on its own job - the same contract the
		// promote and rollback deploy calls rely on.
		writeCallbackPermissions(sb, "    ", d.Permissions)
		fmt.Fprintf(sb, "    uses: %s\n", normalizeWorkflowPath(d.Workflow))
		g.writeHotfixDeployWith(sb, &d, plan, hotfixLaneDeploy, "      sha: ${{ github.event.pull_request.merge_commit_sha }}")
		writeSecretsBlock(sb, d.Secrets)

		// Rollback job: gated on a rollback sha being available and the deploy
		// failing, mirroring the promote workflow's rollback shape. It
		// re-invokes the same configured deploy callback keyed on the
		// pre-hotfix (N-1) SHA the context job resolved from the manifest.
		//
		// Hotfix auto-rollback is always-on when an N-1 SHA exists (rollback_sha
		// non-empty). Unlike promote, hotfix has no preflight job to carry an
		// explicit rollback_on_failure opt-in signal. Adding a new manifest knob is
		// out of scope; always-on matches the inherent N-1 model of hotfix
		// deployments.
		fmt.Fprintf(sb, "  rollback-%s:\n", d.Name)
		fmt.Fprintf(sb, "    name: Rollback %s\n", d.Name)
		fmt.Fprintf(sb, "    needs: [context, deploy-%s]\n", d.Name)
		fmt.Fprintf(sb, "    if: always() && needs.context.outputs.rollback_sha != '' && needs.deploy-%s.result == 'failure'\n", d.Name)
		writeHotfixDeployMatrixStrategy(sb, plan, d.Name)
		writeCallbackPermissions(sb, "    ", d.Permissions)
		fmt.Fprintf(sb, "    uses: %s\n", normalizeWorkflowPath(d.Workflow))
		g.writeHotfixDeployWith(sb, &d, plan, hotfixLaneRollback, "      sha: ${{ needs.context.outputs.rollback_sha }}")
		writeSecretsBlock(sb, d.Secrets)
	}
}

// writeHotfixDeployMatrixStrategy emits the one-entry matrix strategy block a
// hotfix deploy or rollback job fans out on when the deploy's operator inputs
// ride the context job's matrix (#697), the hotfix counterpart of promote's
// matrix deploy strategy. fail-fast is moot with exactly one entry but is
// emitted false to match promote's strategy shape. A deploy that threads no
// matrix input emits nothing, keeping today's matrix-free job.
//
// The include expression guards on needs.context.result: the workflow file
// carries two triggers, and the context job runs only on the
// pull_request(closed) path, so a runner that evaluates every job's strategy
// even on the workflow_dispatch path - where the plan/apply jobs run and the
// context job is skipped - sees needs.context.outputs.deploy_<name>_matrix
// unresolved. act v0.2.99 does exactly that (its plan executor evaluates each
// job's strategy before any if: gate) and leaves a skipped job's declared
// outputs uninterpolated, so the raw "${{ steps.ctx.outputs... }}" text
// reaches fromJSON and the run dies parsing the matrix. The expression
// therefore falls back to '[]', a zero-entry matrix that leaves the job
// skipped exactly as its if: gate already decided. On the merged path the
// guard is a no-op: the deploy job's needs gate carries no status override
// and the rollback job's non-empty rollback_sha output gate can only hold
// after the context job succeeded, so the matrix is evaluated only when
// needs.context.result == 'success' selects the real one-entry matrix, and
// GitHub's behavior is unchanged.
func writeHotfixDeployMatrixStrategy(sb *strings.Builder, plan *hotfixDeployPlan, deployName string) {
	if !plan.needsMatrix {
		return
	}
	outputName := strings.ReplaceAll(deployName, "-", "_")
	sb.WriteString("    strategy:\n")
	sb.WriteString("      fail-fast: false\n")
	sb.WriteString("      matrix:\n")
	fmt.Fprintf(sb, "        include: ${{ fromJSON(needs.context.result == 'success' && needs.context.outputs.deploy_%s_matrix || '[]') }}\n", outputName)
}

// writeHotfixDeployWith emits the with: block a hotfix deploy or rollback job
// threads into the configured deploy callback: the callback-contract
// environment, sha, and dry_run inputs, with the sha line the caller supplies
// (the merged hotfix commit for a deploy, the pre-hotfix N-1 SHA for a
// rollback), plus the #697 surface: image_tag / image_digest and the deploy's
// operator inputs.
//
// Each input is gated on the callee's declared workflow_call inputs, mirroring
// the hotfix build path: GitHub Actions rejects a reusable-workflow call that
// passes an input the callee does not declare, so a callee that declares none
// of the contract inputs gets no with: block, and a callee that declares only
// some of them receives those alone. The cascade-owned names (environment,
// sha, dry_run, image_tag, image_digest) always win over operator wiring of
// the same names - the plan drops those keys - so the block can never emit a
// duplicate mapping key, and the lane's own sha (merge commit vs pre-hotfix
// SHA) is never overridden by a manifest value.
//
// dry_run uses the null-safe github.event.inputs accessor coerced to a real
// boolean (the same expression orchestrate and promote emit): the deploy and
// rollback lanes run on the merged resolution pull request, where
// github.event.inputs is empty, so a boolean-declaring callee - including one
// that marks it required: true - receives a real false rather than the empty
// string that would fail the dispatch.
//
// The image inputs are lane-specific: the deploy lane threads image_tag /
// image_digest from the depends_on build jobs' declared workflow_call outputs
// (image_tag and artifact_id, orchestrate's direct-dependency rule), but only
// when such a build exists; the rollback lane threads the N-1 refs
// (rollback_image_tag / rollback_image_digest) the context job read from live
// manifest state. A deploy lane with no output-sourcing build omits the lines
// rather than referencing an output the callee does not declare.
//
// Operator inputs split the way promote splits them: passthrough expressions
// (e.g. ${{ vars.x }}) emit verbatim, resolved by GitHub Actions at run time;
// every other value rides the context job's one-entry matrix and threads as
// matrix.<key>, because env_inputs key on the target environment the context
// job resolves only at run time from the merged resolution PR's base ref.
func (g *HotfixGenerator) writeHotfixDeployWith(sb *strings.Builder, d *config.DeployConfig, plan *hotfixDeployPlan, lane hotfixDeployLane, shaLine string) {
	var withLines []string
	if plan.declared["environment"] {
		// From the matrix entry when the deploy fans out on one (promote's
		// matrix deploy shape); else the context job's resolved target env.
		if plan.needsMatrix {
			withLines = append(withLines, "      environment: ${{ matrix.environment }}")
		} else {
			withLines = append(withLines, "      environment: ${{ needs.context.outputs.target_env }}")
		}
	}
	if plan.declared["sha"] {
		withLines = append(withLines, shaLine)
	}
	if plan.declared["dry_run"] {
		withLines = append(withLines, "      dry_run: ${{ github.event.inputs.dry_run == 'true' }}")
	}
	if plan.declared["image_tag"] {
		if lane == hotfixLaneRollback {
			withLines = append(withLines, "      image_tag: ${{ needs.context.outputs.rollback_image_tag }}")
		} else if plan.imageTagBuild != "" {
			withLines = append(withLines, fmt.Sprintf("      image_tag: ${{ needs.%s.outputs.image_tag }}", plan.imageTagBuild))
		}
	}
	if plan.declared["image_digest"] {
		if lane == hotfixLaneRollback {
			withLines = append(withLines, "      image_digest: ${{ needs.context.outputs.rollback_image_digest }}")
		} else if plan.imageDigestBuild != "" {
			withLines = append(withLines, fmt.Sprintf("      image_digest: ${{ needs.%s.outputs.artifact_id }}", plan.imageDigestBuild))
		}
	}
	// Passthrough inputs emit verbatim (sorted for deterministic output);
	// GitHub Actions resolves them at run time. Only a key whose inputs:
	// default is itself a passthrough threads (the default value), so the
	// emitted expression never depends on the run-time-resolved target
	// environment.
	for _, name := range plan.passthroughKeys {
		if plan.declared[name] {
			withLines = append(withLines, fmt.Sprintf("      %s: %s", name, passthroughInputValue(d, name)))
		}
	}
	// Remaining operator inputs thread from the matrix entry (sorted for
	// deterministic output): literals and generation-time-resolved state
	// values arrived there through the context job's JSON merge.
	for _, name := range plan.matrixKeys {
		if plan.declared[name] {
			withLines = append(withLines, fmt.Sprintf("      %s: ${{ matrix.%s }}", name, name))
		}
	}
	if len(withLines) == 0 {
		return
	}
	sb.WriteString("    with:\n")
	for _, line := range withLines {
		sb.WriteString(line + "\n")
	}
}

// deployJobNames returns the deploy job identifiers so the finalize job can
// declare correct needs: references.
func (g *HotfixGenerator) deployJobNames() []string {
	names := make([]string, 0, len(g.config.Deploys))
	for _, d := range g.config.Deploys {
		names = append(names, "deploy-"+d.Name)
	}
	return names
}

// writeFinalizeJob emits the finalize job, run only after all deploys succeed on
// the merged-hotfix path. It runs `cascade hotfix finalize`.
func (g *HotfixGenerator) writeFinalizeJob(sb *strings.Builder) {
	deployNeeds := g.deployJobNames()
	needsList := append([]string{"context"}, deployNeeds...)
	// Finalize needs every build job directly, so it can read each build's
	// result and artifact_id output and record them on the env's state (#707).
	// A deploy already needs its builds, so this adds no ordering.
	for _, b := range g.config.Builds {
		needsList = append(needsList, "build-"+b.Name)
	}
	needsStr := "[" + strings.Join(needsList, ", ") + "]"

	sb.WriteString("  finalize:\n")
	sb.WriteString("    name: Finalize Hotfix\n")
	fmt.Fprintf(sb, "    needs: %s\n", needsStr)
	fmt.Fprintf(sb, "    if: success() && %s\n", mergedHotfixGuard())
	sb.WriteString("    runs-on: ubuntu-latest\n")
	// The finalize job commits the post-hotfix state, so it needs contents: write.
	writeJobPermissions(sb, "    ", [][2]string{{"contents", "write"}})
	sb.WriteString("    env:\n")
	sb.WriteString("      TARGET_ENV: ${{ needs.context.outputs.target_env }}\n")
	// merge-sha is the tip of env/<target> after the resolution PR merged.
	sb.WriteString("      MERGE_SHA: ${{ github.event.pull_request.merge_commit_sha }}\n")
	// fix-sha and base-sha are recovered by the context job from the PR-body
	// trailers the apply job stamped (the plan job does not run on this event).
	sb.WriteString("      FIX_SHA: ${{ needs.context.outputs.fix_sha }}\n")
	sb.WriteString("      BASE_SHA: ${{ needs.context.outputs.base_sha }}\n")
	sb.WriteString("    steps:\n")
	writeMintSteps(sb, g.config, "      ", seamState)
	writeActionStep(sb, g.config, "      ", actionCheckout)
	sb.WriteString("        with:\n")
	sb.WriteString("          fetch-depth: 0\n")

	g.writeSetupCLI(sb)
	// Finalize cross-checks the merge SHA against the env-branch tip, so the env
	// branches must be fetched into the checkout before the verb runs.
	g.writeFetchEnvBranches(sb)

	sb.WriteString("      - name: Finalize hotfix\n")
	sb.WriteString("        env:\n")
	// GH_TOKEN authenticates the Contents REST API write that finalize performs
	// against the protected trunk manifest. It must carry the configured state
	// token so the write bypasses trunk's require-pull-request rule
	// (enforce_admins=false), mirroring the promote and orchestrate finalize state
	// writes; the default GITHUB_TOKEN is github-actions[bot], which trunk
	// protection rejects with a 409. It defaults to GITHUB_TOKEN when no state
	// token is configured, so a repo with a protected trunk must supply a
	// bypass-capable state_token for finalize to record state there. GITHUB_TOKEN
	// authenticates the release/tag API calls, which are not gated by branch
	// protection. GITHUB_REPOSITORY names the target repo for both.
	fmt.Fprintf(sb, "          GH_TOKEN: %s\n", g.getStateTokenRef())
	sb.WriteString("          GITHUB_TOKEN: ${{ secrets.GITHUB_TOKEN }}\n")
	sb.WriteString("          GITHUB_REPOSITORY: ${{ github.repository }}\n")
	sb.WriteString("        run: |\n")
	sb.WriteString("          cascade hotfix finalize \\\n")
	fmt.Fprintf(sb, "            --config %s \\\n", g.getManifestFilePath())
	g.writeComponentFlag(sb, "            ")
	sb.WriteString("            --target-env \"$TARGET_ENV\" \\\n")
	sb.WriteString("            --merge-sha \"$MERGE_SHA\" \\\n")
	sb.WriteString("            --fix-sha \"$FIX_SHA\" \\\n")
	// Each build's result and artifact_id, so finalize records the image the
	// hotfix built on builds.<name>. The hotfix rollback lane reads its
	// image_digest from there; without these the state kept the image from
	// before the hotfix, and a rollback after stacked hotfixes redeployed it
	// (#707). The artifact flag is passed only for a build whose callback
	// declares an artifact_id output, as orchestrate's state write does: the
	// build job has no such output otherwise, and GitHub rejects the
	// expression. An empty value at runtime is ignored by finalize. For a
	// matrix build, GitHub keeps one leg's output, so the recorded artifact
	// is that leg's, the same limit orchestrate's state write has.
	for i := range g.config.Builds {
		b := &g.config.Builds[i]
		job := "build-" + b.Name
		fmt.Fprintf(sb, "            --build-result \"%s=${{ needs.%s.result }}\" \\\n", b.Name, job)
		if slices.Contains(g.buildCallbackOutputs(b), "artifact_id") {
			fmt.Fprintf(sb, "            --build-artifact \"%s=${{ needs.%s.outputs.artifact_id }}\" \\\n", b.Name, job)
		}
	}
	sb.WriteString("            --base-sha \"$BASE_SHA\"\n")
}

// writeSetupCLI emits the setup-cli step, mirroring the merge-queue generator.
func (g *HotfixGenerator) writeSetupCLI(sb *strings.Builder) {
	// github.token is the built-in Actions token, sufficient to authenticate
	// gh release download against the public stablekernel/cascade repository.
	writeSetupCLIStep(sb, setupCLIStep{
		installMode: g.installMode,
		ref:         g.getCLIRef(),
		version:     g.config.GetCLIVersion(),
		source:      g.config.GetCLISource(),
		token:       "${{ github.token }}",
	})
}

// writeFetchEnvBranches emits a step that fetches the env/* branches and tags so
// the cherry-pick base and the planner have the integration history available.
func (g *HotfixGenerator) writeFetchEnvBranches(sb *strings.Builder) {
	sb.WriteString("      - name: Fetch env branches and tags\n")
	sb.WriteString("        run: |\n")
	sb.WriteString("          git fetch origin '+refs/heads/env/*:refs/remotes/origin/env/*' --tags\n")
}
