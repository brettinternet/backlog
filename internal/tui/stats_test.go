package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/brettinternet/backlog/internal/changes"
	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/query"
	"github.com/brettinternet/backlog/internal/stats"
	"github.com/brettinternet/backlog/internal/testkit"
	"github.com/charmbracelet/x/ansi"
)

func i64(v int64) *int64     { return &v }
func iptr(v int) *int        { return &v }
func f64(v float64) *float64 { return &v }

func fullMockupReport() stats.Report {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	w, _ := stats.NewWindow(now, 4*7*24*time.Hour)
	return stats.Report{
		Window: w,
		Flow: stats.FlowPanel{
			Status: stats.StatusOK,
			Query:  "assignee:me",
			Open: &stats.FlowOpen{
				Count: 31,
				ByStatus: []stats.StatusCount{
					{Status: "draft", Name: "Draft", Category: "backlog", Count: 4},
					{Status: "todo", Name: "To Do", Category: "todo", Count: 14},
					{Status: "in-progress", Name: "In Progress", Category: "active", Count: 6},
					{Status: "in-review", Name: "In Review", Category: "active", Count: 7},
				},
				Age: stats.Dist{P50: i64(6 * 86400), P85: i64(34 * 86400), Max: i64(112 * 86400), N: 31},
				Readiness: &stats.FlowReadiness{
					Ready:      12,
					Active:     10,
					Blocked:    3,
					HumanGated: 2,
					Waiting:    1,
					Unknown:    3,
					Overdue:    2,
				},
				ByPriority: []stats.PriorityCount{
					{Priority: "urgent", Count: 2},
					{Priority: "high", Count: 9},
					{Priority: "medium", Count: 14},
					{Priority: "low", Count: 6},
				},
			},
			Created:  []int{12, 8, 15, 7},
			Closed:   []int{9, 14, 12, 23},
			Canceled: []int{0, 1, 0, 0},
			Lead:     &stats.Dist{P50: i64(3 * 86400), P85: i64(11 * 86400), N: 58, ByBucket: []*int64{i64(5 * 86400), i64(4 * 86400), i64(3 * 86400), i64(2 * 86400)}},
			Cycle:    &stats.Dist{P50: i64(5 * 3600), P85: i64(2 * 86400), N: 54, Unknown: 4, ByBucket: []*int64{i64(12 * 3600), i64(8 * 3600), i64(5 * 3600), i64(3 * 3600)}},
			InStatus: []stats.StatusDist{
				{Status: "todo", Name: "To Do", Dist: stats.Dist{P50: i64(2 * 86400), P85: i64(9 * 86400), N: 40}},
				{Status: "in-progress", Name: "In Progress", Dist: stats.Dist{P50: i64(4 * 3600), P85: i64(86400), N: 40}},
				{Status: "in-review", Name: "In Review", Dist: stats.Dist{P50: i64(86400), P85: i64(4 * 86400), N: 40}},
			},
			PastP85:  iptr(3),
			Forecast: &stats.FlowForecast{Open: 31, Weeks: 3, WeeksSlow: 4, Rate: 12, RateSlow: 9},
			Reopened: &stats.RatioCount{Count: 2, Of: 58},
			ClosedByType: []stats.TypeCount{
				{Type: "feature", Count: 24},
				{Type: "bug", Count: 11},
				{Type: "chore", Count: 3},
			},
			ClosedByLabel: []stats.LabelCount{
				{Label: "tui", Count: 12},
				{Label: "engine", Count: 9},
				{Label: "docs", Count: 5},
			},
			Assignees: []stats.FlowAssignee{
				{Assignee: "alice", Name: "alice", Open: 9, Active: 3, Blocked: 2, Closed: 14, Cycle: i64(4 * 3600)},
				{Assignee: "bob", Name: "bob", Me: true, Open: 6, Active: 2, Blocked: 0, Closed: 19, Cycle: i64(5 * 3600)},
				{Assignee: "", Name: "unassigned", Unassigned: true, Open: 16, Active: 1, Blocked: 4, Closed: 25, Cycle: i64(12 * 3600)},
			},
			Proof: &stats.FlowProof{
				Observed: stats.FlowProofObserved{
					Ran:     []int{6, 9, 11, 14},
					Claimed: []int{3, 2, 2, 1},
					Missing: []int{3, 2, 1, 0},
					Share:   f64(40.0 / 54.0),
				},
				Proved: stats.FlowProofProved{
					Status:  stats.StatusOK,
					Current: []int{0, 4, 9, 14},
					Of:      []int{4, 10, 12, 14},
					Unknown: []int{1, 1, 1, 0},
					Share:   f64(27.0 / 40.0),
				},
			},
		},
		Reviews: stats.ReviewsPanel{
			Status: stats.StatusPartial,
			Reason: "read 120 of 340",
			Forges: []stats.ForgeStats{{
				Name:             "github acme/app",
				Opened:           []int{12, 8, 15, 7},
				Merged:           []int{10, 9, 12, 16},
				ClosedUnmerged:   []int{8, 4, 7, 3},
				FirstReview:      &stats.Dist{P50: i64(5 * 3600), P85: i64(2 * 86400), N: 44, ByBucket: []*int64{i64(9 * 3600), i64(6 * 3600), i64(5 * 3600), i64(3 * 3600)}},
				Merge:            &stats.Dist{P50: i64(86400), P85: i64(4 * 86400), N: 47, ByBucket: []*int64{i64(2 * 86400), nil, i64(86400), i64(12 * 3600)}},
				Size:             &stats.Dist{P50: i64(142), P85: i64(680), N: 47},
				ChangesRequested: &stats.RatioCount{Count: 9, Of: 47},
				Unreviewed:       &stats.WaitCount{Count: 5, Oldest: i64(6 * 86400)},
				OpenHealth:       &stats.OpenPRHealth{Unreviewed: 5, ApprovedWaitingMerge: 2, ChangesRequested: 1, FailingChecks: 3, Draft: 4},
				Bot:              &stats.BotPRCounts{Opened: 24, Merged: 3, ClosedUnmerged: 21},
				Reviewers: []stats.ReviewerStats{
					{Login: "review-bot", Bot: true, Reviewed: 52, Approved: 0, ChangesRequested: 0, Comments: 140, FirstReview: i64(120), ByBucket: []int{12, 14, 11, 15}},
					{Login: "alice", Reviewed: 41, Approved: 33, ChangesRequested: 6, Comments: 87, FirstReview: i64(3 * 3600), Waiting: &stats.WaitCount{Count: 2, Oldest: i64(86400)}, ByBucket: []int{8, 12, 10, 11}},
					{Login: "bob", Me: true, Reviewed: 18, Approved: 15, ChangesRequested: 2, Comments: 31, FirstReview: i64(9 * 3600), Waiting: &stats.WaitCount{Count: 7, Oldest: i64(6 * 86400)}, ByBucket: []int{2, 0, 7, 9}},
				},
				Authors: []stats.AuthorStats{
					{Login: "bob", Me: true, Open: 2, Opened: 22, Merged: 24, Merge: i64(86400), SizeP50: i64(184), ByBucket: []int{4, 6, 5, 7}},
					{Login: "dependabot", Bot: true, Open: 1, Opened: 18, Merged: 3, Merge: i64(4 * 3600), SizeP50: i64(12), ByBucket: []int{6, 3, 5, 4}},
					{Login: "dana", Open: 3, Opened: 14, Merged: 15, Merge: i64(2 * 86400), SizeP50: i64(420), ByBucket: []int{2, 4, 0, 8}},
				},
			}},
		},
		Activity: stats.ActivityPanel{
			Status: stats.StatusOK,
			Repos: []stats.RepoStats{{
				Name:    "acme/app",
				Branch:  "main",
				Commits: []int{41, 33, 53, 59},
				Added:   []int{3210, 2087, 4932, 1831},
				Removed: []int{1104, 640, 2415, 751},
				Authors: []stats.CommitStats{
					{Name: "bob", Me: true, Commits: 97, ActiveDays: 18, Share: 97.0 / 186.0, Added: 6480, Removed: 2950, ByBucket: []int{20, 18, 28, 31}},
					{Name: "dana", Commits: 61, ActiveDays: 14, Share: 61.0 / 186.0, Added: 4120, Removed: 1310, ByBucket: []int{15, 11, 17, 18}},
				},
				Areas: []stats.AreaStats{
					{Path: "internal/tui", Commits: 58, Added: 4120, Removed: 1640},
					{Path: "internal/engine", Commits: 44, Added: 2890, Removed: 1120},
					{Path: "internal/stats", Commits: 31, Added: 1940, Removed: 610},
					{Path: "docs", Commits: 19, Added: 820, Removed: 290},
					{Path: ".", Commits: 11, Added: 210, Removed: 95},
				},
			}},
		},
		Agents: stats.AgentsPanel{
			Status:      stats.StatusOK,
			Host:        "studio",
			Closed:      58,
			Unknown:     9,
			Sessions:    &stats.SessionStats{P50: i64(1), P85: i64(3), Single: 0.71},
			HandedOver:  &stats.RatioCount{Count: 6, Of: 49},
			Independent: &stats.RatioCount{Count: 14, Of: 38},
			Concurrency: &stats.ConcurrencyStats{Peak: 4, P50: 2, P85: 3, N: 38},
			HumanWait:   &stats.Dist{P50: i64(2 * 3600), P85: i64(86400), N: 7},
			Kinds: []stats.AgentKind{
				{Agent: "claude", Closed: 27, ClaimToDone: &stats.Dist{P50: i64(38 * 60), P85: i64(2 * 3600), N: 27}, ByBucket: []int{4, 6, 7, 10}},
				{Agent: "person", Closed: 6, ClaimToDone: &stats.Dist{P50: i64(3 * 3600), P85: i64(86400), N: 6}, ByBucket: []int{0, 2, 0, 4}},
			},
		},
	}
}

