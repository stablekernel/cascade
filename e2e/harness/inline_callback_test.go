package harness

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stablekernel/cascade/internal/config"
	"github.com/stablekernel/cascade/internal/generate"
	"gopkg.in/yaml.v3"
)

// generateScenarioOrchestrate produces the REAL orchestrate workflow for the
// exact config and failing callback committed by
// e2e/scenarios/errors/build-retry-history.yaml, using the production
// generator in-process (the same Parse -> Validate -> NewGenerator().Generate()
// call internal/scaffold's self-check makes). No testdata copy exists, so the
// fixture cannot go stale: it is regenerated from the generator on every run.
func generateScenarioOrchestrate(t *testing.T) (workflow, manifest []byte, files map[string]string) {
	t.Helper()
	return generateScenarioOrchestrateFile(t, filepath.Join("errors", "build-retry-history.yaml"))
}

// generateScenarioOrchestrateFile is generateScenarioOrchestrate for any
// scenario file, so a test can drive the rewrite against another scenario's
// committed config and callbacks (draft-status.yaml's failing build).
func generateScenarioOrchestrateFile(t *testing.T, rel string) (workflow, manifest []byte, files map[string]string) {
	t.Helper()

	scenarioBytes, err := os.ReadFile(filepath.Join("..", "scenarios", rel))
	if err != nil {
		t.Fatalf("reading scenario: %v", err)
	}
	var scenario struct {
		Config config.TrunkConfig `yaml:"config"`
		Steps  []struct {
			Commit *struct {
				Files map[string]string `yaml:"files"`
			} `yaml:"commit"`
		} `yaml:"steps"`
	}
	if err := yaml.Unmarshal(scenarioBytes, &scenario); err != nil {
		t.Fatalf("parsing scenario: %v", err)
	}

	dir := t.TempDir()
	manifestDoc := map[string]interface{}{"ci": map[string]interface{}{"config": scenario.Config}}
	configYAML, err := yaml.Marshal(manifestDoc)
	if err != nil {
		t.Fatalf("marshaling manifest: %v", err)
	}
	files = map[string]string{".github/manifest.yaml": string(configYAML)}
	for _, step := range scenario.Steps {
		if step.Commit == nil {
			continue
		}
		for path, content := range step.Commit.Files {
			// First commit wins: the rewrite replays step 1, where only the
			// failing callback exists; step 4's passing callback must not
			// overwrite it.
			if _, taken := files[path]; !taken {
				files[path] = content
			}
		}
	}
	for path, content := range files {
		abs := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("creating dir for %s: %v", path, err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatalf("writing %s: %v", path, err)
		}
	}

	parsed, err := config.ParseManifestFile(filepath.Join(dir, config.DefaultManifestFile), config.DefaultManifestKey)
	if err != nil {
		t.Fatalf("parsing manifest: %v", err)
	}
	if problems := config.Validate(parsed.Config); len(problems) > 0 {
		t.Fatalf("invalid scenario config: %s", strings.Join(problems, "; "))
	}
	out, err := generate.NewGenerator(parsed.Config, dir).Generate()
	if err != nil {
		t.Fatalf("generating orchestrate workflow: %v", err)
	}
	if _, ok := files[".github/workflows/build.yaml"]; !ok {
		t.Fatalf("scenario commits no .github/workflows/build.yaml callback")
	}
	return []byte(out), []byte(configYAML), files
}

// renderNode serializes a node the way the encoder would emit it, so
// structurally identical nodes compare equal regardless of their source
// coordinates.
func renderNode(t *testing.T, node *yaml.Node) string {
	t.Helper()
	var buf strings.Builder
	encoder := yaml.NewEncoder(&buf)
	encoder.SetIndent(2)
	if err := encoder.Encode(node); err != nil {
		t.Fatalf("rendering node: %v", err)
	}
	if err := encoder.Close(); err != nil {
		t.Fatalf("closing encoder: %v", err)
	}
	return buf.String()
}

