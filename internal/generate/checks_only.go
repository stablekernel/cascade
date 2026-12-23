package generate

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/stablekernel/cascade/internal/config"
)

// checksOnlyFiles renders the reduced, read-only checks-only file set (#732):
// only the check lanes the manifest enables, each rendered exactly as the full
// generation would render it. No orchestrate, promote/release, external-update,
// hotfix, rollback, reconcile, state-write, or manage-release action is
// planned, so a checks-only repo installs no writer of any kind. Callers must
// have already validated cfg through config.Validate, which enforces the
// checks-only contract (at least one lane, write-capable companions off); the
// renderer itself never re-derives that decision.
//
// The same []PlannedFile backs plan, generate-workflow and verify, so the
// three surfaces can never disagree about what a checks-only manifest installs
// and a clean checks-only tree verifies with no drift.
func checksOnlyFiles(cfg *config.TrunkConfig, baseDir string, installMode cliInstallMode) ([]PlannedFile, error) {
	var planned []PlannedFile

	// validate_check -> .github/workflows/cascade-validate.yaml.
	if gen := NewValidateCheckGenerator(cfg, baseDir); gen.Enabled() {
		gen.setInstallMode(installMode)
		gen.setReducedPathScope(true)
		content, err := gen.Generate()
		if err != nil {
			return nil, fmt.Errorf("generating validate-check workflow: %w", err)
		}
		planned = append(planned, PlannedFile{Path: ".github/workflows/cascade-validate.yaml", Content: content})
	}

	// merge_queue -> .github/workflows/cascade-merge-queue.yaml.
	if gen := NewMergeQueueGenerator(cfg, baseDir); gen.Enabled() {
		gen.setInstallMode(installMode)
		gen.setReducedPathScope(true)
		content, err := gen.Generate()
		if err != nil {
			return nil, fmt.Errorf("generating merge-queue workflow: %w", err)
		}
		planned = append(planned, PlannedFile{Path: ".github/workflows/cascade-merge-queue.yaml", Content: content})
	}

	// pr_preview -> .github/workflows/cascade-pr-preview.yaml. The inline
	// comment option is rejected by validation, so the rendered workflow is
	// read-only (contents: read, no pull-requests: write).
	if cfg.PRPreview.IsEnabled() {
		gen := NewPRPreviewGenerator(cfg, baseDir)
		gen.setInstallMode(installMode)
		gen.setReducedPathScope(true)
		content, err := gen.Generate()
		if err != nil {
			return nil, fmt.Errorf("generating pr-preview workflow: %w", err)
		}
		planned = append(planned, PlannedFile{Path: ".github/workflows/cascade-pr-preview.yaml", Content: content})
	}

	// drift_check -> .github/workflows/cascade-drift-check.yaml. The generated
	// workflow runs the same verify command this file set feeds, so drift
	// detection, plan and generation stay one agreement. The comment companion
	// is rejected by validation and never rendered here.
	if gen := NewDriftCheckGenerator(cfg, baseDir); gen.Enabled() {
		gen.setInstallMode(installMode)
		gen.setReducedPathScope(true)
		content, err := gen.Generate()
		if err != nil {
			return nil, fmt.Errorf("generating drift-check workflow: %w", err)
		}
		planned = append(planned, PlannedFile{Path: ".github/workflows/cascade-drift-check.yaml", Content: content})
	}

	sort.Slice(planned, func(i, j int) bool {
		return planned[i].Path < planned[j].Path
	})
	return planned, nil
}