func waitStatsResult(t *testing.T, m Model, worker *engine.StatsWorker) Model {
	t.Helper()
	if m.statsApplied == m.statsRequest && (m.statsReport != nil || m.statsError != "") {
		return m
	}
	select {
	case res := <-worker.Results():
		next, _ := m.Update(statsResultMsg(res))
		return next.(Model)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for stats worker result")
		return m
	}
}

func setupStatsRepo(t *testing.T) (project.Config, *engine.Store, *engine.Projector, *engine.StatsWorker, *engine.Snapshot) {
	t.Helper()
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
	cfgYAML := "version: 1\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\nstatuses: [{key: todo, name: To Do, category: todo}, {key: in-progress, name: In Progress, category: active}, {key: done, name: Done, category: done}]\n"
	if err := os.WriteFile(filepath.Join(root, "backlog.yaml"), []byte(cfgYAML), 0600); err != nil {
		t.Fatal(err)
	}
	userCfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(userCfg, []byte("me: {default: alice}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		filepath.Join(root, "items", "BL-1.md"):            "---\nid: BL-1\ntitle: Open mine\nstatus: todo\nassignees: [alice]\nlabels: [bug]\ncreated: 2026-12-20T12:00:00Z\nupdated: 2026-12-20T12:00:00Z\n---\n",
		filepath.Join(root, "items", "BL-2.md"):            "---\nid: BL-2\ntitle: Closed mine\nstatus: done\nassignees: [alice]\ncreated: 2026-12-19T12:00:00Z\nupdated: 2026-12-20T12:00:00Z\n---\n",
		filepath.Join(root, "items", "BL-4.md"):            "---\nid: BL-4\ntitle: Open bob\nstatus: in-progress\nassignees: [bob]\ncreated: 2026-12-18T12:00:00Z\nupdated: 2026-12-18T12:00:00Z\n---\n",
		filepath.Join(root, "items", "archive", "BL-3.md"): "---\nid: BL-3\ntitle: Archived mine\nstatus: done\nassignees: [alice]\ncreated: 2026-12-17T12:00:00Z\nupdated: 2026-12-18T12:00:00Z\n---\n",
	}
	for path, body := range files {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	paths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}
	paths.ConfigFile = userCfg
	cfg, err := project.Resolve(paths, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	store, err := engine.OpenProjectStore(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	projector := engine.NewProjector(ctx, cfg)
	t.Cleanup(projector.Close)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	worker := engine.NewStatsWorkerWithClock(ctx, cfg, func() time.Time { return now })
	t.Cleanup(worker.Close)

	var snap *engine.Snapshot
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s := store.Current()
		if s.Source("tasks").Coverage == "complete" {
			snap = s
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if snap == nil {
		t.Fatal("store did not finish loading")
	}
	return cfg, store, projector, worker, snap
}

// AC1 & AC2: layout: stats in saved view, toggle key I, filter re-aggregation,
// window cycling with =, status bar display, and ctrl-s saving layout+since.
func TestStatsLayoutToggleFilterWindowAndSave(t *testing.T) {
	cfg, store, projector, worker, snap := setupStatsRepo(t)
	var saved project.ViewConfig
	m := New(Options{
		Context:   context.Background(),
		Store:     store,
		Projector: projector,
		Stats:     worker,
		Sources:   []string{"tasks"},
		Statuses:  cfg.Statuses,
		Me:        cfg.Identities(),
		Views: []project.SavedView{{
			ID:         "user:FlowView",
			ViewConfig: project.ViewConfig{Name: "FlowView", Query: "label:bug is:open", Layout: "stats", Since: "12w"},
		}},
		View: "FlowView",
		SaveView: func(v project.ViewConfig, _ bool) (project.SavedView, error) {
			saved = v
			return project.SavedView{ID: "user:" + v.Name, ViewConfig: v}, nil
		},
	})
	m.width, m.height = 120, 36
	next, _ := m.Update(snapshotMsg{snapshot: snap})
	m = waitStatsResult(t, next.(Model), worker)

	view := ansi.Strip(m.View().Content)
	if !strings.Contains(view, "Flow · label:bug") {
		t.Fatalf("saved layout:stats view missing Flow header:\n%s", view)
	}
	if !strings.Contains(view, "stats · 12w") {
		t.Fatalf("status bar missing saved window stats · 12w:\n%s", view)
	}

	// Cycle window with =: 12w -> 26w -> 1y -> 7d -> 4w -> 12w.
	for _, want := range []string{"26w", "1y", "7d", "4w", "12w"} {
		m = send(m, "=")
		m = waitStatsResult(t, m, worker)
		if got := m.statsSince(); got != want {
			t.Fatalf("after = window = %q, want %q", got, want)
		}
		rendered := ansi.Strip(m.View().Content)
		if !strings.Contains(rendered, "stats · "+want) {
			t.Fatalf("status bar missing stats · %s", want)
		}
		if (want == "26w" || want == "1y") && !strings.Contains(rendered, "4w to") {
			t.Fatalf("window %s missing 4w to bucket header:\n%s", want, rendered)
		}
	}

	// Cycle 12w -> 26w -> 1y -> 7d and save with ctrl-s: both layout: stats and since: 7d persist.
	for range 3 {
		m = send(m, "=")
		m = waitStatsResult(t, m, worker)
	}
	m = send(m, "ctrl+s")
	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if cmd == nil {
		t.Fatal("ctrl-s enter returned no save command")
	}
	next, _ = m.Update(cmd())
	m = next.(Model)
	if saved.Layout != "stats" || saved.Since != "7d" {
		t.Fatalf("ctrl-s saved %+v, want layout=stats since=7d", saved)
	}

	// Toggle off with I, then toggle back on with I on Next tab.
	m = send(m, "I")
	if m.isStats() {
		t.Fatal("I did not toggle stats off")
	}
	m.switchView(0) // Next tab
	m = send(m, "I")
	if !m.isStats() {
		t.Fatal("I did not toggle stats on")
	}
	m = waitStatsResult(t, m, worker)

	// Edit filter with / and verify re-aggregation.
	m = send(m, "/")
	for _, r := range "assignee:bob" {
		next, _ = m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
		m = next.(Model)
	}
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = waitStatsResult(t, next.(Model), worker)
	if m.statsReport == nil || m.statsReport.Flow.Query != "assignee:bob" || m.statsReport.Flow.Open.Count != 1 {
		t.Fatalf("filter edit did not re-aggregate: %+v", m.statsReport)
	}
}

// AC3: Mine tab (assignee:me is:open) shows Flow · assignee:me, includes closed
// and archived items in stats snapshot while list/board/tree hide archived items.
func TestStatsMineTabAndArchiveIsolation(t *testing.T) {
	cfg, store, projector, worker, snap := setupStatsRepo(t)
	m := New(Options{
		Context:   context.Background(),
		Store:     store,
		Projector: projector,
		Stats:     worker,
		Sources:   []string{"tasks"},
		Statuses:  cfg.Statuses,
		Me:        cfg.Identities(),
		View:      "Mine",
	})
	m.width, m.height = 120, 36
	next, _ := m.Update(snapshotMsg{snapshot: snap})
	m = next.(Model)

	// Drain initial list projection for Mine tab: must hide archived BL-3 and closed BL-2.
	select {
	case p := <-projector.Results():
		next, _ := m.Update(projectionMsg(p))
		m = next.(Model)
		if fm, ok := m.prepare()().(foldedMsg); ok {
			next, _ = m.Update(fm)
			m = next.(Model)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Mine list projection")
	}
	for _, r := range m.data.rows {
		if r.row.Ref.ID == "BL-3" {
			t.Fatal("archived BL-3 appeared in Mine list view")
		}
	}

	// Toggle to stats on Mine tab.
	m = send(m, "I")
	m = waitStatsResult(t, m, worker)
	view := ansi.Strip(m.View().Content)
	if !strings.Contains(view, "Flow · assignee:me") {
		t.Fatalf("Mine stats header missing 'Flow · assignee:me':\n%s", view)
	}
	if m.statsReport.Flow.Open.Count != 1 {
		t.Fatalf("Mine Open.Count = %d, want 1", m.statsReport.Flow.Open.Count)
	}
	// Created includes both open BL-1 and closed BL-2 (total 2), because is:open is dropped.
	if got := sumInts(m.statsReport.Flow.Created); got != 2 {
		t.Fatalf("Mine Created sum = %d, want 2 (includes closed item)", got)
	}

	// Switching to board and tree on the same tab must still hide archived BL-3.
	for _, key := range []string{"B", "T"} {
		m = send(m, key)
		for _, r := range m.data.rows {
			if r.row.Ref.ID == "BL-3" {
				t.Fatalf("archived BL-3 appeared after toggling %s", key)
			}
		}
	}
}

// AC4: Update returns before worker result arrives, newer request cancels older,
// switching tabs back repaints from cache, scroll keys work, and item keys disable.
func TestStatsAsyncUpdateCancelCacheAndKeys(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	cfg := project.Config{
		Settings: project.Settings{
			Statuses: []project.StatusConfig{{Key: "todo", Name: "To Do", Category: "todo"}},
		},
	}
	started := make(chan struct{}, 1)
	cancelled := make(chan struct{}, 1)
	var calls atomic.Int32
	worker := engine.NewStatsWorkerWithPanels(context.Background(), cfg, func() time.Time { return now }, engine.StatsPanels{
		Flow: func(ctx context.Context) (stats.FlowPanel, error) {
			if calls.Add(1) == 1 {
				started <- struct{}{}
				<-ctx.Done()
				cancelled <- struct{}{}
				return stats.FlowPanel{}, ctx.Err()
			}
			return fullMockupReport().Flow, nil
		},
	})
	defer worker.Close()

	m := New(Options{
		Context:  context.Background(),
		Stats:    worker,
		Statuses: cfg.Statuses,
	})
	m.width, m.height = 80, 16
	m.snapshot = &engine.Snapshot{Generation: 7}

	// Toggle to stats: Update returns immediately before result arrives.
	m = send(m, "I")
	if m.statsRequest == 0 || m.statsApplied == m.statsRequest {
		t.Fatalf("expected async in-flight request: req=%d applied=%d", m.statsRequest, m.statsApplied)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not start first request")
	}

	// Cycle window with =: cancels first request and finishes second.
	m = send(m, "=")
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("newer request did not cancel older request")
	}
	m = waitStatsResult(t, m, worker)
	if m.statsReport == nil || m.statsApplied != m.statsRequest {
		t.Fatal("second request did not apply")
	}

	// Switch to another tab and back: must repaint from cache without a new worker call.
	beforeCalls := calls.Load()
	m.switchView(1)
	m.switchView(0)
	if calls.Load() != beforeCalls {
		t.Fatalf("switching back to cached stats tab called worker again (%d -> %d)", beforeCalls, calls.Load())
	}
	if m.statsReport == nil || m.statsApplied != m.statsRequest {
		t.Fatal("cache hit did not immediately populate stats report")
	}

	// Cursor and scroll keys work (j, k, ctrl+d, ctrl+u, G, g g).
	m = send(m, "j")
	if m.statsCursor != 1 {
		t.Fatalf("after j cursor = %d, want 1", m.statsCursor)
	}
	m = send(m, "G")
	if m.statsCursor != len(m.statsLines)-1 || m.statsScroll == 0 {
		t.Fatalf("G cursor=%d scroll=%d, want bottom", m.statsCursor, m.statsScroll)
	}
	m = send(m, "g")
	m = send(m, "g")
	if m.statsCursor != 0 || m.statsScroll != 0 {
		t.Fatalf("gg cursor=%d scroll=%d, want 0, 0", m.statsCursor, m.statsScroll)
	}

	// Keys that need a selected item remain disabled with the standard hint.
	for _, key := range []string{"s", "p", "e", "D", "C", "space"} {
		m.notice = ""
		m = send(m, key)
		if !strings.HasPrefix(m.notice, "Disabled: ") {
			t.Fatalf("key %q in stats layout notice = %q, want Disabled: ...", key, m.notice)
		}
	}
}

// AC5: unavailable, partial, and stale panels render status + reason and do not
// affect other panels.
func TestStatsPanelStatuses(t *testing.T) {
	t.Parallel()
	r := fullMockupReport()
	r.Reviews.Status = stats.StatusPartial
	r.Reviews.Reason = "read 120 of 340"
	r.Activity.Status = stats.StatusStale
	r.Activity.Reason = "git log timed out"
	r.Agents = stats.UnavailableAgents("no local event log")

	lines := statsLineTexts(renderStatsReport(r, 120, newTheme(true, false, nil, nil), nil))
	out := strings.Join(lines, "\n")

	if !strings.Contains(out, "Flow · assignee:me") || !strings.Contains(out, "31 open · 58 closed") {
		t.Fatalf("Flow panel affected by other panels:\n%s", out)
	}
	if !strings.Contains(out, "Reviews · github acme/app") || !strings.Contains(out, "partial · read 120 of 340") || !strings.Contains(out, "review-bot") {
		t.Fatalf("partial Reviews panel missing status/reason or body:\n%s", out)
	}
	if !strings.Contains(out, "Activity · main") || !strings.Contains(out, "stale · git log timed out") || !strings.Contains(out, "3,210") {
		t.Fatalf("stale Activity panel missing status/reason or body:\n%s", out)
	}
	if !strings.Contains(out, "Agents") || !strings.Contains(out, "unavailable · no local event log") {
		t.Fatalf("unavailable Agents panel missing header/reason:\n%s", out)
	}
	if strings.Contains(out, "Sessions per item") {
		t.Fatalf("unavailable Agents panel must render header alone:\n%s", out)
	}
}

// AC6: Matches docs/stats.md mockup structure, stacks below 100 columns, and is
// legible at 80 columns under NO_COLOR and high contrast.
func TestStatsLayoutResponsiveAndAccessible(t *testing.T) {
	t.Parallel()
	r := fullMockupReport()

	// Wide (120 cols): Open and Week to sit on the same line; Age of open and Time in status sit on the same line.
	wideLines := statsLineTexts(renderStatsReport(r, 120, newTheme(false, false, nil, nil), nil))
	foundSideBySideBuckets := false
	foundSideBySideMetrics := false
	for _, line := range wideLines {
		if w := ansi.StringWidth(line); w > 120 {
			t.Fatalf("wide line exceeds 120 cols (%d): %q", w, ansi.Strip(line))
		}
		plain := ansi.Strip(line)
		if strings.Contains(plain, "Open ") && strings.Contains(plain, "Week to") && strings.Contains(plain, "Created") {
			foundSideBySideBuckets = true
		}
		if strings.Contains(plain, "Age of open") && strings.Contains(plain, "Time in status") {
			foundSideBySideMetrics = true
		}
	}
	if !foundSideBySideBuckets || !foundSideBySideMetrics {
		t.Fatalf("wide layout did not place charts beside figures:\n%s", ansi.Strip(strings.Join(wideLines, "\n")))
	}

	// Narrow (80 cols) under NO_COLOR and high contrast: must stack and stay <= 80 cells.
	for _, tc := range []struct {
		name         string
		noColor      bool
		highContrast bool
	}{
		{"80col-no-color", true, false},
		{"80col-high-contrast", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := statsLineTexts(renderStatsReport(r, 80, newTheme(tc.noColor, tc.highContrast, nil, nil), nil))
			for i, line := range lines {
				if tc.noColor && ansi.Strip(line) != line {
					t.Fatalf("NO_COLOR line %d contains ANSI escapes: %q", i, line)
				}
				if w := ansi.StringWidth(line); w > 80 {
					t.Fatalf("line %d exceeds 80 cols (%d): %q", i, w, ansi.Strip(line))
				}
				plain := ansi.Strip(line)
				if strings.Contains(plain, "Open ") && strings.Contains(plain, "Week to") && strings.Contains(plain, "Created") {
					t.Fatalf("80-col layout did not stack Open above Week to: %q", plain)
				}
				if strings.Contains(plain, "Age of open") && strings.Contains(plain, "Time in status") {
					t.Fatalf("80-col layout did not stack Age of open above Time in status: %q", plain)
				}
			}
			full := ansi.Strip(strings.Join(lines, "\n"))
			for _, want := range []string{"Flow · assignee:me", "Draft", "To Do", "█", "Age of open", "Time in status", "Reviews · github acme/app", "Activity · main", "Agents · this host (studio)"} {
				if !strings.Contains(full, want) {
					t.Fatalf("%s missing %q:\n%s", tc.name, want, full)
				}
			}
		})
	}
}

// Catches Agents panel diverging from the docs/stats.md mockup or rendering
// empty Claim to done columns when coordination is unavailable.
func TestStatsAgentsPanelMockupAndPartial(t *testing.T) {
	t.Parallel()
	th := newTheme(true, false, nil, nil)
	r := fullMockupReport()
	full := ansi.Strip(strings.Join(statsLineTexts(renderAgentsPanel(r.Agents, 100, true, th, nil)), "\n"))
	for _, want := range []string{
		"Agents · this host (studio)",
		"58 closed · 9 unknown",
		"Sessions per item       p50 1   p85 3   one session 71%",
		"Handed over             6 of 49",
		"Verified independently  14 of 38 (37%)",
		"Concurrency             peak 4   p50 2   p85 3",
		"Human gate wait         p50  2h   p85  1d",
		"Agent       Closed  Trend   Claim to done",
		"claude          27  ▄▅▆█    p50 38m   p85  2h",
		"person           6  ·▅·█    p50  3h   p85  1d",
	} {
		if !strings.Contains(full, want) {
			t.Errorf("Agents mockup missing %q:\n%s", want, full)
		}
	}

	p50, p85 := int64(1), int64(2)
	partial := stats.AgentsPanel{
		Status:   stats.StatusPartial,
		Reason:   "claim metrics unavailable",
		Host:     "studio",
		Closed:   4,
		Sessions: &stats.SessionStats{P50: &p50, P85: &p85, Single: 0.75},
		Kinds:    []stats.AgentKind{{Agent: "claude", Closed: 3}, {Agent: "person", Closed: 1}},
	}
	partialOut := ansi.Strip(strings.Join(statsLineTexts(renderAgentsPanel(partial, 100, true, th, nil)), "\n"))
	for _, want := range []string{
		"Agents · this host (studio)",
		"partial · claim metrics unavailable",
		"Sessions per item   p50 1   p85 2   one session 75%",
		"Agent       Closed",
		"claude           3",
	} {
		if !strings.Contains(partialOut, want) {
			t.Errorf("partial Agents panel missing %q:\n%s", want, partialOut)
		}
	}
	if strings.Contains(partialOut, "Claim to done") || strings.Contains(partialOut, "Handed over") || strings.Contains(partialOut, "Concurrency") || strings.Contains(partialOut, "Verified independently") || strings.Contains(partialOut, "Human gate wait") {
		t.Errorf("partial Agents panel without coordination must omit absent metrics:\n%s", partialOut)
	}
}

type demandTestForge struct {
	statsCalls atomic.Int32
	gate       chan struct{}
	now        time.Time
}

func (f *demandTestForge) Name() string { return "github acme/app" }
func (f *demandTestForge) Web() string  { return "https://github.com/acme/app" }
func (f *demandTestForge) PullRequests(context.Context) ([]changes.PullRequest, error) {
	return []changes.PullRequest{{
		Repo: "acme/app", Number: 7, State: changes.StateOpen, Author: "dana",
		Created: f.now.Add(-24 * time.Hour), Updated: f.now.Add(-time.Hour),
	}}, nil
}
func (f *demandTestForge) Verdicts(context.Context, []changes.PullID) (map[changes.PullID]changes.PullVerdict, error) {
	return nil, nil
}
func (f *demandTestForge) Pull(context.Context, int) (changes.Detail, error) {
	return changes.Detail{}, nil
}
func (f *demandTestForge) Review(context.Context, int, string, bool) (changes.Review, bool, error) {
	return changes.Review{}, false, nil
}
func (f *demandTestForge) ReviewStats(ctx context.Context, since time.Time) (changes.ReviewStatsData, error) {
	f.statsCalls.Add(1)
	select {
	case <-f.gate:
	case <-ctx.Done():
		return changes.ReviewStatsData{}, ctx.Err()
	}
	return changes.ReviewStatsData{
		Repo:   "acme/app",
		Viewer: "bob",
		Progress: changes.ReviewStatsProgress{
			Cursor:       f.now,
			CoveredSince: since,
		},
		Fetched: f.now,
		Rows: map[int]changes.ReviewStatsRow{
			7: {
				Number: 7, State: changes.StateOpen, Author: "dana",
				Created: f.now.Add(-24 * time.Hour), Updated: f.now.Add(-time.Hour),
				Reviews: []changes.ReviewEvent{{
					Author: "alice", State: "APPROVED", SubmittedAt: f.now.Add(-12 * time.Hour), CommentCount: 2,
				}},
			},
		},
	}, nil
}

// AC4 + AC6: list-layout TUI and ordinary changes refresh issue zero review-stats
// requests; toggling to stats layout triggers demand without delaying first frame.
func TestStatsReviewDemandGatingAndFirstFrame(t *testing.T) {
	now := time.Date(2026, 12, 21, 18, 0, 0, 0, time.UTC)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	forge := &demandTestForge{gate: make(chan struct{}), now: now}
	tracker := changes.Track(ctx, map[string]changes.Options{
		"proj": {Forges: []changes.Forge{forge}},
	})
	if tracker == nil {
		t.Fatal("expected tracker")
	}
	// Wait for initial ordinary forge refresh.
	select {
	case <-tracker.Updates():
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial changes update")
	}
	tracker.Refresh()
	time.Sleep(50 * time.Millisecond)

	cfg := project.Config{Project: project.ProjectConfig{ID: "proj"}}
	worker := engine.NewStatsWorkerWithClock(ctx, cfg, func() time.Time { return now })
	defer worker.Close()

	m := New(Options{
		Context: ctx,
		Changes: tracker,
		Stats:   worker,
		Views: []project.SavedView{{
			ID:         "user:Next",
			ViewConfig: project.ViewConfig{Name: "Next", Query: "is:open", Layout: "list"},
		}},
		View: "Next",
	})
	m.width, m.height = 120, 40
	m.snapshot = &engine.Snapshot{Generation: 1}
	m.changes = tracker.Latest()
	m.project()
	_ = m.View()
	time.Sleep(50 * time.Millisecond)

	// List-layout TUI and ordinary changes refresh must issue zero stats requests.
	if got := forge.statsCalls.Load(); got != 0 {
		t.Fatalf("list-layout session issued %d ReviewStats requests, want 0", got)
	}

	// Toggle to stats layout while forge.ReviewStats is still blocked on gate.
	start := time.Now()
	m.toggleLayout("stats")
	select {
	case res := <-worker.Results():
		m.receiveStats(statsResultMsg(res))
	case <-time.After(time.Second):
		t.Fatal("first stats frame delayed waiting on forge")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("first stats frame took %s, expected immediate cached render", elapsed)
	}
	if m.statsReport == nil {
		t.Fatal("expected immediate first stats report")
	}

	// Demand should now invoke ReviewStats in the background.
	deadline := time.Now().Add(3 * time.Second)
	for forge.statsCalls.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("stats layout did not trigger ReviewStats demand")
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(forge.gate)
}

// Catches regressions in the TUI Activity panel mockup layout (branch in
// header, side-by-side buckets and author table at >= 100 cols, "me" badge)
// and header-only rendering when no Git repository is available.
func TestStatsActivityPanelMockupAndUnavailable(t *testing.T) {
	t.Parallel()
	r := fullMockupReport()
	lines := statsLineTexts(renderStatsReport(r, 120, newTheme(true, false, nil, nil), nil))
	out := strings.Join(lines, "\n")

	for _, want := range []string{"Activity · main", "186 commits", "bob  me", "3,210", "6,480"} {
		if !strings.Contains(out, want) {
			t.Fatalf("Activity panel missing %q:\n%s", want, out)
		}
	}
	foundSideBySide := false
	for _, line := range lines {
		if strings.Contains(line, "Week to") && strings.Contains(line, "Commits") && strings.Contains(line, "Author") {
			foundSideBySide = true
			break
		}
	}
	if !foundSideBySide {
		t.Fatalf("expected Activity bucket chart beside Author table at 120 cols:\n%s", out)
	}

	r.Activity = stats.UnavailableActivity("no git repository")
	unavailLines := statsLineTexts(renderStatsReport(r, 120, newTheme(true, false, nil, nil), nil))
	unavailOut := strings.Join(unavailLines, "\n")
	if !strings.Contains(unavailOut, "Activity") || !strings.Contains(unavailOut, "unavailable · no git repository") {
		t.Fatalf("unavailable Activity missing header/reason:\n%s", unavailOut)
	}
	if strings.Contains(unavailOut, "186 commits") || strings.Contains(unavailOut, "6,480") {
		t.Fatalf("unavailable Activity must render header alone:\n%s", unavailOut)
	}
}

// Catches regressions in the Reviews depth layout (open PR health, PR size,
// rework share, Author open/size columns, and bot volume) at 120 and 80 cols
// under NO_COLOR.
func TestStatsReviewsGolden(t *testing.T) {
	t.Parallel()
	r := fullMockupReport()
	r.Reviews.Status = stats.StatusOK
	r.Reviews.Reason = ""
	th := newTheme(true, false, nil, nil)

	for _, tc := range []struct {
		name  string
		width int
	}{
		{"stats-reviews-120", 120},
		{"stats-reviews-80", 80},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := statsLineTexts(renderReviewsPanel(r.Window, r.Reviews, tc.width, tc.width >= statsWideThreshold, th, nil))
			for i, line := range lines {
				if ansi.Strip(line) != line {
					t.Fatalf("NO_COLOR line %d contains ANSI escapes: %q", i, line)
				}
				if w := ansi.StringWidth(line); w > tc.width {
					t.Fatalf("line %d exceeds %d cols (%d): %q", i, tc.width, w, line)
				}
			}
			golden(t, tc.name, strings.Join(lines, "\n")+"\n")
		})
	}
}

// Catches visual regressions in the TUI Activity panel's author Days column,
// Trend sparkline column on wide viewports, and Areas bar block at 120 and 80
// cols under NO_COLOR.
func TestStatsActivityGolden(t *testing.T) {
	t.Parallel()
	r := fullMockupReport()
	th := newTheme(true, false, nil, nil)
	for _, tc := range []struct {
		name  string
		width int
		wide  bool
	}{
		{"stats-activity-120", 120, true},
		{"stats-activity-80", 80, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := statsLineTexts(renderActivityPanel(r.Window, r.Activity, tc.width, tc.wide, th, nil))
			for i, line := range lines {
				if ansi.Strip(line) != line {
					t.Fatalf("NO_COLOR line %d contains ANSI escapes: %q", i, line)
				}
				if w := ansi.StringWidth(line); w > tc.width {
					t.Fatalf("line %d exceeds %d cols (%d): %q", i, tc.width, w, line)
				}
			}
			out := strings.Join(lines, "\n") + "\n"
			for _, want := range []string{"Days", "Areas", "internal/tui", "█"} {
				if !strings.Contains(out, want) {
					t.Fatalf("%s missing %q:\n%s", tc.name, want, out)
				}
			}
			golden(t, tc.name, out)
		})
	}
}

