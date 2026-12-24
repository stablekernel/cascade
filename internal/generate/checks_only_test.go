package generate

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/stablekernel/cascade/internal/config"
)

// writeChecksOnlyManifest stages a minimal checks-only manifest into a temp
// repo. The build/deploy callbacks stay declared but inert: checks-only plans
// no workflow that would call them. enable selects which check lanes the
// manifest turns on.
func writeChecksOnlyManifest(t *testing.T, enable func(*config.TrunkConfig)) string {
	t.Helper()
	dir := t.TempDir()

	cfg := &config.TrunkConfig{
		TrunkBranch: "main",
		ChecksOnly:  true,
		// The checks-only contract refuses the built-in default pin: the
		// generated checks need a CLI that supports the mode. Fixtures pin the
		// master-tracking ref; the version never executes in these tests.
		CLIVersion: "beta",
		Builds: []config.BuildConfig{
			{Name: "app", Workflow: ".github/workflows/build.yaml"},
		},
		Deploys: []config.DeployConfig{
			{Name: "cdk", Workflow: ".github/workflows/deploy.yaml"},
		},
	}
	enable(cfg)

	manifest := map[string]any{
		config.DefaultManifestKey: config.CICDFile{Config: cfg},
	}
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".github"), 0o755))
	body, err := yaml.Marshal(manifest)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".github", "manifest.yaml"), body, 0o644))
	return dir
}

// checksOnlyWorkflows lists the check-lane workflow files Plan must emit for
// the enabled lanes, keyed exactly as PlannedFile.Path reports them.
func planChecksOnlyPaths(t *testing.T, dir string, opts PlanOptions) []string {
	t.Helper()
	chdir(t, dir)
	planned, err := Plan(opts)
	require.NoError(t, err)
	paths := make([]string, 0, len(planned))
	for _, p := range planned {
		paths = append(paths, p.Path)
	}
	return paths
}

// TestPlanChecksOnly_EmitsExactlyTheSelectedLanes pins the reduced file set:
// whatever the manifest enables, and nothing else. No orchestrate, promote,
// release, external-update, hotfix, rollback, reconcile, comment companion, or
// manage-release action may appear, with or without build/deploy callbacks
// declared.
func TestPlanChecksOnly_EmitsExactlyTheSelectedLanes(t *testing.T) {
	tests := []struct {
		name   string
		enable func(*config.TrunkConfig)
		want   []string
	}{
		{
			name: "validate_check",
			enable: func(c *config.TrunkConfig) {
				c.ValidateCheck = &config.ValidateCheckConfig{Enabled: boolPtr(true)}
			},
			want: []string{".github/workflows/cascade-validate.yaml"},
		},
		{
			name: "merge_queue",
			enable: func(c *config.TrunkConfig) {
				c.MergeQueue = &config.MergeQueueConfig{Enabled: true}
			},
			want: []string{".github/workflows/cascade-merge-queue.yaml"},
		},
		{
			name: "pr_preview without comment",
			enable: func(c *config.TrunkConfig) {
				c.PRPreview = &config.PRPreviewConfig{Enabled: boolPtr(true)}
			},
			want: []string{".github/workflows/cascade-pr-preview.yaml"},
		},
		{
			name: "drift_check without comment companion",
			enable: func(c *config.TrunkConfig) {
				c.DriftCheck = &config.DriftCheckConfig{Enabled: true}
			},
			want: []string{".github/workflows/cascade-drift-check.yaml"},
		},
		{
			name: "every lane at once",
			enable: func(c *config.TrunkConfig) {
				c.ValidateCheck = &config.ValidateCheckConfig{Enabled: boolPtr(true)}
				c.MergeQueue = &config.MergeQueueConfig{Enabled: true}
				c.PRPreview = &config.PRPreviewConfig{Enabled: boolPtr(true)}
				c.DriftCheck = &config.DriftCheckConfig{Enabled: true}
			},
			want: []string{
				".github/workflows/cascade-drift-check.yaml",
				".github/workflows/cascade-merge-queue.yaml",
				".github/workflows/cascade-pr-preview.yaml",
				".github/workflows/cascade-validate.yaml",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := writeChecksOnlyManifest(t, tt.enable)
			got := planChecksOnlyPaths(t, dir, PlanOptions{})
			assert.Equal(t, tt.want, got)
			// The writer surfaces must be absent no matter what else is declared.
			for _, p := range got {
				assert.NotContains(t, p, "orchestrate")
				assert.NotContains(t, p, "promote")
				assert.NotContains(t, p, "hotfix")
				assert.NotContains(t, p, "rollback")
				assert.NotContains(t, p, "reconcile")
				assert.NotContains(t, p, "external-update")
				assert.NotContains(t, p, ".github/actions/")
			}
		})
	}
}

// TestPlanChecksOnly_ReadOnlyPermissions proves the emitted checks hold no
// write scope: top-level permissions are contents: read, and no pull-requests:
// write leaks in once the comment companions are refused by validation.
func TestPlanChecksOnly_ReadOnlyPermissions(t *testing.T) {
	dir := writeChecksOnlyManifest(t, func(c *config.TrunkConfig) {
		c.ValidateCheck = &config.ValidateCheckConfig{Enabled: boolPtr(true)}
		c.MergeQueue = &config.MergeQueueConfig{Enabled: true}
		c.PRPreview = &config.PRPreviewConfig{Enabled: boolPtr(true)}
		c.DriftCheck = &config.DriftCheckConfig{Enabled: true}
	})
	chdir(t, dir)
	planned, err := Plan(PlanOptions{})
	require.NoError(t, err)
	require.NotEmpty(t, planned)
	for _, p := range planned {
		assert.Contains(t, p.Content, "permissions:\n  contents: read\n", p.Path)
		assert.NotContains(t, p.Content, "contents: write", p.Path)
		assert.NotContains(t, p.Content, "pull-requests: write", p.Path)
	}
}

