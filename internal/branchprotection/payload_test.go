package branchprotection

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stablekernel/cascade/internal/config"
)

// fullConfig returns a manifest with validate, two builds, and a deploy so the
// report path is exercised against a fully populated manifest.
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

// TestBuild_ProtectionAlwaysNull asserts the safety contract: cascade never
// recommends a protection body, for any manifest shape. The protection key is
// always nil so the emitted JSON carries "protection": null.
func TestBuild_ProtectionAlwaysNull(t *testing.T) {
	for name, cfg := range map[string]*config.TrunkConfig{
		"full":    fullConfig(),
		"minimal": {},
	} {
		p := Build(cfg, "main")
		assert.Nil(t, p.Protection, "%s: protection must never be populated", name)
	}
}

// TestBuild_NoteIsNeutral asserts the operator note describes the boundary and
// never prescribes protection policy: no API recipe, no required-check names,
// no recommendation of review counts or admin enforcement.
func TestBuild_NoteIsNeutral(t *testing.T) {
	p := Build(fullConfig(), "main")
	note := p.OperatorTodo.Note

	assert.Contains(t, note, "main", "the note labels the target branch")

	for _, banned := range []string{
		"gh api", "PUT", "required_status_checks", "contexts",
		"Setup", "Finalize",
		"required_approving_review_count", "enforce_admins",
	} {
		assert.NotContains(t, note, banned, "note must not prescribe %q", banned)
	}
}

// TestMarshal_Deterministic asserts the same manifest yields byte-identical output.
func TestMarshal_Deterministic(t *testing.T) {
	cfg := fullConfig()
	a, err := Marshal(Build(cfg, "main"))
	require.NoError(t, err)
	b, err := Marshal(Build(cfg, "main"))
	require.NoError(t, err)
	assert.Equal(t, a, b)
	assert.True(t, strings.HasSuffix(string(a), "}\n"), "exactly one trailing newline")
}

// TestMarshal_RoundTrips confirms the emitted bytes are valid JSON with the
// expected wrapper shape and a null protection body.
func TestMarshal_RoundTrips(t *testing.T) {
	out, err := Marshal(Build(fullConfig(), "main"))
	require.NoError(t, err)

	var generic map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(out, &generic))
	assert.Contains(t, generic, "protection")
	assert.Contains(t, generic, "operator_todo")
	assert.Equal(t, "null", string(generic["protection"]),
		"protection must be present as a literal null, never an object")
}

// TestBuild_NoPolicyDefaults asserts no protection-policy default survives in the
// package: there is nothing left to recommend with.
func TestBuild_NoPolicyDefaults(t *testing.T) {
	p := Build(fullConfig(), "main")

	// Neither the wrapper nor the note may carry policy values.
	out, err := Marshal(p)
	require.NoError(t, err)
	for _, policy := range []string{
		`"enforce_admins"`, `"required_pull_request_reviews"`,
		`"required_linear_history"`, `"allow_force_pushes"`,
		`"allow_deletions"`, `"required_conversation_resolution"`,
		`"restrictions"`,
	} {
		assert.NotContains(t, string(out), policy, "no protection policy key may be emitted")
	}
}
