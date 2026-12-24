package harness

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// testingT is an interface that matches the subset of testing.T we use
type testingT interface {
	Errorf(format string, args ...interface{})
	Helper()
}

// WorkflowRunResult represents the result of a workflow run
type WorkflowRunResult struct {
	Jobs      map[string]string // job name -> conclusion (success/skipped/failure)
	Preflight *PreflightResult
}

// matchRequireLogs returns every wanted substring absent from logs, in the
// order given. All entries are required and their order is irrelevant: a
// receipt list proves a set of runtime markers, not a sequence. Each entry's
// commit aliases are expanded to the SHAs they recorded before matching, so
// a receipt can pin the exact revision a callback received.
func matchRequireLogs(logs string, want []string, ctx *ExecutionContext) []string {
	var missing []string
	for _, entry := range want {
		if ctx != nil {
			entry = ctx.ExpandRefs(entry)
		}
		if !strings.Contains(logs, entry) {
			missing = append(missing, entry)
		}
	}
	return missing
}

// PreflightResult mirrors the promote preflight output for assertion
type PreflightResult struct {
	HasBreaking bool
	CanProceed  bool
	SourceEnv   string
	TargetEnv   string
}

// AssertStateMatches validates environment state against expectations
func AssertStateMatches(t testingT, ctx *ExecutionContext, expected map[string]*StateExpect) {
	t.Helper()

	for env, expect := range expected {
		assertState(t, ctx, env, expect)
	}
}

// assertState validates a single environment state against expectations
func assertState(t testingT, ctx *ExecutionContext, env string, expect *StateExpect) {
	t.Helper()
	// A failed authoritative read left the context with no trustworthy rows:
	// evaluating the expectation now could only credit whatever a later
	// non-authoritative write happens to record. Fail the expectation instead
	// of letting absence or stale content satisfy it.
	if ctx.StateUnreadable() {
		t.Errorf("state[%s] not asserted: state read failed and no fresh state is available", env)
		return
	}
	actual := ctx.GetState(env)

	// Check if state should be wiped
	if expect.Wiped {
		if actual.SHA != "" || actual.Version != "" {
			t.Errorf("state[%s] expected to be wiped but has SHA=%s, Version=%s",
				env, actual.SHA, actual.Version)
		}
		return
	}

	// Check SHA (resolve commit references)
	if expect.SHA != "" {
		expectedSHA := ctx.ResolveSHA(expect.SHA)
		if expectedSHA == "" {
			expectedSHA = expect.SHA // Use as literal if not a reference
		}
		if actual.SHA != expectedSHA {
			t.Errorf("state[%s].sha expected %s, got %s",
				env, expectedSHA, actual.SHA)
		}
	}

	// Check version
	if expect.Version != "" && actual.Version != expect.Version {
		t.Errorf("state[%s].version expected %s, got %s",
			env, expect.Version, actual.Version)
	}

	// Check deploys
	for deployName, deployExpect := range expect.Deploys {
		actualDeploy := actual.Deploys[deployName]
		if actualDeploy == nil {
			t.Errorf("state[%s].deploys[%s] expected but not found",
				env, deployName)
			continue
		}
		if deployExpect.SHA != "" {
			expectedSHA := ctx.ResolveSHA(deployExpect.SHA)
			if expectedSHA == "" {
				expectedSHA = deployExpect.SHA
			}
			if actualDeploy.SHA != expectedSHA {
				t.Errorf("state[%s].deploys[%s].sha expected %s, got %s",
					env, deployName, expectedSHA, actualDeploy.SHA)
			}
		}
	}
	for _, msg := range buildMismatches(ctx, env, expect.Builds, actual.Builds) {
		t.Errorf("%s", msg)
	}
}

// AssertJobsRan validates job conclusions against expectations
func AssertJobsRan(t testingT, runResult *WorkflowRunResult, expected map[string]string) {
	t.Helper()

	if runResult == nil {
		t.Errorf("workflow run result is nil")
		return
	}

	for job, expectedConclusion := range expected {
		actualConclusion, ok := runResult.Jobs[job]
		if !ok {
			t.Errorf("job[%s] expected %s but job not found",
				job, expectedConclusion)
			continue
		}
		if actualConclusion != expectedConclusion {
			t.Errorf("job[%s] expected %s, got %s",
				job, expectedConclusion, actualConclusion)
		}
	}
}

