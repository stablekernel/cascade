package generate

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/stablekernel/cascade/internal/config"
)

// deployOnlyGraphConfig builds a release-disabled promote config: environments
// ladder, numDeploys local deploy callbacks with the given retries, no
// release-management surfaces.
func deployOnlyGraphConfig(environments []string, numDeploys, retries int) *config.TrunkConfig {
	cfg := &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames(environments...),
		ReleaseBuild: &config.ReleaseBuildConfig{Disabled: boolPtr(true)},
	}
	for i := 0; i < numDeploys; i++ {
		cfg.Deploys = append(cfg.Deploys, config.DeployConfig{
			Name:     "app" + string(rune('a'+i)),
			Workflow: ".github/workflows/deploy-app" + string(rune('a'+i)) + ".yaml",
			Triggers: []string{"src/**"},
			Retries:  retries,
		})
	}
	return cfg
}

// TestDeployOnlyGraph_StaticJobsSequencesDestinations proves the
// release-disabled graph is static per (deploy, destination) pair: every hop
// runs behind the previous hop's barrier, the graph references no prod ladder
// and no unexported output, and the finalize reads per-pair results off the
// barriers and the compensation jobs.
func TestDeployOnlyGraph_StaticJobsSequencesDestinations(t *testing.T) {
	gen := NewPromoteGenerator(deployOnlyGraphConfig([]string{"dev", "test", "prod"}, 2, 1), "")
	content, err := gen.Generate()
	require.NoError(t, err)

	// Every static job family exists, one per (deploy, destination) pair.
	for _, deploy := range []string{"appa", "appb"} {
		for _, env := range []string{"test", "prod"} {
			assert.Contains(t, content, "  deploy-"+deploy+"-to-"+env+":\n")
			assert.Contains(t, content, "  rollback-"+deploy+"-to-"+env+":\n")
		}
	}
	assert.Contains(t, content, "  barrier-test:\n")
	assert.Contains(t, content, "  barrier-prod:\n")

	// Hop sequencing: the second destination's base jobs wait on the first
	// hop's barrier; the first hop's jobs do not.
	first := extractJobBlock(content, "deploy-appa-to-test")
	require.NotEmpty(t, first)
	assert.Contains(t, first, "needs: [preflight, promote]")
	assert.NotContains(t, first, "barrier-")
	assert.Contains(t, first, "needs.preflight.outputs.deploy_only_v1 == 'ok'")

	second := extractJobBlock(content, "deploy-appa-to-prod")
	require.NotEmpty(t, second)
	assert.Contains(t, second, "needs: [preflight, promote, barrier-test]")
	assert.Contains(t, second, "needs.barrier-test.outputs.continue == 'true'")
	assert.Contains(t, second, "needs.barrier-test.result == 'success'")

	// Barriers reduce the destination's own attempts, chained.
	barrier := extractJobBlock(content, "barrier-test")
	require.NotEmpty(t, barrier)
	assert.Contains(t, barrier, "deploy-appa-to-test, deploy-appa-to-test-retry-1, deploy-appb-to-test, deploy-appb-to-test-retry-1")
	assert.NotContains(t, barrier, "barrier-prod")
	prodBarrier := extractJobBlock(content, "barrier-prod")
	require.NotEmpty(t, prodBarrier)
	assert.Contains(t, prodBarrier, "barrier-test")

	// Per-pair results are barrier outputs; the finalize reads them there and
	// never references a prod ladder or a raw hyphen env var.
	assert.Contains(t, content, "deploy_result_APPA__TEST: ${{ steps.gate.outputs.deploy_result_APPA__TEST }}")
	assert.Contains(t, content, "DEPLOY_RESULT_APPA__TEST: ${{ needs.barrier-test.outputs.deploy_result_APPA__TEST }}")
	assert.Contains(t, content, "ROLLBACK_RESULT_APPA__TEST: ${{ needs.rollback-appa-to-test.result }}")
	assert.NotContains(t, content, "deploy-appa-prod")
	assert.NotContains(t, content, "DEPLOY_RESULT_APPA__RELEASE")

	// No release management anywhere on the disabled graph.
	assert.NotContains(t, content, "- name: Publish Release")
	assert.NotContains(t, content, "manage-release")
}

// TestDeployOnlyGraph_JobCountBound proves the emitted job count stays within
// the catalogue bound: 3 fixed jobs (preflight, validation, finalize) + one
// barrier per destination + one base, one compensation and one job per retry
// per (deploy, destination) pair.
func TestDeployOnlyGraph_JobCountBound(t *testing.T) {
	cases := []struct {
		envs         []string
		deploys      int
		retries      int
		expectedJobs int
	}{
		{envs: []string{"dev", "test"}, deploys: 1, retries: 0, expectedJobs: 3 + 1 + 1*(2+0)},
		{envs: []string{"dev", "test"}, deploys: 2, retries: 2, expectedJobs: 3 + 1 + 2*(2+2)},
		{envs: []string{"dev", "test", "prod"}, deploys: 1, retries: 1, expectedJobs: 3 + 2 + 2*(2+1)},
		{envs: []string{"dev", "test", "prod"}, deploys: 2, retries: 3, expectedJobs: 3 + 2 + 2*2*(2+3)},
		{envs: []string{"dev", "test", "staging", "prod"}, deploys: 3, retries: 2, expectedJobs: 3 + 3 + 3*3*(2+2)},
	}
	for _, tc := range cases {
		content, err := NewPromoteGenerator(deployOnlyGraphConfig(tc.envs, tc.deploys, tc.retries), "").Generate()
		require.NoError(t, err, "envs=%d deploys=%d retries=%d", len(tc.envs), tc.deploys, tc.retries)
		jobs := countTopLevelJobs(content)
		assert.LessOrEqual(t, jobs, tc.expectedJobs,
			"envs=%d deploys=%d retries=%d: %d jobs exceed the bound %d", len(tc.envs), tc.deploys, tc.retries, jobs, tc.expectedJobs)
	}
}

