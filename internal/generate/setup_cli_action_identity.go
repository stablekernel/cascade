package generate

import (
	"fmt"
	"strings"

	"github.com/stablekernel/cascade/internal/config"
)

// canonicalSetupCLIDirTreeID is the Git tree id of cascade's reviewed
// .github/actions/setup-cli composite (action.yaml, install.sh and
// install-custom.sh, with their canonical modes). A custom cli_source binds
// the distribution to the reviewed action bytes: the emitted preflight reads
// the pinned fork commit's tree and refuses to run the action unless this
// exact directory tree id matches, so a ref (even a 40-hex SHA) that resolves
// to a legacy or altered composite can never install upstream binaries.
//
// The constant is locked to the tracked canonical bytes by
// TestSetupCLIDirTreeID_MatchesCanonicalBytes, which computes the directory's
// tree id with the real git binary (git's own object format — a directory
// tree id is a git object, not a digest this repo chooses) over the tracked
// bytes and modes. Any edit to the composite must update this constant in the
// same change, and the test fails when they drift. It is derived
// deterministically from the tracked content, never authored by hand.
//
// The emitted preflight never hashes anything itself: it reads the tree id
// for the pinned commit from the Git Trees API, so the hashing lives in git
// (locally, for the lock) and on the API side (at run time), and this package
// only compares the two literals.
const canonicalSetupCLIDirTreeID = "3d89c92384dda74c26176c682acead5f1f3cd0a6"

// pinnedRefSHA extracts the 40-hex commit SHA from a setup-cli ref. Under
// pin_mode: sha the ref is "<sha> # <version>"; the plain-SHA form is accepted
// too. An empty result means the ref is not a pinned commit (a tag, "latest",
// "beta", "master"), which the custom preflight refuses.
func pinnedRefSHA(step setupCLIStep) string {
	ref := step.ref
	if i := strings.Index(ref, " # "); i >= 0 {
		ref = ref[:i]
	}
	if len(ref) != 40 || strings.TrimRight(ref, "0123456789abcdef") != "" {
		return ""
	}
	return ref
}

// validateCLISourcePinning enforces the custom-distribution pin contract
// before anything is written. A custom cli_source in ACTION mode references a
// fork's setup-cli composite; a ref that is not a reviewed 40-hex commit (a
// tag, "latest", "beta", or a missing cli_version_sha) would let the
// distribution move the action after review, so the emitted tree-identity
// preflight could never be trusted. Custom action mode therefore requires:
//
//   - a concrete cli_version (never "latest" or "beta"),
//   - pin_mode: sha, and
//   - cli_version_sha set to the 40-hex commit that version resolves to.
//
// Binary mode is exempt: it references no action, and its install provenance
// is bound by the strict custom installer's mandatory signature verification
// against the source-anchored identity.
//
// A fork whose setup-cli action does not yet carry source awareness cannot
// satisfy this contract with generated workflows; the documented bootstrap is
// a trusted local generator plus binary mode until matching reviewed action
// bytes exist under the pinned SHA. The error says so.
func validateCLISourcePinning(cfg *config.TrunkConfig, installMode cliInstallMode) error {
	if cfg == nil || cfg.GetCLISource() == config.DefaultCLISource || installMode != cliInstallModeAction {
		return nil
	}
	source := cfg.GetCLISource()
	var problems []string
	switch cfg.CLIVersion {
	case "", "latest", "beta":
		problems = append(problems, fmt.Sprintf("cli_version must be a concrete release tag of %s (got %q)", source, cfg.CLIVersion))
	}
	if cfg.GetPinMode() != config.PinModeSHA {
		problems = append(problems, fmt.Sprintf("pin_mode must be sha for a custom cli_source (got %q)", cfg.GetPinMode()))
	}
	if pinnedRefSHA(setupCLIStep{ref: cliSetupRef(cfg)}) == "" || cfg.CLIVersionSHA == "" {
		problems = append(problems, fmt.Sprintf("cli_version_sha must be set to the 40-hex commit %s's %s resolves to", source, cfg.CLIVersion))
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf(
		"custom cli_source %q in action mode requires a reviewed, immutable action pin: %s. "+
			"Until reviewed action bytes exist under the pinned commit, bootstrap with a trusted local generator and --cli-install=binary",
		source, strings.Join(problems, "; "))
}
