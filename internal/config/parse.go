package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"gopkg.in/yaml.v3"
)

// DefaultManifestFile is the default manifest file path
const DefaultManifestFile = ".github/manifest.yaml"

// DefaultManifestKey is the default key used in the manifest file
const DefaultManifestKey = "ci"

// ParseManifestFile reads and parses a manifest file with config under a specific key.
// The manifest must have the specified key (default: "ci") at the top level.
// Returns an error if the key is not found.
func ParseManifestFile(path, key string) (*CICDFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading manifest file: %w", err)
	}

	file, err := ParseManifestBytes(data, key)
	if err != nil {
		return nil, err
	}

	if file.Config != nil {
		file.Config.ManifestFile = path
	}
	return file, nil
}

// ParseManifestBytes parses manifest bytes with config under a specific key,
// mirroring ParseManifestFile without reading from disk. The manifest must have
// the specified key (default: "ci") at the top level. Returns an error if the
// key is not found. This is the entry point for reading a manifest fetched from
// a branch ref (for example, trunk) rather than the working tree.
func ParseManifestBytes(data []byte, key string) (*CICDFile, error) {
	if key == "" {
		key = DefaultManifestKey
	}

	var manifest map[string]interface{}
	if err := yaml.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("parsing manifest YAML: %w", err)
	}

	ciData, ok := manifest[key]
	if !ok {
		return nil, fmt.Errorf("manifest file missing required '%s' key at top level", key)
	}

	// Re-marshal and unmarshal to get the CICDFile structure
	ciBytes, err := yaml.Marshal(ciData)
	if err != nil {
		return nil, fmt.Errorf("marshaling %s section: %w", key, err)
	}

	var file CICDFile
	if err := yaml.Unmarshal(ciBytes, &file); err != nil {
		return nil, fmt.Errorf("parsing %s section: %w", key, err)
	}

	// Initialize state map if nil
	if file.State == nil {
		file.State = make(map[string]*EnvState)
	}

	// Ensure all environments have state entries
	if file.Config != nil {
		file.Config.ManifestKey = key
		for _, env := range file.Config.EnvironmentNames() {
			if file.State[env] == nil {
				file.State[env] = &EnvState{}
			}
		}
	}

	return &file, nil
}

// FindManifestFile looks for manifest.yaml or manifest.yml in the given directory.
// Returns the path to the found file, or empty string if not found.
func FindManifestFile(baseDir string) string {
	yamlPath := filepath.Join(baseDir, ".github", "manifest.yaml")
	if _, err := os.Stat(yamlPath); err == nil {
		return yamlPath
	}
	ymlPath := filepath.Join(baseDir, ".github", "manifest.yml")
	if _, err := os.Stat(ymlPath); err == nil {
		return ymlPath
	}
	return ""
}

// FindConfigFile finds the manifest file path.
// If baseDir is empty, uses current working directory.
// Returns the default path if no file is found.
func FindConfigFile(baseDir string) string {
	if baseDir == "" {
		baseDir, _ = os.Getwd()
	}

	if found := FindManifestFile(baseDir); found != "" {
		return found
	}

	// Return default path even if not found (let Parse handle the error)
	return DefaultManifestFile
}

// ParseWithKey reads and parses a manifest file with config under a specific key.
// The manifest must have the specified key (default: "ci") at the top level.
func ParseWithKey(path, key string) (*TrunkConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config file: %w", err)
	}

	if key == "" {
		key = DefaultManifestKey
	}

	var manifest map[string]interface{}
	if err := yaml.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("parsing manifest YAML: %w", err)
	}

	ciData, ok := manifest[key]
	if !ok {
		return nil, fmt.Errorf("manifest file missing required '%s' key at top level", key)
	}

	// Re-marshal and unmarshal to get the CICDFile structure
	ciBytes, err := yaml.Marshal(ciData)
	if err != nil {
		return nil, fmt.Errorf("marshaling %s section: %w", key, err)
	}

	var file CICDFile
	if err := yaml.Unmarshal(ciBytes, &file); err != nil {
		return nil, fmt.Errorf("parsing %s section: %w", key, err)
	}

	if file.Config == nil {
		return nil, fmt.Errorf("manifest file missing 'config' section under '%s'", key)
	}

	file.Config.ManifestFile = path
	file.Config.ManifestKey = key
	return file.Config, nil
}

