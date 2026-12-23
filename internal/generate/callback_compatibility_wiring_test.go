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

// The pinned-callee compatibility check lives in two places that can drift
// apart: the Go contract tests (cross_repo_callee_contract_test.go) and the
// workflow job and gate that run them (.github/workflows/e2e.yaml). The Go
// tests never exercise the YAML, so a rewired trigger, a dropped gate
// prerequisite or a gate that no longer consumes the pin receipt would ship
// silently. These assertions pin the workflow side the same way the contract
// tests pin the callee side. They assert cascade's own committed workflow, not
// generated output; e2e.yaml is not a generated file.
//
// The top-level `on:` key is left undecoded on purpose: YAML 1.1 reads the
// bare word `on` as a boolean. Trigger scope is asserted by string match
// against the raw file where the decoded job condition is not enough.

type compatStep struct {
	Name   string                 `yaml:"name"`
	ID     string                 `yaml:"id"`
	Run    string                 `yaml:"run"`
	If     string                 `yaml:"if"`
	Uses   string                 `yaml:"uses"`
	With   map[string]interface{} `yaml:"with"`
	Env    map[string]string      `yaml:"env"`
	Action string                 `yaml:"action"`
}

type compatJob struct {
	Name        string            `yaml:"name"`
	If          string            `yaml:"if"`
	Needs       yaml.Node         `yaml:"needs"`
	Permissions map[string]string `yaml:"permissions"`
	Outputs     map[string]string `yaml:"outputs"`
	Steps       []compatStep      `yaml:"steps"`
	Timeout     int               `yaml:"timeout-minutes"`
}

type compatWorkflow struct {
	Jobs map[string]compatJob `yaml:"jobs"`
}

// callbackWorkflowRoot walks up from the test's working directory to the repo's
// go.mod, so these assertions are independent of the directory `go test` runs
// from (same approach as fleet_rc_repin_wiring_test.go).
func callbackWorkflowRoot(t *testing.T) string {
	t.Helper()

	dir, err := os.Getwd()
	require.NoError(t, err)
	for {
		if _, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		require.NotEqual(t, parent, dir, "reached filesystem root without finding go.mod")
		dir = parent
	}
}

func loadCallbackCompatWorkflow(t *testing.T) (compatWorkflow, string) {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(callbackWorkflowRoot(t), ".github", "workflows", "e2e.yaml"))
	require.NoError(t, err, "reading cascade's own e2e workflow")

	var wf compatWorkflow
	require.NoError(t, yaml.Unmarshal(raw, &wf), "decoding e2e.yaml")
	return wf, string(raw)
}

func (wf compatWorkflow) job(t *testing.T, name string) compatJob {
	t.Helper()
	job, ok := wf.Jobs[name]
	require.True(t, ok, "e2e.yaml must define the %s job", name)
	return job
}

// step returns the named step of a job, failing when absent.
func (j compatJob) step(t *testing.T, id string) compatStep {
	t.Helper()
	for _, s := range j.Steps {
		if s.ID == id || s.Name == id {
			return s
		}
	}
	t.Fatalf("job has no step %q", id)
	return compatStep{}
}

// The compatibility job must run exactly on the events where a merge decision
// is being made — ready pull requests and merge groups — and never on push or
// workflow_dispatch: a manual dispatch may check out an arbitrary ref while
// the receipt pins the trigger SHA, and a trunk push would make a read-only
// job depend on the callee's external availability.
func TestCallbackCompatJob_RunsOnlyOnMergeDecisionEvents(t *testing.T) {
	wf, _ := loadCallbackCompatWorkflow(t)
	job := wf.job(t, "callback-compatibility")

	assert.Contains(t, job.If, "github.event_name == 'pull_request'",
		"compatibility job must be scoped to pull requests")
	assert.Contains(t, job.If, "github.event_name == 'merge_group'",
		"compatibility job must be scoped to merge groups")
	assert.Contains(t, job.If, "!github.event.pull_request.draft",
		"draft pull requests must not run the compatibility job")
	assert.False(t, strings.Contains(job.If, "push"),
		"compatibility job must not run on push: its receipt pins the trigger SHA and its pin check would couple trunk to external availability")
	assert.Equal(t, "Callback Compatibility", job.Name)
	assert.Equal(t, map[string]string{"contents": "read"}, job.Permissions,
		"the compatibility job must stay read-only")
	assert.Positive(t, job.Timeout)
}

