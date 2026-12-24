package generate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/stablekernel/cascade/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// The generated cross-repo caller jobs are checked here against an
// independently pinned snapshot of what the callee actually declares, not
// against the generator's own model (crossRepoInputs): the model and the
// emitted with: block are written by the same package, so they can drift
// together and a contract check that trusts the model proves nothing. GitHub
// rejects the whole run at startup when a call passes an input the callee does
// not declare or omits one the callee requires, which is how the 12-07
// v1.2.0-rc.0 primary lane failed after #711 and why #715 changed the emission
// (issue #718).
//
// Pinned contract citation: stablekernel/cascade-example-artifact-a,
// .github/workflows/build-shared.yaml @ ce9d8b383eb6a7bc275d4f73bc157d41053d8916
// (git blob b832ff254d631b3c095f4be31436f0a1494eb93b). The embedded fixture
// below mirrors that snapshot's declared workflow_call input surface, the only
// part the comparison consumes. If the pinned snapshot moves, re-derive the
// fixture from the new revision and update the citation; do not point the
// fixture at a live ref.
//
// Scope: this is the modeled-compatibility slice of issue #718 only. It proves
// the emitted call matches the pinned contract offline; it cannot observe a
// live GitHub run, merge-group candidate, or snapshot freshness, and it does
// not close the issue.

const (
	// wiredSharedlibCallee is the cross-repo reference the fixture manifest
	// wires. The @main ref moves; the pinned artifact is the snapshot cited
	// above, so the contract fixture must be re-derived from a new snapshot
	// revision, never from the live ref. The target check in
	// crossRepoCallProblems asserts this wiring is what the manifest declares,
	// not that the ref is immutable.
	wiredSharedlibCallee = "stablekernel/cascade-example-artifact-a/.github/workflows/build-shared.yaml@main"

	// pinnedSharedlibInputsYAML mirrors the pinned snapshot's declared
	// workflow_call input surface: environment, sha and version, each optional
	// (required is false or a default is set). This is the only part of the
	// snapshot the contract comparison consumes, so the fixture carries no
	// outputs or job bodies. Parsed with the same parsers
	// cascade lint --check-callees runs against real callees, so the
	// expectations here come from callee-shaped data, not from the generator.
	pinnedSharedlibInputsYAML = `name: Build Shared Artifact

on:
  workflow_call:
    inputs:
      environment:
        description: Target environment
        type: string
        required: false
        default: ""
      sha:
        description: Git SHA to build
        type: string
        required: false
        default: ${{ github.sha }}
      version:
        description: Version tag to attach to the artifact
        type: string
        required: false
        default: ""
`
)

// calleeContract parses a callee-shaped workflow into its declared and required
// input-name sets, using the production parsers.
func calleeContract(t *testing.T, workflowYAML string) (declared, required map[string]bool) {
	t.Helper()

	data := []byte(workflowYAML)

	declaredNames, err := ParseWorkflowInputs(data)
	require.NoError(t, err, "parsing the pinned callee contract inputs")
	requiredNames, err := ParseWorkflowRequiredInputs(data)
	require.NoError(t, err, "parsing the pinned callee contract required inputs")

	declared = make(map[string]bool, len(declaredNames))
	for _, name := range declaredNames {
		declared[name] = true
	}
	required = make(map[string]bool, len(requiredNames))
	for _, name := range requiredNames {
		required[name] = true
	}
	return declared, required
}

// emittedCallerCall structurally extracts one job's uses: target and with:
// input names from generated workflow content. found is false when the job is
// absent, so callers can distinguish a missing call from an empty one.
func emittedCallerCall(t *testing.T, content, jobID string) (uses string, passed []string, found bool) {
	t.Helper()

	var doc map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(content), &doc), "parsing generated workflow content")
	jobs, ok := doc["jobs"].(map[string]any)
	require.True(t, ok, "generated content has no jobs mapping")

	job, ok := jobs[jobID]
	if !ok {
		return "", nil, false
	}
	jobMap, ok := job.(map[string]any)
	require.True(t, ok, "job %s is not a mapping", jobID)

	uses, _ = jobMap["uses"].(string)
	with, ok := jobMap["with"].(map[string]any)
	if !ok {
		return uses, nil, true
	}
	for name := range with {
		passed = append(passed, name)
	}
	sort.Strings(passed)
	return uses, passed, true
}

