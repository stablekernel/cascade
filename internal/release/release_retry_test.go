package release

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// retryFakeAPI is a GitHub release API stand-in for the retry tests. Each POST
// /releases and PATCH /releases/<id> consults a scripted response; a scripted
// "create then fail" stores the release and still answers with a 5xx, the
// lost-response case a retried create must not duplicate.
type retryFakeAPI struct {
	mu sync.Mutex

	releases []GitHubRelease
	nextID   int64

	// postScript holds the response for each POST in order; once used up,
	// a POST creates the release and answers 201.
	postScript []scripted
	// patchScript works the same way for PATCH; once used up, a PATCH
	// answers 200 with the stored release.
	patchScript []scripted
	// listScript holds the response for each GET /releases in order; once
	// used up, a list answers 200 with every stored release.
	listScript []scripted

	posts, patches, lists int
}

type scripted struct {
	status int
	body   string
	// create stores the release before answering status, so a 5xx models
	// a request GitHub applied but whose response was lost.
	create bool
	// hide answers a list with no releases, modeling the release list's
	// eventual-consistency window.
	hide bool
	// untagged stores the created draft as GitHub lists one whose tag does not
	// exist yet: tag_name "untagged-...", with the tag only in its name.
	untagged bool
	// garble answers a 2xx with a body that is not JSON.
	garble bool
	// retryAfter, when set, is sent as the Retry-After header.
	retryAfter string
}

