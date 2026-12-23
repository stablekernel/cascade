package generate

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stablekernel/cascade/internal/config"
	"github.com/stablekernel/cascade/internal/orchestrate"
	"github.com/stablekernel/cascade/internal/output"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// newOrchestratorForRepo builds a no-environment orchestrator over the
// fixture's manifest, the same entry point the generated setup job uses.
func newOrchestratorForRepo(t *testing.T, repoDir string) (*orchestrate.Orchestrator, error) {
	t.Helper()
	return orchestrate.NewOrchestrator(filepath.Join(repoDir, ".github", "manifest.yaml"), config.DefaultManifestKey, orchestrate.DefaultStateKey)
}

// setupAt runs Setup at sha with the process cwd inside repoDir: the
// orchestrator's git access is cwd-relative for tag discovery and history
// reads (see TestSetup_DryrunTagPresent_DoesNotBreakVersionCalc), so the
// fixture must chdir or the calls would read the cascade repo's own history.
// extractFinalizeJob returns the finalize job block (declaration through the
// last line before the next top-level job), so a test can assert the job's
// own needs:/if: wiring and not just a substring anywhere in the file.
func extractFinalizeJob(t *testing.T, content string) string {
	t.Helper()
	lines := strings.Split(content, "\n")
	start := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == "finalize:" && strings.HasPrefix(line, "  ") {
			start = i
			break
		}
	}
	require.NotEqual(t, -1, start, "generated workflow must carry a finalize job")
	for i := start + 1; i < len(lines); i++ {
		line := lines[i]
		// The next job declaration at the same indent ends the block.
		if strings.HasSuffix(line, ":") && strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "    ") {
			return strings.Join(lines[start:i], "\n")
		}
	}
	return strings.Join(lines[start:], "\n")
}

func setupAt(t *testing.T, repoDir, sha string) *output.SetupResult {
	t.Helper()
	orig, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(repoDir))
	defer func() { _ = os.Chdir(orig) }()
	orch, err := newOrchestratorForRepo(t, repoDir)
	require.NoError(t, err)
	res, err := orch.Setup(sha)
	require.NoError(t, err)
	return res
}

// gitFixtureEnv returns a hermetic git environment: no global config, no
// signing prompts, deterministic identity. Test-subprocess-only.
func gitFixtureEnv() []string {
	return append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=commit.gpgSign", "GIT_CONFIG_VALUE_0=false",
		"GIT_CONFIG_KEY_1=tag.gpgSign", "GIT_CONFIG_VALUE_1=false",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_EDITOR=false",
		"GIT_AUTHOR_NAME=cascade-test", "GIT_AUTHOR_EMAIL=cascade-test@example.com",
		"GIT_COMMITTER_NAME=cascade-test", "GIT_COMMITTER_EMAIL=cascade-test@example.com",
	)
}

// fixtureGit runs a git command in dir and fails the test on error.
func fixtureGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = gitFixtureEnv()
	out, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "git %s: %s", strings.Join(args, " "), out)
	return strings.TrimSpace(string(out))
}

// extractStepHeader returns a named step's YAML header block (the `- name:`
// line through the line before its `run:`/`uses:` body), so a test can assert
// the step's own keys — such as the absence of a scheduling `if:` — without
// matching text inside the script body.
func extractStepHeader(job, stepName string) string {
	lines := strings.Split(job, "\n")
	start := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == "- name: "+stepName {
			start = i
			break
		}
	}
	if start == -1 {
		return ""
	}
	for i := start + 1; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if strings.HasPrefix(trimmed, "run:") || strings.HasPrefix(trimmed, "uses:") {
			return strings.Join(lines[start:i], "\n")
		}
	}
	return strings.Join(lines[start:], "\n")
}

// extractUpdateManifestStep returns the shell body of the generated Update
// Manifest step: everything after its `run: |` marker until the next step at
// the same indent level.
func extractUpdateManifestStep(t *testing.T, content string) string {
	t.Helper()
	lines := strings.Split(content, "\n")
	start := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == "- name: Update Manifest" {
			start = i
			break
		}
	}
	require.NotEqual(t, -1, start, "generated workflow must carry an Update Manifest step")
	runIdx := -1
	for i := start; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "run: |" {
			runIdx = i
			break
		}
	}
	require.NotEqual(t, -1, runIdx, "Update Manifest step must have a run block")
	var body []string
	for i := runIdx + 1; i < len(lines); i++ {
		line := lines[i]
		// Another step (or job) at the same or lower indent ends the block.
		if strings.TrimSpace(line) != "" && !strings.HasPrefix(line, "          ") {
			break
		}
		body = append(body, line)
	}
	// De-indent one level (the step body sits at 10 spaces).
	trimmed := make([]string, 0, len(body))
	for _, line := range body {
		trimmed = append(trimmed, strings.TrimPrefix(line, "          "))
	}
	return strings.Join(trimmed, "\n")
}

// bindNeedsContext substitutes every ${{ }} expression in the script with the
// would-be value GitHub's expression engine produces for this run's needs
// context. Only expressions the fixture mapped are allowed: an unmapped
// expression fails the test rather than silently rendering empty, so the test
// proves the bindings it relies on are the ones the generator emitted.
func bindNeedsContext(t *testing.T, script string, values map[string]string) string {
	t.Helper()
	for {
		start := strings.Index(script, "${{")
		if start == -1 {
			break
		}
		end := strings.Index(script[start:], "}}")
		require.NotEqual(t, -1, end, "unterminated expression")
		end += start
		expr := strings.TrimSpace(script[start+3 : end])
		val, ok := values[expr]
		require.Truef(t, ok, "fixture did not map the emitted expression ${{ %s }}", expr)
		script = script[:start] + val + script[end+2:]
	}
	return script
}

