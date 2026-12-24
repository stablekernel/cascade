package generate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// The setup-cli composite's verifier handoff is a boundary no per-script test
// can see: the cosign-installer step publishes $HOME/.cosign on PATH (the
// runner prepend), the Download step binds the verifier it finds there by
// ABSOLUTE path into COSIGN_BIN (overriding any inherited value), the Verify
// step probes the freshly installed binary, and the Publish step extends PATH
// only after that probe succeeds. internal/setupcli tests the installer
// scripts hermetically with COSIGN_BIN already supplied; the
// cli-install-selftest workflow exercises an extracted installer on a real
// runner. Neither locks the composite's own step wiring. This test executes
// the ACTUAL run blocks of the tracked .github/actions/setup-cli/action.yaml
// hermetically (fakes isolated per scenario, no network): a modeled
// cosign-installer (the upstream checked installer's observable contract —
// install the pinned verifier into $HOME/.cosign and prepend it to PATH, no
// preseed), a hostile ambient PATH cosign, a hostile inherited COSIGN_BIN,
// and a local release fixture served by a stubbed gh. It proves the signature
// gate runs the verifier THIS composite installed, and that a refusal — a
// rejecting verifier or a missing pinned install — publishes nothing on PATH.

const (
	boundaryUpstreamSource = "stablekernel/cascade"
	boundaryCustomSource   = "acme/cascade"
)

type compositeStep struct {
	Name string            `yaml:"name"`
	ID   string            `yaml:"id"`
	If   string            `yaml:"if"`
	Run  string            `yaml:"run"`
	Uses string            `yaml:"uses"`
	Env  map[string]string `yaml:"env"`
}

type compositeAction struct {
	Runs struct {
		Steps []compositeStep `yaml:"steps"`
	} `yaml:"runs"`
}

// boundaryHarness executes the tracked composite steps in a sandbox.
type boundaryHarness struct {
	t       *testing.T
	steps   []compositeStep
	work    string // sandbox working dir (also HOME)
	fakeBin string // stub/hostile executables, first on PATH
	local   string // stand-in for /usr/local/bin, second on PATH
	release string // local release fixture the stubbed gh serves
	record  string // append-only probe record
	outputs map[string]string
	path    string // the modeled runner's PATH chain
	pathPub string // the GITHUB_PATH file
	outFile string // the GITHUB_OUTPUT file
	baseEnv []string
	inputs  map[string]string
	// pinnedInstallFails models a cosign-installer step that ran and produced
	// nothing: when set, the modeled install at the cosign step installs no
	// verifier at all.
	pinnedInstallFails bool
}

