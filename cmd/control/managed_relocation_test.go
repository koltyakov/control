//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/koltyakov/control/internal/testutil"
)

// A relocated service must recognize its stable path however the profile or
// os.Executable spells it. Otherwise each start would exec the same path again.
func TestManagedRelocationRecognizesStablePathSpellings(t *testing.T) {
	root := t.TempDir()
	profile := filepath.Join(root, "profile")
	state := filepath.Join(profile, "state")
	launch := filepath.Join(state, "runtime", "control")
	if err := os.MkdirAll(filepath.Dir(launch), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(launch, []byte("launch copy"), 0700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(state, "updates", "0123", "control_test_amd64")
	if err := os.MkdirAll(filepath.Dir(source), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, []byte("release asset"), 0700); err != nil {
		t.Fatal(err)
	}
	installed := filepath.Join(root, "bin", "control")
	if err := os.MkdirAll(filepath.Dir(installed), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(installed, []byte("installed CLI"), 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "alias")
	testutil.Symlink(t, profile, alias)
	aliasState := filepath.Join(alias, "state")
	canonical, err := filepath.EvalSymlinks(launch)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, dir, running string
		relocate           bool
	}{
		{"canonical", state, canonical, false},
		{"profile through symlink", aliasState, canonical, false},
		{"executable through symlink", state, filepath.Join(aliasState, "runtime", "control"), false},
		{"both through symlink", aliasState, filepath.Join(aliasState, "runtime", "control"), false},
		{"uncleaned executable", state, state + "/runtime/./control", false},
		{"versioned release asset", state, source, true},
		{"installed CLI", state, installed, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.relocate {
				// managedLaunchPath must still produce the exec target.
				path, err := managedLaunchPath(tc.dir, tc.running)
				if err != nil || path != canonical {
					t.Fatalf("launch path = %q, %v; want %q", path, err, canonical)
				}
			}
			got, err := managedRelocation(tc.dir, tc.running)
			if err != nil || got != tc.relocate {
				t.Fatalf("managedRelocation(%q, %q) = %v, %v; want %v", tc.dir, tc.running, got, err, tc.relocate)
			}
		})
	}
	t.Run("first relocation", func(t *testing.T) {
		fresh := filepath.Join(root, "fresh", "state")
		if err := os.MkdirAll(fresh, 0700); err != nil {
			t.Fatal(err)
		}
		if got, err := managedRelocation(fresh, source); err != nil || !got {
			t.Fatalf("missing runtime directory = %v, %v; want relocation", got, err)
		}
	})
	t.Run("launch beneath a regular file", func(t *testing.T) {
		// A launch path that cannot be inspected stops startup rather than
		// relocating to a path the replacement could not recognize either.
		blocked := filepath.Join(root, "blocked", "state")
		if err := os.MkdirAll(filepath.Join(blocked, "runtime"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(blocked, "runtime", "control"), nil, 0700); err != nil {
			t.Fatal(err)
		}
		if got, err := sameExecutable(installed, filepath.Join(blocked, "runtime", "control", "control")); err == nil || got {
			t.Fatalf("launch beneath a regular file = %v, %v; want error", got, err)
		}
	})
	t.Run("runtime is not a directory", func(t *testing.T) {
		broken := filepath.Join(root, "broken", "state")
		if err := os.MkdirAll(broken, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(broken, "runtime"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := managedRelocation(broken, source); err == nil {
			t.Fatal("non-directory runtime accepted")
		}
	})
}
