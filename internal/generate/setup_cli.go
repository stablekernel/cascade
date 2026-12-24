package generate

import (
	_ "embed"
	"fmt"
	"strings"

	"github.com/stablekernel/cascade/internal/config"
)

// setup_cli_install.sh is a byte-identical copy of the composite action's
// install script (.github/actions/setup-cli/install.sh). go:embed cannot reach
// a path outside the package directory (no ".." references), so the canonical
// script is copied here and TestSetupCLIInstallScript_MatchesActionCopy guards
// the two against drift. Binary mode writes these exact bytes to disk and runs
// them, so both install modes share one verify contract.
//
//go:embed setup_cli_install.sh
var setupCLIInstallScript string

// setup_cli_binary_preamble.sh resolves the version, detects OS/arch, and
// installs a checksum-verified cosign, then hands off to the embedded
// install.sh. Binary mode emits it inline so no third-party action is required.
//
//go:embed setup_cli_binary_preamble.sh
var setupCLIBinaryPreamble string

// setup_cli_install_custom.sh is the strict CUSTOM-SOURCE counterpart of
// setup_cli_install.sh. The default installer preserves the historical
// upstream behavior byte-for-byte (including its documented sha256-only
// fallback); a fork that owns its supply chain must never install an
// unverified binary, so the custom variant re-checks the source (refusing the
// upstream default), escapes the host and slug in the cosign identity, and
// makes bundle + cosign + successful verification mandatory with no
// fallback. The canonical action copy is
// .github/actions/setup-cli/install-custom.sh; the parity test
// TestSetupCLIInstallCustomScript_MatchesActionCopy guards the two against
// drift, and the binary, action and own-repo reconcile install paths all share
// these exact bytes.
//
//go:embed setup_cli_install_custom.sh
var setupCLIInstallCustomScript string

// setup_cli_binary_preamble_custom.sh is the CUSTOM-SOURCE variant of the
// binary preamble: the default preamble is the historical byte-for-byte
// script (hardcoded upstream distribution and shared default installer); this
// variant resolves releases from, downloads against, and hands off to the
// strict custom installer for the configured distribution, and hard-fails
// when cosign cannot be installed (no sha256-only fallback).
//
//go:embed setup_cli_binary_preamble_custom.sh
var setupCLIBinaryPreambleCustom string

// cliInstallMode selects how a generator emits the "Setup CLI" step. The zero
// value is the default action mode, so a generator that never has a mode set
// emits byte-identical output to before this option existed.
type cliInstallMode int

const (
	// cliInstallModeAction installs the CLI through the setup-cli composite
	// action (uses: stablekernel/cascade/.github/actions/setup-cli@<ref>). This
	// is the default and the zero value.
	cliInstallModeAction cliInstallMode = iota
	// cliInstallModeBinary installs the CLI with a self-contained run: step that
	// uses no third-party action: it resolves the version, detects OS/arch,
	// installs a checksum-verified cosign by direct download, and runs the same
	// mandatory sha256 gate and keyless cosign verification the action's
	// install.sh performs. It lets a repo adopt cascade without an organization
	// Actions allowlist entry for a third-party action.
	cliInstallModeBinary
)

// String renders the mode as its flag spelling, so error messages and help echo
// the value a user would pass.
func (m cliInstallMode) String() string {
	if m == cliInstallModeBinary {
		return "binary"
	}
	return "action"
}

// parseCLIInstallMode maps a --cli-install flag value to a cliInstallMode. Only
// "action" (default) and "binary" are valid; anything else is rejected loudly so
// a typo does not silently fall back to a mode the user did not ask for.
func parseCLIInstallMode(s string) (cliInstallMode, error) {
	switch s {
	case "", "action":
		return cliInstallModeAction, nil
	case "binary":
		return cliInstallModeBinary, nil
	default:
		return cliInstallModeAction, fmt.Errorf("invalid --cli-install %q: expected \"action\" or \"binary\"", s)
	}
}

