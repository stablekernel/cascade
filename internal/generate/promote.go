package generate

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/stablekernel/cascade/internal/config"
)

// PromoteGenerator handles promote workflow generation
type PromoteGenerator struct {
	// deployOnly is the built release-disabled static graph, set by Generate
	// when the resolved config disables release management and has a
	// multi-hop promotion to make. Nil for every other shape, so the shared
	// matrix/per-env emission stays byte-stable.
	deployOnly *deployOnlyGraph
	installModeHolder
	config  *config.TrunkConfig
	baseDir string
	// requiredInputs maps a local deploy name to the workflow_call inputs its
	// callee marks required (required: true, no default), discovered at
	// generation start so validateRequiredInputs can refuse shapes whose
	// rollback calls GitHub would reject at dispatch. The declared-input
	// lookups the with: blocks use go through the shared declaredCallbackInputs
	// helper instead, which also carries the cross-repo contract fallback a
	// name-keyed local parse cannot express (#706).
	requiredInputs map[string][]string // deploy name -> required input names
	// state is the manifest state block, used to resolve cascade-owned
	// ${{ state.<env>.<field> }} references in deploy inputs at generation
	// time. Optional: nil when no state is threaded.
	state map[string]*config.EnvState
	// componentName, when non-empty, names the component this promote workflow
	// is generated for. It namespaces the emitted workflow name, scopes the
	// promotion CLI steps with --component so promotion records state under this
	// component's subtree, and switches writeConcurrency into a promote-namespaced
	// per-component group. It is set only via WithPromoteComponentName by the
	// per-component fan-out.
	componentName string
	// globalConcurrencyGroup carries the manifest-global concurrency.group as
	// declared on the shared top-level config, captured before per-component
	// resolution overwrites it. In component mode it is composed with the
	// component identity so a global group scopes per component rather than
	// collapsing every component's promote onto one repo-global lane. It is set
	// only via WithPromoteGlobalConcurrencyGroup.
	globalConcurrencyGroup string
}

// PromoteGeneratorOption customizes a PromoteGenerator. Options are the additive,
// variadic tail of NewPromoteGenerator so new behavior never changes the
// two-argument signature callers already depend on.
type PromoteGeneratorOption func(*PromoteGenerator)

// WithPromoteComponentName namespaces the generated promote workflow to a
// declared component so a multi-component manifest emits one distinct
// promote-<name>.yaml per component. It sets the emitted workflow name, threads
// --component through the promotion CLI steps, and selects the promote-namespaced
// per-component concurrency group.
func WithPromoteComponentName(name string) PromoteGeneratorOption {
	return func(g *PromoteGenerator) { g.componentName = name }
}

// WithPromoteGlobalConcurrencyGroup supplies the manifest-global
// concurrency.group as declared on the shared top-level config. The
// per-component fan-out captures it before resolution overwrites the group, so
// component-mode writeConcurrency can compose it with the component identity
// instead of honoring it bare (which would collapse every component's promote
// onto one lane).
func WithPromoteGlobalConcurrencyGroup(group string) PromoteGeneratorOption {
	return func(g *PromoteGenerator) { g.globalConcurrencyGroup = group }
}

// NewPromoteGenerator creates a new promote workflow generator. Optional behavior
// is supplied through the variadic PromoteGeneratorOption tail.
func NewPromoteGenerator(cfg *config.TrunkConfig, baseDir string, opts ...PromoteGeneratorOption) *PromoteGenerator {
	g := &PromoteGenerator{
		config:         cfg,
		baseDir:        baseDir,
		requiredInputs: make(map[string][]string),
	}
	for _, opt := range opts {
		opt(g)
	}
	return g
}

// SetState threads the manifest state block into the promote generator so
// ${{ state.<env>.<field> }} input references resolve at generation time.
func (g *PromoteGenerator) SetState(state map[string]*config.EnvState) {
	g.state = state
}

// getCLIRef returns the Git ref for the cascade self-action. The default
// (cli_version unset or "latest") resolves to config.DefaultCLIVersion, an
// immutable release tag, so consumers never run an unpinned mutable ref.
// Supported values:
//   - unset / "latest" → config.DefaultCLIVersion (immutable, pinned default)
//   - "beta" → "master" branch (explicit opt-in, bleeding edge, may be unstable)
//   - "vX.Y.Z" → that specific version tag
func (g *PromoteGenerator) getCLIRef() string {
	return cliSetupRef(g.config)
}

// getReleaseTokenRef returns the token expression for release operations.
// Users configure the full expression via release_token config option.
func (g *PromoteGenerator) getReleaseTokenRef() string {
	return resolveReleaseTokenRef(g.config)
}

// getStateTokenRef returns the token expression used to write manifest state to
// the trunk branch. Users configure the full expression via the state_token
// config option; it defaults to "${{ secrets.GITHUB_TOKEN }}".
func (g *PromoteGenerator) getStateTokenRef() string {
	return resolveStateTokenRef(g.config)
}

// getManifestFilePath returns the manifest file path for use in generated scripts.
// Converts absolute paths to repo-relative paths since workflows run in checked out repos.
func (g *PromoteGenerator) getManifestFilePath() string {
	return relativeManifestPath(g.config, g.baseDir)
}

// getActionPath returns the path to the manage-release action
func (g *PromoteGenerator) getActionPath() string {
	return fmt.Sprintf("./.github/actions/%s", g.config.GetActionFolder())
}

// writeComponentFlag emits a "--component <name> \" line at the given indent when
// this promote workflow is scoped to a component, so the promotion CLI records
// state under that component's subtree. The single-component workflow emits
// nothing, keeping its CLI invocations byte-identical.
func (g *PromoteGenerator) writeComponentFlag(sb *strings.Builder, indent string) {
	if g.componentName != "" {
		fmt.Fprintf(sb, "%s--component %s \\\n", indent, g.componentName)
	}
}

// Generate creates the promote workflow content
func (g *PromoteGenerator) Generate() (string, error) {
	// Discover inputs and required inputs for deploy workflows
	if err := g.discoverDeployRequiredInputs(); err != nil {
		return "", err
	}

	// Validate that all required inputs can be satisfied
	if err := g.validateRequiredInputs(); err != nil {
		return "", err
	}

	// Release-disabled manifests refuse the deploy-source shapes the
	// promotion cannot represent (external deploy lanes) before any workflow
	// text is written; the static graph's own shape checks run with the
	// catalogue construction below.
	if g.releaseDisabled() {
		if err := validateDeployOnlyConfig(g.config); err != nil {
			return "", err
		}
	}

	// The release-disabled static graph is built once here so every emitter
	// (jobs, barriers, finalize, native deployments) shares one catalogue and
	// one set of refusals; a direct caller that skips Generate keeps the
	// shared shapes.
	if g.useDeployOnlyGraph() {
		graph, err := g.buildDeployOnlyGraph()
		if err != nil {
			return "", err
		}
		g.deployOnly = graph
	}

	var sb strings.Builder

	g.writeHeader(&sb)
	g.writeWorkflowTriggers(&sb)
	g.writeConcurrency(&sb)
	if err := g.writeJobs(&sb); err != nil {
		return "", err
	}

	return sb.String(), nil
}

// discoverDeployRequiredInputs parses the local deploy workflow files to
// discover the workflow_call inputs each callee marks required (required: true
// with no default), for validateRequiredInputs. The declared-input lookups the
// with: blocks use go through the shared declaredCallbackInputs helper instead
// (#706), which resolves the same normalized location, carries the cross-repo
// contract fallback, and treats an unreadable local callee as declaring
// nothing; this pass exists only for the required-input refusal.
func (g *PromoteGenerator) discoverDeployRequiredInputs() error {
	for _, d := range g.config.Deploys {
		// Cross-repo callbacks reference a reusable workflow in another
		// repository (org/repo/.github/workflows/file.yaml@ref); there is no
		// local file to parse, and requiredDeployInputs skips them the same
		// way.
		if config.IsExternalWorkflow(d.Workflow) {
			continue
		}
		// Resolve to the normalized on-disk location so a bare filename
		// (deploy.yaml) resolves to .github/workflows/deploy.yaml, matching the
		// emitted uses: reference and the orchestrate generator. Reading the raw
		// d.Workflow silently missed a canonically-located file, which dropped
		// required-input discovery.
		workflowPath := filepath.Join(g.baseDir, normalizeWorkflowPath(d.Workflow))
		data, err := os.ReadFile(workflowPath)
		if err != nil {
			// Skip if workflow doesn't exist yet
			continue
		}

		requiredInputs, err := ParseWorkflowRequiredInputs(data)
		if err != nil {
			return fmt.Errorf("failed to parse required inputs from %s: %w", d.Workflow, err)
		}
		g.requiredInputs[d.Name] = requiredInputs
	}
	return nil
}

// promoteDeployLane describes one job the promote generator emits that calls a
// configured deploy's callback. validateRequiredInputs must agree with
// writeDeployJobs and writeRollbackJobs about which lanes exist and which
// inputs each threads: GitHub validates every emitted call against the
// callee's workflow_call inputs (actionlint's [workflow-call] check enforces
// the same rule), so a required input an emitted lane omits is a dispatch the
// generated workflow can never make successfully.
type promoteDeployLane struct {
	// label names the lane in validation errors, e.g. "prod deploy job
	// (deploy-service-prod)".
	label string
	// emitted reports whether writeJobs generates the lane's job for this
	// deploy.
	emitted bool
	// threadsOperatorInputs reports whether the lane's with: block threads
	// the keys the manifest declares under the deploy's inputs:. Only the
	// matrix deploy job does: it emits every such key (passthrough
	// expressions verbatim, the rest as matrix.<key>). The other lanes thread
	// only the callback contract: environment and sha always (the rollback
	// job gates both on the callee's declared inputs and threads no image
	// input - it has no source for either, #705), image_tag when the callee
	// declares it on the single-environment and prod paths, and - on the
	// single-environment path only - image_digest when declared. An operator
	// input never reaches them, and the matrix deploy job itself auto-threads
	// only environment and sha beyond its operator inputs - image_tag/
	// image_digest reach it only when the manifest wires them under inputs:.
	threadsOperatorInputs bool
}

// promoteDeployLanes returns, in writeJobs' emission order, the jobs the
// promote workflow generates that call d's callback. A deploy with inputs:
// takes the matrix deploy job; without inputs: it takes the
// single-environment deploy job instead; the prod deploy job and the rollback
// job are emitted for every deploy. All four are gated on the workflow having
// at least one environment - writeDeployJobs' opening condition, which
// writeRollbackJobs shares - so a deploy whose matrix job is emitted always
// carries the prod and rollback jobs alongside it.
func (g *PromoteGenerator) promoteDeployLanes(d *config.DeployConfig) []promoteDeployLane {
	deployJobsEmitted := len(g.config.Environments) > 0
	hasInputs := len(d.Inputs) > 0
	return []promoteDeployLane{
		{
			label:                 fmt.Sprintf("matrix deploy job (deploy-%s)", d.Name),
			emitted:               deployJobsEmitted && hasInputs,
			threadsOperatorInputs: true,
		},
		{
			// Only emitted for a deploy declaring no inputs:, so it can never
			// starve an operator input; modeled for completeness.
			label:                 fmt.Sprintf("single-environment deploy job (deploy-%s)", d.Name),
			emitted:               deployJobsEmitted && !hasInputs,
			threadsOperatorInputs: false,
		},
		{
			label:                 fmt.Sprintf("prod deploy job (deploy-%s-prod)", d.Name),
			emitted:               deployJobsEmitted,
			threadsOperatorInputs: false,
		},
		{
			label:                 fmt.Sprintf("rollback job (rollback-%s)", d.Name),
			emitted:               deployJobsEmitted,
			threadsOperatorInputs: false,
		},
	}
}