// AssertTagsExist validates tag existence against expectations
func AssertTagsExist(t testingT, ctx *ExecutionContext, expected *TagsExpect) {
	t.Helper()

	if expected == nil {
		return
	}

	for _, tag := range expected.Exist {
		if !ctx.HasTag(tag) {
			t.Errorf("tag %s expected to exist but not found", tag)
		}
	}

	for _, tag := range expected.Deleted {
		if ctx.HasTag(tag) {
			t.Errorf("tag %s expected to be deleted but exists", tag)
		}
	}
}

// AssertReleases validates release state against expectations
func AssertReleases(t testingT, ctx *ExecutionContext, expected []ReleaseExpectStep) {
	t.Helper()

	for _, exp := range expected {
		release := ctx.GetRelease(exp.Tag)

		if exp.Deleted {
			if release != nil {
				t.Errorf("release %s expected to be deleted but exists", exp.Tag)
			}
			continue
		}

		if release == nil {
			t.Errorf("release %s expected but not found", exp.Tag)
			continue
		}

		// Check prerelease flag
		if exp.Prerelease != release.Prerelease {
			t.Errorf("release %s expected prerelease=%v, got %v",
				exp.Tag, exp.Prerelease, release.Prerelease)
		}

		// Check draft flag
		if exp.Draft != release.Draft {
			t.Errorf("release %s expected draft=%v, got %v",
				exp.Tag, exp.Draft, release.Draft)
		}

		// Check latest flag if specified
		if exp.Latest && !release.Latest {
			t.Errorf("release %s expected latest=true, got false", exp.Tag)
		}
	}
}

// AssertPreflight validates preflight outputs against expectations
func AssertPreflight(t testingT, runResult *WorkflowRunResult, expected *PreflightExpect) {
	t.Helper()

	if expected == nil {
		return
	}

	if runResult == nil || runResult.Preflight == nil {
		t.Errorf("preflight result is nil")
		return
	}

	actual := runResult.Preflight

	if expected.HasBreaking != actual.HasBreaking {
		t.Errorf("preflight expected has_breaking=%v, got %v",
			expected.HasBreaking, actual.HasBreaking)
	}

	if expected.CanProceed != actual.CanProceed {
		t.Errorf("preflight expected can_proceed=%v, got %v",
			expected.CanProceed, actual.CanProceed)
	}

	if expected.SourceEnv != "" && actual.SourceEnv != expected.SourceEnv {
		t.Errorf("preflight expected source_env=%s, got %s",
			expected.SourceEnv, actual.SourceEnv)
	}

	if expected.TargetEnv != "" && actual.TargetEnv != expected.TargetEnv {
		t.Errorf("preflight expected target_env=%s, got %s",
			expected.TargetEnv, actual.TargetEnv)
	}
}

// assertsSomething reports whether expect carries at least one real assertion.
// Component and Env are selectors: they choose which state leaf to read, and say
// nothing about what it must contain. Every other populated field constrains the
// state, including Wiped and Unchanged, whose truth is itself the assertion.
func (expect *StateExpect) assertsSomething() bool {
	return expect.SHA != "" ||
		expect.Version != "" ||
		expect.Wiped ||
		expect.Unchanged ||
		expect.Ref != "" ||
		expect.BaseSHA != "" ||
		expect.PreviousVersion != "" ||
		len(expect.Deploys) > 0 ||
		len(expect.Builds) > 0 ||
		len(expect.Patches) > 0 ||
		len(expect.PatchesContain) > 0 ||
		len(expect.PreviousContains) > 0 ||
		len(expect.Cleared) > 0
}

