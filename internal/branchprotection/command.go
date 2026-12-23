package branchprotection

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/stablekernel/cascade/internal/config"
	"github.com/stablekernel/cascade/internal/globals"
)

// Options configures a branch-protection emit run.
type Options struct {
	// ConfigPath is the manifest path; empty means auto-detect.
	ConfigPath string
	// ManifestKey is the key in the manifest file holding the CI config.
	ManifestKey string
	// Branch labels the protection target. It affects only the operator_todo
	// note; the PUT body itself is branch-agnostic. With --apply it is the real
	// apply target. The reviewed contexts are exactly the operator-supplied
	// --required-check set — cascade recommends no fixed contexts — so the
	// branch never changes them.
	Branch string
	// Output is the destination path. Empty or "-" writes to stdout.
	Output string
	// Apply opts into calling GitHub: instead of emitting the JSON to stdout,
	// cascade PUTs the .protection body to the branches protection API. The emit
	// default (Apply false) is unchanged. When Output is also set, the JSON file
	// is still written for the operator's records before the apply runs.
	Apply bool
	// Token is the credential used for the apply. It should be a scoped PAT the
	// operator supplies that carries repo-admin; the workflow's GITHUB_TOKEN does
	// not need admin. Empty falls back to the GITHUB_TOKEN environment variable.
	Token string
	// Repo is the owner/repo the apply targets. Empty falls back to the
	// GITHUB_REPOSITORY environment variable.
	Repo string
	// APIURL is the REST API base for the apply. Empty falls back to GITHUB_API_URL
	// and then https://api.github.com. It exists so the apply is testable against a
	// mock server.
	APIURL string
	// RequiredChecks is the operator-reviewed COMPLETE replacement set of required
	// status checks — the only reconciliation cascade accepts. Each value is one
	// context, exactly as supplied (no comma splitting); blank or placeholder
	// entries are refused, exact duplicates collapse, and the emitted order is
	// sorted. Without at least one context, apply refuses before any HTTP call
	// and the emitted payload carries "protection": null.
	RequiredChecks []string
}

