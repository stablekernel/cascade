package harness

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/stretchr/testify/require"
)

// Fixture sources mirroring the committed shapes the paired run consumes: the
// pinned failing callback and the generated orchestration workflow that calls
// it (setup, build-app with a job-level reusable call under a real push
// trigger, finalize with the state writer and the final failure gate). The
// pinned spans are spliced in verbatim so the test caller is byte-identical,
// span-for-span, to what cascade emits for errors/build-retry-history.yaml.
const inlinePairTestCaller = `
name: Orchestrate CI/CD

on:
  push:
    branches: [main]
    paths:
      - 'src/**'
  workflow_dispatch:
    inputs:
      dry_run:
        description: 'Dry run mode'
        type: boolean
        default: false

concurrency:
  group: orchestrate-${{ github.ref }}
  cancel-in-progress: true

permissions:
  contents: read
  actions: read

jobs:
  setup:
    name: Setup
    runs-on: ubuntu-latest
    timeout-minutes: 30
    outputs:
      run_build_app: ${{ steps.setup.outputs.run_build_app }}
      head_sha: ${{ steps.setup.outputs.head_sha }}
      version: ${{ steps.setup.outputs.version }}
      previous_tag: ${{ steps.setup.outputs.previous_tag }}
      changelog_base_sha: ${{ steps.setup.outputs.changelog_base_sha }}
      base_build_app: ${{ steps.setup.outputs.base_build_app }}
    steps:
      - uses: actions/checkout@v7
` + buildRetryPinnedBuildJob + `    name: Finalize
    needs: [setup, build-app]
    if: always() && needs.setup.result == 'success'
    runs-on: ubuntu-latest
    timeout-minutes: 30
    permissions:
      contents: write
    steps:
      - uses: actions/checkout@v7
        with:
          fetch-depth: 0
      - name: Update Manifest
        run: echo manifest
` + buildRetryPinnedFailureGateStep + `        run: |
          echo "One or more critical callbacks failed or were cancelled"
          exit 1
`

// topLevelJob extracts one top-level job's source lines (from the `  id:` key
// to the next key at indentation <= 2) so tests can assert byte-for-byte
// preservation of untouched jobs.
func topLevelJob(t *testing.T, workflow, jobID string) string {
	t.Helper()
	lines := strings.Split(workflow, "\n")
	start := -1
	for i, line := range lines {
		if line == "  "+jobID+":" {
			start = i
			break
		}
	}
	require.NotEqual(t, -1, start, "job %s not found in workflow", jobID)
	for i := start + 1; i < len(lines); i++ {
		line := lines[i]
		if strings.TrimSpace(line) == "" {
			continue
		}
		if len(line)-len(strings.TrimLeft(line, " ")) <= 2 {
			return strings.Join(lines[start:i], "\n")
		}
	}
	return strings.Join(lines[start:], "\n")
}

// TestInlinePair_PinnedLiteralsAreConsistent ties the three pinned literals
// together: the inline replacement's job body is byte-identical to the pinned
// callback's own job body, and the pinned build-app job block ends with the
// pinned call span. The substitution therefore replays exactly the bytes the
// runtime equality checks demand.
func TestInlinePair_PinnedLiteralsAreConsistent(t *testing.T) {
	const appJobKey = "jobs:\n  app:\n"
	require.True(t, strings.Contains(buildRetryPinnedCallback, appJobKey),
		"the pinned callback must declare exactly the app job")
	callbackBody := strings.SplitN(buildRetryPinnedCallback, appJobKey, 2)[1]
	require.Equal(t, buildRetryPinnedCalleeBody, callbackBody,
		"the inline replacement's job body must be byte-identical to the pinned callback's body")
	require.True(t, strings.HasSuffix(buildRetryPinnedBuildJob, buildRetryPinnedCallSpan+"\n  finalize:\n"),
		"the pinned build-app job block must run through its terminator to the finalize key")
	require.Equal(t,
		"    env:\n      cascade_input_sha: ${{ needs.setup.outputs.head_sha }}\n      cascade_input_dry_run: ${{ github.event.inputs.dry_run == 'true' }}\n"+buildRetryPinnedCalleeBody,
		buildRetryPinnedInlineSpan,
		"the inline replacement must be the env binding prefix plus the callee body")
	// The marker is never whole in any emitted source: it is assembled at
	// runtime through the prefix variable.
	require.NotContains(t, buildRetryPinnedCalleeBody, buildRetryMarker)
}