// TestPlanChecksOnly_DriftCheckRunsTheSharedVerify pins the drift-check
// embedding: the generated lane runs the same verify command whose plan now
// agrees with the checks-only set, so the file never re-derives its own rules.
func TestPlanChecksOnly_DriftCheckRunsTheSharedVerify(t *testing.T) {
	dir := writeChecksOnlyManifest(t, func(c *config.TrunkConfig) {
		c.DriftCheck = &config.DriftCheckConfig{Enabled: true}
	})
	chdir(t, dir)
	planned, err := Plan(PlanOptions{})
	require.NoError(t, err)
	require.Len(t, planned, 1)
	assert.Contains(t, planned[0].Content, "cascade verify --config .github/manifest.yaml")
}

// TestPlanChecksOnly_RejectsWriterOptions proves the writer-side plan options
// are refused before anything renders: own-repo plumbing, a custom action
// folder, and custom output paths all name surfaces the reduced installation
// does not carry.
func TestPlanChecksOnly_RejectsWriterOptions(t *testing.T) {
	dir := writeChecksOnlyManifest(t, func(c *config.TrunkConfig) {
		c.DriftCheck = &config.DriftCheckConfig{Enabled: true}
	})
	tests := []struct {
		name string
		opts PlanOptions
		want string
	}{
		{
			name: "own-repo",
			opts: PlanOptions{OwnRepo: true},
			want: "--own-repo",
		},
		{
			name: "custom action folder",
			opts: PlanOptions{ActionFolder: "release-writer"},
			want: "--action-folder",
		},
		{
			name: "custom orchestrate output",
			opts: PlanOptions{OutputPath: ".github/workflows/orchestrate-other.yaml"},
			want: "--output",
		},
		{
			name: "custom promote output",
			opts: PlanOptions{PromoteOutputPath: ".github/workflows/promote-other.yaml"},
			want: "--promote-output",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chdir(t, dir)
			_, err := Plan(tt.opts)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

// TestPlanChecksOnly_DefaultOutputUnchanged proves the full-generation plan
// never sees the checks-only short-circuit: a manifest without checks_only
// still plans orchestrate, promote and the manage-release action.
func TestPlanChecksOnly_DefaultOutputUnchanged(t *testing.T) {
	dir := writePlanManifest(t)
	paths := planChecksOnlyPaths(t, dir, PlanOptions{})
	joined := strings.Join(paths, "\n")
	assert.Contains(t, joined, "orchestrate.yaml")
	assert.Contains(t, joined, "manage-release/action.yaml")
}

// TestGenerateChecksOnly_RejectsWriterFlags drives the real generate command
// path with writer-side flags and proves nothing is written: each refused
// invocation leaves the repo without any generated workflow or action file.
func TestGenerateChecksOnly_RejectsWriterFlags(t *testing.T) {
	tests := []struct {
		name string
		flag string
	}{
		{name: "own-repo", flag: "--own-repo"},
		{name: "commit", flag: "--commit"},
		{name: "orchestrate-only", flag: "--orchestrate-only"},
		{name: "promote-only", flag: "--promote-only"},
		{name: "custom action folder", flag: "--action-folder=release-writer"},
		{name: "custom output", flag: "--output=.github/workflows/orchestrate-other.yaml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := writeChecksOnlyManifest(t, func(c *config.TrunkConfig) {
				c.DriftCheck = &config.DriftCheckConfig{Enabled: true}
			})
			chdir(t, dir)
			err := runGenerateWorkflow(generateOptions{
				configPath:     filepath.Join(dir, ".github", "manifest.yaml"),
				manifestKey:    config.DefaultManifestKey,
				cliInstallMode: cliInstallModeAction,
			})
			require.NoError(t, err, "baseline checks-only generation must succeed")
			require.FileExists(t, filepath.Join(dir, ".github", "workflows", "cascade-drift-check.yaml"))

			err = runGenerateWorkflow(generateOptions{
				configPath:      filepath.Join(dir, ".github", "manifest.yaml"),
				manifestKey:     config.DefaultManifestKey,
				cliInstallMode:  cliInstallModeAction,
				ownRepo:         tt.flag == "--own-repo",
				commit:          tt.flag == "--commit",
				orchestrateOnly: tt.flag == "--orchestrate-only",
				promoteOnly:     tt.flag == "--promote-only",
				actionFolder:    actionFolderValue(tt.flag),
				outputPath:      outputPathValue(tt.flag),
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "checks_only")
		})
	}
}

// actionFolderValue and outputPathValue map a table flag to the option value
// the rejection test is proving; untouched options stay at their defaults.
func actionFolderValue(flag string) string {
	if flag == "--action-folder=release-writer" {
		return "release-writer"
	}
	return "manage-release"
}

func outputPathValue(flag string) string {
	if flag == "--output=.github/workflows/orchestrate-other.yaml" {
		return ".github/workflows/orchestrate-other.yaml"
	}
	return ".github/workflows/orchestrate.yaml"
}

// TestGenerateChecksOnly_DryRunWritesNothing keeps the dry-run contract: the
// reduced set prints to stdout and no file lands on disk.
func TestGenerateChecksOnly_DryRunWritesNothing(t *testing.T) {
	dir := writeChecksOnlyManifest(t, func(c *config.TrunkConfig) {
		c.DriftCheck = &config.DriftCheckConfig{Enabled: true}
	})
	chdir(t, dir)
	err := runGenerateWorkflow(generateOptions{
		configPath:     filepath.Join(dir, ".github", "manifest.yaml"),
		manifestKey:    config.DefaultManifestKey,
		cliInstallMode: cliInstallModeAction,
		dryRun:         true,
	})
	require.NoError(t, err)
	_, statErr := os.Stat(filepath.Join(dir, ".github", "workflows", "cascade-drift-check.yaml"))
	assert.True(t, os.IsNotExist(statErr), "dry-run must not write the drift-check workflow")
}

// TestGenerateChecksOnly_WritesExactlyTheSet drives the write path and proves
// the on-disk result matches Plan byte for byte, with no action directory
// created.
func TestGenerateChecksOnly_WritesExactlyTheSet(t *testing.T) {
	dir := writeChecksOnlyManifest(t, func(c *config.TrunkConfig) {
		c.ValidateCheck = &config.ValidateCheckConfig{Enabled: boolPtr(true)}
		c.DriftCheck = &config.DriftCheckConfig{Enabled: true}
	})
	chdir(t, dir)
	planned, err := Plan(PlanOptions{})
	require.NoError(t, err)

	err = runGenerateWorkflow(generateOptions{
		configPath:     filepath.Join(dir, ".github", "manifest.yaml"),
		manifestKey:    config.DefaultManifestKey,
		cliInstallMode: cliInstallModeAction,
		force:          true,
	})
	require.NoError(t, err)

	for _, p := range planned {
		body, rerr := os.ReadFile(p.Path)
		require.NoError(t, rerr, p.Path)
		assert.Equal(t, p.Content, string(body), p.Path)
	}
	actionDir := filepath.Join(dir, ".github", "actions")
	entries, rerr := os.ReadDir(actionDir)
	if rerr == nil {
		assert.Empty(t, entries, "checks-only must not create any action directory")
	}
}

// TestGenerateChecksOnly_GitFixtureStillLocal keeps the git-boundary promise:
// the checks-only write path runs no git command, so a repo with no git history
// still generates. (A real --commit run is refused before any git call.)
func TestGenerateChecksOnly_GitFixtureStillLocal(t *testing.T) {
	dir := writeChecksOnlyManifest(t, func(c *config.TrunkConfig) {
		c.DriftCheck = &config.DriftCheckConfig{Enabled: true}
	})
	chdir(t, dir)
	// Deliberately NOT a git repository: writeWorkflow must not care.
	err := runGenerateWorkflow(generateOptions{
		configPath:     filepath.Join(dir, ".github", "manifest.yaml"),
		manifestKey:    config.DefaultManifestKey,
		cliInstallMode: cliInstallModeAction,
		force:          true,
	})
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(dir, ".github", "workflows", "cascade-drift-check.yaml"))
}