// extractUpdateManifestEnv returns the env: block of the generated Update
// Manifest step as var name -> raw expression body (the text inside ${{ }}).
// Evaluating these through the same bindings as the script — instead of
// injecting hand-computed outcomes — is what makes the roundtrip sensitive to
// an emitted-binding regression: a mutant that binds the base attempt's bare
// result instead of the effective ladder changes what the writer is fed, and
// the state assertions below fail on their own.
func extractUpdateManifestEnv(t *testing.T, content string) map[string]string {
	t.Helper()
	lines := strings.Split(content, "\n")
	start := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == "- name: Update Manifest" {
			start = i
			break
		}
	}
	require.NotEqual(t, -1, start, "generated workflow must carry an Update Manifest step")
	env := map[string]string{}
	inEnv := false
	for i := start + 1; i < len(lines); i++ {
		line := lines[i]
		if strings.TrimSpace(line) == "run: |" {
			break
		}
		if strings.TrimSpace(line) == "env:" {
			inEnv = true
			continue
		}
		if !inEnv {
			continue
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		key, value, ok := strings.Cut(trimmed, ": ")
		require.Truef(t, ok, "env line %q is not KEY: value", trimmed)
		require.Truef(t, strings.HasPrefix(value, "${{") && strings.HasSuffix(value, "}}"),
			"env var %s is not a single expression: %q", key, value)
		env[key] = strings.TrimSpace(value[3 : len(value)-2])
	}
	require.NotEmpty(t, env, "Update Manifest step must carry an env block")
	return env
}

// evaluateStepEnv binds every step env expression against the run's needs
// context, producing the env map the workflow would actually hand the script.
func evaluateStepEnv(t *testing.T, envBlock, bindings map[string]string) map[string]string {
	t.Helper()
	evaluated := make(map[string]string, len(envBlock))
	for name, expr := range envBlock {
		evaluated[name] = bindNeedsContext(t, "${{"+expr+"}}", bindings)
	}
	return evaluated
}

// noEnvRetryManifest writes the #729 round-trip manifest: no environments, two
// src/** builds (app plain, lib with a retry ladder and an artifact_id
// output), no state yet.
func noEnvRetryManifest(t *testing.T, repoDir string) string {
	t.Helper()
	manifest := `ci:
  config:
    trunk_branch: main
    environments: []
    builds:
      - name: app
        workflow: build-app.yaml
        triggers: ["src/**"]
      - name: lib
        workflow: build-lib.yaml
        triggers: ["src/**"]
        retries: 1
    deploys: []
`
	path := filepath.Join(repoDir, ".github", "manifest.yaml")
	require.NoError(t, os.WriteFile(path, []byte(manifest), 0o644))
	return path
}

// runRoundTrip runs the bound Update Manifest script in repoDir with the given
// step env and returns the pushed prerelease state flattened to strings.
func runRoundTrip(t *testing.T, repoDir, script string, env map[string]string) map[string]string {
	t.Helper()
	scriptPath := filepath.Join(repoDir, "update-manifest.sh")
	require.NoError(t, os.WriteFile(scriptPath, []byte(script), 0o755))
	cmd := exec.Command("bash", scriptPath)
	cmd.Dir = repoDir
	cmd.Env = gitFixtureEnv()
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "Update Manifest script failed:\n%s", out)
	// Keep the decision tail visible: a silent "No state changes" exit is
	// indistinguishable from a broken write without it.
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) > 6 {
		lines = lines[len(lines)-6:]
	}
	t.Logf("Update Manifest tail: %s", strings.Join(lines, " | "))

	read := exec.Command("yq", "-o=json", ".ci.state.prerelease", ".github/manifest.yaml")
	read.Dir = repoDir
	read.Env = gitFixtureEnv()
	raw, err2 := read.CombinedOutput()
	require.NoErrorf(t, err2, "yq state read: %s", raw)
	t.Logf("post-round state: %s", strings.TrimSpace(string(raw)))
	var state struct {
		SHA     string `json:"sha"`
		Version string `json:"version"`
		Builds  map[string]struct {
			SHA        string `json:"sha"`
			ArtifactID string `json:"artifact_id"`
		} `json:"builds"`
	}
	require.NoErrorf(t, json.Unmarshal(raw, &state), "state json: %s", raw)
	result := map[string]string{"sha": state.SHA, "version": state.Version}
	for name, leaf := range state.Builds {
		result["build_"+name+"_sha"] = leaf.SHA
		result["build_"+name+"_artifact_id"] = leaf.ArtifactID
	}
	if _, ok := state.Builds["app"]; ok {
		result["build_app_present"] = "true"
	} else {
		result["build_app_present"] = "false"
	}
	return result
}