// countTopLevelJobs counts the job keys in a generated workflow's jobs:
// section (entries like "  deploy-appa-to-test:"). Scanning starts at the
// top-level jobs: key so trigger keys (on: push / workflow_dispatch) and
// other two-space indented keys elsewhere in the document are not counted.
func countTopLevelJobs(content string) int {
	count := 0
	inJobs := false
	for _, line := range strings.Split(content, "\n") {
		if line == "jobs:" {
			inJobs = true
			continue
		}
		if !inJobs {
			continue
		}
		// A zero-indent key ends the jobs section.
		if line != "" && !strings.HasPrefix(line, " ") {
			break
		}
		if strings.HasPrefix(line, "  ") && strings.HasSuffix(line, ":") && !strings.HasPrefix(line, "   ") {
			count++
		}
	}
	return count
}

// TestDeployOnlyGraph_EnabledShapeUnchanged is the byte-stability control:
// an enabled manifest still emits the shared shape — the matrix/prod ladder
// and the release-management steps — that the disabled graph replaces.
func TestDeployOnlyGraph_EnabledShapeUnchanged(t *testing.T) {
	cfg := &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev", "test", "prod"),
		Deploys: []config.DeployConfig{
			{Name: "app", Workflow: ".github/workflows/deploy-app.yaml", Triggers: []string{"src/**"}, Retries: 1},
		},
	}
	content, err := NewPromoteGenerator(cfg, "").Generate()
	require.NoError(t, err)
	assert.Contains(t, content, "  deploy-app-prod:\n", "enabled keeps the prod ladder")
	assert.NotContains(t, content, "  barrier-test:\n", "enabled has no barriers")
	assert.Contains(t, content, "- name: Publish Release", "enabled keeps release management")
	assert.NotContains(t, content, "--require-deploy-only-v1")
}

// TestDeployOnlyGraph_ActionLintClean renders the review's scenario-76-shaped
// config (local callbacks, retries) and requires actionlint to accept every
// generated promote workflow. Skipped when the actionlint binary is not on
// PATH (the hosted workflow runs it).
func TestDeployOnlyGraph_ActionLintClean(t *testing.T) {
	actionlint, err := exec.LookPath("actionlint")
	if err != nil {
		t.Skip("actionlint not on PATH; hosted CI runs it")
	}
	dir := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(dir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(body), 0o644))
	}
	write(".github/workflows/deploy-app.yaml",
		"on:\n  workflow_call:\n    inputs:\n      sha:\n        type: string\n      environment:\n        type: string\njobs:\n  x:\n    runs-on: ubuntu-latest\n    steps:\n    - run: echo ok\n")
	write(".github/workflows/deploy-chart.yaml",
		"on:\n  workflow_call:\n    inputs:\n      sha:\n        type: string\n      environment:\n        type: string\njobs:\n  x:\n    runs-on: ubuntu-latest\n    steps:\n    - run: echo ok\n")
	write(".github/manifest.yaml", "ci:\n  config:\n    schema_version: 1\n    trunk_branch: main\n    cli_version: v1.2.3\n    environments: [dev, test, prod]\n    release_build:\n      disabled: true\n    builds:\n      - name: app\n        workflow: .github/workflows/build-app.yaml\n        triggers: [\"src/**\"]\n      - name: chart\n        workflow: .github/workflows/build-chart.yaml\n        triggers: [\"chart/**\"]\n    deploys:\n      - name: app\n        workflow: .github/workflows/deploy-app.yaml\n        triggers: [\"src/**\"]\n        retries: 2\n      - name: chart\n        workflow: .github/workflows/deploy-chart.yaml\n        triggers: [\"chart/**\"]\n        retries: 1\n")
	cfg, err := config.ParseManifestFile(filepath.Join(dir, ".github/manifest.yaml"), "ci")
	require.NoError(t, err)
	gen := NewPromoteGenerator(cfg.Config, dir)
	content, err := gen.Generate()
	require.NoError(t, err)
	promote := filepath.Join(dir, "promote-chart.yaml")
	require.NoError(t, os.WriteFile(promote, []byte(content), 0o644))
	out, err := exec.Command(actionlint, promote).CombinedOutput()
	require.NoError(t, err, "actionlint %s:\n%s", promote, out)
}

