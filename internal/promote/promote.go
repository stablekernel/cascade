// Package promote implements environment promotion: moving an already
// built artifact from one environment to the next in the chain. The
// generated promotion workflow drives it in phases, a preflight that
// runs the eligibility guards and a finalize that records the new
// deployment state in the manifest.
package promote

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/stablekernel/cascade/internal/config"
	"github.com/stablekernel/cascade/internal/taggrammar"
)

// PromotionMode defines how the promotion operates
type PromotionMode string

const (
	// ModeDefault promotes each environment to its immediate next (sequential)
	// Supports force flag to continue on failure
	ModeDefault PromotionMode = "default"

	// ModeCascade promotes source through all intermediate envs to target (atomic)
	// Bails entirely on any failure - no partial state updates
	ModeCascade PromotionMode = "cascade"
)

// DeployOnlyProtocolV1 names the deploy-only handshake's wire protocol. A
// promotion result carries it (and the matching Pairs envelope) only when the
// preflight ran the deploy-only handshake — release_build.disabled preflights
// that accepted --require-deploy-only-v1. Protocol membership is explicit, so
// neither the preflight nor the finalize infers it from whether the result
// happens to carry per-hop deploy lists.
const DeployOnlyProtocolV1 = "deploy-only-v1"

// DeployPairPlan is one planned (environment, deploy) pair of a deploy-only
// promotion: the pair identity, the revision the hop deploys, the version
// label it carries, and the pre-operation revision a rollback of the pair
// must restore. The preflight handshake snapshots every planned pair before
// any mutation, and the finalize re-checks the live manifest against these
// snapshots before recording state, so a stale plan cannot overwrite a
// revision the environment moved to after planning.
type DeployPairPlan struct {
	Environment string `json:"env"`
	Deploy      string `json:"deploy"`
	// SHA is the revision this pair's deploy callback receives for the hop.
	SHA string `json:"sha"`
	// Version is the version label the hop records alongside SHA.
	Version string `json:"version,omitempty"`
	// RollbackSHA is the pair's pre-operation revision: the deploy's own
	// recorded SHA when it had one, the environment pointer otherwise.
	RollbackSHA string `json:"rollback_sha"`
	// PriorVersion is the deploy row's pre-operation version label, bound so
	// the finalize can detect a leaf edited in place at the same SHA.
	PriorVersion string `json:"prior_version,omitempty"`
}

// EnvPromotion describes what should happen for a single environment
type EnvPromotion struct {
	Environment string `json:"environment"`
	SourceEnv   string `json:"source_env"`
	SHA         string `json:"sha"`
	Version     string `json:"version"`
	NeedsDeploy bool   `json:"needs_deploy"`

	// Deploy-only handshake (release_build.disabled preflights only). Both
	// fields are empty on every enabled-mode promotion and on every marker
	// promotion, so the enabled and single-hop callers see byte-identical
	// JSON. ExpectedDeploys names the deploys preflight planned for THIS
	// hop (source→environment), computed from the pre-operation snapshot;
	// RollbackSHA is the environment's pre-promotion SHA, the revision a
	// rollback of this hop must restore. A hop with no planned deploys
	// carries an empty (but non-nil, in the handshake receipt below)
	// ExpectedDeploys so finalize can distinguish "planned nothing" from
	// "plan not computed".
	ExpectedDeploys []string `json:"expected_deploys,omitempty"`
	RollbackSHA     string   `json:"rollback_sha,omitempty"`
	// RollbackVersion is the environment pointer's pre-operation version
	// label, bound alongside RollbackSHA so the finalize can detect a leaf
	// edited in place at the same SHA.
	RollbackVersion string `json:"rollback_version,omitempty"`
}

// PromotionResult is the output of a promotion operation
type PromotionResult struct {
	Success        bool           `json:"success"`
	Mode           PromotionMode  `json:"mode"`
	Target         string         `json:"target,omitempty"`       // Target for cascade mode (e.g., "dev-to-prod")
	Force          bool           `json:"force,omitempty"`        // Force flag for default mode
	IsCascade      bool           `json:"is_cascade"`             // True for cascade mode
	Promotions     []EnvPromotion `json:"promotions"`             // Successful promotions
	FailedEnvs     []string       `json:"failed_envs,omitempty"`  // Envs that failed (default+force)
	SkippedEnvs    []string       `json:"skipped_envs,omitempty"` // Envs skipped due to no-op
	FinalEnv       string         `json:"final_env,omitempty"`
	ReleaseAction  string         `json:"release_action,omitempty"` // "prerelease", "publish", or ""
	ReleaseData    *ReleaseData   `json:"release_data,omitempty"`
	ProdDeployment *EnvPromotion  `json:"prod_deployment,omitempty"`
	Error          string         `json:"error,omitempty"`

	// Deploy-only wire protocol (release_build.disabled preflights that ran
	// the handshake only). Empty on every enabled-mode result: the envelope is
	// omitted unless the handshake ran, and protocol membership is never
	// inferred from whether per-hop deploy lists happen to be present.
	Protocol string `json:"protocol,omitempty"`
	// Pairs is the explicit envelope of every planned (environment, deploy)
	// pair with its pre-operation rollback revision. Non-nil whenever the
	// handshake ran — an entirely filtered plan carries a pointer to an empty
	// slice, never a null or absent field, so an empty plan is data rather
	// than an missing annotation. Nil on enabled-mode results.
	Pairs *[]DeployPairPlan `json:"pairs,omitempty"`

	// PlanDigest binds a preflight's promotion plan to the finalize that
	// applies it (deploy-only handshake, release_build.disabled preflights
	// only): the sha256 of the canonical promotions JSON. The generated
	// finalize forwards the preflight step's plan_digest output and the
	// finalizer recomputes the digest from the promotion result it received,
	// refusing a mismatch so a finalize can never apply a plan other than
	// the one the preflight step that produced its other outputs computed.
	PlanDigest string `json:"plan_digest,omitempty"`
}

