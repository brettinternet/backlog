package engine

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/query"
	"github.com/brettinternet/backlog/internal/stats"
)

// statsFixtureSnapshot constructs n items matching the BL-12 fixture
// distribution (internal/fixtures/fixtures.go) with created timestamps and
// status timelines spread across a 12-week window so bucketing, time-in-status,
// and percentile sorting run at full size.
func statsFixtureSnapshot(n int, now time.Time) (query.Snapshot, stats.FlowInputs) {
	rng := rand.New(rand.NewPCG(1, 1^0x9e3779b97f4a7c15))
	titles := []string{"Improve task selection", "修正依存関係", "Ship 🚀 dashboard", "Cafe\u0301 rendering"}
	statuses := []string{"backlog", "todo", "todo", "todo", "active", "done", "canceled"}
	categories := map[string]model.StatusCategory{
		"backlog":  model.Backlog,
		"todo":     model.Todo,
		"active":   model.Active,
		"done":     model.Done,
		"canceled": model.Canceled,
	}
	priorities := []model.Priority{"", model.Low, model.Medium, model.High, model.Urgent}
	labels := []string{"backend", "ui", "perf", "bug"}
	assignees := []string{"alice", "bob", "chen"}

	items := make([]model.Item, n)
	transitions := make(map[string][]stats.StatusTransition, n)
	proofItems := make(map[model.Ref]stats.ItemProofStatus, n/3)
	spanSeconds := int64(90 * 24 * 3600)
	for i := range items {
		num := i + 1
		id := fmt.Sprintf("BL-%d", num)
		ref := model.Ref{Source: "tasks", ID: id}
		st := statuses[rng.IntN(len(statuses))]
		created := now.Add(-time.Duration(rng.Int64N(spanSeconds)) * time.Second)
		updated := created
		var criteria, dod []model.Criterion
		switch st {
		case "active":
			started := created.Add(time.Duration(rng.Int64N(5*24*3600)+3600) * time.Second)
			if started.After(now) {
				started = now
			}
			updated = started
			transitions[id] = []stats.StatusTransition{
				{Time: created, Status: "todo"},
				{Time: started, Status: "active"},
			}
		case "done", "canceled":
			started := created.Add(time.Duration(rng.Int64N(4*24*3600)+3600) * time.Second)
			closed := started.Add(time.Duration(rng.Int64N(4*24*3600)+3600) * time.Second)
			if closed.After(now) {
				closed = now
				if started.After(closed) {
					started = created
				}
			}
			updated = closed
			if num%10 == 0 {
				// 10% closed without an observed active status (unknown cycle time).
				transitions[id] = []stats.StatusTransition{
					{Time: created, Status: "todo"},
					{Time: closed, Status: st},
				}
			} else {
				transitions[id] = []stats.StatusTransition{
					{Time: created, Status: "todo"},
					{Time: started, Status: "active"},
					{Time: closed, Status: st},
				}
			}
			criteria = []model.Criterion{
				{Text: "Unit tests pass", Checked: true, Evidence: "ran 3ff4dea0c1b2: go test ./..."},
				{Text: "Docs updated", Checked: true, Evidence: "claimed 3ff4dea0c1b2: updated docs"},
			}
			dod = []model.Criterion{
				{Text: "task ci passes", Checked: true, Evidence: "ran 3ff4dea0c1b2: task ci"},
			}
			switch num % 5 {
			case 0:
				proofItems[ref] = stats.ItemProofUnknown
			case 1:
				proofItems[ref] = stats.ItemProofUnproved
			default:
				proofItems[ref] = stats.ItemProofCurrent
			}
		default:
			transitions[id] = []stats.StatusTransition{
				{Time: created, Status: st},
			}
		}

		item := model.Item{
			Ref:      ref,
			Title:    fmt.Sprintf("%s %d", titles[rng.IntN(len(titles))], num),
			Type:     "task",
			Status:   st,
			Category: categories[st],
			Priority: priorities[rng.IntN(len(priorities))],
			Created:  created,
			Updated:  updated,
			Criteria: criteria,
			DoD:      dod,
		}
		if num%3 != 0 {
			item.Labels = []string{labels[rng.IntN(len(labels))]}
		}
		if num%4 != 0 {
			item.Assignees = []string{assignees[rng.IntN(len(assignees))]}
		}
		items[i] = item
	}
	snap := query.Snapshot{
		Items: items,
		Now:   now,
		Me:    map[string]string{"tasks": "alice"},
		Settings: project.Settings{
			Statuses: []project.StatusConfig{
				{Key: "backlog", Name: "backlog", Category: "backlog"},
				{Key: "todo", Name: "todo", Category: "todo"},
				{Key: "active", Name: "active", Category: "active"},
				{Key: "done", Name: "done", Category: "done"},
				{Key: "canceled", Name: "canceled", Category: "canceled"},
			},
		},
		States: map[model.Ref]query.State{},
	}
	inputs := stats.FlowInputs{
		Timelines: map[string]stats.SourceTimeline{
			"tasks": {Full: true, Transitions: transitions},
		},
		Proof: &stats.ProofInput{
			CriteriaSources: map[string]bool{"tasks": true},
			Items:           proofItems,
		},
	}
	return snap, inputs
}