// stepByUses returns the first step whose uses: target contains prefix.
func stepByUses(t *testing.T, job compatJob, prefix string) compatStep {
	t.Helper()
	for _, s := range job.Steps {
		if strings.Contains(s.Uses, prefix) {
			return s
		}
	}
	t.Fatalf("job has no step with uses %q", prefix)
	return compatStep{}
}

// The job must stay credential-free and pinned: the checkout persists no
// credentials, resolves the trigger SHA (no ref override that could diverge
// from the receipt), setup-go carries no module cache, and the pin step
// precedes the contract step so a stale callee is refused before any test
// result exists.
func TestCallbackCompatJob_IsReadOnlyAndPinned(t *testing.T) {
	wf, _ := loadCallbackCompatWorkflow(t)
	job := wf.job(t, "callback-compatibility")

	checkout := stepByUses(t, job, "actions/checkout@")
	// actions/checkout carries no ref override.
	assert.Equal(t, false, checkout.With["persist-credentials"],
		"the compatibility checkout must persist no credentials")
	assert.Nil(t, checkout.With["ref"],
		"the compatibility checkout must resolve the trigger SHA, so the receipt matches what ran")

	setup := stepByUses(t, job, "actions/setup-go@")
	assert.Equal(t, false, setup.With["cache"],
		"the compatibility run must not share a module cache")

	require.Len(t, job.Steps, 5, "pin, contract and summary steps only")
	pin := job.step(t, "pin")
	contract := job.step(t, "contract")
	assert.Contains(t, pin.Uses, "actions/github-script@",
		"the pin check resolves callee metadata through the pinned github-script")
	assert.Less(t, stepIndex(job, "pin"), stepIndex(job, "contract"),
		"the pin check must run before the contract tests so a stale callee refuses before any result exists")
	pinScript := pin.Run + scriptOf(pin)
	assert.Contains(t, pinScript, pinnedCalleeBlob,
		"the pin step must compare against the pinned blob constant")
	assert.Contains(t, pinScript, "observed !== pinned",
		"the pin step must actually compare the observed blob against the pin; disabling that comparison would qualify on a moved callee")
	assert.Contains(t, pinScript, "setFailed",
		"a stale or unreadable callee must fail the pin step, not pass silently")
	assert.Contains(t, pinScript, "callee_target",
		"the pin step must export the full pinned target so the gate can bind the receipt's observed caller to it")
	for _, literal := range []string{"stablekernel", "cascade-example-artifact-a", ".github/workflows/build-shared.yaml", "'main'"} {
		assert.Contains(t, pinScript, literal,
			"the pinned target must be composed from the pinned snapshot's own coordinates (%s)", literal)
	}
	assert.Equal(t, pinnedCalleeTarget, wiredSharedlibCallee,
		"the workflow pin and the contract fixture must describe the same callee")

	assert.Contains(t, contract.Run, "CROSSREPO_RECEIPT",
		"the contract step must export the receipt path so the tests record what they observed")
	assert.Contains(t, contract.Run, "-run '^TestCrossRepoCall_'")
	assert.Contains(t, contract.Run, "-count=1 -json",
		"the contract tests must run uncached in JSON mode so the gate can verify every level")
	// The gate must require all four mismatch-control subtests by name, so the
	// extraction must keep subtest rows: Go reports a parent as pass when its
	// subtests skip, so a top-level-only extraction hides a skipped control
	// behind its parent's pass.
	for _, sub := range []string{
		"TestCrossRepoCall_MismatchControls/undeclared_input_the_call_passes",
		"TestCrossRepoCall_MismatchControls/required_input_the_call_does_not_pass",
		"TestCrossRepoCall_MismatchControls/expected_caller_job_missing",
		"TestCrossRepoCall_MismatchControls/unexpected_target",
	} {
		assert.Contains(t, contract.Run, sub,
			"the gate must require mismatch-control subtest %s to pass", sub)
	}
	assert.NotContains(t, contract.Run, `contains("/") | not`,
		"the results extraction must include subtest rows; filtering them out hides a skipped control behind its parent's pass")
	assert.Contains(t, contract.Run, "fail|skip)",
		"the gate must reject a skipped or failed row at every level, not only require the named passes")
}

