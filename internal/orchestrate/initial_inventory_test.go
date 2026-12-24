package orchestrate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stablekernel/cascade/internal/config"
)

// initialInventoryManifest writes a no-environment manifest with the given
// builds, deploys and prerelease state SHA ("" records no state row at all).
// extraConfig is spliced into the config block (used for the opt-in flag).
func initialInventoryManifest(t *testing.T, repoDir, stateSHA, extraConfig string, builds []config.BuildConfig, deploys []config.DeployConfig) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("ci:\n  config:\n    trunk_branch: main\n    environments: []\n")
	b.WriteString(extraConfig)
	b.WriteString("    builds:\n")
	for _, build := range builds {
		b.WriteString("      - name: " + build.Name + "\n")
		b.WriteString("        workflow: build.yaml\n")
		b.WriteString("        triggers: [\"" + build.Triggers[0] + "\"]\n")
	}
	b.WriteString("    deploys:\n")
	for _, deploy := range deploys {
		b.WriteString("      - name: " + deploy.Name + "\n")
		b.WriteString("        workflow: deploy.yaml\n")
		b.WriteString("        triggers: [\"" + deploy.Triggers[0] + "\"]\n")
	}
	if stateSHA != "" {
		b.WriteString("  state:\n    prerelease:\n      sha: " + stateSHA + "\n      version: v1.1.0-rc.0\n")
	}
	manifestPath := filepath.Join(repoDir, ".github", "manifest.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(manifestPath), 0o755))
	require.NoError(t, os.WriteFile(manifestPath, []byte(b.String()), 0o644))
	return manifestPath
}

// delayedDispatchRepo reproduces the #731 shape: a tagged commit A, a feature
// commit B, then a docs-only commit C that is HEAD when the first dispatch
// happens. HEAD~1 is C~1 == B, so the historical fallback diffs B..C (docs
// only) and skips a src/** build. It returns the repo root and the tip SHA.
func delayedDispatchRepo(t *testing.T) (string, string) {
	t.Helper()
	repoDir := t.TempDir()
	runGit(t, repoDir, "init", "-b", "main")
	writeFile(t, repoDir, "README.md", "# fixture\n")
	runGit(t, repoDir, "add", "README.md")
	runGit(t, repoDir, "commit", "-m", "chore: init")
	runGit(t, repoDir, "tag", "v1.0.0")
	writeFile(t, repoDir, "src/app.go", "package main\n\nfunc main() {}\n")
	runGit(t, repoDir, "add", "src/app.go")
	runGit(t, repoDir, "commit", "-m", "feat: add app")
	writeFile(t, repoDir, "docs/guide.md", "# guide\n")
	runGit(t, repoDir, "add", "docs/guide.md")
	runGit(t, repoDir, "commit", "-m", "docs: add guide")
	return repoDir, runGit(t, repoDir, "rev-parse", "HEAD")
}

// loneRootRepo creates a single-commit repo whose root commit already carries
// src/app.go. HEAD~1 does not exist, so the historical fallback anchors on the
// root commit itself and diffs root..HEAD (empty) — skipping the build.
func loneRootRepo(t *testing.T) (string, string) {
	t.Helper()
	repoDir := t.TempDir()
	runGit(t, repoDir, "init", "-b", "main")
	writeFile(t, repoDir, "src/app.go", "package main\n\nfunc main() {}\n")
	runGit(t, repoDir, "add", "src/app.go")
	runGit(t, repoDir, "commit", "-m", "feat: add app")
	return repoDir, runGit(t, repoDir, "rev-parse", "HEAD")
}