// Catches visual regressions in the TUI Agents panel's Verified independently,
// Concurrency, and Human gate wait lines at 120 and 80 cols under NO_COLOR.
func TestStatsAgentsGolden(t *testing.T) {
	t.Parallel()
	r := fullMockupReport()
	th := newTheme(true, false, nil, nil)
	for _, tc := range []struct {
		name  string
		width int
		wide  bool
	}{
		{"stats-agents-120", 120, true},
		{"stats-agents-80", 80, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := statsLineTexts(renderAgentsPanel(r.Agents, tc.width, tc.wide, th, nil))
			for i, line := range lines {
				if ansi.Strip(line) != line {
					t.Fatalf("NO_COLOR line %d contains ANSI escapes: %q", i, line)
				}
				if w := ansi.StringWidth(line); w > tc.width {
					t.Fatalf("line %d exceeds %d cols (%d): %q", i, tc.width, w, line)
				}
			}
			out := strings.Join(lines, "\n") + "\n"
			for _, want := range []string{
				"Verified independently  14 of 38 (37%)",
				"Concurrency             peak 4   p50 2   p85 3",
				"Human gate wait         p50  2h   p85  1d",
			} {
				if !strings.Contains(out, want) {
					t.Fatalf("%s missing %q:\n%s", tc.name, want, out)
				}
			}
			golden(t, tc.name, out)
		})
	}
}

