package promote

import (
	"testing"

	"github.com/stablekernel/cascade/internal/config"
	"github.com/stretchr/testify/require"
)

// TestDefaultPromotion_DisabledReleaseOnlyLadderRefuses proves a
// release_build.disabled manifest whose only declared environment is the
// literal "release" marker refuses instead of panicking: the filtered
// promotion ladder is empty (a disabled manifest never maintains the
// marker), so there is no promotable environment and no prod position to
// resolve. Before the guard, the prod-position lookup indexed the empty
// slice (-1) and panicked the preflight command.
func TestDefaultPromotion_DisabledReleaseOnlyLadderRefuses(t *testing.T) {
	configPath := disabledReleaseManifest(t,
		[]string{"release"},
		map[string]*config.EnvState{
			"release": {SHA: "1010", Version: "v1.0.0-rc.2"},
		},
		"")

	promoter, err := NewPromoter(PromoterOptions{
		ConfigPath: configPath,
		DryRun:     true,
		Actor:      "test-actor",
	})
	require.NoError(t, err)

	result, err := promoter.Promote(ModeDefault, "")
	require.NoError(t, err, "a refusal is a result, not a runtime error")
	require.False(t, result.Success)
	require.Contains(t, result.Error, "no promotable environments")
	require.Contains(t, result.Error, "release management is disabled")
	require.Empty(t, result.Promotions)
}

// TestDefaultPromotion_EnabledReleaseOnlyLadderTakesItsNormalPath is the
// enabled control: with release management on, the literal "release" entry
// is a live virtual environment, the ladder is not filtered, and the same
// manifest shape reaches the ordinary up-to-date / publish logic instead of
// the disabled refusal.
func TestDefaultPromotion_EnabledReleaseOnlyLadderTakesItsNormalPath(t *testing.T) {
	configPath := enabledReleaseManifest(t,
		[]string{"release"},
		map[string]*config.EnvState{
			"release": {SHA: "1010", Version: "v1.0.0"},
		})

	promoter, err := NewPromoter(PromoterOptions{
		ConfigPath: configPath,
		DryRun:     true,
		Actor:      "test-actor",
	})
	require.NoError(t, err)

	result, err := promoter.Promote(ModeDefault, "")
	require.NoError(t, err)
	// A single-env manifest has no promotion source ahead of the marker: the
	// walk plans nothing and reports up to date — the historical behavior,
	// reached without a panic.
	require.False(t, result.Success)
	require.Contains(t, result.Error, "nothing to promote")
}
