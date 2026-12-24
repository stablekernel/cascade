package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	tcexec "github.com/testcontainers/testcontainers-go/exec"
	"gopkg.in/yaml.v3"
)

// This file implements the paired inline-callback diagnostic for exactly one
// registered fixture step. Under act 0.2.99 a failure inside a nested
// reusable workflow short-circuits the planner: the finalize job never starts,
// so a failed control run shows no Update Manifest step and no state write,
// and the stage ordering the fixture wants to observe (setup, callback, state
// write, final failure check) is not visible at all. The paired arm
// re-executes the same committed orchestration workflow from a fixed temporary
// copy outside the tracked tree, with the single reusable call replaced by the
// callee's own job body, so the same stages run in one plan and produce
// per-stage receipts on an isolated repository whose history the control run
// never touches.
//
// The control scenario keeps its untouched reusable call and its own
// assertions, including its known-failing state assertion; the paired arm is
// additive evidence, never a substitute, and never a fallback that softens a
// control failure. The arm is scheduled for the registered step before that
// step's assertions are evaluated and independent of their outcome, so a red
// control still produces both arms' observations.
//
// The transformation is NOT a converter: it is an exact fixture-specific
// substitution. The committed callback must equal one pinned byte literal, and
// the committed caller must contain the one pinned emitted call block (and the
// pinned permissions and finalize-gate context) exactly once. Any other
// difference — a rewritten callback, a rebound input, a changed permission, a
// moved gate — is a refusal, never an adaptation. The only bytes that change
// are the pinned uses/with span, replaced by the pinned inline job body.

// inlinePairCase registers the one fixture step that runs a paired inline
// callback. SourcePath is the discovery-relative scenario path, StepName the
// exact step name, and CommitRef the execution-context commit reference the
// paired run must execute at (the same source HEAD and initial state the
// control run used, on an independent repository).
type inlinePairCase struct {
	SourcePath string
	StepName   string
	CommitRef  string
}

// inlinePairCaseBuildRetry is the single registration. It is deliberately a
// fixture-specific mapping, not a registry: an unregistered scenario or step
// never pays for this machinery, and the pairing never fires automatically on
// a failure.
var inlinePairCaseBuildRetry = inlinePairCase{
	SourcePath: "errors/build-retry-history.yaml",
	StepName:   "First orchestrate: build fails, state still records the attempt",
	CommitRef:  "commit1",
}

// lookupInlinePairCase resolves the one registered fixture step. It returns
// false for everything else.
func lookupInlinePairCase(sourcePath, stepName string) (inlinePairCase, bool) {
	if inlinePairCaseBuildRetry.SourcePath == sourcePath && inlinePairCaseBuildRetry.StepName == stepName {
		return inlinePairCaseBuildRetry, true
	}
	return inlinePairCase{}, false
}

// orchestrateInput binds the event, workflow path and source SHA a control
// orchestrate run executed under.
type orchestrateInput struct {
	event    string
	workflow string
	sha      string
}

// Marker requirements for the registered fixture. The marker is
// runtime-assembled through a prefix variable, so only the step's real stdout
// ever carries the whole literal: act's script echo cannot satisfy a log
// assertion, and a grep of the emitted source would stay green even if the
// step were replaced.
const (
	buildRetryMarker       = "cascade-e2e-build-retry: failing callback executed"
	buildRetryMarkerPrefix = `prefix="cascade-e2e-build-retry"`
	buildRetryMarkerEcho   = `echo "$prefix: failing callback executed"`
	buildRetryExitOne      = "exit 1"
	buildRetryCallJobID    = "build-app"
	buildRetryStepName     = "failing build callback"
)

// buildRetryPinnedCallback is the exact committed content of
// .github/workflows/build.yaml at the fixture's source commit (scenario step
// 1 of errors/build-retry-history.yaml). The paired arm refuses to run if the
// committed callback differs by a single byte.
const buildRetryPinnedCallback = `name: build
on:
  workflow_call:
    inputs:
      environment:
        required: false
        type: string
      sha:
        required: false
        type: string
      # Declared to match the harness's generic pre-generation stub
      # (harness.go): the generator forwards dry_run when the callee
      # declares it. The body ignores it; the build fails regardless.
      dry_run:
        required: false
        type: boolean
jobs:
  app:
    runs-on: ubuntu-latest
    steps:
      # Named so the failed run's log line is attributable to this
      # step in the act stream.
      - name: failing build callback
        # Runtime-assembled marker: the literal is never whole in
        # the script text, so act's script echo cannot satisfy an
        # expect_log assertion — only the step's real stdout can.
        run: |
          prefix="cascade-e2e-build-retry"
          echo "$prefix: failing callback executed"
          exit 1
`

