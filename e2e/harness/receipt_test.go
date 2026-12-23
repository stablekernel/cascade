package harness

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The receipt tests use synthetic act --json event streams shaped like the
// events the hosted shard-0 run actually emitted (see the harness
// documentation for the draft-status scenario). No Docker, no act: the
// fixtures are fresh local fakes so every classification here is
// deterministic and the negatives (absent, conflicting, hostile labels) can
// never depend on a live runner's mood.

// failedRunWithPrereleaseMarker is the shard-0 shape: setup succeeded (its
// start event is the exact hosted event the shard-0 stream emitted — Step
// populated, stepid set), the build callback echoed its exit marker and
// failed, the deploy was skipped, and finalize ran the mock's inner "Mock
// release management" stage (marker prerelease) under the generated outer
// Manage Release step before its Check for Failures step exited non-zero.
const failedRunWithPrereleaseMarker = `{"dryrun":false,"job":"Orchestrate CI/CD [scenario-ft_status_claims_only_proven_deployments]/Setup","jobID":"setup","level":"info","matrix":{},"msg":"⭐ Run Set up job","step":"Set up job","stepid":["--setup-job"],"time":"2026-12-23T02:54:22Z"}
{"jobID":"setup","step":"Setup","msg":"⭐ Run Setup","level":"info"}
{"jobID":"setup","step":"Setup","stepResult":"success","msg":"✅ Success","level":"info"}
{"jobID":"setup","jobResult":"success","msg":"🏁 Job succeeded","level":"info"}
{"jobID":"build","step":"Set up job","stepid":["--setup-job"],"msg":"⭐ Run Set up job","level":"info"}
{"jobID":"build","step":"build","msg":"⭐ Run build","level":"info"}
{"jobID":"build","step":"Emit callback exit marker","msg":"callback-exit build","level":"info"}
{"jobID":"build","step":"Emit callback exit marker","stepResult":"failure","msg":"❌ Failure","level":"info"}
{"jobID":"build","jobResult":"failure","msg":"🏁 Job failed","level":"info"}
{"jobID":"deploy","jobResult":"skipped","msg":"🏁 Job succeeded","level":"info"}
{"jobID":"finalize","step":"Set up job","stepid":["--setup-job"],"msg":"⭐ Run Set up job","level":"info"}
{"jobID":"finalize","step":"Manage Release","msg":"⭐ Run Manage Release","level":"info"}
{"jobID":"finalize","step":"Mock release management","msg":"⭐ Run Mock release management","level":"info"}
{"jobID":"finalize","step":"Mock release management","msg":"mock-manage-release environment=prerelease","level":"info"}
{"jobID":"finalize","step":"Mock release management","stepResult":"success","msg":"✅ Success","level":"info"}
{"jobID":"finalize","step":"Manage Release","stepResult":"success","msg":"✅ Success","level":"info"}
{"jobID":"finalize","step":"Check for Failures","msg":"⭐ Run Check for Failures","level":"info"}
{"jobID":"finalize","step":"Check for Failures","stepResult":"failure","msg":"❌ Failure","level":"info"}
{"jobID":"finalize","jobResult":"failure","msg":"🏁 Job failed","level":"info"}
`

func receiptField(t *testing.T, receipt, key string) string {
	t.Helper()
	start := -1
	for _, k := range receiptKeys {
		if k == key {
			start = strings.Index(receipt, " "+key+"=") + 1
			if !strings.HasPrefix(receipt, key+"=") && start == 0 {
				start = -1
			}
			if strings.HasPrefix(receipt, key+"=") {
				start = 0
			}
			break
		}
	}
	if start < 0 {
		t.Fatalf("receipt %q has no %s= field", receipt, key)
		return ""
	}
	start += len(key) + 1
	end := len(receipt)
	for _, k := range receiptKeys {
		if k == key {
			continue
		}
		if j := strings.Index(receipt[start:], " "+k+"="); j != -1 && start+j < end {
			end = start + j
		}
	}
	return receipt[start:end]
}

// receiptKeys lists the receipt's fixed fields, so values that legitimately
// contain spaces (finalize stage names) parse without ambiguity.
var receiptKeys = []string{"run", "jobs", "finalize-steps", "mock-stdout", "callback-exit"}

