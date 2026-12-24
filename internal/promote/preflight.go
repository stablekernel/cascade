package promote

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os/exec"
	"slices"
	"sort"
	"strings"

	"github.com/stablekernel/cascade/internal/changelog"
	"github.com/stablekernel/cascade/internal/config"
	"github.com/stablekernel/cascade/internal/git"
	"github.com/stablekernel/cascade/internal/version"
)

// PreflightResult contains all outputs needed by the workflow
type PreflightResult struct {
	// Mode and configuration
	Mode              PromotionMode `json:"mode"`
	Target            string        `json:"target,omitempty"`              // For cascade mode
	Force             bool          `json:"force,omitempty"`               // For default mode
	RollbackOnFailure bool          `json:"rollback_on_failure,omitempty"` // Revert successful deploys if any fails

	// Source/target info
	SourceEnv     string `json:"source_env"`
	TargetEnv     string `json:"target_env"`
	SourceSHA     string `json:"source_sha"`
	SourceVersion string `json:"source_version"`
	// SourceImageDigest is an immutable artifact identifier (e.g. a Docker image
	// content digest) for the source env, threaded alongside the mutable
	// SourceVersion so operators can pin deploys to immutable content. It is
	// sourced from the source env's build state: cascade treats artifact_id as an
	// opaque immutable id, so this is only a real content digest if the operator's
	// build populates artifact_id with one. When the source env has multiple
	// builds, the first build (by sorted build name) with a non-empty artifact_id
	// is used; when none has one, this stays empty and the deploy input is omitted.
	SourceImageDigest string `json:"source_image_digest,omitempty"`

	// Rollback SHA (target env's current SHA before promotion - what we revert to on failure)
	RollbackSHA string `json:"rollback_sha,omitempty"`

	// Changelog comparison point (SHA of first target env before promotion)
	ChangelogBaseSHA string `json:"changelog_base_sha"`

	// Environments to update
	EnvsToUpdate []string `json:"envs_to_update"`
	SkippedEnvs  []string `json:"skipped_envs"`

	// Deploy decisions
	DeploysToRun         []string `json:"deploys_to_run"`          // Local deploys to run
	ExternalDeploysToRun []string `json:"external_deploys_to_run"` // External deploys to run

	// Release info
	IsPrereleaseEnv bool   `json:"is_prerelease_env"`
	IsFinalEnv      bool   `json:"is_final_env"`
	IsCascade       bool   `json:"is_cascade"`
	ReleaseAction   string `json:"release_action"`

	// Full-pass prod deployment (separate from cascade)
	HasProdDeployment bool   `json:"has_prod_deployment"`
	ProdSHA           string `json:"prod_sha"`
	ProdVersion       string `json:"prod_version"`

	// Breaking changes
	HasBreaking       bool   `json:"has_breaking"`
	CanProceed        bool   `json:"can_proceed"`
	BreakingBlockedAt string `json:"breaking_blocked_at,omitempty"` // The transition that was blocked

	// Warnings carries non-fatal advisories surfaced during preflight, for
	// example a forced override of the diverged-env patch-containment guard.
	Warnings []string `json:"warnings,omitempty"`

	// Deploy-only handshake (release_build.disabled preflights that accepted
	// --require-deploy-only-v1 only). DeployOnlyV1 reports the handshake
	// completed; PlanDigest binds the finalize to this exact plan; CLIsha256
	// identifies the cascade binary that computed it, so a finalize that
	// reinstalled a different artifact refuses before any state write.
	// PairRollbackSHAs maps deploy name → environment → the pre-promotion SHA
	// a rollback of that (deploy, env) pair must restore, preferring the
	// deploy's own recorded state over the env-level pointer.
	DeployOnlyV1     bool                         `json:"deploy_only_v1,omitempty"`
	PlanDigest       string                       `json:"plan_digest,omitempty"`
	CLIsha256        string                       `json:"cli_sha256,omitempty"`
	PairRollbackSHAs map[string]map[string]string `json:"pair_rollback_shas,omitempty"`

	// Full promotion result for downstream use
	PromotionResult *PromotionResult `json:"promotion_result"`
}

// Preflighter handles preflight validation and planning
type Preflighter struct {
	cicdFile            *config.CICDFile
	mode                PromotionMode
	target              string // For cascade mode (e.g., "dev-to-prod")
	force               bool   // For default mode
	baseDir             string
	deployChecks        map[string]bool        // deploy name -> include in run
	deploysFilter       []string               // Specific deploys to include (empty = all)
	rollbackOnFailure   bool                   // Revert successful deploys if any fails
	allowDowngrade      bool                   // Permit promoting an older version onto an env
	ancestor            AncestorFunc           // git-ancestry checker for divergence guards
	executableHash      func() (string, error) // deploy-only handshake binary identity
	requireDeployOnlyV1 bool                   // opt-in deploy-only handshake
}

