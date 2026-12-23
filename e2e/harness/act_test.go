package harness

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
)

// frameDockerStream builds a single Docker hijacked-attach frame: an 8-byte
// header (1-byte stream type, 3 zero padding bytes, big-endian uint32 length)
// followed by the payload. This is the exact framing a TTY-less container exec
// produces on CI Linux, and the framing a raw io.Copy would leave interspersed
// in the captured logs.
func frameDockerStream(t *testing.T, stream stdcopy.StdType, payload string) []byte {
	t.Helper()
	var buf bytes.Buffer
	header := make([]byte, dockerStreamHeaderLen)
	header[0] = byte(stream)
	binary.BigEndian.PutUint32(header[4:], uint32(len(payload)))
	buf.Write(header)
	buf.WriteString(payload)
	return buf.Bytes()
}

// TestReadDemuxedStream_MultiplexedFramesAreCleaned is the load-bearing proof
// for the CI-only act-output corruption: it feeds a hand-constructed MULTIPLEXED
// stream (stdout + stderr frames, each carrying Docker's 8-byte header) through
// readDemuxedStream and asserts the result is clean text with the streams merged
// and NO header bytes left behind. Before the demux fix the capture used a raw
// io.Copy, so these header bytes would remain interspersed and corrupt the JSON
// the act parser consumes.
func TestReadDemuxedStream_MultiplexedFramesAreCleaned(t *testing.T) {
	t.Parallel()

	stdoutPayload := "hello world\n"
	stderrPayload := `{"level":"info","msg":"Using docker host..."}` + "\n"

	var raw bytes.Buffer
	raw.Write(frameDockerStream(t, stdcopy.Stdout, stdoutPayload))
	raw.Write(frameDockerStream(t, stdcopy.Stderr, stderrPayload))

	got, err := readDemuxedStream(bytes.NewReader(raw.Bytes()))
	require.NoError(t, err)

	// stdout and stderr are merged into a single clean log buffer.
	assert.Contains(t, got, "hello world")
	assert.Contains(t, got, `{"level":"info","msg":"Using docker host..."}`)

	// No Docker stream-header bytes survive. \x02\x00 is the stderr-frame
	// header signature seen leading the corrupted CI logs; \x01\x00 is stdout.
	assert.NotContains(t, got, "\x02\x00")
	assert.NotContains(t, got, "\x01\x00")
	assert.False(t, strings.ContainsRune(got, '\x00'), "no NUL padding bytes should remain")
}

// TestReadDemuxedStream_RawStreamPassesThrough verifies a raw (TTY) attach with
// no Docker framing is returned unchanged, so the demux path never mangles an
// already-clean stream (the Docker Desktop / TTY case).
func TestReadDemuxedStream_RawStreamPassesThrough(t *testing.T) {
	t.Parallel()

	raw := `{"level":"info","msg":"already clean"}` + "\nplain line\n"
	got, err := readDemuxedStream(strings.NewReader(raw))
	require.NoError(t, err)
	assert.Equal(t, raw, got)
}

// TestReadDemuxedStream_NilReader confirms a nil reader yields empty output
// rather than panicking (the Exec call can return a nil reader).
func TestReadDemuxedStream_NilReader(t *testing.T) {
	t.Parallel()

	got, err := readDemuxedStream(nil)
	require.NoError(t, err)
	assert.Empty(t, got)
}