func (f *retryFakeAPI) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()

		path := strings.TrimPrefix(r.URL.Path, "/github/repos/owner/repo")
		switch {
		case r.Method == http.MethodGet && path == "/releases":
			f.lists++
			if len(f.listScript) > 0 {
				s := f.listScript[0]
				f.listScript = f.listScript[1:]
				if s.hide {
					_ = json.NewEncoder(w).Encode([]GitHubRelease{})
					return
				}
				if s.status != 0 {
					w.WriteHeader(s.status)
					_, _ = w.Write([]byte(s.body))
					return
				}
			}
			_ = json.NewEncoder(w).Encode(f.releases)

		case r.Method == http.MethodPost && path == "/releases":
			f.posts++
			var payload map[string]interface{}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
			s := scripted{status: http.StatusCreated, create: true}
			if len(f.postScript) > 0 {
				s = f.postScript[0]
				f.postScript = f.postScript[1:]
			}
			var created GitHubRelease
			if s.create {
				f.nextID++
				created = GitHubRelease{
					ID:              f.nextID,
					TagName:         payload["tag_name"].(string),
					Name:            payload["name"].(string),
					TargetCommitish: payload["target_commitish"].(string),
					Draft:           true,
				}
				if s.untagged {
					created.TagName = "untagged-0123abcd"
				}
				f.releases = append(f.releases, created)
			}
			if s.retryAfter != "" {
				w.Header().Set("Retry-After", s.retryAfter)
			}
			w.WriteHeader(s.status)
			if s.garble {
				_, _ = w.Write([]byte(`{"id": 1, "tag_na`))
				return
			}
			if s.status == http.StatusCreated {
				_ = json.NewEncoder(w).Encode(created)
				return
			}
			_, _ = w.Write([]byte(s.body))

		case r.Method == http.MethodPatch && strings.HasPrefix(path, "/releases/"):
			f.patches++
			if len(f.patchScript) > 0 {
				s := f.patchScript[0]
				f.patchScript = f.patchScript[1:]
				w.WriteHeader(s.status)
				_, _ = w.Write([]byte(s.body))
				return
			}
			_ = json.NewEncoder(w).Encode(f.releases[0])

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

// newRetryManager returns a Manager against fake whose sleeps are recorded
// rather than taken.
func newRetryManager(t *testing.T, fake *retryFakeAPI) (*Manager, *[]time.Duration) {
	t.Helper()
	server := httptest.NewServer(fake.handler(t))
	t.Cleanup(server.Close)
	var sleeps []time.Duration
	return &Manager{
		client:  server.Client(),
		baseURL: server.URL + "/github",
		token:   "test-token",
		repo:    "owner/repo",
		sleepFn: func(d time.Duration) { sleeps = append(sleeps, d) },
	}, &sleeps
}

func createOpts() Options {
	return Options{Action: ActionCreate, Environment: "dev", SHA: "abc123", Tag: "v1.0.0-rc.1"}
}

func TestCreate_Retries502ThenCreatesOnce(t *testing.T) {
	fake := &retryFakeAPI{postScript: []scripted{{status: http.StatusBadGateway, body: "Bad Gateway"}}}
	m, sleeps := newRetryManager(t, fake)

	result, err := m.Manage(createOpts())

	require.NoError(t, err)
	assert.Equal(t, 2, fake.posts, "the 502 is retried once")
	require.Len(t, fake.releases, 1, "the release is created exactly once")
	assert.Equal(t, fake.releases[0].ID, result.ReleaseID)
	assert.NotEmpty(t, *sleeps, "the retry waits before sending again")
}

func TestCreate_PermanentClientErrorFailsOnFirstAttempt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"validation", http.StatusUnprocessableEntity, `{"message":"Validation Failed"}`},
		{"forbidden", http.StatusForbidden, `{"message":"Resource not accessible by integration"}`},
		{"not found", http.StatusNotFound, `{"message":"Not Found"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &retryFakeAPI{postScript: []scripted{{status: tc.status, body: tc.body}}}
			m, sleeps := newRetryManager(t, fake)

			_, err := m.Manage(createOpts())

			require.Error(t, err)
			assert.Contains(t, err.Error(), "API error")
			assert.Equal(t, 1, fake.posts, "a permanent 4xx is not retried")
			assert.Empty(t, *sleeps)
			assert.Empty(t, fake.releases)
		})
	}
}

func TestCreate_502AfterServerSideCreateAdoptsTheRelease(t *testing.T) {
	fake := &retryFakeAPI{postScript: []scripted{{status: http.StatusBadGateway, body: "Bad Gateway", create: true}}}
	m, _ := newRetryManager(t, fake)

	result, err := m.Manage(createOpts())

	require.NoError(t, err)
	assert.Equal(t, 1, fake.posts, "the create is not sent again once its release is found")
	require.Len(t, fake.releases, 1, "no second release")
	assert.Equal(t, fake.releases[0].ID, result.ReleaseID, "the lost attempt's release is adopted")
}

func TestCreate_AdoptWaitsOutTheListConsistencyWindow(t *testing.T) {
	fake := &retryFakeAPI{
		postScript: []scripted{{status: http.StatusBadGateway, body: "Bad Gateway", create: true}},
		// The first list is the stale-draft sweep, which is also the adopt
		// snapshot; the second is the adopt lookup, which does not see the new
		// draft yet.
		listScript: []scripted{{}, {hide: true}},
	}
	m, _ := newRetryManager(t, fake)

	result, err := m.Manage(createOpts())

	require.NoError(t, err)
	assert.Equal(t, 1, fake.posts)
	require.Len(t, fake.releases, 1, "a release missing from a stale list is not created twice")
	assert.Equal(t, fake.releases[0].ID, result.ReleaseID)
}

func TestCreate_AdoptMatchesTheTagNotTheSHA(t *testing.T) {
	fake := &retryFakeAPI{
		// An unrelated draft on the same commit, for another release line.
		releases:   []GitHubRelease{{ID: 99, TagName: "v2.0.0-rc.0", TargetCommitish: "abc123", Draft: true}},
		nextID:     99,
		postScript: []scripted{{status: http.StatusBadGateway, body: "Bad Gateway"}},
	}
	m, _ := newRetryManager(t, fake)

	result, err := m.Manage(createOpts())

	require.NoError(t, err)
	assert.Equal(t, 2, fake.posts, "a draft sharing only the SHA is not adopted")
	assert.NotEqual(t, int64(99), result.ReleaseID)
	assert.Len(t, fake.releases, 2)
}

func TestCreate_FailedAdoptLookupDoesNotResend(t *testing.T) {
	fake := &retryFakeAPI{
		postScript: []scripted{{status: http.StatusBadGateway, body: "Bad Gateway"}},
		// The sweep, then the adopt lookup fails once before succeeding.
		listScript: []scripted{{}, {status: http.StatusInternalServerError, body: "boom"}},
	}
	m, sleeps := newRetryManager(t, fake)

	_, err := m.Manage(createOpts())

	require.NoError(t, err)
	assert.Equal(t, 2, fake.posts, "the create waits for a clean lookup before going out again")
	assert.Len(t, fake.releases, 1)
	assert.Len(t, *sleeps, 2+(listRetryAttempts-1),
		"a backoff after the 502 and after the failed lookup, then the clean lookup's consistency waits")
}

// failFirstPost fails the first POST at the transport after forwarding it, the
// connection-reset-after-send case: the server applied the create, but no
// response came back.
type failFirstPost struct {
	next   http.RoundTripper
	failed bool
}

func (f *failFirstPost) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := f.next.RoundTrip(r)
	if r.Method == http.MethodPost && !f.failed {
		f.failed = true
		if resp != nil {
			_ = resp.Body.Close()
		}
		return nil, errors.New("connection reset by peer")
	}
	return resp, err
}

func TestCreate_TransportFailureAfterSendAdoptsTheRelease(t *testing.T) {
	fake := &retryFakeAPI{}
	m, _ := newRetryManager(t, fake)
	m.client.Transport = &failFirstPost{next: m.client.Transport}

	result, err := m.Manage(createOpts())

	require.NoError(t, err)
	assert.Equal(t, 1, fake.posts, "a lost response is treated as possibly applied")
	require.Len(t, fake.releases, 1)
	assert.Equal(t, fake.releases[0].ID, result.ReleaseID)
}

func TestCreate_RateLimitIsRetriedWithoutALookup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"429", http.StatusTooManyRequests, `{"message":"Too Many Requests"}`},
		{"secondary rate limit 403", http.StatusForbidden, `{"message":"You have exceeded a secondary rate limit."}`},
		{"primary rate limit 403", http.StatusForbidden, `{"message":"API rate limit exceeded for installation."}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &retryFakeAPI{postScript: []scripted{{status: tc.status, body: tc.body}}}
			m, _ := newRetryManager(t, fake)

			_, err := m.Manage(createOpts())

			require.NoError(t, err)
			assert.Equal(t, 2, fake.posts)
			assert.Equal(t, 1, fake.lists, "only the sweep lists: a refused request needs no lookup")
			assert.Len(t, fake.releases, 1)
		})
	}
}

