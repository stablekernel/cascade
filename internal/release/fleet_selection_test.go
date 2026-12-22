package release

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// The canonical fleet roster the plan job must select from, spelled out here
// independently of fleet-e2e.yaml so a dropped or renamed repo is caught by
// comparison rather than by trust.
var fleetSelectionRoster = []string{
	"primary", "artifact-a", "artifact-b", "4env", "3env", "2env",
	"single-env", "release-only", "no-env", "callbacks", "rollback-dispatch",
	"monorepo", "retries", "dryrun",
}

type fleetSelStep struct {
	Name string                 `yaml:"name"`
	ID   string                 `yaml:"id"`
	Run  string                 `yaml:"run"`
	If   string                 `yaml:"if"`
	Uses string                 `yaml:"uses"`
	With map[string]interface{} `yaml:"with"`
	Env  map[string]string      `yaml:"env"`
}

type fleetSelStrategy struct {
	FailFast *bool     `yaml:"fail-fast"`
	Matrix   yaml.Node `yaml:"matrix"`
}

type fleetSelJob struct {
	If       string                 `yaml:"if"`
	Needs    yaml.Node              `yaml:"needs"`
	Steps    []fleetSelStep         `yaml:"steps"`
	Strategy *fleetSelStrategy      `yaml:"strategy"`
	Outputs  map[string]string      `yaml:"outputs"`
	Uses     string                 `yaml:"uses"`
	With     map[string]interface{} `yaml:"with"`
}

type fleetSelWorkflow struct {
	Jobs map[string]fleetSelJob `yaml:"jobs"`
}

// loadFleetSelectionWorkflow decodes the jobs graph of the pinned fleet
// workflow. The top-level `on:` key is left undecoded on purpose: YAML 1.1
// reads the bare word `on` as a boolean, and the trigger shape is asserted by
// string match where it matters.
func loadFleetSelectionWorkflow(t *testing.T) fleetSelWorkflow {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(fleetRepoRoot(t), ".github", "workflows", "fleet-e2e.yaml"))
	require.NoError(t, err)

	var wf fleetSelWorkflow
	require.NoError(t, yaml.Unmarshal(data, &wf))
	return wf
}

// fleetSelectionStep returns the one step in a job whose name or id matches.
func fleetSelectionStep(t *testing.T, job, step string) fleetSelStep {
	t.Helper()

	wf := loadFleetSelectionWorkflow(t)
	j, ok := wf.Jobs[job]
	require.True(t, ok, "fleet-e2e.yaml must define the %s job", job)
	for _, s := range j.Steps {
		if s.Name == step || s.ID == step {
			return s
		}
	}
	t.Fatalf("fleet-e2e.yaml job %q has no step named or id'd %q", job, step)
	return fleetSelStep{}
}

// fleetStepEnv builds a minimal allowlisted environment for a step body:
// nothing leaks in from the test process (REPOS_INPUT, GH_TOKEN, a parent
// selector, ...), so a step observes exactly the inputs the test supplies.
func fleetStepEnv(t *testing.T, pairs ...string) []string {
	t.Helper()
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
	}
	return append(env, pairs...)
}

// parseFleetStepOutput parses a GITHUB_OUTPUT-style file: one key=value per
// line, splitting each line at the first '=' only, skipping lines without a
// separator. Read errors are fatal.
func parseFleetStepOutput(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	outputs := make(map[string]string)
	for _, line := range strings.Split(string(data), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		outputs[key] = value
	}
	return outputs
}

// runFleetSelectionStep executes a real step body in an isolated temp working
// directory with the given environment (every referenced variable must be
// supplied: the body runs under set -u, exactly as GitHub always sets inputs).
// It returns the exit code, combined output, the parsed GITHUB_OUTPUT pairs and
// the rendered step summary.
func runFleetSelectionStep(t *testing.T, body string, env map[string]string) (int, string, map[string]string, string) {
	t.Helper()
	require.NotEmpty(t, body, "refusing to run an empty step body")

	bash, err := exec.LookPath("bash")
	require.NoError(t, err)

	workDir := t.TempDir()
	script := filepath.Join(workDir, "step.sh")
	require.NoError(t, os.WriteFile(script, []byte(body), 0o700))

	outputPath := filepath.Join(workDir, "github_output")
	summaryPath := filepath.Join(workDir, "github_summary")
	require.NoError(t, os.WriteFile(outputPath, nil, 0o600))
	require.NoError(t, os.WriteFile(summaryPath, nil, 0o600))

	cmd := exec.Command(bash, script)
	cmd.Dir = workDir
	pairs := []string{"GITHUB_OUTPUT=" + outputPath, "GITHUB_STEP_SUMMARY=" + summaryPath}
	for k, v := range env {
		pairs = append(pairs, k+"="+v)
	}
	cmd.Env = fleetStepEnv(t, pairs...)

	out, runErr := cmd.CombinedOutput()
	exitCode := 0
	if runErr != nil {
		exitErr, ok := runErr.(*exec.ExitError)
		require.True(t, ok, "step was killed, not rejected: %v", runErr)
		exitCode = exitErr.ExitCode()
	}

	outputs := parseFleetStepOutput(t, outputPath)
	summary, err := os.ReadFile(summaryPath)
	require.NoError(t, err)
	return exitCode, string(out), outputs, string(summary)
}

// runFleetPlanSelector runs the plan job's real select step with a repos
// selector. An unset input is modeled by the absence of REPOS_INPUT.
func runFleetPlanSelector(t *testing.T, reposSelector string, set bool) (int, string, map[string]string, string) {
	t.Helper()

	env := map[string]string{}
	if set {
		env["REPOS_INPUT"] = reposSelector
	}
	body := fleetSelectionStep(t, "plan", "Select lanes from repos input").Run
	return runFleetSelectionStep(t, body, env)
}

// requirePlanSelection asserts the outputs a valid selection must produce.
func requirePlanSelection(t *testing.T, outputs map[string]string, want map[string]string) {
	t.Helper()

	for _, key := range []string{"run_primary", "run_dependents", "run_heavy", "run_remainder", "full_run"} {
		require.Contains(t, outputs, key, "plan must keep the %s output", key)
	}
	for key, wantValue := range want {
		require.Equal(t, wantValue, outputs[key], "plan output %s", key)
	}
}

func jsonSlice(t *testing.T, raw string) []string {
	t.Helper()

	var out []string
	require.NoError(t, json.Unmarshal([]byte(raw), &out), "plan matrix output must be a JSON array: %q", raw)
	return out
}

