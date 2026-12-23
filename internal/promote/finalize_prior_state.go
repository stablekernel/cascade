package promote

import (
	"fmt"

	"github.com/stablekernel/cascade/internal/config"
	"gopkg.in/yaml.v3"
)

// priorStateSnapshot captures the destination state a finalization validated
// before mutating it: the canonical serialized state of every environment the
// loaded manifest recorded (plus the release markers and the latest-release
// record), taken BEFORE updateState applies the promotion. It is the validated
// prior state the state-write merge checks each fetched trunk snapshot against.
//
// Why it exists: the state write is an optimistic-lock read-modify-write whose
// mutation closure re-applies this finalizer's owned state onto whatever trunk
// bytes every attempt fetches — the first fetch and every 409/transient retry
// alike. Re-applying in-memory state blindly would clobber a concurrent
// writer's committed change to a destination this promotion is about to
// advance, overwriting the revision the environment moved to with the
// preflight-time stale one. The snapshot makes the merge prove its base: a
// destination is overlaid only when the fetched trunk bytes still record the
// validated prior state, and any destination that moved is refused outright —
// no overwrite, and a rejection a retry cannot hide.
//
// The snapshot is captured from the state the finalizer loaded at
// construction — the same bytes every validation (handshake, plan snapshots,
// pair parity) proved — never from another read and never from the
// already-mutated in-memory copy: WriteConfig runs after updateState, and a
// second read could observe different bytes than the validated load.
type priorStateSnapshot struct {
	// envs maps environment name to the canonical YAML of the env's state as
	// validated ("null\n" when the env had no recorded state, an absent leaf
	// included). Captured for every recorded env of the scope this finalizer
	// writes: the flat state map for a single-component finalization, the
	// component's own state.components.<component> subtree for a
	// component-scoped one.
	envs map[string]string
}

// marshalEnvStateYAML renders an env state (nil included) canonically so two
// snapshots of the same typed value compare equal regardless of key order.
// An empty row is canonicalized to absence: the parsers seed declared
// environments with zero rows, and a parsed-absent leaf must compare equal
// to an absent fetched row on both sides of every remote comparison.
func marshalEnvStateYAML(st *config.EnvState) string {
	if st == nil {
		return "null\n"
	}
	data, err := yaml.Marshal(st)
	if err != nil {
		// EnvState is a plain struct of YAML-serializable fields; failure is
		// not reachable in practice. Return a sentinel that can never equal a
		// fetched snapshot, so an unserializable value fails closed (refuse,
		// never overwrite).
		return "<unserializable>"
	}
	if s := string(data); s == "{}\n" {
		return "null\n"
	}
	return string(data)
}

// baselineEnv returns the validated prior state of one environment, "null\n"
// when the environment had no recorded state (including when it was absent
// from the manifest entirely — the snapshot must agree with an absent fetched
// row the same way).
func (s *priorStateSnapshot) baselineEnv(env string) string {
	if s == nil || s.envs == nil {
		return "null\n"
	}
	if v, ok := s.envs[env]; ok {
		return v
	}
	return "null\n"
}

// describeStateYAML summarizes a serialized env state for a refusal message:
// the recorded sha and version, or "no recorded state".
func describeStateYAML(raw string) string {
	var st config.EnvState
	if err := yaml.Unmarshal([]byte(raw), &st); err != nil || (st.SHA == "" && st.Version == "") {
		return "no recorded state"
	}
	if st.Version != "" {
		return fmt.Sprintf("sha %s version %q", st.SHA, st.Version)
	}
	return fmt.Sprintf("sha %s", st.SHA)
}

// requireUnchangedEnv refuses the merge when a destination the finalization
// will write has moved since its state was validated: the fetched trunk row
// must still record the validated prior state, or already record the state
// this finalization writes (its own previously committed write — a lost PUT
// response retried against trunk that already carries the target is an
// idempotent re-apply, never a conflict). The error names both sides so the
// operator can see exactly what raced the promotion.
func (s *priorStateSnapshot) requireUnchangedEnv(env string, fetched, target *config.EnvState) error {
	before := s.baselineEnv(env)
	now := marshalEnvStateYAML(fetched)
	after := marshalEnvStateYAML(target)
	if now == before || now == after {
		return nil
	}
	return fmt.Errorf(
		"concurrent change: environment %q moved on the remote after this promotion was validated (validated %s, remote now %s); refusing to overwrite recorded state — re-run preflight so the plan is computed against the current revisions",
		env, describeStateYAML(before), describeStateYAML(now))
}