func TestClassifyActEvent_Kinds(t *testing.T) {
	tests := []struct {
		name  string
		event ActEvent
		want  string
	}{
		{"job start", ActEvent{JobID: "setup", Msg: "⭐ Run Set up job"}, ActEventJobStart},
		{"job result", ActEvent{JobID: "setup", Msg: "🏁 Job failed", JobResult: "failure"}, ActEventJobResult},
		{"step start", ActEvent{JobID: "build", Step: "build", Msg: "⭐ Run build"}, ActEventStepStart},
		{"step result", ActEvent{JobID: "build", Step: "build", Msg: "❌ Failure", StepResult: "failure"}, ActEventStepResult},
		{"step output", ActEvent{JobID: "build", Step: "build", Msg: "callback-exit build"}, ActEventStepOutput},
		{"indented sub-message", ActEvent{JobID: "build", Step: "build", Msg: "  nested detail"}, ActEventOther},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ClassifyActEvent(tt.event))
		})
	}
}

func TestBuildOrchestrateReceipt_FailedRunWithPrereleaseMarker(t *testing.T) {
	result, err := ParseActOutput(failedRunWithPrereleaseMarker)
	require.NoError(t, err)

	receipt := BuildOrchestrateReceipt(result)

	assert.Equal(t, "exit-failure", receiptField(t, receipt, "run"))
	assert.NotContains(t, receipt, "version=",
		"setup outputs are whatever the workflow wrote, not independently known evidence; the receipt carries no version field")
	assert.Equal(t, "prerelease", receiptField(t, receipt, "mock-stdout"))
	assert.Equal(t, "build", receiptField(t, receipt, "callback-exit"))

	jobs := receiptField(t, receipt, "jobs")
	assert.Contains(t, jobs, "build(start:seen,result:failure)")
	assert.Contains(t, jobs, "deploy(start:absent,result:skipped)")
	assert.Contains(t, jobs, "finalize(start:seen,result:failure)")
	assert.Contains(t, jobs, "setup(start:seen,result:success)",
		"the hosted setup event carries Step \"Set up job\" and classifies as a step start; the receipt must still report the job's start")

	steps := receiptField(t, receipt, "finalize-steps")
	assert.Contains(t, steps, "Manage Release(start:seen,result:success)",
		"the generated outer uses: step still reports its own start and result")
	assert.Contains(t, steps, "Mock release management(start:seen,result:success)",
		"the mock composite's exact inner stage is a known finalize stage")
	assert.NotContains(t, receipt, "\n", "the receipt is one line; raw log text never enters it")
}

func TestBuildOrchestrateReceipt_SuccessfulRun(t *testing.T) {
	stream := `{"jobID":"setup","step":"Set up job","stepid":["--setup-job"],"msg":"⭐ Run Set up job","level":"info"}
{"jobID":"setup","jobResult":"success","msg":"🏁 Job succeeded","level":"info"}
{"jobID":"build","step":"Set up job","stepid":["--setup-job"],"msg":"⭐ Run Set up job","level":"info"}
{"jobID":"build","jobResult":"success","msg":"🏁 Job succeeded","level":"info"}
{"jobID":"deploy","step":"Set up job","stepid":["--setup-job"],"msg":"⭐ Run Set up job","level":"info"}
{"jobID":"deploy","jobResult":"success","msg":"🏁 Job succeeded","level":"info"}
{"jobID":"finalize","step":"Set up job","stepid":["--setup-job"],"msg":"⭐ Run Set up job","level":"info"}
{"jobID":"finalize","step":"Manage Release","msg":"⭐ Run Manage Release","level":"info"}
{"jobID":"finalize","step":"Mock release management","msg":"mock-manage-release environment=dev","level":"info"}
{"jobID":"finalize","step":"Mock release management","stepResult":"success","msg":"✅ Success","level":"info"}
{"jobID":"finalize","step":"Manage Release","stepResult":"success","msg":"✅ Success","level":"info"}
{"jobID":"finalize","jobResult":"success","msg":"🏁 Job succeeded","level":"info"}
`
	result, err := ParseActOutput(stream)
	require.NoError(t, err)

	receipt := BuildOrchestrateReceipt(result)

	assert.Equal(t, "exit-success", receiptField(t, receipt, "run"))
	assert.Equal(t, "dev", receiptField(t, receipt, "mock-stdout"))
	assert.Equal(t, "absent", receiptField(t, receipt, "callback-exit"))
	assert.Contains(t, receiptField(t, receipt, "finalize-steps"), "Manage Release(start:seen,result:success)")
}