// writeCallerReceipt records what the tests actually extracted from the
// generated content — the job id, whether the call was found, the uses target
// and the passed input names, plus the generated content's digest — so the CI
// summary reports observed evidence instead of boilerplate. The path comes
// from CROSSREPO_RECEIPT, which only the workflow's contract step sets; an
// empty variable (any other `go test` invocation) is a silent no-op. A write
// failure is fatal: a summary that looks observed but carries no receipt is
// exactly the mismatch this check exists to prevent.
func writeCallerReceipt(t *testing.T, content, jobID, uses string, passed []string, found bool) {
	t.Helper()

	path := os.Getenv("CROSSREPO_RECEIPT")
	if path == "" {
		return
	}
	digest := sha256.Sum256([]byte(content))
	payload, err := json.Marshal(map[string]any{
		"job":              jobID,
		"found":            found,
		"uses":             uses,
		"inputs":           passed,
		"generated_sha256": hex.EncodeToString(digest[:]),
	})
	require.NoError(t, err, "encoding the caller receipt")
	require.NoError(t, os.WriteFile(path, payload, 0o644), "writing the caller receipt")
}

// crossRepoCallProblems compares one emitted cross-repo call against a callee
// contract and reports two distinct kinds of problems. GitHub startup
// rejections, which fail the called workflow run before any job executes:
// passing an input the contract does not declare, or omitting one the contract
// requires. Wiring mismatches, which are fixture problems rather than startup
// rejections: the expected caller job is absent, or the call targets a
// reference other than the one the manifest wires. A different ref can still
// resolve to the pinned snapshot; only the parsed contract decides input
// compatibility.
func crossRepoCallProblems(jobID, wantUses string, declared, required map[string]bool, found bool, uses string, passed []string) []string {
	if !found {
		return []string{fmt.Sprintf("%s: expected cross-repo caller job is missing from the generated workflow", jobID)}
	}

	var problems []string
	if uses != wantUses {
		problems = append(problems, fmt.Sprintf("%s: calls %q, want the wired cross-repo target %q", jobID, uses, wantUses))
	}

	passedSet := make(map[string]bool, len(passed))
	for _, name := range passed {
		passedSet[name] = true
		if !declared[name] {
			problems = append(problems, fmt.Sprintf("%s: passes input %q, which the pinned contract does not declare, so GitHub rejects the run at startup", jobID, name))
		}
	}
	for name := range required {
		if !passedSet[name] {
			problems = append(problems, fmt.Sprintf("%s: does not pass required input %q, so GitHub rejects the run at startup", jobID, name))
		}
	}
	return problems
}

// TestCrossRepoCall_MatchesPinnedCalleeContract generates the orchestrate
// workflow for a manifest whose sharedlib build is the pinned cross-repo
// callee, then compares the emitted caller job with the independently pinned
// contract. Under #711 the caller emitted an undeclared dry_run input; this
// comparison is what catches that shape against real callee data.
func TestCrossRepoCall_MatchesPinnedCalleeContract(t *testing.T) {
	baseDir := t.TempDir()
	createMockWorkflow(t, baseDir, ".github/workflows/build-app.yaml")

	cfg := &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("staging", "prod"),
		Builds: []config.BuildConfig{
			{Name: "app", Workflow: ".github/workflows/build-app.yaml"},
			{Name: "sharedlib", Workflow: wiredSharedlibCallee},
		},
	}

	content, err := NewGenerator(cfg, baseDir).Generate()
	require.NoError(t, err, "generating the orchestrate workflow")

	declared, required := calleeContract(t, pinnedSharedlibInputsYAML)
	assert.Equal(t, map[string]bool{"environment": true, "sha": true, "version": true}, declared,
		"the pinned snapshot must declare exactly the three optional contract inputs; if the pin moved, re-derive the fixture instead of trusting this line")
	assert.Empty(t, required,
		"the pinned snapshot declares no required inputs (all are optional or defaulted); if the pin moved, re-derive the fixture instead of trusting this line")

	uses, passed, found := emittedCallerCall(t, content, "build-sharedlib")
	writeCallerReceipt(t, content, "build-sharedlib", uses, passed, found)
	problems := crossRepoCallProblems("build-sharedlib", wiredSharedlibCallee, declared, required, found, uses, passed)
	assert.Empty(t, problems, "emitted cross-repo call must match the pinned callee contract")

	// The modeled standard contract for this build callback: environment and
	// sha are declared by the pinned callee and expected on every call, so
	// their absence is a contract break even though GitHub would start the run
	// (both are optional on this callee).
	passedSet := make(map[string]bool, len(passed))
	for _, name := range passed {
		passedSet[name] = true
	}
	assert.True(t, passedSet["environment"] && passedSet["sha"],
		"cross-repo build caller must pass the standard environment and sha contract inputs; got %v", passed)
}

