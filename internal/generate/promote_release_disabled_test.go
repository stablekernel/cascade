package generate

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stablekernel/cascade/internal/config"
)

// releaseManagedStepNames lists the finalize-job steps that exist only to drive
// release management. A release_build.disabled manifest must emit none of them.
var releaseManagedStepNames = []string{
	"Generate Changelog",
	"Extract Release Data",
	"Update Release",
	"Ensure Release Exists",
	"Create Prerelease",
	"Cleanup Orphaned Releases",
	"Publish Release",
	"Trigger Release Build",
	"Publish Artifacts",
}

// disabledPromoteConfig returns a promote-shaped config with release management
// explicitly disabled. environments is the ladder; withPublish wires the
// optional release-build dispatch and publish callback surfaces so their
// suppression under a disabled component is proven, not assumed.
func disabledPromoteConfig(environments []string, withPublish bool) *config.TrunkConfig {
	cfg := &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames(environments...),
		ReleaseBuild: &config.ReleaseBuildConfig{Disabled: boolPtr(true)},
	}
	if withPublish {
		cfg.ReleaseBuild.Workflow = ".github/workflows/release-build.yaml"
		cfg.Publish = &config.PublishConfig{Workflow: ".github/workflows/publish.yaml"}
	}
	return cfg
}

// TestPromoteGenerator_ReleaseDisabled_OmitsReleaseManagement proves a
// release_build.disabled manifest generates a promote workflow with no
// release-management step at all, while every non-release surface — preflight,
// deploys, rollback, the state finalize, and the summary — stays emitted.
func TestPromoteGenerator_ReleaseDisabled_OmitsReleaseManagement(t *testing.T) {
	gen := NewPromoteGenerator(disabledPromoteConfig([]string{"dev", "test", "prod"}, true), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	for _, step := range releaseManagedStepNames {
		assert.NotContains(t, content, "- name: "+step, "release-managed step %q must be omitted", step)
	}
	assert.NotContains(t, content, "release-data", "no release-data step outputs may be referenced")
	assert.NotContains(t, content, "manage-release", "the manage-release action must not be invoked")
	assert.NotContains(t, content, "action: publish", "no publish action may be emitted")

	// Non-release surfaces stay emitted.
	assert.Contains(t, content, "  preflight:")
	assert.Contains(t, content, "  promote:")
	assert.Contains(t, content, "  finalize:")
	assert.Contains(t, content, "- name: Finalize Promotion")
	assert.Contains(t, content, "cascade promote finalize")
	assert.Contains(t, content, "- name: Summary")
	assert.Contains(t, content, "contents: write", "state-write credentials preserved")
}

// TestPromoteGenerator_ReleaseDisabled_ExplicitFalseMatchesDefault proves the
// documented default: an explicit disabled: false generates output
// byte-identical to omitting the release_build block entirely.
func TestPromoteGenerator_ReleaseDisabled_ExplicitFalseMatchesDefault(t *testing.T) {
	omit := &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev", "test", "prod"),
	}
	explicit := &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev", "test", "prod"),
		ReleaseBuild: &config.ReleaseBuildConfig{Disabled: boolPtr(false)},
	}

	omitContent, err := NewPromoteGenerator(omit, "").Generate()
	require.NoError(t, err)
	explicitContent, err := NewPromoteGenerator(explicit, "").Generate()
	require.NoError(t, err)
	assert.Equal(t, omitContent, explicitContent, "explicit disabled: false must be byte-identical to the default")
}

// TestPromoteGenerator_ReleaseDisabled_MixedComponents proves per-component
// inheritance: a component that overrides release_build.disabled: true emits no
// release steps, while its enabled sibling emits the full release flow, each in
// its own promote-<name>.yaml.
func TestPromoteGenerator_ReleaseDisabled_MixedComponents(t *testing.T) {
	cfg := &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev", "test", "prod"),
		Deploys: []config.DeployConfig{
			{Name: "app", Triggers: []string{"services/app/**"}},
		},
		Components: map[string]config.ComponentConfig{
			"app": {
				Path:       "services/app",
				TagGrammar: &config.TagGrammarConfig{Prefix: strptr("app-")},
			},
			"chart": {
				Path:         "services/chart",
				TagGrammar:   &config.TagGrammarConfig{Prefix: strptr("chart-")},
				ReleaseBuild: &config.ReleaseBuildConfig{Disabled: boolPtr(true)},
			},
		},
	}

	resolvedApp, err := cfg.ResolveComponent("app")
	require.NoError(t, err)
	resolvedChart, err := cfg.ResolveComponent("chart")
	require.NoError(t, err)
	appContent, err := NewPromoteGenerator(resolvedApp.Config, "").Generate()
	require.NoError(t, err)
	chartContent, err := NewPromoteGenerator(resolvedChart.Config, "").Generate()
	require.NoError(t, err)

	assert.Contains(t, appContent, "- name: Publish Release", "enabled sibling keeps the release flow")
	assert.NotContains(t, chartContent, "- name: Publish Release", "disabled component emits no release steps")
	assert.NotContains(t, chartContent, "- name: Generate Changelog")
	assert.Contains(t, chartContent, "- name: Finalize Promotion", "disabled component still finalizes state")
}

// TestPromoteGenerator_ReleaseEnabled_KeepsReleaseManagement is the mutation
// control: the default (enabled) generate path still emits every
// release-management step, so a mutation that over-guards the release block —
// including one that skips the whole finalize — reds here.
func TestPromoteGenerator_ReleaseEnabled_KeepsReleaseManagement(t *testing.T) {
	cfg := &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev", "test", "prod"),
		ReleaseBuild: &config.ReleaseBuildConfig{Workflow: ".github/workflows/release-build.yaml"},
		Publish:      &config.PublishConfig{Workflow: ".github/workflows/publish.yaml"},
	}
	content, err := NewPromoteGenerator(cfg, "").Generate()
	require.NoError(t, err)

	for _, step := range releaseManagedStepNames {
		assert.Contains(t, content, "- name: "+step, "enabled manifest must emit %q", step)
	}
}