// TestInlinePair_SubstitutionSplicesOnlyTheCallSpan proves the substitution
// moves exactly the pinned uses/with span: setup and finalize survive
// byte-for-byte, the build-app job is the original with exactly that span
// replaced, the if condition is preserved, and the marker is never whole in
// the emitted source.
func TestInlinePair_SubstitutionSplicesOnlyTheCallSpan(t *testing.T) {
	localized, err := inlineBuildRetryCallback([]byte(inlinePairTestCaller), []byte(buildRetryPinnedCallback))
	require.NoError(t, err)

	out := string(localized)
	require.NotContains(t, out, "uses: ./.github/workflows/build.yaml")
	require.Contains(t, out, buildRetryPinnedInlineSpan)
	require.Contains(t, out, `cascade_input_sha: ${{ needs.setup.outputs.head_sha }}`)
	require.Contains(t, out, `cascade_input_dry_run: ${{ github.event.inputs.dry_run == 'true' }}`)
	require.NotContains(t, out, buildRetryMarker)

	require.Equal(t, topLevelJob(t, inlinePairTestCaller, "setup"), topLevelJob(t, out, "setup"))
	require.Equal(t, topLevelJob(t, inlinePairTestCaller, "finalize"), topLevelJob(t, out, "finalize"))

	origBuild := topLevelJob(t, inlinePairTestCaller, "build-app")
	require.Equal(t, strings.Replace(origBuild, buildRetryPinnedCallSpan, buildRetryPinnedInlineSpan, 1),
		topLevelJob(t, out, "build-app"))
	require.Contains(t, out, "needs.setup.outputs.run_build_app == 'true'")
}