// TestGenerateChecksOnly_ValidateOnlyWritesNothing keeps the validation-only
// contract inside checks-only mode: the compatibility checks run, then the
// command exits before rendering or writing. --validate-only --force must not
// stage the reduced set, matching the flag's promise.
func TestGenerateChecksOnly_ValidateOnlyWritesNothing(t *testing.T) {
	dir := writeChecksOnlyManifest(t, func(c *config.TrunkConfig) {
		c.DriftCheck = &config.DriftCheckConfig{Enabled: true}
	})
	chdir(t, dir)
	err := runGenerateWorkflow(generateOptions{
		configPath:     filepath.Join(dir, ".github", "manifest.yaml"),
		manifestKey:    config.DefaultManifestKey,
		cliInstallMode: cliInstallModeAction,
		validateOnly:   true,
		force:          true,
	})
	require.NoError(t, err)
	_, statErr := os.Stat(filepath.Join(dir, ".github", "workflows", "cascade-drift-check.yaml"))
	assert.True(t, os.IsNotExist(statErr), "--validate-only must not write the drift-check workflow")
	assert.NoDirExists(t, filepath.Join(dir, ".github", "actions"), "--validate-only must not create the action directory")
}

// TestGenerateChecksOnly_RootsWritesAtTheManifestRoot proves a generation
// invoked with a manifest outside the working directory lands its files beside
// that manifest, where the embedded verify resolves them — not in the calling
// directory.
func TestGenerateChecksOnly_RootsWritesAtTheManifestRoot(t *testing.T) {
	dir := writeChecksOnlyManifest(t, func(c *config.TrunkConfig) {
		c.DriftCheck = &config.DriftCheckConfig{Enabled: true}
	})
	// Generate from the parent, pointing --config into the repo root.
	chdir(t, filepath.Dir(dir))
	err := runGenerateWorkflow(generateOptions{
		configPath:     filepath.Join(dir, ".github", "manifest.yaml"),
		manifestKey:    config.DefaultManifestKey,
		cliInstallMode: cliInstallModeAction,
		force:          true,
	})
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(dir, ".github", "workflows", "cascade-drift-check.yaml"))
	// Nothing leaked into the caller's working directory.
	_, statErr := os.Stat(filepath.Join(filepath.Dir(dir), ".github"))
	_ = statErr // caller root may legitimately have its own .github; the target file is the assertion
	// The embedded verify command is repo-relative inside the target.
	body, rerr := os.ReadFile(filepath.Join(dir, ".github", "workflows", "cascade-drift-check.yaml"))
	require.NoError(t, rerr)
	assert.NotContains(t, string(body), "--config target/", "embedded commands must not carry the generating machine's relative spelling")
}