// Catches regressions in the Flow proof line layout, inline per-bucket trend
// sparkline (proved% vs ran% fallback and '·' for empty buckets), no-legend
// compactness, and NO_COLOR legibility.
func TestStatsGolden(t *testing.T) {
	t.Parallel()
	r := fullMockupReport()

	wide := strings.Join(statsLineTexts(renderStatsReport(r, 120, newTheme(true, false, nil, nil), nil)), "\n") + "\n"
	golden(t, "stats-120", wide)

	narrow := strings.Join(statsLineTexts(renderStatsReport(r, 80, newTheme(true, false, nil, nil), nil)), "\n") + "\n"
	if ansi.Strip(narrow) != narrow {
		t.Fatal("NO_COLOR stats golden contains ANSI escapes")
	}
	golden(t, "stats-80-no-color", narrow)

	// Verify sparkline fallback to ran% when no bucket has derivable state,
	// with '·' for empty buckets and no legend text.
	th := newTheme(true, false, nil, nil)
	fallback := formatFlowProof(stats.FlowProof{
		Observed: stats.FlowProofObserved{
			Ran:     []int{0, 2, 0, 4},
			Claimed: []int{0, 2, 0, 0},
			Missing: []int{0, 0, 0, 0},
			Share:   f64(6.0 / 8.0),
		},
		Proved: stats.FlowProofProved{
			Status:  stats.StatusOK,
			Current: []int{0, 0, 0, 0},
			Of:      []int{0, 0, 0, 0},
			Unknown: []int{0, 1, 0, 2},
		},
	}, th)
	wantFallback := "ran 75% (6/8)   proved — (3 unknown)   ·▅·█"
	if fallback != wantFallback {
		t.Fatalf("fallback proof line = %q, want %q", fallback, wantFallback)
	}
}

