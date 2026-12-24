package orchestrate

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stablekernel/cascade/internal/config"
)

// gitEnv returns a deterministic git identity so commits work in CI runners
// that have no global git config.
func gitEnv() []string {
	return append(os.Environ(),
		"GIT_AUTHOR_NAME=cascade-test",
		"GIT_AUTHOR_EMAIL=cascade-test@example.com",
		"GIT_COMMITTER_NAME=cascade-test",
		"GIT_COMMITTER_EMAIL=cascade-test@example.com",
	)
}

// runGit runs a git command in dir and fails the test on error.
func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = gitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// writeFile writes a file under dir, creating parent directories.
func writeFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	full := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir for %s: %v", rel, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
}

// initRepo creates a real git repo with an initial non-src commit (so HEAD~1
// exists) followed by a src/** commit (HEAD). It returns the repo root and the
// HEAD SHA of the src commit.
func initRepo(t *testing.T) (repoDir, headSHA string) {
	t.Helper()
	repoDir = t.TempDir()
	runGit(t, repoDir, "init", "-b", "main")

	// Initial, non-src commit so HEAD~1 exists.
	writeFile(t, repoDir, "README.md", "# fixture\n")
	runGit(t, repoDir, "add", "README.md")
	runGit(t, repoDir, "commit", "-m", "chore: init")

	// A src/** commit becomes HEAD.
	writeFile(t, repoDir, "src/app.go", "package main\n\nfunc main() {}\n")
	runGit(t, repoDir, "add", "src/app.go")
	runGit(t, repoDir, "commit", "-m", "feat: add app")

	headSHA = runGit(t, repoDir, "rev-parse", "HEAD")
	return repoDir, headSHA
}

// writeManifest writes a no-environment manifest under <repo>/.github/manifest.yaml
// with a single build on src/** triggers and records prerelease state at the
// given SHA. It returns the manifest path.
func writeManifest(t *testing.T, repoDir, stateSHA string) string {
	t.Helper()
	manifestPath := filepath.Join(repoDir, ".github", "manifest.yaml")
	manifest := `ci:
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
      sha: ` + stateSHA + `
      version: v0.1.0-rc.0
`
	writeFile(t, repoDir, ".github/manifest.yaml", manifest)
	return manifestPath
}

// writeManifestWithBuildLeaf is writeManifest plus a per-build success leaf at
// the same SHA: the shape the generated Update Manifest step, the CLI Finalize
// and the hotfix finalizer write after a successful build — sha AND
// successful_sha bound to the same revision. That marker pair is the only
// state shape that proves a build succeeded (#729, rebuild-once decision); a
// leaf with a bare sha (legacy writer, or an overwrite past the proven
// revision) is an unproven build and is reselected. The artifact_id is
// deliberately a stale digest: it lets the finalize tests observe that a
// successful run with no fresh id clears it instead of pairing it with the
// new SHA.
func writeManifestWithBuildLeaf(t *testing.T, repoDir, stateSHA string) string {
	t.Helper()
	manifestPath := filepath.Join(repoDir, ".github", "manifest.yaml")
	manifest := `ci:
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
      sha: ` + stateSHA + `
      version: v0.1.0-rc.0
      builds:
        app:
          sha: ` + stateSHA + `
          successful_sha: ` + stateSHA + `
          artifact_id: sha256:seeded-stale-id
`
	writeFile(t, repoDir, ".github/manifest.yaml", manifest)
	return manifestPath
}

// TestSetup_NoChangeReDispatch_SkipsBuild verifies that when HEAD is unchanged
// since the last successful build (envState.Builds[app].SHA == HEAD), a build
// with no dependent deploy is SKIPPED rather than re-run. This is the genuine
// no-change skip from #351, anchored on a proven per-build success leaf
// (#729): an aggregate-only state row proves nothing about the build.
func TestSetup_NoChangeReDispatch_SkipsBuild(t *testing.T) {
	repoDir, headSHA := initRepo(t)

	// State records a successful build of app at HEAD (per-build leaf).
	manifestPath := writeManifestWithBuildLeaf(t, repoDir, headSHA)

	orch, err := NewOrchestrator(manifestPath, "ci", "prerelease")
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}

	res, err := orch.Setup(headSHA)
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}

	if res.RunBuilds["app"] {
		t.Errorf("RunBuilds[app] = true, want false (no-change re-dispatch should skip the build)")
	}
}