// buildRetryPinnedCalleeBody is the callback's jobs.app body, byte-identical
// to the tail of buildRetryPinnedCallback after "  app:". It is the job body
// the inline arm runs; keeping it as its own literal (tied to the pinned
// callback by TestInlinePair_PinnedLiteralsAreConsistent) means the
// substitution replays exactly the bytes the equality check demands.
const buildRetryPinnedCalleeBody = `    runs-on: ubuntu-latest
    steps:
      # Named so the failed run's log line is attributable to this
      # step in the act stream.
      - name: failing build callback
        # Runtime-assembled marker: the literal is never whole in
        # the script text, so act's script echo cannot satisfy an
        # expect_log assertion — only the step's real stdout can.
        run: |
          prefix="cascade-e2e-build-retry"
          echo "$prefix: failing callback executed"
          exit 1
`

// buildRetryPinnedCallSpan is the exact emitted reusable-call span in the
// generated orchestrate workflow for THIS scenario (a real push trigger, not
// the dispatch-only rehearsal): the callback path, and the with: bindings the
// generator emits for the callee's declared inputs. The committed caller must
// contain it exactly once.
const buildRetryPinnedCallSpan = `    uses: ./.github/workflows/build.yaml
    with:
      sha: ${{ needs.setup.outputs.head_sha }}
      dry_run: ${{ github.event.inputs.dry_run == 'true' }}
`

// buildRetryPinnedBuildJob pins the call job's whole shape THROUGH its
// terminator (the blank line and the next job key): id, display name, needs,
// gate condition, the call span and the fact that nothing else follows it
// inside the job. An extra with: binding, a moved block or a duplicate span
// breaks this pin, so the substitution refuses.
const buildRetryPinnedBuildJob = `  build-app:
    name: Build (app)
    needs: [setup]
    if: |
      needs.setup.outputs.run_build_app == 'true'
` + buildRetryPinnedCallSpan + `
  finalize:
`

// buildRetryPinnedWorkflowPermissions and buildRetryPinnedFinalizeGate pin the
// caller's permissions and the finalize job's framing: the state-write
// permission grant, the finalize job's id/name/needs/if, and the final failure
// gate step's own if. A generator change to any of them is a refusal, not a
// silent acceptance.
const buildRetryPinnedWorkflowPermissions = `permissions:
  contents: read
  actions: read
`

const buildRetryPinnedFinalizePermissions = `    permissions:
      contents: write
`

const buildRetryPinnedFinalizeGate = `  finalize:
    name: Finalize
    needs: [setup, build-app]
    if: always() && needs.setup.result == 'success'
`

const buildRetryPinnedFailureGateStep = `      - name: Check for Failures
        if: contains(fromJSON('["failure", "cancelled"]'), needs.build-app.result)
`

// buildRetryPinnedInlineSpan is the exact replacement for the pinned call
// span: job-level env entries carrying the caller's with: expressions
// verbatim (the callee body is verified to read none of them — they document
// the binding the reusable call would have had), then the callee's job body
// verbatim.
const buildRetryPinnedInlineSpan = `    env:
      cascade_input_sha: ${{ needs.setup.outputs.head_sha }}
      cascade_input_dry_run: ${{ github.event.inputs.dry_run == 'true' }}
` + buildRetryPinnedCalleeBody

// inlineBuildRetryCallback performs the pinned substitution on the committed
// orchestration workflow. It refuses unless:
//   - the committed callback equals buildRetryPinnedCallback byte-for-byte;
//   - each pinned span (call block, call job framing, permissions, finalize
//     framing, failure gate) appears in the committed caller exactly once.
//
// The replacement touches only the pinned call span. There is no schema, no
// parser and no fallback: a drifted caller or callee is a refusal.
func inlineBuildRetryCallback(workflow, callee []byte) ([]byte, error) {
	if !bytes.Equal(callee, []byte(buildRetryPinnedCallback)) {
		return nil, fmt.Errorf("committed build callback differs from the pinned fixture bytes; refusing to inline")
	}
	src := string(workflow)
	pins := []struct{ name, text string }{
		{"call span", buildRetryPinnedCallSpan},
		{"build-app job block", buildRetryPinnedBuildJob},
		{"workflow permissions", buildRetryPinnedWorkflowPermissions},
		{"finalize permissions", buildRetryPinnedFinalizePermissions},
		{"finalize gate", buildRetryPinnedFinalizeGate},
		{"failure gate step", buildRetryPinnedFailureGateStep},
	}
	for _, pin := range pins {
		if n := strings.Count(src, pin.text); n != 1 {
			return nil, fmt.Errorf("pinned %s matched %d times in the committed orchestration workflow (want exactly 1); refusing to inline", pin.name, n)
		}
	}
	return []byte(strings.Replace(src, buildRetryPinnedCallSpan, buildRetryPinnedInlineSpan, 1)), nil
}

