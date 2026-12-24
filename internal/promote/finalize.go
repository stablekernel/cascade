package promote

import (
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/stablekernel/cascade/internal/config"
	"github.com/stablekernel/cascade/internal/globals"
	"github.com/stablekernel/cascade/internal/hotfix"
	"github.com/stablekernel/cascade/internal/statewrite"
	"github.com/stablekernel/cascade/internal/taggrammar"
)

// getEnv returns the value of an environment variable or a default value.
func getEnv(key, defaultVal string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return defaultVal
}

// Finalizer handles post-deployment state updates after a promotion completes.
// It updates the manifest state based on:
// - Deploy job results (from GitHub Actions)
// - Promotion result (from preflight output)
// - Release publishing status
type Finalizer struct {
	configPath      string
	targetEnv       string
	cicdFile        *config.CICDFile
	deployResults   map[string]string // deploy name -> conclusion ("success", "failure", "skipped")
	promotionResult *PromotionResult
	actor           string
	overrideSHA     string // non-empty when an auto-committing callback advanced HEAD

	// Deploy-only handshake (release_build.disabled finalizations).
	// pairResults and rollbackResults record per-(environment, deploy)
	// conclusions: the disabled generated finalize passes one pair of env
	// vars per planned hop instead of the single DEPLOY_RESULT_<NAME>
	// aggregate, whose success the multi-hop plan cannot honestly broadcast
	// to every row. requireDeployOnlyV1 acknowledges the handshake (the
	// generated disabled finalize always sets it); expectedPlanDigest and
	// expectedCLIsha carry the preflight step's plan digest and binary
	// identity, both re-verified here before any mutation.
	pairResults         map[string]map[string]string // env -> deploy -> conclusion
	rollbackResults     map[string]map[string]string // env -> deploy -> conclusion
	requireDeployOnlyV1 bool
	expectedPlanDigest  string
	expectedCLIsha      string

	// stateWritten records that Run reached its manifest write: the local
	// manifest on disk carries this finalization's proven deltas even when
	// Run then returned an outcome error (a partial promotion, a failed
	// compensation). persistAndCleanup reads it to push those proven deltas
	// before surfacing the outcome error, and to keep hands off entirely
	// when Run refused before any write (invalid input).

	// component, when non-empty, names the declared component this finalization is
	// scoped to. It is set only via WithComponent by a per-component generated
	// promote workflow; an empty value selects the single-component path,
	// byte-identical to today. When set, promoted state is serialized under
	// state.components.<component>.<env> (and latest_release.components.<component>)
	// through config.WriteScopedState, whose node-patch preserves every sibling
	// component verbatim under the concurrent-finalize retry loop.
	component string
	// contentsClient overrides the GitHub Contents client used by writeStateViaAPI.
	// It is nil in production (the default gh-CLI client is constructed on demand)
	// and set only by tests via withContentsClient to drive the optimistic-lock
	// retry against a fake that simulates a concurrent finalizer's 409.
	contentsClient statewrite.ContentsClient

	// cleaner performs the divergence-end side effects (delete env branch, hotfix
	// tags, drafts) when a promotion rejoins a diverged env to trunk. The default
	// is a no-op so non-diverged promotions are unaffected.
	cleaner LifecycleCleaner
	// pendingRejoins collects the diverged environments that rejoined trunk during
	// the in-memory state update, to be cleaned up after the manifest is written.
	pendingRejoins []rejoinEvent

	// now supplies the wall clock used to stamp the audit timestamps written to
	// state. It defaults to time.Now; tests and deterministic golden output can
	// override it through WithClock so the emitted timestamps are exact.
	now func() time.Time

	// stateWritten is set by Run once WriteConfig succeeds, so a caller can
	// tell a refusal that made no write (invalid evidence) from an outcome
	// failure whose proven deltas were written and still need pushing.
	stateWritten bool

	// validatedState is the pre-promotion destination state snapshot captured
	// at the top of updateState, before any in-memory mutation. The state-write
	// merge (stateMutation) checks every fetched trunk snapshot — the first
	// fetch and every 409/transient retry — against it, overlays only the
	// destinations this finalization actually changed, and refuses any
	// destination that moved on the remote since validation instead of
	// overwriting it. See priorStateSnapshot in finalize_prior_state.go.
	validatedState *priorStateSnapshot
}

// NewFinalizer creates a new Finalizer instance.
// It loads the manifest from configPath and prepares for state updates.
// The manifest must have the ci: key at the top level.
//
// Optional, additive behavior (such as the divergence-end lifecycle cleanup) is
// supplied through functional options so the required inputs stay positional.
func NewFinalizer(configPath, targetEnv string, opts ...FinalizeOption) (*Finalizer, error) {
	return NewFinalizerWithKey(configPath, targetEnv, config.DefaultManifestKey, opts...)
}

// NewFinalizerWithKey creates a Finalizer with a custom manifest key.
func NewFinalizerWithKey(configPath, targetEnv, manifestKey string, opts ...FinalizeOption) (*Finalizer, error) {
	cicdFile, err := config.ParseManifestFile(configPath, manifestKey)
	if err != nil {
		return nil, fmt.Errorf("failed to parse manifest: %w", err)
	}

	actor := getEnv("GITHUB_ACTOR", "github-actions[bot]")

	f := &Finalizer{
		configPath:    configPath,
		targetEnv:     targetEnv,
		cicdFile:      cicdFile,
		deployResults: make(map[string]string),
		actor:         actor,
		cleaner:       noopLifecycleCleaner{},
		now:           time.Now,
	}
	for _, opt := range opts {
		opt(f)
	}

	// A component-scoped finalize must operate on the component's resolved
	// config, exactly like the preflight and promotion paths: the generated
	// workflow sets DEPLOY_RESULT_<NAME> from the resolved deploy names, so a
	// finalizer keeping the root config would look up the wrong keys, find no
	// results, and advance env state with no deploy gate at all. A no-op for
	// the single-component (empty component) path.
	if err := applyResolvedComponentConfig(f.cicdFile, f.component); err != nil {
		return nil, err
	}

	// A component-scoped finalize reads the component's recorded env state from
	// state.components.<component>.<env>, which the flat parse above cannot see.
	// Overlay those rows into the working flat state map so updateState mutates
	// the recorded leaf: the deploy-history ring is pushed rather than lost, the
	// deploy rows this promotion did not touch survive, and a recorded divergence
	// is seen so the rejoin lifecycle schedules its cleanup. The write path stays
	// component-scoped, so an overlaid row never leaks back as flat state. A
	// no-op for the single-component (empty component) path. The loaded variant
	// also returns the rows it loaded, from the same single disk read, so the
	// baseline below is captured from the load itself.
	loadedCompState, err := overlayComponentStateLoaded(f.cicdFile, configPath, manifestKey, f.component)
	if err != nil {
		return nil, err
	}

	// Snapshot the validated pre-promotion state now: the state-write merge
	// later proves each fetched trunk snapshot against the state this
	// construction loaded, before anything can mutate it.
	f.captureValidatedState(loadedCompState)
	return f, nil
}

// SetDeployResult records the result of a deploy job.
// Valid results: "success", "failure", "skipped", "cancelled"
func (f *Finalizer) SetDeployResult(name, result string) {
	f.deployResults[name] = result
}

// EnableDeployOnlyV1 acknowledges the deploy-only handshake on a finalization
// whose promotion plan was annotated by a disabled-mode preflight that
// accepted --require-deploy-only-v1. planDigest is the preflight step's
// plan_digest output; cliSHA is its cli_sha256 output. Both are re-verified
// against the promotion result and the running binary before any mutation.
// A finalization whose plan carries per-hop annotations but no acknowledgment
// refuses, so a legacy finalize can never half-apply a v1 plan.
func (f *Finalizer) EnableDeployOnlyV1(planDigest, cliSHA string) {
	f.requireDeployOnlyV1 = true
	f.expectedPlanDigest = planDigest
	f.expectedCLIsha = cliSHA
}

// requireDeployOnlyHandshake is the upgrade-matrix gate for a disabled
// manifest: a finalization whose RESOLVED config disables release management
// must acknowledge the deploy-only handshake. An unacknowledged caller is an
// old generated workflow (or a manual dispatch that skipped the flag); the
// refusal lands before any state work, so an unbound legacy plan can never
// record state the per-hop graph never carried. Generated workflows always
// acknowledge; a manual finalize on a disabled manifest passes the flag too.
// Enabled configs are unaffected and never refuse here.
func (f *Finalizer) requireDeployOnlyHandshake(acknowledged bool) error {
	if acknowledged || releaseManagementEnabled(f.cicdFile) {
		return nil
	}
	return fmt.Errorf("release_build.disabled finalization requires --require-deploy-only-v1: the handshake binds the finalize to the preflight's exact plan and verified binary before any state write; re-run from a regenerated workflow set, or acknowledge the handshake explicitly on a manual dispatch")
}

