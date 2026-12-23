package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/stablekernel/cascade/internal/config"
)

// scaffoldCase describes one real scaffold the producer matrix exercises.
type scaffoldCase struct {
	name     string
	init     []string                       // init arguments
	envs     []string                       // environments the scaffold must actually declare (shape control)
	manifest func(t *testing.T, dir string) // optional manifest edits before generate-workflow
	branch   string                         // --branch passed to branch-protection
	key      string                         // --manifest-key passed to branch-protection ("" = default)
}

// scaffold initializes a real cascade project in dir, applies optional manifest
// edits, generates the orchestration workflows, and returns the manifest path.
// It then re-parses the scaffold and asserts its ACTUAL shape (declared
// environments): a scaffold case that silently produced a different topology
// (for example an --envs flag value that resolves to the default preset) would
// otherwise prove nothing about the case it claims to cover.
func scaffold(t *testing.T, dir string, tc scaffoldCase) string {
	t.Helper()
	stdout, stderr, err := runCLIIn(dir, append([]string{"init"}, tc.init...)...)
	if err != nil {
		t.Fatalf("init %s: %v\nstdout:\n%s\nstderr:\n%s", tc.name, err, stdout, stderr)
	}
	if tc.manifest != nil {
		tc.manifest(t, dir)
	}
	stdout, stderr, err = runCLIIn(dir, "generate-workflow", "--force")
	if err != nil {
		t.Fatalf("generate-workflow %s: %v\nstdout:\n%s\nstderr:\n%s", tc.name, err, stdout, stderr)
	}
	manifestPath := filepath.Join(dir, ".github", "manifest.yaml")
	cfg := parseScaffoldedConfig(t, manifestPath, tc.name)
	envs := make([]string, 0, len(cfg.Environments))
	for _, e := range cfg.Environments {
		envs = append(envs, e.Name)
	}
	assert.Equal(t, tc.envs, envs,
		"scaffold %s must declare exactly the environments under test; the case is misconfigured if not", tc.name)
	return manifestPath
}

// parseScaffoldedConfig parses a scaffolded manifest the same way the
// branch-protection command does, so shape assertions run against the real
// parser's view of the file.
func parseScaffoldedConfig(t *testing.T, path, name string) *config.TrunkConfig {
	t.Helper()
	cfg, err := config.ParseWithKey(path, config.DefaultManifestKey)
	require.NoErrorf(t, err, "parsing scaffolded manifest for %s", name)
	return cfg
}

// editConfig rewrites the ci.config block of the scaffolded manifest with
// STRUCTURED edits: the file is parsed as YAML, the given keys are set under
// ci.config (nested maps create real child mappings), and the result is
// written back. Substring insertion would misfire on nested keys — a scaffold
// line `              workflow:` contains `        workflow:` as a substring,
// and a whole-line replacement keyed on that match corrupts the wrong entry —
// so the edits here always land on the intended key.
func editConfig(extra map[string]any) func(t *testing.T, dir string) {
	return func(t *testing.T, dir string) {
		t.Helper()
		path := filepath.Join(dir, ".github", "manifest.yaml")
		data, err := os.ReadFile(path)
		require.NoErrorf(t, err, "reading scaffolded manifest")
		var doc map[string]any
		require.NoErrorf(t, yaml.Unmarshal(data, &doc), "parsing scaffolded manifest as YAML")
		ci, ok := doc[config.DefaultManifestKey].(map[string]any)
		require.Truef(t, ok, "scaffolded manifest has no %s mapping", config.DefaultManifestKey)
		cfg, ok := ci["config"].(map[string]any)
		require.Truef(t, ok, "scaffolded manifest has no config mapping")
		for key, value := range extra {
			cfg[key] = value
		}
		out, err := yaml.Marshal(&doc)
		require.NoErrorf(t, err, "re-marshaling edited manifest")
		require.NoErrorf(t, os.WriteFile(path, out, 0o644), "writing edited manifest")
	}
}