// readPrereleaseState extracts the aggregate prerelease row and the per-build
// leaves from a persisted manifest. It reads only what the receipts assert and
// never writes.
func readPrereleaseState(manifest string) (sha, version string, hasAppLeaf bool, err error) {
	var doc struct {
		Ci struct {
			State struct {
				Prerelease struct {
					SHA     string `yaml:"sha"`
					Version string `yaml:"version"`
					Builds  map[string]struct {
						SHA           string `yaml:"sha"`
						SuccessfulSHA string `yaml:"successful_sha"`
					} `yaml:"builds"`
				} `yaml:"prerelease"`
			} `yaml:"state"`
		} `yaml:"ci"`
	}
	if err := yaml.Unmarshal([]byte(manifest), &doc); err != nil {
		return "", "", false, fmt.Errorf("unmarshal: %w", err)
	}
	_, hasAppLeaf = doc.Ci.State.Prerelease.Builds["app"]
	return doc.Ci.State.Prerelease.SHA, doc.Ci.State.Prerelease.Version, hasAppLeaf, nil
}

// execBuffered runs a command inside the act runner container and returns its
// combined output, demultiplexed with the same reader the workflow runner uses
// (a TTY-less exec frames every chunk with Docker's 8-byte stream header, so
// framed output would corrupt anything parsed downstream). Output echoed on
// failure is redacted against the Gitea admin password so clone/push
// diagnostics never carry credentials into test logs. Read errors propagate.
func (r *Runner) execBuffered(ctx context.Context, cmd []string) (string, int, error) {
	exitCode, reader, err := r.harness.act.Container().Exec(ctx, cmd, tcexec.Multiplexed())
	if err != nil {
		return "", exitCode, err
	}
	out, err := readDemuxedStream(reader)
	if err != nil {
		return "", exitCode, fmt.Errorf("reading command output: %w", err)
	}
	return strings.ReplaceAll(out, AdminPassword, "***"), exitCode, nil
}