// installModeHolder carries the CLI install mode a generator threads into its
// setup-cli emission. Embedding it gives every generator the field and its
// setter without duplicating either across the dozen generator types.
type installModeHolder struct {
	installMode cliInstallMode
	// reduceManifestPath marks a generator rendering for the checks-only
	// install (#732): its files are written at the manifest root, so embedded
	// manifest references must resolve from there, not from the generating
	// working directory. Full generation keeps relativeManifestPath's
	// byte-identical resolution.
	reduceManifestPath bool
}

// setInstallMode records the CLI install mode for a generator. The generate
// command sets it from the --cli-install flag; unset leaves the default action
// mode, which keeps output byte-identical.
func (h *installModeHolder) setInstallMode(mode cliInstallMode) { h.installMode = mode }

// setReducedPathScope records that this generator renders the checks-only
// file set (#732); called only from the checks-only renderer, never from full
// generation.
func (h *installModeHolder) setReducedPathScope(reduced bool) { h.reduceManifestPath = reduced }

// manifestPathForEmbed resolves the manifest path a generator embeds, honoring
// the checks-only root (#732) when set. This is the plain spelling: YAML list
// items and comments embed it verbatim, exactly as before #732. Shell run:
// contexts that need a metacharacter-safe argument wrap it with
// shellSafeManifestArg at the embed site (see getManifestFileArg callers).
func (h *installModeHolder) manifestPathForEmbed(cfg *config.TrunkConfig, baseDir string) string {
	if h.reduceManifestPath {
		return relativeManifestPathAtManifestRoot(cfg, baseDir)
	}
	return relativeManifestPath(cfg, baseDir)
}

// manifestFileArg is the shell-argument form of the resolved manifest path.
// Only the checks-only render may quote: a normal install embeds the
// historical unquoted spelling so its committed workflows never drift across
// this change. Ordinary generators never call this.
func (h *installModeHolder) manifestFileArg(cfg *config.TrunkConfig, baseDir string) string {
	path := h.manifestPathForEmbed(cfg, baseDir)
	if !h.reduceManifestPath {
		return path
	}
	return shellSafeManifestArg(path)
}

// manifestFileAssignment renders the right-hand side of a MANIFEST_FILE=
// shell assignment with exactly one quoting layer (#732). A normal install
// keeps the historical plain path inside double quotes so its committed
// workflows stay byte-identical. The checks-only render reuses the single
// shell-quoted argument verbatim: as an assignment value it is already one
// complete quoting layer, and wrapping it a second time would turn its
// quotes into literal filename bytes.
func (h *installModeHolder) manifestFileAssignment(cfg *config.TrunkConfig, baseDir string) string {
	path := h.manifestPathForEmbed(cfg, baseDir)
	if !h.reduceManifestPath {
		return "\"" + path + "\""
	}
	return shellSafeManifestArg(path)
}

// setupCLIStep describes a single emission of the "Setup CLI" step that installs
// the cascade binary. Every generator routes its setup-cli emission through
// writeSetupCLIStep so the install logic has exactly one source.
type setupCLIStep struct {
	// ref is the git ref spliced after "setup-cli@" in action mode. Callers pass
	// the result of their own getCLIRef helper so the ref-resolution logic stays
	// unchanged. It is unused in binary mode.
	ref string
	// source is the owner/repo distribution the CLI installs from: the action
	// reference in action mode, the release downloads and cosign identity in
	// binary mode. Callers pass TrunkConfig.GetCLISource; the default keeps
	// every emitted byte identical to the upstream behavior.
	source string
	// version is the value of the action's "version" input (action mode) or the
	// CASCADE_CLI_VERSION the binary-mode preamble resolves. Typically the result
	// of TrunkConfig.GetCLIVersion.
	version string
	// token is the value of the action's "token" input (action mode) or the
	// GH_TOKEN the binary-mode steps use for gh (binary mode).
	token string
	// tokenBeforeVersion emits the token input above the version input in action
	// mode, matching the release-path ordering. When false, version is emitted
	// first. It has no effect in binary mode.
	tokenBeforeVersion bool
	// ifExpr, when non-empty, adds a step-level "if:" guard above the step.
	ifExpr string
	// installMode selects action (default) or binary emission.
	installMode cliInstallMode
}

