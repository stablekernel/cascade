package release

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// autoPromoteResolveScript locates the auto-promote decision script by walking
// up from the test's working directory until it finds the repo's go.mod, then
// joining the known script path. This keeps the test independent of the
// directory go test happens to run it from.
func autoPromoteResolveScript(t *testing.T) string {
	t.Helper()

	dir, err := os.Getwd()
	require.NoError(t, err)

	for {
		if _, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil {
			break
		}
		parent := filepath.Dir(dir)
		require.NotEqual(t, parent, dir, "reached filesystem root without finding go.mod")
		dir = parent
	}

	script := filepath.Join(dir, ".github", "scripts", "auto-promote-resolve.sh")
	_, err = os.Stat(script)
	require.NoError(t, err, "auto-promote-resolve.sh not found at %s", script)
	return script
}

// runAutoPromoteResolveLines runs the decision script the way the workflow
// does: evidence files staged in an isolated directory passed explicitly via
// FLEET_ARTIFACT_DIR, and an allowlisted environment (no inherited variables,
// so nothing from the test host can leak into the decision). It returns the
// RAW lines appended to $GITHUB_OUTPUT so tests can assert on duplicates and
// ordering, not just a last-value-wins map.
func runAutoPromoteResolveLines(t *testing.T, files, env map[string]string) []string {
	t.Helper()
	return runAutoPromoteResolveLinesWithRunner(t, files, env, "")
}

