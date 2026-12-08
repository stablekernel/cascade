package calleecheck

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stablekernel/cascade/internal/config"
)

// fakeFetcher serves callee workflows keyed by owner/repo/path@ref and records
// every fetch, so a test can also prove which callees were never read.
type fakeFetcher struct {
	files   map[string]string
	fetched []string
}

func (f *fakeFetcher) fetch(owner, repo, path, ref string) ([]byte, error) {
	key := owner + "/" + repo + "/" + path + "@" + ref
	f.fetched = append(f.fetched, key)
	body, ok := f.files[key]
	if !ok {
		return nil, errors.New("HTTP 404: Not Found")
	}
	return []byte(body), nil
}

func callee(inputs string) string {
	return "on:\n  workflow_call:\n    inputs:\n" + inputs + "jobs:\n  run:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo ok\n"
}

const (
	optionalEnvironment = "      environment:\n        type: string\n        required: false\n        default: \"\"\n"
	optionalSha         = "      sha:\n        type: string\n        required: false\n"
	optionalVersion     = "      version:\n        type: string\n        required: false\n        default: \"\"\n"
	optionalDryRun      = "      dry_run:\n        type: boolean\n        required: false\n        default: false\n"
	requiredRegion      = "      region:\n        type: string\n        required: true\n"
	optionalCluster     = "      cluster:\n        type: string\n        required: false\n"
)

func envs(names ...string) []config.EnvironmentEntry {
	out := make([]config.EnvironmentEntry, 0, len(names))
	for _, n := range names {
		out = append(out, config.EnvironmentEntry{Name: n})
	}
	return out
}

// TestCheck_CrossRepoBuildWithoutDryRunPasses pins the 12-08 fleet failure's
// shape: cascade-example-primary builds through a cross-repo build-shared.yaml
// that declares environment, sha and version but not dry_run. The generated
// call passes no dry_run (builds have no supports_dry_run), so the check
// passes. Under #711 the call passed dry_run and GitHub rejected the run.
func TestCheck_CrossRepoBuildWithoutDryRunPasses(t *testing.T) {
	cfg := &config.TrunkConfig{
		Environments: envs("staging", "prod"),
		Builds: []config.BuildConfig{{
			Name:     "sharedlib",
			Workflow: "org/artifact-a/.github/workflows/build-shared.yaml@main",
		}},
	}
	f := &fakeFetcher{files: map[string]string{
		"org/artifact-a/.github/workflows/build-shared.yaml@main": callee(optionalEnvironment + optionalSha + optionalVersion),
	}}

	errs, warnings := Check(cfg, f.fetch)
	assert.Empty(t, errs)
	assert.Empty(t, warnings)
	require.Len(t, Calls(cfg), 1)
	assert.Equal(t, []string{"environment", "sha"}, Calls(cfg)[0].Passes)
}

func TestCheck_ReportsEachMismatchGitHubWouldReject(t *testing.T) {
	t.Run("opted-in dry_run the callee does not declare", func(t *testing.T) {
		cfg := &config.TrunkConfig{
			Environments: envs("staging"),
			Deploys: []config.DeployConfig{{
				Name:           "app",
				Workflow:       "org/infra/.github/workflows/deploy.yaml@v1",
				SupportsDryRun: true,
			}},
		}
		f := &fakeFetcher{files: map[string]string{
			"org/infra/.github/workflows/deploy.yaml@v1": callee(optionalEnvironment + optionalSha),
		}}

		errs, warnings := Check(cfg, f.fetch)
		assert.Empty(t, warnings)
		require.Len(t, errs, 1)
		assert.Contains(t, errs[0], "deploy app: the generated call passes input 'dry_run' to org/infra/.github/workflows/deploy.yaml@v1, which does not declare it")
		assert.Contains(t, errs[0], "remove supports_dry_run")
	})

	t.Run("opted-in dry_run the callee declares passes", func(t *testing.T) {
		cfg := &config.TrunkConfig{
			Environments: envs("staging"),
			Deploys: []config.DeployConfig{{
				Name:           "app",
				Workflow:       "org/infra/.github/workflows/deploy.yaml@v1",
				SupportsDryRun: true,
			}},
		}
		f := &fakeFetcher{files: map[string]string{
			"org/infra/.github/workflows/deploy.yaml@v1": callee(optionalEnvironment + optionalSha + optionalDryRun),
		}}

		errs, warnings := Check(cfg, f.fetch)
		assert.Empty(t, errs)
		assert.Empty(t, warnings)
	})

	t.Run("required input the call does not pass", func(t *testing.T) {
		cfg := &config.TrunkConfig{
			Environments: envs("staging"),
			Deploys: []config.DeployConfig{{
				Name:     "app",
				Workflow: "org/infra/.github/workflows/deploy.yaml@v1",
			}},
		}
		f := &fakeFetcher{files: map[string]string{
			"org/infra/.github/workflows/deploy.yaml@v1": callee(optionalEnvironment + optionalSha + requiredRegion),
		}}

		errs, _ := Check(cfg, f.fetch)
		require.Len(t, errs, 1)
		assert.Contains(t, errs[0], "deploy app: org/infra/.github/workflows/deploy.yaml@v1 requires input 'region', which the generated call does not pass")
	})

	t.Run("manifest input the callee does not declare", func(t *testing.T) {
		cfg := &config.TrunkConfig{
			Environments: envs("staging"),
			Deploys: []config.DeployConfig{{
				Name:     "app",
				Workflow: "org/infra/.github/workflows/deploy.yaml@v1",
				Inputs:   map[string]interface{}{"cluster": "blue", "zone": "a"},
			}},
		}
		f := &fakeFetcher{files: map[string]string{
			"org/infra/.github/workflows/deploy.yaml@v1": callee(optionalEnvironment + optionalSha + optionalCluster),
		}}

		errs, _ := Check(cfg, f.fetch)
		require.Len(t, errs, 1)
		assert.Contains(t, errs[0], "passes input 'zone'")
		assert.Contains(t, errs[0], "remove it from the callback's inputs:")
	})
}