// TestInlinePair_DriftIsRefused is the targeted mutant set for the pinned
// substitution: any byte-level drift in the callback, the emitted call block,
// the bindings, the permissions or the gates is a refusal, never an
// adaptation.
func TestInlinePair_DriftIsRefused(t *testing.T) {
	cases := []struct {
		name   string
		callee string
		caller string
	}{
		{
			name:   "callback exit code drift (exit 17 instead of exit 1)",
			callee: strings.Replace(buildRetryPinnedCallback, "exit 1", "exit 17", 1),
			caller: inlinePairTestCaller,
		},
		{
			name:   "callback marker echoed whole instead of runtime assembly",
			callee: strings.Replace(buildRetryPinnedCallback, `echo "$prefix: failing callback executed"`, `echo "`+buildRetryMarker+`"`, 1),
			caller: inlinePairTestCaller,
		},
		{
			name:   "callback comment drift",
			callee: strings.Replace(buildRetryPinnedCallback, "# step in the act stream.", "# step in the act stream!", 1),
			caller: inlinePairTestCaller,
		},
		{
			name:   "caller binds a different input expression",
			callee: buildRetryPinnedCallback,
			caller: strings.Replace(inlinePairTestCaller, "sha: ${{ needs.setup.outputs.head_sha }}", "sha: ${{ github.sha }}", 1),
		},
		{
			name:   "caller adds an extra with: input",
			callee: buildRetryPinnedCallback,
			caller: strings.Replace(inlinePairTestCaller, "dry_run: ${{ github.event.inputs.dry_run == 'true' }}", "dry_run: ${{ github.event.inputs.dry_run == 'true' }}\n      environment: dev", 1),
		},
		{
			name:   "workflow permissions drift",
			callee: buildRetryPinnedCallback,
			caller: strings.Replace(inlinePairTestCaller, "permissions:\n  contents: read\n  actions: read", "permissions:\n  contents: write\n  actions: read", 1),
		},
		{
			name:   "finalize state-write permission drift",
			callee: buildRetryPinnedCallback,
			caller: strings.Replace(inlinePairTestCaller, "    permissions:\n      contents: write", "    permissions:\n      contents: read", 1),
		},
		{
			name:   "finalize gate drift",
			callee: buildRetryPinnedCallback,
			caller: strings.Replace(inlinePairTestCaller, "if: always() && needs.setup.result == 'success'", "if: always()", 1),
		},
		{
			name:   "failure gate step drift",
			callee: buildRetryPinnedCallback,
			caller: strings.Replace(inlinePairTestCaller, "if: contains(fromJSON('[\"failure\", \"cancelled\"]'), needs.build-app.result)", "if: ${{ failure }}", 1),
		},
		{
			name:   "call span terminator drift (extra with: input after dry_run)",
			callee: buildRetryPinnedCallback,
			caller: strings.Replace(inlinePairTestCaller, "dry_run: ${{ github.event.inputs.dry_run == 'true' }}\n", "dry_run: ${{ github.event.inputs.dry_run == 'true' }}\n      environment: dev\n", 1),
		},
		{
			name:   "call span blank-line terminator removed",
			callee: buildRetryPinnedCallback,
			caller: strings.Replace(inlinePairTestCaller, "'true' }}\n\n  finalize:", "'true' }}\n  finalize:", 1),
		},
		{
			name:   "duplicate call span",
			callee: buildRetryPinnedCallback,
			caller: strings.Replace(inlinePairTestCaller, buildRetryPinnedCallSpan, buildRetryPinnedCallSpan+buildRetryPinnedCallSpan, 1),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := inlineBuildRetryCallback([]byte(tc.caller), []byte(tc.callee))
			require.Error(t, err, "the substitution must refuse this drift, not adapt it")
		})
	}
}

// TestActWorkDir proves the act working-directory selection: empty keeps the
// historical /tmp/repo clone, an explicit fixed root is honored verbatim.
func TestActWorkDir(t *testing.T) {
	require.Equal(t, "/tmp/repo", actWorkDir(""))
	require.Equal(t, "/tmp/pair-act", actWorkDir("/tmp/pair-act"))
}

// inlinePairRedControl mirrors the act 0.2.99 short-circuit shape of the
// registered fixture's control arm: the reusable build-app call failed and the
// finalize job never started, so the failed run shows no state write.
func inlinePairRedControl() *ExtendedWorkflowResult {
	return &ExtendedWorkflowResult{
		Conclusion: "failure",
		Jobs: map[string]*JobResultExtended{
			"setup": {Name: "Setup", Conclusion: "success"},
			"build-app": {Name: "Build (app)", Conclusion: "failure", Steps: []*StepResult{
				{Name: "failing build callback", Conclusion: "failure"},
			}},
		},
		Logs: "some output\n" + buildRetryMarker + "\nmore output",
	}
}

// inlinePairGreenInlineArm mirrors the paired arm's expected observed outcome:
// the localized inline run reaches finalize, whose writer step commits state
// and whose gate step then fails the run.
func inlinePairGreenInlineArm() *ExtendedWorkflowResult {
	return &ExtendedWorkflowResult{
		Conclusion: "failure",
		Jobs: map[string]*JobResultExtended{
			"setup": {Name: "Setup", Conclusion: "success"},
			"build-app": {Name: "Build (app)", Conclusion: "failure", Steps: []*StepResult{
				{Name: "failing build callback", Conclusion: "failure"},
			}},
			"finalize": {Name: "Finalize", Conclusion: "failure", Steps: []*StepResult{
				{Name: "Update Manifest", Conclusion: "success"},
				{Name: "Check for Failures", Conclusion: "failure"},
			}},
		},
		Logs: "output\n" + buildRetryMarker + "\n",
	}
}