// Catches regressions in inline sparklines, Trend sparkline columns on wide
// viewports (and clean omission at 80 cols), Time in status log-normalized
// whisker bars (including p50 == p85 single-block rendering), and NO_COLOR /
// high-contrast legibility across all four panels.
func TestStatsVisualsGolden(t *testing.T) {
	t.Parallel()
	r := fullMockupReport()
	r.Reviews.Status = stats.StatusOK
	r.Reviews.Reason = ""

	for _, tc := range []struct {
		name  string
		width int
		wide  bool
	}{
		{"stats-visuals-120", 120, true},
		{"stats-visuals-80", 80, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			th := newTheme(true, false, nil, nil)
			lines := statsLineTexts(renderStatsReport(r, tc.width, th, nil))
			for i, line := range lines {
				if ansi.Strip(line) != line {
					t.Fatalf("NO_COLOR line %d contains ANSI escapes: %q", i, line)
				}
				if w := ansi.StringWidth(line); w > tc.width {
					t.Fatalf("line %d exceeds %d cols (%d): %q", i, tc.width, w, line)
				}
			}
			out := strings.Join(lines, "\n") + "\n"
			if tc.wide {
				if !strings.Contains(out, "Trend") {
					t.Fatalf("wide stats report missing Trend column:\n%s", out)
				}
				if !strings.Contains(out, "┤") {
					t.Fatalf("wide stats report missing Time in status whisker cap:\n%s", out)
				}
			} else {
				if strings.Contains(out, "Trend") {
					t.Fatalf("80-col stats report must drop Trend column:\n%s", out)
				}
				if strings.Contains(out, "┤") || strings.Contains(out, "──") {
					t.Fatalf("80-col stats report must omit Time in status whisker bars:\n%s", out)
				}
			}
			// High-contrast rendering must produce the exact same plain text and stay within width.
			hcLines := statsLineTexts(renderStatsReport(r, tc.width, newTheme(false, true, nil, nil), nil))
			for i, line := range hcLines {
				if w := ansi.StringWidth(line); w > tc.width {
					t.Fatalf("high-contrast line %d exceeds %d cols (%d): %q", i, tc.width, w, ansi.Strip(line))
				}
				if ansi.Strip(line) != lines[i] {
					t.Fatalf("high-contrast plain text diverged on line %d:\n got: %q\nwant: %q", i, ansi.Strip(line), lines[i])
				}
			}
			golden(t, tc.name, out)
		})
	}

	// Single █ when p50 == p85.
	th := newTheme(true, false, nil, nil)
	eqBar := renderWhiskerBar(i64(3600), i64(3600), 3600, th)
	if !strings.HasSuffix(eqBar, "█") || strings.Contains(eqBar, "┤") {
		t.Errorf("p50 == p85 whisker bar = %q, want single █ with no ┤ cap", eqBar)
	}
}

