package engine

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/hooks"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/stats"
	"github.com/brettinternet/backlog/internal/testkit"
)

// Catches a newer stats request failing to cancel an older in-flight request or
// letting a stale result overwrite the latest one (design.md D14).
func TestStatsWorkerLatestWinsCancel(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	cfg := project.Config{
		Settings: project.Settings{
			Statuses: []project.StatusConfig{{Key: "todo", Name: "To Do", Category: "todo"}},
		},
	}
	snap := &Snapshot{
		Generation: 1,
		records: map[model.Ref]*record{
			{Source: "tasks", ID: "BL-1"}: {item: &model.Item{Ref: model.Ref{Source: "tasks", ID: "BL-1"}, Status: "todo", Category: model.Todo, Created: now.Add(-24 * time.Hour)}},
		},
	}

	started := make(chan struct{}, 1)
	cancelled := make(chan struct{}, 1)
	var calls atomic.Int32

	worker := NewStatsWorkerWithPanels(context.Background(), cfg, func() time.Time { return now }, StatsPanels{
		Flow: func(ctx context.Context) (stats.FlowPanel, error) {
			if calls.Add(1) == 1 {
				started <- struct{}{}
				<-ctx.Done()
				cancelled <- struct{}{}
				return stats.FlowPanel{}, ctx.Err()
			}
			return stats.FlowPanel{Status: stats.StatusOK, Query: "second", Open: &stats.FlowOpen{Count: 1}}, nil
		},
	})
	defer worker.Close()

	req1 := worker.Request(snap, StatsQuery{Query: "first", Since: "4w"})
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first request did not start")
	}

	req2 := worker.Request(snap, StatsQuery{Query: "second", Since: "12w"})
	if req2 <= req1 {
		t.Fatalf("serial did not advance: req1=%d req2=%d", req1, req2)
	}
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("first request was not cancelled by newer request")
	}

	select {
	case res := <-worker.Results():
		if res.Request != req2 {
			t.Fatalf("got stale request %d, want %d", res.Request, req2)
		}
		if res.Error != nil {
			t.Fatalf("unexpected error: %v", res.Error)
		}
		if res.Report.Flow.Query != "second" || res.Since != "12w" {
			t.Fatalf("unexpected result: %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second result")
	}
}