// TestInlinePair_ControlRedStillProducesBothArms proves the pair is
// independent of the control's assertion outcome: with the control arm red in
// exactly the known short-circuit shape (build failed, no finalize, no state
// write), both arms still yield full observation receipts, and the paired
// arm's stage receipts pass against a genuine green observation of the same
// fixture. Nothing is skipped and nothing is invented.
func TestInlinePair_ControlRedStillProducesBothArms(t *testing.T) {
	controlReceipts := pairControlReceipts(inlinePairRedControl())
	require.NotEmpty(t, controlReceipts)
	require.Zero(t, pairReceiptFailures(controlReceipts),
		"a red control in the known short-circuit shape satisfies its own receipts")

	stageReceipts := pairInlineStageReceipts(inlinePairGreenInlineArm(), orchestrateInput{event: "push", sha: "abc123"}, "push", "abc123")
	require.NotEmpty(t, stageReceipts)
	require.Zero(t, pairReceiptFailures(stageReceipts), "the paired arm's green observation must satisfy the same contracts")
}

// TestInlinePair_UntouchedFinalizationIsHonored proves a control arm whose
// reusable form reached a successful finalize is reported as its own evidence
// and relaxes only the short-circuit tip pin — the control-tip receipt stays
// green on both branches and the source pin holds exactly while
// short-circuited.
func TestInlinePair_UntouchedFinalizationIsHonored(t *testing.T) {
	sourceSHA := "abc123"
	// Short-circuited control: the control tip must stay pinned at the source
	// commit.
	shortCircuit := pairOriginState{
		PrereleaseSHA:     sourceSHA,
		PrereleaseVersion: "v1.0.0-rc.0",
		SetupVersion:      "v1.0.0-rc.0",
		HasBuildLeaf:      false,
		Tip:               "def456",
		FetchedTip:        "def456",
		ParentCount:       1,
		FirstParent:       sourceSHA,
		SourceSHA:         sourceSHA,
		ChangedFiles:      ".github/manifest.yaml",
		ControlTipBefore:  sourceSHA,
		ControlTipAfter:   sourceSHA,
	}
	for _, rc := range pairOriginReceipts(shortCircuit) {
		require.True(t, rc.ok, "short-circuit receipt %q must pass: got=%q want=%q", rc.name, rc.got, rc.want)
	}

	// Untouched successful finalization: the control writer advanced the tip
	// BEFORE the pair started, so before and after agree on the advanced tip,
	// and the short-circuit pin is honored instead of failing.
	finalized := shortCircuit
	finalized.ControlFinalized = true
	finalized.ControlTipBefore = "advanced-by-successful-writer"
	finalized.ControlTipAfter = "advanced-by-successful-writer"
	for _, rc := range pairOriginReceipts(finalized) {
		require.True(t, rc.ok, "untouched-finalization receipt %q must pass: got=%q want=%q", rc.name, rc.got, rc.want)
	}

	// But a moved control tip with NO successful finalization is still a
	// failure: an unexplained control write cannot hide behind the honor path.
	moved := shortCircuit
	moved.ControlTipBefore = "moved-unexplained"
	moved.ControlTipAfter = "moved-unexplained"
	var failed []string
	for _, rc := range pairOriginReceipts(moved) {
		if !rc.ok {
			failed = append(failed, rc.name)
		}
	}
	require.Contains(t, failed, "control tip stays at the source commit while short-circuited")
}

