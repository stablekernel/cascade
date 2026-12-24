package harness

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAssertStateMatches(t *testing.T) {
	t.Run("state matches expectations", func(t *testing.T) {
		ctx := NewExecutionContext()
		ctx.RecordCommit("commit1", "abc123")
		ctx.RecordState("dev", "abc123", "v0.1.0-rc.0")

		expected := map[string]*StateExpect{
			"dev": {
				SHA:     "commit1",
				Version: "v0.1.0-rc.0",
			},
		}

		// Should pass - state matches
		mt := &mockT{}
		AssertStateMatches(mt, ctx, expected)
		assert.False(t, mt.failed, "assertion should pass")
	})

	t.Run("version mismatch", func(t *testing.T) {
		ctx := NewExecutionContext()
		ctx.RecordState("dev", "abc123", "v0.1.0-rc.0")

		expected := map[string]*StateExpect{
			"dev": {
				Version: "v0.2.0-rc.0",
			},
		}

		// Should fail - version mismatch
		mt := &mockT{}
		AssertStateMatches(mt, ctx, expected)
		assert.True(t, mt.failed, "assertion should fail")
		assert.Contains(t, mt.errors[0], "version")
	})

	t.Run("wiped state", func(t *testing.T) {
		ctx := NewExecutionContext()
		// State should be empty for "prerelease" env

		expected := map[string]*StateExpect{
			"prerelease": {
				Wiped: true,
			},
		}

		// Should pass - state is wiped
		mt := &mockT{}
		AssertStateMatches(mt, ctx, expected)
		assert.False(t, mt.failed, "assertion should pass")
	})

	t.Run("state not wiped when expected", func(t *testing.T) {
		ctx := NewExecutionContext()
		ctx.RecordState("dev", "abc123", "v0.1.0-rc.0")

		expected := map[string]*StateExpect{
			"dev": {
				Wiped: true,
			},
		}

		// Should fail - state exists but should be wiped
		mt := &mockT{}
		AssertStateMatches(mt, ctx, expected)
		assert.True(t, mt.failed, "assertion should fail")
		assert.Contains(t, mt.errors[0], "wiped")
	})

	t.Run("deploy state matches", func(t *testing.T) {
		ctx := NewExecutionContext()
		ctx.RecordCommit("commit1", "abc123")
		ctx.RecordState("dev", "abc123", "v0.1.0-rc.0")
		ctx.RecordDeployState("dev", "cdk", "abc123")

		expected := map[string]*StateExpect{
			"dev": {
				Deploys: map[string]*DeployExpect{
					"cdk": {
						SHA: "commit1",
					},
				},
			},
		}

		// Should pass - deploy state matches
		mt := &mockT{}
		AssertStateMatches(mt, ctx, expected)
		assert.False(t, mt.failed, "assertion should pass")
	})
}

func TestAssertJobsRan(t *testing.T) {
	t.Run("jobs match expectations", func(t *testing.T) {
		runResult := &WorkflowRunResult{
			Jobs: map[string]string{
				"build-app":    "success",
				"build-worker": "skipped",
				"deploy-cdk":   "success",
			},
		}

		expected := map[string]string{
			"build-app":    "success",
			"build-worker": "skipped",
		}

		// Should pass
		mt := &mockT{}
		AssertJobsRan(mt, runResult, expected)
		assert.False(t, mt.failed, "assertion should pass")
	})

	t.Run("job conclusion mismatch", func(t *testing.T) {
		runResult := &WorkflowRunResult{
			Jobs: map[string]string{
				"build-app": "success",
			},
		}

		expected := map[string]string{
			"build-app": "failure",
		}

		// Should fail - wrong conclusion
		mt := &mockT{}
		AssertJobsRan(mt, runResult, expected)
		assert.True(t, mt.failed, "assertion should fail")
		assert.Contains(t, mt.errors[0], "build-app")
	})

	t.Run("job not found", func(t *testing.T) {
		runResult := &WorkflowRunResult{
			Jobs: map[string]string{
				"build-app": "success",
			},
		}

		expected := map[string]string{
			"build-worker": "success",
		}

		// Should fail - job not found
		mt := &mockT{}
		AssertJobsRan(mt, runResult, expected)
		assert.True(t, mt.failed, "assertion should fail")
		assert.Contains(t, mt.errors[0], "not found")
	})
}