func jobNode(t *testing.T, workflow []byte, jobID string) *yaml.Node {
	t.Helper()
	var doc yaml.Node
	if err := yaml.Unmarshal(workflow, &doc); err != nil {
		t.Fatalf("parsing workflow: %v", err)
	}
	jobs := mappingValueNode(doc.Content[0], "jobs")
	if jobs == nil {
		t.Fatalf("workflow has no jobs mapping")
	}
	job := mappingValueNode(jobs, jobID)
	if job == nil {
		t.Fatalf("workflow has no %q job", jobID)
	}
	return job
}

// TestInlineCallbackWorkflow_FixtureIsRealGeneratorOutput guards the fixture:
// the generator emits the reusable call on the job itself, with no steps.
func TestInlineCallbackWorkflow_FixtureIsRealGeneratorOutput(t *testing.T) {
	workflow, _, _ := generateScenarioOrchestrate(t)
	job := jobNode(t, workflow, "build-app")
	if mappingValueNode(job, "uses") == nil {
		t.Fatalf("fixture drift: generated build-app job has no job-level uses:\n%s", renderNode(t, job))
	}
	if mappingValueNode(job, "steps") != nil {
		t.Fatalf("fixture drift: generated build-app job unexpectedly carries steps:\n%s", renderNode(t, job))
	}
}

func TestInlineCallbackWorkflow_InlinesOnlyTargetJob(t *testing.T) {
	workflow, _, scenarioFiles := generateScenarioOrchestrate(t)
	callee := []byte(scenarioFiles[".github/workflows/build.yaml"])
	got, err := inlineCallbackWorkflow(workflow, "build-app", func(path string) ([]byte, error) {
		if path != ".github/workflows/build.yaml" {
			t.Fatalf("rewrite read unexpected callback path %q", path)
		}
		return callee, nil
	})
	if err != nil {
		t.Fatalf("inlineCallbackWorkflow: %v", err)
	}

	// Only that job changes: every other job is structurally identical.
	for _, other := range []string{"setup", "finalize"} {
		before := renderNode(t, jobNode(t, workflow, other))
		after := renderNode(t, jobNode(t, got, other))
		if before != after {
			t.Errorf("job %q changed by the rewrite:\nbefore:\n%s\nafter:\n%s", other, before, after)
		}
	}

	// The target job keeps its id and every other key (name, needs, if, ...),
	// and gains the callee's runs-on and steps.
	inlined := jobNode(t, got, "build-app")
	calleeJob := jobNode(t, callee, "app")
	for _, key := range []string{"name", "needs", "if"} {
		before := mappingValueNode(jobNode(t, workflow, "build-app"), key)
		after := mappingValueNode(inlined, key)
		if after == nil || renderNode(t, before) != renderNode(t, after) {
			t.Errorf("inlined build-app job lost or changed key %q", key)
		}
	}
	if runsOn := mappingValueNode(inlined, "runs-on"); runsOn == nil || renderNode(t, runsOn) != renderNode(t, mappingValueNode(calleeJob, "runs-on")) {
		t.Errorf("inlined build-app job runs-on is not the callee's own")
	}
	steps := mappingValueNode(inlined, "steps")
	calleeSteps := mappingValueNode(calleeJob, "steps")
	if steps == nil || steps.Kind != yaml.SequenceNode || len(steps.Content) != len(calleeSteps.Content) {
		t.Fatalf("inlined build-app job does not carry the callee's steps")
	}
	for i := range calleeSteps.Content {
		if renderNode(t, steps.Content[i]) != renderNode(t, calleeSteps.Content[i]) {
			t.Errorf("inlined step %d differs from the callee's", i+1)
		}
	}
	rendered := renderNode(t, inlined)
	for _, forbidden := range []string{"uses:", "with:", "secrets:"} {
		if strings.Contains(rendered, forbidden) {
			t.Errorf("inlined build-app job still contains %q:\n%s", forbidden, rendered)
		}
	}

	// The workflow-level framing is untouched: same top-level keys and the
	// same job entries.
	var doc yaml.Node
	if err := yaml.Unmarshal(got, &doc); err != nil {
		t.Fatalf("parsing rewritten workflow: %v", err)
	}
	for _, key := range []string{"on", "permissions", "jobs"} {
		if mappingValueNode(doc.Content[0], key) == nil {
			t.Errorf("rewritten workflow lost top-level key %q", key)
		}
	}
	jobs := mappingValueNode(doc.Content[0], "jobs")
	if jobs == nil || len(jobs.Content)/2 != len(mappingValueNode(doc2Content(t, workflow), "jobs").Content)/2 {
		t.Errorf("rewritten workflow changed the number of jobs")
	}
}