// TestLooksMultiplexed table-checks the frame-header detector that gates demux:
// a valid stdout/stderr frame is multiplexed; raw JSON, short input, bad
// padding, an unknown stream type, and an overrunning length are not.
func TestLooksMultiplexed(t *testing.T) {
	t.Parallel()

	validFrame := frameDockerStream(t, stdcopy.Stdout, "hello world\n")
	badPadding := append([]byte{1, 1, 0, 0, 0, 0, 0, 3}, []byte("abc")...)
	unknownType := append([]byte{9, 0, 0, 0, 0, 0, 0, 3}, []byte("abc")...)
	overrun := []byte{1, 0, 0, 0, 0, 0, 0, 255}

	tests := []struct {
		name string
		data []byte
		want bool
	}{
		{name: "valid stdout frame", data: validFrame, want: true},
		{name: "raw json is not framed", data: []byte(`{"level":"info"}`), want: false},
		{name: "shorter than header", data: []byte{1, 0, 0}, want: false},
		{name: "non-zero padding", data: badPadding, want: false},
		{name: "unknown stream type", data: unknownType, want: false},
		{name: "length overruns buffer", data: overrun, want: false},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, looksMultiplexed(tt.data))
		})
	}
}

func TestActRunner_Start(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	// Cold-image pulls can exceed two minutes on a fresh runner; match the
	// RunWorkflow test's five-minute budget so the bare-start test does not flake
	// on the first image pull.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	runner, err := NewActRunner(ctx, "", "", "", nil)
	require.NoError(t, err)
	defer func() { _ = runner.Terminate(ctx) }()

	assert.NotNil(t, runner.container)
}

func TestActRunner_RunWorkflow(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	runner, err := NewActRunner(ctx, "", "", "", nil)
	require.NoError(t, err)
	defer func() { _ = runner.Terminate(ctx) }()

	// Simple test workflow
	workflowContent := `
name: Simple Test
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - name: Echo
        run: echo "Hello from act"
`

	result, err := runner.RunWorkflow(ctx, RunOpts{
		WorkflowContent: workflowContent,
		Event:           "push",
	})
	require.NoError(t, err)
	assert.Equal(t, "success", result.Conclusion)
	assert.Contains(t, result.Logs, "Hello from act")
}

func TestEventFileArgs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		eventPath string
		want      []string
	}{
		{
			name:      "no event path yields no flag",
			eventPath: "",
			want:      nil,
		},
		{
			name:      "event path yields -e flag",
			eventPath: eventFilePath,
			want:      []string{"-e", eventFilePath},
		},
		{
			name:      "custom event path is passed through",
			eventPath: "/tmp/other-event.json",
			want:      []string{"-e", "/tmp/other-event.json"},
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, eventFileArgs(tt.eventPath))
		})
	}
}

// TestBuildActArgs_EventFlag verifies the act command picks up `-e <file>` when
// an event payload was written, and omits it otherwise, without requiring a
// real act run or container.
func TestBuildActArgs_EventFlag(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		opts         RunOpts
		eventPath    string
		wantContains []string
		wantOmits    []string
	}{
		{
			name:         "event payload adds -e flag",
			opts:         RunOpts{},
			eventPath:    eventFilePath,
			wantContains: []string{"-e " + eventFilePath},
		},
		{
			name:      "no event payload omits -e flag",
			opts:      RunOpts{},
			eventPath: "",
			wantOmits: []string{"-e"},
		},
		{
			name:         "event flag coexists with env and inputs",
			opts:         RunOpts{Env: map[string]string{"FOO": "bar"}, Inputs: map[string]string{"k": "v"}},
			eventPath:    eventFilePath,
			wantContains: []string{"-e " + eventFilePath, "--env FOO=bar", "--input k=v"},
		},
	}

	a := &ActRunner{}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			args := a.buildActArgs(tt.opts, tt.eventPath)
			for _, want := range tt.wantContains {
				assert.Contains(t, args, want)
			}
			for _, omit := range tt.wantOmits {
				assert.NotContains(t, args, omit)
			}
		})
	}
}