// ReleaseData contains info for release management
type ReleaseData struct {
	SHA        string `json:"sha"`
	RCVersion  string `json:"rc_version"`  // e.g., v1.0.0-rc.0
	SemVersion string `json:"sem_version"` // e.g., v1.0.0
}

// Promoter handles promotion logic
type Promoter struct {
	configPath string
	cicdFile   *config.CICDFile
	dryRun     bool
	actor      string
	force      bool // For default mode: continue on failure
	ancestor   AncestorFunc
	// component, when non-empty, scopes a non-dry-run saveConfig (the simulate
	// path) to state.components.<component>.<env> via config.WriteScopedState. An
	// empty value keeps the flat single-component serialization, byte-identical.
	component string
}

// PromoterOptions configures the Promoter
type PromoterOptions struct {
	ConfigPath string
	DryRun     bool
	Actor      string
	Force      bool // For default mode: continue on failure
	// Component scopes persisted state to the named declared component. Empty
	// selects the single-component path, byte-identical to today.
	Component string
}

// NewPromoter creates a new Promoter. Optional behavior (such as the
// git-ancestry checker used by the divergence guards) is supplied through
// functional options so the required inputs stay positional.
func NewPromoter(opts PromoterOptions, options ...Option) (*Promoter, error) {
	cicdFile, err := config.ParseManifestFile(opts.ConfigPath, config.DefaultManifestKey)
	if err != nil {
		return nil, fmt.Errorf("failed to parse config: %w", err)
	}

	// For a component-scoped promotion the recorded source and target env state
	// lives under state.components.<component>.<env>, not the flat state.<env>
	// rows the promotion reads. Overlay the component's own rows into the working
	// state map so every existing State[env] lookup transparently sees that
	// component's seed. The write path stays component-scoped, so the overlaid
	// rows never leak back into the manifest as flat state.
	if err := overlayComponentState(cicdFile, opts.ConfigPath, config.DefaultManifestKey, opts.Component); err != nil {
		return nil, err
	}

	// Swap the working config for the component's resolved config so the
	// promotion advances, gates, versions, and publishes against exactly what
	// the generator emitted the component's workflow from (its environments
	// subset, deploys, tag grammar, and every other override). A no-op for the
	// single-component (empty) path.
	if err := applyResolvedComponentConfig(cicdFile, opts.Component); err != nil {
		return nil, err
	}

	actor := opts.Actor
	if actor == "" {
		actor = "github-actions[bot]"
	}

	gc := newGuardConfig(options...)

	return &Promoter{
		configPath: opts.ConfigPath,
		cicdFile:   cicdFile,
		dryRun:     opts.DryRun,
		actor:      actor,
		force:      opts.Force,
		ancestor:   gc.ancestor,
		component:  opts.Component,
	}, nil
}

// overlayComponentState overlays a component's recorded per-env state, read from
// the manifest at configPath under state.components.<component>.<env>, into the
// working flat state map. Every State[env] lookup in preflight, promotion, and
// finalization then sees that component's seed without teaching each lookup
// about the components subtree. It is a no-op when component is empty, keeping
// the single-component path byte-identical. It is the read counterpart to the
// component-scoped state writes: those keep the persisted form component-scoped,
// so an overlaid row is never round-tripped back to the manifest as a flat
// state.<env> node. An empty manifestKey resolves to config.DefaultManifestKey.
func overlayComponentState(cicdFile *config.CICDFile, configPath, manifestKey, component string) error {
	_, err := overlayComponentStateLoaded(cicdFile, configPath, manifestKey, component)
	return err
}

// overlayComponentStateLoaded is overlayComponentState for the finalizer
// constructor: it returns exactly the rows the overlay loaded, from the same
// single disk read, so the validated component baseline is captured from the
// load itself instead of being inferred from another read. The returned rows
// are the live pointers installed into the state map; a snapshot caller must
// serialize them (marshalEnvStateYAML) at capture time.
func overlayComponentStateLoaded(cicdFile *config.CICDFile, configPath, manifestKey, component string) (map[string]*config.EnvState, error) {
	if component == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read config for component state: %w", err)
	}
	compState, err := config.ReadComponentState(raw, manifestKey, component)
	if err != nil {
		return nil, fmt.Errorf("failed to read component state: %w", err)
	}
	if cicdFile.State == nil {
		cicdFile.State = make(map[string]*config.EnvState)
	}
	for env, st := range compState {
		cicdFile.State[env] = st
	}
	return compState, nil
}

// applyResolvedComponentConfig swaps the working config for the named
// component's fully resolved config, read via
// config.TrunkConfig.ResolveComponent. The generator emits the component's
// promote workflow from that same resolved config (deploy job names and their
// deploys_to_run gates, tag grammar, environments, publish shape), so the
// promote runtime must plan, gate, and finalize against it too: a runtime that
// keeps any root field disagrees with the workflow it is driving. Copying only
// selected fields is exactly how the component deploy gate went silently dead
// (only Environments was carried over, so preflight emitted root deploy names
// the generated gates never matched, the downgrade gate failed open on
// prefixed versions, and publish never stripped a component pre-release
// token). The assignment is therefore wholesale, never per-field. It is a
// no-op when component is empty (the single-component path is byte-identical)
// or when the manifest carries no config.
func applyResolvedComponentConfig(cicdFile *config.CICDFile, component string) error {
	if component == "" || cicdFile.Config == nil {
		return nil
	}
	// A component may be recorded only under state.components (per-component state
	// seeding) without a config.components declaration. Such a component carries no
	// overrides, so the repo-global config already applies; there is nothing to
	// resolve and resolving would fail on the undeclared name. Swap the config only
	// for a component the config actually declares.
	if _, declared := cicdFile.Config.Components[component]; !declared {
		return nil
	}
	resolved, err := cicdFile.Config.ResolveComponent(component)
	if err != nil {
		return fmt.Errorf("resolving component %q: %w", component, err)
	}
	// Carry the component namespace boundary into the working grammar. A
	// component reads and emits its versions under its resolved grammar with
	// StrictPrefix forced true (ResolvedComponent.TagGrammarSpec's isolation
	// invariant), and the permissive read-side prefix pattern cannot even parse
	// a prefixed version like api-1.2.0. Without this flip the downgrade gate
	// would keep failing open on component versions despite the config swap.
	if resolved.Config.TagGrammar == nil {
		resolved.Config.TagGrammar = &config.TagGrammarConfig{}
	}
	resolved.Config.TagGrammar.StrictPrefix = true
	cicdFile.Config = resolved.Config
	return nil
}