// TestInlinePair_NeverPermitsFalseGreen proves the receipts fail on every
// degenerate observation, including the ones a false-green reading would want
// to excuse: a finalize job that never ran, a writer step that did not
// succeed, a gate step that passed, a missing marker, a mismatched input
// binding, and an isolated origin that did not record exactly the attempt.
func TestInlinePair_NeverPermitsFalseGreen(t *testing.T) {
	sourceSHA := "abc123"
	okInput := orchestrateInput{event: "push", sha: sourceSHA}

	failStage := func(name string, result *ExtendedWorkflowResult, input orchestrateInput) {
		t.Helper()
		receipts := pairInlineStageReceipts(result, input, "push", sourceSHA)
		var failed []string
		for _, rc := range receipts {
			if !rc.ok {
				failed = append(failed, rc.name)
			}
		}
		require.NotEmpty(t, failed, "observation %q must fail at least one receipt", name)
		require.Contains(t, failed, name, "observation %q must fail its own receipt", name)
	}

	failStage("finalize job observed and failed (localized inline arm ran)",
		func() *ExtendedWorkflowResult {
			r := inlinePairGreenInlineArm()
			delete(r.Jobs, "finalize")
			return r
		}(), okInput)
	failStage("Update Manifest writer step success",
		func() *ExtendedWorkflowResult {
			r := inlinePairGreenInlineArm()
			r.Jobs["finalize"].Steps[0].Conclusion = "failure"
			return r
		}(), okInput)
	failStage("Check for Failures gate step failure",
		func() *ExtendedWorkflowResult {
			r := inlinePairGreenInlineArm()
			r.Jobs["finalize"].Steps[1].Conclusion = "success"
			return r
		}(), okInput)
	failStage("build-app job failure",
		func() *ExtendedWorkflowResult {
			r := inlinePairGreenInlineArm()
			r.Jobs[buildRetryCallJobID].Conclusion = "skipped"
			return r
		}(), okInput)
	failStage("runtime marker in inline logs",
		func() *ExtendedWorkflowResult {
			r := inlinePairGreenInlineArm()
			r.Logs = "no marker here"
			return r
		}(), okInput)
	failStage("same source SHA as the control run", inlinePairGreenInlineArm(),
		orchestrateInput{event: "push", sha: "other"})
	// The event binding receipt fails on its own name.
	{
		receipts := pairInlineStageReceipts(inlinePairGreenInlineArm(), orchestrateInput{event: "workflow_dispatch", sha: sourceSHA}, "push", sourceSHA)
		var failed []string
		for _, rc := range receipts {
			if !rc.ok {
				failed = append(failed, rc.name)
			}
		}
		require.Contains(t, failed, "same event as the control run")
	}

	failOrigin := func(name string, mutate func(*pairOriginState)) {
		t.Helper()
		st := pairOriginState{
			PrereleaseSHA:     sourceSHA,
			PrereleaseVersion: "v1.0.0-rc.0",
			SetupVersion:      "v1.0.0-rc.0",
			HasBuildLeaf:      false,
			Tip:               "def456",
			FetchedTip:        "def456",
			ParentCount:       1,
			FirstParent:       sourceSHA,
			SourceSHA:         sourceSHA,
			ChangedFiles:      ".github/manifest.yaml",
			ControlTipBefore:  sourceSHA,
			ControlTipAfter:   sourceSHA,
		}
		mutate(&st)
		receipts := pairOriginReceipts(st)
		var failed []string
		for _, rc := range receipts {
			if !rc.ok {
				failed = append(failed, rc.name)
			}
		}
		require.Contains(t, failed, name, "origin observation must fail its own receipt")
	}
	failOrigin("prerelease sha is the attempted source commit", func(st *pairOriginState) { st.PrereleaseSHA = "other" })
	failOrigin("prerelease version matches the exact CLI setup on the identical commit", func(st *pairOriginState) { st.PrereleaseVersion = "v9.9.9-rc.9" })
	failOrigin("prerelease version matches the exact CLI setup on the identical commit", func(st *pairOriginState) { st.SetupVersion = "" })
	failOrigin("no per-build success leaf", func(st *pairOriginState) { st.HasBuildLeaf = true })
	failOrigin("fetched pair tip equals the recorded tip", func(st *pairOriginState) { st.FetchedTip = "stale" })
	failOrigin("fetched pair tip equals the recorded tip", func(st *pairOriginState) { st.FetchedTip = "" })
	failOrigin("tip is the sole child of the source commit", func(st *pairOriginState) { st.FirstParent = "grandchild-parent" })
	failOrigin("tip is the sole child of the source commit", func(st *pairOriginState) { st.ParentCount = 2; st.FirstParent = sourceSHA })
	failOrigin("state commit touches only the manifest", func(st *pairOriginState) { st.ChangedFiles = ".github/manifest.yaml,README.md" })
	failOrigin("state commit touches only the manifest", func(st *pairOriginState) { st.ChangedFiles = "" })
	failOrigin("control origin untouched by the paired run", func(st *pairOriginState) { st.ControlTipAfter = "moved" })
	failOrigin("control tip stays at the source commit while short-circuited", func(st *pairOriginState) { st.ControlTipBefore = "moved" })
}