// NewCommand creates the branch-protection command. It emits the JSON body an
// operator applies to GitHub's branch-protection API for a cascade-managed
// trunk. By default cascade emits the file and the operator applies it; with
// --apply cascade PUTs the reviewed body itself. Emission without --apply
// never touches the network.
func NewCommand() *cobra.Command {
	var o Options

	cmd := &cobra.Command{
		Use:   "branch-protection",
		Short: "Emit a branch-protection payload for operator review",
		Long: `Emit a branch-protection payload for a cascade-managed trunk for
operator review. By default cascade emits the payload only for review; only a
reviewed, non-null protection body is applicable, and with --apply cascade PUTs
that reviewed body itself. Emission without --apply never touches the network.

The output is a wrapper with two top-level keys:

  protection     the body to PUT to the branches protection API, or null
  operator_todo  companion guidance that is NOT part of the PUT body

cascade cannot know which check-run contexts report on your pull requests: the
orchestration jobs (Setup, Finalize) run on push (when the topology enables
it) and workflow_dispatch, not pull_request, and the reusable-workflow caller
jobs' inner names live in workflows cascade does not author. Requiring a context that never reports on
pull requests could block every pull request, so the default payload recommends no
body at all ("protection": null) instead of guessing.

Reconcile the complete set of checks that actually report on your pull requests
yourself, then pass it with --required-check (one flag per context, a complete
replacement set) to get an applicable body:

  cascade branch-protection --required-check 'ci / validate' --required-check 'e2e'

Only then does cascade emit a real body — and only then does --apply send it.
Applying branch protection requires repo-admin, so supply a scoped token with
--token (or GITHUB_TOKEN) rather than relying on the workflow's GITHUB_TOKEN.
The --branch here is the real apply target, --repo is the owner/repo (default
GITHUB_REPOSITORY), and --api-url overrides the API base (default
GITHUB_API_URL, then https://api.github.com). Without --required-check, --apply
refuses before any network call; --dry-run previews that refusal without error.
The PUT replaces the branch's entire protection configuration: export the
current settings first, and reconcile anything this simplified PUT cannot
express (rulesets, app-bound checks, nondefault restrictions) externally.`,
		SilenceUsage: true,
		// Every input is a flag. Cobra's default NoArgs policy echoes the
		// stray token in its diagnostic ("unknown command ..."), and a stray
		// token may be a mistyped secret, so positionals are refused with a
		// static message instead. The ambiguity scan runs inside the same Args
		// check, before Cobra's positional diagnostics and before Run writes
		// any file or touches the network, and regardless of how many
		// contexts parsed: the failure mode is exactly that a value-taking
		// switch swallowed a token (possibly the --required-check itself), so
		// the parsed set cannot be trusted to decide whether to scan.
		Args: func(cmd *cobra.Command, args []string) error {
			if err := refuseAmbiguousValueArgs(cmd.Flags()); err != nil {
				return err
			}
			if len(args) > 0 {
				return fmt.Errorf("unexpected positional arguments: every input is a flag; bind each value with '=' (for example --flag=value)")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return Run(o, cmd.OutOrStdout())
		},
	}

	cmd.Flags().StringVarP(&o.ConfigPath, "config", "c", "", "Path to config file (default: auto-detect .github/manifest.yaml)")
	cmd.Flags().StringVar(&o.ManifestKey, "manifest-key", config.DefaultManifestKey, "Key in manifest file containing CI config")
	cmd.Flags().StringVar(&o.Branch, "branch", "main", "Branch the protection targets (with --apply this is the apply target; otherwise it only labels the guidance note)")
	cmd.Flags().StringVarP(&o.Output, "output", "o", "", "Write to this path instead of stdout ('-' also means stdout)")
	cmd.Flags().BoolVar(&o.Apply, "apply", false, "Apply the .protection body to GitHub instead of emitting JSON (requires --token with repo-admin)")
	cmd.Flags().StringVar(&o.Token, "token", "", "Token used for --apply (a scoped repo-admin PAT; default GITHUB_TOKEN)")
	cmd.Flags().StringVar(&o.Repo, "repo", "", "owner/repo the apply targets (default GITHUB_REPOSITORY)")
	cmd.Flags().StringVar(&o.APIURL, "api-url", "", "REST API base for --apply (default GITHUB_API_URL, then https://api.github.com)")
	cmd.Flags().StringArrayVar(&o.RequiredChecks, "required-check", nil, "Required status check context; repeat once per context for the COMPLETE operator-reviewed replacement set (exact names, no comma splitting); --apply refuses without it")

	return cmd
}

// Run resolves the manifest and builds the payload, then either emits it or
// applies it. By default (no --required-check) the payload carries
// "protection": null: there is nothing applicable to PUT. With
// --required-check the payload carries the full reviewed body. When
// Options.Output is empty or "-" the JSON goes to stdout, otherwise to that
// file path. When Options.Apply is set it PUTs the reviewed body to GitHub;
// without a reviewed set the apply refuses before any network call, and under
// --dry-run the preview says so without failing.
func Run(o Options, stdout io.Writer) error {
	configPath := o.ConfigPath
	if configPath == "" {
		configPath = config.FindConfigFile("")
	}

	manifestKey := o.ManifestKey
	if manifestKey == "" {
		manifestKey = config.DefaultManifestKey
	}

	cfg, err := config.ParseWithKey(configPath, manifestKey)
	if err != nil {
		return fmt.Errorf("parsing config: %w", err)
	}

	if errs := config.Validate(cfg); len(errs) > 0 {
		return fmt.Errorf("config validation failed: %s", errs[0])
	}

	branch := o.Branch
	if branch == "" {
		branch = "main"
	}

	payload, err := buildPayload(cfg, branch, o.RequiredChecks)
	if err != nil {
		return err
	}
	out, err := Marshal(payload)
	if err != nil {
		return err
	}

	// A real Output path is always honored so an operator can keep the emitted
	// JSON on disk whether or not they also apply it.
	if o.Output != "" && o.Output != "-" {
		if werr := os.WriteFile(o.Output, out, 0o644); werr != nil {
			return fmt.Errorf("writing branch-protection payload to %s: %w", o.Output, werr)
		}
	}

	if o.Apply {
		return runApply(o, branch, payload.Protection, stdout)
	}

	// Emit-to-stdout default: unchanged from the original command behavior.
	if o.Output == "" || o.Output == "-" {
		if _, werr := stdout.Write(out); werr != nil {
			return fmt.Errorf("writing branch-protection payload: %w", werr)
		}
	}
	return nil
}

// refuseAmbiguousValueArgs fails closed on the one argv form pflag parses
// silently wrong for every value-taking flag: a space-separated value that is
// itself option-shaped. pflag consumes the next token as the flag's value even
// when the token starts with '-', so `--required-check --dry-run` records the
// switch as a context and skips it, while `--output --required-check=security`
// renames the output file and silently drops that reviewed context from the
// replacement set — either way an apply would PUT the wrong set (or target the
// wrong repository or branch) and exit 0. The scan is driven by the command's
// own parsed flag definitions (both long and short spellings of every flag
// that takes a separate value), not a hand-maintained list, and it runs
// unconditionally: a swallowed --required-check means the parsed set is empty
// or short, so the parsed count can never decide whether to scan. It refuses
// only the ambiguous space form: bound spellings such as
// --required-check=<context> or -ovalue are unambiguous and stay valid for a
// value that genuinely begins with '-', and a lone "-" is not option-shaped,
// so the documented `--output -` stdout form keeps working. Scanning stops at
// the "--" terminator, after which every token is positional and refused with
// a static message anyway. The scan covers the whole argv, not only the
// tokens after the subcommand name: Cobra hands the flags an operator writes
// before the verb to this command's flag parser too, so `cascade
// --required-check --dry-run branch-protection --apply` is parsed by this
// flag set exactly like the post-verb spelling and swallows --dry-run the
// same way. Root persistent flags are booleans (never value takers), and a
// token that is not one of this command's value-taking flags is skipped
// rather than treated as one, so a test-harness token in os.Args cannot
// manufacture a refusal between two real arguments. The error is static: it
// never echoes submitted values, so a mistyped token cannot leak a credential
// into diagnostics.
func refuseAmbiguousValueArgs(flags *pflag.FlagSet) error {
	valueTakers := map[string]bool{}
	flags.VisitAll(func(f *pflag.Flag) {
		if f.NoOptDefVal != "" {
			return // boolean-style flag: it never consumes a separate value
		}
		valueTakers["--"+f.Name] = true
		if f.Shorthand != "" {
			valueTakers["-"+f.Shorthand] = true
		}
	})
	args := os.Args[1:]
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			break // everything after the terminator is positional; NoArgs refuses it
		}
		if !valueTakers[args[i]] || i+1 >= len(args) {
			continue
		}
		if next := args[i+1]; len(next) > 1 && next[0] == '-' {
			return fmt.Errorf("ambiguous arguments: a flag that takes a value was followed by an option-shaped token, which was silently consumed as its value and dropped the intended flag; bind every value with '=' (for example --flag=value) and pass each required check as its own bound --required-check=<context>")
		}
	}
	return nil
}