// TestGeneratedBuildRetryRoundTrip is the #729 acceptance: the REAL generated
// Update Manifest script executes against a local bare origin with local
// callback results mapped through the bindings the generator actually emitted.
//
//   - Round 1 models the first failed run: app's build FAILED, lib's base
//     attempt FAILED and its retry shim RESCUED it, producing artifact
//     sha256:lib\new — a literal backslash on purpose: the id is opaque data,
//     and a writer that interpolated it into yq expression source would parse
//     the backslash as an escape and persist a corrupted value, failing the
//     round-trip equality below. The aggregate prerelease.sha advances (partial progress
//     is real progress), lib's leaf records the WINNING attempt's SHA and id,
//     and app records nothing.
//   - A fresh Setup must reselect app (no proof) and skip lib (proven at
//     HEAD, no changes since).
//   - Round 2 models the retry dispatch where BOTH builds succeed. Both
//     leaves land; a further no-change setup skips both (#351 on leaves).
//   - A cancelled lib in round 3 must not touch lib's leaf.
func TestGeneratedBuildRetryRoundTrip(t *testing.T) {
	repoDir := t.TempDir()
	remoteDir := t.TempDir()
	fixtureGit(t, remoteDir, "init", "--bare", "-b", "main")
	fixtureGit(t, repoDir, "init", "-b", "main")

	// Callbacks: app declares no outputs; lib declares artifact_id.
	appWorkflow := "name: Build app\non:\n  workflow_call:\n"
	libWorkflow := `name: Build lib
on:
  workflow_call:
    outputs:
      artifact_id:
        description: Immutable artifact id
        value: ${{ jobs.build.outputs.artifact_id }}
`
	workflows := filepath.Join(repoDir, ".github", "workflows")
	require.NoError(t, os.MkdirAll(workflows, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(workflows, "build-app.yaml"), []byte(appWorkflow), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(workflows, "build-lib.yaml"), []byte(libWorkflow), 0o644))

	noEnvRetryManifest(t, repoDir)
	parsed, err := config.ParseManifestFile(filepath.Join(repoDir, ".github", "manifest.yaml"), config.DefaultManifestKey)
	require.NoError(t, err)
	content, err := NewGenerator(parsed.Config, repoDir).Generate()
	require.NoError(t, err)

	script := extractUpdateManifestStep(t, content)

	// The builds watch src/**; give the first dispatch an actual src commit.
	require.NoError(t, os.MkdirAll(filepath.Join(repoDir, "src"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "src", "app.go"), []byte("package main\n"), 0o644))

	// First dispatch: HEAD is the src commit; commit the manifest first.
	fixtureGit(t, repoDir, "add", ".")
	fixtureGit(t, repoDir, "commit", "-m", "feat: add src")
	fixtureGit(t, repoDir, "remote", "add", "origin", remoteDir)
	fixtureGit(t, repoDir, "push", "-u", "origin", "main")
	head1 := fixtureGit(t, repoDir, "rev-parse", "HEAD")

	// --- Round 1: app failed; lib failed then rescued by its retry shim. ---
	// Every step env var is evaluated through the EMITTED expressions against
	// this run's needs bindings — the env: block is not paraphrased by hand —
	// so a regression in the emitted ladder (for example binding the base
	// attempt's bare result instead of the effective one) changes what the
	// writer is fed and fails the state assertions below, not a string check.
	bindings := map[string]string{
		"github.event.inputs.dry_run == 'true'": "false",
		"github.actor":                          "cascade-test",
		"github.repository":                     "fixture/repo",
		"secrets.GITHUB_TOKEN":                  "fixture-token",
		"needs.setup.outputs.head_sha":          head1,
		"needs.setup.outputs.version":           "v0.2.0-rc.0",
		"needs.build-app.result":                exitToResult(t, "exit 1"), // a real local callback exit, mapped to GitHub's result vocabulary
		// Ladder entries are keyed by the EMITTED expression text with GitHub's
		// evaluation for this run's outcomes as the value: the effective-result
		// and winning-attempt clauses are what the workflow actually feeds the
		// writer. A generator mutation that changes the emitted expression (for
		// example binding the base attempt's bare result) fails the lookup
		// below instead of passing silently.
		"(needs.build-lib.result == 'success' || needs.build-lib-retry-1.result == 'success') && 'success' || 'failure'":                                                                     "success",
		"(needs.build-lib.result == 'success' && needs.build-lib.outputs.artifact_id) || (needs.build-lib-retry-1.result == 'success' && needs.build-lib-retry-1.outputs.artifact_id) || ''": "sha256:lib\\new",
	}
	bound := bindNeedsContext(t, script, bindings)
	env := evaluateStepEnv(t, extractUpdateManifestEnv(t, content), bindings)
	env["GITHUB_SERVER_URL"] = "https://gitea.invalid"
	env["GITHUB_REF"] = "refs/heads/main"
	state := runRoundTrip(t, repoDir, bound, env)
	assert.Equal(t, head1, state["sha"], "the aggregate attempt record still advances (partial progress)")
	assert.Equal(t, "false", state["build_app_present"], "a failed build records no leaf")
	assert.Equal(t, head1, state["build_lib_sha"], "the rescued build's leaf records the winning attempt's SHA")
	assert.Equal(t, "sha256:lib\\new", state["build_lib_artifact_id"], "the rescued build's id comes from the winning attempt, byte-for-byte (a backslash must survive as data, never as a yq escape)")

	// --- Fresh setup after the state-only commit: reselect app, skip lib. ---
	fixtureGit(t, repoDir, "fetch", "origin", "main")
	fixtureGit(t, repoDir, "reset", "--hard", "origin/main")
	head2 := fixtureGit(t, repoDir, "rev-parse", "HEAD")
	require.NotEqual(t, head1, head2, "the state commit advanced HEAD")

	res := setupAt(t, repoDir, head2)
	assert.True(t, res.RunBuilds["app"], "app has no build proof: the retry must reselect it, not skip on the attempt record")
	assert.Empty(t, res.BaseSHAs["build_app"], "the attempted SHA must not become app's baseline")
	assert.False(t, res.RunBuilds["lib"], "lib is proven at HEAD with no changes since: the skip is genuine")

	// --- Round 2: the retry dispatch where BOTH builds succeed. ---
	bindings2 := map[string]string{
		"github.event.inputs.dry_run == 'true'": "false",
		"github.actor":                          "cascade-test",
		"github.repository":                     "fixture/repo",
		"secrets.GITHUB_TOKEN":                  "fixture-token",
		"needs.setup.outputs.head_sha":          head2,
		"needs.setup.outputs.version":           "v0.2.0-rc.1",
		"needs.build-app.result":                exitToResult(t, "exit 0"), // real exit 0
		"(needs.build-lib.result == 'success' || needs.build-lib-retry-1.result == 'success') && 'success' || 'failure'":                                                                     exitToResult(t, "exit 0"), // the rescued ladder's winning attempt also exited 0
		"(needs.build-lib.result == 'success' && needs.build-lib.outputs.artifact_id) || (needs.build-lib-retry-1.result == 'success' && needs.build-lib-retry-1.outputs.artifact_id) || ''": "sha256:lib\\new2",
	}
	bound2 := bindNeedsContext(t, script, bindings2)
	env2 := evaluateStepEnv(t, extractUpdateManifestEnv(t, content), bindings2)
	env2["GITHUB_SERVER_URL"] = "https://gitea.invalid"
	env2["GITHUB_REF"] = "refs/heads/main"
	state2 := runRoundTrip(t, repoDir, bound2, env2)
	assert.Equal(t, head2, state2["build_app_sha"], "a successful build records its leaf")
	assert.Empty(t, state2["build_app_artifact_id"], "app declares no artifact output; no id is invented")
	assert.Equal(t, "sha256:lib\\new2", state2["build_lib_artifact_id"], "a fresh successful id replaces the old binding under the new SHA")

	// --- No-change re-dispatch: both proven leaves skip (#351). ---
	fixtureGit(t, repoDir, "fetch", "origin", "main")
	fixtureGit(t, repoDir, "reset", "--hard", "origin/main")
	head3 := fixtureGit(t, repoDir, "rev-parse", "HEAD")

	res2 := setupAt(t, repoDir, head3)
	assert.False(t, res2.RunBuilds["app"], "app's proven leaf anchors the no-change skip")
	assert.False(t, res2.RunBuilds["lib"], "lib's proven leaf anchors the no-change skip")

	// --- Round 3: a cancelled lib must not touch its leaf. ---
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "src", "more.go"), []byte("package main\n\nfunc More() {}\n"), 0o644))
	fixtureGit(t, repoDir, "add", ".")
	fixtureGit(t, repoDir, "commit", "-m", "feat: more src")
	fixtureGit(t, repoDir, "push", "origin", "main")
	head4 := fixtureGit(t, repoDir, "rev-parse", "HEAD")

	bindings3 := map[string]string{
		"github.event.inputs.dry_run == 'true'": "false",
		"github.actor":                          "cascade-test",
		"github.repository":                     "fixture/repo",
		"secrets.GITHUB_TOKEN":                  "fixture-token",
		"needs.setup.outputs.head_sha":          head4,
		"needs.setup.outputs.version":           "v0.3.0-rc.0",
		"needs.build-app.result":                "success",
		"(needs.build-lib.result == 'success' || needs.build-lib-retry-1.result == 'success') && 'success' || 'failure'":                                                                     "failure",
		"(needs.build-lib.result == 'success' && needs.build-lib.outputs.artifact_id) || (needs.build-lib-retry-1.result == 'success' && needs.build-lib-retry-1.outputs.artifact_id) || ''": "",
	}
	bound3 := bindNeedsContext(t, script, bindings3)
	env3 := evaluateStepEnv(t, extractUpdateManifestEnv(t, content), bindings3)
	env3["GITHUB_SERVER_URL"] = "https://gitea.invalid"
	env3["GITHUB_REF"] = "refs/heads/main"
	state3 := runRoundTrip(t, repoDir, bound3, env3)
	assert.Equal(t, head4, state3["build_app_sha"], "the successful app advances its leaf")
	assert.Equal(t, head2, state3["build_lib_sha"], "a cancelled build never advances its leaf: it keeps its own last successful build's SHA")
	assert.Equal(t, "sha256:lib\\new2", state3["build_lib_artifact_id"], "the cancelled attempt's stale id stays put")

	// --- Round 4: a rescued success with an EMPTY id capture must DELETE the
	// stale id. The old keep-on-empty behavior paired sha256:lib\new2 with the
	// new SHA — the exact stale-id/SHA mismatch preflight and publish would
	// then thread downstream. Git history says these bytes never shipped
	// under that id.
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "src", "even_more.go"), []byte("package main\n\nfunc EvenMore() {}\n"), 0o644))
	fixtureGit(t, repoDir, "add", ".")
	fixtureGit(t, repoDir, "commit", "-m", "feat: even more src")
	fixtureGit(t, repoDir, "push", "origin", "main")
	head5 := fixtureGit(t, repoDir, "rev-parse", "HEAD")

	bindings4 := map[string]string{
		"github.event.inputs.dry_run == 'true'": "false",
		"github.actor":                          "cascade-test",
		"github.repository":                     "fixture/repo",
		"secrets.GITHUB_TOKEN":                  "fixture-token",
		"needs.setup.outputs.head_sha":          head5,
		"needs.setup.outputs.version":           "v0.4.0-rc.0",
		"needs.build-app.result":                "success",
		"(needs.build-lib.result == 'success' || needs.build-lib-retry-1.result == 'success') && 'success' || 'failure'":                                                                     "success",
		"(needs.build-lib.result == 'success' && needs.build-lib.outputs.artifact_id) || (needs.build-lib-retry-1.result == 'success' && needs.build-lib-retry-1.outputs.artifact_id) || ''": "",
	}
	bound4 := bindNeedsContext(t, script, bindings4)
	env4 := evaluateStepEnv(t, extractUpdateManifestEnv(t, content), bindings4)
	env4["GITHUB_SERVER_URL"] = "https://gitea.invalid"
	env4["GITHUB_REF"] = "refs/heads/main"
	state4 := runRoundTrip(t, repoDir, bound4, env4)
	assert.Equal(t, head5, state4["build_lib_sha"], "the rescued build advances its leaf")
	assert.Empty(t, state4["build_lib_artifact_id"],
		"an empty winning capture deletes the stale id instead of pairing it with the new SHA")

	// --- Round 5: a dry-run dispatch previews the edit and never pushes. ---
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "src", "last.go"), []byte("package main\n\nfunc Last() {}\n"), 0o644))
	fixtureGit(t, repoDir, "add", ".")
	fixtureGit(t, repoDir, "commit", "-m", "feat: last src")
	fixtureGit(t, repoDir, "push", "origin", "main")
	head6 := fixtureGit(t, repoDir, "rev-parse", "HEAD")
	remoteBefore := fixtureGit(t, repoDir, "rev-parse", "origin/main")

	bindings5 := map[string]string{
		"github.event.inputs.dry_run == 'true'": "true",
		"github.actor":                          "cascade-test",
		"github.repository":                     "fixture/repo",
		"secrets.GITHUB_TOKEN":                  "fixture-token",
		"needs.setup.outputs.head_sha":          head6,
		"needs.setup.outputs.version":           "v0.5.0-rc.0",
		"needs.build-app.result":                "success",
		"(needs.build-lib.result == 'success' || needs.build-lib-retry-1.result == 'success') && 'success' || 'failure'":                                                                     "failure",
		"(needs.build-lib.result == 'success' && needs.build-lib.outputs.artifact_id) || (needs.build-lib-retry-1.result == 'success' && needs.build-lib-retry-1.outputs.artifact_id) || ''": "",
	}
	bound5 := bindNeedsContext(t, script, bindings5)
	env5 := evaluateStepEnv(t, extractUpdateManifestEnv(t, content), bindings5)
	env5["GITHUB_SERVER_URL"] = "https://gitea.invalid"
	env5["GITHUB_REF"] = "refs/heads/main"
	state5 := runRoundTrip(t, repoDir, bound5, env5)
	assert.Equal(t, head6, state5["build_app_sha"], "the dry-run preview applies the edit to the local working copy")
	assert.Equal(t, remoteBefore, fixtureGit(t, repoDir, "rev-parse", "origin/main"),
		"a dry-run dispatch must exit before the commit/push loop: origin/main is untouched")
}