// Catches visual regressions in the Flow workload breakdown (readiness glyph
// bar, net flow + canceled, priority/closed mix, reopened, and Assignees table)
// at 120 and 80 cols under NO_COLOR, plus Assignees table hiding rules.
func TestStatsFlowGolden(t *testing.T) {
	t.Parallel()
	r := fullMockupReport()
	r.Flow.Query = "" // Unfiltered so the Assignees table renders.
	th := newTheme(true, false, nil, nil)

	for _, tc := range []struct {
		name  string
		width int
		wide  bool
	}{
		{"stats-flow-120", 120, true},
		{"stats-flow-80", 80, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := statsLineTexts(renderFlowPanel(r.Window, r.Flow, tc.width, tc.wide, th, nil))
			for i, line := range lines {
				if ansi.Strip(line) != line {
					t.Fatalf("NO_COLOR line %d contains ANSI escapes: %q", i, line)
				}
				if w := ansi.StringWidth(line); w > tc.width {
					t.Fatalf("line %d exceeds %d cols (%d): %q", i, tc.width, w, line)
				}
			}
			out := strings.Join(lines, "\n") + "\n"
			for _, want := range []string{
				"+42 / -58 · net -16 · 1 canceled",
				"Readiness",
				"█", "▓", "▒", "░",
				"2 human",
				"2 overdue",
				"Priority",
				"Closed mix",
				"Reopened",
				"Assignee",
				"bob  me",
				"unassigned",
			} {
				if !strings.Contains(out, want) {
					t.Fatalf("%s missing %q:\n%s", tc.name, want, out)
				}
			}
			golden(t, tc.name, out)
		})
	}

	// Single-assignee query (e.g. Mine tab) hides the Assignees table.
	rSingle := fullMockupReport()
	rSingle.Flow.Query = "assignee:me"
	singleOut := strings.Join(statsLineTexts(renderFlowPanel(rSingle.Window, rSingle.Flow, 120, true, th, nil)), "\n")
	if strings.Contains(singleOut, "Assignee") {
		t.Fatalf("single-assignee Flow query must hide Assignees table:\n%s", singleOut)
	}

	// All-unassigned population hides the Assignees table.
	rUnassigned := fullMockupReport()
	rUnassigned.Flow.Query = ""
	rUnassigned.Flow.Assignees = []stats.FlowAssignee{{Assignee: "", Name: "unassigned", Unassigned: true, Open: 5}}
	unassignedOut := strings.Join(statsLineTexts(renderFlowPanel(rUnassigned.Window, rUnassigned.Flow, 120, true, th, nil)), "\n")
	if strings.Contains(unassignedOut, "Assignee") {
		t.Fatalf("all-unassigned Flow panel must hide Assignees table:\n%s", unassignedOut)
	}
}

// Catches regressions in inline period deltas, Flow Open/WIP trend sparklines,
// 4w bucket headers, and the 7-row Mon–Sun calendar activity heatmap under
// NO_COLOR and narrow-terminal fallback.
func TestStatsDeltasTrendAndHeatmapGolden(t *testing.T) {
	t.Parallel()
	th := newTheme(true, false, nil, nil)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	// Flow deltas and Open/WIP trends.
	r := fullMockupReport()
	prevLead := int64(4 * 86400) // cur 3d -> -25%
	prevCycle := int64(23077)    // cur 5h (18000s) -> -22%
	r.Flow.Previous = &stats.FlowPrevious{Closed: 51, LeadP50: &prevLead, CycleP50: &prevCycle}
	r.Flow.OpenSeries = []int{18, 22, 27, 31}
	r.Flow.ActiveSeries = []int{4, 5, 5, 6}
	flowOut := strings.Join(statsLineTexts(renderFlowPanel(r.Window, r.Flow, 120, true, th, nil)), "\n")
	for _, want := range []string{
		"58 closed (+14%)",
		"(-25%)",
		"(-22%)",
		"Open trend",
		"18 → 31",
		"WIP trend",
		"4 → 6",
	} {
		if !strings.Contains(flowOut, want) {
			t.Fatalf("Flow panel missing %q:\n%s", want, flowOut)
		}
	}

	// Zero previous value must omit delta.
	r.Flow.Previous = &stats.FlowPrevious{Closed: 0}
	zeroOut := strings.Join(statsLineTexts(renderFlowPanel(r.Window, r.Flow, 120, true, th, nil)), "\n")
	if strings.Contains(zeroOut, "closed (") || strings.Contains(zeroOut, "(+") || strings.Contains(zeroOut, "(-") {
		t.Fatalf("zero previous value should omit delta:\n%s", zeroOut)
	}

	// 12w Activity heatmap: renders at 80 cols (>=70), drops cleanly at 60 cols.
	w12, err := stats.NewWindow(now, 12*7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	daily12 := make([]int, 84)
	for i := range daily12 {
		daily12[i] = (i * 3) % 5 // covers 0, 1, 2, 3, 4 -> all 5 glyphs · ░ ▒ ▓ █
	}
	act12 := stats.ActivityPanel{
		Status: stats.StatusOK,
		Repos: []stats.RepoStats{{
			Name:     "app",
			Branch:   "main",
			Commits:  []int{12, 14, 16, 15, 18, 13, 17, 19, 14, 16, 15, 20},
			Added:    []int{300, 320, 410, 390, 480, 290, 420, 510, 350, 400, 380, 520},
			Removed:  []int{120, 140, 180, 160, 210, 110, 190, 230, 150, 170, 160, 240},
			Daily:    daily12,
			Previous: &stats.ActivityPrevious{Commits: 165},
		}},
	}
	lines12Narrow := statsLineTexts(renderActivityPanel(w12, act12, 60, false, th, nil))
	out12Narrow := strings.Join(lines12Narrow, "\n")
	if strings.Contains(out12Narrow, "Less  · ░ ▒ ▓ █  More") {
		t.Fatalf("12w heatmap must drop at 60 cols:\n%s", out12Narrow)
	}
	lines12 := statsLineTexts(renderActivityPanel(w12, act12, 80, false, th, nil))
	for i, line := range lines12 {
		if ansi.Strip(line) != line {
			t.Fatalf("NO_COLOR 12w line %d contains ANSI: %q", i, line)
		}
		if w := ansi.StringWidth(line); w > 80 {
			t.Fatalf("12w line %d exceeds 80 cols (%d): %q", i, w, line)
		}
	}
	out12 := strings.Join(lines12, "\n") + "\n"
	for _, want := range []string{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun", "·", "░", "▒", "▓", "█", "(+15%)"} {
		if !strings.Contains(out12, want) {
			t.Fatalf("12w heatmap missing %q:\n%s", want, out12)
		}
	}
	golden(t, "stats-heatmap-12w-80", out12)

	// 1y Activity heatmap + 4w buckets: renders at 120 cols (>=100), drops cleanly at 80 cols.
	w1y, err := stats.NewWindow(now, 364*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	daily1y := make([]int, 364)
	for i := range daily1y {
		daily1y[i] = (i * 7) % 5
	}
	act1y := stats.ActivityPanel{
		Status: stats.StatusOK,
		Repos: []stats.RepoStats{{
			Name:    "app",
			Branch:  "main",
			Commits: []int{42, 48, 51, 39, 44, 53, 47, 50, 45, 49, 52, 46, 55},
			Added:   []int{1200, 1400, 1500, 1100, 1300, 1600, 1400, 1500, 1350, 1450, 1550, 1380, 1650},
			Removed: []int{500, 600, 650, 450, 550, 700, 600, 620, 580, 610, 670, 590, 720},
			Daily:   daily1y,
		}},
	}
	lines1yNarrow := statsLineTexts(renderActivityPanel(w1y, act1y, 80, false, th, nil))
	out1yNarrow := strings.Join(lines1yNarrow, "\n")
	if strings.Contains(out1yNarrow, "Less  · ░ ▒ ▓ █  More") {
		t.Fatalf("1y heatmap must drop at 80 cols:\n%s", out1yNarrow)
	}
	lines1y := statsLineTexts(renderActivityPanel(w1y, act1y, 120, true, th, nil))
	for i, line := range lines1y {
		if ansi.Strip(line) != line {
			t.Fatalf("NO_COLOR 1y line %d contains ANSI: %q", i, line)
		}
		if w := ansi.StringWidth(line); w > 120 {
			t.Fatalf("1y line %d exceeds 120 cols (%d): %q", i, w, line)
		}
	}
	out1y := strings.Join(lines1y, "\n") + "\n"
	for _, want := range []string{"4w to", "Mon", "Sun", "·", "░", "▒", "▓", "█"} {
		if !strings.Contains(out1y, want) {
			t.Fatalf("1y activity missing %q:\n%s", want, out1y)
		}
	}
	golden(t, "stats-heatmap-1y-120", out1y)
}

func sendStatsKey(m Model, keys ...string) Model {
	for _, s := range keys {
		switch s {
		case "enter":
			next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			m = next.(Model)
		case "backspace":
			next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
			m = next.(Model)
		case "space":
			next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeySpace})
			m = next.(Model)
		default:
			m = send(m, s)
		}
	}
	return m
}