// scriptOf extracts the script: block of a github-script step; its `script:`
// value is a with-entry, not a run body.
func scriptOf(step compatStep) string {
	if step.With == nil {
		return ""
	}
	script, _ := step.With["script"].(string)
	return script
}

func stepIndex(job compatJob, id string) int {
	for i, s := range job.Steps {
		if s.ID == id {
			return i
		}
	}
	return -1
}

// The pinned blob is the shared constant between this workflow, the contract
// test's citation and the gate.
const pinnedCalleeBlob = "b832ff254d631b3c095f4be31436f0a1494eb93b"

// needsList decodes a job's needs: into names. A scalar need decodes to a
// scalar node; the gate uses a flow sequence, whose Value is empty and whose
// children carry the names, so both shapes must be handled.
func needsList(t *testing.T, node yaml.Node) []string {
	t.Helper()
	var names []string
	decode := func(n *yaml.Node) {
		var s string
		if n.Decode(&s) == nil && s != "" {
			names = append(names, s)
			return
		}
		var list []string
		require.NoError(t, n.Decode(&list), "decoding needs entry %q", n.Value)
		names = append(names, list...)
	}
	switch node.Kind {
	case yaml.SequenceNode:
		for i := range node.Content {
			decode(node.Content[i])
		}
	case yaml.ScalarNode:
		decode(&node)
	}
	require.NotEmpty(t, names, "needs must name at least one prerequisite job")
	return names
}

// The gate must consume the compatibility job's evidence on exactly the events
// the job runs: success, an observed blob equal to the pin, and a receipt for
// the revision under test. A gate that reads only step outcomes would pass a
// run whose receipt or blob belongs to another revision.
func TestIntegrationGate_ConsumesCompatibilityEvidence(t *testing.T) {
	wf, raw := loadCallbackCompatWorkflow(t)
	gate := wf.job(t, "gate")

	assert.Contains(t, needsList(t, gate.Needs), "callback-compatibility",
		"the gate must need the compatibility job directly so its result is a hard prerequisite")

	env := gate.step(t, "Check Integration Status").Env
	assert.Equal(t, "${{ needs.callback-compatibility.result }}", env["CALLBACK_RESULT"])
	assert.Equal(t, "${{ needs.callback-compatibility.outputs.tested_sha }}", env["CALLBACK_TESTED_SHA"])
	assert.Equal(t, "${{ needs.callback-compatibility.outputs.callee_blob }}", env["CALLEE_BLOB"],
		"the gate must consume the observed blob, not just the step outcome")
	assert.Equal(t, pinnedCalleeBlob, env["PINNED_CALLEE_BLOB"],
		"the gate must compare the observed blob against the same pin the job verified")
	// The expected revision is the run's own trigger SHA, sourced directly from
	// the event — never from the receipt itself, which would let a receipt for
	// any revision self-certify.
	assert.Equal(t, "${{ github.sha }}", env["EXPECTED_SHA"],
		"the gate must bind the expected revision to the actual trigger SHA, not to a receipt echo")
	// The gate is the required check: it must stay an always-run context with
	// only the legitimate draft exclusion. A disabling condition (if: false,
	// an event gate, a needs-gate) would silently drop the modeled slice.
	assert.Equal(t, "${{ always() && !github.event.pull_request.draft }}", gate.If,
		"the required gate must keep its unconditional always-run shape; a disabling condition silently drops the compatibility slice")

	script := gate.step(t, "Check Integration Status").Run
	// Scope: the callback requirement applies on the events the job runs.
	assert.Contains(t, script, `pull_request|merge_group)`,
		"the callback requirement must be scoped to the events the compatibility job runs on")
	// Blob: present and equal, empty refused.
	assert.Contains(t, script, `[ -z "$CALLEE_BLOB" ] || [ "$CALLEE_BLOB" != "$PINNED_CALLEE_BLOB" ]`,
		"an absent or mismatched observed blob must fail the gate")
	// Receipt: present and equal to the revision under test.
	assert.Contains(t, script, `[ "$CALLBACK_TESTED_SHA" != "$EXPECTED_SHA" ]`,
		"a stale or mismatched receipt must fail the gate")
	assert.Contains(t, script, `[ -z "$CALLBACK_TESTED_SHA" ]`,
		"an empty receipt must fail the gate")

	// The gate still passes a correctly skipped heavy suite, so a docs-only
	// change with a green compatibility check is a legitimate pass.
	assert.Contains(t, script, `"skipped"`,
		"the gate must keep the legitimate skip branch for the heavy suite")

	assert.Contains(t, script, `case "$EVENT_NAME" in`,
		"the callback requirement must key on the real event variable, not a renamed case subject")
	// The receipt must record an actual observation bound to the pinned
	// caller, not just name a revision.
	assert.Equal(t, "${{ needs.callback-compatibility.outputs.callee_target }}", env["PINNED_USES"])
	assert.Equal(t, "${{ needs.callback-compatibility.outputs.observed_uses }}", env["OBSERVED_USES"])
	assert.Equal(t, "${{ needs.callback-compatibility.outputs.observed_job }}", env["OBSERVED_JOB"])
	assert.Equal(t, "${{ needs.callback-compatibility.outputs.observed_inputs }}", env["OBSERVED_INPUTS"])
	assert.Equal(t, "${{ needs.callback-compatibility.outputs.observed_found }}", env["OBSERVED_FOUND"])
	assert.Equal(t, "${{ needs.callback-compatibility.outputs.generated_sha256 }}", env["GENERATED_SHA256"])
	assert.Contains(t, script, `[ "$OBSERVED_USES" != "$PINNED_USES" ]`,
		"a receipt for a caller other than the pinned target must fail the gate")
	assert.Contains(t, script, `[ "$OBSERVED_FOUND" != "true" ]`,
		"a receipt that observed no call must fail the gate")
	assert.Contains(t, script, `[ -z "$GENERATED_SHA256" ]`,
		"a receipt without the generated content digest proves nothing and must fail the gate")

	// The raw trigger block: no pushes of the compatibility job beyond the
	// job-level condition already asserted, and the workflow keeps its
	// pull_request (including ready_for_review, so a draft becoming ready
	// reruns the job) and merge_group triggers.
	assert.Contains(t, raw, "ready_for_review")
	assert.Contains(t, raw, "merge_group:")
	assert.Contains(t, raw, "pull_request:")
}