// runAutoPromoteResolveLinesWithRunner is runAutoPromoteResolveLines with a
// caller-supplied PATH mutation. It exists so a test can shadow a core
// utility (for example wc) with a failing stub and prove the decision
// fails closed instead of proceeding on empty values. Pass no mutation for
// the normal contract; pass a non-empty dir to prepend it to PATH.
func runAutoPromoteResolveLinesWithRunner(t *testing.T, files, env map[string]string, pathPrepend string) []string {
	t.Helper()

	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available; skipping shell decision test")
	}

	script := autoPromoteResolveScript(t)
	workDir := t.TempDir()
	// Evidence lives outside the working directory, mirroring the workflow's
	// download step: the script must never read the checkout or the CWD.
	evidenceDir := filepath.Join(workDir, "fleet-evidence")
	require.NoError(t, os.MkdirAll(evidenceDir, 0o700))

	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(evidenceDir, name), []byte(content), 0o600))
	}

	outputPath := filepath.Join(workDir, "github_output")
	require.NoError(t, os.WriteFile(outputPath, nil, 0o600))

	// Allowlisted environment: only what the script needs plus the explicit
	// run coordinates under test. Nothing is inherited from the test host.
	path := os.Getenv("PATH")
	if pathPrepend != "" {
		path = pathPrepend + ":" + path
	}
	envList := []string{
		"PATH=" + path,
		"HOME=" + workDir,
		"GITHUB_OUTPUT=" + outputPath,
		"FLEET_ARTIFACT_DIR=" + evidenceDir,
	}
	for k, v := range env {
		envList = append(envList, k+"="+v)
	}

	cmd := exec.Command(bash, script)
	cmd.Dir = workDir
	cmd.Env = envList

	out, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "script failed: %s", out)

	var lines []string
	for _, line := range strings.Split(strings.TrimRight(string(readAll(t, outputPath)), "\n"), "\n") {
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func readAll(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

// runAutoPromoteResolve runs the decision script and returns the parsed
// key=value pairs from $GITHUB_OUTPUT. For duplicate-key or ordering
// assertions use runAutoPromoteResolveLines instead: a map silently masks a
// second decision, which is exactly the defect class the refusal path must
// never exhibit.
func runAutoPromoteResolve(t *testing.T, files, env map[string]string) map[string]string {
	t.Helper()

	result := make(map[string]string)
	for _, line := range runAutoPromoteResolveLines(t, files, env) {
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		result[key] = value
	}
	return result
}

const (
	fleetRunID        = "1122334455"
	fleetRunAttempt   = "3"
	fleetTag          = "v2.3.4-rc.7"
	fleetSHA          = "aabbccddeeff00112233445566778899aabbccdd"
	fleetFull         = "true"
	fleetEvidenceName = "fleet-evidence.txt"
	fleetEvidenceBody = fleetRunID + ":" + fleetRunAttempt + ":" + fleetTag + ":" + fleetSHA + ":" + fleetFull
	fleetEvidenceGood = fleetEvidenceName + ":" + fleetRunAttempt + ":" + fleetTag + ":" + fleetSHA + ":true"
)

// TestAutoPromoteResolve_DecisionMatrix exercises the promote/no-promote
// decision the auto-promote workflow makes when a Fleet E2E run completes.
// Each case feeds mock marker files and workflow_run env and asserts the resolved
// outputs, covering every gate without needing a real release.
func TestAutoPromoteResolve_DecisionMatrix(t *testing.T) {
	const fullRun = "full-run.txt"
	const versionUnderTest = "version-under-test.txt"
	const evidence = fleetEvidenceName

	goodEvidence := fleetRunID + ":" + fleetRunAttempt + ":" + "v1.2.3-rc.4" + ":" + fleetSHA + ":true"
	wrongID := "999" + ":" + fleetRunAttempt + ":" + "v1.2.3-rc.4" + ":" + fleetSHA + ":true"
	wrongAttempt := fleetRunID + ":9:" + "v1.2.3-rc.4" + ":" + fleetSHA + ":true"
	wrongFull := fleetRunID + ":" + fleetRunAttempt + ":" + "v1.2.3-rc.4" + ":" + fleetSHA + ":false"
	whitespace := " " + goodEvidence
	extraLine := goodEvidence + "\nunexpected"
	emptyEvidence := ""

	// decisionEnv returns the explicit run coordinates every real invocation
	// receives, with optional overrides for the gate a case is exercising.
	decisionEnv := func(overrides map[string]string) map[string]string {
		env := map[string]string{
			"CONCLUSION": "success", "FLEET_RUN_ID": fleetRunID, "FLEET_RUN_ATTEMPT": fleetRunAttempt, "FLEET_ARTIFACT_OUTCOME": "success",
		}
		for k, v := range overrides {
			env[k] = v
		}
		return env
	}

	tests := []struct {
		name        string
		files       map[string]string
		env         map[string]string
		wantPromote string
		wantRC      string
		wantBase    string
		wantSHA     string
		wantReason  string
	}{
		{
			name: "full green run with consistent evidence promotes the validated commit",
			files: map[string]string{
				fullRun: "true", versionUnderTest: "v1.2.3-rc.4", evidence: goodEvidence,
			},
			env:         decisionEnv(nil),
			wantPromote: "true", wantRC: "v1.2.3-rc.4", wantBase: "v1.2.3", wantSHA: fleetSHA,
		},
		{
			name:        "an unset evidence directory refuses instead of reading the working directory",
			files:       map[string]string{fullRun: "true", versionUnderTest: "v1.2.3-rc.4", evidence: goodEvidence},
			env:         decisionEnv(map[string]string{"FLEET_ARTIFACT_DIR": ""}),
			wantPromote: "false", wantReason: "missing_artifact_dir",
		},
		{
			name:        "a nonexistent evidence directory refuses as unavailable evidence",
			files:       map[string]string{fullRun: "true", versionUnderTest: "v1.2.3-rc.4", evidence: goodEvidence},
			env:         decisionEnv(map[string]string{"FLEET_ARTIFACT_DIR": "/nonexistent-fleet-evidence-review"}),
			wantPromote: "false", wantReason: "invalid_artifact_dir",
		},
		{
			name: "multi-digit rc and version strip cleanly",
			files: map[string]string{
				fullRun: "true", versionUnderTest: "v1.20.3-rc.10",
				evidence: fleetRunID + ":" + fleetRunAttempt + ":v1.20.3-rc.10:" + fleetSHA + ":true",
			},
			env:         decisionEnv(nil),
			wantPromote: "true", wantRC: "v1.20.3-rc.10", wantBase: "v1.20.3", wantSHA: fleetSHA,
		},
		{
			name: "full green run for rc.0 promotes like any other rc number",
			files: map[string]string{
				fullRun: "true", versionUnderTest: "v1.2.3-rc.0",
				evidence: fleetRunID + ":" + fleetRunAttempt + ":v1.2.3-rc.0:" + fleetSHA + ":true",
			},
			env:         decisionEnv(nil),
			wantPromote: "true", wantRC: "v1.2.3-rc.0", wantBase: "v1.2.3", wantSHA: fleetSHA,
		},
		{
			name: "dryrun evidence reaches the rc-only gate, not a malformed verdict",
			files: map[string]string{
				fullRun: "true", versionUnderTest: "v1.2.3-dryrun.4",
				evidence: fleetRunID + ":" + fleetRunAttempt + ":v1.2.3-dryrun.4:" + fleetSHA + ":true",
			},
			env: decisionEnv(nil), wantPromote: "false", wantReason: "not_rc_version",
		},
		{
			name: "selective evidence never promotes",
			files: map[string]string{
				fullRun: "false", versionUnderTest: "v1.2.3-rc.4",
				evidence: fleetRunID + ":" + fleetRunAttempt + ":v1.2.3-rc.4:" + fleetSHA + ":false",
			},
			env:         decisionEnv(nil),
			wantPromote: "false",
		},
		{
			name: "non-success fleet conclusion never promotes",
			files: map[string]string{
				fullRun: "true", versionUnderTest: "v1.2.3-rc.4", evidence: goodEvidence,
			},
			env:         decisionEnv(map[string]string{"CONCLUSION": "failure"}),
			wantPromote: "false",
		},
		{
			name: "evidence from a different fleet run is refused",
			files: map[string]string{
				fullRun: "true", versionUnderTest: "v1.2.3-rc.4", evidence: wrongID,
			},
			env:         decisionEnv(nil),
			wantPromote: "false",
		},
		{
			name: "evidence from a different attempt is refused",
			files: map[string]string{
				fullRun: "true", versionUnderTest: "v1.2.3-rc.4", evidence: wrongAttempt,
			},
			env:         decisionEnv(nil),
			wantPromote: "false",
		},
		{
			name: "malformed candidate commit in evidence is refused",
			files: map[string]string{
				fullRun: "true", versionUnderTest: "v1.2.3-rc.4",
				evidence: fleetRunID + ":" + fleetRunAttempt + ":v1.2.3-rc.4:0011223344556677889900aabbccddeeff00112:true",
			},
			env:         decisionEnv(nil),
			wantPromote: "false",
		},
		{
			name: "well-formed wrong commit is not the resolver's call; the promote job re-verifies the tag",
			files: map[string]string{
				fullRun: "true", versionUnderTest: "v1.2.3-rc.4",
				evidence: fleetRunID + ":" + fleetRunAttempt + ":v1.2.3-rc.4:" + "0011223344556677889900aabbccddeeff001122" + ":true",
			},
			env:         decisionEnv(nil),
			wantPromote: "true", wantRC: "v1.2.3-rc.4", wantBase: "v1.2.3", wantSHA: "0011223344556677889900aabbccddeeff001122",
		},
		{
			name: "evidence claiming selective coverage is refused",
			files: map[string]string{
				fullRun: "true", versionUnderTest: "v1.2.3-rc.4", evidence: wrongFull,
			},
			env:         decisionEnv(nil),
			wantPromote: "false",
		},
		{
			name: "whitespace around evidence is refused, not normalized",
			files: map[string]string{
				fullRun: "true", versionUnderTest: "v1.2.3-rc.4", evidence: whitespace,
			},
			env:         decisionEnv(nil),
			wantPromote: "false",
		},
		{
			name: "multi-line evidence is refused",
			files: map[string]string{
				fullRun: "true", versionUnderTest: "v1.2.3-rc.4", evidence: extraLine,
			},
			env:         decisionEnv(nil),
			wantPromote: "false",
		},
		{
			name: "empty evidence is refused",
			files: map[string]string{
				fullRun: "true", versionUnderTest: "v1.2.3-rc.4", evidence: emptyEvidence,
			},
			env:         decisionEnv(nil),
			wantPromote: "false",
		},
		{
			name: "evidence tag disagreeing with version-under-test is refused",
			files: map[string]string{
				fullRun: "true", versionUnderTest: "v1.2.3-rc.4",
				evidence: fleetRunID + ":" + fleetRunAttempt + ":v9.9.9-rc.1:" + fleetSHA + ":true",
			},
			env: decisionEnv(nil), wantPromote: "false", wantReason: "evidence_version_mismatch",
		},
		{
			name:        "missing evidence file refuses promotion with the file named",
			files:       map[string]string{fullRun: "true", versionUnderTest: "v1.2.3-rc.4"},
			env:         decisionEnv(nil),
			wantPromote: "false", wantReason: "missing_fleet-evidence.txt",
		},
		{
			name:        "missing full-run marker refuses promotion with the file named (no pre-selector fallback)",
			files:       map[string]string{versionUnderTest: "v1.2.3-rc.4", evidence: goodEvidence},
			env:         decisionEnv(nil),
			wantPromote: "false", wantReason: "missing_full-run.txt",
		},
		{
			name: "missing artifact download outcome refuses",
			files: map[string]string{
				fullRun: "true", versionUnderTest: "v1.2.3-rc.4", evidence: goodEvidence,
			},
			env: decisionEnv(map[string]string{"FLEET_ARTIFACT_OUTCOME": ""}), wantPromote: "false", wantReason: "missing_artifact_outcome",
		},
		{
			name: "failed artifact download refuses promotion even with intact files",
			files: map[string]string{
				fullRun: "true", versionUnderTest: "v1.2.3-rc.4", evidence: goodEvidence,
			},
			env: decisionEnv(map[string]string{"FLEET_ARTIFACT_OUTCOME": "failure"}), wantPromote: "false", wantReason: "artifact_download_failure",
		},
		{
			name: "whitespace around a marker is refused, not trimmed",
			files: map[string]string{
				fullRun: " true ", versionUnderTest: "v1.2.3-rc.4", evidence: goodEvidence,
			},
			env: decisionEnv(nil), wantPromote: "false", wantReason: "not_full_run",
		},
		{
			name: "internal whitespace in the version is refused",
			files: map[string]string{
				fullRun: "true", versionUnderTest: " v1.2.3-rc.4", evidence: goodEvidence,
			},
			env:         decisionEnv(nil),
			wantPromote: "false",
		},
		{
			name: "empty version-under-test is refused",
			files: map[string]string{
				fullRun: "true", versionUnderTest: "", evidence: goodEvidence,
			},
			env:         decisionEnv(nil),
			wantPromote: "false",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := runAutoPromoteResolve(t, tt.files, tt.env)

			require.Equal(t, tt.wantPromote, got["promote"], "promote decision")

			if tt.wantPromote != "true" {
				require.NotContains(t, got, "rc_version", "no rc_version when not promoting")
				require.NotContains(t, got, "base_version", "no base_version when not promoting")
				require.NotContains(t, got, "candidate_sha", "no candidate_sha when not promoting")
				if tt.wantReason != "" {
					require.Equal(t, tt.wantReason, got["reason"], "refusal reason must name the failed gate")
				}
				require.NotEmpty(t, got["reason"], "every refusal carries an actionable reason")
				return
			}

			require.Equal(t, tt.wantRC, got["rc_version"], "rc_version")
			require.Equal(t, tt.wantBase, got["base_version"], "base_version")
			require.Equal(t, tt.wantSHA, got["candidate_sha"], "candidate_sha is threaded to the promote job")
		})
	}
}

// TestAutoPromoteResolve_RequiresRunIdentity proves the resolver refuses to
// decide without explicit fleet run coordinates and artifact-download status:
// no PAT fallback, no head_branch/head_sha tag lookup, no default success.
// Every case carries the full success prerequisite set (including the download
// outcome and an explicit evidence directory from the runner) so the gate under
// test is the one that actually refuses, not an earlier missing-input gate.
func TestAutoPromoteResolve_RequiresRunIdentity(t *testing.T) {
	const fullRun = "full-run.txt"
	const versionUnderTest = "version-under-test.txt"
	const evidence = fleetEvidenceName

	baseFiles := map[string]string{
		fullRun: "true", versionUnderTest: "v1.2.3-rc.4",
		evidence: fleetRunID + ":" + fleetRunAttempt + ":v1.2.3-rc.4:" + fleetSHA + ":true",
	}
	baseEnv := map[string]string{"CONCLUSION": "success", "FLEET_ARTIFACT_OUTCOME": "success"}

	t.Run("missing run id refuses even with complete artifacts", func(t *testing.T) {
		env := map[string]string{"FLEET_RUN_ATTEMPT": fleetRunAttempt}
		for k, v := range baseEnv {
			env[k] = v
		}
		got := runAutoPromoteResolve(t, baseFiles, env)
		require.Equal(t, "false", got["promote"])
		require.Equal(t, "invalid_FLEET_RUN_ID", got["reason"])
		require.NotContains(t, got, "rc_version")
	})

	t.Run("missing run attempt refuses", func(t *testing.T) {
		env := map[string]string{"FLEET_RUN_ID": fleetRunID}
		for k, v := range baseEnv {
			env[k] = v
		}
		got := runAutoPromoteResolve(t, baseFiles, env)
		require.Equal(t, "false", got["promote"])
		require.Equal(t, "invalid_FLEET_RUN_ATTEMPT", got["reason"])
	})

	t.Run("head_branch fallback is gone: an rc-shaped branch cannot rescue missing evidence", func(t *testing.T) {
		env := map[string]string{"FLEET_RUN_ID": fleetRunID, "FLEET_RUN_ATTEMPT": fleetRunAttempt, "WR_HEAD_BRANCH": "v9.9.9-rc.9"}
		files := map[string]string{fullRun: "true"}
		for k, v := range baseEnv {
			env[k] = v
		}
		got := runAutoPromoteResolve(t, files, env)
		require.Equal(t, "false", got["promote"])
		require.Equal(t, "missing_version-under-test.txt", got["reason"])
		require.NotContains(t, got, "rc_version")
	})

	t.Run("missing artifact download outcome refuses", func(t *testing.T) {
		env := map[string]string{"FLEET_RUN_ID": fleetRunID, "FLEET_RUN_ATTEMPT": fleetRunAttempt}
		for k, v := range baseEnv {
			env[k] = v
		}
		env["FLEET_ARTIFACT_OUTCOME"] = "" // the override, applied after the base
		got := runAutoPromoteResolve(t, baseFiles, env)
		require.Equal(t, "false", got["promote"])
		require.Equal(t, "missing_artifact_outcome", got["reason"])
	})

	t.Run("failed artifact download outcome refuses", func(t *testing.T) {
		env := map[string]string{
			"FLEET_RUN_ID": fleetRunID, "FLEET_RUN_ATTEMPT": fleetRunAttempt,
		}
		for k, v := range baseEnv {
			env[k] = v
		}
		env["FLEET_ARTIFACT_OUTCOME"] = "failure" // the override, applied after the base
		got := runAutoPromoteResolve(t, baseFiles, env)
		require.Equal(t, "false", got["promote"])
		require.Equal(t, "artifact_download_failure", got["reason"])
	})

	t.Run("artifact outcome skipped refuses", func(t *testing.T) {
		env := map[string]string{
			"FLEET_RUN_ID": fleetRunID, "FLEET_RUN_ATTEMPT": fleetRunAttempt,
		}
		for k, v := range baseEnv {
			env[k] = v
		}
		env["FLEET_ARTIFACT_OUTCOME"] = "skipped" // the override, applied after the base
		got := runAutoPromoteResolve(t, baseFiles, env)
		require.Equal(t, "false", got["promote"])
		require.Equal(t, "artifact_download_skipped", got["reason"])
	})

	t.Run("non-numeric run id refuses", func(t *testing.T) {
		env := map[string]string{"FLEET_RUN_ID": "not-a-number", "FLEET_RUN_ATTEMPT": fleetRunAttempt}
		for k, v := range baseEnv {
			env[k] = v
		}
		got := runAutoPromoteResolve(t, baseFiles, env)
		require.Equal(t, "false", got["promote"])
		require.Equal(t, "invalid_FLEET_RUN_ID", got["reason"])
	})

	t.Run("non-numeric run attempt refuses", func(t *testing.T) {
		env := map[string]string{"FLEET_RUN_ID": fleetRunID, "FLEET_RUN_ATTEMPT": "x"}
		for k, v := range baseEnv {
			env[k] = v
		}
		got := runAutoPromoteResolve(t, baseFiles, env)
		require.Equal(t, "false", got["promote"])
		require.Equal(t, "invalid_FLEET_RUN_ATTEMPT", got["reason"])
	})

	t.Run("successful download with complete evidence promotes", func(t *testing.T) {
		env := map[string]string{
			"FLEET_RUN_ID": fleetRunID, "FLEET_RUN_ATTEMPT": fleetRunAttempt, "FLEET_ARTIFACT_OUTCOME": "success",
		}
		for k, v := range baseEnv {
			env[k] = v
		}
		got := runAutoPromoteResolve(t, baseFiles, env)
		require.Equal(t, "true", got["promote"])
		require.Equal(t, "v1.2.3", got["base_version"])
	})
}

// TestAutoPromoteResolve_RefusalEmitsSingleDecision pins the refusal contract
// at the raw-output level: a refusal must stop the script after exactly one
// decision with a non-empty, file-specific reason. A map-based assertion
// cannot see the defect this guards against: a refusal that escapes a command
// substitution only exits the subshell, so the script keeps deciding and
// emits multiple promote lines whose last value wins.
func TestAutoPromoteResolve_RefusalEmitsSingleDecision(t *testing.T) {
	const fullRun = "full-run.txt"
	const versionUnderTest = "version-under-test.txt"
	const evidence = fleetEvidenceName

	cases := []struct {
		name         string
		files        map[string]string
		env          map[string]string
		wantReason   string
		wantDecision int // number of promote= lines expected
	}{
		{
			name:         "successful coordinates with no evidence files refuse once with the missing file named",
			files:        map[string]string{},
			env:          map[string]string{"CONCLUSION": "success", "FLEET_RUN_ID": fleetRunID, "FLEET_RUN_ATTEMPT": fleetRunAttempt, "FLEET_ARTIFACT_OUTCOME": "success"},
			wantReason:   "missing_full-run.txt",
			wantDecision: 1,
		},
		{
			name: "a selective record refuses once without reaching the version gates",
			files: map[string]string{
				fullRun: "false", versionUnderTest: "v1.2.3-rc.4",
				evidence: fleetRunID + ":" + fleetRunAttempt + ":v1.2.3-rc.4:" + fleetSHA + ":false",
			},
			env:          map[string]string{"CONCLUSION": "success", "FLEET_RUN_ID": fleetRunID, "FLEET_RUN_ATTEMPT": fleetRunAttempt, "FLEET_ARTIFACT_OUTCOME": "success"},
			wantReason:   "not_full_run",
			wantDecision: 1,
		},
		{
			name: "a failed download refuses once before any file is read",
			files: map[string]string{
				fullRun: "true", versionUnderTest: "v1.2.3-rc.4",
				evidence: fleetRunID + ":" + fleetRunAttempt + ":v1.2.3-rc.4:" + fleetSHA + ":true",
			},
			env:          map[string]string{"CONCLUSION": "success", "FLEET_RUN_ID": fleetRunID, "FLEET_RUN_ATTEMPT": fleetRunAttempt, "FLEET_ARTIFACT_OUTCOME": "failure"},
			wantReason:   "artifact_download_failure",
			wantDecision: 1,
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			lines := runAutoPromoteResolveLines(t, tt.files, tt.env)

			decisions, reasons := 0, 0
			reason := ""
			for _, line := range lines {
				switch {
				case strings.HasPrefix(line, "promote="):
					decisions++
				case strings.HasPrefix(line, "reason="):
					reasons++
					reason = strings.TrimPrefix(line, "reason=")
				}
			}
			require.Equal(t, tt.wantDecision, decisions, "exactly one promote decision may be emitted")
			require.Equal(t, tt.wantDecision, reasons, "the decision must carry exactly one reason")
			require.Equal(t, tt.wantReason, reason, "the reason must name the file-specific failed gate")
			require.NotContains(t, lines, "promote=true", "a refusal never promotes")
		})
	}
}