// AssertState validates environment state against expectations (used internally)
// Returns errors instead of failing test directly for more flexible error handling.
//
// preState carries the state as it stood before the step ran, which only the
// Unchanged comparison reads. Every state expectation flows through here so the
// guards below apply to all of them; routing Unchanged around this function left
// its branch of assertsSomething unreachable.
func AssertState(ctx *ExecutionContext, preState *ExecutionContext, env string, expect *StateExpect) []error {
	var errs []error

	// An expectation with no populated assertion field compares nothing against
	// nothing and always passes, so the step it belongs to is a no-op wearing the
	// shape of a check. Reject it rather than let it report green.
	if !expect.assertsSomething() {
		return []error{fmt.Errorf("state[%s] expectation asserts nothing: set at least one of sha, version, wiped, unchanged, deploys, builds, ref, base_sha, patches, patches_contain, previous_version, previous_contains, cleared (component and env only select which state to read)", env)}
	}

	// A failed authoritative read of the CURRENT state left the context with
	// no trustworthy rows: the cached content was dropped, so evaluating the
	// expectation now could only pass or fail by accident. Fail the
	// expectation instead — missing or unreadable data never satisfies a
	// state assertion. Every expectation reads the current context, so this
	// guard applies to all of them.
	if ctx.StateUnreadable() {
		return []error{fmt.Errorf("state[%s] not asserted: state read failed and no fresh state is available", env)}
	}

	// The pre-step snapshot is read only by the Unchanged comparison below,
	// so an unreadable PREVIOUS read vetoes exactly that comparison. The
	// runner clones one before every step, including steps whose assertions
	// never compare it: after an unreadable sync followed by a fresh
	// successful sync, the stale clone stays poisoned while the live context
	// holds fresh truth, and current-only expectations (wiped, version, ...)
	// must not be vetoed by data they never read.
	if expect.Unchanged && preState != nil && preState.StateUnreadable() {
		return []error{fmt.Errorf("state[%s] not asserted: previous state read failed and no pre-step snapshot is available", env)}
	}

	actual := ctx.GetState(env)

	// Check that the step left the env alone. This runs before the HasState guard
	// below because absence is a legitimate subject here: an env the scenario
	// never deployed to has no recorded state, and "still nothing" is exactly what
	// unchanged claims. It stays falsifiable because a step that wrongly writes
	// the env gives it state and breaks the comparison. What makes the env name
	// itself meaningful is the discovery-time check in validateStateEnvNames,
	// which no runtime rule here can substitute for.
	if expect.Unchanged {
		before := preState.GetState(env)
		if before.SHA != actual.SHA || before.Version != actual.Version {
			errs = append(errs, fmt.Errorf("state[%s] expected unchanged but changed from %s/%s to %s/%s",
				env, before.SHA, before.Version, actual.SHA, actual.Version))
			return errs
		}
		change := firstRecordChange("deploys", before.Deploys, actual.Deploys)
		if change == "" {
			change = firstRecordChange("builds", before.Builds, actual.Builds)
		}
		if change != "" {
			errs = append(errs, fmt.Errorf("state[%s] expected unchanged but %s", env, change))
		}
		return errs
	}

	// Check if state should be wiped
	if expect.Wiped {
		if actual.SHA != "" || actual.Version != "" {
			errs = append(errs, fmt.Errorf("state[%s] expected to be wiped but has SHA=%s, Version=%s",
				env, actual.SHA, actual.Version))
		}
		return errs
	}

	// Every remaining expectation is positive: it describes something the state
	// must hold. Reading an env the scenario never recorded yields a zero
	// EnvState, so a typo'd env name would be compared field by field against
	// empty values and quietly report on state nobody wrote. Absence is a valid
	// subject only for Wiped and Unchanged, both of which returned above.
	if !ctx.HasState(env) {
		return []error{fmt.Errorf("state[%s] has no recorded state, so this expectation cannot hold: check the env name, or use wiped to assert absence", env)}
	}

	// Check SHA (resolve commit references)
	if expect.SHA != "" {
		expectedSHA := ctx.ResolveSHA(expect.SHA)
		if expectedSHA == "" {
			expectedSHA = expect.SHA // Use as literal if not a reference
		}
		if actual.SHA != expectedSHA {
			errs = append(errs, fmt.Errorf("state[%s].sha expected %s, got %s",
				env, expectedSHA, actual.SHA))
		}
	}

	// Check version
	if expect.Version != "" && actual.Version != expect.Version {
		errs = append(errs, fmt.Errorf("state[%s].version expected %s, got %s",
			env, expect.Version, actual.Version))
	}

	// Check integration-branch ref (exact match).
	if expect.Ref != "" && actual.Ref != expect.Ref {
		errs = append(errs, fmt.Errorf("state[%s].ref expected %s, got %s",
			env, expect.Ref, actual.Ref))
	}

	// Check base SHA (resolve commit references, falling back to literal).
	if expect.BaseSHA != "" {
		expectedBase := ctx.ResolveSHA(expect.BaseSHA)
		if expectedBase == "" {
			expectedBase = expect.BaseSHA
		}
		if actual.BaseSHA != expectedBase {
			errs = append(errs, fmt.Errorf("state[%s].base_sha expected %s, got %s",
				env, expectedBase, actual.BaseSHA))
		}
	}

	// Check patches: every listed patch (resolved via reference, falling back to
	// literal) must be present in the recorded patches slice.
	for _, p := range expect.Patches {
		want := ctx.ResolveSHA(p)
		if want == "" {
			want = p
		}
		if !containsString(actual.Patches, want) {
			errs = append(errs, fmt.Errorf("state[%s].patches missing %s, got %v",
				env, want, actual.Patches))
		}
	}

	// Check patches_contain: each entry must match at least one recorded patch
	// by substring (no reference resolution).
	for _, frag := range expect.PatchesContain {
		if !anyContains(actual.Patches, frag) {
			errs = append(errs, fmt.Errorf("state[%s].patches has no entry containing %q, got %v",
				env, frag, actual.Patches))
		}
	}

	// Check pre-divergence version (exact match).
	if expect.PreviousVersion != "" && actual.PreviousVersion != expect.PreviousVersion {
		errs = append(errs, fmt.Errorf("state[%s].previous_version expected %s, got %s",
			env, expect.PreviousVersion, actual.PreviousVersion))
	}

	// Check previous_contains: each listed version must appear in the recorded
	// deploy-history ring, proving a later promotion carried the ring forward.
	for _, want := range expect.PreviousContains {
		if !containsString(actual.PreviousVersions, want) {
			errs = append(errs, fmt.Errorf("state[%s].previous has no entry with version %q, got %v",
				env, want, actual.PreviousVersions))
		}
	}

	// Check cleared divergence fields: each named field must read back empty.
	// Expresses the rejoin contract, which an empty expectation value alone
	// cannot assert (empty Ref/BaseSHA/Patches expectations are skipped above).
	for _, field := range expect.Cleared {
		switch field {
		case "ref":
			if actual.Ref != "" {
				errs = append(errs, fmt.Errorf("state[%s].ref expected cleared but got %s",
					env, actual.Ref))
			}
		case "base_sha":
			if actual.BaseSHA != "" {
				errs = append(errs, fmt.Errorf("state[%s].base_sha expected cleared but got %s",
					env, actual.BaseSHA))
			}
		case "patches":
			if len(actual.Patches) > 0 {
				errs = append(errs, fmt.Errorf("state[%s].patches expected cleared but got %v",
					env, actual.Patches))
			}
		default:
			errs = append(errs, fmt.Errorf("state[%s].cleared lists unsupported field %q (want ref|base_sha|patches)",
				env, field))
		}
	}

	// Check deploys
	for deployName, deployExpect := range expect.Deploys {
		actualDeploy := actual.Deploys[deployName]
		if actualDeploy == nil {
			errs = append(errs, fmt.Errorf("state[%s].deploys[%s] expected but not found",
				env, deployName))
			continue
		}
		if deployExpect.SHA != "" {
			expectedSHA := ctx.ResolveSHA(deployExpect.SHA)
			if expectedSHA == "" {
				expectedSHA = deployExpect.SHA
			}
			if actualDeploy.SHA != expectedSHA {
				errs = append(errs, fmt.Errorf("state[%s].deploys[%s].sha expected %s, got %s",
					env, deployName, expectedSHA, actualDeploy.SHA))
			}
		}
	}

	for _, msg := range buildMismatches(ctx, env, expect.Builds, actual.Builds) {
		errs = append(errs, errors.New(msg))
	}

	return errs
}