// runInlinePair executes the paired inline-callback arm for the one registered
// fixture step. It is scheduled by Runner.Run after the control step's
// callbacks have executed and BEFORE that step's assertions are evaluated, and
// it runs unconditionally: the fixture's known-failing state assertion must
// not prevent the paired diagnostics from running. It runs on an isolated
// repository seeded from the same commit the control ran at, so the control's
// origin never sees an intervening write and never receives a push from the
// paired arm. Both arms' receipts are recorded; a receipt failure fails the
// scenario after the original assertions have been evaluated — the pair
// asserts real contracts and is never a fallback that softens a control
// failure.
func (r *Runner) runInlinePair(ctx context.Context, step *Step, config Config) error {
	registered, ok := lookupInlinePairCase(r.scenarioSourcePath, step.Name)
	if !ok || step.Action != "orchestrate" {
		return nil
	}
	// A registered fixture step may never skip silently: missing
	// infrastructure, an unresolved commit reference or a missing control
	// result is a diagnostic failure, not a quiet pass.
	if r.harness == nil || r.harness.act == nil || r.harness.gitea == nil || r.harness.repo == nil {
		return fmt.Errorf("inline-callback pair: registered step %q has no act/gitea infrastructure; refusing to skip silently", step.Name)
	}

	sha := r.ctx.ResolveSHA(registered.CommitRef)
	if sha == "" {
		return fmt.Errorf("inline-callback pair: commit reference %q is unresolved; the control run must have recorded it", registered.CommitRef)
	}

	// Control-arm receipt: what the untouched reusable call produced under
	// this act version, captured before the paired run replaces the stored
	// result. Under act 0.2.99 a nested reusable failure short-circuits the
	// planner, so a missing finalize entry here is the expected engine
	// artifact the paired arm exists to contrast — not a control defect.
	control := r.lastWorkflowResult
	if control == nil {
		return fmt.Errorf("inline-callback pair: no stored control result for step %q", step.Name)
	}
	controlReceipts := pairControlReceipts(control)
	r.t.Logf("  inline-pair receipt: control-arm act=%s jobs=%d", control.Conclusion, len(control.Jobs))
	for name, job := range control.Jobs {
		r.t.Logf("  inline-pair receipt: control-arm job %s=%s", name, job.Conclusion)
	}

	// Honor an actual successful untouched finalization: if the control run's
	// reusable form DID reach finalize and its writer step succeeded, the
	// engine did not short-circuit. That evidence is recorded separately (it
	// is the harness's own hosted observation of the full stage ordering), and
	// the control-tip receipt below stops pinning the source commit, because a
	// successful writer legitimately advances the control origin.
	controlFinalize := control.Jobs["finalize"]
	controlFinalized := controlFinalize != nil && stepConclusion(controlFinalize, "Update Manifest") == "success"
	if controlFinalized {
		r.t.Logf("  inline-pair receipt: control-arm finalize succeeded untouched (writer=%s gate=%s): reusable form did not short-circuit; inline arm is contrast evidence only",
			stepConclusion(controlFinalize, "Update Manifest"), stepConclusion(controlFinalize, "Check for Failures"))
	}

	branch := config.TrunkBranch
	if branch == "" {
		branch = "main"
	}
	controlTipBefore, err := r.harness.gitea.GetBranchSHA(ctx, r.harness.repo, branch)
	if err != nil {
		return fmt.Errorf("inline-callback pair: reading control origin tip before the paired run: %w", err)
	}

	// A fresh, initially EMPTY origin: an ordinary push of the control's exact
	// source commit is its first fast-forward, with no force, no reset and no
	// independent auto-initialized root to collide with.
	pairRepo, err := r.harness.gitea.CreateRepoEmpty(ctx, r.harness.repo.Name+"-inline")
	if err != nil {
		return fmt.Errorf("inline-callback pair: creating isolated repository: %w", err)
	}
	external := strings.TrimPrefix(strings.TrimPrefix(r.harness.act.GiteaURL(), "http://"), "https://")
	srcURL := fmt.Sprintf("http://%s:%s@%s/%s/%s.git", AdminUsername, AdminPassword, external, AdminUsername, r.harness.repo.Name)
	pairURL := fmt.Sprintf("http://%s:%s@%s/%s/%s.git", AdminUsername, AdminPassword, external, AdminUsername, pairRepo.Name)

	// Seed the isolated repository with the control run's exact source commit
	// and stage a fresh clone of THAT origin as the act working directory, so
	// every checkout and every `git fetch/push origin` inside the job
	// containers resolves to the isolated repository — a -W workflow copy alone
	// does not redirect act's git operations. The workflow copy for -W is
	// staged outside the tracked tree so the state write's `git add
	// "$MANIFEST_FILE"` can never pick it up. The control repository is never
	// reset and never pushed to: the push below targets the fresh, empty pair
	// repository only.
	// The push and the post-run fetch must use one named remote. Pushing by
	// URL creates no remote entry in pair-src — only the clone's origin
	// exists — so the later `git fetch pair` would fail on a missing remote.
	// Registering pair before the seed push makes the ordinary push and the
	// ordinary fetch address the same remote by name.
	seedScript := fmt.Sprintf(`set -e
rm -rf /tmp/pair-src /tmp/pair-act /tmp/pair-ww /tmp/pair-verify
git clone -q %[1]s /tmp/pair-src
cd /tmp/pair-src
git checkout -q %[2]s
git remote add pair %[3]s
git push -q pair HEAD:refs/heads/%[4]s
git clone -q %[3]s /tmp/pair-act
cd /tmp/pair-act
git checkout -q %[4]s
git branch master 2>/dev/null || true
git clone -q %[3]s /tmp/pair-verify
mkdir -p /tmp/pair-ww
cp -a /tmp/pair-src/.github /tmp/pair-ww/.github
`, srcURL, sha, pairURL, branch)
	if _, exitCode, err := r.execBuffered(ctx, []string{"bash", "-c", seedScript}); err != nil || exitCode != 0 {
		return fmt.Errorf("inline-callback pair: seeding isolated repository (exit %d): %w", exitCode, err)
	}
	defer func() {
		_, _, _ = r.execBuffered(ctx, []string{"bash", "-c", "rm -rf /tmp/pair-src /tmp/pair-act /tmp/pair-ww /tmp/pair-verify /tmp/pair-expected-origin"})
	}()

	orchestrateYAML, exitCode, err := r.execBuffered(ctx, []string{"bash", "-c",
		fmt.Sprintf("cd /tmp/pair-src && git show %s:.github/workflows/orchestrate.yaml", sha)})
	if err != nil || exitCode != 0 {
		return fmt.Errorf("inline-callback pair: reading committed orchestrate workflow (exit %d): %w", exitCode, err)
	}
	calleeYAML, exitCode, err := r.execBuffered(ctx, []string{"bash", "-c",
		fmt.Sprintf("cd /tmp/pair-src && git show %s:.github/workflows/build.yaml", sha)})
	if err != nil || exitCode != 0 {
		return fmt.Errorf("inline-callback pair: reading committed build callback (exit %d): %w", exitCode, err)
	}

	// The pinned substitution validates the committed caller and callee shapes
	// by construction and refuses any drift.
	localized, err := inlineBuildRetryCallback([]byte(orchestrateYAML), []byte(calleeYAML))
	if err != nil {
		return fmt.Errorf("inline-callback pair: localization refused: %w", err)
	}
	if err := r.harness.act.Container().CopyToContainer(ctx, localized, "/tmp/pair-ww/.github/workflows/orchestrate.yaml", 0o644); err != nil {
		return fmt.Errorf("inline-callback pair: staging localized workflow copy: %w", err)
	}

	// Gate the actual act working directory before any run: its origin remote
	// must be the isolated repository, its HEAD the seeded source commit, and
	// its checked-out branch the trunk. The origin comparison runs INSIDE the
	// container against the raw URL — byte-compared against a staged
	// expectation file — because the harness's own capture is credential-
	// redacted: with a nonempty secret the redacted capture could never match
	// the raw expectation on exactly one side. The staged expectation is the
	// URL plus exactly one LF terminator, the byte shape `git remote get-url
	// origin` prints; a missing or extra terminator is a mismatch, never a
	// pass. The raw URL is never emitted; only the boolean and the non-secret
	// head/ref cross the output stream.
	if err := r.harness.act.Container().CopyToContainer(ctx, inlineOriginExpectation(pairURL), "/tmp/pair-expected-origin", 0o600); err != nil {
		return fmt.Errorf("inline-callback pair: staging the expected origin for the gate: %w", err)
	}
	gateOut, exitCode, err := r.execBuffered(ctx, []string{"bash", "-c", inlineOriginGateScript, "inline-pair-gate", "/tmp/pair-act", "/tmp/pair-expected-origin"})
	if err != nil || exitCode != 0 {
		return fmt.Errorf("inline-callback pair: gating act working directory (exit %d): %w", exitCode, err)
	}
	originIsPair := keyFromGateOutput(gateOut, "origin-ok") == "true"
	gotHead := keyFromGateOutput(gateOut, "head")
	gotRef := keyFromGateOutput(gateOut, "ref")
	if !originIsPair || gotHead != sha || gotRef != branch {
		return fmt.Errorf("inline-callback pair: act working directory gate refused (origin-is-pair=%t head-is-source=%t ref-is-trunk=%t); refusing to run",
			originIsPair, gotHead == sha, gotRef == branch)
	}
	r.t.Logf("  inline-pair gate: act cwd verified (origin=isolated repository, head=%s, ref=%s)", gotHead, gotRef)

	// Independent version source: the exact CLI setup on the identical commit.
	// The harness parser does not capture the workflow's step outputs, and the
	// control run's prerelease state is legitimately absent (the control
	// short-circuits before any state write), so the version binding uses the
	// same setup code path the workflow itself runs — cascade orchestrate
	// setup on a scratch clone pinned at the same source commit — observed
	// through its JSON output. A probe that cannot run is a diagnostic
	// failure, never an invented version: the red proof stays red.
	setupJSON, exitCode, err := r.execBuffered(ctx, []string{"bash", "-c",
		"cd /tmp/pair-verify && /usr/local/bin/cascade orchestrate setup --config .github/manifest.yaml --json"})
	if err != nil || exitCode != 0 {
		return fmt.Errorf("inline-callback pair: exact CLI setup on the identical commit failed (exit %d): %w", exitCode, err)
	}
	expectedVersion := setupVersionFromJSON(setupJSON)
	if expectedVersion == "" {
		return fmt.Errorf("inline-callback pair: exact CLI setup on the identical commit reported no version (captured %q); refusing to bind the persisted version to an invented value", setupJSON)
	}

	// Same-input binding: the paired run executes under the same event and the
	// same source SHA as the control run, pointed at the isolated repository.
	event := "push"
	if step.Orchestrate != nil && step.Orchestrate.Event != "" {
		event = step.Orchestrate.Event
	}
	result, err := r.harness.act.RunWorkflowFromRepo(ctx, RunOpts{
		WorkflowPath: "/tmp/pair-ww/.github/workflows/orchestrate.yaml",
		Event:        event,
		RepoPath:     "/tmp/pair-act",
		Env: map[string]string{
			"GITHUB_SHA":        sha,
			"GITHUB_REF":        fmt.Sprintf("refs/heads/%s", branch),
			"GITHUB_REPOSITORY": fmt.Sprintf("%s/%s", AdminUsername, pairRepo.Name),
		},
	})
	if err != nil {
		return fmt.Errorf("inline-callback pair: running localized workflow: %w", err)
	}

	// Version receipt: both arms ran in the same act container against the
	// same CLI copy, so one version pair binds both receipts.
	r.t.Logf("  inline-pair receipt: versions act=%s commit=%s repo=%s branch=%s",
		r.actVersion(), sha, pairRepo.Name, branch)

	stageReceipts := pairInlineStageReceipts(result, r.lastOrchestrateInput, event, sha)

	// Origin receipts from the isolated repository, read fresh: pin the API
	// tip to a fresh git fetch of the pair origin, require it to be the sole
	// child of the seeded source commit touching only the manifest, and bind
	// the persisted SHA and version to the values this run actually recorded.
	tip, err := r.harness.gitea.GetBranchSHA(ctx, pairRepo, branch)
	if err != nil {
		return fmt.Errorf("inline-callback pair: reading isolated repository tip: %w", err)
	}
	fetchScript := fmt.Sprintf(`set -e
cd /tmp/pair-src
git fetch -q pair %[1]s
echo fetched-tip=$(git rev-parse FETCH_HEAD)
echo parents=$(git rev-list --parents -n 1 FETCH_HEAD)
echo changed=$(git diff --name-only %[2]s..FETCH_HEAD | paste -sd, -)
`, branch, sha)
	fetchOut, exitCode, err := r.execBuffered(ctx, []string{"bash", "-c", fetchScript})
	if err != nil || exitCode != 0 {
		return fmt.Errorf("inline-callback pair: fetching isolated origin tip (exit %d): %w", exitCode, err)
	}
	fetchedTip := keyFromGateOutput(fetchOut, "fetched-tip")
	parents := strings.Fields(strings.TrimPrefix(keyFromGateOutput(fetchOut, "parents"), fetchedTip))
	changedFiles := strings.TrimPrefix(keyFromGateOutput(fetchOut, "changed"), "")

	// Read the persisted manifest directly at the verified immutable child
	// commit, never through the API's view of main: the API read trails the
	// push (documented lag) and returns whatever main holds at call time, so
	// a lagging or advanced read could masquerade as a state defect. The
	// fetch above pinned fetchedTip; git show reads exactly that tree.
	if fetchedTip == "" {
		return fmt.Errorf("inline-callback pair: fetched isolated origin tip is empty; refusing to read the manifest from an unverified commit")
	}
	manifest, exitCode, err := r.execBuffered(ctx, []string{"bash", "-c",
		fmt.Sprintf("cd /tmp/pair-src && git show %s:.github/manifest.yaml", fetchedTip)})
	if err != nil || exitCode != 0 {
		return fmt.Errorf("inline-callback pair: reading persisted manifest at the fetched tip (exit %d): %w", exitCode, err)
	}
	prereleaseSHA, version, hasAppLeaf, err := readPrereleaseState(manifest)
	if err != nil {
		return fmt.Errorf("inline-callback pair: persisted manifest: %w", err)
	}

	controlTipAfter, err := r.harness.gitea.GetBranchSHA(ctx, r.harness.repo, branch)
	if err != nil {
		return fmt.Errorf("inline-callback pair: reading control origin tip after the paired run: %w", err)
	}

	originReceipts := pairOriginReceipts(pairOriginState{
		PrereleaseSHA:     prereleaseSHA,
		PrereleaseVersion: version,
		SetupVersion:      expectedVersion,
		HasBuildLeaf:      hasAppLeaf,
		Tip:               tip,
		FetchedTip:        fetchedTip,
		ParentCount:       len(parents),
		FirstParent:       firstOf(parents),
		SourceSHA:         sha,
		ChangedFiles:      changedFiles,
		ControlTipBefore:  controlTipBefore,
		ControlTipAfter:   controlTipAfter,
		ControlFinalized:  controlFinalized,
	})

	for _, rc := range controlReceipts {
		r.t.Logf("  inline-pair receipt: control-arm %s: got=%q want=%q [%s]", rc.name, rc.got, rc.want, pairVerdict(rc))
	}
	for _, rc := range stageReceipts {
		r.t.Logf("  inline-pair receipt: inline-arm %s: got=%q want=%q [%s]", rc.name, rc.got, rc.want, pairVerdict(rc))
	}
	for _, rc := range originReceipts {
		r.t.Logf("  inline-pair receipt: origin %s: got=%q want=%q [%s]", rc.name, rc.got, rc.want, pairVerdict(rc))
	}
	r.t.Logf("  inline-pair receipt: origin prerelease version=%s", version)

	failed := pairReceiptFailures(controlReceipts) + pairReceiptFailures(stageReceipts) + pairReceiptFailures(originReceipts)
	total := len(controlReceipts) + len(stageReceipts) + len(originReceipts)
	if failed > 0 {
		r.t.Logf("  inline-pair verdict: FAIL (%d of %d receipts failed)", failed, total)
		return fmt.Errorf("inline-callback pair: %d receipt(s) failed for step %q", failed, step.Name)
	}
	r.t.Logf("  inline-pair verdict: pass (%d receipts)", total)
	return nil
}