// TestAutoPromoteResolve_RefusalLeavesNoTargetOutputs asserts that every
// refusal path emits only promote=false plus a reason, never partial target
// outputs that a downstream job could misread.
func TestAutoPromoteResolve_RefusalLeavesNoTargetOutputs(t *testing.T) {
	const fullRun = "full-run.txt"
	const versionUnderTest = "version-under-test.txt"
	const evidence = fleetEvidenceName

	// Every case carries the full success prerequisite set (conclusion,
	// download outcome, explicit evidence directory from the runner) so the
	// gate under test is the one that actually refuses, never an earlier
	// missing-input gate.
	refusals := []struct {
		name       string
		files      map[string]string
		env        map[string]string
		wantReason string
	}{
		{
			name:       "no evidence file at all",
			files:      map[string]string{fullRun: "true", versionUnderTest: "v1.2.3-rc.4"},
			env:        successfulDecisionEnv(),
			wantReason: "missing_fleet-evidence.txt",
		},
		{
			name:       "no artifacts",
			files:      map[string]string{},
			env:        successfulDecisionEnv(),
			wantReason: "missing_full-run.txt",
		},
		{
			name: "wrong run id",
			files: map[string]string{
				fullRun: "true", versionUnderTest: "v1.2.3-rc.4",
				evidence: "1:1:v1.2.3-rc.4:" + fleetSHA + ":true",
			},
			env:        successfulDecisionEnv(),
			wantReason: "evidence_run_mismatch",
		},
		{
			name: "missing artifact download outcome",
			files: map[string]string{
				fullRun: "true", versionUnderTest: "v1.2.3-rc.4", evidence: goodEvidence(),
			},
			env:        withEnv(successfulDecisionEnv(), "FLEET_ARTIFACT_OUTCOME", ""),
			wantReason: "missing_artifact_outcome",
		},
		{
			name: "missing conclusion",
			files: map[string]string{
				fullRun: "true", versionUnderTest: "v1.2.3-rc.4", evidence: goodEvidence(),
			},
			env:        withEnv(successfulDecisionEnv(), "CONCLUSION", ""),
			wantReason: "missing_conclusion",
		},
		{
			name: "coherent stable evidence is refused, not promoted",
			files: map[string]string{
				fullRun: "true", versionUnderTest: "v1.2.3",
				evidence: fleetRunID + ":" + fleetRunAttempt + ":v1.2.3:" + fleetSHA + ":true",
			},
			env:        successfulDecisionEnv(),
			wantReason: "malformed_fleet_evidence.txt",
		},
	}

	for _, tt := range refusals {
		t.Run(tt.name, func(t *testing.T) {
			got := runAutoPromoteResolve(t, tt.files, tt.env)
			require.Equal(t, "false", got["promote"])
			require.Equal(t, tt.wantReason, got["reason"],
				"the refusal must come from the intended gate, not an earlier missing-input gate")
			require.NotContains(t, got, "rc_version")
			require.NotContains(t, got, "base_version")
			require.NotContains(t, got, "candidate_sha")
		})
	}
}