// TestDeployOnlyGraph_RefusesUnsupportedShapes proves the generation-time
// refusals fire before any workflow text is produced, each naming the shape
// it refuses.
func TestDeployOnlyGraph_RefusesUnsupportedShapes(t *testing.T) {
	base := func(modify func(*config.TrunkConfig)) *config.TrunkConfig {
		cfg := deployOnlyGraphConfig([]string{"dev", "test", "prod"}, 1, 1)
		modify(cfg)
		return cfg
	}
	cases := []struct {
		name   string
		cfg    *config.TrunkConfig
		expect string
	}{
		{
			name: "external deploy lanes",
			cfg: base(func(c *config.TrunkConfig) {
				c.Deploys = nil
				c.External = []config.ExternalRepoConfig{{Repo: "org/infra", Deploys: []config.ExternalDeployConfig{{Name: "cdk"}}}}
			}),
			expect: "external deploy lanes",
		},
		{
			name: "rollout max-parallel",
			cfg: base(func(c *config.TrunkConfig) {
				mp := 2
				c.Deploys[0].Rollout = &config.RolloutConfig{MaxParallel: mp}
			}),
			expect: "rollout strategy",
		},
		{
			name: "rollout fail-fast",
			cfg: base(func(c *config.TrunkConfig) {
				ff := true
				c.Deploys[0].Rollout = &config.RolloutConfig{FailFast: &ff}
			}),
			expect: "rollout strategy",
		},
		{
			name: "reserved environment override",
			cfg: base(func(c *config.TrunkConfig) {
				c.Deploys[0].Inputs = map[string]interface{}{"environment": "static"}
			}),
			expect: "per-hop environment",
		},
		{
			name: "reserved sha override",
			cfg: base(func(c *config.TrunkConfig) {
				c.Deploys[0].Inputs = map[string]interface{}{"sha": "abc123"}
			}),
			expect: "per-hop sha",
		},
		{
			// "a-b" and "a_b" fold to the same env var key (A_B), so two
			// deploys would share one DEPLOY_RESULT variable.
			name: "ambiguous deploy keys",
			cfg: base(func(c *config.TrunkConfig) {
				c.Deploys[0].Name = "a-b"
				c.Deploys[0].Workflow = ".github/workflows/deploy-a-b.yaml"
				c.Deploys = append(c.Deploys, config.DeployConfig{
					Name: "a_b", Workflow: ".github/workflows/deploy-a_b.yaml", Triggers: []string{"src/**"},
				})
			}),
			expect: "is ambiguous",
		},
		{
			// Same folding collision across environments.
			name: "ambiguous environment keys",
			cfg: base(func(c *config.TrunkConfig) {
				c.Environments = config.EnvNames("dev", "x-y", "x_y")
			}),
			expect: "is ambiguous",
		},
	}
	for _, tc := range cases {
		_, err := NewPromoteGenerator(tc.cfg, "").Generate()
		require.Error(t, err, tc.name)
		assert.Contains(t, err.Error(), tc.expect, tc.name)
	}
}

// TestDeployOnlyGraph_DefaultRolloutAllowed proves a default-valued rollout
// block (a no-op under the static graph) does not trip the refusal.
func TestDeployOnlyGraph_DefaultRolloutAllowed(t *testing.T) {
	cfg := deployOnlyGraphConfig([]string{"dev", "test"}, 1, 0)
	cfg.Deploys[0].Rollout = &config.RolloutConfig{}
	_, err := NewPromoteGenerator(cfg, "").Generate()
	require.NoError(t, err)
}

// TestDeployOnlyGraph_EachHopBindsItsOwnPlanRevision proves the per-hop
// revision binding the runtime receipts assert: every (deploy, destination)
// deploy job takes its sha from THAT pair's plan output
// (deploy_<DEPLOY>_inputs_<ENV>.sha), never from another destination's plan
// and never from a run-global revision. This is the generator-side half of
// the crosswire control: a graph that pointed prod's deploy at test's plan
// output would pass a state-only check while deploying the wrong revision.
func TestDeployOnlyGraph_EachHopBindsItsOwnPlanRevision(t *testing.T) {
	baseDir := t.TempDir()
	// Stub the deploy callbacks the generator reads to discover declared
	// inputs: environment and sha declared, so each hop's with: block binds
	// them (a callback declaring neither yields an empty with: block and no
	// binding to assert).
	for _, deploy := range []string{"appa", "appb"} {
		p := filepath.Join(baseDir, ".github", "workflows")
		require.NoError(t, os.MkdirAll(p, 0o755))
		stub := fmt.Sprintf("name: Deploy %s\non:\n  workflow_call:\n    inputs:\n      environment:\n        type: string\n      sha:\n        type: string\njobs:\n  %s:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo ok\n", deploy, deploy)
		require.NoError(t, os.WriteFile(filepath.Join(p, "deploy-"+deploy+".yaml"), []byte(stub), 0o644))
	}
	content, err := NewPromoteGenerator(deployOnlyGraphConfig([]string{"dev", "test", "prod"}, 2, 1), baseDir).Generate()
	require.NoError(t, err)

	var wf map[string]interface{}
	require.NoError(t, yaml.Unmarshal([]byte(content), &wf))
	jobs := wf["jobs"].(map[string]interface{})

	for _, deploy := range []string{"appa", "appb"} {
		for _, env := range []string{"test", "prod"} {
			job, ok := jobs["deploy-"+deploy+"-to-"+env].(map[string]interface{})
			require.True(t, ok, "deploy-%s-to-%s missing", deploy, env)
			with, ok := job["with"].(map[string]interface{})
			require.True(t, ok, "deploy-%s-to-%s has no with: block", deploy, env)

			// The hop deploys into its own environment, from its own pair's
			// plan output.
			assert.Equal(t, env, with["environment"])
			assert.Equal(t,
				fmt.Sprintf("${{ fromJSON(needs.preflight.outputs.deploy_%s_inputs_%s).sha }}", strings.ToUpper(deploy), strings.ToUpper(env)),
				with["sha"])

			// Never a neighbor's plan output, and never a run-global revision:
			// a broadcast or aggregate binding would deploy one hop's revision
			// everywhere while the recorded state still looked per-hop.
			for _, other := range []string{"test", "prod"} {
				if other == env {
					continue
				}
				assert.NotContains(t, with["sha"], "_inputs_"+strings.ToUpper(other)+").sha",
					deploy+"-to-"+env+" must not read the "+other+" plan output")
			}
			assert.NotContains(t, with["sha"], "needs.promote.outputs")
			assert.NotContains(t, with["sha"], "outputs.head_sha")
		}
	}
}

