//go:build linux || darwin

package store

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Publication must not replace anything where hard links are missing either.
func TestPublishNewWithoutHardLinks(t *testing.T) {
	linkFile = func(tmp, path string) error {
		return &os.LinkError{Op: "link", Old: tmp, New: path, Err: syscall.ENOTSUP}
	}
	t.Cleanup(func() { linkFile = os.Link })
	dir := t.TempDir()
	tmp, path := filepath.Join(dir, ".tmp"), filepath.Join(dir, "file")
	for name, content := range map[string]string{tmp: "new", path: "old"} {
		if err := os.WriteFile(name, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := PublishNew(tmp, path); !errors.Is(err, os.ErrExist) {
		t.Fatalf("publish over an existing file: %v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "old" {
		t.Fatal("existing file replaced")
	}
	// A symbolic link is an existing entry too, even when its target is missing.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "missing"), path); err != nil {
		t.Fatal(err)
	}
	if err := PublishNew(tmp, path); !errors.Is(err, os.ErrExist) {
		t.Fatalf("publish over a symbolic link: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := PublishNew(tmp, path); err != nil {
		t.Skip("this filesystem has no no-replace rename:", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "new" {
		t.Fatal("published content", string(data))
	}
	if _, err := os.Stat(tmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("temporary name remains after publication:", err)
	}
}

// The file is complete at its final name when only the cleanup fails.
func TestPublishNewReportsAPublishedFile(t *testing.T) {
	dir := t.TempDir()
	tmp, path := filepath.Join(dir, ".tmp"), filepath.Join(dir, "file")
	if err := os.WriteFile(tmp, []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	linkFile = func(tmp, path string) error {
		if err := os.Link(tmp, path); err != nil {
			return err
		}
		return os.Remove(tmp) // Makes the cleanup that follows fail.
	}
	t.Cleanup(func() { linkFile = os.Link })
	var published *PublishedError
	if err := PublishNew(tmp, path); !errors.As(err, &published) || published.Path != path {
		t.Fatalf("published file reported as a failed publication: %v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "new" {
		t.Fatal("published content", string(data))
	}
}