func TestAssertTagsExist(t *testing.T) {
	t.Run("tags exist as expected", func(t *testing.T) {
		ctx := NewExecutionContext()
		ctx.RecordTag("v0.1.0-rc.0", true)
		ctx.RecordTag("v0.1.0-rc.1", true)
		ctx.RecordTag("v0.1.0", false) // deleted

		expected := &TagsExpect{
			Exist:   []string{"v0.1.0-rc.0", "v0.1.0-rc.1"},
			Deleted: []string{"v0.1.0"},
		}

		// Should pass
		mt := &mockT{}
		AssertTagsExist(mt, ctx, expected)
		assert.False(t, mt.failed, "assertion should pass")
	})

	t.Run("tag should exist but doesn't", func(t *testing.T) {
		ctx := NewExecutionContext()
		ctx.RecordTag("v0.1.0-rc.0", true)

		expected := &TagsExpect{
			Exist: []string{"v0.1.0"},
		}

		// Should fail - tag should exist but doesn't
		mt := &mockT{}
		AssertTagsExist(mt, ctx, expected)
		assert.True(t, mt.failed, "assertion should fail")
		assert.Contains(t, mt.errors[0], "v0.1.0")
	})

	t.Run("tag should be deleted but exists", func(t *testing.T) {
		ctx := NewExecutionContext()
		ctx.RecordTag("v0.1.0-rc.0", true)

		expected := &TagsExpect{
			Deleted: []string{"v0.1.0-rc.0"},
		}

		// Should fail - tag should be deleted but exists
		mt := &mockT{}
		AssertTagsExist(mt, ctx, expected)
		assert.True(t, mt.failed, "assertion should fail")
		assert.Contains(t, mt.errors[0], "deleted")
	})
}

func TestAssertReleases(t *testing.T) {
	t.Run("releases match expectations", func(t *testing.T) {
		ctx := NewExecutionContext()
		ctx.RecordRelease(&ReleaseInfo{
			Tag:        "v0.1.0",
			Prerelease: false,
			Draft:      false,
			Latest:     true,
		})

		expected := []ReleaseExpectStep{
			{
				Tag:        "v0.1.0",
				Prerelease: false,
				Latest:     true,
			},
		}

		// Should pass
		mt := &mockT{}
		AssertReleases(mt, ctx, expected)
		assert.False(t, mt.failed, "assertion should pass")
	})

	t.Run("prerelease flag mismatch", func(t *testing.T) {
		ctx := NewExecutionContext()
		ctx.RecordRelease(&ReleaseInfo{
			Tag:        "v0.1.0-rc.0",
			Prerelease: true,
			Draft:      true,
		})

		expected := []ReleaseExpectStep{
			{
				Tag:        "v0.1.0-rc.0",
				Prerelease: false, // Expecting false but actual is true
			},
		}

		// Should fail
		mt := &mockT{}
		AssertReleases(mt, ctx, expected)
		assert.True(t, mt.failed, "assertion should fail")
		assert.Contains(t, mt.errors[0], "prerelease")
	})

	t.Run("draft flag mismatch", func(t *testing.T) {
		ctx := NewExecutionContext()
		ctx.RecordRelease(&ReleaseInfo{
			Tag:        "v0.1.0-rc.0",
			Prerelease: true,
			Draft:      false,
		})

		expected := []ReleaseExpectStep{
			{
				Tag:        "v0.1.0-rc.0",
				Prerelease: true, // Match the actual value
				Draft:      true, // Expecting true but actual is false
			},
		}

		// Should fail
		mt := &mockT{}
		AssertReleases(mt, ctx, expected)
		assert.True(t, mt.failed, "assertion should fail")
		assert.Contains(t, mt.errors[0], "draft")
	})

	t.Run("release should be deleted", func(t *testing.T) {
		ctx := NewExecutionContext()
		// No release recorded

		expected := []ReleaseExpectStep{
			{
				Tag:     "v0.1.0-rc.0",
				Deleted: true,
			},
		}

		// Should pass - release is deleted
		mt := &mockT{}
		AssertReleases(mt, ctx, expected)
		assert.False(t, mt.failed, "assertion should pass")
	})

	t.Run("release exists but should be deleted", func(t *testing.T) {
		ctx := NewExecutionContext()
		ctx.RecordRelease(&ReleaseInfo{
			Tag: "v0.1.0-rc.0",
		})

		expected := []ReleaseExpectStep{
			{
				Tag:     "v0.1.0-rc.0",
				Deleted: true,
			},
		}

		// Should fail
		mt := &mockT{}
		AssertReleases(mt, ctx, expected)
		assert.True(t, mt.failed, "assertion should fail")
		assert.Contains(t, mt.errors[0], "deleted")
	})

	t.Run("release not found", func(t *testing.T) {
		ctx := NewExecutionContext()
		// No release recorded

		expected := []ReleaseExpectStep{
			{
				Tag: "v0.1.0",
			},
		}

		// Should fail
		mt := &mockT{}
		AssertReleases(mt, ctx, expected)
		assert.True(t, mt.failed, "assertion should fail")
		assert.Contains(t, mt.errors[0], "not found")
	})
}

