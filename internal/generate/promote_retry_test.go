package generate

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stablekernel/cascade/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A promote deploy that declares retries now gets a retry ladder of its own
// (#626). The ladder's shape follows from the matrix problem: a promote deploy
// with declared inputs compiles to a matrix job across environments, and a
// matrix job exposes ONE aggregate result, so a caller-side shim would
// re-invoke every leg. GitHub Actions still cannot re-run only a dependency's
// failed legs, so a deploy with inputs and retries > 0 replaces its matrix
// with one job per promotion target (every declared environment except the
// first), each carrying its own orchestrate-style ladder. The single
// (no-inputs) deploy job and the prod deploy job are already
// single-environment, so they get plain ladders. These tests pin the emitted
// shape, the gates, every result sink's effective-result wiring, and the
// frozen retry-free boundary.

// promoteRetriesFixture stages a repo whose single deploy points at a
// reusable workflow declaring the callback contract's environment and sha
// inputs plus cluster, and returns the manifest config. withInputs wires
// operator inputs on the deploy (cluster, with a prod override), which selects
// the matrix path at retries 0 and the per-environment fan-out at
// retries > 0.
func promoteRetriesFixture(t *testing.T, retries int, withInputs bool) (*config.TrunkConfig, string) {
	t.Helper()

	tmpDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, ".github/workflows"), 0o755))

	deployWorkflow := `
name: Deploy Web
on:
  workflow_call:
    inputs:
      environment:
        type: string
      sha:
        type: string
      cluster:
        type: string
`
	require.NoError(t, os.WriteFile(
		filepath.Join(tmpDir, ".github/workflows/deploy.yaml"),
		[]byte(deployWorkflow), 0o644))

	cfg := &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev", "staging", "prod"),
		Deploys: []config.DeployConfig{
			{
				Name:     "web",
				Workflow: ".github/workflows/deploy.yaml",
				Triggers: []string{"src/**"},
				Retries:  retries,
			},
		},
	}
	if withInputs {
		cfg.Deploys[0].Inputs = map[string]interface{}{"cluster": "dev-cluster"}
		cfg.Deploys[0].EnvInputs = map[string]map[string]interface{}{
			"prod": {"cluster": "prod-cluster"},
		}
	}
	return cfg, tmpDir
}

// TestPromoteRetry_InputsDeployFansOutPerEnvironmentJobs pins the fan-out
// itself. A deploy with declared inputs and retries replaces its matrix with
// one job per promotion target, gated on preflight's deploy_<name>_envs list,
// and the with: block reads the per-environment resolved-input JSON instead of
// matrix.* contexts.
func TestPromoteRetry_InputsDeployFansOutPerEnvironmentJobs(t *testing.T) {
	cfg, dir := promoteRetriesFixture(t, 2, true)

	result, err := NewPromoteGenerator(cfg, dir).Generate()
	require.NoError(t, err)

	// One job per declared promotion target: staging and prod. Never dev: the
	// first environment is the promotion source and is never a target.
	assert.Contains(t, result, "  deploy-web-to-staging:\n")
	assert.Contains(t, result, "  deploy-web-to-prod:\n")
	assert.NotContains(t, result, "deploy-web-to-dev",
		"the first environment is never a promotion target, so no job may target it")
	assert.NotContains(t, result, "  deploy-web:\n",
		"a deploy with inputs and retries emits per-environment jobs, not the matrix job")

	// The matrix and its preflight output are gone on this path.
	assert.NotContains(t, result, "deploy_web_matrix",
		"the matrix output must not be emitted when the matrix job is replaced by the fan-out")
	assert.NotContains(t, result, "    strategy:\n",
		"per-environment jobs are separate jobs, not matrix legs, so no strategy block is emitted")

	// Each job runs only when the promotion includes its environment, and the
	// gate carries the dry-run guard exactly as the matrix job's did.
	assert.Contains(t, result,
		"if: ${{ github.event.inputs.dry_run != 'true' && contains(fromJSON(needs.preflight.outputs.deploy_web_envs), 'staging') }}")
	assert.Contains(t, result,
		"if: ${{ github.event.inputs.dry_run != 'true' && contains(fromJSON(needs.preflight.outputs.deploy_web_envs), 'prod') }}")

	// The with: block reads the per-environment resolved-input JSON; the
	// environment itself is the literal the job stands for.
	staging := extractJobBlock(result, "deploy-web-to-staging")
	assert.Contains(t, staging, "    name: Deploy web (staging)\n")
	assert.Contains(t, staging, "    needs: [preflight, promote]\n")
	assert.Contains(t, staging, "      environment: staging\n")
	assert.Contains(t, staging, "sha: ${{ fromJSON(needs.preflight.outputs.deploy_web_inputs_staging).sha }}")
	assert.Contains(t, staging, "cluster: ${{ fromJSON(needs.preflight.outputs.deploy_web_inputs_staging).cluster }}")

	// A different environment reads its own JSON, so env_inputs overrides
	// still resolve per environment.
	prodLeg := extractJobBlock(result, "deploy-web-to-prod")
	assert.Contains(t, prodLeg, "cluster: ${{ fromJSON(needs.preflight.outputs.deploy_web_inputs_prod).cluster }}")

	// The prod leg coexists with the prod-deployment job: the fan-out's -to-
	// infix keeps deploy-web-to-prod from colliding with the pre-existing
	// deploy-web-prod job id (GitHub rejects duplicate job keys at parse).
	assert.Contains(t, result, "  deploy-web-prod:\n",
		"the prod deployment job must keep its own id; the fan-out's prod leg needs a distinct one")
}

