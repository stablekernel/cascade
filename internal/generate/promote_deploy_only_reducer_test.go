package generate

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// maxBarrierRunChars is GitHub Actions' run-script size limit: a step's run
// block (after template evaluation) must stay under it or the hosted runner
// rejects the workflow outright.
const maxBarrierRunChars = 21000

// barrierRunScript parses a generated workflow's barrier job and returns the
// gate step's run script.
func barrierRunScript(t *testing.T, content, barrierID string) string {
	t.Helper()
	run, _ := extractBarrierStep(t, content, barrierID)
	return run
}

// TestDeployOnlyBarrier_SharedReducerStaysUnderGitHubRunLimit proves the
// four-deploy three-retry barrier — the widest ladder the retry model
// emits — keeps every barrier's reduction script under GitHub Actions'
// 21,000-character run-script limit. The reducer is one shared ordered
// function per barrier step, defined once and invoked once per planned
// pair; a per-pair copy of the body would push this barrier past the limit
// and the hosted runner would reject the whole workflow.
func TestDeployOnlyBarrier_SharedReducerStaysUnderGitHubRunLimit(t *testing.T) {
	content, err := NewPromoteGenerator(deployOnlyGraphConfig([]string{"dev", "test", "prod"}, 4, 3), "").Generate()
	require.NoError(t, err)

	var doc map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(content), &doc))
	jobs, ok := doc["jobs"].(map[string]any)
	require.True(t, ok, "generated workflow has no jobs mapping")

	barriers := 0
	for _, name := range []string{"barrier-test", "barrier-prod"} {
		raw, ok := jobs[name]
		require.True(t, ok, "barrier %s missing", name)
		job, ok := raw.(map[string]any)
		require.True(t, ok)
		steps, ok := job["steps"].([]any)
		require.True(t, ok, "barrier %s has no steps", name)
		for _, s := range steps {
			step, ok := s.(map[string]any)
			if !ok || step["id"] != "gate" {
				continue
			}
			run, ok := step["run"].(string)
			require.True(t, ok, "barrier %s gate has no run script", name)
			barriers++
			assert.LessOrEqual(t, len(run), maxBarrierRunChars,
				"barrier %s run script is %d characters, over the %d limit", name, len(run), maxBarrierRunChars)
			assert.Equal(t, 1, strings.Count(run, "reduce_pair() {"),
				"barrier %s must define the shared reducer exactly once", name)
			assert.Equal(t, 4, strings.Count(run, "reduce_pair '"),
				"barrier %s must invoke the shared reducer once per planned pair", name)
			assert.NotContains(t, run, "HISTORY_", "the per-pair inlined body must be gone")
		}
	}
	require.Equal(t, 2, barriers, "expected a barrier per destination beyond the first")
}

// TestDeployOnlyBarrier_RefusesImpossibleLadderHistories executes the emitted
// shared reducer against the synthetic histories no real run can produce: a
// second reported success, and a success followed by a cancellation. A retry
// runs only after its predecessor reported failure, so both are impossible
// records and the barrier must fail loudly instead of classifying them.
func TestDeployOnlyBarrier_RefusesImpossibleLadderHistories(t *testing.T) {
	content, err := NewPromoteGenerator(deployOnlyGraphConfig([]string{"dev", "test", "prod"}, 1, 1), "").Generate()
	require.NoError(t, err)
	script := barrierRunScript(t, content, "barrier-test")

	run := func(t *testing.T, results ...string) error {
		t.Helper()
		scriptPath := filepath.Join(t.TempDir(), "barrier.sh")
		require.NoError(t, os.WriteFile(scriptPath, []byte(script), 0o700))
		cmd := exec.Command("bash", scriptPath)
		cmd.Env = append(os.Environ(),
			"GITHUB_OUTPUT="+filepath.Join(t.TempDir(), "github_output"),
			"PRIOR_CONTINUE=true", "SELECTED_APPA=true")
		for i, r := range results {
			cmd.Env = append(cmd.Env, "RESULT_APPA__"+string(rune('0'+i))+"="+r)
		}
		_, err := cmd.CombinedOutput()
		return err
	}

	t.Run("a second reported success is impossible", func(t *testing.T) {
		require.Error(t, run(t, "success", "success"),
			"a retry runs only after a failure: two reported successes are an impossible record")
	})

	t.Run("a success followed by a cancellation is impossible", func(t *testing.T) {
		require.Error(t, run(t, "success", "cancelled"),
			"a cancelled retry cannot follow a reported success")
	})

	t.Run("a reported failure after a success is impossible", func(t *testing.T) {
		require.Error(t, run(t, "success", "failure"))
	})

	t.Run("legal histories still classify", func(t *testing.T) {
		require.NoError(t, run(t, "success", "skipped"), "skipped successors of a success are real")
		require.NoError(t, run(t, "failure", "success"), "a rescued retry is a legal ladder")
		require.NoError(t, run(t, "failure", "cancelled"), "a cancelled retry after a failure is a legal ladder")
	})
}
