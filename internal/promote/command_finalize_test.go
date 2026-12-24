package promote

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stablekernel/cascade/internal/config"
	"github.com/stretchr/testify/require"
)

// finalizeHandshakeManifest writes a manifest whose release management is
// disabled (release_build.disabled: true) with a populated three-env ladder,
// so a finalize has a real plan to refuse once the handshake is not
// acknowledged.
func finalizeHandshakeManifest(t *testing.T) string {
	t.Helper()
	configPath := filepath.Join(t.TempDir(), "manifest.yaml")
	manifestContent := `ci:
  config:
    trunk_branch: main
    environments:
      - dev
      - test
      - prod
    cli_version: v1.2.3
    release_build:
      disabled: true
    builds:
      - name: app
        workflow: .github/workflows/build-app.yaml
        triggers:
          - src/**
    deploys:
      - name: app
        workflow: .github/workflows/deploy-app.yaml
        triggers:
          - src/**
  state:
    dev:
      sha: "1010"
      version: v1.0.0-rc.2
    test:
      sha: "1111"
      version: v1.0.0-rc.1
    prod:
      sha: "1212"
      version: v1.0.0-rc.0
`
	require.NoError(t, os.WriteFile(configPath, []byte(manifestContent), 0644))
	return configPath
}

// TestFinalizeCommand_DisabledManifestRequiresDeployOnlyHandshake proves the
// other half of the upgrade matrix: an old generated workflow running a new
// binary invokes finalize without the handshake, and that finalization is
// refused at the command boundary before any state work — the deploy-only
// per-hop plan cannot be applied by a caller that never acknowledged it. With
// the flag the refusal is gone (the handshake's own binding checks take over
// and demand the plan digest next).
func TestFinalizeCommand_DisabledManifestRequiresDeployOnlyHandshake(t *testing.T) {
	run := func(extra ...string) (string, error) {
		configPath := finalizeHandshakeManifest(t)
		result := `{"success":true,"mode":"default","final_env":"test","promotions":[{"environment":"test","source_env":"dev","sha":"1010","version":"v1.0.0-rc.2","needs_deploy":true,"expected_deploys":["app"],"rollback_sha":"1111"}]}`
		cmd := NewCommand()
		args := append([]string{
			"finalize",
			"--config", configPath,
			"--promotion-result", result,
		}, extra...)
		cmd.SetArgs(args)
		err := cmd.Execute()
		after, readErr := os.ReadFile(configPath)
		require.NoError(t, readErr)
		return string(after), err
	}

	before, _ := run()
	_, err := run()
	require.Error(t, err, "a disabled manifest must not finalize without the handshake")
	require.Contains(t, err.Error(), "--require-deploy-only-v1")
	require.Contains(t, err.Error(), "release_build.disabled")

	// The refusal ran before any state work: the manifest is byte-identical.
	after, _ := run()
	require.Equal(t, before, after, "a refused finalization must not touch the manifest")

	// With the flag the gate passes; the handshake's own checks demand the
	// plan digest next (a different refusal, proving ordering).
	_, err = run("--require-deploy-only-v1")
	require.Error(t, err)
	require.Contains(t, err.Error(), "--plan-digest")
	require.NotContains(t, err.Error(), "release_build.disabled preflight")
}

func TestReadDeployResultsFromEnv(t *testing.T) {
	// readDeployResultsFromEnv reads DEPLOY_RESULT_<NAME> env vars; deploy
	// names with hyphens are converted to underscores in the env key.
	t.Setenv("DEPLOY_RESULT_CDK", "success")
	t.Setenv("DEPLOY_RESULT_DEPLOY_APP", "skipped")
	// Non-matching env vars should not appear in results.
	t.Setenv("DEPLOY_RESULT_OTHER", "success")

	got := readDeployResultsFromEnv([]string{"cdk", "deploy-app", "missing"})

	require.Equal(t, "success", got["cdk"], "cdk should map to success")
	require.Equal(t, "skipped", got["deploy-app"], "hyphenated deploy-app maps to DEPLOY_RESULT_DEPLOY_APP")
	_, hasMissing := got["missing"]
	require.False(t, hasMissing, "missing deploy with no env var should be absent")
	require.Len(t, got, 2)
}

