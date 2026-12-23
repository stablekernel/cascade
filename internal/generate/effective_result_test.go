package generate

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stablekernel/cascade/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A GitHub Actions job result is immutable: once deploy-web ends in 'failure',
// needs.deploy-web.result reports 'failure' for the rest of the run even when a
// retry shim re-invokes the same workflow and succeeds. Any gate that reads the
// base job's result alone therefore contradicts what actually happened on the
// environment. These tests pin the effective result, meaning "did any attempt in
// the base-plus-shim ladder succeed?", across the four shapes a ladder can take.

// retriesFixture writes a deploy callback workflow and returns a config whose
// single deploy declares the requested retry count.
func retriesFixture(t *testing.T, retries int) (*config.TrunkConfig, string) {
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
`
	require.NoError(t, os.WriteFile(
		filepath.Join(tmpDir, ".github/workflows/deploy.yaml"),
		[]byte(deployWorkflow), 0o644))

	cfg := &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev"),
		Deploys: []config.DeployConfig{
			{
				Name:     "web",
				Workflow: ".github/workflows/deploy.yaml",
				Triggers: []string{"src/**"},
				Retries:  retries,
			},
		},
	}
	return cfg, tmpDir
}

// TestEffectiveResult_FailureGate_ToleratesSucceedingRetry is the core F1
// regression. With retries: 2, a run where deploy-web fails and
// deploy-web-retry-1 succeeds has genuinely deployed the environment, so the
// finalize failure gate must not fire. Before the fix the gate read only
// needs.deploy-web.result, which is frozen at 'failure', and the run went red
// even though the retry succeeded.
func TestEffectiveResult_FailureGate_ToleratesSucceedingRetry(t *testing.T) {
	cfg, tmpDir := retriesFixture(t, 2)

	result, err := NewGenerator(cfg, tmpDir).Generate()
	require.NoError(t, err)

	// The failure gate must consult the retry shims, not the base job alone.
	assert.Contains(t, result,
		"!(needs.deploy-web-retry-1.result == 'success' || needs.deploy-web-retry-2.result == 'success')",
		"failure gate must exonerate a ladder in which some attempt succeeded")
}

// TestEffectiveResult_FailureGate_LadderClauseIsParenthesized guards the gate's
// grouping. Callbacks are joined with " || ", so an unparenthesized ladder
// clause would read "A || B && !C" and rely on GitHub Actions binding && more
// tightly than ||. That happens to be true, but a gate deciding whether a run
// goes red must not rest on implicit precedence: the clause is grouped as a unit.
func TestEffectiveResult_FailureGate_LadderClauseIsParenthesized(t *testing.T) {
	cfg, tmpDir := retriesFixture(t, 2)
	// A second, retry-free callback forces the " || " join that makes grouping matter.
	cfg.Builds = []config.BuildConfig{{
		Name:     "app",
		Workflow: ".github/workflows/deploy.yaml",
		Triggers: []string{"src/**"},
	}}

	result, err := NewGenerator(cfg, tmpDir).Generate()
	require.NoError(t, err)

	assert.Contains(t, result,
		"(contains(fromJSON('[\"failure\", \"cancelled\"]'), needs.deploy-web.result) && "+
			"!(needs.deploy-web-retry-1.result == 'success' || needs.deploy-web-retry-2.result == 'success'))",
		"the ladder clause must be parenthesized as a unit, not left to operator precedence")
}

// TestEffectiveResult_ManifestGate_RecordsSucceedingRetry is the second half of
// F1. The manifest update gates the deploys.web.* yq edits on WEB_RESULT, which
// was bound to the immutable base result. A retry that deployed the environment
// was therefore denied in recorded state.
func TestEffectiveResult_ManifestGate_RecordsSucceedingRetry(t *testing.T) {
	cfg, tmpDir := retriesFixture(t, 2)

	result, err := NewGenerator(cfg, tmpDir).Generate()
	require.NoError(t, err)

	assert.NotContains(t, result, "DEPLOY_RESULT_WEB: ${{ needs.deploy-web.result }}",
		"DEPLOY_RESULT_WEB must not bind to the immutable base result when retries are declared")
	assert.Contains(t, result,
		"DEPLOY_RESULT_WEB: ${{ (needs.deploy-web.result == 'success' || needs.deploy-web-retry-1.result == 'success' || needs.deploy-web-retry-2.result == 'success') && 'success' || 'failure' }}",
		"DEPLOY_RESULT_WEB must reflect whether any attempt in the ladder succeeded")
}

// TestEffectiveResult_ZeroRetries_IsUnchanged pins the frozen-schema promise:
// a manifest that does not use retries must emit exactly what it emits today.
// The effective-result expression must collapse to the bare base result when
// there are no shims to consult.
func TestEffectiveResult_ZeroRetries_IsUnchanged(t *testing.T) {
	cfg, tmpDir := retriesFixture(t, 0)

	result, err := NewGenerator(cfg, tmpDir).Generate()
	require.NoError(t, err)

	assert.Contains(t, result, "DEPLOY_RESULT_WEB: ${{ needs.deploy-web.result }}",
		"a retry-free deploy must keep the bare base result")
	assert.Contains(t, result,
		"contains(fromJSON('[\"failure\", \"cancelled\"]'), needs.deploy-web.result)",
		"a retry-free deploy must keep today's failure gate verbatim")
	// Scoped to the ladder: the state-push shell legitimately says "retrying".
	assert.NotContains(t, result, "deploy-web-retry-", "a retry-free deploy must emit no ladder")
}

// TestEffectiveResult_SkippedBaseIsNotAFailure guards the crux of the design.
// A shim whose predecessor did not fail is 'skipped', NOT 'failure', and a base
// job whose triggers did not match is also 'skipped'. Expressing effective
// failure as "not success" would turn both of those into spurious run failures.
// The gate must stay anchored on the base job's failure/cancelled states and
// only then ask whether a retry rescued it.
func TestEffectiveResult_SkippedBaseIsNotAFailure(t *testing.T) {
	cfg, tmpDir := retriesFixture(t, 2)

	result, err := NewGenerator(cfg, tmpDir).Generate()
	require.NoError(t, err)

	// The gate keeps the failure/cancelled anchor, so a skipped base (triggers
	// did not match) never trips it, and it never degrades to a bare !success.
	assert.Contains(t, result,
		"contains(fromJSON('[\"failure\", \"cancelled\"]'), needs.deploy-web.result) && "+
			"!(needs.deploy-web-retry-1.result == 'success' || needs.deploy-web-retry-2.result == 'success')",
		"effective failure must anchor on the base failing, then ask if a retry rescued it")
	assert.NotContains(t, result, "!(needs.deploy-web.result == 'success')",
		"a bare !success gate would turn a skipped base into a spurious failure")
}

// TestEffectiveResult_AllAttemptsFail_StillFails is the negative control: the
// fix must not make a genuinely failed ladder look green. When the base and
// every shim fail, the gate must still fire and the manifest must still refuse
// to record the deploy.
func TestEffectiveResult_AllAttemptsFail_StillFails(t *testing.T) {
	cfg, tmpDir := retriesFixture(t, 2)

	result, err := NewGenerator(cfg, tmpDir).Generate()
	require.NoError(t, err)

	// The gate is still present and still exits non-zero.
	assert.Contains(t, result, "- name: Check for Failures")
	assert.Contains(t, result, "exit 1")
	// The manifest write is still conditional rather than unconditional.
	assert.Contains(t, result, `if [[ "$DEPLOY_RESULT_WEB" == "success" ]]; then`)
}

// TestEffectiveResult_Promote_EmitsRetryLadder pins the scope of the promote
// retry design (#626), so a later author who changes the ladder's shape must
// confront the reasoning rather than discovering it in production.
//
// History: retries was orchestrate-only for years, deliberately. A promote
// deploy that declares inputs compiles to a matrix job fanned across
// environments with fail-fast: false (see writeDeployJobs), and a matrix job
// exposes a single aggregate result: 'failure' if ANY leg failed. A
// caller-side shim gated on that aggregate re-invokes the reusable workflow
// for EVERY leg, redeploying the environments that already succeeded. GitHub
// Actions offers no caller-side way to re-run only the failed legs of a
// dependency's matrix (re-checked for this design; still impossible), so a
// ladder on the matrix would redeploy healthy production environments on
// account of an unrelated environment's transient failure, and emitting one
// only on the non-matrix path would make retries silently work or not work
// depending on whether the deploy happened to declare inputs.
//
// The design that resolved it: a deploy with inputs and retries > 0 replaces
// its matrix with ONE JOB PER PROMOTION TARGET (every declared environment
// except the first), each carrying its own ladder (promote_retry_test.go pins
// the fan-out's shape). With per-environment jobs, a shim re-invokes only the
// one environment whose attempt failed, which is the whole point. The single
// no-inputs deploy job and the prod deploy job are already
// single-environment, so they get plain ladders directly. This test pins the
// baseline shape on the no-inputs fixture; the fan-out shape is pinned in
// promote_retry_test.go.
func TestEffectiveResult_Promote_EmitsRetryLadder(t *testing.T) {
	for _, retries := range []int{1, 2} {
		cfg, tmpDir := retriesFixture(t, retries)

		result, err := NewPromoteGenerator(cfg, tmpDir).Generate()
		require.NoError(t, err)

		// The single deploy job and the prod job each get an orchestrate-style
		// ladder, chained on the attempt before them.
		assert.Contains(t, result, "deploy-web-retry-1:",
			"promote emits a retry ladder at retries=%d", retries)
		assert.Contains(t, result,
			"if: ${{ !cancelled() && needs.deploy-web.result == 'failure' }}",
			"the first shim gates on the base job failing, with the !cancelled() status function")
		if retries > 1 {
			assert.Contains(t, result, "deploy-web-retry-2:")
			assert.Contains(t, result,
				"if: ${{ !cancelled() && needs.deploy-web-retry-1.result == 'failure' }}",
				"later shims chain on their predecessor, not all on the base job")
		}

		// Sinks judge the ladder's effective result, not the immutable base.
		assert.Contains(t, result, "DEPLOY_RESULT_WEB: ${{ (contains(",
			"DEPLOY_RESULT must aggregate across attempts at retries=%d", retries)

		// And exactly N shims: the ladder is bounded by the declared retries.
		assert.NotContains(t, result, fmt.Sprintf("deploy-web-retry-%d:", retries+1),
			"retries=%d emits exactly %d shims", retries, retries)
	}

	// The retry-free manifest still emits no ladder at all.
	cfg, tmpDir := retriesFixture(t, 0)
	result, err := NewPromoteGenerator(cfg, tmpDir).Generate()
	require.NoError(t, err)
	assert.NotContains(t, result, "deploy-web-retry-",
		"a retry-free manifest must emit no ladder")
}

// TestEffectiveResult_Promote_RetriesDoNotPerturbOutput pins the frozen
// boundary of the promote retry design: retries > 0 deliberately changes the
// promote output (that is #626), so the frozen-schema promise narrows to the
// zero boundary — a manifest that declares retries: 0 explicitly must emit
// byte-identical promote output to one that omits the field entirely, keeping
// the retry-free shape stable for every existing manifest. The comparison is
// at the manifest level (one YAML carries an explicit `retries: 0`, the other
// omits the key) because that is the boundary an operator can observe.
func TestEffectiveResult_Promote_RetriesDoNotPerturbOutput(t *testing.T) {
	tmpDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, ".github/workflows"), 0o755))
	deployWorkflow := `
name: Deploy Web
on:
  workflow_call:
    inputs:
      environment:
        type: string
`
	require.NoError(t, os.WriteFile(
		filepath.Join(tmpDir, ".github/workflows/deploy.yaml"),
		[]byte(deployWorkflow), 0o644))

	const base = `ci:
  config:
    trunk_branch: main
    environments: [dev]
    deploys:
      - name: web
        workflow: .github/workflows/deploy.yaml
        triggers: ["src/**"]
`
	generate := func(manifest string) string {
		file, err := config.ParseManifestBytes([]byte(manifest), config.DefaultManifestKey)
		require.NoError(t, err)
		content, err := NewPromoteGenerator(file.Config, tmpDir).Generate()
		require.NoError(t, err)
		return content
	}

	explicitZero := generate(base + "        retries: 0\n")
	unset := generate(base)

	assert.Equal(t, unset, explicitZero,
		"an explicit retries: 0 must emit byte-identical promote output to an omitted retries")
	assert.NotContains(t, explicitZero, "deploy-web-retry-",
		"the zero boundary must emit no ladder")
}

// TestEffectiveArtifactIDExpr_PinsTheLadderShape guards the generated artifact
// id expression: retries: 0 collapses to the bare output read (the frozen
// no-retry boundary), and retries 1..3 emit exactly base + N shim clauses in
// ladder order with the empty fallback, matching the consumer contract pinned
// by TestGeneratedBuildRetryRoundTrip. The 0..3 bound is the parser's
// contract (internal/config), not this helper's: the helper is not a validation
// API, and no manifest can reach it with anything else.
func TestEffectiveArtifactIDExpr_PinsTheLadderShape(t *testing.T) {
	clause := func(id string) string {
		return fmt.Sprintf("(needs.%s.result == 'success' && needs.%s.outputs.artifact_id)", id, id)
	}

	assert.Equal(t,
		"${{ needs.build-app.outputs.artifact_id }}",
		effectiveArtifactIDExpr("build-app", 0),
		"retries: 0 must collapse to the bare output read")
	assert.NotContains(t, effectiveArtifactIDExpr("build-app", 0), "|| ''",
		"the no-retry form must not carry the empty fallback")

	for retries := 1; retries <= 3; retries++ {
		clauses := []string{clause("build-app")}
		for attempt := 1; attempt <= retries; attempt++ {
			clauses = append(clauses, clause(fmt.Sprintf("build-app-retry-%d", attempt)))
		}
		want := "${{ " + strings.Join(clauses, " || ") + " || '' }}"
		got := effectiveArtifactIDExpr("build-app", retries)
		assert.Equal(t, want, got, "retries=%d must emit base + %d shim clauses in ladder order", retries, retries)
		assert.NotContains(t, got, fmt.Sprintf("build-app-retry-%d", retries+1),
			"retries=%d must emit exactly %d shims", retries, retries)
	}
}
