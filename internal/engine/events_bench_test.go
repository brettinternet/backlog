package engine_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/hooks"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/query"
)

// Measures the production event-aware load; numbers are reported, not gates.
func BenchmarkEventRead(b *testing.B) {
	_, cfg, root := engineFixture(b, 10000)
	cfg.Discovery.ControlRoot = root
	cfg.Discovery.CommonDir = filepath.Join(root, ".git")
	cfg.Project.ID = root
	cfg.Paths.CacheDir = filepath.Join(root, "cache")
	cfg.Paths.StateDir = filepath.Join(root, "state")
	cfg.Sources = []project.SourceConfig{{ID: "tasks", Type: "native", Path: "backlog", Prefix: "BL"}}
	if _, err := engine.LoadReads(context.Background(), cfg, false); err != nil {
		b.Fatal(err)
	}
	for _, events := range []bool{false, true} {
		name := "native-only"
		if events {
			name = "events"
		}
		b.Run(name, func(b *testing.B) {
			options := cfg
			if !events {
				options.Paths.StateDir = ""
			}
			samples := make([]time.Duration, 0, b.N)
			b.ResetTimer()
			for range b.N {
				start := time.Now()
				if _, err := engine.LoadReads(context.Background(), options, false); err != nil {
					b.Fatal(err)
				}
				samples = append(samples, time.Since(start))
			}
			b.StopTimer()
			reportP95(b, samples)
		})
	}
}

