package harness

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Transition negatives for scenario 76's release-absence, pointer-ownership
// and sibling-preservation assertions. The control proves the scenario's state
// expectations hold on the shape the component finalize actually persists;
// each negative then derives from that same faithful reload with exactly one
// change and must be rejected, with every reported error naming the state key
// the mutation violates. Everything runs the production AssertState over the
// production fresh-reload parsers — no synthetic assertion code, and the
// pointer identity always comes from a real manifest reload, never from a tag
// or a hand-built substitute.

// The reload manifests below use the commit aliases' literal SHAs so the
// scenario's sha expectations (which resolve commit1/2/3) match. Per-step
// pre/post pairs model what the fresh reload saw before and after each
// transition: pre feeds the `unchanged` comparisons, post the exact rows.
const (
	shaC1 = "1111111111111111111111111111111111111111"
	shaC2 = "2222222222222222222222222222222222222222"
	shaC3 = "3333333333333333333333333333333333333333"

	// postChartPromote1: chart dev→test (chart.test at commit2), prod untouched.
	postChartPromote1 = `ci:
  state:
    components:
      app:
        dev: {sha: ` + shaC1 + `, version: app-0.1.0-rc.0}
      chart:
        dev: {sha: ` + shaC2 + `, version: chart-0.1.0-rc.0}
        test: {sha: ` + shaC2 + `, version: chart-0.1.0-rc.0, deploys: {chart: {sha: ` + shaC2 + `}}}
`

	// postChartPromote2: chart.test advances to commit3, prod receives test's
	// PRIOR revision (commit2) — the per-hop contract.
	postChartPromote2 = `ci:
  state:
    components:
      app:
        dev: {sha: ` + shaC1 + `, version: app-0.1.0-rc.0}
      chart:
        dev: {sha: ` + shaC2 + `, version: chart-0.1.0-rc.0}
        test: {sha: ` + shaC3 + `, version: chart-0.1.0-rc.0, deploys: {chart: {sha: ` + shaC3 + `}}}
        prod: {sha: ` + shaC2 + `, version: chart-0.1.0-rc.0, deploys: {chart: {sha: ` + shaC2 + `}}}
`

	// postAppPublish: app's publish transition — test hop, release marker
	// (RC stripped), prod, and app's own latest_release pointer. Chart's
	// disabled subtree untouched, no chart release row, no chart pointer.
	postAppPublish = `ci:
  state:
    components:
      app:
        dev: {sha: ` + shaC1 + `, version: app-0.1.0-rc.0}
        test: {sha: ` + shaC1 + `, version: app-0.1.0-rc.0}
        release: {sha: ` + shaC1 + `, version: app-0.1.0}
        prod: {sha: ` + shaC1 + `, version: app-0.1.0, deploys: {app: {sha: ` + shaC1 + `}}}
      chart:
        dev: {sha: ` + shaC2 + `, version: chart-0.1.0-rc.0}
        test: {sha: ` + shaC3 + `, version: chart-0.1.0-rc.0, deploys: {chart: {sha: ` + shaC3 + `}}}
        prod: {sha: ` + shaC2 + `, version: chart-0.1.0-rc.0, deploys: {chart: {sha: ` + shaC2 + `}}}
  latest_release:
    components:
      app:
        version: app-0.1.0
        sha: ` + shaC1 + `
`
)

// recordScratchReload mirrors the runner's fresh reload: parse the manifest's
// component state and per-component latest_release and record each under its
// composite key, exactly what syncStateFromGitea does before asserting.
func recordScratchReload(ctx *ExecutionContext, manifest string) {
	compRows, err := parseComponentStates(manifest, "ci")
	if err == nil {
		for comp, envs := range compRows {
			for env, st := range envs {
				key := componentStateKey(comp, env)
				ctx.RecordState(key, st.SHA, st.Version)
				for dep, ds := range st.Deploys {
					ctx.RecordDeployState(key, dep, ds.SHA)
				}
			}
		}
	}
	if latest, err := parseComponentLatestReleases(manifest, "ci"); err == nil {
		for comp, lr := range latest {
			if lr.Version == "" && lr.SHA == "" {
				continue
			}
			ctx.RecordState(componentStateKey(comp, latestReleaseEnvKey), lr.SHA, lr.Version)
		}
	}
}