func TestAssertPreflight(t *testing.T) {
	t.Run("preflight matches expectations", func(t *testing.T) {
		runResult := &WorkflowRunResult{
			Preflight: &PreflightResult{
				HasBreaking: true,
				CanProceed:  false,
				SourceEnv:   "dev",
				TargetEnv:   "prod",
			},
		}

		expected := &PreflightExpect{
			HasBreaking: true,
			CanProceed:  false,
			SourceEnv:   "dev",
			TargetEnv:   "prod",
		}

		// Should pass
		mt := &mockT{}
		AssertPreflight(mt, runResult, expected)
		assert.False(t, mt.failed, "assertion should pass")
	})

	t.Run("has_breaking mismatch", func(t *testing.T) {
		runResult := &WorkflowRunResult{
			Preflight: &PreflightResult{
				HasBreaking: false,
			},
		}

		expected := &PreflightExpect{
			HasBreaking: true,
		}

		// Should fail
		mt := &mockT{}
		AssertPreflight(mt, runResult, expected)
		assert.True(t, mt.failed, "assertion should fail")
		assert.Contains(t, mt.errors[0], "has_breaking")
	})

	t.Run("can_proceed mismatch", func(t *testing.T) {
		runResult := &WorkflowRunResult{
			Preflight: &PreflightResult{
				CanProceed: true,
			},
		}

		expected := &PreflightExpect{
			CanProceed: false,
		}

		// Should fail
		mt := &mockT{}
		AssertPreflight(mt, runResult, expected)
		assert.True(t, mt.failed, "assertion should fail")
		assert.Contains(t, mt.errors[0], "can_proceed")
	})
}

// mockT is a mock testing.T for testing assertion functions
type mockT struct {
	failed bool
	errors []string
}

func (m *mockT) Errorf(format string, args ...interface{}) {
	m.failed = true
	m.errors = append(m.errors, fmt.Sprintf(format, args...))
}

func (m *mockT) Helper() {}

var _ testingT = (*testing.T)(nil)
var _ testingT = (*mockT)(nil)

func TestAssertRollbackSource(t *testing.T) {
	t.Run("marker present passes", func(t *testing.T) {
		logs := "some output\nrollback resolved from previous-ring\nmore output\n"
		mt := &mockT{}
		err := assertRollbackSource(mt, logs, "previous-ring")
		assert.NoError(t, err)
		assert.False(t, mt.failed)
	})

	t.Run("marker absent fails", func(t *testing.T) {
		logs := "some output\nrollback resolved from state\nmore output\n"
		mt := &mockT{}
		err := assertRollbackSource(mt, logs, "previous-ring")
		assert.Error(t, err)
		assert.True(t, mt.failed)
		assert.Contains(t, mt.errors[0], "previous-ring")
	})

	t.Run("state source marker", func(t *testing.T) {
		logs := "pre\nrollback resolved from state\npost\n"
		mt := &mockT{}
		err := assertRollbackSource(mt, logs, "state")
		assert.NoError(t, err)
		assert.False(t, mt.failed)
	})

	t.Run("git-history source marker", func(t *testing.T) {
		logs := "pre\nrollback resolved from git-history\npost\n"
		mt := &mockT{}
		err := assertRollbackSource(mt, logs, "git-history")
		assert.NoError(t, err)
		assert.False(t, mt.failed)
	})

	t.Run("wrong source in logs fails", func(t *testing.T) {
		logs := "rollback resolved from git-history\n"
		mt := &mockT{}
		err := assertRollbackSource(mt, logs, "state")
		assert.Error(t, err)
		assert.True(t, mt.failed)
		assert.Contains(t, mt.errors[0], "state")
	})
}

