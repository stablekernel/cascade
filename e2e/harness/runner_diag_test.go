package harness

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The expected-failure orchestrate path logs one compact diagnostic line so a
// hosted red names the broken phase instead of forcing a raw-log dig. These
// tests pin the renderer's shapes: honest unknowns when evidence is absent,
// separate aggregate/leaf facts, booleans instead of revision values, and
// state facts read from fresh origin snapshots rather than the harness's
// possibly-stale cached context.

func diagRunner(t *testing.T) *Runner {
	return &Runner{t: t}
}

func TestOrchestrateFailureDiagnostic_AllPhasesObserved(t *testing.T) {
	result := &ExtendedWorkflowResult{
		Conclusion: "failure",
		Jobs: map[string]*JobResultExtended{
			"setup":       {Name: "setup", Conclusion: "success"},
			"build-app":   {Name: "build-app", Conclusion: "failure"},
			"finalize":    {Name: "finalize", Conclusion: "success", Steps: []*StepResult{{Name: "Update Manifest", Conclusion: "success", Duration: time.Second}}},
			"deploy-ship": {Name: "deploy-ship", Conclusion: "skipped"},
		},
	}
	// Fresh origin snapshots, not cached context: the post-run snapshot holds
	// the leaves origin actually carries after the run.
	pre := &originStateSnapshot{Tip: "aaaa", ManifestPresent: "present", AggregatePresent: "absent", LeafCount: 0}
	post := &originStateSnapshot{Tip: "bbbb", ManifestPresent: "present", AggregatePresent: "present", LeafCount: 2,
		Builds: map[string]buildLeafSnapshot{
			"app": {SHA: "aaaa"},
			"web": {SHA: "aaaa", SuccessfulSHA: "aaaa"},
		}}
	got := orchestrateFailureDiagnostic(result, pre, post, "prerelease", "aaaa", nil, "")

	assert.Contains(t, got, "cascade-e2e-diag:")
	// Runner identity: the version is captured at container setup as a
	// canonical token; a runner that never reported one says unknown rather
	// than implying a known act.
	assert.Contains(t, got, "act=unknown crashed=false exec_error=false")
	// Jobs render as fixed labels (sorted by id), never raw job names: a
	// hostile id in the act stream must not reach the receipt.
	assert.Contains(t, got, "jobs=[j1:failure j2:skipped j3:success j4:success]")
	assert.Contains(t, got, "update_manifest_step=present/success")
	assert.Contains(t, got, "state_sync=ok")
	// Tip comparison across the two snapshots: both known and different.
	assert.Contains(t, got, "tip=changed manifest_before=present manifest_after=present")
	assert.Contains(t, got, "aggregate[prerelease]_before=absent aggregate[prerelease]_after=present")
	assert.Contains(t, got, "builds_before=unobserved builds_after=2")
	// Leaf facts come from the fresh post-run origin snapshot, under fixed
	// index labels (sorted by key) so a hostile build key never reaches the
	// receipt.
	assert.Contains(t, got, "builds[1]=present sha_eq_head=true proof_eq_sha=false")
	assert.Contains(t, got, "builds[2]=present sha_eq_head=true proof_eq_sha=true")
	// Secret-free and compact: no revision values, no log text.
	assert.NotContains(t, got, "aaaa")
	assert.NotContains(t, got, "bbbb")
	assert.False(t, strings.Contains(got, "\n"))
}

func TestOrchestrateFailureDiagnostic_MissingStateRow(t *testing.T) {
	// The hosted shard-4 shape: origin carries no state row after the run, so
	// the state assertion failed before it could compare anything. The
	// diagnostic reports the absent row from the fresh origin read, and the
	// leaf facts as none (no row means no leaves), not from cached content.
	result := &ExtendedWorkflowResult{
		Conclusion: "failure",
		Jobs:       map[string]*JobResultExtended{"finalize": {Name: "finalize", Conclusion: "success"}},
	}
	pre := &originStateSnapshot{Tip: "aaaa", ManifestPresent: "present", AggregatePresent: "absent", LeafCount: 0}
	post := &originStateSnapshot{Tip: "aaaa", ManifestPresent: "present", AggregatePresent: "absent", LeafCount: 0}
	got := orchestrateFailureDiagnostic(result, pre, post, "prerelease", "aaaa", nil, "")
	assert.Contains(t, got, "tip=unchanged")
	assert.Contains(t, got, "aggregate[prerelease]_after=absent")
	assert.Contains(t, got, "builds=unobserved")
	assert.NotContains(t, got, "builds[")
}

