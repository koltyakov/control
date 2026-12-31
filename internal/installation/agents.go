package installation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/gofrs/flock"
	"github.com/koltyakov/control/internal/store"
	"github.com/koltyakov/control/skills"
	"github.com/pelletier/go-toml/v2"
	"github.com/tailscale/hujson"
)

type AgentPaths struct {
	MCP, Skill string
	ServerPath []string
	TOML       bool
}

func AgentLocations(agent, home, project string) (AgentPaths, error) {
	global := project == ""
	base := home
	if !global {
		base = project
	}
	var config, skill string
	server := []string{"mcpServers"}
	switch agent {
	case "opencode":
		if global {
			base = filepath.Join(home, ".config")
			if value := os.Getenv("XDG_CONFIG_HOME"); value != "" {
				base = value
			}
			config = "opencode/opencode.json"
			skill = "opencode/skills/control"
		} else {
			config = "opencode.json"
			skill = ".opencode/skills/control"
		}
		server = []string{"mcp", "servers"}
	case "claude":
		config = ".mcp.json"
		if global {
			config = ".claude.json"
		}
		skill = ".claude/skills/control"
	case "cursor":
		config = ".cursor/mcp.json"
		skill = ".cursor/skills/control"
	case "copilot":
		config = ".copilot/mcp-config.json"
		skill = ".copilot/skills/control"
		if !global {
			config = ".vscode/mcp.json"
			skill = ".github/skills/control"
			server = []string{"servers"}
		}
	case "codex":
		config = ".codex/config.toml"
		skill = ".codex/skills/control"
	case "windsurf":
		config = ".codeium/windsurf/mcp_config.json"
		skill = ".codeium/windsurf/skills/control"
		if !global {
			config = ".windsurf/mcp_config.json"
			skill = ".windsurf/skills/control"
		}
	case "antigravity":
		config = ".gemini/antigravity/mcp_config.json"
		skill = ".gemini/antigravity/skills/control"
		if !global {
			config = ".agents/mcp_config.json"
			skill = ".agents/skills/control"
		}
	case "agents":
		config = ".agents/mcp.json"
		skill = ".agents/skills/control"
	default:
		return AgentPaths{}, errors.New("client must be opencode, claude, cursor, copilot, codex, windsurf, antigravity, or agents")
	}
	return AgentPaths{MCP: filepath.Join(base, filepath.FromSlash(config)), Skill: filepath.Join(base, filepath.FromSlash(skill), "SKILL.md"), ServerPath: server, TOML: agent == "codex"}, nil
}

func InstallAgent(ctx context.Context, agent, project, binary, config string, mcp, skill bool) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	paths, err := AgentLocations(agent, home, project)
	if err != nil {
		return err
	}
	binary, err = filepath.Abs(binary)
	if err != nil {
		return err
	}
	config, err = filepath.Abs(config)
	if err != nil {
		return err
	}
	args := []string{"--config", config, "mcp"}
	if mcp {
		// OpenCode's native command preserves JSONC and unrelated configuration.
		if cli, err := exec.LookPath("opencode"); agent == "opencode" && err == nil {
			command := []string{"mcp", "add", "control"}
			if project == "" {
				command = append(command, "--global")
			}
			command = append(command, "--", binary)
			command = append(command, args...)
			cmd := exec.CommandContext(ctx, cli, command...)
			cmd.Dir = project
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			if err = cmd.Run(); err != nil {
				return err
			}
		} else {
			entry := map[string]any{"command": binary, "args": args, "type": "stdio"}
			if agent == "opencode" {
				entry = map[string]any{"type": "local", "command": append([]string{binary}, args...)}
			}
			if paths.TOML {
				delete(entry, "type")
			}
			if err = mergeMCP(paths, entry); err != nil {
				return err
			}
		}
		fmt.Fprintln(os.Stderr, "MCP configured for", agent)
	}
	if skill {
		return installAgentSkill(ctx, paths.Skill)
	}
	return nil
}

// InstallHostSkills installs the default OpenCode skill and optionally refreshes
// the existing Control-managed global skills for other supported clients.
func InstallHostSkills(ctx context.Context, refresh bool) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	clients := []string{"opencode"}
	if refresh {
		clients = append(clients, "claude", "cursor", "copilot", "codex", "windsurf", "antigravity", "agents")
	}
	var result error
	for _, agent := range clients {
		if err := ctx.Err(); err != nil {
			return errors.Join(result, err)
		}
		paths, err := AgentLocations(agent, home, "")
		if err != nil {
			return errors.Join(result, err)
		}
		if agent != "opencode" {
			managed, err := existingManagedSkill(paths.Skill)
			if err != nil {
				result = errors.Join(result, err)
			}
			if !managed {
				continue
			}
		}
		if err := installAgentSkill(ctx, paths.Skill); err != nil {
			result = errors.Join(result, err)
		}
	}
	return result
}