// firstRecordChange describes the first record, in name order, that was added,
// removed, or rewritten between two per-deploy or per-build maps. It returns ""
// when they match. Records compare as whole structs, so a field added to
// DeployState or BuildState is covered without a change here.
func firstRecordChange[T comparable](kind string, before, after map[string]*T) string {
	names := slices.Collect(maps.Keys(before))
	for name := range after {
		if _, ok := before[name]; !ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)

	for _, name := range names {
		was, now := before[name], after[name]
		switch {
		case was == nil && now == nil:
			continue
		case was == nil:
			return fmt.Sprintf("%s[%s] was added as %+v", kind, name, *now)
		case now == nil:
			return fmt.Sprintf("%s[%s] was removed, was %+v", kind, name, *was)
		case *was != *now:
			return fmt.Sprintf("%s[%s] changed from %+v to %+v", kind, name, *was, *now)
		}
	}
	return ""
}

// buildMismatches compares per-build expectations with the synced state and
// returns one message per mismatch. Both assertion paths share it.
func buildMismatches(ctx *ExecutionContext, env string, expected map[string]*BuildExpect, actual map[string]*BuildState) []string {
	var out []string
	for name, want := range expected {
		got := actual[name]
		if got == nil {
			out = append(out, fmt.Sprintf("state[%s].builds[%s] expected but not found", env, name))
			continue
		}
		if want.SHA != "" {
			wantSHA := ctx.ResolveSHA(want.SHA)
			if wantSHA == "" {
				wantSHA = want.SHA
			}
			if got.SHA != wantSHA {
				out = append(out, fmt.Sprintf("state[%s].builds[%s].sha expected %s, got %s", env, name, wantSHA, got.SHA))
			}
		}
		if want.ArtifactID != "" && got.ArtifactID != want.ArtifactID {
			out = append(out, fmt.Sprintf("state[%s].builds[%s].artifact_id expected %q, got %q", env, name, want.ArtifactID, got.ArtifactID))
		}
		if want.SuccessfulSHA != "" {
			// Resolve commit aliases exactly like the sha comparison above, so an
			// expectation written as commit2 matches the persisted hash while a
			// stale or mismatched marker still fails the comparison.
			wantSuccessful := ctx.ResolveSHA(want.SuccessfulSHA)
			if wantSuccessful == "" {
				wantSuccessful = want.SuccessfulSHA
			}
			if got.SuccessfulSHA != wantSuccessful {
				out = append(out, fmt.Sprintf("state[%s].builds[%s].successful_sha expected %q, got %q", env, name, wantSuccessful, got.SuccessfulSHA))
			}
		}
	}
	return out
}