// TestSetup_NewCommit_RunsBuild is the positive counterpart: once HEAD advances
// past the recorded per-build success SHA with a src change, the build must run
// again.
func TestSetup_NewCommit_RunsBuild(t *testing.T) {
	repoDir, oldHead := initRepo(t)

	// State still points at the previous successful build.
	manifestPath := writeManifestWithBuildLeaf(t, repoDir, oldHead)

	// Advance HEAD with a new src commit.
	writeFile(t, repoDir, "src/feature.go", "package main\n\nfunc Feature() {}\n")
	runGit(t, repoDir, "add", "src/feature.go")
	runGit(t, repoDir, "commit", "-m", "feat: add feature")
	newHead := runGit(t, repoDir, "rev-parse", "HEAD")

	orch, err := NewOrchestrator(manifestPath, "ci", "prerelease")
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}

	res, err := orch.Setup(newHead)
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}

	if !res.RunBuilds["app"] {
		t.Errorf("RunBuilds[app] = false, want true (a new src commit must re-run the build)")
	}
}

// TestSetup_DryrunTagPresent_DoesNotBreakVersionCalc reproduces the nightly
// dry-run failure: a vX.Y.Z-dryrun.N exercise tag is cut against the repo and
// sorts newer (by base version) than the real releases. Version discovery must
// ignore it so the no-environment version calculation continues from the latest
// valid release instead of choking on an unparseable tag.
func TestSetup_DryrunTagPresent_DoesNotBreakVersionCalc(t *testing.T) {
	repoDir, headSHA := initRepo(t)
	manifestPath := writeManifest(t, repoDir, headSHA)

	// Real releases plus a higher-sorting dry-run exercise tag and a foreign tag.
	runGit(t, repoDir, "tag", "v0.5.0")
	runGit(t, repoDir, "tag", "v0.5.1")
	runGit(t, repoDir, "tag", "v0.6.0-dryrun.1")
	runGit(t, repoDir, "tag", "vnightly")

	// The git package reads tags from the process working directory, so run from
	// inside the fixture repo to exercise its tag set (mirrors how the original
	// failure surfaced when a -dryrun tag lived in the checked-out repo).
	orig, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(repoDir); err != nil {
		t.Fatalf("chdir repo: %v", err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(orig); err != nil {
			t.Fatalf("restore cwd: %v", err)
		}
	})

	orch, err := NewOrchestrator(manifestPath, "ci", "prerelease")
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}

	// Before the fix this failed with "calculating version: invalid version
	// format: v0.6.0-dryrun.1".
	if _, err := orch.Setup(headSHA); err != nil {
		t.Fatalf("Setup with a -dryrun tag present must not fail version calc: %v", err)
	}
}

// TestSetup_AggregateOnlyState_RunsBuild is the #729 repro at the Setup
// boundary: prerelease.sha records an orchestration attempt (the generated
// no-environment writer sets it after a failed build), no per-build leaf
// exists, and the only change since that attempt is the state commit itself.
// The aggregate SHA is not proof the build succeeded, so the build base must be
// unknown and the build must RE-RUN instead of skipping on the failed attempt.
func TestSetup_AggregateOnlyState_RunsBuild(t *testing.T) {
	repoDir, headSHA := initRepo(t)

	// Aggregate-only state at HEAD: exactly what the pre-fix writer left after
	// a failed build's finalize.
	manifestPath := writeManifest(t, repoDir, headSHA)

	orch, err := NewOrchestrator(manifestPath, "ci", "prerelease")
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}

	res, err := orch.Setup(headSHA)
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}

	if !res.RunBuilds["app"] {
		t.Errorf("RunBuilds[app] = false, want true: an aggregate-only state row is an attempt record, not build success; the build must be reselected (#729)")
	}
	if base := res.BaseSHAs["build_app"]; base != "" {
		t.Errorf("BaseSHAs[build_app] = %q, want empty: the attempted SHA must not become the build baseline", base)
	}
}