// TestInitialBuildInventory_DelayedDispatchRuns is the #731 reproduction: with
// the opt-in, the first dispatch after several commits selects every
// trigger-matching path (including a build whose sources changed in an earlier
// commit), instead of anchoring on HEAD~1 and skipping it.
func TestInitialBuildInventory_DelayedDispatchRuns(t *testing.T) {
	repoDir, head := delayedDispatchRepo(t)
	t.Chdir(repoDir) // git.GetCommits reads the process CWD; match the CLI runtime.
	manifestPath := initialInventoryManifest(t, repoDir, "",
		"    initial_build_inventory: true\n",
		[]config.BuildConfig{
			{Name: "app", Triggers: []string{"src/**"}},
			{Name: "tool", Triggers: []string{"tools/**"}},
		},
		nil)

	orch, err := NewOrchestrator(manifestPath, "ci", "prerelease")
	require.NoError(t, err)

	res, err := orch.Setup(head)
	require.NoError(t, err)

	// Every configured build must be selected: an empty base short-circuits
	// trigger evaluation entirely (detectChanges returns true before comparing
	// paths), so even the untouched build — whose trigger paths match nothing
	// in this repository — runs. That is the documented contract.
	assert.True(t, res.RunBuilds["app"], "delayed first dispatch must select the src build added before dispatch")
	assert.True(t, res.RunBuilds["tool"], "an empty explicit base selects every configured build, trigger match or not")
	assert.Empty(t, res.BaseSHAs["build_app"], "the selected base must be explicitly empty, not HEAD~1")
	assert.Equal(t, "v1.1.0-rc.0", res.Version, "the version calculation is unchanged by the empty base")

	// The empty base must survive serialization: JSON keeps the key with an
	// empty value, and the GHA output writes base_build_app with no value.
	raw, err := json.Marshal(res)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"base_shas":{"build_app":"","build_tool":""}`,
		"base_shas must keep explicit empty entries so the workflow can audit the decision")
	outputFile := filepath.Join(t.TempDir(), "github_output")
	t.Setenv("GITHUB_OUTPUT", outputFile)
	require.NoError(t, res.WriteGHAOutput())
	emitted, err := os.ReadFile(outputFile)
	require.NoError(t, err)
	// Assert the complete line, not a prefix: base_build_app=stale would pass a
	// bare Contains check while silently anchoring on a recorded SHA.
	assert.Regexp(t, `(?m)^base_build_app=$`, string(emitted),
		"base_build_app must be emitted as a complete empty line, so the workflow can audit the decision")
	assert.Regexp(t, `(?m)^base_build_tool=$`, string(emitted),
		"base_build_tool must be emitted as a complete empty line")
}

// TestInitialBuildInventory_DefaultUnchanged pins the default: without the
// opt-in the historical HEAD~1 fallback applies, so the same delayed dispatch
// SKIPS the src build (docs-only diff) exactly as before this feature.
func TestInitialBuildInventory_DefaultUnchanged(t *testing.T) {
	repoDir, head := delayedDispatchRepo(t)
	t.Chdir(repoDir) // git.GetCommits reads the process CWD; match the CLI runtime.
	manifestPath := initialInventoryManifest(t, repoDir, "", "",
		[]config.BuildConfig{{Name: "app", Triggers: []string{"src/**"}}},
		nil)

	orch, err := NewOrchestrator(manifestPath, "ci", "prerelease")
	require.NoError(t, err)

	res, err := orch.Setup(head)
	require.NoError(t, err)

	assert.False(t, res.RunBuilds["app"], "without the opt-in the HEAD~1 fallback must keep the historical skip")
	assert.NotEmpty(t, res.BaseSHAs["build_app"], "the fallback base must stay the recorded HEAD~1 anchor")
}

// TestInitialBuildInventory_LoneRootRuns covers a repository whose matching
// source sits in the root commit: HEAD~1 does not exist, the fallback anchors
// on the root itself, and the empty root..HEAD diff skipped the build. With
// the opt-in the explicit empty base selects it.
func TestInitialBuildInventory_LoneRootRuns(t *testing.T) {
	repoDir, head := loneRootRepo(t)
	t.Chdir(repoDir) // git.GetCommits reads the process CWD; match the CLI runtime.
	manifestPath := initialInventoryManifest(t, repoDir, "",
		"    initial_build_inventory: true\n",
		[]config.BuildConfig{{Name: "app", Triggers: []string{"src/**"}}},
		nil)

	orch, err := NewOrchestrator(manifestPath, "ci", "prerelease")
	require.NoError(t, err)

	res, err := orch.Setup(head)
	require.NoError(t, err)

	assert.True(t, res.RunBuilds["app"], "a root-commit source change must be selected on the first dispatch")
	assert.Empty(t, res.BaseSHAs["build_app"])
}

// TestInitialBuildInventory_RecordedSuccessStillSkips proves the opt-in never
// overrides real history: once a successful build is recorded at HEAD via its
// own build leaf (the state the finalize CLI writes on success), a
// same-HEAD re-dispatch, a docs-only follow-up and a subsequent src edit all
// behave exactly as #351 requires: skip, skip, re-run.
func TestInitialBuildInventory_RecordedSuccessStillSkips(t *testing.T) {
	repoDir, head := delayedDispatchRepo(t)
	t.Chdir(repoDir) // git.GetCommits reads the process CWD; match the CLI runtime.
	manifestPath := initialInventoryManifest(t, repoDir, "",
		"    initial_build_inventory: true\n",
		[]config.BuildConfig{{Name: "app", Triggers: []string{"src/**"}}},
		nil)

	// Record proof the way the finalize CLI does: a per-build leaf written on
	// success (orchestrator.go updateState), carrying the successful_sha marker
	// equal to its sha — the only build proof the #729 ladder accepts. The row
	// also carries the aggregate version/SHA a real finalize writes; either
	// alone makes the row non-virgin.
	manifest := `ci:
  config:
    trunk_branch: main
    initial_build_inventory: true
    environments: []
    builds:
      - name: app
        workflow: build.yaml
        triggers: ["src/**"]
    deploys: []
  state:
    prerelease:
      sha: ` + head + `
      version: v1.1.0-rc.0
      builds:
        app:
          sha: ` + head + `
          successful_sha: ` + head + `
`
	require.NoError(t, os.WriteFile(manifestPath, []byte(manifest), 0o644))

	orch, err := NewOrchestrator(manifestPath, "ci", "prerelease")
	require.NoError(t, err)

	res, err := orch.Setup(head)
	require.NoError(t, err)
	assert.False(t, res.RunBuilds["app"], "a recorded successful build at HEAD must skip on re-dispatch")
	assert.Equal(t, head, res.BaseSHAs["build_app"], "the recorded build SHA must stay the anchor")

	// A docs-only commit after the recorded success must also skip.
	writeFile(t, repoDir, "docs/next.md", "# next\n")
	runGit(t, repoDir, "add", "docs/next.md")
	runGit(t, repoDir, "commit", "-m", "docs: more")
	docsHead := runGit(t, repoDir, "rev-parse", "HEAD")

	res, err = orch.Setup(docsHead)
	require.NoError(t, err)
	assert.False(t, res.RunBuilds["app"], "a docs-only commit after recorded success must not re-run the build")

	// A subsequent src edit re-runs the build: the recorded anchor no longer
	// matches the new tip.
	writeFile(t, repoDir, "src/next.go", "package main\n")
	runGit(t, repoDir, "add", "src/next.go")
	runGit(t, repoDir, "commit", "-m", "feat: more")
	srcHead := runGit(t, repoDir, "rev-parse", "HEAD")

	res, err = orch.Setup(srcHead)
	require.NoError(t, err)
	assert.True(t, res.RunBuilds["app"], "a source edit after recorded success must re-run the build")
	assert.Equal(t, head, res.BaseSHAs["build_app"], "the anchor stays the recorded success, not HEAD~1")
}

// TestInitialBuildInventory_DeployBasesUnchanged proves the opt-in never
// blanks deploy bases: a deploy whose trigger files also predate the last
// commit must keep the historical HEAD~1-anchored decision (skip here), not
// the select-everything decision the build now gets.
func TestInitialBuildInventory_DeployBasesUnchanged(t *testing.T) {
	repoDir := t.TempDir()
	runGit(t, repoDir, "init", "-b", "main")
	writeFile(t, repoDir, "README.md", "# fixture\n")
	runGit(t, repoDir, "add", "README.md")
	runGit(t, repoDir, "commit", "-m", "chore: init")
	runGit(t, repoDir, "tag", "v1.0.0")
	writeFile(t, repoDir, "infra/main.tf", "resource {}\n")
	runGit(t, repoDir, "add", "infra/main.tf")
	runGit(t, repoDir, "commit", "-m", "feat: infra")
	writeFile(t, repoDir, "docs/guide.md", "# guide\n")
	runGit(t, repoDir, "add", "docs/guide.md")
	runGit(t, repoDir, "commit", "-m", "docs: add guide")
	head := runGit(t, repoDir, "rev-parse", "HEAD")
	t.Chdir(repoDir) // git.GetCommits reads the process CWD; match the CLI runtime.

	manifestPath := initialInventoryManifest(t, repoDir, "",
		"    initial_build_inventory: true\n",
		[]config.BuildConfig{{Name: "app", Triggers: []string{"src/**"}}},
		[]config.DeployConfig{{Name: "infra", Triggers: []string{"infra/**"}}})

	orch, err := NewOrchestrator(manifestPath, "ci", "prerelease")
	require.NoError(t, err)

	res, err := orch.Setup(head)
	require.NoError(t, err)

	assert.True(t, res.RunBuilds["app"], "the build must be selected by the empty base")
	assert.Equal(t, "false", res.RunDeploys["infra"],
		"deploy change detection must keep the HEAD~1 anchor and skip the docs-only tip")
	assert.NotEmpty(t, res.BaseSHAs["deploy_infra"], "deploy bases must never be blanked by the opt-in")
}

// TestInitialBuildInventory_ComponentVirginRuns covers the component path: a
// component with no recorded row of its own is virgin even when a sibling
// component has recorded history, so its first dispatch selects its sources.
func TestInitialBuildInventory_ComponentVirginRuns(t *testing.T) {
	repoDir, head := delayedDispatchRepo(t)
	t.Chdir(repoDir) // git.GetCommits reads the process CWD; match the CLI runtime.
	manifestPath := initialInventoryManifest(t, repoDir, "",
		"    initial_build_inventory: true\n",
		[]config.BuildConfig{{Name: "app", Triggers: []string{"src/**"}}},
		nil)

	// Rewrite as a two-component manifest: app (virgin) and web (recorded at
	// HEAD so it must skip).
	componentManifest := `ci:
  config:
    trunk_branch: main
    initial_build_inventory: true
    components:
      app:
        path: src
        tag_grammar:
          prefix: app-
        builds:
          - name: app
            workflow: build.yaml
            triggers: ["src/**"]
      web:
        path: web
        tag_grammar:
          prefix: web-
        builds:
          - name: web
            workflow: build-web.yaml
            triggers: ["web/**"]
  state:
    components:
      web:
        prerelease:
          sha: ` + head + `
          version: web-v1.0.0
          builds:
            web:
              sha: ` + head + `
              successful_sha: ` + head + `
`
	require.NoError(t, os.WriteFile(manifestPath, []byte(componentManifest), 0o644))

	appOrch, err := NewOrchestrator(manifestPath, "ci", "prerelease", WithComponent("app"))
	require.NoError(t, err)
	appRes, err := appOrch.Setup(head)
	require.NoError(t, err)
	assert.True(t, appRes.RunBuilds["app"], "a component with no recorded row is virgin and must select its sources")
	assert.Empty(t, appRes.BaseSHAs["build_app"])

	webOrch, err := NewOrchestrator(manifestPath, "ci", "prerelease", WithComponent("web"))
	require.NoError(t, err)
	webRes, err := webOrch.Setup(head)
	require.NoError(t, err)
	assert.False(t, webRes.RunBuilds["web"], "a component with recorded history at HEAD must still skip")
	assert.Equal(t, head, webRes.BaseSHAs["build_web"])
}

// TestInitialBuildInventory_EnvironmentRowVirginRuns covers the synthesized
// empty row: ParseManifestBytes creates an empty EnvState for every configured
// environment with no recorded history. The virgin predicate must treat that
// row as no history (not as recorded state), so the first dispatch selects the
// earlier src change.
func TestInitialBuildInventory_EnvironmentRowVirginRuns(t *testing.T) {
	repoDir, head := delayedDispatchRepo(t)
	t.Chdir(repoDir) // git.GetCommits reads the process CWD; match the CLI runtime.
	manifestPath := initialInventoryManifest(t, repoDir, "",
		"    initial_build_inventory: true\n",
		[]config.BuildConfig{{Name: "app", Triggers: []string{"src/**"}}},
		nil)

	// Rewrite with one configured environment so the parser synthesizes an
	// empty row for it, and record no state.
	manifest := `ci:
  config:
    trunk_branch: main
    initial_build_inventory: true
    environments: [dev]
    builds:
      - name: app
        workflow: build.yaml
        triggers: ["src/**"]
    deploys: []
`
	require.NoError(t, os.WriteFile(manifestPath, []byte(manifest), 0o644))

	orch, err := NewOrchestrator(manifestPath, "ci", "dev")
	require.NoError(t, err)

	res, err := orch.Setup(head)
	require.NoError(t, err)

	assert.True(t, res.RunBuilds["app"], "a synthesized empty environment row is no history: the build must be selected")
	assert.Empty(t, res.BaseSHAs["build_app"])
}

// TestInitialBuildInventory_RequiresTrulyVirginRow pins the boundary the other
// way: recorded run state is history, so the opt-in must not re-open
// first-run selection. An aggregate version written by an earlier finalizer
// (orchestrator.go updateState writes SHA/version on every run, successful or
// not), a populated build map whose leaf carries no SHA, and a previous-state
// snapshot each make the row non-virgin; the opt-in has no effect there. What
// applies instead is the #729 ladder: the row carries no provably successful
// build, so the build is reselected once under the rebuild-once policy on an
// explicit empty base — never the HEAD~1 fallback, which could BE the failed
// attempt. Metadata-only bookkeeping (committed_by, committed_at, base_sha)
// is outside the predicate and stays virgin; that case is pinned by
// TestInitialBuildInventory_MetadataOnlyRowIsStillVirgin.
func TestInitialBuildInventory_RequiresTrulyVirginRow(t *testing.T) {
	repoDir, head := delayedDispatchRepo(t)
	t.Chdir(repoDir) // git.GetCommits reads the process CWD; match the CLI runtime.
	manifestPath := initialInventoryManifest(t, repoDir, "",
		"    initial_build_inventory: true\n",
		[]config.BuildConfig{{Name: "app", Triggers: []string{"src/**"}}},
		nil)

	for name, stateRow := range map[string]string{
		// Aggregate version only: a finalizer advanced the release line without
		// ever recording a build leaf.
		"aggregate version": "      version: v1.1.0-rc.1\n",
		// Aggregate SHA only.
		"aggregate sha": "      sha: " + head + "\n",
		// A build map exists but its leaf records no SHA (e.g. a legacy or
		// failed run left the row behind).
		"build leaf without sha": "      builds:\n        app: {}\n",
		// A previous-state snapshot from the deploy-history ring.
		"previous snapshot": "      previous:\n        - sha: " + head + "\n          version: v1.0.0\n",
		// An external-repo deploy state row.
		"external entry": "      external:\n        web: {}\n",
		// Patch commits recorded on top of the row's base SHA.
		"patches": "      patches:\n        - " + head + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			manifest := `ci:
  config:
    trunk_branch: main
    initial_build_inventory: true
    environments: []
    builds:
      - name: app
        workflow: build.yaml
        triggers: ["src/**"]
    deploys: []
  state:
    prerelease:
` + stateRow
			require.NoError(t, os.WriteFile(manifestPath, []byte(manifest), 0o644))

			orch, err := NewOrchestrator(manifestPath, "ci", "prerelease")
			require.NoError(t, err)

			res, err := orch.Setup(head)
			require.NoError(t, err)

			// The row is history, so the opt-in is out of the picture and the
			// #729 ladder applies: no provably successful build means baseline
			// unknown — an explicit empty base re-runs the build once.
			assert.True(t, res.RunBuilds["app"],
				"recorded state of any shape is history: the unproven build re-runs under the rebuild-once policy")
			assert.Empty(t, res.BaseSHAs["build_app"],
				"an unproven build on a recorded row gets an explicit empty base, not the HEAD~1 fallback")

			// Discriminator: the with-opt-in assertions above also pass if every
			// row were treated as having no history (opt-in on a virgin row selects
			// the build on an empty base too). Run the same row with the option
			// off: the row is still history, so the #729 ladder — not the virgin
			// HEAD~1 fallback — applies. A mutant that ignores the row's history
			// takes the fallback here, HEAD~1 is the docs commit, and the build
			// skips, failing both assertions below.
			withoutManifest := strings.Replace(manifest, "    initial_build_inventory: true\n", "", 1)
			require.NotEqual(t, manifest, withoutManifest, "the flag line must be present before the comparison")
			require.NoError(t, os.WriteFile(manifestPath, []byte(withoutManifest), 0o644))
			withoutInventory, err := NewOrchestrator(manifestPath, "ci", "prerelease")
			require.NoError(t, err)
			withoutRes, err := withoutInventory.Setup(head)
			require.NoError(t, err)
			assert.True(t, withoutRes.RunBuilds["app"],
				"a recorded row is history even without the opt-in: the unproven build re-runs, it is not a virgin fallback")
			assert.Empty(t, withoutRes.BaseSHAs["build_app"],
				"a recorded row without the opt-in gets the #729 empty base, not the HEAD~1 fallback")
		})
	}
}

// TestInitialBuildInventory_MetadataOnlyRowIsStillVirgin pins the metadata
// boundary from the other side: bookkeeping fields alone (committed_by,
// committed_at, base_sha) are outside the virgin predicate, so such a row
// still counts as having no recorded history. With the opt-in, setup selects
// every configured build on an explicitly empty base — metadata alone does
// not restore the historical fallback. Without the opt-in, the fallback
// applies exactly as before. (A mutant that counts metadata as history fails
// the with-opt-in assertions; one that ignores the row fails the fallback
// control.)
func TestInitialBuildInventory_MetadataOnlyRowIsStillVirgin(t *testing.T) {
	repoDir, head := delayedDispatchRepo(t)
	t.Chdir(repoDir) // git.GetCommits reads the process CWD; match the CLI runtime.
	manifestPath := initialInventoryManifest(t, repoDir, "",
		"    initial_build_inventory: true\n",
		[]config.BuildConfig{{Name: "app", Triggers: []string{"src/**"}}},
		nil)

	for name, stateRow := range map[string]string{
		"committed_by": "      committed_by: fixture-actor\n",
		"committed_at": "      committed_at: \"2026-12-22T00:00:00Z\"\n",
		"base_sha":     "      base_sha: " + head + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			manifest := `ci:
  config:
    trunk_branch: main
    initial_build_inventory: true
    environments: []
    builds:
      - name: app
        workflow: build.yaml
        triggers: ["src/**"]
    deploys: []
  state:
    prerelease:
` + stateRow
			require.NoError(t, os.WriteFile(manifestPath, []byte(manifest), 0o644))

			orch, err := NewOrchestrator(manifestPath, "ci", "prerelease")
			require.NoError(t, err)

			res, err := orch.Setup(head)
			require.NoError(t, err)

			// Metadata alone is not history: the opt-in still applies, so the
			// build is selected on an explicitly empty base. This can enable a
			// linked deploy on the same dispatch, subject to its gates.
			assert.True(t, res.RunBuilds["app"],
				"metadata-only bookkeeping is no history: the opt-in must still select the build")
			assert.Empty(t, res.BaseSHAs["build_app"],
				"the opt-in base must stay explicitly empty on a metadata-only row")

			// Without the opt-in the historical fallback applies: HEAD~1 is the
			// docs commit, the src/** diff is empty, so the build skips.
			withoutManifest := strings.Replace(manifest, "    initial_build_inventory: true\n", "", 1)
			require.NotEqual(t, manifest, withoutManifest, "the flag line must be present before the comparison")
			require.NoError(t, os.WriteFile(manifestPath, []byte(withoutManifest), 0o644))
			withoutInventory, err := NewOrchestrator(manifestPath, "ci", "prerelease")
			require.NoError(t, err)
			withoutRes, err := withoutInventory.Setup(head)
			require.NoError(t, err)
			assert.False(t, withoutRes.RunBuilds["app"],
				"without the opt-in the historical fallback applies to a metadata-only row")
			assert.NotEmpty(t, withoutRes.BaseSHAs["build_app"],
				"the fallback base must stay the recorded HEAD~1 anchor")
		})
	}
}

// TestInitialBuildInventory_MixedHistoryProvenSkipsUnprovenRebuilds pins the
// boundary: the opt-in applies only while the environment has NO recorded
// history. A row that already proves one build (but carries no environment-
// level SHA) keeps the #729 ladder for every build: the proven build keeps its
// anchor and skips, an unproven sibling rebuilds once on an explicit empty
// base — and with the opt-in on, the decisions must be identical to the
// opt-in off, so enabling the option never changes a partially-recorded
// environment's behavior.
func TestInitialBuildInventory_MixedHistoryProvenSkipsUnprovenRebuilds(t *testing.T) {
	repoDir, head := delayedDispatchRepo(t)
	t.Chdir(repoDir) // git.GetCommits reads the process CWD; match the CLI runtime.
	manifestPath := initialInventoryManifest(t, repoDir, "",
		"    initial_build_inventory: true\n",
		[]config.BuildConfig{
			{Name: "app", Triggers: []string{"src/**"}},
			{Name: "tool", Triggers: []string{"tools/**"}},
		},
		nil)

	// Record proof for app only (its own build leaf with the successful_sha
	// marker, no env-level SHA), leaving tool with no row at all.
	manifest := `ci:
  config:
    trunk_branch: main
    initial_build_inventory: true
    environments: []
    builds:
      - name: app
        workflow: build.yaml
        triggers: ["src/**"]
      - name: tool
        workflow: build-tool.yaml
        triggers: ["tools/**"]
    deploys: []
  state:
    prerelease:
      builds:
        app:
          sha: ` + head + `
          successful_sha: ` + head + `
`
	require.NoError(t, os.WriteFile(manifestPath, []byte(manifest), 0o644))

	// Snapshot the pre-Setup bytes: the without-flag manifest must start from
	// the same hand-written state, not from whatever a later writer leaves.
	preSetup, err := os.ReadFile(manifestPath)
	require.NoError(t, err)

	withInventory, err := NewOrchestrator(manifestPath, "ci", "prerelease")
	require.NoError(t, err)

	res, err := withInventory.Setup(head)
	require.NoError(t, err)

	// The row is not virgin (app's leaf proves a build), so the opt-in must
	// not apply: run the same setup with the opt-in off and require identical
	// decisions. Enabling the option never changes a partially-recorded
	// environment's behavior; the operator reconciles it deliberately.
	withoutManifest := strings.Replace(
		string(preSetup), "    initial_build_inventory: true\n", "", 1)
	require.NotEqual(t, string(preSetup), withoutManifest, "the flag line must be present before the comparison")
	require.NoError(t, os.WriteFile(manifestPath, []byte(withoutManifest), 0o644))
	withoutInventory, err := NewOrchestrator(manifestPath, "ci", "prerelease")
	require.NoError(t, err)
	withoutRes, err := withoutInventory.Setup(head)
	require.NoError(t, err)

	assert.Equal(t, withoutRes.RunBuilds, res.RunBuilds,
		"a non-virgin row must decide identically with and without the opt-in")
	assert.Equal(t, withoutRes.BaseSHAs, res.BaseSHAs,
		"base SHAs must be identical with and without the opt-in on a non-virgin row")

	assert.False(t, res.RunBuilds["app"], "the proven build keeps its recorded anchor and skips")
	assert.Equal(t, head, res.BaseSHAs["build_app"])
	assert.True(t, res.RunBuilds["tool"],
		"the unproven sibling has no successful_sha proof: the #729 ladder rebuilds it once")
	assert.Empty(t, res.BaseSHAs["build_tool"],
		"the unproven sibling's base is explicitly empty, not the HEAD~1 fallback")
}

// TestInitialBuildInventory_MalformedTypeIsRejected pins strict typing: a
// non-boolean scalar where the schema declares a boolean is a parse error, not
// a silently falsy field. (yaml.v3's legacy bool resolution accepts the
// spellings "yes"/"no"/"on"/"off" as booleans; anything else must fail.)
func TestInitialBuildInventory_MalformedTypeIsRejected(t *testing.T) {
	repoDir, _ := delayedDispatchRepo(t)
	t.Chdir(repoDir) // git.GetCommits reads the process CWD; match the CLI runtime.
	manifestPath := initialInventoryManifest(t, repoDir, "",
		"    initial_build_inventory: \"maybe\"\n",
		[]config.BuildConfig{{Name: "app", Triggers: []string{"src/**"}}},
		nil)

	_, err := NewOrchestrator(manifestPath, "ci", "prerelease")
	require.Error(t, err, "a non-boolean scalar must fail parsing")
}

// TestInitialBuildInventory_ComponentOverrideRejected pins the global-only
// scope: the opt-in is repository-wide and cannot be overridden per component.
// The rejection is config validation (generate-workflow's gate), not
// NewOrchestrator, so assert through config.Validate.
func TestInitialBuildInventory_ComponentOverrideRejected(t *testing.T) {
	repoDir, _ := delayedDispatchRepo(t)
	t.Chdir(repoDir) // git.GetCommits reads the process CWD; match the CLI runtime.
	componentManifest := `ci:
  config:
    trunk_branch: main
    components:
      app:
        path: src
        tag_grammar:
          prefix: app-
        initial_build_inventory: true
        builds:
          - name: app
            workflow: build.yaml
            triggers: ["src/**"]
`
	writeFile(t, repoDir, ".github/manifest.yaml", componentManifest)
	manifestPath := filepath.Join(repoDir, ".github", "manifest.yaml")

	parsed, err := config.ParseManifestFile(manifestPath, "ci")
	require.NoError(t, err)
	require.NotNil(t, parsed.Config)

	errs := config.Validate(parsed.Config)
	require.NotEmpty(t, errs, "a component-level initial_build_inventory must be rejected")
	assert.Contains(t, strings.Join(errs, "\n"), "top-level-only")
}