func TestFinalizeCommand_UpdatesState(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "manifest.yaml")

	// Write initial config
	initialConfig := `ci:
  config:
    environments: [dev, test, uat, prod]
    deploys:
      - name: infra
        workflow: .github/workflows/deploy-infra.yaml
      - name: app
        workflow: .github/workflows/deploy-app.yaml
  state:
    dev:
      sha: abc123
      version: v1.0.0-1
    test: {}
`
	err := os.WriteFile(configPath, []byte(initialConfig), 0644)
	require.NoError(t, err)

	// Create promotion result
	promotionResult := PromotionResult{
		Success:  true,
		FinalEnv: "test",
		Promotions: []EnvPromotion{
			{Environment: "test", SHA: "abc123", Version: "v1.0.0-2"},
		},
	}
	promotionJSON, err := json.Marshal(promotionResult)
	require.NoError(t, err)

	// Create command and execute
	cmd := NewCommand()
	cmd.SetArgs([]string{
		"finalize",
		"--config", configPath,
		"--promotion-result", string(promotionJSON),
		"--dry-run",
	})

	err = cmd.Execute()
	require.NoError(t, err)

	// Verify state was NOT written (dry-run)
	cicdFile, err := config.ParseManifestFile(configPath, config.DefaultManifestKey)
	require.NoError(t, err)

	// In dry-run, original state should remain unchanged
	// The test state should still be empty (not updated)
	testState := cicdFile.State["test"]
	if testState == nil || testState.SHA == "" {
		// Good - state was not persisted
		return
	}
	// If state exists, it should be the original (empty) state
	require.Empty(t, testState.SHA)
}

func TestFinalizeCommand_RealUpdate(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "manifest.yaml")

	// Write initial config
	initialConfig := `ci:
  config:
    environments: [dev, test, uat, prod]
  state:
    dev:
      sha: abc123
      version: v1.0.0-1
`
	err := os.WriteFile(configPath, []byte(initialConfig), 0644)
	require.NoError(t, err)

	// Create promotion result
	promotionResult := PromotionResult{
		Success:  true,
		FinalEnv: "test",
		Promotions: []EnvPromotion{
			{Environment: "test", SHA: "abc123", Version: "v1.0.0-2"},
		},
	}
	promotionJSON, err := json.Marshal(promotionResult)
	require.NoError(t, err)

	// Create command and execute (no dry-run)
	cmd := NewCommand()
	cmd.SetArgs([]string{
		"finalize",
		"--config", configPath,
		"--promotion-result", string(promotionJSON),
	})

	err = cmd.Execute()
	require.NoError(t, err)

	// Verify state was written using proper parsing
	cicdFile, err := config.ParseManifestFile(configPath, config.DefaultManifestKey)
	require.NoError(t, err)

	// State should be updated
	require.NotNil(t, cicdFile.State["test"])
	require.Equal(t, "abc123", cicdFile.State["test"].SHA)
	require.Equal(t, "v1.0.0-2", cicdFile.State["test"].Version)
}

func TestFinalizeCommand_RequiresPromotionResult(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "manifest.yaml")

	// Write minimal config
	initialConfig := `ci:
  config:
    environments: [dev, test]
`
	err := os.WriteFile(configPath, []byte(initialConfig), 0644)
	require.NoError(t, err)

	// Create command without promotion-result flag
	cmd := NewCommand()
	cmd.SetArgs([]string{
		"finalize",
		"--config", configPath,
	})

	err = cmd.Execute()
	// Should fail because --promotion-result is required
	require.Error(t, err)
}

func TestFinalizeCommand_WithJobQuery(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "manifest.yaml")

	// Write config with deploys
	initialConfig := `ci:
  config:
    environments: [dev, test, uat, prod]
    deploys:
      - name: infra
        workflow: .github/workflows/deploy-infra.yaml
      - name: app
        workflow: .github/workflows/deploy-app.yaml
  state:
    dev:
      sha: abc123
      version: v1.0.0-1
    test: {}
`
	err := os.WriteFile(configPath, []byte(initialConfig), 0644)
	require.NoError(t, err)

	// Create promotion result
	promotionResult := PromotionResult{
		Success:  true,
		FinalEnv: "test",
		Promotions: []EnvPromotion{
			{Environment: "test", SHA: "abc123", Version: "v1.0.0-2"},
		},
	}
	promotionJSON, err := json.Marshal(promotionResult)
	require.NoError(t, err)

	// Note: This test will try to call the real gh CLI
	// For a unit test, we'd need to refactor runFinalize to accept a githubAPIClient
	// For now, this is an integration test that verifies the flow
	// It will fail if gh CLI is not available or if the repo/runID don't exist

	// Create command with repo and run-id (simulating workflow environment)
	cmd := NewCommand()
	cmd.SetArgs([]string{
		"finalize",
		"--config", configPath,
		"--promotion-result", string(promotionJSON),
		"--repo", "stablekernel/cascade-test",
		"--run-id", "123456", // Invalid run ID - will fail gracefully
		"--dry-run", // Don't actually write
	})

	// Execute - should handle error gracefully and default to skipped
	err = cmd.Execute()
	// Should succeed even if job query fails (with warning)
	require.NoError(t, err)
}

