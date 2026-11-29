package main

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"reflect"
	"testing"
	"time"

	"github.com/koltyakov/control/skills"
	mcpskills "github.com/modelcontextprotocol/go-sdk/extensions/skills"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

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
	if err := mcpskills.AddMethods(host); err != nil {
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
	if _, ok := discovery.Capabilities.Extensions[mcpskills.ExtensionID]; !ok || discovery.Capabilities.Resources == nil {
		t.Fatalf("missing skills or resources capability: %+v", discovery.Capabilities)
	}
	page, err := mcpskills.ListPage(ctx, session, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Skills) != 1 || page.NextCursor != "" {
		t.Fatalf("unexpected catalog: %+v", page)
	}
	entry := page.Skills[0]
	if entry.URI != "skill://control/SKILL.md" || entry.Frontmatter.Name() != "control" {
		t.Fatalf("unexpected skill: %+v", entry)
	}
	get, err := mcpskills.Get(ctx, session, &mcpskills.GetSkillParams{URI: entry.URI})
	if err != nil || !reflect.DeepEqual(get.Skill, entry) {
		t.Fatalf("skills/get differs from skills/list: %+v, %v", get, err)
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
		return mcpskills.VerifyResource(entry, "skill://"+file, data)
	})
	manifest, static := entry.Resources.List()
	if err != nil || !static || len(manifest) != files {
		t.Fatalf("manifest has %d entries for %d embedded files: %v", len(manifest), files, err)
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
			if err := mcpskills.VerifySkillMD(entry, []byte(content.Text)); err != nil {
				t.Fatal(err)
			}
		}
	}
	_, err = mcpskills.Get(ctx, session, &mcpskills.GetSkillParams{URI: "skill://unknown/SKILL.md"})
	var rpcErr *jsonrpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.Code != -32602 {
		t.Fatalf("unknown skill: %v", err)
	}
	_, err = session.ReadResource(ctx, &mcp.ReadResourceParams{URI: "skill://control/../go.mod"})
	if !errors.As(err, &rpcErr) || rpcErr.Code != -32602 {
		t.Fatalf("resource outside the manifest: %v", err)
	}
}