// TestPromoteRetry_HyphenatedEnvFoldsOutputKey pins the output-key folding for
// environments whose names carry hyphens: the job id keeps the hyphen (job ids
// allow it) while the preflight output key folds it to an underscore, matching
// the deploy-name folding the matrix outputs already use.
func TestPromoteRetry_HyphenatedEnvFoldsOutputKey(t *testing.T) {
	cfg, dir := promoteRetriesFixture(t, 1, true)
	cfg.Environments = config.EnvNames("dev", "pre-prod", "prod")

	result, err := NewPromoteGenerator(cfg, dir).Generate()
	require.NoError(t, err)

	assert.Contains(t, result, "  deploy-web-to-pre-prod:\n")
	assert.Contains(t, result,
		"deploy_web_inputs_pre_prod: ${{ steps.build-matrices.outputs.deploy_web_inputs_pre_prod }}")
	assert.Contains(t, result, "cluster: ${{ fromJSON(needs.preflight.outputs.deploy_web_inputs_pre_prod).cluster }}")
}

// TestPromoteRetry_PerEnvChainGatesOnPredecessorFailure pins the ladder: each
// per-environment job gets its own shims, each gated on the attempt
// immediately before it failing, chained (retry-2 waits on retry-1), with the
// !cancelled() status function so GitHub's implicit needs-success gate does
// not skip a shim exactly when its predecessor failed.
func TestPromoteRetry_PerEnvChainGatesOnPredecessorFailure(t *testing.T) {
	cfg, dir := promoteRetriesFixture(t, 2, true)

	result, err := NewPromoteGenerator(cfg, dir).Generate()
	require.NoError(t, err)

	assert.Contains(t, result, "  deploy-web-to-staging-retry-1:\n")
	assert.Contains(t, result, "  deploy-web-to-staging-retry-2:\n")
	assert.Contains(t, result, "  deploy-web-to-prod-retry-1:\n")
	assert.NotContains(t, result, "deploy-web-to-staging-retry-3",
		"retries: 2 emits exactly two shims per environment")

	// Sequential chaining: each shim waits on the attempt before it.
	assert.Contains(t, result, "if: ${{ !cancelled() && needs.deploy-web-to-staging.result == 'failure' }}")
	assert.Contains(t, result, "if: ${{ !cancelled() && needs.deploy-web-to-staging-retry-1.result == 'failure' }}")
	assert.Contains(t, result, "needs: [preflight, deploy-web-to-staging-retry-1]",
		"the second shim chains on the first, not on the base job")

	// A skipped environment is not retried: the gate reads 'failure', so a
	// chain whose environment is not in the promotion (result 'skipped') or a
	// dry run (gate skipped) never fires a shim.
	assert.NotContains(t, result, "if: needs.deploy-web-to-staging.result == 'failure'",
		"the bare form has no status function; GitHub's implicit needs-success gate would skip the shim on the only path it should run")

	// The shim re-invokes the same reusable workflow with the same inputs.
	shim := extractJobBlock(result, "deploy-web-to-staging-retry-1")
	assert.Contains(t, shim, "    name: Deploy web (staging) - Retry 1\n")
	assert.Contains(t, shim, "    uses: ./.github/workflows/deploy.yaml\n")
	assert.Contains(t, shim, "cluster: ${{ fromJSON(needs.preflight.outputs.deploy_web_inputs_staging).cluster }}")
}