// TestFleetPlanSelector_DefaultSelectsWholeRoster pins the default behavior:
// an unset input, an empty input and the sole value `all` all select the full
// canonical roster with full_run=true.
func TestFleetPlanSelector_DefaultSelectsWholeRoster(t *testing.T) {
	for name, tc := range map[string]struct {
		reposSelector string
		set           bool
	}{
		"unset input": {set: false},
		"empty input": {set: true},
		"literal all": {reposSelector: "all", set: true},
		"padded all":  {reposSelector: " all ", set: true},
	} {
		t.Run(name, func(t *testing.T) {
			code, out, outputs, summary := runFleetPlanSelector(t, tc.reposSelector, tc.set)
			require.Zerof(t, code, "selector %q must be accepted: %s", tc.reposSelector, out)
			requirePlanSelection(t, outputs, map[string]string{
				"run_primary": "true", "run_dependents": "true", "run_heavy": "true",
				"run_remainder": "true", "full_run": "true",
			})
			// The matrices stay lane-scoped; the roster comparison lives in
			// TestFleetPlanSelector_RosterMatchesRepin.
			require.Equal(t, fleetSelectionRoster[1:3], jsonSlice(t, outputs["dependents_repos"]))
			require.Equal(t, append([]string{}, fleetSelectionRoster[4:]...), jsonSlice(t, outputs["remainder_repos"]))
			for _, repo := range fleetSelectionRoster {
				require.Contains(t, summary, repo, "summary must name every selected repo")
			}
		})
	}
}

// TestFleetPlanSelector_ValidSubsetsSelectExactMatrices covers the diagnostic
// subset selections: exact matrices in canonical roster order, deduplicated,
// with full_run=false even when the explicit list is exhaustive.
func TestFleetPlanSelector_ValidSubsetsSelectExactMatrices(t *testing.T) {
	exhaustive := strings.Join(fleetSelectionRoster, ",")
	for name, tc := range map[string]struct {
		reposSelector string
		want          map[string]string
		wantDeps      []string
		wantRemainder []string
	}{
		"primary with one dependent": {
			reposSelector: "primary,artifact-a",
			want:          map[string]string{"run_primary": "true", "run_dependents": "true", "run_heavy": "false", "run_remainder": "false", "full_run": "false"},
			wantDeps:      []string{"artifact-a"},
		},
		"space separated with duplicates": {
			reposSelector: " 2env  2env, 2env ",
			want:          map[string]string{"run_primary": "false", "run_dependents": "false", "run_heavy": "false", "run_remainder": "true", "full_run": "false"},
			wantRemainder: []string{"2env"},
		},
		"independent single remainder repo": {
			reposSelector: "2env",
			want:          map[string]string{"run_primary": "false", "run_dependents": "false", "run_heavy": "false", "run_remainder": "true", "full_run": "false"},
			wantRemainder: []string{"2env"},
		},
		"heavy alone": {
			reposSelector: "4env",
			want:          map[string]string{"run_primary": "false", "run_dependents": "false", "run_heavy": "true", "run_remainder": "false", "full_run": "false"},
		},
		"multiple remainder repos keep roster order": {
			reposSelector: "2env,3env",
			want:          map[string]string{"run_remainder": "true", "full_run": "false"},
			wantRemainder: []string{"3env", "2env"},
		},
		"both dependents with primary": {
			reposSelector: "primary,artifact-b,artifact-a",
			want:          map[string]string{"run_primary": "true", "run_dependents": "true", "full_run": "false"},
			wantDeps:      []string{"artifact-a", "artifact-b"},
		},
		"exhaustive explicit list stays diagnostic": {
			reposSelector: exhaustive,
			want: map[string]string{
				"run_primary": "true", "run_dependents": "true", "run_heavy": "true",
				"run_remainder": "true", "full_run": "false",
			},
			wantDeps:      []string{"artifact-a", "artifact-b"},
			wantRemainder: fleetSelectionRoster[4:],
		},
	} {
		t.Run(name, func(t *testing.T) {
			code, out, outputs, summary := runFleetPlanSelector(t, tc.reposSelector, true)
			require.Zerof(t, code, "selector %q must be accepted: %s", tc.reposSelector, out)
			requirePlanSelection(t, outputs, tc.want)
			if tc.wantDeps != nil {
				require.Equal(t, tc.wantDeps, jsonSlice(t, outputs["dependents_repos"]))
			} else {
				require.Equal(t, "[]", outputs["dependents_repos"])
			}
			if tc.wantRemainder != nil {
				require.Equal(t, tc.wantRemainder, jsonSlice(t, outputs["remainder_repos"]))
			} else {
				require.Equal(t, "[]", outputs["remainder_repos"])
			}
			// The summary must show the selected names and the resolved
			// matrices, not only the four lane flags.
			require.Contains(t, summary, "Selected repos:")
			require.Contains(t, summary, outputs["dependents_repos"])
			require.Contains(t, summary, outputs["remainder_repos"])
		})
	}
}

// TestFleetPlanSelector_RejectsInvalidSelections pins the refusals: an invalid
// selector must fail the plan job with the offending name or remedy named, so
// a partial lane can never run silently.
func TestFleetPlanSelector_RejectsInvalidSelections(t *testing.T) {
	for name, tc := range map[string]struct {
		reposSelector string
		wantErr       []string
	}{
		"delimiter only":            {reposSelector: ",", wantErr: []string{"separators"}},
		"whitespace only":           {reposSelector: "   ", wantErr: []string{"separators"}},
		"comma and space only":      {reposSelector: " , , ", wantErr: []string{"separators"}},
		"all mixed with others":     {reposSelector: "all,2env", wantErr: []string{"all"}},
		"all trailing":              {reposSelector: "2env all", wantErr: []string{"all"}},
		"unknown alone":             {reposSelector: "bogus", wantErr: []string{"bogus"}},
		"unknown mixed with valid":  {reposSelector: "2env,bogus", wantErr: []string{"bogus"}},
		"two unknowns":              {reposSelector: "bogus,noteven", wantErr: []string{"bogus", "noteven"}},
		"glob metacharacters":       {reposSelector: "*", wantErr: []string{"*"}},
		"globbed prefix":            {reposSelector: "4env*", wantErr: []string{"4env*"}},
		"dependent without primary": {reposSelector: "artifact-a", wantErr: []string{"artifact-a", "primary"}},
		"other dependent alone":     {reposSelector: "artifact-b", wantErr: []string{"artifact-b", "primary"}},
		"both dependents alone":     {reposSelector: "artifact-a,artifact-b", wantErr: []string{"primary"}},
		"dependent with unrelated":  {reposSelector: "artifact-a,2env", wantErr: []string{"primary"}},
	} {
		t.Run(name, func(t *testing.T) {
			code, out, outputs, _ := runFleetPlanSelector(t, tc.reposSelector, true)
			require.Equalf(t, 1, code, "selector %q must be rejected", tc.reposSelector)
			for _, fragment := range tc.wantErr {
				require.Contains(t, out, fragment, "rejection must name the problem and remedy")
			}
			require.Empty(t, outputs, "a rejected selector must emit no plan outputs")
		})
	}
}