// TestDispatchInputsEventJSON verifies the synthesized workflow_dispatch payload
// embeds the run's inputs under a top-level "inputs" key (the shape act reads to
// seed github.event.inputs) and is empty when there are no inputs.
func TestDispatchInputsEventJSON(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		inputs map[string]string
		want   string
	}{
		{
			name:   "no inputs yields empty payload",
			inputs: nil,
			want:   "",
		},
		{
			name:   "empty map yields empty payload",
			inputs: map[string]string{},
			want:   "",
		},
		{
			name: "hotfix dry-run inputs are embedded under inputs key (keys sorted)",
			inputs: map[string]string{
				"commit":     "abc123",
				"target_env": "test",
				"dry_run":    "true",
			},
			want: `{"inputs":{"commit":"abc123","dry_run":"true","target_env":"test"}}`,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, dispatchInputsEventJSON(tt.inputs))
		})
	}
}

// TestResolveEventJSON verifies an explicit EventJSON always wins, a
// workflow_dispatch with inputs synthesizes the inputs payload, and all other
// runs resolve to no event file.
func TestResolveEventJSON(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		opts RunOpts
		want string
	}{
		{
			name: "explicit event json wins over synthesized payload",
			opts: RunOpts{
				Event:     "workflow_dispatch",
				EventJSON: `{"action":"closed"}`,
				Inputs:    map[string]string{"dry_run": "true"},
			},
			want: `{"action":"closed"}`,
		},
		{
			name: "workflow_dispatch with inputs synthesizes inputs payload",
			opts: RunOpts{
				Event:  "workflow_dispatch",
				Inputs: map[string]string{"dry_run": "true", "target_env": "test"},
			},
			want: `{"inputs":{"dry_run":"true","target_env":"test"}}`,
		},
		{
			name: "workflow_dispatch without inputs yields no event file",
			opts: RunOpts{Event: "workflow_dispatch"},
			want: "",
		},
		{
			name: "non-dispatch event without explicit json yields no event file",
			opts: RunOpts{
				Event:  "push",
				Inputs: map[string]string{"dry_run": "true"},
			},
			want: "",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, resolveEventJSON(tt.opts))
		})
	}
}

func TestNormalizeWorkflowResult(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		jobs           map[string]*JobResultExtended
		workflowPath   string
		exitCode       int
		wantConclusion string
		wantErr        bool
	}{
		{
			name:           "successful run with jobs stays success",
			jobs:           map[string]*JobResultExtended{"build": {Name: "build", Conclusion: "success"}},
			workflowPath:   ".github/workflows/orchestrate.yaml",
			exitCode:       0,
			wantConclusion: "success",
			wantErr:        false,
		},
		{
			name:           "targeted workflow with zero jobs is a failure",
			jobs:           map[string]*JobResultExtended{},
			workflowPath:   ".github/workflows/orchestrate.yaml",
			exitCode:       0,
			wantConclusion: "failure",
			wantErr:        true,
		},
		{
			name:           "non-zero exit is a failure",
			jobs:           map[string]*JobResultExtended{"build": {Name: "build"}},
			workflowPath:   ".github/workflows/orchestrate.yaml",
			exitCode:       1,
			wantConclusion: "failure",
			wantErr:        true,
		},
		{
			name:           "no targeted workflow path tolerates zero jobs",
			jobs:           map[string]*JobResultExtended{},
			workflowPath:   "",
			exitCode:       0,
			wantConclusion: "success",
			wantErr:        false,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := &ExtendedWorkflowResult{Conclusion: "success", Jobs: tt.jobs}
			normalizeWorkflowResult(result, tt.workflowPath, tt.exitCode)
			assert.Equal(t, tt.wantConclusion, result.Conclusion)
			if tt.wantErr {
				assert.NotEmpty(t, result.Error)
			} else {
				assert.Empty(t, result.Error)
			}
		})
	}
}

// scriptedExec is a per-call response the fake execer hands back: an exit code
// and the text the returned reader yields. The install path keys its decisions
// off both, so the fake must control them independently.
type scriptedExec struct {
	exitCode int
	output   string
}