// hostSkillClients maps the name an MCP client reports to the installers whose
// global skill directories it reads, in the order in which a copy wins.
var hostSkillClients = map[string][]string{
	"opencode":    {"opencode", "agents", "claude"},
	"claude-code": {"claude"},
}

// HasHostSkill reports whether an MCP client loads this build's Control skill
// from a global skill directory. An outdated, edited, incomplete, or unreadable
// copy does not count, so the client still gets the current one over MCP.
func HasHostSkill(mcpClient string) bool {
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	for _, agent := range hostSkillClients[mcpClient] {
		paths, err := AgentLocations(agent, home, "")
		if err != nil {
			return false
		}
		if _, err = os.Stat(paths.Skill); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		return err == nil && currentSkill(paths.Skill)
	}
	return false
}

// currentSkill reports whether every bundled file is installed unchanged.
func currentSkill(path string) bool {
	return fs.WalkDir(skills.ControlFiles, "control", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		want, err := skills.ControlFiles.ReadFile(name)
		if err != nil {
			return err
		}
		got, err := os.ReadFile(skillFilePath(path, name))
		if err == nil && !bytes.Equal(got, want) {
			err = errors.New("skill file differs: " + name)
		}
		return err
	}) == nil
}

// skillFilePath locates an embedded skill file beside the installed core skill.
func skillFilePath(core, name string) string {
	return filepath.Join(filepath.Dir(core), filepath.FromSlash(strings.TrimPrefix(name, "control/")))
}

func existingManagedSkill(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// Don't adopt symlinked or special core files during automatic discovery.
	if !info.Mode().IsRegular() {
		return false, nil
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil && hasManagedMarker(b), err
}

func installAgentSkill(ctx context.Context, path string) error {
	if err := installSkill(ctx, path); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "Skill installed:", path)
	return nil
}

func installSkill(ctx context.Context, path string) error {
	type skillFile struct {
		path    string
		content []byte
	}
	var files []skillFile
	err := fs.WalkDir(skills.ControlFiles, "control", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		dest := skillFilePath(path, name)
		if err = checkManaged(dest); err != nil {
			return err
		}
		content, err := skills.ControlFiles.ReadFile(name)
		if err != nil {
			return err
		}
		files = append(files, skillFile{path: dest, content: content})
		return nil
	})
	if err != nil {
		return err
	}
	// Check every destination before writing anything. Publish the core last so
	// an older self-contained skill never points to references not yet installed.
	for _, file := range files {
		if file.path == path {
			continue
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = writeManaged(file.path, file.content); err != nil {
			return err
		}
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return writeManaged(path, skills.Control)
}

func mergeMCP(paths AgentPaths, entry map[string]any) error {
	path := paths.MCP
	if !paths.TOML {
		if _, err := os.Stat(path + "c"); err == nil {
			path += "c"
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	lock := flock.New(path + ".control.lock")
	held, err := lock.TryLock()
	if err != nil {
		return err
	}
	if !held {
		return errors.New("client configuration is being edited")
	}
	defer func() { _ = lock.Close() }()
	original, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	var content []byte
	if paths.TOML {
		root := map[string]any{}
		if len(original) > 0 {
			if err = toml.Unmarshal(original, &root); err != nil {
				return err
			}
		}
		servers, ok := root["mcp_servers"].(map[string]any)
		if !ok {
			if root["mcp_servers"] != nil {
				return errors.New("mcp_servers is not a table")
			}
			servers = map[string]any{}
			root["mcp_servers"] = servers
		}
		servers["control"] = entry
		content, err = toml.Marshal(root)
		if err != nil {
			return err
		}
	} else {
		input := original
		if len(input) == 0 {
			input = []byte("{}")
		}
		value, err := hujson.Parse(input)
		if err != nil {
			return err
		}
		pointer := ""
		for _, part := range paths.ServerPath {
			pointer += "/" + part
			if value.Find(pointer) == nil {
				patch, _ := json.Marshal([]map[string]any{{"op": "add", "path": pointer, "value": map[string]any{}}})
				if err = value.Patch(patch); err != nil {
					return err
				}
			}
		}
		patch, _ := json.Marshal([]map[string]any{{"op": "add", "path": pointer + "/control", "value": entry}})
		if err = value.Patch(patch); err != nil {
			return err
		}
		value.Format()
		content = value.Pack()
	}
	if len(original) > 0 && string(original) != string(content) {
		backup := path + ".control-backup"
		if _, err = os.Stat(backup); os.IsNotExist(err) {
			if err = store.Bytes(backup, original, 0600); err != nil {
				return err
			}
		}
	}
	return store.Bytes(path, content, 0600)
}
