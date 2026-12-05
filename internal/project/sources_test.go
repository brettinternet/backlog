package project_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/testkit"
)

// Catches parameter validation regressions across native, github, linear, and
// jira source declarations (missing required fields, wrong formats, or
// cross-provider flags leaking into backlog.yaml).
func TestValidateSource(t *testing.T) {
	valid := []struct {
		name string
		src  project.SourceConfig
		want func(t *testing.T, got project.SourceConfig)
	}{
		{
			name: "native",
			src:  project.SourceConfig{ID: "tasks", Type: "native", Path: "./backlog/", Prefix: "BL"},
			want: func(t *testing.T, got project.SourceConfig) {
				if got.Path != "backlog" || got.Prefix != "BL" {
					t.Fatalf("unexpected native normalized config: %+v", got)
				}
			},
		},
		{
			name: "github with statusLabels",
			src:  project.SourceConfig{ID: "gh", Type: "github", Repo: "acme/app", Account: "personal", StatusLabels: map[string]string{"in-progress": "active"}},
		},
		{
			name: "linear",
			src:  project.SourceConfig{ID: "eng", Type: "linear", Site: "00000000-0000-0000-0000-000000000001", Team: "00000000-0000-0000-0000-000000000002", Account: "work", AllowWrites: true},
		},
		{
			name: "jira canonicalizes site",
			src:  project.SourceConfig{ID: "jira", Type: "jira", Site: "https://ACME.Atlassian.NET/", JQL: "project = ENG", Account: "work", CloudID: "cloud-123"},
			want: func(t *testing.T, got project.SourceConfig) {
				if got.Site != "https://acme.atlassian.net" {
					t.Fatalf("expected canonical Jira site, got %q", got.Site)
				}
			},
		},
	}
	for _, tc := range valid {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			got, err := project.ValidateSource(tc.src)
			if err != nil {
				t.Fatalf("ValidateSource(%+v) failed: %v", tc.src, err)
			}
			if tc.want != nil {
				tc.want(t, got)
			}
		})
	}

	invalid := []struct {
		name string
		src  project.SourceConfig
	}{
		{"missing id", project.SourceConfig{Type: "native", Path: "backlog", Prefix: "BL"}},
		{"colon in id", project.SourceConfig{ID: "a:b", Type: "native", Path: "backlog", Prefix: "BL"}},
		{"unsupported type", project.SourceConfig{ID: "x", Type: "unknown"}},
		{"native missing path", project.SourceConfig{ID: "t", Type: "native", Prefix: "BL"}},
		{"native lowercase prefix", project.SourceConfig{ID: "t", Type: "native", Path: "backlog", Prefix: "bl"}},
		{"native with account", project.SourceConfig{ID: "t", Type: "native", Path: "backlog", Prefix: "BL", Account: "personal"}},
		{"github bad repo", project.SourceConfig{ID: "gh", Type: "github", Repo: "acme", Account: "personal"}},
		{"github missing account", project.SourceConfig{ID: "gh", Type: "github", Repo: "acme/app"}},
		{"github host with scheme", project.SourceConfig{ID: "gh", Type: "github", Repo: "acme/app", Account: "personal", Host: "https://github.com"}},
		{"github status label shadows open", project.SourceConfig{ID: "gh", Type: "github", Repo: "acme/app", Account: "personal", StatusLabels: map[string]string{"Open": "todo"}}},
		{"linear non-uuid site", project.SourceConfig{ID: "eng", Type: "linear", Site: "acme", Team: "00000000-0000-0000-0000-000000000002", Account: "work"}},
		{"linear non-uuid project", project.SourceConfig{ID: "eng", Type: "linear", Site: "00000000-0000-0000-0000-000000000001", Team: "00000000-0000-0000-0000-000000000002", Project: "bad", Account: "work"}},
		{"jira non-atlassian site", project.SourceConfig{ID: "j", Type: "jira", Site: "https://jira.example.com", JQL: "project = ENG", Account: "work"}},
		{"jira empty jql", project.SourceConfig{ID: "j", Type: "jira", Site: "https://acme.atlassian.net", JQL: "   ", Account: "work"}},
		{"jira bad cloudId", project.SourceConfig{ID: "j", Type: "jira", Site: "https://acme.atlassian.net", JQL: "project = ENG", Account: "work", CloudID: "bad/id"}},
	}
	for _, tc := range invalid {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			if _, err := project.ValidateSource(tc.src); err == nil {
				t.Fatalf("expected error for %s (%+v)", tc.name, tc.src)
			}
		})
	}
}