// TestFinalize_RecordsPerBuildSHA verifies that a successful build's SHA and
// successful_sha marker are recorded together into envState.Builds, that the
// stale seeded artifact_id is cleared, and that a FRESH orchestrator reloading
// the persisted manifest skips the build off the reloaded marker pair.
func TestFinalize_RecordsPerBuildSHA(t *testing.T) {
	repoDir, headSHA := initRepo(t)
	// Seed a proven-shaped leaf at an older revision carrying a stale artifact
	// id, so the finalize below exercises both success-only invariants: the
	// marker pair advancing to HEAD, and the stale id being cleared.
	manifestPath := writeManifestWithBuildLeaf(t, repoDir, "oldbuildsha")

	// Finalize commits and pushes the updated manifest. Wire up a bare remote
	// and an upstream so the push has a destination in this hermetic fixture.
	remoteDir := t.TempDir()
	runGit(t, remoteDir, "init", "--bare", "-b", "main")
	runGit(t, repoDir, "remote", "add", "origin", remoteDir)
	runGit(t, repoDir, "push", "-u", "origin", "main")

	orch, err := NewOrchestrator(manifestPath, "ci", "prerelease")
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}

	// Run Finalize in dry-run-free mode. It writes the config file and commits
	// and pushes to the bare remote wired above; the assertions below then read
	// both the in-memory state and the persisted manifest back from disk.
	err = orch.Finalize(headSHA, "v0.1.0-rc.0",
		map[string]string{},
		map[string]string{"app": "success"},
	)
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}

	envState := orch.cicdFile.State["prerelease"]
	if envState == nil {
		t.Fatalf("prerelease state is nil after Finalize")
		return
	}
	bs := envState.Builds["app"]
	if bs == nil {
		t.Fatalf("envState.Builds[app] is nil; expected a recorded build state")
		return
	}
	if bs.SHA != headSHA {
		t.Errorf("envState.Builds[app].SHA = %q, want %q", bs.SHA, headSHA)
	}
	if bs.SuccessfulSHA != headSHA {
		t.Errorf("envState.Builds[app].SuccessfulSHA = %q, want %q: sha and successful_sha must advance together on success", bs.SuccessfulSHA, headSHA)
	}
	if bs.BuiltAt == "" {
		t.Errorf("envState.Builds[app].BuiltAt is empty; expected a timestamp")
	}
	if bs.ArtifactID != "" {
		t.Errorf("envState.Builds[app].ArtifactID = %q, want empty: a successful finalize with no fresh id clears the stale seeded id", bs.ArtifactID)
	}

	// Reload the persisted manifest the way the next dispatch would and prove
	// the marker survived the write: a fresh orchestrator must skip the build
	// off the reloaded sha == successful_sha pair, anchored at HEAD. A finalize
	// that dropped the SuccessfulSHA write or skipped the artifact-id clearing
	// fails here, not just in memory.
	reloaded, err := NewOrchestrator(manifestPath, "ci", "prerelease")
	if err != nil {
		t.Fatalf("NewOrchestrator (reload): %v", err)
	}
	res, err := reloaded.Setup(headSHA)
	if err != nil {
		t.Fatalf("Setup (reload): %v", err)
	}
	if res.RunBuilds["app"] {
		t.Errorf("RunBuilds[app] = true after reload, want false: the persisted sha == successful_sha pair must anchor the no-change skip")
	}
	if base := res.BaseSHAs["build_app"]; base != headSHA {
		t.Errorf("BaseSHAs[build_app] = %q after reload, want %q: the baseline must come from the persisted success marker", base, headSHA)
	}
	if id := reloaded.cicdFile.State["prerelease"].Builds["app"].ArtifactID; id != "" {
		t.Errorf("reloaded artifact_id = %q, want empty", id)
	}
	_ = config.BuildState{} // keep config import meaningful if assertions change
}