// fakeExecer is a containerExecer that scripts responses without Docker. It
// classifies each call as an install (the curl|bash command), a verify
// (`command -v act`) or a version capture (`act --version`) by inspecting the
// command string, and pops the next scripted response from the matching queue.
// An exhausted version queue defaults to a canned version line so existing
// install tests need no version scripting; the dedicated version tests script
// it explicitly. This lets the tests drive the transient-failure and
// binary-missing paths deterministically.
type fakeExecer struct {
	installResponses []scriptedExec
	verifyResponses  []scriptedExec
	versionResponses []scriptedExec
	installCalls     int
	verifyCalls      int
	versionCalls     int
}

func (f *fakeExecer) Exec(_ context.Context, cmd []string, _ ...tcexec.ProcessOption) (int, io.Reader, error) {
	joined := strings.Join(cmd, " ")
	switch {
	case strings.Contains(joined, "command -v act"):
		resp := f.verifyResponses[f.verifyCalls]
		f.verifyCalls++
		return resp.exitCode, strings.NewReader(resp.output), nil
	case strings.Contains(joined, "act --version"):
		if f.versionCalls >= len(f.versionResponses) {
			return 0, strings.NewReader("act version 1.2.3\n"), nil
		}
		resp := f.versionResponses[f.versionCalls]
		f.versionCalls++
		return resp.exitCode, strings.NewReader(resp.output), nil
	default:
		resp := f.installResponses[f.installCalls]
		f.installCalls++
		return resp.exitCode, strings.NewReader(resp.output), nil
	}
}

// noInstallBackoff zeroes the install retry pause for the duration of a test so
// the retry path runs instantly. These install tests therefore do not call
// t.Parallel: they share the package-level backoff var.
func noInstallBackoff(t *testing.T) {
	t.Helper()
	prev := actInstallBackoff
	actInstallBackoff = func(int) time.Duration { return 0 }
	t.Cleanup(func() { actInstallBackoff = prev })
}

// TestInstallActWithVerify_TransientInstallFailureThenSuccess proves the install
// path survives a transient non-zero curl|bash exit: the first attempt fails
// (the silent-non-zero-exit footgun this code closes), and a clean retry
// installs and verifies act. Before the fix the discarded exit code let a failed
// install masquerade as success, so the first real workflow run died with
// `bash: act: command not found`.
func TestInstallActWithVerify_TransientInstallFailureThenSuccess(t *testing.T) {
	noInstallBackoff(t)

	fake := &fakeExecer{
		installResponses: []scriptedExec{
			{exitCode: 1, output: "curl: (28) timed out"},
			{exitCode: 0, output: ""},
		},
		verifyResponses: []scriptedExec{
			{exitCode: 0, output: "/usr/local/bin/act"},
		},
	}

	version, err := installActWithVerify(context.Background(), fake, 3)
	require.NoError(t, err)
	assert.Equal(t, 2, fake.installCalls, "install should be retried once after the transient failure")
	assert.Equal(t, 1, fake.verifyCalls, "verify runs once, after the successful install")
	assert.Equal(t, "1.2.3", version, "the captured version is a canonical token feeding the diagnostic's runner identity")
}

// TestInstallActWithVerify_BinaryMissingThenRecovers proves the install path
// does not trust a zero-exit install alone. The first attempt's install exits 0
// but `command -v act` cannot resolve the binary (a partial or interrupted
// install), so the attempt is rejected and retried; the second attempt both
// installs and verifies cleanly.
func TestInstallActWithVerify_BinaryMissingThenRecovers(t *testing.T) {
	noInstallBackoff(t)

	fake := &fakeExecer{
		installResponses: []scriptedExec{
			{exitCode: 0, output: ""},
			{exitCode: 0, output: ""},
		},
		verifyResponses: []scriptedExec{
			{exitCode: 1, output: ""},
			{exitCode: 0, output: "/usr/local/bin/act"},
		},
	}

	version, err := installActWithVerify(context.Background(), fake, 3)
	require.NoError(t, err)
	assert.Equal(t, 2, fake.installCalls, "install should be retried after the binary check failed")
	assert.Equal(t, 2, fake.verifyCalls, "verify runs once per attempt")
	assert.Equal(t, "1.2.3", version)
}