// TestGeneratedBuildHistoryScopes proves the per-component fan-out keeps build
// history scoped: component alpha's orchestrate file wires its own build
// result/artifact bindings (ladder-aware when the build retries), and beta's
// file never references alpha's jobs or state subtree.
func TestGeneratedBuildHistoryScopes(t *testing.T) {
	dir := t.TempDir()
	writeBuildWorkflow(t, dir, "build", true)

	alpha := *twoComponentConfig()
	alpha.Environments = nil
	alpha.Builds = nil
	alpha.Deploys = nil
	// Each component declares its OWN build: a component without builds
	// inherits the root's, so a shared root build would appear in both files
	// by design (inheritance, not a scoping bug).
	alpha.Components = map[string]config.ComponentConfig{
		"alpha": {
			Path: "services/alpha", TagGrammar: &config.TagGrammarConfig{Prefix: strptr("alpha-")},
			Builds: []config.BuildConfig{
				{Name: "alpha", Workflow: ".github/workflows/build.yaml", Triggers: []string{"services/alpha/**"}, Retries: 1},
			},
		},
		"beta": {
			Path: "services/beta", TagGrammar: &config.TagGrammarConfig{Prefix: strptr("beta-")},
			Builds: []config.BuildConfig{
				{Name: "beta", Workflow: ".github/workflows/build.yaml", Triggers: []string{"services/beta/**"}},
			},
		},
	}

	origWd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(origWd) })

	targets, err := orchestrateTargets(&alpha, "", ".github/workflows/orchestrate.yaml", nil, false)
	require.NoError(t, err)
	require.Len(t, targets, 2)

	files := map[string]string{}
	for _, target := range targets {
		body, err := target.Gen.Generate()
		require.NoError(t, err)
		files[target.Path] = body
	}

	alphaBody := files[".github/workflows/orchestrate-alpha.yaml"]
	require.NotEmpty(t, alphaBody)
	betaBody := files[".github/workflows/orchestrate-beta.yaml"]
	require.NotEmpty(t, betaBody)

	// Alpha: ladder-aware result, winning-attempt artifact binding, scoped
	// state path.
	require.Contains(t, alphaBody,
		"BUILD_RESULT_ALPHA: ${{ (needs.build-alpha.result == 'success' || needs.build-alpha-retry-1.result == 'success') && 'success' || 'failure' }}")
	require.Contains(t, alphaBody,
		"BUILD_ARTIFACT_ALPHA: ${{ (needs.build-alpha.result == 'success' && needs.build-alpha.outputs.artifact_id) || (needs.build-alpha-retry-1.result == 'success' && needs.build-alpha-retry-1.outputs.artifact_id) || '' }}")
	require.Contains(t, alphaBody, `state.components.alpha.prerelease.builds.alpha.sha`)

	// Beta: its own bindings only; no alpha jobs, no alpha subtree, and no
	// retry ladder (beta's build has no retries configured).
	require.Contains(t, betaBody, "BUILD_RESULT_BETA: ${{ needs.build-beta.result }}")
	assert.NotContains(t, betaBody, "build-alpha")
	assert.NotContains(t, betaBody, "components.alpha")
}