func newBoundaryHarness(t *testing.T, source string) *boundaryHarness {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok, "runtime.Caller failed")
	root := filepath.Join(filepath.Dir(file), "..", "..")

	raw, err := os.ReadFile(filepath.Join(root, ".github", "actions", "setup-cli", "action.yaml"))
	require.NoError(t, err, "canonical composite action missing")
	var action compositeAction
	require.NoError(t, yaml.Unmarshal(raw, &action))
	require.NotEmpty(t, action.Runs.Steps, "composite steps missing")

	work := t.TempDir()
	h := &boundaryHarness{
		t:       t,
		steps:   action.Runs.Steps,
		work:    work,
		fakeBin: filepath.Join(work, "fakebin"),
		local:   filepath.Join(work, "usrlocal"),
		release: filepath.Join(work, "release"),
		record:  filepath.Join(work, "record"),
		outputs: map[string]string{},
		pathPub: filepath.Join(work, "path"),
		outFile: filepath.Join(work, "output"),
		inputs: map[string]string{
			"inputs.source":  source,
			"inputs.version": "latest",
			"inputs.token":   "local",
		},
		path: filepath.Join(work, "fakebin") + string(os.PathListSeparator) +
			filepath.Join(work, "usrlocal") + string(os.PathListSeparator) +
			"/usr/bin" + string(os.PathListSeparator) + "/bin" + string(os.PathListSeparator) +
			"/usr/sbin" + string(os.PathListSeparator) + "/sbin",
	}
	for _, d := range []string{h.fakeBin, h.local, h.release} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	require.NoError(t, os.WriteFile(h.record, nil, 0o644))

	// Hostile ambient PATH cosign: earlier than anything the composite
	// installs, it must never be the verifier (or even run). Default leg
	// flips its exit code to 0: the DEFAULT installer keeps the historical
	// tolerance for an ambient verifier, only the custom install refuses.
	h.writeFake(filepath.Join(h.fakeBin, "cosign"),
		"echo path-cosign \"$@\" >> \"$REC\"; exit ${PATH_RC:-77}\n")
	h.writeFake(filepath.Join(h.fakeBin, "uname"),
		"case $1 in -s) echo Linux;; -m) echo x86_64;; esac\n")
	h.writeFake(filepath.Join(h.fakeBin, "gh"), fmt.Sprintf(`echo "gh $*" >> "$REC"
if [ "$1" != "release" ]; then exit 51; fi
cmd=$2; shift 2
[ "$cmd" = "list" ] || shift
repo=""; p=""; dst=""
while [ $# -gt 0 ]; do
  case $1 in -R) repo=$2; shift;; -p) p=$2; shift;; -D) dst=$2; shift;; esac
  shift
done
[ "$repo" = "%s" ] || exit 52
if [ "$cmd" = "list" ]; then echo v1.2.3; exit 0; fi
case "$p" in
  checksums.txt.bundle) cp "%s/checksums.txt.bundle" "$dst/";;
  checksums.txt) cp "%s/checksums.txt" "$dst/";;
  *) cp "%s/cascade_1.2.3_linux_amd64.tar.gz" "$dst/";;
esac
`, source, h.release, h.release, h.release))

	// The pinned verifier the modeled cosign-installer installs. A scenario
	// can make it reject (PIN_RC) to model a failed signature gate. It also
	// records whether it was reached through the COSIGN_BIN seam (bound) or
	// through ordinary PATH resolution (unset), so a test can tell the seam
	// binding the custom install requires from the default install's
	// historical PATH tolerance.
	h.writeFake(filepath.Join(work, "pinned"),
		"[ -n \"${COSIGN_BIN:-}\" ] && s=bound || s=unset\necho pinned-cosign \"seam=$s\" \"$@\" >> \"$REC\"; exit ${PIN_RC:-0}\n")

	if source != boundaryUpstreamSource {
		// A preinstalled cascade must never satisfy a custom source: a
		// hostile earlier binary any PATH resolution would hit.
		h.writeFake(filepath.Join(h.fakeBin, "cascade"),
			"echo EARLIER >> \"$REC\"; exit 71\n")
	}

	// Base environment: everything except the variables the modeled runner
	// owns (PATH, HOME, the GITHUB_* file-command paths), then the runner
	// values. A hostile COSIGN_BIN, when a scenario wants one, is appended
	// by the scenario itself.
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		case "PATH", "HOME", "COSIGN_BIN", "GITHUB_OUTPUT", "GITHUB_PATH", "GITHUB_ENV", "PIN_RC", "PATH_RC":
			continue
		}
		h.baseEnv = append(h.baseEnv, kv)
	}
	h.baseEnv = append(h.baseEnv,
		"HOME="+work,
		"TMPDIR="+work,
		"RUNNER_TEMP="+work,
		"GITHUB_OUTPUT="+h.outFile,
		"GITHUB_PATH="+h.pathPub,
		"GITHUB_ENV="+filepath.Join(work, "env"),
		"GITHUB_ACTION_PATH="+filepath.Join(root, ".github", "actions", "setup-cli"),
		"GITHUB_ACTION_REPOSITORY="+source,
		"SOURCE_EXPECT="+source,
		"REC="+h.record,
		"CASCADE_GH_MAX_ATTEMPTS=1",
		"CASCADE_GH_RETRY_BASE_SLEEP=0",
		"PATH="+h.pathChain(),
	)

	h.writeReleaseFixture()
	return h
}

func (h *boundaryHarness) pathChain() string {
	// Standard runner PATH segments instead of the inherited user PATH: a
	// dev machine may carry a cascade or cosign binary the modeled runner
	// would never see.
	return h.fakeBin + string(os.PathListSeparator) + h.local + string(os.PathListSeparator) +
		"/usr/bin" + string(os.PathListSeparator) + "/bin" + string(os.PathListSeparator) +
		"/usr/sbin" + string(os.PathListSeparator) + "/sbin"
}

func (h *boundaryHarness) writeFake(path, body string) {
	h.t.Helper()
	require.NoError(h.t, os.WriteFile(path, []byte("#!/bin/bash\nset -eu\n"+body), 0o755))
}