// TestCaptureActVersion_RejectsNonCanonicalOutput proves the version capture
// returns only a canonical token parsed from act's fixed banner: banner-less,
// canary-bearing or free-form output errors, so the diagnostic receipt renders
// unknown instead of echoing raw runner output. Rejection is asserted on
// captureActVersion directly: the wrapper deliberately treats a rejected
// capture as non-fatal, so it returns no error to assert here.
func TestCaptureActVersion_RejectsNonCanonicalOutput(t *testing.T) {
	cases := []struct {
		name    string
		output  string
		want    string
		wantErr bool
	}{
		{name: "canonical banner", output: "act version 0.2.70\n", want: "0.2.70"},
		{name: "canonical with prerelease", output: "act version 1.2.3-rc.1\n", want: "1.2.3-rc.1"},
		{name: "missing banner", output: "1.2.3\n", wantErr: true},
		{name: "banner with canary", output: "act version VERSION_CANARY\n", wantErr: true},
		{name: "banner with spaces", output: "act version not a version\n", wantErr: true},
		{name: "empty output", output: "\n", wantErr: true},
		{name: "oversized token", output: "act version 1.2.3-" + strings.Repeat("x", 80) + "\n", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeExecer{
				versionResponses: []scriptedExec{{exitCode: 0, output: tc.output}},
			}
			version, err := captureActVersion(context.Background(), fake)
			if tc.wantErr {
				require.Error(t, err)
				assert.Empty(t, version, "a rejected capture must not hand back raw output")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, version)
		})
	}
}

// TestInstallActWithVerify_RejectedVersionCaptureIsNonfatal preserves the
// wrapper's deliberate mapping: a rejected version capture leaves the install
// itself verified, so runner startup continues with ("", nil) and only the
// diagnostic's runner identity stays unknown. Promoting the capture error to a
// failure would needlessly retry or abort an install that already succeeded.
func TestInstallActWithVerify_RejectedVersionCaptureIsNonfatal(t *testing.T) {
	noInstallBackoff(t)

	fake := &fakeExecer{
		installResponses: []scriptedExec{{exitCode: 0, output: ""}},
		verifyResponses:  []scriptedExec{{exitCode: 0, output: "/usr/local/bin/act"}},
		versionResponses: []scriptedExec{{exitCode: 0, output: "act version VERSION_CANARY\n"}},
	}

	version, err := installActWithVerify(context.Background(), fake, 1)
	require.NoError(t, err, "a rejected version capture must not fail the verified install")
	assert.Empty(t, version, "no unvalidated version token may reach the diagnostic receipt")
	assert.Equal(t, 1, fake.installCalls, "install runs once; a rejected capture must not trigger a retry")
	assert.Equal(t, 1, fake.verifyCalls)
	assert.Equal(t, 1, fake.versionCalls)
}

// TestInstallActWithVerify_AllAttemptsFail proves the bounded retry gives up and
// returns an error (rather than a falsely healthy runner) when every attempt
// fails, and that the failing command output is surfaced for debugging.
func TestInstallActWithVerify_AllAttemptsFail(t *testing.T) {
	noInstallBackoff(t)

	fake := &fakeExecer{
		installResponses: []scriptedExec{
			{exitCode: 1, output: "curl: (6) could not resolve host"},
			{exitCode: 1, output: "curl: (6) could not resolve host"},
			{exitCode: 1, output: "curl: (6) could not resolve host"},
		},
		verifyResponses: []scriptedExec{},
	}

	_, err := installActWithVerify(context.Background(), fake, 3)
	require.Error(t, err)
	assert.Equal(t, 3, fake.installCalls, "all attempts should be exhausted")
	assert.Contains(t, err.Error(), "could not resolve host", "failing command output should be surfaced")
}