// inlineOriginExpectation returns the exact bytes the origin gate stages for
// one raw origin URL: the URL with exactly one trailing LF terminator — the
// byte shape `git remote get-url origin` prints, credentials included. The
// pinned container copy writes the staged bytes verbatim, so the gate's cmp
// is byte-exact on both sides; a missing or extra terminator is a mismatch,
// never a pass.
func inlineOriginExpectation(originURL string) []byte {
	return append([]byte(originURL), '\n')
}

// inlineOriginGateScript is the origin gate the paired arm runs inside the
// container: it byte-compares the working directory's raw origin URL against
// the staged expectation and prints the boolean plus the non-secret head and
// ref. The raw URL is never emitted; only the boolean and the non-secret
// head/ref cross the output stream. It is a fixed byte literal taking the
// working directory and the expectation path as positional parameters, so
// the lasting regression exercises the identical script bytes against
// disposable file-only Git repositories.
const inlineOriginGateScript = `cd "$1"
git remote get-url origin | cmp -s - "$2" && echo origin-ok=true || echo origin-ok=false
echo head=$(git rev-parse HEAD)
echo ref=$(git rev-parse --abbrev-ref HEAD)
`

// keyFromGateOutput reads one "key=value" line from a demultiplexed exec
// capture. Missing keys read as empty, so a caller comparing against a
// non-empty expectation fails on absence instead of panicking.
func keyFromGateOutput(out, key string) string {
	for _, line := range strings.Split(out, "\n") {
		if prefix := key + "="; strings.HasPrefix(strings.TrimSpace(line), prefix) {
			return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), prefix))
		}
	}
	return ""
}

