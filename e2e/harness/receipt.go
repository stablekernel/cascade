package harness

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Sanitized orchestrate receipt for expected-failure diagnostics (#746).
//
// When an orchestrate step's assertions fail (in particular a missing
// mock-manage-release marker on an expected-failure run, as observed on the
// hosted shard-0 run of the draft-status scenario), the current log carries
// the assertion error but nothing that localizes it: did setup succeed, did
// finalize run at all, did Manage Release execute before Check for Failures
// exited, and what environment did the caller actually pass? The receipt
// answers exactly those questions from the same captured event stream the
// assertions read.
//
// The receipt is draft-status scoped: the runner emits it only for orchestrate
// steps that opt in (orchestrate: receipt: true), never for every unrelated
// scenario. Both runtime markers are classified from actual step stdout only
// — act StepOutput events, attributed to the exact job that must have emitted
// them and, within that job, to the exact named step: either allowed composite
// label for the mock (the generated outer "Manage Release" uses: step or the
// mock composite action's inner "Mock release management" stage, both on the
// finalize job; distinct classes seen across the two labels conflict), and the
// exact named "Emit callback exit marker" step for the callback. A marker line
// must be the exact whole line — the token is the entire remainder after the
// prefix, so extra words or a quoted suffix are a near miss, never the clean
// class — and an event act flags with an explicit raw_output=false is not raw
// step stdout at all and carries no marker evidence. Raw script and argv
// previews (act prints a step's script in its "⭐ Run" start event) and raw log
// substrings never count: a command preview must be indistinguishable from
// execution in neither the receipt nor the assertions it explains.
//
// The receipt is fixed-label only. Every value it may print is either a
// class from a closed set (dev/prerelease/other/absent/conflict,
// success/failure/skipped/cancelled), a validated token, or a placeholder.
// Raw log text, error strings, crash reasons and unvalidated identifiers are
// never echoed, so canary or secret material in the stream cannot leak into
// the test log. Evidence is correlated from exact classified events (via the
// shared ClassifyActEvent seam), never from the last line of output.

const (
	// receiptFinalizeJobID is the generated finalize job id; the receipt's
	// stage list covers exactly this job.
	receiptFinalizeJobID = "finalize"

	// receiptCallbackName is the draft-status scenario's failing callback: the
	// inner build job id AND the exact label its exit marker carries. The
	// callback-exit classification counts stdout only from this job, and only
	// tokens exactly equal to this name; any other token (a near miss like
	// "builds") collapses to "other" and is never echoed.
	receiptCallbackName = "build"

	// receiptCallbackStepName is the exact named step the draft-status
	// scenario's failing build callback runs (draft-status.yaml "Emit callback
	// exit marker"). Callback-marker stdout is counted only from StepOutput
	// events on this exact step of the callback job; any other step in the
	// job — including a step that merely shares the job id — is unattributed.
	receiptCallbackStepName = "Emit callback exit marker"

	// receiptSetupStage is act's own per-job setup step. Its start event is
	// classified as a step start (the event carries Step "Set up job" — the
	// hosted shard-0 stream's exact shape is step:"Set up job",
	// stepid:["--setup-job"], msg:"⭐ Run Set up job"), and it is the event
	// the parser keys job creation on. Exactly this named step start — never
	// arbitrary "Run" text — also counts as start evidence for its job.
	receiptSetupStage = "Set up job"

	// mockMarkerPrefix is the exact marker prefix the harness's mock
	// manage-release action echoes (harness.go routes the resolved
	// environment through an env var, so the line is a runtime observation of
	// what the caller actually passed).
	mockMarkerPrefix = "mock-manage-release environment="

	// callbackExitPrefix is the exact marker prefix the draft-status
	// scenario's failing build callback echoes immediately before it exits
	// non-zero (e2e/scenarios/orchestrate/draft-status.yaml). Presence proves
	// the failure came from the callback reaching its own exit line; absence
	// on a failed build job localizes the failure elsewhere (cancellation,
	// act error, a different step).
	callbackExitPrefix = "callback-exit "

	// receiptMaxStages caps the finalize stage list so a pathological stream
	// cannot produce an unbounded line.
	receiptMaxStages = 12
)

// receiptMockStages is the exact pair of labels a composite manage-release
// run's marker stdout may carry, both on the finalize job: the generated
// outer "Manage Release" uses: step — a supported attribution shape, since
// the generator emits that outer step name — and the
// harness mock composite action's inner "Mock release management" step.
// Marker stdout is attributed under either exact label; distinct classes
// seen across the two labels conflict instead of last-wins.
var receiptMockStages = map[string]bool{
	"Manage Release":          true,
	"Mock release management": true,
}

// receiptKnownStages is the exact allowlist of step names the generator can
// emit into the finalize job (internal/generate writeFailureCheckStep, the
// Manage Release step and their siblings), plus act's own per-job "Set up
// job" step. A finalize stage event naming anything else renders as
// <unnamed>: the receipt reports exact named stages, never arbitrary text
// from the event stream.
// receiptKnownJobs is the fixed allowlist of job ids the draft-status
// scenario's inner workflows use (setup, build, deploy, finalize). A job id
// outside the allowlist renders as a fixed ordinal placeholder — a merely
// well-formed but unknown id is still arbitrary text, so even a printable
// canary never reaches the receipt.
var receiptKnownJobs = map[string]bool{
	"setup":    true,
	"build":    true,
	"deploy":   true,
	"finalize": true,
}

var receiptKnownStages = map[string]bool{
	"Set up job":                         true,
	"Generate Summary":                   true,
	"Update Manifest":                    true,
	"Notify Primary Repo":                true,
	"Check for Failures":                 true,
	"Download cascade CLI (from source)": true,
	"Install cascade CLI (from source)":  true,
	"Generate Changelog":                 true,
	"Manage Release":                     true,
	"Mock release management":            true,
}

var (
	receiptConclusions       = map[string]bool{"success": true, "failure": true, "skipped": true, "cancelled": true}
	receiptUnnamedStep       = "<unnamed>"
	receiptAbsentToken       = "absent"
	receiptConflictToken     = "conflict"
	receiptNoneToken         = "none"
	receiptUnattributedToken = "unattributed"
	receiptOtherToken        = "other"
)

// receiptJob records the exact start/result evidence one job's events carry.
type receiptJob struct {
	start  bool
	result string
}

// receiptStage records one finalize step's start and result evidence,
// keyed and correlated by the exact step name the events carry.
type receiptStage struct {
	name   string
	start  bool
	result string
}

// BuildOrchestrateReceipt renders the one-line sanitized receipt for an
// orchestrate run result. It is informational: assertions keep their own
// paths, and the receipt only localizes a failure the assertions report.
// It deliberately carries no version field: setup job outputs are whatever
// the workflow wrote, not independently known evidence, so they are never
// echoed.
func BuildOrchestrateReceipt(result *ExtendedWorkflowResult) string {
	logs := ""
	if result != nil {
		logs = result.Logs
	}

	jobs, stages, markers := correlateReceiptEvents(logs)

	return strings.Join([]string{
		"run=" + receiptRunClass(result),
		"jobs=" + renderReceiptJobs(jobs),
		"finalize-steps=" + renderReceiptStages(stages),
		"mock-stdout=" + renderMarkerClass(markers.mock, markers.mockUnattributed),
		"callback-exit=" + renderMarkerClass(markers.callback, markers.callbackUnattributed),
	}, " ")
}

// receiptRunClass maps the run outcome onto the closed class set
// exit-<conclusion> / crash / exec-error / no-result. A crash or exec error
// outranks a parsed conclusion because the stream those conclusions were
// parsed from is then untrustworthy.
func receiptRunClass(result *ExtendedWorkflowResult) string {
	if result == nil {
		return "no-result"
	}
	switch {
	case result.Crashed:
		return "crash"
	case result.ExecError:
		return "exec-error"
	case receiptConclusions[result.Conclusion]:
		return "exit-" + result.Conclusion
	default:
		return "exit-unknown"
	}
}

// correlateReceiptEvents walks the raw act event stream once and correlates
// exact events: a job's start evidence comes only from a classified job-start
// event, its result only from a classified job-result event, and finalize
// stages only from step events naming the finalize job. A result that names
// an unseen stage is kept as its own record instead of being inferred onto a
// neighbor, and a stage that receives two different results reports conflict.
// receiptMarkers collects the classified stdout evidence for the two runtime
// markers. A class is recorded only from an actual step-output event on the
// job (and for the mock, the step) that must have emitted the marker, so a
// script or argv preview can never satisfy it.
type receiptMarkers struct {
	mock                 map[string]bool
	callback             map[string]bool
	mockUnattributed     bool
	callbackUnattributed bool
}

func correlateReceiptEvents(logs string) (map[string]*receiptJob, []*receiptStage, *receiptMarkers) {
	jobs := make(map[string]*receiptJob)
	stages := make(map[string]*receiptStage)
	var stageOrder []*receiptStage
	markers := &receiptMarkers{
		mock:     map[string]bool{},
		callback: map[string]bool{},
	}

	applyStageResult := func(name, conclusion string) {
		stage, ok := stages[name]
		if !ok {
			stage = &receiptStage{name: name}
			stages[name] = stage
			stageOrder = append(stageOrder, stage)
		}
		switch {
		case stage.result == "":
			stage.result = conclusion
		case stage.result != conclusion:
			stage.result = receiptConflictToken
		}
	}

	for _, line := range strings.Split(logs, "\n") {
		jsonStart := strings.Index(line, "{")
		if jsonStart == -1 {
			continue
		}
		// rawOutput is read only here, receipt-locally: an explicit
		// raw_output=false marks a line that is not raw step stdout, so it can
		// never carry marker evidence. The shared parser keeps its exact
		// shape; this extends the decode without touching it.
		var raw struct {
			ActEvent
			RawOutput *bool `json:"raw_output"`
		}
		if err := json.Unmarshal([]byte(line[jsonStart:]), &raw); err != nil {
			continue
		}
		event := raw.ActEvent
		if event.JobID == "" {
			continue
		}

		job, ok := jobs[event.JobID]
		if !ok {
			job = &receiptJob{}
			jobs[event.JobID] = job
		}

		switch kind := ClassifyActEvent(event); kind {
		case ActEventJobStart:
			job.start = true
		case ActEventJobResult:
			switch {
			case job.result == "":
				job.result = event.JobResult
			case job.result != event.JobResult:
				// Two different results for one job are an explicit conflict,
				// never silently replaced by the last one seen.
				job.result = receiptConflictToken
			}
		case ActEventStepStart, ActEventStepOutput:
			// act classifies the per-job "Set up job" start as a step start
			// (its event carries Step "Set up job"); that exact event is the
			// one the parser keys job creation on. Recognize exactly this
			// named step start — no other "Run" text counts — so a job's
			// start evidence is comparable across local and hosted streams.
			if kind == ActEventStepStart && event.Step == receiptSetupStage {
				job.start = true
			}
			if event.JobID == receiptFinalizeJobID && event.Step != "" {
				stage, ok := stages[event.Step]
				if !ok {
					stage = &receiptStage{name: event.Step}
					stages[event.Step] = stage
					stageOrder = append(stageOrder, stage)
				}
				stage.start = true
			}
			if kind == ActEventStepOutput {
				collectMarkerEvidence(markers, event, raw.RawOutput)
			}
		case ActEventStepResult:
			if event.JobID == receiptFinalizeJobID && event.Step != "" {
				applyStageResult(event.Step, event.StepResult)
			}
		}
	}

	// stageOrder is already in first-seen order: a result that names a stage
	// before its start event keeps the stage's first-seen position.
	return jobs, stageOrder, markers
}

// collectMarkerEvidence records a marker class only from actual step stdout:
// an output event on the finalize job under either allowed composite label
// (receiptMockStages) carries the mock environment marker, and an output
// event on the failing build callback job's exact named callback step carries
// its exit marker. Every other event shape — a step-start script preview, a
// different job, a different step, or an event act flags with an explicit
// raw_output=false (not raw step stdout) — is ignored for marker evidence:
// command previews are not execution.
func collectMarkerEvidence(markers *receiptMarkers, event ActEvent, rawOutput *bool) {
	if rawOutput != nil && !*rawOutput {
		return
	}
	if token, ok := receiptMarkerToken(event.Msg, mockMarkerPrefix); ok {
		if event.JobID == receiptFinalizeJobID && receiptMockStages[event.Step] {
			markers.mock[receiptMockClass(token)] = true
		} else {
			// The marker's text ran as real stdout somewhere that is not its
			// emitting job/step: report that shape as unattributed instead of
			// a false absence.
			markers.mockUnattributed = true
		}
	}
	if token, ok := receiptMarkerToken(event.Msg, callbackExitPrefix); ok {
		if event.JobID == receiptCallbackName && event.Step == receiptCallbackStepName {
			markers.callback[receiptCallbackClass(token)] = true
		} else {
			markers.callbackUnattributed = true
		}
	}
}

// AssertExpectMarkers enforces the draft-status scenario's exact attributed
// runtime marker classes against the same captured stream the receipt
// classifies: an expected class passes only when the marker's stdout ran at
// its exact emitting job/step with exactly that class. A command preview, a
// wrong job or step, a conflict, a near-miss environment (devops,
// prereleaseX), a non-exact marker line or a missing marker all fail. The
// parser keeps the last conclusion it saw per job, so this control also
// rejects a stream whose job events report two different conclusions — for
// the opted-in control, contradicting conclusion evidence is an error, never
// a last-wins trust. Only the two fixed marker keys and their closed class
// sets are acceptable expectations; no raw log text, version or identifier
// is ever echoed.
func AssertExpectMarkers(logs string, want map[string]string) []error {
	allowed := map[string]map[string]bool{
		"mock":     {"dev": true, "prerelease": true, receiptOtherToken: true},
		"callback": {receiptCallbackName: true, receiptOtherToken: true},
	}
	names := make([]string, 0, len(want))
	for name := range want {
		names = append(names, name)
	}
	sort.Strings(names)

	jobs, _, markers := correlateReceiptEvents(logs)
	var errs []error
	for id, job := range jobs {
		if job.result != receiptConflictToken {
			continue
		}
		errs = append(errs, fmt.Errorf(
			"job %s: contradictory conclusions observed (one job reporting two different results is rejected; the parser's last-wins conclusion is never trusted)",
			receiptJobLabel(id, jobs)))
	}
	for _, name := range names {
		wantClass := want[name]
		if !allowed[name][wantClass] {
			errs = append(errs, fmt.Errorf(
				"expect_markers: marker %q expectation %q is not a known class (allowed: mock=dev|prerelease|other, callback=build|other)",
				name, wantClass))
			continue
		}
		var got string
		switch name {
		case "mock":
			got = renderMarkerClass(markers.mock, markers.mockUnattributed)
		case "callback":
			got = renderMarkerClass(markers.callback, markers.callbackUnattributed)
		}
		if got != wantClass {
			errs = append(errs, fmt.Errorf(
				"marker %q: want class %q, got %q (exact attributed step stdout only: absent=no attributed stdout, unattributed=marker stdout outside its emitting job/step, conflict=distinct classes)",
				name, wantClass, got))
		}
	}
	return errs
}

// receiptMarkerToken extracts the token a marker prefix introduces. The
// match is the exact whole line: the token is the entire remainder after the
// prefix, with no cut at quotes or whitespace, so extra words, a quoted
// suffix or any other trailing content make the token a near miss (class
// other, never echoed) instead of the clean class a malformed line would
// fake.
//
// Exactly one record terminator is normalized away first. act's raw stdout
// line writer reads each line up to and including its '\n' delimiter, so a
// marker line reaches the raw logger with its terminal LF still attached, and
// the --json formatter keeps that LF inside the msg field this decoder sees.
// That exact pipeline reproduces the shard-1 hosted failure shape: the marker
// was attributed to its emitting step yet its token classified as other. After
// the strip the token is the line's payload and nothing more — a second LF, a
// CR, or any other suffix still makes the token a near miss.
func receiptMarkerToken(msg, prefix string) (string, bool) {
	if !strings.HasPrefix(msg, prefix) {
		return "", false
	}
	return strings.TrimSuffix(msg[len(prefix):], "\n"), true
}

// receiptJobLabel renders one job id exactly as the receipt's jobs field
// does: allowlisted ids by name, everything else as the same fixed ordinal
// placeholder, so an assertion error and the receipt never disagree about
// which job failed and arbitrary identifiers never reach the test log.
func receiptJobLabel(id string, jobs map[string]*receiptJob) string {
	if receiptKnownJobs[id] {
		return id
	}
	ids := make([]string, 0, len(jobs))
	for jobID := range jobs {
		ids = append(ids, jobID)
	}
	sort.Strings(ids)
	for i, jobID := range ids {
		if jobID == id {
			return fmt.Sprintf("job-%d", i)
		}
	}
	return receiptUnnamedStep
}

// renderReceiptJobs renders every observed job as
// id(start:seen|absent,result:<conclusion|none|unknown>), sorted by id.
// Only allowlisted job ids render by name; anything else — including a
// well-formed but unknown id — renders as a fixed ordinal placeholder, so
// arbitrary (and canary-bearing) identifiers never land in the receipt.
func renderReceiptJobs(jobs map[string]*receiptJob) string {
	if len(jobs) == 0 {
		return receiptAbsentToken
	}
	ids := make([]string, 0, len(jobs))
	for id := range jobs {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, receiptJobLabel(id, jobs)+"("+receiptStartResult(jobs[id].start, jobs[id].result)+")")
	}
	return strings.Join(parts, ",")
}

