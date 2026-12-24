package pinreconcile

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/stablekernel/cascade/internal/config"
	"github.com/stablekernel/cascade/internal/generate"
)

// Options configures a user-repo Run. ManifestPath defaults to
// "<Root>/.github/manifest.yaml" when empty. ManifestKey defaults to
// config.DefaultManifestKey. ChangedFiles lists the paths (relative to Root, or
// absolute) of the source workflow files that triggered this reconcile; each is
// scanned line by line for governed "uses:" refs. These are the only files ever
// read as a ref SOURCE: every file the manifest itself produces is exclusively
// a regenerate TARGET and is never read back, so generation stays a pure
// offline function of the manifest.
type Options struct {
	Root         string
	ManifestPath string
	ManifestKey  string
	ChangedFiles []string

	// CLIInstall is the explicit CLI install mode ("action" or "binary") the
	// regenerate must produce. It is carried by the generated reconcile
	// companion (which knows the mode its own generator used) via the
	// --cli-install flag; empty selects the default action mode. The mode is
	// never inferred from generated output: generated files are targets,
	// never sources, so scanning a tree's workflows for the mode would make
	// an unrelated generated file (a legacy orchestrate variant) flip the
	// install path behind an unrelated pin bump.
	CLIInstall string
}

// Run adopts a governed pin bump observed in opts.ChangedFiles into the user
// manifest's action_pins (verbatim, via SetActionPinSurgical) and regenerates
// every workflow the manifest produces so it agrees again. It reports whether
// anything actually changed; a converged tree is a safe no-op, which is the
// loop-termination guarantee a reconcile companion relies on.
func Run(opts Options) (bool, error) {
	if err := validateCLIInstallMode(opts.CLIInstall); err != nil {
		return false, err
	}

	// Reverse-transition guard (#749): a plain reconcile in a tree that still
	// carries the managed own companion (pin-reconcile.yaml from a previous
	// --own-repo generation) would adopt pins and then regenerate every
	// workflow WITHOUT the own-repo contract — restoring the active adopting
	// downstream companion beside the still-active own writer and rewriting
	// cascade's self-hosted release plumbing. Refuse before anything is read
	// for adoption or written, with the explicit retirement step named. The
	// read-only --check mode never reaches Run, and --own-repo resolves to
	// RunOwnRepo, so both stay unaffected.
	root := opts.Root
	if root == "" {
		root = "."
	}
	if err := generate.RefuseLingeringOwnRepoCompanion(root); err != nil {
		return false, err
	}

	// The regenerate resolves every planned file against the manifest's own
	// base directory (generate.ResolveBaseDir), not the scan root. When the
	// manifest sits outside the scan root — reconcile run from inside .github
	// with -c manifest.yaml, or --config service/.github/manifest.yaml from
	// the parent — the two diverge, and a root-only guard adopted the pins and
	// only then refused at the regenerate: the manifest left mutated, and a
	// post-retirement retry saw converged pins and exited 0 without
	// regenerating the stale workflows. Resolve the manifest first and guard
	// its effective destination too, so the refusal lands before any write in
	// both divergent layouts.
	manifestPath := resolveManifestPath(opts.Root, opts.ManifestPath)
	manifestBase := generate.ResolveBaseDir(manifestPath)
	if !sameDirectory(root, manifestBase) {
		if err := generate.RefuseLingeringOwnRepoCompanion(manifestBase); err != nil {
			return false, fmt.Errorf("the manifest destination %s also carries the managed own companion: %w", manifestBase, err)
		}
	}
	manifestKey := opts.ManifestKey
	if manifestKey == "" {
		manifestKey = config.DefaultManifestKey
	}

	sourceRefs, err := scanChangedFiles(opts.Root, opts.ChangedFiles)
	if err != nil {
		return false, err
	}

	governed, err := governedActions()
	if err != nil {
		return false, err
	}

	adopts, err := PlanAdoptions(Input{Governed: governed, SourceRefs: sourceRefs})
	if err != nil {
		return false, err
	}
	if !adopts.Relevant() {
		return false, nil
	}

	cfg, err := config.ParseWithKey(manifestPath, manifestKey)
	if err != nil {
		return false, fmt.Errorf("parsing manifest: %w", err)
	}

	// A checks-only manifest installs no writer set, so there is nothing for
	// the regenerate step to update: adopting a pin here would rewrite the
	// manifest and then regenerate through the raw write path, bypassing the
	// checks-only ownership preflight and clobbering a retained callback that
	// generate-workflow itself refuses to touch. Refuse before the manifest is
	// mutated; the operator updates action_pins and regenerates manually, or
	// leaves checks_only. The read-only --check detector is unaffected (it is
	// handled before Run and writes only its data-only artifact).
	if cfg.ChecksOnly {
		return false, fmt.Errorf("reconcile cannot adopt pin changes into a checks_only manifest: the mode installs no writer set to regenerate; update action_pins and run generate-workflow manually, or leave checks_only")
	}

	changed := false
	for action, ref := range adopts.Pins {
		if cfg.ActionPins[action] != ref {
			changed = true
			break
		}
	}
	if !changed {
		return false, nil
	}

	doc, err := os.ReadFile(manifestPath) //nolint:gosec // caller-provided repo manifest path.
	if err != nil {
		return false, fmt.Errorf("reading manifest: %w", err)
	}
	for action, ref := range adopts.Pins {
		doc, err = SetActionPinSurgical(doc, action, ref)
		if err != nil {
			return false, fmt.Errorf("adopting %s: %w", action, err)
		}
	}

	if err := os.WriteFile(manifestPath, doc, 0o644); err != nil { //nolint:gosec // manifest is not a secret.
		return false, fmt.Errorf("writing manifest: %w", err)
	}

	if err := regenerate(manifestPath, manifestKey, "", false, opts.CLIInstall); err != nil {
		return false, err
	}

	return true, nil
}