// TestAutoPromoteResolve_EvidenceIsByteExact pins the parsing discipline: the
// resolver must read the evidence as an exact single line, never trimming,
// stripping or reinterpreting content, so an operator inspecting the artifact
// sees exactly what the decision used.
func TestAutoPromoteResolve_EvidenceIsByteExact(t *testing.T) {
	const fullRun = "full-run.txt"
	const versionUnderTest = "version-under-test.txt"
	const evidence = fleetEvidenceName

	good := fleetRunID + ":" + fleetRunAttempt + ":v1.2.3-rc.4:" + fleetSHA + ":true"
	env := map[string]string{"CONCLUSION": "success", "FLEET_RUN_ID": fleetRunID, "FLEET_RUN_ATTEMPT": fleetRunAttempt, "FLEET_ARTIFACT_OUTCOME": "success"}

	for _, tt := range []struct {
		name    string
		content string
	}{
		{"leading space", " " + good},
		{"trailing space", good + " "},
		{"trailing tab", good + "\t"},
		{"crlf", good + "\r"},
		{"leading newline", "\n" + good},
		{"trailing blank line", good + "\n\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			files := map[string]string{fullRun: "true", versionUnderTest: "v1.2.3-rc.4", evidence: tt.content}
			got := runAutoPromoteResolve(t, files, env)
			require.Equal(t, "false", got["promote"], "evidence %q must be refused verbatim", tt.content)
		})
	}

	t.Run("no trailing newline is accepted", func(t *testing.T) {
		files := map[string]string{fullRun: "true", versionUnderTest: "v1.2.3-rc.4", evidence: good}
		got := runAutoPromoteResolve(t, files, env)
		require.Equal(t, "true", got["promote"])
	})
}