// writeSetupCLIStep emits the "Setup CLI" step that installs the cascade binary.
// It is the single canonical emitter, so any change to how the CLI is installed
// has one place to branch. In the default action mode it emits the composite
// action reference; in binary mode it emits a self-contained, third-party-free
// install that preserves the same sha256 and cosign-keyless guarantees.
func writeSetupCLIStep(sb *strings.Builder, step setupCLIStep) {
	// An unset source means the historical upstream distribution: direct
	// constructions (tests, callers predating the field) keep their exact
	// bytes, and the default resolves identically for configured callers.
	source := step.source
	if source == "" {
		source = config.DefaultCLISource
	}
	custom := source != config.DefaultCLISource
	writeStep := func() {
		if step.installMode == cliInstallModeBinary {
			writeSetupCLIStepBinary(sb, step)
			return
		}
		if custom {
			writeSetupCLIActionPreflight(sb, step)
		}
		writeSetupCLIActionStep(sb, step)
	}
	writeStep()
	// The confirmation reads the action's source output, which only exists in
	// action mode. Binary mode has no action output: its provenance is enforced
	// inside the strict custom installer (the identity regexp is bound to the
	// source, and verification is mandatory), so an action-output check here
	// would reference a step id that binary mode never emits (actionlint
	// rejects that at parse).
	if step.installMode != cliInstallModeBinary {
		writeSetupCLISourceConfirmation(sb, step)
	}
}

// writeSetupCLIActionStep emits the action-mode "Setup CLI" step: the
// composite action reference, the source input for a custom distribution, and
// the token/version ordering the call site uses. The default source emits none
// of the custom additions, keeping the historical bytes exactly.
func writeSetupCLIActionStep(sb *strings.Builder, step setupCLIStep) {
	source := step.source
	if source == "" {
		source = config.DefaultCLISource
	}
	custom := source != config.DefaultCLISource
	sb.WriteString("      - name: Setup CLI\n")
	if step.ifExpr != "" {
		fmt.Fprintf(sb, "        if: %s\n", step.ifExpr)
	}
	if custom {
		// A custom distribution is addressed by its own action reference, and
		// the source input tells the action which repository its releases
		// come from. The step id lets the confirmation step below read the
		// action's source output. The default source emits none of this,
		// keeping the historical bytes exactly.
		fmt.Fprintf(sb, "        id: setup-cli\n")
	}
	fmt.Fprintf(sb, "        uses: %s/.github/actions/setup-cli@%s\n", source, step.ref)
	sb.WriteString("        with:\n")
	if custom {
		fmt.Fprintf(sb, "          source: %s\n", source)
	}
	if step.tokenBeforeVersion {
		fmt.Fprintf(sb, "          token: %s\n", step.token)
		fmt.Fprintf(sb, "          version: %s\n", step.version)
		return
	}
	fmt.Fprintf(sb, "          version: %s\n", step.version)
	fmt.Fprintf(sb, "          token: %s\n", step.token)
}