// TestInlinePair_WriterAndGateReceiptsAreUnconditional proves the writer and
// gate step receipts are recorded even when finalize is entirely absent — a
// missing job can never silently drop their checks.
func TestInlinePair_WriterAndGateReceiptsAreUnconditional(t *testing.T) {
	receipts := pairInlineStageReceipts(&ExtendedWorkflowResult{Jobs: map[string]*JobResultExtended{}}, orchestrateInput{}, "push", "abc123")
	names := make([]string, 0, len(receipts))
	for _, rc := range receipts {
		names = append(names, rc.name)
	}
	require.Contains(t, names, "Update Manifest writer step success")
	require.Contains(t, names, "Check for Failures gate step failure")
	require.Contains(t, names, "finalize job observed and failed (localized inline arm ran)")
	require.Positive(t, pairReceiptFailures(receipts))
}

// TestInlinePair_RegistrationIsExactlyTheFixtureStep pins the single
// registration so the pairing can only ever fire for the one fixture step,
// and proves a silently skipped pair is impossible for it: registered steps
// without infrastructure are diagnostic failures, not quiet passes.
func TestInlinePair_RegistrationIsExactlyTheFixtureStep(t *testing.T) {
	registered, ok := lookupInlinePairCase("errors/build-retry-history.yaml", "First orchestrate: build fails, state still records the attempt")
	require.True(t, ok)
	require.Equal(t, "commit1", registered.CommitRef)

	_, ok = lookupInlinePairCase("errors/build-retry-history.yaml", "Re-dispatch after the failed run's state commit: the build must RE-RUN")
	require.False(t, ok, "only the first failing run is registered")
	_, ok = lookupInlinePairCase("other-scenario.yaml", "First orchestrate: build fails, state still records the attempt")
	require.False(t, ok, "only the registered scenario path is registered")

	// A registered step without act/gitea infrastructure must fail loudly:
	// a silently skipped pair would be a false green.
	r := &Runner{t: t, scenarioSourcePath: "errors/build-retry-history.yaml"}
	err := r.runInlinePair(t.Context(), &Step{
		Name:   "First orchestrate: build fails, state still records the attempt",
		Action: "orchestrate",
	}, Config{})
	require.Error(t, err, "a registered fixture step must never skip silently")
	require.Contains(t, err.Error(), "refusing to skip silently")

	// An unregistered step on the same runner is untouched: no machinery fires.
	r2 := &Runner{t: t, scenarioSourcePath: "other-scenario.yaml"}
	require.NoError(t, r2.runInlinePair(t.Context(), &Step{Name: "anything", Action: "orchestrate"}, Config{}))
}

