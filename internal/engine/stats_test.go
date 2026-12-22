package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/hooks"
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

	w26, err := ParseStatsWindow("26w", now)
	if err != nil {
		t.Fatalf("26w window: %v", err)
	}
	if w26.Bucket != stats.BucketFourWeek || len(w26.Buckets) != 7 {
		t.Fatalf("26w window = %+v, want 7 4w buckets", w26)
	}

	w1y, err := ParseStatsWindow("1y", now)
	if err != nil {
		t.Fatalf("1y window: %v", err)
	}
	if w1y.Bucket != stats.BucketFourWeek || len(w1y.Buckets) != 13 {
		t.Fatalf("1y window = %+v, want 13 4w buckets", w1y)
	}

	w6mo, err := ParseStatsWindow("6mo", now)
	if err != nil {
		t.Fatalf("6mo window: %v", err)
	}
	if w6mo.Bucket != stats.BucketFourWeek || len(w6mo.Buckets) != 7 {
		t.Fatalf("6mo window = %+v, want 7 4w buckets", w6mo)
	}

	// hooks.ParseSince must keep m as minutes (e.g. bl events --since 30m).
	since30m, err := hooks.ParseSince("30m", now)
	if err != nil || !since30m.IsTime() || now.Sub(since30m.Time) != 30*time.Minute {
		t.Fatalf("hooks.ParseSince(30m) = %+v err=%v, want 30m", since30m, err)
	}

	for _, bad := range []string{"0d", "-4w", "0y", "-1y", "1.5y", "0mo", "-2mo", "bogus", "2099-01-01"} {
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

func writeSyntheticEventLog(t *testing.T, stateDir, projectID string, events []hooks.Event) {
	t.Helper()
	log := hooks.New(stateDir, projectID)
	if err := os.MkdirAll(log.Dir, 0700); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for i, e := range events {
		e.SchemaVersion = 1
		if e.ID == "" {
			e.ID = fmt.Sprintf("01TEST%020d", i+1)
		}
		if e.Project == "" {
			e.Project = projectID
		}
		if e.Source == "" {
			e.Source = "tasks"
		}
		if e.Origin == "" {
			e.Origin = "cli"
		}
		if len(e.Versions) == 0 {
			e.Versions = []string{e.ID}
		}
		line, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(log.Dir, "current.jsonl"), []byte(b.String()), 0600); err != nil {
		t.Fatal(err)
	}
}

func installFailingWorklease(t *testing.T) string {
	t.Helper()
	binDir := t.TempDir()
	sentinel := filepath.Join(binDir, "worklease-ran")
	script := "#!/bin/sh\necho ran > " + sentinel + "\nexit 99\n"
	wlPath := filepath.Join(binDir, "worklease")
	if err := os.WriteFile(wlPath, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return sentinel
}

// Catches Agents panel starting a Worklease process, reading the event log more
// than once per request, or miscomputing transfer/tui/pre-window-claim metrics.
func TestLoadStatsAgentsEventLogAndNoWorklease(t *testing.T) {
	testkit.Isolate(t)
	sentinel := installFailingWorklease(t)

	root := t.TempDir()
	for _, dir := range []string{".git", "items"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "config"), []byte("[core]\n bare = false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfgYAML := "version: 1\nproject: {id: demo}\ncoordination: {worklease: {}}\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\nstatuses:\n  - {key: todo, name: To Do, category: todo}\n  - {key: active, name: In Progress, category: active}\n  - {key: done, name: Done, category: done}\n"
	if err := os.WriteFile(filepath.Join(root, "backlog.yaml"), []byte(cfgYAML), 0600); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"BL-1", "BL-2", "BL-3", "BL-4"} {
		body := "---\nid: " + id + "\ntitle: " + id + "\nstatus: done\ncreated: 2026-11-01T00:00:00Z\nupdated: 2026-12-20T00:00:00Z\n---\n"
		if err := os.WriteFile(filepath.Join(root, "items", id+".md"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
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
	inWin := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	beforeWin := time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC)

	writeSyntheticEventLog(t, cfg.Paths.StateDir, cfg.Project.ID, []hooks.Event{
		// BL-1: claimed before window, closed in window -> claim time unknown.
		{Type: "claim.acquired", Time: beforeWin, Ref: "tasks:BL-1", Session: &hooks.Session{ID: "s-pre", Agent: "claude"}},
		{Type: "item.updated", Time: inWin, Ref: "tasks:BL-1", Session: &hooks.Session{ID: "s-pre", Agent: "claude"}, Changes: map[string]hooks.Change{"category": {From: "active", To: "done"}}},

		// BL-2: claim.transferred between sup and worker -> NOT handed over, 1h claim-to-done.
		{Type: "claim.acquired", Time: inWin, Ref: "tasks:BL-2", Session: &hooks.Session{ID: "sup", Agent: "pi"}},
		{Type: "claim.transferred", Time: inWin.Add(5 * time.Minute), Ref: "tasks:BL-2", Session: &hooks.Session{ID: "sup", Agent: "pi"}},
		{Type: "item.updated", Time: inWin.Add(1 * time.Hour), Ref: "tasks:BL-2", Session: &hooks.Session{ID: "wrk", Agent: "claude"}, Changes: map[string]hooks.Change{"category": {From: "active", To: "done"}}},

		// BL-3: tui: session -> person, single session, 30m claim-to-done.
		{Type: "claim.acquired", Time: inWin, Ref: "tasks:BL-3", Session: &hooks.Session{ID: "tui:deadbeef"}},
		{Type: "item.updated", Time: inWin.Add(30 * time.Minute), Ref: "tasks:BL-3", Session: &hooks.Session{ID: "tui:deadbeef"}, Changes: map[string]hooks.Change{"category": {From: "active", To: "done"}}},

		// BL-4: handed over without transfer (s4a acquired, s4b finished), 2h claim-to-done.
		{Type: "claim.acquired", Time: inWin, Ref: "tasks:BL-4", Session: &hooks.Session{ID: "s4a", Agent: "codex"}},
		{Type: "claim.acquired", Time: inWin.Add(1 * time.Hour), Ref: "tasks:BL-4", Session: &hooks.Session{ID: "s4b", Agent: "codex"}},
		{Type: "item.updated", Time: inWin.Add(2 * time.Hour), Ref: "tasks:BL-4", Session: &hooks.Session{ID: "s4b", Agent: "codex"}, Changes: map[string]hooks.Change{"category": {From: "active", To: "done"}}},
	})

	var visits atomic.Int32
	agentsVisitHook = func() { visits.Add(1) }
	t.Cleanup(func() { agentsVisitHook = nil })

	report, _, err := LoadStats(context.Background(), cfg, "", "4w", now)
	if err != nil {
		t.Fatalf("LoadStats: %v", err)
	}
	if _, err := os.Stat(sentinel); err == nil {
		t.Fatal("fake worklease was executed during LoadStats")
	}
	if got := visits.Load(); got != 1 {
		t.Fatalf("event log visited %d times, want 1", got)
	}

	a := report.Agents
	if a.Status != stats.StatusOK || a.Host == "" {
		t.Fatalf("agents header = %+v, want status=ok with host", a)
	}
	if a.Closed != 4 || a.Unknown != 0 {
		t.Fatalf("closed=%d unknown=%d, want 4 and 0", a.Closed, a.Unknown)
	}
	if a.HandedOver == nil || a.HandedOver.Count != 1 || a.HandedOver.Of != 4 {
		t.Fatalf("handedOver = %+v, want 1 of 4", a.HandedOver)
	}
	byKind := map[string]stats.AgentKind{}
	for _, k := range a.Kinds {
		byKind[k.Agent] = k
	}
	// claude: BL-1 (claim unknown) + BL-2 (3600s) -> n=1, unknown=1, p50=3600.
	if k := byKind["claude"]; k.Closed != 2 || k.ClaimToDone == nil || k.ClaimToDone.N != 1 || k.ClaimToDone.Unknown != 1 || *k.ClaimToDone.P50 != 3600 {
		t.Errorf("claude = %+v", k)
	}
	if k := byKind["person"]; k.Closed != 1 || k.ClaimToDone == nil || k.ClaimToDone.N != 1 || *k.ClaimToDone.P50 != 1800 {
		t.Errorf("person = %+v", k)
	}
	if k := byKind["codex"]; k.Closed != 1 || k.ClaimToDone == nil || k.ClaimToDone.N != 1 || *k.ClaimToDone.P50 != 7200 {
		t.Errorf("codex = %+v", k)
	}
}

// Catches a project without coordination failing to mark claim metrics
// unavailable, or a project with no event log failing to mark the panel
// unavailable.
func TestLoadStatsAgentsWithoutCoordinationAndNoLog(t *testing.T) {
	testkit.Isolate(t)
	root := t.TempDir()
	for _, dir := range []string{".git", "items"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "config"), []byte("[core]\n bare = false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfgYAML := "version: 1\nproject: {id: nocoord}\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\nstatuses:\n  - {key: todo, name: To Do, category: todo}\n  - {key: done, name: Done, category: done}\n"
	if err := os.WriteFile(filepath.Join(root, "backlog.yaml"), []byte(cfgYAML), 0600); err != nil {
		t.Fatal(err)
	}
	body := "---\nid: BL-1\ntitle: One\nstatus: done\ncreated: 2026-12-10T00:00:00Z\nupdated: 2026-12-20T00:00:00Z\n---\n"
	if err := os.WriteFile(filepath.Join(root, "items", "BL-1.md"), []byte(body), 0600); err != nil {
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

	// No event log -> panel unavailable.
	rNoLog, _, err := LoadStats(context.Background(), cfg, "", "4w", now)
	if err != nil {
		t.Fatalf("LoadStats no log: %v", err)
	}
	if rNoLog.Agents.Status != stats.StatusUnavailable || rNoLog.Agents.Reason == "" {
		t.Fatalf("no event log Agents = %+v, want unavailable", rNoLog.Agents)
	}

	// Add event log, still no coordination -> partial with claim metrics unavailable.
	writeSyntheticEventLog(t, cfg.Paths.StateDir, cfg.Project.ID, []hooks.Event{
		{Type: "item.updated", Time: now.Add(-2 * time.Hour), Ref: "tasks:BL-1", Session: &hooks.Session{ID: "s1", Agent: "claude"}, Changes: map[string]hooks.Change{"category": {From: "todo", To: "done"}}},
	})
	rNoCoord, _, err := LoadStats(context.Background(), cfg, "", "4w", now)
	if err != nil {
		t.Fatalf("LoadStats no coord: %v", err)
	}
	a := rNoCoord.Agents
	if a.Status != stats.StatusPartial || !strings.Contains(a.Reason, "claim metrics unavailable") || a.Host == "" {
		t.Fatalf("no coord Agents = %+v, want partial with claim metrics unavailable and host", a)
	}
	if a.Sessions == nil || *a.Sessions.P50 != 1 || a.HandedOver != nil {
		t.Fatalf("no coord sessions/handedOver = %+v", a)
	}
	if len(a.Kinds) != 1 || a.Kinds[0].ClaimToDone != nil {
		t.Fatalf("no coord kinds = %+v, want ClaimToDone nil", a.Kinds)
	}
}

// Catches repeated 1y Agents stats reads re-parsing immutable rotated event-log
// segments instead of reading the disposable XDG segment cache (design.md D22),
// and verifies cache invalidation on file-identity change and rebuild on deletion.
func TestAgentsSegmentCache(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	stateDir := t.TempDir()
	cacheDir := t.TempDir()
	cfg := project.Config{
		Paths: project.Paths{StateDir: stateDir, CacheDir: cacheDir},
		Settings: project.Settings{
			Project: project.ProjectConfig{ID: "segcache"},
			Statuses: []project.StatusConfig{
				{Key: "todo", Name: "To Do", Category: "todo"},
				{Key: "done", Name: "Done", Category: "done"},
			},
		},
	}

	log := hooks.New(stateDir, cfg.Project.ID)
	if err := os.MkdirAll(log.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeSeg := func(name string, evs []hooks.Event) string {
		var b strings.Builder
		for i, e := range evs {
			e.SchemaVersion = 1
			if e.ID == "" {
				e.ID = fmt.Sprintf("01JSEG%s%04d", strings.TrimSuffix(name, ".jsonl"), i)
			}
			e.Source = "tasks"
			data, err := json.Marshal(e)
			if err != nil {
				t.Fatal(err)
			}
			b.Write(data)
			b.WriteByte('\n')
		}
		p := filepath.Join(log.Dir, name)
		if err := os.WriteFile(p, []byte(b.String()), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	rot1 := writeSeg("01J00000000000000000000001.jsonl", []hooks.Event{
		{Type: "item.updated", Time: now.AddDate(0, 0, -250), Ref: "tasks:BL-1", Session: &hooks.Session{ID: "s1", Agent: "claude"}, Changes: map[string]hooks.Change{"category": {From: "todo", To: "done"}}},
	})
	writeSeg("01J00000000000000000000002.jsonl", []hooks.Event{
		{Type: "item.updated", Time: now.AddDate(0, 0, -100), Ref: "tasks:BL-2", Session: &hooks.Session{ID: "s2", Agent: "claude"}, Changes: map[string]hooks.Change{"category": {From: "todo", To: "done"}}},
	})
	writeSeg("current.jsonl", []hooks.Event{
		{Type: "item.updated", Time: now.Add(-2 * time.Hour), Ref: "tasks:BL-3", Session: &hooks.Session{ID: "s3", Agent: "codex"}, Changes: map[string]hooks.Change{"category": {From: "todo", To: "done"}}},
	})

	snap := query.Snapshot{
		Now:      now,
		Settings: cfg.Settings,
		Items: []model.Item{
			{Ref: model.Ref{Source: "tasks", ID: "BL-1"}, Status: "done", Category: model.Done},
			{Ref: model.Ref{Source: "tasks", ID: "BL-2"}, Status: "done", Category: model.Done},
			{Ref: model.Ref{Source: "tasks", ID: "BL-3"}, Status: "done", Category: model.Done},
		},
	}
	w, err := ParseStatsWindow("1y", now)
	if err != nil {
		t.Fatal(err)
	}

	var parsed []string
	agentsSegmentParseHook = func(seg string) { parsed = append(parsed, seg) }
	t.Cleanup(func() { agentsSegmentParseHook = nil })

	// Cold 1y read: parses both rotated segments + current.jsonl.
	first, err := loadAgentsPanel(context.Background(), cfg, snap, query.Query{}, w)
	if err != nil {
		t.Fatalf("first 1y read: %v", err)
	}
	if first.Closed != 3 {
		t.Fatalf("first.Closed = %d, want 3", first.Closed)
	}
	if len(parsed) != 3 {
		t.Fatalf("cold read parsed %v, want 3 segments", parsed)
	}

	// Warm 1y read: must NOT re-parse either rotated segment; only current.jsonl.
	parsed = nil
	second, err := loadAgentsPanel(context.Background(), cfg, snap, query.Query{}, w)
	if err != nil {
		t.Fatalf("second 1y read: %v", err)
	}
	if second.Closed != 3 {
		t.Fatalf("second.Closed = %d, want 3", second.Closed)
	}
	if !slices.Equal(parsed, []string{"current.jsonl"}) {
		t.Fatalf("warm read parsed %v, want only [current.jsonl]", parsed)
	}

	// Replacing a rotated segment changes its file identity/size -> cache miss for that segment only.
	writeSeg(filepath.Base(rot1), []hooks.Event{
		{Type: "item.updated", Time: now.AddDate(0, 0, -250), Ref: "tasks:BL-1", Session: &hooks.Session{ID: "s1", Agent: "claude"}, Changes: map[string]hooks.Change{"category": {From: "todo", To: "done"}}},
		{Type: "item.updated", Time: now.AddDate(0, 0, -249), Ref: "tasks:BL-1", Session: &hooks.Session{ID: "s1b", Agent: "claude"}},
	})
	parsed = nil
	if _, err := loadAgentsPanel(context.Background(), cfg, snap, query.Query{}, w); err != nil {
		t.Fatalf("post-replace read: %v", err)
	}
	if !slices.Equal(parsed, []string{filepath.Base(rot1), "current.jsonl"}) {
		t.Fatalf("post-replace parsed %v, want [%s current.jsonl]", parsed, filepath.Base(rot1))
	}

	// Deleting the disposable XDG cache directory gracefully rebuilds (D22).
	if err := os.RemoveAll(cacheDir); err != nil {
		t.Fatal(err)
	}
	parsed = nil
	rebuilt, err := loadAgentsPanel(context.Background(), cfg, snap, query.Query{}, w)
	if err != nil {
		t.Fatalf("post-delete read: %v", err)
	}
	if rebuilt.Closed != 3 || len(parsed) != 3 {
		t.Fatalf("post-delete closed=%d parsed=%v, want closed=3 and 3 segments", rebuilt.Closed, parsed)
	}
}