// TestBuildOrchestrateReceipt_BareJobStartCounts covers the correlation of a
// bare job-start event (Step empty, act's local shape): start evidence must
// still be recorded when the stream does not use the hosted setup shape.
func TestBuildOrchestrateReceipt_BareJobStartCounts(t *testing.T) {
	stream := `{"jobID":"finalize","msg":"⭐ Run something","level":"info"}
`
	result, err := ParseActOutput(stream)
	require.NoError(t, err)

	assert.Contains(t, receiptField(t, BuildOrchestrateReceipt(result), "jobs"),
		"finalize(start:seen,result:none)")
}

// TestBuildOrchestrateReceipt_JobResultConflict proves one job receiving two
// different results reports an explicit conflict instead of silently keeping
// the last result seen.
func TestBuildOrchestrateReceipt_JobResultConflict(t *testing.T) {
	stream := `{"jobID":"build","jobResult":"failure","msg":"🏁 Job failed","level":"info"}
{"jobID":"build","jobResult":"success","msg":"🏁 Job succeeded","level":"info"}
`
	result, err := ParseActOutput(stream)
	require.NoError(t, err)

	assert.Contains(t, receiptField(t, BuildOrchestrateReceipt(result), "jobs"),
		"build(start:absent,result:conflict)")
}

// TestBuildOrchestrateReceipt_MarkerInActualCapturedForm confirms the harness
// captures markers in their actual form on fixtures: the marker text reaches
// result.Logs verbatim (the same string expect_log asserts against), and the
// receipt classifies it from that same captured stream.
func TestBuildOrchestrateReceipt_MarkerInActualCapturedForm(t *testing.T) {
	result, err := ParseActOutput(failedRunWithPrereleaseMarker)
	require.NoError(t, err)

	require.NotNil(t, result)
	assert.Contains(t, result.Logs, "mock-manage-release environment=prerelease",
		"the captured logs must carry the marker verbatim or no assertion against it can ever pass")
	assert.Equal(t, "prerelease", receiptField(t, BuildOrchestrateReceipt(result), "mock-stdout"))
}

func TestBuildOrchestrateReceipt_MissingMarker(t *testing.T) {
	stream := `{"jobID":"setup","msg":"⭐ Run Set up job","level":"info"}
{"jobID":"setup","jobResult":"success","msg":"🏁 Job succeeded","level":"info"}
{"jobID":"finalize","msg":"⭐ Run Set up job","level":"info"}
{"jobID":"finalize","jobResult":"failure","msg":"🏁 Job failed","level":"info"}
`
	result, err := ParseActOutput(stream)
	require.NoError(t, err)

	receipt := BuildOrchestrateReceipt(result)
	assert.Equal(t, "absent", receiptField(t, receipt, "mock-stdout"))
	assert.Equal(t, "absent", receiptField(t, receipt, "finalize-steps"),
		"no finalize step events means the receipt reports absence, not a guessed stage list")
}

