package generate

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/stablekernel/cascade/internal/config"
)

// PlannedFile is a single workflow or action file the manifest would generate,
// paired with its rendered content. Path mirrors the exact location the generate
// command writes to: relative paths for the workflow files (resolved against the
// current working directory) and an absolute path under baseDir for the composite
// action.
type PlannedFile struct {
	Path    string
	Content string
}

// PlanOptions configures a Plan run. The fields mirror the generate-workflow
// flags that affect which files are emitted and where, so a Plan reproduces the
// generate command's full-set output without touching the filesystem.
type PlanOptions struct {
	ConfigPath        string
	ManifestKey       string
	ActionFolder      string
	OutputPath        string
	PromoteOutputPath string
	// PinOverridesPath, when non-empty, names an on-disk action_pins.yaml whose
	// pins overlay cfg.ActionPins (via ApplyDiskPinOverrides) before any
	// generator runs. A version-pinned reconcile binary uses this to regenerate
	// against a repo's current pins instead of the binary's stale compiled-in
	// defaultActionPins copy; an explicit user action_pins override still wins.
	PinOverridesPath string
	// OwnRepo plans cascade's own-repo release-plumbing variant of the
	// orchestrate workflow and the manage-release composite action (tag-only
	// finalize step, non-triggering GITHUB_TOKEN tag-create) instead of the
	// plain output every downstream manifest produces. Only cascade's own
	// verify/generate-workflow --own-repo invocation sets this; it is not a
	// manifest field.
	OwnRepo bool
	// CLIInstall selects how every planned generator emits its "Setup CLI"
	// step: "" or "action" (default) for the setup-cli composite action, or
	// "binary" for the self-contained install. Mirrors generate-workflow's
	// --cli-install flag; verify passes its own --cli-install here so a
	// binary-mode-generated repo can be planned back for comparison instead
	// of always assuming the action-mode default.
	CLIInstall string
}