// TestFleetPlanSelector_GlobsDoNotExpand proves selection is by literal name:
// with a decoy file in the working directory, a `*` selector must still be
// rejected rather than expanding into roster names.
func TestFleetPlanSelector_GlobsDoNotExpand(t *testing.T) {
	body := fleetSelectionStep(t, "plan", "Select lanes from repos input").Run

	bash, err := exec.LookPath("bash")
	require.NoError(t, err)
	workDir := t.TempDir()
	// A decoy whose name IS a roster entry: without disabling glob expansion,
	// `*` would expand to it and the selector would silently become valid.
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "2env"), nil, 0o600))
	script := filepath.Join(workDir, "step.sh")
	require.NoError(t, os.WriteFile(script, []byte(body), 0o700))
	outputPath := filepath.Join(workDir, "github_output")
	require.NoError(t, os.WriteFile(outputPath, nil, 0o600))

	cmd := exec.Command(bash, script)
	cmd.Dir = workDir
	cmd.Env = fleetStepEnv(t,
		"GITHUB_OUTPUT="+outputPath,
		"GITHUB_STEP_SUMMARY="+filepath.Join(workDir, "summary"),
		"REPOS_INPUT=*",
	)
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "a glob selector must be rejected, not expanded: %s", out)
	require.Contains(t, string(out), "*")
}

// TestFleetPlanSelector_RosterMatchesRepin pins the single source of truth:
// the plan roster, the suite-rc-repin roster and the test roster must agree.
func TestFleetPlanSelector_RosterMatchesRepin(t *testing.T) {
	code, out, outputs, summary := runFleetPlanSelector(t, "all", true)
	require.Zerof(t, code, "the whole-roster selector must be accepted: %s", out)
	require.Equal(t, fleetSelectionRoster[1:3], jsonSlice(t, outputs["dependents_repos"]))
	require.Equal(t, append([]string{}, fleetSelectionRoster[4:]...), jsonSlice(t, outputs["remainder_repos"]))

	data, err := os.ReadFile(filepath.Join(fleetRepoRoot(t), ".github", "workflows", "suite-rc-repin.yaml"))
	require.NoError(t, err)
	require.Contains(t, string(data), strings.Join(fleetSelectionRoster, " "),
		"suite-rc-repin.yaml must repin exactly the plan roster")

	// The summary must name the full selected roster, the lane matrices and
	// the dependents' prerequisite on primary.
	require.Regexp(t, `Selected repos: ?`+strings.Join(fleetSelectionRoster, " ")+`($|\n)`, summary)
	require.Contains(t, summary, outputs["dependents_repos"])
	require.Contains(t, summary, outputs["remainder_repos"])
	require.Contains(t, summary, "primary", "the summary must name the prerequisite lane")
}

type laneState struct {
	flag   string
	result string
}

// fleetLaneLabel maps a lane key to the row label the aggregate summary
// actually renders for it. If the workflow's summary table changes its
// wording, the planned-vs-actual assertions fail here first.
func fleetLaneLabel(lane string) string {
	return map[string]string{
		"primary":    "primary",
		"dependents": "dependents (artifact-a, artifact-b)",
		"heavy":      "4env (heavy, alone)",
		"remainder":  "remainder (3env, 2env, single-env, release-only, no-env, callbacks, rollback-dispatch, monorepo, retries, dryrun)",
	}[lane]
}

func fleetAggregateEnv(lanes map[string]laneState) map[string]string {
	env := map[string]string{
		"EVENT_NAME":     "workflow_dispatch",
		"WR_EVENT":       "",
		"WR_CONCLUSION":  "",
		"WR_HEAD_BRANCH": "",
		"VERSION":        "v9.8.7-rc.0",
		"PLAN_RESULT":    "success",
		"R_RESOLVE":      "success",
		"R_REPIN":        "success",
	}
	for lane, state := range lanes {
		env["PLAN_"+strings.ToUpper(lane)] = state.flag
		env["R_"+strings.ToUpper(lane)] = state.result
	}
	return env
}

func allFleetLanes(state laneState) map[string]laneState {
	return map[string]laneState{
		"primary": state, "dependents": state, "heavy": state, "remainder": state,
	}
}

// runFleetAggregate runs the aggregate gate's real step body with the given
// lane plan/result pairs and returns whether the gate accepted the run.
func runFleetAggregate(t *testing.T, lanes map[string]laneState) (accepted bool, out, summary string) {
	t.Helper()

	body := fleetSelectionStep(t, "aggregate", "Aggregate fleet result").Run
	code, combined, _, rendered := runFleetSelectionStep(t, body, fleetAggregateEnv(lanes))
	require.NotEqual(t, 2, code, "the gate must fail with a verdict, not a harness error: %s", combined)
	return code == 0, combined, rendered
}

// TestFleetGate_AcceptsOnlyReconciledRuns pins the aggregate verdicts: a
// validation context is green only when the plan succeeded and every lane's
// plan flag matches its job result exactly.
func TestFleetGate_AcceptsOnlyReconciledRuns(t *testing.T) {
	cases := map[string]struct {
		lanes    map[string]laneState
		accepted bool
		wantErr  []string
	}{
		"full run all lanes success": {
			lanes: allFleetLanes(laneState{"true", "success"}), accepted: true,
		},
		"valid subset with legit skips": {
			lanes: map[string]laneState{
				"primary": {"false", "skipped"}, "dependents": {"false", "skipped"},
				"heavy": {"false", "skipped"}, "remainder": {"true", "success"},
			},
			accepted: true,
		},
		"selected lane skipped": {
			lanes: map[string]laneState{
				"primary": {"true", "success"}, "dependents": {"true", "skipped"},
				"heavy": {"true", "success"}, "remainder": {"true", "success"},
			},
			wantErr: []string{"dependents", "skipped", "success"},
		},
		"selected lane failed": {
			lanes:   allFleetLanes(laneState{"true", "failure"}),
			wantErr: []string{"primary", "failure"},
		},
		"selected lane cancelled": {
			lanes: map[string]laneState{
				"primary": {"true", "success"}, "dependents": {"true", "success"},
				"heavy": {"true", "cancelled"}, "remainder": {"true", "success"},
			},
			wantErr: []string{"heavy", "cancelled"},
		},
		"unselected lane ran anyway": {
			lanes: map[string]laneState{
				"primary": {"false", "success"}, "dependents": {"false", "skipped"},
				"heavy": {"false", "skipped"}, "remainder": {"false", "skipped"},
			},
			wantErr: []string{"primary", "success", "skipped"},
		},
		"missing job result": {
			lanes: map[string]laneState{
				"primary": {"true", ""}, "dependents": {"false", "skipped"},
				"heavy": {"false", "skipped"}, "remainder": {"false", "skipped"},
			},
			wantErr: []string{"primary"},
		},
		"invalid plan flag": {
			lanes: map[string]laneState{
				"primary": {"maybe", "success"}, "dependents": {"false", "skipped"},
				"heavy": {"false", "skipped"}, "remainder": {"false", "skipped"},
			},
			wantErr: []string{"primary", "maybe"},
		},
		"empty plan flag": {
			lanes: map[string]laneState{
				"primary": {"", "success"}, "dependents": {"false", "skipped"},
				"heavy": {"false", "skipped"}, "remainder": {"false", "skipped"},
			},
			wantErr: []string{"primary"},
		},
		"everything skipped": {
			lanes:   allFleetLanes(laneState{"false", "skipped"}),
			wantErr: []string{"no fan-out lane ran"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			accepted, out, summary := runFleetAggregate(t, tc.lanes)
			require.Equal(t, tc.accepted, accepted, "gate verdict: %s", out)
			for _, fragment := range tc.wantErr {
				require.Contains(t, out, fragment)
			}
			// The summary is written before the gate decides, so a rejected
			// run must still diagnose itself: planned intent next to the
			// actual result per lane, never a blanket "skipped means
			// unselected" claim.
			require.Contains(t, summary, "| Lane | Planned | Result |",
				"the summary must pair planned intent with the actual result")
			require.NotContains(t, summary, "was not selected by the repos input",
				"a skipped lane can be a failed prerequisite, not an unselected one")
			for lane, state := range tc.lanes {
				row := "| " + fleetLaneLabel(lane) + " | " + state.flag + " | " + state.result + " |"
				require.Contains(t, summary, row, "summary must show planned vs actual for %s", lane)
			}
		})
	}

	// The retained fail-closed guards: a candidate context with a failed
	// resolve, an empty version or a failed/skipped repin can never be green.
	for name, mutate := range map[string]func(map[string]string){
		"resolve failed":    func(env map[string]string) { env["R_RESOLVE"] = "failure" },
		"repin skipped":     func(env map[string]string) { env["R_REPIN"] = "skipped" },
		"no version":        func(env map[string]string) { env["VERSION"] = "" },
		"non-candidate ref": func(env map[string]string) { env["VERSION"] = "v9.8.7" },
		"plan failed":       func(env map[string]string) { env["PLAN_RESULT"] = "failure" },
		"plan skipped":      func(env map[string]string) { env["PLAN_RESULT"] = "skipped" },
	} {
		t.Run(name, func(t *testing.T) {
			env := fleetAggregateEnv(allFleetLanes(laneState{"true", "success"}))
			mutate(env)
			body := fleetSelectionStep(t, "aggregate", "Aggregate fleet result").Run
			code, combined, _, _ := runFleetSelectionStep(t, body, env)
			require.NotEqual(t, 0, code, "the gate must fail closed: %s", combined)
		})
	}
}

