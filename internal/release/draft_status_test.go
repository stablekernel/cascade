package release

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordedRequest captures one API request so a test can assert the exact
// verb, URL and decoded body manage-release sent.
type recordedRequest struct {
	Method  string
	Path    string
	Payload map[string]interface{}
}

// draftStatusServer mimics the GitHub Releases API surface the two draft
// sinks touch: the release list (stale-draft sweep and findRelease's list
// fallback), the by-tag lookup (findRelease), the git ref create (candidate
// tag), and the release-object POST/PATCH. Every request is recorded so a
// test can assert verb, URL and decoded body. The seeded drafts are what the
// list and by-tag lookups return, so the PATCH path finds an existing draft
// whose body may carry a stale status claim.
func draftStatusServer(t *testing.T, drafts []GitHubRelease, recorded *[]recordedRequest) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := recordedRequest{Method: r.Method, Path: r.URL.Path}
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/releases/tags/"):
			// findRelease's by-tag probe: the seeded draft is indexed by tag.
			if len(drafts) > 0 {
				_ = json.NewEncoder(w).Encode(drafts[0])
			} else {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"Not Found"}`))
				return
			}
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/releases"):
			_ = json.NewEncoder(w).Encode(drafts)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git/refs"):
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"ref": "refs/tags/v1.0.0-rc.1"})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/releases"):
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req.Payload))
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(GitHubRelease{ID: 123, URL: "https://api.github.com/repos/owner/repo/releases/123"})
		case r.Method == http.MethodPatch:
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req.Payload))
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(GitHubRelease{ID: 123})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotImplemented)
			return
		}
		*recorded = append(*recorded, req)
	}))
}

// newDraftStatusManager builds a Manager pointed at the test server's /github
// prefix, the same host-prefix routing the real client uses.
func newDraftStatusManager(server *httptest.Server) *Manager {
	return &Manager{
		client:  server.Client(),
		baseURL: server.URL + "/github",
		token:   "test-token",
		repo:    "owner/repo",
		sleepFn: func(time.Duration) {},
	}
}

// releaseMutation returns the single release-object mutation (POST create or
// PATCH update) from the recorded requests, failing the test unless exactly
// one was sent.
func releaseMutation(t *testing.T, recorded []recordedRequest) recordedRequest {
	t.Helper()
	var mutations []recordedRequest
	for _, req := range recorded {
		if req.Method == http.MethodPost && strings.HasSuffix(req.Path, "/releases") {
			mutations = append(mutations, req)
		}
		if req.Method == http.MethodPatch {
			mutations = append(mutations, req)
		}
	}
	require.Len(t, mutations, 1, "expected exactly one release-object mutation (tag creates are separate)")
	return mutations[0]
}

// statusLines returns the deployment-claim lines in a release body.
func statusLines(body string) []string {
	var lines []string
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "## Status:") {
			lines = append(lines, line)
		}
	}
	return lines
}

// TestDraftStatusByDeployOutcome is the #730 release-side regression gate: the
// draft status line ("## Status: Deployed to <env>") is composed from the
// environment input on both the create (POST) and update (PATCH) sinks, so a
// caller that cannot prove a deployment must pass the prerelease placeholder —
// which renders no status line at all — rather than naming an environment
// nothing deployed to. Each subtest asserts the verb, URL, tag association and
// the exact set of status lines in the decoded body.
func TestDraftStatusByDeployOutcome(t *testing.T) {
	const changelog = "## Changes\n- one\n"

	t.Run("create with a deployed environment claims it once", func(t *testing.T) {
		var recorded []recordedRequest
		server := draftStatusServer(t, nil, &recorded)
		defer server.Close()

		_, err := newDraftStatusManager(server).Manage(Options{
			Action:      ActionCreate,
			Environment: "dev",
			SHA:         "abc123",
			Tag:         "v1.0.0-rc.1",
			CreateTag:   true,
			Changelog:   changelog,
		})
		require.NoError(t, err)

		post := releaseMutation(t, recorded)
		assert.Equal(t, http.MethodPost, post.Method)
		assert.True(t, strings.HasSuffix(post.Path, "/releases"), "the draft create must POST the release-object endpoint, got %s", post.Path)
		assert.Equal(t, "v1.0.0-rc.1", post.Payload["tag_name"], "the draft must be associated with the candidate tag")
		assert.Equal(t, []string{"## Status: Deployed to Dev"}, statusLines(post.Payload["body"].(string)),
			"a real deployed environment must appear as exactly one status line")
	})

	t.Run("create with the prerelease sentinel claims nothing", func(t *testing.T) {
		var recorded []recordedRequest
		server := draftStatusServer(t, nil, &recorded)
		defer server.Close()

		_, err := newDraftStatusManager(server).Manage(Options{
			Action:      ActionCreate,
			Environment: "prerelease",
			SHA:         "abc123",
			Tag:         "v1.0.0-rc.1",
			CreateTag:   true,
			Changelog:   changelog,
		})
		require.NoError(t, err)

		post := releaseMutation(t, recorded)
		assert.Equal(t, http.MethodPost, post.Method)
		assert.Empty(t, statusLines(post.Payload["body"].(string)),
			"the prerelease placeholder is not a deployment: the draft must carry no status line")
	})

	t.Run("update replaces a stale claim with the real environment", func(t *testing.T) {
		var recorded []recordedRequest
		// Seed one existing draft whose body carries a stale claim from an
		// earlier run: the PATCH composes a fresh body from the current
		// changelog, so the stale environment disappears and exactly the
		// current claim remains.
		stale := GitHubRelease{ID: 123, TagName: "v1.0.0-rc.1", Draft: true,
			Body: "## Status: Deployed to Staging\n\n" + changelog}
		server := draftStatusServer(t, []GitHubRelease{stale}, &recorded)
		defer server.Close()

		_, err := newDraftStatusManager(server).Manage(Options{
			Action:      ActionUpdate,
			Environment: "prod",
			SHA:         "abc123",
			Tag:         "v1.0.0-rc.1",
			CreateTag:   true,
			Changelog:   changelog,
		})
		require.NoError(t, err)

		patch := releaseMutation(t, recorded)
		assert.Equal(t, http.MethodPatch, patch.Method)
		assert.True(t, strings.HasSuffix(patch.Path, "/releases/123"), "the update must PATCH the existing release object, got %s", patch.Path)
		assert.Equal(t, "v1.0.0-rc.1", patch.Payload["tag_name"])
		assert.Equal(t, []string{"## Status: Deployed to Prod"}, statusLines(patch.Payload["body"].(string)),
			"the patched body must carry exactly the current environment's claim; the stale claim must be gone")
	})

	t.Run("update with the prerelease sentinel strips the stale claim", func(t *testing.T) {
		var recorded []recordedRequest
		stale := GitHubRelease{ID: 123, TagName: "v1.0.0-rc.1", Draft: true,
			Body: "## Status: Deployed to Dev\n\n" + changelog}
		server := draftStatusServer(t, []GitHubRelease{stale}, &recorded)
		defer server.Close()

		_, err := newDraftStatusManager(server).Manage(Options{
			Action:      ActionUpdate,
			Environment: "prerelease",
			SHA:         "abc123",
			Tag:         "v1.0.0-rc.1",
			CreateTag:   true,
			Changelog:   changelog,
		})
		require.NoError(t, err)

		patch := releaseMutation(t, recorded)
		assert.Equal(t, http.MethodPatch, patch.Method)
		assert.Empty(t, statusLines(patch.Payload["body"].(string)),
			"a run that cannot prove a deployment must not inherit the stale claim: the patched body carries no status line")
	})

	t.Run("update with no existing release routes to create and claims the environment", func(t *testing.T) {
		// The update sink routes to the create sink when no release exists for
		// the tag (update-to-create), so a forced-create mutant that bypassed
		// the focused create subtests would still be caught here: the POST
		// body must carry the claim exactly as a direct create would.
		var recorded []recordedRequest
		server := draftStatusServer(t, nil, &recorded) // no seeded draft
		defer server.Close()

		_, err := newDraftStatusManager(server).Manage(Options{
			Action:      ActionUpdate,
			Environment: "dev",
			SHA:         "abc123",
			Tag:         "v1.0.0-rc.1",
			CreateTag:   true,
			Changelog:   changelog,
		})
		require.NoError(t, err)

		post := releaseMutation(t, recorded)
		assert.Equal(t, http.MethodPost, post.Method, "update with no existing release must route to the create sink")
		assert.Equal(t, []string{"## Status: Deployed to Dev"}, statusLines(post.Payload["body"].(string)),
			"the routed create must claim the environment exactly as a direct create would")
	})

	t.Run("update with no existing release and the sentinel claims nothing", func(t *testing.T) {
		var recorded []recordedRequest
		server := draftStatusServer(t, nil, &recorded)
		defer server.Close()

		_, err := newDraftStatusManager(server).Manage(Options{
			Action:      ActionUpdate,
			Environment: "prerelease",
			SHA:         "abc123",
			Tag:         "v1.0.0-rc.1",
			CreateTag:   true,
			Changelog:   changelog,
		})
		require.NoError(t, err)

		post := releaseMutation(t, recorded)
		assert.Equal(t, http.MethodPost, post.Method)
		assert.Empty(t, statusLines(post.Payload["body"].(string)),
			"the routed create with no deployment evidence must carry no status line")
	})
}
