package node

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/koltyakov/control/internal/model"
)

// Something else may remove or truncate stored content. Storing the same bytes
// again must repair it, both by import and by pull.
func TestStoringArtifactAgainRestoresContent(t *testing.T) {
	source, worker, _ := cluster(t, true, nil)
	const content = "stored content"
	damage := map[string]func(string) error{
		"missing":   os.Remove,
		"truncated": func(path string) error { return os.Truncate(path, 3) },
	}
	for name, damaged := range damage {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(worker.Config.WorkDir, name+".txt"), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			var a, again model.Artifact
			call(t, source, "worker", "artifacts.export", map[string]string{"path": name + ".txt"}, &a)
			check := func(how string, n *Node) {
				t.Helper()
				data, err := os.ReadFile(n.artifactPath(a.ID))
				if err != nil || string(data) != content {
					t.Errorf("%s left %q: %v", how, data, err)
				}
				if used, want := n.artifactUsed, int64(len(content)); used != want {
					t.Errorf("%s accounts %d bytes, want %d", how, used, want)
				}
			}
			if err := damaged(worker.artifactPath(a.ID)); err != nil {
				t.Fatal(err)
			}
			// The budget has no room for the lost content besides its replacement.
			worker.Config.MaxArtifactBytes = int64(len(content))
			if info, err := os.Lstat(worker.artifactPath(a.ID)); err == nil {
				worker.Config.MaxArtifactBytes += info.Size()
			}
			defer func() { worker.Config.MaxArtifactBytes = 0 }()
			// Neither may a transfer that nobody resumes, once its partial is gone.
			worker.chargeArtifact(strings.Repeat("f", 64)+".partial", 5)
			call(t, source, "worker", "artifacts.export", map[string]string{"path": name + ".txt"}, &again)
			check("import", worker)

			var delivered model.Artifact
			call(t, source, "worker", "artifacts.deliver", map[string]any{"id": a.ID, "target": "source"}, &delivered)
			if err := os.Remove(source.artifactPath(a.ID)); err != nil {
				t.Fatal(err)
			}
			// So did the partial of an earlier attempt.
			source.chargeArtifact(source.artifactPath(a.ID)+".partial", 5)
			source.Config.MaxArtifactBytes = int64(len(content))
			defer func() { source.Config.MaxArtifactBytes = 0 }()
			call(t, source, "worker", "artifacts.deliver", map[string]any{"id": a.ID, "target": "source"}, &delivered)
			check("pull", source)
		})
	}
}

func TestReadOnlyWorkspaceIsRemoved(t *testing.T) {
	_, worker, _ := cluster(t, true, nil)
	workspace := filepath.Join(worker.Config.WorkDir, "tasks", "read-only")
	nested := filepath.Join(workspace, "module", "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "kept"), nil, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "file"), nil, 0o444); err != nil {
		t.Fatal(err)
	}
	_ = os.Symlink(outside, filepath.Join(nested, "link")) // Needs a privilege on Windows.
	if err := errors.Join(os.Chmod(outside, 0o555), os.Chmod(nested, 0), os.Chmod(filepath.Dir(nested), 0o555)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(outside, 0o755) })
	if err := worker.removeTaskFiles("read-only"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(workspace); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("workspace remains:", err)
	}
	if info, err := os.Stat(outside); err != nil || info.Mode().Perm()&0o200 != 0 && os.PathSeparator == '/' {
		t.Fatal("cleanup followed a link out of the workspace", info.Mode(), err)
	}
	if _, err := os.Stat(filepath.Join(outside, "kept")); err != nil {
		t.Fatal(err)
	}
}