// SetPairResult records one (environment, deploy) pair's conclusion for a
// deploy-only finalization: "success", "failure", "skipped" or "cancelled".
// The disabled generated finalize passes one pair per planned hop.
func (f *Finalizer) SetPairResult(env, deploy, result string) {
	if f.pairResults == nil {
		f.pairResults = make(map[string]map[string]string)
	}
	if f.pairResults[env] == nil {
		f.pairResults[env] = make(map[string]string)
	}
	f.pairResults[env][deploy] = result
}

// SetRollbackResult records one (environment, deploy) pair's compensation
// conclusion: whether the rollback callback for this pair ran and what it
// concluded. "skipped" means the rollback job did not fire (the pair did not
// succeed, or rollback_on_failure is off).
func (f *Finalizer) SetRollbackResult(env, deploy, result string) {
	if f.rollbackResults == nil {
		f.rollbackResults = make(map[string]map[string]string)
	}
	if f.rollbackResults[env] == nil {
		f.rollbackResults[env] = make(map[string]string)
	}
	f.rollbackResults[env][deploy] = result
}

// isDeployOnlyPlan reports whether the promotion result carries the explicit
// deploy-only wire protocol. Protocol membership is never inferred from
// whether per-hop deploy lists happen to be present: an annotated result
// without the protocol marker is a legacy scalar plan, and a protocol result
// without the annotation envelope is malformed. It is the switch between the
// legacy single-target state model and the per-(env, deploy) parity model.
func (f *Finalizer) isDeployOnlyPlan() bool {
	return f.promotionResult != nil && f.promotionResult.Protocol == DeployOnlyProtocolV1
}

// inScopeDeployFailed reports whether any deploy this finalize is responsible
// for terminally failed or was cancelled, returning the first such deploy's name
// (sorted for a deterministic message) and true. The env-pointer advance is
// gated on it: a promotion must not record state.<env>.sha/version at the new
// commit when a deploy that was meant to land there did not succeed.
//
// A deploy the promotion did not run reports "skipped" (its generated job gate
// evaluated false) and never holds the pointer; only a terminal "failure" or
// "cancelled" (the reusable deploy workflow's conclusion after its own retries)
// does. The deployResults map is already scoped to this finalize's deploys: the
// finalize command reads DEPLOY_RESULT_<NAME> for the resolved deploy names, and
// a component-scoped finalize resolves only its own component's deploys, so the
// same enumeration that drives the failure results is the in-scope set here.
func (f *Finalizer) inScopeDeployFailed() (string, bool) {
	failed := ""
	for name, result := range f.deployResults {
		if result != "failure" && result != "cancelled" {
			continue
		}
		if failed == "" || name < failed {
			failed = name
		}
	}
	return failed, failed != ""
}

// SetPromotionResult sets the promotion result from preflight output.
// This contains information about which environments to update and release actions.
func (f *Finalizer) SetPromotionResult(pr *PromotionResult) {
	f.promotionResult = pr
}

// SetActor sets the actor performing the finalization (for audit trail).
func (f *Finalizer) SetActor(actor string) {
	f.actor = actor
}

// SetHeadSHA overrides the SHA written to state.<env>.sha during finalization.
// Call this when one or more callbacks declared auto_commits: true, meaning they
// pushed additional commits after the workflow started. Passing the post-callback
// HEAD ensures the recorded state matches what was actually built/deployed rather
// than the triggering commit.
//
// When sha is empty (the default) the SHA from the promotion result is used
// unchanged, preserving existing behavior for runs without auto-committing callbacks.
func (f *Finalizer) SetHeadSHA(sha string) {
	f.overrideSHA = sha
}

// Run executes the finalization logic:
// 1. Updates environment state for all promoted environments
// 2. Updates per-deploy state for successful deploys only
// 3. Updates latest_release state if publishing a release
// 4. Writes the updated manifest back to disk
//
// Note: This updates the in-memory state and writes to disk.
// Call this only when you want to persist changes.
//
// Run deliberately does NOT perform the divergence-end lifecycle cleanup: the
// remote artifacts a rejoin removes (integration branch, hotfix tags, drafts)
// must outlive the state write that authorizes their removal, and when the
// caller commits state back to trunk that durable write happens after Run.
// Callers invoke runLifecycleCleanup once the state is durably recorded.
func (f *Finalizer) Run() error {
	// Protocol direction check first: an acknowledged finalization refuses a
	// legacy scalar plan and an enabled/disabled disagreement outright, and
	// an unacknowledged finalization refuses a protocol-carrying one. This
	// runs even when the plan carries no pairs, so an empty plan is validated
	// data rather than a missing annotation, and a legacy caller is rejected
	// before any state work regardless of list shape.
	if err := f.validateDeployOnlyProtocol(); err != nil {
		return err
	}
	// Deploy-only handshake verification. A plan annotated by a disabled-mode
	// preflight (--require-deploy-only-v1) must arrive with the matching
	// acknowledgment: the plan digest and binary identity are re-checked
	// against the promotion result and the running executable BEFORE any
	// state mutation, so a finalize bound to a different plan or a different
	// installed artifact refuses outright.
	if f.isDeployOnlyPlan() {
		if err := f.verifyDeployOnlyV1(); err != nil {
			return err
		}
		// Pair parity: every planned (env, deploy) pair must report exactly
		// one recognized conclusion before anything is recorded.
		if err := f.validateDeployOnlyPairs(); err != nil {
			return err
		}
		// Snapshot freshness: the live manifest must still match the plan's
		// pre-operation snapshots before anything is recorded, so a stale plan
		// cannot overwrite revisions the environments moved to after planning.
		if err := f.verifyDeployOnlySnapshots(); err != nil {
			return err
		}
	}
	// Reject a stale release payload before any mutation: a promotion result
	// carrying release bookkeeping (a release action, release data, or a
	// release/prerelease marker promotion) must never be applied by a finalizer
	// whose resolved config has release management disabled. The payload is
	// either from an enabled-era run or a forged/crossed wire, and applying it
	// would write release records the disabled config no longer maintains.
	// Living in Run (not the CLI command) keeps non-command callers — tests,
	// simulate, future callers of SetPromotionResult + Run — equally covered.
	if err := f.validatePromotionResult(); err != nil {
		return err
	}
	if err := f.updateState(); err != nil {
		return err
	}
	if err := f.WriteConfig(); err != nil {
		return err
	}
	// The proven deltas are on disk from here on: any outcome error below is
	// reported over a written manifest, and persistAndCleanup relies on that
	// distinction (StateWritten) to push the proven deltas before surfacing
	// the outcome error, or to keep hands off when Run refused earlier.
	f.stateWritten = true
	// A failed compensation is explicit: the state write above recorded every
	// proven success, and the failed compensation leaves that env's pointer
	// held, but the run must fail loudly so the operator knows the environment
	// is not on the planned revision and a rollback callback needs attention.
	// A deploy-only plan whose deploy callbacks terminally failed is a failed
	// promotion even though the proven successes above were durably recorded:
	// the caller must see a nonzero outcome, never a success summary over a
	// partial or held state. Failed compensations surface after it, so a
	// broken rollback callback is still explicit.
	if f.isDeployOnlyPlan() {
		if err := f.firstFailedPair(); err != nil {
			return err
		}
	}
	return f.firstFailedCompensation()
}

// StateWritten reports whether the finalizer's most recent Run reached its
// manifest write: the on-disk manifest carries the proven deltas even when
// Run returned an outcome error. persistAndCleanup uses it to push proven
// partial state before returning the outcome error, and to make no git call
// at all when Run refused before any write (invalid evidence makes no
// writes).
func (f *Finalizer) StateWritten() bool {
	return f.stateWritten
}

// validatePromotionResult refuses a promotion result whose release payload
// cannot be honored under this finalizer's resolved config.
func (f *Finalizer) validatePromotionResult() error {
	if f.promotionResult == nil || releaseManagementEnabled(f.cicdFile) {
		return nil
	}
	if f.promotionResult.ReleaseAction != "" || f.promotionResult.ReleaseData != nil {
		return fmt.Errorf("stale release payload: promotion result carries release_action %q but release management is disabled (release_build.disabled: true); re-run preflight to produce a current promotion result", f.promotionResult.ReleaseAction)
	}
	for _, promo := range f.promotionResult.Promotions {
		// Both endpoints are refused: a promotion INTO the marker writes
		// release bookkeeping, and a promotion FROM the marker deploys stale
		// publish state the disabled manifest never maintains.
		if promo.Environment == "release" || promo.Environment == "prerelease" {
			return fmt.Errorf("stale release payload: promotion targets the %q release marker but release management is disabled (release_build.disabled: true)", promo.Environment)
		}
		if promo.SourceEnv == "release" || promo.SourceEnv == "prerelease" {
			return fmt.Errorf("stale release payload: promotion sources the %q release marker but release management is disabled (release_build.disabled: true); its state is publish bookkeeping, not a deployable version", promo.SourceEnv)
		}
	}
	return nil
}

