package model

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/NaturalSelect/angela/internal/agent/tools/mcp"
	"github.com/NaturalSelect/angela/internal/lsp"
	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/skills"
	"github.com/NaturalSelect/angela/internal/ui/chat"
	"github.com/NaturalSelect/angela/internal/version"
)

const remoteDetailLimit = 32

// NOTE: Only cached labels and counts are public, not diagnostic messages.
func (m *UI) remoteSessionDetails() remote.SessionDetails {
	if !m.detailsOpen || m.state != uiChat || !m.hasSession() {
		return remote.SessionDetails{}
	}
	cwd := m.com.Workspace.WorkingDir()
	d := remote.SessionDetails{
		Open:       true,
		Version:    chat.RemoteActivityText(version.Version),
		TodosTotal: len(m.session.Todos),
		LSPTotal:   len(m.lspStates),
	}
	if cwd != "" {
		d.Project = chat.RemoteActivityText(filepath.Base(cwd))
	}
	d.Todos = m.remoteTodos()
	for _, file := range m.sessionFiles {
		if file.Additions == 0 && file.Deletions == 0 {
			continue
		}
		d.FilesTotal++
		if len(d.Files) < remoteDetailLimit {
			d.Files = append(d.Files, remote.ChangedFile{
				Path:    remoteFilePath(cwd, file.FirstVersion.Path),
				Added:   file.Additions,
				Removed: file.Deletions,
			})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(m.lspStates)) {
		if len(d.LSP) == remoteDetailLimit {
			break
		}
		counts := m.lspDiagnostics[name]
		d.LSP = append(d.LSP, remote.LanguageServer{
			Name:     remoteResourceName(name),
			State:    remoteLSPState(m.lspStates[name].State),
			Errors:   counts.Error,
			Warnings: counts.Warning,
		})
	}
	servers := m.configuredMCPs()
	d.MCPTotal = len(servers)
	for _, server := range servers[:min(len(servers), remoteDetailLimit)] {
		state := server.State.String()
		if server.State == mcp.StateNeedsAuth {
			state = "Needs authentication on host"
		}
		d.MCP = append(d.MCP, remote.MCPServer{
			Name:      remoteResourceName(mcpDisplayName(server.Name)),
			State:     state,
			Tools:     server.Counts.Tools,
			Prompts:   server.Counts.Prompts,
			Resources: server.Counts.Resources,
		})
	}
	statuses := m.skillStatuses()
	d.SkillsTotal = len(statuses)
	for _, skill := range statuses[:min(len(statuses), remoteDetailLimit)] {
		state := "loaded"
		if skill.state == skills.StateError {
			state = "error"
		}
		d.Skills = append(d.Skills, remote.Skill{Name: remoteResourceName(skill.name), State: state})
	}
	return d
}

// NOTE: Match the TUI's status order without sorting the whole session.
func (m *UI) remoteTodos() []remote.Todo {
	var todos []remote.Todo
	order := []session.TodoStatus{session.TodoStatusCompleted, session.TodoStatusInProgress, session.TodoStatusPending}
	for _, group := range order {
		for _, todo := range m.session.Todos {
			status := todo.Status
			if status != session.TodoStatusCompleted && status != session.TodoStatusInProgress {
				status = session.TodoStatusPending
			}
			if status != group {
				continue
			}
			todos = append(todos, remote.Todo{
				Text:   chat.RemoteActivityText(todo.DisplayText(m.translation.Enabled)),
				Status: string(status),
			})
			if len(todos) == remoteDetailLimit {
				return todos
			}
		}
	}
	return todos
}

// NOTE: Files outside the workspace expose only their basename.
func remoteFilePath(cwd, path string) string {
	if path == "" || strings.Contains(path, "://") {
		return ""
	}
	if filepath.IsAbs(path) {
		if rel, err := filepath.Rel(cwd, path); err == nil && filepath.IsLocal(rel) {
			path = rel
		} else {
			path = filepath.Base(path)
		}
	}
	return remoteResourceName(filepath.ToSlash(filepath.Clean(path)))
}

func remoteResourceName(name string) string {
	if strings.Contains(name, "://") {
		return ""
	}
	// NOTE: History may contain paths from another operating system.
	if !filepath.IsLocal(name) || strings.Contains(name, `\`) || strings.Contains(name, ":/") {
		name = name[strings.LastIndexAny(name, `/\`)+1:]
	}
	return chat.RemoteActivityText(name)
}

func remoteLSPState(state lsp.ServerState) string {
	switch state {
	case lsp.StateUnstarted:
		return "unstarted"
	case lsp.StateStarting:
		return "starting"
	case lsp.StateReady:
		return "ready"
	case lsp.StateError:
		return "error"
	case lsp.StateStopped:
		return "stopped"
	case lsp.StateDisabled:
		return "disabled"
	default:
		return "unknown"
	}
}