// setupVersionFromJSON extracts the version field from the exact CLI setup's
// JSON output (the SetupResult envelope). The capture merges the CLI's stderr
// logs with its stdout JSON, so the payload is located between the outermost
// braces; an unparseable or versionless payload reads as empty so the caller
// fails red instead of binding to an invented value.
func setupVersionFromJSON(payload string) string {
	start := strings.Index(payload, "{")
	end := strings.LastIndex(payload, "}")
	if start < 0 || end <= start {
		return ""
	}
	var result struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal([]byte(payload[start:end+1]), &result); err != nil {
		return ""
	}
	return result.Version
}

func firstOf(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

// pairReceipt is one recorded observation from either arm: what was expected,
// what was observed, and whether they agree.
type pairReceipt struct {
	name string
	ok   bool
	got  string
	want string
}

func pairVerdict(rc pairReceipt) string {
	if rc.ok {
		return "ok"
	}
	return "FAIL"
}

func pairReceiptFailures(receipts []pairReceipt) int {
	n := 0
	for _, rc := range receipts {
		if !rc.ok {
			n++
		}
	}
	return n
}

// pairControlReceipts records the control arm's real contracts: the reusable
// call ran and its build-app job failed, and the callback's runtime marker
// reached the control arm's real stdout.
func pairControlReceipts(control *ExtendedWorkflowResult) []pairReceipt {
	build := control.Jobs[buildRetryCallJobID]
	return []pairReceipt{
		{"build-app job failure", build != nil && build.Conclusion == "failure", jobConclusion(build), "failure"},
		{"runtime marker in control logs", strings.Contains(control.Logs, buildRetryMarker), markerLogged(control.Logs), buildRetryMarker},
	}
}

// pairInlineStageReceipts records the paired arm's per-stage contracts.
// Finalize being observed at all is load-bearing: under the known engine
// short-circuit the reusable form cannot reach finalize, so an observed,
// failing finalize with its writer and gate steps is the proof the localized
// inline arm actually ran. Every receipt is recorded unconditionally — a
// missing job or step is a failure, never a silently dropped check.
func pairInlineStageReceipts(result *ExtendedWorkflowResult, controlInput orchestrateInput, pairEvent, sourceSHA string) []pairReceipt {
	setup := result.Jobs["setup"]
	build := result.Jobs[buildRetryCallJobID]
	finalize := result.Jobs["finalize"]
	return []pairReceipt{
		{"same source SHA as the control run", controlInput.sha == sourceSHA, controlInput.sha, sourceSHA},
		{"same event as the control run", controlInput.event == pairEvent, controlInput.event, pairEvent},
		{"setup job success", setup != nil && setup.Conclusion == "success", jobConclusion(setup), "success"},
		{"build-app job failure", build != nil && build.Conclusion == "failure", jobConclusion(build), "failure"},
		{"finalize job observed and failed (localized inline arm ran)", finalize != nil && finalize.Conclusion == "failure", jobConclusion(finalize), "failure"},
		{"Update Manifest writer step success", stepConclusion(finalize, "Update Manifest") == "success", stepConclusion(finalize, "Update Manifest"), "success"},
		{"Check for Failures gate step failure", stepConclusion(finalize, "Check for Failures") == "failure", stepConclusion(finalize, "Check for Failures"), "failure"},
		{"runtime marker in inline logs", strings.Contains(result.Logs, buildRetryMarker), markerLogged(result.Logs), buildRetryMarker},
	}
}

// pairOriginState is what the isolated repository showed after the paired run,
// together with the independent setup observation the version receipt binds
// against.
type pairOriginState struct {
	PrereleaseSHA     string
	PrereleaseVersion string
	SetupVersion      string
	HasBuildLeaf      bool
	Tip               string
	FetchedTip        string
	ParentCount       int
	FirstParent       string
	SourceSHA         string
	ChangedFiles      string
	ControlTipBefore  string
	ControlTipAfter   string
	ControlFinalized  bool
}

// pairOriginReceipts records the isolated repository's persisted outcome: the
// attempt record advanced (SHA bound to the attempted source commit, version
// bound to the exact CLI setup's independently observed version on the
// identical commit), no per-build success leaf was written, the state commit
// is the sole child of the seeded source commit touching only the manifest,
// and the control origin was left untouched — pinned at the source commit
// while the control run short-circuited before its own finalize.
func pairOriginReceipts(st pairOriginState) []pairReceipt {
	return []pairReceipt{
		{"prerelease sha is the attempted source commit", st.PrereleaseSHA == st.SourceSHA, st.PrereleaseSHA, st.SourceSHA},
		{"prerelease version matches the exact CLI setup on the identical commit", st.SetupVersion != "" && st.PrereleaseVersion == st.SetupVersion, st.PrereleaseVersion, st.SetupVersion},
		{"no per-build success leaf", !st.HasBuildLeaf, fmt.Sprintf("%v", st.HasBuildLeaf), "false"},
		{"fetched pair tip equals the recorded tip", st.FetchedTip != "" && st.FetchedTip == st.Tip, st.FetchedTip, st.Tip},
		{"tip is the sole child of the source commit", st.ParentCount == 1 && st.FirstParent == st.SourceSHA, fmt.Sprintf("%d parents, first=%s", st.ParentCount, st.FirstParent), fmt.Sprintf("1 parent, first=%s", st.SourceSHA)},
		{"state commit touches only the manifest", st.ChangedFiles == ".github/manifest.yaml", st.ChangedFiles, ".github/manifest.yaml"},
		{"control origin untouched by the paired run", st.ControlTipBefore != "" && st.ControlTipBefore == st.ControlTipAfter, st.ControlTipBefore + " -> " + st.ControlTipAfter, "unchanged"},
		{"control tip stays at the source commit while short-circuited", st.ControlFinalized || st.ControlTipBefore == st.SourceSHA, controlTipGot(st), "source commit (or a successful untouched finalization)"},
	}
}

func controlTipGot(st pairOriginState) string {
	if st.ControlFinalized {
		return st.ControlTipAfter + " (control finalized successfully)"
	}
	return st.ControlTipBefore
}

func jobConclusion(job *JobResultExtended) string {
	if job == nil {
		return "<absent>"
	}
	return job.Conclusion
}

func stepConclusion(job *JobResultExtended, stepName string) string {
	if job == nil {
		return "<absent>"
	}
	for _, s := range job.Steps {
		if s.Name == stepName {
			return s.Conclusion
		}
	}
	return "<not observed>"
}

func markerLogged(logs string) string {
	if strings.Contains(logs, buildRetryMarker) {
		return buildRetryMarker
	}
	return "<absent>"
}