// TestPromoteRetry_SingleJobAndProdGetPlainChains pins the non-matrix shapes:
// the single no-inputs deploy job and the prod deployment job are already
// single-environment, so retries attaches a plain ladder to each, exactly like
// orchestrate's writeRetryJob.
func TestPromoteRetry_SingleJobAndProdGetPlainChains(t *testing.T) {
	cfg, dir := promoteRetriesFixture(t, 2, false)

	result, err := NewPromoteGenerator(cfg, dir).Generate()
	require.NoError(t, err)

	// The single deploy job keeps today's shape and gains a ladder.
	assert.Contains(t, result, "  deploy-web:\n")
	assert.Contains(t, result, "  deploy-web-retry-1:\n")
	assert.Contains(t, result, "  deploy-web-retry-2:\n")
	assert.Contains(t, result, "if: ${{ !cancelled() && needs.deploy-web.result == 'failure' }}")
	assert.Contains(t, result, "if: ${{ !cancelled() && needs.deploy-web-retry-1.result == 'failure' }}")
	assert.Contains(t, result, "needs: [preflight, deploy-web-retry-1]")

	// The prod job gains its own ladder, separate from the deploy job's.
	assert.Contains(t, result, "  deploy-web-prod-retry-1:\n")
	assert.Contains(t, result, "if: ${{ !cancelled() && needs.deploy-web-prod.result == 'failure' }}")

	// No per-environment fan-out on the no-inputs path: the single job already
	// targets one environment (preflight's target_env).
	assert.NotContains(t, result, "deploy-web-to-",
		"the per-environment fan-out exists to split a matrix; a single job needs no split")
}

// TestPromoteRetry_PreflightDeclaresFanOutOutputs pins the preflight outputs
// contract: with retries the build-matrices step's outputs are surfaced as
// deploy_<name>_envs plus one deploy_<name>_inputs_<env> per promotion target,
// and the matrix output is not declared. At retries 0 the matrix output is
// declared exactly as before.
func TestPromoteRetry_PreflightDeclaresFanOutOutputs(t *testing.T) {
	cfg, dir := promoteRetriesFixture(t, 1, true)

	result, err := NewPromoteGenerator(cfg, dir).Generate()
	require.NoError(t, err)

	assert.Contains(t, result, "deploy_web_envs: ${{ steps.build-matrices.outputs.deploy_web_envs }}")
	assert.Contains(t, result, "deploy_web_inputs_staging: ${{ steps.build-matrices.outputs.deploy_web_inputs_staging }}")
	assert.Contains(t, result, "deploy_web_inputs_prod: ${{ steps.build-matrices.outputs.deploy_web_inputs_prod }}")
	assert.NotContains(t, result, "deploy_web_matrix")

	// The retry-free manifest keeps the matrix output declaration verbatim.
	cfgZero, dirZero := promoteRetriesFixture(t, 0, true)
	zero, err := NewPromoteGenerator(cfgZero, dirZero).Generate()
	require.NoError(t, err)
	assert.Contains(t, zero, "deploy_web_matrix: ${{ steps.build-matrices.outputs.deploy_web_matrix }}")
	assert.NotContains(t, zero, "deploy_web_envs")
}