// scenario76TransitionLoads proves the scenario file parses and its expect
// blocks carry the subjects under test: scoped release rows, the per-component
// pointer rows and the app-dev sibling preservation.
func TestScenario76TransitionLoads(t *testing.T) {
	raw, err := os.ReadFile("../scenarios/76-component-promote-release-disabled.yaml")
	require.NoError(t, err)
	sc, err := ParseMultiStepScenario(raw)
	require.NoError(t, err)
	require.NoError(t, (&Runner{ctx: NewExecutionContext(), t: t}).ValidateScenario(sc))

	var chartPromotes, appPublish int
	for i := range sc.Steps {
		e := sc.Steps[i].Expect
		if e == nil {
			continue
		}
		if sc.Steps[i].Name == "Promote app from dev to prod with release management" {
			appPublish++
			assert.Equal(t, "app-0.1.0", e.State["app-release-pointer"].Version, "the pointer assertion pins app's stripped version")
			assert.Equal(t, latestReleaseEnvKey, e.State["app-release-pointer"].Env)
			assert.True(t, e.State["chart-release-pointer"].Wiped, "chart must assert pointer absence")
			assert.True(t, e.State["app-dev"].Unchanged, "app's existing dev leaf must be preserved")
			assert.Equal(t, "app-0.1.0", e.State["app-release"].Version, "app's release-marker row asserts the stripped version")
		}
		if sc.Steps[i].Action == "promote" && sc.Steps[i].Name != "Promote app from dev to prod with release management" {
			chartPromotes++
			if e.State != nil {
				assert.True(t, e.State["chart-release"].Wiped, "each chart promote asserts no chart release-marker row")
				assert.True(t, e.State["app-dev"].Unchanged, "each chart promote asserts app-dev preservation")
			}
		}
	}
	assert.Equal(t, 2, chartPromotes)
	assert.Equal(t, 1, appPublish)
}

// contextFor builds an execution context the fresh reload would produce.
func transitionContextFor(t *testing.T, manifest string) *ExecutionContext {
	t.Helper()
	ctx := NewExecutionContext()
	ctx.RecordCommit("commit1", shaC1)
	ctx.RecordCommit("commit2", shaC2)
	ctx.RecordCommit("commit3", shaC3)
	recordScratchReload(ctx, manifest)
	return ctx
}

// assertStepStateOnly runs the state half of an expect block, the axis the
// transition negatives target (logs/tags need a live harness).
func assertStepStateOnly(expect *StepExpect, ctx, pre *ExecutionContext) []error {
	var errs []error
	for key, se := range expect.State {
		lookupKey := key
		if se.Component != "" {
			env := se.Env
			if env == "" {
				env = key
			}
			lookupKey = componentStateKey(se.Component, env)
		}
		errs = append(errs, AssertState(ctx, pre, lookupKey, se)...)
	}
	return errs
}

// TestScenario76Transition_FaithfulReloadPasses is the control: the
// chart-promote and app-publish state assertions hold on the real persisted
// shapes, with each step's pre context populated from the reload the runner
// would snapshot before the step.
func TestScenario76Transition_FaithfulReloadPasses(t *testing.T) {
	raw, err := os.ReadFile("../scenarios/76-component-promote-release-disabled.yaml")
	require.NoError(t, err)
	sc, err := ParseMultiStepScenario(raw)
	require.NoError(t, err)

	preAfter := map[string]string{
		"Promote chart dev to test without release management":   postChartPromote1,
		"Promote chart again: each hop deploys its own revision": postChartPromote1,
		"Promote app from dev to prod with release management":   postChartPromote2,
	}
	post := map[string]string{
		"Promote chart dev to test without release management":   postChartPromote1,
		"Promote chart again: each hop deploys its own revision": postChartPromote2,
		"Promote app from dev to prod with release management":   postAppPublish,
	}
	for i := range sc.Steps {
		name := sc.Steps[i].Name
		if sc.Steps[i].Expect == nil || post[name] == "" {
			continue
		}
		preCtx := transitionContextFor(t, preAfter[name])
		postCtx := transitionContextFor(t, post[name])
		errs := assertStepStateOnly(sc.Steps[i].Expect, postCtx, preCtx)
		assert.Empty(t, errs, "%s must pass on the faithful reload: %v", name, errs)
	}
}

