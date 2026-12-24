package generate

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// RefuseLingeringOwnRepoCompanion implements the fail-closed half of the
// plain → own → plain reverse transition (#749). A repository generated with
// --own-repo carries cascade's own self-heal companion
// (.github/workflows/pin-reconcile.yaml), an ACTIVE workflow_run listener on
// the completed "PR Validation" runs that runs `cascade reconcile --own-repo`
// and pushes. Plain (non-own-repo) generation never plans that file, and
// verify's orphan scan skips it by provenance marker, so the reverse switch
// would otherwise leave it active behind a clean verify while the plain plan
// restores the active adopting downstream companion — two writers for one pin
// event, and cascade's self-hosted release plumbing regenerated without the
// own-repo contract on the next adopt.
//
// When the managed own companion is still present at baseDir, this returns an
// actionable error that names the file and the explicit retirement step.
// cascade never deletes the companion itself: retirement is the operator's
// explicit decision (delete the file and commit the removal), never an
// automatic side effect of a mode switch. baseDir is the manifest repo root;
// the companion path is resolved root-relative from OwnRepoCompanionPath.
//
// Ownership is marker-based, matching verify's orphan semantics: a file at
// that path that does not carry OwnRepoGeneratedFileMarker is not
// cascade-managed (a user's own workflow at the same name), so it is never
// flagged and never read as configuration — only the provenance marker is
// inspected. An unreadable companion is a refusal, not a pass: the guard is
// fail-closed in both directions.
func RefuseLingeringOwnRepoCompanion(baseDir string) error {
	companionPath := filepath.Join(baseDir, OwnRepoCompanionPath)
	body, err := os.ReadFile(companionPath) //nolint:gosec // fixed repository-relative companion path.
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("checking for the managed own companion %s: %w", OwnRepoCompanionPath, err)
	}
	if !bytes.Contains(body, []byte(OwnRepoGeneratedFileMarker)) {
		// Not cascade's file: a hand-written workflow at the same path is
		// outside the managed surface (marker ownership, never workflow text
		// read as configuration).
		return nil
	}
	// Name the companion by its FULL path in the refusal: the guard can fire
	// for a base directory that is not the process working directory (a
	// cross-repository run from a cascade checkout), and a bare file name
	// would send the operator to delete the wrong repository's companion.
	full := companionPath
	if abs, aerr := filepath.Abs(full); aerr == nil {
		full = abs
	}
	return fmt.Errorf(
		"refusing plain generation while %s is still present: this plain plan restores the ACTIVE adopting "+
			"cascade-reconcile-companion.yaml, and the own companion from a previous --own-repo generation still "+
			"listens on completed \"PR Validation\" runs and pushes — two writers for one pin event, and the next "+
			"adoption would regenerate cascade's self-hosted release plumbing without the own-repo contract. "+
			"Retire the own companion explicitly first: delete %s and commit the removal, then rerun. "+
			"cascade does not delete it automatically",
		full, full)
}