// TestInlinePair_AssertionAndPairFailuresSurfaceIndependently proves the
// scheduler reports BOTH failures when the expected control state assertion
// and the pair diagnostic both fail: neither the known-failing state assertion
// nor a seed/localization error may hide the other.
func TestInlinePair_AssertionAndPairFailuresSurfaceIndependently(t *testing.T) {
	scenario := &MultiStepScenario{
		Name:       "combined failure",
		SourcePath: "errors/build-retry-history.yaml",
		Config:     Config{TrunkBranch: "main"},
		Steps: []Step{{
			Name:   inlinePairCaseBuildRetry.StepName,
			Action: "orchestrate",
			Expect: &StepExpect{Jobs: map[string]string{buildRetryCallJobID: "failure"}},
		}},
	}
	// A detached *testing.T receives the harness's own t.Errorf reporting: the
	// runner logs each failure class independently and marks the sink failed.
	// The assertions below inspect the RETURNED error, which must name both
	// failure classes, and the sink, which must have received both reports.
	sink := &testing.T{}
	r := &Runner{t: sink, ctx: NewExecutionContext(), scenarioSourcePath: scenario.SourcePath}
	// A control result contradicting the scenario's expectation makes the
	// assertion fail; nil harness makes the pair fail. Both must surface.
	r.lastWorkflowResult = &ExtendedWorkflowResult{
		Conclusion: "success",
		Jobs:       map[string]*JobResultExtended{buildRetryCallJobID: {Name: "Build (app)", Conclusion: "success"}},
	}
	err := r.Run(t.Context(), scenario)
	require.Error(t, err)
	require.Contains(t, err.Error(), "assertions failed")
	require.Contains(t, err.Error(), "inline-callback pair failed")
	require.True(t, sink.Failed(), "both failures must be reported to the runner's test log")
}

// TestInlinePair_SetupVersionFromJSON proves the version extractor reads the
// exact CLI setup's JSON payload out of the merged capture (the CLI logs on
// stderr, pretty JSON on stdout) and reads every degenerate payload as empty —
// an unparseable or versionless capture must fail red, never yield an
// invented version.
func TestInlinePair_SetupVersionFromJSON(t *testing.T) {
	require.Equal(t, "v0.1.0-rc.0", setupVersionFromJSON("{\n  \"head_sha\": \"abc123\",\n  \"version\": \"v0.1.0-rc.0\"\n}\n"))
	// Merged log noise around the JSON payload does not hide the version.
	require.Equal(t, "v0.1.0-rc.0", setupVersionFromJSON("INFO Orchestrate Setup\nINFO Version: v0.1.0-rc.0\n{\n  \"version\": \"v0.1.0-rc.0\"\n}\n"))
	require.Equal(t, "", setupVersionFromJSON(""), "an empty capture must read as no version")
	require.Equal(t, "", setupVersionFromJSON("no json here"), "a braceless capture must read as no version")
	require.Equal(t, "", setupVersionFromJSON("{\"head_sha\": \"abc123\"}"), "a versionless payload must read as no version")
	require.Equal(t, "", setupVersionFromJSON("{broken"), "an unparseable payload must read as no version")
}

// TestInlinePair_GateBooleansFromCapture proves the working-directory gate
// reads the in-container origin comparison as a boolean: raw and demuxed
// framed captures both yield origin-ok=true, a mismatched or missing line
// never reads true, and the non-secret head/ref stay comparable. The raw
// origin URL never crosses the capture, so a credential-redacted side cannot
// fail the comparison.
func TestInlinePair_GateBooleansFromCapture(t *testing.T) {
	raw := "origin-ok=true\nhead=abc123\nref=main\n"
	require.Equal(t, "true", keyFromGateOutput(raw, "origin-ok"))
	require.Equal(t, "abc123", keyFromGateOutput(raw, "head"))
	require.Equal(t, "main", keyFromGateOutput(raw, "ref"))

	// A framed (non-TTY) capture, after the same demultiplexing the runner
	// applies, still yields the boolean and the non-secret values.
	var framedRaw bytes.Buffer
	for _, chunk := range strings.SplitAfter(raw, "\n") {
		if chunk == "" {
			continue
		}
		framedRaw.Write(frameDockerStream(t, stdcopy.Stdout, chunk))
	}
	framed, err := readDemuxedStream(&framedRaw)
	require.NoError(t, err)
	require.Equal(t, "true", keyFromGateOutput(framed, "origin-ok"))
	require.Equal(t, "abc123", keyFromGateOutput(framed, "head"))

	// Mismatch and absence read as not-true, never as a pass.
	require.Equal(t, "false", keyFromGateOutput("origin-ok=false\n", "origin-ok"))
	require.Equal(t, "", keyFromGateOutput("head=abc123\n", "origin-ok"))
}

