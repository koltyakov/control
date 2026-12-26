package client

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// addDownloadTool registers control_download. localPath follows the rules of
// control_upload: it is a path on this server's host, never on the worker.
func (c Client) addDownloadTool(local func(string, string, map[string]any, []string, func(context.Context, json.RawMessage) (any, error)), text map[string]any) {
	properties := map[string]any{"node": text, "id": text, "localPath": text, "overwrite": map[string]any{"type": "boolean"}, "timeoutSeconds": map[string]any{"type": "integer", "minimum": 1, "maximum": 86400}}
	local("control_download", "Download one artifact to a file on the MCP server host, SHA-256 verified. Refuses an existing localPath; set overwrite only if the user accepts replacing it. A failed download keeps localPath.partial and the same call resumes it. Returns metadata only.", properties, []string{"node", "id", "localPath"}, func(ctx context.Context, args json.RawMessage) (any, error) {
		var q DownloadSpec
		if err := json.Unmarshal(args, &q); err != nil {
			return nil, err
		}
		if q.TimeoutSeconds == 0 {
			q.TimeoutSeconds = 3600 // As for uploads.
		}
		request, _ := ctx.Value(uploadProgressKey{}).(*mcp.CallToolRequest)
		notify := newProgressNotifier(ctx, request)
		defer notify.stop()
		if notify != nil {
			q.Progress = func(received, total int64) {
				notify.report(float64(received), float64(total), fmt.Sprintf("Download %d of %d bytes", received, total))
			}
		}
		return c.DownloadArtifact(ctx, q)
	})
}