// Parse reads and parses a manifest file with config under the default "ci" key.
func Parse(path string) (*TrunkConfig, error) {
	return ParseWithKey(path, DefaultManifestKey)
}

// Validate checks the configuration for errors
func Validate(cfg *TrunkConfig) []string {
	var errors []string

	// Schema version compatibility is a fatal-class check: an unreadable schema
	// must block generation. Warnings (omitted/older-supported version) are
	// surfaced separately via ParseResult.Warnings, not here.
	if _, fatalErr := cfg.ValidateSchemaVersion(); fatalErr != nil {
		errors = append(errors, fatalErr.Error())
	}

	// Empty environments is valid - means pre-release -> release only (no deployments)

	envSet := make(map[string]bool)
	envNames := cfg.EnvironmentNames()
	for i, env := range envNames {
		envSet[env] = true
		// Environment names key job IDs and ${{ }} expression references, so they
		// must be job-ID-safe.
		errors = append(errors, validateJobIDSafeName(fmt.Sprintf("environments[%d]", i), env)...)
	}
	// Fold-specific structural rules for the environments list of objects: names
	// must be non-empty and unique, and any declared role must be a known value.
	errors = append(errors, validateEnvironments(cfg)...)

	// Raw-name uniqueness is not enough: output keys collapse hyphens to
	// underscores (see OutputKey), so names distinguished only by "-" versus
	// "_" would emit colliding outputs. Checked per section below.
	errors = append(errors, validateOutputKeyCollisions("environments", envNames)...)

	// Build name sets for each section (builds and deploys can share names).
	// Ordered slices are kept alongside for the output-key collision check so
	// its error messages are deterministic.
	buildNames := make(map[string]bool)
	deployNames := make(map[string]bool)
	buildNameList := make([]string, 0, len(cfg.Builds))
	deployNameList := make([]string, 0, len(cfg.Deploys))

	// Known-field sets for callback strictness, derived once from the struct tags.
	buildFields := knownYAMLFields(reflect.TypeOf(BuildConfig{}))
	deployFields := knownYAMLFields(reflect.TypeOf(DeployConfig{}))

	// Validate builds
	for i, b := range cfg.Builds {
		errors = append(errors, validateUnknownCallbackFields(fmt.Sprintf("builds[%d]", i), b.Extra, buildFields)...)
		if b.Name == "" {
			errors = append(errors, fmt.Sprintf("builds[%d].name is required", i))
		} else if buildNames[b.Name] {
			errors = append(errors, fmt.Sprintf("duplicate build name: %s", b.Name))
		} else {
			buildNames[b.Name] = true
			buildNameList = append(buildNameList, b.Name)
		}
		// The name becomes part of the job ID (build-<name>); enforce the job-ID
		// grammar so generation cannot emit invalid YAML.
		errors = append(errors, validateJobIDSafeName(fmt.Sprintf("builds[%d].name", i), b.Name)...)
		// workflow XOR run: exactly one must be set.
		errors = append(errors, validateWorkflowRunXOR(fmt.Sprintf("builds[%d]", i), b.Workflow, b.Run, b.Shell)...)
		errors = append(errors, validateLocalCallbackWorkflowPath(fmt.Sprintf("builds[%d]", i), b.Workflow)...)

		// Reusable-workflow callbacks cannot carry job-control fields that GHA
		// rejects on a jobs.<id>.uses call. matrix: is builds-only.
		isReusable := b.Workflow != ""
		errors = append(errors, validateJobControlFields(fmt.Sprintf("builds[%d]", i), isReusable, b.RunsOn, b.Concurrency)...)
		errors = append(errors, validatePermissions(fmt.Sprintf("builds[%d]", i), b.Permissions)...)
		errors = append(errors, validateSecrets(fmt.Sprintf("builds[%d]", i), b.Secrets)...)

		// Release-artifact names and paths are spliced into the emitted upload
		// shell; keep them inside the grammar that shell can carry safely.
		errors = append(errors, validateArtifacts(fmt.Sprintf("builds[%d]", i), b.Artifacts)...)

		// Validate run_policy, on_failure, and retries
		errors = append(errors, validateCallbackPolicy(fmt.Sprintf("builds[%d]", i), b.RunPolicy, b.OnFailure, b.Retries)...)

		// Matrix dimension keys are emitted raw as YAML mapping keys and inside
		// ${{ matrix.<key> }} expressions; enforce the GHA matrix identifier
		// grammar and non-empty axes here so generation cannot emit a workflow
		// that fails at the first run.
		errors = append(errors, validateMatrix(fmt.Sprintf("builds[%d]", i), b.Matrix)...)

		// Trigger globs are emitted as single-quoted paths-filter entries; only
		// a line break (or a blank entry) cannot be carried.
		errors = append(errors, validatePathPatterns(fmt.Sprintf("builds[%d].triggers", i), b.Triggers)...)

		// Operator input keys/values reach with: lines in the orchestrate workflow.
		errors = append(errors, validateCallbackInputShapes(fmt.Sprintf("builds[%d]", i), b.Inputs)...)

		// artifact_upload globs and download names reach with: path lines and
		// derived job IDs.
		errors = append(errors, validatePassthroughArtifact(fmt.Sprintf("builds[%d]", i), b.PassthroughArtifact)...)

		// Validate depends_on references using ResolveDependency
		for _, dep := range b.DependsOn {
			if _, err := cfg.ResolveDependency(dep, CallbackTypeBuild); err != nil {
				errors = append(errors, fmt.Sprintf("builds[%d].depends_on: %s", i, err.Error()))
			}
		}

		// optional_depends_on resolves exactly like depends_on (ordering-only).
		for _, dep := range b.OptionalDependsOn {
			if _, err := cfg.ResolveDependency(dep, CallbackTypeBuild); err != nil {
				errors = append(errors, fmt.Sprintf("builds[%d].optional_depends_on: %s", i, err.Error()))
			}
		}

		// Validate env_inputs keys match top-level environments
		for envKey := range b.EnvInputs {
			if !envSet[envKey] {
				errors = append(errors, fmt.Sprintf("builds[%d].env_inputs has key '%s' which is not in environments %v", i, envKey, envNames))
			}
		}
	}

	// Validate deploys
	for i, d := range cfg.Deploys {
		errors = append(errors, validateUnknownCallbackFields(fmt.Sprintf("deploys[%d]", i), d.Extra, deployFields)...)
		if d.Name == "" {
			errors = append(errors, fmt.Sprintf("deploys[%d].name is required", i))
		} else if deployNames[d.Name] {
			errors = append(errors, fmt.Sprintf("duplicate deploy name: %s", d.Name))
		} else {
			deployNames[d.Name] = true
			deployNameList = append(deployNameList, d.Name)
		}
		// The name becomes part of the job ID (deploy-<name>); enforce the job-ID
		// grammar so generation cannot emit invalid YAML.
		errors = append(errors, validateJobIDSafeName(fmt.Sprintf("deploys[%d].name", i), d.Name)...)
		// workflow XOR run: exactly one must be set.
		errors = append(errors, validateWorkflowRunXOR(fmt.Sprintf("deploys[%d]", i), d.Workflow, d.Run, d.Shell)...)
		errors = append(errors, validateLocalCallbackWorkflowPath(fmt.Sprintf("deploys[%d]", i), d.Workflow)...)

		// Reusable-workflow callbacks cannot carry job-control fields that GHA
		// rejects on a jobs.<id>.uses call. rollout: is deploys-only.
		isReusable := d.Workflow != ""
		errors = append(errors, validateJobControlFields(fmt.Sprintf("deploys[%d]", i), isReusable, d.RunsOn, d.Concurrency)...)
		errors = append(errors, validatePermissions(fmt.Sprintf("deploys[%d]", i), d.Permissions)...)
		errors = append(errors, validateSecrets(fmt.Sprintf("deploys[%d]", i), d.Secrets)...)
		errors = append(errors, validateRollout(fmt.Sprintf("deploys[%d]", i), d.Rollout, envNames)...)
		errors = append(errors, validateDeployTarget(fmt.Sprintf("deploys[%d]", i), d.DeployTarget)...)

		// Validate run_policy, on_failure, and retries
		errors = append(errors, validateCallbackPolicy(fmt.Sprintf("deploys[%d]", i), d.RunPolicy, d.OnFailure, d.Retries)...)

		// Trigger globs are emitted as single-quoted paths-filter entries.
		errors = append(errors, validatePathPatterns(fmt.Sprintf("deploys[%d].triggers", i), d.Triggers)...)

		// Operator input keys/values reach with: lines in the orchestrate workflow.
		errors = append(errors, validateCallbackInputShapes(fmt.Sprintf("deploys[%d]", i), d.Inputs)...)
		errors = append(errors, validatePassthroughArtifact(fmt.Sprintf("deploys[%d]", i), d.PassthroughArtifact)...)

		// Validate depends_on references using ResolveDependency
		// Deploys can depend on builds (preferred) or other deploys
		for _, dep := range d.DependsOn {
			if _, err := cfg.ResolveDependency(dep, CallbackTypeDeploy); err != nil {
				errors = append(errors, fmt.Sprintf("deploys[%d].depends_on: %s", i, err.Error()))
			}
		}

		// optional_depends_on resolves exactly like depends_on (ordering-only).
		for _, dep := range d.OptionalDependsOn {
			if _, err := cfg.ResolveDependency(dep, CallbackTypeDeploy); err != nil {
				errors = append(errors, fmt.Sprintf("deploys[%d].optional_depends_on: %s", i, err.Error()))
			}
		}

		// Validate env_inputs keys match top-level environments
		for envKey := range d.EnvInputs {
			if !envSet[envKey] {
				errors = append(errors, fmt.Sprintf("deploys[%d].env_inputs has key '%s' which is not in environments %v", i, envKey, envNames))
			}
		}
	}

	// Reject names within a section whose output keys collide after the
	// hyphen-to-underscore collapse (see OutputKey). Raw-name uniqueness above
	// does not catch a "-"/"_" twin, which would silently shadow one entry's
	// generated outputs.
	errors = append(errors, validateOutputKeyCollisions("builds", buildNameList)...)
	errors = append(errors, validateOutputKeyCollisions("deploys", deployNameList)...)

	// Validate the validate callback structural rules.
	if cfg.Validate != nil {
		v := cfg.Validate
		errors = append(errors, validateWorkflowRunXOR("validate", v.Workflow, v.Run, v.Shell)...)
		errors = append(errors, validateLocalCallbackWorkflowPath("validate", v.Workflow)...)
		isReusable := v.Workflow != ""
		errors = append(errors, validateJobControlFields("validate", isReusable, v.RunsOn, v.Concurrency)...)
		errors = append(errors, validatePermissions("validate", v.Permissions)...)
		errors = append(errors, validateSecrets("validate", v.Secrets)...)
		// run_policy/on_failure/retries obey the same rules as builds and
		// deploys. Retries is a pointer here (inheritance deep-merge contract);
		// RetryCount folds nil to 0, which is inside the bound.
		errors = append(errors, validateCallbackPolicy("validate", v.RunPolicy, v.OnFailure, v.RetryCount())...)
		errors = append(errors, validatePathPatterns("validate.triggers", v.Triggers)...)
		errors = append(errors, validateCallbackInputShapes("validate", v.Inputs)...)
	}

	// Unknown/misspelled top-level keys are hard errors (front-1 strictness),
	// mirroring the per-component unknown-field rejection one level up.
	errors = append(errors, validateUnknownTopLevel(cfg)...)

	// Reserved-schema usage is a hard error (front-2 strictness): a field that
	// parses but is not wired to generation must not be silently accepted.
	errors = append(errors, validateReservedFields(cfg)...)

	// Config-level structural validation for v1 reserved fields.
	errors = append(errors, validateConfigLevel(cfg)...)
	errors = append(errors, validateComponents(cfg)...)
	errors = append(errors, validateVersionOverrides(cfg.ReleaseBuild)...)

	// Validate release_build.tag reference
	if cfg.ReleaseBuild != nil && cfg.ReleaseBuild.Tag != "" {
		parts := strings.SplitN(cfg.ReleaseBuild.Tag, ".", 2)
		if len(parts) != 2 {
			errors = append(errors, "release_build.tag invalid format (expected callback.output, e.g., goreleaser.tag)")
		} else {
			callbackName := parts[0]
			// The output segment is dereferenced inside a
			// ${{ needs.<job>.outputs.<output> }} expression.
			if !ghaIdentifierRe.MatchString(parts[1]) {
				errors = append(errors, fmt.Sprintf(
					"release_build.tag output %q must start with a letter or underscore and contain only letters, digits, hyphens, and underscores", parts[1]))
			}
			// Check where callback exists
			inBuilds := buildNames[callbackName]
			inDeploys := deployNames[callbackName]
			inValidate := callbackName == "validate" && cfg.Validate != nil

			if !inBuilds && !inDeploys && !inValidate {
				errors = append(errors, fmt.Sprintf("release_build.tag references unknown callback: %s", callbackName))
			} else if (inBuilds && inDeploys) || (inBuilds && inValidate) || (inDeploys && inValidate) {
				// Conflict - multiple callbacks with same name
				var locations []string
				if inBuilds {
					locations = append(locations, "build:"+callbackName)
				}
				if inDeploys {
					locations = append(locations, "deploy:"+callbackName)
				}
				if inValidate {
					locations = append(locations, "validate:"+callbackName)
				}
				errors = append(errors, fmt.Sprintf("release_build.tag '%s' is ambiguous: exists as %s. Use explicit prefix (e.g., build:%s.output)",
					callbackName, strings.Join(locations, ", "), callbackName))
			}
		}
	}

	// The publish callback is a reusable-workflow reference, and the promote
	// generator emits the publish step only when the path is non-empty. An
	// empty one is accepted by YAML and then silently drops the step, so a
	// manifest would declare publish and never publish. Required, per schema.
	if cfg.Publish != nil && cfg.Publish.Workflow == "" {
		errors = append(errors, "publish.workflow is required when a publish block is present")
	}

	// Validate external repos (for primary repos)
	externalDeployNames := make(map[string]bool)
	for i, ext := range cfg.External {
		if ext.Repo == "" {
			errors = append(errors, fmt.Sprintf("external[%d].repo is required", i))
		}
		// An external entry exists to coordinate deploys in another repo. With
		// none it emits no jobs and coordinates nothing, so the entry is inert
		// rather than wrong, and nothing surfaces that. Required, per schema.
		if len(ext.Deploys) == 0 {
			errors = append(errors, fmt.Sprintf("external[%d].deploys is required and must not be empty", i))
		}

		for j, d := range ext.Deploys {
			if d.Name == "" {
				errors = append(errors, fmt.Sprintf("external[%d].deploys[%d].name is required", i, j))
			} else {
				// Check for duplicate external deploy names
				if externalDeployNames[d.Name] {
					errors = append(errors, fmt.Sprintf("duplicate external deploy name: %s", d.Name))
				} else {
					externalDeployNames[d.Name] = true
				}
				// Check for conflicts with local deploy names
				if deployNames[d.Name] {
					errors = append(errors, fmt.Sprintf("external deploy name '%s' conflicts with local deploy name", d.Name))
				}
			}
			// External deploys also key job IDs (deploy-<name>); enforce the grammar.
			errors = append(errors, validateJobIDSafeName(fmt.Sprintf("external[%d].deploys[%d].name", i, j), d.Name)...)
			prefix := fmt.Sprintf("external[%d].deploys[%d]", i, j)
			errors = append(errors, validateExternalDeployWorkflowOnly(prefix, d.Workflow, d.Run, d.Shell)...)
			// on_update.deploy is opt-in and reusable-workflow only, mirroring the
			// workflow-only policy enforced above. When the block is present its
			// workflow path is required.
			errors = append(errors, validateOnUpdate(prefix, d.OnUpdate)...)
			// External deploys are always reusable-workflow callbacks.
			errors = append(errors, validateJobControlFields(prefix, true, d.RunsOn, d.Concurrency)...)
			errors = append(errors, validatePermissions(prefix, d.Permissions)...)
			errors = append(errors, validateSecrets(prefix, d.Secrets)...)
			errors = append(errors, validateRollout(prefix, d.Rollout, envNames)...)
			errors = append(errors, validateDeployTarget(prefix, d.DeployTarget)...)
			for _, dep := range d.OptionalDependsOn {
				if _, err := cfg.ResolveDependency(dep, CallbackTypeExternal); err != nil {
					errors = append(errors, fmt.Sprintf("%s.optional_depends_on: %s", prefix, err.Error()))
				}
			}
		}
	}

	// Validate notify config (for satellite repos)
	if cfg.Notify != nil {
		if cfg.Notify.Repo == "" {
			errors = append(errors, "notify.repo is required")
		}
	}

	// Check for mutually exclusive: can't be both primary and satellite
	if len(cfg.External) > 0 && cfg.Notify != nil {
		errors = append(errors, "cannot have both 'external' (primary) and 'notify' (satellite) config - a repo must be one or the other")
	}

	// Check for circular dependencies
	if cycleErr := detectCycles(cfg); cycleErr != "" {
		errors = append(errors, cycleErr)
	}

	// Checks-only mode contract (#732): the reduced read-only installation must
	// select at least one check lane and must not enable write-capable
	// companions. Validated here so plan, generate-workflow, verify and
	// --validate-only all enforce the same contract; the generator and Plan
	// never re-derive it.
	if cfg.ChecksOnly {
		errors = append(errors, validateChecksOnly(cfg)...)
	}

	// Release-disabled promotion pin contract (#750): a deploy-only promote
	// workflow's preflight passes --require-deploy-only-v1, and the built-in
	// default pin predates that flag, so an unpinned manifest would generate a
	// workflow whose every promotion fails preflight before any deploy.
	// Validated here so plan, generate-workflow, verify and --validate-only
	// all enforce the same contract before any file is written, sharing the
	// checks-only pin guard's conscious-pinning rule. Refused only where a
	// promote workflow is really generated: checks-only installs no promote
	// lane, a single-environment manifest keeps the release workflow, and
	// with components: the root emits no repo-wide promote file, so each
	// resolved component is judged on its own disabling below.
	if !cfg.ChecksOnly && !cfg.HasComponents() && !cfg.IsSingleEnvironment() &&
		!cfg.ReleaseEnabled() && cfg.CLIVersionUnpinned() {
		errors = append(errors, deployOnlyPinRefusal())
	}

	// Component-scope closure: every rule above runs against the top-level
	// manifest, but the generator consumes each component's RESOLVED
	// (shared-defaults-plus-overrides) configuration, so a per-component
	// override would otherwise bypass every check. Validate each resolved
	// component with the same rules. Errors whose message already surfaced at
	// the top level are inherited values reported once there and skipped here;
	// everything else is attributed to its component.
	if len(cfg.Components) > 0 {
		topSeen := make(map[string]bool, len(errors))
		for _, e := range errors {
			topSeen[e] = true
		}
		for _, name := range sortedComponentKeys(cfg.Components) {
			resolved, err := cfg.ResolveComponent(name)
			if err != nil {
				errors = append(errors, fmt.Sprintf("components.%s: %v", name, err))
				continue
			}
			for _, e := range Validate(resolved.Config) {
				if topSeen[e] {
					continue
				}
				// A single-environment root generates no promote workflow for any
				// component — the root keeps the single release workflow, and
				// promote-<name>.yaml files are fanned out only for a
				// multi-environment root — so the component's own multi-environment
				// disabled pin refusal, fired inside the recursive Validate above,
				// has no promote surface to bite and is skipped here. The
				// root-level guard above already judged the only promotion path
				// this manifest has.
				if cfg.IsSingleEnvironment() && e == deployOnlyPinRefusal() {
					continue
				}
				errors = append(errors, fmt.Sprintf("components.%s: %s", name, e))
			}
			// A multi-environment manifest emits a promote-<name>.yaml for EVERY
			// component regardless of the component's own resolved environment
			// count, and a disabled resolved config's preflight carries
			// --require-deploy-only-v1. The recursive pass above exempts a
			// single-environment resolved config (a single-environment ROOT keeps
			// the release workflow), so the contract is re-judged here on the
			// root's promote-surface decision.
			if !cfg.ChecksOnly && !cfg.IsSingleEnvironment() &&
				resolved.Config.IsSingleEnvironment() &&
				!resolved.Config.ReleaseEnabled() && resolved.Config.CLIVersionUnpinned() {
				errors = append(errors, fmt.Sprintf("components.%s: %s", name, deployOnlyPinRefusal()))
			}
		}
	}

	return errors
}