func TestCreate_GivesUpAfterTheAttemptBound(t *testing.T) {
	var script []scripted
	for i := 0; i < releaseMaxAttempts+2; i++ {
		script = append(script, scripted{status: http.StatusServiceUnavailable, body: "unavailable"})
	}
	fake := &retryFakeAPI{postScript: script}
	m, sleeps := newRetryManager(t, fake)

	_, err := m.Manage(createOpts())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "after 6 attempts")
	assert.Contains(t, err.Error(), "API error 503")
	assert.Equal(t, releaseMaxAttempts, fake.posts)
	assert.Len(t, *sleeps, releaseMaxAttempts-1+(releaseMaxAttempts-1)*(listRetryAttempts-1),
		"a backoff between attempts, plus the adopt lookup's consistency waits on each retry")
	assert.Empty(t, fake.releases)
}

func TestUpdate_RetriesATransientPatch(t *testing.T) {
	fake := &retryFakeAPI{
		releases:    []GitHubRelease{{ID: 7, TagName: "v1.0.0-rc.1", TargetCommitish: "abc123", Draft: true}},
		patchScript: []scripted{{status: http.StatusBadGateway, body: "Bad Gateway"}},
	}
	m, _ := newRetryManager(t, fake)

	result, err := m.Manage(Options{Action: ActionUpdate, Environment: "dev", SHA: "abc123", Tag: "v1.0.0-rc.1"})

	require.NoError(t, err)
	assert.Equal(t, 2, fake.patches)
	assert.Equal(t, int64(7), result.ReleaseID)
}

