package store

import (
	"errors"
	"fmt"
	"os"
)

// PublishedError reports that a file is complete and visible at Path, but that
// a later step failed: removing its temporary name or syncing the directory.
type PublishedError struct {
	Path string
	Err  error
}

func (e *PublishedError) Error() string {
	return e.Path + " was published, but a later step failed: " + e.Err.Error()
}
func (e *PublishedError) Unwrap() error { return e.Err }

// PublishNew atomically publishes a synced temporary file at path, which must
// not exist. Unlike RenameInDirectory it never replaces an existing entry,
// including one created concurrently after an earlier check; the error then
// wraps os.ErrExist and tmp is left for the caller to remove. tmp and path
// must be in the same directory. A failure after the new entry became visible
// is a *PublishedError.
func PublishNew(tmp, path string) error {
	err := publishNoReplace(tmp, path)
	var published *PublishedError
	if err != nil && !errors.As(err, &published) && errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%s already exists: %w", path, os.ErrExist)
	}
	return err
}