// Catches archived items leaking into the live Store snapshot or failing to be
// loaded on the stats worker when stats layout is active.
func TestStatsWorkerLoadsArchiveWithoutMutatingStore(t *testing.T) {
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
	userCfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(userCfg, []byte("me: {default: alice}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	openItem := "---\nid: BL-1\ntitle: Open mine\nstatus: todo\nassignees: [alice]\ncreated: 2026-12-20T12:00:00Z\nupdated: 2026-12-20T12:00:00Z\n---\n"
	closedItem := "---\nid: BL-2\ntitle: Closed mine\nstatus: done\nassignees: [alice]\ncreated: 2026-12-19T12:00:00Z\nupdated: 2026-12-20T12:00:00Z\n---\n"
	archivedItem := "---\nid: BL-3\ntitle: Archived mine\nstatus: done\nassignees: [alice]\ncreated: 2026-12-18T12:00:00Z\nupdated: 2026-12-19T12:00:00Z\n---\n"
	for path, body := range map[string]string{
		filepath.Join(root, "items", "BL-1.md"):            openItem,
		filepath.Join(root, "items", "BL-2.md"):            closedItem,
		filepath.Join(root, "items", "archive", "BL-3.md"): archivedItem,
	} {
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
	defer cancel()
	store, err := OpenProjectStore(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Wait for store initial load to complete.
	var snap *Snapshot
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
	// Live store snapshot must NOT contain archived BL-3.
	if _, ok := snap.records[model.Ref{Source: "tasks", ID: "BL-3"}]; ok {
		t.Fatal("archived item leaked into live Store snapshot")
	}

	// Verify loadArchivedForStats finds BL-3 without mutating snap.
	archived, err := loadArchivedForStats(ctx, cfg, "")
	if err != nil {
		t.Fatalf("loadArchivedForStats: %v", err)
	}
	if len(archived) != 1 || archived[0].Ref.ID != "BL-3" {
		t.Fatalf("loadArchivedForStats = %+v, want [BL-3]", archived)
	}

	// Run StatsWorker on Mine query ("assignee:me is:open group:status").
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	worker := NewStatsWorkerWithClock(ctx, cfg, func() time.Time { return now })
	defer worker.Close()

	reqID := worker.Request(snap, StatsQuery{Query: "assignee:me is:open group:status", Since: "4w"})
	select {
	case res := <-worker.Results():
		if res.Request != reqID || res.Error != nil {
			t.Fatalf("unexpected stats result: %+v", res)
		}
		if res.Report.Flow.Query != "assignee:me" {
			t.Fatalf("Flow.Query = %q, want %q", res.Report.Flow.Query, "assignee:me")
		}
		if res.Report.Flow.Open.Count != 1 {
			t.Fatalf("Open.Count = %d, want 1", res.Report.Flow.Open.Count)
		}
		// Both open BL-1 and closed BL-2 count in Created because is:open is dropped.
		createdTotal := 0
		for _, c := range res.Report.Flow.Created {
			createdTotal += c
		}
		if createdTotal != 2 {
			t.Fatalf("Created total = %d (buckets=%v), want 2 (includes closed BL-2, excludes archived BL-3 from Created)", createdTotal, res.Report.Flow.Created)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for stats worker")
	}

	// Store snapshot is still untouched.
	if _, ok := store.Current().records[model.Ref{Source: "tasks", ID: "BL-3"}]; ok {
		t.Fatal("archived item mutated live Store snapshot")
	}
}

// Catches StatsWorker reading the event log more than once per request or
// starting a Worklease process when computing the Agents panel on the worker.
func TestStatsWorkerAgentsReadsEventLogOnceOnWorkerNoWorklease(t *testing.T) {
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
	cfgYAML := "version: 1\nproject: {id: worker-agents}\ncoordination: {worklease: {}}\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\nstatuses:\n  - {key: active, name: In Progress, category: active}\n  - {key: done, name: Done, category: done}\n"
	if err := os.WriteFile(filepath.Join(root, "backlog.yaml"), []byte(cfgYAML), 0600); err != nil {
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
	writeSyntheticEventLog(t, cfg.Paths.StateDir, cfg.Project.ID, []hooks.Event{
		{Type: "claim.acquired", Time: now.Add(-2 * time.Hour), Ref: "tasks:BL-1", Session: &hooks.Session{ID: "s1", Agent: "pi"}},
		{Type: "item.updated", Time: now.Add(-1 * time.Hour), Ref: "tasks:BL-1", Session: &hooks.Session{ID: "s1", Agent: "pi"}, Changes: map[string]hooks.Change{"category": {From: "active", To: "done"}}},
	})

	snap := &Snapshot{
		Generation: 1,
		records: map[model.Ref]*record{
			{Source: "tasks", ID: "BL-1"}: {item: &model.Item{Ref: model.Ref{Source: "tasks", ID: "BL-1"}, Status: "done", Category: model.Done, Created: now.Add(-24 * time.Hour)}},
		},
	}

	var visits atomic.Int32
	agentsVisitHook = func() { visits.Add(1) }
	t.Cleanup(func() { agentsVisitHook = nil })

	worker := NewStatsWorkerWithClock(context.Background(), cfg, func() time.Time { return now })
	defer worker.Close()

	reqID := worker.Request(snap, StatsQuery{Query: "", Since: "4w"})
	select {
	case res := <-worker.Results():
		if res.Request != reqID || res.Error != nil {
			t.Fatalf("unexpected stats result: %+v", res)
		}
		if res.Report.Agents.Status != stats.StatusOK || res.Report.Agents.Closed != 1 || res.Report.Agents.Host == "" {
			t.Fatalf("unexpected Agents panel: %+v", res.Report.Agents)
		}
		if len(res.Report.Agents.Kinds) != 1 || res.Report.Agents.Kinds[0].Agent != "pi" || *res.Report.Agents.Kinds[0].ClaimToDone.P50 != 3600 {
			t.Fatalf("unexpected Agents kinds: %+v", res.Report.Agents.Kinds)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for stats worker")
	}

	if got := visits.Load(); got != 1 {
		t.Fatalf("event log visited %d times, want 1", got)
	}
	if _, err := os.Stat(sentinel); err == nil {
		t.Fatal("fake worklease was executed by StatsWorker")
	}
}

// Catches StatsWorker scoped to a single project inside a workspace failing to
// map workspace-aliased source names (e.g. alpha/tasks) back to local event
// refs (tasks:BL-1).
func TestStatsWorkerAgentsWorkspaceScopedProject(t *testing.T) {
	testkit.Isolate(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	makeProject := func(name string) string {
		root := filepath.Join(t.TempDir(), name)
		for _, dir := range []string{".git", "items"} {
			if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(root, ".git", "config"), []byte("[core]\n bare = false\n"), 0600); err != nil {
			t.Fatal(err)
		}
		cfgYAML := "version: 1\nproject: {id: " + name + "}\ncoordination: {worklease: {}}\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\nstatuses:\n  - {key: active, name: In Progress, category: active}\n  - {key: done, name: Done, category: done}\n"
		if err := os.WriteFile(filepath.Join(root, "backlog.yaml"), []byte(cfgYAML), 0600); err != nil {
			t.Fatal(err)
		}
		return root
	}
	pA := makeProject("alpha")
	pB := makeProject("beta")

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

	writeSyntheticEventLog(t, wsCfg.Paths.StateDir, "alpha", []hooks.Event{
		{Type: "claim.acquired", Time: now.Add(-2 * time.Hour), Ref: "tasks:BL-1", Session: &hooks.Session{ID: "s1", Agent: "claude"}},
		{Type: "item.updated", Time: now.Add(-1 * time.Hour), Ref: "tasks:BL-1", Session: &hooks.Session{ID: "s1", Agent: "claude"}, Changes: map[string]hooks.Change{"category": {From: "active", To: "done"}}},
	})

	// Workspace snapshot uses aliased source "alpha/tasks".
	aliasedRef := model.Ref{Source: "alpha/tasks", ID: "BL-1"}
	snap := &Snapshot{
		Generation: 1,
		records: map[model.Ref]*record{
			aliasedRef: {item: &model.Item{Ref: aliasedRef, Project: "alpha", Status: "done", Category: model.Done, Created: now.Add(-24 * time.Hour)}},
		},
	}

	worker := NewStatsWorkerWithClock(context.Background(), wsCfg, func() time.Time { return now })
	defer worker.Close()

	reqID := worker.Request(snap, StatsQuery{Project: "alpha", Query: "", Since: "4w"})
	select {
	case res := <-worker.Results():
		if res.Request != reqID || res.Error != nil {
			t.Fatalf("unexpected stats result: %+v", res)
		}
		if res.Report.Agents.Status != stats.StatusOK || res.Report.Agents.Closed != 1 {
			t.Fatalf("scoped workspace Agents = %+v, want status=ok closed=1", res.Report.Agents)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for stats worker")
	}
}
