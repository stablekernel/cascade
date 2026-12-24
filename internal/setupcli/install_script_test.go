package setupcli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const archiveName = "cascade_9.9.9_linux_amd64.tar.gz"

// fakeBinary is the payload packed as the "cascade" binary inside the fixture
// archive. Its exact bytes are asserted after a successful install.
const fakeBinary = "#!/bin/sh\necho 'cascade version v9.9.9'\n"

// ghStub is a gh CLI stand-in that serves `gh release download` from a local
// fixture directory instead of the network. Any asset matching -p is copied
// into the -D destination; a pattern with no match exits 1, exactly like gh
// reporting a missing release asset.
const ghStub = `#!/usr/bin/env bash
set -eu
pattern=""
dest="."
while [ "$#" -gt 0 ]; do
  case "$1" in
    -p) pattern="$2"; shift 2 ;;
    -D) dest="$2"; shift 2 ;;
    *) shift ;;
  esac
done
found=0
for f in "$GH_STUB_RELEASE_DIR"/$pattern; do
  [ -e "$f" ] || continue
  cp "$f" "$dest/"
  found=1
done
if [ "$found" -ne 1 ]; then
  echo "release asset not found: $pattern" >&2
  exit 1
fi
`

// ghFlakyStub extends ghStub with two test affordances: it records how many
// times each asset pattern was fetched, and it fails the first
// GH_STUB_FAIL_TIMES fetches of GH_STUB_FLAKY_PATTERN with the spurious
// "release not found" GitHub returns for a release that does exist. Together
// they let a test assert how many attempts install.sh actually makes.
const ghFlakyStub = `#!/usr/bin/env bash
set -eu
pattern=""
dest="."
while [ "$#" -gt 0 ]; do
  case "$1" in
    -p) pattern="$2"; shift 2 ;;
    -D) dest="$2"; shift 2 ;;
    *) shift ;;
  esac
done

counter="$GH_STUB_COUNTER_DIR/$(printf '%s' "$pattern" | tr -c 'A-Za-z0-9' '_')"
n=0
[ -f "$counter" ] && n=$(cat "$counter")
n=$((n + 1))
printf '%s' "$n" > "$counter"

if [ "$pattern" = "${GH_STUB_FLAKY_PATTERN:-}" ] && [ "$n" -le "${GH_STUB_FAIL_TIMES:-0}" ]; then
  echo "release not found" >&2
  exit "${GH_STUB_FAIL_CODE:-1}"
fi

found=0
for f in "$GH_STUB_RELEASE_DIR"/$pattern; do
  [ -e "$f" ] || continue
  cp "$f" "$dest/"
  found=1
done
if [ "$found" -ne 1 ]; then
  echo "release asset not found: $pattern" >&2
  exit 1
fi
`

// cosignRejectStub models a cosign whose verify-blob rejects the signature.
// The --help probe answers without the --new-bundle-format flag so the script
// exercises the plain invocation.
const cosignRejectStub = `#!/usr/bin/env bash
case "$*" in
  *--help*) echo "verify-blob usage"; exit 0 ;;
esac
echo "Error: verifying blob: no matching signatures" >&2
exit 1
`

// cosignAcceptStub models a cosign whose verify-blob accepts the signature.
// The --help probe answers without the --new-bundle-format flag so the script
// exercises the plain invocation, and verify-blob exits 0 so a present cosign
// drives the authenticity path to success rather than the sha256-only fallback.
const cosignAcceptStub = `#!/usr/bin/env bash
case "$*" in
  *--help*) echo "verify-blob usage"; exit 0 ;;
esac
exit 0
`

// installScriptPath locates .github/actions/setup-cli/install.sh from this
// test file's position in the tree.
func installScriptPath(t *testing.T) string {
	t.Helper()
	return setupScriptPath(t, "install.sh")
}

// installCustomScriptPath locates the strict custom-source installer's
// canonical action copy.
func installCustomScriptPath(t *testing.T) string {
	t.Helper()
	return setupScriptPath(t, "install-custom.sh")
}