// validateDeployOnlyProtocol checks the promotion result's wire protocol
// against this finalization BEFORE any mutation, in both directions:
//
//   - An acknowledged finalization (the generated disabled finalize) requires
//     the deploy-only protocol. A legacy scalar result — an old preflight, a
//     forged payload, or a hand-built single-target plan — carries no
//     protocol, cannot prove its per-hop plan, and is refused outright
//     instead of half-applied. Enabled legacy JSON is retained untouched.
//   - A protocol-carrying result is refused when the resolved config still
//     enables release management, and when it names an unknown protocol.
//   - An auto-committing callback's HEAD override is refused for deploy-only
//     plans: the plan's per-hop revisions are bound by digest, and silently
//     substituting a different HEAD would record state the plan never
//     carried.
func (f *Finalizer) validateDeployOnlyProtocol() error {
	if f.promotionResult == nil {
		return nil
	}
	switch f.promotionResult.Protocol {
	case "":
		if f.requireDeployOnlyV1 {
			return fmt.Errorf("stale plan: this finalization acknowledged --require-deploy-only-v1 but the promotion result carries no deploy-only protocol; it is a legacy single-target plan (old preflight or hand-built) and cannot be applied as a per-hop deploy plan; re-run preflight from a regenerated workflow set")
		}
		return nil
	case DeployOnlyProtocolV1:
		if releaseManagementEnabled(f.cicdFile) {
			return fmt.Errorf("protocol mismatch: the promotion result carries the %s protocol but this manifest enables release management; re-run preflight from the same manifest the finalize reads", DeployOnlyProtocolV1)
		}
		if f.promotionResult.Pairs == nil {
			return fmt.Errorf("malformed plan: the promotion result carries the %s protocol without the explicit pair envelope; a filtered plan carries an empty array, never an absent one", DeployOnlyProtocolV1)
		}
		if f.overrideSHA != "" {
			return fmt.Errorf("unsupported override: a deploy-only plan binds every hop's revision by digest; AUTO_COMMITS_HEAD_SHA cannot substitute a different HEAD")
		}
		return nil
	default:
		return fmt.Errorf("unknown deploy protocol %q; this finalization supports %s", f.promotionResult.Protocol, DeployOnlyProtocolV1)
	}
}

// ValidateDeployOnly runs every deploy-only validation without mutating
// anything: the protocol direction check, the handshake bindings, pair parity
// and snapshot freshness. The finalize command calls it on a dry run so a
// dry run validates the plan it previews instead of bypassing the handshake;
// Run performs the same checks before its own mutations.
func (f *Finalizer) ValidateDeployOnly() error {
	if err := f.validateDeployOnlyProtocol(); err != nil {
		return err
	}
	if !f.isDeployOnlyPlan() {
		return nil
	}
	if err := f.verifyDeployOnlyV1(); err != nil {
		return err
	}
	if err := f.validateDeployOnlyPairs(); err != nil {
		return err
	}
	return f.verifyDeployOnlySnapshots()
}

// verifyDeployOnlyV1 re-checks the deploy-only handshake bindings before any
// mutation: the finalizer must have been acknowledged (EnableDeployOnlyV1)
// with a nonempty binary identity, the promotion result's plan digest must
// match a digest reconstructed from the result AND this finalizer's own
// resolved config (so a manifest that changed between preflight and finalize
// fails before any state write), the running binary must match the
// acknowledged binary identity, and the config must still disable release
// management.
func (f *Finalizer) verifyDeployOnlyV1() error {
	if !f.requireDeployOnlyV1 {
		return fmt.Errorf("stale plan: the promotion result carries deploy-only per-hop annotations but this finalization was not acknowledged with --require-deploy-only-v1; re-run preflight and finalize from generated workflows generated together")
	}
	if releaseManagementEnabled(f.cicdFile) {
		return fmt.Errorf("--require-deploy-only-v1 requires release_build.disabled: true on the resolved config; this manifest still enables release management")
	}
	if f.expectedPlanDigest == "" {
		return fmt.Errorf("--require-deploy-only-v1 requires --plan-digest (the preflight step's plan_digest output); an acknowledged finalization has no digest to bind it to the plan")
	}
	if f.expectedCLIsha == "" {
		return fmt.Errorf("--require-deploy-only-v1 requires --expected-cli-sha256 (the preflight step's cli_sha256 output); an acknowledged finalization must name the verified binary it runs")
	}
	computed, err := planDigest(f.promotionResult, f.cicdFile.Config)
	if err != nil {
		return err
	}
	if computed != f.expectedPlanDigest {
		return fmt.Errorf("plan digest mismatch: the finalize was acknowledged with plan digest %s but the promotion result it received hashes to %s; the finalize is not bound to the preflight that planned this promotion", f.expectedPlanDigest, computed)
	}
	sum, hashErr := executableSHA256()
	if hashErr != nil {
		return fmt.Errorf("--require-deploy-only-v1: %w", hashErr)
	}
	if sum != f.expectedCLIsha {
		return fmt.Errorf("binary identity mismatch: the finalize was acknowledged with cli_sha256 %s but the running cascade binary hashes to %s; re-run with the preflight-verified artifact", f.expectedCLIsha, sum)
	}
	return nil
}

// firstFailedCompensation reports the first (environment, deploy) pair whose
// compensation callback ran and failed, so a failed rollback is explicit
// rather than silently recorded as a successful promotion. The state write
// has already happened by the time this runs: proven successes are durable,
// and every compensated or failed pointer was held.
func (f *Finalizer) firstFailedCompensation() error {
	for _, env := range sortedPairEnvs(f.rollbackResults) {
		for _, deploy := range sortedPairDeploys(f.rollbackResults[env]) {
			if f.rollbackResults[env][deploy] == "failure" || f.rollbackResults[env][deploy] == "cancelled" {
				return fmt.Errorf("rollback of %s in %q reported %s; the environment was NOT restored to its prior revision and the promotion did not fully succeed", deploy, env, f.rollbackResults[env][deploy])
			}
		}
	}
	return nil
}

// verifyHopDestinationSnapshot checks one hop's destination environment
// against the plan's pre-operation snapshot: the env pointer and version
// label, plus each planned pair's deploy row. Used mid-run, hop by hop, so a
// plan whose hops crosswire destinations fails before writing; the pristine
// full-plan check in Run covers the state as the finalize read it.
func (f *Finalizer) verifyHopDestinationSnapshot(promo *EnvPromotion) error {
	env := promo.Environment
	state := f.cicdFile.State[env]
	switch {
	case state == nil:
		if promo.RollbackSHA != "" {
			return fmt.Errorf("stale plan: the plan binds rollback revision %s to %q but the environment no longer records state; re-run preflight so the plan cannot overwrite a revision the environment moved to", promo.RollbackSHA, env)
		}
	case state.SHA != promo.RollbackSHA:
		return fmt.Errorf("stale plan: %q was at %s when the plan was computed but now records %s; re-run preflight so the plan cannot overwrite a revision the environment moved to", env, promo.RollbackSHA, state.SHA)
	case promo.RollbackVersion != "" && state.Version != promo.RollbackVersion:
		return fmt.Errorf("stale plan: %q's version was %q when the plan was computed but now records %q at the same SHA; re-run preflight", env, promo.RollbackVersion, state.Version)
	}
	for _, pair := range f.pairsForEnv(env) {
		var row *config.DeployState
		if state != nil {
			row = state.Deploys[pair.Deploy]
		}
		switch {
		case row == nil:
			// The plan fell back to the env pointer for an unrecorded
			// deploy; that fallback must still hold.
			if pair.RollbackSHA != promo.RollbackSHA {
				return fmt.Errorf("stale plan: deploy %s in %q was unrecorded when the plan was computed but its bound rollback revision %s no longer matches the environment pointer; re-run preflight", pair.Deploy, env, pair.RollbackSHA)
			}
		case row.SHA != pair.RollbackSHA:
			return fmt.Errorf("stale plan: deploy %s in %q was at %s when the plan was computed but now records %s; re-run preflight", pair.Deploy, env, pair.RollbackSHA, row.SHA)
		case pair.PriorVersion != "" && row.Version != pair.PriorVersion:
			return fmt.Errorf("stale plan: deploy %s in %q's version was %q when the plan was computed but now records %q at the same SHA; re-run preflight", pair.Deploy, env, pair.PriorVersion, row.Version)
		}
	}
	return nil
}

