// Package generate is the compiler core: it renders a parsed manifest
// into the GitHub Actions workflow files that run the pipeline. This
// covers the orchestration, promotion, hotfix, rollback, and reconcile
// companion workflows, plus the plan and PR preview jobs, with
// third-party actions pinned to fixed SHAs from the embedded pin list.
package generate

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/stablekernel/cascade/internal/config"
)

// DefaultJobTimeoutMinutes is the timeout-minutes applied to cascade-owned jobs
// (setup, finalize, retry shims, and passthrough artifact helper jobs) when
// config.job_timeout_minutes is not set. GitHub
// Actions defaults jobs to 360 minutes (6 hours); cascade's orchestration jobs
// are meant to be fast, so a hung git push, CLI download, or API call should not
// hold a runner for six hours. Override per manifest via config.job_timeout_minutes.
const DefaultJobTimeoutMinutes = 30

// SetupJobName and FinalizeJobName are the GitHub Actions check-run names of the
// orchestrate workflow's two cascade-controlled jobs. GitHub records a job's
// check-run context under its name:, so these constants are the exact context
// names those jobs report under. They identify the emitted jobs only: naming a
// context here requires nothing, and which contexts (if any) block a merge on a
// branch is the repository owner's decision made in GitHub.
const (
	SetupJobName    = "Setup"
	FinalizeJobName = "Finalize"
)

// normalizeWorkflowPath returns a GitHub-valid workflow path for a local callback.
// Cross-repo external refs (containing "@") are returned unchanged.
// Paths already under ./.github/workflows/ are returned unchanged.
// Paths starting with .github/workflows/ get the ./ prefix.
// Bare filenames (no "/") and any other local path are routed to
// ./.github/workflows/<basename>, which is where GitHub requires local reusable
// workflows to live.
func normalizeWorkflowPath(path string) string {
	// Cross-repo external refs contain "@" - leave them as-is.
	if strings.Contains(path, "@") {
		return path
	}
	// Already fully normalized.
	if strings.HasPrefix(path, "./.github/workflows/") {
		return path
	}
	// .github/workflows/x.yaml -> ./.github/workflows/x.yaml
	if strings.HasPrefix(path, ".github/workflows/") {
		return "./" + path
	}
	// .github/<other>/ - legacy edge case, prepend ./ (prior behavior).
	if strings.HasPrefix(path, ".github/") {
		return "./" + path
	}
	// Bare filename or any other local path: route to canonical location.
	return "./.github/workflows/" + filepath.Base(path)
}

// workflowDispatchTarget returns the value cascade passes as the positional
// target of "gh workflow run" to dispatch a same-repo workflow. Every call site
// in this package always passes --repo explicitly and targets the current
// repository, so gh needs only the bare workflow file name (or a numeric
// workflow ID); the "./"-prefixed repository path normalizeWorkflowPath
// produces is correct for a uses: reusable-workflow reference but 404s against
// gh workflow run ("workflow ... not found on the default branch"). A leading
// "@ref" cross-repo suffix (valid for uses:, meaningless for gh workflow run,
// whose target repo comes from --repo) is stripped defensively so a
// misconfigured external-style value still degrades to a usable file name
// rather than a broken dispatch argument.
func workflowDispatchTarget(path string) string {
	if idx := strings.Index(path, "@"); idx != -1 {
		path = path[:idx]
	}
	return filepath.Base(path)
}

// anyEnvHasGHAConfig reports whether any environment in the config has an
// EnvironmentConfig entry with a non-empty GHAEnvironment field.
func anyEnvHasGHAConfig(cfg *config.TrunkConfig) bool {
	for _, entry := range cfg.Environments {
		if entry.GHAEnvironment != "" {
			return true
		}
	}
	return false
}

// writeGitConfigSteps writes git configuration steps based on config.git settings
// indent is the number of spaces for each line
func writeGitConfigSteps(sb *strings.Builder, cfg *config.TrunkConfig, indent string) {
	mode := cfg.GetGitMode()

	// External mode: skip git config entirely
	if mode == config.GitModeExternal {
		sb.WriteString(indent + "# Git identity configured externally\n")
		return
	}

	// Default or custom mode: configure git identity
	userName := cfg.GetGitUserName()
	userEmail := cfg.GetGitUserEmail()

	fmt.Fprintf(sb, "%sgit config user.name \"%s\"\n", indent, userName)
	fmt.Fprintf(sb, "%sgit config user.email \"%s\"\n", indent, userEmail)

	// GPG signing if configured
	if cfg.HasGPGSigning() {
		// Import GPG key and configure signing
		fmt.Fprintf(sb, "%secho \"${{ secrets.%s }}\" | gpg --batch --import\n", indent, cfg.Git.GPGKeySecret)
		fmt.Fprintf(sb, "%sgit config commit.gpgsign true\n", indent)
		fmt.Fprintf(sb, "%sgit config user.signingkey \"${{ secrets.%s }}\"\n", indent, cfg.Git.GPGKeyID)
	}
}

// Generator handles workflow file generation
type Generator struct {
	installModeHolder
	config         *config.TrunkConfig
	baseDir        string
	outputs        map[string][]string // callback name -> output names
	inputs         map[string][]string // callback name -> input names
	requiredInputs map[string][]string // callback name -> required input names
	graph          *DependencyGraph
	warnings       []string
	// state is the manifest state block, used to resolve cascade-owned
	// ${{ state.<env>.<field> }} references in callback inputs at generation
	// time. Optional: nil when no state is threaded (e.g. unit tests).
	state map[string]*config.EnvState
	// ownRepo switches the generator into cascade's own-repo release-plumbing
	// mode, set only via WithOwnRepoRelease. See that option for the full
	// rationale.
	ownRepo bool
	// componentName, when non-empty, names the component this orchestrate
	// workflow is generated for. It namespaces the emitted workflow name so two
	// components' orchestrate files are distinct. It is set only via
	// WithComponentName by the per-component fan-out; the concurrency group and
	// tag prefix already come from the resolved per-component config, so this
	// affects the emitted name only.
	componentName string
}

// GeneratorOption customizes a Generator. Options are the additive, variadic
// tail of NewGenerator so new behavior never changes the two-argument
// signature callers already depend on.
type GeneratorOption func(*Generator)

// WithOwnRepoRelease switches the orchestrate generator into cascade's own-repo
// release-plumbing mode instead of the plain output every downstream manifest
// produces. Cascade self-publishes its own rc cut through GoReleaser
// (dispatched via the configured release_build.workflow), so cascade's own finalize
// job cuts the candidate tag only, without pre-creating a draft release, and
// creates that tag with the non-triggering GITHUB_TOKEN so the tag push does
// not also fire the release workflow alongside the explicit dispatch. A
// downstream user's manage-release (this same generator, without the option)
// still needs the draft cascade's own release-build workflow can PATCH, since
// most downstream repos have no self-publishing release workflow of their own.
// This is not a manifest field: own-repo mode is selected only by the
// generate-workflow/verify --own-repo CLI flag, never by config a downstream
// manifest could set, mirroring WithOwnRepo on the reconcile companion
// generator (a distinct name is required in the same package; Go does not
// allow two functions named WithOwnRepo with different signatures).
func WithOwnRepoRelease() GeneratorOption {
	return func(g *Generator) { g.ownRepo = true }
}

// WithComponentName namespaces the generated orchestrate workflow to a declared
// component so a multi-component manifest emits one distinct orchestrate file per
// component. It sets the emitted workflow name; the per-component concurrency
// group and tag prefix already flow through the resolved per-component config.
func WithComponentName(name string) GeneratorOption {
	return func(g *Generator) { g.componentName = name }
}

// NewGenerator creates a new workflow generator. Optional behavior is supplied
// through the variadic GeneratorOption tail.
func NewGenerator(cfg *config.TrunkConfig, baseDir string, opts ...GeneratorOption) *Generator {
	g := &Generator{
		config:         cfg,
		baseDir:        baseDir,
		outputs:        make(map[string][]string),
		inputs:         make(map[string][]string),
		requiredInputs: make(map[string][]string),
	}
	for _, opt := range opts {
		opt(g)
	}
	return g
}

// getStateTokenRef returns the token expression used to write manifest state to
// the trunk branch. Users configure the full expression via the state_token
// config option; it defaults to "${{ secrets.GITHUB_TOKEN }}".
func (g *Generator) getStateTokenRef() string {
	return resolveStateTokenRef(g.config)
}

// ownedJobTimeoutMinutes returns the timeout-minutes to emit on cascade-owned
// jobs: the manifest's config.job_timeout_minutes when set (>0), otherwise
// DefaultJobTimeoutMinutes. Reusable-workflow callbacks (jobs.<id>.uses) own
// their own timeout and are never bounded by this value.
func (g *Generator) ownedJobTimeoutMinutes() int {
	if g.config.JobTimeoutMinutes > 0 {
		return g.config.JobTimeoutMinutes
	}
	return DefaultJobTimeoutMinutes
}

// writeOwnedTimeout emits the timeout-minutes line for a cascade-owned job at
// the given indent.
func (g *Generator) writeOwnedTimeout(sb *strings.Builder, indent string) {
	fmt.Fprintf(sb, "%stimeout-minutes: %d\n", indent, g.ownedJobTimeoutMinutes())
}

// SetState threads the manifest state block into the generator so
// ${{ state.<env>.<field> }} input references resolve at generation time.
func (g *Generator) SetState(state map[string]*config.EnvState) {
	g.state = state
}

// anyAutoCommits reports whether any build or deploy callback (including
// external deploys) has auto_commits: true. When true, the finalize step must
// re-resolve HEAD after the callbacks complete, because at least one of them
// may have pushed additional commits (e.g. a formatter/codegen step), meaning
// the triggering SHA no longer matches what was actually built or deployed.
func (g *Generator) anyAutoCommits() bool {
	for _, b := range g.config.Builds {
		if b.AutoCommits {
			return true
		}
	}
	for _, d := range g.config.Deploys {
		if d.AutoCommits {
			return true
		}
	}
	for _, ext := range g.config.External {
		for _, d := range ext.Deploys {
			if d.AutoCommits {
				return true
			}
		}
	}
	return false
}

// getCLIRef returns the ref emitted after "setup-cli@" for the cascade
// self-action. It delegates to cliSetupRef, the single policy seam shared by
// every generator, which resolves cli_version to an immutable release tag (or a
// 40-hex commit SHA with a version comment under pin_mode: sha) so consumers
// never run an unpinned mutable ref.
func (g *Generator) getCLIRef() string {
	return cliSetupRef(g.config)
}

// getReleaseTokenRef returns the token expression for release operations.
// Users configure the full expression via release_token config option.
func (g *Generator) getReleaseTokenRef() string {
	return resolveReleaseTokenRef(g.config)
}

// nonTriggeringGitHubToken is the default GITHUB_TOKEN expression. Actions taken
// with it deliberately do not create new workflow runs (with the exception of
// workflow_dispatch and repository_dispatch), so creating a tag with it does not
// fire a push: tags trigger. Cascade's own-repo release mode uses it for the
// tag-create step and dispatches the release workflow separately with the
// release token.
const nonTriggeringGitHubToken = "${{ secrets.GITHUB_TOKEN }}"

// getTagCreateTokenRef returns the token expression for the manage-release step
// that cuts the version tag. In cascade's own-repo release mode the tag must be
// created with the non-triggering GITHUB_TOKEN so the tag push does not start a
// second release run alongside the explicit dispatch; otherwise (every
// downstream manifest) the configured release token is used, since a push-mode
// trunk relies on that push to trigger its release workflow.
func (g *Generator) getTagCreateTokenRef() string {
	if g.ownRepo {
		return nonTriggeringGitHubToken
	}
	return g.getReleaseTokenRef()
}

// relativeManifestPath returns the repo-relative manifest path for embedding
// in generated output. It is the single resolution every generator routes the
// manifest path through before it reaches an emitted file: generated workflows
// are committed and run in checked-out repos, so an absolute manifest path
// (an absolute --config, or auto-detect resolving through the working
// directory) must never bake the generating machine's local layout into them.
// A relative path is returned as-is, an absolute path is relativized against
// baseDir, and the default relative location is the fallback when neither
// applies.
func relativeManifestPath(cfg *config.TrunkConfig, baseDir string) string {
	manifestPath := cfg.GetManifestFile()

	// If it's already relative, return as-is
	if !filepath.IsAbs(manifestPath) {
		return manifestPath
	}

	// If baseDir is set, make the path relative to it
	if baseDir != "" {
		if rel, err := filepath.Rel(baseDir, manifestPath); err == nil {
			return rel
		}
	}

	// Fallback: return default relative path
	return ".github/manifest.yaml"
}

// relativeManifestPathAtManifestRoot is relativeManifestPath for the
// checks-only render (#732). The reduced file set is written at the manifest
// root — the directory the verify this set feeds resolves the manifest from —
// so a relative --config spelling that resolves outside the generating
// working directory must be re-expressed relative to baseDir before it is
// embedded. A relative path that already resolves inside baseDir is returned
// as given; a path escaping baseDir is left as given so the generated verify
// fails loudly instead of reading the wrong file; an absolute path and the
// fallback follow relativeManifestPath.
func relativeManifestPathAtManifestRoot(cfg *config.TrunkConfig, baseDir string) string {
	manifestPath := cfg.GetManifestFile()
	if !filepath.IsAbs(manifestPath) && baseDir != "" {
		if abs, aerr := filepath.Abs(manifestPath); aerr == nil {
			if rel, rerr := filepath.Rel(baseDir, abs); rerr == nil && !strings.HasPrefix(rel, "..") {
				return filepath.ToSlash(rel)
			}
		}
	}
	return relativeManifestPath(cfg, baseDir)
}

// shellSafeManifestArg renders the manifest path for the checks-only embed
// (#732): script. The default spelling — and any path built from
// shell-inert characters — is returned unchanged so existing output stays
// byte-identical; a path the shell would otherwise split (a space or another
// metacharacter) is emitted single-quoted with embedded quotes escaped, so
// the manifest at an unusual location still reaches the embedded command as
// one argument. Only the checks-only reduced render routes through this
// helper; ordinary generation embeds the historical unquoted spelling.
func shellSafeManifestArg(path string) string {
	if path == "" {
		return path
	}
	for _, r := range path {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '/' || r == '.' || r == '_' || r == '-':
		default:
			return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
		}
	}
	return path
}

// getManifestFilePath returns the manifest file path for use in generated scripts.
// Converts absolute paths to repo-relative paths since workflows run in checked out repos.
func (g *Generator) getManifestFilePath() string {
	return relativeManifestPath(g.config, g.baseDir)
}

// getManifestKey returns the manifest key for nested access
func (g *Generator) getManifestKey() string {
	return g.config.GetManifestKey()
}

// getActionPath returns the path to the manage-release action
func (g *Generator) getActionPath() string {
	return fmt.Sprintf("./.github/actions/%s", g.config.GetActionFolder())
}

// Generate creates the orchestration workflow content
func (g *Generator) Generate() (string, error) {
	// Build dependency graph
	g.graph = BuildDependencyGraph(g.config)

	// Parse all workflow files to discover outputs/inputs
	if err := g.discoverOutputsAndInputs(); err != nil {
		return "", err
	}

	// Validate that all required inputs can be satisfied
	if err := g.validateRequiredInputs(); err != nil {
		return "", err
	}

	// Guard the push allow-list before emission. trunk_branch is the sole
	// source of the branch list, and an unset value renders "branches: []": an
	// allow-list matching nothing, so orchestrate never fires on a trunk push.
	// CLI-side config validation rejects this too, but Generate is exported and
	// must not emit a workflow that is dead on arrival when called without it.
	if !g.config.OrchestrateDispatchOnly() && g.config.TrunkBranch == "" {
		return "", fmt.Errorf(
			"trunk_branch is required to generate the orchestrate push trigger: " +
				"an unset value emits an empty branch allow-list and the workflow would never run")
	}

	// Guard the external-release tag reference before emission. CLI-side
	// config validation checks the same format, but Generate is exported and
	// must not panic when called without it.
	if g.config.HasExternalRelease() {
		callback, output, ok := strings.Cut(g.config.ReleaseBuild.Tag, ".")
		if !ok || callback == "" || output == "" {
			return "", fmt.Errorf("release_build.tag %q invalid format (expected callback.output, e.g., goreleaser.tag)", g.config.ReleaseBuild.Tag)
		}
	}

	// Generate workflow YAML
	var sb strings.Builder

	g.writeHeader(&sb)
	g.writeWorkflowTriggers(&sb)
	g.writeConcurrency(&sb)
	g.writePermissions(&sb)
	// Note: top-level outputs removed - only valid for workflow_call triggers
	// Outputs are still available via jobs.finalize.outputs.* if needed
	if err := g.writeJobs(&sb); err != nil {
		return "", err
	}

	out := sb.String()
	if err := assertNoDeadAllowList(out); err != nil {
		return "", err
	}

	return out, nil
}

// allowListKeyRe matches a trigger filter key emitted as a YAML mapping key at
// any indent, capturing its indent and its inline value. Anchoring at the start
// of the line keeps the scan off values and off keys that merely end in one of
// these names, so a "run: echo branches:" step is not mistaken for a filter.
var allowListKeyRe = regexp.MustCompile(
	`^(\s*)(branches|branches-ignore|paths|paths-ignore|tags|tags-ignore):[ \t]*(.*)$`)

// assertNoDeadAllowList is the last gate before emitted YAML leaves the
// generator. Individual fields are validated upstream; this catches the class
// rather than the instance. A trigger filter that is present but empty matches
// nothing and silently disables the trigger it guards, and GitHub accepts the
// workflow and reports it green forever, so the failure is invisible.
//
// The scan covers every occurrence in the text it is given, every filter key,
// and both YAML list styles (flow "key: []" and a block "key:" with no items).
// It is deliberately not limited to the one field that prompted it: the point
// is that a future emission site that forgets a length guard fails the build
// rather than shipping a workflow that never runs.
func assertNoDeadAllowList(out string) error {
	lines := strings.Split(out, "\n")
	for i, line := range lines {
		m := allowListKeyRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		indent, key, value := m[1], m[2], strings.TrimSpace(m[3])

		if value != "" {
			// Flow style. Only an empty sequence is dead; anything else has
			// entries. A trailing comment is not a value we need to judge.
			if value == "[]" {
				return deadAllowListErr(key)
			}
			continue
		}
		// Block style: dead unless a deeper "-" item follows.
		if !hasBlockItems(lines[i+1:], len(indent)) {
			return deadAllowListErr(key)
		}
	}
	return nil
}