// PreflighterOptions configures the Preflighter
type PreflighterOptions struct {
	Config            *config.CICDFile
	Mode              PromotionMode
	Target            string // For cascade mode (e.g., "dev-to-prod")
	Force             bool   // For default mode
	BaseDir           string
	DeploysFilter     []string // Specific deploys to include (empty = all)
	RollbackOnFailure bool     // Revert successful deploys if any fails
	AllowDowngrade    bool     // Permit promoting an older version onto an env
	// RequireDeployOnlyV1 opts into the deploy-only handshake: the preflight
	// verifies release management is disabled for the resolved config, tags
	// the plan with a digest and its own binary identity, and annotates every
	// promotion with its per-hop expected deploys and rollback revision. The
	// generated disabled-mode preflight always passes it; an enabled config
	// refuses the flag.
	RequireDeployOnlyV1 bool
}

// NewPreflighter creates a new Preflighter instance. Optional behavior (such as
// the git-ancestry checker used by the divergence guards) is supplied through
// functional options so the required inputs stay positional.
func NewPreflighter(opts PreflighterOptions, options ...Option) *Preflighter {
	baseDir := opts.BaseDir
	if baseDir == "" {
		baseDir = "."
	}
	gc := newGuardConfig(options...)
	return &Preflighter{
		cicdFile:            opts.Config,
		mode:                opts.Mode,
		target:              opts.Target,
		force:               opts.Force,
		baseDir:             baseDir,
		deployChecks:        make(map[string]bool),
		deploysFilter:       opts.DeploysFilter,
		rollbackOnFailure:   opts.RollbackOnFailure,
		allowDowngrade:      opts.AllowDowngrade,
		ancestor:            gc.ancestor,
		executableHash:      gc.executableHash,
		requireDeployOnlyV1: opts.RequireDeployOnlyV1,
	}
}

// SetDeployCheck sets whether a deploy should be included
func (p *Preflighter) SetDeployCheck(name string, include bool) {
	p.deployChecks[name] = include
}