func TestBuildOrchestrateReceipt_MarkerAttribution(t *testing.T) {
	// Discriminating fixtures for the stdout-only contract: a marker counts
	// only as an output event on the job (and, for the mock, the step) that
	// must have emitted it. A step-start script preview, a similar name, or a
	// wrong job each fail to satisfy the classification.
	outputEvent := func(jobID, step, msg string) string {
		return fmt.Sprintf("{\"jobID\":%q,\"step\":%q,\"msg\":%q,\"level\":\"info\"}\n", jobID, step, msg)
	}
	previewEvent := func(jobID, step, script string) string {
		// act prints a run step's script in its "⭐ Run" start event: the
		// raw command preview shape.
		return fmt.Sprintf("{\"jobID\":%q,\"step\":%q,\"msg\":\"⭐ Run %s\",\"level\":\"info\"}\n", jobID, step, script)
	}

	tests := []struct {
		name         string
		events       string
		wantMock     string
		wantCallback string
	}{
		{
			name:         "exact emitted runtime markers classify",
			events:       outputEvent("build", "Emit callback exit marker", "callback-exit build") + outputEvent("finalize", "Mock release management", "mock-manage-release environment=dev"),
			wantMock:     "dev",
			wantCallback: "build",
		},
		{
			name:         "the outer composite label attributes too",
			events:       outputEvent("finalize", "Manage Release", "mock-manage-release environment=dev"),
			wantMock:     "dev",
			wantCallback: "absent",
		},
		{
			name:         "distinct classes across the two labels conflict",
			events:       outputEvent("finalize", "Manage Release", "mock-manage-release environment=dev") + outputEvent("finalize", "Mock release management", "mock-manage-release environment=prerelease"),
			wantMock:     "conflict",
			wantCallback: "absent",
		},
		{
			name:         "explicit raw_output=false is not raw stdout",
			events:       "{\"jobID\":\"finalize\",\"step\":\"Mock release management\",\"raw_output\":false,\"msg\":\"mock-manage-release environment=dev\",\"level\":\"info\"}\n",
			wantMock:     "absent",
			wantCallback: "absent",
		},
		{
			name:         "trailing words make the marker a near miss",
			events:       outputEvent("finalize", "Mock release management", "mock-manage-release environment=dev extra words"),
			wantMock:     "other",
			wantCallback: "absent",
		},
		{
			name:         "a quoted suffix makes the marker a near miss",
			events:       outputEvent("finalize", "Mock release management", "mock-manage-release environment=dev\"X"),
			wantMock:     "other",
			wantCallback: "absent",
		},
		{
			name:         "preview-only marker is never execution",
			events:       previewEvent("build", "build", "echo \"callback-exit build\"") + previewEvent("finalize", "Manage Release", "mock-manage-release environment=dev"),
			wantMock:     "absent",
			wantCallback: "absent",
		},
		{
			name:         "similar callback name collapses to other",
			events:       outputEvent("build", "Emit callback exit marker", "callback-exit builds"),
			wantMock:     "absent",
			wantCallback: "other",
		},
		{
			name:         "callback marker from a wrong job is unattributed",
			events:       outputEvent("deploy", "Emit callback exit marker", "callback-exit build"),
			wantMock:     "absent",
			wantCallback: "unattributed",
		},
		{
			name:         "callback marker from an unnamed step is unattributed",
			events:       outputEvent("build", "build", "callback-exit build"),
			wantMock:     "absent",
			wantCallback: "unattributed",
		},
		{
			name:         "mock marker from a wrong step is unattributed",
			events:       outputEvent("finalize", "Generate Summary", "mock-manage-release environment=dev"),
			wantMock:     "unattributed",
			wantCallback: "absent",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := ParseActOutput(tt.events)
			require.NoError(t, err)

			receipt := BuildOrchestrateReceipt(result)
			assert.Equal(t, tt.wantMock, receiptField(t, receipt, "mock-stdout"))
			assert.Equal(t, tt.wantCallback, receiptField(t, receipt, "callback-exit"))
		})
	}
}