// buildPayload assembles the payload for the run: the default null body, or
// the reviewed body when the operator supplied a complete replacement set. It
// is the single seam both the emit and the apply paths go through, so the
// refusal semantics cannot diverge between them.
func buildPayload(cfg *config.TrunkConfig, branch string, requiredChecks []string) (Payload, error) {
	if len(requiredChecks) == 0 {
		return Build(cfg, branch), nil
	}
	return BuildReviewed(cfg, branch, requiredChecks)
}

// wouldRefuseReason explains why an unreconciled apply would be refused, for
// the dry-run preview. A reviewed body needs no explanation.
func wouldRefuseReason(protection *Protection) string {
	if protection == nil {
		return " — would refuse: no --required-check reconciliation supplied"
	}
	return ""
}

// runApply resolves the apply inputs, PUTs the protection body to GitHub, and
// prints a one-line confirmation. Without an operator-reviewed replacement set
// it refuses before any network call, even when a token, repository and output
// file are all available. Under --dry-run the resolved PUT target is printed
// and no request is issued; a token is deliberately not required to preview,
// and an unreconciled apply is reported as a would-refuse, not an error.
func runApply(o Options, branch string, protection *Protection, stdout io.Writer) error {
	repo := resolveRepo(o.Repo)
	if repo == "" {
		return fmt.Errorf("--apply requires a repository: pass --repo owner/repo or set GITHUB_REPOSITORY")
	}

	if globals.DryRun() {
		word := "applying"
		if protection == nil {
			word = "WOULD REFUSE: applying"
		}
		_, err := fmt.Fprintf(stdout, "Dry run - %s branch protection to %s/branches/%s (PUT %s/repos/%s/branches/%s/protection)%s\n",
			word, repo, branch, resolveAPIURL(o.APIURL), repo, branch, wouldRefuseReason(protection))
		if err != nil {
			return fmt.Errorf("writing dry-run preview: %w", err)
		}
		return nil
	}

	if protection == nil {
		return fmt.Errorf("--apply refuses to change branch protection without reconciliation: " +
			"cascade cannot know which checks report on your pull requests; pass the complete " +
			"reviewed set with --required-check (one flag per context)")
	}

	token := resolveToken(o.Token)
	if token == "" {
		return fmt.Errorf("--apply requires a token: pass --token or set GITHUB_TOKEN")
	}

	apiURL := resolveAPIURL(o.APIURL)

	if err := newApplier(apiURL, token).apply(context.Background(), repo, branch, *protection); err != nil {
		return err
	}

	_, err := fmt.Fprintf(stdout, "applied branch protection to %s/branches/%s\n", repo, branch)
	if err != nil {
		return fmt.Errorf("writing apply confirmation: %w", err)
	}
	return nil
}