// TestPromoteRetry_BuildMatricesEmitsEnvsAndPerEnvInputs executes the emitted
// build-matrices step (the production path that resolves deploy inputs at
// promotion time) and pins its outputs on the retries path: the environment
// list the per-environment jobs gate on, and each environment's resolved
// inputs. The publish "release" marker promotion is carried verbatim into the
// envs list, mirroring the matrix's behavior: it is not a declared
// environment, so no job gates on it.
func TestPromoteRetry_BuildMatricesEmitsEnvsAndPerEnvInputs(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available; the emitted fan-out script requires it")
	}

	cfg, dir := promoteRetriesFixture(t, 1, true)

	content, err := NewPromoteGenerator(cfg, dir).Generate()
	require.NoError(t, err)

	script, stepEnv := extractStepRun(t, content, "build-matrices")

	promotionResult := `{"promotions":[` +
		`{"environment":"staging","sha":"aaa111","version":"v1.0.0-rc.1"},` +
		`{"environment":"release","sha":"aaa111","version":"v1.0.0"},` +
		`{"environment":"prod","sha":"aaa111","version":"v1.0.0"}]}`

	outFile := filepath.Join(t.TempDir(), "github_output")
	require.NoError(t, os.WriteFile(outFile, nil, 0o600))

	cmd := exec.Command("bash", "-e", "-c", script)
	cmd.Env = os.Environ()
	for k, v := range stepEnv {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Env = append(cmd.Env,
		"PROMOTION_RESULT="+promotionResult,
		"GITHUB_OUTPUT="+outFile,
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "emitted fan-out script failed:\n%s", out)

	data, err := os.ReadFile(outFile)
	require.NoError(t, err)
	outputs := make(map[string]string)
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			outputs[k] = v
		}
	}

	// The envs list mirrors the promotions verbatim, like the matrix did.
	assert.JSONEq(t, `["staging","release","prod"]`, outputs["deploy_web_envs"])

	// Per-environment resolved inputs: defaults merged with the prod override,
	// the promotion's sha, and the environment on the entry like a matrix leg.
	var staging map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(outputs["deploy_web_inputs_staging"]), &staging))
	assert.Equal(t, map[string]interface{}{
		"cluster":     "dev-cluster",
		"environment": "staging",
		"sha":         "aaa111",
	}, staging)

	var prod map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(outputs["deploy_web_inputs_prod"]), &prod))
	assert.Equal(t, map[string]interface{}{
		"cluster":     "prod-cluster",
		"environment": "prod",
		"sha":         "aaa111",
	}, prod)

	// The publish marker's entry is emitted (verbatim parity with the matrix)
	// but no job consumes it.
	assert.Contains(t, outputs, "deploy_web_inputs_release")
}

// TestPromoteRetry_EmptyPromotionsProduceEmptyEnvs pins the skip case: with no
// promotions, the envs list is an empty JSON array, so every per-environment
// job's contains() gate is false and every chain reports 'skipped'.
func TestPromoteRetry_EmptyPromotionsProduceEmptyEnvs(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available; the emitted fan-out script requires it")
	}

	cfg, dir := promoteRetriesFixture(t, 1, true)

	content, err := NewPromoteGenerator(cfg, dir).Generate()
	require.NoError(t, err)

	script, stepEnv := extractStepRun(t, content, "build-matrices")

	outFile := filepath.Join(t.TempDir(), "github_output")
	require.NoError(t, os.WriteFile(outFile, nil, 0o600))

	cmd := exec.Command("bash", "-e", "-c", script)
	cmd.Env = os.Environ()
	for k, v := range stepEnv {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Env = append(cmd.Env,
		"PROMOTION_RESULT="+`{"promotions":[]}`,
		"GITHUB_OUTPUT="+outFile,
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "emitted fan-out script failed:\n%s", out)

	data, err := os.ReadFile(outFile)
	require.NoError(t, err)
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			if k == "deploy_web_envs" {
				assert.Equal(t, "[]", v, "no promotions must yield an empty envs array")
			}
		}
	}
}