// doc2Content parses a workflow and returns its root node.
func doc2Content(t *testing.T, workflow []byte) *yaml.Node {
	t.Helper()
	var doc yaml.Node
	if err := yaml.Unmarshal(workflow, &doc); err != nil {
		t.Fatalf("parsing workflow: %v", err)
	}
	return doc.Content[0]
}

func TestInlineCallbackWorkflow_Refusals(t *testing.T) {
	realWorkflow, _, scenarioFiles := generateScenarioOrchestrate(t)
	realCallee := []byte(scenarioFiles[".github/workflows/build.yaml"])
	calleeText := string(realCallee)

	noUsesWorkflow := strings.Replace(string(realWorkflow), "    uses: ./.github/workflows/build.yaml\n", "", 1)
	remoteUsesWorkflow := strings.Replace(string(realWorkflow),
		"uses: ./.github/workflows/build.yaml", "uses: actions/checkout@v4", 1)

	twoJobCallee := calleeText + `  second:
    runs-on: ubuntu-latest
    steps:
      - run: echo second
`
	calleeWithWfOutputs := strings.Replace(calleeText, "  workflow_call:\n", `  workflow_call:
    outputs:
      version:
        value: ${{ jobs.app.outputs.version }}
`, 1)
	calleeWithJobOutputs := strings.Replace(calleeText, "    runs-on: ubuntu-latest", "    outputs:\n      version: ${{ steps.build.outputs.version }}\n    runs-on: ubuntu-latest", 1)
	calleeWithInputsRef := strings.Replace(calleeText, `echo "$prefix: failing callback executed"`, `echo "sha is ${{ inputs.sha }}"`, 1)
	calleeWithSecretsRef := strings.Replace(calleeText, `echo "$prefix: failing callback executed"`, `echo "token is ${{ secrets.BUILD_TOKEN }}"`, 1)
	calleeWithBracketInputs := strings.Replace(calleeText, `echo "$prefix: failing callback executed"`, `echo "sha is ${{ inputs['sha'] }}"`, 1)
	calleeWithBracketSecrets := strings.Replace(calleeText, `echo "$prefix: failing callback executed"`, `echo "token is ${{ secrets['BUILD_TOKEN'] }}"`, 1)
	calleeWithEnv := strings.Replace(calleeText, "    runs-on: ubuntu-latest", "    env:\n      BUILD_MODE: full\n    runs-on: ubuntu-latest", 1)
	calleeWithStrategy := strings.Replace(calleeText, "    runs-on: ubuntu-latest", "    strategy:\n      matrix:\n        os: [ubuntu-latest]\n    runs-on: ubuntu-latest", 1)
	calleeWithRunsOnRef := strings.Replace(calleeText, "runs-on: ubuntu-latest", "runs-on: ${{ inputs.runner }}", 1)
	calleeWithWholeInputs := strings.Replace(calleeText, `echo "$prefix: failing callback executed"`, `echo "inputs are ${{ toJSON(inputs) }}"`, 1)
	calleeWithWholeSecrets := strings.Replace(calleeText, `echo "$prefix: failing callback executed"`, `echo "secrets are ${{ toJSON(secrets) }}"`, 1)
	calleeWithSpacedInputs := strings.Replace(calleeText, `echo "$prefix: failing callback executed"`, `echo "sha is ${{ inputs .sha }}"`, 1)
	calleeWithUpperInputs := strings.Replace(calleeText, `echo "$prefix: failing callback executed"`, `echo "sha is ${{ INPUTS.sha }}"`, 1)
	// A step's `if:` value is an expression even without ${{ }} markers, so
	// each of these conditions reads a context the inlining cannot bind.
	calleeWithBareIfInputs := strings.Replace(calleeText, "- name: failing build callback", "- name: failing build callback\n        if: inputs.dry_run", 1)
	calleeWithBareIfSecrets := strings.Replace(calleeText, "- name: failing build callback", "- name: failing build callback\n        if: secrets.TOKEN != ''", 1)
	calleeWithBracketUpperIf := strings.Replace(calleeText, "- name: failing build callback", "- name: failing build callback\n        if: always() && INPUTS['dry_run']", 1)
	calleeWithMarkedIf := strings.Replace(calleeText, "- name: failing build callback", "- name: failing build callback\n        if: ${{ inputs.dry_run }}", 1)
	// Not a context use, but the whole condition is an expression, so the
	// scan refuses it too; the error fails loudly either way.
	calleeWithWordInIf := strings.Replace(calleeText, "- name: failing build callback", "- name: failing build callback\n        if: github.ref == 'refs/heads/inputs'", 1)
	calleeWithTopEnv := strings.Replace(calleeText, "name: build\n", "name: build\nenv:\n  BUILD_FLAG: full\n", 1)
	calleeWithTopDefaults := strings.Replace(calleeText, "name: build\n", "name: build\ndefaults:\n  run:\n    shell: bash\n", 1)
	calleeWithTopPermissions := strings.Replace(calleeText, "name: build\n", "name: build\npermissions:\n  contents: read\n", 1)
	calleeWithTopConcurrency := strings.Replace(calleeText, "name: build\n", "name: build\nconcurrency:\n  group: build\n", 1)
	calleeWithoutSteps := `name: build
on:
  workflow_call:
jobs:
  app:
    runs-on: ubuntu-latest
`

	cases := []struct {
		name     string
		workflow string
		jobID    string
		callees  map[string]string
		want     string
	}{
		{
			name:     "missing job",
			workflow: string(realWorkflow),
			jobID:    "no-such-job",
			want:     `job "no-such-job" not found in the generated workflow`,
		},
		{
			name:     "job has no job-level uses",
			workflow: noUsesWorkflow,
			jobID:    "build-app",
			want:     "has no job-level uses",
		},
		{
			name:     "remote reusable callback",
			workflow: remoteUsesWorkflow,
			jobID:    "build-app",
			want:     "not a local ./.github/workflows/ callback",
		},
		{
			name:     "callee file missing",
			workflow: string(realWorkflow),
			jobID:    "build-app",
			callees:  map[string]string{},
			want:     "reading the callback",
		},
		{
			name:     "callee has two jobs",
			workflow: string(realWorkflow),
			jobID:    "build-app",
			callees:  map[string]string{".github/workflows/build.yaml": twoJobCallee},
			want:     "declares 2 jobs",
		},
		{
			name:     "callee declares workflow_call outputs",
			workflow: string(realWorkflow),
			jobID:    "build-app",
			callees:  map[string]string{".github/workflows/build.yaml": calleeWithWfOutputs},
			want:     "declares workflow_call outputs",
		},
		{
			name:     "callee declares job outputs",
			workflow: string(realWorkflow),
			jobID:    "build-app",
			callees:  map[string]string{".github/workflows/build.yaml": calleeWithJobOutputs},
			want:     "declares job outputs",
		},
		{
			name:     "callee step reads inputs",
			workflow: string(realWorkflow),
			jobID:    "build-app",
			callees:  map[string]string{".github/workflows/build.yaml": calleeWithInputsRef},
			want:     "reads the inputs or secrets context",
		},
		{
			name:     "callee step reads secrets",
			workflow: string(realWorkflow),
			jobID:    "build-app",
			callees:  map[string]string{".github/workflows/build.yaml": calleeWithSecretsRef},
			want:     "reads the inputs or secrets context",
		},
		{
			name:     "callee step reads inputs by bracket",
			workflow: string(realWorkflow),
			jobID:    "build-app",
			callees:  map[string]string{".github/workflows/build.yaml": calleeWithBracketInputs},
			want:     "reads the inputs or secrets context",
		},
		{
			name:     "callee step reads secrets by bracket",
			workflow: string(realWorkflow),
			jobID:    "build-app",
			callees:  map[string]string{".github/workflows/build.yaml": calleeWithBracketSecrets},
			want:     "reads the inputs or secrets context",
		},
		{
			name:     "callee step passes inputs whole",
			workflow: string(realWorkflow),
			jobID:    "build-app",
			callees:  map[string]string{".github/workflows/build.yaml": calleeWithWholeInputs},
			want:     "reads the inputs or secrets context",
		},
		{
			name:     "callee step passes secrets whole",
			workflow: string(realWorkflow),
			jobID:    "build-app",
			callees:  map[string]string{".github/workflows/build.yaml": calleeWithWholeSecrets},
			want:     "reads the inputs or secrets context",
		},
		{
			name:     "callee step reads inputs with space before dot",
			workflow: string(realWorkflow),
			jobID:    "build-app",
			callees:  map[string]string{".github/workflows/build.yaml": calleeWithSpacedInputs},
			want:     "reads the inputs or secrets context",
		},
		{
			name:     "callee step reads inputs in upper case",
			workflow: string(realWorkflow),
			jobID:    "build-app",
			callees:  map[string]string{".github/workflows/build.yaml": calleeWithUpperInputs},
			want:     "reads the inputs or secrets context",
		},
		{
			name:     "callee runs-on reads inputs",
			workflow: string(realWorkflow),
			jobID:    "build-app",
			callees:  map[string]string{".github/workflows/build.yaml": calleeWithRunsOnRef},
			want:     "runs-on reads the inputs or secrets context",
		},
		{
			name:     "callee step if reads inputs",
			workflow: string(realWorkflow),
			jobID:    "build-app",
			callees:  map[string]string{".github/workflows/build.yaml": calleeWithBareIfInputs},
			want:     "reads the inputs or secrets context",
		},
		{
			name:     "callee step if reads secrets",
			workflow: string(realWorkflow),
			jobID:    "build-app",
			callees:  map[string]string{".github/workflows/build.yaml": calleeWithBareIfSecrets},
			want:     "reads the inputs or secrets context",
		},
		{
			name:     "callee step if reads inputs by bracket in upper case",
			workflow: string(realWorkflow),
			jobID:    "build-app",
			callees:  map[string]string{".github/workflows/build.yaml": calleeWithBracketUpperIf},
			want:     "reads the inputs or secrets context",
		},
		{
			name:     "callee step if reads inputs with markers",
			workflow: string(realWorkflow),
			jobID:    "build-app",
			callees:  map[string]string{".github/workflows/build.yaml": calleeWithMarkedIf},
			want:     "reads the inputs or secrets context",
		},
		{
			name:     "callee step if string contains the word inputs",
			workflow: string(realWorkflow),
			jobID:    "build-app",
			callees:  map[string]string{".github/workflows/build.yaml": calleeWithWordInIf},
			want:     "reads the inputs or secrets context",
		},
		{
			name:     "callee carries top-level env",
			workflow: string(realWorkflow),
			jobID:    "build-app",
			callees:  map[string]string{".github/workflows/build.yaml": calleeWithTopEnv},
			want:     `carries top-level "env"`,
		},
		{
			name:     "callee carries top-level defaults",
			workflow: string(realWorkflow),
			jobID:    "build-app",
			callees:  map[string]string{".github/workflows/build.yaml": calleeWithTopDefaults},
			want:     `carries top-level "defaults"`,
		},
		{
			name:     "callee carries top-level permissions",
			workflow: string(realWorkflow),
			jobID:    "build-app",
			callees:  map[string]string{".github/workflows/build.yaml": calleeWithTopPermissions},
			want:     `carries top-level "permissions"`,
		},
		{
			name:     "callee carries top-level concurrency",
			workflow: string(realWorkflow),
			jobID:    "build-app",
			callees:  map[string]string{".github/workflows/build.yaml": calleeWithTopConcurrency},
			want:     `carries top-level "concurrency"`,
		},
		{
			name:     "callee job carries env",
			workflow: string(realWorkflow),
			jobID:    "build-app",
			callees:  map[string]string{".github/workflows/build.yaml": calleeWithEnv},
			want:     `silently drop`,
		},
		{
			name:     "callee job carries strategy",
			workflow: string(realWorkflow),
			jobID:    "build-app",
			callees:  map[string]string{".github/workflows/build.yaml": calleeWithStrategy},
			want:     `silently drop`,
		},
		{
			name:     "callee job declares no steps",
			workflow: string(realWorkflow),
			jobID:    "build-app",
			callees:  map[string]string{".github/workflows/build.yaml": calleeWithoutSteps},
			want:     "declares no steps to inline",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.callees == nil {
				tc.callees = map[string]string{".github/workflows/build.yaml": calleeText}
			}
			_, err := inlineCallbackWorkflow([]byte(tc.workflow), tc.jobID, calleeMapReader(tc.callees))
			if err == nil {
				t.Fatalf("inlineCallbackWorkflow(%s) succeeded, want refusal", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("refusal error = %q, want it to contain %q", err.Error(), tc.want)
			}
		})
	}
}