// TestAutoPromoteResolve_ScriptHasNoFallbackChannels guards the script text
// itself: the removed fallback channels must stay removed.
func TestAutoPromoteResolve_ScriptHasNoFallbackChannels(t *testing.T) {
	script, err := os.ReadFile(autoPromoteResolveScript(t))
	require.NoError(t, err)
	text := string(script)

	for _, banned := range []string{
		"gh api", "GH_TOKEN", "WR_HEAD_SHA", "WR_HEAD_BRANCH",
		"sort -V", "head -n 1", "assuming pre-selector",
	} {
		require.NotContains(t, text, banned, "resolver must not retain the %q fallback channel", banned)
	}
}

// linesToMap parses raw GITHUB_OUTPUT lines into a last-value-wins map. The
// refusal paths above never emit duplicates; a second promote= line would
// surface as a count mismatch in TestAutoPromoteResolve_RefusalEmitsSingleDecision.
func linesToMap(t *testing.T, lines []string) map[string]string {
	t.Helper()
	result := make(map[string]string)
	for _, line := range lines {
		if key, value, ok := strings.Cut(line, "="); ok {
			result[key] = value
		}
	}
	return result
}

// goodEvidence returns a well-formed fleet-evidence.txt body naming the
// canonical run coordinates, the pinned rc version and the full-run claim.
// Refusal cases that fail an EARLIER gate reuse it so the case under test is
// the only thing that differs from the promoting baseline.
func goodEvidence() string {
	return fleetRunID + ":" + fleetRunAttempt + ":v1.2.3-rc.4:" + fleetSHA + ":true"
}

