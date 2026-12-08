package config

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/stablekernel/cascade/internal/log"
)

// CalleeChecker verifies a parsed manifest's cross-repo reusable-workflow
// calls against the callees' real inputs, returning errors (calls GitHub would
// reject) and warnings (callees it could not read). It is injected by the CLI
// entry point because the check depends on the generator, which depends on
// this package.
type CalleeChecker func(cfg *TrunkConfig) (errs, warnings []string)

// NewCommand creates the lint command, which parses and validates a manifest.
// By default it prints a human-readable report and exits non-zero when the
// manifest is invalid. With --json it emits the machine-readable ParseResult
// (the valid/errors/warnings surface the generated workflow lanes gate on).
// checkCallees backs --check-callees; nil leaves the flag unavailable.
func NewCommand(checkCallees CalleeChecker) *cobra.Command {
	var configPath string
	var jsonOutput bool
	var checkCalleesFlag bool

	cmd := &cobra.Command{
		Use:   "lint",
		Short: "Lint and validate a cascade manifest",
		Long: `Parse a cascade manifest, validate it, and report any errors or warnings.
Unknown or misspelled keys are rejected with a "did you mean" suggestion.

By default the report is human-readable and the command exits non-zero when the
manifest is invalid. Use --json to emit the parsed config and validation result
as JSON (valid/errors/warnings), which the generated validation lanes consume.

Use --check-callees to also fetch every cross-repo callback workflow at its
ref and check its workflow_call inputs against what the generated call passes:
an input passed but not declared, or required but not passed, is an error,
because GitHub rejects the run at startup. A callee it cannot read is a warning.
It reads through the gh CLI, so it needs gh and a token that can read the
callee repositories.`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			var checker CalleeChecker
			if checkCalleesFlag {
				if checkCallees == nil {
					return fmt.Errorf("--check-callees is not available in this build")
				}
				checker = checkCallees
			}
			return runLint(configPath, jsonOutput, checker)
		},
	}

	cmd.Flags().StringVarP(&configPath, "config", "c", "cicd-config.yaml", "Path to the manifest file")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Emit the parsed config and validation result as JSON")
	cmd.Flags().BoolVar(&checkCalleesFlag, "check-callees", false, "Fetch each cross-repo callback workflow and check its inputs against the generated call")

	return cmd
}

func runLint(configPath string, jsonOutput bool, checkCallees CalleeChecker) error {
	cfg, err := Parse(configPath)
	if err != nil {
		if jsonOutput {
			// Preserve the machine surface the lanes gate on: a parse failure is
			// reported as {valid:false, errors:[...]} with a zero exit so the
			// lane's jq gate, not the exit code, decides pass/fail.
			return outputJSON(ParseResult{Valid: false, Errors: []string{err.Error()}})
		}
		return err
	}

	errors := Validate(cfg)
	warnings, _ := cfg.ValidateSchemaVersion()
	if checkCallees != nil {
		calleeErrs, calleeWarnings := checkCallees(cfg)
		errors = append(errors, calleeErrs...)
		warnings = append(warnings, calleeWarnings...)
	}

	if jsonOutput {
		for _, w := range warnings {
			log.Warn("%s", w)
		}
		return outputJSON(ParseResult{
			Config:      *cfg,
			BuildNames:  GetBuildNames(cfg),
			DeployNames: GetDeployNames(cfg),
			Valid:       len(errors) == 0,
			Errors:      errors,
			Warnings:    warnings,
		})
	}

	for _, w := range warnings {
		log.Warn("%s", w)
	}
	for _, e := range errors {
		log.Error("%s", e)
	}
	if len(errors) > 0 {
		return fmt.Errorf("manifest is invalid: %d error(s)", len(errors))
	}
	log.Info("manifest is valid")
	return nil
}

func outputJSON(v interface{}) error {
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(v); err != nil {
		return fmt.Errorf("encoding JSON: %w", err)
	}
	return nil
}
