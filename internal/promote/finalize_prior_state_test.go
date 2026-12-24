package promote

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stablekernel/cascade/internal/statewrite"
	"github.com/stretchr/testify/require"
)

// priorStateFlatManifest is a single-component (flat) manifest whose state the
// finalize tests below promote into prod. The local file is the validated
// prior state: prod records 1212 when the promotion was planned.
const priorStateFlatManifest = `ci:
  config:
    environments: [dev, test, prod]
  state:
    dev:
      sha: "1010"
      version: v1.0.0-rc.2
    test:
      sha: "1111"
      version: v1.0.0-rc.1
    prod:
      sha: "1212"
      version: v1.0.0-rc.0
`

// priorStateFlatManifestProdDrifted is the same manifest with prod's row
// rewritten by a concurrent writer (chart.prod moved to 9999) after the
// promotion was planned and validated.
const priorStateFlatManifestProdDrifted = `ci:
  config:
    environments: [dev, test, prod]
  state:
    dev:
      sha: "1010"
      version: v1.0.0-rc.2
    test:
      sha: "1111"
      version: v1.0.0-rc.1
    prod:
      sha: "9999"
      version: v1.0.0
`

// priorStateFlatManifestDevDrifted carries an UNRELATED concurrent change: dev
// moved, prod is exactly as validated.
const priorStateFlatManifestDevDrifted = `ci:
  config:
    environments: [dev, test, prod]
  state:
    dev:
      sha: "4444"
      version: v1.0.0
    test:
      sha: "1111"
      version: v1.0.0-rc.1
    prod:
      sha: "1212"
      version: v1.0.0-rc.0
`

// driftOnceClient is a fake Contents client modeling the review-8 conflict
// shape: the first fetch serves the manifest as validated; the first PUT
// conflicts (409) because a concurrent writer committed drifted trunk bytes;
// the retry fetch serves the drifted bytes.
type driftOnceClient struct {
	initial     []byte
	initialSHA  string
	drift       []byte
	driftSHA    string
	fetches     int
	puts        int
	putContents [][]byte
}

func (c *driftOnceClient) GetContent(_, _, _ string) ([]byte, string, error) {
	c.fetches++
	if c.puts == 0 {
		return c.initial, c.initialSHA, nil
	}
	return c.drift, c.driftSHA, nil
}

func (c *driftOnceClient) PutContent(_, _, _, _, _ string, content []byte, _ statewrite.Identity) error {
	c.puts++
	c.putContents = append(c.putContents, content)
	if c.puts == 1 {
		return &statewrite.ConflictError{Err: errString("does not match 409")}
	}
	return nil
}

// steadyClient serves the same bytes on every fetch and accepts every PUT.
type steadyClient struct {
	trunk       []byte
	sha         string
	fetches     int
	puts        int
	putContents [][]byte
}

func (c *steadyClient) GetContent(_, _, _ string) ([]byte, string, error) {
	c.fetches++
	return c.trunk, c.sha, nil
}

func (c *steadyClient) PutContent(_, _, _, _, _ string, content []byte, _ statewrite.Identity) error {
	c.puts++
	c.putContents = append(c.putContents, content)
	c.trunk = content
	return nil
}

// priorStateFinalizer builds a deploy-only finalizer over a local manifest
// with a single planned prod promotion (to sha 1313, one planned deploy
// "app"), wired to the given fake Contents client through the real
// writeStateViaAPI path. The promotion result carries the deploy-only wire
// protocol — the prior-state proof is deploy-only protocol behavior — with
// the pair envelope snapshotted from the manifest's pre-operation state
// exactly as the handshake produces it.
func priorStateFinalizer(t *testing.T, client statewrite.ContentsClient, manifest string) *Finalizer {
	t.Helper()
	t.Setenv("GITHUB_REPOSITORY", "owner/repo")
	t.Setenv("GITHUB_SERVER_URL", "https://github.com")
	t.Setenv("GITHUB_REF", "refs/heads/main")

	path := filepath.Join(t.TempDir(), "manifest.yaml")
	require.NoError(t, os.WriteFile(path, []byte(manifest), 0644))
	fin, err := NewFinalizer(path, "prod", WithClock(fixedClock()), withContentsClient(client))
	require.NoError(t, err)
	fin.SetActor("promoter")
	promotions := []EnvPromotion{{
		Environment: "prod", SourceEnv: "test", SHA: "1313", Version: "v1.0.0-rc.1", NeedsDeploy: true,
		ExpectedDeploys: []string{"app"}, RollbackSHA: "1212",
	}}
	fin.SetPromotionResult(mustDeployOnlyResult(t, path, promotions))
	cli, err := executableSHA256()
	require.NoError(t, err)
	fin.EnableDeployOnlyV1(mustPlanDigest(t, path, promotions), cli)
	fin.SetPairResult("prod", "app", "success")
	fin.SetRollbackResult("prod", "app", "skipped")
	return fin
}