// TestFleetGate_NonCandidateContextIsCleanNoOp retains the retained no-op: a
// non-candidate Release completion validates nothing and stays green.
func TestFleetGate_NonCandidateContextIsCleanNoOp(t *testing.T) {
	env := fleetAggregateEnv(allFleetLanes(laneState{"false", "skipped"}))
	env["EVENT_NAME"] = "workflow_run"
	env["WR_EVENT"] = "push"
	env["WR_CONCLUSION"] = "success"
	env["WR_HEAD_BRANCH"] = "v9.8.7"
	body := fleetSelectionStep(t, "aggregate", "Aggregate fleet result").Run
	code, combined, _, _ := runFleetSelectionStep(t, body, env)
	require.Equalf(t, 0, code, "a non-candidate context is a clean no-op: %s", combined)
	require.Contains(t, combined, "nothing to validate")
}

// TestFleetGate_RejectsEverySelectedSkip drives each required lane to a
// skipped result while its plan flag still says selected, with every other
// lane green. The gate must reject all four: deleting any single check_lane
// call (or rewiring it to another lane's outputs) flips one of these cases
// to an accepted run.
func TestFleetGate_RejectsEverySelectedSkip(t *testing.T) {
	for _, lane := range []string{"primary", "dependents", "heavy", "remainder"} {
		t.Run("selected "+lane+" skipped", func(t *testing.T) {
			lanes := allFleetLanes(laneState{"true", "success"})
			lanes[lane] = laneState{"true", "skipped"}
			accepted, out, summary := runFleetAggregate(t, lanes)
			require.Falsef(t, accepted, "a selected %s that skipped must red the gate: %s", lane, out)
			require.Contains(t, out, lane, "the rejection must name the offending lane")
			require.Contains(t, summary, "The repin job re-stamped every example repo",
				"repin succeeded here, so the re-stamp claim stays honest even when a later lane mismatches")
		})
	}
	t.Run("failed plan with skipped repin is not a completed re-stamp", func(t *testing.T) {
		// PLAN_RESULT=failure with R_REPIN=skipped: the summary block renders
		// before the gate verdict, so it must not claim the repin re-stamped
		// every repo in a context where it provably did not.
		env := fleetAggregateEnv(allFleetLanes(laneState{"false", "skipped"}))
		env["PLAN_RESULT"] = "failure"
		env["R_REPIN"] = "skipped"
		body := fleetSelectionStep(t, "aggregate", "Aggregate fleet result").Run
		code, _, _, rendered := runFleetSelectionStep(t, body, env)
		require.NotEqual(t, 2, code, "the gate must fail with a verdict, not a harness error")
		require.NotContains(t, rendered, "The repin job re-stamped every example repo",
			"a skipped repin must not be summarized as a completed re-stamp")
	})
	t.Run("failed repin may have partially re-stamped", func(t *testing.T) {
		// A failed repin can leave a partial update behind: the summary must
		// say a full re-stamp was not confirmed and some repos may already
		// have changed, never that the repos were left untouched.
		env := fleetAggregateEnv(allFleetLanes(laneState{"false", "skipped"}))
		env["R_REPIN"] = "failure"
		body := fleetSelectionStep(t, "aggregate", "Aggregate fleet result").Run
		code, _, _, rendered := runFleetSelectionStep(t, body, env)
		require.NotEqual(t, 2, code, "the gate must fail with a verdict, not a harness error")
		require.NotContains(t, rendered, "were not re-stamped",
			"a failed repin must not claim the repos were left untouched: a partial update may already have landed")
		require.Contains(t, rendered, "was not confirmed",
			"the summary must say a full re-stamp was not confirmed")
		require.Contains(t, rendered, "some repos may already have been re-stamped",
			"the summary must warn that some repos may already have changed")
	})
	t.Run("green gate keeps the re-stamp claim", func(t *testing.T) {
		_, _, summary := runFleetAggregate(t, allFleetLanes(laneState{"true", "success"}))
		require.Contains(t, summary, "The repin job re-stamped every example repo",
			"the honest claim must survive for the case that earns it")
	})
}

// TestFleetPlanOutputs_MapTheSelectorVerbatim pins the job-level output
// mapping itself: every plan output must flow from the selector step's own
// output of the same name. A rewire (e.g. full_run fed from run_remainder,
// or remainder_repos fed from the dependents matrix) breaks the joint case
// here instead of drifting through the gate silently.
func TestFleetPlanOutputs_MapTheSelectorVerbatim(t *testing.T) {
	wf := loadFleetSelectionWorkflow(t)
	want := map[string]string{}
	for _, key := range []string{
		"run_primary", "run_dependents", "run_heavy", "run_remainder",
		"dependents_repos", "remainder_repos", "full_run",
	} {
		want[key] = "${{ steps.select.outputs." + key + " }}"
	}
	require.Equal(t, want, wf.Jobs["plan"].Outputs,
		"every plan output must map from its own selector output, verbatim")
}