func benchmarkStats(b *testing.B, count int, dur time.Duration) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	snap, inputs := statsFixtureSnapshot(count, now)
	w, err := stats.NewWindow(now, dur)
	if err != nil {
		b.Fatal(err)
	}
	q, err := query.Parse("is:open", query.Options{})
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	samples := make([]time.Duration, 0, 64)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		start := time.Now()
		report, err := ComputeStatsWithInputs(ctx, snap, q, w, now, inputs, StatsPanels{})
		elapsed := time.Since(start)
		if err != nil || report.Flow.Status != stats.StatusOK || report.Flow.Open.Count == 0 || report.Flow.Cycle == nil || report.Flow.Cycle.N == 0 || report.Flow.Proof == nil || report.Flow.Proof.Observed.Share == nil || report.Flow.Proof.Proved.Share == nil {
			b.Fatalf("unexpected report: %+v err=%v", report, err)
		}
		samples = append(samples, elapsed)
	}
	b.StopTimer()
	slices.Sort(samples)
	if len(samples) > 0 {
		p95 := samples[(len(samples)*95+99)/100-1]
		b.ReportMetric(float64(p95.Nanoseconds())/1e6, "p95-ms")
	}
}

// BenchmarkStats10k measures cached stats aggregation with timelines and proof
// loaded at 10k items over a 12-week window against the design.md §11 budget
// (<= 30 ms).
func BenchmarkStats10k(b *testing.B) {
	benchmarkStats(b, 10000, 12*7*24*time.Hour)
}

// BenchmarkStats50k measures cached stats aggregation with timelines and proof
// loaded at 50k items over a 12-week window against the design.md §11 budget
// (<= 80 ms).
func BenchmarkStats50k(b *testing.B) {
	benchmarkStats(b, 50000, 12*7*24*time.Hour)
}

// BenchmarkStats50k1y measures cached stats aggregation with timelines loaded at
// 50k items over a 1-year (13x4w) window.
func BenchmarkStats50k1y(b *testing.B) {
	benchmarkStats(b, 50000, 364*24*time.Hour)
}

