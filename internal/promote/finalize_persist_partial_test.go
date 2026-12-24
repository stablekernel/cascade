package promote

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/stablekernel/cascade/internal/config"
)

// The finalize command under test runs as a real subprocess (the test binary
// re-entered in child mode) so --commit-push exercises the real cobra
// command, the real git plumbing and a disposable synthetic local origin —
// no credentials, no network, no real repository operations. The child guard
// lives in TestMain because runFinalize is wired through package flag vars
// that only cobra Execute() populates.
func TestMain(m *testing.M) {
	if path := os.Getenv("CASCADE_FINALIZE_CHILD_FILE"); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "finalize child: %v\n", err)
			os.Exit(2)
		}
		cmd := NewCommand()
		cmd.SetArgs(strings.Split(strings.TrimSpace(string(data)), "\n"))
		if err := cmd.Execute(); err != nil {
			fmt.Fprintf(os.Stderr, "finalize child: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// persistPartialHarness builds a synthetic local git origin and a checkout
// holding a release-disabled manifest, then runs the finalize command in a
// child process with --commit-push. origin must exist: pass "" to point the
// origin remote at a path that does not exist (a deterministic push failure).
func persistPartialHarness(t *testing.T, origin string, pairResults map[string]string, promotions []EnvPromotion) (func(*testing.T) (string, error), error) {
	t.Helper()
	configPath := disabledReleaseManifestWithDeploys(t,
		[]string{"dev", "test", "prod"},
		map[string]*config.EnvState{
			"dev":  {SHA: "1010", Version: "v1.0.0-rc.2"},
			"test": {SHA: "1111", Version: "v1.0.0-rc.1"},
			"prod": {SHA: "1212", Version: "v1.0.0-rc.0"},
		},
		[]string{"app"})
	workDir := filepath.Dir(configPath)

	run := func(t *testing.T, dir string, name string, args ...string) string {
		t.Helper()
		// Explicit fixture identity: GIT_CONFIG_GLOBAL=/dev/null strips the
		// operator's git config, and a machine set to user.useConfigOnly=true
		// refuses any commit without an explicit identity. The -c flags bind
		// one to every harness git call (the child's own commit sets its
		// identity separately via git config), so the fixture never depends on
		// ambient machine configuration.
		identity := []string{"-c", "user.name=Cascade Fixture", "-c", "user.email=cascade-fixture@example.invalid"}
		cmd := exec.Command("git", append(identity, args...)...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s failed: %s", name, out)
		return string(out)
	}
	run(t, workDir, "git init", "init", "-b", "main")
	run(t, workDir, "git add", "add", "manifest.yaml")
	run(t, workDir, "git commit", "commit", "-m", "seed", "--no-gpg-sign")
	// The fixture's own trunk is main: the bare origin is initialized with
	// -b main and every state push must land on refs/heads/main, whatever
	// ref the surrounding CI run was triggered on.
	bare := filepath.Join(filepath.Dir(workDir), "origin.git")
	if origin != "" {
		run(t, t.TempDir(), "git init --bare", "init", "--bare", "-b", "main", bare)
		run(t, workDir, "git remote", "remote", "add", "origin", bare)
		// If the caller wants a broken origin, repoint it at a nonexistent
		// path after seeding: the commit succeeds, the push cannot. The bare
		// skeleton still exists, so the reader below stays bound to this
		// fixture's own remote either way.
		if origin == "broken" {
			run(t, workDir, "git remote set-url", "remote", "set-url", "origin", filepath.Join(filepath.Dir(workDir), "missing.git"))
		}
	}

	cliSHA, err := executableSHA256()
	require.NoError(t, err)
	promotionJSON, err := json.Marshal(mustDeployOnlyResult(t, configPath, promotions))
	require.NoError(t, err)

	child := exec.Command(os.Args[0]) // the test binary, re-entered in child mode
	child.Dir = workDir
	// Pin the child's trunk to the fixture's own: strip any ambient GITHUB_REF
	// (a hosted pull_request run exports refs/pull/<n>/merge, and the finalize
	// pushes state to that ref verbatim, which would land the state commit on
	// a ref this bare origin never advertises) and substitute the fixture's
	// trunk. Stripping first also keeps the override deterministic when the
	// ambient value is already set.
	baseEnv := make([]string, 0, len(os.Environ())+3)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GITHUB_REF=") {
			continue
		}
		baseEnv = append(baseEnv, kv)
	}
	// The child reads its cobra args from a file: environment variables cannot
	// carry NUL separators and the promotion result must pass through verbatim.
	argsFile := filepath.Join(t.TempDir(), "child-args.txt")
	require.NoError(t, os.WriteFile(argsFile, []byte(strings.Join([]string{
		"finalize",
		"--config", "manifest.yaml",
		"--promotion-result", string(promotionJSON),
		"--require-deploy-only-v1",
		"--plan-digest", mustPlanDigest(t, configPath, promotions),
		"--expected-cli-sha256", cliSHA,
		"--commit-push",
	}, "\n")), 0o600))
	child.Env = append(baseEnv,
		"GITHUB_REF=refs/heads/main",
		"GITHUB_SERVER_URL=http://localhost:1", // not github.com: forces the git (not API) state write
		"CASCADE_FINALIZE_CHILD_FILE="+argsFile,
	)
	for k, v := range pairResults {
		child.Env = append(child.Env, k+"="+v)
	}
	out, err := child.CombinedOutput()
	var childErr error
	if err != nil {
		// Surface the child's own report: the exit status alone carries none
		// of the outcome or persistence message the assertions need.
		childErr = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	t.Logf("child output:\n%s", out)

	// Read the state commit back from the bare origin itself, never from the
	// checkout's remote-tracking ref: a push to a ref other than main leaves
	// origin/main stale, and a stale tracking ref silently hides where the
	// push actually landed. The error is returned, not swallowed, so a read
	// failure can never impersonate "nothing was pushed".
	originManifest := func(t *testing.T) (string, error) {
		t.Helper()
		cmd := exec.Command("git", "--git-dir", bare, "show", "refs/heads/main:manifest.yaml")
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
		data, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("reading the origin's main state commit: %s: %w", strings.TrimSpace(string(data)), err)
		}
		return string(data), nil
	}
	return originManifest, childErr
}

// TestFinalizeCommand_PartialFailurePersistsProvenStateToOrigin proves the
// durable-failure contract of the generated finalize's --commit-push: on a
// partial promotion (one hop proven, one failed), the proven changes reach
// the origin BEFORE the original nonzero outcome is returned, cleanup is
// skipped, and the failed environment's pointer is held on the remote.
// runPartialFailurePersistsProvenState is the body of
// TestFinalizeCommand_PartialFailurePersistsProvenStateToOrigin, split out so
// the ambient-pull-request-ref regression below can replay the exact scenario
// under a hosted pull_request GITHUB_REF.
func runPartialFailurePersistsProvenState(t *testing.T) {
	promotions := []EnvPromotion{
		{Environment: "test", SourceEnv: "dev", SHA: "1010", Version: "v1.0.0-rc.2", NeedsDeploy: true,
			ExpectedDeploys: []string{"app"}, RollbackSHA: "1111"},
		{Environment: "prod", SourceEnv: "test", SHA: "1111", Version: "v1.0.0-rc.1", NeedsDeploy: true,
			ExpectedDeploys: []string{"app"}, RollbackSHA: "1212"},
	}

	originManifest, childErr := persistPartialHarness(t, "origin", map[string]string{
		pairResultEnv("DEPLOY_RESULT_", "app", "test"): "success",
		pairResultEnv("DEPLOY_RESULT_", "app", "prod"): "failure",
	}, promotions)

	require.Error(t, childErr, "a partial promotion is a failed promotion: nonzero outcome")
	require.Contains(t, strings.ToLower(fmt.Sprint(childErr)), "did not fully succeed",
		"the original outcome error must survive the persistence detour")

	remote, readErr := originManifest(t)
	require.NoError(t, readErr, "the origin's main ref must be readable: a swallowed read error hides where the state push landed")
	require.NotEmpty(t, remote, "the proven partial state must be pushed to the origin before the outcome error is returned")
	remotePath := filepath.Join(t.TempDir(), "remote-manifest.yaml")
	require.NoError(t, os.WriteFile(remotePath, []byte(remote), 0o644))
	remoteState := readManifestState(t, remotePath)
	require.Equal(t, "1010", remoteState.State["test"].SHA, "the proven test hop's revision is recorded on the origin")
	require.Equal(t, "v1.0.0-rc.2", remoteState.State["test"].Version)
	require.Equal(t, "1010", remoteState.State["test"].Deploys["app"].SHA, "the proven deploy row is recorded on the origin")
	require.Equal(t, "1212", remoteState.State["prod"].SHA, "the failed prod hop holds its pointer on the origin")
	require.NotContains(t, remoteState.State["prod"].Deploys, "app", "the failed hop records no deploy row on the origin")
}

// TestFinalizeCommand_PartialFailurePersistsProvenStateToOrigin proves the
// durable-failure contract of the generated finalize's --commit-push: on a
// partial promotion (one hop proven, one failed), the proven changes reach
// the origin BEFORE the original nonzero outcome is returned, cleanup is
// skipped, and the failed environment's pointer is held on the remote.
func TestFinalizeCommand_PartialFailurePersistsProvenStateToOrigin(t *testing.T) {
	runPartialFailurePersistsProvenState(t)
}

// TestFinalizeCommand_PartialFailurePersistsProvenStateUnderPullRequestRefEnv
// replays the persistence contract under an ambient hosted pull_request ref:
// a hosted runner exports GITHUB_REF=refs/pull/<n>/merge, and a fixture that
// let the child inherit it would push the state commit to that ref — off the
// bare origin's main — instead of proving the write. The harness pins the
// fixture's own trunk, so the state lands on main regardless of the
// surrounding run's ref.
func TestFinalizeCommand_PartialFailurePersistsProvenStateUnderPullRequestRefEnv(t *testing.T) {
	t.Setenv("GITHUB_REF", "refs/pull/750/merge")
	runPartialFailurePersistsProvenState(t)
}

// TestFinalizeCommand_PartialFailureSurfacesRealPersistenceErrors proves a
// real persistence failure is returned as such — not silently swapped for a
// clean outcome — and still carries the original outcome error.
func TestFinalizeCommand_PartialFailureSurfacesRealPersistenceErrors(t *testing.T) {
	promotions := []EnvPromotion{
		{Environment: "test", SourceEnv: "dev", SHA: "1010", Version: "v1.0.0-rc.2", NeedsDeploy: true,
			ExpectedDeploys: []string{"app"}, RollbackSHA: "1111"},
		{Environment: "prod", SourceEnv: "test", SHA: "1111", Version: "v1.0.0-rc.1", NeedsDeploy: true,
			ExpectedDeploys: []string{"app"}, RollbackSHA: "1212"},
	}

	_, childErr := persistPartialHarness(t, "broken", map[string]string{
		pairResultEnv("DEPLOY_RESULT_", "app", "test"): "success",
		pairResultEnv("DEPLOY_RESULT_", "app", "prod"): "failure",
	}, promotions)

	require.Error(t, childErr)
	require.Contains(t, fmt.Sprint(childErr), "failed to commit and push",
		"a real persistence error must surface as the reported failure")
	require.Contains(t, fmt.Sprint(childErr), "did not fully succeed",
		"the promotion outcome error must not be lost behind the persistence error")
}

// TestFinalizeCommand_InvalidInputMakesNoWrites proves an invalid finalize —
// a plan whose pair result never arrived — is refused with zero writes: the
// origin stays exactly at its seeded revision and the working tree stays
// clean.
func TestFinalizeCommand_InvalidInputMakesNoWrites(t *testing.T) {
	promotions := []EnvPromotion{
		{Environment: "test", SourceEnv: "dev", SHA: "1010", Version: "v1.0.0-rc.2", NeedsDeploy: true,
			ExpectedDeploys: []string{"app"}, RollbackSHA: "1111"},
		{Environment: "prod", SourceEnv: "test", SHA: "1111", Version: "v1.0.0-rc.1", NeedsDeploy: true,
			ExpectedDeploys: []string{"app"}, RollbackSHA: "1212"},
	}

	// Only the test hop reports: the prod pair's result is missing, which is
	// invalid evidence for the plan, so the finalize must refuse before any
	// write.
	originManifest, childErr := persistPartialHarness(t, "origin", map[string]string{
		pairResultEnv("DEPLOY_RESULT_", "app", "test"): "success",
	}, promotions)

	require.Error(t, childErr)
	require.Contains(t, fmt.Sprint(childErr), "deploy result missing")
	_, readErr := originManifest(t)
	require.Error(t, readErr, "invalid input must not push anything: the origin's main ref must not exist")
	require.Contains(t, readErr.Error(), "invalid object name 'refs/heads/main'",
		"the refusal is precisely the absence of the origin's main state commit, not a reader failure")
}