func TestOrchestrateFailureDiagnostic_UnparsedAndFailedSync(t *testing.T) {
	// No parseable job events and a failed re-sync: both degrade honestly.
	pre := &originStateSnapshot{Tip: "aaaa", ManifestPresent: "present", AggregatePresent: "absent"}
	got := orchestrateFailureDiagnostic(&ExtendedWorkflowResult{Conclusion: "failure"}, pre, nil, "prerelease", "aaaa", fmt.Errorf("state sync failed: manifest read failed"), "")
	assert.Contains(t, got, "jobs=unparsed")
	assert.Contains(t, got, "update_manifest_step=absent/unknown")
	assert.Contains(t, got, "state_sync=failed")
	// The post-run read never happened, so the state facts say unobserved
	// rather than reading stale cached content.
	assert.Contains(t, got, "builds=unobserved")
	assert.Contains(t, got, "aggregate[prerelease]_after=unobserved")

	got = orchestrateFailureDiagnostic(nil, nil, nil, "prerelease", "", nil, "")
	assert.Contains(t, got, "jobs=unparsed")
	assert.Contains(t, got, "origin=unobserved")
	assert.Contains(t, got, "state_sync=ok")
}

func TestOrchestrateFailureDiagnostic_UnobservedSync(t *testing.T) {
	// A diagnostic rendered without a sync attempt reports unobserved, never
	// ok: the sync's absence must not read as a successful refresh.
	got := orchestrateFailureDiagnostic(nil, nil, nil, "prerelease", "", errSyncUnobserved, "")
	assert.Contains(t, got, "state_sync=unobserved")
	assert.NotContains(t, got, "state_sync=ok")
}

func TestOrchestrateFailureDiagnostic_FinalizeStepUnobserved(t *testing.T) {
	// A finalize job with no parseable Update Manifest step reports the step
	// as absent, not as success — a missing writer phase is not evidence of a
	// write.
	result := &ExtendedWorkflowResult{
		Conclusion: "failure",
		Jobs: map[string]*JobResultExtended{
			"finalize": {Name: "finalize", Conclusion: "success", Steps: []*StepResult{{Name: "Setup CLI", Conclusion: "success"}}},
		},
	}
	got := orchestrateFailureDiagnostic(result, nil, nil, "prerelease", "", nil, "")
	assert.Contains(t, got, "update_manifest_step=absent/unknown")

	// A started step the parser never saw a result event for reports
	// present/unknown, never an empty conclusion string.
	result.Jobs["finalize"].Steps = []*StepResult{{Name: "Update Manifest", Conclusion: ""}}
	got = orchestrateFailureDiagnostic(result, nil, nil, "prerelease", "", nil, "")
	assert.Contains(t, got, "update_manifest_step=present/unknown")
	assert.NotContains(t, got, "update_manifest_step=present/success")
	assert.NotContains(t, got, "update_manifest_step=present/failure")
}

func TestOrchestrateFailureDiagnostic_NoFinalizeJob(t *testing.T) {
	// No finalize job parsed at all: the writer phase is unobserved, and the
	// diagnostic must say so explicitly instead of omitting the field.
	result := &ExtendedWorkflowResult{
		Conclusion: "failure",
		Jobs:       map[string]*JobResultExtended{"setup": {Name: "setup", Conclusion: "success"}},
	}
	got := orchestrateFailureDiagnostic(result, nil, nil, "prerelease", "", nil, "")
	assert.Contains(t, got, "update_manifest_step=absent/unknown")
}