// TestBuildOrchestrateReceipt_MarkerTerminalRecordTerminator proves the
// hosted marker shape classifies: act's raw stdout line writer hands the
// logger each line with its terminal LF still attached and the --json
// formatter keeps that LF inside the msg field, so a decoded marker msg ends
// with the record terminator. That shape is the shard-1 hosted failure: the
// marker was attributed, yet the terminator-riding token classified other.
// The token is the line's payload: exactly one record terminator is
// normalized, never a second LF, a CR, or any other suffix, which all stay
// near misses (class other).
func TestBuildOrchestrateReceipt_MarkerTerminalRecordTerminator(t *testing.T) {
	outputEvent := func(jobID, step, msg string) string {
		return fmt.Sprintf("{\"jobID\":%q,\"step\":%q,\"msg\":%q,\"level\":\"info\"}\n", jobID, step, msg)
	}

	tests := []struct {
		name         string
		events       string
		wantMock     string
		wantCallback string
	}{
		{
			name:         "one terminal LF is the record terminator, mock dev",
			events:       outputEvent("finalize", "Mock release management", "mock-manage-release environment=dev\n"),
			wantMock:     "dev",
			wantCallback: "absent",
		},
		{
			name:         "one terminal LF is the record terminator, callback build",
			events:       outputEvent("build", "Emit callback exit marker", "callback-exit build\n"),
			wantMock:     "absent",
			wantCallback: "build",
		},
		{
			name:         "two LFs leave payload, other",
			events:       outputEvent("finalize", "Mock release management", "mock-manage-release environment=dev\n\n"),
			wantMock:     "other",
			wantCallback: "absent",
		},
		{
			name:         "a CR is payload, other",
			events:       outputEvent("finalize", "Mock release management", "mock-manage-release environment=dev\r\n"),
			wantMock:     "other",
			wantCallback: "absent",
		},
		{
			name:         "trailing words with LF, other",
			events:       outputEvent("finalize", "Mock release management", "mock-manage-release environment=dev extra\n"),
			wantMock:     "other",
			wantCallback: "absent",
		},
		{
			name:         "quoted suffix with LF, other",
			events:       outputEvent("finalize", "Mock release management", "mock-manage-release environment=dev\"X\n"),
			wantMock:     "other",
			wantCallback: "absent",
		},
		{
			name:         "near miss with LF, other",
			events:       outputEvent("finalize", "Mock release management", "mock-manage-release environment=devops\n"),
			wantMock:     "other",
			wantCallback: "absent",
		},
		{
			name:         "callback near miss with LF, other",
			events:       outputEvent("build", "Emit callback exit marker", "callback-exit builds\n"),
			wantMock:     "absent",
			wantCallback: "other",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := ParseActOutput(tt.events)
			require.NoError(t, err)

			receipt := BuildOrchestrateReceipt(result)
			assert.Equal(t, tt.wantMock, receiptField(t, receipt, "mock-stdout"))
			assert.Equal(t, tt.wantCallback, receiptField(t, receipt, "callback-exit"))
		})
	}
}

func TestBuildOrchestrateReceipt_ConflictingMockStdout(t *testing.T) {
	stream := `{"jobID":"finalize","step":"Mock release management","msg":"mock-manage-release environment=dev","level":"info"}
{"jobID":"finalize","step":"Mock release management","msg":"mock-manage-release environment=prerelease","level":"info"}
`
	result, err := ParseActOutput(stream)
	require.NoError(t, err)

	assert.Equal(t, "conflict", receiptField(t, BuildOrchestrateReceipt(result), "mock-stdout"))
}

func TestBuildOrchestrateReceipt_OtherEnvironmentNeverEchoed(t *testing.T) {
	stream := `{"jobID":"finalize","step":"Mock release management","msg":"mock-manage-release environment=staging","level":"info"}
`
	result, err := ParseActOutput(stream)
	require.NoError(t, err)

	receipt := BuildOrchestrateReceipt(result)
	assert.Equal(t, "other", receiptField(t, receipt, "mock-stdout"))
	assert.NotContains(t, receipt, "staging",
		"only the fixed classes dev/prerelease/other/absent/conflict may appear; the raw value never does")
}

func TestBuildOrchestrateReceipt_SanitizesHostileLabels(t *testing.T) {
	// A canary and control characters in job and step identifiers must not
	// reach the receipt: unknown labels collapse to position/placeholder
	// tokens and the canary text never appears — including a merely
	// well-formed id, which the previous pattern gate would have echoed
	// verbatim. The hostile jobs and step sit in the finalize job so both
	// renderers are exercised.
	stream := "{\"jobID\":\"build-CANARY-7f3a\\u0009secret\",\"msg\":\"⭐ Run Set up job\",\"level\":\"info\"}\n" +
		"{\"jobID\":\"build-CANARY-7f3a\\u0009secret\",\"jobResult\":\"failure\",\"msg\":\"🏁 Job failed\",\"level\":\"info\"}\n" +
		"{\"jobID\":\"deploy-CANARY-4e02\",\"jobResult\":\"skipped\",\"msg\":\"🏁 Job succeeded\",\"level\":\"info\"}\n" +
		"{\"jobID\":\"finalize\",\"msg\":\"⭐ Run Set up job\",\"level\":\"info\"}\n" +
		"{\"jobID\":\"finalize\",\"step\":\"Manage Release-CANARY-9d21\",\"msg\":\"⭐ Run x\",\"level\":\"info\"}\n" +
		"{\"jobID\":\"finalize\",\"jobResult\":\"failure\",\"msg\":\"🏁 Job failed\",\"level\":\"info\"}\n"
	result, err := ParseActOutput(stream)
	require.NoError(t, err)

	receipt := BuildOrchestrateReceipt(result)
	assert.NotContains(t, receipt, "CANARY")
	assert.NotContains(t, receipt, "\t")
	assert.Contains(t, receipt, "job-0(", "an unknown job id renders as a fixed ordinal placeholder")
	assert.Contains(t, receipt, "job-1(", "a well-formed but unknown job id renders as a fixed ordinal placeholder too")
	assert.Contains(t, receipt, "<unnamed>", "an unknown step name renders as a placeholder")
}

