package branchprotection

import (
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/stablekernel/cascade/internal/config"
)

// Options configures a branch-protection report run.
type Options struct {
	// ConfigPath is the manifest path; empty means auto-detect.
	ConfigPath string
	// ManifestKey is the key in the manifest file holding the CI config.
	ManifestKey string
	// Branch labels the report target. Protection policy is the repository
	// owner's decision, so the branch never changes the emitted payload beyond
	// this label.
	Branch string
	// Output is the destination path. Empty or "-" writes to stdout.
	Output string
	// Apply is the legacy direct-apply switch. It is refused before any
	// output, file write, token lookup or network call; cascade never manages
	// branch protection.
	Apply bool
	// Token, Repo and APIURL are legacy apply inputs, retained so scripts that
	// still pass them get the clear refusal instead of an unknown-flag error.
	// They are never read: no credential is looked up and no request is made.
	Token  string
	Repo   string
	APIURL string
}

// NewCommand creates the branch-protection command. It prints a static
// ownership note that is identical for every manifest; protection policy stays
// with the repository owner.
func NewCommand() *cobra.Command {
	var o Options

	cmd := &cobra.Command{
		Use:   "branch-protection",
		Short: "Print a static branch-protection ownership note; protection stays with the repository owner",
		Long: `Print a static branch-protection ownership note for a cascade-managed trunk.
cascade does not recommend, require, clear or apply branch-protection rules and
does not report which checks the generated workflows run: which checks block a
merge is the repository owner's decision, made and enforced in GitHub.

The output is a wrapper with two top-level keys:

  protection     always null. cascade emits no protection body and never did
                 one that an owner should apply blindly.
  operator_todo  companion guidance that is NOT part of any API body.

Apply nothing. If your trunk has protection rules that reference the
workflows cascade generates, reconcile them yourself in GitHub's settings or
API; cascade leaves existing rules untouched.

The --branch flag only labels the guidance note.

The former direct-apply mode is removed. Passing --apply exits with an error
before any output or API call; --token, --repo and --api-url are accepted but
ignored for script compatibility, and no credential is read.`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return Run(o, cmd.OutOrStdout())
		},
	}

	cmd.Flags().StringVarP(&o.ConfigPath, "config", "c", "", "Path to config file (default: auto-detect .github/manifest.yaml)")
	cmd.Flags().StringVar(&o.ManifestKey, "manifest-key", config.DefaultManifestKey, "Key in manifest file containing CI config")
	cmd.Flags().StringVar(&o.Branch, "branch", "main", "Branch label for the guidance note")
	cmd.Flags().StringVarP(&o.Output, "output", "o", "", "Write to this path instead of stdout ('-' also means stdout)")
	cmd.Flags().BoolVar(&o.Apply, "apply", false, "Removed: refused with an error; cascade never manages branch protection")
	cmd.Flags().StringVar(&o.Token, "token", "", "Legacy apply input, ignored (no credential is read)")
	cmd.Flags().StringVar(&o.Repo, "repo", "", "Legacy apply input, ignored")
	cmd.Flags().StringVar(&o.APIURL, "api-url", "", "Legacy apply input, ignored")

	return cmd
}

// Run resolves the manifest, builds the advisory payload and emits it. When
// Options.Output is empty or "-" it writes the JSON to stdout, otherwise to
// that file path. No API call is ever made. The legacy --apply switch is
// refused before any output, file modification, token lookup or network call.
func Run(o Options, stdout io.Writer) error {
	if o.Apply {
		return fmt.Errorf("the --apply mode was removed: cascade never recommends, requires, clears or " +
			"applies branch-protection rules. Repository owners choose and apply protection policy " +
			"themselves in GitHub; remove --apply to emit the advisory report")
	}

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

	payload := Build(cfg, branch)
	out, err := Marshal(payload)
	if err != nil {
		return err
	}

	// A real Output path is always honored so an operator can keep the emitted
	// report on disk.
	if o.Output != "" && o.Output != "-" {
		if werr := os.WriteFile(o.Output, out, 0o644); werr != nil {
			return fmt.Errorf("writing branch-protection report to %s: %w", o.Output, werr)
		}
	}

	if o.Output == "" || o.Output == "-" {
		if _, werr := stdout.Write(out); werr != nil {
			return fmt.Errorf("writing branch-protection report: %w", werr)
		}
	}
	return nil
}