// Plan resolves the manifest and returns the complete set of files the generate
// command would write for it, each paired with its rendered content. The result
// is sorted by Path and is deterministic across calls. Plan never touches the
// filesystem beyond reading the manifest, the reusable-workflow stubs the
// generators inspect, and (on a plain plan over an own-repo tree) the managed
// own companion's provenance marker for the reverse-transition guard; it
// performs no writes, no directory creation, and no git invocation.
//
// A parse failure, a missing manifest, or a config validation failure returns a
// non-nil error. These are operational failures distinct from any drift a caller
// may compute by comparing the returned content to bytes on disk.
func Plan(opts PlanOptions) ([]PlannedFile, error) {
	// Determine config path - auto-detect if not specified.
	configPath := opts.ConfigPath
	if configPath == "" {
		configPath = config.FindConfigFile("")
	}

	cfg, err := config.ParseWithKey(configPath, opts.ManifestKey)
	if err != nil {
		return nil, fmt.Errorf("parsing config: %w", err)
	}

	// Parsed once and applied to every generator below via setInstallMode,
	// mirroring exactly what the generate-workflow command does (command.go)
	// so Plan can never disagree with generate-workflow on a binary-mode repo.
	installMode, err := parseCLIInstallMode(opts.CLIInstall)
	if err != nil {
		return nil, fmt.Errorf("parsing --cli-install: %w", err)
	}

	if opts.PinOverridesPath != "" {
		if err := ApplyDiskPinOverrides(cfg, opts.PinOverridesPath); err != nil {
			return nil, fmt.Errorf("applying pin overrides: %w", err)
		}
	}

	// Parse the full manifest (including state) so generators can resolve
	// cascade-owned ${{ state.<env>.<field> }} input references. State is
	// optional (a manifest without a state: block parses to nil state), but a
	// parse failure is not absence: swallowing it would read a malformed
	// state: block as "no state" and emit dead ${{ state.* }} refs.
	full, ferr := config.ParseManifestFile(configPath, opts.ManifestKey)
	if ferr != nil {
		return nil, fmt.Errorf("parsing manifest state: %w", ferr)
	}
	manifestState := full.State

	// Override action folder if specified on command line.
	if opts.ActionFolder != "" && opts.ActionFolder != "manage-release" {
		cfg.ActionFolder = opts.ActionFolder
	}

	if errs := config.Validate(cfg); len(errs) > 0 {
		return nil, fmt.Errorf("config validation failed: %s", errs[0])
	}

	// Enforce the custom-distribution pin contract before anything is planned:
	// Plan must agree with generate-workflow (command.go) on the pin rules, so
	// verify and the own-repo reconcile path cannot plan around them. This
	// runs before the checks-only early return for the same reason command.go
	// validates before its own checks-only branch: a checks-only manifest with
	// a custom cli_source still renders the check lanes' Setup CLI steps, so
	// the pin contract applies in that mode too.
	if err := validateCLISourcePinning(cfg, installMode); err != nil {
		return nil, err
	}

	// Checks-only mode (#732): plan exactly the reduced read-only set. The
	// writer-side options are rejected up front so a caller cannot silently
	// plan a file the mode will never install.
	if cfg.ChecksOnly {
		baseDir := resolveBaseDir(configPath)
		if err := rejectIncompatibleOptions(rejectedOptions{
			OwnRepo:       opts.OwnRepo,
			ActionFolder:  opts.ActionFolder,
			OutputPath:    opts.OutputPath,
			PromoteOutput: opts.PromoteOutputPath,
			BaseDir:       baseDir,
		}); err != nil {
			return nil, err
		}
		return checksOnlyFiles(cfg, baseDir, installMode)
	}

	baseDir := resolveBaseDir(configPath)

	outputPath := opts.OutputPath
	if outputPath == "" {
		outputPath = ".github/workflows/orchestrate.yaml"
	}
	promoteOutputPath := opts.PromoteOutputPath
	if promoteOutputPath == "" {
		promoteOutputPath = ".github/workflows/promote.yaml"
	}

	var planned []PlannedFile

	// 1. orchestrate -> outputPath, or one path-scoped orchestrate-<name>.yaml per
	//    component when the manifest declares components: (verify always treats the
	//    full set as enabled).
	orchTargets, err := orchestrateTargets(cfg, baseDir, outputPath, manifestState, opts.OwnRepo)
	if err != nil {
		return nil, err
	}
	var content string
	for _, t := range orchTargets {
		t.Gen.setInstallMode(installMode)
		content, err = t.Gen.Generate()
		if err != nil {
			return nil, fmt.Errorf("generating orchestrate workflow: %w", err)
		}
		planned = append(planned, PlannedFile{Path: t.Path, Content: content})
	}

	// 2. promote (multi-env) or release (single-env). A single-env manifest keeps
	//    the single release workflow. A multi-env manifest with components: fans
	//    out to one promote-<name>.yaml per component; otherwise a single
	//    promote.yaml, byte-identical to today.
	if cfg.IsSingleEnvironment() {
		relGen := NewReleaseGenerator(cfg, baseDir)
		relGen.setInstallMode(installMode)
		content, err = relGen.Generate()
		if err != nil {
			return nil, fmt.Errorf("generating release workflow: %w", err)
		}
		planned = append(planned, PlannedFile{Path: promoteOutputPath, Content: content})
	} else {
		promoteTargets, perr := promoteTargets(cfg, baseDir, promoteOutputPath, manifestState)
		if perr != nil {
			return nil, perr
		}
		for _, t := range promoteTargets {
			t.Gen.setInstallMode(installMode)
			content, err = t.Gen.Generate()
			if err != nil {
				return nil, fmt.Errorf("generating promote workflow: %w", err)
			}
			planned = append(planned, PlannedFile{Path: t.Path, Content: content})
		}
	}

	// 3. external-update -> .github/workflows/external-update.yaml when primary.
	if cfg.IsPrimary() {
		extGen := NewExternalUpdateGenerator(cfg, baseDir)
		extGen.setInstallMode(installMode)
		content, err = extGen.Generate()
		if err != nil {
			return nil, fmt.Errorf("generating external-update workflow: %w", err)
		}
		planned = append(planned, PlannedFile{Path: ".github/workflows/external-update.yaml", Content: content})
	}

	// 4. validate-check -> .github/workflows/cascade-validate.yaml when enabled.
	if gen := NewValidateCheckGenerator(cfg, baseDir); gen.Enabled() {
		gen.setInstallMode(installMode)
		content, err = gen.Generate()
		if err != nil {
			return nil, fmt.Errorf("generating validate-check workflow: %w", err)
		}
		planned = append(planned, PlannedFile{Path: ".github/workflows/cascade-validate.yaml", Content: content})
	}

	// 5. merge-queue -> .github/workflows/cascade-merge-queue.yaml when enabled.
	if gen := NewMergeQueueGenerator(cfg, baseDir); gen.Enabled() {
		gen.setInstallMode(installMode)
		content, err = gen.Generate()
		if err != nil {
			return nil, fmt.Errorf("generating merge-queue workflow: %w", err)
		}
		planned = append(planned, PlannedFile{Path: ".github/workflows/cascade-merge-queue.yaml", Content: content})
	}

	// 6. hotfix -> cascade-hotfix.yaml when enabled, or one path-scoped
	//    cascade-hotfix-<name>.yaml per component when the manifest declares
	//    components:.
	hfTargets, err := hotfixTargets(cfg, baseDir, manifestState)
	if err != nil {
		return nil, err
	}
	for _, t := range hfTargets {
		t.Gen.setInstallMode(installMode)
		content, err = t.Gen.Generate()
		if err != nil {
			return nil, fmt.Errorf("generating hotfix workflow: %w", err)
		}
		planned = append(planned, PlannedFile{Path: t.Path, Content: content})
	}

	// 7. rollback -> cascade-rollback.yaml when enabled, or one path-scoped
	//    cascade-rollback-<name>.yaml per component when the manifest declares
	//    components:.
	rbTargets, err := rollbackTargets(cfg, baseDir)
	if err != nil {
		return nil, err
	}
	for _, t := range rbTargets {
		t.Gen.setInstallMode(installMode)
		content, err = t.Gen.Generate()
		if err != nil {
			return nil, fmt.Errorf("generating rollback workflow: %w", err)
		}
		planned = append(planned, PlannedFile{Path: t.Path, Content: content})
	}

	// 8. pr-preview -> .github/workflows/cascade-pr-preview.yaml when enabled.
	if cfg.PRPreview.IsEnabled() {
		previewGen := NewPRPreviewGenerator(cfg, baseDir)
		previewGen.setInstallMode(installMode)
		content, err = previewGen.Generate()
		if err != nil {
			return nil, fmt.Errorf("generating pr-preview workflow: %w", err)
		}
		planned = append(planned, PlannedFile{Path: ".github/workflows/cascade-pr-preview.yaml", Content: content})
	}

	// 9. drift-check -> .github/workflows/cascade-drift-check.yaml when enabled,
	//    plus the fork-safe comment companion when drift_check.comment is set.
	if gen := NewDriftCheckGenerator(cfg, baseDir); gen.Enabled() {
		gen.setInstallMode(installMode)
		content, err = gen.Generate()
		if err != nil {
			return nil, fmt.Errorf("generating drift-check workflow: %w", err)
		}
		planned = append(planned, PlannedFile{Path: ".github/workflows/cascade-drift-check.yaml", Content: content})

		if gen.commentEnabled() {
			commentContent, cerr := gen.GenerateComment()
			if cerr != nil {
				return nil, fmt.Errorf("generating drift-comment workflow: %w", cerr)
			}
			planned = append(planned, PlannedFile{Path: ".github/workflows/cascade-drift-comment.yaml", Content: commentContent})
		}
	}

	// 10. reconcile -> cascade-reconcile-check.yaml plus its workflow_run
	//     cascade-reconcile-companion.yaml when reconcile.enabled. This mirrors the
	//     generate command's reconcile path (command.go), including the own-repo
	//     pairing: with OwnRepo the downstream companion is emitted INERT — same
	//     name and detector listener, read-only no-op write side — because the
	//     plain companion's regenerate would run WITHOUT the own-repo contract
	//     and silently rewrite cascade's self-hosted release plumbing and
	//     managed pin manifest. The dedicated own companion below stays the only
	//     adopter (one writer per event); threading WithOwnRepo instead would
	//     render the self-hosted bytes into both files: two writers both
	//     listening to "PR Validation" and both able to push, and nothing
	//     listening to the detector. The inert bytes replace whatever the path
	//     carried (a plain-mode adopting companion cannot linger active: the
	//     next own-repo regen overwrites it and verify reports it as drift
	//     until then). A plain plan on a tree that still carries the managed own
	//     companion is refused (#749): planning it would advertise the active
	//     adopting companion beside the still-active own writer, so the reverse
	//     transition fails closed with the retirement step named — plan, generate
	//     and verify refuse the same state, and --allow-orphans cannot waive it.
	var reconcileOpts []ReconcileOption
	if opts.OwnRepo {
		reconcileOpts = append(reconcileOpts, WithOwnRepoPairing())
	}
	if gen := NewReconcileGenerator(cfg, baseDir, reconcileOpts...); gen.Enabled() {
		gen.setInstallMode(installMode)
		content, err = gen.Generate()
		if err != nil {
			return nil, fmt.Errorf("generating reconcile-check workflow: %w", err)
		}
		planned = append(planned, PlannedFile{Path: ".github/workflows/cascade-reconcile-check.yaml", Content: content})

		companionContent, cerr := gen.GenerateCompanion()
		if cerr != nil {
			return nil, fmt.Errorf("generating reconcile-companion workflow: %w", cerr)
		}
		planned = append(planned, PlannedFile{Path: ".github/workflows/cascade-reconcile-companion.yaml", Content: companionContent})

		// Plain mode plus a lingering managed own companion is the reverse
		// transition's double-writer state: refuse before any caller renders
		// or writes, and before verify can pass the tree as clean (#749).
		if !opts.OwnRepo {
			if err := RefuseLingeringOwnRepoCompanion(baseDir); err != nil {
				return nil, err
			}
		}
	}

	// Own-repo mode plans cascade's own self-heal companion alongside the
	// generated set, independent of reconcile.enabled: the companion is
	// cascade's own release plumbing, and a custom cli_source must re-address
	// its install step instead of leaving upstream downloads behind. The
	// default source renders the historical bytes, so a clean own-repo tree
	// plans what is already committed. The downstream companions above stay
	// gated on reconcile.enabled — this entry never adds them for a manifest
	// that plans no reconcile lane. verify --own-repo drift-checks the same
	// bytes against the committed file, so plan, generate and verify agree on
	// one file set.
	if opts.OwnRepo {
		// The companion's reconcile invocation carries the CLI install mode
		// explicitly (binary mode adds --cli-install=binary), so the plan must
		// render the companion through the same --cli-install value that shaped
		// every other planned file: generated files are targets, never sources,
		// and the companion must agree with the tree's actual mode.
		planned = append(planned, PlannedFile{Path: OwnRepoCompanionPath, Content: OwnRepoCompanionContent(cfg, baseDir, WithCLIInstall(opts.CLIInstall))})
	}

	// 11. composite action -> baseDir/.github/actions/<folder>/action.yaml.
	action, err := RenderLocalActions(baseDir, cfg, opts.OwnRepo)
	if err != nil {
		return nil, fmt.Errorf("rendering local actions: %w", err)
	}
	planned = append(planned, action)

	sort.Slice(planned, func(i, j int) bool {
		return planned[i].Path < planned[j].Path
	})
	return planned, nil
}

