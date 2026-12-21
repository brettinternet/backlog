package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/brettinternet/backlog/internal/cli"
	serverpkg "github.com/brettinternet/backlog/internal/mcp"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/stats"
	"github.com/brettinternet/backlog/internal/testkit"
)

// Catches MCP stats diverging from bl stats --json for query, since, and workspace.
func TestStatsMatchesCLI(t *testing.T) {
	testkit.Isolate(t)
	now := time.Now().UTC()
	ts := func(daysAgo int) string {
		return now.Add(-time.Duration(daysAgo) * 24 * time.Hour).Format(time.RFC3339)
	}

	makeProject := func(name string, items map[string]string) string {
		root := filepath.Join(t.TempDir(), name)
		for _, dir := range []string{".git", "items"} {
			if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(root, ".git", "config"), []byte("[core]\n bare = false\n"), 0600); err != nil {
			t.Fatal(err)
		}
		cfg := "version: 1\nproject: {id: " + name + "}\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\nstatuses: [{key: todo, name: To Do, category: todo}, {key: done, name: Done, category: done}]\n"
		if err := os.WriteFile(filepath.Join(root, "backlog.yaml"), []byte(cfg), 0600); err != nil {
			t.Fatal(err)
		}
		for id, body := range items {
			if err := os.WriteFile(filepath.Join(root, "items", id+".md"), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
		}
		return root
	}

	p1 := makeProject("one", map[string]string{
		"BL-1": "---\nid: BL-1\ntitle: One\nstatus: todo\nassignees: [alice]\ncreated: " + ts(2) + "\nupdated: " + ts(2) + "\n---\n",
		"BL-2": "---\nid: BL-2\ntitle: Two\nstatus: done\nassignees: [alice]\ncreated: " + ts(4) + "\nupdated: " + ts(1) + "\n---\n",
	})
	p2 := makeProject("two", map[string]string{
		"BL-1": "---\nid: BL-1\ntitle: Three\nstatus: todo\nassignees: [alice]\ncreated: " + ts(10) + "\nupdated: " + ts(10) + "\n---\n",
	})

	paths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0700); err != nil {
		t.Fatal(err)
	}
	userYAML := "me:\n  default: alice\nworkspaces:\n  - name: both\n    projects: [" + p1 + ", " + p2 + "]\n"
	if err := os.WriteFile(paths.ConfigFile, []byte(userYAML), 0600); err != nil {
		t.Fatal(err)
	}

	cfg, err := project.Resolve(paths, p1, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, ct := mcp.NewInMemoryTransports()
	serverDone := make(chan error, 1)
	go func() { serverDone <- serverpkg.New(cfg).Run(ctx, st) }()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "stats-test", Version: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { session.Close(); cancel(); <-serverDone }()

	callCLI := func(args ...string) stats.Report {
		t.Helper()
		var out, stderr bytes.Buffer
		code := cli.Run(context.Background(), append([]string{"bl", "-C", p1, "--json"}, args...), cli.BuildInfo{}, strings.NewReader(""), &out, &stderr)
		if code != 0 {
			t.Fatalf("cli %v failed (%d): %s %s", args, code, out.String(), stderr.String())
		}
		var env struct{ Data stats.Report }
		if err := json.Unmarshal(out.Bytes(), &env); err != nil {
			t.Fatalf("unmarshal cli: %v\n%s", err, out.String())
		}
		return env.Data
	}
	callMCP := func(args map[string]any) stats.Report {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "stats", Arguments: args})
		if err != nil || res.IsError {
			t.Fatalf("mcp stats(%v): err=%v res=%+v", args, err, res)
		}
		var report stats.Report
		text := res.Content[0].(*mcp.TextContent).Text
		if err := json.Unmarshal([]byte(text), &report); err != nil {
			t.Fatalf("unmarshal mcp: %v\n%s", err, text)
		}
		return report
	}

	// Single-project query + since.
	cliOne := callCLI("stats", "assignee:me is:open", "--since", "7d")
	mcpOne := callMCP(map[string]any{"query": "assignee:me is:open", "since": "7d"})
	if cliOne.Window.Bucket != mcpOne.Window.Bucket || len(cliOne.Window.Buckets) != len(mcpOne.Window.Buckets) ||
		cliOne.Flow.Query != mcpOne.Flow.Query || cliOne.Flow.Open.Count != mcpOne.Flow.Open.Count ||
		cliOne.Reviews.Status != mcpOne.Reviews.Status || cliOne.Activity.Status != mcpOne.Activity.Status {
		t.Fatalf("single project mismatch:\nCLI: %+v\nMCP: %+v", cliOne, mcpOne)
	}

	// Workspace sums across both projects.
	cliWS := callCLI("stats", "assignee:me", "--since", "4w", "--workspace", "both")
	mcpWS := callMCP(map[string]any{"query": "assignee:me", "since": "4w", "workspace": "both"})
	if cliWS.Flow.Open.Count != 2 || mcpWS.Flow.Open.Count != 2 || len(mcpWS.Projects) != 2 {
		t.Fatalf("workspace mismatch:\nCLI: %+v\nMCP: %+v", cliWS, mcpWS)
	}

	// Invalid since returns usage error.
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "stats", Arguments: map[string]any{"since": "0d"}})
	if err != nil || !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, `"reason":"usage"`) {
		t.Fatalf("invalid since mcp = %+v err=%v", res, err)
	}
}
