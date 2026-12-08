// Package calleecheck verifies cascade's cross-repo reusable-workflow calls
// against the callees' real workflow_call inputs.
//
// Generation never reads a callee in another repository: it would make the
// generated workflows depend on network access, a token, and whatever the
// callee's ref points at today, so the drift check would flap. Generation
// assumes a cross-repo callee declares the standard environment and sha inputs,
// dry_run only when the manifest opts in with supports_dry_run, and the inputs
// the manifest wires. GitHub rejects the whole run at startup when a call
// passes an input the callee does not declare, or leaves out one the callee
// requires, so that assumption is checked here instead: `cascade lint
// --check-callees` fetches each cross-repo callee at its ref and reports every
// mismatch before the generated workflows ever run.
package calleecheck

import (
	"fmt"
	"os/exec"
	"sort"
	"strings"

	"github.com/stablekernel/cascade/internal/config"
	"github.com/stablekernel/cascade/internal/generate"
)

// Call is one cross-repo reusable-workflow call the generated workflows make.
type Call struct {
	// Callback names the manifest entry, e.g. "deploy cdk" or "build sharedlib".
	Callback string
	// Workflow is the callee reference as emitted: org/repo/path@ref.
	Workflow string
	// Passes lists the inputs the generated call passes, sorted.
	Passes []string
}

// Fetcher returns the raw contents of path in owner/repo at ref.
type Fetcher func(owner, repo, path, ref string) ([]byte, error)

// Calls lists every cross-repo call the manifest generates and the inputs each
// passes, following the generator's rule for a callee it cannot read
// (generate.CrossRepoInputs). Local callees are left out: the generator reads
// those from disk and passes only what they declare.
func Calls(cfg *config.TrunkConfig) []Call {
	var calls []Call
	hasEnvironments := len(cfg.Environments) > 0
	add := func(callback, workflow, callbackType string, inputs map[string]interface{}, supportsDryRun, alwaysEnvironment bool) {
		if !config.IsExternalWorkflow(workflow) {
			return
		}
		passes := generate.CrossRepoInputs(callbackType, inputs, supportsDryRun)
		if !hasEnvironments && !alwaysEnvironment {
			passes = without(passes, "environment")
		}
		sort.Strings(passes)
		calls = append(calls, Call{Callback: callback, Workflow: workflow, Passes: passes})
	}

	if cfg.Validate != nil {
		add("validate", cfg.Validate.Workflow, config.CallbackTypeValidate, cfg.Validate.Inputs, cfg.Validate.DryRunSupported(), false)
	}
	for _, b := range cfg.Builds {
		add("build "+b.Name, b.Workflow, config.CallbackTypeBuild, b.Inputs, false, false)
	}
	for _, d := range cfg.Deploys {
		add("deploy "+d.Name, d.Workflow, config.CallbackTypeDeploy, d.Inputs, d.SupportsDryRun, false)
	}
	// External-block deploys pass environment and sha, and no manifest inputs.
	// The emitted reference gains the block's ref when the workflow names none.
	for _, ext := range cfg.External {
		for _, d := range ext.Deploys {
			workflow := d.Workflow
			if config.IsExternalWorkflow(workflow) && !strings.Contains(workflow, "@") && ext.Ref != "" {
				workflow += "@" + ext.Ref
			}
			add("external deploy "+d.Name, workflow, config.CallbackTypeDeploy, nil, false, true)
		}
	}
	return calls
}

// Check fetches each cross-repo callee and compares its workflow_call inputs
// with what the generated call passes. An input passed but not declared, or
// required (required: true, no default) but not passed, is an error: GitHub
// rejects the run at startup for either. A callee that cannot be fetched or
// parsed is a warning, because the check could not run, not because the call
// is known to be wrong.
func Check(cfg *config.TrunkConfig, fetch Fetcher) (errs, warnings []string) {
	for _, call := range Calls(cfg) {
		owner, repo, path, ref, err := splitWorkflow(call.Workflow)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: %v; its inputs were not checked", call.Callback, err))
			continue
		}
		data, err := fetch(owner, repo, path, ref)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: could not read %s: %v; its inputs were not checked", call.Callback, call.Workflow, err))
			continue
		}
		declared, err := generate.ParseWorkflowInputs(data)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: could not parse %s: %v; its inputs were not checked", call.Callback, call.Workflow, err))
			continue
		}
		required, err := generate.ParseWorkflowRequiredInputs(data)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: could not parse %s: %v; its inputs were not checked", call.Callback, call.Workflow, err))
			continue
		}

		declaredSet := toSet(declared)
		passedSet := toSet(call.Passes)
		for _, input := range call.Passes {
			if !declaredSet[input] {
				errs = append(errs, fmt.Sprintf("%s: the generated call passes input '%s' to %s, which does not declare it, so GitHub rejects the run at startup; declare it in the callee%s",
					call.Callback, input, call.Workflow, removalHint(input)))
			}
		}
		for _, input := range required {
			if !passedSet[input] {
				errs = append(errs, fmt.Sprintf("%s: %s requires input '%s', which the generated call does not pass, so GitHub rejects the run at startup; give it a default in the callee or wire it under the callback's inputs:",
					call.Callback, call.Workflow, input))
			}
		}
	}
	return errs, warnings
}

// GHFetcher reads a file through the GitHub contents API with the gh CLI, the
// same transport cascade's state writes use, so it honors GH_TOKEN and GH_HOST.
func GHFetcher(owner, repo, path, ref string) ([]byte, error) {
	apiPath := fmt.Sprintf("repos/%s/%s/contents/%s?ref=%s", owner, repo, path, ref)
	cmd := exec.Command("gh", "api", "-H", "Accept: application/vnd.github.raw", apiPath)
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
			return nil, fmt.Errorf("gh api %s: %s", apiPath, strings.TrimSpace(string(ee.Stderr)))
		}
		return nil, fmt.Errorf("gh api %s: %w", apiPath, err)
	}
	return out, nil
}

// splitWorkflow splits org/repo/path@ref into its parts.
func splitWorkflow(workflow string) (owner, repo, path, ref string, err error) {
	at := strings.LastIndex(workflow, "@")
	if at < 0 {
		return "", "", "", "", fmt.Errorf("%s names no ref", workflow)
	}
	ref = workflow[at+1:]
	parts := strings.SplitN(workflow[:at], "/", 3)
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" || ref == "" {
		return "", "", "", "", fmt.Errorf("%s is not org/repo/path@ref", workflow)
	}
	return parts[0], parts[1], parts[2], ref, nil
}

// removalHint says how to stop passing an input the manifest controls.
func removalHint(input string) string {
	switch input {
	case "dry_run":
		return ", or remove supports_dry_run from the callback"
	case "environment", "sha":
		return ""
	default:
		return ", or remove it from the callback's inputs:"
	}
}

func toSet(names []string) map[string]bool {
	set := make(map[string]bool, len(names))
	for _, n := range names {
		set[n] = true
	}
	return set
}

func without(names []string, drop string) []string {
	out := names[:0:0]
	for _, n := range names {
		if n != drop {
			out = append(out, n)
		}
	}
	return out
}