// writeReleaseFixture builds the local release the stubbed gh serves: a
// tarball carrying a probeable cascade fake, its checksums.txt, and a
// placeholder signature bundle — no network, no real signature.
func (h *boundaryHarness) writeReleaseFixture() {
	h.t.Helper()
	cascade := "#!/bin/bash\necho \"probe $0 $*\" >> \"$REC\"\necho v1.2.3\n"
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	require.NoError(h.t, tw.WriteHeader(&tar.Header{Name: "cascade", Mode: 0o755, Size: int64(len(cascade))}))
	_, err := io.WriteString(tw, cascade)
	require.NoError(h.t, err)
	require.NoError(h.t, tw.Close())
	require.NoError(h.t, gz.Close())

	archive := filepath.Join(h.release, "cascade_1.2.3_linux_amd64.tar.gz")
	require.NoError(h.t, os.WriteFile(archive, buf.Bytes(), 0o644))
	digest := fmt.Sprintf("%x", sha256.Sum256(buf.Bytes()))
	require.NoError(h.t, os.WriteFile(filepath.Join(h.release, "checksums.txt"),
		[]byte(digest+"  cascade_1.2.3_linux_amd64.tar.gz\n"), 0o644))
	require.NoError(h.t, os.WriteFile(filepath.Join(h.release, "checksums.txt.bundle"), nil, 0o644))
}

// pinnedVerifier is the sandbox path of the pinned cosign fake.
func (h *boundaryHarness) pinnedVerifier() string { return filepath.Join(h.work, "pinned") }

// modelCosignInstaller stands in for the pinned sigstore/cosign-installer
// action: its observable contract is to install the checksum-gated verifier
// into $HOME/.cosign and prepend that directory to PATH. There is no preseed:
// the harness calls this AT the cosign-installer step, only when that step's
// own condition enables it — so a composite that stops installing the
// verifier feels the absence, and a preinstalled model can never mask it.
func (h *boundaryHarness) modelCosignInstaller() {
	h.t.Helper()
	dir := filepath.Join(h.work, ".cosign")
	_, statErr := os.Stat(dir)
	require.True(h.t, os.IsNotExist(statErr),
		"the modeled install dir must not be preseeded before the installer runs")
	require.NoError(h.t, os.MkdirAll(dir, 0o755))
	raw, err := os.ReadFile(h.pinnedVerifier())
	require.NoError(h.t, err)
	require.NoError(h.t, os.WriteFile(filepath.Join(dir, "cosign"), raw, 0o755))
	h.path = dir + ":" + h.pathChain()
}

// failPinnedInstall models a cosign-installer step that ran and produced
// nothing (its download failed): nothing installs into $HOME/.cosign. The
// ambient cosign is removed too, so nothing on PATH provides a verifier.
func (h *boundaryHarness) failPinnedInstall() {
	h.pinnedInstallFails = true
	require.NoError(h.t, os.Remove(filepath.Join(h.fakeBin, "cosign")))
}

// hostileInherited models a COSIGN_BIN inherited from the calling workflow.
func (h *boundaryHarness) hostileInherited() {
	h.t.Helper()
	ambient := filepath.Join(h.work, "ambient")
	h.writeFake(ambient, "echo ambient \"$@\" >> \"$REC\"; exit 79\n")
	h.baseEnv = append(h.baseEnv, "COSIGN_BIN="+ambient)
}

// withEnv adds a scenario variable (PIN_RC, PATH_RC, ...).
func (h *boundaryHarness) withEnv(kv ...string) {
	h.t.Helper()
	h.baseEnv = append(h.baseEnv, kv...)
}

func (h *boundaryHarness) evalIf(cond string) bool {
	h.t.Helper()
	cond = strings.TrimSpace(cond)
	switch cond {
	case "":
		return true
	case "steps.check.outputs.installed != 'true'":
		return h.outputs["installed"] != "true"
	case "steps.cache.outputs.cache-hit != 'true'":
		return true // actions/cache is modeled as an always-miss
	case "steps.check.outputs.installed != 'true' && steps.cache.outputs.cache-hit != 'true'":
		return h.outputs["installed"] != "true"
	case "steps.check.outputs.installed != 'true' && steps.cache.outputs.cache-hit != 'true' && steps.source.outputs.custom != 'true'":
		// A mutant that excludes a custom source from the cosign install must
		// flow through the harness like any condition, so its failure surfaces
		// at the install step (no verifier to bind) instead of as an unmodeled
		// condition: the discrimination has to be behavioral.
		return h.outputs["installed"] != "true" && h.outputs["custom"] != "true"
	case "steps.source.outputs.custom == 'true'":
		return h.outputs["custom"] == "true"
	case "steps.source.outputs.custom != 'true'":
		return h.outputs["custom"] != "true"
	case "steps.check.outputs.installed != 'true' && steps.source.outputs.custom != 'true'":
		return h.outputs["installed"] != "true" && h.outputs["custom"] != "true"
	case "steps.source.outputs.custom == 'true' && steps.verify.outputs.verified-path != ''":
		return h.outputs["custom"] == "true" && h.outputs["verified-path"] != ""
	default:
		h.t.Fatalf("unmodeled composite step condition %q: extend the boundary harness", cond)
		return false
	}
}