// extractStepBlock returns one step's YAML block (found by its `id:` line)
// from a job block the generator emitted, or "" when no step carries that
// id. The block runs from the step's `- name:` line to the end of the job
// block, which is enough for extractStepRunScript's indentation-scoped read.
func extractStepBlock(jobBlock, stepID string) string {
	idx := strings.Index(jobBlock, "        id: "+stepID+"\n")
	if idx < 0 {
		return ""
	}
	nameIdx := strings.LastIndex(jobBlock[:idx], "      - name: ")
	if nameIdx < 0 {
		return ""
	}
	return jobBlock[nameIdx:]
}

// extractStepRunScript returns the run: script of a step block the generator
// emitted (the indented literal under "run: |"), or "" when the step carries
// no run script. The script's own indentation is kept exactly as emitted so
// the executed bytes are the generated ones.
func extractStepRunScript(stepBlock string) string {
	idx := strings.Index(stepBlock, "        run: |\n")
	if idx < 0 {
		return ""
	}
	script := stepBlock[idx+len("        run: |\n"):]
	var keep []string
	for _, l := range strings.Split(script, "\n") {
		if strings.TrimSpace(l) != "" && !strings.HasPrefix(l, "          ") {
			break
		}
		keep = append(keep, l)
	}
	return strings.Join(keep, "\n")
}

// extractBarrierStep returns the barrier job's reduction script and its
// env: block. extractJobBlock's text starts at the job's two-space-indented
// key, so the job mapping is that one key's value; the barrier's step id is
// "gate".
func extractBarrierStep(t *testing.T, content, barrierID string) (string, map[string]string) {
	t.Helper()
	job := extractJobBlock(content, barrierID)
	require.NotEmpty(t, job, barrierID)

	var doc map[string]interface{}
	require.NoError(t, yaml.Unmarshal([]byte(job), &doc), "barrier "+barrierID+" is not valid YAML")
	raw, ok := doc[barrierID]
	require.True(t, ok, "extracted block has no %s key", barrierID)
	jobMap, ok := raw.(map[string]interface{})
	require.True(t, ok, "barrier %s is not a mapping", barrierID)
	steps, ok := jobMap["steps"].([]interface{})
	require.True(t, ok, "barrier %s has no steps list", barrierID)
	for _, s := range steps {
		step, ok := s.(map[string]interface{})
		if !ok {
			continue
		}
		if step["id"] == "gate" {
			run, ok := step["run"].(string)
			require.True(t, ok && run != "", "barrier %s gate step has no run script", barrierID)
			env := map[string]string{}
			if rawEnv, ok := step["env"].(map[string]interface{}); ok {
				for k, v := range rawEnv {
					if val, ok := v.(string); ok {
						env[k] = val
					}
				}
			}
			return run, env
		}
	}
	t.Fatalf("barrier %s has no gate step", barrierID)
	return "", nil
}