// TestScenario76Transition_NegativesRejected derives every negative from a
// faithful reload that already passes, applies exactly one change, and requires
// the production assertions to reject it with an error naming the violated
// state key.
func TestScenario76Transition_NegativesRejected(t *testing.T) {
	raw, err := os.ReadFile("../scenarios/76-component-promote-release-disabled.yaml")
	require.NoError(t, err)
	sc, err := ParseMultiStepScenario(raw)
	require.NoError(t, err)

	byName := map[string]*StepExpect{}
	for i := range sc.Steps {
		if sc.Steps[i].Expect != nil {
			byName[sc.Steps[i].Name] = sc.Steps[i].Expect
		}
	}
	appPublishStep := "Promote app from dev to prod with release management"
	require.NotNil(t, byName[appPublishStep])

	// The faithful reload each promote step compares against, and the snapshot
	// the step's pre context reads. The control loop below proves both halves
	// pass unmutated before any negative is derived from them.
	faithful := map[string]string{
		"Promote chart dev to test without release management":   postChartPromote1,
		"Promote chart again: each hop deploys its own revision": postChartPromote2,
		appPublishStep: postAppPublish,
	}
	pre := map[string]string{
		"Promote chart dev to test without release management":   postChartPromote1,
		"Promote chart again: each hop deploys its own revision": postChartPromote1,
		appPublishStep: postChartPromote2,
	}
	for name, manifest := range faithful {
		errs := assertStepStateOnly(byName[name], transitionContextFor(t, manifest), transitionContextFor(t, pre[name]))
		require.Empty(t, errs, "the faithful reload must pass before it is mutated: %s: %v", name, errs)
	}

	// mutate applies one textual change to a faithful manifest and fails the
	// test if the change did not land, so every negative below provably differs
	// from a passing reload by that one change alone.
	mutate := func(step, old, replacement string) string {
		require.Contains(t, faithful[step], old, "the faithful manifest must contain the mutated text")
		changed := strings.Replace(faithful[step], old, replacement, 1)
		require.NotEqual(t, faithful[step], changed, "the single mutation must change the manifest")
		return changed
	}

	negatives := []struct {
		name    string
		step    string
		wantKey string
		apply   func() string
	}{
		{
			// A release-marker row for a component whose release management is
			// disabled must be refused: the step asserts the row stays wiped.
			name:    "stray chart release row rejected",
			step:    "Promote chart dev to test without release management",
			wantKey: "state[components/chart/release]",
			apply: func() string {
				step := "Promote chart dev to test without release management"
				test := "        test: {sha: " + shaC2 + ", version: chart-0.1.0-rc.0, deploys: {chart: {sha: " + shaC2 + "}}}"
				return mutate(step, test, test+"\n        release: {sha: "+shaC2+", version: chart-0.1.0-rc.0}")
			},
		},
		{
			// The publish step must not silently accept a missing dev leaf: the
			// sibling row it promises to preserve is gone.
			name:    "deleted app dev row rejected",
			step:    appPublishStep,
			wantKey: "state[components/app/dev]",
			apply: func() string {
				return mutate(appPublishStep, "\n        dev: {sha: "+shaC1+", version: app-0.1.0-rc.0}", "")
			},
		},
		{
			// The test hop the publish crossed must be recorded; without the row
			// the transition cannot be audited.
			name:    "deleted app test row rejected",
			step:    appPublishStep,
			wantKey: "state[components/app/test]",
			apply: func() string {
				return mutate(appPublishStep, "\n        test: {sha: "+shaC1+", version: app-0.1.0-rc.0}", "")
			},
		},
		{
			// The release marker with the RC stripped must be recorded; without
			// the row the publish leaves no trace of what it released.
			name:    "deleted app release row rejected",
			step:    appPublishStep,
			wantKey: "state[components/app/release]",
			apply: func() string {
				return mutate(appPublishStep, "\n        release: {sha: "+shaC1+", version: app-0.1.0}", "")
			},
		},
		{
			// A latest_release pointer under the disabled component must be
			// refused: chart never publishes, so it must never own a pointer.
			name:    "chart-owned latest_release pointer rejected",
			step:    appPublishStep,
			wantKey: "state[components/chart/latest_release]",
			apply: func() string {
				app := "        version: app-0.1.0\n        sha: " + shaC1
				return mutate(appPublishStep, app,
					app+"\n      chart:\n        version: chart-0.1.0-rc.0\n        sha: "+shaC2)
			},
		},
		{
			// A publish without its own latest_release pointer must be refused:
			// the record the publish exists to write is missing.
			name:    "missing app latest_release pointer rejected",
			step:    appPublishStep,
			wantKey: "state[components/app/latest_release]",
			apply: func() string {
				return mutate(appPublishStep,
					"\n  latest_release:\n    components:\n      app:\n        version: app-0.1.0\n        sha: "+shaC1+"\n", "")
			},
		},
		{
			// The per-hop deploy contract: the second promotion must advance
			// chart's test leaf deploy to the new dev revision; a stale deploy
			// row means the hop did not run its own revision.
			name:    "stale chart test deploy row rejected",
			step:    "Promote chart again: each hop deploys its own revision",
			wantKey: "state[components/chart/test].deploys[chart]",
			apply: func() string {
				step := "Promote chart again: each hop deploys its own revision"
				test := "        test: {sha: " + shaC3 + ", version: chart-0.1.0-rc.0, deploys: {chart: {sha: " + shaC3 + "}}}"
				stale := "        test: {sha: " + shaC3 + ", version: chart-0.1.0-rc.0, deploys: {chart: {sha: " + shaC2 + "}}}"
				return mutate(step, test, stale)
			},
		},
	}

	for _, tc := range negatives {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			postCtx := transitionContextFor(t, tc.apply())
			errs := assertStepStateOnly(byName[tc.step], postCtx, transitionContextFor(t, pre[tc.step]))
			require.NotEmpty(t, errs, "the mutation must be rejected")
			for _, e := range errs {
				require.Contains(t, e.Error(), tc.wantKey,
					"every error must name the state key the mutation violates; got %v", errs)
			}
			t.Logf("rejected: %d error(s), first: %v", len(errs), errs[0])
		})
	}
}