// putContentOf returns the bytes of the nth PUT (1-indexed).
func putContentOf(t *testing.T, contents [][]byte, n int) string {
	t.Helper()
	require.Len(t, contents, n, "expected at least %d PUT(s)", n)
	return string(contents[n-1])
}

// TestFinalizer_StateMerge_RefusesDestinationDriftOnFirstFetch proves the
// first fetch is validated too: a destination that moved on the remote after
// the promotion was validated refuses the merge before any PUT — no
// overwrite, and a rejection no retry can hide.
func TestFinalizer_StateMerge_RefusesDestinationDriftOnFirstFetch(t *testing.T) {
	client := &steadyClient{trunk: []byte(priorStateFlatManifestProdDrifted), sha: "sha-remote"}
	fin := priorStateFinalizer(t, client, priorStateFlatManifest)
	require.NoError(t, fin.updateState())

	err := fin.writeStateViaAPI("chore: update state")
	require.Error(t, err, "a destination that moved since validation must refuse the merge")
	require.Contains(t, err.Error(), "concurrent change")
	require.Contains(t, err.Error(), `environment "prod"`)
	require.Contains(t, err.Error(), "9999", "the refusal must name what the remote moved to")
	require.Zero(t, client.puts, "nothing may be PUT over a moved destination")
	require.Equal(t, 1, client.fetches, "the refusal happens on the first fetch")
}

// TestFinalizer_StateMerge_RefusesDestinationDriftOn409Retry proves the
// conflict-retry fetch is validated with the same rule: a concurrent writer
// that commits a moved prod between the first PUT and the retry must not be
// clobbered by the retry's re-applied stale state. The retry refuses the
// merge outright — the destination this promotion proved is no longer the
// remote's, so no PUT may land on top of it.
func TestFinalizer_StateMerge_RefusesDestinationDriftOn409Retry(t *testing.T) {
	client := &driftOnceClient{
		initial:    []byte(priorStateFlatManifest),
		initialSHA: "sha-initial",
		drift:      []byte(priorStateFlatManifestProdDrifted),
		driftSHA:   "sha-after-winner",
	}
	fin := priorStateFinalizer(t, client, priorStateFlatManifest)
	require.NoError(t, fin.updateState())

	err := fin.writeStateViaAPI("chore: update state")
	require.Error(t, err, "a retry fetch showing a moved destination must refuse, not overwrite")
	require.Contains(t, err.Error(), "concurrent change")
	require.Contains(t, err.Error(), "9999", "the refusal must name what the remote moved to")
	require.Equal(t, 1, client.puts, "the 409'd PUT is the last attempt: the refused retry PUTs nothing")
	require.Contains(t, putContentOf(t, client.putContents, 1), "sha: \"1313\"",
		"the refused write is not evidence of corruption: the first PUT carried the merge against the validated base")
}