// TestAssertState_ZeroExpectationIsError proves a StateExpect that asserts
// nothing is rejected. component and env only select which state leaf to read,
// so a block carrying nothing else compared a zero value against a zero value
// and always passed. wiped and unchanged are real assertions and must still be
// accepted.
func TestAssertState_ZeroExpectationIsError(t *testing.T) {
	tests := []struct {
		name    string
		expect  *StateExpect
		wantErr bool
	}{
		{"wholly empty", &StateExpect{}, true},
		{"selectors only", &StateExpect{Component: "web", Env: "dev"}, true},
		{"component selector only", &StateExpect{Component: "web"}, true},
		{"env selector only", &StateExpect{Env: "dev"}, true},
		{"empty deploys map", &StateExpect{Deploys: map[string]*DeployExpect{}}, true},
		{"empty patches slice", &StateExpect{Patches: []string{}}, true},
		{"version asserts", &StateExpect{Version: "v1.0.0"}, false},
		{"wiped asserts", &StateExpect{Wiped: true}, false},
		{"unchanged asserts", &StateExpect{Unchanged: true}, false},
		{"cleared asserts", &StateExpect{Cleared: []string{"ref"}}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := NewExecutionContext()
			ctx.RecordState("dev", "abc123", "v1.0.0")
			ctx.RecordState(componentStateKey("web", "dev"), "abc123", "v1.0.0")

			errs := AssertState(ctx, ctx, "dev", tt.expect)
			if tt.wantErr {
				require.NotEmpty(t, errs, "expected a zero-assertion error")
				assert.Contains(t, errs[0].Error(), "asserts nothing")
				return
			}
			for _, err := range errs {
				assert.NotContains(t, err.Error(), "asserts nothing")
			}
		})
	}
}

