//go:build !windows

package update

func busyFile(error) bool { return false }