// pinnedCalleeTarget restates the full cross-repo reference the compatibility
// job pins as an independent literal. The contract fixture's
// wiredSharedlibCallee and this pin describe the same callee from two
// directions: the fixture drives the generated-caller comparison, this pin
// drives the workflow's snapshot check and the gate's receipt binding. They
// are deliberately NOT an alias —
// TestCallbackCompatPin_MatchesTheFixtureTarget cross-checks them, so a
// fixture edit can never silently retarget the workflow pin (or vice versa)
// without failing a test.
const pinnedCalleeTarget = "stablekernel/cascade-example-artifact-a/.github/workflows/build-shared.yaml@main"

// TestCallbackCompatPin_MatchesTheFixtureTarget cross-checks the two
// independent pins of the same callee: the contract fixture's
// wiredSharedlibCallee and the wiring pin's pinnedCalleeTarget. Because they
// are separate literals, either side can drift under an edit; this test turns
// silent drift into an explicit failure that forces both sites (and the
// maintainer reviewing them) to see the retarget.
func TestCallbackCompatPin_MatchesTheFixtureTarget(t *testing.T) {
	assert.Equal(t, wiredSharedlibCallee, pinnedCalleeTarget,
		"the workflow pin and the contract fixture must describe the same callee; update both together and never let one drift")
}