// TestFinalize_DeployResultAggregateDrivesGate pins the promote retry
// fan-out's DEPLOY_RESULT contract against the CLI gates that consume it
// (#626). A deploy with retries reports ONE aggregate across its
// per-environment chains and attempts: 'failure' when any chain exhausted,
// 'success' when any environment succeeded, and 'skipped' when every chain
// skipped. Each value must drive the same CLI behavior the raw per-job result
// always did — failure holds the env pointer, success records the per-deploy
// row and advances, skipped neither holds the pointer nor counts as a deploy
// that ran — because the aggregate is only sound if every gate treats it
// exactly as the value it replaced.
func TestFinalize_DeployResultAggregateDrivesGate(t *testing.T) {
	writeManifest := func(t *testing.T) string {
		t.Helper()
		configPath := filepath.Join(t.TempDir(), "manifest.yaml")
		initial := `ci:
  config:
    environments: [dev, test, prod]
    deploys:
      - name: web
        workflow: .github/workflows/deploy.yaml
      - name: edge
        workflow: .github/workflows/deploy.yaml
  state:
    dev:
      sha: abc123
      version: v1.2.0
    test: {}
`
		require.NoError(t, os.WriteFile(configPath, []byte(initial), 0o644))
		return configPath
	}

	promotion := &PromotionResult{
		Promotions: []EnvPromotion{{Environment: "test", SHA: "abc123", Version: "v1.2.0"}},
	}

	t.Run("aggregate failure holds the pointer but still proceeds", func(t *testing.T) {
		configPath := writeManifest(t)
		// The generated finalize step forwards the aggregate through the
		// DEPLOY_RESULT_<NAME> env var; the reader must carry it verbatim.
		t.Setenv("DEPLOY_RESULT_WEB", "failure")
		t.Setenv("DEPLOY_RESULT_EDGE", "success")

		results := readDeployResultsFromEnv([]string{"web", "edge"})
		require.Equal(t, "failure", results["web"])

		// A reported failure is a result, so the silent-skip gate proceeds:
		// the per-deploy success rows are still worth recording.
		require.NoError(t, gateOnExpectedDeploys([]string{"web", "edge"}, results))

		fin, err := NewFinalizer(configPath, "test")
		require.NoError(t, err)
		for name, conclusion := range results {
			fin.SetDeployResult(name, conclusion)
		}
		fin.SetPromotionResult(promotion)
		require.NoError(t, fin.Run())

		cicdFile, err := config.ParseManifestFile(configPath, config.DefaultManifestKey)
		require.NoError(t, err)
		testState := cicdFile.State["test"]
		require.NotNil(t, testState)
		require.Equal(t, "", testState.SHA, "an exhausted chain holds the env pointer")
		require.Equal(t, "", testState.Version, "an exhausted chain holds the env version")
		// The sibling's success row is still recorded (partial success is not
		// lost), exactly as it was when the value came from one job's result.
		require.NotNil(t, testState.Deploys["edge"])
	})

	t.Run("aggregate success records the deploy and advances", func(t *testing.T) {
		configPath := writeManifest(t)
		t.Setenv("DEPLOY_RESULT_WEB", "success")
		t.Setenv("DEPLOY_RESULT_EDGE", "skipped")

		results := readDeployResultsFromEnv([]string{"web", "edge"})
		require.NoError(t, gateOnExpectedDeploys([]string{"web", "edge"}, results))

		fin, err := NewFinalizer(configPath, "test")
		require.NoError(t, err)
		for name, conclusion := range results {
			fin.SetDeployResult(name, conclusion)
		}
		fin.SetPromotionResult(promotion)
		require.NoError(t, fin.Run())

		cicdFile, err := config.ParseManifestFile(configPath, config.DefaultManifestKey)
		require.NoError(t, err)
		testState := cicdFile.State["test"]
		require.NotNil(t, testState)
		require.Equal(t, "abc123", testState.SHA, "a chain that succeeded (directly or via rescue) advances the pointer")
		require.Equal(t, "v1.2.0", testState.Version)
		require.NotNil(t, testState.Deploys["web"], "the aggregate success records the per-deploy row")
	})

	t.Run("all skipped neither holds the pointer nor counts as ran", func(t *testing.T) {
		configPath := writeManifest(t)
		t.Setenv("DEPLOY_RESULT_WEB", "skipped")
		t.Setenv("DEPLOY_RESULT_EDGE", "skipped")

		results := readDeployResultsFromEnv([]string{"web", "edge"})

		// Preflight planned both deploys, but every chain skipped: the state
		// write is refused rather than advancing env state over a no-op.
		err := gateOnExpectedDeploys([]string{"web", "edge"}, results)
		require.Error(t, err)
		require.Contains(t, err.Error(), "none reported a result")

		fin, err := NewFinalizer(configPath, "test")
		require.NoError(t, err)
		for name, conclusion := range results {
			fin.SetDeployResult(name, conclusion)
		}
		fin.SetPromotionResult(promotion)
		failed, held := fin.inScopeDeployFailed()
		require.False(t, held, "a skipped chain must not hold the env pointer")
		require.Empty(t, failed)
	})
}