// successfulDecisionEnv returns the explicit coordinates every real
// invocation receives with a successful conclusion and download outcome.
func successfulDecisionEnv() map[string]string {
	return map[string]string{
		"CONCLUSION": "success", "FLEET_RUN_ID": fleetRunID,
		"FLEET_RUN_ATTEMPT": fleetRunAttempt, "FLEET_ARTIFACT_OUTCOME": "success",
	}
}

// withEnv returns env with key set to value, so a case can override exactly
// one prerequisite while keeping the rest of the success baseline.
func withEnv(env map[string]string, key, value string) map[string]string {
	out := make(map[string]string, len(env)+1)
	for k, v := range env {
		out[k] = v
	}
	out[key] = value
	return out
}

// TestAutoPromoteResolve_FailingCounterRefusesClosed proves the byte/line
// accounting itself is load-bearing: if the evidence-count commands fail or
// return non-numeric output, the resolver must refuse with an actionable
// reason instead of comparing empty values as numbers and promoting.
func TestAutoPromoteResolve_FailingCounterRefusesClosed(t *testing.T) {
	const fullRun = "full-run.txt"
	const versionUnderTest = "version-under-test.txt"
	const evidence = fleetEvidenceName

	files := map[string]string{
		fullRun: "true", versionUnderTest: "v1.2.3-rc.4", evidence: goodEvidence(),
	}

	// stubDir builds a fake coreutils dir: wc refuses with the given status.
	stubDir := func(t *testing.T, exit string) string {
		t.Helper()
		stub := t.TempDir()
		script := "#!/bin/sh\nexit " + exit + "\n"
		require.NoError(t, os.WriteFile(filepath.Join(stub, "wc"), []byte(script), 0o700))
		return stub
	}

	t.Run("failing wc refuses with an actionable reason", func(t *testing.T) {
		got := linesToMap(t, runAutoPromoteResolveLinesWithRunner(t, files, successfulDecisionEnv(), stubDir(t, "1")))
		require.Equal(t, "false", got["promote"], "a failed evidence count can never promote")
		require.Equal(t, "unreadable_"+fullRun, got["reason"], "the reason must name the unreadable evidence")
		require.NotContains(t, got, "rc_version")
		require.NotContains(t, got, "base_version")
		require.NotContains(t, got, "candidate_sha")
	})

	t.Run("non-numeric wc output refuses with an actionable reason", func(t *testing.T) {
		// A counter that succeeds but emits garbage must not satisfy the
		// numeric comparison either.
		stub := t.TempDir()
		script := "#!/bin/sh\necho not-a-number\n"
		require.NoError(t, os.WriteFile(filepath.Join(stub, "wc"), []byte(script), 0o700))
		got := linesToMap(t, runAutoPromoteResolveLinesWithRunner(t, files, successfulDecisionEnv(), stub))
		require.Equal(t, "false", got["promote"], "garbage counts can never promote")
		require.Equal(t, "unreadable_"+fullRun, got["reason"])
		require.NotContains(t, got, "candidate_sha")
	})

	t.Run("oversized wc output fails closed instead of promoting", func(t *testing.T) {
		// A broken or hostile counter emitting a value far beyond any integer
		// size must fail closed: the checks compare canonical text, so an
		// oversized count is refused as malformed instead of erroring its way
		// past malformed detection into a promotion. The evidence file carries
		// a trailing newline, the exact shape that makes a naive integer
		// comparison dangerous.
		stub := t.TempDir()
		script := "#!/bin/sh\necho 99999999999999999999999999\n"
		require.NoError(t, os.WriteFile(filepath.Join(stub, "wc"), []byte(script), 0o700))
		overflowFiles := map[string]string{
			fullRun: "true\n", versionUnderTest: "v1.2.3-rc.4", evidence: goodEvidence(),
		}
		got := linesToMap(t, runAutoPromoteResolveLinesWithRunner(t, overflowFiles, successfulDecisionEnv(), stub))
		require.Equal(t, "false", got["promote"], "an oversized counter can never promote")
		require.Equal(t, "malformed_"+fullRun, got["reason"])
		require.NotContains(t, got, "candidate_sha")
	})
}

