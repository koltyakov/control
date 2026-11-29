package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"path"

	"github.com/koltyakov/control/skills"
	mcpskills "github.com/modelcontextprotocol/go-sdk/extensions/skills"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.yaml.in/yaml/v4"
)

func addControlSkill(server *mcp.Server) error {
	const root = "control/SKILL.md"
	entry := &mcpskills.Skill{URI: "skill://" + root}
	var manifest []*mcpskills.Resource
	err := fs.WalkDir(skills.ControlFiles, "control", func(file string, item fs.DirEntry, err error) error {
		if err != nil || item.IsDir() {
			return err
		}
		data, err := skills.ControlFiles.ReadFile(file)
		if err != nil {
			return err
		}
		resource := &mcp.Resource{URI: "skill://" + file, Name: path.Base(file), MIMEType: "text/markdown"}
		if file == root {
			// The first YAML document is the frontmatter. Keep the file bytes intact.
			if err := yaml.NewDecoder(bytes.NewReader(data)).Decode(&entry.Frontmatter); err != nil {
				return err
			}
			resource.Name = entry.Frontmatter.Name()
			resource.Description = entry.Frontmatter.Description()
		}
		manifest = append(manifest, &mcpskills.Resource{
			URI: resource.URI, Size: int64(len(data)), Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(data)),
		})
		text := string(data)
		server.AddResource(resource, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{
				URI: resource.URI, MIMEType: resource.MIMEType, Text: text,
			}}}, nil
		})
		return nil
	})
	if err != nil {
		return err
	}
	entry.Resources = mcpskills.StaticResources(manifest...)
	// Baseline limits reject an oversized bundle, which makes MCPServer panic at
	// startup. Existing tests that construct the server catch this before release.
	return mcpskills.Add(server, []*mcpskills.Skill{entry}, &mcpskills.ServerOptions{Limits: mcpskills.BaselineLimits()})
}
