package orchestrate

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stablekernel/cascade/internal/log"
)

// TestBuildHistoryCompatibility pins the build base-SHA ladder's treatment of
// every historical state shape a manifest can present at Setup time (#729):
//
//   - A proven per-build success leaf (what the generated Update Manifest step
//     and the CLI Finalize record after a successful build) anchors the build
//     and preserves the #351 no-change skip.
//   - An aggregate-only row (the pre-#729 writer's shape after ANY run,
//     including a failed one) is an attempt record, not build proof: the base
//     is unknown and the build re-runs. A legacy manifest therefore rebuilds
//     once per unproven build, then re-anchors from the new writer's leaf.
//   - A dependent deploy's recorded SHA does NOT anchor its build: today's
//     dependency gate cannot prove yesterday's results, so a deploy SHA row
//     is an attempt record too (unproven, rebuilds once). A prior successful
//     leaf SURVIVES a later failed run: failure, cancellation and missing
//     results never write state, so the last genuine success keeps anchoring.
//   - Truly absent history (nil env state) is unchanged: the first-run
//     fallback still applies (#731's virgin-history case stays out of scope).
//
// The mutations this test kills: falling back to the aggregate SHA for an
// unproven build (the #729 bug), falling back to HEAD~1 for a state-carrying
// manifest (could anchor on the failed attempt), and clearing or advancing a
// successful leaf on failure.
func TestBuildHistoryCompatibility(t *testing.T) {
	repoDir, head := initRepo(t)

	newOrch := func(t *testing.T, manifestPath string) *Orchestrator {
		t.Helper()
		orch, err := NewOrchestrator(manifestPath, "ci", "prerelease")
		require.NoError(t, err)
		return orch
	}

	t.Run("proven leaf anchors and skips a no-change re-dispatch", func(t *testing.T) {
		manifestPath := writeManifestWithBuildLeaf(t, repoDir, head)
		res, err := newOrch(t, manifestPath).Setup(head)
		require.NoError(t, err)
		assert.Equal(t, head, res.BaseSHAs["build_app"])
		assert.False(t, res.RunBuilds["app"], "a proven successful build at HEAD must skip")
	})

	t.Run("aggregate-only row is an attempt record and re-runs", func(t *testing.T) {
		manifestPath := writeManifest(t, repoDir, head)
		res, err := newOrch(t, manifestPath).Setup(head)
		require.NoError(t, err)
		assert.Equal(t, "", res.BaseSHAs["build_app"], "the attempted SHA must not become the build baseline")
		assert.True(t, res.RunBuilds["app"], "an unproven build must be reselected")
	})

	t.Run("force-policy dependent deploy is not build proof", func(t *testing.T) {
		// ship depends on app with run_policy: force; the generator emits
		// if: always() for it (generator writeIfCondition), so ship can succeed
		// — and record its SHA — while app FAILED. Trusting that SHA as app's
		// anchor let the carry-forward skip a build that never produced its
		// artifact (#729). The ladder must treat app as unproven.
		manifestPath := filepath.Join(repoDir, ".github", "manifest.yaml")
		manifest := `ci:
  config:
    trunk_branch: main
    environments: []
    builds:
      - name: app
        workflow: build.yaml
        triggers: ["src/**"]
    deploys:
      - name: ship
        workflow: deploy.yaml
        depends_on: [app]
        run_policy: force
  state:
    prerelease:
      sha: ` + head + `
      version: v0.1.0-rc.0
      deploys:
        ship:
          sha: ` + head + "\n"
		writeFile(t, repoDir, ".github/manifest.yaml", manifest)

		res, err := newOrch(t, manifestPath).Setup(head)
		require.NoError(t, err)
		assert.Empty(t, res.BaseSHAs["build_app"],
			"a force-policy deploy's SHA is not build proof: the base stays unknown")
		assert.True(t, res.RunBuilds["app"],
			"the build a force-policy deploy carried forward must be reselected, not skipped")
	})

	t.Run("always-policy dependent deploy is not build proof", func(t *testing.T) {
		// Same shape with run_policy: always: the skip-tolerant clause runs the
		// deploy when the build was SKIPPED, so a recorded deploy SHA still does
		// not prove the build succeeded at it.
		manifestPath := filepath.Join(repoDir, ".github", "manifest.yaml")
		manifest := `ci:
  config:
    trunk_branch: main
    environments: []
    builds:
      - name: app
        workflow: build.yaml
        triggers: ["src/**"]
    deploys:
      - name: ship
        workflow: deploy.yaml
        depends_on: [app]
        run_policy: always
  state:
    prerelease:
      sha: ` + head + `
      version: v0.1.0-rc.0
      deploys:
        ship:
          sha: ` + head + "\n"
		writeFile(t, repoDir, ".github/manifest.yaml", manifest)

		res, err := newOrch(t, manifestPath).Setup(head)
		require.NoError(t, err)
		assert.Empty(t, res.BaseSHAs["build_app"],
			"an always-policy deploy's SHA is not build proof either")
		assert.True(t, res.RunBuilds["app"])
	})

	t.Run("virgin synthesized-empty env row keeps the first-run fallback", func(t *testing.T) {
		// parse synthesizes an empty EnvState for every CONFIGURED environment,
		// so a manifest with environments: [dev] and no state block still hands
		// Setup a non-nil (but wholly empty) dev row. That is #731 virgin
		// history, not an unproven legacy row: the HEAD~1 first-run fallback
		// must apply, so a src-only change under a docs/** trigger SKIPS — the
		// main-line behavior before the #729 ladder landed.
		freshRepo, freshHead := initRepo(t)
		freshDefault := runGit(t, freshRepo, "rev-parse", "HEAD~1")
		manifestPath := filepath.Join(freshRepo, ".github", "manifest.yaml")
		manifest := `ci:
  config:
    trunk_branch: main
    environments: [dev]
    builds:
      - name: app
        workflow: build.yaml
        triggers: ["docs/**"]
    deploys: []
`
		writeFile(t, freshRepo, ".github/manifest.yaml", manifest)
		runGit(t, freshRepo, "tag", "v0.1.0")
		origWd, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(freshRepo))
		t.Cleanup(func() { _ = os.Chdir(origWd) })

		// The dev-configured manifest keys state under the environment name, not
		// the no-environment prerelease default.
		orch, err := NewOrchestrator(manifestPath, "ci", "dev")
		require.NoError(t, err)
		res, err := orch.Setup(freshHead)
		require.NoError(t, err)
		assert.Equal(t, freshDefault, res.BaseSHAs["build_app"],
			"a synthesized-empty env row is virgin history: the HEAD~1 fallback applies")
		assert.False(t, res.RunBuilds["app"],
			"a src-only change under a docs/** trigger must skip on the first run, as before the ladder")
	})

	t.Run("prior success survives a failed run's state write", func(t *testing.T) {
		// A successful build at head, then a later FAILED run whose finalize
		// still pushed the aggregate state commit (manifest-only): the new
		// writer records the attempt but touches no build leaf. The next setup
		// must still anchor on the old success and skip the rebuild.
		manifestPath := writeManifestWithBuildLeaf(t, repoDir, head)

		// Simulate the failed run's finalize: aggregate advanced to a fresh
		// manifest-only commit, build leaf untouched (exactly what the
		// generated writer emits on failure).
		writeFile(t, repoDir, ".github/note.txt", "failed run left this state commit\n")
		runGit(t, repoDir, "add", ".github/note.txt", ".github/manifest.yaml")
		runGit(t, repoDir, "commit", "-m", "chore: update state [skip ci]")
		stateHead := runGit(t, repoDir, "rev-parse", "HEAD")

		res, err := newOrch(t, manifestPath).Setup(stateHead)
		require.NoError(t, err)
		assert.Equal(t, head, res.BaseSHAs["build_app"],
			"the last successful build leaf must keep anchoring after a failed run")
		assert.False(t, res.RunBuilds["app"],
			"no src change since the last successful build; a failed run must not force a rebuild")
	})

	t.Run("default-policy dependent deploy is not build proof either", func(t *testing.T) {
		// Rebuild-once policy (#729): NO deploy SHA anchors a build,
		// whatever its run_policy. Today's dependency gate says a default-policy
		// deploy required the build's success, but yesterday's writer recorded
		// deploy SHAs under different gates; applying today's policy to that
		// history cannot prove the build ever succeeded. Only the build leaf's
		// own successful_sha marker is proof.
		manifestPath := filepath.Join(repoDir, ".github", "manifest.yaml")
		manifest := `ci:
  config:
    trunk_branch: main
    environments: []
    builds:
      - name: app
        workflow: build.yaml
        triggers: ["src/**"]
    deploys:
      - name: ship
        workflow: deploy.yaml
        depends_on: [app]
  state:
    prerelease:
      sha: ` + head + `
      version: v0.1.0-rc.0
      deploys:
        ship:
          sha: ` + head + `
`
		writeFile(t, repoDir, ".github/manifest.yaml", manifest)

		res, err := newOrch(t, manifestPath).Setup(head)
		require.NoError(t, err)
		assert.Empty(t, res.BaseSHAs["build_app"],
			"a dependent deploy's recorded SHA is not build proof under the rebuild-once policy")
		assert.True(t, res.RunBuilds["app"],
			"the build a deploy carried forward must be reselected, not skipped")
	})

	t.Run("legacy leaf without a success marker reselects", func(t *testing.T) {
		// The pre-marker writer advanced builds.<name>.sha on every finalize —
		// including after a FAILED attempt whose nonempty callback output was
		// persisted verbatim. A bare sha (no successful_sha) is therefore an
		// unproven build: reselect once, then the upgraded writer re-anchors it.
		manifestPath := writeManifest(t, repoDir, head)
		writeFile(t, repoDir, ".github/manifest.yaml", `ci:
  config:
    trunk_branch: main
    environments: []
    builds:
      - name: app
        workflow: build.yaml
        triggers: ["src/**"]
    deploys: []
  state:
    prerelease:
      sha: `+head+`
      version: v0.1.0-rc.0
      builds:
        app:
          sha: `+head+`
`)

		res, err := newOrch(t, manifestPath).Setup(head)
		require.NoError(t, err)
		assert.Empty(t, res.BaseSHAs["build_app"],
			"a bare sha without its successful_sha marker is an unproven build")
		assert.True(t, res.RunBuilds["app"],
			"the unproven build is reselected once under the rebuild-once policy")
	})

	t.Run("legacy overwrite mismatching the marker reselects", func(t *testing.T) {
		// A writer that advanced sha without the marker leaves the old marker
		// mismatched against the new sha: also unproven, also reselected.
		manifestPath := writeManifest(t, repoDir, head)
		writeFile(t, repoDir, ".github/manifest.yaml", `ci:
  config:
    trunk_branch: main
    environments: []
    builds:
      - name: app
        workflow: build.yaml
        triggers: ["src/**"]
    deploys: []
  state:
    prerelease:
      sha: `+head+`
      version: v0.1.0-rc.0
      builds:
        app:
          sha: `+head+`
          successful_sha: 0000000000000000000000000000000000000000
`)

		res, err := newOrch(t, manifestPath).Setup(head)
		require.NoError(t, err)
		assert.Empty(t, res.BaseSHAs["build_app"],
			"a sha mismatching its successful_sha marker is an unproven build")
		assert.True(t, res.RunBuilds["app"])
	})

	t.Run("proven unchanged sibling skips while an unproven build re-runs", func(t *testing.T) {
		// The rebuild-once policy is per build: app's proven leaf still anchors
		// its no-change skip even when lib's leaf is unproven in the same env.
		manifestPath := writeManifestWithBuildLeaf(t, repoDir, head)
		writeFile(t, repoDir, ".github/manifest.yaml", `ci:
  config:
    trunk_branch: main
    environments: []
    builds:
      - name: app
        workflow: build.yaml
        triggers: ["src/**"]
      - name: lib
        workflow: build-lib.yaml
        triggers: ["lib/**"]
    deploys: []
  state:
    prerelease:
      sha: `+head+`
      version: v0.1.0-rc.0
      builds:
        app:
          sha: `+head+`
          successful_sha: `+head+`
        lib:
          sha: `+head+`
`)

		res, err := newOrch(t, manifestPath).Setup(head)
		require.NoError(t, err)
		assert.False(t, res.RunBuilds["app"],
			"a proven unchanged sibling keeps its no-change skip")
		assert.True(t, res.RunBuilds["lib"],
			"an unproven sibling is reselected without disturbing the proven one")
	})

	t.Run("truly absent history keeps the first-run fallback", func(t *testing.T) {
		// A fresh repo: earlier subtests advanced the shared fixture's HEAD, and
		// the fallback anchors on the CURRENT history's parent.
		freshRepo, freshHead := initRepo(t)
		freshDefault := runGit(t, freshRepo, "rev-parse", "HEAD~1")

		// Write the standard fixture manifest, then remove the state block
		// entirely: the #731 virgin-history shape.
		writeManifest(t, freshRepo, "")
		manifestPath := stripStateBlock(t, freshRepo)

		// Version discovery with no state falls back to the latest release tag;
		// give the virgin repo one so version calc has an anchor. The git
		// package reads tags from the process working directory, so chdir into
		// the fixture (same shape as TestSetup_DryrunTagPresent).
		runGit(t, freshRepo, "tag", "v0.1.0")
		origWd, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(freshRepo))
		t.Cleanup(func() { _ = os.Chdir(origWd) })

		res, err := newOrch(t, manifestPath).Setup(freshHead)
		require.NoError(t, err)
		assert.Equal(t, freshDefault, res.BaseSHAs["build_app"],
			"nil state keeps the historical HEAD~1 first-run fallback")
		assert.True(t, res.RunBuilds["app"])
	})

	t.Run("unproven-build log line states the rerun is not once", func(t *testing.T) {
		// The setup log is where an operator meets the rerun, so pin its wording:
		// the policy is every dispatch until the build provably succeeds, not
		// once — a build that keeps failing re-runs each time even when its
		// trigger paths did not change (see the manifest reference's build-state
		// section, which quotes this line).
		manifestPath := writeManifest(t, repoDir, head)

		var buf bytes.Buffer
		log.SetOutput(&buf)
		log.SetColors(false)
		defer func() { log.SetOutput(os.Stderr); log.SetColors(true) }()

		res, err := newOrch(t, manifestPath).Setup(head)
		require.NoError(t, err)
		assert.True(t, res.RunBuilds["app"])
		assert.Contains(t, buf.String(),
			"baseline unknown - will run on every dispatch until it succeeds, even if its triggers did not match")
	})
}

// stripStateBlock rewrites the fixture manifest without its state: block,
// returning the manifest path. This models the #731 virgin-history shape: no
// state has ever been recorded.
func stripStateBlock(t *testing.T, repoDir string) string {
	t.Helper()
	manifestPath := filepath.Join(repoDir, ".github", "manifest.yaml")
	manifest, err := os.ReadFile(manifestPath)
	require.NoError(t, err)
	idx := strings.Index(string(manifest), "  state:")
	require.GreaterOrEqual(t, idx, 0, "fixture manifest must carry a state block to strip")
	stripped := manifest[:idx]
	require.NoError(t, os.WriteFile(manifestPath, stripped, 0o644))
	return manifestPath
}