// workflowStepSpec decodes the fields of one workflow step that the wiring
// tests assert on.
type workflowStepSpec struct {
	Name            string            `yaml:"name"`
	ID              string            `yaml:"id"`
	If              string            `yaml:"if"`
	Env             map[string]string `yaml:"env"`
	Run             string            `yaml:"run"`
	With            map[string]string `yaml:"with"`
	ContinueOnError bool              `yaml:"continue-on-error"`
}

// autoPromoteWorkflow decodes the auto-promote workflow's job graph: step ids,
// env, with-blocks and job outputs. The top-level `on:` key is left out
// deliberately: YAML 1.1 treats the bare word `on` as a boolean, so decoding
// it into a struct is a foot-gun. Trigger wiring is asserted by string match.
type autoPromoteWorkflow struct {
	Jobs map[string]struct {
		Steps   []workflowStepSpec `yaml:"steps"`
		Outputs map[string]string  `yaml:"outputs"`
	} `yaml:"jobs"`
}

func readAutoPromoteWorkflow(t *testing.T) autoPromoteWorkflow {
	t.Helper()

	// The decision script path anchors the repository root the same way the
	// script locator does, so these assertions are independent of the
	// directory go test happens to run from.
	root := filepath.Dir(filepath.Dir(filepath.Dir(autoPromoteResolveScript(t))))
	raw, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "auto-promote.yaml"))
	require.NoError(t, err)

	var wf autoPromoteWorkflow
	require.NoError(t, yaml.Unmarshal(raw, &wf))
	return wf
}

// workflowStep returns the named step from the named job, failing if absent.
func (w autoPromoteWorkflow) workflowStep(t *testing.T, job, id string) workflowStepSpec {
	t.Helper()
	job_, ok := w.Jobs[job]
	require.True(t, ok, "job %q exists", job)
	for _, s := range job_.Steps {
		if s.ID == id {
			return s
		}
	}
	require.Failf(t, "step not found", "job %q has no step with id %q", job, id)
	return workflowStepSpec{}
}

// TestAutoPromoteWorkflow_WiresRunIdentityIntoTheDecision asserts the resolve
// job passes the triggering run's own id, attempt, conclusion and download
// outcome into the decision script, and that the script's PAT/ref fallbacks
// stay unwired.
func TestAutoPromoteWorkflow_WiresRunIdentityIntoTheDecision(t *testing.T) {
	wf := readAutoPromoteWorkflow(t)
	compute := wf.workflowStep(t, "resolve", "compute")

	require.Equal(t, "${{ github.event.workflow_run.id }}", compute.Env["FLEET_RUN_ID"],
		"the decision must be bound to the triggering run's id")
	require.Equal(t, "${{ github.event.workflow_run.run_attempt }}", compute.Env["FLEET_RUN_ATTEMPT"],
		"the decision must be bound to the triggering run's attempt")
	require.Equal(t, "${{ steps.artifact.outcome }}", compute.Env["FLEET_ARTIFACT_OUTCOME"],
		"artifact evidence must be judged by the step outcome, not a conclusion guess")
	require.Equal(t, "${{ github.event.workflow_run.conclusion }}", compute.Env["CONCLUSION"])

	require.NotContains(t, compute.Env, "GH_TOKEN",
		"the decision script has no tag-lookup fallback, so no PAT is wired")
	require.NotContains(t, compute.Env, "WR_HEAD_BRANCH")
	require.NotContains(t, compute.Env, "WR_HEAD_SHA")
	require.Equal(t, "${{ github.event.workflow_run.id }}", wf.workflowStep(t, "resolve", "artifact").With["run-id"],
		"the download must target the triggering fleet run, not the latest artifact")
}

// TestAutoPromoteWorkflow_DownloadsEvidenceOutsideTheCheckout asserts the
// evidence artifact lands outside the repository checkout so it can never be
// confused with source content, and is bound to the triggering fleet run.
func TestAutoPromoteWorkflow_DownloadsEvidenceOutsideTheCheckout(t *testing.T) {
	inputs := readAutoPromoteWorkflow(t).workflowStep(t, "resolve", "artifact").With

	path, ok := inputs["path"]
	require.True(t, ok, "the download must name an explicit path")
	require.NotContains(t, path, "${{ github.workspace }}",
		"evidence must not land inside the checkout")
	require.Contains(t, path, "${{ runner.temp }}",
		"evidence belongs under the runner temp directory, outside the checkout")
	require.Equal(t, "version-under-test", inputs["name"],
		"the download must fetch the fleet evidence artifact by name")
}

// TestAutoPromoteWorkflow_FailedDownloadStillDecides asserts the graceful
// failure wiring: the download step records its outcome without failing the
// resolve job (continue-on-error), the compute step is not gated on that
// outcome so the script can turn a failed download into an explicit refusal,
// and the evidence directory handed to the decision is exactly the directory
// the artifact was downloaded into.
func TestAutoPromoteWorkflow_FailedDownloadStillDecides(t *testing.T) {
	wf := readAutoPromoteWorkflow(t)
	artifact := wf.workflowStep(t, "resolve", "artifact")
	compute := wf.workflowStep(t, "resolve", "compute")

	require.True(t, artifact.ContinueOnError,
		"a failed download must be observable as an outcome, not abort the resolve job")
	require.Empty(t, compute.If,
		"the decision must run even when the download failed, so the refusal is explicit")

	path, ok := artifact.With["path"]
	require.True(t, ok, "the download must name an explicit path")
	require.Equal(t, path, compute.Env["FLEET_ARTIFACT_DIR"],
		"the decision must read exactly the directory the artifact was downloaded into")
	require.Equal(t, "${{ runner.temp }}/fleet-evidence", path,
		"evidence belongs under the runner temp directory, outside the checkout")
}