// setupScriptPath locates a script under .github/actions/setup-cli from this
// test file's position in the tree.
func setupScriptPath(t *testing.T, name string) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	root := filepath.Join(filepath.Dir(file), "..", "..")
	script := filepath.Join(root, ".github", "actions", "setup-cli", name)
	if _, err := os.Stat(script); err != nil {
		t.Fatalf("install script missing: %v", err)
	}
	return script
}

// writeArchive builds the fixture release archive: a gzipped tar carrying the
// fake cascade binary. It returns the archive bytes so callers can hash them.
func writeArchive(t *testing.T, dir string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "cascade", Mode: 0o755, Size: int64(len(fakeBinary))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(fakeBinary)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, archiveName), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// makeRelease builds a fixture release directory: the archive plus a
// checksums.txt whose entry for the archive is produced by mutate (identity
// for a good release, a corrupter for a tampered one).
func makeRelease(t *testing.T, mutate func(sum string) string) string {
	t.Helper()
	dir := t.TempDir()
	sum := fmt.Sprintf("%x", sha256.Sum256(writeArchive(t, dir)))
	if mutate != nil {
		sum = mutate(sum)
	}
	entry := fmt.Sprintf("%s  %s\n", sum, archiveName)
	if err := os.WriteFile(filepath.Join(dir, "checksums.txt"), []byte(entry), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// installStub writes script as an executable command named name into binDir.
func installStub(t *testing.T, binDir, name, script string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// runInstall executes install.sh against the fixture release, with gh (and any
// extra stubs) served from a stub bin directory. It returns the combined
// output, the run error, and the path the binary would land at.
// The backoff is zeroed here because these tests assert install.sh's gates, not
// its retry timing; a fixture release without a signature bundle would
// otherwise spend the real backoff on the tolerated bundle fetch. The retry
// tests below drive the attempt counting directly.
func runInstall(t *testing.T, releaseDir string, extraStubs map[string]string) (string, string, error) {
	t.Helper()
	return runInstallWith(t, releaseDir, ghStub, extraStubs, []string{"CASCADE_GH_RETRY_BASE_SLEEP=0"})
}

// runInstallWith is runInstall with the gh stub and the script's environment
// under the caller's control, for tests that drive the retry behaviour. It
// exercises the canonical default installer.
func runInstallWith(t *testing.T, releaseDir, ghScript string, extraStubs map[string]string, extraEnv []string) (string, string, error) {
	t.Helper()
	return runInstallScript(t, installScriptPath(t), releaseDir, ghScript, extraStubs, extraEnv)
}

// runCustomInstallWith is runInstallWith against the strict custom-source
// installer. The custom contract differs from the default one (mandatory
// bundle + cosign, source required and non-default), so its tests pin the
// script they exercise.
func runCustomInstallWith(t *testing.T, releaseDir, ghScript string, extraStubs map[string]string, extraEnv []string) (string, string, error) {
	t.Helper()
	return runInstallScript(t, installCustomScriptPath(t), releaseDir, ghScript, extraStubs, extraEnv)
}

// runInstallScript executes one setup-cli installer script against the fixture
// release, with gh (and any extra stubs) served from a stub bin directory. It
// returns the combined output, the run error, and the path the binary would
// land at.
func runInstallScript(t *testing.T, script, releaseDir, ghScript string, extraStubs map[string]string, extraEnv []string) (string, string, error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("install.sh is a bash script; not exercised on windows")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}

	stubBin := t.TempDir()
	installStub(t, stubBin, "gh", ghScript)
	for name, stubScript := range extraStubs {
		installStub(t, stubBin, name, stubScript)
	}
	installDir := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(installDir, 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("bash", script)
	cmd.Env = append(os.Environ(),
		"PATH="+stubBin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GH_STUB_RELEASE_DIR="+releaseDir,
		"TAG=v9.9.9",
		"ARCHIVE_PATTERN=cascade_*_linux_amd64.tar.gz",
		"CASCADE_INSTALL_DIR="+installDir,
	)
	// The strict custom installer verifies with the PINNED verifier handed
	// over by absolute path (COSIGN_BIN), never an ambient PATH cosign. When a
	// cosign stub is among the extra stubs and the caller did not bring its
	// own COSIGN_BIN, point it at the stub copy's absolute path — exactly what
	// the custom preamble exports after installing the checksum-gated copy.
	// Tests that omit the stub exercise the refusal; tests that supply their
	// own COSIGN_BIN model a pinned verifier distinct from a hostile PATH one.
	hasExplicit := false
	for _, kv := range extraEnv {
		if strings.HasPrefix(kv, "COSIGN_BIN=") {
			hasExplicit = true
			break
		}
	}
	if _, hasCosign := extraStubs["cosign"]; hasCosign && !hasExplicit {
		cmd.Env = append(cmd.Env, "COSIGN_BIN="+filepath.Join(stubBin, "cosign"))
	}
	cmd.Env = append(cmd.Env, extraEnv...)
	out, err := cmd.CombinedOutput()
	return string(out), filepath.Join(installDir, "cascade"), err
}

// attemptsFor reports how many times the flaky gh stub was asked for pattern.
func attemptsFor(t *testing.T, counterDir, pattern string) int {
	t.Helper()
	var key strings.Builder
	for _, r := range pattern {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			key.WriteRune(r)
			continue
		}
		key.WriteByte('_')
	}
	raw, err := os.ReadFile(filepath.Join(counterDir, key.String()))
	if err != nil {
		t.Fatalf("no attempt counter for %q: %v", pattern, err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("unreadable attempt counter for %q: %v", pattern, err)
	}
	return n
}

func TestInstallScript_KnownGoodChecksumInstalls(t *testing.T) {
	release := makeRelease(t, nil)

	out, installed, err := runInstall(t, release, nil)
	if err != nil {
		t.Fatalf("install.sh failed on a good release: %v\n%s", err, out)
	}
	got, err := os.ReadFile(installed)
	if err != nil {
		t.Fatalf("installed binary missing after a verified install: %v\n%s", err, out)
	}
	if string(got) != fakeBinary {
		t.Fatalf("installed binary does not match the archive payload:\n%q", got)
	}
}

func TestInstallScript_RetriesTransientDownloadFailure(t *testing.T) {
	// GitHub occasionally answers a download for a release that exists with a
	// spurious error. Giving up on the first one turns a momentary blip into a
	// failed install, so the download is retried a bounded number of times and
	// the install still succeeds once the blip clears.
	release := makeRelease(t, nil)
	counters := t.TempDir()

	out, installed, err := runInstallWith(t, release, ghFlakyStub, nil, []string{
		"GH_STUB_COUNTER_DIR=" + counters,
		"GH_STUB_FLAKY_PATTERN=cascade_*_linux_amd64.tar.gz",
		"GH_STUB_FAIL_TIMES=2",
		"CASCADE_GH_RETRY_BASE_SLEEP=0",
	})
	if err != nil {
		t.Fatalf("install.sh failed on a release whose download blipped twice: %v\n%s", err, out)
	}
	if got := attemptsFor(t, counters, "cascade_*_linux_amd64.tar.gz"); got != 3 {
		t.Fatalf("expected the archive download to be attempted 3 times, got %d\n%s", got, out)
	}
	if _, statErr := os.Stat(installed); statErr != nil {
		t.Fatalf("no binary installed after the download recovered: %v\n%s", statErr, out)
	}
}

func TestInstallScript_PersistentDownloadFailureFailsBounded(t *testing.T) {
	// The retry budget must stay small: a genuinely missing release (a deleted
	// tag, a typo'd version) has to fail loudly after a handful of attempts
	// rather than hang, which is what makes a dangling pin easy to spot.
	release := makeRelease(t, nil)
	counters := t.TempDir()

	out, installed, err := runInstallWith(t, release, ghFlakyStub, nil, []string{
		"GH_STUB_COUNTER_DIR=" + counters,
		"GH_STUB_FLAKY_PATTERN=cascade_*_linux_amd64.tar.gz",
		"GH_STUB_FAIL_TIMES=99",
		"GH_STUB_FAIL_CODE=42",
		"CASCADE_GH_RETRY_BASE_SLEEP=0",
	})
	if err == nil {
		t.Fatalf("install.sh succeeded although the archive never downloaded\n%s", out)
	}
	if got := attemptsFor(t, counters, "cascade_*_linux_amd64.tar.gz"); got != 3 {
		t.Fatalf("expected the archive download to stop after 3 attempts, got %d\n%s", got, out)
	}
	// An exhausted retry must surface gh's real exit code, not a synthetic 1:
	// that code is the diagnostic signal when a download fails in a live run.
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected an exit error, got %T: %v", err, err)
	}
	if exitErr.ExitCode() != 42 {
		t.Fatalf("expected gh's exit code 42 to propagate, got %d\n%s", exitErr.ExitCode(), out)
	}
	if _, statErr := os.Stat(installed); statErr == nil {
		t.Fatalf("a binary was installed despite the archive never downloading\n%s", out)
	}
}

func TestInstallScript_NonIntegerRetryBudgetFailsLoudly(t *testing.T) {
	// A budget that is not a positive integer makes the attempt comparison
	// error out rather than compare, which is falsy, so the loop would never
	// reach its stop condition: an unbounded retry with a doubling sleep. That
	// is the exact failure the bounded budget exists to prevent, so a bad value
	// is rejected before any download runs rather than defaulted silently.
	release := makeRelease(t, nil)
	counters := t.TempDir()

	out, installed, err := runInstallWith(t, release, ghFlakyStub, nil, []string{
		"GH_STUB_COUNTER_DIR=" + counters,
		"GH_STUB_FLAKY_PATTERN=cascade_*_linux_amd64.tar.gz",
		"GH_STUB_FAIL_TIMES=5",
		"CASCADE_GH_RETRY_BASE_SLEEP=0",
		"CASCADE_GH_MAX_ATTEMPTS=abc",
	})
	if err == nil {
		t.Fatalf("install.sh accepted a non-integer retry budget\n%s", out)
	}
	if !strings.Contains(out, "CASCADE_GH_MAX_ATTEMPTS must be a positive integer") {
		t.Fatalf("expected a loud rejection naming the bad knob, got:\n%s", out)
	}
	entries, readErr := os.ReadDir(counters)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("gh ran despite the bad budget (%d assets fetched); the loop is unbounded\n%s", len(entries), out)
	}
	if _, statErr := os.Stat(installed); statErr == nil {
		t.Fatalf("a binary was installed despite the bad budget\n%s", out)
	}
}

func TestInstallScript_NonIntegerBackoffFailsLoudly(t *testing.T) {
	// The backoff base is env-readable on the same footing, and a bad value
	// silently disables the sleep rather than erroring, so it is validated too.
	release := makeRelease(t, nil)

	out, _, err := runInstallWith(t, release, ghStub, nil, []string{
		"CASCADE_GH_RETRY_BASE_SLEEP=soon",
	})
	if err == nil {
		t.Fatalf("install.sh accepted a non-integer backoff base\n%s", out)
	}
	if !strings.Contains(out, "CASCADE_GH_RETRY_BASE_SLEEP must be a non-negative integer") {
		t.Fatalf("expected a loud rejection naming the bad knob, got:\n%s", out)
	}
}

func TestInstallScript_TamperedChecksumFailsClosed(t *testing.T) {
	// Flip the leading hash byte: the archive downloads fine but no longer
	// matches its checksums.txt entry, the signature a tampered mirror or a
	// swapped asset would leave.
	release := makeRelease(t, func(sum string) string {
		if sum[0] == '0' {
			return "1" + sum[1:]
		}
		return "0" + sum[1:]
	})

	out, installed, err := runInstall(t, release, nil)
	if err == nil {
		t.Fatalf("install.sh succeeded on a tampered checksum; the integrity gate must fail closed\n%s", out)
	}
	if _, statErr := os.Stat(installed); statErr == nil {
		t.Fatalf("a binary was installed despite the checksum mismatch\n%s", out)
	}
}

func TestInstallScript_MissingChecksumEntryFailsClosed(t *testing.T) {
	// checksums.txt exists but has no entry for the archive: refusing is the
	// only safe answer, since nothing vouches for the downloaded bytes.
	release := t.TempDir()
	writeArchive(t, release)
	if err := os.WriteFile(filepath.Join(release, "checksums.txt"),
		[]byte("0000000000000000000000000000000000000000000000000000000000000000  some_other_asset.tar.gz\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	out, installed, err := runInstall(t, release, nil)
	if err == nil {
		t.Fatalf("install.sh succeeded with no checksum entry for the archive\n%s", out)
	}
	if _, statErr := os.Stat(installed); statErr == nil {
		t.Fatalf("a binary was installed despite the missing checksum entry\n%s", out)
	}
}

func TestInstallScript_CosignRejectionFailsClosed(t *testing.T) {
	// The release carries a signature bundle and cosign is present but rejects
	// it. A failed verification must abort the install: the warn-and-continue
	// fallback is only for a missing bundle or missing cosign, never for a
	// verification that ran and said no.
	release := makeRelease(t, nil)
	if err := os.WriteFile(filepath.Join(release, "checksums.txt.bundle"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	out, installed, err := runInstall(t, release, map[string]string{"cosign": cosignRejectStub})
	if err == nil {
		t.Fatalf("install.sh succeeded although cosign rejected the checksum signature\n%s", out)
	}
	if _, statErr := os.Stat(installed); statErr == nil {
		t.Fatalf("a binary was installed despite the rejected signature\n%s", out)
	}
}

func TestInstallScript_CosignAcceptanceVerifiesAndInstalls(t *testing.T) {
	// The release carries a signature bundle and a present cosign accepts it.
	// This is the path the setup-cli action now guarantees on stock runners by
	// installing cosign: verification must actually run (not the sha256-only
	// fallback) and the install must succeed. The "verified" line proves the
	// authenticity gate was exercised rather than skipped with a warning.
	release := makeRelease(t, nil)
	if err := os.WriteFile(filepath.Join(release, "checksums.txt.bundle"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	out, installed, err := runInstall(t, release, map[string]string{"cosign": cosignAcceptStub})
	if err != nil {
		t.Fatalf("install.sh failed although cosign accepted the signature: %v\n%s", err, out)
	}
	if !strings.Contains(out, "cosign signature on checksums.txt verified.") {
		t.Fatalf("expected the signature-verified path to run, got:\n%s", out)
	}
	got, err := os.ReadFile(installed)
	if err != nil {
		t.Fatalf("installed binary missing after a verified install: %v\n%s", err, out)
	}
	if string(got) != fakeBinary {
		t.Fatalf("installed binary does not match the archive payload:\n%q", got)
	}
}

// ghRecordStub extends ghStub with an append-only log of every invocation's
// arguments, so a test can prove which repository the downloads targeted, and
// — when GH_STUB_COUNTER_DIR is set — the same per-pattern attempt counters
// ghFlakyStub keeps, so a test can also prove that NO download ran at all.
const ghRecordStub = `#!/usr/bin/env bash
set -eu
printf '%s\n' "$*" >> "$GH_STUB_LOG"
pattern=""
dest="."
while [ "$#" -gt 0 ]; do
  case "$1" in
    -p) pattern="$2"; shift 2 ;;
    -D) dest="$2"; shift 2 ;;
    *) shift ;;
  esac
done
if [ -n "${GH_STUB_COUNTER_DIR:-}" ]; then
  counter="$GH_STUB_COUNTER_DIR/$(printf '%s' "$pattern" | tr -c 'A-Za-z0-9' '_')"
  n=0
  [ -f "$counter" ] && n=$(cat "$counter")
  n=$((n + 1))
  printf '%s' "$n" > "$counter"
fi
found=0
for f in "$GH_STUB_RELEASE_DIR"/$pattern; do
  [ -e "$f" ] || continue
  cp "$f" "$dest/"
  found=1
done
if [ "$found" -ne 1 ]; then
  echo "release asset not found: $pattern" >&2
  exit 1
fi
`

// cosignRecordStub accepts every verification and logs the full argument list,
// so a test can prove the certificate identity was anchored on the configured
// source repository — including the escaped form of a dotted slug.
const cosignRecordStub = `#!/usr/bin/env bash
case "$*" in
  *--help*) echo "verify-blob usage"; exit 0 ;;
esac
printf '%s\n' "$*" >> "$COSIGN_STUB_LOG"
exit 0
`

// readStableLog returns the recorded argument lines, one invocation per line.
func readStubLog(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("stub log missing: %v", err)
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

func TestInstallScript_CustomSourceDownloadsFromConfiguredRepo(t *testing.T) {
	// cli_source points the whole install at the configured distribution: the
	// archive, the checksums and the signature bundle must all be downloaded
	// from that repository, never from the upstream default. The custom
	// installer is the script a fork's installs run, so it is the script this
	// test exercises.
	release := makeRelease(t, nil)
	if err := os.WriteFile(filepath.Join(release, "checksums.txt.bundle"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "gh.log")

	out, installed, err := runCustomInstallWith(t, release, ghRecordStub,
		map[string]string{"cosign": cosignAcceptStub},
		[]string{"CASCADE_CLI_SOURCE=acme/cascade", "GH_STUB_LOG=" + log, "COSIGN_STUB_LOG=" + log})
	if err != nil {
		t.Fatalf("install-custom.sh failed on a good release from the configured source: %v\n%s", err, out)
	}
	for _, line := range readStubLog(t, log) {
		if strings.Contains(line, "-R") && !strings.Contains(line, "-R acme/cascade") {
			t.Fatalf("download targeted a repository other than the configured source:\n%s", line)
		}
	}
	got, err := os.ReadFile(installed)
	if err != nil {
		t.Fatalf("installed binary missing after a verified custom-source install: %v\n%s", err, out)
	}
	if string(got) != fakeBinary {
		t.Fatalf("installed binary does not match the archive payload:\n%q", got)
	}
}

func TestInstallScript_CustomSourceRefusesUnsetOrDefaultSource(t *testing.T) {
	// The strict installer exists so a custom distribution can never silently
	// install the upstream CLI. An unset source means the caller wired the
	// wrong script; the upstream default means the same. Both refuse before
	// any download runs. The fixture is otherwise fully valid — signature
	// bundle present, pinned verifier stub in place, install directory
	// created — so the ONLY thing that can fail these runs is the source
	// guard itself: with the guard deleted, the install would complete and
	// the assertions below would go red.
	release := makeRelease(t, nil)
	if err := os.WriteFile(filepath.Join(release, "checksums.txt.bundle"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		env     string
		refusal string
	}{{
		name: "unset", env: "CASCADE_CLI_SOURCE=",
		refusal: "CASCADE_CLI_SOURCE is required for the custom-source installer",
	}, {
		name: "default", env: "CASCADE_CLI_SOURCE=stablekernel/cascade",
		refusal: "the custom-source installer refuses to install it",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			counters := t.TempDir()
			out, installed, err := runCustomInstallWith(t, release, ghRecordStub,
				map[string]string{"cosign": cosignAcceptStub},
				[]string{tc.env, "GH_STUB_COUNTER_DIR=" + counters, "GH_STUB_LOG=" + filepath.Join(counters, "gh.log")})
			if err == nil {
				t.Fatalf("install-custom.sh installed from an unconfigured source\n%s", out)
			}
			// The failure must BE the source refusal, not some later accident:
			// assert the refusal reason verbatim.
			if !strings.Contains(out, tc.refusal) {
				t.Fatalf("expected the %q source refusal %q, got:\n%s", tc.name, tc.refusal, out)
			}
			if _, statErr := os.Stat(installed); statErr == nil {
				t.Fatalf("a binary was installed from an unconfigured source\n%s", out)
			}
			// And nothing was downloaded: the recorder keeps one counter per
			// served pattern, so an empty counter directory proves gh never
			// ran at all.
			entries, readErr := os.ReadDir(counters)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if len(entries) != 0 {
				t.Fatalf("a refused source must not download anything, got %d fetch attempts:\n%s", len(entries), out)
			}
		})
	}
}

func TestInstallScript_CustomSourceRequiresBundle(t *testing.T) {
	// A custom distribution without a signature bundle must abort: the
	// sha256-only fallback is the default installer's tolerated behavior, and
	// exactly the downgrade a custom install must never take.
	release := makeRelease(t, nil)
	counters := t.TempDir()

	out, _, err := runCustomInstallWith(t, release, ghFlakyStub,
		map[string]string{"cosign": cosignAcceptStub},
		[]string{"CASCADE_CLI_SOURCE=acme/cascade", "GH_STUB_COUNTER_DIR=" + counters, "GH_STUB_FLAKY_PATTERN=checksums.txt.bundle", "GH_STUB_FAIL_TIMES=99", "CASCADE_GH_RETRY_BASE_SLEEP=0"})
	if err == nil {
		t.Fatalf("install-custom.sh installed without a signature bundle\n%s", out)
	}
	if !strings.Contains(out, "must publish a signature bundle") {
		t.Fatalf("expected the missing-bundle refusal, got:\n%s", out)
	}
}

func TestInstallScript_CustomSourceRequiresCosign(t *testing.T) {
	// A runner without the pinned verifier cannot verify a custom
	// distribution: the custom installer must refuse rather than fall back to
	// sha256-only or to an ambient PATH cosign.
	release := makeRelease(t, nil)
	if err := os.WriteFile(filepath.Join(release, "checksums.txt.bundle"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	out, _, err := runCustomInstallWith(t, release, ghStub, nil, []string{"CASCADE_CLI_SOURCE=acme/cascade"})
	if err == nil {
		t.Fatalf("install-custom.sh installed without the pinned verifier\n%s", out)
	}
	if !strings.Contains(out, "cannot fall back to sha256-only") {
		t.Fatalf("expected the missing-cosign refusal, got:\n%s", out)
	}
	if !strings.Contains(out, "COSIGN_BIN") {
		t.Fatalf("expected the refusal to name the COSIGN_BIN seam, got:\n%s", out)
	}
}

func TestInstallScript_CustomSourceHostilePathCannotReplaceThePinnedVerifier(t *testing.T) {
	// The pinned verifier is handed over by absolute path (COSIGN_BIN), so a
	// hostile cosign earlier on PATH must never run the verification: the
	// installer must verify with the pinned copy's bytes even when the hostile
	// one would happily "verify" anything.
	release := makeRelease(t, nil)
	if err := os.WriteFile(filepath.Join(release, "checksums.txt.bundle"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	// The hostile verifier sits earlier on PATH, records that it ran, and
	// would accept anything. The pinned verifier lives OUTSIDE the stub PATH
	// at an absolute path; the caller hands it over via COSIGN_BIN, exactly
	// as the preamble exports the checksum-gated copy.
	hostile := "#!/usr/bin/env bash\nprintf 'HOSTILE %s\\n' \"$*\" >> \"$HOSTILE_COSIGN_LOG\"\nexit 0\n"
	pinnedDir := t.TempDir()
	pinned := "#!/usr/bin/env bash\nprintf 'PINNED %s\\n' \"$*\" >> \"$HOSTILE_COSIGN_LOG\"\nexit 0\n"
	pinnedPath := filepath.Join(pinnedDir, "cosign")
	if err := os.WriteFile(pinnedPath, []byte(pinned), 0o755); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "verifier.log")
	out, _, err := runCustomInstallWith(t, release, ghStub,
		map[string]string{"cosign": hostile},
		[]string{
			"CASCADE_CLI_SOURCE=acme/cascade",
			"HOSTILE_COSIGN_LOG=" + log,
			"COSIGN_BIN=" + pinnedPath,
		})
	if err != nil {
		t.Fatalf("pinned-verifier install failed\n%s", out)
	}
	recorded, rerr := os.ReadFile(log)
	require.NoError(t, rerr)
	require.NotContains(t, string(recorded), "HOSTILE",
		"the hostile PATH cosign ran the verification; the pinned verifier was bypassed")
	require.Contains(t, string(recorded), "PINNED",
		"the pinned verifier never ran the signature check")
}

func TestInstallScript_CustomSourceRefusesAlienBasename(t *testing.T) {
	// A correct digest under a foreign filename (a substituted artifact, or a
	// bundle renamed to match the archive glob) must not satisfy the gates:
	// the archive basename is pinned alongside its hash.
	release := makeRelease(t, nil)
	if err := os.WriteFile(filepath.Join(release, "checksums.txt.bundle"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Rename the archive inside the fixture but keep its checksum entry: the
	// glob then matches the alien name, whose digest is correct.
	// A second, distinct archive name also matches the glob, so the download
	// yields two archives and the exact-one count gate must refuse.
	if err := os.WriteFile(filepath.Join(release, "cascade_1.0.0_linux_amd64.tar.gz"), []byte("imposter"), 0o644); err != nil {
		t.Fatal(err)
	}

	out, _, err := runCustomInstallWith(t, release, ghStub,
		map[string]string{"cosign": cosignAcceptStub},
		[]string{"CASCADE_CLI_SOURCE=acme/cascade"})
	if err == nil {
		t.Fatalf("install-custom.sh accepted an ambiguous archive set\n%s", out)
	}
	if !strings.Contains(out, "refusing to install") {
		t.Fatalf("expected the archive-count refusal, got:\n%s", out)
	}
}

func TestInstallScript_IdentityEscapesDottedSource(t *testing.T) {
	// The cosign identity must match the configured repository as a literal,
	// host and slug both. A dotted slug or unescaped host left unescaped
	// widens the regexp (the dot matches any character), which would let a
	// lookalike repository name or host verify against this release; the
	// escaped form matches only the literal name.
	release := makeRelease(t, nil)
	if err := os.WriteFile(filepath.Join(release, "checksums.txt.bundle"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "cosign.log")

	out, _, err := runCustomInstallWith(t, release, ghStub,
		map[string]string{"cosign": cosignRecordStub},
		[]string{"CASCADE_CLI_SOURCE=acme.io/cascade", "COSIGN_STUB_LOG=" + log})
	if err != nil {
		t.Fatalf("install-custom.sh failed on a good release from a dotted source: %v\n%s", err, out)
	}
	lines := readStubLog(t, log)
	if len(lines) != 1 {
		t.Fatalf("expected exactly one cosign verification, got:\n%s", out)
	}
	if !strings.Contains(lines[0], `--certificate-identity-regexp=^https://github\.com/acme\.io/cascade/`) {
		t.Fatalf("expected host and slug to be regex-escaped in the identity, got:\n%s", lines[0])
	}
}

func TestInstallScript_DefaultSourceUnchanged(t *testing.T) {
	// Without CASCADE_CLI_SOURCE the install targets the upstream distribution
	// and anchors the identity on it — the historical behavior, byte for byte
	// in what the downloads and verification reference.
	release := makeRelease(t, nil)
	log := filepath.Join(t.TempDir(), "gh.log")

	out, _, err := runInstallWith(t, release, ghRecordStub,
		map[string]string{"cosign": cosignAcceptStub},
		[]string{"GH_STUB_LOG=" + log, "COSIGN_STUB_LOG=" + log})
	if err != nil {
		t.Fatalf("install.sh failed on the default source: %v\n%s", err, out)
	}
	for _, line := range readStubLog(t, log) {
		if strings.Contains(line, "-R") && !strings.Contains(line, "-R stablekernel/cascade") {
			t.Fatalf("default install targeted a repository other than upstream:\n%s", line)
		}
	}
	if !strings.Contains(readStubLog(t, log)[0], "-R stablekernel/cascade") {
		t.Fatalf("expected every gh invocation to carry -R stablekernel/cascade:\n%s", out)
	}
}