// Promote executes a promotion and returns the result
// mode: "default" for sequential single-step, "cascade" for atomic multi-step
// target: for cascade mode, the target (e.g., "dev-to-prod")
func (p *Promoter) Promote(mode PromotionMode, target string) (*PromotionResult, error) {
	switch mode {
	case ModeDefault:
		return p.defaultPromotion()
	case ModeCascade:
		if target == "" {
			return &PromotionResult{
				Success: false,
				Mode:    mode,
				Error:   "cascade mode requires a target (e.g., dev-to-prod)",
			}, nil
		}
		return p.cascadePromotion(target)
	default:
		return &PromotionResult{
			Success: false,
			Mode:    mode,
			Error:   fmt.Sprintf("unknown promotion mode: %s", mode),
		}, nil
	}
}

// defaultPromotion implements sequential single-step promotion.
// Each environment promotes to its immediate next only, based on current state snapshot.
// If force=true, continues to next env even if current step fails.
// State is committed for successful steps (partial commit on force+failure).
func (p *Promoter) defaultPromotion() (*PromotionResult, error) {
	// Release management gate: release_build.disabled turns off every
	// release-management side effect (release objects, RC-tag stripping, the
	// virtual publish boundary). Promotion itself keeps working over the real
	// environment ladder.
	releaseEnabled := releaseManagementEnabled(p.cicdFile)

	// Handle no-environment mode (library/CLI projects)
	// Use implicit environments: prerelease → release
	if len(p.cicdFile.Config.EnvironmentNames()) == 0 {
		return p.noEnvironmentPromotion()
	}

	// The promotion ladder. With release management disabled the literal
	// "release" marker is excluded (config.PromotionLadderNames): the walk
	// then plans every real hop, including the pair the marker used to
	// interrupt, instead of reporting deployments up to date across it.
	envs := p.cicdFile.Config.EnvironmentNames()
	if !releaseEnabled {
		envs = p.cicdFile.Config.PromotionLadderNames()
		// A disabled manifest whose only declared environment is the literal
		// "release" marker filters to an empty ladder: a disabled manifest
		// never maintains the marker, so there is no environment to promote
		// into. Refuse before the prod-position lookup below indexes the empty
		// slice (an enabled manifest with the same shape takes its normal path
		// — the marker is a live virtual env there, and the up-to-date check
		// below reports it as such).
		if len(envs) == 0 {
			return &PromotionResult{
				Success: false,
				Mode:    ModeDefault,
				Error:   "release management is disabled (release_build.disabled: true) and the manifest declares no promotable environments (only the \"release\" marker, which a disabled manifest never maintains); nothing to promote",
			}, nil
		}
	}

	// Snapshot current state; include "release" since it's a virtual env
	// in the chain but isn't necessarily in the env list.
	preState := make(map[string]*config.EnvState)
	for _, env := range envs {
		if state, ok := p.cicdFile.State[env]; ok && state != nil {
			stateCopy := *state
			preState[env] = &stateCopy
		}
	}
	if state, ok := p.cicdFile.State["release"]; ok && state != nil {
		stateCopy := *state
		preState["release"] = &stateCopy
	}

	timestamp := time.Now().UTC().Format(time.RFC3339)
	var promotions []EnvPromotion
	var skippedEnvs []string

	// Determine prerelease and prod positions. The implicit chain is
	// [envs..., "release", prodEnv]. "release" is a virtual env between
	// the prerelease env and prod where the publish action lands. Each
	// `mode: default` invocation advances state through the chain by one
	// logical step, stopping at the publish boundary.
	// Role-aware, positional by default: role: on an environments entry moves the
	// release/prerelease markers; unset roles keep the last/second-from-last
	// positional defaults, so a manifest without roles behaves exactly as before.
	// With release management disabled the final deployment environment is the
	// filtered ladder's last entry: a literal "release" entry is the marker, not
	// a deployment target, so the last real environment is the walk's end.
	prodEnv := p.cicdFile.Config.ReleaseEnvironment()
	if !releaseEnabled {
		prodEnv = envs[len(envs)-1]
	}
	releaseIdx := indexOf(envs, "release")
	var prereleaseEnv string
	if releaseIdx > 0 {
		prereleaseEnv = envs[releaseIdx-1]
	} else if len(envs) >= 2 {
		prereleaseEnv = p.cicdFile.Config.PrereleaseEnvironment()
	}

	result := &PromotionResult{
		Success:   true,
		Mode:      ModeDefault,
		Force:     p.force,
		IsCascade: false,
	}

	// Sequential walk through env pairs. Stops at the publish boundary
	// (sourceEnv == prereleaseEnv && targetEnv == prodEnv): that crossing
	// produces a "release" promotion that advances state[release] only;
	// state[prodEnv] is advanced by a subsequent default-mode invocation.
	for i := 0; i < len(envs)-1; i++ {
		sourceEnv := envs[i]
		targetEnv := envs[i+1]

		// Skip "release" as a target if it's literally in the env list. The
		// release marker is advanced via the publish path, not as a normal env.
		// With release management disabled the marker is never maintained, so a
		// marker row is also skipped as a SOURCE: its recorded state is stale
		// publish bookkeeping, not a deployable version.
		if targetEnv == "release" || (!releaseEnabled && sourceEnv == "release") {
			continue
		}

		sourceState := preState[sourceEnv]

		// Skip if source has no state
		if sourceState == nil || sourceState.SHA == "" {
			skippedEnvs = append(skippedEnvs, targetEnv)
			continue
		}

		// Guard: never promote FROM a diverged env. Its SHA is not on trunk and
		// must not propagate upward. Only fires when divergence fields are set,
		// so non-diverged manifests never reach this branch.
		if sourceState.IsDiverged() {
			result.Success = false
			result.Error = divergedSourceError(sourceEnv, sourceState).Error()
			return result, nil
		}

		targetState := preState[targetEnv]

		// Skip if already in sync (no-op)
		if targetState != nil && targetState.SHA == sourceState.SHA {
			skippedEnvs = append(skippedEnvs, targetEnv)
			continue
		}

		// Publish boundary: crossing from prereleaseEnv to prodEnv. Instead of
		// advancing state[prodEnv] here, advance the virtual "release" env
		// (state marker + publish action). State[prodEnv] is left untouched;
		// a subsequent default-mode invocation handles release→prod.
		//
		// With release management disabled there is no publish boundary: the
		// prerelease→prod crossing is a plain env-pair advance (the fall-through
		// below), carrying the source version — RC suffix included — unchanged.
		if releaseEnabled && sourceEnv == prereleaseEnv && targetEnv == prodEnv {
			// Skip if state[release] is already at sourceState.SHA. The
			// publish was completed by a prior invocation. Without this, a
			// repeat default-mode call would re-emit a no-op publish promo
			// instead of falling through to the release→prod fallback below.
			if rs := preState["release"]; rs != nil && rs.SHA == sourceState.SHA {
				break
			}
			semVersion := p.stripPreRelease(sourceState.Version)
			promo := EnvPromotion{
				Environment: "release",
				SourceEnv:   sourceEnv,
				SHA:         sourceState.SHA,
				Version:     semVersion,
				NeedsDeploy: false, // release marker advance, no deploy
			}
			promotions = append(promotions, promo)

			if !p.dryRun {
				if p.cicdFile.State == nil {
					p.cicdFile.State = make(map[string]*config.EnvState)
				}
				if p.cicdFile.State["release"] == nil {
					p.cicdFile.State["release"] = &config.EnvState{}
				}
				p.cicdFile.State["release"].SHA = sourceState.SHA
				p.cicdFile.State["release"].Version = semVersion
				p.cicdFile.State["release"].CommittedAt = timestamp
				p.cicdFile.State["release"].CommittedBy = p.actor
			}

			result.ReleaseAction = "publish"
			result.ReleaseData = &ReleaseData{
				SHA:        sourceState.SHA,
				RCVersion:  sourceState.Version,
				SemVersion: semVersion,
			}
			break
		}

		// Normal env-pair advance
		promo := EnvPromotion{
			Environment: targetEnv,
			SourceEnv:   sourceEnv,
			SHA:         sourceState.SHA,
			Version:     sourceState.Version,
			NeedsDeploy: true,
		}
		promotions = append(promotions, promo)

		if !p.dryRun {
			if p.cicdFile.State == nil {
				p.cicdFile.State = make(map[string]*config.EnvState)
			}
			if p.cicdFile.State[targetEnv] == nil {
				p.cicdFile.State[targetEnv] = &config.EnvState{}
			}
			p.cicdFile.State[targetEnv].SHA = sourceState.SHA
			p.cicdFile.State[targetEnv].Version = sourceState.Version
			p.cicdFile.State[targetEnv].CommittedAt = timestamp
			p.cicdFile.State[targetEnv].CommittedBy = p.actor
		}

		if releaseEnabled && targetEnv == prereleaseEnv {
			result.ReleaseAction = "prerelease"
			result.ReleaseData = &ReleaseData{
				SHA:        sourceState.SHA,
				RCVersion:  sourceState.Version,
				SemVersion: p.stripPreRelease(sourceState.Version),
			}
		}
	}

	// Handle "release" state marker when "release" is literally in the env list.
	// This path matches the implicit-chain semantics for env lists that
	// explicitly include the marker. Gated on release management: a disabled
	// manifest never maintains the marker.
	if releaseEnabled && releaseIdx > 0 && prereleaseEnv != "" {
		sourceState := preState[prereleaseEnv]
		if sourceState != nil && sourceState.SHA != "" {
			// Publish-path assertion: the SHA reaching the release marker (and
			// thus publish) must come from a non-diverged source. Inert unless
			// the prerelease env carries divergence fields.
			if sourceState.IsDiverged() {
				result.Success = false
				result.Error = divergedSourceError(prereleaseEnv, sourceState).Error()
				return result, nil
			}
			releaseState := preState["release"]
			if releaseState == nil || releaseState.SHA != sourceState.SHA {
				if !p.dryRun {
					if p.cicdFile.State == nil {
						p.cicdFile.State = make(map[string]*config.EnvState)
					}
					if p.cicdFile.State["release"] == nil {
						p.cicdFile.State["release"] = &config.EnvState{}
					}
					p.cicdFile.State["release"].SHA = sourceState.SHA
					p.cicdFile.State["release"].Version = sourceState.Version
					p.cicdFile.State["release"].CommittedAt = timestamp
					p.cicdFile.State["release"].CommittedBy = p.actor
				}

				if result.ReleaseAction == "" {
					result.ReleaseAction = "publish"
					result.ReleaseData = &ReleaseData{
						SHA:        sourceState.SHA,
						RCVersion:  sourceState.Version,
						SemVersion: p.stripPreRelease(sourceState.Version),
					}
				}
			}
		}
	}

	// Fallback: if the env walk produced nothing AND state[release] is ahead
	// of state[prodEnv], deploy release → prod. This is the second step of
	// the two-step "publish then deploy" flow. Runs only when no upstream
	// advance is pending. Order matters: if uat is ahead of release, we
	// publish first; if release is ahead of prod and there's no upstream
	// work, we deploy. (When "release" is in the env list literally, the
	// env walk handles release→prod naturally so this fallback is skipped.)
	// Gated on release management: a disabled manifest never deploys from the
	// release marker, whose state is stale publish bookkeeping.
	if len(promotions) == 0 && releaseIdx == -1 && releaseEnabled {
		releaseState := preState["release"]
		prodState := preState[prodEnv]
		if releaseState != nil && releaseState.SHA != "" {
			needsRelDeploy := prodState == nil || prodState.SHA != releaseState.SHA
			if needsRelDeploy {
				promo := EnvPromotion{
					Environment: prodEnv,
					SourceEnv:   "release",
					SHA:         releaseState.SHA,
					Version:     releaseState.Version,
					NeedsDeploy: true,
				}
				promotions = append(promotions, promo)
				if !p.dryRun {
					if p.cicdFile.State == nil {
						p.cicdFile.State = make(map[string]*config.EnvState)
					}
					if p.cicdFile.State[prodEnv] == nil {
						p.cicdFile.State[prodEnv] = &config.EnvState{}
					}
					p.cicdFile.State[prodEnv].SHA = releaseState.SHA
					p.cicdFile.State[prodEnv].Version = releaseState.Version
					p.cicdFile.State[prodEnv].CommittedAt = timestamp
					p.cicdFile.State[prodEnv].CommittedBy = p.actor
				}
			}
		}
	}

	result.SkippedEnvs = skippedEnvs
	result.Promotions = promotions

	if len(promotions) > 0 {
		result.FinalEnv = promotions[len(promotions)-1].Environment
	}

	// Check if anything happened
	if len(promotions) == 0 {
		result.Success = false
		result.Error = "all environments are up to date - nothing to promote"
		return result, nil
	}

	// Save state if not dry run
	if !p.dryRun {
		if err := p.saveConfig(); err != nil {
			return nil, fmt.Errorf("failed to save config: %w", err)
		}
	}

	return result, nil
}

