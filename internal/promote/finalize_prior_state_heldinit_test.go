package promote

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stablekernel/cascade/internal/config"
	"github.com/stablekernel/cascade/internal/statewrite"
	"github.com/stretchr/testify/require"
)

// heldInitFlatManifest is a flat manifest whose prod leaf is ABSENT: the
// promotion plans test then prod, but prod has never recorded state.
const heldInitFlatManifest = `ci:
  config:
    environments: [dev, test, prod]
  state:
    dev:
      sha: "1010"
      version: v1.0.0-rc.2
    test:
      sha: "1111"
      version: v1.0.0-rc.1
`

// heldInitComponentManifest is the same shape for a component-scoped
// promotion: chart.test recorded, chart.prod absent.
const heldInitComponentManifest = `ci:
  config:
    environments: [dev, test, prod]
    components:
      chart:
        path: services/chart
        tag_grammar:
          prefix: chart-v
  state:
    components:
      chart:
        test:
          sha: "1111"
          version: chart-v1.0.4-rc.0
`

// heldInitPromotions plans the two-hop ladder: test advances to 1010…, prod
// to 1212…. prod's pre-operation revision is the empty revision: its leaf is
// absent when the plan was computed.
func heldInitPromotions() []EnvPromotion {
	return []EnvPromotion{
		{Environment: "test", SourceEnv: "dev", SHA: "1010101010101010101010101010101010101010", Version: "chart-v1.0.5-rc.0", NeedsDeploy: true,
			ExpectedDeploys: []string{"api"}, RollbackSHA: "1111"},
		{Environment: "prod", SourceEnv: "test", SHA: "1212121212121212121212121212121212121212", Version: "chart-v1.0.5-rc.1", NeedsDeploy: true,
			ExpectedDeploys: []string{"api"}},
	}
}

// heldInitFinalizer builds a deploy-only finalizer for the held-init ladder
// with the test hop proven and the prod hop failed (held): prod is therefore
// NOT a destination of this finalization's write, and its absent leaf must
// stay absent on the remote.
func heldInitFinalizer(t *testing.T, client statewrite.ContentsClient, manifestPath, component string) *Finalizer {
	t.Helper()
	var fin *Finalizer
	var err error
	if component != "" {
		fin, err = NewFinalizer(manifestPath, "prod", WithComponent(component), WithClock(fixedClock()), withContentsClient(client))
	} else {
		fin, err = NewFinalizer(manifestPath, "prod", WithClock(fixedClock()), withContentsClient(client))
	}
	require.NoError(t, err)
	fin.SetActor("promoter")
	fin.SetPromotionResult(mustDeployOnlyResult(t, manifestPath, heldInitPromotions()))
	cli, err := executableSHA256()
	require.NoError(t, err)
	fin.EnableDeployOnlyV1(mustPlanDigest(t, manifestPath, heldInitPromotions()), cli)
	fin.SetPairResult("test", "api", "success")
	fin.SetPairResult("prod", "api", "failure")
	fin.SetRollbackResult("test", "api", "skipped")
	fin.SetRollbackResult("prod", "api", "skipped")
	return fin
}

// flatTrunkState parses trunk bytes the flat way and returns the state map.
func flatTrunkState(t *testing.T, trunk []byte) map[string]*config.EnvState {
	t.Helper()
	body, err := config.ParseManifestBytes(trunk, "ci")
	require.NoError(t, err)
	return body.State
}

// requireFlatEnvAbsent asserts the raw trunk bytes carry no row for env: a
// raw-byte check, because ParseManifestBytes materializes synthetic rows for
// declared environments and could never answer an absence question.
func requireFlatEnvAbsent(t *testing.T, trunk []byte, env string) {
	t.Helper()
	require.NotContains(t, string(trunk), env+":",
		"the held destination's absent leaf must stay absent: no row is materialized")
}

// componentTrunkEnv reads one component env leaf out of trunk bytes.
func componentTrunkEnv(t *testing.T, trunk []byte, component, env string) *config.EnvState {
	t.Helper()
	state, err := config.ReadComponentState(trunk, "ci", component)
	require.NoError(t, err)
	if state == nil {
		return nil
	}
	return state[env]
}

