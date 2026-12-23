package generate

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stablekernel/cascade/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeBuildWorkflow writes a reusable build workflow under dir, optionally
// declaring an artifact_id workflow_call output.
func writeBuildWorkflow(t *testing.T, dir, name string, withArtifact bool) {
	t.Helper()
	outputs := ""
	if withArtifact {
		outputs = `
    outputs:
      artifact_id:
        description: 'Immutable artifact identifier'
        value: ${{ jobs.build.outputs.artifact_id }}
`
	}
	body := `name: Build ` + name + `
on:
  workflow_call:` + outputs + `
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - run: echo building
`
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".github", "workflows", name+".yaml"), []byte(body), 0o644))
}

// generateOrchestrate builds a one-file generator and returns the emitted
// orchestrate content.
func generateOrchestrate(t *testing.T, cfg *config.TrunkConfig, dir string) string {
	t.Helper()
	content, err := NewGenerator(cfg, dir).Generate()
	require.NoError(t, err)
	return content
}

// TestManifestUpdate_RecordsBuildLeafWithoutArtifactOutput proves the generated
// Update Manifest step records a per-build success leaf even when the build
// declares no artifact_id output (#729). Before the fix, the no-environment
// branch wrote only the aggregate prerelease.sha, so a failed build's attempted
// SHA read back as a successful baseline and the retry skipped the build.
func TestManifestUpdate_RecordsBuildLeafWithoutArtifactOutput(t *testing.T) {
	dir := t.TempDir()
	writeBuildWorkflow(t, dir, "build", false)

	cfg := &config.TrunkConfig{
		TrunkBranch: "main",
		Builds: []config.BuildConfig{
			{Name: "app", Workflow: ".github/workflows/build.yaml", Triggers: []string{"src/**"}},
		},
	}
	content := generateOrchestrate(t, cfg, dir)

	// The build's effective result is threaded as its own env var.
	require.Contains(t, content, "BUILD_RESULT_APP: ${{ needs.build-app.result }}")

	// The prerelease branch records the per-build leaf, gated on the build's
	// effective success, and never on artifact presence. The leaf binds sha
	// AND successful_sha to the same resolved HEAD: the marker is the proof
	// the next setup's base-SHA ladder consults (rebuild-once policy, #729).
	require.Contains(t, content, `if [[ "$BUILD_RESULT_APP" == "success" ]]; then`)
	require.Contains(t, content, `yq eval -i ".$MANIFEST_KEY.state.prerelease.builds.app.sha = \"$HEAD_SHA\"" "$MANIFEST_FILE"`)
	require.Contains(t, content, `yq eval -i ".$MANIFEST_KEY.state.prerelease.builds.app.successful_sha = \"$HEAD_SHA\"" "$MANIFEST_FILE"`)

	// No artifact output declared: no artifact env var is emitted, and the
	// success branch deletes any stale id UNCONDITIONALLY — the env var has
	// no legitimate source on this step, so an ambient value a callback left
	// behind must never be recorded (del() of an absent key is a no-op).
	assert.NotContains(t, content, "BUILD_ARTIFACT_APP: ")
	assert.NotContains(t, content, `if [[ -n "${BUILD_ARTIFACT_APP:-}" ]]; then`,
		"an undeclared output must not trust an ambient env var")
	require.Contains(t, content, `yq eval -i "del(.$MANIFEST_KEY.state.prerelease.builds.app.artifact_id)" "$MANIFEST_FILE"`)
}