func TestIsTransientStatus(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   bool
	}{
		{500, "", true},
		{502, "Bad Gateway", true},
		{503, "", true},
		{429, "", true},
		{403, "You have exceeded a secondary rate limit", true},
		{403, "API rate limit exceeded", true},
		{403, "abuse detection mechanism", true},
		{403, "Resource not accessible by integration", false},
		{401, "Bad credentials", false},
		{404, "Not Found", false},
		{422, "Validation Failed", false},
	} {
		assert.Equal(t, tc.want, isTransientStatus(tc.status, tc.body), "%d %q", tc.status, tc.body)
	}
}

func TestReleaseBackoff_GrowsAndIsCapped(t *testing.T) {
	for attempt, base := range []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second} {
		d := releaseBackoff(attempt)
		assert.GreaterOrEqual(t, d, base)
		assert.LessOrEqual(t, d, base+releaseRetryBaseBackoff)
	}
	d := releaseBackoff(20)
	assert.GreaterOrEqual(t, d, releaseMaxRetryBackoff)
	assert.LessOrEqual(t, d, releaseMaxRetryBackoff+releaseRetryBaseBackoff)
}

func TestCreate_DoesNotAdoptAnEarlierDraftForTheSameTag(t *testing.T) {
	fake := &retryFakeAPI{
		// An earlier run's draft for the same tag and commit, with an older body.
		releases:   []GitHubRelease{{ID: 50, TagName: "v1.0.0-rc.1", Name: "v1.0.0-rc.1", TargetCommitish: "abc123", Draft: true}},
		nextID:     50,
		postScript: []scripted{{status: http.StatusBadGateway, body: "Bad Gateway"}},
	}
	m, _ := newRetryManager(t, fake)

	result, err := m.Manage(createOpts())

	require.NoError(t, err)
	assert.Equal(t, 2, fake.posts, "the earlier draft was there before the create, so it is not the lost attempt's")
	assert.NotEqual(t, int64(50), result.ReleaseID)
}

func TestCreate_AdoptsAnUntaggedDraftByName(t *testing.T) {
	fake := &retryFakeAPI{postScript: []scripted{{status: http.StatusBadGateway, body: "Bad Gateway", create: true, untagged: true}}}
	m, _ := newRetryManager(t, fake)

	result, err := m.Manage(createOpts())

	require.NoError(t, err)
	assert.Equal(t, 1, fake.posts, "a draft listed as untagged-... is found by its name")
	require.Len(t, fake.releases, 1)
	assert.Equal(t, fake.releases[0].ID, result.ReleaseID)
}

func TestCreate_ARateLimitDoesNotClearAnEarlierAmbiguousFailure(t *testing.T) {
	fake := &retryFakeAPI{
		postScript: []scripted{
			{status: http.StatusBadGateway, body: "Bad Gateway", create: true},
			{status: http.StatusTooManyRequests, body: "Too Many Requests"},
		},
		// The sweep, then a first adopt lookup that never sees the lost
		// attempt's draft in any of its passes.
		listScript: []scripted{{}, {hide: true}, {hide: true}, {hide: true}, {hide: true}},
	}
	m, _ := newRetryManager(t, fake)

	result, err := m.Manage(createOpts())

	require.NoError(t, err)
	assert.Equal(t, 2, fake.posts, "after the 429 the retry looks up again rather than resending")
	require.Len(t, fake.releases, 1, "no second release")
	assert.Equal(t, fake.releases[0].ID, result.ReleaseID)
}

func TestCreate_UnreadableSuccessBodyAdoptsTheRelease(t *testing.T) {
	fake := &retryFakeAPI{postScript: []scripted{{status: http.StatusCreated, create: true, garble: true}}}
	m, _ := newRetryManager(t, fake)

	result, err := m.Manage(createOpts())

	require.NoError(t, err)
	assert.Equal(t, 1, fake.posts)
	require.Len(t, fake.releases, 1)
	assert.Equal(t, fake.releases[0].ID, result.ReleaseID)
}