// rejectedOptions collects the generate/plan options that are meaningless or
// unsafe under checks-only mode (#732). Each one names a writer-side surface
// the reduced installation does not have, so accepting it would either be
// silently ignored or imply a writer the mode does not install.
type rejectedOptions struct {
	OwnRepo       bool
	ActionFolder  string
	OutputPath    string
	PromoteOutput string
	// BaseDir is the manifest root the caller resolves paths against. It is
	// what distinguishes the default output resolved under the manifest root
	// from a relocated writer path that merely ends in the default file name.
	BaseDir string
}

// Default output paths mirror the generate and plan command flag defaults.
// A checks-only caller must leave these unset or at their defaults; anything
// else is rejected instead of silently ignored.
const (
	defaultOrchestrateOutput = ".github/workflows/orchestrate.yaml"
	defaultPromoteOutput     = ".github/workflows/promote.yaml"
	defaultActionFolder      = "manage-release"
)

// rejectIncompatibleOptions refuses the writer-side options a checks-only
// plan cannot honor, before any file is rendered or written.
func rejectIncompatibleOptions(o rejectedOptions) error {
	if o.OwnRepo {
		return fmt.Errorf("checks_only cannot be combined with --own-repo: own-repo mode plans the release-plumbing writer variant")
	}
	if o.ActionFolder != "" && o.ActionFolder != defaultActionFolder {
		return fmt.Errorf("checks_only cannot be combined with a custom --action-folder %q: the folder only names the manage-release writer action, which checks-only does not install", o.ActionFolder)
	}
	// Output paths are compared structurally: verify and plan may pass the
	// default path in absolute form (resolved against the manifest root), so the
	// accepted shapes are the bare default, or the default resolved exactly under
	// the caller's manifest root. Any other location — including a path that
	// merely ends in the default file name, such as
	// other/.github/workflows/orchestrate.yaml — relocates a writer workflow and
	// is refused.
	if o.OutputPath != "" && !isDefaultManagedWorkflowPath(o.OutputPath, defaultOrchestrateOutput, o.BaseDir) {
		return fmt.Errorf("checks_only cannot be combined with --output %q: checks-only does not install an orchestrate workflow", o.OutputPath)
	}
	if o.PromoteOutput != "" && !isDefaultManagedWorkflowPath(o.PromoteOutput, defaultPromoteOutput, o.BaseDir) {
		return fmt.Errorf("checks_only cannot be combined with --promote-output %q: checks-only does not install a promote or release workflow", o.PromoteOutput)
	}
	return nil
}