// TestFleetGate_ConsumesTheRealPlanOutputs wires the producer to the
// consumer: the plan selector's step outputs flow through the workflow's
// own declared job-output mapping into the aggregate's actual env block, so
// a rename or rewire on either side breaks the joint case instead of
// drifting silently.
func TestFleetGate_ConsumesTheRealPlanOutputs(t *testing.T) {
	// planJobOutputs applies the workflow's declared plan.outputs mapping to
	// the selector step's outputs, the way GitHub would. A mapping that
	// points at another output (or a literal) cannot be resolved from the
	// step outputs and fails here.
	planJobOutputs := func(t *testing.T, stepOutputs map[string]string) map[string]string {
		wf := loadFleetSelectionWorkflow(t)
		job := map[string]string{}
		for key, expr := range wf.Jobs["plan"].Outputs {
			value, ok := stepOutputs[strings.TrimPrefix(strings.TrimSuffix(expr, " }}"), "${{ steps.select.outputs.")]
			require.Truef(t, ok, "plan output %s maps from %q, which the selector does not produce", key, expr)
			job[key] = value
		}
		return job
	}

	feed := func(t *testing.T, selector string, set bool, results map[string]string) (bool, int) {
		planCode, planOut, stepOutputs, _ := runFleetPlanSelector(t, selector, set)
		require.Zerof(t, planCode, "the selector must be accepted: %s", planOut)
		outputs := planJobOutputs(t, stepOutputs)
		lanes := map[string]laneState{}
		for _, lane := range []string{"primary", "dependents", "heavy", "remainder"} {
			flag := outputs["run_"+lane]
			result, ok := results[lane]
			if !ok {
				result = map[string]string{"true": "success", "false": "skipped"}[flag]
			}
			lanes[lane] = laneState{flag, result}
		}
		body := fleetSelectionStep(t, "aggregate", "Aggregate fleet result").Run
		code, _, _, _ := runFleetSelectionStep(t, body, fleetAggregateEnv(lanes))
		return code == 0, code
	}

	t.Run("full roster plan feeds a green gate", func(t *testing.T) {
		accepted, code := feed(t, "all", true, nil)
		require.Truef(t, accepted, "the plan's own outputs must satisfy the gate (exit %d)", code)
	})
	t.Run("subset plan feeds a green gate", func(t *testing.T) {
		accepted, code := feed(t, "2env", true, nil)
		require.Truef(t, accepted, "a diagnostic subset's outputs must satisfy the gate (exit %d)", code)
	})
	t.Run("planned lane that skipped is rejected", func(t *testing.T) {
		accepted, code := feed(t, "all", true, map[string]string{"heavy": "skipped"})
		require.Falsef(t, accepted, "planned=true with a skipped job must red the gate (exit %d)", code)
	})
}

// TestFleetPlanSelector_EnvironmentIsolation proves the harness runs step
// bodies on a minimal allowlisted environment: a selector or token exported
// in the parent test process must never reach the step, so an unset input
// still means the whole roster and no inherited secret can leak in.
func TestFleetPlanSelector_EnvironmentIsolation(t *testing.T) {
	t.Setenv("REPOS_INPUT", "2env")
	t.Setenv("GH_TOKEN", "leaked-credential")
	t.Setenv("FULL_RUN", "false")
	code, out, outputs, _ := runFleetPlanSelector(t, "", false)
	require.Zerof(t, code, "a leaked parent selector must not change the default: %s", out)
	requirePlanSelection(t, outputs, map[string]string{
		"run_primary": "true", "run_dependents": "true", "run_heavy": "true",
		"run_remainder": "true", "full_run": "true",
	})
}

type laneBindings struct {
	flag   string
	result string
}

// checkLaneCalls extracts the gate's explicit per-lane reconciliation calls
// from the real step body: the lane order and, per lane, which plan-flag and
// job-result variables the call actually reads.
func checkLaneCalls(t *testing.T, body string) (lanes []string, bindings map[string]laneBindings) {
	t.Helper()
	bindings = map[string]laneBindings{}
	matches := regexp.MustCompile(`(?m)^check_lane (\w+) "\$(PLAN_\w+)" "\$(R_\w+)"$`).FindAllStringSubmatch(body, -1)
	require.NotEmpty(t, matches, "the gate must reconcile lanes via check_lane")
	for _, m := range matches {
		lanes = append(lanes, m[1])
		bindings[m[1]] = laneBindings{flag: strings.TrimPrefix(m[2], "$"), result: strings.TrimPrefix(m[3], "$")}
	}
	return lanes, bindings
}

