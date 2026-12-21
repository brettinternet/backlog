package engine

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/query"
	"github.com/brettinternet/backlog/internal/stats"
)

// statsFixtureSnapshot constructs n items matching the BL-12 fixture
// distribution (internal/fixtures/fixtures.go) with created timestamps spread
// across a 12-week window so bucketing and percentile sorting run at full size.
func statsFixtureSnapshot(n int, now time.Time) query.Snapshot {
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
	spanSeconds := int64(90 * 24 * 3600)
	for i := range items {
		num := i + 1
		st := statuses[rng.IntN(len(statuses))]
		created := now.Add(-time.Duration(rng.Int64N(spanSeconds)) * time.Second)
		item := model.Item{
			Ref:      model.Ref{Source: "tasks", ID: fmt.Sprintf("BL-%d", num)},
			Title:    fmt.Sprintf("%s %d", titles[rng.IntN(len(titles))], num),
			Type:     "task",
			Status:   st,
			Category: categories[st],
			Priority: priorities[rng.IntN(len(priorities))],
			Created:  created,
			Updated:  created,
		}
		if num%3 != 0 {
			item.Labels = []string{labels[rng.IntN(len(labels))]}
		}
		if num%4 != 0 {
			item.Assignees = []string{assignees[rng.IntN(len(assignees))]}
		}
		items[i] = item
	}
	return query.Snapshot{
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
}

func benchmarkStats(b *testing.B, count int) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	snap := statsFixtureSnapshot(count, now)
	w, err := stats.NewWindow(now, 12*7*24*time.Hour)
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
		report, err := ComputeStats(ctx, snap, q, w, now, StatsPanels{})
		elapsed := time.Since(start)
		if err != nil || report.Flow.Status != stats.StatusOK || report.Flow.Open.Count == 0 {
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

// BenchmarkStats10k measures cached stats aggregation at 10k items over a
// 12-week window against the design.md §11 budget (<= 30 ms).
func BenchmarkStats10k(b *testing.B) {
	benchmarkStats(b, 10000)
}

// BenchmarkStats50k measures cached stats aggregation at 50k items over a
// 12-week window against the design.md §11 budget (<= 80 ms).
func BenchmarkStats50k(b *testing.B) {
	benchmarkStats(b, 50000)
}