// TestFinalizer_StateMerge_AbsentHeldDestinationStaysAbsent proves the
// blocker shape: a destination the promotion held (its hop failed) never
// gains a state row on the remote — not on the first fetch and not on a 409
// retry — and the proven hop's success still lands. The merge must not
// materialize the absent leaf, and it must not refuse the whole merge over a
// destination it does not write.
func TestFinalizer_StateMerge_AbsentHeldDestinationStaysAbsent(t *testing.T) {
	t.Setenv("GITHUB_REPOSITORY", "owner/repo")
	t.Setenv("GITHUB_SERVER_URL", "https://github.com")
	t.Setenv("GITHUB_REF", "refs/heads/main")

	t.Run("flat first fetch", func(t *testing.T) {
		client := &steadyClient{trunk: []byte(heldInitFlatManifest), sha: "sha-initial"}
		path := filepath.Join(t.TempDir(), "manifest.yaml")
		require.NoError(t, os.WriteFile(path, []byte(heldInitFlatManifest), 0644))
		fin := heldInitFinalizer(t, client, path, "")
		require.NoError(t, fin.updateState())
		require.NoError(t, fin.writeStateViaAPI("chore: update state"),
			"a held destination the finalization does not write must not refuse the merge")
		require.Equal(t, 1, client.puts)
		state := flatTrunkState(t, client.trunk)
		require.Equal(t, "1010101010101010101010101010101010101010", state["test"].SHA,
			"the proven hop's success is recorded")
		requireFlatEnvAbsent(t, client.trunk, "prod")
	})

	t.Run("component first fetch", func(t *testing.T) {
		client := &steadyClient{trunk: []byte(heldInitComponentManifest), sha: "sha-initial"}
		path := filepath.Join(t.TempDir(), "manifest.yaml")
		require.NoError(t, os.WriteFile(path, []byte(heldInitComponentManifest), 0644))
		fin := heldInitFinalizer(t, client, path, "chart")
		require.NoError(t, fin.updateState())
		require.NoError(t, fin.writeStateViaAPI("chore: update state"))
		require.Equal(t, 1, client.puts)
		require.Equal(t, "1010101010101010101010101010101010101010", componentTrunkEnv(t, client.trunk, "chart", "test").SHA)
		require.Nil(t, componentTrunkEnv(t, client.trunk, "chart", "prod"),
			"the held destination's absent component leaf stays absent")
	})

	t.Run("component 409 retry", func(t *testing.T) {
		// The concurrent writer commits an initialized chart.prod between the
		// first PUT and the retry; the retry must record the proven test hop
		// and leave the writer's prod row alone — never refuse the merge over
		// a destination this finalization does not write, and never claim the
		// failed destination for itself.
		winner := strings.Replace(heldInitComponentManifest,
			"        test:\n          sha: \"1111\"",
			"        prod:\n          sha: \"ffffffffffffffffffffffffffffffffffffffff\"\n        test:\n          sha: \"1111\"", 1)
		require.NotEqual(t, heldInitComponentManifest, winner, "writer injection must change the fixture")
		client := &conflictOnceClient{trunk: []byte(heldInitComponentManifest), sha: "sha-initial", injectYAML: winner}
		path := filepath.Join(t.TempDir(), "manifest.yaml")
		require.NoError(t, os.WriteFile(path, []byte(heldInitComponentManifest), 0644))
		fin := heldInitFinalizer(t, client, path, "chart")
		require.NoError(t, fin.updateState())
		require.NoError(t, fin.writeStateViaAPI("chore: update state"),
			"a concurrent writer initializing a held destination must not refuse the retry")
		require.Equal(t, 2, client.puts, "the 409'd PUT is retried once")
		require.Equal(t, "1010101010101010101010101010101010101010", componentTrunkEnv(t, client.trunk, "chart", "test").SHA,
			"the proven hop's success survives the retry")
		require.Equal(t, "ffffffffffffffffffffffffffffffffffffffff", componentTrunkEnv(t, client.trunk, "chart", "prod").SHA,
			"the concurrent writer's initialized prod row is preserved verbatim")
	})
}