// TestAssertState_UnreadableStateIsError proves a failed authoritative read
// fails state-dependent assertions instead of letting absence or stale cache
// content satisfy them: a wiped expectation over unreadable data must not
// pass, and an unchanged comparison must not trust a flagged snapshot.
func TestAssertState_UnreadableStateIsError(t *testing.T) {
	t.Run("unreadable context fails every state expectation", func(t *testing.T) {
		ctx := NewExecutionContext()
		ctx.MarkStateUnreadable()
		for _, expect := range []*StateExpect{
			{Wiped: true},
			{SHA: "abc123"},
			{Unchanged: true},
		} {
			errs := AssertState(ctx, nil, "dev", expect)
			require.Len(t, errs, 1, "unreadable state must fail the expectation")
			assert.Contains(t, errs[0].Error(), "state read failed")
		}
	})

	t.Run("a later successful read re-enables assertions", func(t *testing.T) {
		ctx := NewExecutionContext()
		ctx.MarkStateUnreadable()
		ctx.ClearState()
		ctx.RecordState("dev", "abc123", "v1.0.0")
		errs := AssertState(ctx, nil, "dev", &StateExpect{SHA: "abc123"})
		assert.Empty(t, errs)
	})

	t.Run("an unreadable pre-state snapshot fails unchanged", func(t *testing.T) {
		ctx := NewExecutionContext()
		ctx.RecordState("dev", "abc123", "v1.0.0")
		pre := NewExecutionContext()
		pre.MarkStateUnreadable()
		errs := AssertState(ctx, pre, "dev", &StateExpect{Unchanged: true})
		require.Len(t, errs, 1)
		assert.Contains(t, errs[0].Error(), "state read failed")
	})

	t.Run("recovery with a real pre-step clone keeps current-only assertions live", func(t *testing.T) {
		// Scenario 51 shape: an orchestrate sync fails (rows dropped, context
		// poisoned), the runner then clones that poisoned context as the next
		// step's pre-state, and a successful fresh sync lifts the poison from
		// the live context. The fresh wiped and version assertions read only
		// current state, so the stale clone must not veto them; unchanged is
		// the one expectation that compares the snapshot and stays rejected.
		ctx := NewExecutionContext()
		ctx.RecordState("dev", "abc123", "v1.0.0")
		ctx.MarkStateUnreadable() // the failed orchestrate sync
		pre := ctx.Clone()        // the runner's pre-step clone, carrying the poison
		ctx.ClearState()          // a later fresh sync succeeds and lifts the poison
		ctx.RecordState("api-prod", "def456", "api-0.1.0")

		errs := AssertState(ctx, pre, "web-prod", &StateExpect{Wiped: true})
		assert.Empty(t, errs, "wiped reads fresh absence; the stale clone must not veto it")

		errs = AssertState(ctx, pre, "api-prod", &StateExpect{Version: "api-0.1.0"})
		assert.Empty(t, errs, "version reads fresh state; the stale clone must not veto it")

		ctx.RecordState("dev", "abc123", "v1.0.0")
		errs = AssertState(ctx, pre, "dev", &StateExpect{Unchanged: true})
		require.Len(t, errs, 1, "unchanged compares the poisoned snapshot and must stay rejected")
		assert.Contains(t, errs[0].Error(), "state read failed")
	})

	t.Run("the legacy matcher fails on unreadable state too", func(t *testing.T) {
		ctx := NewExecutionContext()
		ctx.MarkStateUnreadable()
		failures := 0
		assertState(counterT{inc: func() { failures++ }}, ctx, "dev", &StateExpect{Wiped: true})
		assert.Equal(t, 1, failures, "wiped must not pass over unreadable data")
	})
}

// counterT adapts a func into the testingT surface assertState needs.
type counterT struct {
	inc func()
}

func (c counterT) Errorf(format string, args ...interface{}) { c.inc() }
func (c counterT) Helper()                                   {}

// TestAssertState_UnknownEnvIsError proves a positive expectation against an env
// the scenario never produced fails loudly. A typo'd env name used to read back
// a zero EnvState, so only an expectation of "" could match it, and the step
// quietly asserted nothing about the env the author meant.
func TestAssertState_UnknownEnvIsError(t *testing.T) {
	ctx := NewExecutionContext()
	ctx.RecordState("dev", "abc123", "v1.0.0")

	errs := AssertState(ctx, ctx, "prd", &StateExpect{Version: "v1.0.0"})
	require.NotEmpty(t, errs)
	assert.Contains(t, errs[0].Error(), "prd")
	assert.Contains(t, errs[0].Error(), "no recorded state")
}

// TestAssertState_WipedToleratesAbsentEnv proves wiped does not require the env
// to exist: an env that was never created, or was wiped away entirely, is the
// exact condition wiped describes.
func TestAssertState_WipedToleratesAbsentEnv(t *testing.T) {
	ctx := NewExecutionContext()
	ctx.RecordState("dev", "abc123", "v1.0.0")

	errs := AssertState(ctx, ctx, "prerelease", &StateExpect{Wiped: true})
	assert.Empty(t, errs)
}

// TestAssertState_UnchangedFailsWhenEnvChanged proves unchanged still compares
// the pre-step state against the current one and reports a real change. The
// comparison moved out of the runner into AssertState, so this pins the
// semantics across that move.
func TestAssertState_UnchangedFailsWhenEnvChanged(t *testing.T) {
	preState := NewExecutionContext()
	preState.RecordState("prod", "abc123", "v1.0.0")

	ctx := NewExecutionContext()
	ctx.RecordState("prod", "def456", "v2.0.0")

	errs := AssertState(ctx, preState, "prod", &StateExpect{Unchanged: true})
	require.NotEmpty(t, errs)
	assert.Contains(t, errs[0].Error(), "prod")
	assert.Contains(t, errs[0].Error(), "expected unchanged")
	assert.Contains(t, errs[0].Error(), "abc123")
	assert.Contains(t, errs[0].Error(), "def456")
}