func TestOrchestrateFailureDiagnostic_ComponentScoped(t *testing.T) {
	// Multi-environment manifests keep per-component rows the flat aggregate
	// line cannot summarize; the diagnostic says so instead of guessing.
	pre := &originStateSnapshot{Tip: "cccc", ManifestPresent: "present"}
	post := &originStateSnapshot{Tip: "cccc", ManifestPresent: "present"}
	got := orchestrateFailureDiagnostic(nil, pre, post, "", "", nil, "")
	assert.Contains(t, got, "aggregate=component-scoped")
	assert.Contains(t, got, "tip=unchanged")
	assert.NotContains(t, got, "builds[")
}

func TestOrchestrateFailureDiagnostic_CrashAndExecErrorFlags(t *testing.T) {
	// The crash and transport flags come from the parsed result; the
	// diagnostic must surface them so a hosted red distinguishes a definitive
	// crash from a job-level failure.
	got := orchestrateFailureDiagnostic(&ExtendedWorkflowResult{Conclusion: "failure", Crashed: true, ExecError: true}, nil, nil, "prerelease", "", nil, "")
	assert.Contains(t, got, "crashed=true exec_error=true")
	assert.Contains(t, got, "jobs=unparsed")
}

func TestOrchestrateFailureDiagnostic_ActVersionCaptured(t *testing.T) {
	// A captured, canonical act version token names the runner that executed;
	// banner text, a canary or anything non-canonical stays unknown.
	got := orchestrateFailureDiagnostic(nil, nil, nil, "prerelease", "", nil, "1.28.0")
	assert.Contains(t, got, "act=1.28.0")
	got = orchestrateFailureDiagnostic(nil, nil, nil, "prerelease", "", nil, "0.2.70")
	assert.Contains(t, got, "act=0.2.70")
	got = orchestrateFailureDiagnostic(nil, nil, nil, "prerelease", "", nil, "")
	assert.Contains(t, got, "act=unknown")
	// The raw banner is not a token: echoing it back would carry whatever the
	// runner printed into the receipt.
	got = orchestrateFailureDiagnostic(nil, nil, nil, "prerelease", "", nil, "act version VERSION_CANARY")
	assert.Contains(t, got, "act=unknown")
	assert.NotContains(t, got, "VERSION_CANARY")
}

func TestOrchestrateFailureDiagnostic_HostileStreamValues(t *testing.T) {
	// Parsed job names and conclusions come from the act stream: a hostile or
	// corrupted value must never forge additional diagnostic lines or inject
	// raw text into the receipt. Jobs render as fixed labels with allowlisted
	// conclusions, so the hostile value contributes nothing readable.
	result := &ExtendedWorkflowResult{
		Conclusion: "failure",
		Jobs: map[string]*JobResultExtended{
			"ap\\pp\nINJECTED fake-line:not-a-conclusion": {Name: "ap\\pp\nINJECTED fake-line:not-a-conclusion", Conclusion: "fake-canary\nline:not-a-conclusion"},
		},
	}
	got := orchestrateFailureDiagnostic(result, nil, nil, "prerelease", "", nil, "")
	// No forged second line, no raw name, no arbitrary conclusion text.
	assert.False(t, strings.Contains(got, "\n"), "a hostile name must not forge a second line")
	assert.NotContains(t, got, "fake-canary")
	assert.NotContains(t, got, "INJECTED")
	assert.Contains(t, got, "jobs=[j1:unknown]")
}