// TestFinalizer_StateMerge_BaselineIsTheLoadedStateNotADiskReread proves the
// validated baseline is the state the finalizer loaded at construction, never
// a second disk read: a manifest file rewritten after NewFinalizer (and a
// trunk matching the rewrite) must not turn into a silently blessed
// overwrite — the merge refuses against the loaded prior state instead.
func TestFinalizer_StateMerge_BaselineIsTheLoadedStateNotADiskReread(t *testing.T) {
	t.Setenv("GITHUB_REPOSITORY", "owner/repo")
	t.Setenv("GITHUB_SERVER_URL", "https://github.com")
	t.Setenv("GITHUB_REF", "refs/heads/main")

	const flatLoaded = `ci:
  config:
    environments: [dev, test, prod]
  state:
    dev:
      sha: "1010"
      version: v1.0.0-rc.2
    prod:
      sha: "1212"
      version: v1.0.0-rc.0
`
	flatMoved := strings.Replace(flatLoaded, "1212", "9999", 1)
	require.NotEqual(t, flatLoaded, flatMoved)

	t.Run("flat", func(t *testing.T) {
		client := &steadyClient{trunk: []byte(flatMoved), sha: "sha-remote"}
		path := filepath.Join(t.TempDir(), "manifest.yaml")
		require.NoError(t, os.WriteFile(path, []byte(flatLoaded), 0644))
		fin := priorStateFinalizer(t, client, flatLoaded)
		// The local file moves after the finalizer loaded it — the loaded
		// state, not the new bytes, is what the promotion validated.
		require.NoError(t, os.WriteFile(path, []byte(flatMoved), 0644))
		require.NoError(t, fin.updateState())
		err := fin.writeStateViaAPI("chore: update state")
		require.Error(t, err, "the fetched trunk must be proved against the loaded prior state, not a disk reread")
		require.Contains(t, err.Error(), "concurrent change")
		require.Zero(t, client.puts, "the moved destination must not be overwritten")
	})

	t.Run("component", func(t *testing.T) {
		loaded := strings.Replace(publishedComponentManifest,
			"sha: apirel1\n          version: api-v1.0.0",
			"sha: apirel0\n          version: api-v0.9.0", 1)
		moved := strings.Replace(loaded,
			"sha: apirel0\n          version: api-v0.9.0",
			"sha: hijacked\n          version: api-v0.0.1", 1)
		require.NotEqual(t, loaded, moved)

		client := &steadyClient{trunk: []byte(moved), sha: "sha-remote"}
		path := filepath.Join(t.TempDir(), "manifest.yaml")
		require.NoError(t, os.WriteFile(path, []byte(loaded), 0644))
		fin, err := NewFinalizer(path, "prod", WithComponent("api"), WithClock(fixedClock()), withContentsClient(client))
		require.NoError(t, err)
		fin.SetActor("promoter")
		promotions := []EnvPromotion{{
			Environment: "prod", SourceEnv: "dev", SHA: "apirel2", Version: "api-v1.1.0", NeedsDeploy: true,
			ExpectedDeploys: []string{"svc"}, RollbackSHA: "apirel0", RollbackVersion: "api-v0.9.0",
		}}
		fin.SetPromotionResult(mustDeployOnlyResult(t, path, promotions))
		cli, err := executableSHA256()
		require.NoError(t, err)
		fin.EnableDeployOnlyV1(mustPlanDigest(t, path, promotions), cli)
		fin.SetPairResult("prod", "svc", "success")
		fin.SetRollbackResult("prod", "svc", "skipped")

		// The component subtree moves on disk after construction; the merge
		// must still prove the fetched leaf against the loaded apirel0 row.
		require.NoError(t, os.WriteFile(path, []byte(moved), 0644))
		require.NoError(t, fin.updateState())
		err = fin.writeStateViaAPI("chore: update state")
		require.Error(t, err, "the fetched component leaf must be proved against the loaded prior state, not a disk reread")
		require.Contains(t, err.Error(), "concurrent change")
		require.Zero(t, client.puts, "the moved component leaf must not be overwritten")
	})
}
