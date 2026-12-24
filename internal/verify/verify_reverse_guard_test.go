package verify

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stablekernel/cascade/internal/generate"
)

// The plain → own → plain reverse transition (#749), seen through the real
// verify engine: a tree that still carries the managed own companion
// (pin-reconcile.yaml) cannot be verified in plain mode while the manifest
// enables reconcile — the plain plan restores the ACTIVE adopting downstream
// companion beside the still-active own writer. The refusal is operational
// (the check cannot run), never a clean exit, and --allow-orphans cannot waive
// it because the guard lives in the shared Plan, before the orphan scan.

// exitCodeOf reads the verify exit contract through the interface main.go uses.
func exitCodeOf(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	ec, ok := err.(interface{ ExitCode() int })
	require.True(t, ok, "verify errors must carry the exit contract, got %T", err)
	return ec.ExitCode()
}

func TestRun_PlainVerifyRefusesLingeringOwnCompanion(t *testing.T) {
	// The fixture materializes the full --own-repo plan, including the own
	// companion, with reconcile enabled: exactly the reverse-transition state.
	dir := newOwnRepoReconcileRepo(t)
	_, err := os.Stat(filepath.Join(dir, generate.OwnRepoCompanionPath))
	require.NoError(t, err, "fixture must carry the own companion")

	run := func(o Options) (string, error) {
		var stdout, stderr strings.Builder
		err := Run(o, &stdout, &stderr)
		return stderr.String(), err
	}

	// Plain verify refuses, as an operational failure — not drift and never a
	// clean exit — naming the companion and the explicit retirement step.
	stderr, err := run(opts(dir))
	require.Error(t, err, "plain verify must refuse the reverse-transition state")
	assert.NotErrorIs(t, err, ErrDrift)
	assert.Equal(t, 2, exitCodeOf(t, err), "the refusal is operational: the check cannot run")
	assert.Contains(t, err.Error(), generate.OwnRepoCompanionPath)
	assert.Contains(t, err.Error(), "Retire the own companion explicitly")
	assert.NotContains(t, stderr, "orphaned", "the guard is not an orphan report")

	// --allow-orphans cannot waive the refusal: the guard lives in the shared
	// Plan, ahead of the orphan scan.
	stderrAllow, err := run(func() Options { o := opts(dir); o.AllowOrphans = true; return o }())
	require.Error(t, err, "--allow-orphans must not bypass the reverse-transition refusal")
	assert.Equal(t, 2, exitCodeOf(t, err))
	assert.Contains(t, err.Error(), generate.OwnRepoCompanionPath)
	assert.NotContains(t, stderrAllow, "orphaned")

	// Retiring the own companion explicitly unblocks the check: the state is
	// no longer refused. The tree still carries own-repo bytes, so the plain
	// verify now reports ordinary byte drift (exit 1) — not the refusal — and
	// after the plain regeneration lands, it verifies clean.
	require.NoError(t, os.Remove(filepath.Join(dir, generate.OwnRepoCompanionPath)))
	_, err = run(opts(dir))
	require.Error(t, err, "own-repo bytes under a plain verify are ordinary drift")
	assert.ErrorIs(t, err, ErrDrift)
	assert.NotContains(t, err.Error(), "Retire the own companion explicitly")

	require.NoError(t, materializePlan(t, dir, false))
	_, err = run(opts(dir))
	require.NoError(t, err, "a regenerated plain tree verifies clean after the retirement")
}

// materializePlan renders the plan for dir in the given mode and writes every
// planned file, mirroring what generate-workflow would leave on disk.
func materializePlan(t *testing.T, dir string, ownRepo bool) error {
	t.Helper()
	po := planOpts(dir)
	po.OwnRepo = ownRepo
	planned, err := generate.Plan(po)
	if err != nil {
		return err
	}
	for _, p := range planned {
		path := p.Path
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(p.Content), 0o644); err != nil { //nolint:gosec // test fixture tree.
			return err
		}
	}
	return nil
}