func TestCreate_RateLimitHonorsRetryAfter(t *testing.T) {
	fake := &retryFakeAPI{postScript: []scripted{{status: http.StatusTooManyRequests, body: "Too Many Requests", retryAfter: "3"}}}
	m, sleeps := newRetryManager(t, fake)

	_, err := m.Manage(createOpts())

	require.NoError(t, err)
	require.Len(t, *sleeps, 1)
	assert.GreaterOrEqual(t, (*sleeps)[0], 3*time.Second, "the retry waits as long as Retry-After asks")
}

func TestCreate_RateLimitWithALongRetryAfterFailsAtOnce(t *testing.T) {
	fake := &retryFakeAPI{postScript: []scripted{{status: http.StatusForbidden, body: "You have exceeded a secondary rate limit", retryAfter: "60"}}}
	m, sleeps := newRetryManager(t, fake)

	_, err := m.Manage(createOpts())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "asks to wait 1m0s")
	assert.Equal(t, 1, fake.posts, "no retry inside a long rate limit")
	assert.Empty(t, *sleeps)
}

func TestParseRetryAfter(t *testing.T) {
	assert.Equal(t, 5*time.Second, parseRetryAfter("5"))
	assert.Equal(t, 5*time.Second, parseRetryAfter(" 5 "))
	assert.Zero(t, parseRetryAfter(""))
	assert.Zero(t, parseRetryAfter("0"))
	assert.Zero(t, parseRetryAfter("Wed, 21 Oct 2026 07:28:00 GMT"))
}

func TestCreate_ReusesTheSweepListingAsTheAdoptSnapshot(t *testing.T) {
	fake := &retryFakeAPI{}
	m, _ := newRetryManager(t, fake)

	_, err := m.Manage(createOpts())

	require.NoError(t, err)
	assert.Equal(t, 1, fake.lists, "a create that succeeds lists the releases once, as before the retry")
}

func TestCreate_NonRCTagTakesItsOwnAdoptSnapshot(t *testing.T) {
	fake := &retryFakeAPI{
		releases:   []GitHubRelease{{ID: 50, TagName: "v1.0.0", Name: "v1.0.0", TargetCommitish: "abc123", Draft: true}},
		nextID:     50,
		postScript: []scripted{{status: http.StatusBadGateway, body: "Bad Gateway"}},
	}
	m, _ := newRetryManager(t, fake)

	result, err := m.Manage(Options{Action: ActionCreate, Environment: "prod", SHA: "abc123", Tag: "v1.0.0"})

	require.NoError(t, err)
	assert.Equal(t, 2, fake.posts, "the sweep lists nothing for a non-RC tag, so the snapshot lists, and excludes the earlier draft")
	assert.NotEqual(t, int64(50), result.ReleaseID)
}

func TestCreate_WithoutASnapshotAdoptStillRequiresTheCommit(t *testing.T) {
	fake := &retryFakeAPI{
		// A draft for the same tag on another commit, from a run that cut it
		// elsewhere.
		releases:   []GitHubRelease{{ID: 50, TagName: "v1.0.0-rc.1", Name: "v1.0.0-rc.1", TargetCommitish: "fff999", Draft: true}},
		nextID:     50,
		postScript: []scripted{{status: http.StatusBadGateway, body: "Bad Gateway"}},
		// The sweep's listing fails, so there is no snapshot.
		listScript: []scripted{{status: http.StatusInternalServerError, body: "boom"}, {status: http.StatusInternalServerError, body: "boom"}},
	}
	m, _ := newRetryManager(t, fake)

	result, err := m.Manage(createOpts())

	require.NoError(t, err)
	assert.Equal(t, 2, fake.posts, "a draft for the tag on another commit is not adopted")
	assert.NotEqual(t, int64(50), result.ReleaseID)
}