// verifyDeployOnlySnapshots checks the live manifest against the plan's
// pre-operation snapshots before any mutation: every hop's destination
// environment must still sit at the revision the plan snapshotted (env
// pointer, version label and each planned pair's deploy row), and the first
// hop's source must still hold the revision the plan deploys from. A manifest
// that moved between preflight and finalize — a concurrent promotion, a
// rollback, a manual write — makes this plan stale, and applying it would
// overwrite revisions the environments moved to. Absence is checked in both
// directions: a destination the plan recorded as stateless must still be
// stateless, and a deploy row the plan recorded must still hold its bound
// SHA and version (a leaf edited in place at the same SHA is caught by the
// version binding).
func (f *Finalizer) verifyDeployOnlySnapshots() error {
	for _, promo := range f.promotionResult.Promotions {
		env := promo.Environment
		if env == "" || env == "release" || env == "prerelease" {
			continue
		}
		state := f.cicdFile.State[env]
		switch {
		case state == nil:
			if promo.RollbackSHA != "" {
				return fmt.Errorf("stale plan: the plan binds rollback revision %s to %q but the environment no longer records state; re-run preflight so the plan cannot overwrite a revision the environment moved to", promo.RollbackSHA, env)
			}
		case state.SHA != promo.RollbackSHA:
			return fmt.Errorf("stale plan: %q was at %s when the plan was computed but the manifest now records %s; re-run preflight so the plan cannot overwrite a revision the environment moved to", env, promo.RollbackSHA, state.SHA)
		case state.Version != promo.RollbackVersion:
			return fmt.Errorf("stale plan: %q's version was %q when the plan was computed but the manifest now records %q at the same SHA; re-run preflight", env, promo.RollbackVersion, state.Version)
		}
		for _, pair := range f.pairsForEnv(env) {
			var row *config.DeployState
			if state != nil {
				row = state.Deploys[pair.Deploy]
			}
			switch {
			case row == nil:
				// The plan fell back to the env pointer for an unrecorded
				// deploy; that fallback must still hold.
				if pair.RollbackSHA != promo.RollbackSHA {
					return fmt.Errorf("stale plan: deploy %s in %q was unrecorded when the plan was computed but its bound rollback revision %s no longer matches the environment pointer; re-run preflight", pair.Deploy, env, pair.RollbackSHA)
				}
			case row.SHA != pair.RollbackSHA:
				return fmt.Errorf("stale plan: deploy %s in %q was at %s when the plan was computed but the manifest now records %s; re-run preflight", pair.Deploy, env, pair.RollbackSHA, row.SHA)
			case row.Version != pair.PriorVersion:
				return fmt.Errorf("stale plan: deploy %s in %q's version was %q when the plan was computed but the manifest now records %q at the same SHA; re-run preflight", pair.Deploy, env, pair.PriorVersion, row.Version)
			}
		}
	}
	if len(f.promotionResult.Promotions) > 0 {
		first := f.promotionResult.Promotions[0]
		if src := f.cicdFile.State[first.SourceEnv]; src != nil && src.SHA != first.SHA {
			return fmt.Errorf("stale plan: the plan deploys from %s in %q but the manifest now records %s; re-run preflight", first.SHA, first.SourceEnv, src.SHA)
		}
	}
	return nil
}

// pairsForEnv returns the plan's canonical pairs for one environment.
func (f *Finalizer) pairsForEnv(env string) []DeployPairPlan {
	if f.promotionResult.Pairs == nil {
		return nil
	}
	var out []DeployPairPlan
	for _, pair := range *f.promotionResult.Pairs {
		if pair.Environment == env {
			out = append(out, pair)
		}
	}
	return out
}

// firstFailedPair reports the first (environment, deploy) pair whose deploy
// callback terminally failed, was cancelled, or was blocked by an earlier
// hop's barrier, so a deploy-only promotion that did not reach its planned
// revision reports failure even though the proven successes were durably
// recorded: a truthful partial state write is still a failed promotion, and
// no summary may present it as success. A blocked pair is included so a
// blocked-only result map (defensively; a well-formed graph always carries
// the earlier hop's own failure alongside it) can never read as success.
func (f *Finalizer) firstFailedPair() error {
	for _, env := range sortedPairEnvs(f.pairResults) {
		for _, deploy := range sortedPairDeploys(f.pairResults[env]) {
			if result := f.pairResults[env][deploy]; result == "failure" || result == "cancelled" || result == "blocked" {
				return fmt.Errorf("deploy of %s in %q reported %s; the proven successful pairs were recorded and the affected environment pointers were held, but the promotion did not fully succeed", deploy, env, result)
			}
		}
	}
	return nil
}

// sortedPairEnvs / sortedPairDeploys give deterministic iteration over the
// per-pair result maps for error messages and state updates.
func sortedPairEnvs(pairs map[string]map[string]string) []string {
	envs := make([]string, 0, len(pairs))
	for env := range pairs {
		envs = append(envs, env)
	}
	sort.Strings(envs)
	return envs
}

func sortedPairDeploys(pairs map[string]string) []string {
	deploys := make([]string, 0, len(pairs))
	for deploy := range pairs {
		deploys = append(deploys, deploy)
	}
	sort.Strings(deploys)
	return deploys
}

// runLifecycleCleanup performs the divergence-end side effects for every env
// that rejoined trunk during this finalization. Callers invoke it only after
// the state recording the rejoin is durably persisted (the trunk commit when
// state is committed back, the local manifest write otherwise), so the source
// of truth is updated before any branch, tag, or release object is removed.
//
// Cleanup is best-effort and never aborts the finalize: the objects it removes
// (integration branch, hotfix tags and release objects) are disposable
// superseded artifacts, and every individual delete is idempotent, so a transient
// failure on one env must not strand the others or wedge an already-persisted
// state write. A failure on one env is logged loudly and cleanup continues with
// the rest; hard-fail is reserved for the state write, which the caller
// completes before reaching here. When no env rejoined (the common,
// non-diverged case) this is a no-op and the injected cleaner is never called.
func (f *Finalizer) runLifecycleCleanup() error {
	for _, ev := range f.pendingRejoins {
		if ev.rollbackOrigin {
			// A manual rollback creates no integration branch, hotfix tags, or
			// release objects. The divergence fields were already cleared above,
			// so the rejoin is complete with no side effects to undo.
			continue
		}
		if err := f.cleaner.DeleteEnvBranch(ev.component, ev.env); err != nil {
			fmt.Printf("Warning: rejoin cleanup for %s: deleting integration branch: %v\n", ev.env, err)
		}
		// Collect hotfix tags under the rejoining branch's component grammar, so a
		// component's cleanup sees only its own namespace. A resolve failure (for
		// example a ref naming a component the manifest no longer declares) skips
		// only the tag cleanup for this env rather than cross-matching a sibling's
		// tags under the default grammar; the branch delete above already ran.
		spec, err := f.rejoinCleanupSpec(ev.component)
		if err != nil {
			fmt.Printf("Warning: rejoin cleanup for %s: resolving component tag grammar: %v\n", ev.env, err)
			continue
		}
		// Hotfix release/tag cleanup is release management: it deletes release
		// objects and version tags. With release management disabled those
		// objects are not ours to remove, so the rejoin deletes only the
		// integration branch and leaves every tag and release object alone.
		// Normal deployment-state behavior (the rejoin itself, the branch
		// delete) is unchanged.
		if !releaseManagementEnabled(f.cicdFile) {
			fmt.Printf("Release management is disabled; skipping hotfix release/tag cleanup for %s rejoin\n", ev.env)
			continue
		}
		if err := f.cleaner.CleanHotfixReleases(CleanReleasesRequest{
			Environment: ev.env,
			BaseVersion: ev.baseVersion,
			SHA:         ev.sha,
			Spec:        spec,
		}); err != nil {
			fmt.Printf("Warning: rejoin cleanup for %s: cleaning hotfix releases: %v\n", ev.env, err)
		}
	}
	return nil
}

// rejoinCleanupSpec resolves the tag grammar the divergence-end release cleanup
// collects hotfix tags under for a rejoining branch's component. A
// component-scoped finalizer already carries that component's resolved config
// (applyResolvedComponentConfig swapped it in at construction), so when the
// rejoining branch belongs to this finalizer's own component the working
// grammar IS the component's grammar; re-resolving through Config.Components
// would fail because a resolved component config declares no nested components.
// Every other shape (the single-component finalizer, or a branch recorded for a
// different component) delegates to resolveRejoinCleanupSpec unchanged.
func (f *Finalizer) rejoinCleanupSpec(component string) (taggrammar.Spec, error) {
	if component != "" && component == f.component {
		return resolveTagGrammar(f.cicdFile), nil
	}
	return resolveRejoinCleanupSpec(f.cicdFile, component)
}