// resolveManifestPath returns the manifest path Run and RunOwnRepo read and
// write, and the value threaded through to generate.Plan as its ConfigPath. A
// caller-supplied manifestPath (an explicit --config) is used verbatim. When
// it is unset, the default resolves to an absolute path anchored at the
// process working directory (matching root when root is relative), rather
// than a root-relative join, so the file reads and writes above stay correct
// regardless of the process working directory. The spelling never reaches the
// generated files: every generator rebases the manifest path to repo-relative
// (generate.relativeManifestPath) before embedding it, so emitted output is
// byte-identical for relative, absolute, and auto-detected paths.
func resolveManifestPath(root, manifestPath string) string {
	if manifestPath != "" {
		return manifestPath
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		absRoot = root
	}
	return filepath.Join(absRoot, ".github", "manifest.yaml")
}

// scanChangedFiles reads every changed file (resolved against root when not
// already absolute) and extracts every governed "uses:" line it carries into a
// source-ref set keyed by action path, one entry per ref observed.
func scanChangedFiles(root string, changedFiles []string) (map[string][]string, error) {
	refs := make(map[string][]string)
	for _, rel := range changedFiles {
		path := rel
		if !filepath.IsAbs(path) {
			path = filepath.Join(root, rel)
		}
		content, err := os.ReadFile(path) //nolint:gosec // caller-provided repo-relative path.
		if err != nil {
			return nil, fmt.Errorf("reading changed file %s: %w", rel, err)
		}
		for _, line := range strings.Split(string(content), "\n") {
			action, ref, ok := generate.ParseUsesLine(line)
			if !ok {
				continue
			}
			refs[action] = append(refs[action], ref)
		}
	}
	return refs, nil
}

// governedActions returns the full set of actions cascade's built-in pin table
// governs (both emit:true and emit:false), the set PlanAdoptions may adopt a
// bump for.
func governedActions() (map[string]bool, error) {
	manifest, err := generate.LoadEmbeddedPinManifest()
	if err != nil {
		return nil, fmt.Errorf("loading embedded pin manifest: %w", err)
	}
	governed := make(map[string]bool, len(manifest))
	for action := range manifest {
		governed[action] = true
	}
	return governed, nil
}

// regenerate writes every file the manifest at manifestPath would produce,
// mirroring the generate command's write step. When pinOverridesPath is
// non-empty, the on-disk pin table there overlays cfg.ActionPins first (the
// own-repo mode seam, see RunOwnRepo), so the regenerate reflects a pin change
// a stale compiled-in binary would otherwise miss.
//
// ownRepo threads generate.Plan's own-repo variant: RunOwnRepo regenerates
// cascade's own tree, whose reconcile lane emits the downstream detector and
// its downstream companion (the companion stays a workflow_run listener on
// the generated "Cascade Reconcile Check" detector) alongside the dedicated
// self-hosted own companion pin-reconcile.yaml — the only writer carrying the
// self-hosted self-install, which a mode-less or wrong-pairing render would
// silently re-address to the upstream distribution.
//
// cliInstall is the explicit CLI install mode threaded from the caller (the
// generated companion's --cli-install flag; see Options.CLIInstall). It is
// never inferred from generated output: generated files are targets, never
// sources, and a mode scan over the tree would let an unrelated generated
// file (a legacy orchestrate variant) flip the install path behind an
// unrelated pin bump. generate.Plan re-validates the value before planning,
// but callers validate before any write so an invalid mode can never adopt
// pins and only then fail the regenerate.
func regenerate(manifestPath, manifestKey, pinOverridesPath string, ownRepo bool, cliInstall string) error {
	planned, err := generate.Plan(generate.PlanOptions{
		ConfigPath:       manifestPath,
		ManifestKey:      manifestKey,
		PinOverridesPath: pinOverridesPath,
		OwnRepo:          ownRepo,
		CLIInstall:       cliInstall,
	})
	if err != nil {
		return fmt.Errorf("planning regenerate: %w", err)
	}

	baseDir := generate.ResolveBaseDir(manifestPath)
	for _, p := range planned {
		path := p.Path
		if !filepath.IsAbs(path) {
			path = filepath.Join(baseDir, path)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return fmt.Errorf("creating directory for %s: %w", path, err)
		}
		if err := os.WriteFile(path, []byte(p.Content), 0o644); err != nil { //nolint:gosec // generated workflow, not a secret.
			return fmt.Errorf("writing %s: %w", path, err)
		}
	}
	return nil
}

// sameDirectory reports whether two directory spellings resolve to the same
// cleaned absolute path. The comparison is textual (no symlink resolution):
// the guard reads the companion file under either spelling, so a layout a
// textual comparison misses only costs one redundant read, never a skipped
// check.
func sameDirectory(a, b string) bool {
	if !filepath.IsAbs(a) {
		if abs, err := filepath.Abs(a); err == nil {
			a = abs
		}
	}
	if !filepath.IsAbs(b) {
		if abs, err := filepath.Abs(b); err == nil {
			b = abs
		}
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// validateCLIInstallMode rejects an unrecognized CLI install mode before any
// write happens. The empty string selects the default action mode, matching
// generate's own --cli-install flag; the accepted set must stay in lockstep
// with generate.parseCLIInstallMode, which re-validates during planning.
func validateCLIInstallMode(mode string) error {
	switch mode {
	case "", "action", "binary":
		return nil
	default:
		return fmt.Errorf("invalid cli install mode %q: expected \"action\" or \"binary\"", mode)
	}
}