func TestBuildOrchestrateReceipt_RunClasses(t *testing.T) {
	tests := []struct {
		name   string
		result *ExtendedWorkflowResult
		want   string
	}{
		{"nil result", nil, "no-result"},
		{"crash beats conclusion", &ExtendedWorkflowResult{Conclusion: "failure", Crashed: true, CrashReason: "panic: CANARY"}, "crash"},
		{"exec error", &ExtendedWorkflowResult{Conclusion: "failure", ExecError: true}, "exec-error"},
		{"unknown conclusion", &ExtendedWorkflowResult{Conclusion: "weird"}, "exit-unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			receipt := BuildOrchestrateReceipt(tt.result)
			assert.Equal(t, tt.want, receiptField(t, receipt, "run"))
		})
	}
	assert.NotContains(t, BuildOrchestrateReceipt(&ExtendedWorkflowResult{Conclusion: "failure", Crashed: true, CrashReason: "panic: CANARY"}), "CANARY",
		"crash reasons are never echoed; the class alone is the evidence")
}

func TestBuildOrchestrateReceipt_CallbackExitConflict(t *testing.T) {
	stream := `{"jobID":"build","step":"Emit callback exit marker","msg":"callback-exit build","level":"info"}
{"jobID":"build","step":"Emit callback exit marker","msg":"callback-exit deploy","level":"info"}
`
	result, err := ParseActOutput(stream)
	require.NoError(t, err)

	assert.Equal(t, "conflict", receiptField(t, BuildOrchestrateReceipt(result), "callback-exit"))
}