// calleeMapReader serves callee files from an in-memory map.
func calleeMapReader(files map[string]string) func(path string) ([]byte, error) {
	return func(path string) ([]byte, error) {
		if content, ok := files[path]; ok {
			return []byte(content), nil
		}
		return nil, os.ErrNotExist
	}
}

// TestInlineCallbackWorkflow_OrdinaryTextPasses is the control for the
// inputs/secrets refusal: the refusal is an expression rule, not a word
// filter. On the REAL generated workflow and its real failing callback, plain
// text that merely contains the words "inputs" and "secrets", and an
// expression reading a context that does survive the inlining (github), must
// still inline — and the amended step must land in the rewritten job.
func TestInlineCallbackWorkflow_OrdinaryTextPasses(t *testing.T) {
	workflow, _, scenarioFiles := generateScenarioOrchestrate(t)
	amended := strings.Replace(scenarioFiles[".github/workflows/build.yaml"],
		`echo "$prefix: failing callback executed"`,
		`echo "gathered inputs and secrets via ${{ github.sha }}; the inputs: none"`, 1)
	if amended == scenarioFiles[".github/workflows/build.yaml"] {
		t.Fatalf("fixture drift: the amended step text did not replace anything")
	}

	got, err := inlineCallbackWorkflow(workflow, "build-app", calleeMapReader(map[string]string{".github/workflows/build.yaml": amended}))
	if err != nil {
		t.Fatalf("ordinary text was refused: %v", err)
	}

	inlined := jobNode(t, got, "build-app")
	steps := mappingValueNode(inlined, "steps")
	if steps == nil || len(steps.Content) == 0 {
		t.Fatalf("inlined build-app job carries no steps")
	}
	rendered := renderNode(t, steps)
	for _, want := range []string{"gathered inputs and secrets", "${{ github.sha }}"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("inlined steps lost %q:\n%s", want, rendered)
		}
	}
}

