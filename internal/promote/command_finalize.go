package promote

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/stablekernel/cascade/internal/github"
	"github.com/stablekernel/cascade/internal/globals"
)

var (
	promotionResultJSON string
	repo                string
	runID               string
	commitPush          bool
	// finalizeRequireDeployOnlyV1 and friends bind the deploy-only handshake
	// flags on the finalize command. Distinct names from the preflight
	// command's bindings: both commands live in this package, and each flag
	// is defined on its own cobra command, so a shared variable would couple
	// two flag parsers that never run in the same process but do share the
	// package.
	finalizeRequireDeployOnlyV1 bool
	finalizePlanDigest          string
	finalizeExpectedCLIsha      string
)

// newFinalizeCommand creates the 'promote finalize' subcommand.
func newFinalizeCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "finalize",
		Short: "Update state after promotion deployment",
		Long: `Finalize promotion after deploys complete.

This command:
  1. Queries GitHub Actions job results to determine deploy status
  2. Updates manifest state for successful deploys only
  3. Updates release state if publishing
  4. Commits and pushes state changes

With --gha-output, can write additional outputs to $GITHUB_OUTPUT.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runFinalize()
		},
	}

	cmd.Flags().StringVar(&promotionResultJSON, "promotion-result", "", "JSON from preflight output (required)")
	cmd.Flags().StringVar(&repo, "repo", "", "GitHub repository (owner/name) for job query")
	cmd.Flags().StringVar(&runID, "run-id", "", "GitHub Actions run ID for job query")
	cmd.Flags().BoolVar(&commitPush, "commit-push", false, "Commit and push state changes")
	cmd.Flags().BoolVar(&finalizeRequireDeployOnlyV1, "require-deploy-only-v1", false, "Require the deploy-only handshake (release_build.disabled manifests): verifies the finalize is bound to the preflight's exact plan and binary before any state write")
	cmd.Flags().StringVar(&finalizePlanDigest, "plan-digest", "", "The preflight step's plan_digest output (required with --require-deploy-only-v1)")
	cmd.Flags().StringVar(&finalizeExpectedCLIsha, "expected-cli-sha256", "", "The preflight step's cli_sha256 output; the finalize refuses a binary identity mismatch before any state write")

	// Mark required flag (error is handled by cobra during Execute())
	_ = cmd.MarkFlagRequired("promotion-result")

	return cmd
}

func runFinalize() error {
	// Parse promotion result
	var promotionResult PromotionResult
	if err := json.Unmarshal([]byte(promotionResultJSON), &promotionResult); err != nil {
		return fmt.Errorf("failed to parse promotion result: %w", err)
	}

	// Determine target environment
	targetEnv := promotionResult.FinalEnv
	if targetEnv == "" && len(promotionResult.Promotions) > 0 {
		// Use the last promotion's environment as target
		targetEnv = promotionResult.Promotions[len(promotionResult.Promotions)-1].Environment
	}

	// Create finalizer. When the workflow committed state back to trunk (a real
	// promotion run, not a dry run), wire the divergence-end lifecycle cleanup so
	// a promotion that rejoins a diverged env removes its integration branch,
	// hotfix tags, and drafts. Without GitHub context the no-op default is kept,
	// so non-diverged promotions and unit-test runs are unaffected.
	var finalizeOpts []FinalizeOption
	if componentName != "" {
		finalizeOpts = append(finalizeOpts, WithComponent(componentName))
	}
	if commitPush {
		if cleaner := newFinalizeCleaner(); cleaner != nil {
			finalizeOpts = append(finalizeOpts, WithLifecycleCleaner(cleaner))
		}
	}

	fin, err := NewFinalizer(configPath, targetEnv, finalizeOpts...)
	if err != nil {
		return err
	}
	if err := fin.requireDeployOnlyHandshake(finalizeRequireDeployOnlyV1); err != nil {
		return err
	}

	// Wire the deploy-only handshake when the caller acknowledged it. The
	// verification itself runs inside Finalizer.Run, before any mutation —
	// and also before the dry-run early return below, so a dry run validates
	// the plan it previews rather than bypassing the handshake.
	if finalizeRequireDeployOnlyV1 {
		if finalizePlanDigest == "" {
			return fmt.Errorf("--require-deploy-only-v1 requires --plan-digest (the preflight step's plan_digest output)")
		}
		if finalizeExpectedCLIsha == "" {
			return fmt.Errorf("--require-deploy-only-v1 requires --expected-cli-sha256 (the preflight step's cli_sha256 output); an acknowledged finalization must name the verified binary it runs")
		}
		fin.EnableDeployOnlyV1(finalizePlanDigest, finalizeExpectedCLIsha)
	}

	// Set actor if provided
	if actor != "" {
		fin.SetActor(actor)
	}

	// Determine deploy job results.
	//
	// Preferred path: read DEPLOY_RESULT_<NAME> env vars set by the workflow
	// generator before invoking finalize. The workflow already knows each
	// deploy job's conclusion via `needs.<job>.result`, so passing it directly
	// is more reliable than the API path and works in any runner (real GH,
	// act+Gitea, forgejo, etc.).
	//
	// Fallback path: shell out to `gh api repos/.../actions/runs/.../jobs`
	// when env vars aren't provided and a repo+runID pair is. Preserves
	// behavior on workflows generated before the env-var path existed.
	//
	// Deploy-only plans (release_build.disabled multi-hop promotions) take the
	// per-pair path instead: one DEPLOY_RESULT_<DEPLOY>__<ENV> variable per
	// planned hop, read and validated against the plan inside the finalizer.
	deployOnly := promotionResultIsDeployOnly(&promotionResult)
	var deployNames []string
	if !deployOnly && fin.cicdFile.Config != nil {
		for _, deploy := range fin.cicdFile.Config.Deploys {
			deployNames = append(deployNames, deploy.Name)
		}
	}

	deployResults := make(map[string]string)
	if deployOnly {
		// Read the per-pair conclusions the generated disabled finalize sets:
		// one DEPLOY_RESULT_<DEPLOY>__<ENV> per planned hop, plus the
		// compensation outcome ROLLBACK_RESULT_<DEPLOY>__<ENV> where a
		// rollback job ran. Exact-match validation against the plan happens
		// inside Finalizer.Run before any state write. The canonical pair
		// envelope is the source of truth; the per-hop expected-deploy lists
		// are the same pairs in list form, iterated for older callers.
		if promotionResult.Pairs != nil {
			for _, pair := range *promotionResult.Pairs {
				if v := os.Getenv(pairResultEnv("DEPLOY_RESULT_", pair.Deploy, pair.Environment)); v != "" {
					fin.SetPairResult(pair.Environment, pair.Deploy, v)
				}
				if v := os.Getenv(pairResultEnv("ROLLBACK_RESULT_", pair.Deploy, pair.Environment)); v != "" {
					fin.SetRollbackResult(pair.Environment, pair.Deploy, v)
				}
			}
		} else {
			for _, promo := range promotionResult.Promotions {
				for _, deploy := range promo.ExpectedDeploys {
					if v := os.Getenv(pairResultEnv("DEPLOY_RESULT_", deploy, promo.Environment)); v != "" {
						fin.SetPairResult(promo.Environment, deploy, v)
					}
					if v := os.Getenv(pairResultEnv("ROLLBACK_RESULT_", deploy, promo.Environment)); v != "" {
						fin.SetRollbackResult(promo.Environment, deploy, v)
					}
				}
			}
		}
		if !dryRun && jsonOutput {
			fmt.Println("Deploy-only plan: reading per-pair results from the environment")
		}
	} else if len(deployNames) > 0 {
		envResults := readDeployResultsFromEnv(deployNames)
		switch {
		case len(envResults) > 0:
			deployResults = envResults
			for name, conclusion := range envResults {
				fin.SetDeployResult(name, conclusion)
				if !dryRun && jsonOutput {
					fmt.Printf("Deploy %s: %s (from env)\n", name, conclusion)
				}
			}
		case repo != "" && runID != "":
			jobResults, err := github.QueryJobResults(repo, runID, deployNames)
			if err != nil {
				if !dryRun {
					fmt.Printf("Warning: failed to query job results: %v\n", err)
					fmt.Printf("Continuing with default status (skipped) for all deploys\n")
				}
				for _, name := range deployNames {
					fin.SetDeployResult(name, "skipped")
					deployResults[name] = "skipped"
				}
			} else {
				deployResults = jobResults
				for name, conclusion := range jobResults {
					fin.SetDeployResult(name, conclusion)
					if !dryRun && jsonOutput {
						fmt.Printf("Deploy %s: %s\n", name, conclusion)
					}
				}
			}
		}
	}

	// Set promotion result
	fin.SetPromotionResult(&promotionResult)

	// When any callback declared auto_commits: true the workflow sets
	// AUTO_COMMITS_HEAD_SHA to the post-callback HEAD before invoking finalize.
	// Pass it through so state.<env>.sha records the actual built/deployed commit
	// rather than the triggering SHA.
	if autoSHA := os.Getenv("AUTO_COMMITS_HEAD_SHA"); autoSHA != "" {
		fin.SetHeadSHA(autoSHA)
	}

	// A deploy-only plan is validated even on a dry run: the handshake, pair
	// parity and snapshot freshness checks run before this early return, so a
	// dry run previews the plan it actually received and refuses a stale,
	// forged or mismatched one instead of waving it through. Enabled legacy
	// plans keep their historical dry-run behavior.
	if deployOnly || finalizeRequireDeployOnlyV1 {
		if err := fin.ValidateDeployOnly(); err != nil {
			return err
		}
	}

	// Run finalization. The mutation gate reads globals.DryRun(), the canonical
	// process-wide flag state, so it holds even if the promote tree's local
	// flag binding is ever removed; the local var above only shapes log output.
	if dryRun || globals.DryRun() {
		fmt.Println("Dry run - state would be updated but not written to disk")
		return nil
	}

	// Fail-safe: refuse the state write when preflight planned deploys but none
	// of them reported any result. That shape means every planned deploy job's
	// gate skipped, so nothing was deployed; recording the promotion anyway would
	// advance env state over a silent no-op. The expected set is the
	// deploys_to_run preflight emitted, forwarded verbatim by the generated
	// finalize step as DEPLOYS_TO_RUN; workflows generated before that variable
	// existed do not set it and keep their historical behavior.
	expected, err := parseExpectedDeploys(os.Getenv("DEPLOYS_TO_RUN"))
	if err != nil {
		return err
	}
	if err := gateOnExpectedDeploys(expected, deployResults); err != nil {
		return err
	}

	if err := persistAndCleanup(fin, commitPush); err != nil {
		return err
	}

	if commitPush {
		fmt.Printf("State updated and committed for %s\n", targetEnv)
	} else {
		fmt.Printf("State updated for %s (not committed)\n", targetEnv)
	}

	return nil
}

// persistAndCleanup runs the finalizer's state update and local manifest write,
// commits the state back to trunk when requested, and only then performs the
// divergence-end lifecycle cleanup. The ordering is load-bearing: cleanup
// deletes the rejoined env's integration branch, hotfix tags, and drafts, and
// the state write that authorizes those deletions must be durable first. If the
// trunk commit fails, no artifact is removed, so trunk never records an env as
// diverged while pointing at an already-deleted integration branch; a later
// successful rerun performs the cleanup. Without commitPush the local write is
// the caller's durable record and cleanup follows it, as before.
func persistAndCleanup(fin *Finalizer, commitPush bool) error {
	runErr := fin.Run()
	if runErr != nil && !fin.StateWritten() {
		// Run refused before any state write (invalid protocol, pair or
		// snapshot evidence): there is nothing to persist, so the refusal is
		// the whole story. No commit, no push, no cleanup.
		return runErr
	}
	if commitPush {
		// The state write above recorded proven successes even when the
		// promotion outcome failed (a partial hop, a failed compensation).
		// Those proven deltas must reach the trunk BEFORE the outcome error
		// is returned — a later rerun merges over remote state, and a local
		// manifest that never landed would silently drop them. A persistence
		// failure is a real error in its own right and must not be masked by
		// the outcome error, so both are reported; the outcome error is
		// preserved verbatim below when persistence succeeded.
		if err := fin.CommitAndPush(); err != nil {
			persistenceErr := fmt.Errorf("failed to commit and push: %w", err)
			if runErr != nil {
				return fmt.Errorf("%w; the promotion outcome error remains: %v", persistenceErr, runErr)
			}
			return persistenceErr
		}
	}
	if runErr != nil {
		// The proven partial state is durable. Return the original nonzero
		// outcome — the caller must see a failed promotion — and skip the
		// lifecycle cleanup: a failed promotion authorizes no artifact
		// removal.
		return runErr
	}
	return fin.runLifecycleCleanup()
}

// parseExpectedDeploys parses the DEPLOYS_TO_RUN value the generated finalize
// step forwards from preflight's deploys_to_run output: a JSON array of the
// deploy names preflight planned to run. An empty or null value means no
// expected deploys (older generated workflows do not set the variable at all,
// and a release-marker advance plans none); anything else must parse, since a
// malformed value means the workflow wiring is broken.
func parseExpectedDeploys(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return nil, nil
	}
	var names []string
	if err := json.Unmarshal([]byte(raw), &names); err != nil {
		return nil, fmt.Errorf("failed to parse DEPLOYS_TO_RUN %q: %w", raw, err)
	}
	return names, nil
}

// gateOnExpectedDeploys is the promote-side counterpart of the rollback
// finalize's "no in-scope deploy succeeded" gate, scoped to the silent-skip
// failure class. When preflight planned deploys (expected is non-empty) and
// every one of them reports skipped or no result at all, none of the planned
// deploy jobs actually ran: the generated job gates and the runtime plan
// disagree (or the result wiring is absent), so recording the promotion would
// advance env state over a no-op. That state write is refused.
//
// A reported failure or cancellation does NOT abort here: the per-deploy success
// rows are still worth recording, so the state write proceeds. The env-pointer
// advance that a failed deploy must hold is gated downstream, in the finalizer's
// updateState (inScopeDeployFailed), which leaves state.<env>.sha/version
// unchanged while still recording the deploys that succeeded. An empty expected
// set also proceeds: a promotion whose trigger filters matched no changes
// legitimately deploys nothing while still advancing the env pointer.
func gateOnExpectedDeploys(expected []string, results map[string]string) error {
	if len(expected) == 0 {
		return nil
	}
	for _, name := range expected {
		switch results[name] {
		case "success", "failure", "cancelled":
			return nil
		}
	}
	return fmt.Errorf(
		"promotion aborted: preflight planned deploys [%s] but none reported a result (all skipped or unreported); "+
			"no deploy ran, so environment state is left unchanged",
		strings.Join(expected, ", "),
	)
}

// readDeployResultsFromEnv reads DEPLOY_RESULT_<NAME> env vars and returns a
// map of deploy name → conclusion for each deploy with a non-empty value.
// Hyphens in deploy names are converted to underscores for the env var key,
// matching the existing DEPLOY_<NAME> pattern used by preflight.
func readDeployResultsFromEnv(deployNames []string) map[string]string {
	results := make(map[string]string)
	for _, name := range deployNames {
		key := "DEPLOY_RESULT_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
		if val := os.Getenv(key); val != "" {
			results[name] = val
		}
	}
	return results
}

// promotionResultIsDeployOnly reports whether a parsed promotion result
// carries the explicit deploy-only wire protocol. Protocol membership is
// never inferred from whether per-hop deploy lists happen to be present: a
// legacy scalar plan (old preflight, hand-built result) is not a deploy-only
// plan and takes the legacy single-target path, where the finalizer's
// protocol validation refuses it when the handshake was acknowledged.
func promotionResultIsDeployOnly(result *PromotionResult) bool {
	return result != nil && result.Protocol == DeployOnlyProtocolV1
}

// pairResultEnv builds the per-pair result environment variable name:
// <prefix><DEPLOY>__<ENV>, hyphens folded to underscores. The double
// underscore separates the deploy and environment segments, which are both
// operator-named and would otherwise be ambiguous under a single separator.
func pairResultEnv(prefix, deploy, env string) string {
	key := strings.ToUpper(strings.ReplaceAll(deploy, "-", "_")) + "__" +
		strings.ToUpper(strings.ReplaceAll(env, "-", "_"))
	return prefix + key
}
