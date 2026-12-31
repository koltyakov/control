package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"reflect"
	"testing"
	"time"

	"github.com/koltyakov/control/skills"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.yaml.in/yaml/v4"
)

type skillEntry struct {
	URI         string         `json:"uri"`
	Frontmatter map[string]any `json:"frontmatter"`
	Resources   []struct {
		URI    string `json:"uri"`
		Size   int    `json:"size"`
		Digest string `json:"digest"`
	} `json:"resources"`
}

type skillResponse struct {
	mcp.ResultBase
	ResultType string       `json:"resultType"`
	CacheScope string       `json:"cacheScope"`
	TTLMs      *int         `json:"ttlMs"`
	NextCursor string       `json:"nextCursor"`
	Skills     []skillEntry `json:"skills"`
	Skill      *skillEntry  `json:"skill"`
}

func (r *skillResponse) complete(scope string) bool {
	return r.ResultType == "complete" && r.CacheScope == scope && r.TTLMs != nil && *r.TTLMs == 0
}

func TestMCPStdioServesEmbeddedSkill(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	t.Setenv("CONTROL_TEST_CLI_MAIN", "1")
	t.Setenv("CONTROL_HOME", t.TempDir())
	t.Setenv("CONTROL_CONFIG", "")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	host := mcp.NewClient(&mcp.Implementation{Name: "skill-test", Version: "1"}, nil)
	if err := mcp.AddSendingCustomMethod[*mcp.ListResourcesParams, *skillResponse](host, "skills/list"); err != nil {
		t.Fatal(err)
	}
	if err := mcp.AddSendingCustomMethod[*mcp.ReadResourceParams, *skillResponse](host, "skills/get"); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, executable, "mcp")
	cmd.Dir = t.TempDir()
	session, err := host.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()
	discovery, err := session.Discover(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := discovery.Capabilities.Extensions["io.modelcontextprotocol/skills"]; !ok || discovery.Capabilities.Resources == nil {
		t.Fatalf("missing skills or resources capability: %+v", discovery.Capabilities)
	}
	list := mcp.CallCustomMethod[*mcp.ListResourcesParams, *skillResponse]
	get := mcp.CallCustomMethod[*mcp.ReadResourceParams, *skillResponse]
	page, err := list(ctx, session, "skills/list", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !page.complete("private") || len(page.Skills) != 1 || page.NextCursor != "" || page.Skill != nil {
		t.Fatalf("unexpected catalog: %+v", page)
	}
	entry := page.Skills[0]
	if entry.URI != "skill://control/SKILL.md" || entry.Frontmatter["name"] != "control" {
		t.Fatalf("unexpected skill: %+v", entry)
	}
	got, err := get(ctx, session, "skills/get", &mcp.ReadResourceParams{URI: entry.URI})
	if err != nil || !got.complete("public") || got.Skills != nil || !reflect.DeepEqual(got.Skill, &entry) {
		t.Fatalf("skills/get differs from skills/list: %+v, %v", got, err)
	}

	// Verify completeness from the installer source, without requesting any files.
	files := 0
	err = fs.WalkDir(skills.ControlFiles, "control", func(file string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		files++
		data, err := skills.ControlFiles.ReadFile(file)
		if err != nil {
			return err
		}
		for _, resource := range entry.Resources {
			if resource.URI == "skill://"+file {
				if resource.Size != len(data) || resource.Digest != fmt.Sprintf("sha256:%x", sha256.Sum256(data)) {
					return fmt.Errorf("incorrect size or digest for %s", file)
				}
				return nil
			}
		}
		return fmt.Errorf("missing manifest entry for %s", file)
	})
	if err != nil || len(entry.Resources) != files {
		t.Fatalf("manifest has %d entries for %d embedded files: %v", len(entry.Resources), files, err)
	}

	// A host activates the skill, then follows one relative reference on demand.
	for _, file := range []string{"control/SKILL.md", "control/references/transfers.md"} {
		uri := "skill://" + file
		read, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
		if err != nil || len(read.Contents) != 1 {
			t.Fatalf("read %s: %+v, %v", uri, read, err)
		}
		content := read.Contents[0]
		want, err := skills.ControlFiles.ReadFile(file)
		if err != nil || content.URI != uri || content.MIMEType != "text/markdown" || !bytes.Equal([]byte(content.Text), want) {
			t.Fatalf("%s did not return the embedded Markdown: %v", uri, err)
		}
		if uri == entry.URI {
			var frontmatter map[string]any
			if err := yaml.Unmarshal(want, &frontmatter); err != nil || !reflect.DeepEqual(frontmatter, entry.Frontmatter) {
				t.Fatalf("skill frontmatter differs from the catalog: %v", err)
			}
		}
	}
	_, err = list(ctx, session, "skills/list", &mcp.ListResourcesParams{Cursor: "unknown"})
	var rpcErr *jsonrpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.Code != -32602 {
		t.Fatalf("unknown cursor: %v", err)
	}
	_, err = get(ctx, session, "skills/get", &mcp.ReadResourceParams{URI: "skill://unknown/SKILL.md"})
	if !errors.As(err, &rpcErr) || rpcErr.Code != -32602 {
		t.Fatalf("unknown skill: %v", err)
	}
	_, err = session.ReadResource(ctx, &mcp.ReadResourceParams{URI: "skill://control/../go.mod"})
	if !errors.As(err, &rpcErr) || rpcErr.Code != -32602 {
		t.Fatalf("resource outside the manifest: %v", err)
	}
}