// TestInlinePair_OriginGateByteContract exercises the actual gate producer —
// real Git against disposable file-only repositories — with the shared
// expectation bytes and the shared gate script the paired run stages and
// executes. `git remote get-url origin` prints the URL plus exactly one LF
// terminator (credentials included), so the shared expectation bytes must
// carry exactly that terminator: the matching origin reads true, a wrong
// origin and every malformed terminator (missing, doubled) read false, and
// the raw URL and its credential never cross the gate's output.
func TestInlinePair_OriginGateByteContract(t *testing.T) {
	pairURL := "http://fixture-user:fixture-secret@example.invalid/org/cascade-pair.git"

	// seed builds one disposable file-only working repository whose origin
	// remote is remoteURL, stages the given expectation bytes for the shared
	// gate script, and returns the gate's parsed observation. Every command
	// is a fixed argv with parameterized paths — no shell composition.
	seed := func(t *testing.T, remoteURL string, expectation []byte) map[string]string {
		t.Helper()
		dir := t.TempDir()
		workDir, expectationPath := filepath.Join(dir, "work"), filepath.Join(dir, "expected-origin")
		require.NoError(t, os.WriteFile(expectationPath, expectation, 0o600))
		git := func(args ...string) []byte {
			t.Helper()
			out, err := exec.Command("git", args...).CombinedOutput()
			require.NoError(t, err, "git %v failed: %s", args, out)
			return out
		}
		git("init", "-q", "-b", "main", workDir)
		git("-C", workDir, "remote", "add", "origin", remoteURL)
		git("-C", workDir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
			"commit", "-q", "--allow-empty", "--no-gpg-sign", "-m", "seed")

		// The shared gate script runs from its own disposable file with the
		// same positional parameters the paired run passes: identical bytes,
		// no shell string composition anywhere in the test.
		gatePath := filepath.Join(dir, "gate.sh")
		require.NoError(t, os.WriteFile(gatePath, []byte("#!/bin/sh\n"+inlineOriginGateScript), 0o700))
		gate, err := exec.Command(gatePath, workDir, expectationPath).CombinedOutput()
		require.NoError(t, err, "gate script failed: %s", gate)
		observation := map[string]string{
			"origin-ok": keyFromGateOutput(string(gate), "origin-ok"),
			"head":      keyFromGateOutput(string(gate), "head"),
			"ref":       keyFromGateOutput(string(gate), "ref"),
			"raw":       string(gate),
		}
		require.NotContains(t, observation["raw"], pairURL,
			"the gate output must never emit the raw origin URL")
		require.NotContains(t, observation["raw"], "fixture-secret",
			"the gate output must never emit the synthetic credential")
		return observation
	}

	// The shared expectation bytes are the URL plus exactly one LF terminator.
	expectation := inlineOriginExpectation(pairURL)
	require.Equal(t, pairURL+"\n", string(expectation))

	// Matching origin (nonempty synthetic credential included): true, with
	// the seeded head and trunk bound to the same non-secret values.
	matching := seed(t, pairURL, expectation)
	require.Equal(t, "true", matching["origin-ok"])
	require.Equal(t, "main", matching["ref"])
	require.Regexp(t, `^[0-9a-f]{40}$`, matching["head"])

	// Wrong origin: false.
	require.Equal(t, "false", seed(t, "http://fixture-user:fixture-secret@example.invalid/org/other.git", expectation)["origin-ok"])

	// Malformed terminators: the URL without the LF git prints (the defect
	// this gate was shipped with) and with a doubled terminator both read
	// false — a missing or extra byte is a mismatch, never a pass.
	require.Equal(t, "false", seed(t, pairURL, []byte(pairURL))["origin-ok"])
	require.Equal(t, "false", seed(t, pairURL, append(append([]byte{}, expectation...), '\n'))["origin-ok"])
}
