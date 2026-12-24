package generate

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/stablekernel/cascade/internal/config"
)

// NewCommand creates the generate-workflow command
func NewCommand() *cobra.Command {
	var configPath string
	var manifestKey string
	var actionFolder string
	var outputPath string
	var promoteOutputPath string
	var validateOnly bool
	var dryRun bool
	var force bool
	var commit bool
	var push bool
	var orchestrateOnly bool
	var promoteOnly bool
	var ownRepo bool
	var cliInstall string

	cmd := &cobra.Command{
		Use:   "generate-workflow",
		Short: "Generate orchestration workflow from manifest.yaml",
		Long: `Generate GitHub Actions workflow files that orchestrate builds, deploys, and promotions
based on the manifest.yaml configuration. By default generates both:
  - orchestrate.yaml: Handles CI/CD on trunk merges
  - promote.yaml: Handles environment promotions

Use --orchestrate-only or --promote-only to generate just one workflow.

Configuration is read from .github/manifest.yaml (or .github/manifest.yml) under
the "ci" key by default. Use --manifest-key to change the key name.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			// --push implies --commit
			if push {
				commit = true
			}
			installMode, err := parseCLIInstallMode(cliInstall)
			if err != nil {
				return err
			}
			opts := generateOptions{
				configPath:        configPath,
				manifestKey:       manifestKey,
				actionFolder:      actionFolder,
				outputPath:        outputPath,
				promoteOutputPath: promoteOutputPath,
				validateOnly:      validateOnly,
				dryRun:            dryRun,
				force:             force,
				commit:            commit,
				push:              push,
				orchestrateOnly:   orchestrateOnly,
				promoteOnly:       promoteOnly,
				ownRepo:           ownRepo,
				cliInstallMode:    installMode,
				cliInstall:        cliInstall,
			}
			return runGenerateWorkflow(opts)
		},
	}

	cmd.Flags().StringVarP(&configPath, "config", "c", "", "Path to config file (default: auto-detect .github/manifest.yaml)")
	cmd.Flags().StringVar(&manifestKey, "manifest-key", config.DefaultManifestKey, "Key in manifest file containing CI config")
	cmd.Flags().StringVar(&actionFolder, "action-folder", "manage-release", "Folder name for the manage-release composite action")
	cmd.Flags().StringVarP(&outputPath, "output", "o", ".github/workflows/orchestrate.yaml", "Output path for orchestrate workflow")
	cmd.Flags().StringVar(&promoteOutputPath, "promote-output", ".github/workflows/promote.yaml", "Output path for promote workflow")
	cmd.Flags().BoolVar(&validateOnly, "validate-only", false, "Validate config without generating")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print generated workflow to stdout")
	cmd.Flags().BoolVarP(&force, "force", "f", false, "Overwrite output file without prompting")
	cmd.Flags().BoolVar(&commit, "commit", false, "Commit generated workflow files to git")
	cmd.Flags().BoolVarP(&push, "push", "p", false, "Push commit to remote (implies --commit)")
	cmd.Flags().BoolVar(&orchestrateOnly, "orchestrate-only", false, "Only generate orchestrate.yaml")
	cmd.Flags().BoolVar(&promoteOnly, "promote-only", false, "Only generate promote.yaml")
	cmd.Flags().BoolVar(&ownRepo, "own-repo", false, "Generate cascade's own-repo release-plumbing variant (tag-only manage-release, non-triggering tag-create). Maintainer-only; never used by a downstream manifest.")
	cmd.Flags().StringVar(&cliInstall, "cli-install", "action", "How generated workflows install the cascade CLI: \"action\" (setup-cli composite action, default) or \"binary\" (self-contained install with no third-party action, so no org Actions allowlist entry is needed)")

	return cmd
}

type generateOptions struct {
	configPath         string
	manifestKey        string
	actionFolder       string
	outputPath         string
	promoteOutputPath  string
	externalOutputPath string
	validateOnly       bool
	dryRun             bool
	force              bool
	commit             bool
	push               bool
	orchestrateOnly    bool
	promoteOnly        bool
	ownRepo            bool
	cliInstallMode     cliInstallMode
	cliInstall         string
}

func runGenerateWorkflow(opts generateOptions) error {
	// Determine config path - auto-detect if not specified
	configPath := opts.configPath
	if configPath == "" {
		configPath = config.FindConfigFile("")
	}

	// Parse config with manifest key
	cfg, err := config.ParseWithKey(configPath, opts.manifestKey)
	if err != nil {
		return fmt.Errorf("parsing config: %w", err)
	}

	// Parse the full manifest (including state) so generators can resolve
	// cascade-owned ${{ state.<env>.<field> }} input references at generation
	// time. State is optional (a manifest without a state: block parses to
	// nil state), but a parse failure is not absence and must surface.
	full, ferr := config.ParseManifestFile(configPath, opts.manifestKey)
	if ferr != nil {
		return fmt.Errorf("parsing manifest state: %w", ferr)
	}
	manifestState := full.State

	// Override action folder if specified on command line
	if opts.actionFolder != "" && opts.actionFolder != "manage-release" {
		cfg.ActionFolder = opts.actionFolder
	}

	// Validate config
	if errs := config.Validate(cfg); len(errs) > 0 {
		for _, e := range errs {
			fmt.Fprintf(os.Stderr, "Error: %s\n", e)
		}
		return fmt.Errorf("config validation failed")
	}

	// Enforce the custom-distribution pin contract before anything is written:
	// a custom cli_source in action mode must pin the reviewed action bytes.
	if err := validateCLISourcePinning(cfg, opts.cliInstallMode); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %s\n", err)
		return err
	}

	// Get base directory for workflow file resolution
	// Workflow paths are relative to repo root
	configDir := filepath.Dir(configPath)
	if !filepath.IsAbs(configDir) {
		cwd, _ := os.Getwd()
		configDir = filepath.Join(cwd, configDir)
	}
	// If config is in .github/, go up one level to get repo root
	baseDir := configDir
	if filepath.Base(configDir) == ".github" {
		baseDir = filepath.Dir(configDir)
	}

	// Checks-only mode (#732): generate exactly the reduced read-only set and
	// nothing else. Writer-side flags are rejected before anything renders or
	// writes, so a checks-only invocation can never stage an orchestrate,
	// promote, release, or manage-release artifact by accident.
	if cfg.ChecksOnly {
		return generateChecksOnly(cfg, opts, baseDir)
	}

	// Reverse-transition guard (#749): a plain generation beside the managed
	// own companion would write the ACTIVE adopting downstream companion under
	// the still-active own writer — two writers for one pin event. Refuse
	// before anything is written, --force included, with the explicit
	// retirement step named. checks-only generation writes no writer and is
	// never gated; own-repo generation plans the companion itself and is
	// skipped with the same condition Plan applies.
	if !opts.ownRepo && NewReconcileGenerator(cfg, baseDir).Enabled() {
		if err := RefuseLingeringOwnRepoCompanion(baseDir); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %s\n", err)
			return err
		}
		// The write step below anchors its workflow paths at the process
		// working directory, not baseDir: with -c config/cascade.yaml the
		// guard just followed config/ while the output landed in
		// .github/workflows/ under the cwd, so a companion at the ACTUAL
		// write destination was adopted over without refusal. Guard the
		// destination the plain write really targets as well. The read-only
		// modes skip this current-directory check: --dry-run prints and
		// --validate-only returns without writing anything, so aiming them
		// at another repository from inside a cascade checkout (whose own
		// tree carries the companion) must succeed. Any real write still
		// refuses, because its output lands in the current directory.
		if !opts.dryRun && !opts.validateOnly {
			if err := RefuseLingeringOwnRepoCompanion("."); err != nil {
				fmt.Fprintf(os.Stderr, "Error: %s\n", err)
				return err
			}
		}
	}

	// Determine which workflows to generate
	generateOrchestrate := !opts.promoteOnly
	generatePromote := !opts.orchestrateOnly

	// Create orchestrate generator target(s) and validate. A manifest declaring
	// components: fans out to one path-scoped orchestrate-<name>.yaml per
	// component; otherwise a single orchestrate.yaml, byte-identical to today.
	var orchTargets []orchestrateTarget
	if generateOrchestrate {
		orchTargets, err = orchestrateTargets(cfg, baseDir, opts.outputPath, manifestState, opts.ownRepo)
		if err != nil {
			return fmt.Errorf("planning orchestrate workflow: %w", err)
		}
		for _, t := range orchTargets {
			t.Gen.setInstallMode(opts.cliInstallMode)
			for _, w := range t.Gen.Validate() {
				fmt.Fprintf(os.Stderr, "%s\n", w)
			}
		}
	}

	if opts.validateOnly {
		fmt.Println("Config is valid")
		return nil
	}

	var generatedFiles []string

	// Generate orchestrate workflow(s)
	if generateOrchestrate {
		for _, t := range orchTargets {
			content, err := t.Gen.Generate()
			if err != nil {
				return fmt.Errorf("generating orchestrate workflow %s: %w", t.Path, err)
			}

			if opts.dryRun {
				fmt.Printf("=== %s ===\n", filepath.Base(t.Path))
				fmt.Print(content)
			} else {
				if err := writeWorkflow(t.Path, content, opts.force); err != nil {
					return err
				}
				generatedFiles = append(generatedFiles, t.Path)
				fmt.Printf("Generated workflow: %s\n", t.Path)
			}
		}
	}

	// Generate promote/release workflow based on number of environments. A
	// single-environment manifest gets one Release workflow; a multi-environment
	// manifest gets the Promote workflow, fanned out to one promote-<name>.yaml
	// per component when components: is declared (byte-identical single
	// promote.yaml otherwise).
	if generatePromote {
		if cfg.IsSingleEnvironment() {
			// Single-environment projects get a simpler Release workflow.
			relGen := NewReleaseGenerator(cfg, baseDir)
			relGen.setInstallMode(opts.cliInstallMode)
			content, err := relGen.Generate()
			if err != nil {
				return fmt.Errorf("generating release workflow: %w", err)
			}
			if opts.dryRun {
				if generateOrchestrate {
					fmt.Printf("\n=== release.yaml ===\n")
				}
				fmt.Print(content)
			} else {
				if err := writeWorkflow(opts.promoteOutputPath, content, opts.force); err != nil {
					return err
				}
				generatedFiles = append(generatedFiles, opts.promoteOutputPath)
				fmt.Printf("Generated workflow: %s\n", opts.promoteOutputPath)
			}
		} else {
			promoteTargets, perr := promoteTargets(cfg, baseDir, opts.promoteOutputPath, manifestState)
			if perr != nil {
				return fmt.Errorf("planning promote workflow: %w", perr)
			}
			for _, t := range promoteTargets {
				t.Gen.setInstallMode(opts.cliInstallMode)
				content, err := t.Gen.Generate()
				if err != nil {
					return fmt.Errorf("generating promote workflow %s: %w", t.Path, err)
				}
				if opts.dryRun {
					if generateOrchestrate {
						fmt.Printf("\n=== %s ===\n", filepath.Base(t.Path))
					}
					fmt.Print(content)
				} else {
					if err := writeWorkflow(t.Path, content, opts.force); err != nil {
						return err
					}
					generatedFiles = append(generatedFiles, t.Path)
					fmt.Printf("Generated workflow: %s\n", t.Path)
				}
			}
		}
	}

	// Generate external-update workflow for primary repos
	if cfg.IsPrimary() {
		externalGen := NewExternalUpdateGenerator(cfg, baseDir)
		externalGen.setInstallMode(opts.cliInstallMode)
		content, err := externalGen.Generate()
		if err != nil {
			return fmt.Errorf("generating external-update workflow: %w", err)
		}

		externalOutputPath := ".github/workflows/external-update.yaml"
		if opts.externalOutputPath != "" {
			externalOutputPath = opts.externalOutputPath
		}

		if opts.dryRun {
			fmt.Println("\n=== external-update.yaml ===")
			fmt.Print(content)
		} else {
			if err := writeWorkflow(externalOutputPath, content, opts.force); err != nil {
				return err
			}
			generatedFiles = append(generatedFiles, externalOutputPath)
			fmt.Printf("Generated workflow: %s\n", externalOutputPath)
		}
	}

	// Generate the opt-in manifest-validation PR check (validate_check.enabled).
	validateCheckGen := NewValidateCheckGenerator(cfg, baseDir)
	validateCheckGen.setInstallMode(opts.cliInstallMode)
	if validateCheckGen.Enabled() {
		content, err := validateCheckGen.Generate()
		if err != nil {
			return fmt.Errorf("generating validate-check workflow: %w", err)
		}
		outPath := ".github/workflows/cascade-validate.yaml"
		if opts.dryRun {
			fmt.Println("\n=== cascade-validate.yaml ===")
			fmt.Print(content)
		} else {
			if err := writeWorkflow(outPath, content, opts.force); err != nil {
				return err
			}
			generatedFiles = append(generatedFiles, outPath)
			fmt.Printf("Generated workflow: %s\n", outPath)
		}
	}

	// Generate the opt-in merge-queue validation lane (merge_queue.enabled).
	mergeQueueGen := NewMergeQueueGenerator(cfg, baseDir)
	mergeQueueGen.setInstallMode(opts.cliInstallMode)
	if mergeQueueGen.Enabled() {
		content, err := mergeQueueGen.Generate()
		if err != nil {
			return fmt.Errorf("generating merge-queue workflow: %w", err)
		}
		outPath := ".github/workflows/cascade-merge-queue.yaml"
		if opts.dryRun {
			fmt.Println("\n=== cascade-merge-queue.yaml ===")
			fmt.Print(content)
		} else {
			if err := writeWorkflow(outPath, content, opts.force); err != nil {
				return err
			}
			generatedFiles = append(generatedFiles, outPath)
			fmt.Printf("Generated workflow: %s\n", outPath)
		}
	}

	// Generate the hotfix workflow when two or more environments are configured. A
	// manifest declaring components: fans out to one cascade-hotfix-<name>.yaml per
	// component; otherwise a single cascade-hotfix.yaml, byte-identical to today.
	hfTargets, err := hotfixTargets(cfg, baseDir, manifestState)
	if err != nil {
		return fmt.Errorf("planning hotfix workflow: %w", err)
	}
	for _, t := range hfTargets {
		t.Gen.setInstallMode(opts.cliInstallMode)
		content, err := t.Gen.Generate()
		if err != nil {
			return fmt.Errorf("generating hotfix workflow %s: %w", t.Path, err)
		}
		if opts.dryRun {
			fmt.Printf("\n=== %s ===\n", filepath.Base(t.Path))
			fmt.Print(content)
		} else {
			if err := writeWorkflow(t.Path, content, opts.force); err != nil {
				return err
			}
			generatedFiles = append(generatedFiles, t.Path)
			fmt.Printf("Generated workflow: %s\n", t.Path)
		}
	}

	// Generate the rollback workflow when two or more environments are configured.
	// A manifest declaring components: fans out to one cascade-rollback-<name>.yaml
	// per component; otherwise a single cascade-rollback.yaml, byte-identical to
	// today.
	rbTargets, err := rollbackTargets(cfg, baseDir)
	if err != nil {
		return fmt.Errorf("planning rollback workflow: %w", err)
	}
	for _, t := range rbTargets {
		t.Gen.setInstallMode(opts.cliInstallMode)
		content, err := t.Gen.Generate()
		if err != nil {
			return fmt.Errorf("generating rollback workflow %s: %w", t.Path, err)
		}
		if opts.dryRun {
			fmt.Printf("\n=== %s ===\n", filepath.Base(t.Path))
			fmt.Print(content)
		} else {
			if err := writeWorkflow(t.Path, content, opts.force); err != nil {
				return err
			}
			generatedFiles = append(generatedFiles, t.Path)
			fmt.Printf("Generated workflow: %s\n", t.Path)
		}
	}

	// Generate the opt-in read-only PR plan-preview workflow (#40). Absent or
	// disabled pr_preview emits nothing, so existing manifests are unaffected.
	if cfg.PRPreview.IsEnabled() {
		previewGen := NewPRPreviewGenerator(cfg, baseDir)
		previewGen.setInstallMode(opts.cliInstallMode)
		content, err := previewGen.Generate()
		if err != nil {
			return fmt.Errorf("generating pr-preview workflow: %w", err)
		}

		previewOutputPath := ".github/workflows/cascade-pr-preview.yaml"

		if opts.dryRun {
			fmt.Println("\n=== cascade-pr-preview.yaml ===")
			fmt.Print(content)
		} else {
			if err := writeWorkflow(previewOutputPath, content, opts.force); err != nil {
				return err
			}
			generatedFiles = append(generatedFiles, previewOutputPath)
			fmt.Printf("Generated workflow: %s\n", previewOutputPath)
		}
	}

	// Generate the opt-in workflow drift-check lane (#229). Absent or disabled
	// drift_check emits nothing, so existing manifests are unaffected. The
	// comment companion is emitted only when drift_check.comment is also set.
	driftGen := NewDriftCheckGenerator(cfg, baseDir)
	driftGen.setInstallMode(opts.cliInstallMode)
	if driftGen.Enabled() {
		content, err := driftGen.Generate()
		if err != nil {
			return fmt.Errorf("generating drift-check workflow: %w", err)
		}
		outPath := ".github/workflows/cascade-drift-check.yaml"
		if opts.dryRun {
			fmt.Println("\n=== cascade-drift-check.yaml ===")
			fmt.Print(content)
		} else {
			if err := writeWorkflow(outPath, content, opts.force); err != nil {
				return err
			}
			generatedFiles = append(generatedFiles, outPath)
			fmt.Printf("Generated workflow: %s\n", outPath)
		}

		if driftGen.commentEnabled() {
			commentContent, err := driftGen.GenerateComment()
			if err != nil {
				return fmt.Errorf("generating drift-comment workflow: %w", err)
			}
			commentOutPath := ".github/workflows/cascade-drift-comment.yaml"
			if opts.dryRun {
				fmt.Println("\n=== cascade-drift-comment.yaml ===")
				fmt.Print(commentContent)
			} else {
				if err := writeWorkflow(commentOutPath, commentContent, opts.force); err != nil {
					return err
				}
				generatedFiles = append(generatedFiles, commentOutPath)
				fmt.Printf("Generated workflow: %s\n", commentOutPath)
			}
		}
	}

	// Generate the opt-in emitted pin-reconcile lane (reconcile.enabled):
	// the pull_request detector plus its workflow_run companion. Absent or
	// disabled reconcile emits nothing, so existing manifests are unaffected.
	// Own-repo mode threads WithOwnRepoPairing (never WithOwnRepo): the
	// downstream companion keeps its name and its workflow_run listener on the
	// generated "Cascade Reconcile Check" detector, but its write side is
	// inert. The plain companion's regenerate would run WITHOUT the own-repo
	// contract and silently rewrite cascade's self-hosted release plumbing and
	// managed pin manifest, so pin adoption belongs exclusively to the
	// dedicated own companion written below — one writer per event. Threading
	// WithOwnRepo instead would render the self-hosted pin-reconcile bytes into
	// cascade-reconcile-companion.yaml — byte-identical to the dedicated own
	// companion — producing two writers both listening to "PR Validation" and
	// both able to push, and leaving nothing listening to the detector. The
	// inert bytes replace whatever the path carried (an adopting companion from
	// a plain-mode regen cannot linger active: the next own-repo regen
	// overwrites it and verify reports it as drift until then); regenerating
	// without --own-repo while the own companion is still present is REFUSED
	// (#749) — the plain output would restore the active adopting writer
	// beside it — so the reverse switch requires the explicit retirement
	// first, enforced by the guard above and mirrored in Plan.
	var reconcileOpts []ReconcileOption
	if opts.ownRepo {
		reconcileOpts = append(reconcileOpts, WithOwnRepoPairing())
	}
	reconcileGen := NewReconcileGenerator(cfg, baseDir, reconcileOpts...)
	reconcileGen.setInstallMode(opts.cliInstallMode)
	if reconcileGen.Enabled() {
		content, err := reconcileGen.Generate()
		if err != nil {
			return fmt.Errorf("generating reconcile-check workflow: %w", err)
		}
		outPath := ".github/workflows/cascade-reconcile-check.yaml"
		if opts.dryRun {
			fmt.Println("\n=== cascade-reconcile-check.yaml ===")
			fmt.Print(content)
		} else {
			if err := writeWorkflow(outPath, content, opts.force); err != nil {
				return err
			}
			generatedFiles = append(generatedFiles, outPath)
			fmt.Printf("Generated workflow: %s\n", outPath)
		}

		companionContent, err := reconcileGen.GenerateCompanion()
		if err != nil {
			return fmt.Errorf("generating reconcile-companion workflow: %w", err)
		}
		companionOutPath := ".github/workflows/cascade-reconcile-companion.yaml"
		if opts.dryRun {
			fmt.Println("\n=== cascade-reconcile-companion.yaml ===")
			fmt.Print(companionContent)
		} else {
			if err := writeWorkflow(companionOutPath, companionContent, opts.force); err != nil {
				return err
			}
			generatedFiles = append(generatedFiles, companionOutPath)
			fmt.Printf("Generated workflow: %s\n", companionOutPath)
		}
	}

	// Own-repo mode also regenerates cascade's own self-heal companion
	// (.github/workflows/pin-reconcile.yaml), independent of the manifest's
	// reconcile.enabled: the companion is cascade's own release plumbing, and
	// a custom cli_source must re-address its install step instead of leaving
	// upstream downloads behind after reconcile adopted a fork pin. The
	// default source renders the historical bytes, so a clean own-repo tree
	// regenerates byte-identically and reports up-to-date rather than
	// churning the file. The downstream companions above stay gated on
	// reconcile.enabled — this block never emits them for a manifest that
	// plans no reconcile lane.
	if opts.ownRepo {
		// The companion's reconcile invocation must carry the mode explicitly in
		// binary mode (the regenerate inside it is never allowed to infer the
		// mode from generated output), so the same --cli-install value that
		// shaped every other generated file shapes this one too.
		companion := OwnRepoCompanionContent(cfg, baseDir, WithCLIInstall(opts.cliInstall))
		if opts.dryRun {
			fmt.Println("\n=== pin-reconcile.yaml (own-repo companion) ===")
			fmt.Print(companion)
		} else if existing, readErr := os.ReadFile(OwnRepoCompanionPath); readErr == nil && string(existing) == companion { //nolint:gosec // fixed repository-relative companion path.
			fmt.Printf("Up to date: %s\n", OwnRepoCompanionPath)
		} else if err := writeWorkflow(OwnRepoCompanionPath, companion, opts.force); err != nil {
			return fmt.Errorf("writing own-repo pin-reconcile companion: %w", err)
		} else {
			generatedFiles = append(generatedFiles, OwnRepoCompanionPath)
			fmt.Printf("Generated workflow: %s\n", OwnRepoCompanionPath)
		}
	}

	if opts.dryRun {
		return nil
	}

	// Generate local actions (manage-release or custom folder name)
	if err := GenerateLocalActions(baseDir, cfg, opts.ownRepo); err != nil {
		return fmt.Errorf("generating local actions: %w", err)
	}
	actionPath := filepath.Join(baseDir, ".github", "actions", cfg.GetActionFolder(), "action.yaml")
	generatedFiles = append(generatedFiles, actionPath)
	fmt.Printf("Generated action: %s\n", actionPath)

	// Commit the generated files if requested
	if opts.commit && len(generatedFiles) > 0 {
		committed, err := gitCommitFiles(generatedFiles)
		if err != nil {
			return fmt.Errorf("committing workflows: %w", err)
		}
		if committed {
			fmt.Printf("Committed: %v\n", generatedFiles)
		}

		// Push if requested (and we actually committed something)
		if opts.push && committed {
			if err := gitPush(); err != nil {
				return fmt.Errorf("pushing to remote: %w", err)
			}
			fmt.Println("Pushed to remote")
		}
	}

	return nil
}

// writeWorkflow writes the workflow content to the specified path
func writeWorkflow(outputPath, content string, force bool) error {
	// Check if output exists
	if !force {
		if _, err := os.Stat(outputPath); err == nil {
			return fmt.Errorf("output file %s exists, use --force to overwrite", outputPath)
		}
	}

	// Ensure output directory exists
	if err := os.MkdirAll(filepath.Dir(outputPath), 0755); err != nil {
		return fmt.Errorf("creating output directory: %w", err)
	}

	// Write output
	if err := os.WriteFile(outputPath, []byte(content), 0644); err != nil {
		return fmt.Errorf("writing output file: %w", err)
	}

	return nil
}

// gitCommitFiles stages and commits the specified files.
// Returns true if a commit was created, false if there were no changes.
func gitCommitFiles(filePaths []string) (bool, error) {
	// Stage all files
	args := append([]string{"add"}, filePaths...)
	addCmd := exec.Command("git", args...)
	if output, err := addCmd.CombinedOutput(); err != nil {
		return false, fmt.Errorf("git add failed: %s: %w", string(output), err)
	}

	// Check if there are staged changes
	diffCmd := exec.Command("git", "diff", "--cached", "--quiet")
	if err := diffCmd.Run(); err == nil {
		// No changes to commit
		fmt.Println("No changes to commit")
		return false, nil
	}

	// Build commit message with file names
	var fileNames []string
	for _, fp := range filePaths {
		fileNames = append(fileNames, filepath.Base(fp))
	}
	commitMsg := fmt.Sprintf("chore: regenerate %s\n\nAuto-generated by cascade generate-workflow", strings.Join(fileNames, ", "))
	commitCmd := exec.Command("git", "commit", "-m", commitMsg)
	if output, err := commitCmd.CombinedOutput(); err != nil {
		return false, fmt.Errorf("git commit failed: %s: %w", string(output), err)
	}

	return true, nil
}

// gitPush pushes the current branch to its upstream remote
func gitPush() error {
	pushCmd := exec.Command("git", "push")
	if output, err := pushCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git push failed: %s: %w", string(output), err)
	}
	return nil
}
