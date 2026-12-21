package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/hooks"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/source"
)

type observationSource struct {
	source.Source
	delta source.Delta
}

func (s observationSource) Info() source.Info { return source.Info{ID: "test"} }
func (s observationSource) Load(context.Context, source.Cursor) (source.Delta, error) {
	return s.delta, nil
}

// A partial scan is not a source failure, but unknown coverage or a malformed
// row must still fail closed instead of authorizing selection from a bad load.
func TestReadObservationCoverage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		coverage source.Coverage
		findings []source.Finding
		wantErr  bool
	}{
		{name: "complete", coverage: source.Complete},
		{name: "partial", coverage: source.Partial},
		{name: "unknown", coverage: source.Unknown, wantErr: true},
		{name: "unspecified", wantErr: true},
		{name: "invalid-partial", coverage: source.Partial, findings: []source.Finding{{Severity: "error", Code: "invalid-frontmatter"}}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := observationSource{delta: source.Delta{Coverage: tc.coverage, Findings: tc.findings}}
			if _, err := loadObservation(context.Background(), backend, source.Cursor{}); (err != nil) != tc.wantErr {
				t.Fatalf("load error = %v, want error %v", err, tc.wantErr)
			}
		})
	}
}

// Events carry no sprint catalog: under ready.sprint, event readiness must keep
// sprint-source items ineligible (never ready for out-of-sprint work) while
// leaving native items in the same project ungated.
func TestGraphReadinessSprintGate(t *testing.T) {
	var cfg project.Config
	cfg.Ready = project.ReadyConfig{Statuses: []string{"todo"}, Sprint: "current"}
	cfg.Sources = []project.SourceConfig{{ID: "tasks", Type: "native"}, {ID: "eng", Type: "linear"}}
	native, linear := model.Ref{Source: "tasks", ID: "BL-1"}, model.Ref{Source: "eng", ID: "ENG-1"}
	got := graphReadiness(cfg, map[model.Ref]graphRecord{
		native: {Ref: native, Category: model.Todo},
		linear: {Ref: linear, Category: model.Todo},
	})
	if got[native].Readiness != Ready || got[linear].Readiness != Ineligible || got[linear].Reasons[0].Code != "sprint" {
		t.Fatalf("native %+v, linear %+v", got[native], got[linear])
	}
}

// Catches a session reported done for touching a closed item, a claim-only
// session (another host) dropped, a lapsed claim shown open, and an event-log
// failure hiding the claim history beside it.
func TestItemSessionsFold(t *testing.T) {
	t.Parallel()
	at := func(m int) time.Time { return time.Unix(int64(m)*60, 0) }
	todo, done := map[string]any{"category": "todo"}, map[string]any{"category": "done"}
	events := []hooks.Event{
		{Time: at(1), Type: "item.updated", Item: todo, Session: &hooks.Session{ID: "a", Agent: "claude", AgentSession: "h", CWD: "/repo"}},
		{Time: at(2), Type: "item.updated", Item: done, Changes: map[string]hooks.Change{"category": {From: "todo", To: "done"}}, Session: &hooks.Session{ID: "a", CWD: "/wt"}},
		{Time: at(3), Type: "item.updated", Item: done, Session: &hooks.Session{ID: "c"}},
		{Time: at(4), Type: "claim.released", Item: done, Session: &hooks.Session{ID: "c"}},
	}
	claims := []model.ClaimEpoch{
		{ID: "k1", Session: "b", Agent: "me@other", AcquiredAt: at(0), ExpiresAt: at(5)},
		{ID: "k2", Session: "c", AcquiredAt: at(3), EndedAt: at(4), EndReason: "released"},
		{ID: "k3", Session: "d", Agent: "pi", AcquiredAt: at(4), EndedAt: at(5), EndReason: "transferred"},
	}
	got := foldSessions(events, claims, at(10))
	summary := []string{}
	for _, s := range got {
		summary = append(summary, s.ID+"|"+s.Agent+"|"+s.CWD+"|"+strings.Join(s.Phases, ",")+"|"+s.Ended)
	}
	if want := []string{"b||||lapsed", "a|claude|/wt|todo,done|done", "c|||done|released", "d||||transferred"}; !slices.Equal(summary, want) {
		t.Fatalf("sessions:\n%q\nwant\n%q", summary, want)
	}
	if got[0].Claim == nil || got[0].Claim.Agent != "me@other" || !got[0].LastSeen.Equal(at(0)) {
		t.Fatalf("claim-only session: %+v", got[0])
	}
	cfg := project.Config{Paths: project.Paths{StateDir: filepath.Join(t.TempDir(), "file")}}
	if err := os.WriteFile(cfg.Paths.StateDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	sessions, message := ItemSessions(context.Background(), cfg, model.Item{Ref: model.Ref{Source: "tasks", ID: "BL-1"}}, claims)
	if len(sessions) != 3 || !strings.HasPrefix(message, "event history unavailable: ") {
		t.Fatalf("failed read: %+v %q", sessions, message)
	}
}

// Catches providerCredentialsFor allocating a fresh Credentials per source or
// forge, which defeats helper serialization and read-token caching across them.
func TestProviderCredentialsForSharesByPaths(t *testing.T) {
	t.Parallel()
	stateA, cacheA := t.TempDir(), t.TempDir()
	stateB, cacheB := t.TempDir(), t.TempDir()
	cfgA1 := project.Config{Paths: project.Paths{StateDir: stateA, CacheDir: cacheA}}
	cfgA2 := project.Config{Paths: project.Paths{StateDir: filepath.Join(stateA, "."), CacheDir: filepath.Join(cacheA, ".")}}
	cfgB := project.Config{Paths: project.Paths{StateDir: stateB, CacheDir: cacheB}}

	const workers = 8
	got := make([]any, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				got[idx] = providerCredentialsFor(cfgA1)
			} else {
				got[idx] = providerCredentialsFor(cfgA2)
			}
		}(i)
	}
	wg.Wait()
	for i := 1; i < workers; i++ {
		if got[i] != got[0] {
			t.Fatalf("worker %d received distinct Credentials for same StateDir/CacheDir", i)
		}
	}
	if other := providerCredentialsFor(cfgB); other == got[0] {
		t.Fatal("distinct StateDir/CacheDir shared the same Credentials")
	}
}

