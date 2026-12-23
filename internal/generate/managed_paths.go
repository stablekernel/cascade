package generate

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// RefuseManagedSymlinks refuses managed paths that would be read or written
// through a symlink. A managed path is outside cascade's surface when the
// path itself is a symlink, or when any directory between baseDir and the
// path (exclusive of baseDir itself) is one: the bytes behind such a link
// belong to whatever the link points at, not to the install cascade owns.
// Writing through it would modify an external target or strand the install;
// reading through it would compare generated output against bytes cascade
// does not manage and report a false clean.
//
// Paths that do not exist are skipped: callers handle absence themselves
// (a planned file that is simply missing is drift, not a link). Errors name
// every refused path so an operator can fix the whole tree in one pass.
func RefuseManagedSymlinks(baseDir string, paths []string) error {
	base := filepath.Clean(baseDir)
	seenDirs := make(map[string]struct{})
	var refused []error
	for _, path := range paths {
		full := path
		if !filepath.IsAbs(full) {
			full = filepath.Join(base, full)
		}
		full = filepath.Clean(full)
		// Managed ancestor directories: every directory strictly between
		// baseDir and the path. A linked .github or .github/workflows would
		// redirect both reads and writes outside the install.
		for dir := filepath.Dir(full); dir != base && dir != string(filepath.Separator) && dir != "." && dir != "" && len(dir) > len(base); dir = filepath.Dir(dir) {
			if _, ok := seenDirs[dir]; ok {
				continue
			}
			seenDirs[dir] = struct{}{}
			info, err := os.Lstat(dir)
			switch {
			case errors.Is(err, os.ErrNotExist):
				// Nothing staged there yet; the parent walk continues above.
			case err != nil:
				refused = append(refused, fmt.Errorf("checking %s: %w", dir, err))
			case info.Mode()&os.ModeSymlink != 0:
				refused = append(refused, fmt.Errorf("%s is a symlink, which is outside cascade's managed file set; remove the link and rerun", dir))
			}
		}
		info, err := os.Lstat(full)
		switch {
		case errors.Is(err, os.ErrNotExist):
			// Caller decides: drift (verify/plan) or a fresh write (generate).
		case err != nil:
			refused = append(refused, fmt.Errorf("checking %s: %w", full, err))
		case info.Mode()&os.ModeSymlink != 0:
			refused = append(refused, fmt.Errorf("%s is a symlink, which is outside cascade's managed file set; remove the link and rerun", full))
		}
	}
	return errors.Join(refused...)
}