// updateState performs the in-memory state updates.
// This is separated from Run() to allow dry-run mode.
func (f *Finalizer) updateState() error {
	// The validated pre-promotion state was already captured at construction
	// (captureValidatedState runs in NewFinalizerWithKey, before any mutation):
	// every validation of Run ran against that exact loaded manifest, and the
	// state-write merge later proves each fetched trunk snapshot against it.

	timestamp := f.now().UTC().Format(time.RFC3339)

	// Ensure state maps exist
	if f.cicdFile.State == nil {
		f.cicdFile.State = make(map[string]*config.EnvState)
	}

	// Deploy-only plans (release_build.disabled multi-hop promotions) record
	// per-(environment, deploy) parity: each hop's pointer advances only when
	// that hop's own deploys succeeded and were not compensated, and each
	// pair's success is a fact about that hop, not the whole plan.
	if f.isDeployOnlyPlan() {
		if err := f.updateStateDeployOnly(timestamp); err != nil {
			return err
		}
		return nil
	}

	// Gate the environment-pointer advance on in-scope deploy success. When a
	// deploy this finalize is responsible for terminally failed or was cancelled,
	// advancing state.<env>.sha/version would record the new commit as live while
	// the environment is not actually running it (with rollback_on_failure, the
	// default, the auto-rollback job redeploys the OLD sha), inverting state and
	// reality. This mirrors the rollback finalize's gateOnDeployResults, except a
	// promote holds ONLY the env pointer: the per-deploy success rows below are
	// still recorded, so a partial success is not lost and a re-dispatch retries
	// only the failed deploy.
	failedDeploy, envPointerHeld := f.inScopeDeployFailed()
	if envPointerHeld {
		fmt.Printf(
			"Deploy %q did not succeed; environment %q state pointer left unchanged (successful deploys still recorded)\n",
			failedDeploy, f.targetEnv,
		)
	}

	// Update environment state from promotion result
	if f.promotionResult != nil && !envPointerHeld {
		for _, promo := range f.promotionResult.Promotions {
			if f.cicdFile.State[promo.Environment] == nil {
				f.cicdFile.State[promo.Environment] = &config.EnvState{}
			}
			state := f.cicdFile.State[promo.Environment]
			// Capture whether this env was diverged BEFORE overwriting its state.
			// A promotion into a diverged env that reaches finalize has already
			// passed the preflight patch-containment gate (the incoming trunk SHA
			// contains every recorded patch), so the env is rejoining trunk: its
			// divergence fields must be cleared and its integration branch, tags,
			// and drafts cleaned up. The base version to clean is the version the
			// env held while diverged, captured here before it is overwritten.
			wasDiverged := state.IsDiverged()
			priorVersion := state.Version
			priorSHA := state.SHA

			// When an auto-committing callback ran, overrideSHA holds the
			// post-callback HEAD; use it so the recorded state points at the
			// commit that was actually built/deployed rather than the triggering SHA.
			newSHA := promo.SHA
			if f.overrideSHA != "" {
				newSHA = f.overrideSHA
			}

			// Record the outgoing state in the deploy-history ring before the
			// env pointer advances. No-op when there is no prior SHA or the env
			// is not actually transitioning.
			state.PushPreviousSnapshot(newSHA)

			state.SHA = newSHA
			state.Version = promo.Version
			state.CommittedAt = timestamp
			state.CommittedBy = f.actor

			// Rejoin: clear divergence fields and schedule cleanup. This is gated
			// on the env having been diverged, so a normal promotion into a
			// non-diverged env touches none of the lifecycle logic.
			if wasDiverged {
				// Capture the divergence origin before clearing the ref: a
				// rollback-origin rejoin clears the same fields but skips the
				// integration-branch and hotfix-release cleanup, which apply
				// only to hotfix divergences.
				rollbackOrigin := IsRollbackRef(state.Ref)
				// Recover the component that owns the rejoining integration branch
				// from the recorded ref (env/<component>/<env>) before it is cleared,
				// so the cleanup deletes the branch in the component's own namespace
				// and collects tags under the component's grammar. A single-component
				// ref (env/<env>) recovers the empty component, keeping cleanup
				// byte-identical; a rollback ref is not an env/* branch and recovers
				// the empty component, but its cleanup is skipped by rollbackOrigin.
				component, _, _ := hotfix.ParseEnvBranch(state.Ref)
				state.Ref = ""
				state.BaseSHA = ""
				state.Patches = nil
				f.pendingRejoins = append(f.pendingRejoins, rejoinEvent{
					env:            promo.Environment,
					component:      component,
					baseVersion:    priorVersion,
					sha:            priorSHA,
					rollbackOrigin: rollbackOrigin,
				})
			}

			// Initialize deploys map if needed
			if state.Deploys == nil {
				state.Deploys = make(map[string]*config.DeployState)
			}
		}
	}

	// Update per-deploy state for successful deploys. In cascade mode the
	// promotion result includes every env in the path (e.g., dev→uat
	// produces promotions for qa and uat); each env's per-deploy state must
	// reflect the new SHA so subsequent change-detection compares against
	// the right base. Without this, state[intermediateEnv].deploys[name]
	// stays empty and the next promotion re-runs the deploy unnecessarily.
	//
	// Guarded on a non-nil promotion result: the per-deploy update reads
	// f.promotionResult.Promotions (and external deploys resolve their SHA
	// from the promotion path), so with no promotion result there is nothing
	// to record. This mirrors the guard on the env-promotion block above and
	// keeps the exported SetDeployResult/Run API from panicking when a deploy
	// result is set without a promotion result.
	if f.promotionResult != nil {
		for name, result := range f.deployResults {
			if result != "success" {
				continue
			}

			// Check if this is an external deploy
			if f.isExternalDeploy(name) {
				f.updateExternalDeployState(name, timestamp)
				continue
			}

			for _, promo := range f.promotionResult.Promotions {
				if promo.Environment == "" || promo.Environment == "release" {
					// Skip the release marker; it tracks publish state, not deploys.
					continue
				}
				if promo.SHA == "" {
					continue
				}
				if f.cicdFile.State[promo.Environment] == nil {
					f.cicdFile.State[promo.Environment] = &config.EnvState{}
				}
				if f.cicdFile.State[promo.Environment].Deploys == nil {
					f.cicdFile.State[promo.Environment].Deploys = make(map[string]*config.DeployState)
				}
				if f.cicdFile.State[promo.Environment].Deploys[name] == nil {
					f.cicdFile.State[promo.Environment].Deploys[name] = &config.DeployState{}
				}

				ds := f.cicdFile.State[promo.Environment].Deploys[name]
				if f.overrideSHA != "" {
					ds.SHA = f.overrideSHA
				} else {
					ds.SHA = promo.SHA
				}
				// Record the version this deployable deployed, mirroring the
				// env-level Version write above. This is what lets state answer
				// "which version of <name> is live in <env>" per deployable,
				// independent of the env-level version (the data foundation for
				// per-deployable rollback). Empty promo.Version leaves the prior
				// value untouched so non-versioned promotions stay non-breaking.
				if promo.Version != "" {
					ds.Version = promo.Version
				}
				ds.DeployedAt = timestamp
				ds.DeployedBy = f.actor
			}
		}
	}

	// Update latest_release if publishing
	if f.promotionResult != nil && f.promotionResult.ReleaseAction == "publish" {
		if f.cicdFile.LatestRelease == nil {
			f.cicdFile.LatestRelease = &config.LatestReleaseState{}
		}
		f.cicdFile.LatestRelease.Version = f.promotionResult.ReleaseData.SemVersion
		f.cicdFile.LatestRelease.SHA = f.promotionResult.ReleaseData.SHA
		f.cicdFile.LatestRelease.ReleasedOn = timestamp
		f.cicdFile.LatestRelease.ReleasedBy = f.actor

		// Update "release" state marker (for multi-environment repos)
		// The "release" state marker tracks what version has been published
		if f.cicdFile.State["release"] == nil {
			f.cicdFile.State["release"] = &config.EnvState{}
		}
		f.cicdFile.State["release"].SHA = f.promotionResult.ReleaseData.SHA
		f.cicdFile.State["release"].Version = f.promotionResult.ReleaseData.SemVersion
		f.cicdFile.State["release"].CommittedAt = timestamp
		f.cicdFile.State["release"].CommittedBy = f.actor

		// Clear prerelease tracking state after final release is published
		// This prevents stale RC state from persisting in the manifest
		delete(f.cicdFile.State, "prerelease")
	}
	return nil
}

