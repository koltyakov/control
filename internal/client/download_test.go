package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// artifactHost is a local node API that serves artifacts from memory.
type artifactHost struct {
	Client
	mu      sync.Mutex
	content map[string][]byte
	calls   int
	offsets []int64
	// serving runs before each download's bytes are sent.
	serving func(w http.ResponseWriter, r *http.Request, body []byte)
}

func newArtifactHost(t *testing.T, contents ...string) (*artifactHost, []string) {
	t.Helper()
	h := &artifactHost{content: map[string][]byte{}}
	var ids []string
	for _, content := range contents {
		ids = append(ids, fmt.Sprintf("%x", sha256.Sum256([]byte(content))))
		h.content[ids[len(ids)-1]] = []byte(content)
	}
	server := httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(server.Close)
	h.Client = Client{URL: server.URL}
	return h, ids
}

func (h *artifactHost) serve(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	h.calls++
	h.mu.Unlock()
	if r.URL.Path == "/v1/call" {
		var refs []model.Artifact
		for id, content := range h.content {
			refs = append(refs, model.Artifact{Node: "worker", ID: id, SHA256: id, Size: int64(len(content))})
		}
		_ = json.NewEncoder(w).Encode(model.Response{Result: model.JSON(refs)})
		return
	}
	var q struct {
		Artifact model.Artifact
		Offset   int64
	}
	if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	h.mu.Lock()
	h.offsets = append(h.offsets, q.Offset)
	serving := h.serving
	h.mu.Unlock()
	body := h.content[q.Artifact.ID][q.Offset:]
	if serving != nil {
		serving(w, r, body)
		return
	}
	_, _ = w.Write(body)
}

func (h *artifactHost) requests() (int, []int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls, append([]int64(nil), h.offsets...)
}

func wantFile(t *testing.T, path, content string) {
	t.Helper()
	if data, err := os.ReadFile(path); err != nil || string(data) != content {
		t.Fatalf("%s holds %q, %v; want %q", filepath.Base(path), data, err, content)
	}
}

func wantMissing(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s exists: %v", path, err)
		}
	}
}

func wantDestinationExists(t *testing.T, err error, outcome string) {
	t.Helper()
	var rpc *model.RPCError
	if !errors.As(err, &rpc) || rpc.Code != "destination_exists" || rpc.Outcome != outcome {
		t.Fatalf("want destination_exists with outcome %s, got %#v", outcome, err)
	}
}

func TestDownloadRefusesExistingDestinationBeforeTransfer(t *testing.T) {
	h, ids := newArtifactHost(t, "artifact")
	dir := t.TempDir()
	dest := filepath.Join(dir, "result")
	if err := os.WriteFile(dest, []byte("mine"), 0600); err != nil {
		t.Fatal(err)
	}
	spec := DownloadSpec{Node: "worker", ID: ids[0], LocalPath: dest}
	_, err := h.DownloadArtifact(t.Context(), spec)
	wantDestinationExists(t, err, "not_sent")
	wantFile(t, dest, "mine")
	wantMissing(t, dest+".partial", dest+".partial.lock")
	for _, overwrite := range []bool{false, true} {
		spec.Overwrite = overwrite
		spec.LocalPath = dir
		_, err = h.DownloadArtifact(t.Context(), spec)
		wantDestinationExists(t, err, "not_sent")
	}
	for _, path := range []string{"", dir + string(os.PathSeparator), filepath.Join(dir, "missing", "result")} {
		spec.LocalPath = path
		if _, err = h.DownloadArtifact(t.Context(), spec); err == nil {
			t.Fatal("accepted destination", path)
		}
	}
	wantMissing(t, filepath.Join(dir, "missing"))
	if calls, _ := h.requests(); calls != 0 {
		t.Fatal("contacted the worker for a refused destination", calls)
	}
}

