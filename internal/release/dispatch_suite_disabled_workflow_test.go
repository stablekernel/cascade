package release

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// dispatchGhStub is a gh CLI stand-in for the dispatch-suite action's run
// script. It serves the whole surface the script touches, from fixtures and
// record files rather than the network:
//
//	gh api <endpoint> --jq .state   -> records the endpoint, prints $GH_STUB_STATE
//	                                   (the post-jq value real gh would print);
//	                                   exits 1 when $GH_STUB_API_FAIL is set
//	gh workflow run ...             -> appends a line to the dispatch marker
//	gh run list ...                 -> prints a fixed run id (the post-jq
//	                                   databaseId the recovery poll captures)
//	gh run view <id> --json ...     -> prints a completed/success run payload
//
// Anything else fails loudly so a script change that asks gh for something
// new cannot silently pass against a stub that never modeled it.
const dispatchGhStub = `#!/usr/bin/env bash
set -u

cmd="${1:-}"
[ -n "$cmd" ] && shift

case "$cmd" in
  api)
    if [ "$#" -gt 0 ]; then
      printf '%s\n' "$1" >> "${GH_STUB_API_CALLS:?}"
    fi
    if [ -n "${GH_STUB_API_FAIL:-}" ]; then
      echo "gh: stubbed HTTP 500 reading the workflow state" >&2
      exit 1
    fi
    printf '%s\n' "${GH_STUB_STATE:-}"
    exit 0
    ;;
  workflow)
    printf 'run\n' >> "${GH_STUB_DISPATCH_MARKER:?}"
    exit 0
    ;;
  run)
    sub="${1:-}"
    case "$sub" in
      list)
        printf '424242\n'
        exit 0
        ;;
      view)
        printf '{"status":"completed","conclusion":"success"}\n'
        exit 0
        ;;
    esac
    echo "gh stub: unhandled run subcommand: $sub" >&2
    exit 1
    ;;
esac
echo "gh stub: unhandled command: $cmd $*" >&2
exit 1
`

// dispatchJqStub is a minimal jq for the two filters the dispatch-suite
// script applies to gh run view output: -r '.status // empty' and
// -r '.conclusion // empty'. Keeping jq stubbed (rather than requiring the
// real binary) keeps the test hermetic on machines without jq installed.
const dispatchJqStub = `#!/usr/bin/env bash
set -u

filter=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    -r) shift ;;
    *) filter="$1"; shift ;;
  esac
done

input="$(cat)"
key=""
case "$filter" in
  '.status // empty') key=status ;;
  '.conclusion // empty') key=conclusion ;;
  *)
    echo "jq stub: unsupported filter '$filter'" >&2
    exit 1
    ;;
esac

value="$(printf '%s' "$input" | sed -nE "s/.*\"$key\"[[:space:]]*:[[:space:]]*\"([^\"]*)\".*/\1/p")"
printf '%s\n' "$value"
`