// writeValidateStub writes the reusable validate workflow the companions
// scaffolds reference.
func writeValidateStub(t *testing.T, dir string) {
	t.Helper()
	path := filepath.Join(dir, ".github", "workflows", "validate.yaml")
	if err := os.WriteFile(path, []byte("name: Validate\non:\n  workflow_call:\njobs:\n  validate:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo validate\n"), 0o644); err != nil {
		t.Fatalf("writing validate stub: %v", err)
	}
}

// generatedWorkflow is the structural view of one generated workflow: the
// top-level `on:` trigger keys, the pull_request paths filter (empty when the
// trigger is unfiltered or absent), the pull_request trigger's own filter keys
// (so an added branch/path restriction that hides the workflow from ordinary
// pull requests is visible), and the emitted jobs with their display names and
// job-level `if:` conditions.
type generatedWorkflow struct {
	OnKeys        []string
	PRPaths       []string
	PRFilterKeys  []string
	WorkflowNames string
	Jobs          []generatedJob
}

// generatedJob is one parsed job: its YAML key, display name and job-level
// `if:` condition (empty when the job is unconditional).
type generatedJob struct {
	Key  string
	Name string
	If   string
}

// inspectWorkflow parses a generated workflow file and returns its structural
// shape. The file is REQUIRED: a missing producer is a test failure, never a
// silently skipped check.
func inspectWorkflow(t *testing.T, dir, file string) generatedWorkflow {
	t.Helper()
	path := filepath.Join(dir, ".github", "workflows", file)
	data, err := os.ReadFile(path)
	require.NoErrorf(t, err, "generated workflow %s must exist; a missing producer means the companion case is not actually enabled and proves nothing", file)

	var doc struct {
		On   map[string]any `yaml:"on"`
		Jobs map[string]struct {
			Name string `yaml:"name"`
			If   string `yaml:"if"`
		} `yaml:"jobs"`
	}
	require.NoErrorf(t, yaml.Unmarshal(data, &doc), "parsing generated workflow %s", file)

	w := generatedWorkflow{WorkflowNames: file}
	for trigger, triggerDef := range doc.On {
		w.OnKeys = append(w.OnKeys, trigger)
		if trigger == "pull_request" {
			// An unfiltered `pull_request:` parses as a null value; only a
			// mapping can carry a paths filter or a branch restriction.
			if def, ok := triggerDef.(map[string]any); ok {
				for key := range def {
					w.PRFilterKeys = append(w.PRFilterKeys, key)
				}
				sort.Strings(w.PRFilterKeys)
				if paths, ok := def["paths"].([]any); ok {
					for _, p := range paths {
						if s, ok := p.(string); ok {
							w.PRPaths = append(w.PRPaths, s)
						}
					}
				}
			}
		}
	}
	sort.Strings(w.OnKeys)
	for key, job := range doc.Jobs {
		w.Jobs = append(w.Jobs, generatedJob{Key: key, Name: job.Name, If: job.If})
	}
	sort.Slice(w.Jobs, func(i, j int) bool { return w.Jobs[i].Key < w.Jobs[j].Key })
	return w
}

// jobNames returns the display names of the workflow's parsed jobs.
func (w generatedWorkflow) jobNames() []string {
	names := make([]string, 0, len(w.Jobs))
	for _, j := range w.Jobs {
		if j.Name != "" {
			names = append(names, j.Name)
		}
	}
	return names
}