func TestCheck_UnreadableCalleeIsAWarningNotAnError(t *testing.T) {
	cfg := &config.TrunkConfig{
		Environments: envs("staging"),
		Deploys: []config.DeployConfig{{
			Name:     "app",
			Workflow: "org/private/.github/workflows/deploy.yaml@main",
		}},
	}
	f := &fakeFetcher{files: map[string]string{}}

	errs, warnings := Check(cfg, f.fetch)
	assert.Empty(t, errs)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "deploy app: could not read org/private/.github/workflows/deploy.yaml@main")
	assert.Contains(t, warnings[0], "its inputs were not checked")
}

func TestCalls_ScopeAndShape(t *testing.T) {
	t.Run("local callees are never fetched", func(t *testing.T) {
		cfg := &config.TrunkConfig{
			Environments: envs("staging"),
			Builds:       []config.BuildConfig{{Name: "app", Workflow: ".github/workflows/build.yaml"}},
			Deploys:      []config.DeployConfig{{Name: "app", Workflow: "./.github/workflows/deploy.yaml", SupportsDryRun: true}},
		}
		f := &fakeFetcher{files: map[string]string{}}

		errs, warnings := Check(cfg, f.fetch)
		assert.Empty(t, errs)
		assert.Empty(t, warnings)
		assert.Empty(t, f.fetched, "a local callee is read from disk by the generator, never fetched")
	})

	t.Run("external-block deploy takes the block's ref and passes environment and sha", func(t *testing.T) {
		cfg := &config.TrunkConfig{
			Environments: envs("staging", "prod"),
			External: []config.ExternalRepoConfig{{
				Repo:    "org/cdk",
				Ref:     "release",
				Deploys: []config.ExternalDeployConfig{{Name: "cdk", Workflow: "org/cdk/.github/workflows/deploy.yaml"}},
			}},
		}
		calls := Calls(cfg)
		require.Len(t, calls, 1)
		assert.Equal(t, "external deploy cdk", calls[0].Callback)
		assert.Equal(t, "org/cdk/.github/workflows/deploy.yaml@release", calls[0].Workflow)
		assert.Equal(t, []string{"environment", "sha"}, calls[0].Passes)
	})

	t.Run("no environments means no environment input", func(t *testing.T) {
		cfg := &config.TrunkConfig{
			Builds: []config.BuildConfig{{Name: "lib", Workflow: "org/lib/.github/workflows/build.yaml@v2"}},
		}
		f := &fakeFetcher{files: map[string]string{
			"org/lib/.github/workflows/build.yaml@v2": callee(optionalSha),
		}}

		errs, warnings := Check(cfg, f.fetch)
		assert.Empty(t, errs, "a release-only manifest passes no environment, so a callee without one is fine")
		assert.Empty(t, warnings)
	})

	t.Run("a reference without a ref is reported, not fetched", func(t *testing.T) {
		cfg := &config.TrunkConfig{
			Environments: envs("staging"),
			Deploys:      []config.DeployConfig{{Name: "app", Workflow: "org/infra/.github/workflows/deploy.yaml"}},
		}
		f := &fakeFetcher{files: map[string]string{}}

		errs, warnings := Check(cfg, f.fetch)
		assert.Empty(t, errs)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "names no ref")
		assert.Empty(t, f.fetched)
	})
}
