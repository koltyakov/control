//go:build !windows

package store

import (
	"fmt"
	"os"
	"path/filepath"
)

// linkFile lets tests stand in for a filesystem without hard links.
var linkFile = os.Link

// publishNoReplace links tmp at path, which fails if path exists, then
// removes the temporary name. Filesystems without hard links may still have a
// rename that refuses an existing path, as Linux has for FAT and exFAT. macOS
// has neither for those two. That case is refused rather than falling back to
// a replacing rename.
func publishNoReplace(tmp, path string) error {
	if err := linkFile(tmp, path); err != nil {
		if os.IsExist(err) {
			return err
		}
		if renameErr := renameNoReplace(tmp, path); os.IsExist(renameErr) {
			return renameErr
		} else if renameErr != nil {
			return fmt.Errorf("create %s without overwrite (requires hard-link or no-replace rename support): %w", path, err)
		}
	} else if err := os.Remove(tmp); err != nil {
		return &PublishedError{Path: path, Err: err}
	}
	if err := syncDirectory(filepath.Dir(path)); err != nil {
		return &PublishedError{Path: path, Err: err}
	}
	return nil
}