// Run executes the preflight checks and returns the result
func (p *Preflighter) Run() (*PreflightResult, error) {
	// 1. Calculate promotion plan using Promoter in dry-run mode. The promoter
	// enforces the "never promote FROM a diverged env" and publish-path guards;
	// it shares this preflighter's ancestry checker so behavior is consistent.
	promoter := &Promoter{
		cicdFile: p.cicdFile,
		dryRun:   true, // Always dry run for preflight
		actor:    "preflight",
		force:    p.force,
		ancestor: p.ancestor,
	}

	promoResult, err := promoter.Promote(p.mode, p.target)
	if err != nil {
		return nil, fmt.Errorf("failed to calculate promotion: %w", err)
	}
	if !promoResult.Success {
		return nil, fmt.Errorf("promotion validation failed: %s", promoResult.Error)
	}

	result := &PreflightResult{
		Mode:              p.mode,
		Target:            p.target,
		Force:             p.force,
		RollbackOnFailure: p.rollbackOnFailure,
		PromotionResult:   promoResult,
		IsCascade:         promoResult.IsCascade,
		ReleaseAction:     promoResult.ReleaseAction,
	}

	// Deploy-only handshake (release_build.disabled preflights that accepted
	// --require-deploy-only-v1). Three jobs:
	//
	//  1. Prove the resolved config really disables release management and
	//     that the computed plan carries no release bookkeeping, so the flag
	//     can never be used to bless an enabled promotion.
	//  2. Bind the plan: every promotion is annotated with the deploys
	//     preflight planned for that hop and the pre-promotion revision a
	//     rollback of the hop must restore, and the whole plan gets a digest
	//     the finalize is required to match.
	//  3. Identify the binary: the running cascade's sha256, so a finalize
	//     that reinstalled a different artifact refuses before any state
	//     write.
	if p.requireDeployOnlyV1 {
		if err := p.applyDeployOnlyHandshake(promoResult, result); err != nil {
			return nil, err
		}
	}

	// 2. Extract source/target from promotion result
	if len(promoResult.Promotions) > 0 {
		first := promoResult.Promotions[0]
		result.SourceEnv = first.SourceEnv
		result.TargetEnv = promoResult.FinalEnv

		// Get source state
		if state := p.cicdFile.State[first.SourceEnv]; state != nil {
			result.SourceSHA = state.SHA
			result.SourceVersion = state.Version
			result.SourceImageDigest = firstNonEmptyArtifactID(state.Builds)
		}

		// Build envs to update list
		for _, promo := range promoResult.Promotions {
			result.EnvsToUpdate = append(result.EnvsToUpdate, promo.Environment)
		}

		// Calculate changelog base SHA (what the first target env currently has)
		// This ensures changelog shows what's new compared to the immediate next env
		firstTargetEnv := first.Environment
		if state := p.cicdFile.State[firstTargetEnv]; state != nil && state.SHA != "" {
			result.ChangelogBaseSHA = state.SHA
		}
		// If empty, workflow will fall back to initial commit (first deployment ever)

		// Get rollback SHA (target env's current SHA before promotion)
		// This is what we revert to if rollback_on_failure is enabled and a deploy fails
		if state := p.cicdFile.State[firstTargetEnv]; state != nil && state.SHA != "" {
			result.RollbackSHA = state.SHA
		}
	}

	// 3. Check for prod deployment
	if promoResult.ProdDeployment != nil {
		result.HasProdDeployment = true
		result.ProdSHA = promoResult.ProdDeployment.SHA
		result.ProdVersion = promoResult.ProdDeployment.Version
	}

	// 4. Determine prerelease/final env and release marker positions
	cfg := p.cicdFile.Config
	envs := cfg.EnvironmentNames()
	var prereleaseEnv, prodEnv string
	hasReleaseMarker := false

	if len(envs) == 0 {
		// No-environment mode (library/CLI projects)
		// Implicit environments: prerelease → release
		prereleaseEnv = "prerelease"
		prodEnv = "release"
		hasReleaseMarker = true // Treat as having release marker for breaking change checks
	} else {
		releaseIdx := indexOf(envs, "release")
		hasReleaseMarker = releaseIdx > 0
		if releaseIdx > 0 {
			prereleaseEnv = envs[releaseIdx-1]
			if releaseIdx < len(envs)-1 {
				prodEnv = envs[len(envs)-1]
			}
		} else if len(envs) >= 2 {
			// Role-aware, positional by default: an explicit role: on an entry moves
			// the prerelease/release markers, otherwise the last/second-from-last
			// entries stand in unchanged.
			prereleaseEnv = cfg.PrereleaseEnvironment()
			prodEnv = cfg.ReleaseEnvironment()
		}
	}

	result.IsPrereleaseEnv = result.TargetEnv == prereleaseEnv
	// is_final_env fires when the publish action lands. Under the implicit
	// chain [envs..., "release", prodEnv] this is either:
	//   - target_env == "release" (default-mode advance to publish marker), or
	//   - target_env == prodEnv with ReleaseAction == "publish" (cascade
	//     atomically through the publish boundary into prod).
	// With release management disabled there is no publish action, so the
	// final-env flag decouples from the release action and reads as the
	// role-aware release environment (config.ReleaseEnvironment: a declared
	// role: release entry wins, else the positional last). Roles move that
	// marker, so a disabled manifest with roles is NOT purely positional —
	// the flag still reads the role-aware environment; what disappears is
	// only the publish action it used to gate. The generated workflow emits
	// no release steps in that mode, so the flag has no release-management
	// consumer there.
	if releaseManagementEnabled(p.cicdFile) {
		result.IsFinalEnv = result.TargetEnv == "release" ||
			(result.TargetEnv == prodEnv && result.ReleaseAction == "publish")
	} else {
		result.IsFinalEnv = result.TargetEnv == prodEnv
	}

	// 5. Detect which deploys need to run. The release marker advance is a
	// metadata step (no deploy jobs), so emit no deploys when target is "release".
	if result.TargetEnv == "release" {
		result.DeploysToRun = nil
		result.ExternalDeploysToRun = nil
	} else {
		result.DeploysToRun, result.ExternalDeploysToRun = p.detectDeployChanges(result.SourceSHA, result.TargetEnv)
	}

	// 6. Check for breaking changes
	// Breaking changes block at: pre-release → release AND release → prod
	result.HasBreaking, result.BreakingBlockedAt = p.checkBreakingChangesForMode(
		promoResult.Promotions, prereleaseEnv, prodEnv, hasReleaseMarker,
	)

	result.CanProceed = !result.HasBreaking

	// 7. Promotion INTO a diverged env: the incoming SHA must contain every
	// recorded patch, otherwise the promotion would silently regress a fix that
	// was deployed into that env. The force flag overrides with a loud warning.
	// Inert for non-diverged targets (no manifest without divergence fields can
	// enter this loop).
	if err := p.checkPatchContainment(promoResult.Promotions, result); err != nil {
		return nil, err
	}

	// 8. Monotonicity / downgrade gate: promoting an older version onto an env
	// regresses it. Block unless --allow-downgrade is set; prod always requires
	// the flag even if a lower env permitted the same downgrade.
	if err := p.checkDowngrade(promoResult.Promotions, result, prodEnv); err != nil {
		return nil, err
	}

	return result, nil
}

