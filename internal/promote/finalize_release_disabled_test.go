package promote

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/stablekernel/cascade/internal/config"
)

// disabledFinalizeManifest writes a manifest with release management disabled
// and a pre-existing release record, so tests can prove a disabled finalization
// retains it. When component is empty the state is flat; otherwise the state is
// recorded under state.components.<component> and latest_release carries a
// components entry for the named component.
func disabledFinalizeManifest(t *testing.T, component string) string {
	t.Helper()
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "manifest.yaml")

	var manifest string
	if component == "" {
		manifest = `ci:
  config:
    trunk_branch: main
    environments: [dev, test, prod]
    release_build:
      disabled: true
  state:
    dev:
      sha: devsha
      version: v1.0.0-rc.0
    test:
      sha: oldtest
      version: v0.9.0
    release:
      sha: relsha
      version: v0.9.0
    prerelease:
      sha: prerc
      version: v0.9.0-rc.9
  latest_release:
    version: v0.9.0
    sha: relsha
`
	} else {
		manifest = `ci:
  config:
    trunk_branch: main
    environments: [dev, test, prod]
    components:
      ` + component + `:
        path: services/` + component + `
        tag_grammar:
          prefix: ` + component + `-
        release_build:
          disabled: true
  state:
    dev:
      sha: devsha
      version: v0.9.0
    components:
      ` + component + `:
        dev:
          sha: devsha
          version: ` + component + `-1.0.0-rc.0
        test:
          sha: oldtest
          version: ` + component + `-0.9.0
  latest_release:
    version: v0.9.0
    sha: relsha
    components:
      ` + component + `:
        version: ` + component + `-0.9.0
        sha: relsha
`
	}
	require.NoError(t, os.WriteFile(configPath, []byte(manifest), 0644))
	return configPath
}

// TestPreflight_ReleaseDisabled_FinalEnvDecouledFromPublish proves the
// preflight final-env flag reads positionally under disabled release
// management: promoting into the last environment is final even though no
// publish action exists, so deploy gating and summaries stay correct while the
// (ungenerated) release steps would never consume the flag.
func TestPreflight_ReleaseDisabled_FinalEnvDecoupledFromPublish(t *testing.T) {
	cfg := &config.CICDFile{
		Config: &config.TrunkConfig{
			Environments: config.EnvNames("dev", "test", "prod"),
			ReleaseBuild: &config.ReleaseBuildConfig{Disabled: boolPtr(true)},
			Deploys: []config.DeployConfig{
				{Name: "chart", Triggers: []string{"chart/**"}},
			},
		},
		State: map[string]*config.EnvState{
			"dev": {SHA: "abc123", Version: "chart-1.0.0-rc.0"},
		},
	}

	pf := NewPreflighter(PreflighterOptions{Config: cfg, Mode: ModeCascade, Target: "dev-to-prod", BaseDir: ""})
	result, err := pf.Run()
	require.NoError(t, err)
	require.True(t, result.CanProceed)
	require.Equal(t, "prod", result.TargetEnv)
	require.True(t, result.IsFinalEnv, "prod is final positionally without release management")
	require.Empty(t, result.ReleaseAction, "no release action under disabled release management")
	require.NotEmpty(t, result.DeploysToRun, "the real deploy still runs")
}

// TestPreflight_ReleaseEnabled_FinalEnvRequiresPublish is the parity control:
// with release management enabled, target==prod is only final when the publish
// action lands, exactly as before.
func TestPreflight_ReleaseEnabled_FinalEnvRequiresPublish(t *testing.T) {
	cfg := &config.CICDFile{
		Config: &config.TrunkConfig{
			Environments: config.EnvNames("dev", "test", "prod"),
			Deploys: []config.DeployConfig{
				{Name: "app", Triggers: []string{"src/**"}},
			},
		},
		State: map[string]*config.EnvState{
			"dev": {SHA: "abc123", Version: "v1.0.0-rc.0"},
		},
	}

	pf := NewPreflighter(PreflighterOptions{Config: cfg, Mode: ModeCascade, Target: "dev-to-prod", BaseDir: ""})
	result, err := pf.Run()
	require.NoError(t, err)
	require.Equal(t, "publish", result.ReleaseAction)
	require.True(t, result.IsFinalEnv)
}

// TestFinalize_ReleaseDisabled_RejectsStaleReleasePayload proves a finalizer
// whose resolved config has release management disabled refuses a promotion
// result still carrying release bookkeeping, before any mutation, and that the
// refusal covers non-command callers (SetPromotionResult + Run) equally.
func TestFinalize_ReleaseDisabled_RejectsStaleReleasePayload(t *testing.T) {
	configPath := disabledFinalizeManifest(t, "")
	before := manifestBytes(t, configPath)

	fin, err := NewFinalizer(configPath, "prod", WithClock(func() time.Time { return time.Unix(0, 0).UTC() }))
	require.NoError(t, err)
	fin.SetPromotionResult(&PromotionResult{
		Success: true,
		Promotions: []EnvPromotion{{
			Environment: "prod",
			SourceEnv:   "test",
			SHA:         "devsha",
			Version:     "v1.0.0-rc.0",
		}},
		ReleaseAction: "publish",
		ReleaseData:   &ReleaseData{SHA: "devsha", RCVersion: "v1.0.0-rc.0", SemVersion: "v1.0.0"},
	})

	err = fin.Run()
	require.Error(t, err)
	require.Contains(t, err.Error(), "release management is disabled")
	require.Equal(t, before, manifestBytes(t, configPath), "manifest must be untouched by a refused payload")
}

