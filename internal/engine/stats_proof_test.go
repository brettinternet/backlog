package engine

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/changes"
	"github.com/brettinternet/backlog/internal/git"
	"github.com/brettinternet/backlog/internal/hooks"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/query"
	"github.com/brettinternet/backlog/internal/stats"
	"github.com/brettinternet/backlog/internal/testkit"
)

func runProofGit(t *testing.T, dir string, at time.Time, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	env := append(os.Environ(),
		"GIT_AUTHOR_NAME=Tester",
		"GIT_AUTHOR_EMAIL=tester@example.com",
		"GIT_COMMITTER_NAME=Tester",
		"GIT_COMMITTER_EMAIL=tester@example.com",
	)
	if !at.IsZero() {
		ts := at.UTC().Format(time.RFC3339)
		env = append(env, "GIT_AUTHOR_DATE="+ts, "GIT_COMMITTER_DATE="+ts)
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// Catches regressions in cached Flow proof state derivation: starting Git
// during aggregation, delaying the first report while proof state loads,
// re-deriving on an unchanged HEAD and item version, or failing to invalidate
// when item version or HEAD changes.
func TestStatsProofInput(t *testing.T) {
	testkit.Isolate(t)

	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	t0 := now.Add(-5 * day)
	t1 := now.Add(-4 * day)
	t2 := now.Add(-2 * day)

	root := t.TempDir()
	runProofGit(t, root, time.Time{}, "init", "-b", "main")
	if err := os.MkdirAll(filepath.Join(root, "items"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfgYAML := "version: 1\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\n" +
		"statuses: [{key: todo, name: To Do, category: todo}, {key: active, name: In Progress, category: active}, {key: done, name: Done, category: done}]\n"
	if err := os.WriteFile(filepath.Join(root, "backlog.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "code.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runProofGit(t, root, t0, "add", "-A")
	runProofGit(t, root, t0, "commit", "-m", "initial")

	// Branch bl-1-feat at C1 (current).
	runProofGit(t, root, t1, "checkout", "-b", "bl-1-feat")
	if err := os.WriteFile(filepath.Join(root, "code.go"), []byte("package main\n// feat 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runProofGit(t, root, t1, "add", "code.go")
	runProofGit(t, root, t1, "commit", "-m", "BL-1 feat")
	c1 := runProofGit(t, root, t1, "rev-parse", "HEAD")

	// Branch bl-2-stale: C2a then C2b modifying code.go; BL-2 stamps C2a so
	// the bl proof deriver must run Git to determine C2a is stale.
	runProofGit(t, root, t1, "checkout", "main")
	runProofGit(t, root, t1, "checkout", "-b", "bl-2-stale")
	if err := os.WriteFile(filepath.Join(root, "code.go"), []byte("package main\n// stale v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runProofGit(t, root, t1, "add", "code.go")
	runProofGit(t, root, t1, "commit", "-m", "BL-2 v1")
	c2a := runProofGit(t, root, t1, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(root, "code.go"), []byte("package main\n// stale v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runProofGit(t, root, t2, "add", "code.go")
	runProofGit(t, root, t2, "commit", "-m", "BL-2 v2")
	c2b := runProofGit(t, root, t2, "rev-parse", "HEAD")

	runProofGit(t, root, t2, "checkout", "main")

	writeItem := func(id, evidence string) {
		body := fmt.Sprintf("---\nid: %s\ntitle: %s\nstatus: done\ncreated: %s\nupdated: %s\n---\n\n## Acceptance Criteria\n\n- [x] Verified\n  Evidence: %s\n",
			id, id, t0.Format(time.RFC3339), t2.Format(time.RFC3339), evidence)
		if err := os.WriteFile(filepath.Join(root, "items", id+".md"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeItem("BL-1", fmt.Sprintf("ran %s: go test ./...", c1[:12]))
	writeItem("BL-2", fmt.Sprintf("ran %s: go test ./...", c2a[:12]))
	writeItem("BL-3", fmt.Sprintf("ran %s: go test ./...", c1[:12])) // no linked change
	runProofGit(t, root, t2, "add", "items/")
	runProofGit(t, root, t2, "commit", "-m", "close items")

	paths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := project.Resolve(paths, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Paths.CacheDir = t.TempDir()

	// Warm timelines first so the StatsWorker test isolates proof loading.
	_ = loadProjectTimelines(context.Background(), cfg, timelineOptions{now: now})

	// Preload projection changes once.
	localChanges := changes.LoadLocal(context.Background(), changes.Options{
		Discovery: cfg.Discovery,
		CacheDir:  cfg.Paths.CacheDir,
		StateDir:  cfg.Paths.StateDir,
		Trailer:   cfg.History.CommitTrailer,
		Git:       cfg.Changes.Git,
	}, changes.Data{})
	projState := &changes.State{Projects: map[string]changes.Data{cfg.Project.ID: localChanges}}

	loadSnap := func() *Snapshot {
		reads, loadErr := LoadReads(context.Background(), cfg, false, "")
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		recs := make(map[model.Ref]*record, len(reads.Query.Items))
		for i := range reads.Query.Items {
			it := reads.Query.Items[i]
			recs[it.Ref] = &record{item: &it}
		}
		return &Snapshot{Generation: 1, records: recs}
	}

	var gitMu sync.Mutex
	var gitCalls [][]string
	allowProof := make(chan struct{})
	recordGit := func(ctx context.Context, dir string, args ...string) ([]byte, error) {
		select {
		case <-allowProof:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		gitMu.Lock()
		gitCalls = append(gitCalls, slices.Clone(args))
		gitMu.Unlock()
		return git.Run(ctx, dir, args...)
	}
	resetGit := func() {
		gitMu.Lock()
		gitCalls = nil
		gitMu.Unlock()
	}
	countGit := func() int {
		gitMu.Lock()
		defer gitMu.Unlock()
		return len(gitCalls)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	worker := NewStatsWorkerWithPanels(ctx, cfg, func() time.Time { return now }, StatsPanels{
		Reviews:  func(context.Context) (stats.ReviewsPanel, error) { return stats.UnavailableReviews("test"), nil },
		Activity: func(context.Context) (stats.ActivityPanel, error) { return stats.UnavailableActivity("test"), nil },
		Agents:   func(context.Context) (stats.AgentsPanel, error) { return stats.UnavailableAgents("test"), nil },
	})
	worker.proofOpts.gitRun = recordGit
	defer worker.Close()

	snap := loadSnap()
	reqID := worker.Request(snap, StatsQuery{Since: "4w", Changes: projState})

	// 1. While proof state loads with warm timelines, first report arrives
	// immediately with Flow panel status ok and only proved partial.
	var first StatsResult
	select {
	case first = <-worker.Results():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for immediate partial stats report")
	}
	if first.Error != nil || first.Request != reqID {
		t.Fatalf("unexpected first result: %+v", first)
	}
	if first.Report.Flow.Status != stats.StatusOK || first.Report.Flow.Reason != "" {
		t.Fatalf("loading flow status/reason = %q/%q, want ok/empty", first.Report.Flow.Status, first.Report.Flow.Reason)
	}
	if first.Report.Flow.Proof == nil {
		t.Fatal("expected Flow.Proof on immediate report")
	}
	if first.Report.Flow.Proof.Proved.Status != stats.StatusPartial || first.Report.Flow.Proof.Proved.Reason != StatsProofLoadingReason {
		t.Fatalf("loading proved status/reason = %q/%q, want partial/%q",
			first.Report.Flow.Proof.Proved.Status, first.Report.Flow.Proof.Proved.Reason, StatsProofLoadingReason)
	}
	if !slices.Equal(first.Report.Flow.Proof.Observed.Ran, []int{0, 0, 0, 3}) {
		t.Fatalf("immediate observed.ran = %v, want [0 0 0 3]", first.Report.Flow.Proof.Observed.Ran)
	}

	// 2. Unblock proof derivation and wait for complete report.
	close(allowProof)
	var second StatsResult
	select {
	case second = <-worker.Results():
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for derived proof stats report")
	}
	if second.Error != nil || second.Report.Flow.Proof == nil {
		t.Fatalf("unexpected second result: %+v", second)
	}
	prv := second.Report.Flow.Proof.Proved
	if prv.Status != stats.StatusOK || prv.Reason != "" {
		t.Fatalf("derived proved status/reason = %q/%q, want ok/empty", prv.Status, prv.Reason)
	}
	// BL-1 current (1), BL-2 stale/unproved (0), BL-3 no linked change (unknown).
	if !slices.Equal(prv.Current, []int{0, 0, 0, 1}) || !slices.Equal(prv.Of, []int{0, 0, 0, 2}) || !slices.Equal(prv.Unknown, []int{0, 0, 0, 1}) {
		t.Fatalf("derived proved = current:%v of:%v unknown:%v, want [0 0 0 1]/[0 0 0 2]/[0 0 0 1]", prv.Current, prv.Of, prv.Unknown)
	}
	if prv.Share == nil || *prv.Share != 0.5 {
		t.Fatalf("derived proved.share = %v, want 0.5", prv.Share)
	}
	if countGit() == 0 {
		t.Fatal("expected bl proof deriver to invoke Git for stale commit comparison on cold cache")
	}

	// 3. Aggregate over cached ProofInput starts no Git process.
	resetGit()
	w, err := stats.NewWindow(now, 4*7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	tls, _ := readCachedProjectTimelines(cfg)
	reads, err := LoadReads(context.Background(), cfg, false, "")
	if err != nil {
		t.Fatal(err)
	}
	criteriaSources := projectCriteriaSources(cfg, nil, reads.Query.Items)
	candidates := proofCandidates(reads.Query, query.Query{}, w, tls, criteriaSources)
	cachedProof, needs := readCachedProofInput(cfg, criteriaSources, candidates, nil)
	if needs {
		t.Fatal("expected disk proof cache hit at unchanged HEAD")
	}
	aggReport, err := ComputeStatsWithInputs(context.Background(), reads.Query, query.Query{}, w, now, stats.FlowInputs{
		Timelines: tls,
		Proof:     cachedProof,
	}, StatsPanels{})
	if err != nil {
		t.Fatal(err)
	}
	if countGit() != 0 {
		t.Fatalf("aggregate started %d Git processes, want 0", countGit())
	}
	if aggReport.Flow.Proof == nil || !slices.Equal(aggReport.Flow.Proof.Proved.Current, []int{0, 0, 0, 1}) {
		t.Fatalf("unexpected aggregate proof: %+v", aggReport.Flow.Proof)
	}

	// 4. Re-request on unchanged HEAD re-derives nothing (0 Git calls).
	resetGit()
	worker.Request(snap, StatsQuery{Since: "4w", Changes: projState})
	select {
	case res := <-worker.Results():
		if res.Error != nil || res.Report.Flow.Proof == nil || res.Report.Flow.Proof.Proved.Status != stats.StatusOK {
			t.Fatalf("unexpected warm result: %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for warm stats result")
	}
	if countGit() != 0 {
		t.Fatalf("unchanged HEAD re-derived with %d Git calls, want 0", countGit())
	}

	// 5. Updating BL-2's evidence (new item version) at unchanged HEAD re-derives BL-2 to current.
	writeItem("BL-2", fmt.Sprintf("ran %s: go test ./...", c2b[:12]))
	snapV2 := loadSnap()
	snapV2.Generation = 2
	worker.Request(snapV2, StatsQuery{Since: "4w", Changes: projState})
	var updated StatsResult
	deadline := time.After(5 * time.Second)
	for {
		select {
		case updated = <-worker.Results():
			if updated.Error != nil {
				t.Fatalf("updated error: %v", updated.Error)
			}
			if updated.Report.Flow.Proof != nil && updated.Report.Flow.Proof.Proved.Status == stats.StatusOK {
				goto doneV2
			}
		case <-deadline:
			t.Fatal("timed out waiting for re-derived proof after version change")
		}
	}
doneV2:
	if !slices.Equal(updated.Report.Flow.Proof.Proved.Current, []int{0, 0, 0, 2}) || !slices.Equal(updated.Report.Flow.Proof.Proved.Of, []int{0, 0, 0, 2}) {
		t.Fatalf("after version update proved = current:%v of:%v, want [0 0 0 2]/[0 0 0 2]",
			updated.Report.Flow.Proof.Proved.Current, updated.Report.Flow.Proof.Proved.Of)
	}
}

// Catches regressions in data.agents.independent reusing BL-244 cached proof
// state and D49 independent-session rules without starting Git or Worklease:
// reporting partial while proof state loads, updating once cached, preserving
// a single hooks.Log.VisitSince pass, and populating concurrency and humanWait
// in the same pass.
func TestAgentsIndependent(t *testing.T) {
	testkit.Isolate(t)

	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	t0 := now.Add(-5 * day)
	t1 := now.Add(-4 * day)
	t2 := now.Add(-2 * day)

	root := t.TempDir()
	runProofGit(t, root, time.Time{}, "init", "-b", "main")
	if err := os.MkdirAll(filepath.Join(root, "items"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfgYAML := "version: 1\n" +
		"sources: [{id: tasks, type: native, path: items, prefix: BL}]\n" +
		"statuses: [{key: todo, name: To Do, category: todo}, {key: active, name: In Progress, category: active}, {key: done, name: Done, category: done}]\n" +
		"coordination: {worklease: {}}\n"
	fakeBin := t.TempDir()
	sentinel := filepath.Join(fakeBin, "worklease-ran")
	fakeWL := filepath.Join(fakeBin, "worklease")
	if err := os.WriteFile(fakeWL, []byte("#!/bin/sh\ntouch "+sentinel+"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(root, "backlog.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "code.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runProofGit(t, root, t0, "add", "-A")
	runProofGit(t, root, t0, "commit", "-m", "initial")

	// Branch bl-1-feat at C1 (current).
	runProofGit(t, root, t1, "checkout", "-b", "bl-1-feat")
	if err := os.WriteFile(filepath.Join(root, "code.go"), []byte("package main\n// bl-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runProofGit(t, root, t1, "add", "code.go")
	runProofGit(t, root, t1, "commit", "-m", "BL-1 feat")
	c1 := runProofGit(t, root, t1, "rev-parse", "HEAD")

	// Branch bl-2-feat at C2 (current).
	runProofGit(t, root, t1, "checkout", "main")
	runProofGit(t, root, t1, "checkout", "-b", "bl-2-feat")
	if err := os.WriteFile(filepath.Join(root, "code.go"), []byte("package main\n// bl-2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runProofGit(t, root, t1, "add", "code.go")
	runProofGit(t, root, t1, "commit", "-m", "BL-2 feat")
	c2 := runProofGit(t, root, t1, "rev-parse", "HEAD")
	runProofGit(t, root, t2, "checkout", "main")

	ev1 := fmt.Sprintf("ran %s: go test ./...", c1[:12])
	ev2 := fmt.Sprintf("ran %s: go test ./...", c2[:12])
	writeItem := func(id, evidence string) {
		body := fmt.Sprintf("---\nid: %s\ntitle: %s\nstatus: done\ncreated: %s\nupdated: %s\n---\n\n## Acceptance Criteria\n\n- [x] Verified\n  Evidence: %s\n",
			id, id, t0.Format(time.RFC3339), t2.Format(time.RFC3339), evidence)
		if err := os.WriteFile(filepath.Join(root, "items", id+".md"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeItem("BL-1", ev1)
	writeItem("BL-2", ev2)
	runProofGit(t, root, t2, "add", "items/")
	runProofGit(t, root, t2, "commit", "-m", "close items")

	paths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := project.Resolve(paths, root, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Write event log entries:
	// - BL-1: impl-1 claims & finishes; distinct ver-1 writes current evidence -> independent.
	//   Also waits 2h on human-step readiness before becoming ready.
	// - BL-2: impl-2 claims, writes its own evidence, and finishes -> NOT independent.
	//   Overlaps with impl-1's claim so concurrency peak == 2.
	writeSyntheticEventLog(t, cfg.Paths.StateDir, cfg.Project.ID, []hooks.Event{
		{
			SchemaVersion: 1, Type: "item.readiness", Time: t1, Project: cfg.Project.ID, Source: "tasks", Ref: "tasks:BL-1",
			Changes: map[string]hooks.Change{"readiness": {From: "ready", To: "waiting", Reason: []Reason{{Code: "human-step"}}}},
		},
		{
			SchemaVersion: 1, Type: "item.readiness", Time: t1.Add(2 * time.Hour), Project: cfg.Project.ID, Source: "tasks", Ref: "tasks:BL-1",
			Changes: map[string]hooks.Change{"readiness": {From: "waiting", To: "ready", Reason: []Reason{{Code: "candidate"}}}},
		},
		{
			SchemaVersion: 1, Type: "claim.acquired", Time: t1.Add(3 * time.Hour), Project: cfg.Project.ID, Source: "tasks", Ref: "tasks:BL-1",
			Session: &hooks.Session{ID: "impl-1", Agent: "claude"},
		},
		{
			SchemaVersion: 1, Type: "claim.acquired", Time: t1.Add(3*time.Hour + 30*time.Minute), Project: cfg.Project.ID, Source: "tasks", Ref: "tasks:BL-2",
			Session: &hooks.Session{ID: "impl-2", Agent: "claude"},
		},
		{
			SchemaVersion: 1, Type: "item.updated", Time: t2.Add(-30 * time.Minute), Project: cfg.Project.ID, Source: "tasks", Ref: "tasks:BL-1",
			Session: &hooks.Session{ID: "ver-1", Agent: "codex"},
			Changes: map[string]hooks.Change{
				"criteria": {
					From: []model.Criterion{{Text: "Verified", Checked: false}},
					To:   []model.Criterion{{Text: "Verified", Checked: true, Evidence: ev1}},
				},
			},
		},
		{
			SchemaVersion: 1, Type: "item.updated", Time: t2, Project: cfg.Project.ID, Source: "tasks", Ref: "tasks:BL-1",
			Session: &hooks.Session{ID: "impl-1", Agent: "claude"},
			Changes: map[string]hooks.Change{"category": {From: "active", To: "done"}},
		},
		{
			SchemaVersion: 1, Type: "item.updated", Time: t2.Add(-20 * time.Minute), Project: cfg.Project.ID, Source: "tasks", Ref: "tasks:BL-2",
			Session: &hooks.Session{ID: "impl-2", Agent: "claude"},
			Changes: map[string]hooks.Change{
				"criteria": {
					From: []model.Criterion{{Text: "Verified", Checked: false}},
					To:   []model.Criterion{{Text: "Verified", Checked: true, Evidence: ev2}},
				},
			},
		},
		{
			SchemaVersion: 1, Type: "item.updated", Time: t2, Project: cfg.Project.ID, Source: "tasks", Ref: "tasks:BL-2",
			Session: &hooks.Session{ID: "impl-2", Agent: "claude"},
			Changes: map[string]hooks.Change{"category": {From: "active", To: "done"}},
		},
	})

	// Pre-warm timelines so only proof cache is cold on the first worker request.
	loadProjectTimelines(context.Background(), cfg, timelineOptions{now: now})

	o := changes.Options{
		Discovery: cfg.Discovery,
		CacheDir:  cfg.Paths.CacheDir,
		StateDir:  cfg.Paths.StateDir,
		Trailer:   cfg.History.CommitTrailer,
		Git:       cfg.Changes.Git,
	}
	localChanges := changes.LoadLocal(context.Background(), o, changes.Data{})
	projState := &changes.State{Projects: map[string]changes.Data{cfg.Project.ID: localChanges}}

	// Build snapshot without starting Worklease.
	loadCfg := cfg
	loadCfg.Coordination = project.CoordinationConfig{}
	reads, err := LoadReads(context.Background(), loadCfg, false, "")
	if err != nil {
		t.Fatal(err)
	}
	records := make(map[model.Ref]*record, len(reads.Query.Items))
	for i := range reads.Query.Items {
		item := reads.Query.Items[i]
		records[item.Ref] = &record{item: &item}
	}
	snap := &Snapshot{Generation: 1, records: records}

	var visits atomic.Int32
	agentsVisitHook = func() { visits.Add(1) }
	t.Cleanup(func() { agentsVisitHook = nil })

	worker := NewStatsWorkerWithPanels(context.Background(), cfg, func() time.Time { return now }, StatsPanels{
		Reviews:  func(context.Context) (stats.ReviewsPanel, error) { return stats.UnavailableReviews("test"), nil },
		Activity: func(context.Context) (stats.ActivityPanel, error) { return stats.UnavailableActivity("test"), nil },
	})
	t.Cleanup(worker.Close)

	// 1. Cold proof cache: first result returns immediately with Agents partial and no Independent.
	worker.Request(snap, StatsQuery{Since: "4w", Changes: projState})
	var first StatsResult
	select {
	case first = <-worker.Results():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial stats result")
	}
	if first.Error != nil {
		t.Fatalf("first error: %v", first.Error)
	}
	if first.Report.Agents.Status != stats.StatusPartial || !strings.Contains(first.Report.Agents.Reason, StatsProofLoadingReason) {
		t.Fatalf("initial agents = status=%q reason=%q, want partial %q", first.Report.Agents.Status, first.Report.Agents.Reason, StatsProofLoadingReason)
	}
	if first.Report.Agents.Independent != nil {
		t.Fatalf("initial agents must omit Independent while loading, got %+v", first.Report.Agents.Independent)
	}

	// 2. Async proof refresh completes: second result reports Independent = 1 of 2, Concurrency peak = 2, HumanWait = 2h.
	var second StatsResult
	select {
	case second = <-worker.Results():
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for refreshed stats result")
	}
	if second.Error != nil {
		t.Fatalf("second error: %v", second.Error)
	}
	a := second.Report.Agents
	if a.Status != stats.StatusOK {
		t.Fatalf("refreshed agents = status=%q reason=%q, want ok", a.Status, a.Reason)
	}
	if a.Independent == nil || a.Independent.Count != 1 || a.Independent.Of != 2 {
		t.Fatalf("independent = %+v, want 1 of 2", a.Independent)
	}
	if a.Concurrency == nil || a.Concurrency.Peak != 2 || a.Concurrency.N != 2 {
		t.Fatalf("concurrency = %+v, want peak=2 n=2", a.Concurrency)
	}
	if a.HumanWait == nil || a.HumanWait.N != 1 || *a.HumanWait.P50 != 7200 {
		t.Fatalf("humanWait = %+v, want n=1 p50=7200", a.HumanWait)
	}

	// 3. LoadStats (CLI/MCP) makes exactly one event log pass and starts no Worklease.
	visits.Store(0)
	report, _, err := LoadStats(context.Background(), cfg, "", "4w", now)
	if err != nil {
		t.Fatalf("LoadStats: %v", err)
	}
	if visits.Load() != 1 {
		t.Fatalf("LoadStats visited event log %d times, want 1", visits.Load())
	}
	if report.Agents.Independent == nil || report.Agents.Independent.Count != 1 || report.Agents.Independent.Of != 2 {
		t.Fatalf("LoadStats independent = %+v, want 1 of 2", report.Agents.Independent)
	}
	if report.Agents.Concurrency == nil || report.Agents.Concurrency.Peak != 2 {
		t.Fatalf("LoadStats concurrency = %+v, want peak=2", report.Agents.Concurrency)
	}
	if report.Agents.HumanWait == nil || report.Agents.HumanWait.N != 1 || *report.Agents.HumanWait.P50 != 7200 {
		t.Fatalf("LoadStats humanWait = %+v, want n=1 p50=7200", report.Agents.HumanWait)
	}
	if _, err := os.Stat(sentinel); err == nil {
		t.Fatal("worklease was executed during stats aggregation")
	}
}