// checkDowngrade enforces version monotonicity across the planned promotions.
// For each target env, the incoming SourceVersion must be greater than or equal
// to the env's current version under semver precedence. A strictly older
// incoming version is a downgrade: it is blocked unless allowDowngrade is set,
// in which case a loud warning is recorded and the promotion proceeds. The prod
// env always requires the flag explicitly, even when a lower env in the same
// cascade already permitted the downgrade.
//
// The gate fails open on non-semver inputs: when either the incoming or the
// current version cannot be parsed, it records a warning naming both versions
// and the env, then continues. Envs with an empty incoming or current version
// are skipped silently (first promotion, or version-less manifests).
func (p *Preflighter) checkDowngrade(promotions []EnvPromotion, result *PreflightResult, prodEnv string) error {
	for _, promo := range promotions {
		state := p.cicdFile.State[promo.Environment]
		var currentStr string
		if state != nil {
			currentStr = state.Version
		}

		// The incoming version is the one that actually LANDS on this env, which
		// is promo.Version. In a cascade across the publish boundary these differ
		// from the source env's raw version: the prerelease envs receive the RC
		// (e.g. v1.0.0-rc.0) while the release/prod envs receive the stripped
		// semver (v1.0.0). Comparing every env against result.SourceVersion (the
		// single source env's raw version) wrongly flags the rc-to-release
		// finalization as a downgrade, because an rc sorts below its release under
		// semver precedence. Use promo.Version per env; fall back to SourceVersion
		// only when a promotion carries no version (version-less manifests).
		incomingStr := promo.Version
		if incomingStr == "" {
			incomingStr = result.SourceVersion
		}

		// Skip if either version is empty (first promotion / version-less).
		if incomingStr == "" || currentStr == "" {
			continue
		}

		spec := resolveTagGrammar(p.cicdFile)
		incoming, errIn := version.ParseWithGrammar(spec, incomingStr)
		current, errCur := version.ParseWithGrammar(spec, currentStr)
		if errIn != nil || errCur != nil {
			// FAIL-OPEN: non-semver version -> warn and continue.
			result.Warnings = append(result.Warnings, fmt.Sprintf(
				"downgrade check skipped on env %q: could not compare current version %s to incoming %s; ensure both are semver to enforce monotonicity",
				promo.Environment, currentStr, incomingStr,
			))
			continue
		}

		if incoming.Compare(current) >= 0 {
			// Newer or equal: a forward promotion, allow.
			continue
		}

		// DOWNGRADE: incoming is strictly older than current.
		isProd := promo.Environment == prodEnv
		if p.allowDowngrade {
			result.Warnings = append(result.Warnings, fmt.Sprintf(
				"downgrade on %s from %s to %s permitted via --allow-downgrade",
				promo.Environment, currentStr, incomingStr,
			))
			continue
		}

		if isProd {
			return fmt.Errorf(
				"downgrade blocked on prod env %q: current version %s is newer than incoming %s; prod downgrades always require --allow-downgrade",
				promo.Environment, currentStr, incomingStr,
			)
		}
		return fmt.Errorf(
			"downgrade blocked on env %q: current version %s is newer than incoming %s; pass --allow-downgrade to permit",
			promo.Environment, currentStr, incomingStr,
		)
	}
	return nil
}

// checkPatchContainment enforces the "promote INTO a diverged env requires the
// incoming SHA to contain every recorded patch" rule across the planned
// promotions. For each target env that is diverged, every entry of its Patches
// must be an ancestor of the incoming SHA. A missing patch fails the preflight
// unless force is set, in which case it records a loud warning and proceeds.
//
// The check is fully additive: environments without divergence fields are
// skipped, so a manifest that never diverges never invokes the ancestry checker.
func (p *Preflighter) checkPatchContainment(promotions []EnvPromotion, result *PreflightResult) error {
	for _, promo := range promotions {
		// An unrecorded destination (a component ladder env the parser's
		// root-only seeding never recorded, or an explicit null row) carries no
		// divergence fields: there is nothing to contain, so the guard is
		// neutral there instead of dereferencing the missing row.
		target := p.cicdFile.State[promo.Environment]
		if target == nil || !target.IsDiverged() {
			continue
		}

		incoming := promo.SHA
		for _, patch := range target.Patches {
			contained, err := p.ancestor(patch, incoming)
			if err != nil {
				return fmt.Errorf(
					"failed to verify patch %s is contained in %s for diverged environment %q: %w",
					patch, incoming, promo.Environment, err,
				)
			}
			if contained {
				continue
			}

			if !p.force {
				return fmt.Errorf(
					"cannot promote into diverged environment %q: incoming SHA %s does not contain patch %s. "+
						"Promoting would regress a fix deployed in %q. "+
						"Promote a trunk SHA at or after the patch, or pass --force to override",
					promo.Environment, incoming, patch, promo.Environment,
				)
			}

			result.Warnings = append(result.Warnings, fmt.Sprintf(
				"FORCE OVERRIDE: promoting into diverged environment %q with incoming SHA %s that does NOT contain patch %s; "+
					"this regresses a fix deployed in %q",
				promo.Environment, incoming, patch, promo.Environment,
			))
		}
	}
	return nil
}