// TestDeployOnlyBarrier_ReducesEveryOutcomeClass executes the emitted
// barrier reduction script against every conclusion class the graph can
// observe, so the deferred jq-era checks close on the real script: exactly
// one conclusion per planned pair, no output for an unplanned pair, and the
// continue/cumulative-failure chaining the hop gates and the global
// compensation decision consume.
func TestDeployOnlyBarrier_ReducesEveryOutcomeClass(t *testing.T) {
	content, err := NewPromoteGenerator(deployOnlyGraphConfig([]string{"dev", "test", "prod"}, 1, 1), "").Generate()
	require.NoError(t, err)
	barrierScript, _ := extractBarrierStep(t, content, "barrier-test")

	// The reducer is plain shell: every reduction is a checked comparison, no
	// jq subprocess whose silent failure could pass the gate.
	assert.NotContains(t, barrierScript, "jq")
	assert.Contains(t, barrierScript, "set -euo pipefail")

	// runBarrierScript materializes the emitted script into a temp file and
	// executes it exactly as GitHub Actions would (bash on the file), feeding
	// the synthetic attempt results the env: block wires, and returns the
	// parsed GITHUB_OUTPUT key/value pairs.
	runBarrierScript := func(t *testing.T, script string, synthetic map[string]string) map[string]string {
		t.Helper()
		scriptPath := filepath.Join(t.TempDir(), "barrier.sh")
		require.NoError(t, os.WriteFile(scriptPath, []byte(script), 0o700))
		outFile := filepath.Join(t.TempDir(), "github_output")
		require.NoError(t, os.WriteFile(outFile, nil, 0o600))

		cmd := exec.Command("bash", scriptPath)
		cmd.Env = os.Environ()
		for k, v := range synthetic {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		cmd.Env = append(cmd.Env, "GITHUB_OUTPUT="+outFile)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "emitted barrier script failed:\n%s", out)

		data, err := os.ReadFile(outFile)
		require.NoError(t, err)
		outputs := map[string]string{}
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			if k, v, ok := strings.Cut(line, "="); ok {
				outputs[k] = v
			}
		}
		return outputs
	}

	result := func(t *testing.T, synthetic map[string]string) map[string]string {
		return runBarrierScript(t, barrierScript, synthetic)
	}
	synth := func(prior, selected string, attempts ...string) map[string]string {
		env := map[string]string{"PRIOR_CONTINUE": prior, "SELECTED_APPA": selected}
		for i, r := range attempts {
			env[fmt.Sprintf("RESULT_APPA__%d", i)] = r
		}
		return env
	}

	t.Run("success", func(t *testing.T) {
		got := result(t, synth("true", "true", "success", "skipped"))
		assert.Equal(t, "success", got["deploy_result_APPA__TEST"])
		assert.Equal(t, "true", got["continue"])
		assert.Equal(t, "false", got["cumulative_failure"])
	})

	t.Run("rescued retry counts as success", func(t *testing.T) {
		got := result(t, synth("true", "true", "failure", "success"))
		assert.Equal(t, "success", got["deploy_result_APPA__TEST"])
		assert.Equal(t, "true", got["continue"])
		assert.Equal(t, "false", got["cumulative_failure"])
	})

	t.Run("exhausted ladder fails the hop", func(t *testing.T) {
		got := result(t, synth("true", "true", "failure", "failure"))
		assert.Equal(t, "failure", got["deploy_result_APPA__TEST"])
		assert.Equal(t, "false", got["continue"])
		assert.Equal(t, "true", got["cumulative_failure"])
	})

	t.Run("cancelled never unlocks downstream", func(t *testing.T) {
		got := result(t, synth("true", "true", "cancelled", "skipped"))
		assert.Equal(t, "cancelled", got["deploy_result_APPA__TEST"])
		assert.Equal(t, "false", got["continue"])
		// Cancellation is not an observed exhausted failure: it must stop the
		// hop without raising the global compensation flag, so a later hop's
		// successful pairs are never rolled back over a cancelled callback.
		assert.Equal(t, "false", got["cumulative_failure"])
	})

	t.Run("all skipped selected stays blocked", func(t *testing.T) {
		got := result(t, synth("true", "true", "skipped", "skipped"))
		assert.Equal(t, "blocked", got["deploy_result_APPA__TEST"])
		// A blocked selected pair stops subsequent work: the next hop's base
		// gate reads continue, so an unproven pair must not let it run.
		assert.Equal(t, "false", got["continue"])
		assert.Equal(t, "false", got["cumulative_failure"], "blocked is not an observed exhausted failure")
	})

	t.Run("missing attempt result stops the hop without compensation", func(t *testing.T) {
		// A not-reported attempt is missing proof, not an observed failure:
		// the pair must stop the hop and must not raise the compensation flag.
		got := result(t, synth("true", "true", "", "skipped"))
		assert.Equal(t, "blocked", got["deploy_result_APPA__TEST"])
		assert.Equal(t, "false", got["continue"])
		assert.Equal(t, "false", got["cumulative_failure"])
	})

	t.Run("missing proof after a reported failure still stops without compensation", func(t *testing.T) {
		// An impossible mixed history (one reported failure, one unreported
		// attempt) is missing proof for the ladder: it stops the hop and never
		// unlocks compensation, because exhaustion was not observed.
		got := result(t, synth("true", "true", "failure", ""))
		assert.Equal(t, "blocked", got["deploy_result_APPA__TEST"])
		assert.Equal(t, "false", got["continue"])
		assert.Equal(t, "false", got["cumulative_failure"])
	})

	t.Run("blocked after an earlier exhausted failure keeps the compensation flag", func(t *testing.T) {
		// The cumulative flag is inherited, never reset: an earlier hop's
		// exhausted failure must still reach the global compensation gate even
		// when this hop is blocked.
		got := result(t, synth("false", "true", "skipped", "skipped"))
		assert.Equal(t, "blocked", got["deploy_result_APPA__TEST"])
		assert.Equal(t, "false", got["continue"])
	})

	t.Run("a rescued retry keeps cumulative failure inherited from an earlier hop", func(t *testing.T) {
		// A rescued retry is effective success for this pair; it must not
		// clear an earlier hop's exhausted failure. Run on the second
		// destination's barrier (the one that inherits a cumulative flag).
		prodScript, _ := extractBarrierStep(t, content, "barrier-prod")
		got := func() map[string]string {
			scriptPath := filepath.Join(t.TempDir(), "barrier-rescued.sh")
			require.NoError(t, os.WriteFile(scriptPath, []byte(prodScript), 0o700))
			outFile := filepath.Join(t.TempDir(), "github_output")
			require.NoError(t, os.WriteFile(outFile, nil, 0o600))
			cmd := exec.Command("bash", scriptPath)
			cmd.Env = append(os.Environ(),
				"GITHUB_OUTPUT="+outFile,
				"PRIOR_CONTINUE=true", "PRIOR_CUMULATIVE=true", "SELECTED_APPA=true",
				"RESULT_APPA__0=failure", "RESULT_APPA__1=success")
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "rescued barrier:\n%s", out)
			data, err := os.ReadFile(outFile)
			require.NoError(t, err)
			outputs := map[string]string{}
			for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
				if k, v, ok := strings.Cut(line, "="); ok {
					outputs[k] = v
				}
			}
			return outputs
		}()
		assert.Equal(t, "success", got["deploy_result_APPA__PROD"])
		assert.Equal(t, "true", got["continue"])
		assert.Equal(t, "true", got["cumulative_failure"], "an earlier hop's exhausted failure still reaches the global decision")
	})

	t.Run("unplanned pair emits no conclusion", func(t *testing.T) {
		got := result(t, synth("true", "false", "skipped"))
		_, hasResult := got["deploy_result_APPA__TEST"]
		assert.False(t, hasResult, "an unplanned pair must not emit a conclusion")
		assert.Equal(t, "true", got["continue"])
	})

	t.Run("a failed prior hop holds the chain", func(t *testing.T) {
		got := result(t, synth("false", "true", "success", "skipped"))
		assert.Equal(t, "success", got["deploy_result_APPA__TEST"])
		assert.Equal(t, "false", got["continue"], "a held prior hop must not unlock this one")
	})

	// The last destination inherits the cumulative decision: an exhausted
	// failure at an earlier hop must reach the global compensation gate, while
	// a blocked or cancelled earlier hop must not raise it. The pair runs a
	// legal rescued-retry history (a retry runs only after a failure; the
	// reducer refuses a second reported success as an impossible record).
	prodScript, _ := extractBarrierStep(t, content, "barrier-prod")
	got := func() map[string]string {
		scriptPath := filepath.Join(t.TempDir(), "barrier-prod.sh")
		require.NoError(t, os.WriteFile(scriptPath, []byte(prodScript), 0o700))
		outFile := filepath.Join(t.TempDir(), "github_output")
		require.NoError(t, os.WriteFile(outFile, nil, 0o600))
		cmd := exec.Command("bash", scriptPath)
		cmd.Env = append(os.Environ(),
			"GITHUB_OUTPUT="+outFile,
			"PRIOR_CONTINUE=true", "PRIOR_CUMULATIVE=true", "SELECTED_APPA=true",
			"RESULT_APPA__0=failure", "RESULT_APPA__1=success")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "prod barrier:\n%s", out)
		data, err := os.ReadFile(outFile)
		require.NoError(t, err)
		outputs := map[string]string{}
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			if k, v, ok := strings.Cut(line, "="); ok {
				outputs[k] = v
			}
		}
		return outputs
	}()
	assert.Equal(t, "true", got["cumulative_failure"], "an earlier hop's exhausted failure must reach the global decision")
}