// isDefaultManagedWorkflowPath reports whether p is the named default output
// path, either verbatim or resolved exactly under the manifest root. A path
// that only ends in the default file name under a different directory is a
// relocation and must be refused.
func isDefaultManagedWorkflowPath(p, defaultPath, baseDir string) bool {
	c := filepath.Clean(p)
	if c == defaultPath {
		return true
	}
	if baseDir == "" {
		return false
	}
	if !filepath.IsAbs(baseDir) {
		a, err := filepath.Abs(baseDir)
		if err != nil {
			return false
		}
		baseDir = a
	}
	resolved := c
	if !filepath.IsAbs(resolved) {
		a, err := filepath.Abs(resolved)
		if err != nil {
			return false
		}
		resolved = a
	}
	want := filepath.Join(baseDir, defaultPath)
	if resolved == want {
		return true
	}
	// Two spellings of the same directory through a symlink (macOS exposes
	// temp dirs as /var/... while the working directory resolves to
	// /private/var/...) must compare equal. The output file may not exist yet
	// — first generation — so resolve the nearest existing ancestor of each
	// parent directory and compare those, re-appending the non-existent tail.
	if filepath.Base(resolved) != filepath.Base(defaultPath) {
		return false
	}
	got, gotOK := evalExistingDir(filepath.Dir(resolved))
	want, wantOK := evalExistingDir(filepath.Dir(want))
	return gotOK && wantOK && got == want
}