// deadAllowListErr reports an empty trigger filter under the key that carries it.
func deadAllowListErr(key string) error {
	return fmt.Errorf(
		"generated workflow contains an empty %q trigger filter: "+
			"it would match nothing and the workflow would never run", key)
}

// hasBlockItems reports whether the lines following a block-style key hold at
// least one sequence item indented deeper than the key. Blank and comment lines
// are skipped; the first line at or above the key's indent ends the block.
func hasBlockItems(rest []string, keyIndent int) bool {
	for _, line := range rest {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if len(line)-len(strings.TrimLeft(line, " ")) <= keyIndent {
			return false
		}
		return strings.HasPrefix(trimmed, "- ")
	}
	return false
}

// Validate checks for potential issues and returns warnings
func (g *Generator) Validate() []string {
	g.warnings = nil

	// Build dependency graph and discover outputs/inputs
	g.graph = BuildDependencyGraph(g.config)
	if err := g.discoverOutputsAndInputs(); err != nil {
		g.warnings = append(g.warnings, fmt.Sprintf("error discovering outputs: %v", err))
		return g.warnings
	}

	// Check that dependents have inputs for dependency outputs. Iterate in
	// declaration order so emitted warnings are stable across runs.
	for _, jobID := range g.graph.Order {
		node := g.graph.Nodes[jobID]
		deps := g.graph.GetDirectDependencies(node.JobID)
		declaredInputs := g.inputs[node.JobID]
		inputSet := make(map[string]bool)
		for _, in := range declaredInputs {
			inputSet[in] = true
		}

		// Check that callback declares inputs for dependency outputs
		for _, depJobID := range deps {
			depInfo := g.graph.Nodes[depJobID]
			for _, out := range g.outputs[depInfo.JobID] {
				if !inputSet[out] {
					g.warnings = append(g.warnings,
						fmt.Sprintf("Warning: %s depends on '%s' but doesn't declare input '%s'",
							node.DisplayName, depInfo.DisplayName, out))
				}
			}
		}
	}

	// Validate that all required inputs can be satisfied
	if err := g.validateRequiredInputs(); err != nil {
		g.warnings = append(g.warnings, fmt.Sprintf("ERROR: %v", err))
	}

	// Warn when builds are configured but no publish callback is present.
	// When a release is published, build artifacts (Docker images, Helm
	// charts, etc.) remain tagged with their RC versions unless the user
	// provides a publish workflow to retag them. This is the most common
	// gap: builds are defined, but the publish: callback is missing.
	if len(g.config.Builds) > 0 && g.config.Publish == nil {
		g.warnings = append(g.warnings,
			"Note: builds are configured but no publish: callback is defined. "+
				"When a release is published, artifact registries will still hold "+
				"the RC-tagged versions (e.g., v1.0.0-rc.2). Add a publish: workflow "+
				"to retag artifacts on release.")
	}

	// Warn when an input value looks like an expression the operator forgot to
	// wrap in ${{ }} (e.g. a bare vars.X or state.prod.sha). Such values are
	// emitted as dead literals; the operator likely intended passthrough.
	g.warnings = append(g.warnings, g.unwrappedExpressionWarnings()...)

	// Warn when gha_environment is configured but the deploys are external
	// reusable workflows. GitHub Actions forbids a job-level environment: key on
	// a reusable-workflow caller job (jobs.<id>.uses), so cascade cannot wire the
	// GitHub Environment protection rules onto the caller. cascade still passes
	// the environment name via the with: environment input; the protection rules
	// must be declared on the internal job inside the reusable workflow itself.
	g.warnings = append(g.warnings, g.externalDeployEnvironmentWarnings()...)

	// Warn on the declared-input hazards #706 leaves visible: a callback that
	// opts into dry-run emulation its callee cannot receive, and a rollback
	// lane that cannot pass its target SHA.
	g.warnings = append(g.warnings, g.dryRunOptInWithoutDeclaredInputWarnings()...)
	g.warnings = append(g.warnings, g.rollbackLaneWithoutDeclaredShaWarnings()...)

	return g.warnings
}

// externalDeployEnvironmentWarnings returns a warning when gha_environment is
// configured for any environment while one or more deploys are external
// reusable workflows. GitHub Actions forbids a job-level environment: key on a
// reusable-workflow caller job, so cascade cannot apply GitHub Environment
// protection to those deploys from the caller side. The environment name is
// still passed via the with: environment input; the protection must be declared
// inside the reusable workflow's own job.
func (g *Generator) externalDeployEnvironmentWarnings() []string {
	if !anyEnvHasGHAConfig(g.config) {
		return nil
	}

	externalDeploys := make([]string, 0, len(g.config.Deploys))
	for _, d := range g.config.Deploys {
		externalDeploys = append(externalDeploys, d.Name)
	}
	if len(externalDeploys) == 0 {
		return nil
	}

	return []string{fmt.Sprintf(
		"Note: gha_environment is configured but deploy(s) %s use an external "+
			"reusable workflow. GitHub Actions disallows a job-level environment: key "+
			"on a reusable-workflow caller job, so cascade cannot apply GitHub "+
			"Environment protection from the caller. cascade passes the environment "+
			"name as the reusable workflow's 'environment' input; declare "+
			"environment: on the job inside your reusable workflow to enforce "+
			"protection rules.",
		strings.Join(externalDeploys, ", "))}
}

// dryRunOptInWithoutDeclaredInputWarnings returns a warning for each callback
// that opts into dry-run emulation (supports_dry_run) while its local
// workflow does not declare the dry_run input (#706). The dry_run passthrough
// threads only declared inputs - GitHub rejects an undeclared one - so such a
// callback never receives the signal: a dry-run dispatch runs it exactly like
// a real one (orchestrate does not skip callbacks on dry runs, and promote
// deliberately keeps a supports_dry_run deploy job running through one).
// Cross-repo callees are skipped: the standard contract assumes they declare
// dry_run, and their workflows cannot be read locally.
func (g *Generator) dryRunOptInWithoutDeclaredInputWarnings() []string {
	var warnings []string
	if g.config.Validate != nil && g.config.Validate.DryRunSupported() &&
		!g.jobHasInput("validate", "dry_run") {
		warnings = append(warnings, fmt.Sprintf(
			"Warning: validate sets supports_dry_run: true but its workflow %s does not declare a dry_run input, so the callback cannot receive the dry-run signal and a dry-run dispatch runs it exactly like a real one; declare dry_run in the workflow or drop supports_dry_run",
			g.config.Validate.Workflow))
	}
	for i := range g.config.Deploys {
		d := &g.config.Deploys[i]
		if !d.SupportsDryRun {
			continue
		}
		if g.jobHasInput(config.JobID(config.CallbackTypeDeploy, d.Name), "dry_run") {
			continue
		}
		warnings = append(warnings, fmt.Sprintf(
			"Warning: deploy %s sets supports_dry_run: true but its workflow %s does not declare a dry_run input, so the callback cannot receive the dry-run signal and a dry-run dispatch runs it exactly like a real one; declare dry_run in the workflow or drop supports_dry_run",
			d.Name, d.Workflow))
	}
	return warnings
}

// rollbackLaneWithoutDeclaredShaWarnings returns a warning for each deploy
// callback whose local workflow does not declare the sha input while a
// rollback lane will call it (#706). The rollback with: blocks gate on the
// callee's declared inputs, so a callee that does not declare sha cannot
// receive the rollback target SHA: the promote rollback jobs and the
// standalone rollback workflow re-invoke it with the environment alone, and
// the callee redeploys whatever ref its own logic resolves. Cross-repo
// callees are skipped: the standard contract assumes they declare sha, and
// their workflows cannot be read locally. An external-block deploy that
// references a workflow living in the primary repo gets a promote rollback
// job, so the same hazard applies to it.
func (g *Generator) rollbackLaneWithoutDeclaredShaWarnings() []string {
	// Rollback jobs emit only when at least one environment is configured
	// (promote's rollback jobs need one; the standalone rollback workflow
	// additionally needs two, by which point the promote jobs already call
	// every deploy). With no environments there is no rollback call to starve
	// of the target SHA.
	if len(g.config.Environments) == 0 {
		return nil
	}
	var warnings []string
	for i := range g.config.Deploys {
		d := &g.config.Deploys[i]
		if config.IsExternalWorkflow(d.Workflow) {
			continue
		}
		if declaredCallbackInputs(g.baseDir, config.CallbackTypeDeploy, d.Workflow, d.Inputs, d.SupportsDryRun)["sha"] {
			continue
		}
		warnings = append(warnings, rollbackShaHazardWarning("deploy "+d.Name, d.Workflow))
	}
	for _, ext := range g.config.External {
		for _, d := range ext.Deploys {
			if config.IsExternalWorkflow(d.Workflow) {
				continue
			}
			if declaredCallbackInputs(g.baseDir, config.CallbackTypeDeploy, d.Workflow, nil, false)["sha"] {
				continue
			}
			warnings = append(warnings, rollbackShaHazardWarning("deploy "+d.Name, d.Workflow))
		}
	}
	return warnings
}

// rollbackShaHazardWarning is the shared message for a rollback-lane callee
// that cannot receive the rollback target SHA.
func rollbackShaHazardWarning(callback, workflow string) string {
	return fmt.Sprintf(
		"Warning: %s's workflow %s does not declare a sha input, so the rollback lanes (promote's rollback jobs and the standalone rollback workflow) cannot pass the rollback target SHA and the callback redeploys its own default ref; declare sha in the workflow to key rollbacks on the resolved target",
		callback, workflow)
}

// unwrappedExpressionWarnings scans all callback inputs/env_inputs for literal
// values that resemble an unwrapped expression (bare context.path) and returns
// a warning for each, so operators catch a forgotten ${{ }} wrapper.
func (g *Generator) unwrappedExpressionWarnings() []string {
	var warnings []string
	check := func(callback string, inputs map[string]interface{}, envInputs map[string]map[string]interface{}) {
		report := func(key string, v interface{}) {
			if s, ok := v.(string); ok && looksLikeUnwrappedExpression(s) {
				warnings = append(warnings, fmt.Sprintf(
					"Warning: %s input %q value %q looks like an expression missing its ${{ }} wrapper; "+
						"it will be emitted as a literal. Wrap it as ${{ %s }} for passthrough.",
					callback, key, s, strings.TrimSpace(s)))
			}
		}
		for k, v := range inputs {
			report(k, v)
		}
		for _, env := range envInputs {
			for k, v := range env {
				report(k, v)
			}
		}
	}
	for i := range g.config.Builds {
		check("build "+g.config.Builds[i].Name, g.config.Builds[i].Inputs, g.config.Builds[i].EnvInputs)
	}
	for i := range g.config.Deploys {
		check("deploy "+g.config.Deploys[i].Name, g.config.Deploys[i].Inputs, g.config.Deploys[i].EnvInputs)
	}
	if g.config.Validate != nil {
		check("validate", g.config.Validate.Inputs, g.config.Validate.EnvInputs)
	}
	return warnings
}

// validateRequiredInputs checks that all required workflow inputs can be provided:
// by the generator's standard wiring, by a dependency's outputs, or by a
// manifest-wired operator input the generator actually threads to the callback.
func (g *Generator) validateRequiredInputs() error {
	var errors []string

	// Iterate in declaration order so the validation error list is stable.
	for _, jobID := range g.graph.Order {
		node := g.graph.Nodes[jobID]
		requiredInputs := g.requiredInputs[node.JobID]
		if len(requiredInputs) == 0 {
			continue
		}

		// Collect all available inputs for this callback
		availableInputs := make(map[string]string) // input name -> source description

		// Standard inputs: counted from the exact with: lines writeWithInputs
		// emits (standardWithInputLines), so the validator can never disagree
		// with emission (#684). That covers, per callback: the environment
		// contract input only when environments are configured and the
		// callback declares it (a zero-environment release-only manifest emits
		// no environment line, so a callback requiring environment now fails
		// generation instead of generating a call GitHub rejects at dispatch;
		// with environments configured the line is declared-gated, which a
		// required environment satisfies by definition); sha, the dry_run
		// passthrough, declared dispatch_inputs, and declared outputs of
		// direct dependencies only when the callback declares them (a required
		// input is necessarily declared, so the declared-gated lines cover
		// exactly the required surface); and each declared matrix dimension,
		// threaded as ${{ matrix.<key> }} -- safe to count because the hotfix
		// build job fans out on the same matrix and threads the same dimension
		// (#683), so admitting the manifest cannot break the hotfix dispatch.
		standardLines := g.standardWithInputLines(node)
		for _, line := range standardLines {
			if name, ok := withLineInputName(line); ok {
				availableInputs[name] = "generator (standard)"
			}
		}

		// Manifest-wired operator inputs the generator actually threads to this
		// callback through operatorInputLines count as providable: a callback that
		// requires an input the manifest passes under its inputs: would otherwise
		// fail generation even though the with: block carries it. Compute them
		// through the same call writeWithInputs makes, with the same skip set of
		// standard-input lines, so only declared inputs whose values really render
		// are counted -- nothing the generator does not emit. A value that fails to
		// render (an unresolvable state reference) counts for nothing here; the
		// input is not emitted, and the existing error below still fails it with
		// the unchanged message.
		operatorLines, err := g.operatorInputLines(node, seen(standardLines))
		if err == nil {
			manifestInputs := g.callbackInputs(node)
			// A manifest input whose value references the matrix context counts
			// only when the build declares a matrix: with one declared, both
			// surfaces fan out on the same dimensions and thread the value per
			// leg (the hotfix lane since #683), exactly as orchestrate always
			// has, so counting it admits nothing either surface drops. Without
			// one, the hotfix lane leaves the value out (there is no matrix
			// context at run time to resolve it, hotfixBuildOperatorInputLines),
			// so counting it would admit a manifest whose hotfix build dispatch
			// then fails at run time for a required input its with: block never
			// carries, and it stays excluded exactly as before (#684). The
			// exclusion applies the hotfix lane's referencesMatrixContext test,
			// so a plain literal that merely contains the text
			// (ci/matrix.yaml, matrix.build) still counts.
			noMatrix := g.callbackBuildMatrix(node) == nil
			for name := range seen(operatorLines) {
				if v, ok := manifestInputs[name]; ok {
					if s, ok := v.(string); ok && noMatrix && referencesMatrixContext(s) {
						continue
					}
					// A `needs.<job>.*` reference other than `needs.context.*`
					// does not count either, mirroring the hotfix lane's drop of
					// the same references (hotfixBuildOperatorInputLines): the
					// hotfix build job's only need is `context`, so counting one
					// as providable would admit a manifest whose hotfix build
					// dispatch then fails at run time for a required input its
					// with: block never carries. The same
					// referencesNeedsContextExcept test applies, so a plain
					// literal that merely contains the text (needs.setup) still
					// counts and threads.
					if s, ok := v.(string); ok && referencesNeedsContextExcept(s, "context") {
						continue
					}
				}
				if _, ok := availableInputs[name]; !ok {
					availableInputs[name] = "manifest input"
				}
			}
		}

		// Check each required input
		for _, required := range requiredInputs {
			if _, ok := availableInputs[required]; !ok {
				errors = append(errors,
					fmt.Sprintf("%s requires input '%s' but it cannot be provided (not a standard input and no dependency outputs it)",
						node.DisplayName, required))
			}
		}
	}

	if len(errors) > 0 {
		return fmt.Errorf("required input validation failed:\n  - %s", strings.Join(errors, "\n  - "))
	}
	return nil
}

func (g *Generator) discoverOutputsAndInputs() error {
	// Discover from all callbacks
	// Use job ID as key to avoid collisions when builds and deploys share names
	allCallbacks := []struct {
		jobID    string
		name     string
		cbType   string
		workflow string
		inputs   map[string]interface{}
		dryRun   bool
	}{}

	if g.config.Validate != nil {
		allCallbacks = append(allCallbacks, struct {
			jobID    string
			name     string
			cbType   string
			workflow string
			inputs   map[string]interface{}
			dryRun   bool
		}{"validate", "validate", config.CallbackTypeValidate, g.config.Validate.Workflow, g.config.Validate.Inputs, g.config.Validate.DryRunSupported()})
	}
	for _, b := range g.config.Builds {
		jobID := config.JobID(config.CallbackTypeBuild, b.Name)
		allCallbacks = append(allCallbacks, struct {
			jobID    string
			name     string
			cbType   string
			workflow string
			inputs   map[string]interface{}
			dryRun   bool
		}{jobID, b.Name, config.CallbackTypeBuild, b.Workflow, b.Inputs, false})
	}
	for _, d := range g.config.Deploys {
		jobID := config.JobID(config.CallbackTypeDeploy, d.Name)
		allCallbacks = append(allCallbacks, struct {
			jobID    string
			name     string
			cbType   string
			workflow string
			inputs   map[string]interface{}
			dryRun   bool
		}{jobID, d.Name, config.CallbackTypeDeploy, d.Workflow, d.Inputs, d.SupportsDryRun})
	}

	for _, cb := range allCallbacks {
		// Cross-repo callbacks reference a reusable workflow in another
		// repository (org/repo/.github/workflows/file.yaml@ref). That file does
		// not exist on local disk, so we cannot parse it to discover its inputs
		// and outputs. Seed the callback's contract surface instead of doing a
		// local read that would always fail on the literal "@ref" path.
		if config.IsExternalWorkflow(cb.workflow) {
			g.inputs[cb.jobID] = crossRepoInputs(cb.cbType, cb.inputs, cb.dryRun)
			g.outputs[cb.jobID] = crossRepoOutputs(cb.cbType)
			// The framework always provides environment/sha/dry_run, so a
			// cross-repo callback has no required input cascade cannot satisfy
			// from its own knowledge. Leave required empty rather than guessing.
			g.requiredInputs[cb.jobID] = nil
			continue
		}

		// Read the stub from the normalized location so a bare filename
		// (build.yaml) resolves to .github/workflows/build.yaml, which is where
		// GitHub requires local reusable workflows to live and where the emitted
		// uses: reference points.
		path := filepath.Join(g.baseDir, normalizeWorkflowPath(cb.workflow))
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("reading workflow %s: %w", cb.workflow, err)
		}

		outputs, err := ParseWorkflowOutputs(data)
		if err != nil {
			return fmt.Errorf("parsing outputs from %s: %w", cb.workflow, err)
		}
		g.outputs[cb.jobID] = outputs

		inputs, err := ParseWorkflowInputs(data)
		if err != nil {
			return fmt.Errorf("parsing inputs from %s: %w", cb.workflow, err)
		}
		g.inputs[cb.jobID] = inputs

		requiredInputs, err := ParseWorkflowRequiredInputs(data)
		if err != nil {
			return fmt.Errorf("parsing required inputs from %s: %w", cb.workflow, err)
		}
		g.requiredInputs[cb.jobID] = requiredInputs
	}

	return nil
}