// writeSetupCLIActionPreflight emits the fail-closed tree-identity check that
// precedes the custom action-mode Setup CLI step. A ref alone does not prove
// what it points at: a 40-hex SHA can resolve to a legacy setup-cli action
// with no source awareness, which would install the upstream CLI before the
// confirmation step ever ran. Before anything is referenced, this step reads
// the pinned commit's Git tree from the configured distribution and requires
// the .github/actions/setup-cli directory to carry exactly the reviewed
// composite's identity (canonicalSetupCLIDirTreeID, locked to the tracked
// canonical bytes by TestSetupCLIDirTreeID_MatchesCanonicalBytes). A tree that
// cannot be read, is truncated, or mismatches aborts the job before any
// action runs. The pinned ref must be the 40-hex cli_version_sha (validated at
// generation); the consumer's token needs read access to the distribution,
// which it already needs for the release downloads — no permissions expansion.
func writeSetupCLIActionPreflight(sb *strings.Builder, step setupCLIStep) {
	sb.WriteString("      - name: Verify setup-cli action identity\n")
	if step.ifExpr != "" {
		fmt.Fprintf(sb, "        if: %s\n", step.ifExpr)
	}
	sb.WriteString("        env:\n")
	fmt.Fprintf(sb, "          GH_TOKEN: %s\n", step.token)
	fmt.Fprintf(sb, "          CLI_SOURCE: %s\n", step.source)
	fmt.Fprintf(sb, "          CLI_SHA: %s\n", pinnedRefSHA(step))
	fmt.Fprintf(sb, "          EXPECTED_TREE_ID: %s\n", canonicalSetupCLIDirTreeID)
	sb.WriteString("        run: |\n")
	sb.WriteString("          set -euo pipefail\n")
	sb.WriteString("          # The pinned ref must be the reviewed commit; a tag or branch here\n")
	sb.WriteString("          # would let the distribution move the action after review.\n")
	sb.WriteString("          case \"$CLI_SHA\" in\n")
	sb.WriteString("            ????????????????????????????????????????) ;; # 40 hex\n")
	sb.WriteString("            *) echo ::error::\"custom cli_source requires pin_mode: sha and a reviewed cli_version_sha (got non-commit ref)\"; exit 1 ;;\n")
	sb.WriteString("          esac\n")
	sb.WriteString("          # Read the pinned commit's full tree recursively and select the\n")
	sb.WriteString("          # setup-cli directory's own tree id. A plain listing only names root\n")
	sb.WriteString("          # entries, so the nested action directory would never appear and a\n")
	sb.WriteString("          # compatible fork would be refused; recursion is what makes the\n")
	sb.WriteString("          # check decidable. A truncated recursive answer is incomplete by\n")
	sb.WriteString("          # definition and cannot be checked, so it fails closed instead of\n")
	sb.WriteString("          # verifying against a subset.\n")
	sb.WriteString("          tree_json=\"$(gh api \"repos/$CLI_SOURCE/git/trees/$CLI_SHA?recursive=1\")\"\n")
	sb.WriteString("          if [ \"$(printf '%s' \"$tree_json\" | jq -r '.truncated // false')\" = \"true\" ]; then\n")
	sb.WriteString("            echo \"::error::the tree listing for $CLI_SHA of $CLI_SOURCE was truncated; the setup-cli action cannot be verified against an incomplete answer.\"\n")
	sb.WriteString("            exit 1\n")
	sb.WriteString("          fi\n")
	sb.WriteString("          tree_id=\"$(printf '%s' \"$tree_json\" | jq -r '[.tree[] | select(.path == \".github/actions/setup-cli\") | .sha] | if length == 1 then .[0] else empty end')\"\n")
	sb.WriteString("          if [ -z \"$tree_id\" ]; then\n")
	sb.WriteString("            echo \"::error::the pinned commit $CLI_SHA of $CLI_SOURCE does not carry exactly one .github/actions/setup-cli directory; refusing to run an unreviewed action.\"\n")
	sb.WriteString("            exit 1\n")
	sb.WriteString("          fi\n")
	sb.WriteString("          if [ \"$tree_id\" != \"$EXPECTED_TREE_ID\" ]; then\n")
	sb.WriteString("            echo \"::error::the setup-cli action at $CLI_SHA of $CLI_SOURCE does not match the reviewed composite (tree $tree_id, expected $EXPECTED_TREE_ID). Pin a reviewed cli_version_sha whose action bytes match this generator.\"\n")
	sb.WriteString("            exit 1\n")
	sb.WriteString("          fi\n")
	sb.WriteString("          echo \"setup-cli action identity verified at $CLI_SHA.\"\n")
}