// TestInlineCallbackWorkflow_StepIfAlwaysPasses is the control for the step
// `if:` refusal: a condition that reads a context the inlining CAN bind
// (always() takes no context) must still inline, and the condition must land
// in the rewritten job's steps.
func TestInlineCallbackWorkflow_StepIfAlwaysPasses(t *testing.T) {
	workflow, _, scenarioFiles := generateScenarioOrchestrate(t)
	amended := strings.Replace(scenarioFiles[".github/workflows/build.yaml"],
		"- name: failing build callback",
		"- name: failing build callback\n        if: always()", 1)
	if amended == scenarioFiles[".github/workflows/build.yaml"] {
		t.Fatalf("fixture drift: the amended step text did not replace anything")
	}

	got, err := inlineCallbackWorkflow(workflow, "build-app", calleeMapReader(map[string]string{".github/workflows/build.yaml": amended}))
	if err != nil {
		t.Fatalf("step with if: always() was refused: %v", err)
	}

	inlined := jobNode(t, got, "build-app")
	steps := mappingValueNode(inlined, "steps")
	if steps == nil || len(steps.Content) == 0 {
		t.Fatalf("inlined build-app job carries no steps")
	}
	cond := mappingValueNode(steps.Content[0], "if")
	if cond == nil || cond.Value != "always()" {
		t.Errorf("inlined step lost its if condition:\n%s", renderNode(t, steps))
	}
}