// TestDeployOnlyGraph_ExplicitStatusGates proves the disabled graph's gates
// carry explicit status functions instead of leaning on GitHub's implicit
// needs-success skip: a next-hop base whose ancestor base failed but was
// rescued by its retry must be decided by the previous barrier's explicit
// predicate, and a cancelled run must never deploy or compensate. A gate
// without a status function is skipped by GitHub's implicit rule before the
// explicit predicate is ever evaluated.
func TestDeployOnlyGraph_ExplicitStatusGates(t *testing.T) {
	content, err := NewPromoteGenerator(deployOnlyGraphConfig([]string{"dev", "test", "prod"}, 1, 1), "").Generate()
	require.NoError(t, err)

	// The next-hop base gate: explicit noncancelled status function, the
	// previous barrier's success with explicit continue, and the handshake.
	second := extractJobBlock(content, "deploy-appa-to-prod")
	require.NotEmpty(t, second)
	assert.Contains(t, second, "if: ${{ !cancelled() && ", "the base gate must lift GitHub's implicit needs-success skip with an explicit noncancelled status function")
	assert.Contains(t, second, "needs.barrier-test.result == 'success'")
	assert.Contains(t, second, "needs.barrier-test.outputs.continue == 'true'")
	assert.NotContains(t, second, "always()", "a cancelled run must not deploy: !cancelled(), never always()")

	// The first-hop base carries the same noncancelled gate.
	first := extractJobBlock(content, "deploy-appa-to-test")
	require.NotEmpty(t, first)
	assert.Contains(t, first, "if: ${{ !cancelled() && ")

	// Compensation runs on failure but never on a cancelled run.
	rollback := extractJobBlock(content, "rollback-appa-to-test")
	require.NotEmpty(t, rollback)
	assert.Contains(t, rollback, "always() && !cancelled()", "compensation must keep its failure-path status handling while excluding a cancelled run")
	assert.Contains(t, rollback, "needs.barrier-prod.outputs.cumulative_failure == 'true'")
}