// TestAssertState_UnchangedToleratesAbsentEnv proves unchanged holds for an env
// that has no recorded state before or after the step. This is the legitimate
// "deploy dev, prove prod was not touched" shape, and it is genuinely falsifiable:
// had the step wrongly written prod, prod would gain state and this would fail.
// The env name itself is what makes the assertion meaningful, and that is checked
// at discovery against the scenario's declared environments, not here. Absence is
// a real subject for unchanged, so this must not grow a HasState requirement.
func TestAssertState_UnchangedToleratesAbsentEnv(t *testing.T) {
	preState := NewExecutionContext()
	preState.RecordState("dev", "abc123", "v1.0.0")

	ctx := NewExecutionContext()
	ctx.RecordState("dev", "def456", "v2.0.0")

	errs := AssertState(ctx, preState, "prod", &StateExpect{Unchanged: true})
	assert.Empty(t, errs)
}

// TestAssertState_UnchangedFailsWhenAbsentEnvGainsState proves the absent-env
// case above is falsifiable rather than vacuous: a step that wrongly writes the
// env turns the assertion red.
func TestAssertState_UnchangedFailsWhenAbsentEnvGainsState(t *testing.T) {
	preState := NewExecutionContext()

	ctx := NewExecutionContext()
	ctx.RecordState("prod", "def456", "v2.0.0")

	errs := AssertState(ctx, preState, "prod", &StateExpect{Unchanged: true})
	require.NotEmpty(t, errs)
	assert.Contains(t, errs[0].Error(), "expected unchanged")
}

// TestAssertState_UnchangedComparesRecords proves unchanged covers the per-deploy
// and per-build records, not just the environment's sha and version. The
// pre-step state comes from Clone, as it does in Runner.Run, so a clone that
// dropped these maps or shared them with the live context would fail here too.
func TestAssertState_UnchangedComparesRecords(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(ctx *ExecutionContext)
		want   string // empty means the state must read as unchanged
	}{
		{
			name: "same records rewritten with equal values",
			mutate: func(ctx *ExecutionContext) {
				ctx.RecordDeployState("prod", "app", "abc123")
				ctx.RecordBuildState("prod", "app", "abc123", "abc123", "app:v1")
			},
		},
		{
			name:   "deploy sha differs",
			mutate: func(ctx *ExecutionContext) { ctx.RecordDeployState("prod", "app", "def456") },
			want:   "state[prod] expected unchanged but deploys[app] changed from {SHA:abc123} to {SHA:def456}",
		},
		{
			name:   "deploy added",
			mutate: func(ctx *ExecutionContext) { ctx.RecordDeployState("prod", "cdk", "def456") },
			want:   "state[prod] expected unchanged but deploys[cdk] was added as {SHA:def456}",
		},
		{
			name:   "deploy removed",
			mutate: func(ctx *ExecutionContext) { delete(ctx.GetState("prod").Deploys, "app") },
			want:   "state[prod] expected unchanged but deploys[app] was removed, was {SHA:abc123}",
		},
		{
			name:   "build artifact_id differs",
			mutate: func(ctx *ExecutionContext) { ctx.RecordBuildState("prod", "app", "abc123", "abc123", "app:v2") },
			want:   "state[prod] expected unchanged but builds[app] changed from {SHA:abc123 SuccessfulSHA:abc123 ArtifactID:app:v1} to {SHA:abc123 SuccessfulSHA:abc123 ArtifactID:app:v2}",
		},
		{
			name:   "build sha differs",
			mutate: func(ctx *ExecutionContext) { ctx.RecordBuildState("prod", "app", "def456", "def456", "app:v1") },
			want:   "state[prod] expected unchanged but builds[app] changed from {SHA:abc123 SuccessfulSHA:abc123 ArtifactID:app:v1} to {SHA:def456 SuccessfulSHA:def456 ArtifactID:app:v1}",
		},
		{
			name:   "build added",
			mutate: func(ctx *ExecutionContext) { ctx.RecordBuildState("prod", "web", "def456", "def456", "web:v1") },
			want:   "state[prod] expected unchanged but builds[web] was added as {SHA:def456 SuccessfulSHA:def456 ArtifactID:web:v1}",
		},
		{
			name:   "build removed",
			mutate: func(ctx *ExecutionContext) { delete(ctx.GetState("prod").Builds, "app") },
			want:   "state[prod] expected unchanged but builds[app] was removed, was {SHA:abc123 SuccessfulSHA:abc123 ArtifactID:app:v1}",
		},
		{
			name: "several differ, first deploy by name is reported",
			mutate: func(ctx *ExecutionContext) {
				ctx.RecordBuildState("prod", "app", "abc123", "abc123", "app:v2")
				for _, name := range []string{"zeta", "cdk", "beta", "app", "alpha"} {
					ctx.RecordDeployState("prod", name, "def456")
				}
			},
			want: "state[prod] expected unchanged but deploys[alpha] was added as {SHA:def456}",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := NewExecutionContext()
			ctx.RecordState("prod", "abc123", "v1.0.0")
			ctx.RecordDeployState("prod", "app", "abc123")
			ctx.RecordBuildState("prod", "app", "abc123", "abc123", "app:v1")
			preState := ctx.Clone()

			tt.mutate(ctx)

			errs := AssertState(ctx, preState, "prod", &StateExpect{Unchanged: true})
			if tt.want == "" {
				assert.Empty(t, errs)
				return
			}
			require.Len(t, errs, 1)
			assert.EqualError(t, errs[0], tt.want)
		})
	}
}