// releaseManagementEnabled reports whether the working config still drives
// GitHub release management (release objects, RC-tag stripping, the virtual
// publish boundary). A nil manifest or nil config defaults to enabled, matching
// config.TrunkConfig.ReleaseEnabled's documented default. Both the promotion
// runtime and the finalizer share this gate so a component with
// release_build.disabled: true promotes over its real environment ladder
// without producing any release-management side effect.
func releaseManagementEnabled(cicdFile *config.CICDFile) bool {
	return cicdFile == nil || cicdFile.Config == nil || cicdFile.Config.ReleaseEnabled()
}

// validateDeployOnlyRuntimeShape refuses the manifest and request shapes the
// deploy-only promotion cannot represent, before any callback is dispatched
// or any state recorded. It is the runtime half of the generation-time
// refusals (validateDeployOnlyConfig): an old generated workflow running a
// new CLI fails here, before any deploy, instead of planning a hop the
// graph cannot execute soundly.
//
// Refused, with the operator decision each needs:
//   - external deploy lanes: the deploy-only graph binds every hop to a
//     local (deploy, environment) pair with its own pre-operation revision,
//     rollback identity and recorded state; the external config carries
//     none of that. External build callbacks are unaffected.
//   - force: a deploy-only plan sequences its hops behind explicit
//     barriers; force's continue-past-failure has no sound per-hop
//     representation, so the request is refused instead of skipping a
//     failed hop's barrier.
//   - rollout strategy on a deploy: fail-fast/max-parallel are matrix
//     semantics the static per-destination graph does not emit.
//   - ambiguous identifier mappings: two deploys or two environments that
//     fold to the same env var key would share result variables.
//   - operator-wired environment/sha inputs: they would override the per-hop
//     identity the graph binds.
//   - rollback-on-failure with no proven prior revision: a planned pair
//     with no pre-operation revision cannot be compensated; the operator
//     must explicitly dispatch with rollback_on_failure=false for a virgin
//     target rather than the graph silently skipping the rollback.
func validateDeployOnlyRuntimeShape(cfg *config.TrunkConfig, promoResult *PromotionResult) error {
	if cfg == nil {
		return fmt.Errorf("--require-deploy-only-v1 requires a resolved manifest config")
	}
	var errs []string
	external := 0
	for _, ext := range cfg.External {
		external += len(ext.Deploys)
	}
	if external > 0 {
		errs = append(errs, fmt.Sprintf("release_build.disabled promotion cannot represent external deploy lanes (a per-hop revision, rollback identity and recorded state do not exist for them); remove the external deploys block or re-enable release management (%d external deploy(s) configured)", external))
	}
	if promoResult != nil && promoResult.Force {
		errs = append(errs, "--force has no sound per-hop representation in a release_build.disabled promotion (the plan sequences its hops behind barriers that a failure blocks); re-dispatch without force")
	}
	deployKeys := make(map[string]string)
	for i := range cfg.Deploys {
		d := &cfg.Deploys[i]
		key := strings.ToUpper(strings.ReplaceAll(d.Name, "-", "_"))
		if prev, ok := deployKeys[key]; ok {
			errs = append(errs, fmt.Sprintf("deploy identifier %q is ambiguous: %q and %q fold to the same env var key; rename one", key, prev, d.Name))
		}
		deployKeys[key] = d.Name
		if r := d.Rollout; r != nil && (r.MaxParallel > 0 || (r.FailFast != nil && *r.FailFast)) {
			errs = append(errs, fmt.Sprintf("deploy-%s sets a rollout strategy (fail-fast/max-parallel) that the release_build.disabled graph cannot represent; remove the rollout block or re-enable release management", d.Name))
		}
		for _, reserved := range []string{"environment", "sha"} {
			if _, ok := d.Inputs[reserved]; ok {
				errs = append(errs, fmt.Sprintf("deploy-%s wires %q under inputs:, which would override the per-hop %s the release_build.disabled graph binds; remove the input or re-enable release management", d.Name, reserved, reserved))
			}
		}
	}
	envKeys := make(map[string]string)
	for _, name := range cfg.PromotionLadderNames() {
		key := strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
		if prev, ok := envKeys[key]; ok {
			errs = append(errs, fmt.Sprintf("environment identifier %q is ambiguous: %q and %q fold to the same env var key; rename one", key, prev, name))
		}
		envKeys[key] = name
	}
	// Full composed pair keys: the graph reads one
	// DEPLOY_RESULT_<DEPLOY>__<ENV> variable per (deploy, destination) pair,
	// and two pairs whose distinct halves join identically — deploy "api" in
	// "b--c" and deploy "api--b" in "c" — compose the same variable, so the
	// finalize could not tell their results apart. Refused before any
	// callback is dispatched or state recorded, mirroring the generation-time
	// catalogue check over the same destination set (the ladder after its
	// first entry).
	pairKeys := make(map[string]string)
	dests := cfg.PromotionLadderNames()
	if len(dests) > 1 {
		dests = dests[1:]
	} else {
		dests = nil
	}
	for i := range cfg.Deploys {
		d := &cfg.Deploys[i]
		deployKey := strings.ToUpper(strings.ReplaceAll(d.Name, "-", "_"))
		for _, env := range dests {
			envKey := strings.ToUpper(strings.ReplaceAll(env, "-", "_"))
			composed := deployKey + "__" + envKey
			owner := d.Name + " in " + env
			if prev, ok := pairKeys[composed]; ok {
				errs = append(errs, fmt.Sprintf("pair identifier %q is ambiguous: %q and %q compose the same result key; rename one so every (deploy, environment) pair has a distinct composed key", composed, prev, owner))
			}
			pairKeys[composed] = owner
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("release_build.disabled promotion refusers:\n  - %s", strings.Join(errs, "\n  - "))
	}
	return nil
}

// refuseRollbackRequiredVirginPair rejects a rollback-on-failure request over
// a planned pair whose pre-operation revision is unknown: the pair cannot be
// compensated, so the operator must explicitly dispatch with
// rollback_on_failure=false for a virgin target instead of the graph
// silently skipping the rollback. Called after the handshake has snapshotted
// the planned pairs.
func refuseRollbackRequiredVirginPair(pairs []DeployPairPlan, rollbackOnFailure bool) error {
	if !rollbackOnFailure {
		return nil
	}
	for _, pair := range pairs {
		if pair.RollbackSHA == "" {
			return fmt.Errorf("rollback-on-failure is requested but the planned pair %s in %q has no recorded pre-operation revision to restore; for a first deployment re-dispatch with rollback_on_failure=false, or seed the environment's state with its current revision", pair.Deploy, pair.Environment)
		}
	}
	return nil
}

// noEnvironmentPromotion handles promotion for library/CLI projects with no environments.
// Uses implicit environments: prerelease → release
// This publishes a draft prerelease as a final release.
func (p *Promoter) noEnvironmentPromotion() (*PromotionResult, error) {
	// Refuse before any mutation: the no-environment mode exists to publish a
	// final release (prerelease → release). With release management disabled
	// there is nothing this mode can do, so an explicit request must fail loudly
	// rather than mutate state.
	if !releaseManagementEnabled(p.cicdFile) {
		return &PromotionResult{
			Success: false,
			Mode:    ModeDefault,
			Error:   "release management is disabled (release_build.disabled: true); no-environment promotion only publishes releases",
		}, nil
	}

	timestamp := time.Now().UTC().Format(time.RFC3339)

	// Get prerelease state
	sourceState := p.cicdFile.State["prerelease"]
	if sourceState == nil || sourceState.SHA == "" {
		return &PromotionResult{
			Success: false,
			Mode:    ModeDefault,
			Error:   "no prerelease state found - nothing to promote",
		}, nil
	}

	// Publish-path assertion: a diverged prerelease holds a non-trunk SHA and
	// must never be published. Inert unless divergence fields are set.
	if sourceState.IsDiverged() {
		return &PromotionResult{
			Success: false,
			Mode:    ModeDefault,
			Error:   divergedSourceError("prerelease", sourceState).Error(),
		}, nil
	}

	// Check if already released (release state matches prerelease)
	releaseState := p.cicdFile.State["release"]
	if releaseState != nil && releaseState.SHA == sourceState.SHA {
		return &PromotionResult{
			Success: false,
			Mode:    ModeDefault,
			Error:   "already released - nothing to promote",
		}, nil
	}

	// Create promotion from prerelease to release
	promo := EnvPromotion{
		Environment: "release",
		SourceEnv:   "prerelease",
		SHA:         sourceState.SHA,
		Version:     p.stripPreRelease(sourceState.Version), // Use semver for release
		NeedsDeploy: false,                                  // No deployment for library/CLI projects
	}

	result := &PromotionResult{
		Success:       true,
		Mode:          ModeDefault,
		Force:         p.force,
		IsCascade:     false,
		Promotions:    []EnvPromotion{promo},
		FinalEnv:      "release",
		ReleaseAction: "publish",
		ReleaseData: &ReleaseData{
			SHA:        sourceState.SHA,
			RCVersion:  sourceState.Version,
			SemVersion: p.stripPreRelease(sourceState.Version),
		},
	}

	// Update state (if not dry run)
	if !p.dryRun {
		if p.cicdFile.State == nil {
			p.cicdFile.State = make(map[string]*config.EnvState)
		}
		if p.cicdFile.State["release"] == nil {
			p.cicdFile.State["release"] = &config.EnvState{}
		}
		p.cicdFile.State["release"].SHA = sourceState.SHA
		p.cicdFile.State["release"].Version = p.stripPreRelease(sourceState.Version)
		p.cicdFile.State["release"].CommittedAt = timestamp
		p.cicdFile.State["release"].CommittedBy = p.actor

		// Clear prerelease state after publishing
		delete(p.cicdFile.State, "prerelease")

		if err := p.saveConfig(); err != nil {
			return nil, fmt.Errorf("failed to save config: %w", err)
		}
	}

	return result, nil
}

// cascadePromotion implements atomic cascade promotion from source to target.
// It pushes the source state through all intermediate environments to the target.
// This is atomic - if any step would fail, the entire operation fails with no state changes.
func (p *Promoter) cascadePromotion(target string) (*PromotionResult, error) {
	// Parse target format: "source-to-target" (e.g., "dev-to-prod")
	parts := strings.Split(target, "-to-")
	if len(parts) != 2 {
		return &PromotionResult{
			Success:   false,
			Mode:      ModeCascade,
			Target:    target,
			IsCascade: true,
			Error:     fmt.Sprintf("invalid cascade target format: %s (expected 'source-to-target')", target),
		}, nil
	}

	sourceEnv := parts[0]
	targetEnv := parts[1]

	// Get source state
	sourceState := p.cicdFile.State[sourceEnv]
	if sourceState == nil || sourceState.SHA == "" {
		return &PromotionResult{
			Success:   false,
			Mode:      ModeCascade,
			Target:    target,
			IsCascade: true,
			Error:     fmt.Sprintf("source environment '%s' has no deployments", sourceEnv),
		}, nil
	}

	// Guard: never cascade FROM a diverged env. Inert unless divergence fields
	// are set on the source state.
	if sourceState.IsDiverged() {
		return &PromotionResult{
			Success:   false,
			Mode:      ModeCascade,
			Target:    target,
			IsCascade: true,
			Error:     divergedSourceError(sourceEnv, sourceState).Error(),
		}, nil
	}

	envs := p.cicdFile.Config.EnvironmentNames()
	if !releaseManagementEnabled(p.cicdFile) {
		envs = p.cicdFile.Config.PromotionLadderNames()
	}
	sourceIdx := indexOf(envs, sourceEnv)
	targetIdx := indexOf(envs, targetEnv)

	// Refuse release-marker endpoints before any mutation: with release
	// management disabled the "release" marker is never maintained, so an
	// explicit request to promote from or to it has no honest meaning. The
	// default mode ignores the marker as a deployment instead; an explicit
	// endpoint request is a direct ask, so it is refused loudly.
	if !releaseManagementEnabled(p.cicdFile) && (sourceEnv == "release" || targetEnv == "release") {
		endpoint := sourceEnv
		if targetEnv == "release" {
			endpoint = targetEnv
		}
		return &PromotionResult{
			Success:   false,
			Mode:      ModeCascade,
			Target:    target,
			IsCascade: true,
			Error:     fmt.Sprintf("release management is disabled (release_build.disabled: true); %q is the release-management marker and cannot be a promotion endpoint", endpoint),
		}, nil
	}

	// Validate path
	if sourceIdx == -1 {
		return &PromotionResult{
			Success:   false,
			Mode:      ModeCascade,
			Target:    target,
			IsCascade: true,
			Error:     fmt.Sprintf("source environment '%s' not found in config", sourceEnv),
		}, nil
	}

	if targetIdx == -1 {
		return &PromotionResult{
			Success:   false,
			Mode:      ModeCascade,
			Target:    target,
			IsCascade: true,
			Error:     fmt.Sprintf("target environment '%s' not found in config", targetEnv),
		}, nil
	}

	if sourceIdx >= targetIdx {
		return &PromotionResult{
			Success:   false,
			Mode:      ModeCascade,
			Target:    target,
			IsCascade: true,
			Error:     fmt.Sprintf("invalid promotion path: source '%s' must be before target '%s'", sourceEnv, targetEnv),
		}, nil
	}

	// Find prerelease/publish positions. The implicit chain is
	// [envs..., "release", prodEnv]. Cascade walks this chain atomically;
	// when it crosses into the prod env, a "release" promotion is inserted
	// before the prod promotion (release marker advance + then deploy).
	// Role-aware, positional by default: role: on an environments entry moves the
	// prerelease/release markers, matching the default (single-step) path so both
	// modes agree on where prerelease and release land for the same manifest.
	releaseIdx := indexOf(envs, "release")
	var prereleaseEnv, publishEnv string
	if releaseIdx > 0 {
		prereleaseEnv = envs[releaseIdx-1]
		publishEnv = "release"
	} else if len(envs) >= 2 {
		prereleaseEnv = p.cicdFile.Config.PrereleaseEnvironment()
		publishEnv = p.cicdFile.Config.ReleaseEnvironment()
	}
	prodEnv := p.cicdFile.Config.ReleaseEnvironment()
	semVersion := p.stripPreRelease(sourceState.Version)
	// Release-management gate for the walk below: a disabled manifest has no
	// publish boundary, no release-marker promotion, and no RC-suffix strip.
	releaseEnabled := releaseManagementEnabled(p.cicdFile)

	// Build promotions for envs[sourceIdx+1..targetIdx]. Materialize "release"
	// as its own promotion either when it's in the env list or when crossing
	// into prodEnv from prereleaseEnv (publish boundary). The release
	// promotion advances state[release] only; no deploy.
	var promotions []EnvPromotion
	for i := sourceIdx + 1; i <= targetIdx; i++ {
		env := envs[i]

		if env == "release" {
			// The release marker is release-management bookkeeping. Under
			// disabled release management it is never maintained and never
			// deployed into, so the walk skips it and promotes across it
			// (dev → prod over [dev, release, prod] is one atomic hop).
			if releaseEnabled {
				promotions = append(promotions, EnvPromotion{
					Environment: "release",
					SourceEnv:   sourceEnv,
					SHA:         sourceState.SHA,
					Version:     semVersion,
					NeedsDeploy: false,
				})
			}
			continue
		}

		// Crossing into prodEnv when "release" isn't already in the env list:
		// insert the publish step (release marker) before prod. Gated on
		// release management: without it the publish boundary does not exist.
		if releaseEnabled && env == prodEnv && releaseIdx == -1 && envs[i-1] == prereleaseEnv {
			promotions = append(promotions, EnvPromotion{
				Environment: "release",
				SourceEnv:   sourceEnv,
				SHA:         sourceState.SHA,
				Version:     semVersion,
				NeedsDeploy: false,
			})
		}

		// Version: stripped on the publish env (where the final semver lands),
		// otherwise the source's RC version is carried forward. With release
		// management disabled there is no publish env, so the source version —
		// RC suffix included — carries through every hop unchanged.
		v := sourceState.Version
		if releaseEnabled && (env == publishEnv || env == prodEnv) {
			v = semVersion
		}
		promotions = append(promotions, EnvPromotion{
			Environment: env,
			SourceEnv:   sourceEnv,
			SHA:         sourceState.SHA,
			Version:     v,
			NeedsDeploy: true,
		})
	}

	if len(promotions) == 0 {
		return &PromotionResult{
			Success:   false,
			Mode:      ModeCascade,
			Target:    target,
			IsCascade: true,
			Error:     "no environments to promote",
		}, nil
	}

	// Determine release action based on final target
	result := &PromotionResult{
		Success:    true,
		Mode:       ModeCascade,
		Target:     target,
		IsCascade:  true,
		Promotions: promotions,
		FinalEnv:   promotions[len(promotions)-1].Environment,
	}

	// Set release action based on what environments are being promoted.
	// Gated on release management: a disabled promotion produces no release
	// action or release data at all.
	finalEnv := promotions[len(promotions)-1].Environment
	if releaseEnabled {
		if finalEnv == publishEnv || finalEnv == prodEnv || (parts[1] == "release" && releaseIdx > 0) {
			result.ReleaseAction = "publish"
			result.ReleaseData = &ReleaseData{
				SHA:        sourceState.SHA,
				RCVersion:  sourceState.Version,
				SemVersion: semVersion,
			}
		} else if finalEnv == prereleaseEnv {
			result.ReleaseAction = "prerelease"
			result.ReleaseData = &ReleaseData{
				SHA:        sourceState.SHA,
				RCVersion:  sourceState.Version,
				SemVersion: semVersion,
			}
		}
	}

	// Apply state changes atomically (all or nothing)
	if !p.dryRun {
		timestamp := time.Now().UTC().Format(time.RFC3339)
		if p.cicdFile.State == nil {
			p.cicdFile.State = make(map[string]*config.EnvState)
		}

		for _, promo := range promotions {
			if p.cicdFile.State[promo.Environment] == nil {
				p.cicdFile.State[promo.Environment] = &config.EnvState{}
			}
			p.cicdFile.State[promo.Environment].SHA = promo.SHA
			p.cicdFile.State[promo.Environment].Version = promo.Version
			p.cicdFile.State[promo.Environment].CommittedAt = timestamp
			p.cicdFile.State[promo.Environment].CommittedBy = p.actor
		}

		if err := p.saveConfig(); err != nil {
			return nil, fmt.Errorf("failed to save config: %w", err)
		}
	}

	return result, nil
}

// saveConfig writes the in-memory manifest back to disk. It rewrites only the
// mutable state subtree of the on-disk manifest, so any configuration this binary
// does not model is preserved rather than dropped on the round-trip. saveConfig
// only ever mutates State (including the prerelease delete), so handing the parsed
// LatestRelease through unchanged keeps it intact. This path is dry-run in
// production promote (preflight) but is reached non-dry-run by cascade simulate.
func (p *Promoter) saveConfig() error {
	// Get the manifest key from config (defaults to "ci")
	key := config.DefaultManifestKey
	if p.cicdFile.Config != nil && p.cicdFile.Config.ManifestKey != "" {
		key = p.cicdFile.Config.ManifestKey
	}

	current, err := os.ReadFile(p.configPath)
	if err != nil {
		return fmt.Errorf("failed to read config: %w", err)
	}
	data, err := p.serializeState(current, key)
	if err != nil {
		return fmt.Errorf("failed to marshal config: %w", err)
	}
	return os.WriteFile(p.configPath, data, 0644)
}

// serializeState rewrites current with the in-memory state. In the
// single-component form it reconciles the whole flat state node via
// WriteManifestState, byte-identical to the historical behavior. In the
// component-scoped form it node-patches only state.components.<component>.<env>
// (and latest_release.components.<component>) via WriteScopedState, preserving
// every sibling component verbatim.
func (p *Promoter) serializeState(current []byte, key string) ([]byte, error) {
	if p.component == "" {
		return config.WriteManifestState(current, key, p.cicdFile.State, p.cicdFile.LatestRelease)
	}
	writes := make([]config.StateWrite, 0, len(p.cicdFile.State))
	for env, st := range p.cicdFile.State {
		writes = append(writes, config.StateWrite{Component: p.component, Env: env, State: st})
	}
	// No latest_release directive: promotion never mutates the release record,
	// and the component form node-patches only addressed leaves, so omitting the
	// directive preserves the component's recorded marker and every sibling
	// verbatim. Re-emitting the parsed record here previously rewrote (or, for a
	// component that had never released, synthesized) the component's marker
	// from the shared top-level record on every save.
	return config.WriteScopedState(current, key, writes...)
}

// ToJSON returns the result as JSON
func (r *PromotionResult) ToJSON() string {
	data, _ := json.MarshalIndent(r, "", "  ")
	return string(data)
}

// Helper functions

// resolveTagGrammar folds a manifest into its tag grammar, falling back to the
// historical default when the manifest or its config is absent so callers never
// dereference a nil config.
func resolveTagGrammar(f *config.CICDFile) taggrammar.Spec {
	if f == nil || f.Config == nil {
		return taggrammar.Default()
	}
	return f.Config.ResolveTagGrammar()
}

// stripPreRelease reduces a version to its base under this promoter's configured
// tag grammar, so a custom pre-release token (for example "beta") is stripped
// just as the historical "rc" is, instead of publishing the pre-release shape.
func (p *Promoter) stripPreRelease(version string) string {
	return resolveTagGrammar(p.cicdFile).StripPreRelease(version)
}

func indexOf(slice []string, item string) int {
	for i, s := range slice {
		if s == item {
			return i
		}
	}
	return -1
}

func truncateSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