// renderReceiptStages renders the finalize stages in first-seen order as
// name(start:seen|absent,result:<...>), capped at receiptMaxStages. Absence
// of any finalize step event reports "absent" rather than an empty list.
func renderReceiptStages(stages []*receiptStage) string {
	if len(stages) == 0 {
		return receiptAbsentToken
	}
	parts := make([]string, 0, receiptMaxStages)
	truncated := false
	for _, stage := range stages {
		if len(parts) >= receiptMaxStages {
			truncated = true
			break
		}
		label := stage.name
		if !receiptKnownStages[stage.name] {
			label = receiptUnnamedStep
		}
		parts = append(parts, label+"("+receiptStartResult(stage.start, stage.result)+")")
	}
	out := strings.Join(parts, ",")
	if truncated {
		out += ",<truncated>"
	}
	return out
}

func receiptStartResult(start bool, result string) string {
	startToken := "start:absent"
	if start {
		startToken = "start:seen"
	}
	resultToken := "result:" + receiptNoneToken
	switch {
	case result == "":
		// keep result:none
	case receiptConflictToken == result:
		resultToken = "result:" + receiptConflictToken
	case receiptConclusions[result]:
		resultToken = "result:" + result
	default:
		resultToken = "result:unknown"
	}
	return startToken + "," + resultToken
}

// receiptMockClass maps the token that follows mockMarkerPrefix onto the
// fixed class set. Only dev and prerelease name themselves; every other
// value collapses to "other" and is never echoed.
func receiptMockClass(token string) string {
	switch token {
	case "dev", "prerelease":
		return token
	default:
		return "other"
	}
}

// receiptCallbackClass accepts exactly the scenario's named callback label.
// A similar name ("builds", "buil", anything else) collapses to "other" and
// is never echoed, so a near-miss marker cannot masquerade as the real one.
func receiptCallbackClass(token string) string {
	if token == receiptCallbackName {
		return token
	}
	return "other"
}

// renderMarkerClass reports absent (no stdout evidence), unattributed (the
// marker's text ran as stdout but never at its emitting job/step), the
// single class, or conflict (distinct classes) for one marker's collected
// evidence.
func renderMarkerClass(classes map[string]bool, unattributed bool) string {
	switch {
	case len(classes) == 0 && unattributed:
		return receiptUnattributedToken
	case len(classes) == 0:
		return receiptAbsentToken
	case len(classes) == 1:
		for class := range classes {
			return class
		}
	}
	return receiptConflictToken
}