// TestFleetGate_ReconcilesPlanOutputs pins the wiring the reconciliation
// depends on: the aggregate consumes the plan result and all four plan flags
// alongside the job results, and every fan-out lane keeps its plan/repin gates,
// exact matrix wiring and dispatch inputs.
func TestFleetGate_ReconcilesPlanOutputs(t *testing.T) {
	wf := loadFleetSelectionWorkflow(t)

	aggregate := wf.Jobs["aggregate"]
	require.Equal(t, "always()", aggregate.If, "the gate must render a verdict on every run")
	require.Equal(t, []string{"resolve", "plan", "repin", "primary", "dependents", "heavy", "remainder"},
		needsList(t, aggregate.Needs),
		"the gate must aggregate exactly the seven jobs: dropping one lane's need (e.g. remainder's) would let its verdict go unreconciled")
	for _, lane := range []string{"primary", "dependents", "heavy", "remainder"} {
		job, ok := wf.Jobs[lane]
		require.True(t, ok)
		// The aggregate's env block and needs must carry both the plan flag
		// and the job result for every lane, explicitly.
		require.Contains(t, needsList(t, job.Needs), "plan")
		require.Contains(t, needsList(t, job.Needs), "repin")
		require.Contains(t, needsList(t, job.Needs), "resolve")
	}
	// Repin is a hard prerequisite, never an always()-run: it must be skipped
	// (not re-run unconditionally) when resolve or plan fail, and every lane
	// keeps its own repin-success gate below.
	require.Empty(t, wf.Jobs["repin"].If,
		"repin must not carry an if: — an always() repin would run (and push) even when plan or resolve failed")
	require.Equal(t, []string{"resolve", "plan"}, needsList(t, wf.Jobs["repin"].Needs),
		"repin must depend on exactly resolve and plan")

	step := fleetSelectionStep(t, "aggregate", "Aggregate fleet result")
	// The step itself must be unconditional inside its always() job: an
	// event-name guard added to the STEP would silently skip the verdict —
	// and the reconciliation it performs — on scheduled and workflow_run
	// runs while the job still concludes success.
	require.Empty(t, step.If,
		"the aggregate step must run on every event: a manual-only guard would skip the verdict exactly when scheduled runs need it")
	// The gate must read each value from its own source, exactly: a plan flag
	// rewired to another lane's output (or a job result sourced from
	// github.sha) must fail this comparison, not just a missing key.
	wantSources := map[string]string{
		"EVENT_NAME":      "${{ github.event_name }}",
		"WR_EVENT":        "${{ github.event.workflow_run.event }}",
		"WR_CONCLUSION":   "${{ github.event.workflow_run.conclusion }}",
		"WR_HEAD_BRANCH":  "${{ github.event.workflow_run.head_branch }}",
		"R_RESOLVE":       "${{ needs.resolve.result }}",
		"R_REPIN":         "${{ needs.repin.result }}",
		"R_PRIMARY":       "${{ needs.primary.result }}",
		"R_DEPENDENTS":    "${{ needs.dependents.result }}",
		"R_HEAVY":         "${{ needs.heavy.result }}",
		"R_REMAINDER":     "${{ needs.remainder.result }}",
		"PLAN_RESULT":     "${{ needs.plan.result }}",
		"PLAN_PRIMARY":    "${{ needs.plan.outputs.run_primary }}",
		"PLAN_DEPENDENTS": "${{ needs.plan.outputs.run_dependents }}",
		"PLAN_HEAVY":      "${{ needs.plan.outputs.run_heavy }}",
		"PLAN_REMAINDER":  "${{ needs.plan.outputs.run_remainder }}",
		"VERSION":         "${{ needs.resolve.outputs.cascade_version }}",
	}
	require.Equal(t, wantSources, step.Env,
		"the gate must consume exactly these sources for these keys")
	require.NotContains(t, step.Run, "|| true", "the gate must not tolerate failures")

	// The resolve job must export exactly the compute step's version and
	// commit: a job output rewired to github.sha (the controller's checkout)
	// flows into repin, every dispatch and the evidence marker while every
	// step-level check still reads the compute outputs.
	require.Equal(t, map[string]string{
		"cascade_version":     "${{ steps.compute.outputs.cascade_version }}",
		"cascade_version_sha": "${{ steps.compute.outputs.cascade_version_sha }}",
	}, wf.Jobs["resolve"].Outputs,
		"resolve must export exactly the compute step's version and peeled candidate commit, not github.sha")

	// Repin is a reusable-workflow call: its action identity and with: block
	// pin the same version and candidate commit resolve exported, so the
	// re-stamp can never drift onto the controller's checkout.
	repin := wf.Jobs["repin"]
	require.Equal(t, "./.github/workflows/suite-rc-repin.yaml", repin.Uses,
		"repin must call the shared suite-rc-repin workflow")
	require.Equal(t, map[string]interface{}{
		"cascade_version":     "${{ needs.resolve.outputs.cascade_version }}",
		"cascade_version_sha": "${{ needs.resolve.outputs.cascade_version_sha }}",
	}, repin.With,
		"repin must re-stamp exactly the resolved version and peeled candidate commit, not github.sha")

	// Every fan-out lane keeps its exact plan gate, matrix and dispatch
	// inputs, so plan outputs remain the single selection authority. The
	// expressions are pinned verbatim: dropping a lane's always() or repin
	// guard, or rewiring a dispatch to github.sha, changes which results the
	// gate can reconcile.
	wantLaneIf := map[string]string{
		"primary":    "needs.plan.outputs.run_primary == 'true' && needs.repin.result == 'success'",
		"dependents": "needs.plan.outputs.run_dependents == 'true' && needs.primary.result == 'success'",
		"heavy":      "always() && needs.plan.outputs.run_heavy == 'true' && needs.repin.result == 'success'",
		"remainder":  "always() && needs.plan.outputs.run_remainder == 'true' && needs.repin.result == 'success'",
	}
	wantLaneNeeds := map[string][]string{
		"primary":    {"resolve", "plan", "repin"},
		"dependents": {"resolve", "plan", "repin", "primary"},
		"heavy":      {"resolve", "plan", "repin", "dependents"},
		"remainder":  {"resolve", "plan", "repin", "heavy"},
	}
	wantLaneRepo := map[string]string{
		"primary":    "${{ env.FLEET_OWNER }}/cascade-example-primary",
		"dependents": "${{ env.FLEET_OWNER }}/cascade-example-${{ matrix.repo }}",
		"heavy":      "${{ env.FLEET_OWNER }}/cascade-example-4env",
		"remainder":  "${{ env.FLEET_OWNER }}/cascade-example-${{ matrix.repo }}",
	}
	wantLaneStep := map[string]string{
		"primary":    "Dispatch and watch primary",
		"dependents": "Dispatch and watch",
		"heavy":      "Dispatch and watch 4env",
		"remainder":  "Dispatch and watch",
	}
	for lane, wantIf := range wantLaneIf {
		job := wf.Jobs[lane]
		require.Equal(t, wantIf, job.If, "lane %s must keep its exact plan gate", lane)
		require.Equal(t, wantLaneNeeds[lane], needsList(t, job.Needs),
			"lane %s must depend on exactly its prerequisite chain", lane)
		// The dispatch step must be unconditional inside the job: a step-level
		// `if: false` would leave a checkout-only job that concludes success
		// without dispatching any suite.
		dispatch := fleetSelectionStep(t, lane, wantLaneStep[lane])
		require.Empty(t, dispatch.If,
			"lane %s's dispatch step must not carry an if: that could skip it while the job succeeds", lane)
		// The action identity matters as much as its inputs: a lane swapped to
		// a checkout-only action would conclude success without dispatching
		// any suite, and the gate would reconcile a run that never happened.
		require.Equal(t, "./.github/actions/dispatch-suite", dispatch.Uses,
			"lane %s must dispatch through the shared dispatch-suite action", lane)
		require.Equal(t, wantLaneRepo[lane], dispatch.With["repo"], "lane %s dispatch repo", lane)
		// The version and commit under test come from resolve for every lane:
		// sourcing either from github.sha (the controller's checkout) would
		// validate the wrong revision.
		require.Equal(t, "${{ needs.resolve.outputs.cascade_version }}", dispatch.With["cascade_version"],
			"lane %s must dispatch the resolved version under test", lane)
		require.Equal(t, "${{ needs.resolve.outputs.cascade_version_sha }}", dispatch.With["cascade_version_sha"],
			"lane %s must dispatch the peeled candidate commit, not github.sha", lane)
	}

	// Every lane must be reconciled by an explicit check_lane call that reads
	// that lane's own plan flag and job result: dropping one call (e.g. the
	// remainder's) must fail this wiring check.
	lanes, bindings := checkLaneCalls(t, step.Run)
	require.Equal(t, []string{"primary", "dependents", "heavy", "remainder"}, lanes,
		"the gate must reconcile every lane, in order")
	for lane, envKeys := range bindings {
		require.Equal(t, "PLAN_"+strings.ToUpper(lane), envKeys.flag,
			"check_lane %s must read its own plan flag", lane)
		require.Equal(t, "R_"+strings.ToUpper(lane), envKeys.result,
			"check_lane %s must read its own job result", lane)
	}

	// No lane and no step may opt out of failure.
	data, err := os.ReadFile(filepath.Join(fleetRepoRoot(t), ".github", "workflows", "fleet-e2e.yaml"))
	require.NoError(t, err)
	require.NotContains(t, string(data), "continue-on-error",
		"fleet jobs must not opt out of failure")

	// Matrices come from the plan outputs via fromJSON.
	matrixRepo := func(job string) string {
		var matrix struct {
			Repo string `yaml:"repo"`
		}
		require.NoError(t, wf.Jobs[job].Strategy.Matrix.Decode(&matrix))
		return matrix.Repo
	}
	require.Equal(t, "${{ fromJSON(needs.plan.outputs.dependents_repos) }}", matrixRepo("dependents"))
	require.Equal(t, "${{ fromJSON(needs.plan.outputs.remainder_repos) }}", matrixRepo("remainder"))

	// The selector reads the repos input, not some other workflow input: a
	// swap to cascade_version (or any other input) must fail this comparison.
	select_ := fleetSelectionStep(t, "plan", "Select lanes from repos input")
	require.Equal(t, "${{ github.event.inputs.repos }}", select_.Env["REPOS_INPUT"],
		"the selector must read the repos input")
}