// updateStateDeployOnly records per-(environment, deploy) parity for a
// deploy-only plan (release_build.disabled multi-hop promotion). Each hop is
// a fact about that hop:
//
//   - A pair (env, deploy) whose callback reported success and was not
//     compensated records its per-deploy row at the hop's SHA/version.
//   - A pair that was compensated (its rollback ran and succeeded) records
//     nothing: the environment was restored to its prior revision, so the
//     hop's success is no longer live.
//   - A failed or cancelled pair contributes nothing and holds that env's
//     pointer; a pair whose callback result is missing or skipped must have
//     been refused by validateDeployOnlyPairs before any mutation.
//
// A hop with no planned pairs records nothing and advances nothing: a
// metadata-only advance would point the environment at a revision nothing
// deployed, and presenting a filtered plan as wholly promoted is exactly the
// false success this model refuses. The hop passes through as unchanged
// instead; its absence of deployment is data, not success.
func (f *Finalizer) updateStateDeployOnly(timestamp string) error {
	for _, promo := range f.promotionResult.Promotions {
		env := promo.Environment
		if env == "" || env == "release" || env == "prerelease" {
			// The release marker tracks publish state, not deploys; a
			// deploy-only plan never contains one (validatePromotionResult
			// refused it), so this is belt-and-brakes.
			continue
		}
		// Per-hop snapshot re-check on the current in-memory state before this
		// hop's mutation: this hop's destination must still record the plan's
		// pre-operation revision, so a plan whose hops crosswire destinations
		// (or whose earlier hop wrote a revision that contradicts this hop's
		// bound snapshot) fails before writing rather than recording a state
		// the plan never carried. Only this hop's destination is checked —
		// earlier hops legitimately advanced their own destinations — and the
		// full pristine-state check ran in Run before any mutation.
		// WriteConfig's transport-level conflict retry is the second half of
		// this protection.
		if err := f.verifyHopDestinationSnapshot(&promo); err != nil {
			return fmt.Errorf("deploy-only plan snapshot drifted mid-run: %w", err)
		}
		// A hop with no planned pairs records nothing and advances nothing:
		// pointing the environment at a revision nothing deployed, or
		// presenting a filtered plan as wholly promoted, is the false success
		// this model refuses. The hop passes through as unchanged data.
		if len(promo.ExpectedDeploys) == 0 {
			fmt.Printf("Deploy plan for %q planned no deploys; environment %q state left unchanged (unchanged is not success)\n", env, env)
			continue
		}
		envAdvances := true
		proven := false
		for _, deploy := range promo.ExpectedDeploys {
			result := f.pairResults[env][deploy]
			rollback := f.rollbackResults[env][deploy]
			switch {
			case result != "success":
				// Failure, cancellation, or a skipped planned pair holds this
				// env's pointer; nothing is recorded for the failed pair.
				envAdvances = false
				continue
			case rollback != "" && rollback != "skipped":
				// The pair was compensated — successfully (restored to prior)
				// or with a failed rollback callback. Either way the hop's
				// revision is not what the environment runs now (restored, or
				// in an explicitly reported broken state), so neither the env
				// pointer nor the per-deploy row may claim it. A failed
				// rollback surfaces separately via firstFailedCompensation.
				envAdvances = false
				continue
			}

			// Proven success, uncompensated: record the per-deploy row. The
			// env's state row is materialized lazily, on the first proven
			// success only — a hop with nothing proven (failed, cancelled, or
			// fully compensated) leaves no state row at all, so a destination
			// this finalization never changes is never claimed against a
			// concurrent writer, and its absent leaf stays absent.
			if !proven {
				proven = true
				if f.cicdFile.State[env] == nil {
					f.cicdFile.State[env] = &config.EnvState{}
				}
				if f.cicdFile.State[env].Deploys == nil {
					f.cicdFile.State[env].Deploys = make(map[string]*config.DeployState)
				}
			}
			state := f.cicdFile.State[env]
			if state.Deploys[deploy] == nil {
				state.Deploys[deploy] = &config.DeployState{}
			}
			ds := state.Deploys[deploy]
			if f.overrideSHA != "" {
				ds.SHA = f.overrideSHA
			} else {
				ds.SHA = promo.SHA
			}
			if promo.Version != "" {
				ds.Version = promo.Version
			}
			ds.DeployedAt = timestamp
			ds.DeployedBy = f.actor
		}
		if !envAdvances {
			fmt.Printf("Deploy plan for %q did not fully succeed (or was compensated); environment %q state pointer left unchanged\n", env, env)
			continue
		}

		// Every planned pair for this hop succeeded uncompensated: advance
		// the env pointer, preserving the rejoin lifecycle for a diverged env.
		state := f.cicdFile.State[env]
		wasDiverged := state.IsDiverged()
		priorVersion := state.Version
		priorSHA := state.SHA
		newSHA := promo.SHA
		if f.overrideSHA != "" {
			newSHA = f.overrideSHA
		}
		state.PushPreviousSnapshot(newSHA)
		state.SHA = newSHA
		state.Version = promo.Version
		state.CommittedAt = timestamp
		state.CommittedBy = f.actor
		if wasDiverged {
			rollbackOrigin := IsRollbackRef(state.Ref)
			component, _, _ := hotfix.ParseEnvBranch(state.Ref)
			state.Ref = ""
			state.BaseSHA = ""
			state.Patches = nil
			f.pendingRejoins = append(f.pendingRejoins, rejoinEvent{
				env:            env,
				component:      component,
				baseVersion:    priorVersion,
				sha:            priorSHA,
				rollbackOrigin: rollbackOrigin,
			})
		}
	}
	return nil
}

// validateDeployOnlyPairs refuses a deploy-only plan whose reported pair
// results do not exactly match the plan: every planned (env, deploy) pair
// must report success, failure, cancelled or blocked — a planned pair that
// reports skipped means the generated job gates and the runtime plan
// disagree, which is the silent-no-op failure class the promote finalize
// refuses — and no unplanned pair may report a result. A blocked pair is one
// the static graph selected but never ran because an earlier hop's barrier
// withheld continue: it holds the pointer and records nothing, and the
// earlier hop's failure is the one the run reports. Called before any
// mutation.
func (f *Finalizer) validateDeployOnlyPairs() error {
	expected := make(map[string]map[string]bool)
	for _, promo := range f.promotionResult.Promotions {
		env := promo.Environment
		if env == "" || env == "release" || env == "prerelease" {
			continue
		}
		expected[env] = make(map[string]bool)
		for _, deploy := range promo.ExpectedDeploys {
			expected[env][deploy] = true
		}
	}
	// The canonical pair envelope is the plan's source of truth; it was
	// checked non-nil by validateDeployOnlyProtocol. A pair the plan bound
	// that the per-hop lists omit (or vice versa) is a malformed plan.
	if f.promotionResult.Pairs != nil {
		for _, pair := range *f.promotionResult.Pairs {
			if !expected[pair.Environment][pair.Deploy] {
				return fmt.Errorf("malformed plan: the pair envelope names %s in %q but the hop's expected deploys do not include it", pair.Deploy, pair.Environment)
			}
		}
	}
	// Missing: a planned pair with no reported result, or one reporting a
	// value that is not a deploy conclusion at all.
	for _, env := range sortedPairEnvs(expectedEnvs(expected)) {
		for _, deploy := range sortedPairDeploys(expectedKeys(expected[env])) {
			result, ok := f.pairResults[env][deploy]
			if !ok {
				return fmt.Errorf("deploy result missing: the plan expects %s in %q but no DEPLOY_RESULT was reported for the pair; the finalize is not bound to a complete plan execution", deploy, env)
			}
			switch result {
			case "success", "failure", "cancelled", "blocked":
			case "skipped":
				return fmt.Errorf("deploy %s in %q reported skipped but the plan expected it to run; the generated job gates and the runtime plan disagree", deploy, env)
			default:
				return fmt.Errorf("deploy %s in %q reported %q; expected success, failure or cancelled", deploy, env, result)
			}
		}
	}
	// Unexpected: a reported pair the plan did not plan.
	for _, env := range sortedPairEnvs(f.pairResults) {
		for _, deploy := range sortedPairDeploys(f.pairResults[env]) {
			if !expected[env][deploy] {
				return fmt.Errorf("unexpected deploy result: %s in %q reported a result but the plan does not include that pair", deploy, env)
			}
		}
	}
	// Rollback results: only pairs that exist in the plan may report one.
	for _, env := range sortedPairEnvs(f.rollbackResults) {
		for _, deploy := range sortedPairDeploys(f.rollbackResults[env]) {
			if !expected[env][deploy] {
				return fmt.Errorf("unexpected rollback result: %s in %q reported a result but the plan does not include that pair", deploy, env)
			}
			switch f.rollbackResults[env][deploy] {
			case "success", "failure", "cancelled", "skipped":
			default:
				return fmt.Errorf("rollback %s in %q reported %q; expected success, failure, cancelled or skipped", deploy, env, f.rollbackResults[env][deploy])
			}
		}
	}
	return nil
}

// expectedEnvs converts the plan's two-level boolean pair set into the
// string-map form sortedPairEnvs consumes, so planned environments iterate
// deterministically.
func expectedEnvs(m map[string]map[string]bool) map[string]map[string]string {
	envs := make(map[string]map[string]string, len(m))
	for env, deploys := range m {
		envs[env] = expectedKeys(deploys)
	}
	return envs
}