// TestFinalizer_StateMerge_HeldDestinationIsNeverOverwritten reproduces the
// review-8 blocker shape exactly: prod reports held (its deploy failed), a
// concurrent writer moves chart.prod, and the retry must leave the moved
// revision alone instead of restoring the stale pointer.
func TestFinalizer_StateMerge_HeldDestinationIsNeverOverwritten(t *testing.T) {
	client := &driftOnceClient{
		initial:    []byte(priorStateFlatManifest),
		initialSHA: "sha-initial",
		drift:      []byte(priorStateFlatManifestProdDrifted),
		driftSHA:   "sha-after-winner",
	}
	fin := priorStateFinalizer(t, client, priorStateFlatManifest)
	// The prod hop's deploy terminally failed: the pointer is held, nothing
	// about prod is proven, and prod is not a destination of this write.
	fin.SetPairResult("prod", "app", "failure")
	require.NoError(t, fin.updateState())

	require.NoError(t, fin.writeStateViaAPI("chore: update state"))
	require.Equal(t, 2, client.puts)

	retry := putContentOf(t, client.putContents, 2)
	require.Contains(t, retry, "sha: \"9999\"",
		"a held destination records nothing: the concurrent writer's revision survives")
	require.NotContains(t, retry, "sha: \"1212\"",
		"the held stale pointer must never be re-applied over the moved destination")
}

// TestFinalizer_StateMerge_UnrelatedEnvDriftIsPreserved proves an unrelated
// environment's concurrent change neither blocks the write nor gets
// clobbered: destinations this finalization does not prove are not validated
// and not written — their fetched rows land verbatim.
func TestFinalizer_StateMerge_UnrelatedEnvDriftIsPreserved(t *testing.T) {
	client := &driftOnceClient{
		initial:    []byte(priorStateFlatManifest),
		initialSHA: "sha-initial",
		drift:      []byte(priorStateFlatManifestDevDrifted),
		driftSHA:   "sha-after-winner",
	}
	fin := priorStateFinalizer(t, client, priorStateFlatManifest)
	require.NoError(t, fin.updateState())

	require.NoError(t, fin.writeStateViaAPI("chore: update state"))
	require.Equal(t, 2, client.puts)

	retry := putContentOf(t, client.putContents, 2)
	require.Contains(t, retry, "sha: \"4444\"", "the unrelated env's concurrent revision is preserved")
	require.Contains(t, retry, "sha: \"1313\"", "the proven destination still advances")
}

// TestFinalizer_StateMerge_FullSuccessStillValidatesAndAdvances is the
// happy-path control: with no concurrent change anywhere, the promotion's
// own destination advances exactly as before this validation existed.
func TestFinalizer_StateMerge_FullSuccessStillValidatesAndAdvances(t *testing.T) {
	client := &driftOnceClient{
		initial:    []byte(priorStateFlatManifest),
		initialSHA: "sha-initial",
		drift:      []byte(priorStateFlatManifest),
		driftSHA:   "sha-initial",
	}
	fin := priorStateFinalizer(t, client, priorStateFlatManifest)
	require.NoError(t, fin.updateState())

	require.NoError(t, fin.writeStateViaAPI("chore: update state"))
	require.Equal(t, 2, client.puts)
	retry := putContentOf(t, client.putContents, 2)
	require.Contains(t, retry, "sha: \"1313\"")
	require.Contains(t, retry, "sha: \"1010\"", "untouched envs survive")
}