// Catches shared snapshot.States leakage/races across events and regressions in
// direct Event.Item decoding compared to JSON round-tripping.
func TestEventMatcherIsolationAndDecode(t *testing.T) {
	t.Parallel()
	cfg := project.Config{
		Settings: project.Settings{
			Sources: []project.SourceConfig{{ID: "tasks"}},
			Statuses: []project.StatusConfig{
				{Key: "todo", Name: "To Do", Category: "todo"},
				{Key: "in-progress", Name: "In Progress", Category: "active"},
			},
		},
		Me: project.MeConfig{Default: "@alice"},
	}
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	created := now.Add(-48 * time.Hour)
	updated := now.Add(-24 * time.Hour)
	parent := model.Ref{Source: "tasks", ID: "BL-1"}
	rawEvent := hooks.Event{
		Type: "item.updated",
		Time: now,
		Ref:  "tasks:BL-2",
		Changes: map[string]hooks.Change{
			"status":   {From: "todo", To: "in-progress"},
			"archived": {From: false, To: true},
		},
		Item: map[string]any{
			"ref":       model.Ref{Source: "tasks", ID: "BL-2"},
			"title":     "Stream events",
			"type":      "task",
			"status":    "in-progress",
			"category":  model.Active,
			"priority":  model.High,
			"assignees": []string{"@alice"},
			"labels":    []string{"perf", "events"},
			"milestone": "v1",
			"due":       "2026-12-10",
			"parent":    &parent,
			"blockedBy": []model.Ref{{Source: "tasks", ID: "BL-1"}},
			"criteria":  []model.Criterion{{Text: "stops at limit", Checked: false}},
			"dod":       []model.Criterion{{Text: "ci green", Checked: true}},
			"comments":  []model.Comment{{Time: updated, Author: "@alice", Body: "comment-needle"}},
			"created":   created,
			"updated":   updated,
			"fields":    map[string]any{"team": "core"},
		},
	}
	wire, err := json.Marshal(rawEvent)
	if err != nil {
		t.Fatal(err)
	}
	var decoded hooks.Event
	if err := json.Unmarshal(wire, &decoded); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"id:tasks:BL-2",
		"status:in-progress",
		"category:active",
		"priority:high",
		"assignee:me",
		"label:perf",
		"type:task",
		"milestone:v1",
		"parent:BL-1",
		"blocked-by:BL-1",
		"due:>2026-12-09",
		"created:>2026-12-01",
		"updated:>2026-12-03",
		"text:stops",
		"text:ci",
		"text:comment-needle",
		"field.team:core",
		"is:archived",
		"changed:status",
	}
	for _, expr := range queries {
		q, err := query.Parse(expr, query.Options{Hook: true})
		if err != nil {
			t.Fatalf("parse %q: %v", expr, err)
		}
		match := engine.EventMatcher(cfg, q)
		if !match(decoded) {
			t.Fatalf("decoded event did not match %q", expr)
		}
		if !match(rawEvent) {
			t.Fatalf("in-memory event did not match %q", expr)
		}
	}

	// State from one event must not leak to a later event for the same ref, and
	// concurrent invocations must be race-free.
	qReady, err := query.Parse("is:ready", query.Options{Hook: true})
	if err != nil {
		t.Fatal(err)
	}
	matchReady := engine.EventMatcher(cfg, qReady)
	readyEvent := hooks.Event{
		Type:    "item.readiness",
		Time:    now,
		Ref:     "tasks:BL-2",
		Item:    decoded.Item,
		Changes: map[string]hooks.Change{"readiness": {From: "blocked", To: "ready"}},
	}
	plainEvent := hooks.Event{
		Type: "item.updated",
		Time: now,
		Ref:  "tasks:BL-2",
		Item: decoded.Item,
	}
	if !matchReady(readyEvent) {
		t.Fatal("expected ready event to match is:ready")
	}
	if matchReady(plainEvent) {
		t.Fatal("stale readiness state leaked across events")
	}
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for n := range 50 {
				ref := map[string]any{"source": "tasks", "id": fmt.Sprintf("BL-%d-%d", worker, n)}
				e1 := hooks.Event{Type: "item.readiness", Time: now, Item: map[string]any{"ref": ref}, Changes: map[string]hooks.Change{"readiness": {To: "ready"}}}
				e2 := hooks.Event{Type: "item.updated", Time: now, Item: map[string]any{"ref": ref}}
				if !matchReady(e1) || matchReady(e2) {
					t.Errorf("concurrent isolation mismatch for worker %d iter %d", worker, n)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

// Catches ReadEvents scanning/materializing the full event log instead of
// stopping after limit matching events plus one lookahead, or breaking cursor
// advancement across non-matching events.
func TestReadEventsStreamsUpToLimit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := project.Config{
		Project: project.ProjectConfig{ID: "stream-test"},
		Paths:   project.Paths{StateDir: t.TempDir()},
	}
	log := hooks.New(cfg.Paths.StateDir, cfg.Project.ID)
	const total = 40
	var allIDs []string
	for n := range total {
		kind := "item.updated"
		if n%2 == 0 {
			kind = "item.created"
		}
		err := log.Update(ctx, func(tx *hooks.Transaction) error {
			_, err := tx.Append(hooks.Event{
				Type:     kind,
				Ref:      fmt.Sprintf("tasks:BL-%d", n+1),
				Origin:   "cli",
				Versions: []string{strconv.Itoa(n)},
			})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	all, err := log.Read(ctx, "")
	if err != nil || len(all) != total {
		t.Fatalf("read all: %d %v", len(all), err)
	}
	for _, e := range all {
		allIDs = append(allIDs, e.ID)
	}

	// Only even-indexed events match (indices 0, 2, 4, 6, ...). With limit=3,
	// ReadEvents must stop on index 6 (the 4th match = 7th event scanned),
	// never scanning indices 7..39.
	scanned := 0
	page, err := engine.ReadEvents(ctx, cfg, "", func(e hooks.Event) bool {
		scanned++
		return e.Type == "item.created"
	}, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Events) != 3 || !page.More {
		t.Fatalf("first page: len=%d more=%v", len(page.Events), page.More)
	}
	if scanned != 7 {
		t.Fatalf("expected streaming stop after 7 scanned events (3 matches + 3 non-matches + 1 lookahead), got %d", scanned)
	}
	// Cursor advances past non-matching index 5, stopping before lookahead index 6.
	if page.Cursor != allIDs[5] {
		t.Fatalf("cursor: got %s, want %s", page.Cursor, allIDs[5])
	}

	// Exhaust remaining pages and verify exact coverage and final cursor.
	got := append([]hooks.Event(nil), page.Events...)
	cursor := page.Cursor
	for page.More {
		page, err = engine.ReadEvents(ctx, cfg, cursor, func(e hooks.Event) bool {
			return e.Type == "item.created"
		}, 3)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, page.Events...)
		cursor = page.Cursor
	}
	if len(got) != total/2 {
		t.Fatalf("paged matches: got %d, want %d", len(got), total/2)
	}
	if cursor != allIDs[total-1] {
		t.Fatalf("final cursor: got %s, want %s", cursor, allIDs[total-1])
	}
	if _, err := engine.ReadEvents(ctx, cfg, "01ZZZZZZZZZZZZZZZZZZZZZZZZ", func(hooks.Event) bool { return true }, 3); engine.ErrorReason(err) != "not-found" {
		t.Fatalf("unknown cursor: got %v (%s), want not-found", err, engine.ErrorReason(err))
	}
}

func BenchmarkEventMatcher(b *testing.B) {
	cfg := project.Config{
		Settings: project.Settings{Statuses: []project.StatusConfig{{Key: "in-progress", Category: "active"}}},
		Me:       project.MeConfig{Default: "@alice"},
	}
	q, err := query.Parse("status:in-progress label:perf changed:status", query.Options{Hook: true})
	if err != nil {
		b.Fatal(err)
	}
	raw, _ := json.Marshal(hooks.Event{
		Type:    "item.updated",
		Time:    time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC),
		Ref:     "tasks:BL-42",
		Changes: map[string]hooks.Change{"status": {From: "todo", To: "in-progress"}},
		Item: map[string]any{
			"ref":       map[string]any{"source": "tasks", "id": "BL-42"},
			"title":     "Benchmark item",
			"status":    "in-progress",
			"category":  "active",
			"labels":    []string{"perf", "events"},
			"assignees": []string{"@alice"},
		},
	})
	var e hooks.Event
	if err := json.Unmarshal(raw, &e); err != nil {
		b.Fatal(err)
	}
	match := engine.EventMatcher(cfg, q)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if !match(e) {
			b.Fatal("expected match")
		}
	}
}

func BenchmarkReadEventsLimit(b *testing.B) {
	ctx := context.Background()
	cfg := project.Config{
		Project: project.ProjectConfig{ID: "bench-read-events"},
		Paths:   project.Paths{StateDir: b.TempDir()},
	}
	log := hooks.New(cfg.Paths.StateDir, cfg.Project.ID)
	if err := log.Update(ctx, func(tx *hooks.Transaction) error {
		for n := range 2000 {
			if _, err := tx.Append(hooks.Event{
				Type:     "item.updated",
				Ref:      fmt.Sprintf("tasks:BL-%d", n+1),
				Origin:   "cli",
				Versions: []string{strconv.Itoa(n)},
				Item:     map[string]any{"ref": map[string]any{"source": "tasks", "id": fmt.Sprintf("BL-%d", n+1)}, "status": "todo"},
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		b.Fatal(err)
	}
	q, err := query.Parse("status:todo", query.Options{Hook: true})
	if err != nil {
		b.Fatal(err)
	}
	match := engine.EventMatcher(cfg, q)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		page, err := engine.ReadEvents(ctx, cfg, "", match, 20)
		if err != nil || len(page.Events) != 20 || !page.More {
			b.Fatalf("ReadEvents: len=%d more=%v err=%v", len(page.Events), page.More, err)
		}
	}
}