// evalExistingDir resolves dir through the filesystem for symlink
// comparison, tolerating a not-yet-existing tail: the nearest existing
// ancestor is resolved and the non-existent remainder appended verbatim.
// A wholly unresolvable path reports false rather than guessing.
func evalExistingDir(dir string) (string, bool) {
	tail := ""
	cur := dir
	for {
		if _, err := os.Lstat(cur); err == nil {
			resolved, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return "", false
			}
			return filepath.Join(resolved, tail), true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		tail = filepath.Join(filepath.Base(cur), tail)
		cur = parent
	}
}

// orchestrateTarget pairs a rendered orchestrate workflow's target path with the
// generator that produces it. The generator is returned unrendered so callers can
// validate it (generate command) or render it (Plan) without duplicating the
// component fan-out decision.
type orchestrateTarget struct {
	Path string
	Gen  *Generator
}

// orchestrateTargets returns the orchestrate workflow target(s) the manifest
// emits. A manifest with no components: block yields exactly one target at
// outputPath, byte-identical to the pre-component generator. A manifest that
// declares components yields one path-scoped, concurrency-isolated,
// component-namespaced orchestrate-<name>.yaml per component (sorted by name) and
// no repo-wide orchestrate file, because the repo is no longer a single
// orchestration unit. Both the generate command and Plan (verify's enumeration)
// call this, so they can never disagree on the per-component file set.
//
// This is the structural fan-out only. Per-component version, promotion, hotfix,
// and rollback semantics are deferred to their owning stages; the CLI invocations
// inside each generated workflow are unchanged from the single-component path.
func orchestrateTargets(cfg *config.TrunkConfig, baseDir, outputPath string, state map[string]*config.EnvState, ownRepo bool) ([]orchestrateTarget, error) {
	var baseOpts []GeneratorOption
	if ownRepo {
		baseOpts = append(baseOpts, WithOwnRepoRelease())
	}

	if !cfg.HasComponents() {
		gen := NewGenerator(cfg, baseDir, baseOpts...)
		gen.SetState(state)
		return []orchestrateTarget{{Path: outputPath, Gen: gen}}, nil
	}

	names := make([]string, 0, len(cfg.Components))
	for name := range cfg.Components {
		names = append(names, name)
	}
	sort.Strings(names)

	targets := make([]orchestrateTarget, 0, len(names))
	for _, name := range names {
		resolved, err := cfg.ResolveComponent(name)
		if err != nil {
			return nil, fmt.Errorf("resolving component %q: %w", name, err)
		}
		genOpts := make([]GeneratorOption, 0, len(baseOpts)+1)
		genOpts = append(genOpts, baseOpts...)
		genOpts = append(genOpts, WithComponentName(name))
		gen := NewGenerator(resolved.Config, baseDir, genOpts...)
		gen.SetState(state)
		targets = append(targets, orchestrateTarget{Path: componentWorkflowPath(outputPath, name), Gen: gen})
	}
	return targets, nil
}