// crossRepoInputs returns the set of input names a cross-repo callback is
// assumed to declare. Because the external workflow is in another repository and
// cannot be parsed locally, this falls back to the callback contract: every
// validate/build/deploy callback declares the standard environment and sha
// inputs, plus any inputs the operator wired explicitly in the manifest
// (inputs:/env_inputs:). dry_run is assumed only when the callback opts in with
// supports_dry_run: it is the one standard input a callee may leave out, and
// GitHub rejects the whole run at startup when a call passes an input the
// callee does not declare, so a cross-repo callee gets it only on the
// manifest's word. `cascade lint --check-callees` reads the callee to
// confirm. Returning these makes writeWithInputs emit the standard with: wiring
// (environment, sha, and the dry_run passthrough, each gated on this declared
// set) for the caller job. Names are de-duplicated; order is not significant to
// callers.
// CrossRepoInputs exports crossRepoInputs for `cascade lint --check-callees`,
// so the check compares a cross-repo callee against exactly the inputs the
// generator passes it.
func CrossRepoInputs(callbackType string, operatorInputs map[string]interface{}, supportsDryRun bool) []string {
	return crossRepoInputs(callbackType, operatorInputs, supportsDryRun)
}

func crossRepoInputs(callbackType string, operatorInputs map[string]interface{}, supportsDryRun bool) []string {
	// Standard callback-contract inputs (see docs callback-contract.md).
	names := []string{"environment", "sha"}
	seen := map[string]struct{}{"environment": {}, "sha": {}}
	if supportsDryRun {
		names = append(names, "dry_run")
		seen["dry_run"] = struct{}{}
	}

	// Operator-declared manifest inputs are passed through by writeWithInputs
	// only when the callback declares them, so surface them here too.
	for name := range operatorInputs {
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	_ = callbackType // reserved for future per-type input differences
	return names
}

// crossRepoOutputs returns the output names a cross-repo callback is assumed to
// declare. Build callbacks follow the contract's recommended artifact_id output
// (captured to state and forwarded to dependents), which matches what the
// example fleet's external build callbacks expose. Validate and deploy callbacks
// declare no standard outputs, so none are assumed.
func crossRepoOutputs(callbackType string) []string {
	if callbackType == config.CallbackTypeBuild {
		return []string{"artifact_id"}
	}
	return nil
}

func (g *Generator) writeHeader(sb *strings.Builder) {
	sb.WriteString(GeneratedFileMarker + "\n")
	fmt.Fprintf(sb, "# Regenerate with: cascade generate-workflow --config %s\n\n", g.getManifestFilePath())
}

func (g *Generator) writeWorkflowTriggers(sb *strings.Builder) {
	if g.componentName != "" {
		fmt.Fprintf(sb, "name: Orchestrate CI/CD (%s)\n\n", g.componentName)
	} else {
		sb.WriteString("name: Orchestrate CI/CD\n\n")
	}
	sb.WriteString("on:\n")

	// release_trigger: dispatch drops the push: trigger so orchestrate runs only
	// on workflow_dispatch. A maintainer-owned gate then decides when a release
	// candidate is cut, instead of every trunk merge producing one. Default
	// (push) keeps the trunk-push trigger and its paths filter.
	if !g.config.OrchestrateDispatchOnly() {
		sb.WriteString("  push:\n")
		fmt.Fprintf(sb, "    branches: [%s]\n", g.config.TrunkBranch)

		// Add a paths filter derived from the configured triggers so
		// orchestration does not run when no relevant files changed. GitHub
		// evaluates the filter in order (last-match-wins), so the patterns are
		// emitted in manifest order; a negation-only list becomes paths-ignore
		// (a paths filter needs at least one non-"!" entry). See
		// OrchestratePathsFilter for how multiple callback lists are unioned
		// without letting one callback's exclusion suppress a sibling's build.
		filter := g.config.OrchestratePathsFilter()
		if len(filter.Patterns) > 0 {
			if filter.Ignore {
				sb.WriteString("    paths-ignore:\n")
			} else {
				sb.WriteString("    paths:\n")
			}
			for _, pattern := range filter.Patterns {
				// yamlSingleQuote keeps an apostrophe-carrying glob from
				// terminating the emitted single-quoted scalar; validation
				// rejects the one thing quoting cannot carry (a line break).
				fmt.Fprintf(sb, "      - %s\n", yamlSingleQuote(pattern))
			}
		}
	}

	sb.WriteString("  workflow_dispatch:\n")
	sb.WriteString("    inputs:\n")

	// Only add environment input if there are environments
	// For no-environment setup, builds go directly to pre-release
	if len(g.config.Environments) > 0 {
		sb.WriteString("      environment:\n")
		sb.WriteString("        description: 'Target environment'\n")
		sb.WriteString("        type: choice\n")
		sb.WriteString("        options:\n")
		for _, env := range g.config.EnvironmentNames() {
			fmt.Fprintf(sb, "          - %s\n", env)
		}
		fmt.Fprintf(sb, "        default: '%s'\n", g.config.Environments[0].Name)
	}
	sb.WriteString("      dry_run:\n")
	sb.WriteString("        description: 'Dry run mode'\n")
	sb.WriteString("        type: boolean\n")
	sb.WriteString("        default: false\n")

	// Emit operator-defined dispatch_inputs (sorted for determinism).
	if len(g.config.DispatchInputs) > 0 {
		names := make([]string, 0, len(g.config.DispatchInputs))
		for name := range g.config.DispatchInputs {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			di := g.config.DispatchInputs[name]
			fmt.Fprintf(sb, "      %s:\n", name)
			if di.Description != "" {
				fmt.Fprintf(sb, "        description: %q\n", di.Description)
			}
			inputType := di.Type
			if inputType == "" {
				inputType = config.DispatchInputTypeString
			}
			fmt.Fprintf(sb, "        type: %s\n", inputType)
			if inputType == config.DispatchInputTypeChoice && len(di.Options) > 0 {
				sb.WriteString("        options:\n")
				for _, opt := range di.Options {
					fmt.Fprintf(sb, "          - %s\n", opt)
				}
			}
			if di.Default != nil {
				fmt.Fprintf(sb, "        default: %s\n", yamlSingleQuote(fmt.Sprintf("%v", di.Default)))
			}
			if di.IsRequired() {
				sb.WriteString("        required: true\n")
			}
		}
	}

	// Emit extra triggers when configured.
	if et := g.config.ExtraTriggers; et != nil {
		g.writeExtraTriggers(sb, et)
	}

	sb.WriteString("\n")
}

// writeExtraTriggers appends non-push trigger entries to the on: block.
func (g *Generator) writeExtraTriggers(sb *strings.Builder, et *config.ExtraTriggers) {
	if len(et.Schedule) > 0 {
		sb.WriteString("  schedule:\n")
		for _, s := range et.Schedule {
			fmt.Fprintf(sb, "    - cron: '%s'\n", s.Cron)
		}
	}

	if rd := et.RepositoryDispatch; rd != nil {
		sb.WriteString("  repository_dispatch:\n")
		if len(rd.Types) > 0 {
			sb.WriteString("    types:\n")
			for _, t := range rd.Types {
				fmt.Fprintf(sb, "      - %s\n", t)
			}
		}
	}

	if wr := et.WorkflowRun; wr != nil {
		sb.WriteString("  workflow_run:\n")
		if len(wr.Workflows) > 0 {
			sb.WriteString("    workflows:\n")
			for _, w := range wr.Workflows {
				// Workflow display names are arbitrary prose (an apostrophe is
				// entirely plausible), so escape rather than splice raw;
				// validation rejects line breaks, the one unquotable shape.
				fmt.Fprintf(sb, "      - %s\n", yamlSingleQuote(w))
			}
		}
		if len(wr.Types) > 0 {
			sb.WriteString("    types:\n")
			for _, t := range wr.Types {
				fmt.Fprintf(sb, "      - %s\n", t)
			}
		}
	}

	if et.MergeGroup != nil {
		sb.WriteString("  merge_group:\n")
	}
}

// writeConcurrency emits a top-level concurrency: block. Two rapid pushes to
// trunk used to fire concurrent orchestrate runs, which raced on state writes
// and produced duplicate RC tags + non-fast-forward push failures (#92).
// Default: cancel an older in-progress run when a newer push lands. Override via
// config.concurrency.
//
// Orchestrate is the one cascade workflow that may cancel mid-write, and the
// reason is idempotence, NOT that a cancelled write is somehow repaired. Nothing
// repairs it: a cancelled run does not resume, and the Contents API 409
// read-modify-write retry in internal/statewrite protects against a racing
// SIBLING writer, never against this run being killed. What makes cancelling
// safe here is that the lane is keyed per ref, so the run that supersedes this
// one recomputes and rewrites the same per-ref state from the newer commit. The
// cancelled write is redone, not lost.
//
// That does not generalize. Promote, rollback, release and external-update each
// carry a DISTINCT payload (a specific env, version, tag, or downstream
// manifest), so no superseding run redoes their work and a mid-write cancel
// loses it permanently. They pin cancel-in-progress: false for that reason.
//
// An operator-supplied concurrency.group is namespaced into the orchestrate lane
// rather than emitted bare: emitted bare it would be byte-identical to the group
// on promote, rollback, release and external-update, and a group shared across
// workflows cancels all-but-the-latest PENDING run repo-wide.
func (g *Generator) writeConcurrency(sb *strings.Builder) {
	sb.WriteString("concurrency:\n")

	// Component mode: ResolveComponent already derived an orchestrate-namespaced,
	// per-component group (ComponentConcurrencyGroup) into the resolved config,
	// and validateComponents rejects a manifest-global group outright when
	// components are declared. The group is therefore already namespaced and must
	// be emitted verbatim; composing again would double-apply the namespace.
	group := g.config.GetConcurrencyGroup()
	if g.componentName == "" {
		group = config.WorkflowConcurrencyGroup(g.config.Concurrency, "orchestrate", group)
	}

	fmt.Fprintf(sb, "  group: %s\n", group)
	fmt.Fprintf(sb, "  cancel-in-progress: %t\n", g.config.GetConcurrencyCancelInProgress())
	sb.WriteString("\n")
}

func (g *Generator) writePermissions(sb *strings.Builder) {
	// Default to a least-privilege top-level block: reads only. Write scopes are
	// pushed down to the single job that needs them (the finalize job carries
	// contents: write, plus deployments: write when the GitHub Deployments API is
	// enabled). Callback scopes (e.g. id-token: write for OIDC) are scoped to
	// their own caller job via writeCallbackPermissions.
	base := [][2]string{
		{"contents", "read"},
		{"actions", "read"},
	}
	writeTopLevelPermissions(sb, base)
}

func (g *Generator) writeJobs(sb *strings.Builder) error {
	sb.WriteString("jobs:\n")
	g.writeSetupJob(sb)

	// Write callback jobs in topological order
	sorted, _ := g.graph.TopologicalSort()
	for _, jobID := range sorted {
		info := g.graph.Nodes[jobID]
		var err error
		switch info.Type {
		case config.CallbackTypeValidate:
			err = g.writeCallbackJob(sb, info, g.config.Validate.Workflow)
		case config.CallbackTypeBuild:
			for _, b := range g.config.Builds {
				if b.Name == info.Name {
					err = g.writeCallbackJob(sb, info, b.Workflow)
					break
				}
			}
		case config.CallbackTypeDeploy:
			for _, d := range g.config.Deploys {
				if d.Name == info.Name {
					err = g.writeCallbackJob(sb, info, d.Workflow)
					break
				}
			}
		}
		if err != nil {
			return err
		}
	}

	// A custom changelog is a reusable workflow and must run as its own
	// job-level `uses:` call (it cannot be a step). Emit it before finalize so
	// finalize can consume its output via needs.changelog.outputs.changelog.
	if g.changelogJobEnabled() {
		g.writeChangelogJob(sb)
	}

	g.writeFinalizeJob(sb, sorted)
	return nil
}

// changelogJobEnabled reports whether a dedicated custom-changelog job should be
// emitted. This mirrors the condition under which the finalize job would
// otherwise produce a changelog: release and changelog enabled, with a custom
// reusable workflow configured.
func (g *Generator) changelogJobEnabled() bool {
	return g.config.ReleaseEnabled() && g.config.ChangelogEnabled() && g.config.HasCustomChangelog()
}

func (g *Generator) writeSetupJob(sb *strings.Builder) {
	sb.WriteString("  setup:\n")
	fmt.Fprintf(sb, "    name: %s\n", SetupJobName)
	sb.WriteString("    runs-on: ubuntu-latest\n")
	g.writeOwnedTimeout(sb, "    ")
	sb.WriteString("    outputs:\n")

	// All outputs come from the CLI setup command. Output keys are normalized to
	// underscores via OutputKey: GitHub Actions parses a hyphen in an expression
	// as subtraction, so a hyphenated key would never match the consuming if:.
	for _, b := range g.config.Builds {
		key := config.OutputKey(b.Name)
		fmt.Fprintf(sb, "      run_build_%s: ${{ steps.setup.outputs.run_build_%s }}\n", key, key)
	}
	for _, d := range g.config.Deploys {
		key := config.OutputKey(d.Name)
		fmt.Fprintf(sb, "      run_deploy_%s: ${{ steps.setup.outputs.run_deploy_%s }}\n", key, key)
	}
	sb.WriteString("      head_sha: ${{ steps.setup.outputs.head_sha }}\n")
	sb.WriteString("      version: ${{ steps.setup.outputs.version }}\n")
	sb.WriteString("      previous_tag: ${{ steps.setup.outputs.previous_tag }}\n")
	sb.WriteString("      changelog_base_sha: ${{ steps.setup.outputs.changelog_base_sha }}\n")

	// Per-deployable base SHAs for callbacks that need them. Keys are normalized
	// to underscores via OutputKey for the same GitHub Actions expression reason.
	for _, b := range g.config.Builds {
		key := config.OutputKey(b.Name)
		fmt.Fprintf(sb, "      base_build_%s: ${{ steps.setup.outputs.base_build_%s }}\n", key, key)
	}
	for _, d := range g.config.Deploys {
		key := config.OutputKey(d.Name)
		fmt.Fprintf(sb, "      base_deploy_%s: ${{ steps.setup.outputs.base_deploy_%s }}\n", key, key)
	}

	sb.WriteString("    steps:\n")
	writeMintSteps(sb, g.config, "      ", seamRelease)
	writeActionStep(sb, g.config, "      ", actionCheckout)
	sb.WriteString("        with:\n")
	sb.WriteString("          fetch-depth: 0\n")

	// Setup CLI
	writeSetupCLIStep(sb, setupCLIStep{
		installMode:        g.installMode,
		ref:                g.getCLIRef(),
		version:            g.config.GetCLIVersion(),
		source:             g.config.GetCLISource(),
		token:              g.getReleaseTokenRef(),
		tokenBeforeVersion: true,
	})

	// Single CLI call does all setup work
	sb.WriteString("      - name: Run Setup\n")
	sb.WriteString("        id: setup\n")

	// For no-environment setup, don't pass environment at all
	if len(g.config.Environments) > 0 {
		sb.WriteString("        env:\n")
		fmt.Fprintf(sb, "          ENVIRONMENT: ${{ github.event.inputs.environment || '%s' }}\n", g.config.Environments[0].Name)
		sb.WriteString("        run: |\n")
		sb.WriteString("          cascade orchestrate setup \\\n")
		sb.WriteString("            --environment \"$ENVIRONMENT\" \\\n")
	} else {
		sb.WriteString("        run: |\n")
		sb.WriteString("          cascade orchestrate setup \\\n")
	}
	fmt.Fprintf(sb, "            --config %s \\\n", g.getManifestFilePath())
	// A per-component orchestrate workflow scopes version derivation to its own
	// component (path-scoped commits, strict tag namespace) by passing --component.
	// The single-component workflow emits no --component line, so its output stays
	// byte-identical.
	if g.componentName != "" {
		fmt.Fprintf(sb, "            --component %s \\\n", g.componentName)
	}
	sb.WriteString("            --gha-output\n")

	sb.WriteString("\n")
}

// writeSecretsBlock writes the secrets configuration for a reusable-workflow job
// call. This function always writes a trailing blank line so callers do not need
// to manage job-boundary spacing themselves; in the no-op (nil/unset) case a
// single blank line is still written to preserve correct YAML job separation.
//
// secrets: inherit is opt-in, never the default: a callback with no secrets
// config emits no secrets block at all, so the called workflow receives only the
// secrets it explicitly declares (least privilege).
//
// Behavior by value of s:
//   - nil (unset): emit no secrets block; write one blank line for job separation.
//   - s.Inherit == true (explicit opt-in): emit "    secrets: inherit\n\n".
//   - len(s.Map) > 0: emit the per-entry mapping form
//     "    secrets:\n      CALLED_NAME: ${{ secrets.CALLER_NAME }}\n...".
//   - inherit:false with no map: treated as unset (no secrets block).
func writeSecretsBlock(sb *strings.Builder, s *config.SecretsConfig) {
	if s == nil || (!s.Inherit && len(s.Map) == 0) {
		sb.WriteString("\n")
		return
	}
	if s.Inherit {
		sb.WriteString("    secrets: inherit\n\n")
		return
	}
	sb.WriteString("    secrets:\n")
	keys := make([]string, 0, len(s.Map))
	for k := range s.Map {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(sb, "      %s: ${{ secrets.%s }}\n", k, s.Map[k])
	}
	sb.WriteString("\n")
}

func (g *Generator) writeCallbackJob(sb *strings.Builder, info CallbackInfo, workflow string) error {
	// For reusable-workflow callbacks that declare passthrough artifact downloads,
	// emit a cascade-owned pre-job that fetches the artifacts before the callback
	// runs. The pre-job depends on the same upstream jobs as the callback itself so
	// it can start as soon as the producers finish.
	downloadPreJobID := ""
	if info.PassthroughArtifact != nil && len(info.PassthroughArtifact.Downloads) > 0 {
		downloadPreJobID = fmt.Sprintf("%s-download", info.JobID)
		g.writePassthroughDownloadJob(sb, info, downloadPreJobID)
	}

	fmt.Fprintf(sb, "  %s:\n", info.JobID)
	fmt.Fprintf(sb, "    name: %s\n", info.DisplayName)

	// needs: always includes setup, plus hard dependencies (already stored as job
	// IDs). optional_depends_on adds ordering-only edges: they go into needs: so
	// this job waits for them, but they are excluded from the if: skip-gate below
	// (#18) so a skipped optional dep does not skip this job.
	//
	// A hard dependency that declares retries also needs its retry shim job IDs
	// appended here: the if: gate below (via effectiveDepSuccessGate /
	// retrySucceededCond) reads needs.<dep>-retry-N.result to judge the
	// dependency's effective (ladder-wide) result, and GitHub Actions can only
	// resolve a needs.<job> reference for a job actually listed in needs:. A
	// shim missing from needs: is both an actionlint parse error and, were it
	// somehow accepted, an always-empty read at runtime, so a retry-rescued
	// dependency would never unblock this job.
	hardDeps := g.graph.GetDirectDependencies(info.JobID)
	needs := []string{"setup"}
	for _, dep := range hardDeps {
		needs = append(needs, dep)
		needs = append(needs, retryShimJobIDs(dep, g.graph.Nodes[dep].Retries)...)
	}
	needs = append(needs, g.graph.GetOptionalDependencies(info.JobID)...)
	// When a pre-download job was emitted, make the callback depend on it so the
	// downloaded artifacts are available in the runner's workspace.
	if downloadPreJobID != "" {
		needs = append(needs, downloadPreJobID)
	}
	fmt.Fprintf(sb, "    needs: [%s]\n", strings.Join(needs, ", "))

	// if: condition based on run_policy. Optional deps are intentionally not
	// passed here; they sequence the job without gating it.
	g.writeIfCondition(sb, info, needs)

	// timeout-minutes is forbidden on a reusable-workflow caller job
	// (jobs.<id>.uses): GitHub rejects the workflow at parse time. Every callback
	// is now a reusable-workflow call, so the timeout must live inside the called
	// workflow and nothing is emitted here.

	// strategy: emitted only for build callbacks that declare matrix:
	if info.Matrix != nil && len(info.Matrix.Dimensions) > 0 {
		writeStrategyBlock(sb, info.Matrix)
	}

	// environment: GitHub Actions forbids a job-level environment: key on a
	// reusable-workflow caller job (one that uses jobs.<id>.uses). Every deploy is
	// now a reusable-workflow call, so cascade does not emit a job-level
	// environment: here; the environment name is threaded via the with:
	// environment input instead, and GitHub Environment protection (required
	// reviewers, wait timers, deployment branch policy, scoped secrets) must be
	// declared inside the reusable workflow's own job.

	// continue-on-error is intentionally never emitted. GitHub Actions forbids
	// continue-on-error on a reusable-workflow caller job (jobs.<id>.uses), and
	// every callback is such a job, so a workflow carrying it is rejected at
	// parse. on_failure: continue is therefore rejected at config validation
	// (validateCallbackPolicy); OnFailure only ever reaches here as abort.

	// permissions: is allowed on a reusable-workflow caller job. Render the
	// callback's configured scopes so the GITHUB_TOKEN is least-privilege per
	// callback and OIDC (id-token: write) / provenance (attestations: write) work.
	writeCallbackPermissions(sb, "    ", info.Permissions)

	// Every callback is emitted as a jobs.<id>.uses reusable-workflow call.
	fmt.Fprintf(sb, "    uses: %s\n", normalizeWorkflowPath(workflow))

	// with: pass outputs from dependencies
	if err := g.writeWithInputs(sb, info); err != nil {
		return err
	}

	writeSecretsBlock(sb, info.Secrets)

	// Generate retry jobs if retries > 0
	for i := 1; i <= info.Retries; i++ {
		if err := g.writeRetryJob(sb, info, workflow, i); err != nil {
			return err
		}
	}

	// For reusable-workflow callbacks that declare a passthrough artifact upload,
	// emit a cascade-owned post-job that uploads the artifact after the callback
	// completes.
	if info.PassthroughArtifact != nil && info.PassthroughArtifact.Upload != "" {
		g.writePassthroughUploadJob(sb, info)
	}
	return nil
}

// writeStrategyBlock emits the GHA strategy: block for a build matrix, shared
// by the orchestrate and hotfix generators so a build fans out identically on
// either surface. max-parallel is omitted when 0 (GHA default). fail-fast is
// emitted only when explicitly set (non-nil pointer).
func writeStrategyBlock(sb *strings.Builder, m *config.MatrixConfig) {
	sb.WriteString("    strategy:\n")
	sb.WriteString("      matrix:\n")

	// Emit dimensions in sorted order for deterministic output
	keys := make([]string, 0, len(m.Dimensions))
	for k := range m.Dimensions {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		vals := m.Dimensions[k]
		valsJSON := "["
		for i, v := range vals {
			if i > 0 {
				valsJSON += ", "
			}
			valsJSON += fmt.Sprintf("%q", v)
		}
		valsJSON += "]"
		fmt.Fprintf(sb, "        %s: %s\n", k, valsJSON)
	}

	if m.MaxParallel > 0 {
		fmt.Fprintf(sb, "      max-parallel: %d\n", m.MaxParallel)
	}
	if m.FailFast != nil {
		fmt.Fprintf(sb, "      fail-fast: %t\n", *m.FailFast)
	}
}

func (g *Generator) writeIfCondition(sb *strings.Builder, info CallbackInfo, needs []string) {
	var conditions []string
	// dependsOnRetriedJob records that a gated dependency declares retries, so its
	// effective-result clause references retry shims. When it does, the if: must
	// carry a status-check function: GitHub otherwise applies its implicit
	// needs-success gate and skips this job the moment the base dependency fails,
	// before the effective-result OR can rescue it via a shim. Only the default
	// run_policy needs this here; the always/force branches already emit always().
	dependsOnRetriedJob := false
	buildLinkedDeploy := false
	// Dependencies already emitted by the build-linked path below, so the
	// general dependency loop does not emit a second, duplicate clause for them.
	linkedDeps := make(map[string]struct{})

	// For deploys with depends_on build, check if build ran successfully
	// instead of using setup detection
	if info.Type == config.CallbackTypeDeploy {
		for _, d := range g.config.Deploys {
			if d.Name == info.Name && len(d.DependsOn) > 0 {
				// Build-linked deploy: condition is build success (not setup detection)
				buildLinkedDeploy = true
				for _, dep := range d.DependsOn {
					// Resolve the dependency to get the job ID
					depJobID, err := g.config.ResolveDependency(dep, config.CallbackTypeDeploy)
					if err != nil {
						continue
					}
					// Record so the general dependency loop below does not emit
					// a second, duplicate clause for the same dependency.
					linkedDeps[depJobID] = struct{}{}
					depRetries := g.graph.Nodes[depJobID].Retries
					// Apply run_policy to the dependency check, judged on the
					// dependency's effective result (base OR any retry shim
					// succeeded) so a rescued deploy does not skip its dependents.
					switch info.RunPolicy {
					case config.RunPolicyAlways:
						conditions = append(conditions, fmt.Sprintf("(%s || needs.%s.result == 'skipped')", effectiveSuccessCond(depJobID, depRetries), depJobID))
					case config.RunPolicyForce:
						// No condition needed for force
					default:
						conditions = append(conditions, effectiveDepSuccessGate(depJobID, depRetries))
						if depRetries > 0 {
							dependsOnRetriedJob = true
						}
					}
				}
				break
			}
		}
	}

	// Standard detection for builds and trigger-based deploys
	// Note: validate always runs if defined (no change detection needed)
	// Use OutputKey to convert hyphens to underscores for GitHub Actions compatibility
	if !buildLinkedDeploy && info.Type != config.CallbackTypeValidate {
		outputKey := config.OutputKey(info.JobID)
		conditions = append(conditions, fmt.Sprintf("needs.setup.outputs.run_%s == 'true'", outputKey))
	}

	// Add dependency conditions based on run_policy (skip build deps for build-linked deploys as they're already added)
	for _, depJobID := range g.graph.GetDirectDependencies(info.JobID) {
		depInfo := g.graph.Nodes[depJobID]

		// Skip build dependencies for build-linked deploys (already handled above)
		if buildLinkedDeploy && depInfo.Type == config.CallbackTypeBuild {
			continue
		}
		// Skip any dependency the build-linked path already emitted, so a
		// deploy-on-deploy dependency is not gated by a duplicated clause.
		if _, done := linkedDeps[depJobID]; done {
			continue
		}

		switch info.RunPolicy {
		case config.RunPolicyDefault, "":
			conditions = append(conditions, effectiveDepSuccessGate(depJobID, depInfo.Retries))
			if depInfo.Retries > 0 {
				dependsOnRetriedJob = true
			}
		case config.RunPolicyAlways:
			conditions = append(conditions, fmt.Sprintf("(%s || needs.%s.result == 'skipped')", effectiveSuccessCond(depJobID, depInfo.Retries), depJobID))
		case config.RunPolicyForce:
			// No dependency condition
		}
	}

	// If no conditions and not always/force policy, skip the if: block entirely
	// (e.g., validate job that should always run)
	if len(conditions) == 0 && info.RunPolicy != config.RunPolicyAlways && info.RunPolicy != config.RunPolicyForce {
		return
	}

	if info.RunPolicy == config.RunPolicyAlways || info.RunPolicy == config.RunPolicyForce {
		// With no further conditions, always() must stand alone: a trailing
		// "&&" with no right operand is rejected by GitHub's expression parser.
		if len(conditions) == 0 {
			sb.WriteString("    if: always()\n")
			return
		}
		sb.WriteString("    if: |\n      always() &&\n")
	} else if dependsOnRetriedJob {
		// A default-policy job gating on a retried dependency must lift GitHub's
		// implicit needs-success gate, or it is skipped the moment the base
		// dependency fails, before its effective-result OR can rescue it. Use
		// !cancelled() (consistent with the retry shim's own gate) so a cancelled
		// run does not force the dependent to run. dependsOnRetriedJob is only set
		// after a condition was appended, so len(conditions) > 0 holds here.
		sb.WriteString("    if: |\n      !cancelled() &&\n")
	} else if len(conditions) > 0 {
		sb.WriteString("    if: |\n")
	}

	for i, cond := range conditions {
		if i < len(conditions)-1 {
			fmt.Fprintf(sb, "      %s &&\n", cond)
		} else {
			fmt.Fprintf(sb, "      %s\n", cond)
		}
	}
}

// jobHasInput checks if a job declares a specific input
func (g *Generator) jobHasInput(jobID, inputName string) bool {
	for _, input := range g.inputs[jobID] {
		if input == inputName {
			return true
		}
	}
	return false
}

func (g *Generator) writeWithInputs(sb *strings.Builder, info CallbackInfo) error {
	inputs := g.standardWithInputLines(info)

	// Operator-authored inputs from the manifest (inputs:/env_inputs:). These
	// carry per-callback config. Expression values survive verbatim:
	//   - passthrough expressions (${{ vars.X }}, ${{ secrets.Y }}, ...) emit
	//     as-is for GitHub Actions to evaluate at run time.
	//   - cascade-owned ${{ state.<env>.<field> }} refs resolve at generation
	//     time from the manifest state.
	//   - literals emit as-is.
	// Standard inputs (environment, sha, dependency outputs) already handled
	// above take precedence and are not duplicated here.
	operatorLines, err := g.operatorInputLines(info, seen(inputs))
	if err != nil {
		return err
	}
	inputs = append(inputs, operatorLines...)

	// Only write with: block if there are inputs
	if len(inputs) > 0 {
		sb.WriteString("    with:\n")
		for _, input := range inputs {
			sb.WriteString(input + "\n")
		}
	}
	return nil
}

// withLineInputName extracts the input name from a with: line
// standardWithInputLines emits (`      name: value`), so a caller can count
// the providable inputs off the exact lines the generator writes. Only the
// text before the first colon is the name; the value may itself contain
// colons.
func withLineInputName(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	name, _, ok := strings.Cut(trimmed, ":")
	if !ok || name == "" {
		return "", false
	}
	return name, true
}

// standardWithInputLines builds the with: lines a callback receives before the
// manifest-wired operator inputs: the environment contract input when
// environments are configured and the callee declares it, sha and the dry_run
// passthrough when the callee declares them, declared matrix dimensions,
// declared dispatch_inputs, and declared outputs of direct dependencies. It is
// the single source of both the emission in writeWithInputs and the skip set
// validateRequiredInputs feeds to operatorInputLines, so the two can never
// drift on which inputs are standard.
func (g *Generator) standardWithInputLines(info CallbackInfo) []string {
	deps := g.graph.GetDirectDependencies(info.JobID)

	var inputs []string

	// Pass the environment contract input when the manifest configures
	// environments AND the callback declares it (#706, the same declared-inputs
	// rule sha and the dry_run passthrough follow): GitHub rejects a
	// reusable-workflow call that passes an input the callee does not declare,
	// so a local callback that never declares environment must not receive it.
	// A zero-environment (release-only) manifest emits no line either way, and
	// a cross-repo callee is assumed to declare it under the standard contract
	// (crossRepoInputs seeds it), so it receives the input as before.
	if len(g.config.Environments) > 0 && g.jobHasInput(info.JobID, "environment") {
		inputs = append(inputs, fmt.Sprintf("      environment: ${{ github.event.inputs.environment || '%s' }}", g.config.Environments[0].Name))
	}

	// Optional standard inputs - only passed if callback declares them
	if g.jobHasInput(info.JobID, "sha") {
		inputs = append(inputs, "      sha: ${{ needs.setup.outputs.head_sha }}")
	}

	// When a callback declares the dry_run input, pass the dry_run dispatch
	// input through so the callback can emulate internally instead of being
	// skipped. The passthrough follows the callee's declared workflow_call
	// inputs (#706) - the same rule promote (#705) and the hotfix lanes (#696)
	// follow - not the supports_dry_run opt-in, which keeps its own separate
	// role of deciding whether a dry-run promote runs the deploy job instead of
	// skipping it (the promote if: guards; orchestrate itself has no
	// generator-side dry-run skip for a callback, so there the opt-in drives
	// nothing and the callback's own emulation is the dry-run surface).
	// supports_dry_run alone must never put an undeclared dry_run into the
	// with: block, because GitHub rejects a reusable-workflow call that passes
	// an input the callee does not declare.
	// Use github.event.inputs.dry_run rather than the bare inputs.dry_run context:
	// orchestrate is triggered by push/schedule/workflow_run as well as dispatch,
	// and on the non-dispatch events the inputs context is null so ${{ inputs.dry_run }}
	// renders empty. Passing "" into a callback's boolean dry_run input fails the
	// reusable-workflow dispatch. The github.event.inputs accessor is null-safe on
	// those events (the callback falls back to its dry_run default), and on dispatch
	// it still forwards the operator's value. Compare against 'true' so the result is
	// a real boolean: the callback input is type: boolean, and GitHub Actions rejects
	// the empty string that github.event.inputs.dry_run yields on non-dispatch events.
	if g.jobHasInput(info.JobID, "dry_run") {
		inputs = append(inputs, "      dry_run: ${{ github.event.inputs.dry_run == 'true' }}")
	}

	// For build callbacks with a matrix, pass each dimension's current value to
	// the reusable workflow via `with:` so the callback can act on it. Dimension
	// keys are passed through only when the callback workflow declares a matching
	// input; unknown inputs are silently skipped (GHA rejects undeclared inputs).
	if info.Matrix != nil && len(info.Matrix.Dimensions) > 0 {
		keys := make([]string, 0, len(info.Matrix.Dimensions))
		for k := range info.Matrix.Dimensions {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if g.jobHasInput(info.JobID, k) {
				inputs = append(inputs, fmt.Sprintf("      %s: ${{ matrix.%s }}", k, k))
			}
		}
	}

	// Pass operator dispatch_inputs to callbacks that declare a matching input.
	if len(g.config.DispatchInputs) > 0 {
		names := make([]string, 0, len(g.config.DispatchInputs))
		for name := range g.config.DispatchInputs {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if g.jobHasInput(info.JobID, name) {
				// Boolean dispatch_inputs forward through the inputs context, which is
				// a string. A callback declaring the matching input as type: boolean
				// rejects the bare string, so compare against 'true' to coerce it to a
				// real boolean. Non-boolean inputs are forwarded verbatim.
				if g.config.DispatchInputs[name].Type == config.DispatchInputTypeBoolean {
					inputs = append(inputs, fmt.Sprintf("      %s: ${{ inputs.%s == 'true' }}", name, name))
				} else {
					inputs = append(inputs, fmt.Sprintf("      %s: ${{ inputs.%s }}", name, name))
				}
			}
		}
	}

	// Pass outputs from dependencies
	// Only pass if the callback declares the input
	for _, depJobID := range deps {
		depInfo := g.graph.Nodes[depJobID]

		for _, out := range g.outputs[depInfo.JobID] {
			if g.jobHasInput(info.JobID, out) {
				inputs = append(inputs, fmt.Sprintf("      %s: ${{ needs.%s.outputs.%s }}", out, depJobID, out))
			}
		}
	}

	return inputs
}

// seen extracts the set of input keys already present in the given "      key: value"
// lines, so operator inputs don't duplicate standard ones.
func seen(lines []string) map[string]struct{} {
	out := make(map[string]struct{}, len(lines))
	for _, l := range lines {
		trimmed := strings.TrimSpace(l)
		if i := strings.Index(trimmed, ":"); i > 0 {
			out[trimmed[:i]] = struct{}{}
		}
	}
	return out
}

// callbackInputs returns the manifest-declared default inputs for a callback,
// looked up by name and type.
// callbackBuildMatrix returns the matrix a build callback's manifest build
// declares, or nil when the callback is not a build or its build declares no
// matrix. validateRequiredInputs uses it to decide whether a matrix-keyed
// manifest input can resolve (both surfaces fan out on a declared matrix, so
// the value threads per leg) or has no matrix context to resolve against.
func (g *Generator) callbackBuildMatrix(info CallbackInfo) *config.MatrixConfig {
	if info.Type != config.CallbackTypeBuild {
		return nil
	}
	for i := range g.config.Builds {
		if g.config.Builds[i].Name == info.Name {
			return g.config.Builds[i].Matrix
		}
	}
	return nil
}

func (g *Generator) callbackInputs(info CallbackInfo) map[string]interface{} {
	switch info.Type {
	case config.CallbackTypeDeploy:
		for i := range g.config.Deploys {
			if g.config.Deploys[i].Name == info.Name {
				return g.config.Deploys[i].Inputs
			}
		}
	case config.CallbackTypeBuild:
		for i := range g.config.Builds {
			if g.config.Builds[i].Name == info.Name {
				return g.config.Builds[i].Inputs
			}
		}
	case config.CallbackTypeValidate:
		if g.config.Validate != nil {
			return g.config.Validate.Inputs
		}
	}
	return nil
}

// operatorInputLines builds the "      key: value" with: lines for an
// orchestrate callback's manifest-declared inputs. Passthrough expressions
// survive verbatim; ${{ state.* }} references resolve at generation time;
// literals emit as-is. Keys already present in skip (standard inputs) are
// omitted. Output is sorted for deterministic generation.
//
// An unresolved state reference fails generation, per the resolveInputValue
// contract: state is not a GitHub Actions runtime context, so emitting the
// dead ref would produce a workflow GitHub rejects at parse time.
func (g *Generator) operatorInputLines(info CallbackInfo, skip map[string]struct{}) ([]string, error) {
	return renderOperatorInputs(g.callbackInputs(info), func(name string) bool {
		return g.jobHasInput(info.JobID, name)
	}, skip, g.state, info.JobID)
}

// renderOperatorInputs builds the "      key: value" with: lines for a
// callback's manifest-declared inputs, shared by the orchestrate and hotfix
// generators so the two surfaces cannot drift on the operator-input contract.
// declaredByCallee gates each input on the callee's declared workflow_call
// inputs (GitHub Actions rejects an input the callee does not declare). Keys
// already present in skip (standard inputs) are omitted; they take precedence
// and are not duplicated. Passthrough expressions survive verbatim;
// ${{ state.* }} references resolve at generation time against state (a nil
// state fails loudly, per the resolveInputValue contract); literals emit
// as-is. Output is sorted for deterministic generation. owner
// names the callback in error messages.
func renderOperatorInputs(declared map[string]interface{}, declaredByCallee func(string) bool, skip map[string]struct{}, state map[string]*config.EnvState, owner string) ([]string, error) {
	if len(declared) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(declared))
	for k := range declared {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var lines []string
	for _, k := range keys {
		if _, ok := skip[k]; ok {
			continue
		}
		// Only emit inputs the callee actually declares as workflow inputs.
		if !declaredByCallee(k) {
			continue
		}
		s, ok := declared[k].(string)
		if !ok {
			lines = append(lines, fmt.Sprintf("      %s: %v", k, declared[k]))
			continue
		}
		val, err := resolveInputValue(s, state)
		if err != nil {
			return nil, fmt.Errorf("input %q of %s: %w", k, owner, err)
		}
		// Single-quote string values so freeform content (apostrophes, colons,
		// JSON snippets) cannot restructure the with: mapping. Quoting is
		// transparent to ${{ }} expressions, which GitHub evaluates inside
		// quoted scalars; validation rejects line breaks, the one shape this
		// quoting cannot carry.
		lines = append(lines, fmt.Sprintf("      %s: %s", k, yamlSingleQuote(val)))
	}
	return lines, nil
}

// retryShimJob carries the surface-independent facts of one retry shim job:
// a job that re-invokes the same reusable workflow when the attempt before it
// failed. Both the orchestrate generator (writeRetryJob) and the promote
// generator (the per-environment deploy chains and the single/prod deploy
// jobs, #626) emit their shims through writeRetryShimJob so the gate, name,
// needs:, uses: and secrets contract cannot drift between the surfaces.
type retryShimJob struct {
	// BaseJobID is the ladder's base job (deploy-web, deploy-web-to-staging).
	BaseJobID string
	// DisplayName is the base job's display name; the shim appends
	// " - Retry <n>".
	DisplayName string
	// RetryNum is the attempt number, 1-based.
	RetryNum int
	// NeedsBefore carries needs: entries that precede the predecessor job:
	// orchestrate threads "setup", promote threads "preflight" (the shims
	// read preflight outputs, which GitHub only exposes to direct needs).
	NeedsBefore []string
	// Permissions and Secrets are the callback's, re-emitted on the shim so
	// the re-invocation carries the same least-privilege scopes and secrets.
	Permissions map[string]string
	Secrets     *config.SecretsConfig
	// Workflow is the uses: target: the same reusable workflow as the base.
	Workflow string
	// WriteWith emits the shim's with: block (surface-specific input wiring;
	// the shim re-invokes the callback with the same inputs as the base).
	WriteWith func(sb *strings.Builder) error
	// Matrix, when non-nil, re-emits the strategy block so ${{ matrix.* }}
	// references in the reusable workflow's inputs stay bound (orchestrate
	// builds only; a promote fan-out has no matrix).
	Matrix *config.MatrixConfig
}

// writeRetryShimJob emits one retry shim job. It is the single copy of the
// shim emission logic: the gate, the name shape, the needs: construction and
// the uses:/with:/secrets ordering all live here.
func writeRetryShimJob(sb *strings.Builder, shim retryShimJob) error {
	retryJobID := fmt.Sprintf("%s-retry-%d", shim.BaseJobID, shim.RetryNum)
	prevJobID := shim.BaseJobID
	if shim.RetryNum > 1 {
		prevJobID = fmt.Sprintf("%s-retry-%d", shim.BaseJobID, shim.RetryNum-1)
	}
	needs := make([]string, 0, len(shim.NeedsBefore)+1)
	needs = append(needs, shim.NeedsBefore...)
	needs = append(needs, prevJobID)

	fmt.Fprintf(sb, "  %s:\n", retryJobID)
	fmt.Fprintf(sb, "    name: %s - Retry %d\n", shim.DisplayName, shim.RetryNum)
	fmt.Fprintf(sb, "    needs: [%s]\n", strings.Join(needs, ", "))
	// The gate must carry a status-check function. GitHub applies an implicit
	// needs-success requirement to any job whose if: has no status function, so a
	// BARE "needs.<prev>.result == 'failure'" is skipped exactly when the
	// predecessor failed, which is the only time a retry shim should run. Lift
	// that implicit gate with !cancelled() rather than always(): a retry
	// re-invokes the callback, and a run cancelled mid-flight (superseded by a
	// newer run, or cancelled by an operator) must not re-deploy. The
	// "== 'failure'" clause already excludes a cancelled predecessor (its result
	// is 'cancelled', not 'failure'), so !cancelled() only governs the whole-run
	// cancellation case, where honoring the cancel is correct.
	//
	// The expression is wrapped in ${{ }} (the idiom used across promote.go /
	// external.go) because a bare YAML scalar may not begin with "!": leading
	// "!" is a YAML tag indicator and the "&&" trips the anchor parser, both of
	// which actionlint and GitHub reject. The wrapper keeps the "!" inside the
	// expression context where it is the boolean-negation operator.
	fmt.Fprintf(sb, "    if: ${{ !cancelled() && needs.%s.result == 'failure' }}\n", prevJobID)
	// timeout-minutes is forbidden on a reusable-workflow caller job
	// (jobs.<id>.uses): GitHub rejects the workflow at parse time. A retry shim
	// re-invokes the reusable workflow via uses:, so no timeout is emitted here.
	// Per-callback timeout_minutes is rejected at config validation
	// (validateCallbackTimeout); the timeout must live inside the called workflow.

	// Propagate the matrix strategy to the retry job so that ${{ matrix.* }}
	// references in the reusable workflow's inputs remain bound. Without this,
	// the retry job runs in a matrix-less context and GHA treats the expressions
	// as unresolved empty strings.
	if shim.Matrix != nil && len(shim.Matrix.Dimensions) > 0 {
		writeStrategyBlock(sb, shim.Matrix)
	}

	// The retry shim re-invokes the same reusable workflow, so it needs the same
	// least-privilege job-level permissions: as the original callback.
	writeCallbackPermissions(sb, "    ", shim.Permissions)

	fmt.Fprintf(sb, "    uses: %s\n", normalizeWorkflowPath(shim.Workflow))
	if err := shim.WriteWith(sb); err != nil {
		return err
	}
	writeSecretsBlock(sb, shim.Secrets)
	return nil
}

// writeRetryJob emits retry <retryNum> for an orchestrate callback through the
// shared writeRetryShimJob, threading the callback's own with: wiring.
func (g *Generator) writeRetryJob(sb *strings.Builder, info CallbackInfo, workflow string, retryNum int) error {
	return writeRetryShimJob(sb, retryShimJob{
		BaseJobID:   info.JobID,
		DisplayName: info.DisplayName,
		RetryNum:    retryNum,
		NeedsBefore: []string{"setup"},
		Permissions: info.Permissions,
		Secrets:     info.Secrets,
		Workflow:    workflow,
		WriteWith: func(sb *strings.Builder) error {
			return g.writeWithInputs(sb, info)
		},
		Matrix: info.Matrix,
	})
}

func (g *Generator) writeFinalizeJob(sb *strings.Builder, sorted []string) {
	// Collect all job IDs including retries
	var allJobs []string
	allJobs = append(allJobs, "setup")
	for _, jobID := range sorted {
		info := g.graph.Nodes[jobID]
		allJobs = append(allJobs, jobID)
		allJobs = append(allJobs, retryShimJobIDs(jobID, info.Retries)...)
	}
	// The custom changelog runs as its own job; finalize consumes its output,
	// so it must be in finalize's needs:.
	if g.changelogJobEnabled() {
		allJobs = append(allJobs, changelogJobID)
	}

	sb.WriteString("  finalize:\n")
	fmt.Fprintf(sb, "    name: %s\n", FinalizeJobName)
	fmt.Fprintf(sb, "    needs: [%s]\n", strings.Join(allJobs, ", "))
	// Run finalize whenever setup succeeded, regardless of how the callbacks
	// ended. always() makes finalize fire even when a callback failed OR was
	// cancelled, so the run that progressed partway before being superseded
	// still records the state it actually reached instead of leaving the
	// manifest stuck at a stale value. A cancelled setup, by contrast, means no
	// state was produced yet, so finalize correctly stays gated on setup success.
	sb.WriteString("    if: always() && needs.setup.result == 'success'\n")
	sb.WriteString("    runs-on: ubuntu-latest\n")
	g.writeOwnedTimeout(sb, "    ")

	// Push the write scopes down to the finalize job: it commits state (and the
	// release) and, when the GitHub Deployments API is enabled, creates
	// Deployments and posts status updates. The top-level block stays read-only.
	finalizeScopes := [][2]string{{"contents", "write"}}
	if nativeDeploymentsEnabled(g.config) {
		finalizeScopes = append(finalizeScopes, [2]string{"deployments", "write"})
	}
	writeJobPermissions(sb, "    ", finalizeScopes)

	// Output all callback outputs (sorted for deterministic output).
	// g.outputs is keyed by job ID (e.g., "build-app"). The emitted key also
	// derives from the job ID, not the bare callback name: a build and a
	// deploy may legally share a name, and name-derived keys would emit the
	// same YAML mapping key twice.
	var outputLines []string
	for jobID, outputs := range g.outputs {
		if _, ok := g.graph.Nodes[jobID]; !ok {
			continue
		}
		for _, out := range outputs {
			outputLines = append(outputLines, fmt.Sprintf("      %s_%s: ${{ needs.%s.outputs.%s }}\n", config.OutputKey(jobID), out, jobID, out))
		}
	}
	// Only write outputs section if there are actual outputs
	if len(outputLines) > 0 {
		sb.WriteString("    outputs:\n")
		sort.Strings(outputLines)
		for _, line := range outputLines {
			sb.WriteString(line)
		}
	}

	sb.WriteString("    steps:\n")
	writeMintSteps(sb, g.config, "      ", seamRelease, seamState)
	writeActionStep(sb, g.config, "      ", actionCheckout)
	// Need full git history for changelog generation
	if g.config.ChangelogEnabled() {
		sb.WriteString("        with:\n")
		sb.WriteString("          fetch-depth: 0\n")
	}

	// Generate summary step
	g.writeSummaryStep(sb, sorted)

	// Changelog and release steps (conditional)
	if g.config.ReleaseEnabled() {
		if g.config.ChangelogEnabled() {
			g.writeChangelogStep(sb)
		}
		// Download release artifacts before creating release
		if g.config.HasReleaseArtifacts() {
			g.writeArtifactDownloadStep(sb)
		}
		g.writeReleaseStep(sb)
		// Explicitly fire the configured release workflow against the candidate
		// tag when the trunk is dispatch-driven (see the step comment).
		g.writeCandidateDispatchStep(sb)
		// Upload artifacts to release after it's created
		if g.config.HasReleaseArtifacts() {
			g.writeArtifactUploadStep(sb)
		}
	}

	// Generate manifest update step (always)
	g.writeManifestUpdateStep(sb, sorted)

	// Notify primary repo if this is a satellite
	if g.config.IsSatellite() {
		g.writeNotifyPrimaryStep(sb)
	}

	// Opt-in GitHub Deployments API reporting for the runtime-selected environment.
	g.writeNativeDeploymentSteps(sb, sorted)

	// Generate failure check step - only fail on callbacks with on_failure: abort
	g.writeFailureCheckStep(sb, sorted)
}

// writeNativeDeploymentSteps wires the GitHub Deployments API lifecycle into the
// orchestrate finalize job. The orchestrate run deploys to a single environment
// selected at run time (github.event.inputs.environment, defaulting to the first
// configured environment), so the Deployment targets that resolved name. The
// terminal status reflects whether every deploy callback succeeded.
func (g *Generator) writeNativeDeploymentSteps(sb *strings.Builder, sorted []string) {
	if !nativeDeploymentsEnabled(g.config) {
		return
	}

	envExpr := "${{ github.event.inputs.environment }}"
	if len(g.config.Environments) > 0 {
		envExpr = fmt.Sprintf("${{ github.event.inputs.environment || '%s' }}", g.config.Environments[0].Name)
	}

	// Collect deploy callbacks so the terminal status reflects the real deploy
	// outcome. The deployment succeeds only when every deploy callback succeeded,
	// judged on each callback's effective result so a deploy rescued by a retry
	// shim reports the Deployment as successful rather than failed.
	var deployJobs []CallbackInfo
	for _, jobID := range sorted {
		if info := g.graph.Nodes[jobID]; info.Type == config.CallbackTypeDeploy {
			deployJobs = append(deployJobs, info)
		}
	}
	resultExpr := "success"
	if len(deployJobs) > 0 {
		var conds []string
		for _, info := range deployJobs {
			cond := effectiveSuccessCond(info.JobID, info.Retries)
			// Parenthesize a ladder's disjunction so it cannot bind loosely
			// against the surrounding && chain.
			if info.Retries > 0 {
				cond = "(" + cond + ")"
			}
			conds = append(conds, cond)
		}
		resultExpr = fmt.Sprintf("${{ (%s) && 'success' || 'failure' }}", strings.Join(conds, " && "))
	}

	// A dry-run orchestrate skips its deploy callbacks, so it must not create a
	// real GitHub Deployment either. github.event.inputs.dry_run is null-safe on
	// the non-dispatch triggers (push/schedule/workflow_run), where it renders
	// empty and reads as not-a-dry-run.
	writeNativeDeploymentSteps(sb, g.config, envExpr, resultExpr, "github.event.inputs.dry_run != 'true'", "      ")
}

func (g *Generator) writeSummaryStep(sb *strings.Builder, sorted []string) {
	sb.WriteString("      - name: Generate Summary\n")
	sb.WriteString("        run: |\n")
	// The summary block is one { ...; } >> group rather than a >> redirect per
	// line, so shellcheck's SC2129 (grouped-redirect style) stays quiet in the
	// generated script (#700). The header lines, the per-callback rows, and
	// the outputs-section header are all consecutive writes to the same file,
	// so they collapse into the single group; writes separated by other
	// statements - the per-output table rows and the no-outputs notice - keep
	// their individual redirects.
	sb.WriteString("          {\n")
	sb.WriteString("            echo \"## Orchestration Complete\"\n")
	sb.WriteString("            echo \"\"\n")
	sb.WriteString("            echo \"### Callback Results\"\n")
	sb.WriteString("            echo \"| Callback | Result | On Failure |\"\n")
	sb.WriteString("            echo \"|----------|--------|------------|\"\n")

	for _, jobID := range sorted {
		info := g.graph.Nodes[jobID]
		onFailure := info.OnFailure
		if onFailure == "" {
			onFailure = config.OnFailureAbort
		}
		// Use DisplayName for the table and JobID for the needs reference. A
		// callback with retries reports its ladder's effective result so the
		// summary agrees with the run's verdict rather than reporting the
		// immutable first-attempt failure of a deploy a retry went on to rescue.
		fmt.Fprintf(sb, "            echo \"| %s | %s | %s |\"\n", info.DisplayName, effectiveResultExpr(info.JobID, info.Retries), onFailure)
	}

	// Add outputs section to summary (only if there are outputs with values)
	if len(g.outputs) > 0 {
		// These two header lines directly follow the last callback row, so
		// they are still consecutive writes to the same file and join the
		// group; the group closes before the first non-redirect statement.
		sb.WriteString("            echo \"\"\n")
		sb.WriteString("            echo \"### Outputs\"\n")
	}
	sb.WriteString("          } >> \"$GITHUB_STEP_SUMMARY\"\n")

	if len(g.outputs) > 0 {
		sb.WriteString("          HAS_OUTPUTS=false\n")

		// Collect and sort outputs for deterministic order. Displayed keys
		// derive from the job ID (matching the finalize outputs: keys) so a
		// build and a deploy sharing a name render distinct rows.
		var outputEntries []struct {
			name  string
			jobID string
			out   string
		}
		// g.outputs is keyed by job ID
		for jobID, outputs := range g.outputs {
			if _, ok := g.graph.Nodes[jobID]; !ok {
				continue
			}
			for _, out := range outputs {
				outputEntries = append(outputEntries, struct {
					name  string
					jobID string
					out   string
				}{config.OutputKey(jobID), jobID, out})
			}
		}
		sort.Slice(outputEntries, func(i, j int) bool {
			return outputEntries[i].name+"_"+outputEntries[i].out < outputEntries[j].name+"_"+outputEntries[j].out
		})

		// Only show outputs that have values
		for _, entry := range outputEntries {
			fmt.Fprintf(sb, "          if [[ -n \"${{ needs.%s.outputs.%s }}\" ]]; then\n", entry.jobID, entry.out)
			sb.WriteString("            if [[ \"$HAS_OUTPUTS\" == \"false\" ]]; then\n")
			// The table-header pair is consecutive writes to the same file,
			// so it forms its own group (#700).
			sb.WriteString("              {\n")
			sb.WriteString("                echo \"| Output | Value |\"\n")
			sb.WriteString("                echo \"|--------|-------|\"\n")
			sb.WriteString("              } >> \"$GITHUB_STEP_SUMMARY\"\n")
			sb.WriteString("              HAS_OUTPUTS=true\n")
			sb.WriteString("            fi\n")
			fmt.Fprintf(sb, "            echo \"| %s_%s | ${{ needs.%s.outputs.%s }} |\" >> \"$GITHUB_STEP_SUMMARY\"\n",
				entry.name, entry.out, entry.jobID, entry.out)
			sb.WriteString("          fi\n")
		}
		sb.WriteString("          if [[ \"$HAS_OUTPUTS\" == \"false\" ]]; then\n")
		sb.WriteString("            echo \"_No outputs produced_\" >> \"$GITHUB_STEP_SUMMARY\"\n")
		sb.WriteString("          fi\n")
	}
}

// writeBuildStateLeaf emits one build's success-gated state leaf under the
// manifest subtree selected by sel (an environment selector or the prerelease
// selector). Both branches of writeManifestUpdateStep share this helper so the
// two emitted scripts cannot drift apart.
//
// The leaf is recorded on the ladder's EFFECTIVE success, never on artifact
// presence: this leaf is the "build succeeded here" anchor the next setup's
// base-SHA ladder consults (#729). A build with no artifact output still gets
// a leaf, so its no-change skip survives. On success, sha and successful_sha
// are written together from the same $HEAD_SHA: the marker records that this
// exact revision built successfully (rebuild-once policy), and the next setup
// reselects any leaf whose marker is missing or mismatched. The marker
// attests the revision, not id provenance — ids are trustworthy only while
// every active writer is post-upgrade. The artifact id binds ONLY a fresh,
// non-empty id from this run's winning attempt (effectiveArtifactIDExpr): an
// absent declaration or an empty capture must DELETE the previous leaf's id,
// not keep it — a kept id would pair the old artifact's identity with this
// run's SHA, and consumers (preflight's source_image_digest, the publish
// callback) would pass the wrong bytes downstream. Two safeguards make the
// deletion real: the value is written through yq's strenv(), so the id is
// data and never yq expression source (a backslash-n in an id stays two
// characters); and a build that declares no artifact_id output skips the
// capture check entirely and deletes unconditionally, because the env var has
// no legitimate source on this step. del() of an absent key is a no-op, so a
// first success with no id is unchanged.
func (g *Generator) writeBuildStateLeaf(sb *strings.Builder, sel string, b config.BuildConfig) {
	envName := strings.ToUpper(strings.ReplaceAll(b.Name, "-", "_"))
	declaresID := false
	for _, out := range g.outputs[config.JobID(config.CallbackTypeBuild, b.Name)] {
		if out == "artifact_id" {
			declaresID = true
			break
		}
	}
	fmt.Fprintf(sb, "            if [[ \"$BUILD_RESULT_%s\" == \"success\" ]]; then\n", envName)
	fmt.Fprintf(sb, "              yq eval -i \"%s.builds.%s.sha = \\\"$HEAD_SHA\\\"\" \"$MANIFEST_FILE\"\n", sel, b.Name)
	fmt.Fprintf(sb, "              yq eval -i \"%s.builds.%s.successful_sha = \\\"$HEAD_SHA\\\"\" \"$MANIFEST_FILE\"\n", sel, b.Name)
	if declaresID {
		fmt.Fprintf(sb, "              if [[ -n \"${BUILD_ARTIFACT_%s:-}\" ]]; then\n", envName)
		fmt.Fprintf(sb, "                yq eval -i \"%s.builds.%s.artifact_id = strenv(BUILD_ARTIFACT_%s)\" \"$MANIFEST_FILE\"\n", sel, b.Name, envName)
		fmt.Fprintf(sb, "              else\n")
		fmt.Fprintf(sb, "                yq eval -i \"del(%s.builds.%s.artifact_id)\" \"$MANIFEST_FILE\"\n", sel, b.Name)
		sb.WriteString("              fi\n")
	} else {
		// No declared output: no legitimate source for BUILD_ARTIFACT_%s on
		// this step, so delete unconditionally instead of trusting an ambient
		// variable an earlier step or callback may have left behind.
		fmt.Fprintf(sb, "              yq eval -i \"del(%s.builds.%s.artifact_id)\" \"$MANIFEST_FILE\"\n", sel, b.Name)
	}
	sb.WriteString("            fi\n")
}

func (g *Generator) writeManifestUpdateStep(sb *strings.Builder, sorted []string) {
	sb.WriteString("      - name: Update Manifest\n")
	sb.WriteString("        env:\n")
	fmt.Fprintf(sb, "          GH_TOKEN: %s\n", g.getStateTokenRef())
	sb.WriteString("          HEAD_SHA: ${{ needs.setup.outputs.head_sha }}\n")
	sb.WriteString("          VERSION: ${{ needs.setup.outputs.version }}\n")
	// Forward the orchestrate dry_run dispatch input so a rehearsal previews the
	// state edit instead of committing it to trunk. github.event.inputs.dry_run
	// is null-safe on the non-dispatch triggers (push/schedule/workflow_run),
	// where it renders empty and reads as not-a-dry-run; comparing against 'true'
	// yields a clean boolean-valued "true"/"false" for the shell gate below.
	sb.WriteString("          DRY_RUN: ${{ github.event.inputs.dry_run == 'true' }}\n")

	// Only include environment if there are environments configured
	if len(g.config.Environments) > 0 {
		fmt.Fprintf(sb, "          ENVIRONMENT: ${{ github.event.inputs.environment || '%s' }}\n", g.config.Environments[0].Name)
	}

	// Add env vars for each deploy result. A deploy declaring retries reports
	// its ladder's effective result: the base job's result is immutable, so a
	// deploy that failed and was then rescued by a retry shim would otherwise be
	// denied in recorded state even though the environment really was deployed.
	// The DEPLOY_RESULT_ prefix is one of the three disjoint key families below
	// (DEPLOY_RESULT_, BUILD_RESULT_, BUILD_ARTIFACT_): upper-cased deploy and
	// build names share one namespace, so family-specific prefixes — not a
	// shared suffix — are what keeps e.g. deploy "build-result-app" and build
	// "app-result" from emitting the same env var twice (actionlint rejects
	// a duplicate key; #729).
	for _, d := range g.config.Deploys {
		envName := strings.ToUpper(strings.ReplaceAll(d.Name, "-", "_"))
		jobName := fmt.Sprintf("deploy-%s", d.Name)
		fmt.Fprintf(sb, "          DEPLOY_RESULT_%s: %s\n", envName, effectiveResultExpr(jobName, d.Retries))
	}

	// Add env vars for each build result, judged on the ladder's effective
	// result exactly like the deploys above: the finalize step records state
	// after a failed run too, so a build whose base attempt failed but whose
	// retry shim rescued it must be recorded as a success, and a build that
	// failed or was cancelled must never read as one (#729).
	for _, b := range g.config.Builds {
		envName := strings.ToUpper(strings.ReplaceAll(b.Name, "-", "_"))
		jobID := config.JobID(config.CallbackTypeBuild, b.Name)
		fmt.Fprintf(sb, "          BUILD_RESULT_%s: %s\n", envName, effectiveResultExpr(jobID, b.Retries))
	}

	// Add env vars for build artifact IDs. Only emitted when the build
	// workflow declares an `artifact_id` output. The generator discovers
	// this via discoverOutputsAndInputs. When present, finalize captures
	// the immutable identifier (e.g., a Docker image digest) so it can be
	// stored in state and later passed to the publish callback on release.
	// BUILD_ARTIFACT_ is a third disjoint key family (see the deploy comment
	// above), so an artifact env var can never collide with a result var.
	for _, b := range g.config.Builds {
		jobID := config.JobID(config.CallbackTypeBuild, b.Name)
		for _, out := range g.outputs[jobID] {
			if out == "artifact_id" {
				envName := strings.ToUpper(strings.ReplaceAll(b.Name, "-", "_"))
				fmt.Fprintf(sb, "          BUILD_ARTIFACT_%s: %s\n", envName, effectiveArtifactIDExpr(jobID, b.Retries))
				break
			}
		}
	}

	sb.WriteString("        run: |\n")
	fmt.Fprintf(sb, "          MANIFEST_FILE=\"%s\"\n", g.getManifestFilePath())
	fmt.Fprintf(sb, "          MANIFEST_KEY=\"%s\"\n", g.getManifestKey())
	sb.WriteString("          if [[ ! -f \"$MANIFEST_FILE\" ]]; then\n")
	sb.WriteString("            echo \"No $MANIFEST_FILE found - skipping state update\"\n")
	sb.WriteString("            exit 0\n")
	sb.WriteString("          fi\n")
	sb.WriteString("          \n")
	writeGitConfigSteps(sb, g.config, "          ")

	// Capture branch name for the rebase loop. Push events checkout in detached
	// HEAD by default, so we resolve the branch from $GITHUB_REF.
	sb.WriteString("          BRANCH=\"${GITHUB_REF##refs/heads/}\"\n")
	sb.WriteString("          \n")

	// When any callback has auto_commits: true it may have pushed commits after
	// the workflow started, so HEAD is now ahead of the triggering SHA. Re-resolve
	// HEAD here so apply_state_edits() writes the post-callback commit to
	// state.<env>.sha rather than the stale triggering SHA.
	if g.anyAutoCommits() {
		sb.WriteString("          # One or more callbacks declared auto_commits: true; re-read HEAD\n")
		sb.WriteString("          # so state records the post-callback commit, not the triggering SHA.\n")
		sb.WriteString("          HEAD_SHA=\"$(git rev-parse HEAD)\"\n")
		sb.WriteString("          \n")
	}

	// Define apply_state_edits() so the retry loop can re-apply yq edits after
	// each rebase. This avoids merge conflicts on concurrent runs: the slower
	// run discards its yq output, fast-forwards to the latest tip, then writes
	// fresh edits on top.
	sb.WriteString("          apply_state_edits() {\n")
	sb.WriteString("            TIMESTAMP=$(date -u +%Y-%m-%dT%H:%M:%SZ)\n")

	// A per-component orchestrate scopes its seed under state.components.<name>.<env>
	// so two components seeding the same environment write disjoint subtrees and
	// never overwrite each other's row. The single-component workflow keeps the
	// flat state.<env> path (empty segment), byte-identical to the historical
	// output. The name is a generation-time literal validated by the component
	// grammar, matching how deploy/build names are already interpolated into these
	// yq paths.
	stateComp := ""
	if g.componentName != "" {
		stateComp = "components." + g.componentName + "."
	}

	if len(g.config.Environments) > 0 {
		envSel := ".$MANIFEST_KEY.state." + stateComp + "$ENVIRONMENT"
		sb.WriteString("            # Update environment-level state (committed, not deployed)\n")
		fmt.Fprintf(sb, "            yq eval -i \"%s.sha = \\\"$HEAD_SHA\\\"\" \"$MANIFEST_FILE\"\n", envSel)
		fmt.Fprintf(sb, "            yq eval -i \"%s.version = \\\"$VERSION\\\"\" \"$MANIFEST_FILE\"\n", envSel)
		fmt.Fprintf(sb, "            yq eval -i \"%s.committed_at = \\\"$TIMESTAMP\\\"\" \"$MANIFEST_FILE\"\n", envSel)
		fmt.Fprintf(sb, "            yq eval -i \"%s.committed_by = \\\"${{ github.actor }}\\\"\" \"$MANIFEST_FILE\"\n", envSel)

		for _, d := range g.config.Deploys {
			envName := strings.ToUpper(strings.ReplaceAll(d.Name, "-", "_"))
			fmt.Fprintf(sb, "            if [[ \"$DEPLOY_RESULT_%s\" == \"success\" ]]; then\n", envName)
			fmt.Fprintf(sb, "              yq eval -i \"%s.deploys.%s.sha = \\\"$HEAD_SHA\\\"\" \"$MANIFEST_FILE\"\n", envSel, d.Name)
			fmt.Fprintf(sb, "              yq eval -i \"%s.deploys.%s.deployed_at = \\\"$TIMESTAMP\\\"\" \"$MANIFEST_FILE\"\n", envSel, d.Name)
			fmt.Fprintf(sb, "              yq eval -i \"%s.deploys.%s.deployed_by = \\\"${{ github.actor }}\\\"\" \"$MANIFEST_FILE\"\n", envSel, d.Name)
			sb.WriteString("            fi\n")
		}

		for _, b := range g.config.Builds {
			g.writeBuildStateLeaf(sb, envSel, b)
		}
	} else {
		// No environments - update state under 'prerelease' key (consistent with orchestrator.DefaultStateKey)
		preSel := ".$MANIFEST_KEY.state." + stateComp + "prerelease"
		sb.WriteString("            # Update state under prerelease key (no environments)\n")
		fmt.Fprintf(sb, "            yq eval -i \"%s.sha = \\\"$HEAD_SHA\\\"\" \"$MANIFEST_FILE\"\n", preSel)
		fmt.Fprintf(sb, "            yq eval -i \"%s.version = \\\"$VERSION\\\"\" \"$MANIFEST_FILE\"\n", preSel)
		fmt.Fprintf(sb, "            yq eval -i \"%s.committed_at = \\\"$TIMESTAMP\\\"\" \"$MANIFEST_FILE\"\n", preSel)
		fmt.Fprintf(sb, "            yq eval -i \"%s.committed_by = \\\"${{ github.actor }}\\\"\" \"$MANIFEST_FILE\"\n", preSel)

		// Per-build leaves under the prerelease subtree, identical in shape and
		// gating to the environment branch above. This is the #729 fix: the
		// aggregate prerelease.sha advances on every finalize (even after a
		// failed build — partial progress is real progress), so WITHOUT these
		// leaves the aggregate was the only build anchor and a failed build's
		// attempted SHA read back as a successful baseline on retry.
		for _, b := range g.config.Builds {
			g.writeBuildStateLeaf(sb, preSel, b)
		}
	}

	sb.WriteString("          }\n")
	sb.WriteString("          \n")

	// A dry-run orchestrate must not commit state to trunk. Apply the yq edits to
	// the local working copy so the operator sees the diff, print a runtime marker
	// the e2e harness asserts on, then exit before the commit/push loop below ever
	// runs. This gates the mutation at the step (the CLI-delegated Manage Release
	// gates at the command); the hand-rolled state write has no CLI to delegate to.
	sb.WriteString("          if [[ \"$DRY_RUN\" == \"true\" ]]; then\n")
	sb.WriteString("            apply_state_edits\n")
	sb.WriteString("            echo \"cascade-state-write: dry-run preview (no commit)\"\n")
	sb.WriteString("            git --no-pager diff -- \"$MANIFEST_FILE\" || true\n")
	sb.WriteString("            exit 0\n")
	sb.WriteString("          fi\n")
	sb.WriteString("          \n")

	// Persist the manifest state to the trunk branch. On real GitHub this writes
	// through the Contents REST API so the commit is signed (Verified) and can
	// bypass branch protection with a capable token; in act/gitea it pushes with
	// the existing fetch/reset/reapply/commit/push retry loop. Concurrent
	// orchestrate runs racing to write state are handled by retrying on top of
	// the latest tip in both paths.
	commitMessage := "chore: update state [skip ci]"
	if len(g.config.Environments) > 0 {
		commitMessage = "chore: update state for $ENVIRONMENT [skip ci]"
	}
	writeStateCommitPush(sb, "          ", stateWriteParams{
		applyFn:       "apply_state_edits",
		commitMessage: commitMessage,
		noChangeLabel: "No state changes",
		successLabel:  "Pushed state",
		authorName:    g.config.GetGitUserName(),
		authorEmail:   g.config.GetGitUserEmail(),
	})
}

func (g *Generator) writeNotifyPrimaryStep(sb *strings.Builder) {
	if g.config.Notify == nil {
		return
	}

	// Parse primary repo owner and name
	repoParts := strings.SplitN(g.config.Notify.Repo, "/", 2)
	if len(repoParts) != 2 {
		return
	}
	repoOwner := repoParts[0]
	repoName := repoParts[1]

	sb.WriteString("      - name: Notify Primary Repo\n")
	// Only notify if we're deploying to the first environment (dev)
	if len(g.config.Environments) > 0 {
		fmt.Fprintf(sb, "        if: github.event.inputs.environment == '%s' || github.event.inputs.environment == ''\n", g.config.Environments[0].Name)
	}
	writeActionUses(sb, g.config, "        ", actionGithubScript)
	sb.WriteString("        with:\n")
	fmt.Fprintf(sb, "          github-token: %s\n", g.config.Notify.GetToken())
	sb.WriteString("          script: |\n")
	sb.WriteString("            // Collect deploy outputs for artifacts\n")
	sb.WriteString("            const artifacts = {};\n")

	// Collect outputs from deploys
	for _, d := range g.config.Deploys {
		jobID := config.JobID(config.CallbackTypeDeploy, d.Name)
		for _, out := range g.outputs[jobID] {
			fmt.Fprintf(sb, "            if (context.jobs['%s']?.outputs?.%s) {\n", jobID, out)
			fmt.Fprintf(sb, "              artifacts['%s'] = context.jobs['%s'].outputs.%s;\n", out, jobID, out)
			sb.WriteString("            }\n")
		}
	}

	sb.WriteString("            \n")
	sb.WriteString("            // Dispatch to primary repo's external-update workflow\n")
	sb.WriteString("            await github.rest.actions.createWorkflowDispatch({\n")
	fmt.Fprintf(sb, "              owner: '%s',\n", repoOwner)
	fmt.Fprintf(sb, "              repo: '%s',\n", repoName)
	fmt.Fprintf(sb, "              workflow_id: '%s',\n", g.config.Notify.GetWorkflow())
	fmt.Fprintf(sb, "              ref: '%s',\n", g.config.TrunkBranch)
	sb.WriteString("              inputs: {\n")
	sb.WriteString("                source_repo: context.repo.owner + '/' + context.repo.repo,\n")

	// deploy_name is required: true by the primary's external-update consumer, so
	// it must always be present and non-empty. An explicit notify.deploy_name
	// override wins: it lets a satellite dispatch the name the primary recognizes
	// when that differs from the satellite's local deploy/build name. Otherwise,
	// prefer the first deploy name (satellites typically have one deploy); fall
	// back to the first build name for build-only artifact satellites; otherwise
	// use the satellite's own repo name from the runtime context as a last resort.
	switch {
	case g.config.Notify.DeployName != "":
		fmt.Fprintf(sb, "                deploy_name: '%s',\n", g.config.Notify.DeployName)
	case len(g.config.Deploys) > 0:
		fmt.Fprintf(sb, "                deploy_name: '%s',\n", g.config.Deploys[0].Name)
	case len(g.config.Builds) > 0:
		fmt.Fprintf(sb, "                deploy_name: '%s',\n", g.config.Builds[0].Name)
	default:
		sb.WriteString("                deploy_name: context.repo.repo,\n")
	}

	// An explicit notify.environment override wins: it lets a satellite dispatch
	// the environment the primary recognizes when that differs from the
	// satellite's first local environment (or when the satellite has none).
	switch {
	case g.config.Notify.Environment != "":
		fmt.Fprintf(sb, "                environment: '%s',\n", g.config.Notify.Environment)
	case len(g.config.Environments) > 0:
		fmt.Fprintf(sb, "                environment: context.payload.inputs?.environment || '%s',\n", g.config.Environments[0].Name)
	default:
		sb.WriteString("                environment: 'dev',\n")
	}
	sb.WriteString("                sha: context.sha,\n")
	sb.WriteString("                version: '${{ needs.setup.outputs.version }}',\n")
	sb.WriteString("                artifacts: JSON.stringify(artifacts)\n")
	sb.WriteString("              }\n")
	sb.WriteString("            });\n")
	sb.WriteString("            console.log('Notified primary repo: " + g.config.Notify.Repo + "');\n")
}

func (g *Generator) writeFailureCheckStep(sb *strings.Builder, sorted []string) {
	// Collect callbacks with on_failure: abort (default behavior)
	var abortCallbacks []CallbackInfo
	for _, jobID := range sorted {
		info := g.graph.Nodes[jobID]
		onFailure := info.OnFailure
		if onFailure == "" {
			onFailure = config.OnFailureAbort
		}
		if onFailure == config.OnFailureAbort {
			abortCallbacks = append(abortCallbacks, info)
		}
	}

	if len(abortCallbacks) == 0 {
		// All callbacks have on_failure: continue, don't add failure check
		return
	}

	sb.WriteString("      - name: Check for Failures\n")

	// Build condition that only checks abort callbacks. A cancelled predecessor
	// (e.g. a run superseded by a newer push under cancel-in-progress) is treated
	// the same as a failure so a mid-flight cancellation is not silently tolerated.
	// A callback declaring retries is judged on its ladder's effective result, so
	// an attempt that failed and was then rescued by a shim does not fail the run.
	var conditions []string
	for _, info := range abortCallbacks {
		conditions = append(conditions, effectiveFailureOrCancelledCond(info.JobID, info.Retries))
	}

	fmt.Fprintf(sb, "        if: %s\n", strings.Join(conditions, " || "))
	sb.WriteString("        run: |\n")
	sb.WriteString("          echo \"One or more critical callbacks failed or were cancelled\"\n")
	sb.WriteString("          exit 1\n")
}

// failureOrCancelledCond builds a GitHub Actions condition that matches when the
// named job ended in either the 'failure' or 'cancelled' state. Cancellation is
// an actionable, non-success outcome: under cancel-in-progress, a deploy
// superseded mid-flight reports 'cancelled' rather than 'failure', and treating
// it as a non-event would leave recorded state out of sync with reality.
func failureOrCancelledCond(jobName string) string {
	return fmt.Sprintf("contains(fromJSON('[\"failure\", \"cancelled\"]'), needs.%s.result)", jobName)
}

// retryShimJobIDs returns a job's retry shim job IDs in ladder order
// (<jobID>-retry-1 .. <jobID>-retry-N), or nil when retries is zero. It is the
// single source of truth for a job's shim IDs: every place that either
// references a shim's result (retrySucceededCond) or must list a shim in a
// needs: block (writeCallbackJob, writeFinalizeJob) derives from this function
// so the two can never drift apart again, the way they did before this fix
// (the if: gate referenced a shim that needs: never listed).
func retryShimJobIDs(jobID string, retries int) []string {
	if retries <= 0 {
		return nil
	}
	shims := make([]string, 0, retries)
	for i := 1; i <= retries; i++ {
		shims = append(shims, fmt.Sprintf("%s-retry-%d", jobID, i))
	}
	return shims
}

// retrySucceededCond builds the "some shim rescued it" half of a ladder's
// effective result: a disjunction over each retry shim's success. It returns
// the empty string when the callback declares no retries, which is what lets
// the effective-result helpers collapse to their pre-retry form.
func retrySucceededCond(jobName string, retries int) string {
	shims := retryShimJobIDs(jobName, retries)
	if len(shims) == 0 {
		return ""
	}
	conds := make([]string, 0, len(shims))
	for _, shim := range shims {
		conds = append(conds, fmt.Sprintf("needs.%s.result == 'success'", shim))
	}
	return strings.Join(conds, " || ")
}

// effectiveSuccessCond builds a condition that matches when ANY attempt in a
// callback's ladder succeeded: the base job, or any retry shim.
//
// A GitHub Actions job result is immutable. When a callback declares retries,
// a base job that fails and is then rescued by a shim leaves needs.<base>.result
// pinned at 'failure' for the whole run, even though the work completed. Reading
// the base result alone therefore reports the opposite of what happened.
//
// The disjunction is over success rather than over failure because a shim that
// never ran reports 'skipped', not 'failure': shims are gated on their
// predecessor failing, so once an attempt succeeds every later shim skips. Only
// 'success' is a positive signal that an attempt actually completed the work, so
// asking "did any attempt succeed?" is correct for every ladder shape, while
// asking "did the last attempt not fail?" would read a skipped shim as success.
func effectiveSuccessCond(jobName string, retries int) string {
	cond := fmt.Sprintf("needs.%s.result == 'success'", jobName)
	if rescued := retrySucceededCond(jobName, retries); rescued != "" {
		cond += " || " + rescued
	}
	return cond
}

// effectiveDepSuccessGate renders the "dependency satisfied" clause for a
// downstream job's if: condition, judged on the dependency's effective result so
// a base deploy that failed but was rescued by a retry shim still lets its
// dependents run. It reuses effectiveSuccessCond (the shared retry-aware helper)
// and parenthesizes the disjunction only when a retry ladder is present, since
// callers join these clauses with " && "; with no retries it collapses to the
// bare needs.<job>.result == 'success', so a manifest without retries emits
// byte-identical output.
func effectiveDepSuccessGate(jobName string, retries int) string {
	cond := effectiveSuccessCond(jobName, retries)
	if retries > 0 {
		return "(" + cond + ")"
	}
	return cond
}

// effectiveResultExpr renders a callback's effective result as a ${{ }}
// expression evaluating to the string 'success' or 'failure', suitable for an
// env: value that shell then compares against "success".
//
// With no retries it collapses to the bare needs.<job>.result, so a manifest
// that does not use retries emits byte-identical output.
func effectiveResultExpr(jobName string, retries int) string {
	if retries <= 0 {
		return fmt.Sprintf("${{ needs.%s.result }}", jobName)
	}
	return fmt.Sprintf("${{ (%s) && 'success' || 'failure' }}", effectiveSuccessCond(jobName, retries))
}

// deployEvidenceCond renders the positive-evidence condition guarding the
// Manage Release environment input, or "" when the manifest configures no
// deploy callbacks.
//
// #730: the generated finalize job runs with always()-style needs after
// successful setup, so a failed required build skips its deploy and the run
// still reaches Manage Release. The draft status line ("## Status: Deployed to
// <env>") is derived from the environment input, so handing it the dispatch
// environment unconditionally drafted "Deployed to Dev" for a candidate whose
// only deployment never ran. The environment is claimed only on positive
// evidence: at least one deploy ladder effectively succeeded (base attempt or
// a retry shim — effectiveSuccessCond) and no deploy genuinely failed or was
// cancelled (effectiveFailureOrCancelledCond). A plain skip is neither: an
// unrelated deploy whose triggers did not match does not veto a sibling's
// success. A run with zero deploy callbacks has no evidence at all, so it —
// like any unproven run — falls through to the prerelease placeholder, which
// the manage-release status formatter renders as no status line.
func (g *Generator) deployEvidenceCond() string {
	if len(g.config.Deploys) == 0 {
		return ""
	}
	successes := make([]string, 0, len(g.config.Deploys))
	failures := make([]string, 0, len(g.config.Deploys))
	for i := range g.config.Deploys {
		d := &g.config.Deploys[i]
		jobID := config.JobID(config.CallbackTypeDeploy, d.Name)
		successes = append(successes, effectiveDepSuccessGate(jobID, d.Retries))
		failures = append(failures, effectiveFailureOrCancelledCond(jobID, d.Retries))
	}
	// Single-clause groups stay bare (byte-identical with the no-retry shape);
	// multi-clause groups are parenthesized so the && over the groups cannot
	// bind inside a || the caller did not ask for. Each failure clause is
	// already one parenthesized unit or a bare contains() with no ||, so the
	// negation applies to the whole group either way.
	group := func(conds []string) string {
		if len(conds) == 1 {
			return conds[0]
		}
		return "(" + strings.Join(conds, " || ") + ")"
	}
	// The whole conjunction is one parenthesized unit: each success clause is
	// a grouped disjunction whenever its retry ladder makes it one
	// (effectiveDepSuccessGate), so a base attempt succeeding cannot
	// short-circuit the chain the way a bare "a || b && c" would — && binds
	// tighter than ||, and an ungrouped ladder let "base succeeded" collapse
	// the environment selection to literal true ("Deployed to True"). The
	// outer pair likewise keeps the caller's
	// "evidence && (env input || first) || 'prerelease'" ternary from binding
	// inside a disjunction the evidence did not ask for.
	return "(" + group(successes) + " && !" + group(failures) + ")"
}

// effectiveArtifactIDExpr renders a ${{ }} expression resolving a build's
// artifact_id output from the WINNING attempt of the run (#729): the base job
// when it succeeded, else the first retry shim that rescued the ladder. The
// plain needs.<job>.outputs read is wrong under retries — a failed base's
// outputs are empty even when a shim rescued the run, and wiring only the base
// read would drop a rescued build's artifact and leave its state leaf stale.
// An empty result means this run captured no id; callers must treat that as
// "nothing to record", never as permission to keep a previous attempt's id
// under this run's SHA. With no retries it collapses to the bare output read,
// so a manifest without retries emits byte-identical output.
func effectiveArtifactIDExpr(jobName string, retries int) string {
	if retries <= 0 {
		return fmt.Sprintf("${{ needs.%s.outputs.artifact_id }}", jobName)
	}
	// Seed with the base clause and let retryShimJobIDs own the shim names and
	// bounds (validated 0..3 at parse). Computing the capacity as retries+1
	// here would overflow for an unvalidated value before any bound check ran,
	// and the old attempt<=retries loop wraps around at MaxInt; deriving the
	// ladder from the shared helper keeps one bounded source of truth.
	clauses := []string{fmt.Sprintf("(needs.%s.result == 'success' && needs.%s.outputs.artifact_id)", jobName, jobName)}
	for _, shim := range retryShimJobIDs(jobName, retries) {
		clauses = append(clauses, fmt.Sprintf("(needs.%s.result == 'success' && needs.%s.outputs.artifact_id)", shim, shim))
	}
	return fmt.Sprintf("${{ %s || '' }}", strings.Join(clauses, " || "))
}

// effectiveFailureOrCancelledCond builds a condition that matches when a
// callback's ladder genuinely failed: the base job failed or was cancelled AND
// no retry shim rescued it.
//
// The failure/cancelled anchor is load-bearing and deliberately not rewritten as
// a negated success. A base job whose triggers did not match reports 'skipped',
// which is neither a failure nor something a retry can rescue; gating on
// !success would turn that routine skip into a spurious run failure. Anchoring
// on the base's failure/cancelled states first preserves today's semantics for
// every non-retry shape and adds only the "unless a retry rescued it" exemption.
// The returned clause is parenthesized as a unit whenever it carries the retry
// exemption. Callers join these with " || ", and although GitHub Actions binds
// && tighter than || (so the grouping would hold implicitly today), a gate that
// decides whether a run goes red should not rest on implicit precedence.
func effectiveFailureOrCancelledCond(jobName string, retries int) string {
	cond := failureOrCancelledCond(jobName)
	if rescued := retrySucceededCond(jobName, retries); rescued != "" {
		cond = fmt.Sprintf("(%s && !(%s))", cond, rescued)
	}
	return cond
}

// ownRepoCLIArtifactName is the workflow-artifact name under which the build-cli
// callback publishes the cascade binary built from the commit under release, and
// which cascade's own-repo finalize job downloads to run the release. The
// build-cli.yaml callback workflow uploads under this exact name; the two must
// stay in lockstep.
const ownRepoCLIArtifactName = "cascade-cli"

// writeFinalizeCLIBootstrap emits the step(s) that put a cascade binary on PATH
// for the finalize job's changelog and release steps.
//
// Downstream (every user manifest): a single pinned Setup CLI step that installs
// a released cascade via the setup-cli action. This is correct for users, who
// run a published binary and never build cascade from source.
//
// Cascade's own repo (ownRepo): the release must run the binary built from the
// exact commit under release, not a stale published pin, so a newly added CLI
// capability (for example the tag-only manage-release path) is available in the
// same run that introduces it. The build-cli callback compiles that binary and
// uploads it as ownRepoCLIArtifactName; finalize downloads it and prepends it to
// PATH. When build-cli did not run (no release-worthy CLI change, so the release
// path is not exercised), finalize falls back to the pinned released binary so
// the changelog step still has a cascade on PATH.
func (g *Generator) writeFinalizeCLIBootstrap(sb *strings.Builder) {
	if !g.ownRepo {
		g.writeFinalizePinnedCLI(sb, "")
		return
	}

	sb.WriteString("      - name: Download cascade CLI (from source)\n")
	sb.WriteString("        if: needs.build-cli.result == 'success'\n")
	writeActionUses(sb, g.config, "        ", actionDownloadArtifact)
	sb.WriteString("        with:\n")
	fmt.Fprintf(sb, "          name: %s\n", ownRepoCLIArtifactName)
	sb.WriteString("          path: .cascade-bin\n")
	sb.WriteString("      - name: Install cascade CLI (from source)\n")
	sb.WriteString("        if: needs.build-cli.result == 'success'\n")
	sb.WriteString("        run: |\n")
	sb.WriteString("          chmod +x .cascade-bin/cascade\n")
	sb.WriteString("          echo \"$GITHUB_WORKSPACE/.cascade-bin\" >> \"$GITHUB_PATH\"\n")
	// Fallback for runs where the build-cli callback was skipped: install the
	// pinned released binary so the changelog step still finds cascade on PATH.
	g.writeFinalizePinnedCLI(sb, "needs.build-cli.result != 'success'")
}

// writeFinalizePinnedCLI emits the pinned Setup CLI step. When cond is non-empty
// it is emitted as the step's if: guard.
func (g *Generator) writeFinalizePinnedCLI(sb *strings.Builder, cond string) {
	writeSetupCLIStep(sb, setupCLIStep{
		installMode:        g.installMode,
		ref:                g.getCLIRef(),
		version:            g.config.GetCLIVersion(),
		source:             g.config.GetCLISource(),
		token:              g.getReleaseTokenRef(),
		tokenBeforeVersion: true,
		ifExpr:             cond,
	})
}

// writeChangelogStep emits the built-in changelog generation as a step inside
// the finalize job. The custom changelog path is NOT a step: a reusable
// workflow cannot be invoked as a step `uses:`, so it is hoisted into its own
// job (see writeChangelogJob) and this function does nothing for that case.
func (g *Generator) writeChangelogStep(sb *strings.Builder) {
	if g.config.HasCustomChangelog() {
		// Custom changelog is emitted as a dedicated job (writeChangelogJob),
		// not as a step, because a reusable workflow is invalid as a step uses:.
		return
	}
	{
		// Use built-in changelog generation
		g.writeFinalizeCLIBootstrap(sb)
		sb.WriteString("      - name: Generate Changelog\n")
		sb.WriteString("        id: changelog\n")
		sb.WriteString("        env:\n")
		fmt.Fprintf(sb, "          GH_TOKEN: %s\n", g.getReleaseTokenRef())
		sb.WriteString("        run: |\n")
		sb.WriteString("          # Use changelog_base_sha which compares this env to next env\n")
		sb.WriteString("          # This shows commits in this env NOT yet promoted to next env\n")
		sb.WriteString("          RESULT=$(cascade generate-changelog \\\n")
		sb.WriteString("            --base-sha \"${{ needs.setup.outputs.changelog_base_sha }}\" \\\n")
		sb.WriteString("            --head-sha \"${{ needs.setup.outputs.head_sha }}\" \\\n")
		// Add contributors flag if enabled in config
		if g.config.Changelog.IncludesContributors() {
			sb.WriteString("            --contributors \\\n")
		}
		sb.WriteString("            --repo \"${{ github.repository }}\")\n")
		// Write the changelog to a file on the runner temp dir and pass its path
		// to manage-release via changelog_file. Placing the content on an action
		// input makes it an environment variable, and execve caps a single env
		// var near 128KB, so a large changelog would fail the step with E2BIG.
		sb.WriteString("          echo \"$RESULT\" | jq -r '.changelog' > \"$RUNNER_TEMP/cascade-changelog.md\"\n")
	}
}

// changelogJobID is the job name used for the hoisted custom changelog job.
// The finalize job depends on it and the release step reads its `changelog`
// output via needs.changelog.outputs.changelog.
const changelogJobID = "changelog"

// writeChangelogJob emits the custom changelog reusable workflow as a
// dedicated job-level `uses:` call. A reusable workflow cannot be invoked as a
// step `uses:`, so the custom changelog (config.Changelog.Workflow) is hoisted
// into its own job. The job depends on setup so it can read the SHAs the setup
// job exposes, and exposes the called workflow's `changelog` output for the
// finalize/release step to consume.
//
// This is only emitted when g.config.HasCustomChangelog() is true; the built-in
// changelog remains a step inside the finalize job (writeChangelogStep).
func (g *Generator) writeChangelogJob(sb *strings.Builder) {
	fmt.Fprintf(sb, "  %s:\n", changelogJobID)
	sb.WriteString("    name: Changelog\n")
	sb.WriteString("    needs: [setup]\n")
	fmt.Fprintf(sb, "    uses: %s\n", normalizeWorkflowPath(g.config.Changelog.Workflow))
	sb.WriteString("    with:\n")
	// Pass the base SHA from the output the setup job actually declares:
	// changelog_base_sha (not base_sha, which does not exist).
	sb.WriteString("      changelog_base_sha: ${{ needs.setup.outputs.changelog_base_sha }}\n")
	sb.WriteString("      head_sha: ${{ needs.setup.outputs.head_sha }}\n")
	sb.WriteString("      repo: ${{ github.repository }}\n")
}

func (g *Generator) writeReleaseStep(sb *strings.Builder) {
	sb.WriteString("      - name: Manage Release\n")
	fmt.Fprintf(sb, "        uses: %s\n", g.getActionPath())
	sb.WriteString("        with:\n")
	sb.WriteString("          repo: ${{ github.repository }}\n")

	if g.config.HasExternalRelease() {
		// External release - update existing
		sb.WriteString("          action: update\n")
		// Parse the callback.output reference. Generate() already validated
		// the format, so the cut cannot fail here.
		callbackName, outputName, _ := strings.Cut(g.config.ReleaseBuild.Tag, ".")
		// Find the job ID for this callback name. Iterate in declaration order
		// (Order), not by ranging the Nodes map: a map range is randomized per
		// process, so when two callbacks share a name across sections the break
		// could pick either one run to run.
		var jobID string
		for _, jid := range g.graph.Order {
			if g.graph.Nodes[jid].Name == callbackName {
				jobID = jid
				break
			}
		}
		fmt.Fprintf(sb, "          tag: ${{ needs.%s.outputs.%s }}\n", jobID, outputName)
	} else {
		// Framework-managed release - create with version tag
		sb.WriteString("          action: update\n")
		sb.WriteString("          tag: ${{ needs.setup.outputs.version }}\n")
		sb.WriteString("          create_tag: 'true'\n")
		// Cascade's own-repo release mode: cut the candidate tag but do not
		// pre-create a draft release. The configured release workflow (dispatched
		// below) is the sole creator of the release object, so a draft here would
		// orphan.
		if g.ownRepo {
			sb.WriteString("          tag_only: 'true'\n")
		}
	}

	// Only include environment if there are environments configured. The draft
	// status line ("## Status: Deployed to <env>") is derived from this input,
	// so it is claimed only on positive deploy evidence (deployEvidenceCond):
	// a skipped deploy — for example its required build failed — is not a
	// success and falls through to the prerelease placeholder, which the
	// manage-release status formatter renders as no status line at all.
	if len(g.config.Environments) > 0 {
		if evidence := g.deployEvidenceCond(); evidence != "" {
			fmt.Fprintf(sb, "          environment: ${{ %s && (github.event.inputs.environment || '%s') || 'prerelease' }}\n", evidence, g.config.Environments[0].Name)
		} else {
			// No deploy callbacks: nothing in this run can prove a deployment.
			sb.WriteString("          environment: prerelease\n")
		}
	} else {
		// For no-environment repos, use a placeholder for release tracking
		sb.WriteString("          environment: prerelease\n")
	}
	sb.WriteString("          sha: ${{ needs.setup.outputs.head_sha }}\n")
	// Forward the orchestrate dry_run dispatch input so a rehearsal previews the
	// release instead of cutting a real tag and creating a real release. The
	// manage-release CLI already has a tested --dry-run gate (printDryRunPlan in
	// internal/release/command.go); this wires it up from the generated workflow,
	// which otherwise invokes the CLI with no flag and mutates unconditionally.
	// github.event.inputs.dry_run is null-safe on the non-dispatch triggers
	// (push/schedule/workflow_run), where the inputs context is null and it
	// renders empty (reading as not-a-dry-run); comparing against 'true' coerces
	// it to a real boolean the composite action's dry_run input accepts.
	sb.WriteString("          dry_run: ${{ github.event.inputs.dry_run == 'true' }}\n")
	if g.config.ChangelogEnabled() {
		if g.config.HasCustomChangelog() {
			// Custom changelog runs as its own job on a different runner, so its
			// content only reaches this step as a cross-job workflow output.
			// That path retains the content input; it cannot be file-referenced
			// without an artifact contract and is a documented residual. The
			// built-in path below passes the changelog by file (changelog_file).
			fmt.Fprintf(sb, "          changelog: ${{ needs.%s.outputs.changelog }}\n", changelogJobID)
		} else {
			// Built-in changelog runs as a step in this job, which wrote the
			// content to a file on the runner temp dir. Pass its path so large
			// content never transits an action input (env var, capped near 128KB
			// by execve, which fails a big changelog with E2BIG).
			sb.WriteString("          changelog_file: ${{ runner.temp }}/cascade-changelog.md\n")
		}
	}
	sb.WriteString("          previous_tag: ${{ needs.setup.outputs.previous_tag }}\n")
	// The tag-create token switches to the non-triggering GITHUB_TOKEN in
	// tag-only mode so the candidate tag push does not fire the release workflow
	// alongside the explicit dispatch emitted by writeCandidateDispatchStep.
	fmt.Fprintf(sb, "          token: %s\n", g.getTagCreateTokenRef())
}

// writeCandidateDispatchStep fires the configured release workflow against the
// freshly-cut candidate tag when the trunk runs in dispatch mode.
//
// The finalize job cuts the candidate tag on the setup head SHA, which in steady
// state is a prior state commit whose message carries a CI-skip marker. GitHub
// evaluates that marker on the tagged commit and suppresses every workflow the
// tag push would otherwise start, so the tag-push trigger that builds and
// publishes the candidate never fires. Dispatching the configured release
// workflow explicitly against the tag is the dependable path.
//
// Emitted only when the release is framework-managed, a release workflow is
// configured, and release_trigger is dispatch. Restricting it to dispatch-mode
// trunks keeps it from racing the native tag-push trigger a push-mode trunk
// relies on, so no candidate is ever built twice.
func (g *Generator) writeCandidateDispatchStep(sb *strings.Builder) {
	if g.config.HasExternalRelease() {
		return
	}
	if g.config.ReleaseBuild == nil || g.config.ReleaseBuild.Workflow == "" {
		return
	}
	if !g.config.OrchestrateDispatchOnly() {
		return
	}
	sb.WriteString("      - name: Dispatch Release Candidate Build\n")
	// Real GitHub only: the act/gitea e2e harness has no workflow-dispatch API.
	// Also suppressed on a dry-run rehearsal: firing the release workflow starts a
	// real external run, so a dry_run dispatch must not trigger it. The
	// github.event.inputs.dry_run accessor is null-safe on the non-dispatch
	// triggers (push/schedule/workflow_run) where it renders empty and reads as
	// not-a-dry-run, mirroring writeNativeDeploymentSteps' guard.
	sb.WriteString("        if: ${{ github.server_url == 'https://github.com' && github.event.inputs.dry_run != 'true' }}\n")
	sb.WriteString("        env:\n")
	fmt.Fprintf(sb, "          GITHUB_TOKEN: %s\n", g.getReleaseTokenRef())
	sb.WriteString("          TAG: ${{ needs.setup.outputs.version }}\n")
	sb.WriteString("        run: |\n")
	sb.WriteString("          # The tag-push trigger is unreliable here: the candidate tag can\n")
	sb.WriteString("          # point at a state commit whose message suppresses CI, so an explicit\n")
	sb.WriteString("          # dispatch against the tag is the dependable way to build the candidate.\n")
	sb.WriteString("          gh workflow run " + workflowDispatchTarget(g.config.ReleaseBuild.Workflow) + " \\\n")
	sb.WriteString("            --repo \"${{ github.repository }}\" \\\n")
	sb.WriteString("            --ref \"$TAG\"\n")
}

func (g *Generator) writeArtifactDownloadStep(sb *strings.Builder) {
	sb.WriteString("      - name: Download Release Artifacts\n")
	writeActionUses(sb, g.config, "        ", actionDownloadArtifact)
	sb.WriteString("        with:\n")
	sb.WriteString("          pattern: release-*\n")
	sb.WriteString("          path: release-artifacts\n")
	sb.WriteString("          merge-multiple: true\n")
}

func (g *Generator) writeArtifactUploadStep(sb *strings.Builder) {
	sb.WriteString("      - name: Upload Release Artifacts\n")
	sb.WriteString("        env:\n")
	fmt.Fprintf(sb, "          GH_TOKEN: %s\n", g.getReleaseTokenRef())
	sb.WriteString("        run: |\n")
	sb.WriteString("          TAG=\"${{ needs.setup.outputs.version }}\"\n")
	sb.WriteString("          \n")

	// Generate artifact upload commands for each configured artifact
	for _, b := range g.config.Builds {
		for _, a := range b.Artifacts {
			artifactName := fmt.Sprintf("release-%s-%s", b.Name, a.Name)
			required := a.IsRequired()

			fmt.Fprintf(sb, "          # Upload %s artifacts\n", artifactName)
			fmt.Fprintf(sb, "          if ls release-artifacts/%s 2>/dev/null; then\n", a.Path)
			fmt.Fprintf(sb, "            echo \"Uploading %s artifacts...\"\n", artifactName)
			fmt.Fprintf(sb, "            gh release upload \"$TAG\" release-artifacts/%s --clobber\n", a.Path)
			if required {
				sb.WriteString("          else\n")
				fmt.Fprintf(sb, "            echo \"::error::Required artifact '%s' not found\"\n", artifactName)
				sb.WriteString("            exit 1\n")
			} else {
				sb.WriteString("          else\n")
				fmt.Fprintf(sb, "            echo \"::warning::Optional artifact '%s' not found\"\n", artifactName)
			}
			sb.WriteString("          fi\n")
			sb.WriteString("          \n")
		}
	}
}

// passthroughArtifactName returns the canonical GHA artifact name for a build
// job's passthrough upload: "build-{name}". Consumers reference the same name.
func passthroughArtifactName(buildName string) string {
	return fmt.Sprintf("build-%s", buildName)
}

// writePassthroughDownloadJob emits a cascade-owned job (jobID) that runs
// actions/download-artifact for each entry in info.PassthroughArtifact.Downloads.
// Used for reusable-workflow callbacks where steps cannot be injected into the
// jobs.<id>.uses block. The download job has the same needs/if as the callback
// so it runs under the same conditions.
func (g *Generator) writePassthroughDownloadJob(sb *strings.Builder, info CallbackInfo, jobID string) {
	fmt.Fprintf(sb, "  %s:\n", jobID)
	fmt.Fprintf(sb, "    name: Download artifacts for %s\n", info.DisplayName)

	needs := []string{"setup"}
	needs = append(needs, g.graph.GetDirectDependencies(info.JobID)...)

	// Each consumed artifact is produced by a sibling <producer>-upload post-job
	// (writePassthroughUploadJob), not by the producer callback itself. The
	// download must wait for that upload job, otherwise it races ahead and fails
	// at runtime with "Artifact not found". A consumer's depends_on (if any) only
	// sequences it after the producer callback, which can finish before its
	// upload job does, so the upload edge is required independently. Only add the
	// edge when the producer actually declares an upload (its -upload job exists).
	seen := make(map[string]bool, len(needs))
	for _, n := range needs {
		seen[n] = true
	}
	for _, src := range info.PassthroughArtifact.Downloads {
		producerJobID := config.JobID(config.CallbackTypeBuild, src)
		producer, ok := g.graph.Nodes[producerJobID]
		if !ok || producer.PassthroughArtifact == nil || producer.PassthroughArtifact.Upload == "" {
			continue
		}
		uploadJobID := fmt.Sprintf("%s-upload", producerJobID)
		if !seen[uploadJobID] {
			seen[uploadJobID] = true
			needs = append(needs, uploadJobID)
		}
	}
	fmt.Fprintf(sb, "    needs: [%s]\n", strings.Join(needs, ", "))

	// Mirror the callback's if: condition so this job is skipped when the
	// callback would be skipped (same run_policy).
	g.writeIfCondition(sb, info, needs)

	sb.WriteString("    runs-on: ubuntu-latest\n")
	g.writeOwnedTimeout(sb, "    ")
	sb.WriteString("    steps:\n")
	for _, src := range info.PassthroughArtifact.Downloads {
		name := passthroughArtifactName(src)
		fmt.Fprintf(sb, "      - name: Download artifact from %s\n", src)
		writeActionUses(sb, g.config, "        ", actionDownloadArtifact)
		sb.WriteString("        with:\n")
		fmt.Fprintf(sb, "          name: %s\n", name)
		fmt.Fprintf(sb, "          path: %s\n", name)
		sb.WriteString("\n")
	}
}

// passthroughLegPattern returns the download-artifact pattern that a matrix
// build's per-leg artifacts must match to be collected into the consolidated
// build-{name} upload. cascade cannot inject upload steps into a reusable
// callback's matrix legs, so each leg is expected to upload an artifact named
// "{build-name}-{leg-suffix}" (e.g. image-linux-amd64 for a build named
// "image"). The "{build-name}-*" pattern collects every leg deterministically
// without hardcoding any dimension values.
func passthroughLegPattern(buildName string) string {
	return fmt.Sprintf("%s-*", buildName)
}

// passthroughUploadDir converts an upload path into a directory suitable as the
// download-artifact destination. download-artifact writes into a directory, so
// a trailing recursive glob ("dist/**", "dist/", "dist") is reduced to the
// base directory ("dist"). A bare "**" (upload the whole workspace) maps to "."
// so the merged legs land back at the workspace root.
func passthroughUploadDir(upload string) string {
	dir := strings.TrimSuffix(upload, "**")
	dir = strings.TrimSuffix(dir, "/")
	if dir == "" {
		return "."
	}
	return dir
}

// writePassthroughUploadJob emits a cascade-owned post-job that runs
// actions/upload-artifact after info's reusable-workflow callback completes.
// The artifact is named "build-{job-name}".
// Used for reusable-workflow callbacks where steps cannot be injected into the
// jobs.<id>.uses block.
//
// For matrix builds the callback fans out across legs that each run on their
// own runner, so the upload-path files only ever exist on those leg runners,
// never on this fresh post-job runner. Uploading directly here would find an
// empty path and produce no artifact, and a downstream consumer's download then
// fails with "Artifact not found". To consolidate, this job first downloads the
// per-leg artifacts (which the legs are expected to upload under the
// "{build-name}-*" convention; see passthroughLegPattern), merges them into the
// upload directory, and only then uploads the single consolidated build-{name}
// artifact consumers download. Non-matrix builds run on one runner whose files
// already live at the upload path, so they upload directly with no collect step.
func (g *Generator) writePassthroughUploadJob(sb *strings.Builder, info CallbackInfo) {
	postJobID := fmt.Sprintf("%s-upload", info.JobID)
	name := passthroughArtifactName(info.Name)
	isMatrix := info.Matrix != nil && len(info.Matrix.Dimensions) > 0
	fmt.Fprintf(sb, "  %s:\n", postJobID)
	fmt.Fprintf(sb, "    name: Upload artifact %s\n", name)
	fmt.Fprintf(sb, "    needs: [%s]\n", info.JobID)
	fmt.Fprintf(sb, "    if: needs.%s.result == 'success'\n", info.JobID)
	sb.WriteString("    runs-on: ubuntu-latest\n")
	g.writeOwnedTimeout(sb, "    ")
	sb.WriteString("    steps:\n")
	if isMatrix {
		// Collect the per-leg artifacts before consolidating. The legs upload
		// "{build-name}-*" artifacts; merge them into the upload directory.
		dir := passthroughUploadDir(info.PassthroughArtifact.Upload)
		sb.WriteString("      - name: Collect matrix leg artifacts\n")
		writeActionUses(sb, g.config, "        ", actionDownloadArtifact)
		sb.WriteString("        with:\n")
		fmt.Fprintf(sb, "          pattern: %s\n", passthroughLegPattern(info.Name))
		fmt.Fprintf(sb, "          path: %s\n", dir)
		sb.WriteString("          merge-multiple: true\n")
	}
	fmt.Fprintf(sb, "      - name: Upload artifact %s\n", name)
	writeActionUses(sb, g.config, "        ", actionUploadArtifact)
	sb.WriteString("        with:\n")
	fmt.Fprintf(sb, "          name: %s\n", name)
	fmt.Fprintf(sb, "          path: %s\n", info.PassthroughArtifact.Upload)
	sb.WriteString("\n")
}