// detectDeployChanges determines which deploys need to run based on changes and deploy checks
// Returns (localDeploys, externalDeploys)
func (p *Preflighter) detectDeployChanges(sourceSHA, targetEnv string) ([]string, []string) {
	var localDeploys []string
	var externalDeploys []string

	// Get source environment name for external deploy comparison
	var sourceEnv string
	envNames := p.cicdFile.Config.EnvironmentNames()
	if len(envNames) > 0 {
		sourceEnv = envNames[0] // Default to first env
		// Find the env before targetEnv for source
		for i, env := range envNames {
			if env == targetEnv && i > 0 {
				sourceEnv = envNames[i-1]
				break
			}
		}
	}

	// Process local deploys
	for _, d := range p.cicdFile.Config.Deploys {
		// Check if deploy is in the filter list (if filter is specified)
		if len(p.deploysFilter) > 0 && !stringSliceContains(p.deploysFilter, d.Name) {
			continue
		}

		// Check if deploy is included (from checkbox - legacy support)
		if include, ok := p.deployChecks[d.Name]; ok && !include {
			continue
		}

		// Get target deploy state. Per-deploy state is the most precise
		// comparison point ("when was this specific deploy last run for this
		// env"). When unavailable (typical for first-promotion scenarios
		// where the env has been promoted to some SHA but no deploy has run
		// yet), fall back to the env-level SHA. That captures the semantic
		// "if the env is at SHA X, treat the deploy as having seen X" so
		// trigger filters still apply rather than unconditionally including.
		var targetSHA string
		if state := p.cicdFile.State[targetEnv]; state != nil {
			if ds := state.Deploys[d.Name]; ds != nil {
				targetSHA = ds.SHA
			}
			if targetSHA == "" {
				targetSHA = state.SHA
			}
		}

		// If neither per-deploy nor env-level state exists, include
		// unconditionally: this is a never-deployed env.
		if targetSHA == "" {
			localDeploys = append(localDeploys, d.Name)
			continue
		}

		// Check for changes in triggers. Build-linked deploys inherit the
		// triggers of EVERY build they depend on for promotion change
		// detection (see the deploy types table in the manifest reference),
		// so resolve through GetTriggerSetsForDeploy rather than reading
		// d.Triggers directly: the deploy is promoted when any referenced
		// build's triggers match.
		if p.hasChangesInSets(targetSHA, sourceSHA, p.cicdFile.Config.GetTriggerSetsForDeploy(d.Name)) {
			localDeploys = append(localDeploys, d.Name)
		}
	}

	// Process external deploys (from primary repo coordinating satellites)
	for _, ext := range p.cicdFile.Config.External {
		for _, d := range ext.Deploys {
			// Check if deploy is in the filter list (if filter is specified)
			if len(p.deploysFilter) > 0 && !stringSliceContains(p.deploysFilter, d.Name) {
				continue
			}

			// Check if deploy is included (from checkbox - legacy support)
			if include, ok := p.deployChecks[d.Name]; ok && !include {
				continue
			}

			// Get source and target external deploy states
			var sourceSHAExt, targetSHAExt string
			if state := p.cicdFile.State[sourceEnv]; state != nil {
				if es := state.External[d.Name]; es != nil {
					sourceSHAExt = es.SHA
				}
			}
			if state := p.cicdFile.State[targetEnv]; state != nil {
				if es := state.External[d.Name]; es != nil {
					targetSHAExt = es.SHA
				}
			}

			// Include if never deployed to target or source is different from target
			if targetSHAExt == "" || sourceSHAExt != targetSHAExt {
				externalDeploys = append(externalDeploys, d.Name)
			}
		}
	}

	return localDeploys, externalDeploys
}

// hasChanges checks if there are changes between two SHAs matching any of the triggers
func (p *Preflighter) hasChanges(baseSHA, headSHA string, triggers []string) bool {
	if len(triggers) == 0 {
		return true // No triggers = always deploy
	}
	return p.hasChangesInSets(baseSHA, headSHA, [][]string{triggers})
}