// TestAssertExpectMarkers proves the exact-marker assertion contract: a
// class passes only when the marker's stdout ran at its exact emitting
// job/step with exactly that class. A command preview, a wrong job or step,
// a conflict, a near-miss environment (devops, prereleaseX) or a missing
// marker all fail, and the failure text carries only fixed class tokens.
func TestAssertExpectMarkers(t *testing.T) {
	attributed := `{"jobID":"build","step":"Emit callback exit marker","msg":"callback-exit build","level":"info"}
{"jobID":"finalize","step":"Mock release management","msg":"mock-manage-release environment=prerelease","level":"info"}
`
	previewOnly := `{"jobID":"finalize","step":"Mock release management","msg":"⭐ Run echo \"mock-manage-release environment=prerelease\"","level":"info"}
`
	wrongStep := `{"jobID":"finalize","step":"Generate Summary","msg":"mock-manage-release environment=prerelease","level":"info"}
`
	wrongJob := `{"jobID":"deploy","step":"Emit callback exit marker","msg":"callback-exit build","level":"info"}
`
	rawOutputFalse := `{"jobID":"finalize","step":"Mock release management","raw_output":false,"msg":"mock-manage-release environment=prerelease","level":"info"}
`
	trailingWords := `{"jobID":"finalize","step":"Mock release management","msg":"mock-manage-release environment=prerelease extra","level":"info"}
`
	quotedSuffix := `{"jobID":"finalize","step":"Mock release management","msg":"mock-manage-release environment=prerelease\"X","level":"info"}
`
	jobConflict := `{"jobID":"setup","jobResult":"failure","msg":"🏁 Job failed","level":"info"}
{"jobID":"setup","jobResult":"success","msg":"🏁 Job succeeded","level":"info"}
`
	conflict := `{"jobID":"finalize","step":"Mock release management","msg":"mock-manage-release environment=prerelease","level":"info"}
{"jobID":"finalize","step":"Mock release management","msg":"mock-manage-release environment=dev","level":"info"}
`
	nearMiss := `{"jobID":"finalize","step":"Mock release management","msg":"mock-manage-release environment=devops","level":"info"}
`
	// Hosted shard-1 shape: act's line writer keeps each marker line's
	// terminal LF inside the msg field. The exact attributed classes must
	// still pass, and a near miss or double terminator must still fail.
	terminalLF := `{"jobID":"finalize","step":"Mock release management","msg":"mock-manage-release environment=dev\n","level":"info"}
`
	terminalLFCallback := `{"jobID":"build","step":"Emit callback exit marker","msg":"callback-exit build\n","level":"info"}
`
	terminalLFDouble := `{"jobID":"finalize","step":"Mock release management","msg":"mock-manage-release environment=dev\n\n","level":"info"}
`
	terminalLFCR := `{"jobID":"finalize","step":"Mock release management","msg":"mock-manage-release environment=dev\r\n","level":"info"}
`

	tests := []struct {
		name    string
		logs    string
		want    map[string]string
		wantErr bool
	}{
		{"attributed markers match", attributed, map[string]string{"mock": "prerelease", "callback": "build"}, false},
		{"missing marker fails", "", map[string]string{"mock": "prerelease"}, true},
		{"preview-only marker fails", previewOnly, map[string]string{"mock": "prerelease"}, true},
		{"wrong step is unattributed and fails", wrongStep, map[string]string{"mock": "prerelease"}, true},
		{"wrong job is unattributed and fails", wrongJob, map[string]string{"callback": "build"}, true},
		{"conflicting classes fail", conflict, map[string]string{"mock": "prerelease"}, true},
		{"near-miss environment is other and fails", nearMiss, map[string]string{"mock": "dev"}, true},
		{"explicit raw_output=false fails", rawOutputFalse, map[string]string{"mock": "prerelease"}, true},
		{"trailing words fail", trailingWords, map[string]string{"mock": "prerelease"}, true},
		{"quoted suffix fails", quotedSuffix, map[string]string{"mock": "prerelease"}, true},
		{"contradictory job conclusions fail", jobConflict, map[string]string{"mock": "prerelease"}, true},
		{"unknown marker key fails", attributed, map[string]string{"environmen": "dev"}, true},
		{"unknown expectation class fails", attributed, map[string]string{"mock": "prereleaseX"}, true},
		{"terminal-LF dev passes", terminalLF, map[string]string{"mock": "dev"}, false},
		{"terminal-LF callback passes", terminalLFCallback, map[string]string{"callback": "build"}, false},
		{"terminal-LF double terminator fails", terminalLFDouble, map[string]string{"mock": "dev"}, true},
		{"terminal-LF CR suffix fails", terminalLFCR, map[string]string{"mock": "dev"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := AssertExpectMarkers(tt.logs, tt.want)
			if tt.wantErr {
				assert.NotEmpty(t, errs)
			} else {
				assert.Empty(t, errs)
			}
		})
	}

	// The failure text carries only fixed class tokens; the raw environment
	// value behind a collapsed "other" class is never echoed.
	errs := AssertExpectMarkers(nearMiss, map[string]string{"mock": "dev"})
	require.Len(t, errs, 1)
	assert.Contains(t, errs[0].Error(), `got "other"`)
	assert.NotContains(t, errs[0].Error(), "devops")

	// The contradiction error names the job with the receipt's own label
	// rendering: allowlisted ids by name, anything else as the fixed ordinal
	// placeholder, so a hostile identifier never reaches the failure text.
	errs = AssertExpectMarkers(jobConflict, map[string]string{})
	require.Len(t, errs, 1)
	assert.Contains(t, errs[0].Error(), `job setup:`)
	canaryConflict := `{"jobID":"CANARY","jobResult":"failure","msg":"🏁 Job failed","level":"info"}
{"jobID":"CANARY","jobResult":"success","msg":"🏁 Job succeeded","level":"info"}
`
	errs = AssertExpectMarkers(canaryConflict, map[string]string{})
	require.Len(t, errs, 1)
	assert.Contains(t, errs[0].Error(), "job-0")
	assert.NotContains(t, errs[0].Error(), "CANARY")
}