// TestInlineCallbackWorkflow_DraftStatusFailingCallbackAccepted proves the
// rewrite accepts the failing build callback committed by
// e2e/scenarios/orchestrate/draft-status.yaml, whose failed-build step runs
// the generated workflow through inline_callback: build-app: the callees

// TestInlineCallbackWorkflow_DraftStatusFailingCallbackAccepted proves the
// rewrite accepts the failing build callback committed by
// e2e/scenarios/orchestrate/draft-status.yaml, whose failed-build step runs
// the generated workflow through inline_callback: build-app. The callee's
// steps ("run: exit 1") read no inputs or secrets context, so the inlining
// drops nothing and must be accepted: the step's finalize assertions (setup
// success, finalize failure, the prerelease draft claim) are observable only
// because finalize runs at all. It also pins the mixed keying the scenario
// asserts: the inlined build-app job loses its reusable call while the
// deploy-app job keeps its own.
func TestInlineCallbackWorkflow_DraftStatusFailingCallbackAccepted(t *testing.T) {
	workflow, _, _ := generateScenarioOrchestrateFile(t, filepath.Join("orchestrate", "draft-status.yaml"))
	// The scenario commits build.yaml three times (healthy, failing, healthy
	// again); the fixture helper keeps the first per path. The failed-build
	// step (4) runs against step 3's failing version, so select the commit
	// whose callback body exits non-zero.
	scenarioBytes, err := os.ReadFile(filepath.Join("..", "scenarios", "orchestrate", "draft-status.yaml"))
	if err != nil {
		t.Fatalf("reading scenario: %v", err)
	}
	var steps struct {
		Steps []struct {
			Commit *struct {
				Files map[string]string `yaml:"files"`
			} `yaml:"commit"`
		} `yaml:"steps"`
	}
	if err := yaml.Unmarshal(scenarioBytes, &steps); err != nil {
		t.Fatalf("parsing scenario: %v", err)
	}
	var callees [][]byte
	for _, step := range steps.Steps {
		if step.Commit == nil {
			continue
		}
		if body, ok := step.Commit.Files[".github/workflows/build.yaml"]; ok && strings.Contains(body, "exit 1") {
			callees = append(callees, []byte(body))
		}
	}
	if len(callees) != 1 {
		t.Fatalf("fixture drift: expected exactly one failing build.yaml commit, found %d", len(callees))
	}
	callee := callees[0]
	got, err := inlineCallbackWorkflow(workflow, "build-app", func(path string) ([]byte, error) {
		if path != ".github/workflows/build.yaml" {
			t.Fatalf("rewrite read unexpected callback path %q", path)
		}
		return callee, nil
	})
	if err != nil {
		t.Fatalf("the rewrite refused draft-status.yaml's failing build callback: %v", err)
	}

	// The failing step really is carried: the inlined job's steps contain the
	// callee's own body.
	inlined := renderNode(t, jobNode(t, got, "build-app"))
	if !strings.Contains(inlined, "exit 1") {
		t.Errorf("inlined build-app job does not carry the failing callback body:\n%s", inlined)
	}
	for _, forbidden := range []string{"uses:", "with:", "secrets:"} {
		if strings.Contains(inlined, forbidden) {
			t.Errorf("inlined build-app job still contains %q:\n%s", forbidden, inlined)
		}
	}

	// The deploy-app job keeps its reusable call: the scenario asserts its
	// outcome under the inner job id (deploy), which is only how act keys an
	// un-inlined reusable call.
	deployJob := renderNode(t, jobNode(t, got, "deploy-app"))
	if !strings.Contains(deployJob, "uses:") {
		t.Errorf("deploy-app job lost its reusable call:\n%s", deployJob)
	}
}
