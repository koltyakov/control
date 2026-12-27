//go:build !windows

package installation

import (
	"os"
	"strings"
	"syscall"
	"testing"
)

func TestSystemPathMustBeChangeableByRootOnly(t *testing.T) {
	type entry struct {
		uid, gid uint32
		mode     os.FileMode
		link     string
	}
	root := entry{mode: os.ModeDir | 0755}
	user := entry{uid: 501, gid: 20, mode: os.ModeDir | 0755}
	program := entry{mode: 0755}
	// The default macOS and Linux layout, with one Homebrew-style prefix.
	base := map[string]entry{
		"/": root, "/usr": root, "/usr/local": root, "/usr/local/bin": root, "/usr/local/lib": root,
		"/usr/local/lib/control": root, "/usr/local/lib/control/ID": {mode: os.ModeDir | 0700}, "/usr/local/lib/control/ID/control": program,
		"/Library": root, "/Library/Application Support": {gid: 80, mode: os.ModeDir | 0755}, "/Library/PrivilegedHelperTools": {mode: os.ModeDir | os.ModeSticky | 0755},
		"/home": root, "/home/me": user, "/home/me/bin": root, "/home/me/bin/control": program,
		"/opt": root, "/opt/brew": {uid: 501, gid: 80, mode: os.ModeDir | 0775}, "/Applications": {gid: 80, mode: os.ModeDir | 0775},
		"/private": root, "/private/tmp": {mode: os.ModeDir | os.ModeSticky | 0777}, "/tmp": {mode: os.ModeSymlink | 0755, link: "private/tmp"},
		"/srv": {mode: os.ModeDir | 0775}, "/srv/link": {mode: os.ModeSymlink | 0777, link: "../usr/local/lib/control"},
		"/srv/home": {mode: os.ModeSymlink | 0777, link: "/home/me"}, "/srv/loop": {mode: os.ModeSymlink | 0777, link: "loop"},
		"/srv/owned": {uid: 501, mode: 0755}, "/srv/shared": {gid: 50, mode: 0775}, "/srv/open": {mode: 0757},
	}
	for _, test := range []struct{ path, blocked string }{
		{path: "/usr/local/bin/control"},
		{path: "/usr/local/lib/control/ID/control"},
		{path: "/usr/local/lib/control/other/control"},
		{path: "/Library/PrivilegedHelperTools/Control/ID/control"},
		{path: "/Library/Application Support/control/node.json"},
		{path: "/var/lib/control/node.json"},
		{path: "/srv/link/ID/control"},
		{path: "/home/me/bin/control", blocked: "/home/me belongs to user ID 501"},
		{path: "/home/me/new/control", blocked: "/home/me belongs to user ID 501"},
		{path: "/srv/home/bin/control", blocked: "/home/me belongs to user ID 501"},
		{path: "/opt/brew/bin/control", blocked: "/opt/brew belongs to user ID 501"},
		{path: "/Applications/control", blocked: "/Applications is writable by group ID 80"},
		{path: "/tmp/control", blocked: "/private/tmp is writable by every user"},
		{path: "/srv/owned", blocked: "/srv/owned belongs to user ID 501"},
		{path: "/srv/shared", blocked: "/srv/shared is writable by group ID 50"},
		{path: "/srv/open", blocked: "/srv/open is writable by every user"},
		{path: "/srv/loop", blocked: "too many symbolic links"},
	} {
		t.Run(test.path, func(t *testing.T) {
			err := checkRootOnlyPath(test.path, func(path string) (os.FileInfo, error) {
				e, ok := base[path]
				if !ok {
					return nil, &os.PathError{Op: "lstat", Path: path, Err: syscall.ENOENT}
				}
				return hybridPathInfo{mode: e.mode, stat: syscall.Stat_t{Uid: e.uid, Gid: e.gid}}, nil
			}, func(path string) (string, error) { return base[path].link, nil })
			if test.blocked == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), test.blocked) {
				t.Fatalf("got %v, want %q", err, test.blocked)
			}
		})
	}
}