type spySource struct {
	mu              sync.Mutex
	id              string
	kind            string
	items           []model.Item
	archivedItems   []model.Item
	omitArchivedMap bool
	revision        string
	cursors         []source.Cursor
	loadStarted     chan struct{}
	releaseLoad     <-chan struct{}
	startedOnce     sync.Once
}

func (s *spySource) Info() source.Info { return source.Info{ID: s.id, Kind: s.kind} }
func (s *spySource) Load(ctx context.Context, c source.Cursor) (source.Delta, error) {
	if s.loadStarted != nil {
		s.startedOnce.Do(func() { close(s.loadStarted) })
	}
	if s.releaseLoad != nil {
		select {
		case <-s.releaseLoad:
		case <-ctx.Done():
			return source.Delta{}, ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cursors = append(s.cursors, c)
	delta := source.Delta{
		Coverage: source.Complete,
		Cursor:   source.Cursor{Value: s.revision, IncludeArchive: c.IncludeArchive, Sprints: c.Sprints},
	}
	delta.Items = append(delta.Items, s.items...)
	if !s.omitArchivedMap {
		delta.Archived = map[model.Ref]bool{}
	}
	if c.IncludeArchive {
		for _, item := range s.archivedItems {
			delta.Items = append(delta.Items, item)
			if delta.Archived != nil {
				delta.Archived[item.Ref] = true
			}
		}
	}
	return delta, nil
}
func (s *spySource) Read(context.Context, string) (model.Item, error) {
	return model.Item{}, source.Refuse("not-found", "unused")
}
func (s *spySource) Apply(context.Context, model.Mutation) (model.Item, error) {
	return model.Item{}, source.Refuse("unavailable", "unused")
}
func (s *spySource) recorded() []source.Cursor {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]source.Cursor(nil), s.cursors...)
}
func (s *spySource) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cursors = nil
}

func withSpySources(t *testing.T, sources map[string]*spySource, constructs *atomic.Int32) {
	t.Helper()
	prev := openRawSource
	openRawSource = func(cfg project.Config, c project.SourceConfig) (source.Source, error) {
		if constructs != nil {
			constructs.Add(1)
		}
		if s, ok := sources[c.ID]; ok {
			return s, nil
		}
		return prev(cfg, c)
	}
	t.Cleanup(func() { openRawSource = prev })
}