// crossrepoStubGo installs a stub `go` that stands in for the real test
// binary: it emits canned passing test2 JSON rows and, per mode, writes or
// withholds the caller receipt the contract step must learn to require. The
// returned directory is prepended to PATH.
func crossrepoStubGo(t *testing.T, mode, uses, digest string) string {
	t.Helper()

	dir := t.TempDir()
	script := `#!/bin/bash
# Stub go: canned passing test2 rows; the receipt write simulates the real
# test binary's writeCallerReceipt under the given mode.
cat <<'JSON'
{"Action":"pass","Test":"TestCrossRepoCall_MatchesPinnedCalleeContract"}
{"Action":"pass","Test":"TestCrossRepoCall_MismatchControls"}
{"Action":"pass","Test":"TestCrossRepoCall_MismatchControls/undeclared_input_the_call_passes"}
{"Action":"pass","Test":"TestCrossRepoCall_MismatchControls/required_input_the_call_does_not_pass"}
{"Action":"pass","Test":"TestCrossRepoCall_MismatchControls/expected_caller_job_missing"}
{"Action":"pass","Test":"TestCrossRepoCall_MismatchControls/unexpected_target"}
JSON
case "$CROSSREPO_STUB_MODE" in
  ok)
    printf '{"job":"build-sharedlib","found":true,"uses":"%s","inputs":["environment","sha"],"generated_sha256":"%s"}\n' \
      "$CROSSREPO_STUB_USES" "$CROSSREPO_STUB_DIGEST" > "$CROSSREPO_RECEIPT" ;;
  notfound)
    printf '{"job":"build-sharedlib","found":false,"uses":"","inputs":[],"generated_sha256":"%s"}\n' \
      "$CROSSREPO_STUB_DIGEST" > "$CROSSREPO_RECEIPT" ;;
  noreceipt) ;;
esac
exit 0
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go"), []byte(script), 0o755),
		"writing the stub go binary")
	return dir
}

// runStepScript executes one extracted workflow run block the way GitHub would
// (bash -e), with env overlaid onto the inherited environment and PATH
// prefixed by extraDirs so stubbed tools win.
func runStepScript(t *testing.T, script string, env map[string]string, dir string, extraDirs ...string) (string, error) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "step.sh")
	require.NoError(t, os.WriteFile(path, []byte(script), 0o755), "writing the extracted step script")

	pathEnv := ""
	for i, d := range extraDirs {
		if i > 0 {
			pathEnv += ":"
		}
		pathEnv += d
	}
	for _, existing := range os.Environ() {
		if strings.HasPrefix(existing, "PATH=") {
			if pathEnv != "" {
				pathEnv += ":"
			}
			pathEnv += strings.TrimPrefix(existing, "PATH=")
		}
	}
	envPairs := append(os.Environ(), "PATH="+pathEnv)
	for k, v := range env {
		// Replace rather than append so a stubbed variable cannot linger.
		filtered := envPairs[:0]
		for _, existing := range envPairs {
			if !strings.HasPrefix(existing, k+"=") {
				filtered = append(filtered, existing)
			}
		}
		envPairs = append(filtered, k+"="+v)
	}

	cmd := exec.Command("bash", "-e", path)
	cmd.Dir = dir
	cmd.Env = envPairs
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// The contract step must treat the receipt written by the test binary as the
// only evidence of an observation. A passing run that recorded no receipt (a
// short-circuited helper or stale binary) is absent evidence and must fail the
// step without emitting tested_sha; a rewired observation must be exported
// verbatim so the gate can refuse it against the pin.
func TestCallbackCompatContract_ReceiptIsTheOnlyObservation(t *testing.T) {
	wf, _ := loadCallbackCompatWorkflow(t)
	job := wf.job(t, "callback-compatibility")
	contract := job.step(t, "contract")
	root := callbackWorkflowRoot(t)

	digest := strings.Repeat("a", 64)
	rewired := "stablekernel/cascade-example-artifact-a/.github/workflows/build-shared.yaml@other"
	stub := crossrepoStubGo(t, "", "", "")

	// The contract step runs under bash -euo pipefail and reads RUNNER_TEMP
	// and GITHUB_OUTPUT, so the harness must supply them the way the
	// workflow runner does.
	stepEnv := func(mode, uses string) map[string]string {
		return map[string]string{
			"RUNNER_TEMP": t.TempDir(), "GITHUB_OUTPUT": filepath.Join(t.TempDir(), "github-output"),
			"CROSSREPO_STUB_MODE": mode, "CROSSREPO_STUB_USES": uses,
			"CROSSREPO_STUB_DIGEST": digest,
		}
	}

	t.Run("a passing run with no receipt must fail and emit no tested_sha", func(t *testing.T) {
		out, err := runStepScript(t, contract.Run, stepEnv("noreceipt", wiredSharedlibCallee), root, stub)
		assert.Error(t, err, "no receipt means no observation; the step must not qualify the run")
		assert.NotContains(t, out, "tested_sha=",
			"a step that observed nothing must not emit a tested revision")
	})

	t.Run("an incomplete observation must fail the step", func(t *testing.T) {
		out, err := runStepScript(t, contract.Run, stepEnv("notfound", ""), root, stub)
		assert.Error(t, err, "found=false is an absent call, not evidence")
		assert.NotContains(t, out, "tested_sha=")
	})

	t.Run("a complete receipt is exported verbatim for the gate and summary", func(t *testing.T) {
		env := stepEnv("ok", wiredSharedlibCallee)
		_, err := runStepScript(t, contract.Run, env, root, stub)
		require.NoError(t, err, "a complete observation of the pinned caller must pass the contract step")
		exported, err := os.ReadFile(env["GITHUB_OUTPUT"])
		require.NoError(t, err, "reading the step's exported outputs")
		assert.Contains(t, string(exported), "tested_sha=")
		assert.Contains(t, string(exported), "observed_uses="+wiredSharedlibCallee)
		assert.Contains(t, string(exported), "observed_job=build-sharedlib")
		assert.Contains(t, string(exported), "observed_inputs=environment,sha")
		assert.Contains(t, string(exported), "observed_found=true")
		assert.Contains(t, string(exported), "generated_sha256="+digest)
	})

	t.Run("a rewired observation is exported so the gate can refuse it", func(t *testing.T) {
		env := stepEnv("ok", rewired)
		_, err := runStepScript(t, contract.Run, env, root, stub)
		require.NoError(t, err, "the contract step records what it saw; the gate owns the pin binding")
		exported, err := os.ReadFile(env["GITHUB_OUTPUT"])
		require.NoError(t, err, "reading the step's exported outputs")
		assert.Contains(t, string(exported), "observed_uses="+rewired,
			"the rewired target must reach the gate verbatim, not be normalized away")
	})
}

// The gate must bind the receipt's observation to the pinned caller: found,
// the expected job, the pinned target, exactly the modeled contract inputs and
// the digest of the generated content. A receipt for a rewired caller, a wrong
// job or an unobserved run must fail the gate instead of passing.
func TestIntegrationGate_BindsTheReceiptToThePinnedCaller(t *testing.T) {
	wf, _ := loadCallbackCompatWorkflow(t)
	gate := wf.job(t, "gate")
	script := gate.step(t, "Check Integration Status").Run
	digest := strings.Repeat("a", 64)
	rewired := "stablekernel/cascade-example-artifact-a/.github/workflows/build-shared.yaml@other"

	base := func(uses, job, inputs, found, gen string) map[string]string {
		return map[string]string{
			"EVENT_NAME": "pull_request", "CHANGES_RESULT": "success",
			"PLAN_RESULT": "skipped", "E2E_RESULT": "skipped",
			"CALLBACK_RESULT": "success", "CALLBACK_TESTED_SHA": strings.Repeat("b", 40),
			"EXPECTED_SHA": strings.Repeat("b", 40),
			"CALLEE_BLOB":  pinnedCalleeBlob, "PINNED_CALLEE_BLOB": pinnedCalleeBlob,
			"PINNED_USES": pinnedCalleeTarget, "OBSERVED_FOUND": found,
			"OBSERVED_USES": uses, "OBSERVED_JOB": job,
			"OBSERVED_INPUTS": inputs, "GENERATED_SHA256": gen,
		}
	}

	assert.Contains(t, script, `case "$EVENT_NAME" in`,
		"the callback requirement must key on the real event variable, not a renamed case subject")

	cases := []struct {
		name string
		env  map[string]string
		want int
	}{
		{"a rewired caller target is refused", base(rewired, "build-sharedlib", "environment,sha", "true", digest), 1},
		{"a wrong caller job is refused", base(wiredSharedlibCallee, "build-other", "environment,sha", "true", digest), 1},
		{"a missing generated digest is refused", base(wiredSharedlibCallee, "build-sharedlib", "environment,sha", "true", ""), 1},
		{"an unobserved receipt is refused", base("", "", "", "false", ""), 1},
		{"a failed callback result is refused", func() map[string]string {
			e := base(wiredSharedlibCallee, "build-sharedlib", "environment,sha", "true", digest)
			e["CALLBACK_RESULT"] = "failure"
			return e
		}(), 1},
		{"complete evidence passes", base(wiredSharedlibCallee, "build-sharedlib", "environment,sha", "true", digest), 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := runStepScript(t, script, tc.env, t.TempDir())
			if tc.want == 0 {
				assert.NoError(t, err, "complete, correctly bound evidence must pass the gate")
			} else {
				assert.Error(t, err, "the gate must refuse unbound or absent evidence")
			}
		})
	}
}

// The summary's verdict must agree with the gate: a missing receipt, a moved
// blob or a rewired caller is a refused verdict, and a pass must show the
// digest of the generated content the tests actually inspected.
func TestCallbackCompatSummary_ReportsObservedEvidence(t *testing.T) {
	wf, _ := loadCallbackCompatWorkflow(t)
	job := wf.job(t, "callback-compatibility")
	summary := job.step(t, "Write compatibility summary").Run
	digest := strings.Repeat("a", 64)
	rewired := "stablekernel/cascade-example-artifact-a/.github/workflows/build-shared.yaml@other"

	base := func(uses, found, gen string) map[string]string {
		return map[string]string{
			"PIN_OUTCOME": "success", "TEST_OUTCOME": "success",
			"OBSERVED_BLOB": pinnedCalleeBlob, "RECEIPT_SHA": strings.Repeat("b", 40),
			"TRIGGER_SHA": strings.Repeat("b", 40), "EVENT_NAME": "pull_request",
			"PR_HEAD": "head", "PR_BASE": "base2", "GROUP_HEAD": "gh", "GROUP_BASE": "gb",
			"SOURCE_SNAPSHOT": strings.Repeat("c", 40), "PINNED_BLOB": pinnedCalleeBlob,
			"PINNED_USES": pinnedCalleeTarget, "OBSERVED_FOUND": found,
			"OBSERVED_USES": uses, "OBSERVED_JOB": "build-sharedlib",
			"OBSERVED_INPUTS": "environment,sha", "GENERATED_SHA256": gen,
			"RUN_URL": "local-fake", "RUNNER_TEMP": t.TempDir(),
		}
	}

	render := func(t *testing.T, env map[string]string) string {
		file := filepath.Join(t.TempDir(), "summary.md")
		env["GITHUB_STEP_SUMMARY"] = file
		_, err := runStepScript(t, summary, env, t.TempDir())
		require.NoError(t, err, "the summary step must not fail; it renders the verdict")
		raw, err := os.ReadFile(file)
		require.NoError(t, err, "reading the rendered summary")
		return string(raw)
	}

	t.Run("a missing receipt is a refused verdict, not a pass", func(t *testing.T) {
		rendered := render(t, base("", "false", ""))
		assert.Contains(t, rendered, "| Verdict | refused |",
			"an unobserved run must not read as a pass in the summary")
	})

	t.Run("a rewired caller is a refused verdict naming the pinned target", func(t *testing.T) {
		env := base(rewired, "true", digest)
		// The summary renders the observed call from the receipt file the
		// contract step left in RUNNER_TEMP; supply one carrying the rewired
		// target so the rendering can be checked.
		require.NoError(t, os.WriteFile(filepath.Join(env["RUNNER_TEMP"], "crossrepo-receipt.json"),
			[]byte(`{"job":"build-sharedlib","found":true,"uses":"`+rewired+`","inputs":["environment","sha"],"generated_sha256":"`+digest+`"}`), 0o644),
			"writing the rewired receipt fixture")
		rendered := render(t, env)
		assert.Contains(t, rendered, "| Verdict | refused |",
			"a receipt for another target must not read as a pass")
		assert.Contains(t, rendered, rewired,
			"the summary must show what was actually observed")
	})

	t.Run("a pass shows the digest of the generated content", func(t *testing.T) {
		rendered := render(t, base(wiredSharedlibCallee, "true", digest))
		assert.Contains(t, rendered, "| Verdict | pass |")
		assert.Contains(t, rendered, "| Generated content digest | "+digest,
			"the summary must carry the validated digest of the generated YAML the tests inspected")
	})
}