func TestDownloadKeepsVerifiedPartialAfterCollision(t *testing.T) {
	h, ids := newArtifactHost(t, "artifact")
	dest := filepath.Join(t.TempDir(), "result")
	h.serving = func(w http.ResponseWriter, _ *http.Request, body []byte) {
		if err := os.WriteFile(dest, []byte("theirs"), 0600); err != nil {
			t.Error(err)
		}
		_, _ = w.Write(body)
	}
	spec := DownloadSpec{Node: "worker", ID: ids[0], LocalPath: dest}
	result, err := h.DownloadArtifact(t.Context(), spec)
	wantDestinationExists(t, err, model.OutcomeNotAccepted)
	var failed *DownloadError
	if !errors.As(err, &failed) || failed.Result != result || result.Partial != dest+".partial" || result.BytesReceived != 8 {
		t.Fatalf("collision result %+v: %v", result, err)
	}
	if !strings.Contains(err.Error(), dest+".partial") || !strings.Contains(err.Error(), "--overwrite") {
		t.Fatal("collision does not say how to continue:", err)
	}
	wantFile(t, dest, "theirs")
	wantFile(t, dest+".partial", "artifact")
	// The next refusal comes before the transfer and still names the partial.
	if _, err = h.DownloadArtifact(t.Context(), spec); err == nil || !strings.Contains(err.Error(), dest+".partial") {
		t.Fatal("kept partial not reported", err)
	}
	spec.Overwrite = true
	result, err = h.DownloadArtifact(t.Context(), spec)
	if err != nil || result.ResumedFrom != 8 || result.BytesReceived != 0 || result.Partial != "" || result.Path != dest {
		t.Fatalf("overwrite after a collision: %+v, %v", result, err)
	}
	wantFile(t, dest, "artifact")
	wantMissing(t, dest+".partial")
	if _, offsets := h.requests(); len(offsets) != 1 {
		t.Fatal("downloaded again after a collision", offsets)
	}
}