func TestOrchestrateFailureDiagnostic_BeforeAfterSignals(t *testing.T) {
	// The pre/post snapshots make the state facts honest: tip=unchanged with
	// state_sync=ok means origin's manifest never moved (the state write
	// never landed); a moved tip with a fresh row means the write landed.
	result := &ExtendedWorkflowResult{
		Conclusion: "failure",
		Jobs:       map[string]*JobResultExtended{"finalize": {Name: "finalize", Conclusion: "success", Steps: []*StepResult{{Name: "Update Manifest", Conclusion: "success"}}}},
	}

	// Write landed: tip changed, aggregate row appeared, no leaf.
	pre := &originStateSnapshot{Tip: "dddd", ManifestPresent: "present", AggregatePresent: "absent"}
	post := &originStateSnapshot{Tip: "eeee", ManifestPresent: "present", AggregatePresent: "present"}
	got := orchestrateFailureDiagnostic(result, pre, post, "prerelease", "dddd", nil, "")
	assert.Contains(t, got, "tip=changed manifest_before=present manifest_after=present")
	assert.Contains(t, got, "aggregate[prerelease]_before=absent aggregate[prerelease]_after=present")
	assert.Contains(t, got, "builds_before=unobserved builds_after=0")
	assert.Contains(t, got, "builds=none")

	// Tip unchanged with rows present on both sides: the run changed nothing
	// on origin, so the after-side row proves nothing about this run.
	pre = &originStateSnapshot{Tip: "dddd", ManifestPresent: "present", AggregatePresent: "present", LeafCount: 1}
	post = &originStateSnapshot{Tip: "dddd", ManifestPresent: "present", AggregatePresent: "present", LeafCount: 1}
	got = orchestrateFailureDiagnostic(result, pre, post, "prerelease", "dddd", nil, "")
	assert.Contains(t, got, "tip=unchanged manifest_before=present manifest_after=present")
	assert.Contains(t, got, "builds_before=1 builds_after=1")

	// First orchestrate on a fresh repository: the manifest did not exist
	// before the run, which is exactly the first-dispatch shape.
	pre = &originStateSnapshot{Tip: "dddd", ManifestPresent: "absent", AggregatePresent: "absent"}
	post = &originStateSnapshot{Tip: "eeee", ManifestPresent: "present", AggregatePresent: "present"}
	got = orchestrateFailureDiagnostic(result, pre, post, "prerelease", "dddd", nil, "")
	assert.Contains(t, got, "manifest_before=absent")
	assert.Contains(t, got, "aggregate[prerelease]_before=absent")
	assert.Contains(t, got, "tip=changed")

	// A failed pre- or post-run read degrades the tip comparison to unknown
	// instead of implying a comparison happened.
	got = orchestrateFailureDiagnostic(result, &originStateSnapshot{ManifestPresent: "unknown", AggregatePresent: "unknown"}, post, "prerelease", "dddd", nil, "")
	assert.Contains(t, got, "tip=unknown")
	assert.Contains(t, got, "manifest_before=unknown")
	assert.Contains(t, got, "builds_before=unobserved")
}

