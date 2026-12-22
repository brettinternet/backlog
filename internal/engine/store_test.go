package engine_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/cache"
	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/format"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/source"
	"github.com/brettinternet/backlog/internal/source/native"
	"github.com/brettinternet/backlog/internal/source/remote"
	"github.com/brettinternet/backlog/internal/testkit"
)

// Negotiated capabilities must replace the initial deny-by-default cache;
// otherwise external adapters stay permanently read-only in the TUI.
type negotiatedSource struct {
	source.Source
	ready atomic.Bool
}

func (s *negotiatedSource) Info() source.Info {
	info := s.Source.Info()
	if !s.ready.Load() {
		info.Capabilities = nil
	}
	return info
}
func (s *negotiatedSource) Load(ctx context.Context, c source.Cursor) (source.Delta, error) {
	d, err := s.Source.Load(ctx, c)
	if err == nil {
		s.ready.Store(true)
	}
	return d, err
}
func TestNegotiatedCapabilitiesReachStore(t *testing.T) {
	t.Parallel()
	backend := &negotiatedSource{Source: fakeSource(t, "tasks")}
	store := engine.OpenStore(context.Background(), storeConfig(), source.Registry{"tasks": backend})
	defer store.Close()
	awaitSnapshot(t, store, func(s *engine.Snapshot) bool { return s.Source("tasks").Coverage == source.Complete })
	if !store.Capabilities("tasks").Allows(model.Set) {
		t.Fatal("negotiated write capability remains unavailable")
	}
}

func storeConfig() project.Config {
	return project.Config{Settings: project.Settings{Statuses: []project.StatusConfig{{Key: "todo", Category: "todo"}, {Key: "done", Category: "done"}}, Ready: project.ReadyConfig{Statuses: []string{"todo"}, SatisfiedBy: []string{"done"}}}}
}
func awaitSnapshot(t testing.TB, s *engine.Store, predicate func(*engine.Snapshot) bool) *engine.Snapshot {
	t.Helper()
	ch, unsubscribe := s.Subscribe()
	defer unsubscribe()
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for {
		select {
		case snapshot := <-ch:
			if predicate(snapshot) {
				return snapshot
			}
		case <-timer.C:
			t.Fatal("snapshot deadline")
			return nil
		}
	}
}
func awaitResult(t testing.TB, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("mutation deadline")
		return nil
	}
}
func requireSuccess(t testing.TB, ch <-chan error) {
	t.Helper()
	if err := awaitResult(t, ch); err != nil {
		t.Fatal(err)
	}
}
func change(i model.Item, title string) model.Mutation {
	return model.Mutation{Ref: i.Ref, ExpectedVersion: i.Version, Op: model.Set, Field: "title", Value: title}
}

// This fake owns real codec bytes; only source latency/failure is controlled.
// It catches optimistic state being published too late or rollback losing data.
type controlledSource struct {
	mu           sync.Mutex
	doc          *format.Document
	id           string
	gate         <-chan struct{}
	applyStarted chan struct{}
	loadGate     <-chan struct{}
	failure      error
	coverage     source.Coverage
	empty        bool
	loadFailures int
	items        []model.Item
	cursor       source.Cursor
	received     []source.Cursor
	calls        atomic.Int32
}