// TestBuildMismatches_SuccessfulSHA pins the successful_sha comparison inside
// buildMismatches, on both assertion paths' shared helper: a proven build's
// marker must match the persisted hash — resolved through a commit alias
// exactly like the sha comparison — and a stale or missing marker must fail.
// Disabling the comparison turns every subtest red.
func TestBuildMismatches_SuccessfulSHA(t *testing.T) {
	t.Run("matching marker resolved through a commit alias passes", func(t *testing.T) {
		ctx := NewExecutionContext()
		ctx.RecordCommit("commit2", "deadbeef00000000000000000000000000000000")
		got := buildMismatches(ctx, "prerelease",
			map[string]*BuildExpect{
				"app": {SHA: "commit2", SuccessfulSHA: "commit2"},
			},
			map[string]*BuildState{
				"app": {SHA: "deadbeef00000000000000000000000000000000", SuccessfulSHA: "deadbeef00000000000000000000000000000000"},
			})
		assert.Empty(t, got, "a proven build whose marker matches its persisted hash must not mismatch")
	})

	t.Run("stale marker fails", func(t *testing.T) {
		ctx := NewExecutionContext()
		ctx.RecordCommit("commit2", "deadbeef00000000000000000000000000000000")
		got := buildMismatches(ctx, "prerelease",
			map[string]*BuildExpect{
				"app": {SuccessfulSHA: "commit2"},
			},
			map[string]*BuildState{
				"app": {SHA: "deadbeef00000000000000000000000000000000", SuccessfulSHA: "stale000000000000000000000000000000000"},
			})
		require.Len(t, got, 1, "a stale successful_sha marker must fail the comparison")
		assert.Contains(t, got[0], "successful_sha")
		assert.Contains(t, got[0], "deadbeef00000000000000000000000000000000")
		assert.Contains(t, got[0], "stale000000000000000000000000000000000")
	})

	t.Run("missing marker fails", func(t *testing.T) {
		ctx := NewExecutionContext()
		ctx.RecordCommit("commit2", "deadbeef00000000000000000000000000000000")
		got := buildMismatches(ctx, "prerelease",
			map[string]*BuildExpect{
				"app": {SuccessfulSHA: "commit2"},
			},
			map[string]*BuildState{
				"app": {SHA: "deadbeef00000000000000000000000000000000"},
			})
		require.Len(t, got, 1, "a build record without any successful_sha marker must fail the comparison")
		assert.Contains(t, got[0], "successful_sha")
		assert.Contains(t, got[0], `got ""`)
	})
}