// TestPromoteRetry_RollbackGateJudgesEffectiveResult pins the rollback gate.
// Rollback fires only when some environment's chain is exhausted, never when a
// retry rescued it, and the deploy's own success is judged on the aggregate
// across its per-environment chains (the matrix 'success' equivalent: every
// chain that ran ended in success, and at least one ran).
func TestPromoteRetry_RollbackGateJudgesEffectiveResult(t *testing.T) {
	cfg, dir := promoteRetriesFixture(t, 1, true)

	result, err := NewPromoteGenerator(cfg, dir).Generate()
	require.NoError(t, err)

	// The deploy's own success gate: any chain succeeded AND no chain
	// exhausted. A rescued chain counts as success; an exhausted one in any
	// environment means the deploy failed, matching matrix semantics where any
	// failed leg fails the matrix.
	assert.Contains(t, result,
		"(needs.deploy-web-to-staging.result == 'success' || needs.deploy-web-to-staging-retry-1.result == 'success' || "+
			"needs.deploy-web-to-prod.result == 'success' || needs.deploy-web-to-prod-retry-1.result == 'success') && "+
			"!((needs.deploy-web-to-staging.result == 'failure' && !(needs.deploy-web-to-staging-retry-1.result == 'success')) || "+
			"(needs.deploy-web-to-prod.result == 'failure' && !(needs.deploy-web-to-prod-retry-1.result == 'success'))) &&",
		"rollback's success gate must judge the aggregate across environments and attempts")

	// The failure trigger: some chain exhausted, with the rescue exemption.
	// The prod-deployment ladder participates exactly as its job did before.
	assert.Contains(t, result,
		"(needs.deploy-web-to-staging.result == 'failure' && !(needs.deploy-web-to-staging-retry-1.result == 'success'))",
		"the failure trigger must exempt a chain a retry rescued")
	assert.Contains(t, result,
		"(needs.deploy-web-prod.result == 'failure' && !(needs.deploy-web-prod-retry-1.result == 'success'))",
		"the prod ladder is a failure trigger exactly as it was before retries")

	// needs: must list every job the gate reads (needs:/if: agreement).
	assert.Contains(t, result,
		"needs: [preflight, deploy-web-to-staging, deploy-web-to-staging-retry-1, "+
			"deploy-web-to-prod, deploy-web-to-prod-retry-1, deploy-web-prod, deploy-web-prod-retry-1]",
		"rollback's needs must carry every chain job its if: reads")
}

// TestPromoteRetry_RollbackGateSingleChain pins the single-job ladder's
// rollback wiring: with no declared inputs the deploy is one job, so the
// success gate is the plain effective-success disjunction.
func TestPromoteRetry_RollbackGateSingleChain(t *testing.T) {
	cfg, dir := promoteRetriesFixture(t, 2, false)

	result, err := NewPromoteGenerator(cfg, dir).Generate()
	require.NoError(t, err)

	assert.Contains(t, result,
		"(needs.deploy-web.result == 'success' || needs.deploy-web-retry-1.result == 'success' || needs.deploy-web-retry-2.result == 'success') &&",
		"a rescued single-job deploy must still count as the deploy's success for rollback")
	assert.Contains(t, result,
		"(needs.deploy-web.result == 'failure' && !(needs.deploy-web-retry-1.result == 'success' || needs.deploy-web-retry-2.result == 'success'))",
		"the single-job failure trigger must exempt a rescued ladder")
}

