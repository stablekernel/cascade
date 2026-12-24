package generate

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stablekernel/cascade/internal/config"
	"github.com/stretchr/testify/require"
)

// TestSetupCLIInstallScript_MatchesActionCopy guards the one-source-of-truth
// invariant: the install.sh embedded into this package (and emitted inline in
// binary mode) must be byte-for-byte identical to the composite action's
// install.sh. go:embed cannot reach across the package boundary into the
// dot-directory action tree, so the script is copied here; this gate ensures the
// copy never drifts from the canonical script the setupcli hermetic tests run.
func TestSetupCLIInstallScript_MatchesActionCopy(t *testing.T) {
	t.Parallel()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok, "runtime.Caller failed")
	root := filepath.Join(filepath.Dir(file), "..", "..")
	canonical := filepath.Join(root, ".github", "actions", "setup-cli", "install.sh")
	want, err := os.ReadFile(canonical)
	require.NoError(t, err, "canonical install.sh missing")
	require.Equal(t, string(want), setupCLIInstallScript,
		"embedded setup_cli_install.sh drifted from .github/actions/setup-cli/install.sh; "+
			"copy the action's install.sh over internal/generate/setup_cli_install.sh")
}

// TestParseCLIInstallMode covers the flag parser: the default and explicit
// action, binary, and a loud rejection of anything else.
func TestParseCLIInstallMode(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in      string
		want    cliInstallMode
		wantErr bool
	}{
		{"", cliInstallModeAction, false},
		{"action", cliInstallModeAction, false},
		{"binary", cliInstallModeBinary, false},
		{"Action", cliInstallModeAction, true},
		{"bin", cliInstallModeAction, true},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.in, func(t *testing.T) {
			t.Parallel()
			got, err := parseCLIInstallMode(tc.in)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// TestWriteSetupCLIStep_ActionModeUnchanged pins the default action-mode output
// byte-for-byte, so the binary-mode branch can never perturb the emission every
// existing golden depends on. It covers the two field orderings and the if:
// guard the call sites use.
func TestWriteSetupCLIStep_ActionModeUnchanged(t *testing.T) {
	t.Parallel()

	tokenFirst := func() string {
		var sb strings.Builder
		writeSetupCLIStep(&sb, setupCLIStep{
			ref:                "v1.2.3",
			version:            "latest",
			token:              "${{ secrets.RELEASE_TOKEN }}",
			tokenBeforeVersion: true,
		})
		return sb.String()
	}()
	require.Equal(t,
		"      - name: Setup CLI\n"+
			"        uses: stablekernel/cascade/.github/actions/setup-cli@v1.2.3\n"+
			"        with:\n"+
			"          token: ${{ secrets.RELEASE_TOKEN }}\n"+
			"          version: latest\n",
		tokenFirst)

	versionFirstWithIf := func() string {
		var sb strings.Builder
		writeSetupCLIStep(&sb, setupCLIStep{
			ref:     "v1.2.3",
			version: "latest",
			token:   "${{ github.token }}",
			ifExpr:  "steps.resolve.outputs.relevant == 'true'",
		})
		return sb.String()
	}()
	require.Equal(t,
		"      - name: Setup CLI\n"+
			"        if: steps.resolve.outputs.relevant == 'true'\n"+
			"        uses: stablekernel/cascade/.github/actions/setup-cli@v1.2.3\n"+
			"        with:\n"+
			"          version: latest\n"+
			"          token: ${{ github.token }}\n",
		versionFirstWithIf)
}

// TestWriteSetupCLIStep_CustomSource pins the nondefault cli_source emission in
// action mode: a tree-identity preflight precedes the setup action (so a
// legacy or altered composite is refused before it can run), the setup action
// is referenced from the configured distribution, the source input tells the
// action which repository its releases come from, and a confirmation step
// after the setup step fails the job closed when the executing action cannot
// prove it installed from that source (an upstream revision of the action
// ignores the source input entirely). The default and unset sources emit none
// of this (TestWriteSetupCLIStep_ActionModeUnchanged).
func TestWriteSetupCLIStep_CustomSource(t *testing.T) {
	t.Parallel()

	tokenFirst := func() string {
		var sb strings.Builder
		writeSetupCLIStep(&sb, setupCLIStep{
			ref:                "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4 # v1.2.3",
			source:             "acme/cascade",
			version:            "latest",
			token:              "${{ secrets.RELEASE_TOKEN }}",
			tokenBeforeVersion: true,
		})
		return sb.String()
	}()
	require.True(t, strings.HasPrefix(tokenFirst, "      - name: Verify setup-cli action identity\n"),
		"the tree-identity preflight must precede the setup action")
	require.Contains(t, tokenFirst, "CLI_SHA: a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4\n")
	require.Contains(t, tokenFirst, "EXPECTED_TREE_ID: "+canonicalSetupCLIDirTreeID+"\n")
	require.Contains(t, tokenFirst, "        uses: acme/cascade/.github/actions/setup-cli@a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4 # v1.2.3\n")
	require.Contains(t, tokenFirst, "          source: acme/cascade\n")
	require.Contains(t, tokenFirst, "      - name: Confirm CLI source\n")
	require.Contains(t, tokenFirst, "          EXPECTED_SOURCE: acme/cascade\n")
	require.Contains(t, tokenFirst, "          INSTALLED_SOURCE: ${{ steps.setup-cli.outputs.source }}\n")
	// The preflight runs before the setup action: a legacy composite must be
	// refused before it can install anything.
	require.Less(t, strings.Index(tokenFirst, "Verify setup-cli action identity"),
		strings.Index(tokenFirst, "uses: acme/cascade/.github/actions/setup-cli@"),
		"preflight must be emitted before the setup action reference")

	// A ref that is not a pinned commit (a tag) cannot be tree-checked: the
	// preflight carries the empty SHA and its own guard refuses at run time;
	// generation-time enforcement lives in validateCLISourcePinning.
	var tagRef strings.Builder
	writeSetupCLIStep(&tagRef, setupCLIStep{
		ref:     "v1.2.3",
		source:  "acme/cascade",
		version: "latest",
		token:   "${{ github.token }}",
	})
	require.Contains(t, tagRef.String(), "CLI_SHA: \n")

	// The step-level if: guard is carried by the preflight, setup and
	// confirmation steps, so a skipped setup does not fail the job on a
	// missing confirmation.
	withIf := func() string {
		var sb strings.Builder
		writeSetupCLIStep(&sb, setupCLIStep{
			ref:     "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4",
			source:  "acme.io/cascade",
			version: "latest",
			token:   "${{ github.token }}",
			ifExpr:  "steps.resolve.outputs.relevant == 'true'",
		})
		return sb.String()
	}()
	require.Contains(t, withIf, "        id: setup-cli\n")
	require.Contains(t, withIf, "        uses: acme.io/cascade/.github/actions/setup-cli@a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4\n")
	require.Contains(t, withIf, "          source: acme.io/cascade\n")
	// The preflight, setup step and confirmation all carry the same guard.
	require.Equal(t, 3, strings.Count(withIf, "        if: steps.resolve.outputs.relevant == 'true'\n"))

	// The unset source keeps the historical bytes (no id, no input, no
	// confirmation) — covered by TestWriteSetupCLIStep_ActionModeUnchanged.
}

// TestWriteSetupCLIStepBinary_VerifyContract asserts the binary-mode emission
// carries every guarantee the composite action provides while using no
// third-party action.
func TestWriteSetupCLIStepBinary_VerifyContract(t *testing.T) {
	t.Parallel()

	var sb strings.Builder
	writeSetupCLIStep(&sb, setupCLIStep{
		ref:                "v1.2.3",
		version:            "latest",
		token:              "${{ secrets.RELEASE_TOKEN }}",
		tokenBeforeVersion: true,
		ifExpr:             "steps.resolve.outputs.relevant == 'true'",
		installMode:        cliInstallModeBinary,
	})
	out := sb.String()

	// No third-party action of any kind: not the setup-cli composite action, not
	// the cosign installer.
	require.NotContains(t, out, "uses: stablekernel/cascade/.github/actions/setup-cli@",
		"binary mode must not reference the setup-cli composite action")
	require.NotContains(t, out, "sigstore/cosign-installer",
		"binary mode must install cosign by direct download, not the installer action")
	require.NotContains(t, out, "\n        uses:",
		"binary mode must emit no uses: step at all")

	// Token and version flow through env, never spliced into the run: script, so
	// no ${{ }} appears inside the script body (which real GitHub would evaluate
	// at parse time).
	require.Contains(t, out, "        env:\n")
	require.Contains(t, out, "          GH_TOKEN: ${{ secrets.RELEASE_TOKEN }}\n")
	require.Contains(t, out, "          CASCADE_CLI_VERSION: latest\n")

	// The step-level if: guard is honored.
	require.Contains(t, out, "        if: steps.resolve.outputs.relevant == 'true'\n")

	// Mandatory sha256 integrity gate (from the shared install.sh).
	require.Contains(t, out, "checksums.txt")
	require.Contains(t, out, "sha256sum -c")

	// Keyless cosign verification with the exact identity and issuer the action
	// uses. These are load-bearing: a wrong regexp or issuer would verify against
	// the wrong signer. The default source keeps the historical hardcoded
	// identity (the restored default installer bytes); a custom source switches
	// to the strict custom installer, whose identity is anchored on the
	// configured distribution (covered by TestWriteSetupCLIStepBinary_CustomSource).
	require.Contains(t, out, "cosign verify-blob")
	require.Contains(t, out, `--certificate-identity-regexp='^https://github.com/stablekernel/cascade/'`)
	require.Contains(t, out, "--certificate-oidc-issuer=https://token.actions.githubusercontent.com")
	require.NotContains(t, out, "CASCADE_CLI_SOURCE",
		"the default binary emission must not carry a source override")
	require.Contains(t, out, `cat > "$CASCADE_WORK/install.sh" <<'CASCADE_INSTALL_SH_EOF'`)

	// cosign installed by pinned, checksum-verified direct download.
	require.Contains(t, out, "https://github.com/sigstore/cosign/releases/download/")
	require.Contains(t, out, "COSIGN_VERSION=")

	// The loud sha256-only fallback semantics survive (never a silent downgrade).
	require.Contains(t, out, "::warning::")

	// The run: body carries no ${{ so GitHub does not evaluate the script at parse.
	body := out[strings.Index(out, "        run: |\n"):]
	require.NotContains(t, body, "${{",
		"the binary-mode run: script must contain no ${{ }} expression")
}

// TestGenerateBinaryMode_ActionlintCleanAndThirdPartyFree renders a full
// orchestrate workflow in binary mode and asserts (a) actionlint accepts it,
// proving real GitHub would parse the inline install step (a literal ${{ }} in a
// run: script would 422 at parse), and (b) it references no third-party action.
//
// Only the emitted YAML is exercised here. The download-and-verify half is not
// run: act (the e2e runner) and this unit test cannot fetch a real GitHub
// release or run cosign, so faking it would prove nothing. The executed proof of
// the verify gates (good checksum, tampered checksum, missing entry, rejected
// signature) lives in internal/setupcli against the same install.sh this mode
// embeds byte-for-byte, guarded by TestSetupCLIInstallScript_MatchesActionCopy.
func TestGenerateBinaryMode_ActionlintCleanAndThirdPartyFree(t *testing.T) {
	actionlint := locateActionlint(t)
	dir, wfDir := stageActionlintProject(t)

	cfg := &config.TrunkConfig{
		TrunkBranch:  "main",
		Environments: config.EnvNames("staging", "production"),
		Builds: []config.BuildConfig{
			{Name: "app", Workflow: "build.yaml", Triggers: []string{"src/**"}},
		},
		Deploys: []config.DeployConfig{
			{Name: "app", Workflow: "deploy.yaml", DependsOn: []string{"app"}},
		},
	}

	g := NewGenerator(cfg, dir)
	g.setInstallMode(cliInstallModeBinary)
	content, err := g.Generate()
	require.NoError(t, err)

	require.NotContains(t, content, "uses: stablekernel/cascade/.github/actions/setup-cli@")
	require.NotContains(t, content, "sigstore/cosign-installer")
	require.Contains(t, content, "cosign verify-blob")

	path := filepath.Join(wfDir, "orchestrate.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))

	out, runErr := runActionlint(t, actionlint, path)
	require.NoErrorf(t, runErr, "actionlint rejected the binary-mode orchestrate workflow:\n%s", out)
}

// TestSetupCLIInstallCustomScript_MatchesActionCopy guards the strict
// custom-source installer's one-source-of-truth contract, exactly as the
// default installer's parity test does: the embedded bytes binary mode splices
// into its workflows must equal the canonical action copy, so the composite
// action and the embedded emission verify against one reviewed contract.
func TestSetupCLIInstallCustomScript_MatchesActionCopy(t *testing.T) {
	t.Parallel()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok, "runtime.Caller failed")
	root := filepath.Join(filepath.Dir(file), "..", "..")
	canonical := filepath.Join(root, ".github", "actions", "setup-cli", "install-custom.sh")
	want, err := os.ReadFile(canonical)
	require.NoError(t, err, "canonical install-custom.sh missing")
	require.Equal(t, string(want), setupCLIInstallCustomScript,
		"embedded setup_cli_install_custom.sh drifted from .github/actions/setup-cli/install-custom.sh; "+
			"copy the action's install-custom.sh over internal/generate/setup_cli_install_custom.sh")
}

// TestSetupCLIDirTreeID_MatchesCanonicalBytes locks the tree-identity constant
// the custom action-mode preflight checks against the tracked canonical bytes:
// the constant must equal the real git tree id of .github/actions/setup-cli
// (computed by the git binary over the tracked file bytes and modes, in a
// disposable repo — git's object format is the one thing both sides agree on).
// Editing any composite file without updating the constant fails here, which
// is the binding requirement: the emitted preflight is only as trustworthy as
// this constant.
// TestCustomPreamble_AlwaysInstallsThePinnedVerifier pins the custom-source
// preamble's verifier provenance: the signature gate is only as trustworthy
// as the cosign that runs it, so the preamble must never skip the pinned,
// checksum-gated download because some cosign already exists on PATH — an
// ambient binary's version and bytes are unattested, and a compromised
// verifier would happily "verify" a compromised release. The custom preamble
// (binary mode and the own-repo companion share it) must therefore contain no
// ambient bypass, and must install the pinned copy unconditionally.
func TestCustomPreamble_AlwaysInstallsThePinnedVerifier(t *testing.T) {
	t.Parallel()

	require.NotContains(t, setupCLIBinaryPreambleCustom, "command -v cosign",
		"the custom preamble must not consult an ambient PATH cosign; the pinned verifier is always downloaded and checksum-gated")
	require.Contains(t, setupCLIBinaryPreambleCustom, "install -m 0755 \"$dir/cosign\" /usr/local/bin/cosign",
		"the custom preamble must install the pinned cosign so the installer's signature check runs the reviewed verifier")
	require.NotContains(t, setupCLIBinaryPreambleCustom, "skipping cosign install",
		"the custom preamble has no skip path: a missing pin or failed download is a hard error")
	// The default preamble keeps the historical tolerance byte-for-byte; only
	// the custom variant is pinned this strictly.
	require.Contains(t, setupCLIBinaryPreamble, "command -v cosign",
		"the historical default preamble keeps its ambient-cosign tolerance")
}

func TestSetupCLIDirTreeID_MatchesCanonicalBytes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("git plumbing fixture is a POSIX script; not exercised on windows")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok, "runtime.Caller failed")
	root := filepath.Join(filepath.Dir(file), "..", "..")
	actionDir := filepath.Join(root, ".github", "actions", "setup-cli")

	dir := t.TempDir()
	run := func(args ...string) string {
		cmd := exec.Command("git", args...)
		out, err := cmd.CombinedOutput()
		require.NoErrorf(t, err, "git %v failed: %s", args, out)
		return strings.TrimSpace(string(out))
	}
	run("-C", dir, "init", "-q")

	entries := []struct{ mode, name string }{
		{"100644", "action.yaml"},
		{"100755", "install.sh"},
		{"100755", "install-custom.sh"},
	}
	// The fixture must mirror the tracked directory exactly: an unlisted file
	// (a shadow action.yml beside action.yaml, a stray script) is committed to
	// GitHub's tree but absent here, so the locally computed id would diverge
	// from the tree the API returns at run time — the preflight would then
	// compare against a constant that proves nothing. Enumerate the directory
	// and refuse any entry the fixture does not model (and any duplicate YAML
	// spelling of the composite), so the constant can only match when the
	// tracked directory is exactly these files.
	tracked := map[string]string{"action.yaml": "100644", "install.sh": "100755", "install-custom.sh": "100755"}
	actual, err := os.ReadDir(actionDir)
	require.NoError(t, err, "canonical setup-cli directory missing")
	for _, entry := range actual {
		_, known := tracked[entry.Name()]
		require.Truef(t, known, "unexpected file %s in .github/actions/setup-cli: the tree-identity fixture must model every tracked entry (and a shadow action.yml would make the committed tree id diverge from this constant)", entry.Name())
	}
	for _, e := range entries {
		content, err := os.ReadFile(filepath.Join(actionDir, e.name))
		require.NoErrorf(t, err, "canonical %s missing", e.name)
		// hash-object --stdin reads the content from stdin: the file's exact
		// tracked bytes, so the blob id matches the tracked content.
		cmd := exec.Command("git", "-C", dir, "hash-object", "-w", "--stdin")
		cmd.Stdin = bytes.NewReader(content)
		blobBytes, err := cmd.Output()
		require.NoErrorf(t, err, "hash-object %s failed", e.name)
		blob := strings.TrimSpace(string(blobBytes))

		cmd = exec.Command("git", "-C", dir, "update-index", "--add", "--cacheinfo", e.mode+","+blob+","+e.name)
		out, err := cmd.CombinedOutput()
		require.NoErrorf(t, err, "update-index %s failed: %s", e.name, out)
	}
	tree := run("-C", dir, "write-tree")
	require.Equal(t, canonicalSetupCLIDirTreeID, tree,
		"the setup-cli tree identity drifted from the tracked canonical bytes: "+
			"update canonicalSetupCLIDirTreeID in the same change as the composite")
}