// TestFleetResolve_UploadsBoundEvidence pins the shared-contract artifact: the
// resolve job writes a newline-free fleet-evidence.txt binding run id, attempt,
// version under test, candidate commit and full-run flag, and uploads it with
// the existing markers under the exact name and path set the consumer reads.
func TestFleetResolve_UploadsBoundEvidence(t *testing.T) {
	wf := loadFleetSelectionWorkflow(t)
	resolve := wf.Jobs["resolve"]
	require.Contains(t, needsList(t, resolve.Needs), "plan",
		"resolve must run after plan so the full_run flag is available")

	// The artifact name is the consumer's download key: a rename on the
	// producer side would make auto-promote's download fail (or fetch a
	// stale artifact) while this job still concludes success.
	upload := fleetSelectionStep(t, "resolve", "Upload resolved version-under-test and run status")
	require.Equal(t, "version-under-test", upload.With["name"],
		"the upload must keep the exact artifact name the consumer downloads")
	path, ok := upload.With["path"].(string)
	require.True(t, ok, "upload path must be a string: %v", upload.With["path"])
	var uploaded []string
	for _, line := range strings.Split(path, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			uploaded = append(uploaded, line)
		}
	}
	require.Equal(t, []string{"version-under-test.txt", "full-run.txt", "fleet-evidence.txt"}, uploaded,
		"the shared artifact must carry exactly the three marker files, nothing more")
	require.Equal(t, "error", upload.With["if-no-files-found"])
	require.Equal(t, 7, upload.With["retention-days"])

	evidence := fleetSelectionStep(t, "resolve", "Write fleet evidence marker")
	for _, key := range []string{"RUN_ID", "RUN_ATTEMPT", "VERSION", "VERSION_SHA", "FULL_RUN"} {
		require.Contains(t, evidence.Env, key, "the evidence marker must bind %s", key)
	}
	// Each field is read from its own source, exactly: sourcing the candidate
	// commit from github.sha (the controller's checkout, not the peeled
	// candidate) must fail this comparison.
	wantEvidenceSources := map[string]string{
		"RUN_ID":      "${{ github.run_id }}",
		"RUN_ATTEMPT": "${{ github.run_attempt }}",
		"VERSION":     "${{ steps.compute.outputs.cascade_version }}",
		"VERSION_SHA": "${{ steps.compute.outputs.cascade_version_sha }}",
		"FULL_RUN":    "${{ needs.plan.outputs.full_run }}",
	}
	require.Equal(t, wantEvidenceSources, evidence.Env,
		"the evidence marker must bind each field from its own source")
	// The completeness marker is the other channel the consumer reads: its
	// only binding must be the plan's own full_run output. Rewiring it to
	// another plan output (e.g. run_remainder) would make a selective run
	// look full through this channel while the evidence marker still
	// records the truth — the exact inconsistency the consumer refuses.
	marker := fleetSelectionStep(t, "resolve", "Write fleet validation completeness marker")
	require.Equal(t, map[string]string{"FULL_RUN": "${{ needs.plan.outputs.full_run }}"}, marker.Env,
		"the completeness marker must bind its scope from the plan's full_run output, exactly")
	require.Contains(t, evidence.Run, "fleet-evidence.txt")
	require.Contains(t, evidence.Run, `printf '%s:%s:%s:%s:%s'`)
}

// runResolveMarkers drives the resolve job's real file-writing steps the way
// GitHub would wire them: the plan selector runs for the given scope, its
// outputs flow through the workflow's declared plan.outputs mapping, and each
// marker step reads its env from its own YAML binding — resolved against the
// mapped plan outputs, the compute step's outputs and this run's identity.
// No expression engine: a small table of the only sources those bindings may
// name, so an unexpected rewiring fails loudly instead of feeding the wrong
// value silently. Returns the work directory holding the written markers and
// the mapped full_run scope the plan actually produced.
func runResolveMarkers(t *testing.T, selector, runID, attempt string) (workDir, fullRun string) {
	t.Helper()

	const fakeSHA = "0123456789abcdef0123456789abcdef01234567"

	bash, err := exec.LookPath("bash")
	require.NoError(t, err)
	workDir = t.TempDir()

	// A git stub good enough for the compute step's ls-remote peel: it answers
	// every ls-remote with the same deterministic commit for the asked ref.
	fakeBin := filepath.Join(workDir, "bin")
	require.NoError(t, os.MkdirAll(fakeBin, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(fakeBin, "git"), []byte(
		"#!/bin/sh\n"+
			"[ \"$1\" = \"ls-remote\" ] || exit 1\n"+
			"printf '%s\\t%s\\n' \"$FAKE_GIT_SHA\" \"$3\"\n"), 0o700))

	// The selector runs for real, so the markers consume the mapped plan
	// output rather than a test-injected constant: a marker rewired to another
	// plan output receives that output's actual value here.
	_, selOut, selectorOutputs, _ := runFleetPlanSelector(t, selector, true)
	require.Zerof(t, selOut, "selector %q must be accepted", selector)
	fullRun = selectorOutputs["full_run"]
	require.Equalf(t, map[string]string{"all": "true", "2env": "false"}[selector], fullRun,
		"sanity: the %q selection must map to its expected scope", selector)

	var computeOutputs map[string]string
	// Context expressions the marker bindings may also name: the same offline
	// constants a dispatch event supplies, and empty secrets (no credentials
	// in an offline run).
	contextEnv := map[string]string{
		"github.event_name":                     "workflow_dispatch",
		"github.event.inputs.cascade_version":   "v9.8.7-rc.0",
		"github.event.workflow_run.head_branch": "",
		"github.event.workflow_run.head_sha":    "",
	}
	resolveExpr := func(expr string) string {
		inner := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(expr, "${{"), "}}"))
		switch {
		case inner == "github.run_id":
			return runID
		case inner == "github.run_attempt":
			return attempt
		case strings.HasPrefix(inner, "needs.plan.outputs."):
			key := strings.TrimPrefix(inner, "needs.plan.outputs.")
			value, ok := selectorOutputs[key]
			require.Truef(t, ok, "plan output %q maps from %q, which the selector does not produce", key, expr)
			return value
		case strings.HasPrefix(inner, "steps.compute.outputs."):
			key := strings.TrimPrefix(inner, "steps.compute.outputs.")
			value, ok := computeOutputs[key]
			require.Truef(t, ok, "compute output %q is not produced by the compute step", key)
			return value
		case strings.HasPrefix(inner, "secrets."):
			return ""
		default:
			value, ok := contextEnv[inner]
			if !ok {
				require.Failf(t, "marker env bindings may name only run identity, plan and compute outputs", "unexpected expression %q", expr)
			}
			return value
		}
	}

	run := func(step fleetSelStep) {
		script := filepath.Join(workDir, strings.ReplaceAll(step.Name, " ", "_")+".sh")
		require.NoError(t, os.WriteFile(script, []byte(step.Run), 0o700))
		cmd := exec.Command(bash, script)
		cmd.Dir = workDir
		cmd.Env = fleetStepEnv(t,
			"PATH="+fakeBin+":"+os.Getenv("PATH"),
			"FAKE_GIT_SHA="+fakeSHA,
			"GITHUB_REPOSITORY=stablekernel/cascade",
			"GITHUB_OUTPUT="+filepath.Join(workDir, "github_output"),
			"GITHUB_STEP_SUMMARY="+filepath.Join(workDir, "github_summary"),
			"EVENT_NAME=workflow_dispatch",
			"INPUT_VERSION=v9.8.7-rc.0",
			"WR_HEAD_BRANCH=",
			"WR_HEAD_SHA=",
			"GH_TOKEN=")
		// The step's env arrives through its own YAML binding, resolved the
		// way GitHub would: a rewired binding changes the value the step sees.
		for k, expr := range step.Env {
			cmd.Env = append(cmd.Env, k+"="+resolveExpr(expr))
		}
		out, runErr := cmd.CombinedOutput()
		require.NoErrorf(t, runErr, "step %q failed: %s", step.Name, out)
	}

	compute := fleetSelectionStep(t, "resolve", "Compute cascade version under test")
	marker := fleetSelectionStep(t, "resolve", "Write fleet validation completeness marker")
	evidence := fleetSelectionStep(t, "resolve", "Write fleet evidence marker")
	run(compute)
	outputs := parseFleetStepOutput(t, filepath.Join(workDir, "github_output"))
	computeOutputs = outputs
	run(marker)
	run(evidence)
	return workDir, fullRun
}