// TestPromoteRetry_DeployResultAggregate pins DEPLOY_RESULT_<NAME>: a single
// aggregate value across all of the deploy's promotion chains and attempts —
// 'failure' if any chain exhausted (a cancelled, unrescued chain too, since
// the raw result the CLI used to read could carry 'cancelled'), else 'success'
// if any environment succeeded, else 'skipped'. The all-skipped case must
// still produce 'skipped'. The prod-deployment ladder is not part of the
// aggregate: the matrix result this replaces never read it either.
func TestPromoteRetry_DeployResultAggregate(t *testing.T) {
	cfg, dir := promoteRetriesFixture(t, 1, true)

	result, err := NewPromoteGenerator(cfg, dir).Generate()
	require.NoError(t, err)

	exhausted :=
		"(contains(fromJSON('[\"failure\", \"cancelled\"]'), needs.deploy-web-to-staging.result) && !(needs.deploy-web-to-staging-retry-1.result == 'success'))" +
			" || " +
			"(contains(fromJSON('[\"failure\", \"cancelled\"]'), needs.deploy-web-to-prod.result) && !(needs.deploy-web-to-prod-retry-1.result == 'success'))"
	succeeded :=
		"needs.deploy-web-to-staging.result == 'success' || needs.deploy-web-to-staging-retry-1.result == 'success'" +
			" || " +
			"needs.deploy-web-to-prod.result == 'success' || needs.deploy-web-to-prod-retry-1.result == 'success'"

	assert.Contains(t, result,
		"DEPLOY_RESULT_WEB: ${{ ("+exhausted+") && 'failure' || ("+succeeded+") && 'success' || 'skipped' }}",
		"DEPLOY_RESULT must stay one value: failure if any chain exhausted, success if any environment succeeded, else skipped")

	// The aggregate must not bind to a per-environment base result alone, and
	// must not drag the prod-deployment ladder in.
	assert.NotContains(t, result, "DEPLOY_RESULT_WEB: ${{ needs.deploy-web.result }}")
	assert.NotContains(t, result, "DEPLOY_RESULT_WEB: ${{ needs.deploy-web-to-staging.result }}")
	assert.NotContains(t, result, "needs.deploy-web-prod.result }}\n",
		"the prod ladder is not part of DEPLOY_RESULT, matching the matrix result it replaces")

	// Finalize needs every chain job so the aggregate's references resolve.
	assert.Contains(t, result,
		"needs: [preflight, promote, deploy-web-to-staging, deploy-web-to-staging-retry-1, "+
			"deploy-web-to-prod, deploy-web-to-prod-retry-1, deploy-web-prod, deploy-web-prod-retry-1]",
		"finalize's needs must carry every chain job the aggregate reads")
}

// TestPromoteRetry_DeployResultSingleChain pins the no-inputs aggregate: one
// chain, so the expression is the single ladder's three-way effective result.
func TestPromoteRetry_DeployResultSingleChain(t *testing.T) {
	cfg, dir := promoteRetriesFixture(t, 2, false)

	result, err := NewPromoteGenerator(cfg, dir).Generate()
	require.NoError(t, err)

	assert.Contains(t, result,
		"DEPLOY_RESULT_WEB: ${{ "+
			"(contains(fromJSON('[\"failure\", \"cancelled\"]'), needs.deploy-web.result) && "+
			"!(needs.deploy-web-retry-1.result == 'success' || needs.deploy-web-retry-2.result == 'success'))"+
			" && 'failure' || "+
			"(needs.deploy-web.result == 'success' || needs.deploy-web-retry-1.result == 'success' || needs.deploy-web-retry-2.result == 'success')"+
			" && 'success' || 'skipped' }}")
}

// TestPromoteRetry_SkippedLegIsNotFailure pins the skipped-leg semantics at
// the expression level: a chain whose environment was not in the promotion
// reports 'skipped' on every attempt, which is neither exhaustion nor success,
// so the aggregate's skipped branch is the only one it can select.
func TestPromoteRetry_SkippedLegIsNotFailure(t *testing.T) {
	cfg, dir := promoteRetriesFixture(t, 1, true)

	result, err := NewPromoteGenerator(cfg, dir).Generate()
	require.NoError(t, err)

	// The exhaustion anchor is failure-or-cancelled on the BASE job, so a
	// skipped base never selects 'failure'.
	assert.Contains(t, result,
		"contains(fromJSON('[\"failure\", \"cancelled\"]'), needs.deploy-web-to-staging.result) && !(needs.deploy-web-to-staging-retry-1.result == 'success')")
	// The success branch is a positive signal only; skipped never selects it.
	assert.Contains(t, result, "&& 'success' || 'skipped' }}",
		"the aggregate must be able to select 'skipped' when every chain skipped")
	// The per-environment gate is what makes an out-of-promotion chain skip
	// rather than fail.
	assert.Contains(t, result, "contains(fromJSON(needs.preflight.outputs.deploy_web_envs), 'staging')")
}