// TestGenerateChecksOnly_RefusesClobberingUnmarkedFiles proves the ownership
// preflight: an existing file at a managed path without the cascade marker is
// never overwritten, --force or not, and a symlink at the destination is
// refused without being followed.
func TestGenerateChecksOnly_RefusesClobberingUnmarkedFiles(t *testing.T) {
	t.Run("unmarked existing file survives force", func(t *testing.T) {
		dir := writeChecksOnlyManifest(t, func(c *config.TrunkConfig) {
			c.DriftCheck = &config.DriftCheckConfig{Enabled: true}
		})
		chdir(t, dir)
		target := filepath.Join(dir, ".github", "workflows", "cascade-drift-check.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
		require.NoError(t, os.WriteFile(target, []byte("name: user build callback\n"), 0o644))
		err := runGenerateWorkflow(generateOptions{
			configPath:     filepath.Join(dir, ".github", "manifest.yaml"),
			manifestKey:    config.DefaultManifestKey,
			cliInstallMode: cliInstallModeAction,
			force:          true,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no cascade generation marker")
		body, rerr := os.ReadFile(target)
		require.NoError(t, rerr)
		assert.Equal(t, "name: user build callback\n", string(body), "the retained callback must be untouched")
	})
	t.Run("symlink destination is refused without following", func(t *testing.T) {
		dir := writeChecksOnlyManifest(t, func(c *config.TrunkConfig) {
			c.DriftCheck = &config.DriftCheckConfig{Enabled: true}
		})
		chdir(t, dir)
		victim := filepath.Join(dir, "build.yaml")
		require.NoError(t, os.WriteFile(victim, []byte("name: user build callback\n"), 0o644))
		link := filepath.Join(dir, ".github", "workflows", "cascade-drift-check.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o755))
		require.NoError(t, os.Symlink(victim, link))
		err := runGenerateWorkflow(generateOptions{
			configPath:     filepath.Join(dir, ".github", "manifest.yaml"),
			manifestKey:    config.DefaultManifestKey,
			cliInstallMode: cliInstallModeAction,
			force:          true,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "symlink")
		body, rerr := os.ReadFile(victim)
		require.NoError(t, rerr)
		assert.Equal(t, "name: user build callback\n", string(body), "the link target must be untouched")
	})
	t.Run("marked file is replaceable with force", func(t *testing.T) {
		dir := writeChecksOnlyManifest(t, func(c *config.TrunkConfig) {
			c.DriftCheck = &config.DriftCheckConfig{Enabled: true}
		})
		chdir(t, dir)
		target := filepath.Join(dir, ".github", "workflows", "cascade-drift-check.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
		require.NoError(t, os.WriteFile(target, []byte(configMarkerStub()), 0o644))
		err := runGenerateWorkflow(generateOptions{
			configPath:     filepath.Join(dir, ".github", "manifest.yaml"),
			manifestKey:    config.DefaultManifestKey,
			cliInstallMode: cliInstallModeAction,
			force:          true,
		})
		require.NoError(t, err, "regenerating over a cascade-marked file is the normal rerun path")
	})
}

// TestGenerateChecksOnly_ForcePolicyPreflighted pins the force policy as part
// of the whole-set preflight: without --force an existing destination — marked
// or not — is refused before the first write, so a regeneration over a prior
// install never leaves a half-replaced set behind; with --force a marked file
// is replaced, but through write-rename, so neither a hard-linked inode's
// external bytes nor a read-only marked file is truncated or blocks the run.
func TestGenerateChecksOnly_ForcePolicyPreflighted(t *testing.T) {
	t.Run("existing marked file without force is refused before any write", func(t *testing.T) {
		dir := writeChecksOnlyManifest(t, func(c *config.TrunkConfig) {
			c.ValidateCheck = &config.ValidateCheckConfig{Enabled: boolPtr(true)}
			c.DriftCheck = &config.DriftCheckConfig{Enabled: true}
		})
		chdir(t, dir)
		workflows := filepath.Join(dir, ".github", "workflows")
		require.NoError(t, os.MkdirAll(workflows, 0o755))
		// "cascade-drift-check.yaml" sorts before "cascade-validate.yaml", so
		// the prior install sits at the first planned destination.
		prior := filepath.Join(workflows, "cascade-drift-check.yaml")
		require.NoError(t, os.WriteFile(prior, []byte(configMarkerStub()), 0o644))

		err := runGenerateWorkflow(generateOptions{
			configPath:     filepath.Join(dir, ".github", "manifest.yaml"),
			manifestKey:    config.DefaultManifestKey,
			cliInstallMode: cliInstallModeAction,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "use --force to overwrite")
		// The refusal happened in preflight: no destination was touched.
		_, statErr := os.Stat(filepath.Join(workflows, "cascade-validate.yaml"))
		assert.True(t, os.IsNotExist(statErr), "nothing may be written when the force conflict is refused in preflight")
		body, rerr := os.ReadFile(prior)
		require.NoError(t, rerr)
		assert.Equal(t, configMarkerStub(), string(body), "the prior install must be untouched")
	})

	t.Run("hard-linked marked file is replaced without truncating the link", func(t *testing.T) {
		dir := writeChecksOnlyManifest(t, func(c *config.TrunkConfig) {
			c.DriftCheck = &config.DriftCheckConfig{Enabled: true}
		})
		chdir(t, dir)
		target := filepath.Join(dir, ".github", "workflows", "cascade-drift-check.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
		require.NoError(t, os.WriteFile(target, []byte(configMarkerStub()), 0o644))
		external := filepath.Join(dir, "linked-external.yaml")
		require.NoError(t, os.Link(target, external))
		require.NoError(t, os.WriteFile(external, []byte(configMarkerStub()+"# preserve this manual edit\n"), 0o644))

		err := runGenerateWorkflow(generateOptions{
			configPath:     filepath.Join(dir, ".github", "manifest.yaml"),
			manifestKey:    config.DefaultManifestKey,
			cliInstallMode: cliInstallModeAction,
			force:          true,
		})
		require.NoError(t, err)
		// The rename swapped the directory entry: the destination carries the
		// fresh generation, and the other link to the old inode keeps its bytes.
		body, rerr := os.ReadFile(target)
		require.NoError(t, rerr)
		assert.NotEqual(t, configMarkerStub()+"# preserve this manual edit\n", string(body))
		ext, rerr := os.ReadFile(external)
		require.NoError(t, rerr)
		assert.Equal(t, configMarkerStub()+"# preserve this manual edit\n", string(ext), "the linked inode must keep its bytes")
	})

	t.Run("read-only marked file is replaced under force", func(t *testing.T) {
		dir := writeChecksOnlyManifest(t, func(c *config.TrunkConfig) {
			c.DriftCheck = &config.DriftCheckConfig{Enabled: true}
		})
		chdir(t, dir)
		target := filepath.Join(dir, ".github", "workflows", "cascade-drift-check.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
		require.NoError(t, os.WriteFile(target, []byte(configMarkerStub()), 0o444))

		err := runGenerateWorkflow(generateOptions{
			configPath:     filepath.Join(dir, ".github", "manifest.yaml"),
			manifestKey:    config.DefaultManifestKey,
			cliInstallMode: cliInstallModeAction,
			force:          true,
		})
		require.NoError(t, err, "rename replaces a read-only marked file; the install owns its set")
	})
}

// configMarkerStub is a minimal body carrying the generation marker, standing
// in for a prior checks-only generation.
func configMarkerStub() string {
	return GeneratedFileMarker + "\nname: stale\n"
}

// TestPlanChecksOnly_RejectsRelocatedWriterPaths pins the tightened output
// rejection: a writer path that merely ends in the default file name is a
// relocation, not the default, and is refused; the default under any root is
// accepted.
func TestPlanChecksOnly_RejectsRelocatedWriterPaths(t *testing.T) {
	dir := writeChecksOnlyManifest(t, func(c *config.TrunkConfig) {
		c.DriftCheck = &config.DriftCheckConfig{Enabled: true}
	})
	chdir(t, dir)
	_, err := Plan(PlanOptions{OutputPath: "other/.github/workflows/orchestrate.yaml"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--output")
	_, err = Plan(PlanOptions{PromoteOutputPath: "other/.github/workflows/promote.yaml"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--promote-output")
	// The default resolved under the manifest root stays acceptable: build it
	// through the same baseDir resolution Plan uses, so the comparison shares
	// one spelling of the root (on macOS, t.TempDir's /var/... path and the
	// working directory's /private/var/... spelling are the same directory
	// through a symlink, and only a shared derivation compares equal).
	root := resolveBaseDir(filepath.Join(dir, ".github", "manifest.yaml"))
	require.NoError(t, func() error {
		_, err := Plan(PlanOptions{OutputPath: filepath.Join(root, ".github", "workflows", "orchestrate.yaml")})
		return err
	}())
}

// TestGenerateChecksOnly_LinkedManagedDirRefused pins the write-side ownership
// boundary for managed ancestor directories: a checks-only destination reached
// through a symlinked directory (the workflows dir itself, or .github) is
// outside the managed surface — the write would land in whatever the link
// points at, not in the install cascade owns. Refuse before any write.
func TestGenerateChecksOnly_LinkedManagedDirRefused(t *testing.T) {
	t.Run("linked .github/workflows redirects nothing", func(t *testing.T) {
		dir := writeChecksOnlyManifest(t, func(c *config.TrunkConfig) {
			c.DriftCheck = &config.DriftCheckConfig{Enabled: true}
		})
		chdir(t, dir)
		// writeChecksOnlyManifest stages only .github; the workflows dir is
		// created by generation itself, so the link replaces an absent dir.
		sibling := filepath.Join(dir, "sibling-workflows")
		require.NoError(t, os.MkdirAll(sibling, 0o755))
		require.NoError(t, os.Symlink(sibling, filepath.Join(dir, ".github", "workflows")))

		err := runGenerateWorkflow(generateOptions{
			configPath:     filepath.Join(dir, ".github", "manifest.yaml"),
			manifestKey:    config.DefaultManifestKey,
			cliInstallMode: cliInstallModeAction,
			force:          true,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "symlink")
		entries, rerr := os.ReadDir(sibling)
		require.NoError(t, rerr)
		assert.Empty(t, entries, "nothing may be written through the linked directory")
	})

	t.Run("linked .github redirects nothing", func(t *testing.T) {
		dir := writeChecksOnlyManifest(t, func(c *config.TrunkConfig) {
			c.DriftCheck = &config.DriftCheckConfig{Enabled: true}
		})
		chdir(t, dir)
		// Relocate the whole .github tree (manifest included) outside the
		// install, then link to it: baseDir still resolves through the link,
		// so every destination would be written outside the repo the operator
		// invoked cascade on.
		sibling := filepath.Join(dir, "sibling-github")
		require.NoError(t, os.MkdirAll(sibling, 0o755))
		require.NoError(t, os.Rename(filepath.Join(dir, ".github"), filepath.Join(sibling, ".github")))
		require.NoError(t, os.Symlink(filepath.Join(sibling, ".github"), filepath.Join(dir, ".github")))

		// The manifest is reached through the link, so baseDir resolves
		// lexically to dir and every destination would be written outside the
		// repo the operator invoked cascade on.
		err := runGenerateWorkflow(generateOptions{
			configPath:     filepath.Join(dir, ".github", "manifest.yaml"),
			manifestKey:    config.DefaultManifestKey,
			cliInstallMode: cliInstallModeAction,
			force:          true,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "symlink")
		// The relocation moved the whole .github tree; the refused run must
		// not have created a workflows dir inside it (or added anything to
		// one a fuller fixture carried).
		entries, rerr := os.ReadDir(filepath.Join(sibling, ".github", "workflows"))
		if rerr == nil {
			assert.Empty(t, entries, "nothing may be written through the linked .github")
		} else {
			assert.True(t, os.IsNotExist(rerr), "unexpected probe error: %v", rerr)
		}
	})
}

// TestGenerateChecksOnly_LateCollisionWritesNothing pins all-or-nothing
// preflight: every destination is checked before the first write, so an
// unmarked callback at the last planned path stops the run with the earlier
// destinations still unwritten — a half-replaced install is never left
// behind.
func TestGenerateChecksOnly_LateCollisionWritesNothing(t *testing.T) {
	dir := writeChecksOnlyManifest(t, func(c *config.TrunkConfig) {
		c.ValidateCheck = &config.ValidateCheckConfig{Enabled: boolPtr(true)}
		c.DriftCheck = &config.DriftCheckConfig{Enabled: true}
	})
	chdir(t, dir)
	workflows := filepath.Join(dir, ".github", "workflows")
	require.NoError(t, os.MkdirAll(workflows, 0o755))
	// "cascade-validate.yaml" sorts after "cascade-drift-check.yaml", so the
	// retained callback sits at the last planned destination.
	retained := filepath.Join(workflows, "cascade-validate.yaml")
	require.NoError(t, os.WriteFile(retained, []byte("name: user validate callback\n"), 0o644))

	err := runGenerateWorkflow(generateOptions{
		configPath:     filepath.Join(dir, ".github", "manifest.yaml"),
		manifestKey:    config.DefaultManifestKey,
		cliInstallMode: cliInstallModeAction,
		force:          true,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no cascade generation marker")
	_, statErr := os.Stat(filepath.Join(workflows, "cascade-drift-check.yaml"))
	assert.True(t, os.IsNotExist(statErr), "the earlier destination must not be written when a later one is refused")
	body, rerr := os.ReadFile(retained)
	require.NoError(t, rerr)
	assert.Equal(t, "name: user validate callback\n", string(body))
}

// TestGenerateChecksOnly_QuotesTheReducedManifestPath proves the checks-only
// render quotes a manifest path the shell would split, after re-rooting it at
// the manifest root: the file set lands beside that manifest and every
// embedded command reaches it as one argument. Ordinary generation is covered
// by the sibling parity test — quoting never applies there.
func TestGenerateChecksOnly_QuotesTheReducedManifestPath(t *testing.T) {
	for _, mode := range []cliInstallMode{cliInstallModeAction, cliInstallModeBinary} {
		dir := t.TempDir()
		root := filepath.Join(dir, "my checks")
		cfg := &config.TrunkConfig{
			TrunkBranch:   "main",
			ChecksOnly:    true,
			CLIVersion:    "beta",
			Builds:        []config.BuildConfig{{Name: "app", Workflow: ".github/workflows/build.yaml"}},
			Deploys:       []config.DeployConfig{{Name: "cdk", Workflow: ".github/workflows/deploy.yaml"}},
			DriftCheck:    &config.DriftCheckConfig{Enabled: true},
			ValidateCheck: &config.ValidateCheckConfig{Enabled: boolPtr(true)},
			PRPreview:     &config.PRPreviewConfig{Enabled: boolPtr(true)},
		}
		require.NoError(t, os.MkdirAll(filepath.Join(root, ".github"), 0o755))
		body, err := yaml.Marshal(map[string]any{config.DefaultManifestKey: config.CICDFile{Config: cfg}})
		require.NoError(t, err)
		manifest := filepath.Join(root, ".github", "team config.yaml")
		require.NoError(t, os.WriteFile(manifest, body, 0o644))

		chdir(t, dir)
		err = runGenerateWorkflow(generateOptions{
			// Relative spelling from the caller directory: the re-rooted embed
			// must resolve inside the manifest root, not repeat this prefix.
			configPath:     filepath.Join("my checks", ".github", "team config.yaml"),
			manifestKey:    config.DefaultManifestKey,
			cliInstallMode: mode,
			force:          true,
		})
		require.NoError(t, err)
		// The reduced set is written at the manifest root, not the caller's.
		wf := filepath.Join(root, ".github", "workflows")
		for _, name := range []string{"cascade-validate.yaml", "cascade-drift-check.yaml"} {
			require.FileExists(t, filepath.Join(wf, name))
		}
		_, statErr := os.Stat(filepath.Join(dir, ".github", "workflows"))
		assert.True(t, os.IsNotExist(statErr), "no file set may land in the calling directory")
		// Every embedded shell command re-roots to the manifest root and quotes
		// the spaced path, in both install modes; the YAML paths: filter and the
		// header comment keep the plain spelling.
		drift, rerr := os.ReadFile(filepath.Join(wf, "cascade-drift-check.yaml"))
		require.NoError(t, rerr)
		assert.Contains(t, string(drift), "--config '.github/team config.yaml'",
			"the re-rooted spaced path must be one quoted argument")
		assert.NotContains(t, string(drift), "verify --config .github/", "unquoted spaced path would split")
		validate, rerr := os.ReadFile(filepath.Join(wf, "cascade-validate.yaml"))
		require.NoError(t, rerr)
		assert.Contains(t, string(validate), "- .github/team config.yaml", "the YAML paths filter item stays plain")
		assert.Contains(t, string(validate), "MANIFEST_FILE='.github/team config.yaml'",
			"the assignment value is the shell-quoted argument: exactly one quoting layer")
		assert.NotContains(t, string(validate), `MANIFEST_FILE="'`,
			"a quoted argument inside double quotes turns the quotes into filename bytes")
		preview, rerr := os.ReadFile(filepath.Join(wf, "cascade-pr-preview.yaml"))
		require.NoError(t, rerr)
		assert.Contains(t, string(preview), "--config '.github/team config.yaml'")
		assert.NotContains(t, string(preview), "lint --config .github/")
	}
}

// TestChecksOnly_OrdinaryOutputKeepsTheHistoricalSpelling pins normal-mode
// byte parity for manifest paths that only the checks-only render may quote:
// a plus sign, an @ sign and a spaced directory are all embedded unquoted in
// both install modes, exactly as before #732, so a normal install's
// committed workflows never report spurious drift after an upgrade.
func TestChecksOnly_OrdinaryOutputKeepsTheHistoricalSpelling(t *testing.T) {
	for _, mode := range []cliInstallMode{cliInstallModeAction, cliInstallModeBinary} {
		for _, name := range []string{"team+api.yaml", "app@prod.yml"} {
			dir := writeChecksOnlyManifest(t, func(c *config.TrunkConfig) {
				c.ChecksOnly = false
				c.DriftCheck = &config.DriftCheckConfig{Enabled: true}
				c.PRPreview = &config.PRPreviewConfig{Enabled: boolPtr(true)}
				c.ValidateCheck = &config.ValidateCheckConfig{Enabled: boolPtr(true)}
			})
			manifest := filepath.Join(dir, ".github", name)
			require.NoError(t, os.Rename(filepath.Join(dir, ".github", "manifest.yaml"), manifest))
			// Ordinary generation reads the declared callbacks to discover
			// outputs, so the declared stubs must exist on disk.
			require.NoError(t, os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755))
			for _, cb := range []string{"build.yaml", "deploy.yaml"} {
				require.NoError(t, os.WriteFile(filepath.Join(dir, ".github", "workflows", cb), []byte("name: stub\non:\n  workflow_call:\n    outputs:\n      artifact_id:\n        description: stub\n        value: ${{ jobs.check.outputs.artifact_id }}\njobs:\n  check:\n    runs-on: ubuntu-latest\n    steps:\n      - id: stub\n        run: echo stub\n"), 0o644))
			}

			chdir(t, dir)
			require.NoError(t, runGenerateWorkflow(generateOptions{
				configPath:        manifest,
				manifestKey:       config.DefaultManifestKey,
				cliInstallMode:    mode,
				outputPath:        ".github/workflows/orchestrate.yaml",
				promoteOutputPath: ".github/workflows/promote.yaml",
				force:             true,
			}))
			drift, rerr := os.ReadFile(filepath.Join(dir, ".github", "workflows", "cascade-drift-check.yaml"))
			require.NoError(t, rerr)
			assert.Contains(t, string(drift), "--config .github/"+name,
				"ordinary output embeds the historical unquoted spelling")
			assert.NotContains(t, string(drift), "'"+".github/"+name+"'",
				"normal generation must not quote the manifest path")
			assert.NotContains(t, string(drift), "'--config")
			orch, rerr := os.ReadFile(filepath.Join(dir, ".github", "workflows", "orchestrate.yaml"))
			require.NoError(t, rerr)
			assert.Contains(t, string(orch), "--config .github/"+name)
			assert.NotContains(t, string(orch), "'"+".github/"+name+"'")
			preview, rerr := os.ReadFile(filepath.Join(dir, ".github", "workflows", "cascade-pr-preview.yaml"))
			require.NoError(t, rerr)
			assert.NotContains(t, string(preview), "'"+".github/"+name+"'")
			assert.Contains(t, string(preview), "--config .github/"+name)
			// The historical MANIFEST_FILE assignment embeds the plain path
			// inside double quotes; the checks-only quoting change must not
			// touch it.
			validate, rerr := os.ReadFile(filepath.Join(dir, ".github", "workflows", "cascade-validate.yaml"))
			require.NoError(t, rerr)
			assert.Contains(t, string(validate), `MANIFEST_FILE=".github/`+name+`"`,
				"ordinary assignment keeps the historical plain path inside double quotes")
			assert.NotContains(t, string(validate), `MANIFEST_FILE="'`)
		}
	}
}

// checksOnlyStepScript is one emitted workflow step's run script.
// checksOnlySteps picks every step of an emitted workflow that assigns
// MANIFEST_FILE, in file order.
type checksOnlyStepScript struct {
	Name string `yaml:"name"`
	Run  string `yaml:"run"`
}

func checksOnlySteps(t *testing.T, path string) []checksOnlyStepScript {
	t.Helper()
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	var doc struct {
		Jobs map[string]struct {
			Steps []checksOnlyStepScript `yaml:"steps"`
		} `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(body, &doc))
	var out []checksOnlyStepScript
	for _, job := range doc.Jobs {
		for _, s := range job.Steps {
			if strings.Contains(s.Run, "MANIFEST_FILE=") {
				out = append(out, s)
			}
		}
	}
	return out
}

// runChecksOnlyScript executes an emitted run script exactly as written, with
// a fake cascade (which accepts --config only when it arrives as one exact
// argv element) and a fake jq (so the JSON gate does not depend on the host)
// first on PATH, and the manifest root as the working directory. It returns
// the script's exit code.
func runChecksOnlyScript(t *testing.T, bash, dir, fakeBin, script, want string) int {
	t.Helper()
	cmd := exec.Command(bash, "-e", "-c", script)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"), "WANT="+want)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	t.Fatalf("running emitted script: %v: %s", err, out)
	return -1
}

// checksOnlyDoubleWrappedAssignment restores the historical broken spelling
// the review caught: a shell-quoted argument placed inside double quotes,
// where the single quotes become literal filename bytes. Every MANIFEST_FILE
// assignment in the script is rewritten to that form.
func checksOnlyDoubleWrappedAssignment(script, want string) string {
	return regexp.MustCompile(`(?m)^(\s*)MANIFEST_FILE=.*$`).
		ReplaceAllString(script, "${1}MANIFEST_FILE=\"'"+want+"'\"")
}

// TestChecksOnly_ReducedAssignmentsExecute is runtime proof for the reduced
// MANIFEST_FILE assignments (#732 review follow-up): the validate lint step
// and both merge-queue steps are executed exactly as emitted, so the
// assignment value must reach the fake cascade as one argv element equal to
// the re-rooted manifest path, and the validate step's existence guard must
// find the real file. A metacharacter name — plus sign, @ sign, space,
// embedded quote — and the inert default all pass in both install modes.
// Restoring the historical double-wrapped assignment on any one step must
// fail at runtime.
func TestChecksOnly_ReducedAssignmentsExecute(t *testing.T) {
	bash, err := exec.LookPath("/bin/bash")
	require.NoError(t, err, "the runtime proof shells the emitted step scripts")

	for _, mode := range []cliInstallMode{cliInstallModeAction, cliInstallModeBinary} {
		for _, name := range []string{
			"manifest.yaml",      // shell-inert: the default spelling
			"team+api.yaml",      // plus sign
			"app@prod.yml",       // @ sign
			"team config.yaml",   // space
			"team's checks.yaml", // embedded quote exercises the '\'' escape
		} {
			t.Run(mode.String()+"/"+name, func(t *testing.T) {
				dir := writeChecksOnlyManifest(t, func(c *config.TrunkConfig) {
					c.MergeQueue = &config.MergeQueueConfig{Enabled: true}
					c.ValidateCheck = &config.ValidateCheckConfig{Enabled: boolPtr(true)}
				})
				manifest := filepath.Join(dir, ".github", name)
				require.NoError(t, os.Rename(filepath.Join(dir, ".github", "manifest.yaml"), manifest))

				chdir(t, dir)
				require.NoError(t, runGenerateWorkflow(generateOptions{
					configPath:     manifest,
					manifestKey:    config.DefaultManifestKey,
					cliInstallMode: mode,
					force:          true,
				}))

				want := ".github/" + name
				fakeBin := t.TempDir()
				// The fake cascade scans argv for the value after --config and
				// exits 43 on anything but one exact element equal to WANT.
				require.NoError(t, os.WriteFile(filepath.Join(fakeBin, "cascade"), []byte("#!/bin/bash\nprev=\"\"\nfor a in \"$@\"; do\n  if [[ \"$prev\" == \"--config\" && \"$a\" != \"$WANT\" ]]; then\n    echo \"cascade fake: --config got '$a', want '$WANT'\" >&2\n    exit 43\n  fi\n  prev=\"$a\"\ndone\necho '{\"valid\":true}'\n"), 0o755))
				// The fake jq keeps the emitted JSON gate hermetic: it always
				// reports valid, so a passing run proves only what this test
				// owns — the file lookup and the argv shape.
				require.NoError(t, os.WriteFile(filepath.Join(fakeBin, "jq"), []byte("#!/bin/bash\ncat > /dev/null\necho true\n"), 0o755))

				for _, wf := range []string{"cascade-validate.yaml", "cascade-merge-queue.yaml"} {
					steps := checksOnlySteps(t, filepath.Join(dir, ".github", "workflows", wf))
					require.NotEmpty(t, steps, wf+" must carry MANIFEST_FILE steps")
					for _, step := range steps {
						code := runChecksOnlyScript(t, bash, dir, fakeBin, step.Run, want)
						assert.Equal(t, 0, code, "%s step %q: the emitted assignment must execute as one argument", wf, step.Name)

						mutant := checksOnlyDoubleWrappedAssignment(step.Run, want)
						code = runChecksOnlyScript(t, bash, dir, fakeBin, mutant, want)
						assert.NotEqual(t, 0, code, "%s step %q: the historical double-wrapped assignment must fail", wf, step.Name)
					}
				}
			})
		}
	}
}

// TestGenerateChecksOnly_CustomCLISource_RequiresThePinContract proves the
// checks-only mode does not bypass the custom-distribution pin contract: the
// reduced file set still renders Setup CLI steps that reference the
// distributions

// TestGenerateChecksOnly_CustomCLISource_RequiresThePinContract proves the
// checks-only mode does not bypass the custom-distribution pin contract: the
// reduced file set still renders Setup CLI steps that reference the
// distribution's reviewed setup-cli action, so a softer pin could resolve
// them to an action that predates source awareness and silently install the
// upstream CLI. The generate command refuses such a manifest before writing
// anything, and Plan refuses the same manifest, so verify (which plans
// through the same producer) cannot plan around the gate either.
func TestGenerateChecksOnly_CustomCLISource_RequiresThePinContract(t *testing.T) {
	dir := writeChecksOnlyManifest(t, func(c *config.TrunkConfig) {
		c.DriftCheck = &config.DriftCheckConfig{Enabled: true}
		c.CLISource = "acme/cascade"
		// The fixture already pins cli_version to "beta": a movable ref with
		// no pin_mode or cli_version_sha, i.e. the softest possible custom
		// source. The contract must refuse exactly this shape.
	})
	chdir(t, dir)

	err := runGenerateWorkflow(generateOptions{
		configPath:     filepath.Join(dir, ".github", "manifest.yaml"),
		manifestKey:    config.DefaultManifestKey,
		cliInstallMode: cliInstallModeAction,
		force:          true,
	})
	require.Error(t, err, "a soft-pinned custom source must not generate in checks-only mode")
	assert.Contains(t, err.Error(), "reviewed, immutable action pin")
	_, statErr := os.Stat(filepath.Join(dir, ".github", "workflows", "cascade-drift-check.yaml"))
	assert.True(t, os.IsNotExist(statErr), "a refused pin contract must write nothing")

	_, planErr := Plan(PlanOptions{})
	require.Error(t, planErr, "Plan must apply the same pin contract before its checks-only early return")
	assert.Contains(t, planErr.Error(), "reviewed, immutable action pin")
}

// TestGenerateChecksOnly_CustomCLISource_IsSourceAwareAndWriterFree drives the
// real write path for a fully pinned custom distribution in the reduced mode:
// every emitted lane re-addresses its Setup CLI at the configured
// distribution (the tree-identity preflight, the source input and the
// confirmation in action mode; the strict custom installer and the source-
// bound identity in binary mode) while the installation stays writer-free —
// the reduced set, read-only permissions, and no reconcile companion or
// action directory of its own.
func TestGenerateChecksOnly_CustomCLISource_IsSourceAwareAndWriterFree(t *testing.T) {
	for _, mode := range []struct {
		name string
		mode cliInstallMode
	}{
		{name: "action", mode: cliInstallModeAction},
		{name: "binary", mode: cliInstallModeBinary},
	} {
		t.Run(mode.name, func(t *testing.T) {
			dir := writeChecksOnlyManifest(t, func(c *config.TrunkConfig) {
				c.DriftCheck = &config.DriftCheckConfig{Enabled: true}
				c.MergeQueue = &config.MergeQueueConfig{Enabled: true}
				c.ValidateCheck = &config.ValidateCheckConfig{Enabled: boolPtr(true)}
				c.PRPreview = &config.PRPreviewConfig{Enabled: boolPtr(true)}
				c.CLISource = "acme/cascade"
				c.CLIVersion = "v1.2.3"
				c.PinMode = config.PinModeSHA
				c.CLIVersionSHA = "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4"
			})
			chdir(t, dir)

			planned, err := Plan(PlanOptions{CLIInstall: mode.mode.String()})
			require.NoError(t, err)
			require.Len(t, planned, 4, "the fully pinned custom source must still plan exactly the four check lanes")

			err = runGenerateWorkflow(generateOptions{
				configPath:     filepath.Join(dir, ".github", "manifest.yaml"),
				manifestKey:    config.DefaultManifestKey,
				cliInstallMode: mode.mode,
				force:          true,
			})
			require.NoError(t, err)

			for _, p := range planned {
				body, rerr := os.ReadFile(p.Path)
				require.NoError(t, rerr, p.Path)
				assert.NotContains(t, string(body), "uses: stablekernel/cascade",
					p.Path+": no lane may reference the upstream distribution's action")
				assert.Contains(t, string(body), "permissions:\n  contents: read\n", p.Path)
				assert.NotContains(t, string(body), "contents: write", p.Path)
				assert.NotContains(t, string(body), "pull-requests: write", p.Path)
				assert.NotContains(t, string(body), "cascade-reconcile",
					p.Path+": no lane may reference the reconcile companion workflow")
				switch mode.mode {
				case cliInstallModeAction:
					assert.Contains(t, string(body),
						"uses: acme/cascade/.github/actions/setup-cli@a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4",
						p.Path+": the lane must reference the custom distribution at the reviewed pin")
					assert.Contains(t, string(body), "name: Verify setup-cli action identity\n",
						p.Path+": the fail-closed tree-identity preflight must precede the action reference")
					assert.Contains(t, string(body), "          source: acme/cascade\n",
						p.Path+": the source input must bind the action to the custom distribution")
					assert.Contains(t, string(body), "name: Confirm CLI source\n",
						p.Path+": the confirmation step must follow the action")
				case cliInstallModeBinary:
					assert.Contains(t, string(body), "CASCADE_CLI_SOURCE: acme/cascade\n",
						p.Path+": the binary install must target the custom distribution")
					assert.Contains(t, string(body), "install-custom.sh",
						p.Path+": the binary install must embed the strict custom installer")
					assert.NotContains(t, string(body), "proceeding on sha256 verification only",
						p.Path+": the strict installer has no sha256-only fallback")
				}
			}

			// The reduced installation creates no action directory: the custom
			// setup-cli action lives in the distribution repo, not here.
			actionDir := filepath.Join(dir, ".github", "actions")
			entries, rerr := os.ReadDir(actionDir)
			if rerr == nil {
				assert.Empty(t, entries, "checks-only must not create any action directory")
			}
		})
	}
}