// deployOnlyPinRefusal is the shared error for the release-disabled
// promotion pin contract (#750). It names what to set: an explicit cli_version
// carrying deploy-only promotion support, or re-enabling release management.
func deployOnlyPinRefusal() string {
	return fmt.Sprintf("release_build.disabled promotion requires an explicit cli_version pinned to a cascade release that includes deploy-only promotion support; leaving it unset resolves to the built-in default %s, which predates this mode, so the generated preflight would pass --require-deploy-only-v1 to a CLI that rejects the flag and every promotion would fail before any deploy. Set cli_version to a cascade release that ships deploy-only promotion, or re-enable release management", DefaultCLIVersion)
}

// validateChecksOnly enforces the checks-only contract (#732): at least one
// read-only check lane must be selected, and write-capable companions must be
// off. Runs against the top-level config; a resolved component inherits the
// global flag, so the recursion inside Validate surfaces the same errors once
// and the caller deduplicates them.
func validateChecksOnly(cfg *TrunkConfig) []string {
	var errs []string

	// At least one check lane must be enabled: checks-only with nothing selected
	// would install zero files, which is never what the operator wants.
	selected := []string(nil)
	if cfg.ValidateCheck.IsEnabled() {
		selected = append(selected, "validate_check")
	}
	if cfg.MergeQueue != nil && cfg.MergeQueue.Enabled {
		selected = append(selected, "merge_queue")
	}
	if cfg.PRPreview.IsEnabled() {
		selected = append(selected, "pr_preview")
	}
	if cfg.DriftCheck != nil && cfg.DriftCheck.Enabled {
		selected = append(selected, "drift_check")
	}
	if len(selected) == 0 {
		errs = append(errs, "checks_only requires at least one check lane: set enabled: true on at least one of validate_check, merge_queue, pr_preview or drift_check")
	}

	// Both comment companions hold write scopes (pull-requests: write) and post
	// to pull requests, so they are writers even though their workflow files
	// live alongside the read-only checks. They stay a normal-mode option.
	if cfg.DriftCheck != nil && cfg.DriftCheck.Comment {
		errs = append(errs, "checks_only cannot include drift_check.comment: the comment companion holds pull-requests: write; disable it or leave checks_only unset")
	}
	if cfg.PRPreview.HasComment() {
		errs = append(errs, "checks_only cannot include pr_preview.comment: the inline comment step holds pull-requests: write; disable it or leave checks_only unset")
	}

	// The reconcile lane adopts external pin changes back into the manifest: a
	// state writer by definition. Checks-only installs no state machinery.
	if cfg.Reconcile != nil && cfg.Reconcile.Enabled {
		errs = append(errs, "checks_only cannot include reconcile.enabled: the reconcile companion writes manifest changes; disable it or leave checks_only unset")
	}

	// The generated drift-check workflow embeds `cascade verify --config <path>`
	// without --manifest-key, so it always verifies the default key. A custom
	// manifest key would generate a check that reads the wrong config; refuse it
	// instead of emitting a misleading lane.
	if key := cfg.GetManifestKey(); key != DefaultManifestKey {
		errs = append(errs, fmt.Sprintf("checks_only does not support manifest_key %q: the generated drift check runs verify against the default %q key; leave manifest_key unset or leave checks_only unset", key, DefaultManifestKey))
	}

	// The generated checks run the pinned CLI, and the checks-only install
	// modes (verify's drift lane and plan's --cli-install threading) postdate
	// the built-in default pin. An unpinned manifest resolves to that built-in
	// default, which predates the mode, so require an explicit cli_version.
	// This is a conscious-pinning guard, not a compatibility test: it must not
	// compare against DefaultCLIVersion, because that default moves every
	// release — a bump would then reject a compatible explicit pin while
	// accepting the previous default pinned verbatim. The operator owns
	// verifying the pinned release actually includes checks-only support, and
	// the generated files fail closed on an incompatible CLI either way.
	if cfg.CLIVersionUnpinned() {
		errs = append(errs, fmt.Sprintf("checks_only requires an explicit cli_version pinned to a cascade release that includes checks-only support; leaving it unset resolves to the built-in default %s, which predates this mode", DefaultCLIVersion))
	}

	return errs
}