// TestManifestUpdate_RecordsBuildLeafWithArtifactOutput proves the
// environment-scoped branch records the build leaf on effective success and
// binds the artifact id only from the winning attempt's own output, guarded by
// a non-empty check so a failed attempt never relabels an old id.
func TestManifestUpdate_RecordsBuildLeafWithArtifactOutput(t *testing.T) {
	dir := t.TempDir()
	writeBuildWorkflow(t, dir, "build", true)

	cfg := &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev"),
		Builds: []config.BuildConfig{
			{Name: "app", Workflow: ".github/workflows/build.yaml", Triggers: []string{"src/**"}},
		},
	}
	content := generateOrchestrate(t, cfg, dir)

	require.Contains(t, content, "BUILD_RESULT_APP: ${{ needs.build-app.result }}")
	require.Contains(t, content, "BUILD_ARTIFACT_APP: ${{ needs.build-app.outputs.artifact_id }}")

	// The per-build leaf write sits inside the effective-success gate...
	gate := `if [[ "$BUILD_RESULT_APP" == "success" ]]; then`
	shaWrite := `yq eval -i ".$MANIFEST_KEY.state.$ENVIRONMENT.builds.app.sha = \"$HEAD_SHA\"" "$MANIFEST_FILE"`
	markerWrite := `yq eval -i ".$MANIFEST_KEY.state.$ENVIRONMENT.builds.app.successful_sha = \"$HEAD_SHA\"" "$MANIFEST_FILE"`
	require.Contains(t, content, gate)
	require.Contains(t, content, shaWrite)
	require.Contains(t, content, markerWrite)

	// ...while the artifact id stays behind its own non-empty guard, so an
	// empty id on a rescued attempt never relabels a previous attempt's id,
	// and a stale id is deleted rather than kept under the new SHA. The
	// value is written through yq's strenv(): the id is data, never
	// expression source (a backslash in an id stays two characters).
	idGuard := `if [[ -n "${BUILD_ARTIFACT_APP:-}" ]]; then`
	idWrite := `yq eval -i ".$MANIFEST_KEY.state.$ENVIRONMENT.builds.app.artifact_id = strenv(BUILD_ARTIFACT_APP)" "$MANIFEST_FILE"`
	idDelete := `yq eval -i "del(.$MANIFEST_KEY.state.$ENVIRONMENT.builds.app.artifact_id)" "$MANIFEST_FILE"`
	require.Contains(t, content, idGuard)
	require.Contains(t, content, idWrite)
	require.Contains(t, content, idDelete)

	gateIdx := strings.Index(content, gate)
	shaIdx := strings.Index(content, shaWrite)
	markerIdx := strings.Index(content, markerWrite)
	guardIdx := strings.Index(content, idGuard)
	idIdx := strings.Index(content, idWrite)
	deleteIdx := strings.Index(content, idDelete)
	require.Greater(t, shaIdx, gateIdx, "build sha write must sit inside the success gate")
	require.Greater(t, markerIdx, shaIdx, "successful_sha must pair with sha inside the same gate")
	require.Greater(t, guardIdx, markerIdx, "artifact guard must follow the marker write")
	require.Greater(t, idIdx, guardIdx, "artifact write must sit inside its own guard")
	require.Greater(t, deleteIdx, idIdx, "the stale-id delete must sit in the guard's else branch")
}

// TestManifestUpdate_BuildResultUsesRetryLadder proves the build's recorded
// result is the ladder's effective result: a retry-shim rescue records success,
// and a manifest without retries stays byte-identical to the bare result read.
func TestManifestUpdate_BuildResultUsesRetryLadder(t *testing.T) {
	dir := t.TempDir()
	writeBuildWorkflow(t, dir, "build", false)

	retries := 2
	cfg := &config.TrunkConfig{
		TrunkBranch: "main",
		Builds: []config.BuildConfig{
			{Name: "app", Workflow: ".github/workflows/build.yaml", Triggers: []string{"src/**"}, Retries: retries},
		},
	}
	content := generateOrchestrate(t, cfg, dir)

	require.Contains(t, content,
		"BUILD_RESULT_APP: ${{ (needs.build-app.result == 'success' || needs.build-app-retry-1.result == 'success' || needs.build-app-retry-2.result == 'success') && 'success' || 'failure' }}",
		"the build's recorded result must be the ladder-wide effective result")

	// The retry shims must be listed in finalize's needs: so the result reads
	// resolve at runtime.
	require.Regexp(t, `needs: \[[^\]]*build-app-retry-2[^\]]*\]`, content)
}

// TestManifestUpdate_PrereleaseBuildLeavesScopedPerComponent proves a
// component's orchestrate file writes its build leaves under its own
// state.components.<name> subtree and never touches a sibling's paths.
func TestManifestUpdate_PrereleaseBuildLeavesScopedPerComponent(t *testing.T) {
	dir := t.TempDir()
	writeBuildWorkflow(t, dir, "build", false)

	alpha := *twoComponentConfig()
	alpha.Environments = nil
	alpha.Builds = []config.BuildConfig{
		{Name: "alpha", Workflow: ".github/workflows/build.yaml", Triggers: []string{"services/alpha/**"}},
	}
	alpha.Deploys = nil
	alpha.Components = map[string]config.ComponentConfig{
		"alpha": {Path: "services/alpha", TagGrammar: &config.TagGrammarConfig{Prefix: strptr("alpha-")}},
		"beta":  {Path: "services/beta", TagGrammar: &config.TagGrammarConfig{Prefix: strptr("beta-")}},
	}
	// The component generators resolve callback workflows relative to the
	// process working directory when baseDir is empty, so chdir into the
	// fixture like plan_test.go does before generating.
	origWd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(origWd) })
	targets, err := orchestrateTargets(&alpha, "", ".github/workflows/orchestrate.yaml", nil, false)
	require.NoError(t, err)
	require.Len(t, targets, 2)
	var content string
	for _, target := range targets {
		if strings.Contains(target.Path, "alpha") {
			alphaContent, err := target.Gen.Generate()
			require.NoError(t, err)
			content = alphaContent
		}
	}
	require.NotEmpty(t, content, "alpha component target missing from the fan-out")

	require.Contains(t, content, `yq eval -i ".$MANIFEST_KEY.state.components.alpha.prerelease.builds.alpha.sha = \"$HEAD_SHA\"" "$MANIFEST_FILE"`)
	require.Contains(t, content, "BUILD_RESULT_ALPHA")
	assert.NotContains(t, content, "components.beta", "component output must never touch a sibling's state subtree")

	// The flat (no components:) environment path keeps its historical shape.
	flat := &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("dev"),
		Builds: []config.BuildConfig{
			{Name: "app", Workflow: ".github/workflows/build.yaml", Triggers: []string{"src/**"}},
		},
	}
	flatContent := generateOrchestrate(t, flat, dir)
	require.Contains(t, flatContent, `yq eval -i ".$MANIFEST_KEY.state.$ENVIRONMENT.builds.app.sha = \"$HEAD_SHA\"" "$MANIFEST_FILE"`)
	assert.NotContains(t, flatContent, "components.alpha")
}