// TestPromoteRetry_NativeDeploymentsJudgesEffectiveResult pins the native
// deployments terminal status: every chain (per-environment legs and the prod
// ladder) contributes success-or-skipped on its effective result, so a rescued
// chain reports success and an exhausted one failure. The retry-free form is
// pinned too: it must stay byte-identical to the pre-retry emission.
func TestPromoteRetry_NativeDeploymentsJudgesEffectiveResult(t *testing.T) {
	newConfig := func(retries int) *config.TrunkConfig {
		return &config.TrunkConfig{
			TrunkBranch:  "main",
			Environments: config.EnvNames("dev", "staging", "prod"),
			Deployments:  &config.DeploymentsConfig{Enabled: boolPtr(true)},
			Deploys: []config.DeployConfig{
				{
					Name:     "web",
					Workflow: ".github/workflows/deploy.yaml",
					Triggers: []string{"src/**"},
					Retries:  retries,
				},
			},
		}
	}
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".github/workflows"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".github/workflows/deploy.yaml"),
		[]byte("on:\n  workflow_call:\n    inputs:\n      environment:\n        type: string\n      sha:\n        type: string\n"), 0o644))

	result, err := NewPromoteGenerator(newConfig(1), dir).Generate()
	require.NoError(t, err)

	assert.Contains(t, result,
		"(needs.deploy-web.result == 'success' || needs.deploy-web-retry-1.result == 'success' || needs.deploy-web.result == 'skipped')")
	assert.Contains(t, result,
		"(needs.deploy-web-prod.result == 'success' || needs.deploy-web-prod-retry-1.result == 'success' || needs.deploy-web-prod.result == 'skipped')")
	assert.Contains(t, result, "&& 'success' || 'failure' }}")

	// The retry-free form stays exactly as it was.
	zero, err := NewPromoteGenerator(newConfig(0), dir).Generate()
	require.NoError(t, err)
	assert.Contains(t, zero,
		"(needs.deploy-web.result == 'success' || needs.deploy-web.result == 'skipped') && "+
			"(needs.deploy-web-prod.result == 'success' || needs.deploy-web-prod.result == 'skipped')")
}

// TestPromoteRetry_ZeroRetriesIsByteFrozen pins the frozen boundary: a
// manifest that does not use retries emits exactly today's promote output.
// The comparison is at the manifest level — an explicit `retries: 0` in YAML
// versus the field omitted entirely — because that is the boundary an operator
// can observe; both parse to the same zero value and must generate identical
// bytes, with the matrix job and its sinks keeping their exact retry-free
// forms and no ladder or fan-out artifact anywhere.
func TestPromoteRetry_ZeroRetriesIsByteFrozen(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".github/workflows"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".github/workflows/deploy.yaml"),
		[]byte("on:\n  workflow_call:\n    inputs:\n      environment:\n        type: string\n      sha:\n        type: string\n      cluster:\n        type: string\n"), 0o644))

	const base = `ci:
  config:
    trunk_branch: main
    environments: [dev, staging, prod]
    deploys:
      - name: web
        workflow: .github/workflows/deploy.yaml
        triggers: ["src/**"]
        inputs:
          cluster: dev-cluster
        env_inputs:
          prod:
            cluster: prod-cluster
`
	generate := func(manifest string) string {
		file, err := config.ParseManifestBytes([]byte(manifest), config.DefaultManifestKey)
		require.NoError(t, err)
		content, err := NewPromoteGenerator(file.Config, dir).Generate()
		require.NoError(t, err)
		return content
	}

	a := generate(base + "        retries: 0\n")
	b := generate(base)

	assert.Equal(t, b, a,
		"an explicit retries: 0 must generate byte-identical promote output to an omitted retries")

	// Today's forms, verbatim.
	assert.Contains(t, a, "  deploy-web:\n")
	assert.Contains(t, a, "    name: Deploy web (${{ matrix.environment }})\n")
	assert.Contains(t, a, "        include: ${{ fromJSON(needs.preflight.outputs.deploy_web_matrix) }}\n")
	assert.Contains(t, a, "      cluster: ${{ matrix.cluster }}\n")
	assert.Contains(t, a, "needs.deploy-web.result == 'success' &&")
	assert.Contains(t, a, "needs.deploy-web.result == 'failure'")
	assert.Contains(t, a, "DEPLOY_RESULT_WEB: ${{ needs.deploy-web.result }}\n")

	// No retry artifact of any kind.
	assert.NotContains(t, a, "-retry-")
	assert.NotContains(t, a, "deploy-web-to-")
	assert.NotContains(t, a, "deploy_web_envs")
}