// validateRequiredInputs checks that every input a deploy callback declares as
// required is passed by every job the promote workflow emits that calls it.
//
// The contract inputs (environment, sha, image_tag, image_digest) are threaded
// by promote's own wiring on every deploy lane, so they stay blanket-available
// here with one deliberate exception: the rollback lane has no source for
// image_tag or image_digest (preflight resolves no image tag for the rollback
// target), so a callee that requires either is refused whenever rollback jobs
// are emitted (#698; #664 tracks giving rollback a real image-tag source).
// The remaining per-lane gaps - the matrix deploy job threads image_tag/
// image_digest only when the manifest wires them under the deploy's inputs:,
// and the prod job threads image_tag (when the callee declares it) but never
// image_digest - are tracked separately (#664) and are otherwise not this
// check's business.
//
// A declared dry_run is counted separately from both sets: the dry_run
// passthrough threads github.event.inputs.dry_run, not a preflight output, so
// it is providable exactly when the callee declares the input (#698), which is
// when the deploy jobs emit the passthrough - the same validation/emission
// agreement the orchestrate generator follows (#684).
//
// An operator input the manifest declares under the deploy's inputs: is
// threaded only by the matrix deploy job, so it counts as available only
// there. Where promote also emits the prod deploy job, the rollback job, or
// the single-environment deploy job for that deploy - which is every promote
// workflow with at least one environment - a callback that requires it would
// produce calls GitHub rejects at dispatch, so generation fails instead with a
// message naming the deploy, the input, and the starving lane(s). A required
// input no lane threads at all (neither a contract input nor manifest
// declared) keeps the unchanged refusal.
func (g *PromoteGenerator) validateRequiredInputs() error {
	// image_tag and image_digest are available on the deploy lanes, which
	// thread preflight's source_image_* outputs, but the rollback lane has no
	// source for either: preflight resolves no image tag for the rollback
	// target, so writeRollbackWith passes neither and a callee that requires
	// one gets a rollback call GitHub rejects for the missing required input.
	// Refuse that shape at generate time, but only when a rollback job will
	// actually be emitted - writeRollbackJobs' own condition, mirrored by
	// rollbackJobsEmitted - so deploys that get no rollback job are
	// unaffected (#698; #664 tracks giving rollback a real image-tag source).
	rollbackEmitted := g.rollbackJobsEmitted()

	var errs []string

	for _, d := range g.config.Deploys {
		requiredInputs := g.requiredInputs[d.Name]
		if len(requiredInputs) == 0 {
			continue
		}

		// The dry_run passthrough threads github.event.inputs.dry_run, not a
		// preflight output, so it is counted separately: it is providable
		// exactly when the callee declares the input, which is when every
		// promote lane - the deploy jobs and the rollback jobs alike, the
		// latter since #706 - emits the passthrough. This mirrors the
		// orchestrate generator's validation/emission agreement for dry_run
		// (#684), so a required dry_run on a declaring callee passes instead
		// of being rejected as unprovidable while the emitted with: blocks
		// satisfy it.
		declared := g.declaredDeployInputs(d.Workflow, d.Inputs, d.SupportsDryRun)

		// The contract names are available on every lane; the manifest
		// operator inputs are available on the matrix deploy job. The list is
		// the no-lane message's available set.
		contract := map[string]bool{
			"environment":  true,
			"sha":          true,
			"image_tag":    true,
			"image_digest": true,
		}
		names := []string{"environment", "sha", "image_tag", "image_digest"}
		extra := make([]string, 0, len(d.Inputs))
		for name := range d.Inputs {
			if !contract[name] {
				extra = append(extra, name)
			}
		}
		sort.Strings(extra)
		names = append(names, extra...)

		lanes := g.promoteDeployLanes(&d)
		for _, required := range requiredInputs {
			if required == "dry_run" && declared["dry_run"] {
				continue
			}
			if contract[required] {
				// The rollback lane has no source for the image inputs
				// (#698), so a callee that requires one is refused whenever
				// rollback jobs are emitted, manifest wiring notwithstanding.
				if rollbackEmitted && isRollbackUnsourcedImageInput(required) {
					errs = append(errs, rollbackUnsourcedImageInputError(d.Name, required))
				}
				continue
			}
			if _, operatorInput := d.Inputs[required]; !operatorInput {
				// Neither a contract input nor manifest-declared: no lane
				// threads it, not even the matrix deploy job, which emits
				// only declared inputs: keys.
				errs = append(errs, fmt.Sprintf(
					"deploy-%s requires input '%s' but it cannot be provided in promote workflow (available: %s)",
					d.Name, required, strings.Join(names, ", ")))
				continue
			}
			// Operator input: only the matrix deploy job threads it. Name
			// every other emitted lane that calls the callee without it.
			var starving []string
			for _, lane := range lanes {
				if lane.emitted && !lane.threadsOperatorInputs {
					starving = append(starving, "the "+lane.label)
				}
			}
			if len(starving) > 0 {
				verb := "do"
				if len(starving) == 1 {
					verb = "does"
				}
				errs = append(errs, fmt.Sprintf(
					"deploy-%s requires input '%s' but %s %s not pass it (operator inputs under the deploy's inputs: are threaded only by the matrix deploy job)",
					d.Name, required, strings.Join(starving, " and "), verb))
			}
		}
	}

	// External-block deploys: discoverDeployRequiredInputs parses only
	// config.Deploys, so their callees' required inputs are read here. The
	// external deploy jobs (emitted whenever an external block exists) and
	// their rollback jobs pass only the callback contract - environment, sha
	// and, when the callee declares it, dry_run - and never an operator or
	// image input, so a callee that requires anything else gets calls GitHub
	// rejects at dispatch (#710). A cross-repo callee cannot be read locally;
	// it is assumed to declare the standard contract, so nothing is refused.
	for _, ext := range g.config.External {
		for _, d := range ext.Deploys {
			for _, required := range g.requiredDeployInputs(d.Workflow) {
				if isPassedContractInput(required) {
					continue
				}
				errs = append(errs, fmt.Sprintf(
					"deploy-%s requires input '%s' but the external-block deploy and rollback jobs pass only environment, sha and dry_run",
					d.Name, required))
			}
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("required input validation failed:\n  - %s", strings.Join(errs, "\n  - "))
	}
	return nil
}

// rollbackJobsEmitted reports whether writeRollbackJobs will emit rollback
// jobs for this manifest: it skips emission when no deploy is configured at
// all (local or external-block) or when no environment is, because the
// rollback jobs' needs: would then reference deploy jobs that do not exist.
// Whenever emission happens at all, every configured deploy - local and
// external-block alike - gets a rollback job, so this single predicate
// decides it for all of them.
func (g *PromoteGenerator) rollbackJobsEmitted() bool {
	return (len(g.config.Deploys) > 0 || len(g.config.External) > 0) &&
		len(g.config.Environments) > 0
}

// isRollbackUnsourcedImageInput reports whether an input name is one the
// promote rollback lane cannot source: the deploy lanes thread both from
// preflight's source_image_* outputs, but preflight resolves no image tag or
// digest for the rollback target (its rollback_sha is a commit SHA, not an
// artifact reference), so the rollback with: block passes neither.
func isRollbackUnsourcedImageInput(input string) bool {
	return input == "image_tag" || input == "image_digest"
}

// rollbackUnsourcedImageInputError is the refusal a promote rollback callee
// that requires image_tag or image_digest generates with. #664 tracks giving
// the rollback lane a real source for the rollback target's image tag.
func rollbackUnsourcedImageInputError(deployName, input string) string {
	return fmt.Sprintf("deploy-%s requires input '%s' but the promote rollback jobs have no source for it yet (#664)",
		deployName, input)
}

// requiredDeployInputs returns the workflow_call inputs a deploy callback
// marks required (required: true with no default), parsed from the local
// workflow file under baseDir. A cross-repo callee cannot be read locally and
// an unreadable or unparsable one yields nothing, mirroring
// declaredCallbackInputs: nothing is known about the callee, so nothing is
// threaded and nothing is refused.
func (g *PromoteGenerator) requiredDeployInputs(workflow string) []string {
	return requiredCallbackInputs(g.baseDir, workflow)
}

// requiredCallbackInputs returns the workflow_call inputs a callback marks
// required (required: true with no default), parsed from the local workflow
// file under baseDir. A cross-repo callee, or an unreadable or unparsable
// one, yields nothing: nothing is known about it, so nothing is refused.
func requiredCallbackInputs(baseDir, workflow string) []string {
	if config.IsExternalWorkflow(workflow) {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(baseDir, normalizeWorkflowPath(workflow)))
	if err != nil {
		return nil
	}
	required, err := ParseWorkflowRequiredInputs(data)
	if err != nil {
		return nil
	}
	return required
}

// isPassedContractInput reports whether a required input is one the external
// deploy jobs and the rollback jobs always satisfy: environment and sha are
// threaded whenever the callee declares them, and dry_run whenever it is
// declared, which a required input always is.
func isPassedContractInput(input string) bool {
	return input == "environment" || input == "sha" || input == "dry_run"
}

// declaredDeployInputs returns the workflow_call inputs a deploy callback
// declares, delegating to the shared declaredCallbackInputs helper the hotfix
// lanes use (#696): a local callee is parsed from disk, and a cross-repo callee
// falls back to the standard callback contract (environment and sha, dry_run
// only when supportsDryRun, plus operator-declared inputs) because its
// workflow cannot be read locally. Every
// promote deploy and rollback with: block gates on this set (#698, #706),
// following the same declared-inputs rule as the hotfix lanes.
func (g *PromoteGenerator) declaredDeployInputs(workflow string, operatorInputs map[string]interface{}, supportsDryRun bool) map[string]bool {
	return declaredCallbackInputs(g.baseDir, config.CallbackTypeDeploy, workflow, operatorInputs, supportsDryRun)
}

// writeMatrixBuildingStep generates the bash step that builds deploy matrices from promotion result.
// This step parses the promotion_result JSON and generates a matrix for each deploy that has inputs configured.
func (g *PromoteGenerator) writeMatrixBuildingStep(sb *strings.Builder) {
	// Only generate this step if at least one deploy has inputs, or when
	// release-disabled promotion needs per-hop routing for every deploy: a
	// multi-hop disabled plan deploys each environment at its own revision,
	// so even a no-input deploy needs the per-environment sha entries the
	// per-environment jobs read.
	hasDeploysWithInputs := false
	for _, d := range g.config.Deploys {
		if len(d.Inputs) > 0 {
			hasDeploysWithInputs = true
			break
		}
	}
	if !hasDeploysWithInputs && (g.config.ReleaseEnabled() || len(g.config.Deploys) == 0) {
		return
	}

	sb.WriteString("      - name: Build Deploy Matrices\n")
	sb.WriteString("        id: build-matrices\n")
	sb.WriteString("        env:\n")
	sb.WriteString("          PROMOTION_RESULT: ${{ steps.preflight.outputs.promotion_result }}\n")
	// Route each deploy's serialized input JSON through env: indirection so
	// operator-authored values never appear inside a shell quote literal in
	// the run script (same pattern as the dispatch-input handling in the
	// external update workflow). A disabled-mode no-input deploy still gets
	// its (empty) default/env JSON so the shared per-promotion logic runs
	// unchanged and emits the per-hop sha entry the deploy job reads.
	for _, d := range g.config.Deploys {
		if len(d.Inputs) == 0 && !g.releaseDisabled() {
			continue
		}
		upper := strings.ToUpper(strings.ReplaceAll(d.Name, "-", "_"))
		defaultInputsJSON, envInputsJSON := matrixInputsJSON(&d, g.config.EnvironmentNames(), g.state)
		fmt.Fprintf(sb, "          DEFAULT_INPUTS_%s: %s\n", upper, yamlSingleQuote(defaultInputsJSON))
		fmt.Fprintf(sb, "          ENV_INPUTS_%s: %s\n", upper, yamlSingleQuote(envInputsJSON))
	}
	sb.WriteString("        run: |\n")
	sb.WriteString("          # Extract promotions array from promotion result\n")
	sb.WriteString("          PROMOTIONS=$(echo \"$PROMOTION_RESULT\" | jq -c '.promotions // []')\n")
	sb.WriteString("          \n")

	// Generate matrix building logic for each deploy with inputs, or every
	// deploy under disabled promotion (per-hop sha routing).
	for _, d := range g.config.Deploys {
		if len(d.Inputs) == 0 && !g.releaseDisabled() {
			continue
		}

		outputName := strings.ReplaceAll(d.Name, "-", "_")
		upper := strings.ToUpper(outputName)

		if g.perEnvFanOut(&d) {
			// Retries declared (#626): emit the per-environment fan-out
			// contract instead of a matrix — the promotion envs list the
			// per-environment jobs gate on, plus each environment's resolved
			// inputs.
			fmt.Fprintf(sb, "          # Build per-environment deploy entries for deploy: %s\n", d.Name)
			fmt.Fprintf(sb, "          ENVS_%s='['\n", upper)
			g.writeMatrixBuildingLogic(sb, &d, outputName, true)
			fmt.Fprintf(sb, "          ENVS_%s=\"${ENVS_%s}]\"\n", upper, upper)
			fmt.Fprintf(sb, "          echo \"deploy_%s_envs=$ENVS_%s\" >> \"$GITHUB_OUTPUT\"\n", outputName, upper)
			fmt.Fprintf(sb, "          echo \"::notice::Deploy %s envs: $ENVS_%s\"\n", d.Name, upper)
			sb.WriteString("          \n")
			continue
		}

		// Disabled promotion never takes the matrix form: every deploy uses
		// the per-environment fan-out (see perEnvFanOut), so this arm is
		// only reachable in enabled mode.
		if g.releaseDisabled() {
			continue
		}

		fmt.Fprintf(sb, "          # Build matrix for deploy: %s\n", d.Name)
		fmt.Fprintf(sb, "          MATRIX_%s='['\n", upper)

		// The input JSON is env-routed on the step; the logic reads it back.
		g.writeMatrixBuildingLogic(sb, &d, outputName, false)

		fmt.Fprintf(sb, "          MATRIX_%s=\"${MATRIX_%s}]\"\n", upper, upper)
		fmt.Fprintf(sb, "          echo \"deploy_%s_matrix=$MATRIX_%s\" >> \"$GITHUB_OUTPUT\"\n", outputName, upper)
		fmt.Fprintf(sb, "          echo \"::notice::Deploy %s matrix: $MATRIX_%s\"\n", d.Name, upper)
		sb.WriteString("          \n")
	}

	// External-block deploys join the same per-hop routing under disabled
	// promotion: their per-environment jobs read the same JSON shape (a
	// synthetic DeployConfig carrying only the name — external deploys
	// declare no inputs), so the per-hop sha is threaded exactly as for a
	// local no-input deploy.
	if g.releaseDisabled() {
		for _, ext := range g.config.External {
			for _, d := range ext.Deploys {
				synthetic := config.DeployConfig{Name: d.Name}
				outputName := strings.ReplaceAll(d.Name, "-", "_")
				upper := strings.ToUpper(outputName)
				fmt.Fprintf(sb, "          # Build per-environment deploy entries for external deploy: %s\n", d.Name)
				fmt.Fprintf(sb, "          ENVS_%s='['\n", upper)
				g.writeMatrixBuildingLogic(sb, &synthetic, outputName, true)
				fmt.Fprintf(sb, "          ENVS_%s=\"${ENVS_%s}\"\n", upper, upper)
				fmt.Fprintf(sb, "          echo \"deploy_%s_envs=$ENVS_%s\" >> \"$GITHUB_OUTPUT\"\n", outputName, upper)
				sb.WriteString("          \n")
			}
		}
	}
}

// passthroughInputNames returns the sorted set of input keys on a deploy whose
// value is a pure passthrough expression (e.g. ${{ vars.X }}) in either the
// default inputs or any env override. These are emitted directly into the
// deploy job's with: block rather than routed through the matrix JSON, so the
// expression survives verbatim to GitHub Actions for run-time evaluation.
func passthroughInputNames(deploy *config.DeployConfig) []string {
	seen := make(map[string]struct{})
	consider := func(k string, v interface{}) {
		if s, ok := v.(string); ok && classifyInputValue(s) == inputPassthrough {
			seen[k] = struct{}{}
		}
	}
	for k, v := range deploy.Inputs {
		consider(k, v)
	}
	for _, envMap := range deploy.EnvInputs {
		for k, v := range envMap {
			consider(k, v)
		}
	}
	names := make([]string, 0, len(seen))
	for k := range seen {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// passthroughInputValue returns the verbatim expression to emit for a
// passthrough input key. The default value wins; an env override is used only
// when the default is absent, taking the first override in sorted env order
// so generation stays deterministic (map iteration order must not leak into
// the emitted with: line). Passthrough expressions (vars/secrets/env/...) are
// resolved by GitHub Actions at run time, so a single verbatim emission is
// correct across the matrix.
func passthroughInputValue(deploy *config.DeployConfig, key string) string {
	if v, ok := deploy.Inputs[key]; ok {
		if s, ok := v.(string); ok && classifyInputValue(s) == inputPassthrough {
			return strings.TrimSpace(s)
		}
	}
	type envValue struct {
		env, value string
	}
	var matches []envValue
	for env, envMap := range deploy.EnvInputs {
		if s, ok := envMap[key].(string); ok && classifyInputValue(s) == inputPassthrough {
			matches = append(matches, envValue{env: env, value: strings.TrimSpace(s)})
		}
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].env < matches[j].env })
	if len(matches) > 0 {
		return matches[0].value
	}
	return ""
}

// matrixDefaultInputs returns the default-inputs map with passthrough-expression
// keys removed and state.* references held out (they resolve per-env into the
// env-specific maps instead). Shared by the promote and hotfix generators so
// both serialize the same payload for the same deploy.
func matrixDefaultInputs(deploy *config.DeployConfig) map[string]interface{} {
	out := make(map[string]interface{})
	for k, v := range deploy.Inputs {
		if s, ok := v.(string); ok {
			switch classifyInputValue(s) {
			case inputPassthrough:
				continue // emitted directly in with:
			case inputStateRef:
				// Resolved per-env below in env-specific maps; default state
				// refs without an env anchor are left as-is for validation to
				// flag. Skip from default so a wrong default can't leak.
				continue
			}
		}
		out[k] = v
	}
	return out
}

// matrixEnvInputs returns env_inputs with passthrough keys removed and state.*
// references resolved at generation time per environment. envNames seeds the
// environment set (the manifest's environments plus every env_inputs key) so
// default-level state refs resolve into each env entry. Shared by the promote
// and hotfix generators.
func matrixEnvInputs(deploy *config.DeployConfig, envNames []string, state map[string]*config.EnvState) map[string]map[string]interface{} {
	out := make(map[string]map[string]interface{})
	seed := make(map[string]struct{})
	for env := range deploy.EnvInputs {
		seed[env] = struct{}{}
	}
	for _, env := range envNames {
		seed[env] = struct{}{}
	}
	for env := range seed {
		merged := make(map[string]interface{})
		// Default-level state refs resolve per env. An unresolved ref keeps
		// the raw expression: the deploy must not silently run without its
		// configured input, and the surviving ${{ state.* }} text fails
		// loudly at workflow parse.
		for k, v := range deploy.Inputs {
			if s, ok := v.(string); ok && classifyInputValue(s) == inputStateRef {
				if resolved, rerr := resolveInputValue(s, state); rerr == nil {
					merged[k] = resolved
				} else {
					merged[k] = s
				}
			}
		}
		for k, v := range deploy.EnvInputs[env] {
			if s, ok := v.(string); ok {
				switch classifyInputValue(s) {
				case inputPassthrough:
					continue
				case inputStateRef:
					if resolved, rerr := resolveInputValue(s, state); rerr == nil {
						merged[k] = resolved
					} else {
						// Keep the unresolved expression visible rather than
						// silently dropping the input.
						merged[k] = s
					}
					continue
				}
			}
			merged[k] = v
		}
		if len(merged) > 0 {
			out[env] = merged
		}
	}
	return out
}

// matrixInputsJSON serializes a deploy's default inputs and env_inputs as
// compact JSON (passthrough expressions excluded; state.* refs resolved
// per-env into env_inputs). Shared by the promote and hotfix generators: both
// route the same JSON through step env: indirection.
func matrixInputsJSON(deploy *config.DeployConfig, envNames []string, state map[string]*config.EnvState) (string, string) {
	defaultInputsJSON, err := json.Marshal(matrixDefaultInputs(deploy))
	if err != nil {
		defaultInputsJSON = []byte("{}")
	}
	envInputsJSON, err := json.Marshal(matrixEnvInputs(deploy, envNames, state))
	if err != nil {
		envInputsJSON = []byte("{}")
	}
	return string(defaultInputsJSON), string(envInputsJSON)
}

// writeMatrixBuildingLogic generates the bash logic that resolves a deploy's
// inputs for each promotion. It iterates through promotions and builds
// resolved input entries (defaults merged with env-specific overrides, the
// special variables substituted, and the promotion's environment and sha
// carried on the entry). perEnv selects what happens to each resolved entry:
// appended to the deploy's matrix array (the matrix mode, retries 0), or
// written as a per-environment preflight output plus collected into the envs
// list (the per-environment fan-out mode, retries > 0, #626).
//
// The serialized input JSON carries operator-authored values verbatim, so
// it must never sit inside a shell quote literal in the script (a single
// quote in an ordinary value would break parsing; a crafted value would
// execute). The step env: map carries the JSON and the script reads it
// back through quoted variable references.
func (g *PromoteGenerator) writeMatrixBuildingLogic(sb *strings.Builder, d *config.DeployConfig, outputName string, perEnv bool) {
	upper := strings.ToUpper(outputName)
	fmt.Fprintf(sb, "          DEFAULT_INPUTS=\"$DEFAULT_INPUTS_%s\"\n", upper)
	fmt.Fprintf(sb, "          ENV_INPUTS=\"$ENV_INPUTS_%s\"\n", upper)
	sb.WriteString("          \n")
	sb.WriteString("          # Iterate through promotions\n")
	sb.WriteString("          FIRST=true\n")
	sb.WriteString("          for PROMO in $(echo \"$PROMOTIONS\" | jq -c '.[]'); do\n")
	sb.WriteString("            ENV=$(echo \"$PROMO\" | jq -r '.environment')\n")
	sb.WriteString("            SHA=$(echo \"$PROMO\" | jq -r '.sha')\n")
	sb.WriteString("            VERSION=$(echo \"$PROMO\" | jq -r '.version')\n")
	sb.WriteString("            \n")
	sb.WriteString("            # Merge default inputs with env-specific overrides\n")
	sb.WriteString("            RESOLVED=$(echo \"$DEFAULT_INPUTS\" | jq -c \".\")\n")
	sb.WriteString("            ENV_OVERRIDE=$(echo \"$ENV_INPUTS\" | jq -c --arg env \"$ENV\" '.[$env] // {}')\n")
	sb.WriteString("            RESOLVED=$(echo \"$RESOLVED\" | jq -c --argjson override \"$ENV_OVERRIDE\" '. + $override')\n")
	sb.WriteString("            \n")
	sb.WriteString("            # Substitute special variables\n")
	sb.WriteString("            RESOLVED=$(echo \"$RESOLVED\" | jq -c \\\n")
	sb.WriteString("              --arg env \"$ENV\" \\\n")
	sb.WriteString("              --arg sha \"$SHA\" \\\n")
	sb.WriteString("              --arg version \"$VERSION\" \\\n")
	sb.WriteString("              'walk(if type == \"string\" then \n")
	sb.WriteString("                gsub(\"\\\\$\\\\{\\\\{ matrix.environment \\\\}\\\\}\"; $env) |\n")
	sb.WriteString("                gsub(\"\\\\$\\\\{\\\\{ matrix.sha \\\\}\\\\}\"; $sha) |\n")
	sb.WriteString("                gsub(\"\\\\$\\\\{\\\\{ matrix.version \\\\}\\\\}\"; $version)\n")
	sb.WriteString("              else . end)')\n")
	sb.WriteString("            \n")
	sb.WriteString("            # Carry the per-promotion environment and sha on the matrix entry so\n")
	sb.WriteString("            # the deploy job name and its environment/sha with: inputs resolve.\n")
	sb.WriteString("            RESOLVED=$(echo \"$RESOLVED\" | jq -c \\\n")
	sb.WriteString("              --arg env \"$ENV\" \\\n")
	sb.WriteString("              --arg sha \"$SHA\" \\\n")
	sb.WriteString("              '. + {environment: $env, sha: $sha}')\n")
	sb.WriteString("            \n")
	if perEnv {
		if g.releaseDisabled() {
			// Deploy-only plans carry per-hop membership: a promotion may plan
			// this deploy into some hops and not others (the hop's trigger
			// scope saw no changes), so the entry is emitted and the
			// environment collected only when the plan's expected_deploys
			// includes this deploy. Unplanned neighbors skip via the job gate,
			// which no sink counts as failure.
			fmt.Fprintf(sb, "            PLANNED=$(echo \"$PROMO\" | jq -r '.expected_deploys // []')\n")
			// Guarded assignment, not a test-condition substitution: a failed jq
			// (malformed plan JSON) must fail the step under set -e, never yield
			// an empty comparison that lets an unplanned deploy proceed.
			fmt.Fprintf(sb, "            PLANNED_MEMBER=$(echo \"$PLANNED\" | jq -r 'index(%q) == null')\n", d.Name)
			fmt.Fprintf(sb, "            if [ \"$PLANNED_MEMBER\" = \"true\" ]; then continue; fi\n")
		}
		sb.WriteString("            # Emit the resolved inputs under this promotion's environment\n")
		sb.WriteString("            # (hyphens folded to underscores in the output key, matching the\n")
		sb.WriteString("            # deploy-name folding the preflight outputs use) and collect the\n")
		sb.WriteString("            # environment into the fan-out list the per-environment jobs gate\n")
		sb.WriteString("            # on. The publish \"release\" marker promotion is carried verbatim,\n")
		sb.WriteString("            # mirroring the matrix: it is not a declared environment, so no\n")
		sb.WriteString("            # job gates on it.\n")
		sb.WriteString("            ENV_KEY=${ENV//-/_}\n")
		fmt.Fprintf(sb, "            echo \"deploy_%s_inputs_${ENV_KEY}=$RESOLVED\" >> \"$GITHUB_OUTPUT\"\n", outputName)
		sb.WriteString("            if [ \"$FIRST\" = \"true\" ]; then\n")
		fmt.Fprintf(sb, "              ENVS_%s=\"${ENVS_%s}\\\"$ENV\\\"\"\n", upper, upper)
		sb.WriteString("              FIRST=false\n")
		sb.WriteString("            else\n")
		fmt.Fprintf(sb, "              ENVS_%s=\"${ENVS_%s},\\\"$ENV\\\"\"\n", upper, upper)
		sb.WriteString("            fi\n")
	} else {
		sb.WriteString("            # Add to matrix (with comma separator)\n")
		sb.WriteString("            if [ \"$FIRST\" = \"true\" ]; then\n")
		fmt.Fprintf(sb, "              MATRIX_%s=\"${MATRIX_%s}${RESOLVED}\"\n", upper, upper)
		sb.WriteString("              FIRST=false\n")
		sb.WriteString("            else\n")
		fmt.Fprintf(sb, "              MATRIX_%s=\"${MATRIX_%s},${RESOLVED}\"\n", upper, upper)
		sb.WriteString("            fi\n")
	}
	sb.WriteString("          done\n")
	sb.WriteString("          \n")
}

func (g *PromoteGenerator) writeHeader(sb *strings.Builder) {
	sb.WriteString(GeneratedFileMarker + "\n")
	fmt.Fprintf(sb, "# Regenerate with: cascade generate-workflow --config %s\n", g.getManifestFilePath())
	sb.WriteString("#\n")

	// Document environments
	sb.WriteString("# Environments: ")
	for i, env := range g.config.EnvironmentNames() {
		if i > 0 {
			sb.WriteString(" → ")
		}
		sb.WriteString(env)
	}
	sb.WriteString("\n#\n")

	// Document promotion modes
	sb.WriteString("# Promotion modes:\n")
	sb.WriteString("#   default  - Sequential single-step promotion (each env → immediate next)\n")
	sb.WriteString("#              Supports --force to continue on failure\n")
	sb.WriteString("#   cascade  - Atomic cascade from source to target (e.g., dev-to-prod)\n")
	sb.WriteString("#              All intermediate environments updated with same artifact\n")
	sb.WriteString("#              Fails entirely if any step fails (no partial state)\n")
	sb.WriteString("#\n")
	sb.WriteString("# Release states (role, or position when no role is set):\n")
	if len(g.config.Environments) >= 2 {
		fmt.Fprintf(sb, "#   %s = prerelease\n", g.config.PrereleaseEnvironment())
		fmt.Fprintf(sb, "#   %s = released\n", g.config.ReleaseEnvironment())
	}
	sb.WriteString("#\n")

	// Document cascade targets. Disabled promotion plans over the filtered
	// ladder (the "release" marker is not a promotion endpoint), so the
	// documented targets are the ones the runtime accepts.
	cascadeTargets := g.config.GetCascadeTargets()
	if g.releaseDisabled() {
		cascadeTargets = g.config.PromotionLadderOptions()
	}
	if len(cascadeTargets) > 0 {
		sb.WriteString("# Cascade targets (for cascade mode):\n")
		for _, ct := range cascadeTargets {
			fmt.Fprintf(sb, "#   %-16s - Promotes %s → %s", ct.Name, ct.FromEnv, ct.ToEnv)
			if len(ct.EnvsToUpdate) > 1 {
				fmt.Fprintf(sb, " (also updates %s)", strings.Join(ct.EnvsToUpdate[:len(ct.EnvsToUpdate)-1], ", "))
			}
			sb.WriteString("\n")
		}
		sb.WriteString("#\n")
	}

	// Document breaking change gate
	sb.WriteString("# Breaking changes:\n")
	sb.WriteString("#   Breaking changes block at: pre-release → release AND release → prod\n")
	sb.WriteString("#   Check 'allow_breaking_changes' to proceed with breaking changes.\n")
	sb.WriteString("\n")
}

func (g *PromoteGenerator) writeWorkflowTriggers(sb *strings.Builder) {
	if g.componentName != "" {
		fmt.Fprintf(sb, "name: Promote (%s)\n\n", g.componentName)
	} else {
		sb.WriteString("name: Promote\n\n")
	}
	sb.WriteString("on:\n")
	sb.WriteString("  workflow_dispatch:\n")
	sb.WriteString("    inputs:\n")

	// Promotion mode input - default (sequential) plus all cascade targets
	sb.WriteString("      mode:\n")
	sb.WriteString("        description: 'Promotion mode - default (sequential) or select a cascade target'\n")
	sb.WriteString("        type: choice\n")
	sb.WriteString("        required: true\n")
	sb.WriteString("        options:\n")
	sb.WriteString("          - default\n")
	// Disabled promotion offers only the filtered ladder's targets: the
	// "release" marker cannot be an endpoint, so it is not offered.
	cascadeTargets := g.config.GetCascadeTargets()
	if g.releaseDisabled() {
		cascadeTargets = g.config.PromotionLadderOptions()
	}
	for _, ct := range cascadeTargets {
		fmt.Fprintf(sb, "          - %s\n", ct.Name)
	}
	sb.WriteString("        default: default\n")

	// Force flag (only used when mode=default)
	sb.WriteString("      force:\n")
	sb.WriteString("        description: 'Continue on failure (default mode only)'\n")
	sb.WriteString("        type: boolean\n")
	sb.WriteString("        default: false\n")

	// Breaking changes checkbox
	sb.WriteString("      allow_breaking_changes:\n")
	sb.WriteString("        description: 'Required if promoting breaking changes past pre-release → release'\n")
	sb.WriteString("        type: boolean\n")
	sb.WriteString("        default: false\n")

	// Dry run option
	sb.WriteString("      dry_run:\n")
	sb.WriteString("        description: 'Dry run mode'\n")
	sb.WriteString("        type: boolean\n")
	sb.WriteString("        default: false\n")

	// Selective deploys input
	sb.WriteString("      deploys:\n")
	sb.WriteString("        description: 'Deploys to promote (comma-separated names or \"all\")'\n")
	sb.WriteString("        type: string\n")
	sb.WriteString("        default: 'all'\n")

	// Rollback on failure option
	sb.WriteString("      rollback_on_failure:\n")
	sb.WriteString("        description: 'Revert successful deploys if any fails (atomic promotion)'\n")
	sb.WriteString("        type: boolean\n")
	sb.WriteString("        default: true\n")

	// Allow downgrade option
	sb.WriteString("      allow_downgrade:\n")
	sb.WriteString("        description: 'Permit promoting an older version (downgrade); prod always requires this'\n")
	sb.WriteString("        type: boolean\n")
	sb.WriteString("        default: false\n")

	// Per-deploy checkboxes (kept for backwards compatibility, deprecated)
	if len(g.config.Deploys) > 0 {
		sb.WriteString("      # Per-deploy selection (deprecated, use 'deploys' input instead)\n")
		for _, d := range g.config.Deploys {
			fmt.Fprintf(sb, "      deploy_%s:\n", d.Name)
			fmt.Fprintf(sb, "        description: '[Deprecated] Include %s deployment'\n", d.Name)
			sb.WriteString("        type: boolean\n")
			sb.WriteString("        default: true\n")
		}
	}
	sb.WriteString("\n")

	// Default to a least-privilege top-level block: reads only. The finalize job
	// carries the write scopes it needs (contents: write for state commits,
	// actions: write to dispatch the Release workflow, and deployments: write
	// when the GitHub Deployments API is enabled). A deploy callback's own scopes
	// (e.g. id-token: write for OIDC) are scoped to its caller job via
	// writeCallbackPermissions.
	base := [][2]string{
		{"contents", "read"},
	}
	writeTopLevelPermissions(sb, base)
}

func (g *PromoteGenerator) writeJobs(sb *strings.Builder) error {
	sb.WriteString("jobs:\n")
	// Release-disabled multi-hop promotion takes its own static per-destination
	// graph: every (deploy, destination) pair is a static job chain behind an
	// explicit barrier, so the hops sequence and every rollback binds the
	// revision it must restore. The enabled shapes below stay byte-stable.
	if g.deployOnly != nil {
		return g.writeDeployOnlyJobs(sb, g.deployOnly)
	}
	g.writePreflightJob(sb)
	g.writePromoteJob(sb)
	if err := g.writeDeployJobs(sb); err != nil {
		return err
	}
	g.writeRollbackJobs(sb)
	g.writeFinalizeJob(sb)
	return nil
}

func (g *PromoteGenerator) writePreflightJob(sb *strings.Builder) {
	sb.WriteString("  preflight:\n")
	sb.WriteString("    name: Pre-flight Check\n")
	sb.WriteString("    runs-on: ubuntu-latest\n")
	sb.WriteString("    outputs:\n")
	// All outputs come from the CLI now
	sb.WriteString("      source_env: ${{ steps.preflight.outputs.source_env }}\n")
	sb.WriteString("      target_env: ${{ steps.preflight.outputs.target_env }}\n")
	sb.WriteString("      source_sha: ${{ steps.preflight.outputs.source_sha }}\n")
	sb.WriteString("      source_version: ${{ steps.preflight.outputs.source_version }}\n")
	sb.WriteString("      source_image_tag: ${{ steps.preflight.outputs.source_image_tag }}\n")
	sb.WriteString("      source_image_digest: ${{ steps.preflight.outputs.source_image_digest }}\n")
	sb.WriteString("      changelog_base_sha: ${{ steps.preflight.outputs.changelog_base_sha }}\n")
	sb.WriteString("      rollback_sha: ${{ steps.preflight.outputs.rollback_sha }}\n")
	sb.WriteString("      rollback_on_failure: ${{ steps.preflight.outputs.rollback_on_failure }}\n")
	sb.WriteString("      envs_to_update: ${{ steps.preflight.outputs.envs_to_update }}\n")
	sb.WriteString("      skipped_envs: ${{ steps.preflight.outputs.skipped_envs }}\n")
	sb.WriteString("      deploys_to_run: ${{ steps.preflight.outputs.deploys_to_run }}\n")
	sb.WriteString("      external_deploys_to_run: ${{ steps.preflight.outputs.external_deploys_to_run }}\n")
	sb.WriteString("      is_prerelease_env: ${{ steps.preflight.outputs.is_prerelease_env }}\n")
	sb.WriteString("      is_final_env: ${{ steps.preflight.outputs.is_final_env }}\n")
	sb.WriteString("      is_cascade: ${{ steps.preflight.outputs.is_cascade }}\n")
	sb.WriteString("      release_action: ${{ steps.preflight.outputs.release_action }}\n")
	sb.WriteString("      has_prod_deployment: ${{ steps.preflight.outputs.has_prod_deployment }}\n")
	sb.WriteString("      prod_sha: ${{ steps.preflight.outputs.prod_sha }}\n")
	sb.WriteString("      prod_version: ${{ steps.preflight.outputs.prod_version }}\n")
	sb.WriteString("      has_breaking: ${{ steps.preflight.outputs.has_breaking }}\n")
	sb.WriteString("      can_proceed: ${{ steps.preflight.outputs.can_proceed }}\n")
	sb.WriteString("      promotion_result: ${{ steps.preflight.outputs.promotion_result }}\n")

	// Deploy-only handshake outputs (release_build.disabled preflight): the
	// deploy/rollback job gates and the finalize consume these. Emitted only
	// in disabled mode, matching the flag the preflight step passes.
	if g.releaseDisabled() {
		sb.WriteString("      deploy_only_v1: ${{ steps.preflight.outputs.deploy_only_v1 }}\n")
		sb.WriteString("      plan_digest: ${{ steps.preflight.outputs.plan_digest }}\n")
		sb.WriteString("      cli_sha256: ${{ steps.preflight.outputs.cli_sha256 }}\n")
		for _, d := range g.config.Deploys {
			key := strings.ToUpper(strings.ReplaceAll(d.Name, "-", "_"))
			fmt.Fprintf(sb, "      deploy_rollback_shas_%s: ${{ steps.preflight.outputs.deploy_rollback_shas_%s }}\n", key, key)
		}
		for _, ext := range g.config.External {
			for _, d := range ext.Deploys {
				key := strings.ToUpper(strings.ReplaceAll(d.Name, "-", "_"))
				fmt.Fprintf(sb, "      deploy_rollback_shas_%s: ${{ steps.preflight.outputs.deploy_rollback_shas_%s }}\n", key, key)
			}
		}
	}

	// Add build-matrices outputs for each deploy with inputs: the matrix at
	// retries 0, or (retries > 0, #626) the per-environment fan-out contract —
	// the promotion-target envs list the jobs gate on, plus each target's
	// resolved-input JSON. The release-disabled static graph takes the
	// fan-out contract for EVERY deploy: each (deploy, destination) pair is
	// a static job gated on the envs list and bound to the hop's resolved
	// inputs, so a no-input deploy still needs both outputs exposed at the
	// job level (the step emits them whenever the fan-out shape is active).
	for _, d := range g.config.Deploys {
		outputName := strings.ReplaceAll(d.Name, "-", "_")
		if g.perEnvFanOut(&d) {
			fmt.Fprintf(sb, "      deploy_%s_envs: ${{ steps.build-matrices.outputs.deploy_%s_envs }}\n", outputName, outputName)
			for _, env := range g.perEnvTargetEnvs() {
				envKey := strings.ReplaceAll(env, "-", "_")
				fmt.Fprintf(sb, "      deploy_%s_inputs_%s: ${{ steps.build-matrices.outputs.deploy_%s_inputs_%s }}\n",
					outputName, envKey, outputName, envKey)
			}
		} else if len(d.Inputs) > 0 {
			fmt.Fprintf(sb, "      deploy_%s_matrix: ${{ steps.build-matrices.outputs.deploy_%s_matrix }}\n", outputName, outputName)
		}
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

	// Single CLI call does everything
	sb.WriteString("      - name: Run Preflight\n")
	sb.WriteString("        id: preflight\n")
	sb.WriteString("        env:\n")
	sb.WriteString("          PROMOTION_MODE: ${{ github.event.inputs.mode }}\n")
	sb.WriteString("          PROMOTION_FORCE: ${{ github.event.inputs.force }}\n")
	sb.WriteString("          ALLOW_BREAKING: ${{ github.event.inputs.allow_breaking_changes }}\n")
	sb.WriteString("          DEPLOYS: ${{ github.event.inputs.deploys }}\n")
	sb.WriteString("          ROLLBACK_ON_FAILURE: ${{ github.event.inputs.rollback_on_failure }}\n")
	sb.WriteString("          ALLOW_DOWNGRADE: ${{ github.event.inputs.allow_downgrade }}\n")
	for _, d := range g.config.Deploys {
		fmt.Fprintf(sb, "          DEPLOY_%s: ${{ github.event.inputs.deploy_%s }}\n",
			strings.ToUpper(strings.ReplaceAll(d.Name, "-", "_")), d.Name)
	}
	sb.WriteString("        run: |\n")
	fmt.Fprintf(sb, "          cascade promote preflight \\\n")
	fmt.Fprintf(sb, "            --mode \"${PROMOTION_MODE:-default}\" \\\n")
	sb.WriteString("            --force=\"${PROMOTION_FORCE:-false}\" \\\n")
	fmt.Fprintf(sb, "            --config %s \\\n", g.getManifestFilePath())
	g.writeComponentFlag(sb, "            ")
	sb.WriteString("            --allow-breaking=\"${ALLOW_BREAKING:-false}\" \\\n")
	sb.WriteString("            --deploys=\"${DEPLOYS:-all}\" \\\n")
	sb.WriteString("            --rollback-on-failure=\"${ROLLBACK_ON_FAILURE:-true}\" \\\n")
	sb.WriteString("            --allow-downgrade=\"${ALLOW_DOWNGRADE:-false}\" \\\n")
	// The deploy-only handshake rides every disabled-mode preflight: it proves
	// the resolved config disables release management, annotates the plan per
	// hop, and emits the digest and binary identity the finalize requires. An
	// installed cascade older than the handshake rejects the unknown flag, so
	// an old pin fails the preflight step BEFORE any deploy job can run
	// (every deploy job needs: preflight) — the documented upgrade path is to
	// bump cli_version and regenerate together.
	if g.releaseDisabled() {
		sb.WriteString("            --require-deploy-only-v1 \\\n")
	}
	sb.WriteString("            --gha-output\n")

	// Fail if cannot proceed
	sb.WriteString("      - name: Fail if Cannot Proceed\n")
	sb.WriteString("        if: steps.preflight.outputs.can_proceed == 'false'\n")
	sb.WriteString("        run: exit 1\n")

	// Add matrix building step for deploys with inputs (still needed for deploy jobs)
	g.writeMatrixBuildingStep(sb)

	sb.WriteString("\n")
}

func (g *PromoteGenerator) writePromoteJob(sb *strings.Builder) {
	sb.WriteString("  promote:\n")
	sb.WriteString("    name: Promote\n")
	sb.WriteString("    needs: preflight\n")
	sb.WriteString("    if: ${{ github.event.inputs.dry_run != 'true' }}\n")
	sb.WriteString("    runs-on: ubuntu-latest\n")
	sb.WriteString("    steps:\n")
	writeMintSteps(sb, g.config, "      ", seamRelease)
	writeActionStep(sb, g.config, "      ", actionCheckout)
	writeSetupCLIStep(sb, setupCLIStep{
		installMode:        g.installMode,
		ref:                g.getCLIRef(),
		version:            g.config.GetCLIVersion(),
		source:             g.config.GetCLISource(),
		token:              g.getReleaseTokenRef(),
		tokenBeforeVersion: true,
	})
	sb.WriteString("      - name: Validate Promotion\n")
	// The mode input is untrusted workflow_dispatch data. GitHub expands ${{ ... }}
	// into the run: script before the shell runs it, so a mode value carrying shell
	// metacharacters would break out of the echo. Bind it to env: and print the
	// quoted shell variable instead.
	sb.WriteString("        env:\n")
	sb.WriteString("          MODE: ${{ github.event.inputs.mode }}\n")
	sb.WriteString("        run: |\n")
	sb.WriteString("          echo \"Promotion validated by preflight job\"\n")
	sb.WriteString("          echo \"Mode: $MODE\"\n")
	sb.WriteString("          echo \"Source: ${{ needs.preflight.outputs.source_env }}\"\n")
	sb.WriteString("          echo \"Final Env: ${{ needs.preflight.outputs.target_env }}\"\n")
	sb.WriteString("          echo \"::notice::Promotion validation completed successfully\"\n\n")
}

// writeDeployStrategyOptions emits the fail-fast and (when set) max-parallel
// lines inside a strategy: block. It must be called after the caller writes
// "    strategy:\n". The fail-fast default is false (preserves historical
// behaviour for callers that have no rollout config).
func (g *PromoteGenerator) writeDeployStrategyOptions(sb *strings.Builder, rollout *config.RolloutConfig) {
	failFast := false
	if rollout != nil && rollout.FailFast != nil {
		failFast = *rollout.FailFast
	}
	if failFast {
		sb.WriteString("      fail-fast: true\n")
	} else {
		sb.WriteString("      fail-fast: false\n")
	}
	if rollout != nil && rollout.MaxParallel > 0 {
		fmt.Fprintf(sb, "      max-parallel: %d\n", rollout.MaxParallel)
	}
}

// promoteJobChain is one retry-aware job chain a promote result sink reasons
// about: a base job plus its retry shims. retryShimJobIDs is the single
// source of truth for the shim ids, so a sink's needs: list and its if:
// condition can never reference different ladders.
type promoteJobChain struct {
	jobID   string
	retries int
}

// jobIDs returns the chain's job ids in ladder order (base first).
func (c promoteJobChain) jobIDs() []string {
	return append([]string{c.jobID}, retryShimJobIDs(c.jobID, c.retries)...)
}

// perEnvTargetEnvs returns the environments a promote deploy can be promoted
// into: every declared environment except the first, which is the promotion
// source and never a target.
func (g *PromoteGenerator) perEnvTargetEnvs() []string {
	envs := g.config.EnvironmentNames()
	if len(envs) <= 1 {
		return nil
	}
	return envs[1:]
}

// useDeployOnlyGraph reports whether the promote workflow takes the
// release-disabled static per-destination graph: release management is
// disabled, at least one promotion target exists on the filtered ladder, and
// at least one local deploy is configured. In this graph every (deploy,
// destination) pair is a static job chain behind an explicit per-destination
// barrier, so a multi-hop plan sequences its hops and carries per-hop
// rollback identities; the enabled matrix/per-env shapes are not emitted at
// all. A disabled manifest without promotion targets (single environment) or
// without deploys keeps the shared shape: there is no multi-hop plan to
// sequence, and the shared finalize's deploy-only path already holds every
// pointer for an empty or filtered plan.
func (g *PromoteGenerator) useDeployOnlyGraph() bool {
	return g.releaseDisabled() && len(g.config.Deploys) > 0 && len(g.promotionDestinations()) > 0
}

// promotionDestinations returns the promotion target environments of the
// release-disabled ladder in hop order: every filtered-ladder environment
// except the first. PromotionLadderNames (not EnvironmentNames) is the source
// so a literal "release" marker entry is never a destination: the marker is
// release-management bookkeeping a disabled manifest never maintains, and no
// preflight plan ever contains it.
func (g *PromoteGenerator) promotionDestinations() []string {
	envs := g.config.PromotionLadderNames()
	if len(envs) <= 1 {
		return nil
	}
	return envs[1:]
}

// deployOnlyPair is one static (deploy, destination) job family of the
// release-disabled graph. The catalogue is built once per Generate and drives
// every job id, needs: list, export key, gate and rollback binding in the
// graph, so the emitted needs: lists and the conditions reading them can
// never drift apart (the unexported-output and wrong-job-id class the
// promote graph review demonstrated).
type deployOnlyPair struct {
	deploy *config.DeployConfig
	// deployKey/envKey are the upper-underscore forms used in env var and
	// output names (DEPLOY_RESULT_APP__TEST); raw names go into job ids and
	// the JSON map keys the preflight handshake emits.
	deployKey string
	env       string
	envKey    string
	jobID     string
	barrierID string
}

// deployOnlyGraph is the ordered static catalogue of one release-disabled
// promote graph: every destination of the filtered ladder in hop order, the
// (deploy, destination) pairs behind each, and the derived job ids.
type deployOnlyGraph struct {
	dests       []string
	pairsByDest map[string][]deployOnlyPair
	pairList    []deployOnlyPair
	barriers    map[string]string
	lastBarrier string
}

// buildDeployOnlyGraph constructs the static catalogue and refuses the
// shapes the graph cannot represent before any workflow text is written.
// The refusals repeat on the resolved preflight (the same checks live in the
// promote preflight handshake) so an old generated workflow running a new
// CLI also fails before any callback or state write.
func (g *PromoteGenerator) buildDeployOnlyGraph() (*deployOnlyGraph, error) {
	if err := validateDeployOnlyConfig(g.config); err != nil {
		return nil, err
	}
	if err := validateDeployOnlyGraphShape(g.config); err != nil {
		return nil, err
	}
	graph := &deployOnlyGraph{
		dests:       g.promotionDestinations(),
		pairsByDest: make(map[string][]deployOnlyPair),
		barriers:    make(map[string]string),
	}
	seenJobIDs := make(map[string]string)
	// newKeySet returns one fold-refusal domain over (key, owner) pairs: the
	// shared check every identifier namespace reuses. Deploy keys and
	// environment keys share one domain (they always have); composed pair
	// keys get their own, because a deploy's bare key and a pair's composed
	// key live in different variable families and must not over-refuse each
	// other.
	newKeySet := func(domain string) func(string, string) error {
		seen := make(map[string]string)
		return func(key, owner string) error {
			if prev, ok := seen[key]; ok {
				return fmt.Errorf("release_build.disabled promotion: identifier %q is ambiguous: %q and %q fold to the same %s; rename one so every deploy and environment has a distinct key", key, prev, owner, domain)
			}
			seen[key] = owner
			return nil
		}
	}
	takeKey := newKeySet("env var key")
	takePairKey := newKeySet("composed pair key")
	// claimJob registers one emitted job id. GitHub folds job keys
	// case-insensitively and refuses duplicate ones at parse, so the fold is
	// case-insensitive, and the catalogue covers every emitted id — a retry
	// shim is named after its base (<base>-retry-1), so a destination literally
	// named "test-retry-1" produces a base id equal to the plain destination's
	// first shim, and a pair's compensation job is named the same way.
	claimJob := func(jobID, owner string) error {
		key := strings.ToLower(jobID)
		if prev, ok := seenJobIDs[key]; ok {
			return fmt.Errorf("release_build.disabled promotion: job id %q from %s collides with %s; rename one so every emitted job id is distinct case-insensitively", jobID, owner, prev)
		}
		seenJobIDs[key] = owner
		return nil
	}
	for _, d := range g.config.Deploys {
		if err := takeKey(deployResultKey(d.Name), "deploy "+d.Name); err != nil {
			return nil, err
		}
	}
	for _, env := range graph.dests {
		if err := takeKey(pairEnvKey(env), "environment "+env); err != nil {
			return nil, err
		}
		graph.barriers[env] = "barrier-" + env
		if err := claimJob(graph.barriers[env], "the barrier for environment "+env); err != nil {
			return nil, err
		}
		for i := range g.config.Deploys {
			d := &g.config.Deploys[i]
			pair := deployOnlyPair{
				deploy:    d,
				deployKey: deployResultKey(d.Name),
				env:       env,
				envKey:    pairEnvKey(env),
				jobID:     fmt.Sprintf("deploy-%s-to-%s", d.Name, env),
			}
			pair.barrierID = graph.barriers[env]
			// The full composed pair key: the finalize reads one
			// DEPLOY_RESULT_<DEPLOY>__<ENV> variable per pair, so two pairs
			// whose distinct halves join identically (deploy "api" in "b--c"
			// and deploy "api--b" in "c") would share one result variable and
			// one rollback key. The composed collision is refused alongside the
			// per-half ones, and the same check rides the runtime handshake.
			if err := takePairKey(pair.deployKey+"__"+pair.envKey, "deploy "+d.Name+" in "+env); err != nil {
				return nil, err
			}
			if err := claimJob(pair.jobID, "deploy "+d.Name+" in "+env); err != nil {
				return nil, err
			}
			for _, shim := range retryShimJobIDs(pair.jobID, d.Retries) {
				if err := claimJob(shim, "a retry of deploy "+d.Name+" in "+env); err != nil {
					return nil, err
				}
			}
			if err := claimJob("rollback-"+d.Name+"-to-"+env, "the compensation for deploy "+d.Name+" in "+env); err != nil {
				return nil, err
			}
			graph.pairsByDest[env] = append(graph.pairsByDest[env], pair)
			graph.pairList = append(graph.pairList, pair)
		}
	}
	graph.lastBarrier = graph.barriers[graph.dests[len(graph.dests)-1]]
	return graph, nil
}

// deployResultKey folds a deploy name into the env var key its results and
// handshake outputs use (hyphens to underscores, uppercased) - the same
// folding pairResultEnv applies when the finalize reads them.
func deployResultKey(name string) string {
	return strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
}

// pairEnvKey folds an environment name the same way for the env half of a
// pair key.
func pairEnvKey(name string) string {
	return strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
}

// validateDeployOnlyConfig refuses the manifest shapes the release-disabled
// promotion graph cannot represent, before any workflow text is written.
// Each refusal names the operator decision the shape needs instead of being
// silently dropped. The same checks ride the promote preflight handshake, so
// an old generated workflow running a new CLI refuses before any callback.
func validateDeployOnlyConfig(cfg *config.TrunkConfig) error {
	var errs []string
	// External deploy lanes: the deploy-only graph binds every hop to a
	// local (deploy, environment) pair with its own pre-operation revision,
	// rollback identity and per-hop result. The external config carries none
	// of that (no per-hop revision, no recorded prior identity, no External
	// state binding), so a disabled manifest with external deploy lanes
	// cannot be promoted soundly until that contract exists. External BUILD
	// callbacks are unaffected: only deploy lanes are refused.
	external := 0
	for _, ext := range cfg.External {
		external += len(ext.Deploys)
	}
	if external > 0 {
		errs = append(errs, fmt.Sprintf("release_build.disabled promotion cannot represent external deploy lanes (a per-hop revision, rollback identity and recorded state do not exist for them); remove the external deploys block or re-enable release management (%d external deploy(s) configured)", external))
	}
	if len(errs) > 0 {
		return fmt.Errorf("release_build.disabled promotion refusers:\n  - %s", strings.Join(errs, "\n  - "))
	}
	return nil
}

// validateDeployOnlyGraphShape refuses the per-deploy manifest shapes the
// static release-disabled graph cannot represent: a rollout strategy
// (matrix-only fail-fast/max-parallel semantics), an operator-wired reserved
// input (which would override the per-hop identity the graph binds), and
// ambiguous identifier mappings (two deploys or environments folding to the
// same env var key, two pairs composing the same DEPLOY_RESULT key, or two
// emitted job ids colliding case-insensitively). Called with the
// graph construction, so a single-environment disabled manifest that keeps
// the shared matrix shape is not refused for shapes that shape can
// represent.
func validateDeployOnlyGraphShape(cfg *config.TrunkConfig) error {
	var errs []string
	for i := range cfg.Deploys {
		d := &cfg.Deploys[i]
		// Rollout strategy is a matrix knob (fail-fast/max-parallel over the
		// matrix legs). The disabled graph replaces the matrix with static
		// per-destination jobs, so a rollout config that would change the
		// execution shape has no representation; a default-valued one is a
		// no-op and stays allowed.
		if r := d.Rollout; r != nil && (r.MaxParallel > 0 || (r.FailFast != nil && *r.FailFast)) {
			errs = append(errs, fmt.Sprintf("deploy-%s sets a rollout strategy (fail-fast/max-parallel) that the release_build.disabled per-destination graph cannot represent; remove the rollout block or re-enable release management", d.Name))
		}
		// The per-hop identity is the graph's own binding: every (deploy,
		// environment) pair receives its hop's environment and revision. An
		// operator-wired environment or sha input would override that
		// identity with one static value on every hop.
		for _, reserved := range []string{"environment", "sha"} {
			if _, ok := d.Inputs[reserved]; ok {
				errs = append(errs, fmt.Sprintf("deploy-%s wires %q under inputs:, which would override the per-hop %s the release_build.disabled graph binds; remove the input or re-enable release management", d.Name, reserved, reserved))
			}
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("release_build.disabled promotion refusers:\n  - %s", strings.Join(errs, "\n  - "))
	}
	return nil
}

// releaseDisabled reports whether the resolved config disables release
// management (release_build.disabled: true). Disabled promotion emits the
// per-environment fan-out for every deploy regardless of retries or declared
// inputs: a multi-hop plan (dev→test→prod in one invocation) must deploy each
// hop at its own revision, which the single-target jobs cannot express, and
// carries no release-management steps whose scopes or outputs would differ
// per shape.
func (g *PromoteGenerator) releaseDisabled() bool {
	return !g.config.ReleaseEnabled()
}

// promotionChains returns the chains that carry a deploy's promotion legs —
// the jobs whose aggregate result replaces the matrix/single job's result in
// every promote result sink:
//   - retries == 0: the matrix job (declared inputs) or the single deploy
//     job, with no shims — today's shape;
//   - retries > 0 with declared inputs and at least one promotion target:
//     one chain per target;
//   - retries > 0 without declared inputs: the single deploy job's chain.
//
// A single-environment manifest (reachable per component through an
// environments: override) has no promotion target, so its inputs deploy keeps
// the matrix form, whose chain carries no shims (a matrix aggregate cannot be
// retried) and whose sinks keep the bare forms.
//
// The prod-deployment ladder is deliberately NOT a promotion chain: the
// matrix result these chains replace never read it, and the DEPLOY_RESULT
// aggregate keeps that scope.
func (g *PromoteGenerator) promotionChains(d *config.DeployConfig) []promoteJobChain {
	if !g.perEnvFanOut(d) {
		// Release-disabled promotion plans every hop in one invocation, so
		// each hop needs its own chain: the single-target job cannot express
		// "deploy test at the dev revision, then prod at the test revision".
		if g.releaseDisabled() && len(g.perEnvTargetEnvs()) > 0 {
			chains := make([]promoteJobChain, 0, len(g.perEnvTargetEnvs()))
			for _, env := range g.perEnvTargetEnvs() {
				chains = append(chains, promoteJobChain{
					jobID:   fmt.Sprintf("deploy-%s-to-%s", d.Name, env),
					retries: d.Retries,
				})
			}
			return chains
		}
		chainRetries := d.Retries
		if len(d.Inputs) > 0 {
			// The matrix job carries no ladder, so its chain has no shims.
			chainRetries = 0
		}
		return []promoteJobChain{{jobID: fmt.Sprintf("deploy-%s", d.Name), retries: chainRetries}}
	}
	envs := g.perEnvTargetEnvs()
	chains := make([]promoteJobChain, 0, len(envs))
	for _, env := range envs {
		chains = append(chains, promoteJobChain{
			jobID:   fmt.Sprintf("deploy-%s-to-%s", d.Name, env),
			retries: d.Retries,
		})
	}
	return chains
}

// perEnvFanOut reports whether deploy d's promote surface is the
// per-environment fan-out: retries to scope per environment, declared inputs
// to resolve per promotion, and at least one environment to promote into.
// Single-environment manifests reach the promote generator only per component
// (an environments: override); with no promotion target there is nothing a
// retry can be scoped to, so the deploy keeps the matrix form and retries has
// no per-environment surface there.
func (g *PromoteGenerator) perEnvFanOut(d *config.DeployConfig) bool {
	// Release-disabled promotion uses the per-environment fan-out for every
	// deploy with a promotion target, so each hop deploys its own revision;
	// retries and declared inputs no longer gate the shape.
	if g.releaseDisabled() {
		return len(g.perEnvTargetEnvs()) > 0
	}
	return d.Retries > 0 && len(d.Inputs) > 0 && len(g.perEnvTargetEnvs()) > 0
}

// prodChain returns the prod-deployment ladder chain for a local deploy: the
// single source for the prod job's id and retry binding that deployChains,
// finalize's needs: list, the native deployments status, and the prod retry
// ladder all share.
func prodChain(d *config.DeployConfig) promoteJobChain {
	return promoteJobChain{
		jobID:   fmt.Sprintf("deploy-%s-prod", d.Name),
		retries: d.Retries,
	}
}

// deployChains returns every chain emitted for a local deploy: its
// promotion-leg chain(s) followed by the prod-deployment ladder, in the order
// the jobs are emitted (and therefore the order needs: lists them).
func (g *PromoteGenerator) deployChains(d *config.DeployConfig) []promoteJobChain {
	return append(g.promotionChains(d), prodChain(d))
}

// chainsHaveLadder reports whether any of a deploy's promotion chains carry
// retry shims. The sinks use it to pick the aggregate form (retries act on
// this deploy's promotion legs) over the bare per-job form: promotionChains
// encodes ladder presence per chain, so this is the single decision point.
func chainsHaveLadder(chains []promoteJobChain) bool {
	for _, c := range chains {
		if c.retries > 0 {
			return true
		}
	}
	return false
}

// promoteChainFailedCond builds the condition that a chain terminally failed
// for the ROLLBACK gate: the base job failed and no retry shim rescued it. It
// anchors on 'failure' only — not 'cancelled' — because the retry-free gate
// it replaces reads 'failure' only, and a cancelled promote run must not fire
// rollbacks, exactly as before retries existed. Collapses to the bare base
// result at retries 0, so a retry-free manifest emits byte-identical output.
func promoteChainFailedCond(c promoteJobChain) string {
	cond := fmt.Sprintf("needs.%s.result == 'failure'", c.jobID)
	if rescued := retrySucceededCond(c.jobID, c.retries); rescued != "" {
		cond = fmt.Sprintf("(%s && !(%s))", cond, rescued)
	}
	return cond
}

// orGroup joins conditions with " || " and parenthesizes the result whenever
// it is a disjunction that will sit next to && or ||. A single condition that
// is already a self-contained unit — parenthesized by its builder, or a
// simple comparison — passes through bare.
func orGroup(conds []string) string {
	joined := strings.Join(conds, " || ")
	if len(conds) > 1 || (!strings.HasPrefix(joined, "(") && strings.Contains(joined, " || ")) {
		return "(" + joined + ")"
	}
	return joined
}

// promoteAggregateSuccessCond renders the matrix-'success' equivalent for a
// deploy's promotion chains: at least one chain succeeded and none exhausted.
// A chain a retry rescued counts as success; a chain that never ran (its
// environment was not in the promotion) counts as neither. For a single chain
// the exhaustion term is implied by success and omitted.
func promoteAggregateSuccessCond(chains []promoteJobChain) string {
	succs := make([]string, 0, len(chains))
	for _, c := range chains {
		succs = append(succs, effectiveSuccessCond(c.jobID, c.retries))
	}
	if len(chains) == 1 {
		return orGroup(succs)
	}
	exhs := make([]string, 0, len(chains))
	for _, c := range chains {
		exhs = append(exhs, promoteChainFailedCond(c))
	}
	return fmt.Sprintf("%s && !%s", orGroup(succs), orGroup(exhs))
}

// promoteAggregateResultExpr renders DEPLOY_RESULT_<NAME> for a deploy with
// retries: one value across every promotion chain and attempt. 'failure' when
// any chain exhausted — anchored on failure OR cancelled, because the raw
// per-job result this replaces could carry 'cancelled' and the finalize gate
// holds the state write on both — else 'success' when any environment
// succeeded, else 'skipped' (nothing ran).
func promoteAggregateResultExpr(chains []promoteJobChain) string {
	exhs := make([]string, 0, len(chains))
	succs := make([]string, 0, len(chains))
	for _, c := range chains {
		exhs = append(exhs, effectiveFailureOrCancelledCond(c.jobID, c.retries))
		succs = append(succs, effectiveSuccessCond(c.jobID, c.retries))
	}
	return fmt.Sprintf("${{ %s && 'failure' || %s && 'success' || 'skipped' }}",
		orGroup(exhs), orGroup(succs))
}

func (g *PromoteGenerator) writeDeployJobs(sb *strings.Builder) error {
	// Skip deploy jobs if no environments
	if len(g.config.Environments) == 0 {
		return nil
	}

	// The prod deploy job targets the release environment, which is role-aware:
	// role: release on an entry moves it off the positional last, and the runtime
	// prod-deployment gate (ProdDeployment.Environment = ReleaseEnvironment) reads
	// the same env, so the generated job and the runtime SHA must agree.
	finalEnv := g.config.ReleaseEnvironment()

	// Write local deploy jobs
	for _, d := range g.config.Deploys {
		outputName := strings.ReplaceAll(d.Name, "-", "_")
		hasInputs := len(d.Inputs) > 0
		// The callee's declared workflow_call inputs gate the dry_run
		// passthrough on every deploy path below (#698): GitHub rejects a
		// reusable-workflow call that passes an input the callee does not
		// declare, so supports_dry_run alone (an operator assertion about
		// dry-run emulation, which still drives the if: skip guards) must not
		// put an undeclared dry_run into the with: block.
		declared := g.declaredDeployInputs(d.Workflow, d.Inputs, d.SupportsDryRun)

		if g.perEnvFanOut(&d) {
			// Retries declared on an inputs deploy (#626): replace the matrix
			// with one job per promotion target, each with its own ladder. See
			// writePerEnvDeployJobs for why the matrix cannot be retried.
			if err := g.writePerEnvDeployJobs(sb, &d, outputName); err != nil {
				return err
			}
			continue
		}

		fmt.Fprintf(sb, "  deploy-%s:\n", d.Name)

		if hasInputs {
			// Matrix-based deploy job
			fmt.Fprintf(sb, "    name: Deploy %s (${{ matrix.environment }})\n", d.Name)
			sb.WriteString("    needs: [preflight, promote]\n")
			if d.SupportsDryRun {
				// Callback handles dry-run internally: run regardless of dry_run input.
				fmt.Fprintf(sb, "    if: ${{ needs.preflight.outputs.deploy_%s_matrix != '[]' }}\n", outputName)
			} else {
				fmt.Fprintf(sb, "    if: ${{ github.event.inputs.dry_run != 'true' && needs.preflight.outputs.deploy_%s_matrix != '[]' }}\n", outputName)
			}
			sb.WriteString("    strategy:\n")
			g.writeDeployStrategyOptions(sb, d.Rollout)
			sb.WriteString("      matrix:\n")
			fmt.Fprintf(sb, "        include: ${{ fromJSON(needs.preflight.outputs.deploy_%s_matrix) }}\n", outputName)
			writeCallbackPermissions(sb, "    ", d.Permissions)
			fmt.Fprintf(sb, "    uses: %s\n", normalizeWorkflowPath(d.Workflow))
			sb.WriteString("    with:\n")

			// Thread the per-promotion environment and sha from the matrix
			// entry, each gated on the callee's declared workflow_call inputs
			// (#706, the same rule every deploy lane follows; previously
			// environment was auto-passed whenever the manifest did not wire
			// it, and sha was keyed on the local parse that never saw a
			// cross-repo callee, so a cross-repo matrix deploy silently lost
			// sha). Skip either when the manifest already wires it as an
			// explicit input, so the with: block never emits a duplicate
			// mapping key.
			if _, ok := d.Inputs["environment"]; !ok && declared["environment"] {
				sb.WriteString("      environment: ${{ matrix.environment }}\n")
			}
			if _, ok := d.Inputs["sha"]; !ok && declared["sha"] {
				sb.WriteString("      sha: ${{ matrix.sha }}\n")
			}

			// When the callback declares the dry_run input, forward the
			// dispatch input so it can emulate internally. A cross-repo
			// callee is assumed to declare it (the standard contract). Skip
			// when the manifest already wires dry_run as an explicit input,
			// so the with: block never emits a duplicate mapping key (the
			// matrix loop below threads it from the matrix entry).
			if _, ok := d.Inputs["dry_run"]; !ok && declared["dry_run"] {
				sb.WriteString("      dry_run: ${{ github.event.inputs.dry_run == 'true' }}\n")
			}

			// Operator-wired manifest inputs are gated on the callee's
			// declared workflow_call inputs (#706), the way orchestrate's
			// renderOperatorInputs gates them: GitHub rejects a
			// reusable-workflow call that passes an input the callee does not
			// declare. Passthrough expressions are excluded from the matrix
			// JSON and emitted verbatim for GitHub Actions to evaluate at run
			// time; an undeclared one is dropped with the rest.
			passthrough := passthroughInputNames(&d)
			passSet := make(map[string]struct{}, len(passthrough))
			for _, name := range passthrough {
				passSet[name] = struct{}{}
				if !declared[name] {
					continue
				}
				fmt.Fprintf(sb, "      %s: %s\n", name, passthroughInputValue(&d, name))
			}

			// Remaining inputs (literals, matrix.* placeholders, resolved
			// state.* refs) come from the per-promotion matrix entry, under
			// the same declared-inputs gate. Sorted for deterministic output.
			matrixNames := make([]string, 0, len(d.Inputs))
			for inputName := range d.Inputs {
				if _, ok := passSet[inputName]; ok {
					continue
				}
				if !declared[inputName] {
					continue
				}
				matrixNames = append(matrixNames, inputName)
			}
			sort.Strings(matrixNames)
			for _, inputName := range matrixNames {
				fmt.Fprintf(sb, "      %s: ${{ matrix.%s }}\n", inputName, inputName)
			}
		} else {
			// Single deploy job (backwards compatibility)
			fmt.Fprintf(sb, "    name: Deploy %s\n", d.Name)
			sb.WriteString("    needs: [preflight, promote]\n")
			if d.SupportsDryRun {
				// Callback handles dry-run internally: run regardless of dry_run input.
				fmt.Fprintf(sb, "    if: ${{ contains(fromJSON(needs.preflight.outputs.deploys_to_run), '%s') }}\n", d.Name)
			} else {
				fmt.Fprintf(sb, "    if: ${{ github.event.inputs.dry_run != 'true' && contains(fromJSON(needs.preflight.outputs.deploys_to_run), '%s') }}\n", d.Name)
			}
			// This branch only runs for external (uses:) deploys, so no job-level
			// environment: key is emitted: GitHub Actions forbids it on a
			// reusable-workflow caller job. The environment name is threaded via
			// the with: environment input below, and GitHub Environment protection
			// must be declared inside the reusable workflow's own job.
			writeCallbackPermissions(sb, "    ", d.Permissions)
			fmt.Fprintf(sb, "    uses: %s\n", normalizeWorkflowPath(d.Workflow))
			g.writeSingleDeployWith(sb, &d)
		}
		writeSecretsBlock(sb, d.Secrets)

		// A no-inputs deploy with retries gets a plain ladder on its single
		// job: it already targets one environment (#626). An inputs deploy
		// never takes a ladder here: with promotion targets it took the
		// fan-out branch above, and without them it keeps the matrix form,
		// whose aggregate result a ladder cannot soundly retry.
		if !hasInputs && d.Retries > 0 {
			if err := g.writeDeployRetryLadder(sb, &d,
				fmt.Sprintf("deploy-%s", d.Name), fmt.Sprintf("Deploy %s", d.Name),
				func(sb *strings.Builder) { g.writeSingleDeployWith(sb, &d) }); err != nil {
				return err
			}
		}
	}

	// Add prod deploy jobs for cascade mode (separate from intermediate promotions)
	// These run in parallel with other deploy jobs when has_prod_deployment == 'true'.
	// Release-disabled promotion skips them: the per-environment jobs above
	// already cover every planned hop (including the final environment) at
	// that hop's own revision, and a second prod lane would deploy the same
	// revision twice for a multi-hop plan. ProdDeployment is only produced by
	// an enabled-mode publish flow, so nothing consumes has_prod_deployment
	// in a disabled workflow.
	if !g.releaseDisabled() {
		for _, d := range g.config.Deploys {
			fmt.Fprintf(sb, "  deploy-%s-prod:\n", d.Name)
			fmt.Fprintf(sb, "    name: Deploy %s (%s)\n", d.Name, finalEnv)
			sb.WriteString("    needs: [preflight, promote]\n")
			if d.SupportsDryRun {
				// Callback handles dry-run internally: run regardless of dry_run input.
				sb.WriteString("    if: ${{ needs.preflight.outputs.has_prod_deployment == 'true' }}\n")
			} else {
				sb.WriteString("    if: ${{ github.event.inputs.dry_run != 'true' && needs.preflight.outputs.has_prod_deployment == 'true' }}\n")
			}
			// The prod deploy job always targets a single known env (the final
			// environment in the pipeline). This is a reusable-workflow (uses:) caller
			// job, on which GitHub Actions forbids a job-level environment: key, so the
			// environment name is threaded via the with: environment input below and
			// GitHub Environment protection must be declared inside the reusable
			// workflow's own job.
			writeCallbackPermissions(sb, "    ", d.Permissions)
			fmt.Fprintf(sb, "    uses: %s\n", normalizeWorkflowPath(d.Workflow))
			g.writeProdDeployWith(sb, &d, finalEnv)
			writeSecretsBlock(sb, d.Secrets)

			// The prod job is already single-environment, so retries attaches a
			// plain ladder to it directly (#626).
			if d.Retries > 0 {
				if err := g.writeDeployRetryLadder(sb, &d,
					prodChain(&d).jobID, fmt.Sprintf("Deploy %s (%s)", d.Name, finalEnv),
					func(sb *strings.Builder) { g.writeProdDeployWith(sb, &d, finalEnv) }); err != nil {
					return err
				}
			}
		}
	}

	// Write external deploy jobs (for multi-repo orchestration)
	g.writeExternalDeployJobs(sb, finalEnv)
	return nil
}

// writeSingleDeployWith emits the with: block of the single (no declared
// inputs) deploy job: preflight's target environment and source sha, plus the
// optional image inputs. Every input is gated on the callee's declared
// workflow_call inputs through the shared declaredCallbackInputs helper
// (#706) - the same rule the promote rollback jobs (#705) and the hotfix
// lanes (#696) follow, with the standard cross-repo contract
// (environment/sha/dry_run) as the fallback for a callee whose workflow
// cannot be read locally. GitHub rejects a reusable-workflow call that passes
// an input the callee does not declare, so a local callee declaring none of
// the contract inputs gets no with: block, and one that declares only some of
// them receives those alone. Extracted so the job and its retry shims share
// one emission.
func (g *PromoteGenerator) writeSingleDeployWith(sb *strings.Builder, d *config.DeployConfig) {
	declared := g.declaredDeployInputs(d.Workflow, d.Inputs, d.SupportsDryRun)
	var withLines []string
	if declared["environment"] {
		withLines = append(withLines, "      environment: ${{ needs.preflight.outputs.target_env }}")
	}
	if declared["sha"] {
		withLines = append(withLines, "      sha: ${{ needs.preflight.outputs.source_sha }}")
	}
	// Pass image_tag if the deploy workflow accepts it
	if declared["image_tag"] {
		withLines = append(withLines, "      image_tag: ${{ needs.preflight.outputs.source_image_tag }}")
	}
	// Additively pass image_digest (the immutable artifact id) when the
	// deploy workflow declares it. This is gated independently of image_tag
	// so deploys that only want the digest, only the tag, or both all work.
	if declared["image_digest"] {
		withLines = append(withLines, "      image_digest: ${{ needs.preflight.outputs.source_image_digest }}")
	}
	// When the callback declares the dry_run input, forward the dispatch
	// input so it can emulate internally. A cross-repo callee is assumed
	// to declare it (the standard contract).
	if declared["dry_run"] {
		withLines = append(withLines, "      dry_run: ${{ github.event.inputs.dry_run == 'true' }}")
	}
	if len(withLines) == 0 {
		return
	}
	sb.WriteString("    with:\n")
	for _, line := range withLines {
		sb.WriteString(line + "\n")
	}
}

// writeProdDeployWith emits the with: block of the prod deployment job, with
// every input gated on the callee's declared workflow_call inputs through the
// shared declaredCallbackInputs helper (#706) - the same rule the single
// deploy job, the promote rollback jobs (#705), and the hotfix lanes (#696)
// follow, with the standard cross-repo contract as the fallback for a callee
// whose workflow cannot be read locally. Extracted so the job and its retry
// shims share one emission.
func (g *PromoteGenerator) writeProdDeployWith(sb *strings.Builder, d *config.DeployConfig, finalEnv string) {
	declared := g.declaredDeployInputs(d.Workflow, d.Inputs, d.SupportsDryRun)
	var withLines []string
	if declared["environment"] {
		withLines = append(withLines, fmt.Sprintf("      environment: %s", finalEnv))
	}
	if declared["sha"] {
		withLines = append(withLines, "      sha: ${{ needs.preflight.outputs.prod_sha }}")
	}
	// Pass image_tag if the deploy workflow accepts it
	if declared["image_tag"] {
		withLines = append(withLines, "      image_tag: ${{ needs.preflight.outputs.prod_version }}")
	}
	// image_digest is intentionally not threaded on the prod path: there is no
	// prod_image_digest preflight output today, so prod-path digest pinning is
	// not yet supported.
	// When the callback declares the dry_run input, forward the dispatch
	// input so it can emulate internally. A cross-repo callee is assumed
	// to declare it (the standard contract).
	if declared["dry_run"] {
		withLines = append(withLines, "      dry_run: ${{ github.event.inputs.dry_run == 'true' }}")
	}
	if len(withLines) == 0 {
		return
	}
	sb.WriteString("    with:\n")
	for _, line := range withLines {
		sb.WriteString(line + "\n")
	}
}

// writeDeployRetryLadder emits the retry shims for one promote deploy job,
// re-invoking the callback through the shared writeRetryShimJob so the gate
// and chaining contract stay identical to orchestrate's ladders. The shims
// need preflight directly (their with: reads preflight outputs, which GitHub
// only exposes to direct needs) and chain on the attempt before them.
func (g *PromoteGenerator) writeDeployRetryLadder(sb *strings.Builder, d *config.DeployConfig, baseJobID, displayName string, with func(*strings.Builder)) error {
	for i := 1; i <= d.Retries; i++ {
		if err := writeRetryShimJob(sb, retryShimJob{
			BaseJobID:   baseJobID,
			DisplayName: displayName,
			RetryNum:    i,
			NeedsBefore: []string{"preflight"},
			Permissions: d.Permissions,
			Secrets:     d.Secrets,
			Workflow:    d.Workflow,
			WriteWith: func(sb *strings.Builder) error {
				with(sb)
				return nil
			},
		}); err != nil {
			return err
		}
	}
	return nil
}

// writePerEnvDeployJobs emits the per-environment fan-out for a deploy with
// declared inputs and retries > 0 (#626): one job per promotion target (every
// declared environment except the first), each gated on preflight's
// deploy_<name>_envs list and each with its own retry ladder.
//
// Why the matrix is replaced: a matrix job exposes ONE aggregate result —
// 'failure' if any leg failed — so a caller-side shim gated on that aggregate
// would re-invoke the callback for every leg, redeploying the environments
// that already succeeded. GitHub Actions offers no caller-side way to re-run
// only the failed legs of a dependency's matrix, so a retry must be scoped to
// the one environment whose attempt failed, which requires one job per
// environment. With no retries the matrix stays: a retry-free manifest keeps
// byte-identical output.
//
// The job id carries a -to- infix (deploy-web-to-staging) because the
// pre-existing prod deployment job is deploy-<name>-prod: a per-environment
// job for an environment literally named "prod" would otherwise collide with
// it, and GitHub rejects duplicate job keys at parse.
func (g *PromoteGenerator) writePerEnvDeployJobs(sb *strings.Builder, d *config.DeployConfig, outputName string) error {
	for _, env := range g.perEnvTargetEnvs() {
		envKey := strings.ReplaceAll(env, "-", "_")
		jobID := fmt.Sprintf("deploy-%s-to-%s", d.Name, env)
		displayName := fmt.Sprintf("Deploy %s (%s)", d.Name, env)

		fmt.Fprintf(sb, "  %s:\n", jobID)
		fmt.Fprintf(sb, "    name: %s\n", displayName)
		sb.WriteString("    needs: [preflight, promote]\n")
		// The gate mirrors the matrix job's: run only when the promotion
		// includes this environment, and not on a dry run unless the callback
		// handles dry runs itself. An environment outside the promotion skips
		// (result 'skipped'), which no sink counts as failure.
		// The handshake gate rides every disabled deploy job: a preflight
		// that failed (an installed cascade older than the handshake rejects
		// the unknown flag) never reaches a deploy.
		if g.releaseDisabled() {
			fmt.Fprintf(sb, "    if: ${{ needs.preflight.outputs.deploy_only_v1 == 'ok' && contains(fromJSON(needs.preflight.outputs.deploy_%s_envs), '%s') }}\n", outputName, env)
		} else if d.SupportsDryRun {
			fmt.Fprintf(sb, "    if: ${{ contains(fromJSON(needs.preflight.outputs.deploy_%s_envs), '%s') }}\n", outputName, env)
		} else {
			fmt.Fprintf(sb, "    if: ${{ github.event.inputs.dry_run != 'true' && contains(fromJSON(needs.preflight.outputs.deploy_%s_envs), '%s') }}\n", outputName, env)
		}
		writeCallbackPermissions(sb, "    ", d.Permissions)
		fmt.Fprintf(sb, "    uses: %s\n", normalizeWorkflowPath(d.Workflow))
		g.writePerEnvWithInputs(sb, d, outputName, env, envKey)
		writeSecretsBlock(sb, d.Secrets)

		if err := g.writeDeployRetryLadder(sb, d, jobID, displayName, func(sb *strings.Builder) {
			g.writePerEnvWithInputs(sb, d, outputName, env, envKey)
		}); err != nil {
			return err
		}
	}
	return nil
}

// writePerEnvWithInputs emits the with: block of one per-environment deploy
// job. It mirrors the matrix job's contract exactly — the environment and sha
// from the promotion entry, each gated on the callee's declared workflow_call
// inputs (#706, the same rule every deploy lane follows), passthrough
// expressions verbatim, every other declared input resolved at promotion
// time — but reads each value from the per-environment resolved-input JSON
// preflight emitted instead of a matrix context.
func (g *PromoteGenerator) writePerEnvWithInputs(sb *strings.Builder, d *config.DeployConfig, outputName, env, envKey string) {
	declared := g.declaredDeployInputs(d.Workflow, d.Inputs, d.SupportsDryRun)
	// The block is buffered and emitted only when at least one input lands:
	// GitHub rejects an empty with: mapping on a reusable-workflow call, so a
	// callee declaring no inputs must get no with: block at all. The enabled
	// fan-out keeps the historical bare with: line byte-for-byte; the
	// omission is a disabled-graph repair only.
	var withLines []string
	// The job stands for exactly this environment, which the gate already
	// proved is in the promotion, so the environment input is the literal -
	// but only for a callee that declares it, so the with: block never passes
	// an input GitHub would reject at parse (#706). Skip when the manifest
	// wires environment explicitly so the block never emits a duplicate
	// mapping key (the input loop below covers it).
	if _, ok := d.Inputs["environment"]; !ok && declared["environment"] {
		withLines = append(withLines, fmt.Sprintf("      environment: %s", env))
	}
	if _, ok := d.Inputs["sha"]; !ok && declared["sha"] {
		withLines = append(withLines, fmt.Sprintf("      sha: ${{ fromJSON(needs.preflight.outputs.deploy_%s_inputs_%s).sha }}", outputName, envKey))
	}
	// When the callback declares the dry_run input, forward the dispatch
	// input so it can emulate internally (#705's declared-inputs rule, the
	// same one the matrix path applies). Skip when the manifest already wires
	// dry_run as an explicit input, so the with: block never emits a duplicate
	// mapping key (the input loop below threads it from the per-environment
	// JSON, the fan-out's counterpart of the matrix entry).
	if _, ok := d.Inputs["dry_run"]; !ok && declared["dry_run"] {
		withLines = append(withLines, "      dry_run: ${{ github.event.inputs.dry_run == 'true' }}")
	}
	// Passthrough-expression inputs (e.g. ${{ vars.X }}) survive verbatim, as
	// on the matrix path - and, like every operator-wired input on both paths,
	// only for a callee that declares them (#706, the same gate orchestrate's
	// renderOperatorInputs applies). An undeclared passthrough is dropped
	// rather than passed as an input GitHub would reject at parse.
	passthrough := passthroughInputNames(d)
	passSet := make(map[string]struct{}, len(passthrough))
	for _, name := range passthrough {
		passSet[name] = struct{}{}
		if !declared[name] {
			continue
		}
		withLines = append(withLines, fmt.Sprintf("      %s: %s", name, passthroughInputValue(d, name)))
	}
	// Remaining inputs (literals, resolved state.* refs, and the values the
	// matrix path keyed on matrix.*) read from the per-environment JSON,
	// under the same declared-inputs gate. Sorted for deterministic output.
	inputNames := make([]string, 0, len(d.Inputs))
	for inputName := range d.Inputs {
		if _, ok := passSet[inputName]; ok {
			continue
		}
		if !declared[inputName] {
			continue
		}
		inputNames = append(inputNames, inputName)
	}
	sort.Strings(inputNames)
	for _, inputName := range inputNames {
		withLines = append(withLines, fmt.Sprintf("      %s: ${{ fromJSON(needs.preflight.outputs.deploy_%s_inputs_%s).%s }}",
			inputName, outputName, envKey, inputName))
	}
	if len(withLines) == 0 {
		if !g.releaseDisabled() {
			sb.WriteString("    with:\n")
		}
		return
	}
	sb.WriteString("    with:\n")
	for _, line := range withLines {
		sb.WriteString(line + "\n")
	}
}

// writeExternalDeployJobs emits the deploy jobs for external-block deploys:
// the standard job (deploy-<name>) and the prod job (deploy-<name>-prod). An
// external-block deploy may reference a cross-repo workflow (the satellite's
// own, org/repo/.github/workflows/file.yaml@ref) or a workflow that lives in
// the primary repo (.github/...); the with: blocks gate the contract
// environment, sha, and dry_run inputs on the callee's declared workflow_call
// inputs through the shared declaredCallbackInputs helper (#706) - the same
// rule every deploy lane follows - so a local-workflow external deploy
// receives only the inputs it declares, while a cross-repo callee (unreadable
// locally) falls back to the standard contract (environment/sha/dry_run) and
// keeps receiving the pair exactly as before, plus the dry_run passthrough.
// The external deploy jobs carry no image inputs.
//
// The dry_run passthrough is the same null-safe line the rollback lanes
// thread (#706): these jobs' if: guards always skip dry runs, so the line
// renders a real false whenever one actually runs, which keeps a callee that
// declares dry_run required satisfied on the deploy, prod, and rollback calls
// alike.
func (g *PromoteGenerator) writeExternalDeployJobs(sb *strings.Builder, finalEnv string) {
	// Skip if no external deploys configured
	if len(g.config.External) == 0 {
		return
	}

	writeWith := func(withLines []string) {
		if len(withLines) == 0 {
			return
		}
		sb.WriteString("    with:\n")
		for _, line := range withLines {
			sb.WriteString(line + "\n")
		}
	}

	for _, ext := range g.config.External {
		for _, d := range ext.Deploys {
			// An external-block deploy carries no manifest inputs, so the
			// declared set is the callee's own workflow_call inputs (parsed
			// locally for a .github/ path, the standard contract for a
			// cross-repo path).
			declared := declaredCallbackInputs(g.baseDir, config.CallbackTypeDeploy, d.Workflow, nil, false)

			// Disabled promotion emits one job per planned hop (the same
			// per-hop routing the local lanes use): each hop deploys its own
			// revision, so the single-target jobs cannot express the plan.
			if g.releaseDisabled() {
				g.writeExternalPerEnvDeployJobs(sb, ext, &d, declared)
				continue
			}

			// Standard external deploy job
			fmt.Fprintf(sb, "  deploy-%s:\n", d.Name)
			fmt.Fprintf(sb, "    name: Deploy %s (external)\n", d.Name)
			sb.WriteString("    needs: [preflight, promote]\n")
			fmt.Fprintf(sb, "    if: ${{ github.event.inputs.dry_run != 'true' && contains(fromJSON(needs.preflight.outputs.external_deploys_to_run), '%s') }}\n", d.Name)
			writeCallbackPermissions(sb, "    ", d.Permissions)
			fmt.Fprintf(sb, "    uses: %s\n", g.resolveExternalWorkflow(ext, d.Workflow))
			var withLines []string
			if declared["environment"] {
				withLines = append(withLines, "      environment: ${{ needs.preflight.outputs.target_env }}")
			}
			// For external deploys, we pass the external deploy's SHA from state
			// The workflow will receive this via inputs
			if declared["sha"] {
				withLines = append(withLines, "      sha: ${{ needs.preflight.outputs.source_sha }}")
			}
			if declared["dry_run"] {
				withLines = append(withLines, "      dry_run: ${{ github.event.inputs.dry_run == 'true' }}")
			}
			writeWith(withLines)
			writeSecretsBlock(sb, d.Secrets)

			// Prod deploy job for cascade mode
			fmt.Fprintf(sb, "  deploy-%s-prod:\n", d.Name)
			fmt.Fprintf(sb, "    name: Deploy %s (%s, external)\n", d.Name, finalEnv)
			sb.WriteString("    needs: [preflight, promote]\n")
			sb.WriteString("    if: ${{ github.event.inputs.dry_run != 'true' && needs.preflight.outputs.has_prod_deployment == 'true' }}\n")
			writeCallbackPermissions(sb, "    ", d.Permissions)
			fmt.Fprintf(sb, "    uses: %s\n", g.resolveExternalWorkflow(ext, d.Workflow))
			var prodLines []string
			if declared["environment"] {
				prodLines = append(prodLines, fmt.Sprintf("      environment: %s", finalEnv))
			}
			if declared["sha"] {
				prodLines = append(prodLines, "      sha: ${{ needs.preflight.outputs.prod_sha }}")
			}
			if declared["dry_run"] {
				prodLines = append(prodLines, "      dry_run: ${{ github.event.inputs.dry_run == 'true' }}")
			}
			writeWith(prodLines)
			writeSecretsBlock(sb, d.Secrets)
		}
	}
}

// writeExternalPerEnvDeployJobs emits the disabled-mode per-hop external
// deploy jobs: one per promotion target, gated on that deploy's planned
// membership (the per-environment list the matrix-building step computed
// from the plan's expected_deploys), threading the hop's own revision from
// the per-environment JSON. Mirrors writePerEnvDeployJobs on the local
// lanes; no prod ladder is emitted since the per-hop jobs cover every
// planned environment.
func (g *PromoteGenerator) writeExternalPerEnvDeployJobs(sb *strings.Builder, ext config.ExternalRepoConfig, d *config.ExternalDeployConfig, declared map[string]bool) {
	for _, env := range g.perEnvTargetEnvs() {
		envKey := strings.ReplaceAll(env, "-", "_")
		outputName := strings.ReplaceAll(d.Name, "-", "_")
		jobID := fmt.Sprintf("deploy-%s-to-%s", d.Name, env)
		fmt.Fprintf(sb, "  %s:\n", jobID)
		fmt.Fprintf(sb, "    name: Deploy %s (%s, external)\n", d.Name, env)
		sb.WriteString("    needs: [preflight, promote]\n")
		// The handshake gate rides every disabled deploy job: a preflight
		// that failed (an installed cascade older than the handshake rejects
		// the unknown flag) never reaches a deploy.
		fmt.Fprintf(sb, "    if: ${{ needs.preflight.outputs.deploy_only_v1 == 'ok' && contains(fromJSON(needs.preflight.outputs.deploy_%s_envs), '%s') }}\n", outputName, env)
		writeCallbackPermissions(sb, "    ", d.Permissions)
		fmt.Fprintf(sb, "    uses: %s\n", g.resolveExternalWorkflow(ext, d.Workflow))
		var withLines []string
		if declared["environment"] {
			withLines = append(withLines, fmt.Sprintf("      environment: %s", env))
		}
		if declared["sha"] {
			withLines = append(withLines, fmt.Sprintf("      sha: ${{ fromJSON(needs.preflight.outputs.deploy_%s_inputs_%s).sha }}", outputName, envKey))
		}
		if declared["dry_run"] {
			withLines = append(withLines, "      dry_run: ${{ github.event.inputs.dry_run == 'true' }}")
		}
		if len(withLines) > 0 {
			sb.WriteString("    with:\n")
			for _, line := range withLines {
				sb.WriteString(line + "\n")
			}
		}
		writeSecretsBlock(sb, d.Secrets)
	}
}

// resolveExternalWorkflow resolves the workflow path for an external deploy
// If the workflow starts with .github/, it's a local workflow in the primary repo
// Otherwise, it should be a full path like org/repo/.github/workflows/deploy.yaml@ref
func (g *PromoteGenerator) resolveExternalWorkflow(ext config.ExternalRepoConfig, workflow string) string {
	if strings.HasPrefix(workflow, ".github/") {
		// Local workflow in primary repo
		return "./" + workflow
	}
	// External workflow - should already be in org/repo/.github/workflows/file.yaml@ref format
	// If it doesn't have @, add the ref from the external config
	if !strings.Contains(workflow, "@") && ext.Ref != "" {
		return workflow + "@" + ext.Ref
	}
	return workflow
}

// writeRollbackJobs generates rollback jobs that revert successful deploys when any deploy fails
// Rollback jobs only run when:
// 1. rollback_on_failure is 'true'
// 2. The deploy job for this deploy succeeded
// 3. At least one other deploy job failed
//
// The with: block each rollback threads into its deploy callback is gated on
// the callee's declared workflow_call inputs (see writeRollbackWith, #698).
func (g *PromoteGenerator) writeRollbackJobs(sb *strings.Builder) {
	// Skip if no deploys configured
	if len(g.config.Deploys) == 0 && len(g.config.External) == 0 {
		return
	}

	// Deploy jobs are only emitted when there is at least one environment (see
	// writeDeployJobs). With no environments, the deploy jobs a rollback would
	// depend on do not exist, so emitting rollback jobs would produce a
	// needs: reference to a nonexistent job that GitHub rejects at parse time.
	if len(g.config.Environments) == 0 {
		return
	}

	// Collect every deploy chain (base job plus retry shims, #626) for the
	// needs: lists and the failure conditions. A deploy with retries
	// contributes one chain per promotion target plus the prod ladder; the
	// failure condition for each chain is its exhaustion — the base failed and
	// no retry shim rescued it — so a retry that saved an environment never
	// triggers a rollback. At retries 0 every chain collapses to the bare job
	// result, keeping a retry-free manifest byte-identical.
	var allChains []promoteJobChain
	for i := range g.config.Deploys {
		allChains = append(allChains, g.deployChains(&g.config.Deploys[i])...)
	}
	for _, ext := range g.config.External {
		for _, d := range ext.Deploys {
			// External deploys declare no retries (their config carries no
			// such field), so each is a bare chain on its two jobs.
			allChains = append(allChains,
				promoteJobChain{jobID: fmt.Sprintf("deploy-%s", d.Name)},
				promoteJobChain{jobID: fmt.Sprintf("deploy-%s-prod", d.Name)})
		}
	}

	var allDeployJobs []string
	var failureConditions []string
	for _, chain := range allChains {
		allDeployJobs = append(allDeployJobs, chain.jobIDs()...)
		failureConditions = append(failureConditions, promoteChainFailedCond(chain))
	}
	anyFailure := strings.Join(failureConditions, " || ")

	// Disabled promotion emits one rollback per (deploy, environment) pair:
	// each hop has its own pre-promotion revision, so a compensation must
	// restore THAT hop's revision, not the first target's. The enabled-mode
	// single-target rollback jobs below are unchanged.
	if g.releaseDisabled() {
		g.writeDeployOnlyRollbackJobs(sb, allDeployJobs, anyFailure)
		return
	}

	sb.WriteString("  # Rollback jobs - revert successful deploys if any deploy fails\n")

	// Write rollback jobs for local deploys
	for i := range g.config.Deploys {
		d := &g.config.Deploys[i]

		fmt.Fprintf(sb, "  rollback-%s:\n", d.Name)
		fmt.Fprintf(sb, "    name: Rollback %s\n", d.Name)
		fmt.Fprintf(sb, "    needs: [preflight, %s]\n", strings.Join(allDeployJobs, ", "))
		sb.WriteString("    if: |\n")
		sb.WriteString("      always() &&\n")
		sb.WriteString("      needs.preflight.outputs.rollback_on_failure == 'true' &&\n")
		sb.WriteString("      needs.preflight.outputs.rollback_sha != '' &&\n")
		// The deploy's own success gate. Without a promotion ladder this is
		// the bare job result (the matrix/single job). With one it is the
		// aggregate across the deploy's promotion chains — matrix-'success'
		// semantics: every chain that ran ended in success, and at least one
		// ran — so a chain a retry rescued still counts as the deploy's
		// success, and an exhausted chain in any environment means the deploy
		// failed.
		chains := g.promotionChains(d)
		if chainsHaveLadder(chains) {
			fmt.Fprintf(sb, "      %s &&\n", promoteAggregateSuccessCond(chains))
		} else {
			fmt.Fprintf(sb, "      needs.deploy-%s.result == 'success' &&\n", d.Name)
		}
		fmt.Fprintf(sb, "      (%s)\n", anyFailure)
		writeCallbackPermissions(sb, "    ", d.Permissions)
		fmt.Fprintf(sb, "    uses: %s\n", normalizeWorkflowPath(d.Workflow))
		g.writeRollbackWith(sb, d.Workflow, d.Inputs, d.SupportsDryRun)
		writeSecretsBlock(sb, d.Secrets)
	}

	// Write rollback jobs for external deploys
	for _, ext := range g.config.External {
		for _, d := range ext.Deploys {
			jobName := fmt.Sprintf("deploy-%s", d.Name)

			fmt.Fprintf(sb, "  rollback-%s:\n", d.Name)
			fmt.Fprintf(sb, "    name: Rollback %s (external)\n", d.Name)
			fmt.Fprintf(sb, "    needs: [preflight, %s]\n", strings.Join(allDeployJobs, ", "))
			sb.WriteString("    if: |\n")
			sb.WriteString("      always() &&\n")
			sb.WriteString("      needs.preflight.outputs.rollback_on_failure == 'true' &&\n")
			sb.WriteString("      needs.preflight.outputs.rollback_sha != '' &&\n")
			fmt.Fprintf(sb, "      needs.%s.result == 'success' &&\n", jobName)
			fmt.Fprintf(sb, "      (%s)\n", anyFailure)
			writeCallbackPermissions(sb, "    ", d.Permissions)
			fmt.Fprintf(sb, "    uses: %s\n", g.resolveExternalWorkflow(ext, d.Workflow))
			// An external-block deploy carries no manifest inputs; the with:
			// block is the gated contract pair alone.
			g.writeRollbackWith(sb, d.Workflow, nil, false)
			writeSecretsBlock(sb, d.Secrets)
		}
	}
}

// writeDeployOnlyJobs emits the release-disabled static per-destination
// promote graph. Every (deploy, destination) pair of the filtered ladder is
// a static job chain behind an explicit per-destination barrier, so:
//
//   - the hops sequence: a destination's deploys run only when the previous
//     destination's barrier reports continue, never in parallel across hops;
//   - every attempt carries its own hop's revision and environment, bound by
//     the same catalogue that writes the needs: lists and the gates;
//   - one compensation job per pair runs off the global decision (the last
//     barrier) and restores THAT pair's pre-operation revision;
//   - the finalize consumes per-pair results from barrier outputs and
//     validates the exact plan.
//
// The enabled shapes (matrix, dedicated prod ladder, release steps) are not
// emitted here at all, so they stay byte-stable. The job count is bound by
// 3 + H + H*sum(2+r_i) for H destinations and per-deploy retries r_i:
// preflight, validation and finalize, one barrier per destination, and per
// pair a base job, its retry shims and one compensation job.
func (g *PromoteGenerator) writeDeployOnlyJobs(sb *strings.Builder, graph *deployOnlyGraph) error {
	g.writePreflightJob(sb)
	g.writePromoteJob(sb)
	for pos, env := range graph.dests {
		var attemptIDs []string
		for _, pair := range graph.pairsByDest[env] {
			if err := g.writeDeployOnlyPairJobs(sb, graph, pair, pos); err != nil {
				return err
			}
			attemptIDs = append(attemptIDs, pair.jobID)
			attemptIDs = append(attemptIDs, retryShimJobIDs(pair.jobID, pair.deploy.Retries)...)
		}
		g.writeDeployOnlyBarrier(sb, graph, env, attemptIDs, pos)
	}
	g.writeDeployOnlyCompensationJobs(sb, graph)
	g.writeFinalizeJob(sb)
	return nil
}

// writeDeployOnlyPairJobs emits one pair's static chain: the base deploy job
// plus its retry shims. The base directly needs preflight, the validation
// job and the previous destination's barrier (the first destination uses the
// validation job as its only prior gate), gated on an explicit status
// predicate so a skipped or failed barrier never unlocks the hop; the shims
// chain on the attempt before them through the shared retry-shim emitter.
//
// The gate carries an explicit !cancelled() status function, mirroring the
// retry shims' own gate: without a status function GitHub skips the job by
// its implicit needs-success rule whenever an ancestor failed or was
// skipped, so the explicit predicate below — the previous barrier's success
// with an explicit continue — would never be evaluated, and a hop whose
// ancestor base failed but was rescued by its retry would stay locked out.
// !cancelled() (never always()) also keeps a cancelled run from deploying:
// the run-level cancel remains authoritative.
//
// Promote success is required on EVERY base, not just the first: the
// barriers run under always(), so a failed in-memory promote no longer skips
// them implicitly, and an unselected hop's barrier passes the prior decision
// through with continue=true. Without the promote-success clause a
// noncancelled promote failure would still dispatch later destinations
// against barriers that reduced nothing but skipped attempts. The clause
// sits alongside the barrier proof, never instead of it, and the retry
// shims (gated on their own predecessor's failure) still rescue a failed
// attempt: promote success is about the plan step, not the deploy attempt.
func (g *PromoteGenerator) writeDeployOnlyPairJobs(sb *strings.Builder, graph *deployOnlyGraph, pair deployOnlyPair, pos int) error {
	d := pair.deploy
	priorGate := "needs.promote.result == 'success'"
	if pos > 0 {
		prior := graph.barriers[graph.dests[pos-1]]
		priorGate = fmt.Sprintf("(needs.promote.result == 'success' && needs.%s.result == 'success' && needs.%s.outputs.continue == 'true')", prior, prior)
	}
	displayName := fmt.Sprintf("Deploy %s (%s)", d.Name, pair.env)
	dryGate := ""
	if !d.SupportsDryRun {
		dryGate = "github.event.inputs.dry_run != 'true' && "
	}
	needs := []string{"preflight", "promote"}
	if pos > 0 {
		needs = append(needs, graph.barriers[graph.dests[pos-1]])
	}
	fmt.Fprintf(sb, "  %s:\n", pair.jobID)
	fmt.Fprintf(sb, "    name: %s\n", displayName)
	fmt.Fprintf(sb, "    needs: [%s]\n", strings.Join(needs, ", "))
	fmt.Fprintf(sb, "    if: ${{ !cancelled() && %sneeds.preflight.outputs.deploy_only_v1 == 'ok' && contains(fromJSON(needs.preflight.outputs.deploy_%s_envs), '%s') && %s }}\n",
		dryGate, pair.deployKey, pair.env, priorGate)
	writeCallbackPermissions(sb, "    ", d.Permissions)
	fmt.Fprintf(sb, "    uses: %s\n", normalizeWorkflowPath(d.Workflow))
	g.writePerEnvWithInputs(sb, d, pair.deployKey, pair.env, pair.envKey)
	writeSecretsBlock(sb, d.Secrets)

	// The pair's retry shims re-invoke the same callback with identical
	// inputs, chained on the attempt before them, needing preflight directly
	// for the per-hop outputs (the shared emitter's contract).
	return g.writeDeployRetryLadder(sb, d, pair.jobID, displayName, func(sb *strings.Builder) {
		g.writePerEnvWithInputs(sb, d, pair.deployKey, pair.env, pair.envKey)
	})
}

// writeDeployOnlyBarrier emits one destination's runner barrier: a small job
// that reduces the destination's actual attempt results into per-pair
// conclusions and the hop's continue/cumulative-failure decision. It runs
// with explicit status handling (always()) so skipped or failed attempts are
// reduced rather than silently dropping the decision, and every reduction is
// a checked shell operation: an unreadable result or a shell failure fails
// the barrier, and a missing barrier output is never an affirmative
// decision.
func (g *PromoteGenerator) writeDeployOnlyBarrier(sb *strings.Builder, graph *deployOnlyGraph, env string, attemptIDs []string, pos int) {
	pairs := graph.pairsByDest[env]
	barrierID := graph.barriers[env]
	prior := ""
	if pos > 0 {
		prior = graph.barriers[graph.dests[pos-1]]
	}
	fmt.Fprintf(sb, "  %s:\n", barrierID)
	fmt.Fprintf(sb, "    name: Gate %s\n", env)
	sb.WriteString("    needs: [preflight, promote")
	if prior != "" {
		fmt.Fprintf(sb, ", %s", prior)
	}
	fmt.Fprintf(sb, ", %s]\n", strings.Join(attemptIDs, ", "))
	sb.WriteString("    if: always() && needs.preflight.result == 'success'\n")
	sb.WriteString("    runs-on: ubuntu-latest\n")
	sb.WriteString("    outputs:\n")
	sb.WriteString("      continue: ${{ steps.gate.outputs.continue }}\n")
	sb.WriteString("      cumulative_failure: ${{ steps.gate.outputs.cumulative_failure }}\n")
	for _, pair := range pairs {
		fmt.Fprintf(sb, "      deploy_result_%s__%s: ${{ steps.gate.outputs.deploy_result_%s__%s }}\n", pair.deployKey, pair.envKey, pair.deployKey, pair.envKey)
	}
	sb.WriteString("    steps:\n")
	sb.WriteString("      - name: Reduce deploy results\n")
	sb.WriteString("        id: gate\n")
	sb.WriteString("        env:\n")
	if prior == "" {
		// First destination: the prior decision is preflight's can-proceed
		// result; there is no cumulative failure to inherit.
		sb.WriteString("          PRIOR_CONTINUE: ${{ needs.preflight.outputs.can_proceed }}\n")
	} else {
		fmt.Fprintf(sb, "          PRIOR_CONTINUE: ${{ needs.%s.outputs.continue }}\n", prior)
		fmt.Fprintf(sb, "          PRIOR_CUMULATIVE: ${{ needs.%s.outputs.cumulative_failure }}\n", prior)
	}
	for _, pair := range pairs {
		fmt.Fprintf(sb, "          SELECTED_%s: ${{ contains(fromJSON(needs.preflight.outputs.deploy_%s_envs), '%s') }}\n", pair.deployKey, pair.deployKey, pair.env)
		attempts := append([]string{pair.jobID}, retryShimJobIDs(pair.jobID, pair.deploy.Retries)...)
		for i, attempt := range attempts {
			fmt.Fprintf(sb, "          RESULT_%s__%d: ${{ needs.%s.result }}\n", pair.deployKey, i, attempt)
		}
	}
	sb.WriteString("        run: |\n")
	writeDeployOnlyReducer(sb, pairs, pos)
}

// writeDeployOnlyReducer emits the barrier's reduction script: one shared
// ordered reducer function, defined once per barrier step and invoked once
// per planned pair (never a per-pair copy of the body, which would push a
// four-deploy three-retry barrier past GitHub Actions' 21,000-character
// run-script limit). For every planned pair the reducer decides exactly one
// conclusion — success (any attempt succeeded, a rescued retry included),
// failure (the ladder exhausted on failure), cancelled (a cancelled attempt,
// which never unlocks downstream work), or blocked (the pair was selected
// but every attempt was gated off by an upstream failure). An unplanned pair
// emits no output at all, so the finalize can tell a planned pair from an
// unplanned one without inferring from a sentinel value. The hop continues
// only when the prior hop continued and no selected pair failed, was
// cancelled or was blocked; an entirely unplanned hop passes the prior
// decision through and emits nothing per pair.
func writeDeployOnlyReducer(sb *strings.Builder, pairs []deployOnlyPair, pos int) {
	sb.WriteString("          set -euo pipefail\n")
	if pos == 0 {
		sb.WriteString("          CONTINUE=\"$PRIOR_CONTINUE\"\n")
		sb.WriteString("          CUMULATIVE=false\n")
	} else {
		sb.WriteString("          CONTINUE=\"$PRIOR_CONTINUE\"\n")
		sb.WriteString("          CUMULATIVE=\"$PRIOR_CUMULATIVE\"\n")
	}
	// The shared reducer body. Attempt i+1 runs only when attempt i reported
	// 'failure' (the retry shim's own gate), so the recorded attempt results
	// must form a plausible ladder — and only a legal one rescues: a reported
	// attempt after a terminal one (success or cancelled) or after an
	// unreported one, a skipped or unreported attempt after a failure, or a
	// reported attempt after a skipped one is an impossible record and fails
	// the barrier loudly. A second success, or a success followed by a
	// cancellation, is exactly such an impossible record (a retry runs only
	// after a failure), so the 'success' arm refuses every reported
	// successor the same way the '' arm does. Without this proof a 'missing
	// then success' history would unlock downstream work on a success nothing
	// observed, and a 'failure then skipped' ladder would raise the
	// compensation flag without exhausting its retries.
	sb.WriteString("          reduce_pair() {\n")
	sb.WriteString("            key=\"$1\"; name=\"$2\"; env_name=\"$3\"; outkey=\"$4\"; nattempts=\"$5\"\n")
	sb.WriteString("            eval \"selected=\\${SELECTED_${key}:-}\"\n")
	sb.WriteString("            if [ \"$selected\" != 'true' ]; then return 0; fi\n")
	sb.WriteString("            history=''\n")
	sb.WriteString("            i=0\n")
	sb.WriteString("            while [ \"$i\" -lt \"$nattempts\" ]; do\n")
	sb.WriteString("              eval \"cur=\\${RESULT_${key}__${i}:-}\"\n")
	sb.WriteString("              if [ \"$i\" -gt 0 ]; then\n")
	sb.WriteString("                case \"$history\" in\n")
	sb.WriteString("                  '')\n")
	sb.WriteString("                    if [ -n \"$cur\" ] && [ \"$cur\" != 'skipped' ]; then echo \"deploy $name in $env_name: attempt $((i+1)) reports '$cur' after no reported predecessor\" >&2; exit 1; fi ;;\n")
	sb.WriteString("                  success)\n")
	sb.WriteString("                    if [ -n \"$cur\" ] && [ \"$cur\" != 'skipped' ]; then echo \"deploy $name in $env_name: attempt $((i+1)) reports '$cur' after the previous attempt succeeded; a retry runs only after a failure\" >&2; exit 1; fi ;;\n")
	sb.WriteString("                  failure)\n")
	sb.WriteString("                    if [ \"$cur\" = 'skipped' ]; then echo \"deploy $name in $env_name: attempt $((i+1)) reports 'skipped' after the previous attempt failed; the retry ladder neither ran nor exhausted\" >&2; exit 1; fi ;;\n")
	sb.WriteString("                  cancelled)\n")
	sb.WriteString("                    if [ \"$cur\" = 'success' ] || [ \"$cur\" = 'failure' ]; then echo \"deploy $name in $env_name: attempt $((i+1)) reports '$cur' after the previous attempt was cancelled\" >&2; exit 1; fi ;;\n")
	sb.WriteString("                  skipped)\n")
	sb.WriteString("                    if [ \"$cur\" = 'success' ] || [ \"$cur\" = 'failure' ]; then echo \"deploy $name in $env_name: attempt $((i+1)) reports '$cur' after the previous attempt was skipped\" >&2; exit 1; fi ;;\n")
	sb.WriteString("                esac\n")
	sb.WriteString("              fi\n")
	sb.WriteString("              history=\"$cur\"\n")
	sb.WriteString("              i=$((i+1))\n")
	sb.WriteString("            done\n")
	// Conclusion, in precedence order: an effective success (any attempt
	// succeeded — a rescued retry counts), then a cancelled attempt (checked
	// before exhaustion; it never unlocks downstream work and never rolls
	// back), then missing proof (an attempt that never reported a result is
	// not an observed failure: it stops the hop like a blocked pair and
	// never raises the compensation flag, because exhaustion was not
	// observed; the conclusion emitted is 'blocked' — the finalize's
	// recognized unproven-pair conclusion), then an exhausted ladder (the
	// base failed and no shim rescued it — every attempt reported and none
	// succeeded, was cancelled or was unreported; an all-skipped selected
	// ladder stays blocked, and only a fully reported, never-rescued ladder
	// is an exhausted failure, and only that raises the compensation flag).
	sb.WriteString("            result=blocked\n")
	sb.WriteString("            missing=false\n")
	sb.WriteString("            i=0\n")
	sb.WriteString("            while [ \"$i\" -lt \"$nattempts\" ]; do\n")
	sb.WriteString("              eval \"cur=\\${RESULT_${key}__${i}:-}\"\n")
	sb.WriteString("              if [ \"$cur\" = 'success' ]; then result=success; fi\n")
	sb.WriteString("              if [ \"$cur\" = 'cancelled' ] && [ \"$result\" != 'success' ]; then result=cancelled; fi\n")
	sb.WriteString("              if [ -z \"$cur\" ]; then missing=true; fi\n")
	sb.WriteString("              i=$((i+1))\n")
	sb.WriteString("            done\n")
	sb.WriteString("            if [ \"$missing\" = 'true' ] && [ \"$result\" != 'success' ] && [ \"$result\" != 'cancelled' ]; then result=blocked; fi\n")
	sb.WriteString("            i=0\n")
	sb.WriteString("            while [ \"$i\" -lt \"$nattempts\" ]; do\n")
	sb.WriteString("              eval \"cur=\\${RESULT_${key}__${i}:-}\"\n")
	sb.WriteString("              if [ \"$cur\" != 'skipped' ] && [ \"$result\" != 'success' ] && [ \"$result\" != 'cancelled' ] && [ \"$missing\" = 'false' ]; then result=failure; fi\n")
	sb.WriteString("              i=$((i+1))\n")
	sb.WriteString("            done\n")
	sb.WriteString("            echo \"deploy_result_$outkey=$result\" >> \"$GITHUB_OUTPUT\"\n")
	// success: pass the inherited decision through. failure: an observed
	// exhausted failure — stop the hop and raise the global compensation
	// flag. blocked/cancelled: stop subsequent work WITHOUT raising the
	// compensation flag — no proven rollback source exists for an unproven
	// or cancelled pair, and a cancellation must never trigger compensation
	// of the pairs that did succeed.
	sb.WriteString("            case \"$result\" in success) ;; failure) CONTINUE=false; CUMULATIVE=true ;; *) CONTINUE=false ;; esac\n")
	sb.WriteString("          }\n")
	for _, pair := range pairs {
		attempts := append([]string{pair.jobID}, retryShimJobIDs(pair.jobID, pair.deploy.Retries)...)
		fmt.Fprintf(sb, "          reduce_pair '%s' '%s' '%s' '%s__%s' %d\n",
			pair.deployKey, pair.deploy.Name, pair.env, pair.deployKey, pair.envKey, len(attempts))
	}
	sb.WriteString("          {\n")
	sb.WriteString("            echo \"continue=$CONTINUE\"\n")
	sb.WriteString("            echo \"cumulative_failure=$CUMULATIVE\"\n")
	sb.WriteString("          } >> \"$GITHUB_OUTPUT\"\n")
}

// writeDeployOnlyCompensationJobs emits one compensation job per (deploy,
// destination) pair. The gate requires the global decision (the last
// barrier's cumulative failure), the pair's own effective success, an
// enabled rollback, a known pre-operation revision and a live (not cancelled,
// not dry-run) run — so a rescued retry, a success alone, a blocked later
// hop or absent data never triggers a rollback, and the revision restored is
// THAT pair's pre-operation revision, never a mutated neighbor's.
func (g *PromoteGenerator) writeDeployOnlyCompensationJobs(sb *strings.Builder, graph *deployOnlyGraph) {
	sb.WriteString("  # Compensation jobs - restore a promoted pair's pre-operation revision\n")
	sb.WriteString("  # when another pair in the plan exhausted its ladder. Each job is gated\n")
	sb.WriteString("  # on the global decision (the last barrier's cumulative failure), this\n")
	sb.WriteString("  # pair's own effective success, an enabled rollback, and a known\n")
	sb.WriteString("  # pre-operation revision.\n")
	for _, pair := range graph.pairList {
		jobID := "rollback-" + pair.deploy.Name + "-to-" + pair.env
		needs := []string{"preflight", pair.barrierID}
		if pair.barrierID != graph.lastBarrier {
			needs = append(needs, graph.lastBarrier)
		}
		fmt.Fprintf(sb, "  %s:\n", jobID)
		fmt.Fprintf(sb, "    name: Rollback %s (%s)\n", pair.deploy.Name, pair.env)
		fmt.Fprintf(sb, "    needs: [%s]\n", strings.Join(needs, ", "))
		sb.WriteString("    if: |\n")
		sb.WriteString("      always() && !cancelled() &&\n")
		sb.WriteString("      needs.preflight.outputs.deploy_only_v1 == 'ok' &&\n")
		sb.WriteString("      github.event.inputs.dry_run != 'true' &&\n")
		sb.WriteString("      needs.preflight.outputs.rollback_on_failure == 'true' &&\n")
		fmt.Fprintf(sb, "      needs.%s.outputs.cumulative_failure == 'true' &&\n", graph.lastBarrier)
		fmt.Fprintf(sb, "      needs.%s.outputs.deploy_result_%s__%s == 'success' &&\n", pair.barrierID, pair.deployKey, pair.envKey)
		fmt.Fprintf(sb, "      fromJSON(needs.preflight.outputs.deploy_rollback_shas_%s)['%s'] != ''\n", pair.deployKey, pair.env)
		writeCallbackPermissions(sb, "    ", pair.deploy.Permissions)
		fmt.Fprintf(sb, "    uses: %s\n", normalizeWorkflowPath(pair.deploy.Workflow))
		g.writeDeployOnlyRollbackWith(sb, pair.deploy.Workflow, pair.deploy.Inputs, pair.deploy.SupportsDryRun, pair.deploy.Name, pair.env)
		writeSecretsBlock(sb, pair.deploy.Secrets)
	}
}

// writeDeployOnlyRollbackWith emits the with: block of one static-graph
// compensation job: the pair's pre-operation revision and environment, each
// gated on the callee's declared workflow_call inputs (the same rule every
// rollback lane follows). The revision is read from the handshake's
// per-deploy rollback map with the RAW environment name as the JSON key —
// the CLI emits raw names, so the graph must not read the folded key.
func (g *PromoteGenerator) writeDeployOnlyRollbackWith(sb *strings.Builder, workflow string, operatorInputs map[string]interface{}, supportsDryRun bool, dName, env string) {
	declared := g.declaredDeployInputs(workflow, operatorInputs, supportsDryRun)
	var withLines []string
	if declared["environment"] {
		withLines = append(withLines, fmt.Sprintf("      environment: %s", env))
	}
	if declared["sha"] {
		withLines = append(withLines, fmt.Sprintf("      sha: ${{ fromJSON(needs.preflight.outputs.deploy_rollback_shas_%s)['%s'] }}", deployResultKey(dName), env))
	}
	if declared["dry_run"] {
		withLines = append(withLines, "      dry_run: ${{ github.event.inputs.dry_run == 'true' }}")
	}
	if len(withLines) == 0 {
		return
	}
	sb.WriteString("    with:\n")
	for _, line := range withLines {
		sb.WriteString(line + "\n")
	}
}

// writeDeployOnlyFinalizeJob emits the release-disabled finalize: its needs
// list is preflight, the validation job, every barrier (whose outputs carry
// the per-pair results it reads) and every compensation job; the pair env
// block reads barrier outputs instead of deploy-job results, so GitHub's
// direct-needs rule is satisfied without copying every attempt into the
// finalize.
func (g *PromoteGenerator) writeDeployOnlyFinalizeJob(sb *strings.Builder, graph *deployOnlyGraph) {
	needs := []string{"preflight", "promote"}
	for _, env := range graph.dests {
		needs = append(needs, graph.barriers[env])
	}
	for _, pair := range graph.pairList {
		needs = append(needs, "rollback-"+pair.deploy.Name+"-to-"+pair.env)
	}
	g.writeFinalizeJobBody(sb, needs, func(sb *strings.Builder) {
		g.writeDeployOnlyPairEnvBlock(sb, graph)
	})
}

// writeDeployOnlyPairEnvBlock emits the finalize env vars of the static
// graph: one DEPLOY_RESULT_<DEPLOY>__<ENV> per (deploy, destination) pair,
// read from the pair's barrier output (empty when the pair was unplanned,
// which the finalize treats as never-run rather than a conclusion), plus one
// ROLLBACK_RESULT per compensation job read off the job's raw result, and
// the handshake bindings the finalize run block requires.
func (g *PromoteGenerator) writeDeployOnlyPairEnvBlock(sb *strings.Builder, graph *deployOnlyGraph) {
	sb.WriteString("          PLAN_DIGEST: ${{ needs.preflight.outputs.plan_digest }}\n")
	sb.WriteString("          EXPECTED_CLI_SHA256: ${{ needs.preflight.outputs.cli_sha256 }}\n")
	for _, pair := range graph.pairList {
		fmt.Fprintf(sb, "          DEPLOY_RESULT_%s__%s: ${{ needs.%s.outputs.deploy_result_%s__%s }}\n",
			pair.deployKey, pair.envKey, pair.barrierID, pair.deployKey, pair.envKey)
		fmt.Fprintf(sb, "          ROLLBACK_RESULT_%s__%s: ${{ needs.rollback-%s-to-%s.result }}\n",
			pair.deployKey, pair.envKey, pair.deploy.Name, pair.env)
	}
}

// writeDeployOnlyRollbackJobs emits the disabled-mode per-(deploy,
// environment) compensation jobs. Each job fires only when its own pair
// succeeded (a failed or never-ran pair has nothing to compensate), the plan
// failed somewhere (otherwise there is nothing to unwind), and the pair has
// a recorded pre-promotion revision to restore. The revision comes from
// preflight's per-deploy rollback map — the deploy's own recorded state,
// preferring its per-deploy row over the env pointer — so a compensation
// restores exactly what this pair replaced.
func (g *PromoteGenerator) writeDeployOnlyRollbackJobs(sb *strings.Builder, allDeployJobs []string, anyFailure string) {
	sb.WriteString("  # Rollback jobs - revert successful per-hop deploys if any deploy in the plan fails\n")

	pairRollbackWith := func(workflow string, operatorInputs map[string]interface{}, supportsDryRun bool, dName, env string) {
		declared := g.declaredDeployInputs(workflow, operatorInputs, supportsDryRun)
		outputName := strings.ReplaceAll(dName, "-", "_")
		envKey := strings.ReplaceAll(env, "-", "_")
		var withLines []string
		if declared["environment"] {
			withLines = append(withLines, fmt.Sprintf("      environment: %s", env))
		}
		if declared["sha"] {
			withLines = append(withLines, fmt.Sprintf("      sha: ${{ fromJSON(needs.preflight.outputs.deploy_rollback_shas_%s).%s }}", outputName, envKey))
		}
		if declared["dry_run"] {
			withLines = append(withLines, "      dry_run: ${{ github.event.inputs.dry_run == 'true' }}")
		}
		if len(withLines) == 0 {
			return
		}
		sb.WriteString("    with:\n")
		for _, line := range withLines {
			sb.WriteString(line + "\n")
		}
	}

	for i := range g.config.Deploys {
		d := &g.config.Deploys[i]
		for _, env := range g.perEnvTargetEnvs() {
			envKey := strings.ReplaceAll(env, "-", "_")
			outputName := strings.ReplaceAll(d.Name, "-", "_")
			jobID := fmt.Sprintf("rollback-%s-to-%s", d.Name, env)
			fmt.Fprintf(sb, "  %s:\n", jobID)
			fmt.Fprintf(sb, "    name: Rollback %s (%s)\n", d.Name, env)
			fmt.Fprintf(sb, "    needs: [preflight, %s]\n", strings.Join(allDeployJobs, ", "))
			sb.WriteString("    if: |\n")
			sb.WriteString("      always() &&\n")
			sb.WriteString("      needs.preflight.outputs.deploy_only_v1 == 'ok' &&\n")
			sb.WriteString("      needs.preflight.outputs.rollback_on_failure == 'true' &&\n")
			fmt.Fprintf(sb, "      fromJSON(needs.preflight.outputs.deploy_rollback_shas_%s).%s != '' &&\n", outputName, envKey)
			// This pair's own effective success: a chain a retry rescued
			// still counts, matching the promote-side success semantics.
			chain := promoteJobChain{jobID: fmt.Sprintf("deploy-%s-to-%s", d.Name, env), retries: d.Retries}
			fmt.Fprintf(sb, "      %s &&\n", effectiveSuccessCond(chain.jobID, chain.retries))
			fmt.Fprintf(sb, "      (%s)\n", anyFailure)
			writeCallbackPermissions(sb, "    ", d.Permissions)
			fmt.Fprintf(sb, "    uses: %s\n", normalizeWorkflowPath(d.Workflow))
			pairRollbackWith(d.Workflow, d.Inputs, d.SupportsDryRun, d.Name, env)
			writeSecretsBlock(sb, d.Secrets)
		}
	}

	for _, ext := range g.config.External {
		for _, d := range ext.Deploys {
			declared := declaredCallbackInputs(g.baseDir, config.CallbackTypeDeploy, d.Workflow, nil, false)
			for _, env := range g.perEnvTargetEnvs() {
				envKey := strings.ReplaceAll(env, "-", "_")
				outputName := strings.ReplaceAll(d.Name, "-", "_")
				fmt.Fprintf(sb, "  rollback-%s-to-%s:\n", d.Name, env)
				fmt.Fprintf(sb, "    name: Rollback %s (%s, external)\n", d.Name, env)
				fmt.Fprintf(sb, "    needs: [preflight, %s]\n", strings.Join(allDeployJobs, ", "))
				sb.WriteString("    if: |\n")
				sb.WriteString("      always() &&\n")
				sb.WriteString("      needs.preflight.outputs.deploy_only_v1 == 'ok' &&\n")
				sb.WriteString("      needs.preflight.outputs.rollback_on_failure == 'true' &&\n")
				fmt.Fprintf(sb, "      fromJSON(needs.preflight.outputs.deploy_rollback_shas_%s).%s != '' &&\n", outputName, envKey)
				fmt.Fprintf(sb, "      needs.deploy-%s-to-%s.result == 'success' &&\n", d.Name, env)
				fmt.Fprintf(sb, "      (%s)\n", anyFailure)
				writeCallbackPermissions(sb, "    ", d.Permissions)
				fmt.Fprintf(sb, "    uses: %s\n", g.resolveExternalWorkflow(ext, d.Workflow))
				var withLines []string
				if declared["environment"] {
					withLines = append(withLines, fmt.Sprintf("      environment: %s", env))
				}
				if declared["sha"] {
					withLines = append(withLines, fmt.Sprintf("      sha: ${{ fromJSON(needs.preflight.outputs.deploy_rollback_shas_%s).%s }}", outputName, envKey))
				}
				if declared["dry_run"] {
					withLines = append(withLines, "      dry_run: ${{ github.event.inputs.dry_run == 'true' }}")
				}
				if len(withLines) > 0 {
					sb.WriteString("    with:\n")
					for _, line := range withLines {
						sb.WriteString(line + "\n")
					}
				}
				writeSecretsBlock(sb, d.Secrets)
			}
		}
	}
}

// writeRollbackWith emits the with: block a promote rollback job threads into
// its deploy callback: the callback-contract environment and sha inputs, each
// gated on the callee's declared workflow_call inputs, with the standard
// cross-repo contract (environment/sha) as the fallback for a callee whose
// workflow cannot be read locally - the same rule the hotfix deploy and
// rollback lanes follow since #696. GitHub rejects a reusable-workflow call
// that passes an input the callee does not declare, so a callee declaring no
// contract inputs gets no with: block rather than a call that fails at parse.
//
// image_tag is deliberately not threaded, including for a callee that declares
// it: on the deploy paths image_tag carries the promoted artifact's version
// (preflight's source_image_tag), but preflight resolves no image tag for the
// rollback target - rollback_sha is the target env's pre-promote commit SHA,
// not an artifact tag - so there is no honest value to pass. The rollback
// redeploys by sha alone. A callee that requires image_tag or image_digest
// would therefore get a rollback call GitHub rejects for the missing required
// input, so validateRequiredInputs refuses that shape at generate time (#698;
// #664 tracks giving rollback a real image-tag source).
//
// dry_run threads the same null-safe passthrough the deploy jobs use whenever
// the callee declares it (#706): a rollback that fires during a dry-run promote
// (a supports_dry_run deploy failing its emulation) re-invokes the callback in
// emulation too, and a rollback on a real promote passes a real false. This is
// what backs validateRequiredInputs' dry_run exemption on the rollback lane -
// previously the exemption counted only the deploy jobs' passthrough, so a
// callee declaring dry_run required passed generation and then failed the
// rollback call's dispatch for the missing input.
func (g *PromoteGenerator) writeRollbackWith(sb *strings.Builder, workflow string, operatorInputs map[string]interface{}, supportsDryRun bool) {
	declared := g.declaredDeployInputs(workflow, operatorInputs, supportsDryRun)
	var withLines []string
	if declared["environment"] {
		withLines = append(withLines, "      environment: ${{ needs.preflight.outputs.target_env }}")
	}
	if declared["sha"] {
		withLines = append(withLines, "      sha: ${{ needs.preflight.outputs.rollback_sha }}")
	}
	if declared["dry_run"] {
		withLines = append(withLines, "      dry_run: ${{ github.event.inputs.dry_run == 'true' }}")
	}
	if len(withLines) == 0 {
		return
	}
	sb.WriteString("    with:\n")
	for _, line := range withLines {
		sb.WriteString(line + "\n")
	}
}

// writeReleaseSteps emits the release-management steps of the finalize job:
// changelog generation, release-data extraction, release object
// create/update/prerelease/publish, orphan cleanup, the release-build
// dispatch, and the per-build publish callback. Called only when release
// management is enabled (the default), so a release_build.disabled manifest
// emits none of these steps; the deploy gating, state finalize, native
// deployment reporting, and summary stay unconditional.
func (g *PromoteGenerator) writeReleaseSteps(sb *strings.Builder) {
	// Generate changelog
	sb.WriteString("      - name: Generate Changelog\n")
	sb.WriteString("        id: changelog\n")
	sb.WriteString("        env:\n")
	fmt.Fprintf(sb, "          GH_TOKEN: %s\n", g.getReleaseTokenRef())
	sb.WriteString("          CHANGELOG_BASE_SHA: ${{ needs.preflight.outputs.changelog_base_sha }}\n")
	sb.WriteString("          SOURCE_SHA: ${{ needs.preflight.outputs.source_sha }}\n")
	sb.WriteString("        run: |\n")
	sb.WriteString("          # Use changelog base SHA from preflight (first target env's current state)\n")
	sb.WriteString("          TARGET_SHA=\"$CHANGELOG_BASE_SHA\"\n")
	sb.WriteString("          if [[ -z \"$TARGET_SHA\" ]]; then\n")
	sb.WriteString("            # First deployment ever - compare against initial commit\n")
	sb.WriteString("            TARGET_SHA=$(git rev-list --max-parents=0 HEAD | tail -n 1)\n")
	sb.WriteString("          fi\n")
	sb.WriteString("          \n")

	// Build changelog command with optional --contributors flag
	changelogCmd := "cascade generate-changelog --base-sha \"$TARGET_SHA\" --head-sha \"$SOURCE_SHA\" --repo \"${{ github.repository }}\""
	if g.config.Changelog.IncludesContributors() {
		changelogCmd += " --contributors"
	}
	fmt.Fprintf(sb, "          RESULT=$(%s)\n", changelogCmd)
	// Write the changelog to a file on the runner temp dir and pass its path to
	// manage-release via changelog_file. Placing the content on an action input
	// makes it an environment variable, and execve caps a single env var near
	// 128KB, so a large changelog would fail the step with E2BIG.
	sb.WriteString("          echo \"$RESULT\" | jq -r '.changelog' > \"$RUNNER_TEMP/cascade-changelog.md\"\n")

	// Extract release data from promotion result (for prerelease/publish steps)
	// This contains the correct SHA and versions for the environment being released,
	// NOT the source (dev) environment values
	sb.WriteString("      - name: Extract Release Data\n")
	sb.WriteString("        id: release-data\n")
	sb.WriteString("        env:\n")
	sb.WriteString("          PROMOTION_RESULT: ${{ needs.preflight.outputs.promotion_result }}\n")
	sb.WriteString("        run: |\n")
	sb.WriteString("          # Extract release_data from promotion result\n")
	sb.WriteString("          # This contains the correct values for the version being released:\n")
	sb.WriteString("          # - sha: the commit SHA of the release\n")
	sb.WriteString("          # - rc_version: the RC tag (e.g., v1.0.0-rc.0) - used for prerelease\n")
	sb.WriteString("          # - sem_version: the semver tag (e.g., v1.0.0) - used for publish\n")
	sb.WriteString("          RELEASE_DATA=$(echo \"$PROMOTION_RESULT\" | jq -r '.release_data // {}')\n")
	sb.WriteString("          \n")
	sb.WriteString("          if [[ \"$RELEASE_DATA\" != \"{}\" && \"$RELEASE_DATA\" != \"null\" ]]; then\n")
	sb.WriteString("            RELEASE_SHA=$(echo \"$RELEASE_DATA\" | jq -r '.sha // \"\"')\n")
	sb.WriteString("            RC_VERSION=$(echo \"$RELEASE_DATA\" | jq -r '.rc_version // \"\"')\n")
	sb.WriteString("            SEM_VERSION=$(echo \"$RELEASE_DATA\" | jq -r '.sem_version // \"\"')\n")
	// The three writes are consecutive redirects to the same file, so they
	// form one { ...; } >> group: shellcheck's SC2129 (grouped-redirect style)
	// stays quiet in the generated script (#700), and the written bytes and
	// statement order are unchanged.
	sb.WriteString("            {\n")
	sb.WriteString("              echo \"sha=$RELEASE_SHA\"\n")
	sb.WriteString("              echo \"rc_version=$RC_VERSION\"\n")
	sb.WriteString("              echo \"sem_version=$SEM_VERSION\"\n")
	sb.WriteString("            } >> \"$GITHUB_OUTPUT\"\n")
	sb.WriteString("            echo \"::notice::Release data - SHA: ${RELEASE_SHA:0:7}, RC: $RC_VERSION, Semver: $SEM_VERSION\"\n")
	sb.WriteString("          else\n")
	sb.WriteString("            echo \"::notice::No release data (not a prerelease/publish promotion)\"\n")
	sb.WriteString("            {\n")
	sb.WriteString("              echo \"sha=\"\n")
	sb.WriteString("              echo \"rc_version=\"\n")
	sb.WriteString("              echo \"sem_version=\"\n")
	sb.WriteString("            } >> \"$GITHUB_OUTPUT\"\n")
	sb.WriteString("          fi\n")

	// Update release - for intermediate promotions (non-prerelease, non-final)
	sb.WriteString("      - name: Update Release\n")
	sb.WriteString("        if: ${{ github.event.inputs.dry_run != 'true' && needs.preflight.outputs.is_prerelease_env != 'true' && needs.preflight.outputs.is_final_env != 'true' }}\n")
	fmt.Fprintf(sb, "        uses: %s\n", g.getActionPath())
	sb.WriteString("        with:\n")
	sb.WriteString("          repo: ${{ github.repository }}\n")
	sb.WriteString("          action: update\n")
	sb.WriteString("          environment: ${{ needs.preflight.outputs.target_env }}\n")
	sb.WriteString("          sha: ${{ needs.preflight.outputs.source_sha }}\n")
	sb.WriteString("          tag: ${{ needs.preflight.outputs.source_version }}\n")
	sb.WriteString("          changelog_file: ${{ runner.temp }}/cascade-changelog.md\n")
	fmt.Fprintf(sb, "          token: %s\n", g.getReleaseTokenRef())

	// For prerelease/final env targets, ensure the release exists first (create as draft if needed)
	// This handles the case where we're going directly to prerelease or prod without intermediate steps
	sb.WriteString("      - name: Ensure Release Exists\n")
	sb.WriteString("        if: ${{ github.event.inputs.dry_run != 'true' && (needs.preflight.outputs.is_prerelease_env == 'true' || needs.preflight.outputs.is_final_env == 'true') }}\n")
	fmt.Fprintf(sb, "        uses: %s\n", g.getActionPath())
	sb.WriteString("        with:\n")
	sb.WriteString("          repo: ${{ github.repository }}\n")
	sb.WriteString("          action: update\n")
	sb.WriteString("          environment: ${{ needs.preflight.outputs.source_env }}\n")
	sb.WriteString("          sha: ${{ needs.preflight.outputs.source_sha }}\n")
	sb.WriteString("          tag: ${{ needs.preflight.outputs.source_version }}\n")
	sb.WriteString("          changelog_file: ${{ runner.temp }}/cascade-changelog.md\n")
	fmt.Fprintf(sb, "          token: %s\n", g.getReleaseTokenRef())

	// Prerelease - at second-to-last environment, mark as pre-release but KEEP RC tag
	// The RC suffix is only stripped when publishing to prod
	sb.WriteString("      - name: Create Prerelease\n")
	sb.WriteString("        if: ${{ github.event.inputs.dry_run != 'true' && needs.preflight.outputs.is_prerelease_env == 'true' }}\n")
	fmt.Fprintf(sb, "        uses: %s\n", g.getActionPath())
	sb.WriteString("        with:\n")
	sb.WriteString("          repo: ${{ github.repository }}\n")
	sb.WriteString("          action: prerelease\n")
	sb.WriteString("          environment: ${{ needs.preflight.outputs.target_env }}\n")
	sb.WriteString("          sha: ${{ steps.release-data.outputs.sha }}\n")
	sb.WriteString("          tag: ${{ steps.release-data.outputs.rc_version }}\n")
	sb.WriteString("          changelog_file: ${{ runner.temp }}/cascade-changelog.md\n")
	fmt.Fprintf(sb, "          token: %s\n", g.getReleaseTokenRef())

	// Clean up orphaned releases for skipped environments
	sb.WriteString("      - name: Cleanup Orphaned Releases\n")
	sb.WriteString("        if: ${{ github.event.inputs.dry_run != 'true' && needs.preflight.outputs.skipped_envs != '' }}\n")
	sb.WriteString("        env:\n")
	sb.WriteString("          SKIPPED_ENVS: ${{ needs.preflight.outputs.skipped_envs }}\n")
	sb.WriteString("          SOURCE_VERSION: ${{ needs.preflight.outputs.source_version }}\n")
	fmt.Fprintf(sb, "          GITHUB_TOKEN: %s\n", g.getReleaseTokenRef())
	sb.WriteString("        run: |\n")
	sb.WriteString("          IFS=',' read -ra ENVS <<< \"$SKIPPED_ENVS\"\n")
	sb.WriteString("          for ENV in \"${ENVS[@]}\"; do\n")
	sb.WriteString("            echo \"Cleaning up orphaned release for $ENV\"\n")
	sb.WriteString("            cascade manage-release \\\n")
	sb.WriteString("              --repo \"${{ github.repository }}\" \\\n")
	sb.WriteString("              --action delete \\\n")
	sb.WriteString("              --environment \"$ENV\" \\\n")
	sb.WriteString("              --sha \"\" \\\n")
	sb.WriteString("              --tag \"$SOURCE_VERSION\" || true\n")
	sb.WriteString("          done\n")

	// Publish release - at final environment, convert prerelease to released
	// Creates semver tag (v1.0.0), updates release, and cleans up RC tags (v1.0.0-rc.*)
	// Uses release_data values (from release env), NOT source (dev) values
	sb.WriteString("      - name: Publish Release\n")
	sb.WriteString("        if: ${{ github.event.inputs.dry_run != 'true' && needs.preflight.outputs.is_final_env == 'true' }}\n")
	fmt.Fprintf(sb, "        uses: %s\n", g.getActionPath())
	sb.WriteString("        with:\n")
	sb.WriteString("          repo: ${{ github.repository }}\n")
	sb.WriteString("          action: publish\n")
	sb.WriteString("          environment: ${{ needs.preflight.outputs.target_env }}\n")
	sb.WriteString("          sha: ${{ steps.release-data.outputs.sha }}\n")
	sb.WriteString("          tag: ${{ steps.release-data.outputs.sem_version }}\n")
	sb.WriteString("          delete_tag: ${{ steps.release-data.outputs.rc_version }}\n") // RC tag to find release
	sb.WriteString("          changelog_file: ${{ runner.temp }}/cascade-changelog.md\n")
	fmt.Fprintf(sb, "          token: %s\n", g.getReleaseTokenRef())

	// Trigger the configured release-build workflow to build and attach binaries.
	// GitHub does not reliably fire release event webhooks when a draft release is
	// PATCHed to non-draft via API calls inside a workflow run (cf. #86), so an
	// explicit workflow_dispatch is the only reliably-triggered path. This step is
	// emitted only when `release_build.workflow` is set, dispatches that configured
	// workflow, and runs on publish (final release creation) but not on prerelease
	// or env-to-env promotions.
	if g.config.ReleaseBuild != nil && g.config.ReleaseBuild.Workflow != "" {
		sb.WriteString("      - name: Trigger Release Build\n")
		sb.WriteString("        if: ${{ github.event.inputs.dry_run != 'true' && needs.preflight.outputs.is_final_env == 'true' }}\n")
		sb.WriteString("        env:\n")
		fmt.Fprintf(sb, "          GITHUB_TOKEN: %s\n", g.getReleaseTokenRef())
		sb.WriteString("          TAG: ${{ steps.release-data.outputs.sem_version }}\n")
		sb.WriteString("        run: |\n")
		sb.WriteString("          # Dispatch the configured release-build workflow against the\n")
		sb.WriteString("          # published tag so it can build and attach release binaries.\n")
		sb.WriteString("          gh workflow run " + workflowDispatchTarget(g.config.ReleaseBuild.Workflow) + " \\\n")
		sb.WriteString("            --repo \"${{ github.repository }}\" \\\n")
		sb.WriteString("            --ref \"$TAG\"\n\n")
	}

	// Publish callback: invoke once per configured build so users can retag
	// artifacts in their registries (Docker, Helm, npm, etc.). Only emitted
	// when the manifest has a `publish:` callback configured; the step is
	// skipped when this is not a final-env publication.
	if g.config.Publish != nil && g.config.Publish.Workflow != "" {
		sb.WriteString("      - name: Publish Artifacts\n")
		sb.WriteString("        if: ${{ github.event.inputs.dry_run != 'true' && needs.preflight.outputs.is_final_env == 'true' }}\n")
		sb.WriteString("        env:\n")
		fmt.Fprintf(sb, "          GITHUB_TOKEN: %s\n", g.getReleaseTokenRef())
		sb.WriteString("          OLD_VERSION: ${{ steps.release-data.outputs.rc_version }}\n")
		sb.WriteString("          NEW_VERSION: ${{ steps.release-data.outputs.sem_version }}\n")
		sb.WriteString("          SOURCE_SHA: ${{ steps.release-data.outputs.sha }}\n")
		sb.WriteString("          SOURCE_ENV: ${{ needs.preflight.outputs.source_env }}\n")
		fmt.Fprintf(sb, "          MANIFEST_FILE: %s\n", g.getManifestFilePath())
		fmt.Fprintf(sb, "          MANIFEST_KEY: %s\n", g.config.GetManifestKey())
		sb.WriteString("        run: |\n")
		sb.WriteString("          # Invoke the publish callback once per configured build.\n")
		sb.WriteString("          # Reads artifact_id from the source env's build state, passing it\n")
		sb.WriteString("          # alongside version metadata so the user can retag artifacts.\n")
		for _, b := range g.config.Builds {
			bName := b.Name
			sb.WriteString("          ARTIFACT_ID_" + strings.ToUpper(strings.ReplaceAll(bName, "-", "_")))
			sb.WriteString("=$(yq eval \".$MANIFEST_KEY.state.$SOURCE_ENV.builds." + bName + ".artifact_id // \\\"\\\"\" \"$MANIFEST_FILE\")\n")
			sb.WriteString("          gh workflow run " + workflowDispatchTarget(g.config.Publish.Workflow) + " \\\n")
			sb.WriteString("            --repo \"${{ github.repository }}\" \\\n")
			sb.WriteString("            --ref \"$NEW_VERSION\" \\\n")
			sb.WriteString("            -f build_name=" + bName + " \\\n")
			sb.WriteString("            -f old_version=\"$OLD_VERSION\" \\\n")
			sb.WriteString("            -f new_version=\"$NEW_VERSION\" \\\n")
			sb.WriteString("            -f sha=\"$SOURCE_SHA\" \\\n")
			sb.WriteString("            -f artifact_id=\"$ARTIFACT_ID_" + strings.ToUpper(strings.ReplaceAll(bName, "-", "_")) + "\" || true\n")
		}
		sb.WriteString("\n")
	}

}

func (g *PromoteGenerator) writeFinalizeJob(sb *strings.Builder) {
	// The release-disabled static graph takes its own finalize (barrier-and-
	// compensation needs, per-pair results read from barrier outputs); the
	// shared body below serves every other shape. A caller that skipped
	// Generate (no built graph) keeps the shared shape rather than emitting a
	// half-built workflow.
	if g.deployOnly != nil {
		g.writeDeployOnlyFinalizeJob(sb, g.deployOnly)
		return
	}
	// Build needs list: [preflight, promote, deploy-<name1>, deploy-<name2>, deploy-<name1>-prod, ...]
	//
	// Deploy jobs are only emitted when there is at least one environment (see
	// writeDeployJobs). With no environments there are no deploy jobs, so
	// referencing them in needs: would produce a "needs job X which does not
	// exist" parse error on GitHub.
	//
	// A deploy with retries contributes its whole ladder — every promotion
	// chain (per-environment jobs at retries > 0, #626) plus the prod ladder —
	// because the DEPLOY_RESULT aggregate below reads each chain's result, and
	// GitHub only exposes a needs: entry's result to direct dependents.
	needs := []string{"preflight", "promote"}
	// Disabled promotion: the DEPLOY_RESULT/ROLLBACK_RESULT per-pair reads
	// below consume every deploy chain and every compensation chain, so each
	// is listed in needs: (GitHub only exposes a needs: entry's result to
	// direct dependents).
	if g.releaseDisabled() {
		var rollbackJobs []string
		for i := range g.config.Deploys {
			for _, chain := range g.promotionChains(&g.config.Deploys[i]) {
				needs = append(needs, chain.jobIDs()...)
			}
			for _, env := range g.perEnvTargetEnvs() {
				rollbackJobs = append(rollbackJobs, fmt.Sprintf("rollback-%s-to-%s", g.config.Deploys[i].Name, env))
			}
		}
		for _, ext := range g.config.External {
			for _, d := range ext.Deploys {
				for _, env := range g.perEnvTargetEnvs() {
					needs = append(needs, fmt.Sprintf("deploy-%s-to-%s", d.Name, env))
					rollbackJobs = append(rollbackJobs, fmt.Sprintf("rollback-%s-to-%s", d.Name, env))
				}
			}
		}
		needs = append(needs, rollbackJobs...)
	} else if len(g.config.Environments) > 0 {
		for i := range g.config.Deploys {
			for _, chain := range g.promotionChains(&g.config.Deploys[i]) {
				needs = append(needs, chain.jobIDs()...)
			}
		}
		// Add prod deploy jobs
		for i := range g.config.Deploys {
			needs = append(needs, prodChain(&g.config.Deploys[i]).jobIDs()...)
		}
		// Add external deploy jobs
		for _, ext := range g.config.External {
			for _, d := range ext.Deploys {
				needs = append(needs, fmt.Sprintf("deploy-%s", d.Name))
				needs = append(needs, fmt.Sprintf("deploy-%s-prod", d.Name))
			}
		}
	}

	// Disabled promotion without the static graph (single environment, or no
	// deploys): the shared shape carries no pair results to read, so the
	// deploy-only finalize path is the pair-parity env block alone.
	if g.releaseDisabled() && len(g.config.Environments) > 0 {
		g.writeFinalizeJobBody(sb, needs, func(sb *strings.Builder) {
			g.writeLegacyDeployOnlyEnvBlock(sb)
		})
		return
	}
	if len(g.config.Environments) > 0 {
		g.writeFinalizeJobBody(sb, needs, func(sb *strings.Builder) {
			g.writeEnabledDeployEnvBlock(sb)
		})
		return
	}
	g.writeFinalizeJobBody(sb, needs, nil)
}

// writeEnabledDeployEnvBlock emits the per-deploy aggregate result env vars
// the enabled-mode finalize reads (DEPLOY_RESULT_<NAME> per deploy).
func (g *PromoteGenerator) writeEnabledDeployEnvBlock(sb *strings.Builder) {
	sb.WriteString("          DEPLOYS_TO_RUN: ${{ needs.preflight.outputs.deploys_to_run }}\n")
	for i := range g.config.Deploys {
		d := &g.config.Deploys[i]
		envKey := "DEPLOY_RESULT_" + strings.ToUpper(strings.ReplaceAll(d.Name, "-", "_"))
		chains := g.promotionChains(d)
		if chainsHaveLadder(chains) {
			// One aggregate value across the deploy's promotion chains and
			// attempts (#626): 'failure' if any chain exhausted, 'success'
			// if any environment succeeded, else 'skipped'. The finalize
			// CLI gate consumes exactly these three behaviors: failure (or
			// the cancelled it folds in) holds the env pointer, success
			// records the per-deploy row, skipped does neither.
			fmt.Fprintf(sb, "          %s: %s\n", envKey, promoteAggregateResultExpr(chains))
		} else {
			fmt.Fprintf(sb, "          %s: ${{ needs.deploy-%s.result }}\n", envKey, d.Name)
		}
	}
}

// writeLegacyDeployOnlyEnvBlock emits the per-pair result env vars for a
// release-disabled manifest that does NOT take the static graph (single
// environment or no deploys): the shared-shape finalize reads the pair
// results straight off the per-environment deploy jobs and their rollback
// jobs. The static graph's finalize reads them from barrier outputs instead
// (writeDeployOnlyPairEnvBlock).
func (g *PromoteGenerator) writeLegacyDeployOnlyEnvBlock(sb *strings.Builder) {
	// The handshake bindings the finalize run block consumes.
	sb.WriteString("          PLAN_DIGEST: ${{ needs.preflight.outputs.plan_digest }}\n")
	sb.WriteString("          EXPECTED_CLI_SHA256: ${{ needs.preflight.outputs.cli_sha256 }}\n")
	for i := range g.config.Deploys {
		d := &g.config.Deploys[i]
		deployKey := strings.ToUpper(strings.ReplaceAll(d.Name, "-", "_"))
		for _, env := range g.perEnvTargetEnvs() {
			envKey := strings.ToUpper(strings.ReplaceAll(env, "-", "_"))
			chain := promoteJobChain{jobID: fmt.Sprintf("deploy-%s-to-%s", d.Name, env), retries: d.Retries}
			fmt.Fprintf(sb, "          DEPLOY_RESULT_%s__%s: %s\n", deployKey, envKey, promoteAggregateResultExpr([]promoteJobChain{chain}))
			fmt.Fprintf(sb, "          ROLLBACK_RESULT_%s__%s: ${{ needs.rollback-%s-to-%s.result }}\n", deployKey, envKey, d.Name, env)
		}
	}
}

// writeFinalizeJobBody emits the finalize job skeleton shared by every
// promote shape: the needs list, permissions, the read-only prologue, the
// promotion finalize step (the caller supplies the shape-specific result env
// block), the shared run invocation, native deployments and the summary. The
// release-management steps stay gated on release_build.disabled here so an
// enabled manifest emits byte-identical output.
func (g *PromoteGenerator) writeFinalizeJobBody(sb *strings.Builder, needs []string, envBlock func(*strings.Builder)) {
	sb.WriteString("  finalize:\n")
	sb.WriteString("    name: Finalize\n")
	fmt.Fprintf(sb, "    needs: [%s]\n", strings.Join(needs, ", "))
	sb.WriteString("    if: always() && needs.preflight.result == 'success'\n")
	sb.WriteString("    runs-on: ubuntu-latest\n")

	// Push the write scopes down to the finalize job: contents: write to commit
	// state, actions: write to dispatch the Release workflow, and deployments:
	// write when the GitHub Deployments API is enabled. The top-level block stays
	// read-only.
	// actions: write dispatches the Release workflow at the publish boundary;
	// a disabled manifest has no publish step, so the scope is not requested.
	finalizeScopes := [][2]string{{"contents", "write"}}
	if g.config.ReleaseEnabled() {
		finalizeScopes = append(finalizeScopes, [2]string{"actions", "write"})
	}
	if nativeDeploymentsEnabled(g.config) {
		finalizeScopes = append(finalizeScopes, [2]string{"deployments", "write"})
	}
	writeJobPermissions(sb, "    ", finalizeScopes)

	sb.WriteString("    steps:\n")
	writeMintSteps(sb, g.config, "      ", seamRelease, seamState)
	writeActionStep(sb, g.config, "      ", actionCheckout)
	sb.WriteString("        with:\n")
	sb.WriteString("          fetch-depth: 0\n")
	writeSetupCLIStep(sb, setupCLIStep{
		installMode:        g.installMode,
		ref:                g.getCLIRef(),
		version:            g.config.GetCLIVersion(),
		source:             g.config.GetCLISource(),
		token:              g.getReleaseTokenRef(),
		tokenBeforeVersion: true,
	})

	// Release-management steps: changelog, release object create/update/
	// prerelease/publish, orphan cleanup, release-build dispatch, and the
	// publish callback. Gated on release_build.disabled: a disabled component
	// promotes over its real environment ladder without emitting any
	// release-management step, while an enabled (or default) manifest emits
	// byte-identical output.
	if g.config.ReleaseEnabled() {
		g.writeReleaseSteps(sb)
	}
	// Finalize promotion with CLI (replaces "Query Deploy Results" and "Update State")
	//
	// Each deploy job's conclusion is passed in as DEPLOY_RESULT_<NAME>, derived
	// from `needs.deploy-<name>.result`. finalize reads these env vars to know
	// which deploys succeeded. More reliable than the legacy
	// `gh api ... /jobs` query, which can't reach the GitHub API in act/Gitea
	// test environments.
	sb.WriteString("      - name: Finalize Promotion\n")
	sb.WriteString("        if: ${{ github.event.inputs.dry_run != 'true' }}\n")
	sb.WriteString("        env:\n")
	// GH_TOKEN authenticates the Contents REST API write that finalize performs
	// on real GitHub (signed commit, branch-protection bypass). It defaults to
	// the same token as the release operations but is independently configurable
	// via state_token so a bot/App token can be supplied for protected trunks.
	fmt.Fprintf(sb, "          GH_TOKEN: %s\n", g.getStateTokenRef())
	fmt.Fprintf(sb, "          GITHUB_TOKEN: %s\n", g.getReleaseTokenRef())
	sb.WriteString("          PROMOTION_RESULT: ${{ needs.preflight.outputs.promotion_result }}\n")
	// Deploy result env vars are the caller's shape-specific block: the
	// enabled graph reads per-deploy aggregates off the deploy jobs, the
	// static disabled graph reads per-pair results off the barriers, and the
	// legacy disabled shape reads them off the per-environment jobs. Deploy
	// jobs only exist when there is at least one environment; shapes without
	// them pass no block, so finalize does not dereference a job that was
	// never emitted. DEPLOYS_TO_RUN forwards preflight's planned deploy set
	// verbatim so finalize can refuse the state write when planned deploys
	// all skipped (nothing actually deployed).
	if envBlock != nil {
		envBlock(sb)
	}
	sb.WriteString("        run: |\n")
	fmt.Fprintf(sb, "          cascade promote finalize \\\n")
	fmt.Fprintf(sb, "            --config %s \\\n", g.getManifestFilePath())
	g.writeComponentFlag(sb, "            ")
	sb.WriteString("            --promotion-result \"$PROMOTION_RESULT\" \\\n")
	if g.releaseDisabled() {
		// The handshake binds the finalize to the preflight's exact plan and
		// binary before any state write; see the preflight flag comment.
		sb.WriteString("            --require-deploy-only-v1 \\\n")
		sb.WriteString("            --plan-digest \"$PLAN_DIGEST\" \\\n")
		sb.WriteString("            --expected-cli-sha256 \"$EXPECTED_CLI_SHA256\" \\\n")
	}
	sb.WriteString("            --repo \"${{ github.repository }}\" \\\n")
	sb.WriteString("            --run-id \"${{ github.run_id }}\" \\\n")
	sb.WriteString("            --commit-push\n")

	// Opt-in GitHub Deployments API reporting for the promotion target environment.
	g.writeNativeDeploymentSteps(sb)

	// Summary
	sb.WriteString("      - name: Summary\n")
	sb.WriteString("        env:\n")
	sb.WriteString("          PROMOTION_MODE: ${{ github.event.inputs.mode }}\n")
	sb.WriteString("          SOURCE_ENV: ${{ needs.preflight.outputs.source_env }}\n")
	sb.WriteString("          TARGET_ENV: ${{ needs.preflight.outputs.target_env }}\n")
	sb.WriteString("          ENVS_UPDATED: ${{ needs.preflight.outputs.envs_to_update }}\n")
	sb.WriteString("          SOURCE_SHA: ${{ needs.preflight.outputs.source_sha }}\n")
	sb.WriteString("          DRY_RUN: ${{ github.event.inputs.dry_run }}\n")
	sb.WriteString("        run: |\n")
	sb.WriteString("          {\n")
	sb.WriteString("            echo \"## Promotion Complete\"\n")
	sb.WriteString("            echo \"\"\n")
	sb.WriteString("            echo \"| Property | Value |\"\n")
	sb.WriteString("            echo \"|----------|-------|\"\n")
	sb.WriteString("            echo \"| Mode | $PROMOTION_MODE |\"\n")
	sb.WriteString("            echo \"| From | $SOURCE_ENV |\"\n")
	sb.WriteString("            echo \"| To | $TARGET_ENV |\"\n")
	sb.WriteString("            echo \"| Environments Updated | $ENVS_UPDATED |\"\n")
	sb.WriteString("            echo \"| SHA | \\`$SOURCE_SHA\\` |\"\n")
	sb.WriteString("            if [[ \"$DRY_RUN\" == \"true\" ]]; then\n")
	sb.WriteString("              echo \"| **DRY RUN** | Yes |\"\n")
	sb.WriteString("            fi\n")
	sb.WriteString("          } >> \"$GITHUB_STEP_SUMMARY\"\n")
}

// writeNativeDeploymentSteps wires the GitHub Deployments API lifecycle into the
// promote finalize job. A promotion targets a single environment resolved at run
// time (needs.preflight.outputs.target_env), so the Deployment targets that
// name. The terminal status reflects whether every deploy chain (a job and its
// retry shims, #626) succeeded.
func (g *PromoteGenerator) writeNativeDeploymentSteps(sb *strings.Builder) {
	if !nativeDeploymentsEnabled(g.config) {
		return
	}

	envExpr := "${{ needs.preflight.outputs.target_env }}"

	resultExpr := "success"
	if len(g.config.Environments) > 0 && len(g.config.Deploys) > 0 {
		var conds []string
		if g.deployOnly != nil {
			// The static disabled graph emits no prod ladder: its chains are
			// exactly the (deploy, destination) pairs, so the Deployment's
			// terminal status reads the pairs the graph actually emitted. A
			// pair outside the promotion skips, which is not a deploy failure.
			for _, pair := range g.deployOnly.pairList {
				conds = append(conds, fmt.Sprintf("(%s || needs.%s.result == 'skipped')",
					effectiveSuccessCond(pair.jobID, pair.deploy.Retries), pair.jobID))
			}
		} else {
			for i := range g.config.Deploys {
				d := &g.config.Deploys[i]
				// A promotion runs a subset of deploys (only those whose scope
				// includes the target env), and the prod deploy runs only in cascade
				// mode, so a deploy job legitimately SKIPS. A skip is not a deploy
				// failure, so success-or-skipped is the per-chain success signal.
				// The prod ladder is included so a failed prod deploy is not omitted
				// from the Deployment's terminal status. With retries each chain's
				// success is its effective result (any attempt succeeded), so a
				// chain a retry rescued reports success here too.
				for _, chain := range g.deployChains(d) {
					conds = append(conds, fmt.Sprintf("(%s || needs.%s.result == 'skipped')",
						effectiveSuccessCond(chain.jobID, chain.retries), chain.jobID))
				}
			}
		}
		resultExpr = fmt.Sprintf("${{ (%s) && 'success' || 'failure' }}", strings.Join(conds, " && "))
	}

	// A dry-run promote skips every deploy and must not create a real GitHub
	// Deployment; guard the Deployment lifecycle on the dispatch dry_run input.
	writeNativeDeploymentSteps(sb, g.config, envExpr, resultExpr, "github.event.inputs.dry_run != 'true'", "      ")
}

// writeConcurrency emits a top-level concurrency: block on the promote workflow.
// Every promote finalize pushes the same shared .github/manifest.yaml (env state)
// and writes shared release tags, so ANY two concurrent promote runs race on those
// non-fast-forward pushes regardless of mode. The group key is therefore the bare
// workflow name, which serializes all promote runs against each other. Queueing
// (cancel-in-progress: false) is safer than cancelling: promote mutates durable env
// state and tags, so abandoning a mid-flight run leaves state partially written.
func (g *PromoteGenerator) writeConcurrency(sb *strings.Builder) {
	sb.WriteString("concurrency:\n")

	// Component mode: emit a promote-namespaced per-component group and ignore
	// the resolved config's group entirely. Two traps make the resolved group
	// unusable here (see PromoteConcurrencyGroup):
	//   - the resolved config carries an orchestrate-<name>-... group, so
	//     honoring it would serialize this component's promote against its own
	//     orchestrate run (repo-global lane collision);
	//   - a manifest-global concurrency.group emitted bare would collapse every
	//     component's promote onto one literal lane.
	// The composed key always carries the component identity, so two components
	// never share a lane, and it never collides with the orchestrate namespace.
	// cancel-in-progress stays false: promote mutates durable env state and tags,
	// so queueing is safer than cancelling a mid-flight run.
	if g.componentName != "" {
		group := config.PromoteConcurrencyGroup(g.componentName)
		if g.globalConcurrencyGroup != "" {
			group = fmt.Sprintf("%s-%s", g.globalConcurrencyGroup, group)
		}
		fmt.Fprintf(sb, "  group: %s\n", group)
		sb.WriteString("  cancel-in-progress: false\n")
		sb.WriteString("\n")
		return
	}

	// Single-component mode. An operator-supplied group is namespaced into the
	// promote lane rather than emitted bare: bare, it would be byte-identical to
	// the group emitted on orchestrate, release, rollback and external-update, and
	// a concurrency group shared across workflows cancels all-but-the-latest
	// PENDING run repo-wide. cancel-in-progress stays pinned false for the same
	// reason it is pinned in component mode: promote mutates durable env state and
	// tags, so a mid-flight cancel leaves state partially written.
	group := config.WorkflowConcurrencyGroup(g.config.Concurrency, "promote", `"${{ github.workflow }}"`)
	fmt.Fprintf(sb, "  group: %s\n", group)
	sb.WriteString("  cancel-in-progress: false\n")
	sb.WriteString("\n")
}
