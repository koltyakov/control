package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"unicode/utf8"

	"github.com/koltyakov/control/skills"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.yaml.in/yaml/v4"
)

const mcpSkillsExtension = "io.modelcontextprotocol/skills"

// The tagged SDK lacks extensions/skills. Control serves one static skill.
type mcpSkill struct {
	URI         string             `json:"uri"`
	Frontmatter map[string]any     `json:"frontmatter"`
	Resources   []mcpSkillResource `json:"resources"`
}

type mcpSkillResource struct {
	URI    string `json:"uri"`
	Size   int    `json:"size"`
	Digest string `json:"digest"`
}

type mcpSkillResult struct {
	mcp.ResultBase
	*mcp.Cacheable
	ResultType string      `json:"resultType,omitempty"`
	Skills     []*mcpSkill `json:"skills,omitzero"` // An empty catalog is still listed.
	Skill      *mcpSkill   `json:"skill,omitempty"`
}

func skillResult(meta mcp.Meta) *mcpSkillResult {
	result := &mcpSkillResult{}
	if modernMCPRequest(meta) {
		result.ResultType = "complete"
		result.Cacheable = &mcp.Cacheable{CacheScope: "public"}
	}
	return result
}

func (c Client) addControlSkill(server *mcp.Server) error {
	const root = "control/SKILL.md"
	entry := &mcpSkill{URI: "skill://" + root}
	total := 0
	err := fs.WalkDir(skills.ControlFiles, "control", func(file string, item fs.DirEntry, err error) error {
		if err != nil || item.IsDir() {
			return err
		}
		data, err := skills.ControlFiles.ReadFile(file)
		if err != nil {
			return err
		}
		total += len(data)
		if len(entry.Resources) >= 512 || total > 16<<20 {
			return errors.New("skill exceeds the MCP baseline of 512 files or 16 MiB")
		}
		resource := &mcp.Resource{URI: "skill://" + file, Name: path.Base(file), MIMEType: "text/markdown"}
		if file == root {
			// The first YAML document is the frontmatter. Keep the file bytes intact.
			if err := yaml.NewDecoder(bytes.NewReader(data)).Decode(&entry.Frontmatter); err != nil {
				return err
			}
			resource.Name, _ = entry.Frontmatter["name"].(string)
			resource.Description, _ = entry.Frontmatter["description"].(string)
			if resource.Name != "control" || resource.Description == "" || utf8.RuneCountInString(resource.Description) > 1024 {
				return errors.New("invalid Control skill name or description")
			}
		}
		entry.Resources = append(entry.Resources, mcpSkillResource{
			URI: resource.URI, Size: len(data), Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(data)),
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
	list := func(_ context.Context, session *mcp.ServerSession, params *mcp.ListResourcesParams) (*mcpSkillResult, error) {
		if params == nil {
			params = &mcp.ListResourcesParams{}
		}
		if params.Cursor != "" {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "invalid cursor: skills/list has one page"}
		}
		result := skillResult(params.Meta)
		result.Skills = []*mcpSkill{entry}
		if result.Cacheable != nil {
			result.CacheScope = "private" // The list depends on the client.
		}
		request := &mcp.ServerRequest[*mcp.ListResourcesParams]{Session: session, Params: params}
		if info := request.ClientInfo(); info != nil && c.HasHostSkill != nil && c.HasHostSkill(info.Name) {
			// A second copy would only repeat the same skill as control:control.
			// skills/get and resources/read still serve it by URI.
			result.Skills = []*mcpSkill{}
		}
		return result, nil
	}
	get := func(_ context.Context, _ *mcp.ServerSession, params *mcp.ReadResourceParams) (*mcpSkillResult, error) {
		if params == nil || params.URI != entry.URI {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "unknown skill URI"}
		}
		result := skillResult(params.Meta)
		result.Skill = entry
		return result, nil
	}
	return errors.Join(
		mcp.AddReceivingCustomMethod(server, "skills/list", list),
		mcp.AddReceivingCustomMethod(server, "skills/get", get),
	)
}
