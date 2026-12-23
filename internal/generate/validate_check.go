package generate

import (
	"fmt"
	"strings"

	"github.com/stablekernel/cascade/internal/config"
)

// ValidateCheckGenerator emits the opt-in manifest-validation PR check. When
// config.validate_check.enabled is set, cascade generates a lightweight
// pull_request workflow that runs `cascade lint` against the manifest
// and fails when the manifest is invalid, so a malformed configuration cannot
// merge to trunk. The check validates cascade's own configuration only: it does
// not run the consumer's build/test CI, requests contents: read alone, and has
// no dry-run or comment side effects.
type ValidateCheckGenerator struct {
	installModeHolder
	config  *config.TrunkConfig
	baseDir string
}

// NewValidateCheckGenerator creates a manifest-validation PR-check generator.
func NewValidateCheckGenerator(cfg *config.TrunkConfig, baseDir string) *ValidateCheckGenerator {
	return &ValidateCheckGenerator{
		config:  cfg,
		baseDir: baseDir,
	}
}

// Enabled reports whether the manifest opts in to the validation check.
func (g *ValidateCheckGenerator) Enabled() bool {
	return g.config != nil && g.config.ValidateCheck.IsEnabled()
}

// getCLIRef mirrors the ref-resolution used by the other generators so the
// emitted setup-cli ref tracks config.cli_version. The default (cli_version
// unset or "latest") resolves to config.DefaultCLIVersion, an immutable release
// tag; "beta" is the explicit opt-in escape hatch to the "master" branch.
func (g *ValidateCheckGenerator) getCLIRef() string {
	return cliSetupRef(g.config)
}

// getManifestFilePath returns the repo-relative manifest path for use in the
// generated workflow, matching the release generator's resolution. The
// checks-only render (#732) re-roots the embedded path at the manifest root.
func (g *ValidateCheckGenerator) getManifestFilePath() string {
	return g.manifestPathForEmbed(g.config, g.baseDir)
}

// getManifestFileArg is the shell-argument form of getManifestFilePath for
// run: script embeds; YAML items and comments keep the plain spelling.
func (g *ValidateCheckGenerator) getManifestFileArg() string {
	return g.manifestFileArg(g.config, g.baseDir)
}

// Generate renders the manifest-validation PR-check workflow.
func (g *ValidateCheckGenerator) Generate() (string, error) {
	var sb strings.Builder

	g.writeHeader(&sb)
	g.writeTriggers(&sb)
	g.writePermissions(&sb)
	g.writeJob(&sb)

	return sb.String(), nil
}

func (g *ValidateCheckGenerator) writeHeader(sb *strings.Builder) {
	sb.WriteString(GeneratedFileMarker + "\n")
	fmt.Fprintf(sb, "# Regenerate with: cascade generate-workflow --config %s\n", g.getManifestFilePath())
	sb.WriteString("#\n")
	sb.WriteString("# Manifest-validation PR check (opt-in via validate_check.enabled).\n")
	sb.WriteString("# Runs `cascade lint --check-callees` against the manifest on pull_request\n")
	sb.WriteString("# and fails when the configuration is invalid, or when a cross-repo callback\n")
	sb.WriteString("# workflow's inputs don't match what the generated call passes, so neither\n")
	sb.WriteString("# can merge. It does not run the repository's build or test suites.\n")
	sb.WriteString("\n")
}

func (g *ValidateCheckGenerator) writeTriggers(sb *strings.Builder) {
	sb.WriteString("name: Validate Manifest\n\n")
	sb.WriteString("on:\n")
	sb.WriteString("  pull_request:\n")
	sb.WriteString("    paths:\n")
	fmt.Fprintf(sb, "      - %s\n", g.getManifestFilePath())
	sb.WriteString("\n")
}

// writePermissions requests contents: read only. The check reads the manifest
// from the checked-out PR head and reports its status; it never writes.
func (g *ValidateCheckGenerator) writePermissions(sb *strings.Builder) {
	sb.WriteString("permissions:\n")
	sb.WriteString("  contents: read\n")
	sb.WriteString("\n")
}

func (g *ValidateCheckGenerator) writeJob(sb *strings.Builder) {
	sb.WriteString("jobs:\n")
	sb.WriteString("  validate-manifest:\n")
	sb.WriteString("    name: Validate Manifest\n")
	sb.WriteString("    runs-on: ubuntu-latest\n")
	sb.WriteString("    steps:\n")
	writeActionStep(sb, g.config, "      ", actionCheckout)

	// github.token is the built-in Actions token, sufficient to authenticate
	// gh release download against the public stablekernel/cascade repository.
	writeSetupCLIStep(sb, setupCLIStep{
		installMode: g.installMode,
		ref:         g.getCLIRef(),
		version:     g.config.GetCLIVersion(),
		token:       "${{ github.token }}",
	})

	// --check-callees fetches every cross-repo callback workflow at its ref and
	// fails on an input the generated call passes but the callee does not
	// declare, or one the callee requires but the call does not pass: GitHub
	// rejects the run at startup for either, and generation cannot see it
	// because it never reads another repository. A callee the token cannot
	// read is a warning, not a failure. github.token reads public callees and
	// this repository; a private callee in another repository needs a token
	// with access to it.
	sb.WriteString("      - name: Validate Manifest\n")
	sb.WriteString("        env:\n")
	sb.WriteString("          GH_TOKEN: ${{ github.token }}\n")
	sb.WriteString("        run: |\n")
	fmt.Fprintf(sb, "          MANIFEST_FILE=\"%s\"\n", g.getManifestFileArg())
	sb.WriteString("          if [[ ! -f \"$MANIFEST_FILE\" ]]; then\n")
	sb.WriteString("            echo \"::error::$MANIFEST_FILE not found\"\n")
	sb.WriteString("            exit 1\n")
	sb.WriteString("          fi\n")
	sb.WriteString("          # lint --json reports validity in its JSON output (valid: false on\n")
	sb.WriteString("          # parse or schema errors), so gate on the parsed result.\n")
	sb.WriteString("          RESULT=$(cascade lint --json --check-callees --config \"$MANIFEST_FILE\")\n")
	sb.WriteString("          echo \"$RESULT\"\n")
	sb.WriteString("          VALID=$(echo \"$RESULT\" | jq -r '.valid // false')\n")
	sb.WriteString("          if [[ \"$VALID\" != \"true\" ]]; then\n")
	sb.WriteString("            echo \"$RESULT\" | jq -r '.errors[]? | \"::error::\" + .'\n")
	sb.WriteString("            echo \"::error::Manifest validation failed\"\n")
	sb.WriteString("            exit 1\n")
	sb.WriteString("          fi\n")
	sb.WriteString("          echo \"::notice::Manifest is valid\"\n")
}