// readMarkerFile reads one of the marker files the resolve steps wrote.
func readMarkerFile(t *testing.T, workDir, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(workDir, name))
	require.NoError(t, err)
	return string(data)
}

// TestFleetResolve_SubsetScopeReachesBothMarkers exercises the mapped
// subset flag through BOTH markers the consumer reads: a plan-level
// full_run=false must land as `false` in full-run.txt AND as the trailing
// :false field of fleet-evidence.txt, so a selective run can never look
// full to auto-promote through either channel — and the two markers can
// never disagree about the scope of the run that wrote them.
func TestFleetResolve_SubsetScopeReachesBothMarkers(t *testing.T) {
	workDir, fullRun := runResolveMarkers(t, "2env", "98765", "1")
	// Both markers carry the same mapped scope: the completeness marker the
	// resolver gates on, and the evidence record's trailing field. A marker
	// rewired to another plan output writes a different value here than the
	// evidence marker does, and the consumer refuses inconsistent evidence.
	require.Equal(t, "false", fullRun, "a 2env selection is a subset: the mapped plan scope must be false")
	require.Equal(t, "false", readMarkerFile(t, workDir, "full-run.txt"),
		"full-run.txt must record the mapped plan scope, not another output's value")
	require.Equal(t, "98765:1:v9.8.7-rc.0:0123456789abcdef0123456789abcdef01234567:false",
		readMarkerFile(t, workDir, "fleet-evidence.txt"),
		"fleet-evidence.txt must carry the mapped scope in its trailing field")
}

// TestFleetResolve_EvidenceRejectsNoncanonicalIdentity keeps the producer's
// identity validation in step with the consumer's: the resolver rejects
// noncanonical run ids/attempts, so a synthetic `00` that this writer
// accepted would produce an artifact the consumer always refuses.
func TestFleetResolve_EvidenceRejectsNoncanonicalIdentity(t *testing.T) {
	evidence := fleetSelectionStep(t, "resolve", "Write fleet evidence marker")

	bash, err := exec.LookPath("bash")
	require.NoError(t, err)
	for name, tc := range map[string]struct{ variable, value, wantErr string }{
		"leading zero run id":      {"RUN_ID", "00", "invalid run id"},
		"zero run id":              {"RUN_ID", "0", "invalid run id"},
		"non-numeric run id":       {"RUN_ID", "00:00", "invalid run id"},
		"leading zero run attempt": {"RUN_ATTEMPT", "00", "invalid run attempt"},
		"zero run attempt":         {"RUN_ATTEMPT", "0", "invalid run attempt"},
		"empty run id":             {"RUN_ID", "", "invalid run id"},
		"invalid full-run flag":    {"FULL_RUN", "maybe", "invalid full-run flag"},
	} {
		t.Run(name, func(t *testing.T) {
			workDir := t.TempDir()
			script := filepath.Join(workDir, "evidence.sh")
			require.NoError(t, os.WriteFile(script, []byte(evidence.Run), 0o700))
			cmd := exec.Command(bash, script)
			cmd.Dir = workDir
			// Every field is set so the only way this step can fail is the
			// identity case under test: an unset variable would fail on set -u
			// and mask a producer that accepts what the consumer refuses.
			pairs := []string{
				"GITHUB_OUTPUT=" + filepath.Join(workDir, "out"),
				"GITHUB_STEP_SUMMARY=" + filepath.Join(workDir, "summary"),
				"RUN_ID=12345", "RUN_ATTEMPT=2", "FULL_RUN=true",
				"VERSION=v9.8.7-rc.0", "VERSION_SHA=0123456789abcdef0123456789abcdef01234567",
			}
			pairs = append(pairs, tc.variable+"="+tc.value)
			cmd.Env = fleetStepEnv(t, pairs...)
			out, runErr := cmd.CombinedOutput()
			require.Error(t, runErr, "the writer must refuse %s: %s", name, out)
			require.Contains(t, string(out), tc.wantErr,
				"the refusal must name the offending field")
		})
	}
}

// TestFleetResolve_EvidenceBindsTheCandidate runs the resolve job's real
// file-writing steps through the shared mapped harness for a full-roster
// selection and asserts the artifact contents: a full run binds a full scope
// in both markers, with the run identity and peeled candidate commit the
// consumer re-derives.
func TestFleetResolve_EvidenceBindsTheCandidate(t *testing.T) {
	workDir, fullRun := runResolveMarkers(t, "all", "12345", "2")
	require.Equal(t, "true", fullRun, "the full roster maps to a full scope")
	require.Equal(t, "v9.8.7-rc.0", readMarkerFile(t, workDir, "version-under-test.txt"))
	require.Equal(t, "true", readMarkerFile(t, workDir, "full-run.txt"))
	require.Equal(t, "12345:2:v9.8.7-rc.0:0123456789abcdef0123456789abcdef01234567:true",
		readMarkerFile(t, workDir, "fleet-evidence.txt"))
}

// TestFleetPlanSelector_RejectionBlocksRepin pins the ordering the refusals
// depend on: plan is a prerequisite of resolve and repin, so a rejected
// selector cannot repin or fan out.
func TestFleetPlanSelector_RejectionBlocksRepin(t *testing.T) {
	wf := loadFleetSelectionWorkflow(t)
	require.Contains(t, needsList(t, wf.Jobs["resolve"].Needs), "plan")
	require.Contains(t, needsList(t, wf.Jobs["repin"].Needs), "plan")
	require.Contains(t, needsList(t, wf.Jobs["repin"].Needs), "resolve")
}
