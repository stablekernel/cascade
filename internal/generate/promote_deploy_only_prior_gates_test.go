package generate

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDeployOnlyGraph_EveryBaseRequiresPromoteSuccess proves the promote plan
// step's success is a gate clause on EVERY deploy-only base, not just the
// first: the barriers run under always(), so a failed in-memory promote no
// longer skips them implicitly, and an unselected earlier hop's barrier
// passes continue=true through. Without the clause on every base, a
// noncancelled promote failure could still dispatch later destinations.
func TestDeployOnlyGraph_EveryBaseRequiresPromoteSuccess(t *testing.T) {
	content, err := NewPromoteGenerator(deployOnlyGraphConfig([]string{"dev", "test", "prod"}, 2, 1), "").Generate()
	require.NoError(t, err)

	for _, env := range []string{"test", "prod"} {
		for _, deploy := range []string{"appa", "appb"} {
			base := extractJobBlock(content, "deploy-"+deploy+"-to-"+env)
			require.NotEmpty(t, base)
			assert.Contains(t, base, "needs.promote.result == 'success'",
				"deploy-%s-to-%s must require promote success on its base gate", deploy, env)
		}
	}

	// The second hop requires the promote success alongside the barrier
	// proof, never instead of it.
	second := extractJobBlock(content, "deploy-appa-to-prod")
	assert.Contains(t, second, "needs.barrier-test.result == 'success'")
	assert.Contains(t, second, "needs.barrier-test.outputs.continue == 'true'")
}

// TestDeployOnlyBarrier_RejectsImpossibleAttemptHistories executes the
// emitted barrier script against the impossible selected-attempt histories:
// a reported attempt after a missing, cancelled, or skipped one, and a
// skipped retry after a failed one. Each must fail the barrier loudly with
// no outputs at all — never unlock downstream work on a success nothing
// observed, and never raise the compensation flag on a ladder that did not
// exhaust its retries.
func TestDeployOnlyBarrier_RejectsImpossibleAttemptHistories(t *testing.T) {
	content, err := NewPromoteGenerator(deployOnlyGraphConfig([]string{"dev", "test", "prod"}, 1, 1), "").Generate()
	require.NoError(t, err)
	barrierScript, _ := extractBarrierStep(t, content, "barrier-test")

	run := func(t *testing.T, script string, synthetic map[string]string) (map[string]string, error) {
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
		if err != nil {
			err = fmt.Errorf("emitted barrier script failed: %w: %s", err, out)
		}
		data, _ := os.ReadFile(outFile)
		outputs := map[string]string{}
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			if k, v, ok := strings.Cut(line, "="); ok {
				outputs[k] = v
			}
		}
		return outputs, err
	}

	synth := func(attempts ...string) map[string]string {
		env := map[string]string{"PRIOR_CONTINUE": "true", "SELECTED_APPA": "true"}
		for i, r := range attempts {
			env[fmt.Sprintf("RESULT_APPA__%d", i)] = r
		}
		return env
	}

	impossible := []struct {
		name     string
		attempts []string
	}{
		{"missing then success never unlocks downstream", []string{"", "success"}},
		{"cancelled then success never unlocks downstream", []string{"cancelled", "success"}},
		{"skipped base never reports a failed retry", []string{"skipped", "failure"}},
		{"skipped base never reports a successful retry", []string{"skipped", "success"}},
		{"failed base never leaves its retry unrun and skipped", []string{"failure", "skipped"}},
	}
	for _, tc := range impossible {
		t.Run(tc.name, func(t *testing.T) {
			outputs, err := run(t, barrierScript, synth(tc.attempts...))
			require.Error(t, err, "an impossible attempt history must fail the barrier")
			require.Empty(t, outputs, "a failed barrier emits no affirmative decision")
		})
	}

	// Ordered histories that CAN happen keep their classifications.
	possible := []struct {
		name     string
		attempts []string
		result   string
	}{
		{"success then skipped shim", []string{"success", "skipped"}, "success"},
		{"rescued retry", []string{"failure", "success"}, "success"},
		{"exhausted ladder", []string{"failure", "failure"}, "failure"},
		{"cancelled mid-ladder", []string{"failure", "cancelled"}, "cancelled"},
		{"missing then skipped shim stays blocked", []string{"", "skipped"}, "blocked"},
		{"failure then unreported retry stays blocked", []string{"failure", ""}, "blocked"},
	}
	for _, tc := range possible {
		t.Run(tc.name, func(t *testing.T) {
			outputs, err := run(t, barrierScript, synth(tc.attempts...))
			require.NoError(t, err, "an ordered history must reduce normally")
			assert.Equal(t, tc.result, outputs["deploy_result_APPA__TEST"])
		})
	}

	// The impossible-failure rejections keep the compensation flag down:
	// only an observed exhausted ladder raises it.
	t.Run("impossible failure raises no compensation", func(t *testing.T) {
		outputs, err := run(t, barrierScript, synth("skipped", "failure"))
		require.Error(t, err)
		assert.NotEqual(t, "true", outputs["cumulative_failure"])
	})
}