// TestOrchestrateFailureDiagnostic_EventReplay drives the REAL parser with
// replayed act-style event streams before rendering the diagnostic, so the
// parser-to-diagnostic pipeline is pinned — not a hand-built JobResult map.
// The recorded boundary: a step the parser never saw intermediate output for
// is ABSENT from the parsed data (absent/unknown), while one with output is
// recorded and carries its result event (present/success). That asymmetry is
// a parser-data fact, not a writer fact, and the diagnostic must not blur it.
func TestOrchestrateFailureDiagnostic_EventReplay(t *testing.T) {
	type ev struct {
		job, msg, step, stepResult, jobResult string
	}
	stream := func(events []ev) string {
		var b strings.Builder
		for _, e := range events {
			line := fmt.Sprintf(`{"job":"Project/job","jobID":%q,"level":"info","msg":%q`, e.job, e.msg)
			if e.step != "" {
				line += fmt.Sprintf(",\"step\":%q", e.step)
			}
			if e.stepResult != "" {
				line += fmt.Sprintf(",\"stepResult\":%q", e.stepResult)
			}
			if e.jobResult != "" {
				line += fmt.Sprintf(",\"jobResult\":%q", e.jobResult)
			}
			line += "}"
			b.WriteString(line)
			b.WriteByte('\n')
		}
		return b.String()
	}
	start := ev{job: "setup", msg: "⭐ Run Set up job"}
	setupOK := ev{job: "setup", msg: "🏁 Job succeeded", jobResult: "success"}
	appStart := ev{job: "app", msg: "⭐ Run Set up job"}
	appFail := ev{job: "app", msg: "🏁 Job failed", jobResult: "failure"}
	finStart := ev{job: "finalize", msg: "⭐ Run Set up job"}
	finOK := ev{job: "finalize", msg: "🏁 Job succeeded", jobResult: "success"}

	t.Run("step with output is recorded with its result", func(t *testing.T) {
		events := []ev{start, setupOK, appStart,
			{job: "app", msg: "| ...echoing", step: "Failing build callback"},
			{job: "app", msg: "cascade-e2e-build-retry: failing callback executed", step: "Failing build callback"},
			{job: "app", msg: "❌ Failure", step: "Failing build callback", stepResult: "failure"},
			appFail, finStart,
			// A step's own unindented output line carries the step name: this
			// is what records the step in the parser, ahead of its result
			// event. The step-START message itself is consumed by the job-start
			// case ("Run " prefix), so output, not the start line, is what
			// makes a step visible.
			{job: "finalize", msg: "Updating manifest state", step: "Update Manifest"},
			{job: "finalize", msg: "✅ Success", step: "Update Manifest", stepResult: "success"},
			finOK}
		result, err := ParseActOutput(stream(events))
		require.NoError(t, err)
		require.Contains(t, result.Jobs, "app")
		got := orchestrateFailureDiagnostic(result, nil, nil, "prerelease", "", nil, "")
		assert.Contains(t, got, "jobs=[j1:failure j2:success j3:success]")
		assert.Contains(t, got, "update_manifest_step=present/success")
	})

	t.Run("a step that starts silently is tracked from its start and result", func(t *testing.T) {
		// Step tracking is independent of output: the start event records the
		// step, and its later result names it. A silent step's success must be
		// credited to the writer, not reported as absent because the step
		// never printed an unindented output line.
		events := []ev{start, setupOK, appStart, appFail, finStart,
			{job: "finalize", msg: "⭐ Run Update Manifest", step: "Update Manifest"},
			{job: "finalize", msg: "✅ Success", step: "Update Manifest", stepResult: "success"},
			finOK}
		result, err := ParseActOutput(stream(events))
		require.NoError(t, err)
		got := orchestrateFailureDiagnostic(result, nil, nil, "prerelease", "", nil, "")
		assert.Contains(t, got, "update_manifest_step=present/success")
		assert.NotContains(t, got, "update_manifest_step=absent/unknown")
	})

	t.Run("repeated output lines are one step, not two", func(t *testing.T) {
		// Two output lines for one step created two same-named StepResults and
		// the single success was obscured by the ambiguity. Start/output
		// recording is idempotent per step name, so one writer with one result
		// reports exactly that result.
		events := []ev{start, setupOK, appStart, appFail, finStart,
			{job: "finalize", msg: "⭐ Run Update Manifest", step: "Update Manifest"},
			{job: "finalize", msg: "writing", step: "Update Manifest"},
			{job: "finalize", msg: "pushing", step: "Update Manifest"},
			{job: "finalize", msg: "✅ Success", step: "Update Manifest", stepResult: "success"},
			finOK}
		result, err := ParseActOutput(stream(events))
		require.NoError(t, err)
		// The stream names only Update Manifest: the start line is consumed by
		// the job-start case, and the two output lines plus the result event
		// all name the same step. Deduplication collapses those mentions into
		// exactly one named step; no Check for Failures exists in this fixture
		// to be counted second.
		require.Len(t, result.Jobs["finalize"].Steps, 1)
		require.Equal(t, "Update Manifest", result.Jobs["finalize"].Steps[0].Name)
		require.Equal(t, "success", result.Jobs["finalize"].Steps[0].Conclusion)
		got := orchestrateFailureDiagnostic(result, nil, nil, "prerelease", "", nil, "")
		assert.Contains(t, got, "update_manifest_step=present/success")
		assert.NotContains(t, got, "update_manifest_step=unknown/")
	})

	t.Run("started step without a result event reports unknown", func(t *testing.T) {
		events := []ev{start, setupOK, appStart, appFail, finStart,
			{job: "finalize", msg: "⭐ Run Update Manifest", step: "Update Manifest"},
			// Unindented output makes the step visible; no result event follows.
			{job: "finalize", msg: "Updating manifest state", step: "Update Manifest"},
			finOK}
		result, err := ParseActOutput(stream(events))
		require.NoError(t, err)
		got := orchestrateFailureDiagnostic(result, nil, nil, "prerelease", "", nil, "")
		assert.Contains(t, got, "update_manifest_step=present/unknown")
		assert.NotContains(t, got, "update_manifest_step=present/success")
		assert.NotContains(t, got, "update_manifest_step=present/failure")
	})

	t.Run("a result names its own step, not the newest one", func(t *testing.T) {
		// Two visible steps; the FIRST one's result event arrives after the
		// second became visible. The historical last-step attribution stuck
		// the success on the later step and left the writer reading unknown;
		// the named lookup pins each result to the step it names.
		events := []ev{start, setupOK, appStart, appFail, finStart,
			{job: "finalize", msg: "Updating manifest state", step: "Update Manifest"},
			{job: "finalize", msg: "Comparing results", step: "Check for Failures"},
			{job: "finalize", msg: "✅ Success", step: "Update Manifest", stepResult: "success"},
			{job: "finalize", msg: "❌ Failure", step: "Check for Failures", stepResult: "failure"},
			finOK}
		result, err := ParseActOutput(stream(events))
		require.NoError(t, err)
		got := orchestrateFailureDiagnostic(result, nil, nil, "prerelease", "", nil, "")
		assert.Contains(t, got, "update_manifest_step=present/success")

		// Mutation control: a parser that reverts to last-step attribution
		// credits the wrong step and the writer reads unknown. Replacing the
		// Update Manifest success event (index len-3) with one naming the
		// later step leaves Update Manifest without a result event.
		events[len(events)-3] = ev{job: "finalize", msg: "✅ Success", step: "Check for Failures", stepResult: "success"}
		result, err = ParseActOutput(stream(events))
		require.NoError(t, err)
		got = orchestrateFailureDiagnostic(result, nil, nil, "prerelease", "", nil, "")
		assert.Contains(t, got, "update_manifest_step=present/unknown")
	})

	t.Run("a named result for an invisible step is not guessed onto a neighbor", func(t *testing.T) {
		// The result event names a step that never became visible (no start
		// event, no output line). The named lookup finds nothing and applies
		// nothing: the visible neighbor keeps its own (absent) conclusion
		// rather than inheriting someone else's.
		events := []ev{start, setupOK, appStart, appFail, finStart,
			{job: "finalize", msg: "Comparing results", step: "Check for Failures"},
			{job: "finalize", msg: "✅ Success", step: "Update Manifest", stepResult: "success"},
			finOK}
		result, err := ParseActOutput(stream(events))
		require.NoError(t, err)
		got := orchestrateFailureDiagnostic(result, nil, nil, "prerelease", "", nil, "")
		assert.Contains(t, got, "update_manifest_step=absent/unknown")
	})

	t.Run("a nameless result attaches to nothing", func(t *testing.T) {
		// A result event that names no step cannot be attributed by inferring
		// from the last unfinished step: a stranger's failure (or success)
		// must never land on the Update Manifest writer. The step stays
		// unknown and the job conclusion still carries the failure.
		events := []ev{start, setupOK, appStart, appFail, finStart,
			{job: "finalize", msg: "⭐ Run Update Manifest", step: "Update Manifest"},
			{job: "finalize", msg: "writing", step: "Update Manifest"},
			{job: "finalize", msg: "❌ Failure", stepResult: "failure"},
			finOK}
		result, err := ParseActOutput(stream(events))
		require.NoError(t, err)
		got := orchestrateFailureDiagnostic(result, nil, nil, "prerelease", "", nil, "")
		assert.Contains(t, got, "update_manifest_step=present/unknown")
		assert.NotContains(t, got, "update_manifest_step=present/failure")
	})

	t.Run("conflicting results report conflict, never success", func(t *testing.T) {
		// A step that received both a success and a failure result has
		// conflicting evidence: crediting either direction (the historical
		// behavior kept the first, here success) would let a broken run read
		// as a landed write.
		events := []ev{start, setupOK, appStart, appFail, finStart,
			{job: "finalize", msg: "⭐ Run Update Manifest", step: "Update Manifest"},
			{job: "finalize", msg: "writing", step: "Update Manifest"},
			{job: "finalize", msg: "✅ Success", step: "Update Manifest", stepResult: "success"},
			{job: "finalize", msg: "❌ Failure", step: "Update Manifest", stepResult: "failure"},
			finOK}
		result, err := ParseActOutput(stream(events))
		require.NoError(t, err)
		got := orchestrateFailureDiagnostic(result, nil, nil, "prerelease", "", nil, "")
		assert.Contains(t, got, "update_manifest_step=present/conflict")
		assert.NotContains(t, got, "update_manifest_step=present/success")

		// The reverse order conflicts identically.
		events[7] = ev{job: "finalize", msg: "❌ Failure", step: "Update Manifest", stepResult: "failure"}
		events[8] = ev{job: "finalize", msg: "✅ Success", step: "Update Manifest", stepResult: "success"}
		result, err = ParseActOutput(stream(events))
		require.NoError(t, err)
		got = orchestrateFailureDiagnostic(result, nil, nil, "prerelease", "", nil, "")
		assert.Contains(t, got, "update_manifest_step=present/conflict")
		assert.NotContains(t, got, "update_manifest_step=present/success")
	})

	t.Run("a look-alike finalize job is not credited", func(t *testing.T) {
		// Substring matching credited a job whose id merely contains
		// "finalize" with the writer's success. Only the exact generated job
		// id counts; anything else leaves the writer phase absent.
		events := []ev{
			{job: "not-finalize JOB_CANARY", msg: "⭐ Run Set up job"},
			{job: "not-finalize JOB_CANARY", msg: "⭐ Run Update Manifest", step: "Update Manifest"},
			{job: "not-finalize JOB_CANARY", msg: "writing", step: "Update Manifest"},
			{job: "not-finalize JOB_CANARY", msg: "✅ Success", step: "Update Manifest", stepResult: "success"},
			{job: "not-finalize JOB_CANARY", msg: "🏁 Job failed", jobResult: "failure"},
		}
		result, err := ParseActOutput(stream(events))
		require.NoError(t, err)
		got := orchestrateFailureDiagnostic(result, nil, nil, "prerelease", "", nil, "")
		assert.Contains(t, got, "update_manifest_step=absent/unknown")
		assert.NotContains(t, got, "present/success")
		// The look-alike id itself never reaches the receipt.
		assert.NotContains(t, got, "JOB_CANARY")
		assert.Contains(t, got, "jobs=[j1:failure]")
	})

	t.Run("a look-alike Update Manifest step is not credited", func(t *testing.T) {
		// Substring matching credited a step whose name merely contains
		// "update manifest". Only the exact generated step name counts.
		events := []ev{start, setupOK, appStart, appFail, finStart,
			{job: "finalize", msg: "⭐ Run Do not Update Manifest", step: "Do not Update Manifest"},
			{job: "finalize", msg: "writing", step: "Do not Update Manifest"},
			{job: "finalize", msg: "✅ Success", step: "Do not Update Manifest", stepResult: "success"},
			finOK}
		result, err := ParseActOutput(stream(events))
		require.NoError(t, err)
		got := orchestrateFailureDiagnostic(result, nil, nil, "prerelease", "", nil, "")
		assert.Contains(t, got, "update_manifest_step=absent/unknown")
		assert.NotContains(t, got, "present/success")
	})
}