// componentWorkflowPath derives a per-component orchestrate workflow path from the
// base output path: the base directory plus orchestrate-<name>.yaml.
func componentWorkflowPath(outputPath, name string) string {
	return filepath.Join(filepath.Dir(outputPath), fmt.Sprintf("orchestrate-%s.yaml", name))
}

// promoteTarget pairs a rendered promote workflow's target path with the
// generator that produces it, mirroring orchestrateTarget so the generate command
// and Plan share one fan-out decision for the promote surface.
type promoteTarget struct {
	Path string
	Gen  *PromoteGenerator
}

// promoteTargets returns the promote workflow target(s) the manifest emits,
// mirroring orchestrateTargets. A manifest with no components: block yields
// exactly one target at outputPath, byte-identical to the pre-component promote
// generator. A manifest that declares components yields one promote-<name>.yaml
// per component (sorted by name) and no repo-wide promote file, each generated
// from the resolved per-component config and scoped with --component so promotion
// records state under that component's subtree. The manifest-global
// concurrency.group is captured before resolution so the per-component promote
// group can compose it instead of collapsing onto it. Both the generate command
// and Plan call this, so they can never disagree on the promote file set.
//
// Callers gate on IsSingleEnvironment before invoking this: single-env manifests
// keep the release-workflow branch, so promoteTargets only ever runs on the
// multi-env promote path.
func promoteTargets(cfg *config.TrunkConfig, baseDir, outputPath string, state map[string]*config.EnvState) ([]promoteTarget, error) {
	if !cfg.HasComponents() {
		gen := NewPromoteGenerator(cfg, baseDir)
		gen.SetState(state)
		return []promoteTarget{{Path: outputPath, Gen: gen}}, nil
	}

	var globalGroup string
	if cfg.Concurrency != nil {
		globalGroup = cfg.Concurrency.Group
	}

	names := make([]string, 0, len(cfg.Components))
	for name := range cfg.Components {
		names = append(names, name)
	}
	sort.Strings(names)

	targets := make([]promoteTarget, 0, len(names))
	for _, name := range names {
		resolved, err := cfg.ResolveComponent(name)
		if err != nil {
			return nil, fmt.Errorf("resolving component %q: %w", name, err)
		}
		gen := NewPromoteGenerator(resolved.Config, baseDir,
			WithPromoteComponentName(name),
			WithPromoteGlobalConcurrencyGroup(globalGroup))
		gen.SetState(state)
		targets = append(targets, promoteTarget{Path: promoteComponentWorkflowPath(outputPath, name), Gen: gen})
	}
	return targets, nil
}

