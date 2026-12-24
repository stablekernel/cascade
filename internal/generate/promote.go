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
	// Only generate this step if at least one deploy has inputs
	hasDeploysWithInputs := false
	for _, d := range g.config.Deploys {
		if len(d.Inputs) > 0 {
			hasDeploysWithInputs = true
			break
		}
	}

	if !hasDeploysWithInputs {
		return
	}

	sb.WriteString("      - name: Build Deploy Matrices\n")
	sb.WriteString("        id: build-matrices\n")
	sb.WriteString("        env:\n")
	sb.WriteString("          PROMOTION_RESULT: ${{ steps.preflight.outputs.promotion_result }}\n")
	// Route each deploy's serialized input JSON through env: indirection so
	// operator-authored values never appear inside a shell quote literal in
	// the run script (same pattern as the dispatch-input handling in the
	// external update workflow).
	for _, d := range g.config.Deploys {
		if len(d.Inputs) == 0 {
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

	// Generate matrix building logic for each deploy with inputs
	for _, d := range g.config.Deploys {
		if len(d.Inputs) == 0 {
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
			g.writeMatrixBuildingLogic(sb, outputName, true)
			fmt.Fprintf(sb, "          ENVS_%s=\"${ENVS_%s}]\"\n", upper, upper)
			fmt.Fprintf(sb, "          echo \"deploy_%s_envs=$ENVS_%s\" >> \"$GITHUB_OUTPUT\"\n", outputName, upper)
			fmt.Fprintf(sb, "          echo \"::notice::Deploy %s envs: $ENVS_%s\"\n", d.Name, upper)
			sb.WriteString("          \n")
			continue
		}

		fmt.Fprintf(sb, "          # Build matrix for deploy: %s\n", d.Name)
		fmt.Fprintf(sb, "          MATRIX_%s='['\n", upper)

		// The input JSON is env-routed on the step; the logic reads it back.
		g.writeMatrixBuildingLogic(sb, outputName, false)

		fmt.Fprintf(sb, "          MATRIX_%s=\"${MATRIX_%s}]\"\n", upper, upper)
		fmt.Fprintf(sb, "          echo \"deploy_%s_matrix=$MATRIX_%s\" >> \"$GITHUB_OUTPUT\"\n", outputName, upper)
		fmt.Fprintf(sb, "          echo \"::notice::Deploy %s matrix: $MATRIX_%s\"\n", d.Name, upper)
		sb.WriteString("          \n")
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
func (g *PromoteGenerator) writeMatrixBuildingLogic(sb *strings.Builder, outputName string, perEnv bool) {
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

	// Document cascade targets
	cascadeTargets := g.config.GetCascadeTargets()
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
	for _, ct := range g.config.GetCascadeTargets() {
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

	// Add build-matrices outputs for each deploy with inputs: the matrix at
	// retries 0, or (retries > 0, #626) the per-environment fan-out contract —
	// the promotion-target envs list the jobs gate on, plus each target's
	// resolved-input JSON.
	for _, d := range g.config.Deploys {
		if len(d.Inputs) == 0 {
			continue
		}
		outputName := strings.ReplaceAll(d.Name, "-", "_")
		if g.perEnvFanOut(&d) {
			fmt.Fprintf(sb, "      deploy_%s_envs: ${{ steps.build-matrices.outputs.deploy_%s_envs }}\n", outputName, outputName)
			for _, env := range g.perEnvTargetEnvs() {
				envKey := strings.ReplaceAll(env, "-", "_")
				fmt.Fprintf(sb, "      deploy_%s_inputs_%s: ${{ steps.build-matrices.outputs.deploy_%s_inputs_%s }}\n",
					outputName, envKey, outputName, envKey)
			}
		} else {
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
	// These run in parallel with other deploy jobs when has_prod_deployment == 'true'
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
		if d.SupportsDryRun {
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
	sb.WriteString("    with:\n")
	// The job stands for exactly this environment, which the gate already
	// proved is in the promotion, so the environment input is the literal -
	// but only for a callee that declares it, so the with: block never passes
	// an input GitHub would reject at parse (#706). Skip when the manifest
	// wires environment explicitly so the block never emits a duplicate
	// mapping key (the input loop below covers it).
	if _, ok := d.Inputs["environment"]; !ok && declared["environment"] {
		fmt.Fprintf(sb, "      environment: %s\n", env)
	}
	if _, ok := d.Inputs["sha"]; !ok && declared["sha"] {
		fmt.Fprintf(sb, "      sha: ${{ fromJSON(needs.preflight.outputs.deploy_%s_inputs_%s).sha }}\n", outputName, envKey)
	}
	// When the callback declares the dry_run input, forward the dispatch
	// input so it can emulate internally (#705's declared-inputs rule, the
	// same one the matrix path applies). Skip when the manifest already wires
	// dry_run as an explicit input, so the with: block never emits a duplicate
	// mapping key (the input loop below threads it from the per-environment
	// JSON, the fan-out's counterpart of the matrix entry).
	if _, ok := d.Inputs["dry_run"]; !ok && declared["dry_run"] {
		sb.WriteString("      dry_run: ${{ github.event.inputs.dry_run == 'true' }}\n")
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
		fmt.Fprintf(sb, "      %s: %s\n", name, passthroughInputValue(d, name))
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
		fmt.Fprintf(sb, "      %s: ${{ fromJSON(needs.preflight.outputs.deploy_%s_inputs_%s).%s }}\n",
			inputName, outputName, envKey, inputName)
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

func (g *PromoteGenerator) writeFinalizeJob(sb *strings.Builder) {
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
	if len(g.config.Environments) > 0 {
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

	sb.WriteString("  finalize:\n")
	sb.WriteString("    name: Finalize\n")
	fmt.Fprintf(sb, "    needs: [%s]\n", strings.Join(needs, ", "))
	sb.WriteString("    if: always() && needs.preflight.result == 'success'\n")
	sb.WriteString("    runs-on: ubuntu-latest\n")

	// Push the write scopes down to the finalize job: contents: write to commit
	// state, actions: write to dispatch the Release workflow, and deployments:
	// write when the GitHub Deployments API is enabled. The top-level block stays
	// read-only.
	finalizeScopes := [][2]string{{"contents", "write"}, {"actions", "write"}}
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
	// Deploy result env vars reference deploy jobs, which only exist when there
	// is at least one environment. Skip them otherwise so finalize does not
	// dereference a job that was never emitted. DEPLOYS_TO_RUN forwards
	// preflight's planned deploy set verbatim so finalize can refuse the state
	// write when planned deploys all skipped (nothing actually deployed);
	// it rides the same condition because the plan is only meaningful when
	// deploy jobs exist.
	if len(g.config.Environments) > 0 {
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
	sb.WriteString("        run: |\n")
	fmt.Fprintf(sb, "          cascade promote finalize \\\n")
	fmt.Fprintf(sb, "            --config %s \\\n", g.getManifestFilePath())
	g.writeComponentFlag(sb, "            ")
	sb.WriteString("            --promotion-result \"$PROMOTION_RESULT\" \\\n")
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