func runGitBench(b *testing.B, dir string, at time.Time, args ...string) {
	b.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	env := append(os.Environ(),
		"GIT_AUTHOR_NAME=Bench",
		"GIT_AUTHOR_EMAIL=bench@example.com",
		"GIT_COMMITTER_NAME=Bench",
		"GIT_COMMITTER_EMAIL=bench@example.com",
	)
	if !at.IsZero() {
		ts := at.UTC().Format(time.RFC3339)
		env = append(env, "GIT_AUTHOR_DATE="+ts, "GIT_COMMITTER_DATE="+ts)
	}
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		b.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// BenchmarkTimelineThisRepo measures first (cold cache) and incremental
// (+1 commit) Git timeline reads on this repository.
func BenchmarkTimelineThisRepo(b *testing.B) {
	wd, err := os.Getwd()
	if err != nil {
		b.Fatal(err)
	}
	repoRoot := filepath.Clean(filepath.Join(wd, "..", ".."))
	if _, err := os.Stat(filepath.Join(repoRoot, "backlog.yaml")); err != nil {
		b.Skip("not running inside backlog repository")
	}

	b.Run("first", func(b *testing.B) {
		paths, err := project.UserPaths()
		if err != nil {
			b.Fatal(err)
		}
		cfg, err := project.Resolve(paths, repoRoot, nil)
		if err != nil {
			b.Fatal(err)
		}
		now := time.Now()
		for b.Loop() {
			cfg.Paths.CacheDir = b.TempDir()
			tl := loadProjectTimelines(context.Background(), cfg, timelineOptions{now: now})["tasks"]
			if len(tl.Transitions) == 0 {
				b.Fatal("expected non-empty timeline")
			}
		}
	})

	b.Run("incremental", func(b *testing.B) {
		// Clone this repo locally so we can append one commit per iteration cleanly.
		clone := filepath.Join(b.TempDir(), "repo")
		runGitBench(b, filepath.Dir(clone), time.Time{}, "clone", "--local", "--no-hardlinks", repoRoot, clone)
		paths, err := project.UserPaths()
		if err != nil {
			b.Fatal(err)
		}
		cfg, err := project.Resolve(paths, clone, nil)
		if err != nil {
			b.Fatal(err)
		}
		cfg.Paths.CacheDir = b.TempDir()
		now := time.Now().UTC().Truncate(time.Second)
		// Warm first read.
		_ = loadProjectTimelines(context.Background(), cfg, timelineOptions{now: now})

		b.ResetTimer()
		i := 0
		for b.Loop() {
			b.StopTimer()
			i++
			at := now.Add(time.Duration(i) * time.Minute)
			st := "todo"
			if i%2 == 1 {
				st = "in-progress"
			}
			itemPath := filepath.Join(clone, "backlog", "BL-99999.md")
			body := fmt.Sprintf("---\nid: BL-99999\ntitle: Bench\nstatus: %s\ncreated: %s\nupdated: %s\n---\n",
				st, now.Format(time.RFC3339), at.Format(time.RFC3339))
			if err := os.WriteFile(itemPath, []byte(body), 0o600); err != nil {
				b.Fatal(err)
			}
			runGitBench(b, clone, at, "add", "backlog/BL-99999.md")
			runGitBench(b, clone, at, "commit", "-m", fmt.Sprintf("bench %d", i))
			b.StartTimer()

			tl := loadProjectTimelines(context.Background(), cfg, timelineOptions{now: at})["tasks"]
			if len(tl.Transitions["BL-99999"]) == 0 {
				b.Fatal("missing incremental transition")
			}
		}
	})
}

// BenchmarkTimeline10k measures first (cold cache) and incremental (+1 commit)
// Git timeline reads on a generated 10k-item repository history.
func BenchmarkTimeline10k(b *testing.B) {
	const itemCount = 10000
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour

	root := b.TempDir()
	runGitBench(b, root, time.Time{}, "init", "-b", "main")
	if err := os.MkdirAll(filepath.Join(root, "items"), 0o700); err != nil {
		b.Fatal(err)
	}
	cfgYAML := "version: 1\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\n" +
		"statuses: [{key: todo, name: To Do, category: todo}, {key: active, name: In Progress, category: active}, {key: done, name: Done, category: done}]\n"
	if err := os.WriteFile(filepath.Join(root, "backlog.yaml"), []byte(cfgYAML), 0o600); err != nil {
		b.Fatal(err)
	}
	t1 := now.Add(-60 * day)
	t1Str := t1.Format(time.RFC3339)
	for i := 1; i <= itemCount; i++ {
		id := fmt.Sprintf("BL-%d", i)
		body := fmt.Sprintf("---\nid: %s\ntitle: Item %d\nstatus: todo\ncreated: %s\nupdated: %s\n---\n", id, i, t1Str, t1Str)
		if err := os.WriteFile(filepath.Join(root, "items", id+".md"), []byte(body), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	runGitBench(b, root, t1, "add", "-A")
	runGitBench(b, root, t1, "commit", "-m", "initial 10k items")

	// Second commit transitions 2,000 items to active; third transitions 1,000 to done.
	t2 := now.Add(-30 * day)
	t2Str := t2.Format(time.RFC3339)
	for i := 1; i <= 2000; i++ {
		id := fmt.Sprintf("BL-%d", i)
		body := fmt.Sprintf("---\nid: %s\ntitle: Item %d\nstatus: active\ncreated: %s\nupdated: %s\n---\n", id, i, t1Str, t2Str)
		if err := os.WriteFile(filepath.Join(root, "items", id+".md"), []byte(body), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	runGitBench(b, root, t2, "add", "-A")
	runGitBench(b, root, t2, "commit", "-m", "activate 2k items")

	t3 := now.Add(-7 * day)
	t3Str := t3.Format(time.RFC3339)
	for i := 1; i <= 1000; i++ {
		id := fmt.Sprintf("BL-%d", i)
		body := fmt.Sprintf("---\nid: %s\ntitle: Item %d\nstatus: done\ncreated: %s\nupdated: %s\n---\n", id, i, t1Str, t3Str)
		if err := os.WriteFile(filepath.Join(root, "items", id+".md"), []byte(body), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	runGitBench(b, root, t3, "add", "-A")
	runGitBench(b, root, t3, "commit", "-m", "close 1k items")

	paths, err := project.UserPaths()
	if err != nil {
		b.Fatal(err)
	}
	cfg, err := project.Resolve(paths, root, nil)
	if err != nil {
		b.Fatal(err)
	}

	b.Run("first", func(b *testing.B) {
		for b.Loop() {
			cfg.Paths.CacheDir = b.TempDir()
			tl := loadProjectTimelines(context.Background(), cfg, timelineOptions{now: now})["tasks"]
			if len(tl.Transitions) != itemCount {
				b.Fatalf("transitions = %d, want %d", len(tl.Transitions), itemCount)
			}
		}
	})

	b.Run("incremental", func(b *testing.B) {
		cfg.Paths.CacheDir = b.TempDir()
		_ = loadProjectTimelines(context.Background(), cfg, timelineOptions{now: now})
		b.ResetTimer()
		i := 0
		for b.Loop() {
			b.StopTimer()
			i++
			at := now.Add(time.Duration(i) * time.Minute)
			st := "active"
			if i%2 == 0 {
				st = "done"
			}
			body := fmt.Sprintf("---\nid: BL-1000\ntitle: Item 1000\nstatus: %s\ncreated: %s\nupdated: %s\n---\n", st, t1Str, at.Format(time.RFC3339))
			if err := os.WriteFile(filepath.Join(root, "items", "BL-1000.md"), []byte(body), 0o600); err != nil {
				b.Fatal(err)
			}
			runGitBench(b, root, at, "add", "items/BL-1000.md")
			runGitBench(b, root, at, "commit", "-m", fmt.Sprintf("inc %d", i))
			b.StartTimer()

			tl := loadProjectTimelines(context.Background(), cfg, timelineOptions{now: at})["tasks"]
			if len(tl.Transitions["BL-1000"]) < 3 {
				b.Fatalf("unexpected BL-1000 transitions: %+v", tl.Transitions["BL-1000"])
			}
		}
	})
}

// BenchmarkActivityThisRepo measures first (cold cache) and incremental
// (+1 commit) Git activity reads on this repository for docs/benchmarks.md.
func BenchmarkActivityThisRepo(b *testing.B) {
	wd, err := os.Getwd()
	if err != nil {
		b.Fatal(err)
	}
	repoRoot := filepath.Clean(filepath.Join(wd, "..", ".."))
	if _, err := os.Stat(filepath.Join(repoRoot, "backlog.yaml")); err != nil {
		b.Skip("not running inside backlog repository")
	}

	b.Run("first", func(b *testing.B) {
		paths, err := project.UserPaths()
		if err != nil {
			b.Fatal(err)
		}
		cfg, err := project.Resolve(paths, repoRoot, nil)
		if err != nil {
			b.Fatal(err)
		}
		now := time.Now()
		w, err := stats.NewWindow(now, 12*7*24*time.Hour)
		if err != nil {
			b.Fatal(err)
		}
		for b.Loop() {
			cfg.Paths.CacheDir = b.TempDir()
			panel := loadActivityPanel(context.Background(), cfg, w, activityOptions{})
			if panel.Status != stats.StatusOK || len(panel.Repos) != 1 {
				b.Fatalf("unexpected activity panel: %+v", panel)
			}
		}
	})

	b.Run("incremental", func(b *testing.B) {
		clone := filepath.Join(b.TempDir(), "repo")
		runGitBench(b, filepath.Dir(clone), time.Time{}, "clone", "--local", "--no-hardlinks", repoRoot, clone)
		paths, err := project.UserPaths()
		if err != nil {
			b.Fatal(err)
		}
		cfg, err := project.Resolve(paths, clone, nil)
		if err != nil {
			b.Fatal(err)
		}
		cfg.Paths.CacheDir = b.TempDir()
		now := time.Now().UTC().Truncate(time.Second)
		w, err := stats.NewWindow(now, 12*7*24*time.Hour)
		if err != nil {
			b.Fatal(err)
		}
		// Warm first read.
		_ = loadActivityPanel(context.Background(), cfg, w, activityOptions{})

		b.ResetTimer()
		i := 0
		for b.Loop() {
			b.StopTimer()
			i++
			at := now.Add(time.Duration(i) * time.Minute)
			p := filepath.Join(clone, "bench_activity.txt")
			if err := os.WriteFile(p, []byte(fmt.Sprintf("line %d\n", i)), 0o600); err != nil {
				b.Fatal(err)
			}
			runGitBench(b, clone, at, "add", "bench_activity.txt")
			runGitBench(b, clone, at, "commit", "-m", fmt.Sprintf("bench activity %d", i))
			wInc, _ := stats.NewWindow(at, 12*7*24*time.Hour)
			b.StartTimer()

			panel := loadActivityPanel(context.Background(), cfg, wInc, activityOptions{})
			if panel.Status != stats.StatusOK || len(panel.Repos) != 1 {
				b.Fatalf("unexpected incremental activity panel: %+v", panel)
			}
		}
	})
}