func fakeSource(t *testing.T, id string) *controlledSource {
	t.Helper()
	data, err := format.Serialize(model.Item{Ref: model.Ref{ID: "BL-1"}, Title: "Original", Status: "todo", Labels: []string{"original"}, Fields: map[string]any{"nested": map[string]any{"value": "original"}}})
	if err != nil {
		t.Fatal(err)
	}
	doc, err := format.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	return &controlledSource{id: id, doc: doc, coverage: source.Complete}
}
func (s *controlledSource) Info() source.Info {
	return source.Info{ID: s.id, Capabilities: model.Capabilities{model.Set: true, model.Restore: true, model.AppendComment: true}}
}
func (s *controlledSource) current() model.Item {
	i := s.doc.Item()
	i.Ref.Source = s.id
	i.Category = model.Todo
	return i
}
func (s *controlledSource) Load(ctx context.Context, cursor source.Cursor) (source.Delta, error) {
	if s.loadGate != nil {
		select {
		case <-s.loadGate:
		case <-ctx.Done():
			return source.Delta{}, ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.received = append(s.received, cursor)
	if s.loadFailures > 0 {
		s.loadFailures--
		return source.Delta{}, errors.New("cache unavailable")
	}
	delta := source.Delta{Coverage: s.coverage, Cursor: s.cursor}
	if s.items != nil {
		delta.Items = append([]model.Item(nil), s.items...)
	} else if !s.empty {
		delta.Items = []model.Item{s.current()}
	}
	return delta, nil
}
func (s *controlledSource) Read(context.Context, string) (model.Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current(), nil
}
func (s *controlledSource) Prepare(_ context.Context, m model.Mutation) (source.Prepared, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next, inverse, err := s.doc.Apply(m, time.Now())
	if err != nil {
		return source.Prepared{}, err
	}
	i := next.Item()
	i.Ref.Source = s.id
	return source.Prepared{Item: i, Inverse: inverse}, nil
}
func (s *controlledSource) Apply(ctx context.Context, m model.Mutation) (model.Item, error) {
	s.calls.Add(1)
	if s.applyStarted != nil {
		close(s.applyStarted)
	}
	if s.gate != nil {
		select {
		case <-s.gate:
		case <-ctx.Done():
			return model.Item{}, ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failure != nil {
		return model.Item{}, s.failure
	}
	next, _, err := s.doc.Apply(m, time.Now())
	if err != nil {
		return model.Item{}, source.Refuse("conflict", err.Error())
	}
	s.doc = next
	return s.current(), nil
}

type initialSource struct {
	*controlledSource
	initial model.Item
}

func (s *initialSource) LoadInitial(context.Context) (source.Delta, error) {
	return source.Delta{Items: []model.Item{s.initial}, Coverage: source.Partial}, nil
}

// Catches startup waiting for full I/O or retaining items removed between the
// initial read and the authoritative load, including a partial load caused by
// a file becoming malformed after the preview.
func TestInitialSnapshotBeforeFullLoad(t *testing.T) {
	t.Parallel()
	for _, coverage := range []source.Coverage{source.Complete, source.Partial} {
		t.Run(string(coverage), func(t *testing.T) {
			t.Parallel()
			backend := fakeSource(t, "tasks")
			backend.coverage = coverage
			gate := make(chan struct{})
			backend.loadGate = gate
			initial := backend.current()
			initial.Ref.ID = "BL-2"
			s := engine.OpenStore(context.Background(), storeConfig(), source.Registry{"tasks": &initialSource{backend, initial}})
			defer s.Close()
			first := awaitSnapshot(t, s, func(s *engine.Snapshot) bool { return s.Len() > 0 })
			if first.Source("tasks").Coverage != source.Partial {
				t.Fatal("initial snapshot reported complete")
			}
			if item, _, ok := first.Get(initial.Ref); !ok || item.Title != initial.Title || item.Version != initial.Version {
				t.Fatal("initial item was not published")
			}
			close(gate)
			full := awaitSnapshot(t, s, func(s *engine.Snapshot) bool {
				return s.Generation > first.Generation && !s.Source("tasks").Loading
			})
			if _, _, ok := full.Get(initial.Ref); ok || full.Len() != 1 || full.Source("tasks").Coverage != coverage {
				t.Fatal("authoritative load retained removed initial item or lost coverage")
			}
		})
	}
	// A failed first load must leave the preview provisional, so the first
	// successful partial refresh still discards items it no longer lists.
	t.Run("after failed load", func(t *testing.T) {
		t.Parallel()
		backend := fakeSource(t, "tasks")
		backend.coverage, backend.loadFailures = source.Partial, 1
		initial := backend.current()
		initial.Ref.ID = "BL-2"
		s := engine.OpenStore(context.Background(), storeConfig(), source.Registry{"tasks": &initialSource{backend, initial}})
		defer s.Close()
		awaitSnapshot(t, s, func(s *engine.Snapshot) bool { return s.Source("tasks").Error != "" })
		s.Refresh()
		full := awaitSnapshot(t, s, func(s *engine.Snapshot) bool {
			return s.Source("tasks").Coverage == source.Partial && s.Source("tasks").Error == ""
		})
		if _, _, ok := full.Get(initial.Ref); ok || full.Len() != 1 {
			t.Fatal("partial refresh after a failed load retained a removed preview item")
		}
	})
}

// Nonundoable remote comments must neither offer a bogus undo nor leave redo
// available. Older inverses cannot cross the resulting version gap.
func TestRemoteCommentSessionHistory(t *testing.T) {
	t.Parallel()
	for _, history := range []string{"empty", "redo", "undo gap"} {
		t.Run(history, func(t *testing.T) {
			t.Parallel()
			backend := fakeSource(t, "tasks")
			wrapped := remote.New(backend, cache.New(t.TempDir(), "test", "tasks", "remote"), &remote.Secrets{})
			s := engine.OpenStore(context.Background(), storeConfig(), source.Registry{"tasks": wrapped})
			defer s.Close()
			awaitSnapshot(t, s, func(s *engine.Snapshot) bool { return s.Source("tasks").Coverage == source.Complete })
			ref := model.Ref{Source: "tasks", ID: "BL-1"}
			current := func() model.Item { i, _, _ := s.Current().Get(ref); return i }
			if history != "empty" {
				requireSuccess(t, s.Mutate(change(current(), "Edited")))
				if history == "redo" {
					requireSuccess(t, s.Undo())
				}
			}
			before := current()
			comment := model.Comment{Author: "alice", Body: "Progress", Time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
			requireSuccess(t, s.Mutate(model.Mutation{Ref: ref, ExpectedVersion: before.Version, Op: model.AppendComment, Comment: comment}))
			after := current()
			if len(after.Comments) != 1 || after.Comments[0] != comment {
				t.Fatalf("comment missing: %+v", after.Comments)
			}
			calls := backend.calls.Load()
			want := "not-found"
			if history == "undo gap" {
				want = "busy" // The inverse expects the version superseded by our comment.
			}
			var refusal *source.Error
			if err := awaitResult(t, s.Undo()); !errors.As(err, &refusal) || refusal.Reason != want {
				t.Fatalf("undo: %v, want %s", err, want)
			}
			if err := awaitResult(t, s.Redo()); engine.ErrorReason(err) != "not-found" {
				t.Fatalf("redo offered after comment: %v", err)
			}
			if backend.calls.Load() != calls || len(current().Comments) != 1 {
				t.Fatal("history dispatched a write or replayed comment")
			}
		})
	}
}

func TestOptimisticFailureAndConflict(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"success", "failure", "conflict"} {
		t.Run(mode, func(t *testing.T) {
			backend := fakeSource(t, "tasks")
			gate := make(chan struct{})
			backend.gate = gate
			backend.applyStarted = make(chan struct{})
			s := engine.OpenStore(context.Background(), storeConfig(), source.Registry{"tasks": backend})
			defer s.Close()
			initial := awaitSnapshot(t, s, func(s *engine.Snapshot) bool { return s.Len() == 1 })
			ref := model.Ref{Source: "tasks", ID: "BL-1"}
			before, _, _ := initial.Get(ref)
			// Caller-owned collections cannot mutate a published snapshot.
			before.Labels[0] = "corrupt"
			before.Fields["nested"].(map[string]any)["value"] = "corrupt"
			before, _, _ = initial.Get(ref)
			if before.Labels[0] != "original" || before.Fields["nested"].(map[string]any)["value"] != "original" {
				t.Fatal("snapshot aliases caller memory")
			}
			result := s.Mutate(change(before, "Local"))
			pending := awaitSnapshot(t, s, func(s *engine.Snapshot) bool { i, e, _ := s.Get(ref); return i.Title == "Local" && e.Pending })
			if _, e, _ := pending.Get(ref); !e.Pending {
				t.Fatal("missing pending")
			}
			if err := awaitResult(t, s.Mutate(change(before, "Overlap"))); err == nil {
				t.Fatal("overlap accepted")
			}
			// Pending publication precedes Prepare. Change the source only once
			// Apply is waiting, so this exercises a write-time conflict rather
			// than accidentally racing preparation.
			select {
			case <-backend.applyStarted:
			case <-time.After(10 * time.Second):
				t.Fatal("source apply deadline")
			}
			backend.mu.Lock()
			switch mode {
			case "failure":
				backend.failure = errors.New("disk full")
			case "conflict":
				next, _, err := backend.doc.Apply(change(before, "Remote"), time.Now())
				if err != nil {
					t.Fatal(err)
				}
				backend.doc = next
				backend.failure = source.Refuse("conflict", "external edit")
			}
			backend.mu.Unlock()
			close(gate)
			err := awaitResult(t, result)
			if (err != nil) != (mode != "success") {
				t.Fatalf("outcome: %v", err)
			}
			after := s.Current()
			i, e, _ := after.Get(ref)
			if e.Pending {
				t.Fatal("pending after completion")
			}
			switch mode {
			case "success":
				if i.Title != "Local" || e.Error != "" {
					t.Fatalf("success: %+v %+v", i, e)
				}
			case "failure":
				if i.Title != "Original" || !strings.Contains(e.Error, "disk full") {
					t.Fatalf("rollback: %+v %+v", i, e)
				}
			case "conflict":
				if i.Title != "Remote" || e.Local == nil || e.Local.Title != "Local" || e.Remote == nil || e.Remote.Title != "Remote" {
					t.Fatalf("conflict: %+v %+v", i, e)
				}
			}
			if backend.calls.Load() != 1 {
				t.Fatal("automatic retry")
			}
			old, oldEdit, _ := initial.Get(ref)
			if old.Title != "Original" || oldEdit.Pending || oldEdit.Error != "" {
				t.Fatal("old snapshot changed")
			}
		})
	}
}

func TestSourceIsolationCoverageAndBlockedSubscriber(t *testing.T) {
	t.Parallel()
	slow := fakeSource(t, "slow")
	slow.loadGate = make(chan struct{})
	fast := fakeSource(t, "fast")
	s := engine.OpenStore(context.Background(), storeConfig(), source.Registry{"slow": slow, "fast": fast})
	defer s.Close()
	blocked, unsubscribe := s.Subscribe()
	defer unsubscribe() // Intentionally never drain while workers run.
	awaitSnapshot(t, s, func(s *engine.Snapshot) bool { return s.Source("fast").Coverage == source.Complete })
	ref := model.Ref{Source: "fast", ID: "BL-1"}
	for n := range 20 {
		i, _, _ := s.Current().Get(ref)
		requireSuccess(t, s.Mutate(change(i, fmt.Sprintf("Edit %d", n))))
	}
	select {
	case newest := <-blocked:
		i, _, _ := newest.Get(ref)
		if i.Title != "Edit 19" {
			t.Fatal("mailbox retained stale value")
		}
	default:
		t.Fatal("no latest value")
	}
	fast.mu.Lock()
	fast.empty = true
	fast.coverage = source.Partial
	fast.mu.Unlock()
	s.Refresh()
	awaitSnapshot(t, s, func(s *engine.Snapshot) bool { return s.Source("fast").Coverage == source.Partial })
	if _, _, ok := s.Current().Get(ref); !ok {
		t.Fatal("partial coverage deleted item")
	}
	fast.mu.Lock()
	fast.coverage = source.Complete
	fast.mu.Unlock()
	s.Refresh()
	awaitSnapshot(t, s, func(s *engine.Snapshot) bool { _, _, ok := s.Get(ref); return !ok })
}

// Catches retained done blockers satisfying dependencies after a partial load
// or failed refresh. Exercise the store-to-projector path, not Evaluate alone.
func TestStaleCoverageCannotSatisfyBlockers(t *testing.T) {
	t.Parallel()
	backend := fakeSource(t, "tasks")
	dependent := backend.current()
	blocker := dependent
	blocker.Ref.ID, blocker.Status, blocker.Category = "BL-2", "done", model.Done
	dependent.BlockedBy = []model.Ref{blocker.Ref}
	backend.items = []model.Item{dependent, blocker}
	backend.cursor = source.Cursor{Value: "first"}
	store := engine.OpenStore(context.Background(), storeConfig(), source.Registry{"tasks": backend})
	defer store.Close()
	initial := awaitSnapshot(t, store, func(s *engine.Snapshot) bool { return s.Len() == 2 })
	projector := engine.NewProjector(context.Background(), storeConfig())
	defer projector.Close()
	check := func(snapshot *engine.Snapshot, want engine.Readiness) {
		t.Helper()
		projector.Request(snapshot, "id:BL-1")
		select {
		case result := <-projector.Results():
			if result.Error != nil || len(result.Groups) != 1 || len(result.Groups[0].Rows) != 1 || result.Groups[0].Rows[0].Readiness != want {
				t.Fatalf("readiness want %s: %+v", want, result)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("projection timed out")
		}
	}
	check(initial, engine.Ready)
	backend.mu.Lock()
	backend.coverage, backend.items = source.Partial, []model.Item{dependent}
	backend.cursor = source.Cursor{Value: "second"}
	backend.mu.Unlock()
	store.Refresh()
	partial := awaitSnapshot(t, store, func(s *engine.Snapshot) bool { return s.Source("tasks").Coverage == source.Partial })
	if partial.Len() != 2 {
		t.Fatal("partial response removed blocker")
	}
	check(partial, engine.Unknown)
	backend.mu.Lock()
	if backend.received[len(backend.received)-1].Value != "first" {
		t.Error("engine dropped sync cursor")
	}
	backend.loadFailures = 1
	backend.mu.Unlock()
	store.Refresh()
	failed := awaitSnapshot(t, store, func(s *engine.Snapshot) bool { return s.Source("tasks").Error != "" })
	check(failed, engine.Unknown)
	if failed.Len() != 2 || failed.Source("tasks").Cursor.Value != "second" {
		t.Fatal("failed load removed rows or cursor")
	}
	backend.mu.Lock()
	backend.coverage, backend.items = source.Complete, []model.Item{dependent, blocker}
	backend.mu.Unlock()
	store.Refresh()
	fresh := awaitSnapshot(t, store, func(s *engine.Snapshot) bool { return s.Source("tasks").Coverage == source.Complete })
	check(fresh, engine.Ready)
}

func nativeStore(t testing.TB) (*engine.Store, *native.Source, string) {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "backlog")
	backend, err := native.New(native.Options{ID: "tasks", Prefix: "BL", Path: path, CommonDir: filepath.Join(root, "common"), Statuses: map[string]model.StatusCategory{"todo": model.Todo, "done": model.Done}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(path, 0755); err != nil {
		t.Fatal(err)
	}
	// CRLF, comments, noncanonical spacing and unknown fields must survive undo.
	data := []byte("---\r\nid: BL-1\r\ntitle: Original # keep\r\nstatus: todo\r\ncreated: 2026-10-21T00:00:00Z\r\nupdated: 2026-10-21T00:00:00Z\r\ncustom: [one, two] # untouched\r\n---\r\n\r\n## Description\r\n\r\nA body.\r\n")
	file := filepath.Join(path, "BL-1.md")
	if err := os.WriteFile(file, data, 0644); err != nil {
		t.Fatal(err)
	}
	s := engine.OpenStore(context.Background(), storeConfig(), source.Registry{"tasks": backend})
	t.Cleanup(s.Close)
	awaitSnapshot(t, s, func(s *engine.Snapshot) bool { return s.Len() == 1 })
	return s, backend, file
}
func withoutUpdated(data []byte) []byte {
	lines := bytes.SplitAfter(data, []byte("\n"))
	var out []byte
	for _, line := range lines {
		if !bytes.HasPrefix(line, []byte("updated:")) {
			out = append(out, line...)
		}
	}
	return out
}
func TestNativeUndoRedoAndExternalHistoryGap(t *testing.T) {
	t.Parallel()
	s, backend, path := nativeStore(t)
	ref := model.Ref{Source: "tasks", ID: "BL-1"}
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	initial := s.Current()
	// Sharing native records must not let caller-owned Get/Items collections
	// corrupt the source, nor let later edits rewrite an older snapshot.
	i, _, _ := initial.Get(ref)
	originalBody := i.Description
	i.Fields["custom"].([]any)[0] = "corrupt"
	items := initial.Items()
	items[0].Fields["custom"].([]any)[1] = "corrupt"
	i, _, _ = initial.Get(ref)
	if fmt.Sprint(i.Fields["custom"]) != "[one two]" || !strings.HasSuffix(i.Description, "A body.") {
		t.Fatalf("shared native snapshot aliases caller memory or lost body data: fields=%v description=%q", i.Fields["custom"], i.Description)
	}
	requireSuccess(t, s.Mutate(change(i, "First")))
	first, _ := os.ReadFile(path)
	i, _, _ = s.Current().Get(ref)
	requireSuccess(t, s.Mutate(model.Mutation{Ref: ref, ExpectedVersion: i.Version, Op: model.AppendNote, Text: "second"}))
	second, _ := os.ReadFile(path)
	for _, step := range []struct {
		run  func() <-chan error
		want []byte
	}{{s.Undo, first}, {s.Undo, original}, {s.Redo, first}, {s.Redo, second}} {
		requireSuccess(t, step.run())
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(withoutUpdated(got), withoutUpdated(step.want)) {
			t.Fatalf("byte restoration: %v\n%s\nwant\n%s", err, got, step.want)
		}
	}
	// An external edit between session edits is a hard boundary, not permission
	// for a second undo to restore bytes from before that external edit.
	i, _, _ = s.Current().Get(ref)
	remote, err := backend.Apply(context.Background(), change(i, "External"))
	if err != nil {
		t.Fatal(err)
	}
	s.Refresh()
	awaitSnapshot(t, s, func(s *engine.Snapshot) bool { i, _, _ := s.Get(ref); return i.Version == remote.Version })
	requireSuccess(t, s.Mutate(change(remote, "After external")))
	requireSuccess(t, s.Undo())
	if err := awaitResult(t, s.Undo()); err == nil {
		t.Fatal("undo crossed external history gap")
	}
	got, _ := os.ReadFile(path)
	if !bytes.Contains(got, []byte("External")) {
		t.Fatal("external bytes overwritten")
	}
	before, _, _ := initial.Get(ref)
	if before.Title != "Original" || before.Description != originalBody || fmt.Sprint(before.Fields["custom"]) != "[one two]" {
		t.Fatal("edit or refresh mutated the older shared snapshot")
	}
}

// A move writes several items' ranks as one edit: one undo must restore every
// key it wrote, and one redo reapply them, or reordering leaves a scrambled
// order behind.
func TestMultiItemEditUndoesAsOne(t *testing.T) {
	t.Parallel()
	initial, backend, _ := nativeStore(t)
	initial.Close()
	if _, err := backend.Apply(context.Background(), model.Mutation{Op: model.Create, Item: &model.Item{Title: "Second", Status: "todo", Rank: "m"}}); err != nil {
		t.Fatal(err)
	}
	s := engine.OpenStore(context.Background(), storeConfig(), source.Registry{"tasks": backend})
	defer s.Close()
	awaitSnapshot(t, s, func(s *engine.Snapshot) bool { return s.Len() == 2 })
	refs := []model.Ref{{Source: "tasks", ID: "BL-1"}, {Source: "tasks", ID: "BL-2"}}
	ranks := func() string {
		var out []string
		for _, ref := range refs {
			i, err := backend.Read(context.Background(), ref.ID)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, i.Rank)
		}
		return strings.Join(out, ",")
	}
	var ms []model.Mutation
	for n, ref := range refs {
		i, _, _ := s.Current().Get(ref)
		ms = append(ms, model.Mutation{Ref: ref, ExpectedVersion: i.Version, Op: model.Set, Field: "rank", Value: []string{"a", "b"}[n]})
	}
	requireSuccess(t, s.Mutate(ms...))
	for _, step := range []struct {
		run  func() <-chan error
		want string
	}{{s.Undo, ",m"}, {s.Redo, "a,b"}, {s.Undo, ",m"}} {
		requireSuccess(t, step.run())
		if got := ranks(); got != step.want {
			t.Fatalf("ranks %q, want %q", got, step.want)
		}
	}
	if err := awaitResult(t, s.Undo()); err == nil {
		t.Fatal("one undo left a second entry behind")
	}
}

type slowPreparation struct {
	*native.Source
	gate <-chan struct{}
}

func (s slowPreparation) Prepare(ctx context.Context, m model.Mutation) (source.Prepared, error) {
	select {
	case <-s.gate:
		return s.Source.Prepare(ctx, m)
	case <-ctx.Done():
		return source.Prepared{}, ctx.Err()
	}
}

// A serial source must not hold the second item's optimistic update behind the
// first item's I/O, including preparation reads rather than just writes.
func TestQueuedEditsArePendingBeforeSourceIO(t *testing.T) {
	t.Parallel()
	initial, backend, _ := nativeStore(t)
	initial.Close()
	second, err := backend.Apply(context.Background(), model.Mutation{Op: model.Create, Item: &model.Item{Title: "Second", Status: "todo"}})
	if err != nil {
		t.Fatal(err)
	}
	gate := make(chan struct{})
	s := engine.OpenStore(context.Background(), storeConfig(), source.Registry{"tasks": slowPreparation{backend, gate}})
	defer s.Close()
	awaitSnapshot(t, s, func(s *engine.Snapshot) bool { return s.Len() == 2 })
	first, _, _ := s.Current().Get(model.Ref{Source: "tasks", ID: "BL-1"})
	a, b := s.Mutate(change(first, "First pending")), s.Mutate(change(second, "Second pending"))
	awaitSnapshot(t, s, func(s *engine.Snapshot) bool {
		_, a, _ := s.Get(first.Ref)
		_, b, _ := s.Get(second.Ref)
		return a.Pending && b.Pending
	})
	close(gate)
	requireSuccess(t, a)
	requireSuccess(t, b)
}

// deletingSource has GitHub's create undo shape: Delete instead of Archive,
// returning a versionless item when deleted or the closed item otherwise.
type deletingSource struct {
	*native.Source
	close bool
	dir   string
}

func (s deletingSource) Info() source.Info {
	info := s.Source.Info()
	info.Capabilities = model.Capabilities{model.Create: true, model.Set: true, model.Delete: true}
	return info
}
func (s deletingSource) Prepare(ctx context.Context, m model.Mutation) (source.Prepared, error) {
	if m.Op != model.Delete {
		return s.Source.Prepare(ctx, m)
	}
	before, err := s.Read(ctx, m.Ref.ID)
	if err != nil {
		return source.Prepared{}, err
	}
	return source.PrepareFields(before, m)
}
func (s deletingSource) Apply(ctx context.Context, m model.Mutation) (model.Item, error) {
	if m.Op != model.Delete {
		return s.Source.Apply(ctx, m)
	}
	if s.close {
		return s.Source.Apply(ctx, model.Mutation{Ref: m.Ref, ExpectedVersion: m.ExpectedVersion, Op: model.Set, Field: "status", Value: "done"})
	}
	return model.Item{Ref: m.Ref}, os.Remove(filepath.Join(s.dir, m.Ref.ID+".md"))
}

// Undoing a create on a source without archive must remove or replace the
// row, report which happened, and offer no redo that would recreate it.
func TestCreateUndoByDelete(t *testing.T) {
	t.Parallel()
	for _, closeInstead := range []bool{false, true} {
		initial, backend, file := nativeStore(t)
		initial.Close()
		s := engine.OpenStore(context.Background(), storeConfig(), source.Registry{"tasks": deletingSource{backend, closeInstead, filepath.Dir(file)}})
		defer s.Close()
		awaitSnapshot(t, s, func(s *engine.Snapshot) bool { return s.Len() == 1 })
		requireSuccess(t, s.Mutate(model.Mutation{Ref: model.Ref{Source: "tasks"}, Op: model.Create, Item: &model.Item{Title: "New", Status: "todo"}}))
		requireSuccess(t, s.Undo())
		_, _, present := s.Current().Get(model.Ref{Source: "tasks", ID: "BL-2"})
		note := s.HistoryNote()
		if closeInstead && (!present || note != "couldn't delete tasks:BL-2, so it's now done") || !closeInstead && (present || note != "deleted tasks:BL-2") {
			t.Fatalf("close=%v: present=%v note=%q", closeInstead, present, note)
		}
		if err := awaitResult(t, s.Redo()); err == nil {
			t.Fatalf("close=%v: redo recreated an undone create", closeInstead)
		}
	}
}

func TestCreateArchiveUndoAndShutdown(t *testing.T) {
	t.Parallel()
	s, nativeBackend, _ := nativeStore(t)
	requireSuccess(t, s.Mutate(model.Mutation{Ref: model.Ref{Source: "tasks"}, Op: model.Create, Item: &model.Item{Title: "New", Status: "todo"}}))
	requireSuccess(t, s.Undo())
	requireSuccess(t, s.Redo())
	ref := model.Ref{Source: "tasks", ID: "BL-2"}
	i, _, ok := s.Current().Get(ref)
	if !ok || i.Title != "New" {
		t.Fatal("create redo missing")
	}
	requireSuccess(t, s.Mutate(model.Mutation{Ref: ref, ExpectedVersion: i.Version, Op: model.Archive}))
	requireSuccess(t, s.Undo())
	// An external unarchive keeps the version, so the reload must still clear the
	// session's archived mark or the item stays hidden from every projection.
	i, _, _ = s.Current().Get(ref)
	requireSuccess(t, s.Mutate(model.Mutation{Ref: ref, ExpectedVersion: i.Version, Op: model.Archive}))
	i, _, _ = s.Current().Get(ref)
	if _, err := nativeBackend.Apply(context.Background(), model.Mutation{Ref: ref, ExpectedVersion: i.Version, Op: model.Unarchive}); err != nil {
		t.Fatal(err)
	}
	s.Refresh()
	p := engine.NewProjector(context.Background(), storeConfig())
	defer p.Close()
	deadline := time.After(5 * time.Second)
	for visible := false; !visible; {
		p.Request(s.Current(), "id:BL-2")
		select {
		case result := <-p.Results():
			visible = len(result.Groups) == 1 && len(result.Groups[0].Rows) == 1
		case <-deadline:
			t.Fatal("externally unarchived item stays hidden")
		}
	}
	backend := fakeSource(t, "blocked")
	backend.gate = make(chan struct{})
	blocked := engine.OpenStore(context.Background(), storeConfig(), source.Registry{"blocked": backend})
	awaitSnapshot(t, blocked, func(s *engine.Snapshot) bool { return s.Len() == 1 })
	before, _, _ := blocked.Current().Get(model.Ref{Source: "blocked", ID: "BL-1"})
	result := blocked.Mutate(change(before, "Pending"))
	blocked.Close()
	if !errors.Is(awaitResult(t, result), context.Canceled) {
		t.Fatal("shutdown stranded request")
	}
}

// A version mismatch against the current snapshot is a conflict before source
// I/O; it must still carry the displayed and current versions for the UI.
func TestDisplayedVersionConflictRetainsBothVersions(t *testing.T) {
	t.Parallel()
	backend := fakeSource(t, "tasks")
	store := engine.OpenStore(context.Background(), storeConfig(), source.Registry{"tasks": backend})
	defer store.Close()
	ref := model.Ref{Source: "tasks", ID: "BL-1"}
	initial := awaitSnapshot(t, store, func(s *engine.Snapshot) bool { return s.Len() == 1 })
	old, _, _ := initial.Get(ref)
	backend.mu.Lock()
	remote, _, err := backend.doc.Apply(change(old, "Remote"), time.Now())
	if err != nil {
		backend.mu.Unlock()
		t.Fatal(err)
	}
	backend.doc = remote
	backend.mu.Unlock()
	store.Refresh()
	current := awaitSnapshot(t, store, func(s *engine.Snapshot) bool {
		item, _, ok := s.Get(ref)
		return ok && item.Title == "Remote"
	})
	latest, _, _ := current.Get(ref)
	if latest.Version == old.Version {
		t.Fatal("external edit did not change the version")
	}
	if err := awaitResult(t, store.Mutate(change(old, "Local"))); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("stale write result: %v", err)
	}
	item, edit, _ := store.Current().Get(ref)
	if item.Title != "Remote" || edit.Local == nil || edit.Remote == nil || edit.Local.Version != old.Version || edit.Remote.Version != latest.Version {
		t.Fatalf("conflict detail did not retain both versions: item=%+v edit=%+v", item, edit)
	}
	if backend.calls.Load() != 0 {
		t.Fatal("preflight conflict reached the source")
	}
}

// A second key press before the list shows the user's own first edit must not
// be recorded as a sticky conflict on the item; only foreign changes conflict.
func TestStaleOwnEditIsBusyNotConflict(t *testing.T) {
	t.Parallel()
	backend := fakeSource(t, "tasks")
	store := engine.OpenStore(context.Background(), storeConfig(), source.Registry{"tasks": backend})
	defer store.Close()
	ref := model.Ref{Source: "tasks", ID: "BL-1"}
	initial := awaitSnapshot(t, store, func(s *engine.Snapshot) bool { return s.Len() == 1 })
	old, _, _ := initial.Get(ref)
	if err := awaitResult(t, store.Mutate(change(old, "First"))); err != nil {
		t.Fatal(err)
	}
	err := awaitResult(t, store.Mutate(change(old, "Second")))
	if err == nil || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("stale own write result: %v", err)
	}
	if item, edit, _ := store.Current().Get(ref); item.Title != "First" || edit.Error != "" {
		t.Fatalf("own stale edit left state: item=%q edit=%+v", item.Title, edit)
	}
}

// A provider-issued raw inverse must reach its codec rather than the native
// parser, and undo must retain unknown provider fields and Markdown.
func TestBacklogMDStoreUndo(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, dir := range []string{"tasks", "common"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "config.yml"), []byte("statuses: [To Do, In Progress, Done]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "tasks", "task-1 - Original.md")
	original := "---\nid: TASK-1\ntitle: Original\nstatus: To Do\ncreated_date: 2026-10-21 12:00\ncustom: 'keep this'\n---\n\n## Description\n\n<!-- SECTION:DESCRIPTION:BEGIN -->\nUntouched.\n<!-- SECTION:DESCRIPTION:END -->\n"
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := project.Config{Settings: project.Settings{Sources: []project.SourceConfig{{ID: "tasks", Type: "backlog-md", Path: root}}, Statuses: []project.StatusConfig{{Key: "To Do", Name: "To Do", Category: "todo"}}}, Discovery: project.Discovery{ControlRoot: root, CommonDir: filepath.Join(root, "common")}}
	store, err := engine.OpenProjectStore(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ref := model.Ref{Source: "tasks", ID: "TASK-1"}
	initial := awaitSnapshot(t, store, func(s *engine.Snapshot) bool { return s.Len() == 1 })
	item, _, _ := initial.Get(ref)
	requireSuccess(t, store.Mutate(change(item, "Changed")))
	requireSuccess(t, store.Undo())
	data, err := os.ReadFile(path)
	if err != nil || string(data) != original {
		t.Fatalf("undo lost provider bytes: %s %v", data, err)
	}
}

// Catches a refresh indicator that never clears, including after a failed load.
func TestSourceLoadingClearsAfterLoad(t *testing.T) {
	t.Parallel()
	backend := fakeSource(t, "remote")
	gate := make(chan struct{})
	backend.loadGate = gate
	s := engine.OpenStore(context.Background(), storeConfig(), source.Registry{"remote": backend})
	defer s.Close()
	awaitSnapshot(t, s, func(s *engine.Snapshot) bool { return s.Source("remote").Loading })
	close(gate)
	awaitSnapshot(t, s, func(s *engine.Snapshot) bool {
		st := s.Source("remote")
		return st.Coverage == source.Complete && !st.Loading
	})
	backend.mu.Lock()
	backend.loadFailures = 1
	backend.mu.Unlock()
	s.Refresh()
	awaitSnapshot(t, s, func(s *engine.Snapshot) bool {
		st := s.Source("remote")
		return st.Error != "" && !st.Loading
	})
}

// Catches a row disagreeing with its fresh detail read until the next scan, or
// a manual resync that only reruns the provider's change window.
func TestFreshReadsAndManualResync(t *testing.T) {
	t.Parallel()
	backend := fakeSource(t, "tasks")
	dependent := backend.current()
	blocker := dependent
	blocker.Ref.ID, blocker.Status, blocker.Category, blocker.Version = "BL-2", "done", model.Done, "v1"
	dependent.BlockedBy = []model.Ref{blocker.Ref}
	backend.items = []model.Item{dependent, blocker}
	store := engine.OpenStore(context.Background(), storeConfig(), source.Registry{"tasks": backend})
	defer store.Close()
	loaded := awaitSnapshot(t, store, func(s *engine.Snapshot) bool { return s.Len() == 2 })
	projector := engine.NewProjector(context.Background(), storeConfig())
	defer projector.Close()
	readiness := func(snapshot *engine.Snapshot) engine.Readiness {
		projector.Request(snapshot, "id:BL-1")
		select {
		case result := <-projector.Results():
			if result.Error != nil || len(result.Groups) != 1 || len(result.Groups[0].Rows) != 1 {
				t.Fatalf("projection: %+v", result)
			}
			return result.Groups[0].Rows[0].Readiness
		case <-time.After(5 * time.Second):
			t.Fatal("projection timed out")
		}
		return ""
	}
	// A blocker that a fresh read finds gone can no longer satisfy BL-1.
	store.Observe(blocker.Ref, model.Item{}, source.Refuse("not-found", "BL-2"))
	if got := readiness(awaitSnapshot(t, store, func(s *engine.Snapshot) bool { return s != loaded })); got != engine.Unknown {
		t.Fatalf("gone blocker readiness: %s", got)
	}
	reopened := blocker
	reopened.Status, reopened.Category, reopened.Version = "todo", model.Todo, "v2"
	store.Observe(blocker.Ref, reopened, nil)
	snapshot := awaitSnapshot(t, store, func(s *engine.Snapshot) bool { i, _, _ := s.Get(blocker.Ref); return i.Version == "v2" })
	if got := readiness(snapshot); got != engine.Blocked {
		t.Fatalf("fresh open blocker readiness: %s", got)
	}
	store.Refresh()
	awaitSnapshot(t, store, func(*engine.Snapshot) bool {
		backend.mu.Lock()
		defer backend.mu.Unlock()
		return len(backend.received) == 2
	})
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.received[0].Reconcile || !backend.received[1].Reconcile {
		t.Fatalf("only a manual refresh requests reconciliation: %+v", backend.received)
	}
}

// Catches production wiring (StateDir + CacheDir both set, so readSource wraps
// sources in eventSource) dropping Sprints/Reconcile or forcing IncludeArchive
// on a real multi-source Linear + native configuration.
func TestProductionEventSourceLinearSprintsAndReconcile(t *testing.T) {
	testkit.Isolate(t)
	const org, team, user = "10000000-0000-0000-0000-000000000001", "20000000-0000-0000-0000-000000000001", "30000000-0000-0000-0000-000000000001"
	const state, cycle, issue = "40000000-0000-0000-0000-000000000001", "70000000-0000-0000-0000-000000000007", "60000000-0000-0000-0000-000000000001"

	var mu sync.Mutex
	var cycleQueries, archiveQueries, fullReconcileQueries int
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string
			Variables map[string]any
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		q := req.Query
		empty := map[string]any{"nodes": []any{}, "pageInfo": map[string]any{"hasNextPage": false}}
		var data map[string]any
		switch {
		case strings.Contains(q, "viewer{"):
			data = map[string]any{"viewer": map[string]any{"id": user, "active": true, "organization": map[string]string{"id": org}}, "team": map[string]string{"id": team}}
		case strings.Contains(q, "issues("):
			mu.Lock()
			if _, incremental := req.Variables["since"]; !incremental {
				fullReconcileQueries++
			}
			if strings.Contains(q, "cycles(") {
				cycleQueries++
			}
			if includeArchived, _ := req.Variables["includeArchived"].(bool); includeArchived {
				archiveQueries++
			}
			mu.Unlock()
			row := map[string]any{
				"id": issue, "identifier": "ENG-1", "title": "Sprint work",
				"createdAt": "2026-10-20T00:00:00Z", "updatedAt": "2026-10-22T00:00:00Z",
				"team":   map[string]string{"id": team},
				"state":  map[string]string{"id": state, "name": "Todo", "type": "unstarted"},
				"cycle":  map[string]any{"id": cycle, "number": 7},
				"labels": empty, "relations": empty, "inverseRelations": empty, "comments": empty,
			}
			teamData := map[string]any{
				"id":     team,
				"issues": map[string]any{"nodes": []any{row}, "pageInfo": map[string]any{"hasNextPage": false}},
			}
			if strings.Contains(q, "cycles(") {
				teamData["cycles"] = map[string]any{"nodes": []any{map[string]any{"id": cycle, "number": 7, "startsAt": "2026-10-26T00:00:00Z", "endsAt": "2026-11-09T00:00:00Z", "isActive": true}}}
			}
			data = map[string]any{"team": teamData}
		case strings.Contains(q, "i0:issue("):
			row := map[string]any{
				"id": issue, "identifier": "ENG-1", "title": "Sprint work",
				"createdAt": "2026-10-20T00:00:00Z", "updatedAt": "2026-10-22T00:00:00Z",
				"team":   map[string]string{"id": team},
				"state":  map[string]string{"id": state, "name": "Todo", "type": "unstarted"},
				"cycle":  map[string]any{"id": cycle, "number": 7},
				"labels": empty, "relations": empty, "inverseRelations": empty, "comments": empty,
			}
			data = map[string]any{"i0": row}
		case strings.Contains(q, "states("):
			data = map[string]any{"team": map[string]any{"id": team, "states": map[string]any{"nodes": []any{map[string]string{"id": state, "name": "Todo", "type": "unstarted"}}, "pageInfo": map[string]any{"hasNextPage": false}}}}
		default:
			data = map[string]any{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer server.Close()

	u, _ := url.Parse(server.URL)
	original := http.DefaultTransport
	http.DefaultTransport = readRoundTrip(func(r *http.Request) (*http.Response, error) {
		copy := r.Clone(r.Context())
		copy.URL.Host = u.Host
		return server.Client().Transport.RoundTrip(copy)
	})
	t.Cleanup(func() { http.DefaultTransport = original })
	t.Setenv("BL_STORE_LINEAR_TOKEN", "store-linear-test-credential")

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "backlog"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "backlog", "BL-1.md"), []byte("---\nid: BL-1\ntitle: Local\nstatus: "+state+"\ncreated: 2026-10-20T00:00:00Z\nupdated: 2026-10-20T00:00:00Z\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := project.Config{
		Paths:     project.Paths{StateDir: filepath.Join(root, "state"), CacheDir: filepath.Join(root, "cache")},
		Discovery: project.Discovery{ControlRoot: root},
		Settings: project.Settings{
			Project: project.ProjectConfig{ID: "test/prod-wiring"},
			Sources: []project.SourceConfig{
				{ID: "tasks", Type: "native", Path: "backlog", Prefix: "BL"},
				{ID: "lin", Type: "linear", Site: org, Team: team, Account: "test"},
			},
			Statuses: []project.StatusConfig{{Key: state, Category: "todo"}},
			Ready:    project.ReadyConfig{Statuses: []string{state}},
		},
	}
	cfg.Accounts = map[string][]project.AccountConfig{"linear": {{Name: "test", User: user, Env: "BL_STORE_LINEAR_TOKEN"}}}

	// 1. Active LoadReads with sprint query reaches Linear with Sprints=true and IncludeArchive=false.
	snap, err := engine.LoadReads(context.Background(), cfg, false, "sprint:current")
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Query.Sprints) != 1 || snap.Query.Sprints[0].Key != cycle {
		t.Fatalf("LoadReads(sprint:current) sprints = %+v, want cycle %s", snap.Query.Sprints, cycle)
	}
	mu.Lock()
	gotCycles, gotArchive, gotReconciles := cycleQueries, archiveQueries, fullReconcileQueries
	mu.Unlock()
	if gotCycles != 1 || gotArchive != 0 || gotReconciles != 1 {
		t.Fatalf("LoadReads Linear queries: reconciles=%d cycles=%d archive=%d, want 1/1/0", gotReconciles, gotCycles, gotArchive)
	}

	// 2. OpenProjectStore + Refresh forwards Reconcile=true through eventSource without archive loads.
	store, err := engine.OpenProjectStore(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	awaitSnapshot(t, store, func(s *engine.Snapshot) bool {
		lin, tasks := s.Source("lin"), s.Source("tasks")
		return !lin.Initial && !lin.Loading && lin.Coverage != source.Unknown && tasks.Coverage == source.Complete
	})
	mu.Lock()
	beforeRefresh := fullReconcileQueries
	mu.Unlock()
	if beforeRefresh != 1 {
		t.Fatalf("warm OpenProjectStore initial load triggered unexpected full reconcile: %d", beforeRefresh)
	}
	store.Refresh()
	awaitSnapshot(t, store, func(s *engine.Snapshot) bool {
		mu.Lock()
		defer mu.Unlock()
		return fullReconcileQueries > beforeRefresh && !s.Source("lin").Loading
	})
	mu.Lock()
	gotArchive = archiveQueries
	mu.Unlock()
	if gotArchive != 0 {
		t.Fatalf("Store active loads forced includeArchived=%d times, want 0", gotArchive)
	}
}

type noCriteriaSource struct {
	source.Source
}

func (s *noCriteriaSource) Prepare(ctx context.Context, m model.Mutation) (source.Prepared, error) {
	return s.Source.(source.Preparer).Prepare(ctx, m)
}

func (s *noCriteriaSource) Info() source.Info {
	info := s.Source.Info()
	caps := model.Capabilities{}
	for op, ok := range info.Capabilities {
		if op == model.CheckCriterion || op == model.UncheckCriterion || op == model.AddCriterion || op == model.RemoveCriterion || op == model.SetCriterion {
			continue
		}
		caps[op] = ok
	}
	info.Capabilities = caps
	return info
}

// Catches the TUI worker (Store.Mutate / runStep) bypassing evidence.mode
// require, or gating a source that does not support criteria.
func TestEvidenceGateStoreAndNoCriteriaSource(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir := filepath.Join(root, "backlog")
	base, err := native.New(native.Options{
		ID:        "tasks",
		Prefix:    "BL",
		Path:      dir,
		CommonDir: filepath.Join(root, "common"),
		Statuses:  map[string]model.StatusCategory{"todo": model.Todo, "done": model.Done},
	})
	if err != nil {
		t.Fatal(err)
	}
	created, err := base.Apply(context.Background(), model.Mutation{
		Op: model.Create,
		Item: &model.Item{
			Title:    "Worker gate item",
			Status:   "todo",
			Criteria: []model.Criterion{{Text: "Verified check", Checked: true}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	cfg := storeConfig()
	cfg.Project = project.ProjectConfig{ID: "test"}
	cfg.Sources = []project.SourceConfig{{ID: "tasks", Type: "native", Path: dir, Prefix: "BL"}}
	cfg.Evidence = project.EvidenceConfig{Mode: "require"}

	// 1. Native source with criteria: Store.Mutate refuses done with rejected and writes nothing.
	store := engine.OpenStore(context.Background(), cfg, source.Registry{"tasks": base})
	defer store.Close()
	awaitSnapshot(t, store, func(s *engine.Snapshot) bool { return s.Source("tasks").Coverage == source.Complete })

	err = awaitResult(t, store.Mutate(model.Mutation{
		Op:              model.Set,
		Ref:             created.Ref,
		ExpectedVersion: created.Version,
		Field:           "status",
		Value:           "done",
	}))
	if err == nil || engine.ErrorReason(err) != "rejected" || !strings.Contains(err.Error(), "criteria #1") {
		t.Fatalf("Store.Mutate under require = %v, want rejected naming criteria #1", err)
	}
	after, err := base.Read(context.Background(), created.Ref.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != "todo" {
		t.Fatalf("refused Store.Mutate mutated status to %q", after.Status)
	}

	// 2. Source without criteria capability: never gated even under require.
	noCrit := &noCriteriaSource{Source: base}
	store2 := engine.OpenStore(context.Background(), cfg, source.Registry{"tasks": noCrit})
	defer store2.Close()
	awaitSnapshot(t, store2, func(s *engine.Snapshot) bool { return s.Source("tasks").Coverage == source.Complete })

	if err := awaitResult(t, store2.Mutate(model.Mutation{
		Op:              model.Set,
		Ref:             created.Ref,
		ExpectedVersion: after.Version,
		Field:           "status",
		Value:           "done",
	})); err != nil {
		t.Fatalf("source without criteria was gated: %v", err)
	}
	doneItem, err := base.Read(context.Background(), created.Ref.ID)
	if err != nil {
		t.Fatal(err)
	}
	if doneItem.Status != "done" {
		t.Fatalf("source without criteria status = %q, want done", doneItem.Status)
	}
}
