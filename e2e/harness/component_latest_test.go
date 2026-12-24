package harness

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestParseComponentLatestReleases proves the fresh-reload parse surfaces each
// component's latest_release.components.<name> pointer and nothing else: the
// top-level latest_release (a single-env repo's pointer) is not mistaken for a
// component, and a component with no pointer row is simply absent so a wiped
// assertion can observe the absence.
func TestParseComponentLatestReleases(t *testing.T) {
	manifest := `ci:
  latest_release:
    version: v0.1.0
    sha: singlesha
    components:
      app:
        version: app-0.1.0
        sha: appsha
`
	got, err := parseComponentLatestReleases(manifest, "ci")
	require.NoError(t, err)
	require.Len(t, got, 1, "the top-level pointer is not a component row")
	assert.Equal(t, "app-0.1.0", got["app"].Version)
	assert.Equal(t, "appsha", got["app"].SHA)

	absent, err := parseComponentLatestReleases("ci:\n  state: {}\n", "ci")
	require.NoError(t, err)
	assert.Empty(t, absent)

	other, err := parseComponentLatestReleases("other:\n  latest_release:\n    components:\n      app: {}\n", "ci")
	require.NoError(t, err)
	assert.Empty(t, other)
}

// TestRunner_AssertStep_ComponentLatestPointer drives the assertion surface the
// scenario-76 correction uses for release ownership: app's publish pointer
// (components/app/latest_release) must be assertable exactly, and chart's
// absent pointer must assert wiped — so a publish that moved the pointer to the
// release-disabled component fails instead of passing on an unowned
// latest_release substring.
func TestRunner_AssertStep_ComponentLatestPointer(t *testing.T) {
	runner := &Runner{ctx: NewExecutionContext(), t: t}
	runner.ctx.RecordCommit("commit1", "abc123")
	runner.ctx.RecordState(componentStateKey("app", latestReleaseEnvKey), "abc123", "app-0.1.0")

	step := &Step{
		Action: "promote",
		Expect: &StepExpect{
			State: map[string]*StateExpect{
				"app-pointer":   {Component: "app", Env: latestReleaseEnvKey, SHA: "commit1", Version: "app-0.1.0"},
				"chart-pointer": {Component: "chart", Env: latestReleaseEnvKey, Wiped: true},
			},
		},
	}
	errs := runner.assertStep(t.Context(), step, NewExecutionContext())
	assert.Empty(t, errs, "app's owned pointer and chart's absent pointer both hold, got %v", errs)

	// Mutant: the pointer moved to the release-disabled component. The wiped
	// assertion must fail — this is the "latest_release moved to chart" gap.
	runner.ctx.RecordState(componentStateKey("chart", latestReleaseEnvKey), "abc123", "chart-0.1.0")
	errs = runner.assertStep(t.Context(), step, NewExecutionContext())
	require.NotEmpty(t, errs, "a chart release pointer must fail the wiped assertion")
	moved := false
	for _, err := range errs {
		if assert.Contains(t, err.Error(), "components/chart/latest_release") {
			moved = true
		}
	}
	assert.True(t, moved, "the failure must name the chart pointer, got %v", errs)
}