func TestDownloadOverwriteReplacesTheNamedEntryOnly(t *testing.T) {
	h, ids := newArtifactHost(t, "artifact", "different")
	dir := t.TempDir()
	dest := filepath.Join(dir, "result")
	// An attempt that stopped before removing its partial left two names.
	if err := os.WriteFile(dest, []byte("artifact"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(dest, dest+".partial"); err != nil {
		t.Skip("hard links unavailable:", err)
	}
	other := filepath.Join(dir, "other-name")
	if err := os.Link(dest, other); err != nil {
		t.Fatal(err)
	}
	result, err := h.DownloadArtifact(t.Context(), DownloadSpec{Node: "worker", ID: ids[1], LocalPath: dest, Overwrite: true})
	if err != nil || result.ResumedFrom != 0 || result.BytesReceived != 9 || result.SHA256 != ids[1] {
		t.Fatalf("overwrite: %+v, %v", result, err)
	}
	wantFile(t, dest, "different")
	wantFile(t, other, "artifact")

	target, link := filepath.Join(dir, "target"), filepath.Join(dir, "link")
	if err = os.WriteFile(target, []byte("linked"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(target, link); err != nil {
		t.Skip("symbolic links unavailable:", err)
	}
	spec := DownloadSpec{Node: "worker", ID: ids[0], LocalPath: link}
	_, err = h.DownloadArtifact(t.Context(), spec)
	wantDestinationExists(t, err, "not_sent")
	spec.Overwrite = true
	if _, err = h.DownloadArtifact(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	wantFile(t, target, "linked")
	if info, err := os.Lstat(link); err != nil || !info.Mode().IsRegular() {
		t.Fatal("link not replaced by the file", info, err)
	}
}

func TestDownloadVerifiesResumedAndReceivedBytes(t *testing.T) {
	h, ids := newArtifactHost(t, "artifact")
	dest := filepath.Join(t.TempDir(), "result")
	spec := DownloadSpec{Node: "worker", ID: ids[0], LocalPath: dest}
	for _, step := range []struct {
		partial string
		resumed int64
		bytes   int64
		offsets []int64
	}{
		{"arti", 4, 4, []int64{4}},
		{"nope", 0, 12, []int64{4, 0}}, // Other content is fetched again, once.
	} {
		if err := os.WriteFile(dest+".partial", []byte(step.partial), 0600); err != nil {
			t.Fatal(err)
		}
		_, before := h.requests()
		result, err := h.DownloadArtifact(t.Context(), spec)
		if err != nil || result.ResumedFrom != step.resumed || result.BytesReceived != step.bytes {
			t.Fatalf("partial %q: %+v, %v", step.partial, result, err)
		}
		if _, offsets := h.requests(); fmt.Sprint(offsets[len(before):]) != fmt.Sprint(step.offsets) {
			t.Fatal("offsets", offsets, step.offsets)
		}
		wantFile(t, dest, "artifact")
		if err = os.Remove(dest); err != nil {
			t.Fatal(err)
		}
	}
	h.serving = func(w http.ResponseWriter, _ *http.Request, body []byte) {
		_, _ = w.Write(bytes.Repeat([]byte("x"), len(body)))
	}
	result, err := h.DownloadArtifact(t.Context(), spec)
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") || result.Partial != "" {
		t.Fatalf("corrupt download: %+v, %v", result, err)
	}
	wantMissing(t, dest, dest+".partial")
	if err = os.Mkdir(dest+".partial", 0700); err != nil {
		t.Fatal(err)
	}
	if _, err = h.DownloadArtifact(t.Context(), spec); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatal("wrote through an unexpected partial", err)
	}
}

func TestDownloadCancellationLeavesResumablePartial(t *testing.T) {
	h, ids := newArtifactHost(t, "artifact")
	dest := filepath.Join(t.TempDir(), "result")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	h.serving = func(w http.ResponseWriter, r *http.Request, body []byte) {
		_, _ = w.Write(body[:3])
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}
	spec := DownloadSpec{Node: "worker", ID: ids[0], LocalPath: dest, Progress: func(received, total int64) {
		if received == 3 && total == 8 {
			cancel()
		}
	}}
	result, err := h.DownloadArtifact(ctx, spec)
	if !errors.Is(err, context.Canceled) || result.BytesReceived != 3 || result.Partial != dest+".partial" {
		t.Fatalf("cancelled download: %+v, %v", result, err)
	}
	wantMissing(t, dest)
	wantFile(t, dest+".partial", "art")
	h.serving = nil
	if result, err = h.DownloadArtifact(t.Context(), spec); err != nil || result.ResumedFrom != 3 || result.BytesReceived != 5 {
		t.Fatalf("resumed download: %+v, %v", result, err)
	}
	wantFile(t, dest, "artifact")
}

// The file is complete once it has its name; only publication itself can fail.
func TestDownloadSeparatesCleanupFromPublication(t *testing.T) {
	h, ids := newArtifactHost(t, "artifact")
	t.Cleanup(func() { publishNew = store.PublishNew })
	dir := t.TempDir()
	spec := DownloadSpec{Node: "worker", ID: ids[0], LocalPath: filepath.Join(dir, "published")}
	publishNew = func(partial, path string) error {
		if err := os.Link(partial, path); err != nil {
			return err
		}
		return &store.PublishedError{Path: path, Err: errors.New("cannot remove partial")}
	}
	result, err := h.DownloadArtifact(t.Context(), spec)
	if err != nil || !strings.Contains(result.Warning, "cannot remove partial") || result.Partial != "" {
		t.Fatalf("published file reported as failed: %+v, %v", result, err)
	}
	wantFile(t, spec.LocalPath, "artifact")

	publishNew = func(string, string) error { return errors.New("no hard links here") }
	spec.LocalPath = filepath.Join(dir, "unpublished")
	result, err = h.DownloadArtifact(t.Context(), spec)
	if err == nil || !strings.Contains(err.Error(), "no hard links here") || !strings.Contains(err.Error(), "--overwrite") || result.Partial == "" {
		t.Fatalf("failed publication: %+v, %v", result, err)
	}
	wantMissing(t, spec.LocalPath)
	wantFile(t, result.Partial, "artifact")
	spec.Overwrite = true
	if result, err = h.DownloadArtifact(t.Context(), spec); err != nil || result.BytesReceived != 0 {
		t.Fatalf("overwrite without hard links: %+v, %v", result, err)
	}
}

func TestDownloadMCP(t *testing.T) {
	h, ids := newArtifactHost(t, "artifact")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	server, err := h.MCPServer().Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server.Close() }()
	progress := make(chan *mcp.ProgressNotificationParams, 8)
	session, err := mcp.NewClient(&mcp.Implementation{Name: "download-test", Version: "1"}, &mcp.ClientOptions{ProgressNotificationHandler: func(_ context.Context, r *mcp.ProgressNotificationClientRequest) {
		progress <- r.Params
	}}).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()
	h.serving = func(w http.ResponseWriter, _ *http.Request, body []byte) {
		_, _ = w.Write(body[:3])
		_ = http.NewResponseController(w).Flush()
		// The rest waits for the notification, which the result would overtake.
		select {
		case p := <-progress:
			if p.ProgressToken != "download" || p.Progress != 3 || p.Total != 8 {
				t.Errorf("progress %+v", p)
			}
		case <-ctx.Done():
			t.Error("missing download progress")
		}
		_, _ = w.Write(body[3:])
	}
	dest := filepath.Join(t.TempDir(), "result")
	args := map[string]any{"node": "worker", "id": ids[0], "localPath": dest}
	params := &mcp.CallToolParams{Name: "control_download", Arguments: args}
	params.SetProgressToken("download")
	tool, err := session.CallTool(ctx, params)
	if err != nil || tool.IsError {
		t.Fatal(tool, err)
	}
	want := string(model.JSON(DownloadResult{ID: ids[0], Size: 8, SHA256: ids[0], Path: dest, BytesReceived: 8}))
	if got := tool.Content[0].(*mcp.TextContent).Text; got != want {
		t.Fatalf("result %s, want %s", got, want)
	}
	wantFile(t, dest, "artifact")

	var failure struct {
		Code, Outcome, Message string
		Result                 *DownloadResult
	}
	call := func(args map[string]any) {
		t.Helper()
		tool, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "control_download", Arguments: args})
		if err != nil || !tool.IsError {
			t.Fatal("download accepted", args, tool, err)
		}
		failure.Result = nil
		if err = json.Unmarshal([]byte(tool.Content[0].(*mcp.TextContent).Text), &failure); err != nil {
			t.Fatal(err)
		}
	}
	call(args)
	if failure.Code != "destination_exists" || failure.Outcome != "not_sent" || failure.Result != nil {
		t.Fatalf("existing destination %+v", failure)
	}
	call(map[string]any{"node": "worker", "id": ids[0], "localPath": dest, "overwite": true})
	if failure.Outcome != "not_sent" {
		t.Fatalf("misspelled option %+v", failure)
	}
	late := filepath.Join(t.TempDir(), "late")
	h.serving = func(w http.ResponseWriter, _ *http.Request, body []byte) {
		if err := os.WriteFile(late, []byte("theirs"), 0600); err != nil {
			t.Error(err)
		}
		_, _ = w.Write(body)
	}
	call(map[string]any{"node": "worker", "id": ids[0], "localPath": late})
	if failure.Code != "destination_exists" || failure.Result == nil || failure.Result.Partial != late+".partial" || !strings.Contains(failure.Message, late+".partial") {
		t.Fatalf("late collision %+v", failure)
	}
	wantFile(t, late, "theirs")
}

func TestDownloadIsRefusedInVaultMode(t *testing.T) {
	peer := &fakeVaultPeer{}
	cs := vaultSession(t, peer)
	if _, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "control_download", Arguments: map[string]any{"node": "worker", "id": "x", "localPath": "result"}}); err == nil {
		t.Fatal("vault mode downloads to a local file")
	}
	if sent := peer.sent(); len(sent) != 0 {
		t.Fatal("refused download reached the broker", sent)
	}
	if !strings.Contains(cs.InitializeResult().Instructions, "control_download") {
		t.Fatal("vault instructions do not name the unavailable download")
	}
}