// TestPromoteRetry_SingleEnvironmentKeepsMatrix pins the degenerate corner
// found in review: a single-environment manifest has no promotion target, so
// an inputs deploy with retries keeps the matrix form — never the fan-out,
// never a ladder on the matrix job (a matrix aggregate result cannot soundly
// be retried), and never a malformed empty aggregate expression. The corner
// is reachable per component through an environments: override, because both
// the generate command and Plan gate only the ROOT config on
// IsSingleEnvironment before fanning out to per-component promote generators.
func TestPromoteRetry_SingleEnvironmentKeepsMatrix(t *testing.T) {
	cfg, dir := promoteRetriesFixture(t, 1, true)
	cfg.Environments = config.EnvNames("dev") // single: no promotion target

	result, err := NewPromoteGenerator(cfg, dir).Generate()
	require.NoError(t, err)

	// The matrix form and its bare sink forms, exactly as at retries 0.
	assert.Contains(t, result, "deploy_web_matrix: ${{ steps.build-matrices.outputs.deploy_web_matrix }}")
	assert.Contains(t, result, "  deploy-web:\n")
	assert.Contains(t, result, "DEPLOY_RESULT_WEB: ${{ needs.deploy-web.result }}\n")
	assert.Contains(t, result, "needs.deploy-web.result == 'success' &&")
	// No fan-out and no ladder on the matrix job.
	assert.NotContains(t, result, "deploy-web-to-")
	assert.NotContains(t, result, "deploy-web-retry-")
	// The prod deployment job is single-environment and keeps its ladder.
	assert.Contains(t, result, "  deploy-web-prod-retry-1:\n")
	// The pre-fix defect: an empty chain list rendered a malformed aggregate
	// (an expression with a dangling && and no condition).
	assert.NotContains(t, result, "${{  &&")
	assert.NotContains(t, result, "&& ! &&")

	// The component route: a component overriding environments down to one
	// resolves to a single-environment promote generator through the same
	// promoteTargets the generate command and Plan use.
	root, dirRoot := promoteRetriesFixture(t, 1, true)
	root.Components = map[string]config.ComponentConfig{
		"solo": {
			Path:         "services/solo",
			TagGrammar:   &config.TagGrammarConfig{Prefix: strptr("solo-")},
			Environments: []config.EnvironmentEntry{{Name: "prod"}},
		},
	}
	targets, err := promoteTargets(root, dirRoot, ".github/workflows/promote.yaml", nil)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, ".github/workflows/promote-solo.yaml", targets[0].Path)

	content, err := targets[0].Gen.Generate()
	require.NoError(t, err)
	assert.Contains(t, content, "deploy_web_matrix: ${{ steps.build-matrices.outputs.deploy_web_matrix }}")
	assert.NotContains(t, content, "deploy-web-to-")
	assert.NotContains(t, content, "${{  &&")
	assert.NotContains(t, content, "&& ! &&")
}

// TestPromoteRetry_MixedManifestsKeepSinksPerDeploy pins a manifest that mixes
// a retried deploy with a retry-free one: only the retried deploy's jobs and
// sinks change, and the retry-free deploy keeps every retry-free form.
func TestPromoteRetry_MixedManifestsKeepSinksPerDeploy(t *testing.T) {
	cfg, dir := promoteRetriesFixture(t, 1, true)
	// edge declares inputs but no retries, so it keeps the matrix path.
	cfg.Deploys = append(cfg.Deploys, config.DeployConfig{
		Name:     "edge",
		Workflow: ".github/workflows/deploy.yaml",
		Triggers: []string{"edge/**"},
		Inputs:   map[string]interface{}{"cluster": "edge-cluster"},
	})

	result, err := NewPromoteGenerator(cfg, dir).Generate()
	require.NoError(t, err)

	// The retry-free deploy keeps the matrix and its sinks.
	assert.Contains(t, result, "deploy_edge_matrix: ${{ steps.build-matrices.outputs.deploy_edge_matrix }}")
	assert.Contains(t, result, "needs.deploy-edge.result == 'success' &&")
	assert.Contains(t, result, "DEPLOY_RESULT_EDGE: ${{ needs.deploy-edge.result }}\n")
	// ... and gains no ladder.
	assert.NotContains(t, result, "deploy-edge-retry-")
	assert.NotContains(t, result, "deploy-edge-to-")
}
