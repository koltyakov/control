//go:build !windows && !linux && !darwin

package store

import "errors"

func renameNoReplace(_, _ string) error { return errors.ErrUnsupported }