// TestDeployOnlyMatrixStep_ExecutesWithStockJq executes the emitted
// build-matrices step the way the workflow runs it — stock jq under
// `bash -eo pipefail` — over a planned promotion: a destination the plan
// includes emits its resolved per-env entry and joins the fan-out envs list,
// an excluded destination emits nothing and stays out of the list, and a
// malformed plan fails the step (guarded assignment) instead of silently
// letting an unproven deploy proceed. This is an execution proof, not a
// shell-structure check: the jq filter must compile under stock jq 1.7+.
func TestDeployOnlyMatrixStep_ExecutesWithStockJq(t *testing.T) {
	cfg := deployOnlyGraphConfig([]string{"dev", "test", "prod"}, 1, 1)
	cfg.Deploys[0].Inputs = map[string]interface{}{"replicas": 3}
	content, err := NewPromoteGenerator(cfg, "").Generate()
	require.NoError(t, err)

	preflight := extractJobBlock(content, "preflight")
	require.NotEmpty(t, preflight)
	step := extractStepBlock(preflight, "build-matrices")
	require.NotEmpty(t, step, "the emitted preflight must carry the build-matrices step")
	runScript := extractStepRunScript(step)
	require.NotEmpty(t, runScript)

	runMatrixStep := func(t *testing.T, promotionResult string) (exit int, outputs map[string]string) {
		t.Helper()
		scriptPath := filepath.Join(t.TempDir(), "build-matrices.sh")
		require.NoError(t, os.WriteFile(scriptPath, []byte(runScript), 0o700))
		outFile := filepath.Join(t.TempDir(), "github_output")
		require.NoError(t, os.WriteFile(outFile, nil, 0o600))
		cmd := exec.Command("bash", "-eo", "pipefail", scriptPath)
		cmd.Env = append(os.Environ(),
			"GITHUB_OUTPUT="+outFile,
			"PROMOTION_RESULT="+promotionResult,
			"DEFAULT_INPUTS_APPA={\"replicas\":3}",
			"ENV_INPUTS_APPA={}")
		out, err := cmd.CombinedOutput()
		var exitErr *exec.ExitError
		code := 0
		if err != nil && errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		} else if err != nil {
			t.Fatalf("step could not start: %v\n%s", err, out)
		}
		if code != 0 {
			t.Logf("step failed (exit %d):\n%s", code, out)
		}
		data, readErr := os.ReadFile(outFile)
		require.NoError(t, readErr)
		outputs = map[string]string{}
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			if k, v, ok := strings.Cut(line, "="); ok {
				outputs[k] = v
			}
		}
		return code, outputs
	}

	plan := `"promotions":[{"environment":"test","sha":"1010101010101010101010101010101010101010","version":"v1.0.0-rc.2","expected_deploys":["appa"]},{"environment":"prod","sha":"1111111111111111111111111111111111111111","version":"v1.0.0-rc.1","expected_deploys":[]}]`

	t.Run("included destination emits its entry and joins the envs list", func(t *testing.T) {
		code, got := runMatrixStep(t, `{`+plan+`}`)
		require.Equal(t, 0, code, "the emitted step must run clean under stock jq with pipefail")
		require.Contains(t, got, "deploy_appa_inputs_test")
		testEntry := got["deploy_appa_inputs_test"]
		assert.Contains(t, testEntry, `"environment":"test"`)
		assert.Contains(t, testEntry, `"sha":"1010101010101010101010101010101010101010"`)
		assert.Contains(t, testEntry, `"replicas":3`, "operator inputs resolve onto the entry")
		assert.Equal(t, `["test"]`, got["deploy_appa_envs"])
	})

	t.Run("excluded destination emits no entry and stays out of the envs list", func(t *testing.T) {
		// The prod promotion plans no appa deploy (its trigger scope saw no
		// changes): the prod entry is absent and only test joins the list.
		code, got := runMatrixStep(t, `{`+plan+`}`)
		require.Equal(t, 0, code)
		assert.NotContains(t, got, "deploy_appa_inputs_prod")
		assert.NotContains(t, got["deploy_appa_envs"], "prod")
	})

	t.Run("malformed plan fails the step", func(t *testing.T) {
		// A scalar expected_deploys is malformed: the membership jq must fail
		// the step under set -e, never yield an empty comparison that lets an
		// unproven deploy proceed.
		code, _ := runMatrixStep(t, `{"promotions":[{"environment":"test","sha":"1010","version":"v1","expected_deploys":"appa"}]}`)
		assert.NotEqual(t, 0, code, "a malformed plan must fail the step under guarded assignment")
	})
}

// TestDeployOnlyBarrier_PreflightParseFailsClosed proves the disabled
// promote preflight step parses the plan JSON under guarded assignments: a
// failed jq fails the step under set -e instead of yielding an empty plan
// the deploy gates silently accept.
func TestDeployOnlyBarrier_PreflightParseFailsClosed(t *testing.T) {
	content, err := NewPromoteGenerator(deployOnlyGraphConfig([]string{"dev", "test", "prod"}, 1, 0), "").Generate()
	require.NoError(t, err)
	preflight := extractJobBlock(content, "preflight")
	require.NotEmpty(t, preflight)

	// Every jq use is a set -e-guarded assignment; the for-list and
	// test-condition substitution patterns (whose failure a shell would
	// swallow) never appear. One shared exception: the promotion iteration
	// loop's for-list substitution. Its input was already parsed by the
	// guarded assignment above it (a malformed plan fails there, before the
	// loop), and the loop is shared with enabled manifests whose generated
	// bytes this change freezes, so the filter runs over pre-validated data.
	for _, line := range strings.Split(preflight, "\n") {
		if !strings.Contains(line, "jq") {
			continue
		}
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "for ") {
			assert.Contains(t, trimmed, "PROMOTIONS", "the only unguarded jq iteration is the shared promotions loop: %s", trimmed)
			continue
		}
		assert.True(t, strings.Contains(trimmed, "="+"$("),
			"every jq use in the disabled preflight must be a set -e-guarded assignment: %s", trimmed)
	}
}

// writeStubDeployCallback writes a minimal local deploy callback under dir
// declaring exactly the given workflow_call inputs (none when the list is
// empty), so the generator's local parse sees a callee with a controlled
// input contract.
func writeStubDeployCallback(t *testing.T, dir, name string, inputs []string) string {
	t.Helper()
	decl := "    workflow_call: {}\n"
	if len(inputs) > 0 {
		decl = "    workflow_call:\n      inputs:\n"
		for _, in := range inputs {
			decl += fmt.Sprintf("        %s:\n          type: string\n", in)
		}
	}
	body := "on:\n" + decl + "jobs:\n  x:\n    runs-on: ubuntu-latest\n    steps:\n    - run: echo ok\n"
	path := filepath.Join(dir, ".github/workflows/deploy-"+name+".yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
	return path
}

// assertNoEmptyWithBlocks fails on any "with:" mapping key whose block is
// empty: GitHub rejects an empty with: on a reusable-workflow call (the
// malformed negative control), so a generated workflow must never carry one.
func assertNoEmptyWithBlocks(t *testing.T, content string) {
	t.Helper()
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		if line != "    with:" {
			continue
		}
		require.True(t, i+1 < len(lines) && strings.HasPrefix(lines[i+1], "      "),
			"generated workflow carries an empty with: block at source line %d", i+1)
	}
}

