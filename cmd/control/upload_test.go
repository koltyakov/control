package main

import (
	"bytes"
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/client"
	"github.com/koltyakov/control/internal/gateway"
	"github.com/koltyakov/control/internal/installation"
	"github.com/koltyakov/control/internal/node"
)

func TestUploadCLI(t *testing.T) {
	t.Setenv("CONTROL_HOME", t.TempDir())
	for _, key := range []string{"CONTROL_GATEWAY", "CONTROL_USER_KEY", "CONTROL_SUPERUSER_KEY", "CONTROL_TOKEN", "CONTROL_CONFIG", "CONTROL_API"} {
		t.Setenv(key, "")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	const account = "upload-cli-account-key-1234567890"
	const common = "upload-cli-common-key-1234567890"
	g, err := gateway.New(t.TempDir(), common, gateway.Options{SuperuserKey: account})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = g.Close() }()
	s := httptest.NewServer(g.Handler())
	defer s.Close()
	if err = installation.SaveAdmin(installation.AdminProfile{Gateway: s.URL, Key: account}); err != nil {
		t.Fatal(err)
	}
	w, err := node.New(node.Config{Name: "worker", Gateway: s.URL, Token: common, DataDir: t.TempDir(), WorkDir: t.TempDir(), RelayOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	if err = w.Start(ctx); err != nil {
		t.Fatal(err)
	}
	c := (client.Client{}).WithStandalone(ctx, client.StandaloneConfig{Gateway: client.Admin{URL: s.URL, Key: account},
		StateDir: filepath.Join(installation.Home(), "clients"), RelayOnly: true, AccountRouting: true})
	defer func() { _ = c.Close() }()
	file := filepath.Join(t.TempDir(), "local.bin")
	data := bytes.Repeat([]byte("cli\x00"), 100000)
	if err = os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	// The worker can still hold the stream after returning a publication
	// receipt. Only read status until it is safe to resume or abort.
	waitPublished := func(id string) {
		t.Helper()
		for {
			status, err := c.UploadStatus(ctx, "worker", id, false)
			if err != nil {
				t.Fatal(id, err)
			}
			if status.State != "published" {
				t.Fatalf("upload %s: expected published, got %s", id, status.State)
			}
			if !status.Active {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("upload %s still active: %v", id, ctx.Err())
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	exercise := func(id, remote string, invoke func([]string) error) {
		t.Helper()
		command := func(args ...string) {
			t.Helper()
			if err := invoke(args); err != nil {
				t.Fatal(args, err)
			}
		}
		command("start", "worker", file, remote, "--id", id)
		command("status", "worker", id)
		waitPublished(id)
		command("resume", "worker", id, file)
		waitPublished(id)
		command("abort", "worker", id)
		got, err := os.ReadFile(filepath.Join(w.Config.WorkDir, remote))
		if err != nil || !bytes.Equal(got, data) {
			t.Fatal(id, "CLI content", err)
		}
	}
	exercise("cli", "remote.bin", func(args []string) error { return uploadCLI(ctx, c, args) })
	for _, args := range [][]string{{}, {"start", "worker"}, {"start", "worker", file, "remote.bin", "--timeout", "25h"}, {"status", "worker", "cli", "unexpected"}} {
		if err = uploadCLI(ctx, c, args); err == nil {
			t.Fatal("bad CLI arguments accepted", args)
		}
	}
	// Go through the real entrypoint too: command routing must initialize an
	// account client from saved login without requiring a local node profile.
	exercise("entrypoint", "entrypoint.bin", func(args []string) error { return run(ctx, append([]string{"upload"}, args...)) })
}
