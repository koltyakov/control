package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/upload"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// A failed attempt keeps its byte counts, the worker's code and the advice.
func TestUploadFailureKeepsAttemptInMCP(t *testing.T) {
	ctx, c, workers, _ := delegationCluster(t, true)
	const size = 16 << 20
	source := filepath.Join(t.TempDir(), "local.bin")
	if err := os.WriteFile(source, bytes.Repeat([]byte("bulk"), size/4), 0600); err != nil {
		t.Fatal(err)
	}
	workDir := workers[1].Config.WorkDir
	occupied := make(chan error, 1)
	go func() {
		// Once the worker admitted the upload, only publication checks again.
		for {
			if _, err := os.Stat(filepath.Join(workDir, upload.StagingDir)); err == nil {
				occupied <- os.WriteFile(filepath.Join(workDir, "remote.bin"), []byte("theirs"), 0600)
				return
			}
			select {
			case <-ctx.Done():
				occupied <- ctx.Err()
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	server, err := c.MCPServer().Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server.Close() }()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "upload-test", Version: "1"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()
	var failure struct {
		Code, Outcome, Message string
		Result                 *upload.Result
	}
	call := func(id, path string) {
		t.Helper()
		tool, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "control_upload", Arguments: map[string]any{"node": "second", "id": id, "localPath": source, "path": path}})
		if err != nil || !tool.IsError {
			t.Fatal("upload did not fail", tool, err)
		}
		failure.Result = nil
		if err = json.Unmarshal([]byte(tool.Content[0].(*mcp.TextContent).Text), &failure); err != nil {
			t.Fatal(err)
		}
	}
	call("collision", "remote.bin")
	if err = <-occupied; err != nil {
		t.Fatal(err)
	}
	if failure.Code != "destination_exists" || failure.Outcome != "unknown" || !strings.Contains(failure.Message, "query status before explicitly resuming") {
		t.Fatalf("publication failure %+v", failure)
	}
	if r := failure.Result; r == nil || r.ID != "collision" || r.State != "staging" || r.BytesSent != size || r.Offset != size || r.NodeID != workers[1].Identity.ID {
		t.Fatalf("lost attempt details %+v", failure.Result)
	}
	// The worker refused this one before the attempt began.
	call("refused", "remote.bin")
	if failure.Code != "destination_exists" || failure.Result != nil || !strings.Contains(failure.Message, "query status") {
		t.Fatalf("refused upload %+v", failure)
	}

	// An interrupted attempt can have sent more than the worker holds durably.
	attempt, cancel := context.WithCancel(ctx)
	defer cancel()
	result, err := c.Upload(attempt, UploadSpec{Node: "second", ID: "interrupted", LocalPath: source, Path: "interrupted.bin", Progress: func(upload.Result) { cancel() }})
	var failed *UploadError
	if !errors.As(err, &failed) || failed.Result != result {
		t.Fatalf("interrupted upload %+v: %v", result, err)
	}
	if result.Offset < upload.CheckpointBytes || result.BytesSent < result.Offset || result.State != "staging" {
		t.Fatalf("interrupted attempt accounting %+v", result)
	}
}