// promoteComponentWorkflowPath derives a per-component promote workflow path from
// the base output path: the base directory plus promote-<name>.yaml.
func promoteComponentWorkflowPath(outputPath, name string) string {
	return filepath.Join(filepath.Dir(outputPath), fmt.Sprintf("promote-%s.yaml", name))
}

// hotfixWorkflowPath and rollbackWorkflowPath are the canonical single-component
// output locations for the hotfix and rollback workflows. The generate command
// and Plan both anchor their fan-out on these so the two never disagree.
const (
	hotfixWorkflowPath   = ".github/workflows/cascade-hotfix.yaml"
	rollbackWorkflowPath = ".github/workflows/cascade-rollback.yaml"
)

// hotfixTarget pairs a rendered hotfix workflow's target path with the generator
// that produces it, mirroring promoteTarget so the generate command and Plan share
// one fan-out decision for the hotfix surface.
type hotfixTarget struct {
	Path string
	Gen  *HotfixGenerator
}

// hotfixTargets returns the hotfix workflow target(s) the manifest emits,
// mirroring promoteTargets. A manifest with no components: block yields exactly
// one target at the canonical path (byte-identical to the pre-component
// generator), or no targets when the single-component hotfix is not enabled
// (fewer than two environments). A manifest that declares components yields one
// cascade-hotfix-<name>.yaml per component whose resolved config enables the
// hotfix workflow (sorted by name) and no repo-wide hotfix file, each generated
// from the resolved per-component config and scoped with --component so plan and
// finalize record state under that component's subtree. Both the generate command
// and Plan call this, so they can never disagree on the hotfix file set. state is
// threaded into every generator so ${{ state.* }} input references resolve
// identically on both call paths.
func hotfixTargets(cfg *config.TrunkConfig, baseDir string, state map[string]*config.EnvState) ([]hotfixTarget, error) {
	if !cfg.HasComponents() {
		gen := NewHotfixGenerator(cfg, baseDir)
		if !gen.Enabled() {
			return nil, nil
		}
		gen.SetState(state)
		return []hotfixTarget{{Path: hotfixWorkflowPath, Gen: gen}}, nil
	}

	names := make([]string, 0, len(cfg.Components))
	for name := range cfg.Components {
		names = append(names, name)
	}
	sort.Strings(names)

	targets := make([]hotfixTarget, 0, len(names))
	for _, name := range names {
		resolved, err := cfg.ResolveComponent(name)
		if err != nil {
			return nil, fmt.Errorf("resolving component %q: %w", name, err)
		}
		gen := NewHotfixGenerator(resolved.Config, baseDir, WithHotfixComponentName(name))
		if !gen.Enabled() {
			continue
		}
		gen.SetState(state)
		targets = append(targets, hotfixTarget{Path: hotfixComponentWorkflowPath(name), Gen: gen})
	}
	return targets, nil
}