// TestFinalize_ReleaseDisabled_RejectsMarkerPromotion proves a promotion result
// targeting a release marker is refused under disabled release management.
func TestFinalize_ReleaseDisabled_RejectsMarkerPromotion(t *testing.T) {
	for _, marker := range []string{"release", "prerelease"} {
		t.Run(marker, func(t *testing.T) {
			configPath := disabledFinalizeManifest(t, "")
			before := manifestBytes(t, configPath)

			fin, err := NewFinalizer(configPath, marker)
			require.NoError(t, err)
			fin.SetPromotionResult(&PromotionResult{
				Success: true,
				Promotions: []EnvPromotion{{
					Environment: marker,
					SourceEnv:   "test",
					SHA:         "devsha",
					Version:     "v1.0.0-rc.0",
				}},
			})

			err = fin.Run()
			require.Error(t, err)
			require.Contains(t, err.Error(), "release marker")
			require.Equal(t, before, manifestBytes(t, configPath))
		})
	}
}

// TestFinalize_ReleaseDisabled_RetainsReleaseRecords proves a disabled
// finalization advances the promoted environment's deployment state while
// leaving every release record — latest_release, the release marker, and the
// prerelease marker — byte-intact, in both the flat and the component-scoped
// write paths.
func TestFinalize_ReleaseDisabled_RetainsReleaseRecords(t *testing.T) {
	t.Run("flat", func(t *testing.T) {
		configPath := disabledFinalizeManifest(t, "")

		fin, err := NewFinalizer(configPath, "test", WithClock(func() time.Time { return time.Unix(0, 0).UTC() }))
		require.NoError(t, err)
		fin.SetPromotionResult(&PromotionResult{
			Success: true,
			Promotions: []EnvPromotion{{
				Environment: "test",
				SourceEnv:   "dev",
				SHA:         "devsha",
				Version:     "v1.0.0-rc.0",
			}},
		})
		require.NoError(t, fin.Run())

		cicd := readManifestState(t, configPath)
		require.Equal(t, "devsha", cicd.State["test"].SHA, "deployment state advanced")
		require.Equal(t, "v1.0.0-rc.0", cicd.State["test"].Version)
		require.NotNil(t, cicd.LatestRelease, "existing release record retained")
		require.Equal(t, "v0.9.0", cicd.LatestRelease.Version)
		require.Equal(t, "relsha", cicd.LatestRelease.SHA)
		require.NotNil(t, cicd.State["release"], "release marker retained")
		require.Equal(t, "relsha", cicd.State["release"].SHA)
		require.NotNil(t, cicd.State["prerelease"], "prerelease marker retained")
	})

	t.Run("component-scoped", func(t *testing.T) {
		configPath := disabledFinalizeManifest(t, "chart")

		fin, err := NewFinalizer(configPath, "test", WithComponent("chart"), WithClock(func() time.Time { return time.Unix(0, 0).UTC() }))
		require.NoError(t, err)
		fin.SetPromotionResult(&PromotionResult{
			Success: true,
			Promotions: []EnvPromotion{{
				Environment: "test",
				SourceEnv:   "dev",
				SHA:         "devsha",
				Version:     "chart-1.0.0-rc.0",
			}},
		})
		require.NoError(t, fin.Run())

		cicd := readManifestState(t, configPath)
		compState, err := config.ReadComponentState(manifestBytes(t, configPath), config.DefaultManifestKey, "chart")
		require.NoError(t, err)
		chart := compState
		require.NotNil(t, chart)
		require.NotNil(t, chart["test"])
		require.Equal(t, "devsha", chart["test"].SHA, "component deployment state advanced")
		require.NotNil(t, cicd.LatestRelease, "existing release record retained")
		require.Equal(t, "v0.9.0", cicd.LatestRelease.Version)
		require.NotNil(t, cicd.LatestRelease.Components["chart"], "component release record retained")
		require.Equal(t, "chart-0.9.0", cicd.LatestRelease.Components["chart"].Version)
		// The scoped write must not have synthesized a flat release marker, and
		// the unrelated flat rows survive the node-patch.
		require.Nil(t, cicd.State["release"], "no flat release marker synthesized")
		require.Equal(t, "devsha", cicd.State["dev"].SHA, "unrelated flat row untouched")
	})
}

// TestFinalize_ReleaseDisabled_SuppressesHotfixReleaseCleanup proves a rejoin
// under disabled release management deletes the integration branch but leaves
// hotfix tags and release objects alone, while the enabled path (existing
// rejoin tests) cleans both.
func TestFinalize_ReleaseDisabled_SuppressesHotfixReleaseCleanup(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "manifest.yaml")
	manifest := `ci:
  config:
    trunk_branch: main
    environments: [dev, test, prod]
    release_build:
      disabled: true
  state:
    dev:
      sha: trunkhead
      version: v1.4.0-rc.3
    test:
      sha: mergesha
      version: v1.4.0-rc.2.hotfix.1
      ref: env/test
      base_sha: basesha
      patches: [patchX]
`
	require.NoError(t, os.WriteFile(configPath, []byte(manifest), 0644))

	cleaner := &recordingCleaner{}
	fin, err := NewFinalizer(configPath, "test", WithLifecycleCleaner(cleaner))
	require.NoError(t, err)
	fin.SetPromotionResult(&PromotionResult{
		Success: true,
		Promotions: []EnvPromotion{{
			Environment: "test",
			SourceEnv:   "dev",
			SHA:         "trunkhead",
			Version:     "v1.4.0-rc.3",
		}},
	})

	require.NoError(t, fin.Run())
	require.NoError(t, fin.runLifecycleCleanup())

	require.Len(t, cleaner.deletedBranches, 1, "integration branch cleanup is divergence infrastructure, not release management")
	require.Empty(t, cleaner.cleanedReleases, "hotfix release/tag cleanup suppressed under disabled release management")
}
