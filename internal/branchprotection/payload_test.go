package branchprotection

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stablekernel/cascade/internal/config"
)

// reviewedChecks is a complete operator-reviewed replacement set used by the
// reviewed-output tests.
var reviewedChecks = []string{"ci/orchestrate", "e2e / integration"}

// fullConfig returns a manifest with validate, two builds, and a deploy so the
// reusable-caller handling has something to enumerate.
func fullConfig() *config.TrunkConfig {
	return &config.TrunkConfig{
		Validate: &config.ValidateConfig{
			Workflow: ".github/workflows/validate.yaml",
		},
		Builds: []config.BuildConfig{
			{Name: "app", Workflow: ".github/workflows/build.yaml"},
			{Name: "services", Workflow: ".github/workflows/build-services.yaml"},
		},
		Deploys: []config.DeployConfig{
			{Name: "services", Workflow: ".github/workflows/deploy.yaml"},
		},
	}
}

// TestBuild_DefaultEmitsNullProtection is the #728 contract: cascade cannot know
// which check-run contexts report on pull requests (the orchestrate workflow
// runs on push/dispatch only), so the default payload must not recommend ANY
// required context. protection is null at the envelope level and the guidance
// names the branch, the reconciliation requirement, and the no-apply condition.
func TestBuild_DefaultEmitsNullProtection(t *testing.T) {
	p := Build(fullConfig(), "main")

	assert.Nil(t, p.Protection, "default payload must not recommend a protection body")
	assert.NotNil(t, p.OperatorTodo.CompleteTheseContexts)
	assert.Empty(t, p.OperatorTodo.CompleteTheseContexts)

	assert.Contains(t, p.OperatorTodo.Note, "main", "note must name the target branch")
	assert.Contains(t, p.OperatorTodo.Note, "required-check", "note must name the reconciliation flag")
	assert.Contains(t, p.OperatorTodo.Note, "refuse", "note must state the no-apply condition")
}

// TestBuild_DefaultNeverSuggestsPipingToPUT proves the default guidance no
// longer suggests piping the (now null) template into a PUT.
func TestBuild_DefaultNeverSuggestsPipingToPUT(t *testing.T) {
	p := Build(fullConfig(), "main")

	assert.NotContains(t, p.OperatorTodo.Note, "jq .protection")
	assert.NotContains(t, p.OperatorTodo.Note, "gh api -X PUT")
}

// TestBuild_DefaultNoGeneratorJobNamesRequired proves no generator job name
// (Setup, Finalize, or a reusable-caller DisplayName) leaks into the default
// payload as a requirement or a completion placeholder.
func TestBuild_DefaultNoGeneratorJobNamesRequired(t *testing.T) {
	cfg := fullConfig()
	p := Build(cfg, "main")

	out, err := Marshal(p)
	require.NoError(t, err)

	assert.NotContains(t, string(out), "Setup")
	assert.NotContains(t, string(out), "Finalize")
	assert.NotContains(t, string(out), "Build (app)")

	// And no placeholder enumeration either: the operator supplies the complete
	// reviewed set themselves.
	assert.NotContains(t, string(out), innerJobPlaceholder)
}

// TestMarshal_DefaultPayloadHasNullProtection confirms the default emission
// carries "protection": null at the envelope level.
func TestMarshal_DefaultPayloadHasNullProtection(t *testing.T) {
	out, err := Marshal(Build(fullConfig(), "main"))
	require.NoError(t, err)
	assert.Contains(t, string(out), `"protection": null`)

	var generic map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(out, &generic))
	assert.Contains(t, generic, "protection")
	assert.JSONEq(t, "null", string(generic["protection"]))
}

// TestBuildReviewed_ProducesApplicableBody proves an explicit operator-reviewed
// complete replacement set yields a real, applicable protection body with the
// retained defaults, the exact supplied contexts, and guidance that names the
// branch and the replacement semantics.
func TestBuildReviewed_ProducesApplicableBody(t *testing.T) {
	p, err := BuildReviewed(fullConfig(), "main", reviewedChecks)
	require.NoError(t, err)

	require.NotNil(t, p.Protection)
	assert.True(t, p.Protection.EnforceAdmins)
	assert.True(t, p.Protection.RequiredStatusChecks.Strict)
	assert.Equal(t, 1, p.Protection.RequiredPullRequestReviews.RequiredApprovingReviewCount)
	assert.True(t, p.Protection.RequiredPullRequestReviews.DismissStaleReviews)
	assert.False(t, p.Protection.RequiredPullRequestReviews.RequireCodeOwnerReviews)
	assert.True(t, p.Protection.RequiredLinearHistory)
	assert.False(t, p.Protection.AllowForcePushes)
	assert.False(t, p.Protection.AllowDeletions)
	assert.True(t, p.Protection.RequiredConversationResolution)
	assert.Nil(t, p.Protection.Restrictions)

	assert.Equal(t, []string{"ci/orchestrate", "e2e / integration"}, p.Protection.RequiredStatusChecks.Contexts)

	assert.Contains(t, p.OperatorTodo.Note, "main")
	assert.Contains(t, p.OperatorTodo.Note, "replace", "reviewed note must state the PUT replaces the whole protection")
}