// TestGeneratedBuildStateScopedRoundTrip proves the per-component writer's
// scoped write against the PERSISTED manifest: alpha's generated Update
// Manifest step, driven by the env its own emitted expressions produce from
// this run's needs bindings, must land alpha's build leaf under
// state.components.alpha.prerelease and leave beta's row byte-identical —
// read back from origin/main, not from test-injected state. A mutant that
// writes the flat (unscoped) path fails here on its own: the scoped subtree
// it was supposed to create never appears on the remote.
func TestGeneratedBuildStateScopedRoundTrip(t *testing.T) {
	repoDir := t.TempDir()
	remoteDir := t.TempDir()
	fixtureGit(t, remoteDir, "init", "--bare", "-b", "main")
	fixtureGit(t, repoDir, "init", "-b", "main")
	writeBuildWorkflow(t, repoDir, "build", true)

	cfg := *twoComponentConfig()
	cfg.Environments = nil
	cfg.Builds = nil
	cfg.Deploys = nil
	cfg.Components = map[string]config.ComponentConfig{
		"alpha": {
			Path: "services/alpha", TagGrammar: &config.TagGrammarConfig{Prefix: strptr("alpha-")},
			Builds: []config.BuildConfig{
				{Name: "alpha", Workflow: ".github/workflows/build.yaml", Triggers: []string{"services/alpha/**"}, Retries: 1},
			},
		},
		"beta": {
			Path: "services/beta", TagGrammar: &config.TagGrammarConfig{Prefix: strptr("beta-")},
			Builds: []config.BuildConfig{
				{Name: "beta", Workflow: ".github/workflows/build.yaml", Triggers: []string{"services/beta/**"}},
			},
		},
	}

	targets, err := orchestrateTargets(&cfg, repoDir, ".github/workflows/orchestrate.yaml", nil, false)
	require.NoError(t, err)
	bodies := map[string]string{}
	for _, target := range targets {
		body, err := target.Gen.Generate()
		require.NoError(t, err)
		bodies[target.Path] = body
	}
	alphaBody := bodies[".github/workflows/orchestrate-alpha.yaml"]
	require.NotEmpty(t, alphaBody)

	// Seed a beta state row so the scoped write has a sibling to preserve, and
	// a src commit so alpha's build has a reason to run.
	require.NoError(t, os.MkdirAll(filepath.Join(repoDir, "services/alpha"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "services/alpha", "a.go"), []byte("package alpha\n"), 0o644))
	betaRow := "      beta:\n        prerelease:\n          sha: seed000000000000000000000000000000000000000\n          version: beta-0.1.0\n"
	manifest := "ci:\n  config:\n    trunk_branch: main\n    environments: []\n  state:\n    components:\n" + betaRow
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".github", "manifest.yaml"), []byte(manifest), 0o644))
	fixtureGit(t, repoDir, "add", ".")
	fixtureGit(t, repoDir, "commit", "-m", "feat: seed components")
	fixtureGit(t, repoDir, "remote", "add", "origin", remoteDir)
	fixtureGit(t, repoDir, "push", "-u", "origin", "main")
	head1 := fixtureGit(t, repoDir, "rev-parse", "HEAD")

	bindings := map[string]string{
		"github.event.inputs.dry_run == 'true'": "false",
		"github.actor":                          "cascade-test",
		"github.repository":                     "fixture/repo",
		"secrets.GITHUB_TOKEN":                  "fixture-token",
		"needs.setup.outputs.head_sha":          head1,
		"needs.setup.outputs.version":           "alpha-0.2.0-rc.0",
		// Ladder entries are keyed by the EMITTED expression text with GitHub's
		// evaluation for this run's outcomes as the value: the effective-result
		// and winning-attempt clauses are what the workflow actually feeds the
		// writer. A generator mutation that changes the emitted expression (for
		// example binding the base attempt's bare result) fails the lookup
		// below instead of passing silently.
		"(needs.build-alpha.result == 'success' || needs.build-alpha-retry-1.result == 'success') && 'success' || 'failure'":                                                                         "success",
		"(needs.build-alpha.result == 'success' && needs.build-alpha.outputs.artifact_id) || (needs.build-alpha-retry-1.result == 'success' && needs.build-alpha-retry-1.outputs.artifact_id) || ''": "sha256:alpha-win",
	}
	script := extractUpdateManifestStep(t, alphaBody)
	bound := bindNeedsContext(t, script, bindings)
	env := evaluateStepEnv(t, extractUpdateManifestEnv(t, alphaBody), bindings)
	env["GITHUB_SERVER_URL"] = "https://gitea.invalid"
	env["GITHUB_REF"] = "refs/heads/main"
	runRoundTrip(t, repoDir, bound, env)

	// Read the PERSISTED manifest from origin/main: the write the workflow
	// pushed is the one that counts, not the local working copy.
	persisted := fixtureGit(t, repoDir, "show", "origin/main:.github/manifest.yaml")
	read := exec.Command("yq", "-o=json", ".ci.state.components", "-")
	read.Stdin = strings.NewReader(persisted)
	read.Env = gitFixtureEnv()
	raw, err := read.CombinedOutput()
	require.NoErrorf(t, err, "yq components read: %s", raw)
	var components struct {
		Alpha struct {
			Prerelease struct {
				SHA     string `json:"sha"`
				Version string `json:"version"`
				Builds  map[string]struct {
					SHA        string `json:"sha"`
					ArtifactID string `json:"artifact_id"`
				} `json:"builds"`
			} `json:"prerelease"`
		} `json:"alpha"`
		Beta json.RawMessage `json:"beta"`
	}
	require.NoErrorf(t, json.Unmarshal(raw, &components), "components json: %s", raw)
	assert.Equal(t, head1, components.Alpha.Prerelease.SHA, "alpha's scoped row advances on the remote")
	assert.Equal(t, head1, components.Alpha.Prerelease.Builds["alpha"].SHA, "alpha's build leaf is scoped under components.alpha")
	assert.Equal(t, "sha256:alpha-win", components.Alpha.Prerelease.Builds["alpha"].ArtifactID, "the winning attempt's id is scoped under alpha")
	assert.JSONEq(t, `{"prerelease":{"sha":"seed000000000000000000000000000000000000000","version":"beta-0.1.0"}}`, string(components.Beta),
		"beta's row is byte-preserved: alpha's writer never touches its sibling")
}