// TestBranchProtection_ProducerMatrix is the #728 producer-side proof: across
// every real scaffold, the default branch-protection emission recommends NO
// protection body (protection: null, nothing to complete), the guidance names
// the reconciliation flag and the no-apply condition, and the generated
// producers' actual trigger shapes are checked structurally — orchestrate
// never runs on pull requests or merge groups, the validate check is
// path-filtered to the manifest with no activity-type restriction (so a pull
// request outside the filter — or one filtered to closed activity — never
// reports it), the merge-queue lane is group-only, the PR-facing companions
// report on ordinary pull requests, and every companion job is unconditional
// (a gated job never reports, so requiring its name would block without a
// reason). Because the assertions read the real trigger mappings, filters and
// job conditions, a generator change that renames a job, moves a filter, adds
// an activity filter or gates a job fails here instead of silently changing
// what would be safe to require.
func TestBranchProtection_ProducerMatrix(t *testing.T) {
	companions := func() map[string]any {
		return map[string]any{
			"validate":       map[string]any{"workflow": ".github/workflows/validate.yaml"},
			"pr_preview":     map[string]any{"enabled": true},
			"validate_check": map[string]any{"enabled": true},
			"reconcile":      map[string]any{"enabled": true},
		}
	}
	queueExtra := func(extra map[string]any) map[string]any {
		extra["merge_queue"] = map[string]any{"enabled": true}
		return extra
	}

	cases := []scaffoldCase{
		{name: "default two-env", init: []string{"--topology", "two-env"}, envs: []string{"dev", "prod"}, branch: "main"},
		{name: "no-env", init: []string{"--topology", "no-env"}, envs: []string{}, branch: "main"},
		{
			name: "dispatch-only", init: []string{"--topology", "two-env"}, envs: []string{"dev", "prod"}, branch: "main",
			manifest: editConfig(map[string]any{"release_trigger": "dispatch"}),
		},
		{
			name: "opt-in companions on trunk next", init: []string{"--topology", "two-env"}, envs: []string{"dev", "prod"}, branch: "next",
			manifest: func(t *testing.T, dir string) {
				writeValidateStub(t, dir)
				editConfig(func() map[string]any {
					m := companions()
					m["trunk_branch"] = "next"
					return m
				}())(t, dir)
			},
		},
		{
			name: "companions plus queue", init: []string{"--topology", "two-env"}, envs: []string{"dev", "prod"}, branch: "main",
			manifest: func(t *testing.T, dir string) {
				writeValidateStub(t, dir)
				editConfig(queueExtra(companions()))(t, dir)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			manifestPath := scaffold(t, dir, tc)

			args := []string{"branch-protection", "--config", manifestPath, "--branch", tc.branch}
			if tc.key != "" {
				args = append(args, "--manifest-key", tc.key)
			}
			stdout, stderr, err := runCLIIn(dir, args...)
			if err != nil {
				t.Fatalf("branch-protection %s: %v\nstdout:\n%s\nstderr:\n%s", tc.name, err, stdout, stderr)
			}

			// The default recommendation is no body at all.
			var payload struct {
				Protection   json.RawMessage `json:"protection"`
				OperatorTodo struct {
					Note                  string   `json:"note"`
					CompleteTheseContexts []string `json:"complete_these_contexts"`
				} `json:"operator_todo"`
			}
			if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
				t.Fatalf("parsing branch-protection output for %s: %v\n%s", tc.name, err, stdout)
			}
			if string(payload.Protection) != "null" {
				t.Fatalf("protection must be null for %s, got: %s", tc.name, payload.Protection)
			}
			if len(payload.OperatorTodo.CompleteTheseContexts) != 0 {
				t.Fatalf("complete_these_contexts must be empty for %s, got: %v", tc.name, payload.OperatorTodo.CompleteTheseContexts)
			}
			if !strings.Contains(payload.OperatorTodo.Note, tc.branch) {
				t.Errorf("note must name the target branch %q for %s, got: %s", tc.branch, tc.name, payload.OperatorTodo.Note)
			}
			if !strings.Contains(payload.OperatorTodo.Note, "--required-check") || !strings.Contains(payload.OperatorTodo.Note, "refuse") {
				t.Errorf("note must name the reconciliation flag and the no-apply condition for %s, got: %s", tc.name, payload.OperatorTodo.Note)
			}

			// Structural producer checks. Every producer the scaffold enables
			// must exist (inspectWorkflow fails on a missing file), and its
			// real trigger shape decides what could ever be required.
			companionCase := tc.name == "opt-in companions on trunk next" || tc.name == "companions plus queue"
			producerNames := map[string]bool{}

			orchestrate := inspectWorkflow(t, dir, "orchestrate.yaml")
			for _, name := range orchestrate.jobNames() {
				producerNames[name] = true
			}
			for _, banned := range []string{"pull_request", "merge_group"} {
				assert.NotContainsf(t, orchestrate.OnKeys, banned,
					"orchestrate.yaml for %s gained a %s trigger; no generated job name can be inferred as a safe trunk requirement while it does, and the guidance must be re-evaluated (#728)", tc.name, banned)
			}
			// The dispatch-only shape is part of the contract: with
			// release_trigger: dispatch the orchestrate run is maintainer-gated,
			// so a restored push trigger would put the emitted jobs back onto
			// ordinary trunk merges — changing what could be inferred as safe to
			// require without the guidance saying so.
			if tc.name == "dispatch-only" {
				assert.Containsf(t, orchestrate.OnKeys, "workflow_dispatch",
					"dispatch-only orchestrate.yaml for %s must run on workflow_dispatch (#728)", tc.name)
				assert.NotContainsf(t, orchestrate.OnKeys, "push",
					"dispatch-only orchestrate.yaml for %s must not run on push; a restored push trigger re-opens the inferred-requirement surface (#728)", tc.name)
			} else {
				assert.Containsf(t, orchestrate.OnKeys, "push",
					"orchestrate.yaml for %s must keep its push trigger; the guidance names it as a non-pull_request producer (#728)", tc.name)
			}

			// Companion producers only exist when the case enables them; when they
			// do, their real shapes are asserted — the expected job exists by its
			// real display name (a removed or renamed producer cannot be
			// reconciled against the guidance), no job carries a gate at all (a
			// constant-false or wrong-event condition would make a seemingly-
			// runnable lane never report), and the trigger/filter shape decides
			// what could ever be required. Their job names join the
			// banned-from-default-emission set.
			companionFiles := []string(nil)
			if companionCase {
				companionFiles = []string{"cascade-validate.yaml", "cascade-pr-preview.yaml", "cascade-reconcile-check.yaml"}
				if tc.name == "companions plus queue" {
					companionFiles = append(companionFiles, "cascade-merge-queue.yaml")
				}
			}
			expectedJobNames := map[string]string{
				"cascade-validate.yaml":        "Validate Manifest",
				"cascade-merge-queue.yaml":     "Merge Queue Validation",
				"cascade-pr-preview.yaml":      "Plan Preview",
				"cascade-reconcile-check.yaml": "Pin Reconcile Detector",
			}
			for _, file := range companionFiles {
				w := inspectWorkflow(t, dir, file)
				assert.Containsf(t, w.jobNames(), expectedJobNames[file],
					"%s for %s must keep its %q job: the guidance reconciles against real producer names, and a removed or renamed job silently voids that reconciliation (#728)", file, tc.name, expectedJobNames[file])
				for _, job := range w.Jobs {
					assert.Emptyf(t, job.If,
						"job %q in %s for %s must be unconditional: a gated job (constant-false, or keyed on an event the workflow never receives) makes a seemingly-runnable lane never report, so the guidance could reconcile a requirement no run can ever satisfy (#728)", job.Key, file, tc.name)
				}
				switch file {
				case "cascade-validate.yaml":
					assert.Containsf(t, w.OnKeys, "pull_request", "%s for %s must run on pull requests for the path-miss control to mean anything (#728)", file, tc.name)
					assert.Equalf(t, []string{".github/manifest.yaml"}, w.PRPaths,
						"%s for %s must filter pull requests to exactly the manifest path: a pull request touching any other file never reports this check, so it must not be required, and a broader filter would void that control (#728)", file, tc.name)
					assert.Equalf(t, []string{"paths"}, w.PRFilterKeys,
						"%s for %s must filter pull requests by paths only: an added activity filter (for example types: [closed]) keeps the path but stops the check from ever reporting on open, pre-merge pull requests, so a required context would silently never run when it matters (#728)", file, tc.name)
				case "cascade-merge-queue.yaml":
					assert.Containsf(t, w.OnKeys, "merge_group", "%s for %s must run on merge groups (#728)", file, tc.name)
					assert.NotContainsf(t, w.OnKeys, "pull_request", "%s for %s must stay group-only; a pull_request trigger would change what its job name could be required for (#728)", file, tc.name)
				default:
					// The PR-facing companions must see ordinary pull requests:
					// an added branch or path restriction would silently narrow
					// which pull requests ever report them.
					assert.Containsf(t, w.OnKeys, "pull_request", "%s for %s must run on pull requests (#728)", file, tc.name)
					assert.Emptyf(t, w.PRFilterKeys, "%s for %s must keep an unfiltered pull_request trigger; an added branch/path restriction hides it from ordinary pull requests (#728)", file, tc.name)
				}
				for _, name := range w.jobNames() {
					producerNames[name] = true
				}
			}

			// No generated producer's real job display name may appear in the
			// default emission: not as a required context, not as a completion
			// placeholder. This pins the null recommendation against the
			// generator's current job names; it is not a rename detector — a
			// renamed producer job still yields a null recommendation here, and
			// the matrix's fixture expectations (not name matching) are what
			// hold the guidance to the generator.
			for name := range producerNames {
				assert.NotContainsf(t, stdout, name,
					"default emission for %s must not contain the real producer job name %q (#728)", tc.name, name)
			}
			assert.NotContainsf(t, stdout, "<inner-job>", "default emission for %s must not contain the placeholder (#728)", tc.name)
			assert.NotContainsf(t, stdout, "jq .protection", "default emission for %s must not suggest piping the null template into a PUT (#728)", tc.name)
		})
	}
}