var boundaryExpr = regexp.MustCompile(`\$\{\{([^}]+)\}\}`)

func (h *boundaryHarness) resolve(s string) string {
	return boundaryExpr.ReplaceAllStringFunc(s, func(m string) string {
		token := strings.TrimSpace(m[3 : len(m)-3])
		if v, ok := h.inputs[token]; ok {
			return v
		}
		if strings.HasPrefix(token, "steps.") {
			rest := strings.TrimPrefix(token, "steps.")
			_, key, found := strings.Cut(rest, ".outputs.")
			if !found {
				h.t.Fatalf("unmodeled step expression %q", token)
			}
			return h.outputs[key]
		}
		h.t.Fatalf("unmodeled composite expression %q", token)
		return ""
	})
}

// run executes the step chain in order and returns the failing step's exit
// code and name (0, "" when the whole composite succeeds).
func (h *boundaryHarness) run() (int, string) {
	h.t.Helper()
	for _, step := range h.steps {
		if !h.evalIf(h.resolve(step.If)) {
			continue
		}
		switch {
		case strings.HasPrefix(step.Uses, "sigstore/cosign-installer@"):
			// Modeled AT this step, never preinstalled: the pinned verifier
			// exists only when this step's own condition enables the install
			// and the install succeeds. A mutant that disables the step (for
			// example, excluding a custom source) leaves no verifier to find,
			// which the composite must feel rather than paper over.
			if !h.evalIf(h.resolve(step.If)) {
				continue
			}
			if !h.pinnedInstallFails {
				h.modelCosignInstaller()
			}
			continue
		case strings.HasPrefix(step.Uses, "actions/cache@"):
			continue // always-miss model
		case step.Uses != "":
			h.t.Fatalf("unmodeled composite uses %q: extend the boundary harness", step.Uses)
		}
		if rc, name := h.runStep(step); rc != 0 {
			return rc, name
		}
	}
	return 0, ""
}

func (h *boundaryHarness) runStep(step compositeStep) (int, string) {
	h.t.Helper()
	body := h.resolve(step.Run)
	// The composite's install destinations are sandboxed: the default
	// /usr/local/bin maps to the harness local dir, the custom
	// /opt/cascade-<slug> prefix into the sandbox. Nothing else is rewritten.
	body = strings.ReplaceAll(body, "/usr/local/bin", h.local)
	body = strings.ReplaceAll(body, "/opt/cascade-", filepath.Join(h.work, "cascade-"))

	script := filepath.Join(h.work, "step.sh")
	require.NoError(h.t, os.WriteFile(script, []byte(body), 0o644))

	env := append([]string{}, h.baseEnv...)
	for k, v := range step.Env {
		env = append(env, k+"="+h.resolve(v))
	}
	env = append(env, "PATH="+h.path)

	if err := os.Remove(h.outFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		require.NoError(h.t, err)
	}
	cmd := exec.Command("bash", "--noprofile", "--norc", "-eo", "pipefail", script)
	cmd.Dir = h.work
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	h.t.Logf("step %q: %v\n%s", step.Name, err, out)
	h.adoptOutputs()
	if err != nil {
		return cmd.ProcessState.ExitCode(), step.Name
	}
	return 0, step.Name
}

// adoptOutputs reads the GITHUB_OUTPUT file command protocol the way the
// runner does, and propagates a GITHUB_PATH publication onto the modeled
// runner PATH so later steps resolve through it.
func (h *boundaryHarness) adoptOutputs() {
	h.t.Helper()
	raw, err := os.ReadFile(h.outFile)
	if err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimRight(line, "\r")
			if line == "" || strings.Contains(line, "<<") {
				continue
			}
			if k, v, ok := strings.Cut(line, "="); ok {
				h.outputs[k] = v
			}
		}
	}
	if pub, err := os.ReadFile(h.pathPub); err == nil && len(pub) > 0 {
		h.path = strings.TrimSpace(string(pub)) + ":" + h.path
	}
}