// writeSetupCLISourceConfirmation emits the fail-closed check that a custom
// cli_source was actually honored by the setup-cli action that ran. It follows
// the Setup CLI step only when a nondefault source is configured in action
// mode. A fork whose setup-cli action predates source awareness emits no
// source output (and would otherwise silently install the upstream CLI), so an
// empty or mismatched confirmation aborts the job instead of continuing on the
// wrong binary. The default source emits nothing: the historical bytes stand.
func writeSetupCLISourceConfirmation(sb *strings.Builder, step setupCLIStep) {
	if step.source == "" || step.source == config.DefaultCLISource {
		return
	}
	sb.WriteString("      - name: Confirm CLI source\n")
	if step.ifExpr != "" {
		fmt.Fprintf(sb, "        if: %s\n", step.ifExpr)
	}
	sb.WriteString("        env:\n")
	fmt.Fprintf(sb, "          EXPECTED_SOURCE: %s\n", step.source)
	sb.WriteString("          INSTALLED_SOURCE: ${{ steps.setup-cli.outputs.source }}\n")
	sb.WriteString("        run: |\n")
	sb.WriteString("          if [ \"$INSTALLED_SOURCE\" != \"$EXPECTED_SOURCE\" ]; then\n")
	fmt.Fprintf(sb, "            echo \"::error::the setup-cli action at this ref did not confirm source '%s' (got '$INSTALLED_SOURCE'). A setup-cli action without source awareness ignores cli_source and installs the upstream CLI; pin a ref of %s that carries the source-aware action.\"\n", step.source, step.source)
	sb.WriteString("            exit 1\n")
	sb.WriteString("          fi\n")
}

// binaryStepIndent is the indentation of the run: block body for a job step: six
// spaces to the "- name:", eight to its keys, ten to the script lines. YAML
// strips this common indent from a literal block scalar, so the shell receives
// the embedded scripts exactly as authored.
const binaryStepIndent = "          "

// customBinaryInstallDir is the emitted binary-mode install destination for a
// custom cli_source: a fresh directory under the runner's temp space, created
// by the run body before the installer executes. It must never be
// /usr/local/bin, where a preinstalled or cached upstream binary could already
// live; the strict custom installer requires the variable (its :? guard
// refuses an unset value) and installs only into this directory. The custom
// run body publishes the directory on PATH only after the installed binary
// probes clean.
const customBinaryInstallDir = "${{ runner.temp }}/cascade-cli"

// writeSetupCLIStepBinary emits the self-contained, third-party-free install.
// The caller's token flows through GH_TOKEN and the version through
// CASCADE_CLI_VERSION (both via env, never spliced into the run: script, so no
// ${{ }} appears inside the script and real GitHub does not reject it at parse).
// The step writes the embedded install script to a temp file and runs the
// preamble, which resolves the tag, detects OS/arch, installs a verified
// cosign, and execs the installer for the mandatory sha256 gate and keyless
// cosign verification. The default source embeds the historical installer and
// preamble bytes; a custom source embeds the strict custom pair (mandatory
// signature, source-anchored identity, no fallback).
func writeSetupCLIStepBinary(sb *strings.Builder, step setupCLIStep) {
	custom := step.source != "" && step.source != config.DefaultCLISource
	sb.WriteString("      - name: Setup CLI\n")
	if step.ifExpr != "" {
		fmt.Fprintf(sb, "        if: %s\n", step.ifExpr)
	}
	sb.WriteString("        env:\n")
	fmt.Fprintf(sb, "          GH_TOKEN: %s\n", step.token)
	fmt.Fprintf(sb, "          CASCADE_CLI_VERSION: %s\n", step.version)
	if custom {
		// A custom distribution overrides the install scripts' upstream default
		// through the environment: the strict custom installer refuses anything
		// but the configured source, and the preamble resolves releases from
		// it. The installer requires an explicit destination (its :? guard
		// refuses an unset one), so the emission names a fresh writable
		// directory under the runner's temp space — never /usr/local/bin, which
		// a preinstalled or cached upstream binary could occupy.
		fmt.Fprintf(sb, "          CASCADE_CLI_SOURCE: %s\n", step.source)
		fmt.Fprintf(sb, "          CASCADE_INSTALL_DIR: %s\n", customBinaryInstallDir)
	}
	sb.WriteString("        run: |\n")
	writeCustomInstallBody(sb, binaryStepIndent, custom)
}