// containsString reports whether s appears exactly in list.
func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// anyContains reports whether any element of list contains substr.
func anyContains(list []string, substr string) bool {
	for _, v := range list {
		if strings.Contains(v, substr) {
			return true
		}
	}
	return false
}

// AssertJobs validates job conclusions against expectations (used internally)
// Returns errors instead of failing test directly for more flexible error handling
func AssertJobs(actual map[string]string, expect map[string]string) []error {
	var errs []error

	for job, expectedConclusion := range expect {
		actualConclusion, ok := actual[job]
		if !ok {
			errs = append(errs, fmt.Errorf("job[%s] expected %s but job not found",
				job, expectedConclusion))
			continue
		}
		if actualConclusion != expectedConclusion {
			errs = append(errs, fmt.Errorf("job[%s] expected %s, got %s",
				job, expectedConclusion, actualConclusion))
		}
	}

	return errs
}

// AssertTags validates tag existence against expectations (used internally)
// Returns errors instead of failing test directly for more flexible error handling
func AssertTags(ctx *ExecutionContext, expect *TagsExpect) []error {
	var errs []error

	for _, tag := range expect.Exist {
		if !ctx.HasTag(tag) {
			errs = append(errs, fmt.Errorf("tag %s expected to exist but not found", tag))
		}
	}

	for _, tag := range expect.Deleted {
		if ctx.HasTag(tag) {
			errs = append(errs, fmt.Errorf("tag %s expected to be deleted but exists", tag))
		}
	}

	return errs
}