// TestBranchProtection_ProducerMatrix_CustomKeyAndPath proves a custom manifest
// key and location resolve the same way and still recommend no body.
func TestBranchProtection_ProducerMatrix_CustomKeyAndPath(t *testing.T) {
	dir := t.TempDir()
	stdout, stderr, err := runCLIIn(dir, "init", "--topology", "two-env")
	if err != nil {
		t.Fatalf("init: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	cfg := parseScaffoldedConfig(t, filepath.Join(dir, ".github", "manifest.yaml"), "custom key/path")
	envs := make([]string, 0, len(cfg.Environments))
	for _, e := range cfg.Environments {
		envs = append(envs, e.Name)
	}
	assert.Equal(t, []string{"dev", "prod"}, envs)

	src := filepath.Join(dir, ".github", "manifest.yaml")
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("reading scaffolded manifest: %v", err)
	}
	// Rename the ci: key to platform: and move the file to a custom path.
	renamed := strings.Replace(string(data), "ci:\n", "platform:\n", 1)
	customDir := filepath.Join(dir, "ops")
	if err := os.MkdirAll(customDir, 0o755); err != nil {
		t.Fatalf("creating custom manifest dir: %v", err)
	}
	customPath := filepath.Join(customDir, "manifest.yaml")
	if err := os.WriteFile(customPath, []byte(renamed), 0o644); err != nil {
		t.Fatalf("writing custom manifest: %v", err)
	}

	stdout, stderr, err = runCLIIn(dir, "branch-protection", "--config", customPath, "--manifest-key", "platform", "--branch", "release")
	if err != nil {
		t.Fatalf("branch-protection with custom key/path: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	if !strings.Contains(stdout, `"protection": null`) {
		t.Fatalf("custom key/path emission must still recommend no body, got:\n%s", stdout)
	}
	if !strings.Contains(stdout, "release") {
		t.Errorf("custom-key emission must name the --branch target, got:\n%s", stdout)
	}
}