// hasChangesInSets checks if there are changes between two SHAs matching any
// of the trigger pattern sets, one set per gating source (for a build-linked
// deploy, one per referenced build). Sets are evaluated independently and
// OR-ed (config.MatchAnyTriggerSet), so one build's "!" exclusion cannot veto
// a sibling build's positive match.
func (p *Preflighter) hasChangesInSets(baseSHA, headSHA string, sets [][]string) bool {
	if len(sets) == 0 {
		return true // No triggers = always deploy
	}

	// Use git diff to get changed files
	cmd := exec.Command("git", "diff", "--name-only", baseSHA, headSHA)
	cmd.Dir = p.baseDir
	cmd.Env = git.BoundaryEnv(p.baseDir)
	out, err := cmd.Output()
	if err != nil {
		return true // On error, assume changes
	}

	var changedFiles []string
	for _, file := range strings.Split(string(out), "\n") {
		if file = strings.TrimSpace(file); file != "" {
			changedFiles = append(changedFiles, file)
		}
	}

	// Delegate to the shared negation-aware evaluator so promotion change
	// detection agrees with orchestrate and the emitted GitHub Actions paths
	// filter, including "!" exclusion patterns.
	return config.MatchAnyTriggerSet(sets, changedFiles)
}

// checkBreakingChangesForMode checks if there are breaking changes based on mode and transitions.
// Breaking changes block at: pre-release → release AND release → prod
// For cascade mode: blocks entire operation if target includes release or prod
// Returns (hasBreaking, blockedTransition)
func (p *Preflighter) checkBreakingChangesForMode(
	promotions []EnvPromotion,
	prereleaseEnv, prodEnv string,
	hasReleaseMarker bool,
) (bool, string) {
	if len(promotions) == 0 {
		return false, ""
	}

	// A repository may disable the gate for good via the manifest
	// (allow_breaking_changes: true). When set, no crossing blocks, mirroring
	// the per-run --allow-breaking override but applied once for the repo.
	if p.cicdFile.Config.AllowsBreakingChanges() {
		return false, ""
	}

	// Get source SHA for breaking change detection
	sourceSHA := promotions[0].SHA
	if sourceSHA == "" {
		return false, ""
	}

	// Determine the transitions that should be blocked by breaking changes.
	// The implicit chain is [envs..., "release", prodEnv]; we block at the two
	// crossings around the virtual "release" env: prereleaseEnv → release and
	// release → prod. Each promotion's target_env is matched against this set.
	blockedTransitions := make(map[string]string) // target env -> transition description

	if prereleaseEnv != "" {
		blockedTransitions["release"] = fmt.Sprintf("%s → release", prereleaseEnv)
	}
	if prodEnv != "" {
		blockedTransitions[prodEnv] = fmt.Sprintf("release → %s", prodEnv)
	}
	// Pre-#45 callers may pass empty hasReleaseMarker for env lists that
	// don't include "release" literally; the chain is still implicit so we
	// keep both entries above. The flag is preserved for API compatibility.
	_ = hasReleaseMarker

	// Check if any promotion targets a blocked transition
	for _, promo := range promotions {
		if transition, blocked := blockedTransitions[promo.Environment]; blocked {
			// Check for actual breaking changes in the diff
			targetSHA := p.getEnvCurrentSHA(promo.Environment)
			if targetSHA != "" && p.hasBreakingChangesBetween(targetSHA, sourceSHA) {
				return true, transition
			}
		}
	}

	// For cascade mode targeting release or prod, check the final target
	if p.mode == ModeCascade && len(promotions) > 0 {
		finalEnv := promotions[len(promotions)-1].Environment
		if transition, blocked := blockedTransitions[finalEnv]; blocked {
			targetSHA := p.getEnvCurrentSHA(finalEnv)
			if targetSHA != "" && p.hasBreakingChangesBetween(targetSHA, sourceSHA) {
				return true, transition
			}
		}
	}

	return false, ""
}

// getEnvCurrentSHA returns the current SHA for an environment
func (p *Preflighter) getEnvCurrentSHA(env string) string {
	if state := p.cicdFile.State[env]; state != nil {
		return state.SHA
	}
	return ""
}

// hasBreakingChangesBetween reports whether any commit in the range
// (baseSHA, headSHA] is a breaking change per the conventional-commit spec
// (`feat!:`, `fix!:`, or any commit body containing `BREAKING CHANGE:`).
//
// On any failure to read git history, returns false (fail-open). The gate
// is a guardrail, not a hard correctness check, and surfacing parse errors
// at preflight time would make the CLI brittle in environments with shallow
// or partially fetched histories.
func (p *Preflighter) hasBreakingChangesBetween(baseSHA, headSHA string) bool {
	if baseSHA == "" || headSHA == "" {
		return false
	}
	commits, err := git.GetCommits(baseSHA, headSHA, nil)
	if err != nil {
		return false
	}
	return containsBreakingCommit(commits)
}

// containsBreakingCommit reports whether any commit in the slice is breaking
// per the conventional-commit spec. Pure function for unit-testability.
func containsBreakingCommit(commits []git.Commit) bool {
	for _, gc := range commits {
		if cc := changelog.ParseCommit(gc); cc != nil && cc.Breaking {
			return true
		}
	}
	return false
}