// TestManifestUpdate_ResultKeysAreDisjointFamilies proves the three env-var
// key families (DEPLOY_RESULT_, BUILD_RESULT_, BUILD_ARTIFACT_) cannot collide:
// upper-cased deploy and build names share one namespace, so a deploy named
// "build-result-app" and a build named "app-result" would both have collapsed
// onto BUILD_RESULT_APP_RESULT under the old name-shaped suffix scheme
// (actionlint rejects the duplicate key; #729). The fixture uses exactly those
// two names, asserts both family keys are present and distinct, and re-checks
// the emitted file with actionlint.
func TestManifestUpdate_ResultKeysAreDisjointFamilies(t *testing.T) {
	dir := t.TempDir()
	writeBuildWorkflow(t, dir, "build", false)
	writeBuildWorkflow(t, dir, "deploy", false)

	cfg := &config.TrunkConfig{
		TrunkBranch: "main",
		Builds: []config.BuildConfig{
			{Name: "app-result", Workflow: ".github/workflows/build.yaml", Triggers: []string{"src/**"}},
		},
		Deploys: []config.DeployConfig{
			{Name: "build-result-app", Workflow: ".github/workflows/deploy.yaml", DependsOn: []string{"app-result"}},
		},
	}
	content := generateOrchestrate(t, cfg, dir)

	// Both families emit their own key; neither name-shaped collision exists.
	require.Contains(t, content, "DEPLOY_RESULT_BUILD_RESULT_APP:")
	require.Contains(t, content, "BUILD_RESULT_APP_RESULT:")
	assert.NotContains(t, content, "BUILD_RESULT_APP_RESULT: ${{ needs.deploy-")
	assert.NotContains(t, content, "DEPLOY_RESULT_BUILD_RESULT_APP: ${{ needs.build-")

	// Structural: parse the Update Manifest step's env: block and assert no
	// env var name appears twice. (The previous version of this scan matched
	// zero lines — env entries end in " }}", not ": ${{" — so it proved
	// nothing; this one must see both family keys to be meaningful.)
	stepIdx := strings.Index(content, "- name: Update Manifest")
	require.NotEqual(t, -1, stepIdx, "Update Manifest step missing")
	envIdx := strings.Index(content[stepIdx:], "        env:\n")
	runIdx := strings.Index(content[stepIdx:], "        run: |\n")
	require.GreaterOrEqual(t, envIdx, 0, "env block missing")
	require.Greater(t, runIdx, envIdx, "run block must follow the env block")
	envBlock := content[stepIdx+envIdx : stepIdx+runIdx]
	seen := map[string]bool{}
	envLine := regexp.MustCompile(`^          ([A-Z0-9_]+): `)
	for _, line := range strings.Split(envBlock, "\n") {
		if m := envLine.FindStringSubmatch(line); m != nil {
			require.Falsef(t, seen[m[1]], "env var %s is emitted twice", m[1])
			seen[m[1]] = true
		}
	}
	require.Contains(t, seen, "DEPLOY_RESULT_BUILD_RESULT_APP", "the scan must see the deploy family key")
	require.Contains(t, seen, "BUILD_RESULT_APP_RESULT", "the scan must see the build family key")

	// The repo's own gate: actionlint rejects a duplicate env key. Generate()
	// returns content without writing files, so stage it first.
	path := filepath.Join(t.TempDir(), "orchestrate.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	out, err := exec.Command("actionlint", path).CombinedOutput()
	require.NoErrorf(t, err, "actionlint: %s", out)
}