// generateChecksOnly writes the checks-only file set (#732) from inside the
// generate-workflow command. It re-renders the same []PlannedFile that Plan
// and verify consume, then honors dry-run printing and the force-on-write
// safeguards exactly like the full generation path. Flag rejections happen
// before the first write: a checks-only invocation can never stage a
// writer-side artifact through an option the mode does not carry.
func generateChecksOnly(cfg *config.TrunkConfig, opts generateOptions, baseDir string) error {
	if err := rejectIncompatibleOptions(rejectedOptions{
		OwnRepo:       opts.ownRepo,
		ActionFolder:  opts.actionFolder,
		OutputPath:    opts.outputPath,
		PromoteOutput: opts.promoteOutputPath,
		BaseDir:       baseDir,
	}); err != nil {
		return err
	}
	if opts.orchestrateOnly || opts.promoteOnly {
		return fmt.Errorf("checks_only cannot be combined with --orchestrate-only or --promote-only: there is no orchestrate or promote workflow to select")
	}
	if opts.commit || opts.push {
		return fmt.Errorf("checks_only cannot be combined with --commit or --push: the reduced installation is reviewed and committed manually")
	}
	// Validation-only exits after the compatibility checks above, before any
	// file is rendered or written. Falling through here would let
	// --validate-only stage the reduced set, and --validate-only --force
	// overwrite existing files, exactly the write the flag promises not to do.
	if opts.validateOnly {
		fmt.Println("Config is valid")
		return nil
	}

	planned, err := checksOnlyFiles(cfg, baseDir, opts.cliInstallMode)
	if err != nil {
		return err
	}

	// Resolve every destination up front: checks-only files are rooted at the
	// manifest root, not the working directory: the same verify this set feeds
	// resolves the manifest and scans under baseDir, so a generation invoked
	// with a manifest outside the working directory must land its files beside
	// that manifest or the install verifies as missing.
	dests := make([]string, len(planned))
	for i, p := range planned {
		dests[i] = p.Path
		if !filepath.IsAbs(dests[i]) {
			dests[i] = filepath.Join(baseDir, dests[i])
		}
	}

	if !opts.dryRun {
		// Preflight the entire set before the first write, so a late collision
		// leaves the previous install intact instead of a half-replaced one,
		// and a linked managed directory (for example a symlinked
		// .github/workflows) cannot redirect any write outside the install.
		// The force policy is part of the preflight: without --force every
		// existing destination is a conflict (the same rule writeWorkflow
		// applies mid-run, checked here first so nothing is written), and
		// --force replaces a marked file but still refuses an unmarked one.
		if err := RefuseManagedSymlinks(baseDir, dests); err != nil {
			return fmt.Errorf("checks_only refuses to write through a symlink: %w", err)
		}
		var refused []error
		for _, dest := range dests {
			if err := preflightChecksOnlyWrite(dest, opts.force); err != nil {
				refused = append(refused, err)
			}
		}
		if err := errors.Join(refused...); err != nil {
			return err
		}
	}

	for i, p := range planned {
		if opts.dryRun {
			fmt.Printf("=== %s ===\n", filepath.Base(p.Path))
			fmt.Print(p.Content)
			continue
		}
		// Managed replacement goes through write-rename, never an in-place
		// truncate: os.WriteFile would follow a hard link to the destination
		// and destroy bytes behind it (an external edit on a linked inode),
		// and it cannot replace a read-only marked file. A same-directory
		// temp file plus rename swaps the directory entry atomically and
		// leaves any other link to the old inode — and its contents — intact.
		if err := writeManagedChecksOnlyFile(dests[i], p.Content); err != nil {
			return err
		}
		fmt.Printf("Generated workflow: %s\n", dests[i])
	}
	return nil
}

// writeManagedChecksOnlyFile replaces a preflighted checks-only destination
// without truncating any inode the destination shares: the content is written
// to a temp file in the destination's directory and renamed over it, so a
// hard link elsewhere keeps the old inode and its bytes, and a read-only
// marked file is replaced because rename needs only directory write access.

// preflightChecksOnlyWrite refuses to clobber a file the mode does not own,
// before any write and regardless of --force. A destination that is a symlink
// is outside cascade's managed surface (writing through it would modify the
// link target, not the checks-only install); an existing file without the
// cascade generation marker may be a user callback that happens to sit at a
// managed path (reference/manifest.md promises such callbacks are preserved)
// and is refused even under --force; an existing marked file without --force
// is the same conflict writeWorkflow would raise mid-run, refused here first
// so the run writes nothing. In every case the operator renames, removes or
// passes --force as the message says.
func preflightChecksOnlyWrite(path string, force bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("checking %s before checks-only write: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("checks_only refuses to write %s: it is a symlink, which is outside the managed file set; remove the link and rerun", path)
	}
	if info.IsDir() {
		return fmt.Errorf("checks_only refuses to write %s: the path is a directory", path)
	}
	if !force {
		return fmt.Errorf("output file %s exists, use --force to overwrite", path)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading %s before checks-only write: %w", path, err)
	}
	if !bytes.Contains(body, []byte(GeneratedFileMarker)) {
		return fmt.Errorf("checks_only refuses to overwrite %s: the existing file carries no cascade generation marker and may be a retained callback; rename or remove it manually (--force does not bypass this)", path)
	}
	return nil
}

// writeManagedChecksOnlyFile replaces a preflighted checks-only destination
// without truncating any inode the destination shares: the content is written
// to a temp file in the destination's directory and renamed over it, so a
// hard link elsewhere keeps the old inode and its bytes, and a read-only
// marked file is replaced because rename needs only directory write access.
func writeManagedChecksOnlyFile(path, content string) error {
	dir := filepath.Dir(path)
	// Same mkdir -p guarantee as writeWorkflow: a stale-artifact fixture may
	// target .github/actions/<folder>/, which a checks-only install never
	// creates, and a first install may target a workflows directory that
	// does not exist yet.
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating output directory for %s: %w", path, err)
	}
	f, err := os.CreateTemp(dir, ".cascade-checks-only-*")
	if err != nil {
		return fmt.Errorf("creating temp file for %s: %w", path, err)
	}
	tmp := f.Name()
	defer func() {
		if tmp != "" {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.WriteString(content); err != nil {
		_ = f.Close()
		return fmt.Errorf("writing %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("closing %s: %w", tmp, err)
	}
	if err := os.Chmod(tmp, 0o644); err != nil {
		return fmt.Errorf("setting mode on %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("replacing %s: %w", path, err)
	}
	tmp = "" // renamed into place; nothing left to remove
	return nil
}