// TestAutoPromoteWorkflow_TriggerIsTheFleetCompletion pins the trigger by
// string match: the YAML decoder skips the top-level `on:` key (YAML 1.1
// parses the bare word as a boolean), so the trigger cannot ride the struct.
func TestAutoPromoteWorkflow_TriggerIsTheFleetCompletion(t *testing.T) {
	root := filepath.Dir(filepath.Dir(filepath.Dir(autoPromoteResolveScript(t))))
	raw, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "auto-promote.yaml"))
	require.NoError(t, err)
	text := string(raw)

	require.Contains(t, text, "workflows: [\"Fleet E2E (live GitHub)\"]",
		"the trigger must name the live fleet workflow exactly")
	require.Contains(t, text, "types: [completed]",
		"the decision runs on fleet completion, not on request or other events")
}

// TestAutoPromoteWorkflow_ThreadsTheValidatedCommit asserts the resolve job
// exposes the evidence-bound candidate commit and the promote job consumes it.
func TestAutoPromoteWorkflow_ThreadsTheValidatedCommit(t *testing.T) {
	wf := readAutoPromoteWorkflow(t)

	resolve := wf.Jobs["resolve"]
	require.Equal(t, "${{ steps.compute.outputs.candidate_sha }}", resolve.Outputs["candidate_sha"],
		"the resolve job must expose the evidence-bound candidate commit")

	rcStep := wf.workflowStep(t, "promote", "rc")
	require.Equal(t, "${{ needs.resolve.outputs.candidate_sha }}", rcStep.Env["CANDIDATE_SHA"],
		"the promote job must receive the validated commit to re-verify against the rc tag")
	require.Contains(t, rcStep.Run, "refs/tags/$RC_VERSION^{commit}",
		"the rc step must peel the tag to a commit, not read a ref name")
	require.Contains(t, rcStep.Run, `[ "$SHA" != "$CANDIDATE_SHA" ]`,
		"the rc step must fail closed when the tag moved off the validated commit")
}

// stubGitDir builds a read-only git stub: a fake git executable that answers
// only the two invocations the promote job's rc-resolution step makes (a
// verify probe and a ^{commit} peel). No repository is created, nothing is
// staged or tagged, and no inherited Git setting can leak in: the only git on
// PATH is this stub.
func stubGitDir(t *testing.T, tagState string) string {
	t.Helper()

	const validated = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const movedTo = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	var peel string
	var verifyExit int
	switch tagState {
	case "matching":
		peel, verifyExit = validated, 0
	case "moved":
		peel, verifyExit = movedTo, 0
	case "missing":
		peel, verifyExit = "", 1
	default:
		t.Fatalf("unknown tag state %q", tagState)
	}

	stub := t.TempDir()
	script := "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		// Existence probe: git rev-parse -q --verify refs/tags/<rc>
		"*--verify*) exit " + strconv.Itoa(verifyExit) + " ;;\n" +
		// Peel: git rev-parse refs/tags/<rc>^{commit}
		"*^{commit}*) [ -n \"" + peel + "\" ] && echo \"" + peel + "\" || exit 1 ;;\n" +
		"*) echo \"unexpected git invocation: $*\" >&2; exit 64 ;;\n" +
		"esac\n"
	require.NoError(t, os.WriteFile(filepath.Join(stub, "git"), []byte(script), 0o700))
	return stub
}

// runRcResolveStep runs the promote job's rc-resolution step with the stub git
// first on PATH and asserts on the step's GITHUB_OUTPUT, not its log wording:
// success must expose exactly the fleet-validated commit; any mismatch must
// fail closed with no sha exposed for signing or publication.
func runRcResolveStep(t *testing.T, step, tagState string) (string, []string) {
	t.Helper()

	const validated = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	workDir := t.TempDir()
	outputPath := filepath.Join(workDir, "github_output")
	require.NoError(t, os.WriteFile(outputPath, nil, 0o600))

	script := "#!/usr/bin/env bash\nset -euo pipefail\n" + step
	scriptFile := filepath.Join(t.TempDir(), "step.sh")
	require.NoError(t, os.WriteFile(scriptFile, []byte(script), 0o700))

	cmd := exec.Command("bash", scriptFile)
	cmd.Dir = workDir
	// Allowlisted environment: the stub git shadows any real git, and no other
	// inherited variable reaches the step.
	cmd.Env = []string{
		"PATH=" + stubGitDir(t, tagState) + ":" + os.Getenv("PATH"),
		"HOME=" + workDir,
		"GITHUB_OUTPUT=" + outputPath,
		"RC_VERSION=v2.3.4-rc.7",
		"CANDIDATE_SHA=" + validated,
	}
	_, _ = cmd.CombinedOutput()
	exitCode := cmd.ProcessState.ExitCode()
	if exitCode == 0 {
		// A zero exit with no exposed sha would be a silent broken contract.
		require.NotEmpty(t, readAll(t, outputPath), "success must expose the resolved commit")
	}
	return strconv.Itoa(exitCode), readGitHubOutputLines(t, outputPath)
}

func readGitHubOutputLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var lines []string
	for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// TestAutoPromoteWorkflow_RcStepFailsClosedOnMovedOrMissingTag exercises the
// promote job's rc resolution against the stub git: the tag must peel to the
// fleet-validated commit before the release can proceed, and a mismatch must
// never expose a sha to signing or publication.
func TestAutoPromoteWorkflow_RcStepFailsClosedOnMovedOrMissingTag(t *testing.T) {
	step := readAutoPromoteWorkflow(t).workflowStep(t, "promote", "rc")

	for _, tc := range []struct {
		name     string
		tagState string
		wantExit string
	}{
		{"matching tag anchors the validated commit", "matching", "0"},
		{"moved tag fails closed", "moved", "1"},
		{"missing tag fails closed", "missing", "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exit, lines := runRcResolveStep(t, step.Run, tc.tagState)
			require.Equal(t, tc.wantExit, exit, "step exit code")
			if tc.wantExit == "0" {
				require.Equal(t, []string{"sha=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, lines,
					"success exposes exactly the fleet-validated commit")
			} else {
				require.Empty(t, lines, "a mismatch must not expose a sha for signing or publication")
			}
		})
	}
}
