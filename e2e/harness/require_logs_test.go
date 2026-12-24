package harness

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMatchRequireLogs covers the receipt-list semantics the scenario-76
// correction relies on: every entry required, order irrelevant, commit
// aliases expanded, and a stale alias (never recorded) left literal so its
// entry fails on text nobody could emit.
func TestMatchRequireLogs(t *testing.T) {
	ctx := NewExecutionContext()
	ctx.RecordCommit("commit1", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	ctx.RecordCommit("commit2", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	ctx.RecordCommit("commit10", "cccccccccccccccccccccccccccccccccccccccc")

	logs := "chart-deploy-receipt environment=prod replicas=1 sha=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\n" +
		"chart-deploy-receipt environment=test replicas=2 sha=cccccccccccccccccccccccccccccccccccccccc\n"

	// Reversed-order success: both receipts present, any order.
	assert.Empty(t, matchRequireLogs(logs, []string{
		"chart-deploy-receipt environment=test replicas=2 sha=commit10",
		"chart-deploy-receipt environment=prod replicas=1 sha=commit2",
	}, ctx))

	// Missing receipt: the test hop's line is absent.
	missing := matchRequireLogs(
		"chart-deploy-receipt environment=prod replicas=1 sha=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\n",
		[]string{
			"chart-deploy-receipt environment=prod replicas=1 sha=commit2",
			"chart-deploy-receipt environment=test replicas=2 sha=commit10",
		}, ctx)
	require.Len(t, missing, 1)
	assert.Contains(t, missing[0], "environment=test replicas=2")

	// Swapped identity: the hop ran, but against the wrong revision — the
	// broadcast discriminator. The alias expansion pins the full SHA, so a
	// callback that received a neighbor's plan output fails.
	swapped := matchRequireLogs(logs, []string{
		"chart-deploy-receipt environment=test replicas=2 sha=commit2",
	}, ctx)
	require.Len(t, swapped, 1)
	assert.Contains(t, swapped[0], "sha=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")

	// Broadcast: one line cannot satisfy two distinct receipts.
	broadcast := matchRequireLogs(logs, []string{
		"chart-deploy-receipt environment=prod replicas=1 sha=commit2",
		"chart-deploy-receipt environment=prod replicas=1 sha=commit2",
	}, ctx)
	assert.Empty(t, broadcast, "identical receipts are one satisfied entry repeated in the list, not an error")

	// Stale alias: an alias that never recorded a SHA stays literal, so the
	// entry fails instead of matching an empty expansion.
	stale := matchRequireLogs(logs, []string{
		"chart-deploy-receipt environment=test replicas=2 sha=commit9",
	}, ctx)
	require.Len(t, stale, 1)
	assert.Contains(t, stale[0], "commit9")
}

// TestMatchRequireLogs_NoContextKeepsLiteral proves the matcher is usable
// without an execution context (pure substring mode).
func TestMatchRequireLogs_NoContextKeepsLiteral(t *testing.T) {
	assert.Empty(t, matchRequireLogs("marker-a marker-b", []string{"marker-b", "marker-a"}, nil))
	missing := matchRequireLogs("marker-a", []string{"marker-a", "marker-c"}, nil)
	require.Len(t, missing, 1)
	assert.Equal(t, "marker-c", missing[0])
}

// TestExpandRefs_LongestAliasFirst proves commit10 never truncates to
// commit1's expansion.
func TestExpandRefs_LongestAliasFirst(t *testing.T) {
	ctx := NewExecutionContext()
	ctx.RecordCommit("commit1", "1111111111111111111111111111111111111111")
	ctx.RecordCommit("commit10", "1010101010101010101010101010101010101010")

	got := ctx.ExpandRefs("sha=commit10 sha=commit1")
	assert.Equal(t, "sha=1010101010101010101010101010101010101010 sha=1111111111111111111111111111111111111111", got)
	// An unknown alias stays verbatim.
	assert.Equal(t, "sha=commit9", ctx.ExpandRefs("sha=commit9"))
}

// TestAssertStep_RequireLogsFailsWithoutRun proves a require_logs assertion
// on a step that produced no workflow run fails rather than silently
// skipping: a receipt nobody checked is a silent green.
func TestAssertStep_RequireLogsFailsWithoutRun(t *testing.T) {
	r := &Runner{ctx: NewExecutionContext()}
	step := &Step{
		Action: "promote",
		Expect: &StepExpect{
			RequireLogs: []string{"chart-deploy-receipt environment=test replicas=2"},
		},
	}
	errs := r.assertStep(t.Context(), step, NewExecutionContext())
	require.NotEmpty(t, errs, "a receipt list on a run-less step must fail")
	found := false
	for _, err := range errs {
		if assert.Contains(t, err.Error(), "produced no workflow run") {
			found = true
		}
	}
	assert.True(t, found, "the failure must name the absent run, got %v", errs)
}

// TestAssertStep_RequireLogsRejectsStaleRun proves a require_logs assertion
// on a step that ran NO workflow fails even when an EARLIER step's run result
// would have satisfied it: a non-workflow step (commit, verify, plan, ...)
// reusing the previous step's receipts is a stale silent green.
func TestAssertStep_RequireLogsRejectsStaleRun(t *testing.T) {
	r := &Runner{ctx: NewExecutionContext()}
	step := &Step{
		Action: "commit",
		Expect: &StepExpect{
			RequireLogs: []string{"chart-deploy-receipt environment=test replicas=2"},
		},
	}

	// A previous step's run carries the marker: the stale path must still fail.
	r.recordWorkflowResult(&ExtendedWorkflowResult{
		Logs: "chart-deploy-receipt environment=test replicas=2 sha=abc",
	})
	r.stepWorkflowRunSeq = r.workflowRunSeq // the asserting step ran nothing
	errs := r.assertStep(t.Context(), step, NewExecutionContext())
	require.NotEmpty(t, errs, "a require_logs list on a step that ran no workflow must fail even with a stale satisfying result")
	stale := false
	for _, err := range errs {
		if assert.Contains(t, err.Error(), "produced no workflow run") {
			stale = true
		}
	}
	assert.True(t, stale, "the failure must name the absent run, got %v", errs)

	// A run produced BY this step (seq advanced) with the same logs passes.
	r.recordWorkflowResult(&ExtendedWorkflowResult{
		Logs: "chart-deploy-receipt environment=test replicas=2 sha=abc",
	})
	r.stepWorkflowRunSeq = r.workflowRunSeq - 1 // snapshot taken before the run
	errless := r.assertStep(t.Context(), step, NewExecutionContext())
	assert.Empty(t, errless, "receipts from a run the asserting step produced must pass")
}

// TestParseMultiStepScenario_RequireLogs proves the yaml field parses onto
// StepExpect alongside the scalar expect_log.
func TestParseMultiStepScenario_RequireLogs(t *testing.T) {
	scenario, err := ParseMultiStepScenario([]byte(`
name: "Receipt list"
description: "require_logs parses"
config:
  environments: [dev, test]
steps:
  - name: "Promote"
    action: promote
    promote:
      mode: default
    expect:
      expect_log: "scalar marker"
      require_logs:
        - "receipt one"
        - "receipt two"
`))
	require.NoError(t, err)
	require.Len(t, scenario.Steps, 1)
	assert.Equal(t, "scalar marker", scenario.Steps[0].Expect.ExpectLog)
	assert.Equal(t, []string{"receipt one", "receipt two"}, scenario.Steps[0].Expect.RequireLogs)
}
