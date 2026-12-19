package project

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// Workspace retains independently resolved project contexts. Source keys are
// qualified only in the composed view; providers always receive local IDs.
type Workspace struct {
	Name     string
	Project  string
	Projects []Config
	Sources  map[string]WorkspaceSource
}
type WorkspaceSource struct {
	Project int
	ID      string
}

// OpenWorkspace selects a named workspace, the first containing this project,
// or the default outside a repository. No matching implicit workspace is fine.
func OpenWorkspace(cfg Config, name string, highContrast *bool) (Config, error) {
	explicit := name != ""
	if name == "" && cfg.Discovery.CheckoutRoot == "" && cfg.DefaultWorkspace == "" {
		return cfg, nil
	}
	if name == "" && cfg.Discovery.CheckoutRoot == "" {
		name = cfg.DefaultWorkspace
	}
	for _, declaration := range cfg.Workspaces {
		if name != "" && declaration.Name != name {
			continue
		}
		projects := make([]Config, 0, len(declaration.Projects))
		contains := false
		seen := map[string]bool{}
		for _, directory := range declaration.Projects {
			var err error
			directory, err = expandWorkspaceDir(cfg.Paths.ConfigFile, directory)
			if err != nil {
				return Config{}, err
			}
			p, err := Resolve(cfg.Paths, directory, highContrast)
			if err != nil {
				return Config{}, fmt.Errorf("workspace %s: %w", declaration.Name, err)
			}
			if p.Discovery.CheckoutRoot == "" {
				return Config{}, fmt.Errorf("workspace %s: %s is not a repository", declaration.Name, directory)
			}
			if seen[p.Project.ID] {
				return Config{}, fmt.Errorf("workspace %s: duplicate project identity %s", declaration.Name, p.Project.ID)
			}
			seen[p.Project.ID] = true
			contains = contains || p.Project.ID == cfg.Project.ID
			projects = append(projects, p)
		}
		if name == "" && !contains {
			continue
		}
		if len(projects) == 0 {
			return Config{}, fmt.Errorf("workspace %s is empty", declaration.Name)
		}
		anchor := projects[0]
		for _, p := range projects {
			if p.Project.ID == cfg.Project.ID {
				anchor = p
				break
			}
		}
		w := &Workspace{Name: declaration.Name, Project: anchor.Project.ID, Projects: projects, Sources: map[string]WorkspaceSource{}}
		anchor.Sources = nil
		anchor.Privileged = nil
		anchor.Actions = nil
		actions := map[string]bool{}
		for n, p := range projects {
			anchor.Privileged = append(anchor.Privileged, p.Privileged...)
			for _, action := range p.Actions {
				if !actions[action.Name] {
					actions[action.Name] = true
					anchor.Actions = append(anchor.Actions, action)
				}
			}
			for _, s := range p.Sources {
				id := url.QueryEscape(p.Project.ID) + "/" + s.ID
				w.Sources[id] = WorkspaceSource{n, s.ID}
				s.ID = id
				anchor.Sources = append(anchor.Sources, s)
			}
		}
		anchor.Workspace = w
		return anchor, nil
	}
	if explicit || name != "" {
		return Config{}, fmt.Errorf("workspace %q is not configured", name)
	}
	return cfg, nil
}

// SourceProject routes a composed source key back to its original context.
func (cfg Config) SourceProject(id string) (Config, string) {
	if cfg.Workspace != nil {
		if s, ok := cfg.Workspace.Sources[id]; ok {
			return cfg.Workspace.Projects[s.Project], s.ID
		}
	}
	return cfg, id
}

// WorkspaceSourceKey builds the composed source key for a project and local source.
func WorkspaceSourceKey(projectID, localSource string) string {
	return url.QueryEscape(projectID) + "/" + localSource
}

// SplitWorkspaceSource parses a qualified cross-project source key of the form
// "<url.QueryEscape(project.id)>/<source-id>".
func SplitWorkspaceSource(source string) (projectID, localSource string, ok bool) {
	escaped, local, hasSlash := strings.Cut(source, "/")
	if !hasSlash || escaped == "" || local == "" {
		return "", "", false
	}
	if strings.ContainsAny(escaped, " \t:") || strings.ContainsAny(local, " \t:/") {
		return "", "", false
	}
	unescaped, err := url.QueryUnescape(escaped)
	if err != nil || unescaped == "" {
		return "", "", false
	}
	return unescaped, local, true
}

// ResolveWorkspaceProjects finds configured local project roots in user
// workspaces whose resolved project.id is in projectIDs (excluding cfg's own
// project.id). Ambiguous project IDs mapped to distinct control roots and
// unreadable or non-repository entries are omitted so callers fail closed.
func ResolveWorkspaceProjects(cfg Config, projectIDs map[string]bool) map[string]Config {
	if len(projectIDs) == 0 || len(cfg.Workspaces) == 0 {
		return nil
	}
	resolved := map[string]Config{}
	ambiguous := map[string]bool{}
	visited := map[string]bool{}
	for _, declaration := range cfg.Workspaces {
		for _, directory := range declaration.Projects {
			dir, err := expandWorkspaceDir(cfg.Paths.ConfigFile, directory)
			if err != nil {
				continue
			}
			cleanDir := filepath.Clean(dir)
			if visited[cleanDir] {
				continue
			}
			visited[cleanDir] = true
			p, err := Resolve(cfg.Paths, cleanDir, nil)
			if err != nil || p.Discovery.CheckoutRoot == "" {
				continue
			}
			id := p.Project.ID
			if id == "" || id == cfg.Project.ID || !projectIDs[id] || ambiguous[id] {
				continue
			}
			if prev, exists := resolved[id]; exists {
				if filepath.Clean(prev.Discovery.ControlRoot) != filepath.Clean(p.Discovery.ControlRoot) {
					delete(resolved, id)
					ambiguous[id] = true
				}
				continue
			}
			resolved[id] = p
		}
	}
	return resolved
}

func expandWorkspaceDir(configFile, directory string) (string, error) {
	if directory == "~" || strings.HasPrefix(directory, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		directory = filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(directory, "~"), "/"))
	}
	if !filepath.IsAbs(directory) {
		directory = filepath.Join(filepath.Dir(configFile), directory)
	}
	return directory, nil
}