func eventTestConfig(t *testing.T, sources ...project.SourceConfig) project.Config {
	t.Helper()
	root := t.TempDir()
	return project.Config{
		Paths: project.Paths{
			StateDir: filepath.Join(root, "state"),
			CacheDir: filepath.Join(root, "cache"),
		},
		Discovery: project.Discovery{ControlRoot: root},
		Settings: project.Settings{
			Project:  project.ProjectConfig{ID: "test/events"},
			Sources:  sources,
			Statuses: []project.StatusConfig{{Key: "todo", Category: "todo"}, {Key: "done", Category: "done"}},
			Ready:    project.ReadyConfig{Statuses: []string{"todo"}, SatisfiedBy: []string{"done"}},
		},
	}
}

// Catches production eventSource wiring dropping Cursor.Sprints/Reconcile,
// forcing IncludeArchive: true on active reads, pre-loading active items when
// delta.Archived is already populated, and O(S^2) multi-source loads.
func TestEventSourceCursorForwardingAndLinearLoads(t *testing.T) {
	s1 := &spySource{
		id:            "eng",
		kind:          "linear",
		revision:      "r1",
		items:         []model.Item{{Ref: model.Ref{Source: "eng", ID: "ENG-1"}, Title: "Active", Status: "todo", Category: model.Todo, Version: "v1"}},
		archivedItems: []model.Item{{Ref: model.Ref{Source: "eng", ID: "ENG-2"}, Title: "Archived", Status: "done", Category: model.Done, Version: "v1"}},
	}
	s2 := &spySource{
		id:            "tasks",
		kind:          "native",
		revision:      "r1",
		items:         []model.Item{{Ref: model.Ref{Source: "tasks", ID: "BL-1"}, Title: "Task", Status: "todo", Category: model.Todo, Version: "v1"}},
		archivedItems: []model.Item{{Ref: model.Ref{Source: "tasks", ID: "BL-2"}, Title: "Old", Status: "done", Category: model.Done, Version: "v1"}},
	}
	s3 := &spySource{
		id:              "legacy",
		kind:            "external",
		revision:        "r1",
		omitArchivedMap: true,
		items:           []model.Item{{Ref: model.Ref{Source: "legacy", ID: "EX-1"}, Title: "Ext", Status: "todo", Category: model.Todo, Version: "v1"}},
		archivedItems:   []model.Item{{Ref: model.Ref{Source: "legacy", ID: "EX-2"}, Title: "ExtOld", Status: "done", Category: model.Done, Version: "v1"}},
	}
	var constructs atomic.Int32
	withSpySources(t, map[string]*spySource{"eng": s1, "tasks": s2, "legacy": s3}, &constructs)
	cfg := eventTestConfig(t,
		project.SourceConfig{ID: "eng", Type: "linear"},
		project.SourceConfig{ID: "tasks", Type: "native"},
		project.SourceConfig{ID: "legacy", Type: "external"},
	)

	// Active-only LoadReads without sprints: 1 Load per source (O(S)), IncludeArchive=false, Sprints=false.
	if _, err := LoadReads(context.Background(), cfg, false); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*spySource{s1, s2, s3} {
		got := s.recorded()
		if len(got) != 1 || got[0].IncludeArchive || got[0].Sprints {
			t.Fatalf("active LoadReads(%s) cursors = %+v, want 1 load with IncludeArchive=false Sprints=false", s.id, got)
		}
		s.reset()
	}

	// LoadReads with sprint query: Sprints=true reaches underlying sources, IncludeArchive=false.
	if _, err := LoadReads(context.Background(), cfg, false, "sprint:current"); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*spySource{s1, s2, s3} {
		got := s.recorded()
		if len(got) != 1 || got[0].IncludeArchive || !got[0].Sprints {
			t.Fatalf("sprint LoadReads(%s) cursors = %+v, want 1 load with Sprints=true IncludeArchive=false", s.id, got)
		}
		s.reset()
	}

	// LoadReads with archived=true: 1 Load for sources populating delta.Archived, fallback only for omitArchivedMap.
	snap, err := LoadReads(context.Background(), cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []*spySource{s1, s2} {
		got := s.recorded()
		if len(got) != 1 || !got[0].IncludeArchive {
			t.Fatalf("archived LoadReads(%s) cursors = %+v, want 1 load with IncludeArchive=true", s.id, got)
		}
		s.reset()
	}
	if got := s3.recorded(); len(got) != 2 || !got[0].IncludeArchive || got[1].IncludeArchive {
		t.Fatalf("archived fallback(%s) cursors = %+v, want [IncludeArchive=true, IncludeArchive=false]", s3.id, got)
	}
	if !snap.Query.States[model.Ref{Source: "legacy", ID: "EX-2"}].Archived || snap.Query.States[model.Ref{Source: "legacy", ID: "EX-1"}].Archived {
		t.Fatalf("fallback archived classification wrong: %+v", snap.Query.States)
	}
	s3.reset()

	// OpenProjectStore through production wiring (readSource -> eventSource):
	// O(S) loads, backend instance reuse, Reconcile and Sprints forwarded.
	constructs.Store(0)
	store, err := OpenProjectStore(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	waitFor := func(pred func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if pred() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("timed out waiting for store loads")
	}
	waitFor(func() bool {
		return len(s1.recorded()) == 1 && len(s2.recorded()) == 1 && len(s3.recorded()) == 1
	})
	if constructs.Load() != 3 {
		t.Fatalf("OpenProjectStore constructed %d backends, want 3 (reused)", constructs.Load())
	}
	for _, s := range []*spySource{s1, s2, s3} {
		got := s.recorded()[0]
		if got.IncludeArchive || got.Reconcile || got.Sprints {
			t.Fatalf("store initial(%s) cursor = %+v, want all false", s.id, got)
		}
	}

	store.Refresh()
	waitFor(func() bool {
		return len(s1.recorded()) == 2 && len(s2.recorded()) == 2 && len(s3.recorded()) == 2
	})
	if constructs.Load() != 3 {
		t.Fatalf("store.Refresh constructed extra backends: %d", constructs.Load())
	}
	for _, s := range []*spySource{s1, s2, s3} {
		got := s.recorded()[1]
		if !got.Reconcile || got.IncludeArchive || got.Sprints {
			t.Fatalf("store.Refresh(%s) cursor = %+v, want Reconcile=true only", s.id, got)
		}
	}

	store.UseSprints()
	waitFor(func() bool {
		return len(s1.recorded()) == 3 && len(s2.recorded()) == 3 && len(s3.recorded()) == 3
	})
	for _, s := range []*spySource{s1, s2, s3} {
		got := s.recorded()[2]
		if !got.Sprints || !got.Reconcile || got.IncludeArchive {
			t.Fatalf("store.UseSprints(%s) cursor = %+v, want Sprints=true Reconcile=true IncludeArchive=false", s.id, got)
		}
	}
}

// Catches holding the exclusive events/<hash>/lock flock across slow source
// disk/network I/O, which blocks concurrent CLI/MCP/TUI event transactions.
func TestEventLoadRunsIOOutsideEventLock(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	slow := &spySource{
		id:          "remote",
		kind:        "linear",
		revision:    "r1",
		items:       []model.Item{{Ref: model.Ref{Source: "remote", ID: "ENG-1"}, Title: "Slow", Status: "todo", Category: model.Todo, Version: "v1"}},
		loadStarted: started,
		releaseLoad: release,
	}
	withSpySources(t, map[string]*spySource{"remote": slow}, nil)
	cfg := eventTestConfig(t, project.SourceConfig{ID: "remote", Type: "linear"})

	backend, err := readSource(cfg, cfg.Sources[0])
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := backend.Load(context.Background(), source.Cursor{})
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("backend.Load did not start")
	}

	// While backend.Load is blocked in I/O, the exclusive event lock must be free.
	lockCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := hooks.New(cfg.Paths.StateDir, cfg.Project.ID).Update(lockCtx, func(*hooks.Transaction) error {
		return nil
	}); err != nil {
		close(release)
		t.Fatalf("event lock blocked during source Load I/O: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// Catches false deletion events on active-only reads, missing archive/deletion
// events on archive-inclusive reads, broken cross-source readiness events on
// single-source refresh, and duplicate events across repeated reads.
func TestEventReconciliationCrossSourceAndArchiveSafety(t *testing.T) {
	blocker := model.Item{Ref: model.Ref{Source: "issues", ID: "GH-1"}, Title: "Blocker", Status: "todo", Category: model.Todo, Version: "v1"}
	blocked := model.Item{Ref: model.Ref{Source: "tasks", ID: "BL-1"}, Title: "Blocked", Status: "todo", Category: model.Todo, BlockedBy: []model.Ref{blocker.Ref}, Version: "v1"}
	toArchive := model.Item{Ref: model.Ref{Source: "tasks", ID: "BL-2"}, Title: "ArchiveMe", Status: "todo", Category: model.Todo, Version: "v1"}
	preArchived := model.Item{Ref: model.Ref{Source: "tasks", ID: "BL-9"}, Title: "AlreadyArchived", Status: "done", Category: model.Done, Version: "v1"}

	tasks := &spySource{id: "tasks", kind: "native", revision: "t1", items: []model.Item{blocked, toArchive}, archivedItems: []model.Item{preArchived}}
	issues := &spySource{id: "issues", kind: "github", revision: "g1", items: []model.Item{blocker}}
	withSpySources(t, map[string]*spySource{"tasks": tasks, "issues": issues}, nil)
	cfg := eventTestConfig(t,
		project.SourceConfig{ID: "tasks", Type: "native"},
		project.SourceConfig{ID: "issues", Type: "github"},
	)
	readAll := func() []hooks.Event {
		t.Helper()
		events, err := hooks.New(cfg.Paths.StateDir, cfg.Project.ID).Read(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		return events
	}

	// 1. Initial active-only load establishes baseline with 0 events, and a
	// subsequent archive-inclusive load must NOT emit false item.archived events
	// for pre-existing archived item BL-9.
	if _, err := LoadReads(context.Background(), cfg, false); err != nil {
		t.Fatal(err)
	}
	if got := readAll(); len(got) != 0 {
		t.Fatalf("initial baseline emitted %d events: %+v", len(got), got)
	}
	if _, err := LoadReads(context.Background(), cfg, true); err != nil {
		t.Fatal(err)
	}
	if got := readAll(); len(got) != 0 {
		t.Fatalf("first archive-inclusive load emitted false events for pre-existing archive: %+v", got)
	}

	// 2. External archive of BL-2: active-only read must NOT emit a false deletion.
	tasks.mu.Lock()
	tasks.items = []model.Item{blocked}
	tasks.archivedItems = []model.Item{preArchived, toArchive}
	tasks.revision = "t2"
	tasks.mu.Unlock()
	if _, err := LoadReads(context.Background(), cfg, false); err != nil {
		t.Fatal(err)
	}
	if got := readAll(); len(got) != 0 {
		t.Fatalf("active-only read after external archive emitted false events: %+v", got)
	}

	// 3. Archive-inclusive read detects BL-2 archived (once, deduplicated on repeat).
	if _, err := LoadReads(context.Background(), cfg, true); err != nil {
		t.Fatal(err)
	}
	events := readAll()
	if len(events) != 2 {
		// item.archived + item.readiness (ready -> ineligible)
		t.Fatalf("expected archived + readiness events, got %d: %+v", len(events), events)
	}
	if events[0].Type != "item.archived" || events[0].Ref != "tasks:BL-2" || events[0].Changes["archived"].To != true {
		t.Fatalf("unexpected archive event: %+v", events[0])
	}
	if _, err := LoadReads(context.Background(), cfg, true); err != nil {
		t.Fatal(err)
	}
	if got := readAll(); len(got) != len(events) {
		t.Fatalf("repeated archived read duplicated events: %d -> %d", len(events), len(got))
	}

	// 4. External deletion of BL-2: archive-inclusive read emits present: true -> false.
	tasks.mu.Lock()
	tasks.archivedItems = []model.Item{preArchived}
	tasks.revision = "t3"
	tasks.mu.Unlock()
	before := len(readAll())
	if _, err := LoadReads(context.Background(), cfg, true); err != nil {
		t.Fatal(err)
	}
	added := readAll()[before:]
	if len(added) != 1 || added[0].Type != "item.archived" || added[0].Ref != "tasks:BL-2" || added[0].Changes["present"].To != false {
		t.Fatalf("expected deletion event, got %+v", added)
	}

	// 5. Single-source refresh of issues (GH-1 todo -> done) via eventSource.Load
	// emits item.updated on issues:GH-1 AND cross-source item.readiness on tasks:BL-1
	// without reloading tasks.
	tasks.reset()
	issues.mu.Lock()
	blockerDone := blocker
	blockerDone.Status, blockerDone.Category, blockerDone.Version = "done", model.Done, "v2"
	issues.items = []model.Item{blockerDone}
	issues.revision = "g2"
	issues.mu.Unlock()
	before = len(readAll())
	issueSource, err := readSource(cfg, cfg.Sources[1])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := issueSource.Load(context.Background(), source.Cursor{}); err != nil {
		t.Fatal(err)
	}
	if len(tasks.recorded()) != 0 {
		t.Fatalf("single-source eventSource.Load reloaded peer source tasks: %+v", tasks.recorded())
	}
	added = readAll()[before:]
	seen := map[string]hooks.Event{}
	for _, e := range added {
		seen[e.Type+" "+e.Ref] = e
	}
	if len(added) != 3 || seen["item.updated issues:GH-1"].Type == "" || seen["item.readiness issues:GH-1"].Type == "" || seen["item.readiness tasks:BL-1"].Changes["readiness"].To != "ready" {
		t.Fatalf("cross-source single-refresh events wrong: %+v", added)
	}

	// 6. Creating tasks:BL-3 and running LoadReads emits only item.created for BL-3 (no duplicates).
	tasks.mu.Lock()
	tasks.items = append(tasks.items, model.Item{Ref: model.Ref{Source: "tasks", ID: "BL-3"}, Title: "Created", Status: "todo", Category: model.Todo, Version: "v1"})
	tasks.revision = "t4"
	tasks.mu.Unlock()
	before = len(readAll())
	if _, err := LoadReads(context.Background(), cfg, false); err != nil {
		t.Fatal(err)
	}
	added = readAll()[before:]
	if len(added) != 1 || added[0].Type != "item.created" || added[0].Ref != "tasks:BL-3" {
		t.Fatalf("expected single item.created for BL-3, got %+v", added)
	}

	// 7. A stale in-flight load that started before a newer commit must not
	// overwrite the baseline or emit a reversed transition.
	staleSeq := readEventSourceSeq(context.Background(), cfg, "tasks")
	staleSnap := source.Delta{
		Coverage: source.Complete,
		Cursor:   source.Cursor{Value: "t4"},
		Items:    append([]model.Item(nil), tasks.items...),
		Archived: map[model.Ref]bool{},
	}
	tasks.mu.Lock()
	updated := tasks.items[len(tasks.items)-1]
	updated.Status, updated.Category, updated.Version = "done", model.Done, "v2"
	tasks.items[len(tasks.items)-1] = updated
	tasks.revision = "t5"
	tasks.mu.Unlock()
	if _, err := LoadReads(context.Background(), cfg, false); err != nil {
		t.Fatal(err)
	}
	afterNew := len(readAll())
	if err := reconcileEventDeltas(context.Background(), cfg, map[string]eventDelta{
		"tasks": {Delta: staleSnap, IncludeArchive: false, HasSeq: true, BaselineSeq: staleSeq},
	}); err != nil {
		t.Fatal(err)
	}
	if got := readAll(); len(got) != afterNew {
		t.Fatalf("stale in-flight load emitted reversed events: %+v", got[afterNew:])
	}
}

// Catches a corrupt disposable cache/events/<hash>.sqlite (or WAL sidecar)
// permanently breaking LoadReads and ApplyWrite instead of rebuilding cleanly.
func TestEventDBCorruptionRecovery(t *testing.T) {
	ctx := context.Background()
	cfg := eventTestConfig(t, project.SourceConfig{
		ID:     "tasks",
		Type:   "native",
		Path:   "backlog",
		Prefix: "BL",
	})
	if err := os.MkdirAll(filepath.Join(cfg.Discovery.ControlRoot, "backlog"), 0o700); err != nil {
		t.Fatal(err)
	}

	// Verify openEventDB configures busy_timeout=5000, WAL, and synchronous=NORMAL.
	dbPath := eventDBPath(cfg)
	db, err := openEventDB(ctx, dbPath)
	if err != nil {
		t.Fatalf("openEventDB: %v", err)
	}
	var busyTimeout, synchronous int
	var journalMode string
	if err := db.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&busyTimeout); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journalMode); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&synchronous); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if busyTimeout != 5000 || strings.ToLower(journalMode) != "wal" || synchronous != 1 {
		t.Fatalf("pragmas = (busy_timeout=%d, journal_mode=%q, synchronous=%d), want (5000, wal, 1)", busyTimeout, journalMode, synchronous)
	}

	// Seed an initial item and establish the event baseline.
	created, err := ApplyWrite(ctx, cfg, model.Mutation{
		Op:   model.Create,
		Ref:  model.Ref{Source: "tasks"},
		Item: &model.Item{Title: "Recoverable", Status: "todo"},
	})
	if err != nil {
		t.Fatalf("initial ApplyWrite: %v", err)
	}
	if _, err := LoadReads(ctx, cfg, false); err != nil {
		t.Fatalf("initial LoadReads: %v", err)
	}
	if needsEventBaseline(ctx, cfg, "tasks") {
		t.Fatal("expected initialized event baseline after initial LoadReads")
	}

	corruptDB := func() {
		t.Helper()
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if err := os.WriteFile(dbPath+suffix, []byte("not a sqlite database\x00corrupt"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}

	// 1. Corrupt DB + sidecars; next LoadReads must recover and rebuild baseline.
	corruptDB()
	snap, err := LoadReads(ctx, cfg, false)
	if err != nil {
		t.Fatalf("LoadReads after corruption failed: %v", err)
	}
	if len(snap.Query.Items) != 1 || snap.Query.Items[0].Ref != created.Ref {
		t.Fatalf("LoadReads items after corruption = %+v, want [%v]", snap.Query.Items, created.Ref)
	}
	if needsEventBaseline(ctx, cfg, "tasks") {
		t.Fatal("event baseline was not rebuilt by LoadReads after corruption")
	}

	// 2. Corrupt DB + sidecars again; next ApplyWrite must recover, mutate, and rebuild baseline.
	corruptDB()
	updated, err := ApplyWrite(ctx, cfg, model.Mutation{
		Op:              model.Set,
		Ref:             created.Ref,
		Field:           "status",
		Value:           "done",
		ExpectedVersion: created.Version,
	})
	if err != nil {
		t.Fatalf("ApplyWrite after corruption failed: %v", err)
	}
	if updated.Status != "done" {
		t.Fatalf("updated status = %q, want done", updated.Status)
	}
	if needsEventBaseline(ctx, cfg, "tasks") {
		t.Fatal("event baseline was not rebuilt by ApplyWrite after corruption")
	}
}

// Catches usage vs not-found refusal regressions and broken cursor handoff
// when ReadEvents/ReadEventsSince start from a time cutoff or duration.
func TestReadEventsSince(t *testing.T) {
	ctx := context.Background()
	cfg := eventTestConfig(t)
	log := hooks.New(cfg.Paths.StateDir, cfg.Project.ID)
	if err := os.MkdirAll(log.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	fixtures := []hooks.Event{
		{SchemaVersion: 1, ID: "01K8JHW1J00000000000000001", Type: "item.updated", Time: base.Add(-24 * time.Hour), Ref: "tasks:BL-1", Versions: []string{"1"}},
		{SchemaVersion: 1, ID: "01K8JHW1J00000000000000002", Type: "item.updated", Time: base, Ref: "tasks:BL-2", Versions: []string{"2"}},
		{SchemaVersion: 1, ID: "01K8JHW1J00000000000000003", Type: "item.created", Time: base.Add(time.Hour), Ref: "tasks:BL-3", Versions: []string{"3"}},
		{SchemaVersion: 1, ID: "01K8JHW1J00000000000000004", Type: "item.updated", Time: base.Add(2 * time.Hour), Ref: "tasks:BL-4", Versions: []string{"4"}},
	}
	var buf bytes.Buffer
	for _, e := range fixtures {
		line, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(log.Dir, "current.jsonl"), buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	all := func(hooks.Event) bool { return true }

	for _, invalid := range []string{"0h", "-1h", "2026-02-30"} {
		_, err := ReadEvents(ctx, cfg, invalid, all, 0)
		var refusal *source.Error
		if !errors.As(err, &refusal) || refusal.Reason != "usage" {
			t.Fatalf("ReadEvents(%q) err = %v, want usage refusal", invalid, err)
		}
	}
	{
		_, err := ReadEvents(ctx, cfg, "01ZZZZZZZZZZZZZZZZZZZZZZZZ", all, 0)
		var refusal *source.Error
		if !errors.As(err, &refusal) || refusal.Reason != "not-found" {
			t.Fatalf("ReadEvents(unknown) err = %v, want not-found refusal", err)
		}
	}

	// Paging from a time cutoff hands off an event-ID cursor for subsequent reads.
	page1, err := ReadEventsSince(ctx, cfg, hooks.Since{Time: base}, base.Add(3*time.Hour), func(e hooks.Event) bool {
		return e.Type == "item.updated"
	}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(page1.Events) != 1 || page1.Events[0].ID != fixtures[1].ID || page1.Cursor != fixtures[2].ID || !page1.More {
		t.Fatalf("page1 = %+v, want [2] cursor=3 more=true", page1)
	}
	page2, err := ReadEvents(ctx, cfg, page1.Cursor, func(e hooks.Event) bool {
		return e.Type == "item.updated"
	}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(page2.Events) != 1 || page2.Events[0].ID != fixtures[3].ID || page2.Cursor != fixtures[3].ID || page2.More {
		t.Fatalf("page2 = %+v, want [4] cursor=4 more=false", page2)
	}

	// Non-future cutoff after all logged events returns the latest event ID as cursor.
	emptyPast, err := ReadEventsSince(ctx, cfg, hooks.Since{Time: base.Add(3 * time.Hour)}, base.Add(4*time.Hour), all, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(emptyPast.Events) != 0 || emptyPast.Cursor != fixtures[3].ID || emptyPast.More {
		t.Fatalf("emptyPast = %+v, want [] cursor=4", emptyPast)
	}

	// Future cutoff with no matching events must NOT advance cursor to an older event.
	emptyFuture, err := ReadEventsSince(ctx, cfg, hooks.Since{Time: base.Add(10 * time.Hour)}, base.Add(4*time.Hour), all, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(emptyFuture.Events) != 0 || emptyFuture.Cursor != "" {
		t.Fatalf("emptyFuture = %+v, want [] cursor=\"\"", emptyFuture)
	}
}

// Catches an upgrade that populates Started/Closed over an existing cache
// emitting spurious item.updated events for unchanged remote items.
func TestUpgradeFlowTimesEmitsNoUpdatedEvent(t *testing.T) {
	ctx := context.Background()
	base := model.Item{
		Ref:      model.Ref{Source: "lin", ID: "ENG-1"},
		Title:    "Unchanged closed issue",
		Status:   "done",
		Category: model.Done,
		Created:  time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC),
		Updated:  time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC),
	}
	// Fingerprint excludes Started/Closed (json:",omitzero" stays absent while zero).
	beforeJSON, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	preUpgrade := base
	preUpgrade.Version = fmt.Sprintf("%x", sha256.Sum256(beforeJSON))

	lin := &spySource{id: "lin", kind: "linear", revision: "r1", items: []model.Item{preUpgrade}}
	withSpySources(t, map[string]*spySource{"lin": lin}, nil)
	cfg := eventTestConfig(t, project.SourceConfig{ID: "lin", Type: "linear"})

	if _, err := LoadReads(ctx, cfg, false); err != nil {
		t.Fatal(err)
	}

	// Simulate post-upgrade refetch returning the same unchanged item with
	// Started and Closed populated; version stays identical.
	postUpgrade := preUpgrade
	postUpgrade.Started = time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	postUpgrade.Closed = time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)
	lin.mu.Lock()
	lin.items = []model.Item{postUpgrade}
	lin.revision = "r2"
	lin.mu.Unlock()

	snap, err := LoadReads(ctx, cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Query.Items) != 1 || !snap.Query.Items[0].Started.Equal(postUpgrade.Started) || !snap.Query.Items[0].Closed.Equal(postUpgrade.Closed) {
		t.Fatalf("post-upgrade item missing flow times: %+v", snap.Query.Items)
	}
	events, err := hooks.New(cfg.Paths.StateDir, cfg.Project.ID).Read(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		if ev.Type == "item.updated" {
			t.Fatalf("upgrade emitted spurious item.updated event: %+v", ev)
		}
	}
	// Started and Closed are stats-only and must not leak into hook event payloads or changes.
	payload := eventItemData(postUpgrade)
	if _, hasStarted := payload["started"]; hasStarted {
		t.Fatalf("eventItemData leaked started: %+v", payload)
	}
	if _, hasClosed := payload["closed"]; hasClosed {
		t.Fatalf("eventItemData leaked closed: %+v", payload)
	}
	if changes := itemChanges(preUpgrade, postUpgrade); len(changes) != 0 {
		t.Fatalf("itemChanges leaked flow timestamps: %+v", changes)
	}
}