// expectedKeys converts the plan's boolean pair set into the string-map form
// the sorted helpers consume, so planned pairs iterate deterministically.
func expectedKeys(m map[string]bool) map[string]string {
	keys := make(map[string]string, len(m))
	for k := range m {
		keys[k] = ""
	}
	return keys
}

// WriteConfig writes the updated manifest back to disk. It rewrites only the
// mutable state subtree of the on-disk manifest, so any configuration this binary
// does not model is preserved rather than dropped on the round-trip.
func (f *Finalizer) WriteConfig() error {
	// Get the manifest key from config (defaults to "ci")
	key := config.DefaultManifestKey
	if f.cicdFile.Config != nil && f.cicdFile.Config.ManifestKey != "" {
		key = f.cicdFile.Config.ManifestKey
	}

	current, err := os.ReadFile(f.configPath)
	if err != nil {
		return fmt.Errorf("failed to read config: %w", err)
	}
	data, err := f.serializeState(current, key)
	if err != nil {
		return fmt.Errorf("failed to marshal config: %w", err)
	}
	if err := os.WriteFile(f.configPath, data, 0644); err != nil {
		return fmt.Errorf("failed to write config: %w", err)
	}
	return nil
}

// serializeState rewrites current with this finalizer's owned state. In the
// single-component form (component == "") it reconciles the whole flat state node
// via WriteManifestState, byte-identical to the historical behavior. In the
// component-scoped form it node-patches only state.components.<component>.<env>
// (and latest_release.components.<component>) through WriteScopedState, so a
// sibling component present in current survives verbatim.
func (f *Finalizer) serializeState(current []byte, key string) ([]byte, error) {
	if f.component != "" {
		return config.WriteScopedState(current, key, f.componentStateWrites()...)
	}
	return config.WriteManifestState(current, key, f.cicdFile.State, f.cicdFile.LatestRelease)
}

// componentStateWrites builds the component-scoped writes this finalizer owns
// from its already-mutated in-memory state: one state directive per promoted env
// addressing state.components.<component>.<env>, plus a latest_release directive
// addressing latest_release.components.<component> on a publish. It is
// re-appliable: CommitWithRetry invokes it again against re-fetched trunk bytes
// on a 409, and each call deterministically re-derives the same owned leaves, so
// a concurrent sibling component's subtree is never rebuilt or dropped.
//
// The global "release"/"prerelease" markers that updateState maintains in the
// flat in-memory map are intentionally NOT emitted here: whether those markers
// become per-component or stay global is a release-pipeline decision, so this
// scopes the component write to the env ladder plus
// latest_release.components.<component>.
func (f *Finalizer) componentStateWrites() []config.StateWrite {
	if f.promotionResult == nil {
		return nil
	}
	writes := make([]config.StateWrite, 0, len(f.promotionResult.Promotions))
	for _, promo := range f.promotionResult.Promotions {
		// A promoted env is always populated in State by updateState. Guard against
		// a nil state so an unexpected miss never becomes an accidental node delete
		// (a nil State on a StateWrite means delete).
		st := f.cicdFile.State[promo.Environment]
		if st == nil {
			continue
		}
		writes = append(writes, config.StateWrite{
			Component: f.component,
			Env:       promo.Environment,
			State:     st,
		})
	}
	if f.promotionResult.ReleaseAction == "publish" {
		writes = append(writes, config.StateWrite{
			Component: f.component,
			Latest:    f.cicdFile.LatestRelease,
		})
	}
	return writes
}

// provenComponentStateWrites is componentStateWrites restricted to the
// destinations this finalization actually changed relative to the validated
// prior state: a component env leaf the promotion failed, held, or never
// touched is identical to its baseline and is not written to the remote, so
// a concurrent writer's committed sibling or marker state is never clobbered
// by an unproved rewrite. The local-disk write (serializeState) keeps the
// unfiltered componentStateWrites: the local file is this finalization's own
// record, and rewriting an unchanged leaf there is byte-identical.
func (f *Finalizer) provenComponentStateWrites() []config.StateWrite {
	all := f.componentStateWrites()
	writes := make([]config.StateWrite, 0, len(all))
	for _, w := range all {
		if w.Env != "" && !f.destinationChanged(w.Env) {
			continue
		}
		writes = append(writes, w)
	}
	return writes
}

// CommitAndPush persists the manifest changes back to the trunk branch.
//
// On real GitHub the write goes through the Contents REST API (via the gh CLI):
// API-created commits are signed by GitHub (shown as Verified) and, when made
// with a bypass-capable token, update the trunk even when a required status
// check protects the branch. In the act/gitea e2e environment there is no
// GitHub API, so the change is committed and pushed with plain git. The
// environment is detected exactly as the generated dispatch steps do, by
// GITHUB_SERVER_URL != https://github.com.
//
// Note: We skip git pull because the workflow just checked out the repo,
// so it should already be at the latest state. The finalize job runs after
// all deploy jobs complete, and they don't modify the manifest.
func (f *Finalizer) CommitAndPush() error {
	// Dry-run backstop: the finalize command's explicit gate returns with a
	// preview before this point, so hitting it under --dry-run means a caller
	// missed its gate; refuse before any commit or push happens.
	if err := globals.GuardMutation(fmt.Sprintf("commit and push state for %s", f.targetEnv)); err != nil {
		return err
	}

	// Check for changes
	cmd := exec.Command("git", "status", "--porcelain", f.configPath)
	status, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("git status failed: %w", err)
	}
	if len(status) == 0 {
		return nil // No changes
	}

	message := fmt.Sprintf("chore: update state after promotion to %s [skip ci]", f.targetEnv)

	if isRealGitHub() {
		return f.writeStateViaAPI(message)
	}
	return f.commitAndPushGit(message)
}

// isRealGitHub reports whether the workflow is running on github.com rather than
// an act/gitea e2e environment. This mirrors the "Only dispatch on real GitHub"
// detection used by the generated workflows.
func isRealGitHub() bool {
	server := os.Getenv("GITHUB_SERVER_URL")
	return server == "" || server == "https://github.com"
}

// writeStateViaAPI writes the manifest file to the trunk branch through the
// GitHub Contents REST API using the shared optimistic-lock retry loop. This
// produces a signed (Verified) commit and, with a bypass-capable token, can
// update a protected branch. The mutation re-parses whatever trunk bytes the
// loop fetches and overlays only this finalizer's owned env state, so two
// concurrent env finalizers merge rather than clobber each other on the file
// blob SHA.
// gitIdentity resolves the author/committer for a Contents API state commit from
// the manifest git config, defaulting to the github-actions[bot] identity when
// the config is absent. This attributes the automated state commit to the bot
// rather than the token owner GitHub would otherwise stamp.
func gitIdentity(cfg *config.TrunkConfig) statewrite.Identity {
	if cfg == nil {
		return statewrite.Identity{}
	}
	return statewrite.Identity{Name: cfg.GetGitUserName(), Email: cfg.GetGitUserEmail()}
}

func (f *Finalizer) writeStateViaAPI(message string) error {
	repo := os.Getenv("GITHUB_REPOSITORY")
	if repo == "" {
		return fmt.Errorf("GITHUB_REPOSITORY is not set; cannot write state via API")
	}
	branch := trunkBranchFromEnv()
	key := config.DefaultManifestKey
	if f.cicdFile.Config != nil && f.cicdFile.Config.ManifestKey != "" {
		key = f.cicdFile.Config.ManifestKey
	}
	client := f.contentsClient
	if client == nil {
		client = statewrite.NewGHClient()
	}
	return statewrite.CommitWithRetry(statewrite.Options{
		Client:  client,
		Repo:    repo,
		Path:    f.configPath,
		Ref:     branch,
		Message: message,
		Author:  gitIdentity(f.cicdFile.Config),
		Mutate:  f.stateMutation(key),
	})
}