// exitToResult runs a real local command and maps its observed exit status to
// the needs-result value GitHub derives from the same signal: exit 0 is
// success, any nonzero exit is failure. The roundtrip feeds these outcomes
// through the emitted bindings instead of hand-picking result strings, so a
// generator mutation that changes what the writer is fed fails the state
// assertions on its own.
func exitToResult(t *testing.T, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "callback.sh")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/bash\n"+script+"\n"), 0o755))
	err := exec.Command(path).Run()
	if err != nil {
		var ee *exec.ExitError
		require.ErrorAs(t, err, &ee, "the local callback must fail via exit status")
		return "failure"
	}
	return "success"
}

// seedProvenLeafManifest writes the fixture manifest for the gate-control test:
// single app build (no declared outputs), a prior proven leaf at priorSHA
// (sha == successful_sha) carrying a stale artifact_id from an older run.
func seedProvenLeafManifest(t *testing.T, dir string, envs []config.EnvironmentEntry, priorSHA, staleID string) string {
	t.Helper()
	envDecl := "    environments: []\n"
	envRow := ""
	// Quote every SHA: an all-digit hex revision is valid and YAML would
	// otherwise parse it as a number, breaking the JSON read-back.
	if len(envs) > 0 {
		envDecl = "    environments: [dev]\n"
		envRow = `
    dev:
      sha: "` + priorSHA + `"
      version: v0.1.0
      builds:
        app:
          sha: "` + priorSHA + `"
          successful_sha: "` + priorSHA + `"
          artifact_id: ` + staleID + `
`
	} else {
		envRow = `
    prerelease:
      sha: "` + priorSHA + `"
      version: v0.1.0-rc.0
      builds:
        app:
          sha: "` + priorSHA + `"
          successful_sha: "` + priorSHA + `"
          artifact_id: ` + staleID + `
`
	}
	manifest := `ci:
  config:
    trunk_branch: main
` + envDecl + `    builds:
      - name: app
        workflow: build.yaml
        triggers: ["src/**"]
    deploys: []
  state:` + envRow
	path := filepath.Join(dir, ".github", "manifest.yaml")
	require.NoError(t, os.WriteFile(path, []byte(manifest), 0o644))
	return path
}