// TestRunner_AssertStep_ExpectMarkers proves the marker assertion is wired
// against the same captured run result the Jobs assertion reads, so a step
// can hard-require two independent attributed behaviors (the draft-status
// failed run's callback exit marker and the mock's environment marker).
func TestRunner_AssertStep_ExpectMarkers(t *testing.T) {
	logs := `{"jobID":"build","step":"Emit callback exit marker","msg":"callback-exit build","level":"info"}
{"jobID":"finalize","step":"Mock release management","msg":"mock-manage-release environment=prerelease","level":"info"}
`

	tests := []struct {
		name    string
		markers map[string]string
		wantErr bool
	}{
		{"attributed markers pass", map[string]string{"mock": "prerelease", "callback": "build"}, false},
		{"a wrong or missing marker fails", map[string]string{"mock": "dev"}, true},
		{"no marker expectation asserts nothing", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runner := &Runner{
				ctx: NewExecutionContext(),
				t:   t,
				lastWorkflowResult: &ExtendedWorkflowResult{
					Conclusion: "failure",
					Logs:       logs,
				},
			}
			step := &Step{
				Name:   "step under test",
				Action: "orchestrate",
				Expect: &StepExpect{ExpectMarkers: tt.markers},
			}
			errs := runner.assertStep(t.Context(), step, runner.ctx.Clone())
			if tt.wantErr {
				assert.NotEmpty(t, errs)
			} else {
				assert.Empty(t, errs)
			}
		})
	}
}

// TestParseMultiStepScenario_ExpectMarkers proves the exact-marker key
// parses (strict decoding accepts it) and lands on the step expectation.
func TestParseMultiStepScenario_ExpectMarkers(t *testing.T) {
	yaml := `
name: "Exact attributed markers"
config:
  environments: [dev]
steps:
  - name: "Failed run proves both markers"
    action: orchestrate
    expect_failure: true
    expect:
      jobs:
        build: failure
      expect_markers:
        mock: prerelease
        callback: build
`
	scenario, err := ParseMultiStepScenario([]byte(yaml))
	require.NoError(t, err)
	require.Len(t, scenario.Steps, 1)
	expect := scenario.Steps[0].Expect
	require.NotNil(t, expect)
	assert.Equal(t, map[string]string{"mock": "prerelease", "callback": "build"}, expect.ExpectMarkers)
}

// TestParseMultiStepScenario_ExpectMarkersStrictKeys proves strict decoding
// rejects both an unknown marker key and the removed raw-substring list key:
// a typo'd marker can never silently assert nothing.
func TestParseMultiStepScenario_ExpectMarkersStrictKeys(t *testing.T) {
	for _, bad := range []string{"expect_marker", "expect_log_all"} {
		yaml := fmt.Sprintf(`
name: "Reject unknown marker keys"
config:
  environments: [dev]
steps:
  - name: "Step with an unknown marker key"
    action: orchestrate
    expect:
      %s:
        mock: dev
`, bad)
		_, err := ParseMultiStepScenario([]byte(yaml))
		require.Error(t, err, bad)
	}
}

// TestParseMultiStepScenario_ReceiptOptIn proves the receipt opt-in parses
// (strict decoding accepts the new orchestrate key) and defaults to false so
// unrelated scenarios never emit the receipt.
func TestParseMultiStepScenario_ReceiptOptIn(t *testing.T) {
	yaml := `
name: "Receipt opt-in"
config:
  environments: [dev]
steps:
  - name: "Failed run with receipt"
    action: orchestrate
    expect_failure: true
    orchestrate:
      receipt: true
  - name: "Plain run without receipt"
    action: orchestrate
`
	scenario, err := ParseMultiStepScenario([]byte(yaml))
	require.NoError(t, err)
	require.Len(t, scenario.Steps, 2)
	require.NotNil(t, scenario.Steps[0].Orchestrate)
	assert.True(t, scenario.Steps[0].Orchestrate.Receipt)
	assert.Nil(t, scenario.Steps[1].Orchestrate,
		"a plain orchestrate step carries no block and never emits the receipt")
}