// AssertReleasesInternal validates release state against expectations (used internally)
// Returns errors instead of failing test directly for more flexible error handling
func AssertReleasesInternal(ctx *ExecutionContext, expect []ReleaseExpectStep) []error {
	var errs []error

	for _, exp := range expect {
		release := ctx.GetRelease(exp.Tag)

		if exp.Deleted {
			if release != nil {
				errs = append(errs, fmt.Errorf("release %s expected to be deleted but exists", exp.Tag))
			}
			continue
		}

		if release == nil {
			errs = append(errs, fmt.Errorf("release %s expected but not found", exp.Tag))
			continue
		}

		if exp.Prerelease != release.Prerelease {
			errs = append(errs, fmt.Errorf("release %s expected prerelease=%v, got %v",
				exp.Tag, exp.Prerelease, release.Prerelease))
		}

		if exp.Draft != release.Draft {
			errs = append(errs, fmt.Errorf("release %s expected draft=%v, got %v",
				exp.Tag, exp.Draft, release.Draft))
		}

		if exp.Latest && !release.Latest {
			errs = append(errs, fmt.Errorf("release %s expected latest=true, got false", exp.Tag))
		}
	}

	return errs
}

// AssertWorkflowExecution validates workflow execution against expectations
// Returns errors instead of failing test directly for more flexible error handling
func AssertWorkflowExecution(result *ExtendedWorkflowResult, expectJobs map[string]string) []error {
	var errs []error

	if result == nil {
		errs = append(errs, fmt.Errorf("workflow result is nil"))
		return errs
	}

	for jobName, expectedConclusion := range expectJobs {
		job := findJob(result.Jobs, jobName)
		if job == nil {
			// When act doesn't run a job (condition false), it's not in the output
			// Treat "not found" as equivalent to "skipped" when that's expected
			if expectedConclusion == "skipped" {
				continue // Not found = skipped, which is what we expect
			}
			errs = append(errs, fmt.Errorf("job %s expected %s but not found in result", jobName, expectedConclusion))
			continue
		}
		if job.Conclusion != expectedConclusion {
			errs = append(errs, fmt.Errorf("job %s expected conclusion=%s, got %s",
				jobName, expectedConclusion, job.Conclusion))
		}
	}

	return errs
}

// findJob looks up a job by name, handling act's job ID normalization
// Act sometimes strips prefixes like "build-" or "deploy-" from job IDs
func findJob(jobs map[string]*JobResultExtended, name string) *JobResultExtended {
	// Try exact match first
	if job, ok := jobs[name]; ok {
		return job
	}

	// Try stripping common prefixes (act normalizes these)
	prefixes := []string{"build-", "deploy-"}
	for _, prefix := range prefixes {
		if strings.HasPrefix(name, prefix) {
			stripped := strings.TrimPrefix(name, prefix)
			if job, ok := jobs[stripped]; ok {
				return job
			}
		}
	}

	return nil
}

// assertRollbackSource checks that the workflow logs contain the expected
// resolved-source marker emitted by the preflight "Report Resolved Source"
// step. The marker has the form "rollback resolved from <source>", where
// <source> is one of "state", "previous-ring", or "git-history".
//
// It is called from executeRollback when RollbackStep.ExpectSource is set, so
// scenarios can assert WHICH precedence path the resolver chose, not just the
// resulting SHA.
func assertRollbackSource(t testingT, logs string, wantSource string) error {
	t.Helper()
	marker := fmt.Sprintf("rollback resolved from %s", wantSource)
	if !strings.Contains(logs, marker) {
		t.Errorf("rollback logs did not contain resolved-source marker %q", marker)
		return fmt.Errorf("resolved-source marker %q not found in rollback logs", marker)
	}
	return nil
}