// writeCustomInstallBody emits the run-body of a self-contained CLI install:
// the install script via a quoted heredoc (nothing in it is expanded or
// re-interpreted; the scripts carry no ${{ }} and no line equal to the
// terminator, so they round-trip byte-for-byte), then the preamble inline.
// The default source embeds the historical pair; a custom source embeds the
// strict custom pair. indent is the literal block's body indent.
func writeCustomInstallBody(sb *strings.Builder, indent string, custom bool) {
	installer, preamble := setupCLIInstallScript, setupCLIBinaryPreamble
	suffix := ""
	if custom {
		installer, preamble = setupCLIInstallCustomScript, setupCLIBinaryPreambleCustom
		suffix = "-custom"
	}
	sb.WriteString(indent + "set -euo pipefail\n")
	if custom {
		// The custom install destination must exist before the installer's
		// install(1) runs, and the verified binary must be the one later steps
		// resolve: the directory is published on PATH only after the freshly
		// installed executable probes clean. An ambient cascade on an earlier
		// PATH entry (a preinstalled upstream binary, a poisoned cache) must
		// never stand in for the verified custom install. The destination is
		// read from CASCADE_INSTALL_DIR at run time (the binary step emits
		// customBinaryInstallDir; the own-repo companion pins /usr/local/bin),
		// so both callers share this body.
		fmt.Fprintf(sb, "%smkdir -p \"$CASCADE_INSTALL_DIR\"\n", indent)
	}
	sb.WriteString(indent + "CASCADE_WORK=\"$(mktemp -d)\"\n")
	fmt.Fprintf(sb, "%scat > \"$CASCADE_WORK/install%s.sh\" <<'CASCADE_INSTALL_SH_EOF'\n", indent, suffix)
	writeIndentedScriptLines(sb, indent, installer)
	sb.WriteString(indent + "CASCADE_INSTALL_SH_EOF\n")
	fmt.Fprintf(sb, "%sexport CASCADE_INSTALL_SCRIPT=\"$CASCADE_WORK/install%s.sh\"\n", indent, suffix)
	writeIndentedScriptLines(sb, indent, stripShebang(preamble))
	if custom {
		// Post-install gate: the freshly installed executable must exist and
		// run before the directory is published on PATH. The probe runs the
		// binary by its absolute path, never whatever an earlier PATH entry
		// would resolve.
		sb.WriteString(indent + "[ -x \"$CASCADE_INSTALL_DIR/cascade\" ] || { echo \"::error::the custom-source install did not produce an executable at $CASCADE_INSTALL_DIR/cascade.\"; exit 1; }\n")
		sb.WriteString(indent + "\"$CASCADE_INSTALL_DIR/cascade\" version > /dev/null\n")
		sb.WriteString(indent + "echo \"$CASCADE_INSTALL_DIR\" >> \"$GITHUB_PATH\"\n")
		sb.WriteString(indent + "echo \"cascade installed from $CASCADE_CLI_SOURCE at $CASCADE_INSTALL_DIR/cascade.\"\n")
	}
}

// writeIndentedScriptLines emits script into a YAML literal block: every
// non-empty line is prefixed with indent (so it stays inside the block scalar),
// and empty lines are emitted bare so no trailing whitespace lands in the file.
// A single trailing newline on script is dropped to avoid an extra blank line.
func writeIndentedScriptLines(sb *strings.Builder, indent, script string) {
	for _, line := range strings.Split(strings.TrimRight(script, "\n"), "\n") {
		if strings.TrimRight(line, " \t") == "" {
			sb.WriteByte('\n')
			continue
		}
		sb.WriteString(indent)
		sb.WriteString(line)
		sb.WriteByte('\n')
	}
}

// stripShebang drops a leading "#!" line so the preamble reads as a plain
// script fragment when inlined into a run: block (where a shebang would only be
// a comment). The standalone file keeps its shebang for shellcheck.
func stripShebang(s string) string {
	if strings.HasPrefix(s, "#!") {
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			return s[i+1:]
		}
	}
	return s
}
