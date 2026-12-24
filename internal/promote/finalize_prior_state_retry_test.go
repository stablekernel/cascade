package promote

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestFinalizer_StateMerge_RetryFetchingItsOwnWriteIsIdempotent proves the
// before-or-target rule: a merge whose fetched bytes already carry this
// finalization's own previously committed write (the lost-PUT-response
// shape: the PUT landed but the answer did not, so the retry re-fetches its
// own commit) re-applies as a byte-identical no-op instead of refusing as a
// concurrent change.
func TestFinalizer_StateMerge_RetryFetchingItsOwnWriteIsIdempotent(t *testing.T) {
	// First, record what one successful merge writes.
	client := &driftOnceClient{
		initial:    []byte(priorStateFlatManifest),
		initialSHA: "sha-initial",
		drift:      []byte(priorStateFlatManifest),
		driftSHA:   "sha-initial",
	}
	fin := priorStateFinalizer(t, client, priorStateFlatManifest)
	require.NoError(t, fin.updateState())
	require.NoError(t, fin.writeStateViaAPI("chore: update state"))
	firstPut := client.putContents[len(client.putContents)-1]

	// Now a fresh finalizer over the same plan, whose fetch returns trunk
	// bytes that already carry the write: the merge must succeed and rewrite
	// exactly the same bytes.
	retryClient := &steadyClient{trunk: firstPut, sha: "sha-after-own-write"}
	fin2 := priorStateFinalizer(t, retryClient, priorStateFlatManifest)
	require.NoError(t, fin2.updateState())
	require.NoError(t, fin2.writeStateViaAPI("chore: update state"),
		"fetched bytes carrying this finalization's own write are not a concurrent change")
	require.Equal(t, 1, retryClient.puts)
	require.Equal(t, string(firstPut), string(retryClient.putContents[0]),
		"re-applying a write the trunk already carries must be a byte-identical no-op")
}