// dispatchSuiteScript reads .github/actions/dispatch-suite/action.yaml and
// returns the single step's run: script: the whole dispatch -> recover ->
// watch loop every fleet lane executes. The script is executed verbatim, so
// a change to the action cannot drift from what these tests pin.
func dispatchSuiteScript(t *testing.T) string {
	t.Helper()

	root := fleetRepoRoot(t)
	data, err := os.ReadFile(filepath.Join(root, ".github", "actions", "dispatch-suite", "action.yaml"))
	require.NoError(t, err, "the dispatch-suite action must exist at .github/actions/dispatch-suite/action.yaml")

	var action struct {
		Runs struct {
			Steps []struct {
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"runs"`
	}
	require.NoError(t, yaml.Unmarshal(data, &action))
	require.Len(t, action.Runs.Steps, 1,
		"the dispatch-suite action is expected to be a single composite step; update this test if that shape changes")
	require.NotEmpty(t, action.Runs.Steps[0].Run, "the dispatch-suite step must carry its script inline")
	return action.Runs.Steps[0].Run
}

// dispatchSuiteResult carries everything the assertions below need: the
// script's combined output, its exit status, how many dispatches it
// attempted, and the workflow-state endpoints it looked up.
type dispatchSuiteResult struct {
	out          string
	err          error
	dispatches   int
	stateLookups []string
}

// runDispatchSuite executes the dispatch-suite action's run script under
// bash with a stubbed gh (and jq) leading PATH, and the environment the
// composite action's step sets. The poll knobs are zeroed (a non-positive
// interval makes the jitter sleep a no-op) so a full dispatch -> recover ->
// watch cycle is fast and deterministic. extraEnv overrides the defaults,
// which is how each test selects the stubbed workflow state.
func runDispatchSuite(t *testing.T, extraEnv map[string]string) dispatchSuiteResult {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the dispatch-suite action is a bash script; not exercised on windows")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}

	shim := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(shim, "gh"), []byte(dispatchGhStub), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(shim, "jq"), []byte(dispatchJqStub), 0o755))

	scriptPath := filepath.Join(t.TempDir(), "dispatch-suite.sh")
	require.NoError(t, os.WriteFile(scriptPath, []byte(dispatchSuiteScript(t)), 0o755))

	dir := t.TempDir()
	summary := filepath.Join(dir, "step-summary.md")
	marker := filepath.Join(dir, "dispatch-marker.txt")
	apiCalls := filepath.Join(dir, "state-lookups.txt")

	env := append(os.Environ(),
		// The shim directory leads PATH so the stub gh is the one bash finds.
		"PATH="+shim+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GH_TOKEN=stub-token",
		"TARGET_REPO=stablekernel/cascade-example-2env",
		"TARGET_WORKFLOW=scenario-suite.yaml",
		"TARGET_REF=main",
		"CASCADE_VERSION=",
		"CASCADE_VERSION_SHA=",
		"RECOVER_ATTEMPTS=2",
		"RECOVER_INTERVAL=0",
		"WATCH_INTERVAL=0",
		// Two lane attempts, exactly what every fan-out lane passes, so the
		// tests can assert a disabled workflow consumes none of them.
		"RETRY_ATTEMPTS=2",
		"RETRY_BACKOFF=0",
		"GITHUB_STEP_SUMMARY="+summary,
		"GH_STUB_STATE=active",
		"GH_STUB_DISPATCH_MARKER="+marker,
		"GH_STUB_API_CALLS="+apiCalls,
	)
	for k, v := range extraEnv {
		env = append(env, k+"="+v)
	}

	cmd := exec.Command("bash", scriptPath)
	cmd.Env = env
	out, err := cmd.CombinedOutput()

	res := dispatchSuiteResult{out: string(out), err: err}
	if data, readErr := os.ReadFile(marker); readErr == nil {
		res.dispatches = strings.Count(string(data), "\n")
	}
	if data, readErr := os.ReadFile(apiCalls); readErr == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			if line != "" {
				res.stateLookups = append(res.stateLookups, line)
			}
		}
	}
	return res
}

// TestDispatchSuite_DisabledWorkflowFailsFastBeforeDispatch is the #687
// regression guard. GitHub silently drops a workflow_dispatch against a
// disabled workflow (the dispatch call itself succeeds, but no run is
// created), so the fleet dispatched a suite run that never existed and the
// lane died only after the recovery poll spent its whole budget, with the
// opaque "Could not recover a ... run ... after dispatch" error. The action
// must instead read the target workflow's state before dispatching and fail
// at once: the error names the repo and the workflow, states why a dispatch
// cannot work, and says how to re-enable it; no dispatch is attempted; and
// none of the lane's retry budget is burned on a dispatch that cannot
// create a run.
func TestDispatchSuite_DisabledWorkflowFailsFastBeforeDispatch(t *testing.T) {
	for _, state := range []string{"disabled_inactivity", "disabled_manually"} {
		state := state
		t.Run(state, func(t *testing.T) {
			res := runDispatchSuite(t, map[string]string{"GH_STUB_STATE": state})

			require.Error(t, res.err,
				"the action must fail when the target workflow is %s:\n%s", state, res.out)
			for _, want := range []string{
				"::error::",
				"stablekernel/cascade-example-2env",
				"scenario-suite.yaml",
				state,
				"gh workflow enable",
			} {
				require.Contains(t, res.out, want,
					"the fail-fast error must name the repo, the workflow, the state, and how to re-enable it")
			}
			// The failure must come from the state check, not from the old
			// lost-run recovery timeout, and it must fire exactly once:
			// neither the recovery poll nor the outer retry loop may run.
			require.NotContains(t, res.out, "Could not recover",
				"a disabled workflow must fail at the state check, not at the recovery poll")
			require.Equal(t, 1, strings.Count(res.out, "::error::"),
				"a disabled workflow is not a transient suite failure; it must fail once, not once per retry attempt:\n%s", res.out)
			require.Equal(t, 0, res.dispatches,
				"no dispatch may be attempted against a disabled workflow:\n%s", res.out)
			require.NotEmpty(t, res.stateLookups,
				"the action must look the workflow's state up before deciding to dispatch")
			require.Contains(t, strings.Join(res.stateLookups, "\n"),
				"repos/stablekernel/cascade-example-2env/actions/workflows/scenario-suite.yaml",
				"the state lookup must target the workflow being dispatched")
		})
	}
}

// TestDispatchSuite_ActiveWorkflowDispatchesAndWatches pins the no-change
// half of the state gate: an active workflow must dispatch exactly as
// before, recover the run, watch it to its conclusion, and pass the lane on
// the first attempt. This is the path every healthy fleet run takes, so a
// state gate that over-fires (or that fails to run its lookup before a
// healthy dispatch) would red the whole fleet.
func TestDispatchSuite_ActiveWorkflowDispatchesAndWatches(t *testing.T) {
	res := runDispatchSuite(t, nil)

	require.NoError(t, res.err, "an active workflow must still dispatch and pass the lane:\n%s", res.out)
	require.Equal(t, 1, res.dispatches,
		"a successful first attempt must dispatch exactly once:\n%s", res.out)
	require.Contains(t, res.out, "Run 424242 in stablekernel/cascade-example-2env completed successfully",
		"the recovered run must be watched to its conclusion")
	require.NotEmpty(t, res.stateLookups,
		"the state lookup must run on the healthy path too, or the gate is not actually wired")
}

// TestDispatchSuite_StateLookupErrorStillDispatches pins the tolerance half
// of the gate: the state read itself failing (a transient Actions-API blip
// under the fleet token) must not red a lane the previous code dispatched
// fine. A genuinely missing workflow still fails loudly at the dispatch
// itself, so failing closed on a blip would trade a rare, already-clear
// failure for a brand-new fleet flake source. The tolerated failure is
// logged as a warning so a persistent lookup problem stays diagnosable.
func TestDispatchSuite_StateLookupErrorStillDispatches(t *testing.T) {
	res := runDispatchSuite(t, map[string]string{"GH_STUB_API_FAIL": "1"})

	require.NoError(t, res.err,
		"a transient state-lookup failure must not fail the lane:\n%s", res.out)
	require.Equal(t, 1, res.dispatches,
		"the lane must still dispatch after a failed state lookup:\n%s", res.out)
	require.Contains(t, res.out, "::warning::",
		"the tolerated lookup failure should be visible in the run log for diagnosis:\n%s", res.out)
	require.Contains(t, res.out, "Run 424242 in stablekernel/cascade-example-2env completed successfully")
}