// captureValidatedState snapshots the pre-promotion state this finalization
// validated: the canonical serialized state of every environment the loaded
// manifest recorded. It runs exactly once, at construction (NewFinalizerWithKey
// calls it right after the component overlay, before anything can mutate the
// in-memory copy), and derives its values from that loaded state only — never
// from a second disk read. A baseline inferred from another read is not the
// validated one: bytes on disk can move between construction and finalize,
// and proving fetched trunk against a baseline the validations never saw
// would silently bless an overwrite. For a component-scoped finalizer the
// baseline is the component's own recorded rows exactly as the
// construction-time load read them; a leaf absent at load stays absent in
// the snapshot, so a remote comparison agrees with an absent fetched leaf
// the same way.
func (f *Finalizer) captureValidatedState(compState map[string]*config.EnvState) {
	if f.validatedState != nil {
		return
	}
	snap := &priorStateSnapshot{envs: map[string]string{}}
	f.validatedState = snap
	if f.component != "" {
		for env, st := range compState {
			snap.envs[env] = marshalEnvStateYAML(st)
		}
		return
	}
	for env, st := range f.cicdFile.State {
		snap.envs[env] = marshalEnvStateYAML(st)
	}
}

// destinationChanged reports whether this finalization's in-memory mutation
// actually changed an environment's state relative to the validated prior
// state. Only changed destinations are proven deltas: a destination the
// promotion failed, held, or never touched is identical to its baseline and
// must not be overlaid onto the remote (its fetched row — moved or not — is
// not ours to write). The proven-delta filter is deploy-only protocol
// behavior: a finalizer whose plan is not deploy-only reports changed
// unconditionally, so release-enabled persistence semantics stay exactly as
// established, and so does a finalizer with no captured baseline (not built
// through NewFinalizer).
func (f *Finalizer) destinationChanged(env string) bool {
	if f.validatedState == nil || !f.isDeployOnlyPlan() {
		return true
	}
	return marshalEnvStateYAML(f.cicdFile.State[env]) != f.validatedState.baselineEnv(env)
}

// validateFetchedFlatState refuses the flat merge when any destination the
// finalization will write has moved on the freshly fetched trunk bytes: every
// proven-changed destination must still record the validated prior state.
// Destinations the finalization does not write (unrelated envs and markers)
// are not validated — they are preserved verbatim by the merge. Deploy-only
// protocol behavior only: release-enabled plans keep their established
// persistence semantics, in which the publish overlays the latest-release
// record and the release and prerelease markers unconditionally.
func (f *Finalizer) validateFetchedFlatState(into *config.CICDFile) error {
	if f.promotionResult == nil || f.validatedState == nil || !f.isDeployOnlyPlan() {
		return nil
	}
	for _, promo := range f.promotionResult.Promotions {
		env := promo.Environment
		if env == "" || !f.destinationChanged(env) {
			continue
		}
		if err := f.validatedState.requireUnchangedEnv(env, into.State[env], f.cicdFile.State[env]); err != nil {
			return err
		}
	}
	return nil
}

// validateFetchedComponentState refuses the component-scoped merge when any
// component leaf the finalization will write has moved on the freshly fetched
// trunk bytes. Reads the fetched bytes through the same component-scoped
// readers the write path uses, so validation and write always address the
// same nodes; sibling components are not validated and survive verbatim.
// Deploy-only protocol behavior only; the caller does not invoke it for
// release-enabled plans, which keep their established write semantics.
func (f *Finalizer) validateFetchedComponentState(current []byte, key string, writes []config.StateWrite) error {
	if f.validatedState == nil || !f.isDeployOnlyPlan() {
		return nil
	}
	var envWrites []config.StateWrite
	for i := range writes {
		if writes[i].Env != "" {
			envWrites = append(envWrites, writes[i])
		}
	}
	if len(envWrites) == 0 {
		return nil
	}
	compState, err := config.ReadComponentState(current, key, f.component)
	if err != nil {
		return fmt.Errorf("reading fetched component state for validation: %w", err)
	}
	for _, w := range envWrites {
		var fetched *config.EnvState
		if compState != nil {
			fetched = compState[w.Env]
		}
		if err := f.validatedState.requireUnchangedEnv(w.Env, fetched, w.State); err != nil {
			return err
		}
	}
	return nil
}