// stateMutation returns the re-appliable CommitWithRetry closure that merges this
// finalizer's owned state onto whatever trunk bytes the retry loop fetches.
//
// Single-component form: re-parse the fetched bytes into a full manifest, overlay
// only the owned envs (overlayOwnedState), and reconcile the whole flat state node
// via WriteManifestState. Sibling envs survive because the re-read carries them
// into the typed map.
//
// Component-scoped form: node-patch only state.components.<component>.<env> (and
// latest_release.components.<component>) via WriteScopedState. It never
// deserializes or rebuilds a sibling component, so on a 409 the loser re-reads the
// winner's committed sibling subtree and re-applies only its own leaf, leaving the
// sibling verbatim, including keys this binary does not model.
func (f *Finalizer) stateMutation(key string) statewrite.Mutate {
	return func(current []byte) ([]byte, error) {
		if f.component != "" {
			// Prove the fetched trunk snapshot before writing it — deploy-only
			// protocol behavior only: only the destinations this finalization
			// actually changed are written, and each must still record the
			// validated prior state on current trunk. A destination that moved
			// is refused — on the first fetch and on every retry alike — never
			// overwritten. Release-enabled component writes keep their
			// established semantics: every owned leaf, no refusal.
			writes := f.componentStateWrites()
			if f.isDeployOnlyPlan() {
				writes = f.provenComponentStateWrites()
				if err := f.validateFetchedComponentState(current, key, writes); err != nil {
					return nil, err
				}
			}
			data, err := config.WriteScopedState(current, key, writes...)
			if err != nil {
				return nil, fmt.Errorf("marshaling merged manifest: %w", err)
			}
			return data, nil
		}
		into, err := config.ParseManifestBytes(current, key)
		if err != nil {
			return nil, fmt.Errorf("parsing current manifest: %w", err)
		}
		if f.isDeployOnlyPlan() {
			if err := f.validateFetchedFlatState(into); err != nil {
				return nil, err
			}
			// Drop the parser's synthetic rows for destinations this run does
			// not change: ParseManifestBytes seeds every declared environment
			// with an empty row, but the fetched bytes did not carry it, and
			// the reconcile-to-map write below would materialize a state row
			// for an environment nothing ever recorded. An absent raw row
			// stays absent on the remote.
			for env, st := range into.State {
				if !f.destinationChanged(env) && marshalEnvStateYAML(st) == "null\n" {
					delete(into.State, env)
				}
			}
		}
		f.overlayOwnedState(into)
		data, err := config.WriteManifestState(current, key, into.State, into.LatestRelease)
		if err != nil {
			return nil, fmt.Errorf("marshaling merged manifest: %w", err)
		}
		return data, nil
	}
}

// overlayOwnedState copies the state this finalizer owns from its in-memory,
// already-mutated manifest onto into, the freshly fetched trunk manifest — but
// only the destinations this finalization actually changed relative to the
// validated prior state (destinationChanged). A destination the promotion
// failed, held, or never touched is identical to its baseline and is left
// alone: its fetched row is not ours to write, whether or not another writer
// moved it. On a publish the latest-release record and the release marker are
// overlaid only when this run changed them, and the prerelease marker is
// dropped (its fetched row was validated in validateFetchedFlatState).
// Every remaining fetched key — an unrelated env, a sibling marker — survives
// verbatim. The overlay is re-appliable: CommitWithRetry calls it again
// against re-fetched trunk bytes on a 409, and each call deterministically
// re-derives the same owned keys.
//
// The publish transition deletes the prerelease marker from into.State by
// omission. That deletion is realized through WriteManifestState's
// reconcile-to-map contract: the wrapper rebuilds the state node from into.State
// alone and emits an explicit StateWrite delete (State == nil) for any env or
// marker key present in the fetched bytes but absent from the map, so the dropped
// prerelease key is removed rather than surviving as a stale node. The caller must
// therefore express a removal as a map deletion here, not rely on any whole-node
// replacement.
func (f *Finalizer) overlayOwnedState(into *config.CICDFile) {
	if into.State == nil {
		into.State = make(map[string]*config.EnvState)
	}
	if f.promotionResult != nil {
		for _, promo := range f.promotionResult.Promotions {
			env := promo.Environment
			if env == "" || f.cicdFile.State[env] == nil {
				continue
			}
			// Proven delta only: a held, failed, or untouched destination is
			// byte-identical to its validated baseline and is not overlaid.
			if !f.destinationChanged(env) {
				continue
			}
			into.State[env] = f.cicdFile.State[env]
		}
	}
	if f.promotionResult != nil && f.promotionResult.ReleaseAction == "publish" {
		into.LatestRelease = f.cicdFile.LatestRelease
		into.State["release"] = f.cicdFile.State["release"]
		// Removal by map deletion; the wrapper's reconcile-to-map contract turns
		// this into an explicit node delete (see the doc comment above).
		delete(into.State, "prerelease")
	}
}

// commitAndPushGit commits the manifest and pushes with plain git. Used in the
// act/gitea e2e environment, which enforces neither branch protection nor
// commit signatures.
func (f *Finalizer) commitAndPushGit(message string) error {
	// Configure git (use default bot identity)
	cmd := exec.Command("git", "config", "user.name", "github-actions[bot]")
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git config user.name failed: %w", err)
	}

	cmd = exec.Command("git", "config", "user.email", "github-actions[bot]@users.noreply.github.com")
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git config user.email failed: %w", err)
	}

	// Add the manifest file
	cmd = exec.Command("git", "add", f.configPath)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git add failed: %w", err)
	}

	cmd = exec.Command("git", "commit", "-m", message)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git commit failed: %w", err)
	}

	// Push HEAD explicitly to the trunk branch. The finalize job checks out the
	// triggering SHA, so on a workflow_dispatch run HEAD is detached and a bare
	// "git push" fails (exit 128) with no upstream tracking branch. Pushing
	// HEAD:refs/heads/<trunk> works regardless of detached state and targets the
	// branch the state belongs on. Capture combined output so the real git error
	// surfaces in the workflow log rather than just the exit status.
	branch := trunkBranchFromEnv()
	cmd = exec.Command("git", "push", "origin", "HEAD:refs/heads/"+branch)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git push failed: %s: %w", strings.TrimSpace(string(out)), err)
	}

	return nil
}

// trunkBranchFromEnv resolves the branch to write state to. Push events check
// out in detached HEAD, so the branch is taken from GITHUB_REF when present,
// falling back to "main".
func trunkBranchFromEnv() string {
	ref := os.Getenv("GITHUB_REF")
	if strings.HasPrefix(ref, "refs/heads/") {
		return strings.TrimPrefix(ref, "refs/heads/")
	}
	if ref != "" {
		return ref
	}
	return "main"
}

// isExternalDeploy checks if a deploy is an external deploy (from satellite repo)
func (f *Finalizer) isExternalDeploy(name string) bool {
	for _, ext := range f.cicdFile.Config.External {
		for _, d := range ext.Deploys {
			if d.Name == name {
				return true
			}
		}
	}
	return false
}

// getExternalDeployRepo returns the repo name for an external deploy
func (f *Finalizer) getExternalDeployRepo(name string) string {
	for _, ext := range f.cicdFile.Config.External {
		for _, d := range ext.Deploys {
			if d.Name == name {
				return ext.Repo
			}
		}
	}
	return ""
}

// updateExternalDeployState updates the state for an external deploy
func (f *Finalizer) updateExternalDeployState(name, timestamp string) {
	// For external deploys, get SHA from the source environment's external state
	// (the satellite notified us with this SHA via external-update)
	sha := f.getExternalDeploySHA(name)
	if sha == "" {
		return
	}

	if f.cicdFile.State[f.targetEnv] == nil {
		f.cicdFile.State[f.targetEnv] = &config.EnvState{}
	}
	if f.cicdFile.State[f.targetEnv].External == nil {
		f.cicdFile.State[f.targetEnv].External = make(map[string]*config.ExternalDeployState)
	}
	if f.cicdFile.State[f.targetEnv].External[name] == nil {
		f.cicdFile.State[f.targetEnv].External[name] = &config.ExternalDeployState{}
	}

	es := f.cicdFile.State[f.targetEnv].External[name]
	es.Repo = f.getExternalDeployRepo(name)
	es.SHA = sha
	// Carry the satellite-reported version forward alongside the SHA so the
	// external deployable's per-env state records which version is live, in
	// parity with internal per-deploy version tracking. Empty version (older
	// satellites that report SHA only) leaves the prior value untouched.
	if version := f.getExternalDeployVersion(name); version != "" {
		es.Version = version
	}
	es.DeployedAt = timestamp
	es.DeployedBy = f.actor
}

// getExternalDeployVersion retrieves the version for an external deploy from
// the source environment state (mirrors getExternalDeploySHA).
func (f *Finalizer) getExternalDeployVersion(name string) string {
	if f.promotionResult == nil || len(f.promotionResult.Promotions) == 0 {
		return ""
	}

	sourceEnv := f.promotionResult.Promotions[0].SourceEnv

	if state := f.cicdFile.State[sourceEnv]; state != nil {
		if es := state.External[name]; es != nil {
			return es.Version
		}
	}
	return ""
}

// getExternalDeploySHA retrieves the SHA for an external deploy from the source environment state
func (f *Finalizer) getExternalDeploySHA(name string) string {
	if f.promotionResult == nil || len(f.promotionResult.Promotions) == 0 {
		return ""
	}

	// Get source environment (first promotion's source)
	sourceEnv := f.promotionResult.Promotions[0].SourceEnv

	// Look up the external deploy's SHA in the source environment
	if state := f.cicdFile.State[sourceEnv]; state != nil {
		if es := state.External[name]; es != nil {
			return es.SHA
		}
	}
	return ""
}