func newStatsTestModel(t *testing.T, r stats.Report, queryText string, width, height int, noColor, highContrast bool) Model {
	t.Helper()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	worker := engine.NewStatsWorkerWithPanels(context.Background(), project.Config{}, func() time.Time { return now }, engine.StatsPanels{
		Flow:     func(context.Context) (stats.FlowPanel, error) { return r.Flow, nil },
		Reviews:  func(context.Context) (stats.ReviewsPanel, error) { return r.Reviews, nil },
		Activity: func(context.Context) (stats.ActivityPanel, error) { return r.Activity, nil },
		Agents:   func(context.Context) (stats.AgentsPanel, error) { return r.Agents, nil },
	})
	t.Cleanup(worker.Close)
	m := New(Options{
		Context:      context.Background(),
		Stats:        worker,
		NoColor:      noColor,
		HighContrast: highContrast,
		Views: []project.SavedView{{
			ID:         "user:Stats",
			ViewConfig: project.ViewConfig{Name: "Stats", Query: queryText, Layout: "stats", Since: "4w"},
		}},
		View: "Stats",
	})
	m.width, m.height = width, height
	m.snapshot = &engine.Snapshot{Generation: 1}
	m.requestStats()
	return waitStatsResult(t, m, worker)
}

// Catches panel-header jump (]/[), fold/unfold (za/zM/zR/enter on header),
// vim count cursor moves, and cursor indicator rendering in stats layout.
func TestStatsNavigationAndFolding(t *testing.T) {
	t.Parallel()
	r := fullMockupReport()
	m := newStatsTestModel(t, r, "assignee:me is:open", 120, 24, true, false)

	// Collect expected panel header labels in order.
	var headers []string
	for _, l := range m.statsLines {
		if l.header {
			headers = append(headers, ansi.Strip(l.text))
		}
	}
	if len(headers) != 4 {
		t.Fatalf("panel header count = %d, want 4", len(headers))
	}

	// ] steps through Flow -> Reviews -> Activity -> Agents.
	if m.statsCursor != 0 || !strings.Contains(m.statsLines[m.statsCursor].text, "Flow") {
		t.Fatalf("initial cursor=%d line=%q, want Flow header", m.statsCursor, m.statsLines[m.statsCursor].text)
	}
	for _, want := range []string{"Reviews", "Activity", "Agents", "Agents"} {
		m = send(m, "]")
		got := ansi.Strip(m.statsLines[m.statsCursor].text)
		if !m.statsLines[m.statsCursor].header || !strings.Contains(got, want) {
			t.Fatalf("after ] cursor=%d header=%v line=%q, want %s", m.statsCursor, m.statsLines[m.statsCursor].header, got, want)
		}
	}
	// [ steps back Agents -> Activity -> Reviews -> Flow.
	for _, want := range []string{"Activity", "Reviews", "Flow", "Flow"} {
		m = send(m, "[")
		got := ansi.Strip(m.statsLines[m.statsCursor].text)
		if !m.statsLines[m.statsCursor].header || !strings.Contains(got, want) {
			t.Fatalf("after [ cursor=%d header=%v line=%q, want %s", m.statsCursor, m.statsLines[m.statsCursor].header, got, want)
		}
	}

	// Vim count motion: 3j moves down 3 rows, 2k moves up 2 rows, and focused row carries ▌.
	m = send(m, "3")
	m = send(m, "j")
	if m.statsCursor != 3 {
		t.Fatalf("after 3j cursor = %d, want 3", m.statsCursor)
	}
	view := m.View().Content
	if !strings.Contains(view, "▌") {
		t.Fatalf("stats view missing ▌ cursor indicator:\n%s", view)
	}
	m = send(m, "2")
	m = send(m, "k")
	if m.statsCursor != 1 {
		t.Fatalf("after 2k cursor = %d, want 1", m.statsCursor)
	}

	// za on a Flow body row folds Flow, moves cursor to Flow header, keeps summary visible.
	fullLen := len(m.statsLines)
	m = send(m, "z")
	m = send(m, "a")
	if len(m.statsLines) >= fullLen {
		t.Fatalf("za did not fold Flow panel (lines %d -> %d)", fullLen, len(m.statsLines))
	}
	if m.statsCursor != 0 || !m.statsLines[0].header {
		t.Fatalf("za did not move cursor to Flow header: cursor=%d", m.statsCursor)
	}
	flowHead := ansi.Strip(m.statsLines[0].text)
	if !strings.Contains(flowHead, "▸") || !strings.Contains(flowHead, "31 open · 58 closed") {
		t.Fatalf("folded Flow header missing ▸ or summary: %q", flowHead)
	}
	// enter on folded header unfolds it.
	m = sendStatsKey(m, "enter")
	if len(m.statsLines) != fullLen {
		t.Fatalf("enter on folded header did not restore lines (%d != %d)", len(m.statsLines), fullLen)
	}

	// zM folds all panels to their header lines while keeping summaries and statuses visible.
	m = send(m, "z")
	m = send(m, "M")
	bodyView := strings.Join(m.statsPane(120, 20), "\n")
	for _, want := range []string{
		"▸ Flow · assignee:me",
		"31 open · 58 closed",
		"▸ Reviews · github acme/app",
		"partial · read 120 of 340",
		"▸ Activity · main",
		"186 commits",
		"▸ Agents · this host (studio)",
		"58 closed · 9 unknown",
	} {
		if !strings.Contains(bodyView, want) {
			t.Fatalf("zM view missing %q:\n%s", want, bodyView)
		}
	}
	if strings.Contains(bodyView, "Age of open") || strings.Contains(bodyView, "Sessions per item") {
		t.Fatalf("zM left panel bodies visible:\n%s", bodyView)
	}

	// zR expands all panels.
	m = send(m, "z")
	m = send(m, "R")
	if len(m.statsLines) != fullLen {
		t.Fatalf("zR lines = %d, want %d", len(m.statsLines), fullLen)
	}
}