func (h *boundaryHarness) recorded() string {
	h.t.Helper()
	raw, err := os.ReadFile(h.record)
	require.NoError(h.t, err)
	return string(raw)
}

// pathPublished reports whether the composite published its install directory
// on PATH (the GITHUB_PATH file exists and is non-empty).
func (h *boundaryHarness) pathPublished() bool {
	pub, err := os.ReadFile(h.pathPub)
	return err == nil && len(bytes.TrimSpace(pub)) > 0
}

func TestSetupCLIComposite_VerifierHandoff(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the composite is a POSIX shell chain; not exercised on windows")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}

	t.Run("pinned verifier wins over hostile ambient and inherited verifiers", func(t *testing.T) {
		t.Parallel()
		h := newBoundaryHarness(t, boundaryCustomSource)
		h.hostileInherited()

		rc, failed := h.run()
		require.Zero(t, rc, "custom-source composite must succeed: failed step %q", failed)

		rec := h.recorded()
		require.Contains(t, rec, "pinned-cosign seam=bound",
			"the signature gate must run the verifier this composite installed, bound through the COSIGN_BIN seam")
		require.NotContains(t, rec, "path-cosign",
			"the hostile ambient PATH cosign must never run")
		require.NotContains(t, rec, "ambient",
			"the hostile inherited COSIGN_BIN must never run")
		require.NotContains(t, rec, "EARLIER",
			"a preinstalled cascade must never satisfy a custom source")
		require.True(t, h.pathPublished(),
			"the verified custom install must be published on PATH after the probe")
		require.Equal(t, "v1.2.3", h.outputs["version"],
			"the version probe must resolve the verified custom install")
		require.Contains(t, h.outputs["verified-path"], filepath.Join(h.work, "cascade-acme-cascade"),
			"the verified install must live in the custom distribution's isolated directory")
	})

	t.Run("refusing verifier publishes no PATH", func(t *testing.T) {
		t.Parallel()
		h := newBoundaryHarness(t, boundaryCustomSource)
		h.hostileInherited()
		h.withEnv("PIN_RC=60") // the modeled pinned verifier rejects

		rc, failed := h.run()
		require.NotZero(t, rc, "a rejecting verifier must fail the composite")
		require.Equal(t, "Download, verify, and install CLI", failed,
			"the refusal must surface at the install step, not be skipped past")

		// Nothing was installed or verified, so nothing may be published.
		require.False(t, h.pathPublished(),
			"a refused install must not publish its directory on PATH")
		require.Contains(t, h.recorded(), "pinned-cosign",
			"the refusal must come from the pinned verifier this composite installed")
	})

	t.Run("missing pinned install refuses and publishes no PATH", func(t *testing.T) {
		t.Parallel()
		h := newBoundaryHarness(t, boundaryCustomSource)
		h.hostileInherited() // a hostile inherited value is no substitute
		h.failPinnedInstall()

		rc, failed := h.run()
		require.NotZero(t, rc, "a missing pinned verifier must fail the composite")
		require.Equal(t, "Download, verify, and install CLI", failed)
		require.False(t, h.pathPublished(),
			"a refused install must not publish its directory on PATH")
	})

	t.Run("default source installs through the historical path", func(t *testing.T) {
		t.Parallel()
		// The default distribution keeps its historical tolerance: install.sh
		// verifies with whatever verifier ordinary PATH resolution offers —
		// here the one the composite's cosign step installed, reached with no
		// COSIGN_BIN seam at all — and the publish step is custom-only, so the
		// default install must not touch GITHUB_PATH.
		h := newBoundaryHarness(t, boundaryUpstreamSource)

		rc, failed := h.run()
		require.Zero(t, rc, "default-source composite must succeed: failed step %q", failed)
		require.Equal(t, "v1.2.3", h.outputs["version"])
		require.False(t, h.pathPublished(),
			"the default install resolves through /usr/local/bin and must not publish a custom dir")
		require.Contains(t, h.recorded(), "pinned-cosign seam=unset",
			"the default installer keeps its historical PATH tolerance: the verifier runs without the COSIGN_BIN seam")
	})
}