// TestFinalizer_StateMerge_ComponentRefusesOwnEnvDrift proves the
// component-scoped deploy-only merge validates too: the component's own
// destination leaf that moved on the remote refuses the write before any PUT.
func TestFinalizer_StateMerge_ComponentRefusesOwnEnvDrift(t *testing.T) {
	t.Setenv("GITHUB_REPOSITORY", "owner/repo")
	t.Setenv("GITHUB_SERVER_URL", "https://github.com")
	t.Setenv("GITHUB_REF", "refs/heads/main")

	drifted := strings.Replace(publishedComponentManifest,
		"sha: apirel1\n          version: api-v1.0.0",
		"sha: hijacked\n          version: api-v0.0.1", 1)
	require.NotEqual(t, publishedComponentManifest, drifted, "drift injection must change the fixture")

	client := &steadyClient{trunk: []byte(drifted), sha: "sha-remote"}
	path := filepath.Join(t.TempDir(), "manifest.yaml")
	require.NoError(t, os.WriteFile(path, []byte(publishedComponentManifest), 0644))
	fin, err := NewFinalizer(path, "prod", WithComponent("api"), WithClock(fixedClock()), withContentsClient(client))
	require.NoError(t, err)
	fin.SetActor("promoter")
	promotions := []EnvPromotion{{
		Environment: "prod", SourceEnv: "dev", SHA: "apirel2", Version: "api-v1.1.0", NeedsDeploy: true,
		// The component's own leaf rows live outside the flat state map the
		// pair-snapshot helper reads, so the pre-operation revision is bound
		// explicitly here — the same values state.components.api.prod records.
		ExpectedDeploys: []string{"svc"}, RollbackSHA: "apirel1", RollbackVersion: "api-v1.0.0",
	}}
	fin.SetPromotionResult(mustDeployOnlyResult(t, path, promotions))
	cli, err := executableSHA256()
	require.NoError(t, err)
	fin.EnableDeployOnlyV1(mustPlanDigest(t, path, promotions), cli)
	fin.SetPairResult("prod", "svc", "success")
	fin.SetRollbackResult("prod", "svc", "skipped")
	require.NoError(t, fin.updateState())

	err = fin.writeStateViaAPI("chore: update state")
	require.Error(t, err, "the component's own moved destination must refuse the merge")
	require.Contains(t, err.Error(), "concurrent change")
	require.Contains(t, err.Error(), `environment "prod"`)
	require.Zero(t, client.puts, "nothing may be PUT over a moved component leaf")
}

// TestFinalizer_StateMerge_ComponentPublishNoDriftWritesOwnLeaf is the
// component publish happy path: with the remote exactly as validated, the
// publish writes the component's own marker and env leaf, and the sibling
// component's marker (unmodeled key included) survives verbatim. The publish
// path is release-enabled behavior and keeps its established semantics.
func TestFinalizer_StateMerge_ComponentPublishNoDriftWritesOwnLeaf(t *testing.T) {
	t.Setenv("GITHUB_REPOSITORY", "owner/repo")
	t.Setenv("GITHUB_SERVER_URL", "https://github.com")
	t.Setenv("GITHUB_REF", "refs/heads/main")

	client := &steadyClient{trunk: []byte(publishedComponentManifest), sha: "sha-initial"}
	path := filepath.Join(t.TempDir(), "manifest.yaml")
	require.NoError(t, os.WriteFile(path, []byte(publishedComponentManifest), 0644))
	fin, err := NewFinalizer(path, "prod", WithComponent("api"), WithClock(fixedClock()), withContentsClient(client))
	require.NoError(t, err)
	fin.SetActor("octocat")
	fin.SetPromotionResult(&PromotionResult{
		Promotions:    []EnvPromotion{{Environment: "prod", SourceEnv: "dev", SHA: "apirel2", Version: "api-v1.1.0"}},
		ReleaseAction: "publish",
		ReleaseData:   &ReleaseData{SHA: "apirel2", RCVersion: "api-v1.1.0-rc.0", SemVersion: "api-v1.1.0"},
	})
	require.NoError(t, fin.updateState())

	require.NoError(t, fin.writeStateViaAPI("chore: update state"))
	require.Equal(t, 1, client.puts, "no conflict: exactly one PUT")

	final := readManifestNode(t, client.trunk)
	api := componentEnv(t, final, "api", "prod")
	require.Equal(t, "apirel2", api["sha"], "the component's own env leaf advances")
	comps := latestComponentsNode(t, final)
	apiMarker, ok := comps["api"].(map[string]any)
	require.True(t, ok, "latest_release.components.api present")
	require.Equal(t, "api-v1.1.0", apiMarker["version"], "the component's own marker advances")
	require.Equal(t, "apirel2", apiMarker["sha"])
	web, ok := comps["web"].(map[string]any)
	require.True(t, ok, "sibling web marker present")
	require.Equal(t, "webrel1", web["sha"], "the sibling marker survives")
	require.Contains(t, string(client.trunk), "custom_marker: keep-me-verbatim", "unmodeled sibling keys survive")
}