// TestBuildReviewed_RejectsBlankAndPlaceholderEntries proves blank and
// placeholder entries are refused before anything is emitted or applied.
func TestBuildReviewed_RejectsBlankAndPlaceholderEntries(t *testing.T) {
	for _, bad := range []string{"", "   ", "\t", "<inner-job>", "Build (app) / <inner-job>"} {
		p, err := BuildReviewed(fullConfig(), "main", []string{"ci/orchestrate", bad})
		assert.Error(t, err, "context %q must be refused", bad)
		assert.Nil(t, p.Protection)
	}
}

// TestBuildReviewed_RejectsInvalidUTF8 proves a context that is not valid
// UTF-8 is refused before any JSON is produced: encoding/json would silently
// rewrite the invalid bytes to U+FFFD on marshal, so the applied name would
// not match the reviewed name. Refusing at the payload seam covers both the
// emit and the apply paths.
func TestBuildReviewed_RejectsInvalidUTF8(t *testing.T) {
	p, err := BuildReviewed(fullConfig(), "main", []string{"test\xff"})
	assert.Error(t, err, "an invalid-UTF-8 context must be refused")
	assert.Nil(t, p.Protection)
	assert.Contains(t, err.Error(), "UTF-8")

	// The refusal must trigger even when the invalid entry rides along with a
	// valid one, in either position.
	p, err = BuildReviewed(fullConfig(), "main", []string{"ci/orchestrate", "test\xff"})
	assert.Error(t, err)
	assert.Nil(t, p.Protection)
}

// TestBuildReviewed_DeduplicatesAndSorts proves exact duplicates collapse and
// the emitted order is sorted, keeping each name exact.
func TestBuildReviewed_DeduplicatesAndSorts(t *testing.T) {
	p, err := BuildReviewed(fullConfig(), "main", []string{"zeta/check", "ci/orchestrate", "zeta/check"})
	require.NoError(t, err)
	assert.Equal(t, []string{"ci/orchestrate", "zeta/check"}, p.Protection.RequiredStatusChecks.Contexts)
}

// TestBuildReviewed_RequiresAtLeastOneContext proves an empty reviewed set is
// refused: an applicable body with no required checks is not a valid outcome.
func TestBuildReviewed_RequiresAtLeastOneContext(t *testing.T) {
	p, err := BuildReviewed(fullConfig(), "main", nil)
	assert.Error(t, err)
	assert.Nil(t, p.Protection)

	p, err = BuildReviewed(fullConfig(), "main", []string{})
	assert.Error(t, err)
	assert.Nil(t, p.Protection)
}

// TestMarshal_Deterministic asserts the same manifest yields byte-identical
// output, in both the default and the reviewed mode.
func TestMarshal_Deterministic(t *testing.T) {
	for name, p := range map[string]Payload{
		"default":  Build(fullConfig(), "main"),
		"reviewed": mustBuildReviewed(t, fullConfig(), "main", reviewedChecks),
	} {
		a, err := Marshal(p)
		require.NoError(t, err)
		b, err := Marshal(p)
		require.NoError(t, err)
		assert.Equal(t, a, b, name)
		assert.True(t, strings.HasSuffix(string(a), "}\n"), name+": exactly one trailing newline")
	}
}

// TestMarshal_RoundTrips confirms the emitted bytes are valid JSON with the
// expected wrapper shape, and that a reviewed .protection round-trips back into
// the typed struct.
func TestMarshal_RoundTrips(t *testing.T) {
	out, err := Marshal(mustBuildReviewed(t, fullConfig(), "main", reviewedChecks))
	require.NoError(t, err)

	var generic map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(out, &generic))
	assert.Contains(t, generic, "protection")
	assert.Contains(t, generic, "operator_todo")

	var prot Protection
	require.NoError(t, json.Unmarshal(generic["protection"], &prot))
	assert.Equal(t, []string{"ci/orchestrate", "e2e / integration"}, prot.RequiredStatusChecks.Contexts)
}

// TestMarshal_RestrictionsNullPresent confirms restrictions is present as null
// in the reviewed body (GitHub requires the key; null means no push restriction).
func TestMarshal_RestrictionsNullPresent(t *testing.T) {
	out, err := Marshal(mustBuildReviewed(t, fullConfig(), "main", reviewedChecks))
	require.NoError(t, err)
	assert.Contains(t, string(out), `"restrictions": null`)
}

// mustBuildReviewed is BuildReviewed with the error turned into a test failure.
func mustBuildReviewed(t *testing.T, cfg *config.TrunkConfig, branch string, contexts []string) Payload {
	t.Helper()
	p, err := BuildReviewed(cfg, branch, contexts)
	require.NoError(t, err)
	return p
}