// TestGeneratedBuildGate_AdvancesOnlyOnProvenSuccess is the direct
// non-success control the roundtrip's ladder bindings cannot express: the
// shell gate the generator emits receives GitHub's raw needs-result
// vocabulary — success/failure derived from REAL local command exits,
// skipped/cancelled from the scheduler states that never run a command, and
// the empty string a missing binding renders as — against a manifest with a
// prior proven leaf. The leaf may advance only on "success"; every other
// value must preserve the previous tuple exactly (sha, successful_sha and the
// stale artifact_id). This kills the != failure mutation in BOTH emitted
// branches: a gate that admitted skipped/cancelled/empty would advance the
// leaf and fail the prior-state assertion (#729).
func TestGeneratedBuildGate_AdvancesOnlyOnProvenSuccess(t *testing.T) {
	const priorSHA = "1111111111111111111111111111111111111111"
	const staleID = "sha256:stale-id"

	successResult := exitToResult(t, "exit 0")
	failureResult := exitToResult(t, "exit 1")
	cases := []struct {
		name   string
		result string
		set    bool // false models a binding that renders empty/unset
	}{
		{"real exit 0 records success", successResult, true},
		{"real exit 1 records nothing", failureResult, true},
		{"skipped job records nothing", "skipped", true},
		{"cancelled job records nothing", "cancelled", true},
		{"empty binding records nothing", "", true},
		{"unset binding records nothing", "", false},
	}

	for _, branch := range []struct {
		name   string
		envs   []config.EnvironmentEntry
		envRow string // the state key this branch writes under
	}{
		{name: "prerelease branch", envs: nil, envRow: "prerelease"},
		{name: "environment branch", envs: config.EnvNames("dev"), envRow: "dev"},
	} {
		t.Run(branch.name, func(t *testing.T) {
			dir := t.TempDir()
			writeBuildWorkflow(t, dir, "build", false) // app declares NO outputs
			cfg := &config.TrunkConfig{
				TrunkBranch:  "main",
				Environments: branch.envs,
				Builds: []config.BuildConfig{
					{Name: "app", Workflow: ".github/workflows/build.yaml", Triggers: []string{"src/**"}},
				},
			}
			content := generateOrchestrate(t, cfg, dir)
			script := extractUpdateManifestStep(t, content)
			envBlock := extractUpdateManifestEnv(t, content)
			headSHA := priorSHA + "2222"

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					manifestPath := seedProvenLeafManifest(t, dir, branch.envs, priorSHA, staleID)
					// The generated script runs git config/diff against the
					// working repo; give the fixture a commit so the dry-run
					// preview's `git --no-pager diff` has a HEAD to diff against.
					fixtureGit(t, dir, "init", "-b", "main")
					fixtureGit(t, dir, "add", ".")
					// Later subtests re-seed a byte-identical manifest, so the
					// seed commit may be empty; the dry-run edit only needs a
					// repo with a HEAD for its `git diff` preview.
					fixtureGit(t, dir, "commit", "--allow-empty", "-m", "chore: seed manifest")

					bind := map[string]string{
						"github.event.inputs.dry_run == 'true'": "true", // preview: apply locally, never push
						"github.actor":                          "cascade-test",
						"github.repository":                     "fixture/repo",
						"secrets.GITHUB_TOKEN":                  "fixture-token",
						"needs.setup.outputs.head_sha":          headSHA,
						"needs.setup.outputs.version":           "v0.2.0-rc.0",
						"needs.build-app.result":                "success",
					}
					if len(branch.envs) > 0 {
						bind["github.event.inputs.environment || 'dev'"] = "dev"
					}
					bound := bindNeedsContext(t, script, bind)
					env := evaluateStepEnv(t, envBlock, bind)
					// The DIRECT control: override the evaluated env var with
					// GitHub's raw needs-result value for this case. The shell
					// gate must judge exactly this value.
					if tc.set {
						env["BUILD_RESULT_APP"] = tc.result
					} else {
						delete(env, "BUILD_RESULT_APP")
					}
					// Ambient-injection control: the app build declares NO
					// artifact_id output, so the emitted step env must never
					// forward BUILD_ARTIFACT_APP — but a callback or earlier step
					// could leave one in the environment. Inject one here: a
					// writer that checks ${BUILD_ARTIFACT_APP:-} on an undeclared
					// output records this junk on success instead of deleting the
					// stale id (the `ambient` mutation), and the success assertion
					// below fails.
					env["BUILD_ARTIFACT_APP"] = "ambient-injection"
					env["GITHUB_SERVER_URL"] = "https://gitea.invalid"
					env["GITHUB_REF"] = "refs/heads/main"
					_ = runRoundTrip(t, dir, bound, env)

					// Extract the env row through yq: the manifest on disk is
					// YAML, and the row under test is one subtree of it.
					rowSel := map[bool]string{true: ".ci.state.dev", false: ".ci.state.prerelease"}[len(branch.envs) > 0]
					read := exec.Command("yq", "-o=json", rowSel, manifestPath)
					read.Dir = dir
					read.Env = gitFixtureEnv()
					out, err := read.CombinedOutput()
					require.NoErrorf(t, err, "yq state read: %s", out)
					var envRow struct {
						Builds map[string]struct {
							SHA           string `json:"sha"`
							SuccessfulSHA string `json:"successful_sha"`
							ArtifactID    string `json:"artifact_id"`
						} `json:"builds"`
					}
					require.NoErrorf(t, json.Unmarshal(out, &envRow), "state json: %s", out)
					require.Len(t, envRow.Builds, 1, "the app build leaf must exist")
					leaf := envRow.Builds["app"]

					if tc.set && tc.result == "success" {
						// A real success records the pair AND drops the stale id
						// (the build declares no output; a kept id would pair the
						// old artifact's identity with this run's SHA).
						assert.Equal(t, headSHA, leaf.SHA)
						assert.Equal(t, headSHA, leaf.SuccessfulSHA)
						assert.Empty(t, leaf.ArtifactID, "success with no fresh id deletes the stale id")
					} else {
						// Every non-success preserves the previous tuple exactly.
						assert.Equal(t, priorSHA, leaf.SHA, "non-success must not advance sha")
						assert.Equal(t, priorSHA, leaf.SuccessfulSHA, "non-success must not forge the proof marker")
						assert.Equal(t, staleID, leaf.ArtifactID, "non-success must preserve the prior artifact id")
					}
				})
			}
		})
	}
}