// stringSliceContains checks if a string is in a slice
func stringSliceContains(slice []string, item string) bool {
	return slices.Contains(slice, item)
}

// applyDeployOnlyHandshake validates and annotates a promotion plan for the
// deploy-only handshake (release_build.disabled preflights that accepted
// --require-deploy-only-v1). It fails the preflight when the resolved config
// still enables release management, when the plan carries any release
// bookkeeping, or when the binary identity cannot be resolved, and on success
// annotates every promotion with its per-hop expected deploys and rollback
// revision, sets the plan digest, and records the running binary's sha256.
func (p *Preflighter) applyDeployOnlyHandshake(promoResult *PromotionResult, result *PreflightResult) error {
	if err := validateDeployOnlyRuntimeShape(p.cicdFile.Config, promoResult); err != nil {
		return err
	}
	if releaseManagementEnabled(p.cicdFile) {
		return fmt.Errorf("--require-deploy-only-v1 requires release_build.disabled: true on the resolved config; this manifest still enables release management")
	}
	if promoResult.ReleaseAction != "" || promoResult.ReleaseData != nil {
		return fmt.Errorf("--require-deploy-only-v1: computed plan carries release_action %q; release management must be disabled for the deploy-only handshake", promoResult.ReleaseAction)
	}
	for _, promo := range promoResult.Promotions {
		if promo.Environment == "release" || promo.SourceEnv == "release" || promo.Environment == "prerelease" || promo.SourceEnv == "prerelease" {
			return fmt.Errorf("--require-deploy-only-v1: computed plan touches the %q release marker; release management must be disabled for the deploy-only handshake", promo.Environment)
		}
	}

	// Annotate each hop from the pre-operation snapshot. Promote ran dry-run,
	// so p.cicdFile.State still holds the pre-promotion state: detect per hop
	// with the hop's own source SHA and target env (the same trigger sets and
	// filters the plan-wide detection applies), and resolve the rollback
	// revision per (deploy, env) preferring the deploy's own recorded state.
	// Every planned pair is snapshotted into the result's explicit Pairs
	// envelope before any mutation: an entirely filtered plan carries a
	// pointer to an empty slice, never a null or absent field, so the
	// finalize can tell "planned nothing" from "plan not computed" without
	// inferring protocol membership from list presence.
	result.PairRollbackSHAs = make(map[string]map[string]string)
	pairs := make([]DeployPairPlan, 0)
	for i := range promoResult.Promotions {
		promo := &promoResult.Promotions[i]
		local, external := p.detectDeployChanges(promo.SHA, promo.Environment)
		promo.ExpectedDeploys = append(append([]string{}, local...), external...)
		sort.Strings(promo.ExpectedDeploys)
		prior := p.priorRevision(promo.Environment)
		promo.RollbackSHA = prior.envSHA
		promo.RollbackVersion = prior.envVersion
		for _, name := range promo.ExpectedDeploys {
			if result.PairRollbackSHAs[name] == nil {
				result.PairRollbackSHAs[name] = make(map[string]string)
			}
			result.PairRollbackSHAs[name][promo.Environment] = prior.deploySHAs[name]
			// Missing prior state means no prior identity: a destination the
			// promotion never reached (a component ladder declaring an env the
			// parser's root-only seeding never recorded) has no row to read a
			// prior version from. Leave the prior version empty instead of
			// dereferencing the absent row — the empty rollback identity above
			// and the finalize's absence checks treat that statelessness as
			// first-promotion behavior, and a rollback-required request over
			// it is refused below.
			priorVersion := ""
			if envState := p.cicdFile.State[promo.Environment]; envState != nil {
				if row := envState.Deploys[name]; row != nil {
					priorVersion = row.Version
				}
			}
			pairs = append(pairs, DeployPairPlan{
				Environment:  promo.Environment,
				Deploy:       name,
				SHA:          promo.SHA,
				Version:      promo.Version,
				RollbackSHA:  prior.deploySHAs[name],
				PriorVersion: priorVersion,
			})
		}
	}
	// Rollback-required selections without proven prior revisions: a planned
	// pair with no pre-operation revision cannot be compensated, so a
	// rollback-on-failure request over a virgin target is refused with the
	// explicit opt-out instead of silently skipping that rollback.
	if err := refuseRollbackRequiredVirginPair(pairs, p.rollbackOnFailure); err != nil {
		return err
	}
	promoResult.Protocol = DeployOnlyProtocolV1
	promoResult.Pairs = &pairs
	digest, err := planDigest(promoResult, p.cicdFile.Config)
	if err != nil {
		return err
	}
	promoResult.PlanDigest = digest
	result.DeployOnlyV1 = true
	result.PlanDigest = digest
	sha, err := p.executableHash()
	if err != nil {
		return fmt.Errorf("--require-deploy-only-v1: %w", err)
	}
	if sha == "" {
		return fmt.Errorf("--require-deploy-only-v1: the running binary's sha256 resolved to an empty value; the handshake requires a nonempty executable identity")
	}
	result.CLIsha256 = sha
	return nil
}