// TestCrossRepoCall_MismatchControls proves each GitHub-startup-rejection
// shape is rejected independently, against real generated content and
// synthetic contracts. The pinned snapshot itself declares no required inputs,
// so the required-input control uses a synthetic contract and must not be read
// as a claim about the pinned callee.
func TestCrossRepoCall_MismatchControls(t *testing.T) {
	generate := func(t *testing.T, build config.BuildConfig) string {
		t.Helper()
		baseDir := t.TempDir()
		createMockWorkflow(t, baseDir, ".github/workflows/build-app.yaml")
		cfg := &config.TrunkConfig{
			TrunkBranch:  "main",
			Environments: config.EnvNames("staging", "prod"),
			Builds: []config.BuildConfig{
				{Name: "app", Workflow: ".github/workflows/build-app.yaml"},
				build,
			},
		}
		content, err := NewGenerator(cfg, baseDir).Generate()
		require.NoError(t, err, "generating the orchestrate workflow")
		return content
	}

	t.Run("undeclared input the call passes", func(t *testing.T) {
		// The #711 shape, driven through the manifest instead of a generator
		// change: an operator input the callee does not declare must be
		// reported, because GitHub rejects the run at startup.
		content := generate(t, config.BuildConfig{
			Name:     "sharedlib",
			Workflow: wiredSharedlibCallee,
			Inputs:   map[string]interface{}{"dry_run": "true"},
		})

		declared, required := calleeContract(t, pinnedSharedlibInputsYAML)
		uses, passed, found := emittedCallerCall(t, content, "build-sharedlib")
		require.True(t, found)
		problems := crossRepoCallProblems("build-sharedlib", wiredSharedlibCallee, declared, required, found, uses, passed)
		require.NotEmpty(t, problems, "an input the callee does not declare must be reported")
		assert.Contains(t, strings.Join(problems, "\n"), `passes input "dry_run"`)
	})

	t.Run("required input the call does not pass", func(t *testing.T) {
		// The pinned snapshot declares no required inputs, so the
		// required-coverage arm needs a synthetic callee that validly declares
		// one: region is declared workflow_call input with required: true and
		// no default, alongside the standard optional environment and sha. The
		// required set comes from parsing that fixture through calleeContract
		// (the production parser), and the call comes from real generated
		// content extracted through emittedCallerCall, so the control exercises
		// both extraction paths an invented argument list would bypass. The
		// generator emits only the modeled standard contract inputs, so region
		// is omitted and the comparison must report it.
		const requiredCallee = "example/required-callee/.github/workflows/build-required.yaml@v2"
		content := generate(t, config.BuildConfig{
			Name:     "sharedlib",
			Workflow: requiredCallee,
		})

		declared, required := calleeContract(t, `name: Build Required Input

on:
  workflow_call:
    inputs:
      environment:
        description: Target environment
        type: string
        required: false
        default: ""
      sha:
        description: Git SHA to build
        type: string
        required: false
        default: ${{ github.sha }}
      region:
        description: Region to build for
        type: string
        required: true
`)
		require.True(t, declared["region"], "fixture: region must be declared")
		require.True(t, required["region"], "fixture: region must parse as required")

		uses, passed, found := emittedCallerCall(t, content, "build-sharedlib")
		require.True(t, found)
		problems := crossRepoCallProblems("build-sharedlib", requiredCallee, declared, required, found, uses, passed)
		require.Len(t, problems, 1, "exactly the omitted required input must be reported; got %v", problems)
		assert.Contains(t, problems[0], `required input "region"`)
	})

	t.Run("expected caller job missing", func(t *testing.T) {
		// A workflow with no cross-repo call at all must not pass the check
		// vacuously. A missing job is a wiring mismatch between the manifest
		// fixture and the generated content, not a GitHub startup rejection;
		// the comparison reports it so the drift is never silent.
		content := generate(t, config.BuildConfig{
			Name:     "app-only",
			Workflow: ".github/workflows/build-app.yaml",
		})

		declared, required := calleeContract(t, pinnedSharedlibInputsYAML)
		uses, passed, found := emittedCallerCall(t, content, "build-sharedlib")
		assert.False(t, found)
		problems := crossRepoCallProblems("build-sharedlib", wiredSharedlibCallee, declared, required, found, uses, passed)
		require.Len(t, problems, 1)
		assert.Contains(t, problems[0], "expected cross-repo caller job is missing")
	})

	t.Run("unexpected target", func(t *testing.T) {
		// The call exists but points at a reference other than the one the
		// manifest wires. That is a wiring mismatch, not a startup rejection:
		// the pinned artifact is the snapshot's blob, and a different ref could
		// in principle resolve to the same snapshot. Only the parsed contract
		// decides input compatibility; the target check keeps the wired
		// reference exact so ref drift is visible.
		content := generate(t, config.BuildConfig{
			Name:     "sharedlib",
			Workflow: "stablekernel/cascade-example-artifact-a/.github/workflows/build-shared.yaml@v1",
		})

		declared, required := calleeContract(t, pinnedSharedlibInputsYAML)
		uses, passed, found := emittedCallerCall(t, content, "build-sharedlib")
		require.True(t, found)
		problems := crossRepoCallProblems("build-sharedlib", wiredSharedlibCallee, declared, required, found, uses, passed)
		require.NotEmpty(t, problems, "a call targeting a reference other than the wired one must be reported")
		assert.Contains(t, strings.Join(problems, "\n"), "want the wired cross-repo target")
	})
}
