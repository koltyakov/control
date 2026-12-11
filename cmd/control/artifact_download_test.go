package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/client"
	"github.com/koltyakov/control/internal/model"
)

func TestArtifactDownloadExclusiveDestination(t *testing.T) {
	const helper = "CONTROL_TEST_ARTIFACT_DEST"
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	first := fmt.Sprintf("%x", sha256.Sum256([]byte("first")))
	second := fmt.Sprintf("%x", sha256.Sum256([]byte("other")))
	if dest := os.Getenv(helper); dest != "" {
		c := client.Client{URL: os.Getenv("CONTROL_TEST_ARTIFACT_URL")}
		if err := artifactCLI(ctx, c, []string{"get", "worker", first, dest}); err != nil {
			t.Fatal(err)
		}
		return
	}

	dest := filepath.Join(t.TempDir(), "result")
	if err := os.WriteFile(dest+".partial", []byte("fi"), 0600); err != nil {
		t.Fatal(err)
	}
	entered, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/call" {
			var refs []model.Artifact
			for _, id := range []string{first, second} {
				refs = append(refs, model.Artifact{Node: "worker", ID: id, SHA256: id, Size: 5})
			}
			_ = json.NewEncoder(w).Encode(model.Response{Result: model.JSON(refs)})
			return
		}
		var q struct {
			Artifact model.Artifact
			Offset   int
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil || q.Artifact.ID != first || q.Offset != 2 {
			t.Errorf("unexpected download: %+v, %v", q, err)
			http.Error(w, "unexpected download", http.StatusBadRequest)
			return
		}
		close(entered)
		select {
		case <-resume:
			_, _ = fmt.Fprint(w, "rst")
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer release()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestArtifactDownloadExclusiveDestination$")
	cmd.Env = append(os.Environ(), helper+"="+dest, "CONTROL_TEST_ARTIFACT_URL="+server.URL)
	done := make(chan error, 1)
	go func() {
		out, err := cmd.CombinedOutput()
		if err != nil {
			err = fmt.Errorf("%w: %s", err, out)
		}
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("download exited before resuming: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	err := artifactCLI(ctx, client.Client{URL: server.URL}, []string{"get", "worker", second, dest})
	release()
	if childErr := <-done; childErr != nil {
		t.Fatal(childErr)
	}
	if err == nil || !strings.Contains(err.Error(), "already in progress") {
		t.Fatalf("competing download: %v", err)
	}
	if data, err := os.ReadFile(dest); err != nil || string(data) != "first" {
		t.Fatalf("published %q: %v", data, err)
	}
}