// hotfixComponentWorkflowPath derives a per-component hotfix workflow path from the
// canonical output path: the base directory plus cascade-hotfix-<name>.yaml.
func hotfixComponentWorkflowPath(name string) string {
	return filepath.Join(filepath.Dir(hotfixWorkflowPath), fmt.Sprintf("cascade-hotfix-%s.yaml", name))
}

// rollbackTarget pairs a rendered rollback workflow's target path with the
// generator that produces it, mirroring promoteTarget.
type rollbackTarget struct {
	Path string
	Gen  *RollbackGenerator
}

// rollbackTargets returns the rollback workflow target(s) the manifest emits,
// mirroring promoteTargets. A manifest with no components: block yields exactly
// one target at the canonical path (byte-identical to the pre-component
// generator), or no targets when the single-component rollback is not enabled. A
// manifest that declares components yields one cascade-rollback-<name>.yaml per
// component whose resolved config enables the rollback workflow (sorted by name)
// and no repo-wide rollback file, each generated from the resolved per-component
// config and scoped with --component. The manifest-global concurrency.group is
// captured before resolution so the per-component rollback group can compose it
// instead of collapsing onto it. Both the generate command and Plan call this, so
// they can never disagree on the rollback file set.
func rollbackTargets(cfg *config.TrunkConfig, baseDir string) ([]rollbackTarget, error) {
	if !cfg.HasComponents() {
		gen := NewRollbackGenerator(cfg, baseDir)
		if !gen.Enabled() {
			return nil, nil
		}
		return []rollbackTarget{{Path: rollbackWorkflowPath, Gen: gen}}, nil
	}

	var globalGroup string
	if cfg.Concurrency != nil {
		globalGroup = cfg.Concurrency.Group
	}

	names := make([]string, 0, len(cfg.Components))
	for name := range cfg.Components {
		names = append(names, name)
	}
	sort.Strings(names)

	targets := make([]rollbackTarget, 0, len(names))
	for _, name := range names {
		resolved, err := cfg.ResolveComponent(name)
		if err != nil {
			return nil, fmt.Errorf("resolving component %q: %w", name, err)
		}
		gen := NewRollbackGenerator(resolved.Config, baseDir,
			WithRollbackComponentName(name),
			WithRollbackGlobalConcurrencyGroup(globalGroup))
		if !gen.Enabled() {
			continue
		}
		targets = append(targets, rollbackTarget{Path: rollbackComponentWorkflowPath(name), Gen: gen})
	}
	return targets, nil
}

// rollbackComponentWorkflowPath derives a per-component rollback workflow path from
// the canonical output path: the base directory plus cascade-rollback-<name>.yaml.
func rollbackComponentWorkflowPath(name string) string {
	return filepath.Join(filepath.Dir(rollbackWorkflowPath), fmt.Sprintf("cascade-rollback-%s.yaml", name))
}

// ResolveBaseDir reports the repo root the generate command resolves workflow
// paths against for the given config path: the config's directory, promoted one
// level up when the config lives in .github/. Callers that compare planned files
// (which carry relative workflow paths) against bytes on disk use this to anchor
// those relative paths to the manifest's repo root instead of the process
// working directory.
func ResolveBaseDir(configPath string) string {
	return resolveBaseDir(configPath)
}

// resolveBaseDir reproduces the generate command's base-directory resolution:
// the config's directory, promoted one level up when the config lives in
// .github/, so workflow paths resolve against the repo root.
func resolveBaseDir(configPath string) string {
	configDir := filepath.Dir(configPath)
	if !filepath.IsAbs(configDir) {
		cwd, _ := os.Getwd()
		configDir = filepath.Join(cwd, configDir)
	}
	baseDir := configDir
	if filepath.Base(configDir) == ".github" {
		baseDir = filepath.Dir(configDir)
	}
	return baseDir
}