// GetBuildNames returns a list of all build names
func GetBuildNames(cfg *TrunkConfig) []string {
	names := make([]string, len(cfg.Builds))
	for i, b := range cfg.Builds {
		names[i] = b.Name
	}
	return names
}

// GetDeployNames returns a list of all deploy names
func GetDeployNames(cfg *TrunkConfig) []string {
	names := make([]string, len(cfg.Deploys))
	for i, d := range cfg.Deploys {
		names[i] = d.Name
	}
	return names
}

// detectCycles checks for circular dependencies in the callback graph
// Uses prefixed job IDs (build-app, deploy-app) to handle name collisions
func detectCycles(cfg *TrunkConfig) string {
	// Build adjacency list using prefixed job IDs
	deps := make(map[string][]string)

	// resolveEdges resolves a callback's hard and optional dependencies into
	// prefixed job IDs. optional_depends_on participates in cycle detection
	// exactly like depends_on (it still adds a needs: edge for ordering).
	resolveEdges := func(hard, optional []string, fromType string) []string {
		var resolvedDeps []string
		for _, dep := range hard {
			if resolved, err := cfg.ResolveDependency(dep, fromType); err == nil {
				resolvedDeps = append(resolvedDeps, resolved)
			}
		}
		for _, dep := range optional {
			if resolved, err := cfg.ResolveDependency(dep, fromType); err == nil {
				resolvedDeps = append(resolvedDeps, resolved)
			}
		}
		return resolvedDeps
	}

	// Add builds with resolved dependencies
	for _, b := range cfg.Builds {
		jobID := JobID(CallbackTypeBuild, b.Name)
		deps[jobID] = resolveEdges(b.DependsOn, b.OptionalDependsOn, CallbackTypeBuild)
	}

	// Add deploys with resolved dependencies
	for _, d := range cfg.Deploys {
		jobID := JobID(CallbackTypeDeploy, d.Name)
		deps[jobID] = resolveEdges(d.DependsOn, d.OptionalDependsOn, CallbackTypeDeploy)
	}

	// DFS for cycle detection
	visited := make(map[string]int) // 0=unvisited, 1=visiting, 2=visited
	var path []string

	var dfs func(node string) string
	dfs = func(node string) string {
		if visited[node] == 1 {
			// Found cycle - build path string
			cycleStart := -1
			for i, n := range path {
				if n == node {
					cycleStart = i
					break
				}
			}
			cyclePath := append(path[cycleStart:], node)
			return fmt.Sprintf("circular dependency detected: %s", strings.Join(cyclePath, " -> "))
		}
		if visited[node] == 2 {
			return ""
		}

		visited[node] = 1
		path = append(path, node)

		for _, dep := range deps[node] {
			if result := dfs(dep); result != "" {
				return result
			}
		}

		path = path[:len(path)-1]
		visited[node] = 2
		return ""
	}

	for name := range deps {
		if visited[name] == 0 {
			if result := dfs(name); result != "" {
				return result
			}
		}
	}

	return ""
}