// Catches drill-down query construction, non-drillable row safety, edit-key
// blocking, and exact backspace restoration of stats state.
func TestStatsDrillDownAndReturn(t *testing.T) {
	t.Parallel()
	r := fullMockupReport()
	r.Flow.Query = "" // Unfiltered so Assignees table renders too.
	r.Flow.PastP85Refs = []string{"tasks:BL-4", "tasks:BL-9"}
	m := newStatsTestModel(t, r, "is:open", 120, 24, true, false)

	// Every drillQuery emitted across the entire report must parse validly.
	for i, line := range m.statsLines {
		if line.drillQuery == "" {
			continue
		}
		if _, err := query.Parse(line.drillQuery, query.Options{}); err != nil {
			t.Fatalf("line %d (%q) emitted invalid drillQuery %q: %v", i, ansi.Strip(line.text), line.drillQuery, err)
		}
	}

	// Cycle window to 12w and fold Agents so backspace restoration is verified for both.
	m = send(m, "=")
	if m.statsSince() != "12w" {
		t.Fatalf("since = %q, want 12w", m.statsSince())
	}
	// Apply the cached/new report directly for deterministic testing of 12w state.
	m.statsReport = &r
	m.statsFolded = map[string]bool{"agents": true}
	m.rerenderStats()

	findRow := func(substr string) int {
		t.Helper()
		for i, line := range m.statsLines {
			if strings.Contains(ansi.Strip(line.text), substr) {
				return i
			}
		}
		t.Fatalf("row containing %q not found", substr)
		return -1
	}

	cases := []struct {
		rowSubstr string
		wantQuery string
	}{
		{"To Do", "status:todo is:open"},
		{"Past p85", `id:"tasks:BL-4","tasks:BL-9"`},
		{"Readiness", "is:open is:blocked"},
		{"alice", "assignee:alice"},
		{"bob  me", "assignee:me"},
		{"unassigned", "assignee:none"},
		{"Unreviewed", "change:open has:pr review:requested"},
		{"Open PRs", "change:open has:pr checks:failing"},
	}

	for _, tc := range cases {
		idx := findRow(tc.rowSubstr)
		m.statsCursor = idx
		m.keepStatsCursorVisible()
		wantCursor, wantScroll := m.statsCursor, m.statsScroll

		m = sendStatsKey(m, "enter")
		if m.isStats() {
			t.Fatalf("enter on %q did not leave stats layout (notice=%q)", tc.rowSubstr, m.notice)
		}
		if m.views[m.view].Config.Layout != "list" {
			t.Fatalf("enter on %q layout = %q, want list", tc.rowSubstr, m.views[m.view].Config.Layout)
		}
		if m.query != tc.wantQuery {
			t.Fatalf("enter on %q query = %q, want %q", tc.rowSubstr, m.query, tc.wantQuery)
		}
		if _, err := query.Parse(m.query, query.Options{}); err != nil {
			t.Fatalf("enter on %q produced invalid query %q: %v", tc.rowSubstr, m.query, err)
		}

		// backspace restores stats layout, prior query, window, cursor, scroll, and folds.
		m = sendStatsKey(m, "backspace")
		if !m.isStats() {
			t.Fatalf("backspace after %q did not restore stats layout", tc.rowSubstr)
		}
		if m.query != "is:open" {
			t.Fatalf("backspace query = %q, want is:open", m.query)
		}
		if m.statsSince() != "12w" {
			t.Fatalf("backspace since = %q, want 12w", m.statsSince())
		}
		if m.statsCursor != wantCursor || m.statsScroll != wantScroll {
			t.Fatalf("backspace cursor/scroll = %d/%d, want %d/%d", m.statsCursor, m.statsScroll, wantCursor, wantScroll)
		}
		if !m.statsFolded["agents"] {
			t.Fatal("backspace did not restore folded panels")
		}
	}

	// Flow applied query is preserved on Flow drill-downs (and Past p85 falls back to category:active without refs).
	rBase := fullMockupReport()
	rBase.Flow.Query = "label:tui"
	rBase.Flow.PastP85Refs = nil
	mBase := newStatsTestModel(t, rBase, "label:tui is:open", 120, 24, true, false)
	for i, line := range mBase.statsLines {
		plain := ansi.Strip(line.text)
		switch {
		case strings.Contains(plain, "To Do"):
			if line.drillQuery != "label:tui status:todo is:open" {
				t.Errorf("line %d To Do drill = %q, want %q", i, line.drillQuery, "label:tui status:todo is:open")
			}
		case strings.Contains(plain, "Past p85"):
			if line.drillQuery != "label:tui category:active" {
				t.Errorf("line %d Past p85 fallback drill = %q, want %q", i, line.drillQuery, "label:tui category:active")
			}
		case strings.Contains(plain, "Readiness"):
			if line.drillQuery != "label:tui is:open is:blocked" {
				t.Errorf("line %d Readiness drill = %q, want %q", i, line.drillQuery, "label:tui is:open is:blocked")
			}
		}
	}

	// Non-drillable rows stay in stats layout and show standard disabled hint.
	nonDrillIdx := findRow("Lead time")
	m.statsCursor = nonDrillIdx
	m.notice = ""
	m = sendStatsKey(m, "enter")
	if !m.isStats() {
		t.Fatal("enter on non-drillable Lead time row left stats layout")
	}
	if !strings.HasPrefix(m.notice, "Disabled: ") {
		t.Fatalf("enter on non-drillable row notice = %q, want Disabled: ...", m.notice)
	}

	// Item-edit keys stay disabled in stats layout.
	for _, key := range []string{"s", "p", "e", "E", "D", "S", "a", "A", "#", "C", "space"} {
		m.notice = ""
		m = sendStatsKey(m, key)
		if !strings.HasPrefix(m.notice, "Disabled: ") {
			t.Fatalf("item-edit key %q in stats layout notice = %q, want Disabled: ...", key, m.notice)
		}
	}
}

// Catches cursor and folded-panel rendering regressions at 80 columns under
// NO_COLOR and --high-contrast.
func TestStatsNavigationGolden80(t *testing.T) {
	t.Parallel()
	r := fullMockupReport()

	mNoColor := newStatsTestModel(t, r, "assignee:me is:open", 80, 24, true, false)
	mHighContrast := newStatsTestModel(t, r, "assignee:me is:open", 80, 24, false, true)

	// Focus the To Do drillable row (index 4).
	todoIdx := -1
	for i, l := range mNoColor.statsLines {
		if strings.Contains(ansi.Strip(l.text), "To Do") {
			todoIdx = i
			break
		}
	}
	if todoIdx < 0 {
		t.Fatal("To Do row not found")
	}
	mNoColor.statsCursor = todoIdx
	mHighContrast.statsCursor = todoIdx

	focusedNC := mNoColor.statsPane(80, 12)
	focusedHC := mHighContrast.statsPane(80, 12)
	for i := range focusedNC {
		if ansi.Strip(focusedNC[i]) != focusedNC[i] {
			t.Fatalf("NO_COLOR focused line %d contains ANSI escapes: %q", i, focusedNC[i])
		}
		if w := ansi.StringWidth(focusedNC[i]); w > 80 {
			t.Fatalf("NO_COLOR focused line %d width = %d > 80", i, w)
		}
		if w := ansi.StringWidth(focusedHC[i]); w > 80 {
			t.Fatalf("high-contrast focused line %d width = %d > 80", i, w)
		}
		if ansi.Strip(focusedHC[i]) != focusedNC[i] {
			t.Fatalf("high-contrast plain text diverged on line %d:\n got: %q\nwant: %q", i, ansi.Strip(focusedHC[i]), focusedNC[i])
		}
	}
	if !strings.Contains(focusedHC[todoIdx], "\x1b[7m") {
		t.Fatalf("high-contrast focused row missing reverse video:\n%q", focusedHC[todoIdx])
	}

	// Fold all panels (zM) and check 80-col rendering under both NO_COLOR and --high-contrast.
	mNoColor = send(mNoColor, "z")
	mNoColor = send(mNoColor, "M")
	mHighContrast = send(mHighContrast, "z")
	mHighContrast = send(mHighContrast, "M")

	foldedNC := mNoColor.statsPane(80, 8)
	foldedHC := mHighContrast.statsPane(80, 8)
	for i := range foldedNC {
		if ansi.Strip(foldedNC[i]) != foldedNC[i] {
			t.Fatalf("NO_COLOR folded line %d contains ANSI escapes: %q", i, foldedNC[i])
		}
		if w := ansi.StringWidth(foldedNC[i]); w > 80 {
			t.Fatalf("NO_COLOR folded line %d width = %d > 80", i, w)
		}
		if w := ansi.StringWidth(foldedHC[i]); w > 80 {
			t.Fatalf("high-contrast folded line %d width = %d > 80", i, w)
		}
		if ansi.Strip(foldedHC[i]) != foldedNC[i] {
			t.Fatalf("high-contrast folded plain text diverged on line %d:\n got: %q\nwant: %q", i, ansi.Strip(foldedHC[i]), foldedNC[i])
		}
	}

	out := strings.Join(focusedNC, "\n") + "\n---\n" + strings.Join(foldedNC, "\n") + "\n"
	golden(t, "stats-nav-80-no-color", out)
}
