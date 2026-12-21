package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/query"
	"github.com/brettinternet/backlog/internal/stats"
	"github.com/brettinternet/backlog/internal/testkit"
)

func TestParseStatsWindow(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)

	w, err := ParseStatsWindow("", now)
	if err != nil {
		t.Fatalf("default window: %v", err)
	}
	if w.Bucket != stats.BucketWeek || len(w.Buckets) != 4 {
		t.Fatalf("default window = %+v, want 4 weeks", w)
	}

	w30, err := ParseStatsWindow("30d", now)
	if err != nil {
		t.Fatalf("30d window: %v", err)
	}
	if w30.Bucket != stats.BucketWeek || len(w30.Buckets) != 5 {
		t.Fatalf("30d window = %+v, want 5 weeks", w30)
	}

	for _, bad := range []string{"0d", "-4w", "bogus", "2099-01-01"} {
		if _, err := ParseStatsWindow(bad, now); err == nil {
			t.Errorf("ParseStatsWindow(%q) succeeded, want error", bad)
		}
	}
}

// Catches a failing or cancelled panel failing the whole stats report, and
// verifies that overall context cancellation stops Flow aggregation early.
func TestComputeStatsPanelIsolationAndCancel(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	w, err := stats.NewWindow(now, 4*7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	snap := query.Snapshot{
		Now: now,
		Settings: project.Settings{
			Statuses: []project.StatusConfig{{Key: "todo", Name: "To Do", Category: "todo"}},
		},
		Items: []model.Item{
			{Ref: model.Ref{Source: "tasks", ID: "BL-1"}, Status: "todo", Category: model.Todo, Created: now.Add(-24 * time.Hour)},
		},
	}

	report, err := ComputeStats(context.Background(), snap, query.Query{}, w, now, StatsPanels{
		Reviews: func(context.Context) (stats.ReviewsPanel, error) {
			return stats.ReviewsPanel{}, errors.New("forge down")
		},
		Activity: func(context.Context) (stats.ActivityPanel, error) {
			return stats.ActivityPanel{}, context.Canceled
		},
		Agents: func(context.Context) (stats.AgentsPanel, error) {
			return stats.AgentsPanel{}, context.DeadlineExceeded
		},
	})
	if err != nil {
		t.Fatalf("ComputeStats failed on panel errors: %v", err)
	}
	if report.Flow.Status != stats.StatusOK || report.Flow.Open.Count != 1 {
		t.Fatalf("Flow affected by secondary failures: %+v", report.Flow)
	}
	if report.Reviews.Status != stats.StatusUnavailable || report.Reviews.Reason != "forge down" {
		t.Errorf("Reviews = %+v", report.Reviews)
	}
	if report.Activity.Status != stats.StatusUnavailable || report.Activity.Reason != "cancelled" {
		t.Errorf("Activity = %+v", report.Activity)
	}
	if report.Agents.Status != stats.StatusUnavailable || report.Agents.Reason != "cancelled" {
		t.Errorf("Agents = %+v", report.Agents)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ComputeStats(cancelled, snap, query.Query{}, w, now, StatsPanels{}); err != context.Canceled {
		t.Fatalf("cancelled ComputeStats err = %v, want context.Canceled", err)
	}
}

// Archived items are loaded with the stats snapshot, but count only in closed-side
// numbers, so open, age, and created counts remain unaffected.
func TestLoadStatsArchivedExcludedFromOpenAndCreated(t *testing.T) {
	testkit.Isolate(t)
	root := t.TempDir()
	for _, dir := range []string{".git", "items", "items/archive"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "config"), []byte("[core]\n bare = false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfgYAML := "version: 1\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\nstatuses: [{key: todo, name: To Do, category: todo}, {key: done, name: Done, category: done}]\n"
	if err := os.WriteFile(filepath.Join(root, "backlog.yaml"), []byte(cfgYAML), 0600); err != nil {
		t.Fatal(err)
	}
	activeItem := "---\nid: BL-1\ntitle: Active\nstatus: todo\ncreated: 2026-12-20T12:00:00Z\nupdated: 2026-12-20T12:00:00Z\n---\n"
	archivedOpen := "---\nid: BL-2\ntitle: Archived Open\nstatus: todo\ncreated: 2026-12-20T12:00:00Z\nupdated: 2026-12-20T12:00:00Z\n---\n"
	archivedDone := "---\nid: BL-3\ntitle: Archived Done\nstatus: done\ncreated: 2026-12-20T12:00:00Z\nupdated: 2026-12-20T12:00:00Z\n---\n"
	if err := os.WriteFile(filepath.Join(root, "items", "BL-1.md"), []byte(activeItem), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "items", "archive", "BL-2.md"), []byte(archivedOpen), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "items", "archive", "BL-3.md"), []byte(archivedDone), 0600); err != nil {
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
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	report, _, err := LoadStats(context.Background(), cfg, "", "4w", now)
	if err != nil {
		t.Fatalf("LoadStats: %v", err)
	}
	if report.Flow.Open.Count != 1 {
		t.Errorf("Open.Count = %d, want 1 (archived excluded)", report.Flow.Open.Count)
	}
	if !slices.Equal(report.Flow.Created, []int{0, 0, 0, 1}) {
		t.Errorf("Created = %v, want [0 0 0 1] (archived excluded)", report.Flow.Created)
	}
	if report.Flow.Open.Age.N != 1 || *report.Flow.Open.Age.P50 != 86400 {
		t.Errorf("Age = %+v, want n=1 p50=86400", report.Flow.Open.Age)
	}
}

// Catches workspace stats averaging per-project percentiles or dropping counts
// across projects.
func TestLoadStatsWorkspaceMergesSamples(t *testing.T) {
	testkit.Isolate(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	makeProject := func(name string, agesDays []int) string {
		root := filepath.Join(t.TempDir(), name)
		for _, dir := range []string{".git", "items"} {
			if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(root, ".git", "config"), []byte("[core]\n bare = false\n"), 0600); err != nil {
			t.Fatal(err)
		}
		cfgYAML := "version: 1\nproject: {id: " + name + "}\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\nstatuses: [{key: todo, name: To Do, category: todo}, {key: done, name: Done, category: done}]\n"
		if err := os.WriteFile(filepath.Join(root, "backlog.yaml"), []byte(cfgYAML), 0600); err != nil {
			t.Fatal(err)
		}
		for i, days := range agesDays {
			ts := now.Add(-time.Duration(days) * 24 * time.Hour).Format(time.RFC3339)
			id := "BL-" + string(rune('1'+i))
			body := "---\nid: " + id + "\ntitle: Item " + id + "\nstatus: todo\ncreated: " + ts + "\nupdated: " + ts + "\n---\n"
			if err := os.WriteFile(filepath.Join(root, "items", id+".md"), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
		}
		return root
	}

	// Project A: 1 item aged 100 days.
	// Project B: 9 items aged 1..9 days.
	// Merged samples: [1,2,3,4,5,6,7,8,9,100] days -> p50 = 5d, p85 = 9d, max = 100d.
	pA := makeProject("alpha", []int{100})
	pB := makeProject("beta", []int{1, 2, 3, 4, 5, 6, 7, 8, 9})

	paths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0700); err != nil {
		t.Fatal(err)
	}
	userYAML := "workspaces:\n  - name: both\n    projects: [" + pA + ", " + pB + "]\n"
	if err := os.WriteFile(paths.ConfigFile, []byte(userYAML), 0600); err != nil {
		t.Fatal(err)
	}

	baseCfg, err := project.Resolve(paths, pA, nil)
	if err != nil {
		t.Fatal(err)
	}
	wsCfg, err := project.OpenWorkspace(baseCfg, "both", nil)
	if err != nil {
		t.Fatal(err)
	}

	report, _, err := LoadStats(context.Background(), wsCfg, "", "4w", now)
	if err != nil {
		t.Fatalf("LoadStats workspace: %v", err)
	}
	if len(report.Projects) != 2 {
		t.Errorf("Projects = %+v, want 2", report.Projects)
	}
	if report.Flow.Open.Count != 10 {
		t.Errorf("Open.Count = %d, want 10", report.Flow.Open.Count)
	}
	age := report.Flow.Open.Age
	if age.N != 10 || *age.P50 != 5*86400 || *age.P85 != 9*86400 || *age.Max != 100*86400 {
		t.Errorf("Age = %+v, want n=10 p50=5d p85=9d max=100d", age)
	}
	// Items aged 1..6d are in week 4 (6 items), 7..9d in week 3 (3 items), 100d outside window.
	if !slices.Equal(report.Flow.Created, []int{0, 0, 3, 6}) {
		t.Errorf("Created = %v, want [0 0 3 6]", report.Flow.Created)
	}
}
