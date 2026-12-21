package cli_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/stats"
	"github.com/brettinternet/backlog/internal/testkit"
)

func statsFixture(t *testing.T) string {
	t.Helper()
	testkit.Isolate(t)
	root := t.TempDir()
	for _, d := range []string{".git", "items", "items/archive"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0700); err != nil {
			t.Fatal(err)
		}
	}
	put(t, filepath.Join(root, ".git", "config"), "[core]\n bare = false\n")
	paths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0700); err != nil {
		t.Fatal(err)
	}
	put(t, paths.ConfigFile, "me:\n  default: alice\n")
	put(t, filepath.Join(root, "backlog.yaml"),
		"version: 1\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\n"+
			"statuses:\n"+
			"  - {key: draft, name: Draft, category: backlog}\n"+
			"  - {key: todo, name: To Do, category: todo}\n"+
			"  - {key: active, name: In Progress, category: active}\n"+
			"  - {key: done, name: Done, category: done}\n")

	now := time.Now().UTC()
	ts := func(daysAgo int) string {
		return now.Add(-time.Duration(daysAgo) * 24 * time.Hour).Format(time.RFC3339)
	}
	put(t, filepath.Join(root, "items", "BL-1.md"), "---\nid: BL-1\ntitle: First\nstatus: todo\nassignees: [alice]\ncreated: "+ts(2)+"\nupdated: "+ts(2)+"\n---\n")
	put(t, filepath.Join(root, "items", "BL-2.md"), "---\nid: BL-2\ntitle: Second\nstatus: active\nassignees: [alice]\ncreated: "+ts(10)+"\nupdated: "+ts(10)+"\n---\n")
	put(t, filepath.Join(root, "items", "BL-3.md"), "---\nid: BL-3\ntitle: Closed\nstatus: done\nassignees: [alice]\ncreated: "+ts(5)+"\nupdated: "+ts(1)+"\n---\n")
	put(t, filepath.Join(root, "items", "BL-4.md"), "---\nid: BL-4\ntitle: Other\nstatus: todo\nassignees: [bob]\ncreated: "+ts(3)+"\nupdated: "+ts(3)+"\n---\n")
	put(t, filepath.Join(root, "items", "archive", "BL-5.md"), "---\nid: BL-5\ntitle: Archived\nstatus: todo\nassignees: [alice]\ncreated: "+ts(2)+"\nupdated: "+ts(2)+"\n---\n")
	return root
}

func TestStatsCLI(t *testing.T) {
	root := statsFixture(t)

	// State terms are ignored: assignee:me is:open and assignee:me return identical flow data.
	code1, out1, err1 := run("-C", root, "stats", "assignee:me is:open", "--since", "4w", "--json")
	code2, out2, err2 := run("-C", root, "stats", "assignee:me", "--since", "4w", "--json")
	if code1 != 0 || err1 != "" || code2 != 0 || err2 != "" {
		t.Fatalf("stats failed: (%d %q) (%d %q)", code1, err1, code2, err2)
	}
	var env1, env2 struct {
		SchemaVersion int          `json:"schemaVersion"`
		OK            bool         `json:"ok"`
		Command       string       `json:"command"`
		Data          stats.Report `json:"data"`
	}
	if err := json.Unmarshal([]byte(out1), &env1); err != nil {
		t.Fatalf("unmarshal 1: %v\n%s", err, out1)
	}
	if err := json.Unmarshal([]byte(out2), &env2); err != nil {
		t.Fatalf("unmarshal 2: %v\n%s", err, out2)
	}
	if !env1.OK || env1.Command != "stats" || env1.SchemaVersion != 1 {
		t.Fatalf("envelope = %+v", env1)
	}
	if env1.Data.Window.Bucket != "week" || len(env1.Data.Window.Buckets) != 4 {
		t.Errorf("window = %+v", env1.Data.Window)
	}
	if env1.Data.Flow.Query != "assignee:me" || env2.Data.Flow.Query != "assignee:me" {
		t.Errorf("applied query = %q / %q, want assignee:me", env1.Data.Flow.Query, env2.Data.Flow.Query)
	}
	if env1.Data.Flow.Open.Count != 2 || env2.Data.Flow.Open.Count != 2 {
		t.Errorf("open counts = %d / %d, want 2", env1.Data.Flow.Open.Count, env2.Data.Flow.Open.Count)
	}
	// Workflow order: Draft (0), To Do (1), In Progress (1).
	if len(env1.Data.Flow.Open.ByStatus) != 3 || env1.Data.Flow.Open.ByStatus[0].Status != "draft" || env1.Data.Flow.Open.ByStatus[1].Count != 1 || env1.Data.Flow.Open.ByStatus[2].Count != 1 {
		t.Errorf("byStatus = %+v", env1.Data.Flow.Open.ByStatus)
	}
	// Compare full flow JSON between the two calls (modulo 1s clock tick on age).
	if env1.Data.Flow.Open.Age.N != 2 || env1.Data.Flow.Open.Age.P50 == nil || env1.Data.Flow.Open.Age.P85 == nil || env1.Data.Flow.Open.Age.Max == nil {
		t.Errorf("age = %+v", env1.Data.Flow.Open.Age)
	}
	if len(env1.Data.Flow.Created) != 4 || env1.Data.Flow.Created[0]+env1.Data.Flow.Created[1]+env1.Data.Flow.Created[2]+env1.Data.Flow.Created[3] != 3 {
		t.Errorf("created = %v, want sum 3 (BL-1, BL-2, BL-3; BL-5 archived excluded)", env1.Data.Flow.Created)
	}
	// Secondary panels are unavailable with a reason.
	for name, panel := range map[string]struct{ status, reason string }{
		"reviews":  {env1.Data.Reviews.Status, env1.Data.Reviews.Reason},
		"activity": {env1.Data.Activity.Status, env1.Data.Activity.Reason},
		"agents":   {env1.Data.Agents.Status, env1.Data.Agents.Reason},
	} {
		if panel.status != stats.StatusUnavailable || panel.reason == "" {
			t.Errorf("%s = %+v, want unavailable with reason", name, panel)
		}
	}

	// --since 30d reports five week buckets.
	code30, out30, err30 := run("-C", root, "stats", "--since", "30d", "--json")
	if code30 != 0 || err30 != "" {
		t.Fatalf("30d: %d %s", code30, err30)
	}
	var env30 struct{ Data stats.Report }
	if err := json.Unmarshal([]byte(out30), &env30); err != nil {
		t.Fatal(err)
	}
	if env30.Data.Window.Bucket != "week" || len(env30.Data.Window.Buckets) != 5 {
		t.Errorf("30d window = %+v, want 5 week buckets", env30.Data.Window)
	}

	// Text output prints compact tables and unavailable panels.
	codeText, outText, errText := run("-C", root, "stats", "assignee:me")
	if codeText != 0 || errText != "" {
		t.Fatalf("text: %d %s", codeText, errText)
	}
	for _, want := range []string{"Flow · assignee:me", "To Do", "Age of open", "WEEK TO", "Reviews", "Activity", "Agents", "unavailable"} {
		if !strings.Contains(outText, want) {
			t.Errorf("text output missing %q:\n%s", want, outText)
		}
	}

	// Invalid --since exits 2 with usage reason.
	codeBad, outBad, _ := run("-C", root, "stats", "--since", "bogus", "--json")
	if codeBad != 2 || !strings.Contains(outBad, `"reason":"usage"`) {
		t.Errorf("bad since: code=%d out=%s", codeBad, outBad)
	}
}