// priorRevision resolves the pre-promotion revisions of one environment from
// the pre-operation state: the env-level pointer and, per deploy, the deploy's
// own recorded SHA falling back to the env pointer (the same precedence
// detectDeployChanges uses as its comparison base, so the rollback target and
// the trigger comparison agree).
type priorRevisions struct {
	envSHA     string
	envVersion string
	deploySHAs map[string]string
}

func (p *Preflighter) priorRevision(env string) priorRevisions {
	prior := priorRevisions{deploySHAs: make(map[string]string)}
	state := p.cicdFile.State[env]
	if state == nil {
		return prior
	}
	prior.envSHA = state.SHA
	prior.envVersion = state.Version
	for _, ext := range p.cicdFile.Config.External {
		for _, d := range ext.Deploys {
			if es := state.External[d.Name]; es != nil {
				prior.deploySHAs[d.Name] = es.SHA
			}
		}
	}
	for _, d := range p.cicdFile.Config.Deploys {
		if ds := state.Deploys[d.Name]; ds != nil && ds.SHA != "" {
			prior.deploySHAs[d.Name] = ds.SHA
			continue
		}
		if prior.deploySHAs[d.Name] == "" {
			prior.deploySHAs[d.Name] = state.SHA
		}
	}
	return prior
}

// planDigest hashes the canonical JSON of a promotion plan. It is the
// deploy-only handshake's binding between the preflight that computed a plan
// and the finalize that applies it.
// deployOnlyPlanBinding is the canonical data the deploy-only handshake's
// digest binds: the protocol version, the manifest scope, the promotion mode
// and target, the resolved environment ladder, the ordered per-hop plan with
// its annotations, and the explicit pair envelope. The preflight computes it
// from the plan it just built; the finalize reconstructs the same struct from
// the promotion result it received and its own resolved config, so the digest
// matches only when both sides saw the same plan AND the same resolved ladder
// and scope — a manifest that changed between the two steps fails the digest
// before any state write. The digest binds data, not authorship; snapshot
// freshness is checked separately against the live manifest.
type deployOnlyPlanBinding struct {
	Protocol string            `json:"protocol"`
	Scope    string            `json:"scope"`
	Mode     PromotionMode     `json:"mode"`
	Target   string            `json:"target,omitempty"`
	Ladder   []string          `json:"ladder"`
	Plan     []EnvPromotion    `json:"plan"`
	Pairs    *[]DeployPairPlan `json:"pairs"`
}

// deployOnlyScope identifies the manifest scope the plan was computed for:
// the manifest key the state write targets. Both the preflight and the
// finalize resolve it from the same manifest file, so a finalize pointed at a
// different manifest key refuses the plan.
func deployOnlyScope(cfg *config.TrunkConfig) string {
	if cfg != nil && cfg.ManifestKey != "" {
		return cfg.ManifestKey
	}
	return config.DefaultManifestKey
}

// planDigest hashes the canonical JSON of the deploy-only plan binding. It is
// the deploy-only handshake's binding between the preflight that computed a
// plan and the finalize that applies it: both sides marshal the same struct
// (protocol, scope, mode, target, resolved ladder, ordered plan, explicit
// pair envelope) so the digests agree only when every bound value agrees.
func planDigest(result *PromotionResult, cfg *config.TrunkConfig) (string, error) {
	binding := deployOnlyPlanBinding{
		Protocol: result.Protocol,
		Scope:    deployOnlyScope(cfg),
		Mode:     result.Mode,
		Target:   result.Target,
		Plan:     result.Promotions,
		Pairs:    result.Pairs,
	}
	if cfg != nil {
		binding.Ladder = cfg.PromotionLadderNames()
	}
	data, err := json.Marshal(binding)
	if err != nil {
		return "", fmt.Errorf("failed to serialize the promotion plan for its digest: %w", err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// firstNonEmptyArtifactID picks a single deterministic artifact identifier from
// an env's per-build state. artifact_id is per-build, but the deploy threads one
// env-level value, so build names are iterated in sorted order and the first
// build with a non-empty artifact_id wins. Returns "" when no build has one, so
// callers can omit the deploy input gracefully. Operators must populate a
// build's artifact_id output with the content digest to use this; cascade treats
// artifact_id as an opaque immutable id.
func firstNonEmptyArtifactID(builds map[string]*config.BuildState) string {
	names := make([]string, 0, len(builds))
	for name := range builds {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if b := builds[name]; b != nil && b.ArtifactID != "" {
			return b.ArtifactID
		}
	}
	return ""
}