// TestGeneratedBuildAllFailed_RoundTrip is the single-build complement to
// TestGeneratedBuildRetryRoundTrip: with ONE build and no successful sibling,
// a mistaken "at least one success" guard or a bare aggregate write would have
// nothing else to hide behind. The generated finalize job runs always() &&
// needs.setup.result == 'success' (#729), so a run whose only build failed
// with a real nonzero exit still commits state — the aggregate attempt record
// advances, no build leaf may appear, and a fresh Setup at that state commit
// must reselect the build instead of treating the attempt as proof.
func TestGeneratedBuildAllFailed_RoundTrip(t *testing.T) {
	repoDir := t.TempDir()
	remoteDir := t.TempDir()
	fixtureGit(t, remoteDir, "init", "--bare", "-b", "main")
	fixtureGit(t, repoDir, "init", "-b", "main")

	writeBuildWorkflow(t, repoDir, "build-app", false) // no artifact output
	manifest := `ci:
  config:
    trunk_branch: main
    environments: []
    builds:
      - name: app
        workflow: build-app.yaml
        triggers: ["src/**"]
    deploys: []
`
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".github", "manifest.yaml"), []byte(manifest), 0o644))
	parsed, err := config.ParseManifestFile(filepath.Join(repoDir, ".github", "manifest.yaml"), config.DefaultManifestKey)
	require.NoError(t, err)
	content, err := NewGenerator(parsed.Config, repoDir).Generate()
	require.NoError(t, err)

	// Structural gate: finalize must be scheduled even when the build failed.
	// If always() were dropped, the writer would never run and the assertions
	// below could not distinguish "writer skipped the leaf" from "writer never
	// ran". The gate keeps setup success so a cancelled setup writes nothing.
	// The EXACT line is pinned: a suffix match would let a mutant add
	// `&& needs.build-app.result == 'success'` (making the writer skip the
	// attempt record on the very failure it exists to record) while still
	// containing the shorter success prefix.
	finalizeJob := extractFinalizeJob(t, content)
	require.Regexp(t, `(?m)^\s*if: always\(\) && needs\.setup\.result == 'success'$`, finalizeJob,
		"the finalize gate must require exactly setup success — never the build's, or a failed build would skip its own attempt record")
	// The finalize job must DECLARE the build AND setup in its needs:, or
	// GitHub could not resolve needs.build-app.* in the Update Manifest gate
	// and the local script binding below would silently paper over the gap.
	// Dropping setup would leave the gate unresolvable; dropping the build
	// would hide its result from the record.
	require.Contains(t, finalizeJob, "needs: [setup, build-app]",
		"finalize needs must declare both setup and the build job, in the emitted order")
	// The Update Manifest STEP must carry no gate of its own: the job-level
	// always()+setup-success gate is the only scheduling decision. A step-level
	// `if: needs.build-app.result == 'success'` would silently skip the writer
	// on the failed build this workflow exists to record.
	require.NotContains(t, extractStepHeader(finalizeJob, "Update Manifest"), "if:",
		"the Update Manifest step must stay ungated: the finalize job's own always()+setup-success gate schedules it")

	script := extractUpdateManifestStep(t, content)
	require.NoError(t, os.MkdirAll(filepath.Join(repoDir, "src"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "src", "app.go"), []byte("package main\n"), 0o644))
	fixtureGit(t, repoDir, "add", ".")
	fixtureGit(t, repoDir, "commit", "-m", "feat: add src")
	fixtureGit(t, repoDir, "remote", "add", "origin", remoteDir)
	fixtureGit(t, repoDir, "push", "-u", "origin", "main")
	head1 := fixtureGit(t, repoDir, "rev-parse", "HEAD")

	// Bind every emitted expression to THIS run's would-be values: the only
	// build failed with a real local nonzero exit, and dry_run is false.
	bindings := map[string]string{
		"github.event.inputs.dry_run == 'true'": "false",
		"github.actor":                          "cascade-test",
		"github.repository":                     "fixture/repo",
		"secrets.GITHUB_TOKEN":                  "fixture-token",
		"needs.setup.outputs.head_sha":          head1,
		"needs.setup.outputs.version":           "v0.1.0-rc.0",
		"needs.build-app.result":                exitToResult(t, "exit 1"),
	}
	bound := bindNeedsContext(t, script, bindings)
	env := evaluateStepEnv(t, extractUpdateManifestEnv(t, content), bindings)
	env["GITHUB_SERVER_URL"] = "https://gitea.invalid"
	env["GITHUB_REF"] = "refs/heads/main"

	state := runRoundTrip(t, repoDir, bound, env)
	assert.Equal(t, head1, state["sha"],
		"the aggregate attempt record advances even when the only build failed")
	assert.Equal(t, "false", state["build_app_present"],
		"a failed build records no leaf: the attempt is not proof (#729)")

	// Reload from the actual origin, not the working copy: the next dispatch
	// checks out the state commit the finalize push created.
	fixtureGit(t, repoDir, "fetch", "origin", "main")
	fixtureGit(t, repoDir, "reset", "--hard", "origin/main")
	head2 := fixtureGit(t, repoDir, "rev-parse", "HEAD")
	require.NotEqual(t, head1, head2, "the state commit advanced origin/main")
	// The state commit must be EXACTLY one manifest-only commit on top of the
	// attempted source revision: an extra source commit landing in between
	// (a concurrent trunk push) would make the recorded attempt SHA point at
	// a revision the run never built, and the assertion below could not
	// catch it.
	require.Equal(t, head1, fixtureGit(t, repoDir, "rev-parse", "HEAD^"),
		"the state commit must sit directly on the attempted source revision")
	require.Equal(t, ".github/manifest.yaml", fixtureGit(t, repoDir, "diff", "--name-only", "HEAD^", "HEAD"),
		"the state commit must touch only the manifest")
	// The origin row is the authoritative read: the aggregate attempt record
	// advanced, and the failed build still has no leaf on the REMOTE manifest
	// (not just the local working copy).
	originRow := fixtureGit(t, repoDir, "show", "origin/main:.github/manifest.yaml")
	require.Contains(t, originRow, "sha: "+head1, "origin aggregate attempt record must carry the attempted SHA")
	var originState struct {
		CI struct {
			State map[string]struct {
				Builds map[string]json.RawMessage `yaml:"builds"`
			} `yaml:"state"`
		} `yaml:"ci"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(originRow), &originState))
	originPre, ok := originState.CI.State["prerelease"]
	require.True(t, ok, "origin manifest must carry the prerelease attempt row")
	require.Empty(t, originPre.Builds, "origin must record no app build leaf for the failed build")

	res := setupAt(t, repoDir, head2)
	assert.True(t, res.RunBuilds["app"],
		"the unproven build must be reselected after the failed run's state commit")
	assert.Empty(t, res.BaseSHAs["build_app"],
		"the attempted SHA must not become the build's baseline (#729)")
}