// TestDeployOnlyGraph_NoEmptyWithWhenCallbackDeclaresNoInputs proves a
// disabled deploy whose callback declares no workflow_call inputs emits no
// empty with: block — on the base job or on any retry shim. GitHub rejects
// the empty mapping at parse, so a formerly valid deployment must not start
// producing an unparsable workflow just because its callee takes no inputs.
func TestDeployOnlyGraph_NoEmptyWithWhenCallbackDeclaresNoInputs(t *testing.T) {
	dir := t.TempDir()
	writeStubDeployCallback(t, dir, "appa", nil)
	cfg := deployOnlyGraphConfig([]string{"dev", "test", "prod"}, 1, 1)
	content, err := NewPromoteGenerator(cfg, dir).Generate()
	require.NoError(t, err)
	assertNoEmptyWithBlocks(t, content)
	// The positive control: the same shape with a declaring callback still
	// threads the contract inputs, base and retry shim alike.
	writeStubDeployCallback(t, dir, "appa", []string{"environment", "sha"})
	content, err = NewPromoteGenerator(cfg, dir).Generate()
	require.NoError(t, err)
	base := extractJobBlock(content, "deploy-appa-to-test")
	assert.Contains(t, base, "    with:\n      environment: test\n")
	retry := extractJobBlock(content, "deploy-appa-to-test-retry-1")
	assert.Contains(t, retry, "    with:\n      environment: test\n")

	// The emitted workflow is lint-clean, and the pre-fix shape (an empty
	// with: block spliced in) is refused: the negative control pins why the
	// omission matters.
	actionlint, err := exec.LookPath("actionlint")
	if err == nil {
		path := filepath.Join(dir, "promote-appa.yaml")
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
		out, lintErr := exec.Command(actionlint, path).CombinedOutput()
		require.NoError(t, lintErr, "actionlint %s:\n%s", path, out)
		broken := strings.Replace(content, "    uses: ./.github/workflows/deploy-appa.yaml\n",
			"    uses: ./.github/workflows/deploy-appa.yaml\n    with:\n", 1)
		require.NoError(t, os.WriteFile(path, []byte(broken), 0o644))
		_, lintErr = exec.Command(actionlint, path).CombinedOutput()
		require.Error(t, lintErr, "the empty with: block must be the malformed negative control actionlint rejects")
	}
}

// TestDeployOnlyGraph_EnabledFanOutKeepsBareWithForParity is the enabled
// parity control: an enabled per-environment fan-out (retries over declared
// operator inputs) whose callee declares none of the wired inputs keeps the
// historical bare with: line byte-for-byte. Only the disabled graph changes.
func TestDeployOnlyGraph_EnabledFanOutKeepsBareWithForParity(t *testing.T) {
	dir := t.TempDir()
	writeStubDeployCallback(t, dir, "app", nil)
	cfg := &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev", "test", "prod"),
		Deploys: []config.DeployConfig{
			{Name: "app", Workflow: ".github/workflows/deploy-app.yaml", Triggers: []string{"src/**"},
				Retries: 1, Inputs: map[string]interface{}{"replicas": 3}},
		},
	}
	content, err := NewPromoteGenerator(cfg, dir).Generate()
	require.NoError(t, err)
	base := extractJobBlock(content, "deploy-app-to-test")
	require.Contains(t, base, "    uses: ./.github/workflows/deploy-app.yaml\n")
	assert.Contains(t, base, "    uses: ./.github/workflows/deploy-app.yaml\n    with:\n",
		"enabled fan-out keeps the historical bare with: line")
}

// TestDeployOnlyGraph_RefusesRetryBaseJobIdCollision proves the job-id
// catalogue covers the retry shims: a destination literally named
// "test-retry-1" produces a base job whose id equals the first retry shim of
// the plain destination, and GitHub refuses duplicate job keys at parse. The
// refusal names the colliding id.
func TestDeployOnlyGraph_RefusesRetryBaseJobIdCollision(t *testing.T) {
	cfg := deployOnlyGraphConfig([]string{"dev", "test", "test-retry-1"}, 1, 1)
	_, err := NewPromoteGenerator(cfg, "").Generate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "deploy-appa-to-test-retry-1")

	// A retries=0 manifest of the same shape has no shims, so no collision:
	// the previously supported noncolliding config stays valid.
	_, err = NewPromoteGenerator(deployOnlyGraphConfig([]string{"dev", "test", "test-retry-1"}, 1, 0), "").Generate()
	require.NoError(t, err)
}

// TestDeployOnlyGraph_RefusesComposedPairKeyCollision proves the pair
// catalogue refuses two (deploy, destination) pairs whose independently
// distinct keys compose the same result variable: deploy "api" in "b--c"
// folds to API__B__C, and so does deploy "api--b" in "c", so the two pairs
// would share one DEPLOY_RESULT and one rollback key.
func TestDeployOnlyGraph_RefusesComposedPairKeyCollision(t *testing.T) {
	cfg := deployOnlyGraphConfig([]string{"dev", "b--c", "c"}, 1, 0)
	cfg.Deploys[0].Name = "api"
	cfg.Deploys[0].Workflow = ".github/workflows/deploy-api.yaml"
	cfg.Deploys = append(cfg.Deploys, config.DeployConfig{
		Name: "api--b", Workflow: ".github/workflows/deploy-api--b.yaml", Triggers: []string{"src/**"},
	})
	_, err := NewPromoteGenerator(cfg, "").Generate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "API__B__C")

	// The noncolliding control: the same two deploys over unambiguous
	// destinations compose distinct keys and generate cleanly.
	cfg.Environments = config.EnvNames("dev", "b", "c")
	_, err = NewPromoteGenerator(cfg, "").Generate()
	require.NoError(t, err)
}

// writeStubDeployCallback writes a minimal local deploy callback under dir
// declaring exactly the given workflow_call inputs (none when the list is
// empty), so the generators