// Catches YAML edits clobbering existing comments, keys, or flow-style lists,
// and catches duplicate source IDs bypassing validation.
func TestAddSourcePreservesCommentsAndKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "backlog.yaml")
	initial := "# Top header comment\nversion: 1\nproject:\n  name: demo # keep inline comment\nsources:\n  # Existing native source\n  - id: tasks\n    type: native\n    path: backlog\n    prefix: BL\n# Trailing section\nstatuses:\n  - key: todo\n    name: To Do\n    category: todo\n"
	if err := os.WriteFile(path, []byte(initial), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := project.AddSource(path, project.SourceConfig{
		ID: "gh", Type: "github", Repo: "acme/app", Account: "personal",
	}); err != nil {
		t.Fatalf("AddSource block list: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(got)
	for _, keep := range []string{"# Top header comment", "name: demo # keep inline comment", "# Existing native source", "# Trailing section", "id: gh", "repo: acme/app", "account: personal"} {
		if !strings.Contains(text, keep) {
			t.Fatalf("expected %q in updated backlog.yaml:\n%s", keep, text)
		}
	}
	// Duplicate source ID must be rejected with ErrDuplicateSource.
	if _, err := project.AddSource(path, project.SourceConfig{
		ID: "gh", Type: "github", Repo: "acme/other", Account: "personal",
	}); !errors.Is(err, project.ErrDuplicateSource) {
		t.Fatalf("expected ErrDuplicateSource, got %v", err)
	}

	// Flow-style sources list preserves surrounding comments and keys.
	flowPath := filepath.Join(dir, "flow.yaml")
	flowInitial := "# Flow comment\nversion: 1\nsources: [{id: tasks, type: native, path: backlog, prefix: BL}]\n# Footer\n"
	if err := os.WriteFile(flowPath, []byte(flowInitial), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := project.AddSource(flowPath, project.SourceConfig{
		ID: "gh", Type: "github", Repo: "acme/app", Account: "personal",
	}); err != nil {
		t.Fatalf("AddSource flow list: %v", err)
	}
	flowGot, err := os.ReadFile(flowPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, keep := range []string{"# Flow comment", "# Footer", "id: tasks", "id: gh", "repo: acme/app"} {
		if !strings.Contains(string(flowGot), keep) {
			t.Fatalf("expected %q in updated flow backlog.yaml:\n%s", keep, flowGot)
		}
	}
}

// Catches regressions where trust, account, or forge refusal messages drop the
// relevant config path or concrete next command.
func TestActionableRefusalMessages(t *testing.T) {
	testkit.Isolate(t)
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "config"), []byte("[core]\n bare = false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	projectConfig := filepath.Join(root, "backlog.yaml")
	if err := os.WriteFile(projectConfig, []byte("version: 1\nsources:\n  - id: gh\n    type: github\n    repo: acme/app\n    account: personal\n"), 0600); err != nil {
		t.Fatal(err)
	}
	paths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := project.Resolve(paths, root, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Untrusted source names the project config path and `bl trust --show && bl trust`.
	trustErr := cfg.RequireTrusted("sources[0]")
	if trustErr == nil || !strings.Contains(trustErr.Error(), "sources[0] is untrusted") || !strings.Contains(trustErr.Error(), "backlog.yaml") || !strings.Contains(trustErr.Error(), "bl trust --show && bl trust") {
		t.Fatalf("trust error missing path or command: %v", trustErr)
	}

	// Missing source account names user config path and `bl auth login`.
	_, acctErr := cfg.SourceAccount(cfg.Sources[0])
	if acctErr == nil || !strings.Contains(acctErr.Error(), paths.ConfigFile) || !strings.Contains(acctErr.Error(), "bl auth login github personal") {
		t.Fatalf("account error missing path or command: %v", acctErr)
	}

	// Missing forge account names user config path and `bl auth login` / `bl doctor`.
	_, forgeErr := cfg.ForgeAccount(project.ForgeConfig{Type: "github", Host: "github.com", Repo: "acme/app"})
	if forgeErr == nil || !strings.Contains(forgeErr.Error(), paths.ConfigFile) || !strings.Contains(forgeErr.Error(), "bl auth login") {
		t.Fatalf("forge error missing path or command: %v", forgeErr)
	}

	// Missing account in SetAccountCredential names user config path and `bl auth status`.
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.ConfigFile, []byte("accounts: {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	credErr := project.SetAccountCredential(paths.ConfigFile, "github", "personal", []string{"gh", "auth", "token"})
	if credErr == nil || !strings.Contains(credErr.Error(), paths.ConfigFile) || !strings.Contains(credErr.Error(), "bl auth status") {
		t.Fatalf("SetAccountCredential error missing path or command: %v", credErr)
	}
}
