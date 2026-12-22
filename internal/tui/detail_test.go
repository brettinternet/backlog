package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/brettinternet/backlog/internal/changes"
	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/history"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/source"
	"github.com/brettinternet/backlog/internal/tour"
	"github.com/charmbracelet/x/ansi"
)

func detailFixture(t *testing.T, count int, render func(string, int) (string, error)) Model {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	m := New(Options{Context: ctx, NoColor: true, Project: "fixture", Render: render,
		Milestones: []project.Milestone{{Key: "m-1", Name: "TUI"}},
		Read: func(_ context.Context, ref model.Ref) (model.Item, error) {
			return model.Item{Ref: ref, Version: "v1", Title: "Detail fixture", Status: "todo", Category: model.Todo, Priority: model.High,
				Milestone: "m-1", Description: "# Description\n\nA **selected** item. 修正 🚀", Criteria: []model.Criterion{{Text: "Keep input responsive", Checked: true, Evidence: "counter"}}, DoD: []model.Criterion{{Text: "CI passes"}}, Plan: "Implement detail", Notes: "Verified asynchronously", Comments: []model.Comment{{Author: "brett", Body: "Looks good"}}}, nil
		}})
	m.width = 120
	group := engine.RowGroup{Value: "todo"}
	for i := 0; i < count; i++ {
		group.Rows = append(group.Rows, engine.Row{Ref: model.Ref{Source: "tasks", ID: fmt.Sprintf("BL-%d", i+1)}, Version: "v1", Title: fmt.Sprintf("Item %d", i+1), Status: "todo", Category: model.Todo, Priority: model.High, Readiness: engine.Ready, ReadinessReason: "all readiness checks pass", CriteriaDone: 1, CriteriaTotal: 2, Comments: 1})
	}
	m.data = prepareGroupedRows([]engine.RowGroup{group}, nil, false, "", nil)
	m.data.widths = measure(m.data.rows, nil)
	return m
}
func detailKey(m Model, code rune, mod tea.KeyMod) (Model, tea.Cmd) {
	next, cmd := m.Update(tea.KeyPressMsg{Code: code, Mod: mod})
	return next.(Model), cmd
}

// settleDetail skips the settle timer, not the worker: it submits the current
// request unless a tab change already did, and applies the worker's answer.
func settleDetail(t *testing.T, m Model) Model {
	t.Helper()
	if _, ok := m.selectedRow(); !ok {
		t.Fatal("no selected item")
	}
	if m.detailSubmitted != m.detailGeneration {
		m.submitDetail(false)
	}
	for {
		select {
		case result := <-m.detailWorker.results:
			next, _ := m.Update(detailResultMsg(result))
			m = next.(Model)
			if result.generation != m.detailGeneration {
				continue
			}
		case <-time.After(5 * time.Second):
			t.Fatal("detail never settled")
		}
		break
	}
	if m.detailError != "" {
		t.Fatal(m.detailError)
	}
	return m
}

// A held key must not enqueue one render per row, nor leave the header/cursor behind.
func TestDetailHeldNavigation(t *testing.T) {
	t.Parallel()
	var renders, reads atomic.Int32
	m := detailFixture(t, 10000, func(body string, _ int) (string, error) { renders.Add(1); return body, nil })
	read := m.detailWorker.read
	m.detailWorker.read = func(ctx context.Context, ref model.Ref) (model.Item, error) { reads.Add(1); return read(ctx, ref) }
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m) // opening renders at once
	m, _ = detailKey(m, 'h', 0)
	renders.Store(0)
	reads.Store(0)
	for i := 1; i < 10000; i++ {
		var cmd tea.Cmd
		m, cmd = detailKey(m, 'j', 0)
		// Only the first move starts timers: settling and the loading delay.
		if cmd != nil && i > 1 {
			t.Fatal("held navigation spawned extra settle timers")
		}
		if header := detailHeader(m); !strings.Contains(header, fmt.Sprintf("BL-%d ", i+1)) || !strings.Contains(header, fmt.Sprintf("Item %d", i+1)) {
			t.Fatal("header lagged selection")
		}
		if m.selected >= m.top+m.page() {
			t.Fatal("cursor left viewport")
		}
	}
	if renders.Load() != 0 || reads.Load() != 0 {
		t.Fatal("navigation performed detail work")
	}
	next, _ := m.Update(detailDue(m.detailGeneration))
	m = next.(Model)
	result := m.waitDetail()()
	next, _ = m.Update(result)
	m = next.(Model)
	if renders.Load() != 1 || reads.Load() != 1 || m.detailLoading {
		t.Fatal("settled selection was not rendered exactly once")
	}
}

// A slow reload of the page in view (resize, R) must keep its body, while a
// slow load of another item must not show the previous item's body.
func TestDetailSlowReloadKeepsBody(t *testing.T) {
	t.Parallel()
	m := detailFixture(t, 2, func(body string, _ int) (string, error) { return body, nil })
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	pane := func(m Model) string { return ansi.Strip(strings.Join(m.detailPane(m.detailWidth(), 20), "\n")) }
	slow := func(m Model) Model {
		next, _ := m.Update(indicatorDue{kind: detailLoad, period: m.loads[detailLoad].period})
		return next.(Model)
	}
	next, _ := m.Update(tea.WindowSizeMsg{Width: 140, Height: 24})
	m = slow(next.(Model))
	view := pane(m)
	if !strings.Contains(view, "selected") || !strings.Contains(view, "Loading…") {
		t.Fatalf("resize reload replaced the body:\n%s", view)
	}
	// The indicator only fills blank cells; the scroll percent and body stay.
	short := func(m Model) string { return ansi.Strip(strings.Join(m.detailPane(m.detailWidth(), 6), "\n")) }
	if unshown := strings.Replace(short(m), "Loading… · ", strings.Repeat(" ", ansi.StringWidth("Loading… · ")), 1); !strings.Contains(unshown, "%") || unshown != short(next.(Model)) {
		t.Fatalf("indicator shifted content:\n%s\nwant:\n%s", short(m), short(next.(Model)))
	}
	m, _ = detailKey(m, 'h', 0)
	m, _ = detailKey(m, 'j', 0)
	if view := pane(m); strings.Contains(view, "selected") || !strings.Contains(view, "Loading…") {
		t.Fatalf("another item kept the previous body:\n%s", view)
	}
}

// Cache keys must distinguish item versions, width and tabs; stale completion cannot repaint a new selection.
func TestDetailCacheAndStaleResults(t *testing.T) {
	t.Parallel()
	var renders, reads int
	m := detailFixture(t, 2, func(body string, _ int) (string, error) { renders++; return body, nil })
	read := m.detailWorker.read
	m.detailWorker.read = func(ctx context.Context, ref model.Ref) (model.Item, error) {
		reads++
		item, err := read(ctx, ref)
		item.Version = "" // follow the row's version
		return item, err
	}
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	stale := detailResultMsg{generation: m.detailGeneration, identity: m.detailIdentity, lines: []string{"STALE"}}
	m, _ = detailKey(m, 'h', 0)
	m, _ = detailKey(m, 'j', 0)
	m = settleDetail(t, m)
	next, _ := m.Update(stale)
	m = next.(Model)
	if strings.Contains(strings.Join(m.detailLines, "\n"), "STALE") {
		t.Fatal("stale result accepted")
	}
	m, _ = detailKey(m, 'k', 0)
	m = settleDetail(t, m)
	if renders != 2 || reads != 2 {
		t.Fatalf("return missed cache: renders=%d reads=%d", renders, reads)
	}
	m.data.rows[0].row.Version = "v2"
	_ = m.scheduleDetail()
	m = settleDetail(t, m)
	if renders != 3 || reads != 3 {
		t.Fatal("version did not invalidate cache")
	}
	next, _ = m.Update(tea.WindowSizeMsg{Width: 130, Height: 24})
	m = next.(Model)
	m = settleDetail(t, m)
	if renders != 4 || reads != 3 {
		t.Fatal("width did not invalidate rendering only")
	}
	m.detailTab = tabComments
	_ = m.scheduleDetail()
	m = settleDetail(t, m)
	if !strings.Contains(strings.Join(m.detailLines, "\n"), "Looks good") || reads != 3 {
		t.Fatal("comments not loaded lazily with cached full detail")
	}
	// An edit that keeps the provider's version is only visible to a reread.
	m.detailFocus = true
	m, _ = detailKey(m, 'R', 0)
	m = settleDetail(t, m)
	if renders != 6 || reads != 4 {
		t.Fatalf("R in detail served the cache: renders=%d reads=%d", renders, reads)
	}
}

// A megabyte read must be capped before rendering, with discoverable expansion, while the UI keeps taking input.
func TestDetailLargeBodyInput(t *testing.T) {
	t.Parallel()
	started := make(chan int, 1)
	release := make(chan struct{})
	var first atomic.Bool
	m := detailFixture(t, 2, func(body string, _ int) (string, error) {
		if first.CompareAndSwap(false, true) {
			started <- len(body)
			<-release
		}
		return body, nil
	})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	m.detailWorker.read = func(_ context.Context, ref model.Ref) (model.Item, error) {
		return model.Item{Ref: ref, Version: "v1", Description: strings.Repeat("large paragraph\n", 70000)}, nil
	}
	m, _ = detailKey(m, tea.KeyEnter, 0)
	next, _ := m.Update(detailDue(m.detailGeneration))
	m = next.(Model)
	select {
	case n := <-started:
		if n > bodyLimit {
			t.Fatalf("uncapped render input %d", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("render never started")
	}
	m, _ = detailKey(m, 'j', 0) // scroll input while renderer is held
	m, _ = detailKey(m, 'h', 0)
	m, _ = detailKey(m, 'j', 0)
	if m.selected != 1 || !strings.Contains(detailHeader(m), "BL-2") {
		t.Fatal("input blocked by renderer")
	}
	close(release)
	next, _ = m.Update(m.waitDetail()())
	m = next.(Model)
	if len(m.detailLines) != 0 {
		t.Fatal("old large body replaced new selection")
	}
	m.detailTab = tabOverview
	_ = m.scheduleDetail()
	m = settleDetail(t, m)
	if !m.detailTruncated || !strings.Contains(m.View().Content, "m more") {
		t.Fatal("missing visible expansion control")
	}
	m, _ = detailKey(m, tea.KeyTab, 0) // focus detail without changing tab
	m, _ = detailKey(m, 'm', 0)
	m = settleDetail(t, m)
	if !m.detailExpanded || len(strings.Join(m.detailLines, "\n")) <= bodyLimit {
		t.Fatal("show more did not expand body")
	}
	if len(strings.Join(m.detailLines, "\n")) > renderLimit+100 {
		t.Fatal("expanded output unbounded")
	}
	// The header's label takes a click where it is drawn.
	y := drawnRow(t, m, "m less")
	next, _ = m.Update(tea.MouseClickMsg{X: drawnAt(t, m, y, "m less"), Y: y, Button: tea.MouseLeft})
	m = settleDetail(t, next.(Model))
	if m.detailExpanded {
		t.Fatal("clicking m less did not restore the limit")
	}
}

func TestDetailTabGoldens(t *testing.T) {
	t.Parallel()
	for _, width := range []int{120, 80} {
		m := detailFixture(t, 2, RenderMarkdown)
		m.width = width
		m.data.rows[0].row.Relations = []engine.Relation{{Kind: "blocked by", Ref: model.Ref{Source: "tasks", ID: "BL-2"}, Status: "active", Category: model.Active, Title: "Dependency"}, {Kind: "children", Ref: model.Ref{Source: "tasks", ID: "BL-3"}, Status: "done", Category: model.Done, Title: "Child"}}
		m, _ = detailKey(m, tea.KeyEnter, 0)
		var transcript strings.Builder
		for tab := tabOverview; tab <= tabHistory; tab++ {
			m.detailTab = tab
			_ = m.scheduleDetail()
			m = settleDetail(t, m)
			content := m.View().Content
			if !strings.Contains(content, detailTabNames[tab]) {
				t.Fatalf("active tab %s hidden at %d", detailTabNames[tab], width)
			}
			for _, line := range strings.Split(content, "\n") {
				if ansi.StringWidth(line) != width {
					t.Fatalf("width %d got %d", width, ansi.StringWidth(line))
				}
			}
			fmt.Fprintf(&transcript, "== %s ==\n%s\n", detailTabNames[tab], content)
		}
		golden(t, fmt.Sprintf("detail-%d", width), transcript.String())
	}
	m := detailFixture(t, 1, func(body string, _ int) (string, error) { return body, nil })
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	if !strings.Contains(strings.Join(m.detailLines, "\n"), "m-1 — TUI") {
		t.Fatal("declared milestone name missing")
	}
	m.opts.Milestones = nil
	m.detailWorker.cache = newDetailCache(maxRenderEntries, maxRenderBytes)
	_ = m.scheduleDetail()
	m = settleDetail(t, m)
	body := strings.Join(m.detailLines, "\n")
	if !strings.Contains(body, "Milestone  m-1\n") || strings.Contains(body, "TUI") {
		t.Fatal("undeclared milestone was not raw")
	}
}

type detailSource struct {
	mu    sync.Mutex
	items []model.Item
}

func (*detailSource) Info() source.Info { return source.Info{ID: "tasks"} }
func (s *detailSource) Load(context.Context, source.Cursor) (source.Delta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return source.Delta{Coverage: source.Complete, Items: append([]model.Item(nil), s.items...)}, nil
}
func (s *detailSource) Read(_ context.Context, id string) (model.Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, i := range s.items {
		if i.Ref.ID == id {
			return i, nil
		}
	}
	return model.Item{}, fmt.Errorf("missing %s", id)
}
func (*detailSource) Apply(context.Context, model.Mutation) (model.Item, error) {
	return model.Item{}, fmt.Errorf("unused")
}

// Related items often change without bumping the selected item's version.
func TestDetailExternalRelations(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ref := func(id string) model.Ref { return model.Ref{Source: "tasks", ID: id} }
	backend := &detailSource{items: []model.Item{
		{Ref: ref("BL-1"), Version: "v1", Title: "Owner", Status: "todo", Category: model.Todo, BlockedBy: []model.Ref{ref("BL-2")}},
		{Ref: ref("BL-2"), Version: "v1", Title: "Blocker", Status: "active", Category: model.Active},
		{Ref: ref("BL-3"), Version: "v1", Title: "Child", Status: "todo", Category: model.Todo, Parent: func() *model.Ref { v := ref("BL-1"); return &v }()},
	}}
	cfg := project.Config{Settings: project.Settings{Ready: project.ReadyConfig{Statuses: []string{"todo"}, SatisfiedBy: []string{"done"}}, Statuses: []project.StatusConfig{{Key: "todo", Category: "todo"}, {Key: "active", Category: "active"}, {Key: "done", Category: "done"}}}}
	store := engine.OpenStore(ctx, cfg, source.Registry{"tasks": backend})
	defer store.Close()
	projector := engine.NewProjector(ctx, cfg)
	defer projector.Close()
	ch, unsub := store.Subscribe()
	defer unsub()
	projectRow := func(want string) engine.Row {
		t.Helper()
		for {
			select {
			case <-ctx.Done():
				t.Fatal("external refresh timed out")
			case snapshot := <-ch:
				projector.Request(snapshot, "sort:id")
				select {
				case <-ctx.Done():
					t.Fatal("projection timed out")
				case p := <-projector.Results():
					if p.Error != nil {
						t.Fatal(p.Error)
					}
					for _, g := range p.Groups {
						for _, row := range g.Rows {
							if row.Ref == ref("BL-1") {
								for _, relation := range row.Relations {
									if relation.Ref == ref("BL-2") && relation.Status == want {
										return row
									}
								}
							}
						}
					}
				}
			}
		}
	}
	row := projectRow("active")
	m := New(Options{Context: ctx, NoColor: true, Read: func(ctx context.Context, ref model.Ref) (model.Item, error) { return backend.Read(ctx, ref.ID) }, Render: func(body string, _ int) (string, error) { return body, nil }})
	m.data.rows = []screenRow{{row: row}}
	m.detailTab = tabRelations
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	before := strings.Join(m.detailLines, "\n")
	if !strings.Contains(before, "BL-2  Blocker  active") || !strings.Contains(before, "BL-3  Child  todo") {
		t.Fatal(before)
	}
	backend.mu.Lock()
	backend.items[1].Status = "done"
	backend.items[1].Category = model.Done
	backend.items[1].Version = "v2"
	backend.items[2].Status = "done"
	backend.items[2].Category = model.Done
	backend.items[2].Version = "v2"
	backend.mu.Unlock()
	store.Refresh()
	updated := projectRow("done")
	if row.Version != updated.Version || row.RelationVersion == updated.RelationVersion {
		t.Fatal("related version not tracked independently")
	}
	next, _ := m.Update(foldedMsg{serial: m.serial, data: prepared{rows: []screenRow{{row: updated}}}})
	m = next.(Model)
	m = settleDetail(t, m)
	after := strings.Join(m.detailLines, "\n")
	if !strings.Contains(after, "BL-2  Blocker  done") || !strings.Contains(after, "BL-3  Child  done") {
		t.Fatal(after)
	}
}

// Following a relation must open the target with its own inbound relations,
// leave the list alone, refuse a target outside the snapshot, and unwind.
func TestDetailFollowRelations(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ref := func(id string) model.Ref { return model.Ref{Source: "tasks", ID: id} }
	parent := ref("BL-2")
	backend := &detailSource{items: []model.Item{
		{Ref: ref("BL-1"), Version: "v1", Title: "Owner", Status: "todo", Category: model.Todo, BlockedBy: []model.Ref{ref("BL-2")}, Related: []model.Ref{ref("BL-9")}},
		{Ref: ref("BL-2"), Version: "v1", Title: "Blocker", Status: "done", Category: model.Done},
		{Ref: ref("BL-3"), Version: "v1", Title: "Child", Status: "done", Category: model.Done, Parent: &parent},
	}}
	cfg := project.Config{Settings: project.Settings{Ready: project.ReadyConfig{Statuses: []string{"todo"}, SatisfiedBy: []string{"done"}}, Statuses: []project.StatusConfig{{Key: "todo", Category: "todo"}, {Key: "done", Category: "done"}}}}
	store := engine.OpenStore(ctx, cfg, source.Registry{"tasks": backend})
	defer store.Close()
	projector := engine.NewProjector(ctx, cfg)
	defer projector.Close()
	ch, unsub := store.Subscribe()
	defer unsub()
	m := New(Options{Context: ctx, NoColor: true, Read: func(ctx context.Context, ref model.Ref) (model.Item, error) { return backend.Read(ctx, ref.ID) }, Render: func(body string, _ int) (string, error) { return body, nil }})
	m.width = 120
	for m.catalog == nil {
		select {
		case <-ctx.Done():
			t.Fatal("projection timed out")
		case snapshot := <-ch:
			if snapshot.Len() < 3 {
				continue
			}
			projector.Request(snapshot, "is:open")
			p := <-projector.Results()
			m.snapshot, m.catalog = snapshot, p.Catalog
			m.data = prepareGroupedRows(p.Groups, nil, false, "", nil)
		}
	}
	if len(m.data.rows) != 1 || m.data.rows[0].row.Ref != ref("BL-1") {
		t.Fatalf("list: %+v", m.data.rows)
	}
	m.detailTab = tabRelations
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	cursorAt := func(id string) {
		t.Helper()
		for i, target := range m.detailTargets {
			if target.Ref == ref(id) {
				for m.entryCursor < i {
					m, _ = detailKey(m, 'j', 0)
				}
				for m.entryCursor > i {
					m, _ = detailKey(m, 'k', 0)
				}
				return
			}
		}
		t.Fatalf("no entry for %s in %+v", id, m.detailTargets)
	}
	shown := func(id string) {
		t.Helper()
		if row, ok := m.selectedRow(); !ok || row.Ref != ref(id) || m.detailIdentity.Ref != ref(id) || !strings.Contains(detailHeader(m), id) {
			t.Fatalf("detail shows %+v, want %s", m.detailIdentity.Ref, id)
		}
		if m.selected != 0 || m.view != 0 || m.detailTab != tabRelations {
			t.Fatalf("list or view changed: selected %d view %d tab %d", m.selected, m.view, m.detailTab)
		}
	}

	cursorAt("BL-9")
	m, _ = detailKey(m, tea.KeyEnter, 0)
	if m.detached != nil || !m.detailOpen || m.notice != "BL-9 can't open: it isn't in tasks." {
		t.Fatalf("missing target: notice %q", m.notice)
	}
	if !strings.Contains(strings.Join(m.detailLines, "\n"), "? BL-9") {
		t.Fatal("missing target is not marked")
	}
	cursorAt("BL-2")
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	shown("BL-2")
	cursorAt("BL-3") // an inbound parent link, so the catalog prepared BL-2's reverse relations
	if !strings.Contains(strings.Join(m.detailLines, "\n"), "BL-1  Owner") {
		t.Fatal("followed item lost its inbound blocking relation")
	}

	// A double-click follows, as it opens a list row.
	y := m.detailBodyTop() + 1 + m.detailEntries[m.entryCursor] - m.detailScroll
	for range 2 {
		next, _ := m.Update(tea.MouseClickMsg{X: m.width - 10, Y: y, Button: tea.MouseLeft})
		m = next.(Model)
	}
	m = settleDetail(t, m)
	shown("BL-3")

	for _, want := range []string{"BL-2", "BL-1"} {
		m, _ = detailKey(m, tea.KeyBackspace, 0)
		m = settleDetail(t, m)
		shown(want)
	}
	if m.detached != nil || m.detailTargets[m.entryCursor].Ref != ref("BL-2") {
		t.Fatal("back did not end at the original selection and entry")
	}
	m, _ = detailKey(m, tea.KeyBackspace, 0)
	if m.detailOpen {
		t.Fatal("back past the start did not close detail")
	}
}

// detailHeader is the plain text of the detail pane's ID, status and title rows.
func detailHeader(m Model) string {
	return ansi.Strip(strings.Join(m.detailPane(m.detailWidth(), 2), "\n"))
}

// Catches list keys leaking into narrow detail as item keys (f s opening the
// status picker), n creating an item during a search, and esc closing detail
// before clearing the search.
func TestDetailListKeysAndFind(t *testing.T) {
	t.Parallel()
	m := shellFixture(3)
	m.width, m.height = 120, 30
	m.detailOpen, m.detailFocus = true, true
	m = queryKey(queryKey(m, "f"), "d")
	if !strings.Contains(m.query, "is:open,closed") || !m.detailFocus {
		t.Fatalf("split detail filter: %q", m.query)
	}
	m.width = 100
	m = queryKey(queryKey(m, "f"), "s")
	if m.notice != "Disabled: "+focusList || m.editor.open {
		t.Fatalf("narrow detail must refuse list keys: %q", m.notice)
	}

	m.detailLines = []string{"alpha", "\x1b[1mBeta\x1b[22m one", "gamma", "beta two"}
	m = queryType(m, "/beta")
	m = queryKey(m, "enter")
	if m.find.open || len(m.find.lines) != 2 || m.find.current != 0 {
		t.Fatalf("find: %+v", m.find)
	}
	m = queryKey(m, "n")
	m = queryKey(m, "n")
	if m.find.current != 0 || m.picker.open || m.capture.open {
		t.Fatalf("n must wrap through matches, not create: %+v", m.find)
	}
	m.theme = newTheme(false, false, nil, nil)
	if got, want := m.highlightFind(m.detailLines[1]), "\x1b[1m\x1b[7mBeta\x1b[27m\x1b[22m one"; got != want {
		t.Fatalf("highlight %q, want %q", got, want)
	}
	m = queryKey(m, "esc")
	if m.find.text != "" || !m.detailOpen {
		t.Fatal("first esc clears the search")
	}
	if m = queryKey(m, "esc"); m.detailOpen {
		t.Fatal("second esc closes detail")
	}
}

// Catches a History tab that needs renderer changes for a new group kind,
// hides a failed provider, opens away from the newest entry, can't expand a
// group in place, moves the cursor off the group when the newest-200 window
// shifts, panics expanding after the item is closed and reopened, leaves a
// cut-off summary unreadable, or hides the resume key on a resumable session.
func TestHistoryTabOpensAtNewestAndExpandsGroups(t *testing.T) {
	t.Parallel()
	m := detailFixture(t, 1, RenderMarkdown)
	at := func(minute int) time.Time { return time.Date(2026, 1, 1, 0, minute, 0, 0, time.UTC) }
	m.detailWorker.history = func(ctx context.Context, _ model.Item, _ []changes.Change, _ func(context.Context, changes.Change) (changes.Review, error)) history.Result {
		return history.Compose(ctx,
			history.Provider{Name: "events", Load: func(context.Context) ([]history.Entry, error) {
				var entries []history.Entry
				for i := range 250 {
					entries = append(entries, history.Entry{ID: fmt.Sprintf("event:%d", i), Time: at(i), Kind: "item.updated", Summary: fmt.Sprintf("edit %d", i)})
				}
				entries = append(entries, history.Entry{ID: "event:long", Time: at(296), Kind: "item.updated", Summary: strings.Repeat("word ", 40) + "END"})
				return entries, nil
			}},
			history.Provider{Name: "ci", Load: func(context.Context) ([]history.Entry, error) {
				return []history.Entry{
					{ID: "ci:run", Time: at(300), Kind: "ci.run", Span: &history.Span{Start: at(300), State: "running"}, Summary: "build 7"},
					{ID: "ci:run:1", Time: at(301), Kind: "ci.step", Group: "ci:run", Summary: "lint passed"},
				}, nil
			}},
			history.Provider{Name: "claims", Load: func(context.Context) ([]history.Entry, error) { return nil, errors.New("worklease not found") }},
			history.Provider{Name: "sessions", Load: func(context.Context) ([]history.Entry, error) {
				return []history.Entry{{ID: "session:s1", Time: at(295), Kind: "session", Session: "s1", Span: &history.Span{Start: at(295), State: "open"}, Resumable: true, Summary: "claude"}}, nil
			}},
		)
	}
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	_ = m.switchDetailTab(tabHistory)
	m = settleDetail(t, m)
	if !strings.Contains(m.detailLines[0], "claims: unavailable (worklease not found)") {
		t.Fatalf("first line %q", m.detailLines[0])
	}
	content := m.View().Content
	if m.detailIDs[m.entryCursor] != "ci:run" || !strings.Contains(content, "build 7") || strings.Contains(content, "edit 0") || strings.Contains(content, "lint passed") {
		t.Fatalf("cursor %d of %v\n%s", m.entryCursor, m.detailIDs, content)
	}
	// ! scopes the actions menu's sessions to a session row, and only there.
	actions := func(m Model) string {
		next, _ := m.Update(tea.KeyPressMsg{Code: '!', Text: "!"})
		return next.(Model).actionSession
	}
	if got := actions(m); got != "" {
		t.Fatalf("! on %s scoped to session %q", m.detailIDs[m.entryCursor], got)
	}
	onSession := m
	onSession.entryCursor = slices.Index(m.detailIDs, "session:s1")
	if got := actions(onSession); got != "s1" {
		t.Fatalf("! on the session row scoped to %q", got)
	}
	if strings.Contains(content, "! resume") || !strings.Contains(onSession.View().Content, "! resume") {
		t.Fatal("resume key not shown only on the selected session row")
	}
	long := m
	long.entryCursor = slices.Index(m.detailIDs, "event:long")
	if strings.Contains(long.View().Content, "END") {
		t.Fatal("long summary fit its row; the test needs a longer one")
	}
	long, _ = detailKey(long, tea.KeyEnter, 0)
	long = settleDetail(t, long)
	if content := long.View().Content; !strings.Contains(content, "END") {
		t.Fatalf("expanded long summary still cut off\n%s", content)
	}
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	if content := m.View().Content; !m.detailOpen || !strings.Contains(content, "▾") || !strings.Contains(content, "lint passed") {
		t.Fatalf("group did not expand\n%s", content)
	}
	if m.detailIDs[m.entryCursor] != "ci:run" {
		t.Fatalf("cursor moved to %s after expanding", m.detailIDs[m.entryCursor])
	}
	// Clicks act on the entry drawn under the pointer: its row selects it,
	// its marker folds it, and the selected row's hint runs.
	click := func(text, at string) {
		t.Helper()
		y := drawnRow(t, m, text)
		next, _ := m.Update(tea.MouseClickMsg{X: drawnAt(t, m, y, at), Y: y, Button: tea.MouseLeft})
		m = next.(Model)
	}
	click("lint passed", "lint passed")
	if m.detailIDs[m.entryCursor] != "ci:run:1" {
		t.Fatalf("click selected %s", m.detailIDs[m.entryCursor])
	}
	click("build 7", "▾")
	m = settleDetail(t, m)
	if strings.Contains(m.View().Content, "lint passed") || m.detailIDs[m.entryCursor] != "ci:run" {
		t.Fatalf("marker click did not fold the group under it\n%s", m.View().Content)
	}
	click("claude", "claude")
	click("! resume", "! resume")
	if !m.launcher.open || m.actionSession != "s1" {
		t.Fatalf("hint click opened %v scoped to %q", m.launcher.open, m.actionSession)
	}
	m = send(m, "esc")
	// Reopening the same item after close must not toggle into a nil map.
	m.closeDetail()
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	_ = m.switchDetailTab(tabHistory)
	m = settleDetail(t, m)
	m.entryCursor = slices.Index(m.detailIDs, "ci:run")
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	if !m.historyOpen["ci:run"] {
		t.Fatal("group did not expand after reopen")
	}
}

// TestHistoryMeasurement times a warm History open on the loop: the tab switch
// and its View, then applying the worker's cached page and its View. The
// history is BL-1's in the 100k-event bench fixture: 1,000 events across 100
// sessions, plus 20 commits.
func TestHistoryMeasurement(t *testing.T) {
	if os.Getenv("BL_TUI_MEASURE") != "1" {
		return
	}
	m := detailFixture(t, 1, RenderMarkdown)
	at := func(n int) time.Time { return time.Date(2026, 1, 1, 0, 0, n, 0, time.UTC) }
	m.detailWorker.history = func(ctx context.Context, _ model.Item, _ []changes.Change, _ func(context.Context, changes.Change) (changes.Review, error)) history.Result {
		return history.Compose(ctx,
			history.Provider{Name: "events", Load: func(context.Context) ([]history.Entry, error) {
				var entries []history.Entry
				for n := range 1000 {
					entries = append(entries, history.Entry{ID: fmt.Sprintf("event:%d", n), Time: at(n), Kind: "item.updated", Session: fmt.Sprintf("s%d", n%100), Summary: "title changed"})
				}
				return entries, nil
			}},
			history.Provider{Name: "sessions", Load: func(context.Context) ([]history.Entry, error) {
				var entries []history.Entry
				for n := range 100 {
					entries = append(entries, history.Entry{ID: fmt.Sprintf("session:s%d", n), Time: at(n), Kind: "session", Session: fmt.Sprintf("s%d", n), Span: &history.Span{Start: at(n), State: "open"}, Summary: "claude · active · open · resumable"})
				}
				return entries, nil
			}},
			history.Provider{Name: "git", Load: func(context.Context) ([]history.Entry, error) {
				var entries []history.Entry
				for n := range 20 {
					entries = append(entries, history.Entry{ID: fmt.Sprintf("git:%d", n), Time: at(n * 50), Kind: "commit", Actor: "Bench", Summary: fmt.Sprintf("edit BL-1 %d", n)})
				}
				return entries, nil
			}},
		)
	}
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	_ = m.switchDetailTab(tabRelations)
	m = settleDetail(t, m)
	samples := make([]time.Duration, 0, 200)
	for range 200 {
		start := time.Now()
		_ = m.switchDetailTab(tabHistory)
		_ = m.View()
		loop := time.Since(start)
		result := <-m.detailWorker.results
		start = time.Now()
		next, _ := m.Update(detailResultMsg(result))
		m = next.(Model)
		_ = m.View()
		samples = append(samples, loop+time.Since(start))
		if m.detailTab != tabHistory || len(m.detailIDs) != 120 {
			t.Fatalf("tab %d entries %d", m.detailTab, len(m.detailIDs))
		}
		_ = m.switchDetailTab(tabRelations)
		m = settleDetail(t, m)
	}
	slices.Sort(samples)
	t.Logf("warm History open Update+View n=%d p95=%s", len(samples), samples[(len(samples)*95-1)/100])
}

// Catches enter on a Changes entry not opening its change view, ! losing the
// change there, backspace not returning to the entry it opened from, and held
// j in a large Files tab doing per-key work beyond the §11 navigation budget,
// whose in-process time BL_TUI_MEASURE=1 logs.
func TestChangeView(t *testing.T) {
	t.Parallel()
	m := detailFixture(t, 1, RenderMarkdown)
	other := changes.Change{ID: "branch:bl-1-old", Stage: changes.StageBranch, State: changes.StateOpen, Branch: "bl-1-old"}
	change := changes.Change{ID: "branch:bl-1-fix", Stage: changes.StageWorktree, State: changes.StateOpen, Branch: "bl-1-fix", Worktree: "/tmp/wt"}
	m.data.rows[len(m.data.rows)-1].row.Changes = []changes.Change{other, change}
	files := make([]changes.File, 5000)
	for i := range files {
		files[i] = changes.File{Path: fmt.Sprintf("internal/pkg%d/file.go", i), Status: changes.FileModified, Additions: i, Deletions: 1}
	}
	m.detailWorker.changeDetail = func(_ context.Context, c changes.Change, _ bool) (changes.Detail, error) {
		if c.ID != change.ID {
			return changes.Detail{}, errors.New("read another change")
		}
		return changes.Detail{Files: files, Commits: []changes.Commit{{SHA: "abcdef1234", Subject: "fix it"}}}, nil
	}
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	_ = m.switchDetailTab(tabChanges)
	m = settleDetail(t, m)
	m, _ = detailKey(m, 'j', 0)
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	if content := m.View().Content; m.change == nil || m.detailTab != tabChangeOverview || !strings.Contains(content, "Commits") || !strings.Contains(content, "5000") {
		t.Fatalf("change view not open on tab %d\n%s", m.detailTab, content)
	}
	if next, _ := m.Update(tea.KeyPressMsg{Code: '!', Text: "!"}); next.(Model).actionChange == nil || next.(Model).actionChange.Branch != "bl-1-fix" {
		t.Fatal("! in the change view lost its change")
	}
	m, _ = detailKey(m, tea.KeyTab, 0)
	m = settleDetail(t, m)
	samples := make([]time.Duration, 0, len(files))
	for range len(files) - 1 {
		start := time.Now()
		m, _ = detailKey(m, 'j', 0)
		_ = m.View()
		samples = append(samples, time.Since(start))
	}
	if m.detailTab != tabChangeFiles || m.entryCursor != len(files)-1 || !strings.Contains(m.View().Content, "pkg4999") {
		t.Fatalf("Files cursor %d on tab %d", m.entryCursor, m.detailTab)
	}
	if os.Getenv("BL_TUI_MEASURE") == "1" {
		slices.Sort(samples)
		t.Logf("held j in 5,000 files Update+View p95=%s max=%s", samples[(len(samples)*95-1)/100], samples[len(samples)-1])
	}
	m, _ = detailKey(m, tea.KeyBackspace, 0)
	m = settleDetail(t, m)
	if m.change != nil || m.detailTab != tabChanges || m.entryCursor != 1 {
		t.Fatalf("backspace left tab %d cursor %d", m.detailTab, m.entryCursor)
	}
	// esc from Files must not carry the Files cursor into Changes.
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	m, _ = detailKey(m, tea.KeyTab, 0)
	m = settleDetail(t, m)
	m, _ = detailKey(m, 'G', 0)
	m, _ = detailKey(m, tea.KeyEscape, 0)
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	if c, ok := m.selectedChange(); m.detailTab != tabChanges || !ok || c.ID != change.ID {
		t.Fatalf("reopened on tab %d cursor %d", m.detailTab, m.entryCursor)
	}
	// A change whose files can't be read still shows its own facts.
	m, _ = detailKey(m, 'k', 0)
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	if content := m.View().Content; !strings.Contains(content, "bl-1-old") || !strings.Contains(content, "read another change") {
		t.Fatalf("failed read hid the change\n%s", content)
	}
}

// Catches gp opening the wrong pull request or not falling back to Changes, J
// dropping the change view's tab or keeping a change on an item without one, a
// pull request item not opening in its change view, reopening after backspace,
// or not reopening once selected again, and gp acting with no pull request.
func TestOpenPull(t *testing.T) {
	t.Parallel()
	m := detailFixture(t, 4, RenderMarkdown)
	m.opts.Workspace = &project.Config{Settings: project.Settings{Sources: []project.SourceConfig{{ID: "tasks", Type: "native"}, {ID: "prs", Type: "github-pulls"}}}}
	pull := func(n int, state string) changes.Change {
		return changes.Change{ID: fmt.Sprintf("pr:%d", n), Stage: changes.StagePR, State: state, Number: n, Branch: fmt.Sprintf("b%d", n)}
	}
	branch := changes.Change{ID: "branch:b", Stage: changes.StageBranch, State: changes.StateOpen, Branch: "b"}
	byID := map[string][]changes.Change{
		"BL-1": {branch, pull(1, changes.StateMerged), pull(2, changes.StateOpen)},
		"BL-2": {pull(3, changes.StateOpen), pull(4, changes.StateDraft)},
		"BL-4": {pull(5, changes.StateOpen)},
	}
	for i := range m.data.rows {
		r := &m.data.rows[i].row
		r.Changes = byID[r.Ref.ID]
		if r.Ref.ID == "BL-4" {
			r.Ref.Source = "prs"
		}
	}
	m.detailWorker.changeDetail = func(context.Context, changes.Change, bool) (changes.Detail, error) { return changes.Detail{}, nil }
	at := func(m Model, id string, number int, tab detailTab) {
		t.Helper()
		row, _ := m.selectedRow()
		got := 0
		if m.change != nil {
			got = m.change.Number
		}
		if !m.detailOpen || row.Ref.ID != id || got != number || m.detailTab != tab {
			t.Fatalf("on %s #%d tab %d, want %s #%d tab %d", row.Ref.ID, got, m.detailTab, id, number, tab)
		}
	}
	m, _ = detailKey(m, 'g', 0)
	m, _ = detailKey(m, 'p', 0)
	m = settleDetail(t, m)
	at(m, "BL-1", 2, tabChangeOverview)
	m, _ = detailKey(m, tea.KeyTab, 0)
	m = settleDetail(t, m)
	m, _ = detailKey(m, 'J', 0)
	m = settleDetail(t, m)
	at(m, "BL-2", 3, tabChangeFiles)
	m, _ = detailKey(m, 'J', 0)
	m = settleDetail(t, m)
	at(m, "BL-3", 0, tabChanges)
	m, _ = detailKey(m, 'g', 0)
	m, _ = detailKey(m, 'p', 0)
	if !strings.Contains(m.notice, "no open pull request") {
		t.Fatalf("gp without a pull request: notice %q", m.notice)
	}
	m, _ = detailKey(m, 'J', 0)
	m = settleDetail(t, m)
	at(m, "BL-4", 5, tabChangeOverview)
	m, _ = detailKey(m, tea.KeyBackspace, 0)
	m = settleDetail(t, m)
	at(m, "BL-4", 0, tabChanges)
	m, _ = detailKey(m, 'K', 0)
	m = settleDetail(t, m)
	m, _ = detailKey(m, 'J', 0)
	m = settleDetail(t, m)
	at(m, "BL-4", 5, tabChangeOverview)
	m, _ = detailKey(m, 'K', 0)
	m = settleDetail(t, m)
	m, _ = detailKey(m, 'K', 0)
	m = settleDetail(t, m)
	m, _ = detailKey(m, 'g', 0)
	m, _ = detailKey(m, 'p', 0)
	m = settleDetail(t, m)
	at(m, "BL-2", 0, tabChanges)
}

// Catches the Diff tab losing its unified and split layouts, [ ] and [c ]c
// landing off the file or hunk, m not drawing a large file, enter on a History
// commit not opening its diff or backspace not returning to that entry, a
// Commits entry not nesting its diff under the change, a commit's message
// missing, taking the cursor, or heading a branch's Diff, and held j over a
// 10,000-line diff beyond the §11 navigation budget, measured with
// BL_TUI_MEASURE=1.
func TestChangeDiff(t *testing.T) {
	t.Parallel()
	m := detailFixture(t, 1, RenderMarkdown)
	change := changes.Change{ID: "branch:bl-1-fix", Stage: changes.StageBranch, State: changes.StateOpen, Branch: "bl-1-fix", Head: "abc"}
	m.data.rows[len(m.data.rows)-1].row.Changes = []changes.Change{change}
	hunk := func(start, n int) string {
		var b strings.Builder
		fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@ func f() {\n", start, n, start, n)
		for i := range n {
			fmt.Fprintf(&b, "-\tx := %d\n+\tx := %d + 1\n", i, i)
		}
		return b.String()
	}
	file := func(path, patch string) changes.File {
		return changes.File{Path: path, Status: changes.FileModified, Additions: strings.Count(patch, "\n+"), Deletions: strings.Count(patch, "\n-"), Patch: patch}
	}
	branch := []changes.File{file("a.go", hunk(1, 30)+hunk(80, 30)), file("b.go", hunk(1, 30)), file("big.go", hunk(1, 1500)), file("c.go", hunk(1, 30))}
	var commit []changes.File
	for i := range 100 {
		commit = append(commit, file(fmt.Sprintf("pkg/f%d.go", i), hunk(1, 100)))
	}
	body := strings.Repeat("Explains why the edit was needed. ", 6)
	m.detailWorker.changeDetail = func(_ context.Context, c changes.Change, patch bool) (changes.Detail, error) {
		files := branch
		commits := []changes.Commit{{SHA: "def5678", Subject: "later"}, {SHA: "abc1234", Subject: "edit BL-1", Author: "ann"}}
		if c.ID == "commit:abc1234" {
			files, commits = commit, []changes.Commit{{SHA: "abc1234", Subject: "edit BL-1", Author: "ann", Body: body}}
		}
		if !patch {
			files = nil
		}
		return changes.Detail{Files: files, Commits: commits, Patched: patch}, nil
	}
	at := func(n int) time.Time { return time.Date(2026, 1, 1, 0, 0, n, 0, time.UTC) }
	m.detailWorker.history = func(context.Context, model.Item, []changes.Change, func(context.Context, changes.Change) (changes.Review, error)) history.Result {
		return history.Result{Entries: []history.Entry{
			{ID: "git:abc1234", Time: at(1), Kind: "commit", Summary: "edit BL-1", Provider: "git"},
			{ID: "event:1", Time: at(2), Kind: "item.updated", Summary: "title changed", Provider: "events"},
		}}
	}
	line := func(m Model, text string) string {
		for _, l := range m.detailLines {
			if strings.Contains(l, text) {
				return l
			}
		}
		t.Fatalf("no line with %q", text)
		return ""
	}
	m.width = 100
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	_ = m.switchDetailTab(tabChanges)
	m = settleDetail(t, m)
	// A double-click opens the change, as enter does.
	y := m.detailBodyTop() + 1 + m.detailEntries[0] - m.detailScroll
	for range 2 {
		next, _ := m.Update(tea.MouseClickMsg{X: m.width - 10, Y: y, Button: tea.MouseLeft})
		m = next.(Model)
	}
	if m.change == nil {
		t.Fatal("double-click did not open the change")
	}
	m = settleDetail(t, m)
	m, _ = detailKey(m, tea.KeyTab, 0)
	m, _ = detailKey(m, tea.KeyTab, 0)
	m = settleDetail(t, m)
	if m.detailTab != tabChangeDiff || len(m.detailFiles) != 4 || len(m.detailHunks) != 4 || m.detailFiles[0] != 0 {
		t.Fatalf("Diff tab %d files %v hunks %v", m.detailTab, m.detailFiles, m.detailHunks)
	}
	if l := line(m, "x := 7 + 1"); strings.Contains(l, "│") || !strings.Contains(l, "8 + ") {
		t.Fatalf("unified line %q", l)
	}
	steps := []struct {
		keys string
		want func() int
	}{
		{"]", func() int { return m.detailFiles[1] }},
		{"]", func() int { return m.detailFiles[2] }},
		{"[", func() int { return m.detailFiles[1] }},
		{"[c", func() int { return m.detailHunks[1] }},
		{"[c", func() int { return m.detailHunks[0] }},
		{"]c", func() int { return m.detailHunks[1] }},
	}
	for _, step := range steps {
		for _, r := range step.keys {
			m, _ = detailKey(m, r, 0)
		}
		if m.detailScroll != step.want() || m.detailEntries[m.entryCursor] != step.want() {
			t.Fatalf("%s scrolled to %d with the cursor on %d, want %d", step.keys, m.detailScroll, m.detailEntries[m.entryCursor], step.want())
		}
	}
	// A remapped hunk jump starts from the cursor, not from a file jump.
	remapped := m
	remapped.keymap, remapped.keyError = buildKeymap(map[string]string{"previous-hunk": "X"})
	if remapped, _ = detailKey(remapped, 'X', 0); remapped.detailEntries[remapped.entryCursor] != m.detailHunks[0] {
		t.Fatalf("remapped hunk jump landed on %d, want %d", remapped.detailEntries[remapped.entryCursor], m.detailHunks[0])
	}
	// Each row resolves to its file, and to the line on each side it shows.
	m.entryCursor = slices.Index(m.detailEntries, m.detailFiles[1])
	for _, want := range [][]lineAnchor{
		{{head: "abc", file: "b.go"}},
		{{head: "abc", file: "b.go"}},
		{{head: "abc", file: "b.go", side: sideOld, line: 1}},
		{{head: "abc", file: "b.go", side: sideNew, line: 1}},
	} {
		if got := m.cursorAnchors(); !slices.Equal(got, want) {
			t.Fatalf("row %q resolves to %v, want %v", m.detailLines[m.detailEntries[m.entryCursor]], got, want)
		}
		m, _ = detailKey(m, 'j', 0)
	}
	at85 := lineAnchor{head: "abc", file: "a.go", side: sideNew, line: 85}
	for _, step := range []struct {
		anchor lineAnchor
		want   anchorStatus
	}{
		{lineAnchor{head: "def", file: "a.go", side: sideNew, line: 85}, anchorStale},
		{lineAnchor{head: "abc", file: "a.go", side: sideNew, line: 50}, anchorOutside},
		{lineAnchor{head: "abc", file: "z.go"}, anchorOutside},
		{at85, anchorFound},
	} {
		if got := m.gotoAnchor(step.anchor); got != step.want {
			t.Fatalf("goto %v = %d, want %d", step.anchor, got, step.want)
		}
	}
	shown := func(m Model) bool {
		line := m.detailEntries[m.entryCursor]
		return line >= m.detailScroll && line < m.detailScroll+m.detailVisible()
	}
	if got := m.cursorAnchors(); len(got) == 0 || got[0] != at85 || !shown(m) || !strings.Contains(m.detailLines[m.detailEntries[m.entryCursor]], "x := 5 + 1") {
		t.Fatalf("goto left the cursor on %v", got)
	}
	line(m, "KiB diff")
	m, _ = detailKey(m, 'm', 0)
	m = settleDetail(t, m)
	line(m, "x := 1499 + 1")
	next, _ := m.Update(tea.WindowSizeMsg{Width: 400, Height: 24})
	m = settleDetail(t, next.(Model))
	if m.detailWidth()-2*detailPad < splitDiffWidth {
		t.Fatalf("detail width %d too narrow to split", m.detailWidth())
	}
	if l := line(m, "x := 7 + 1"); !strings.Contains(l, "│") || !strings.Contains(l, "x := 7 ") {
		t.Fatalf("split line %q", l)
	}
	// The cursor stays on its line as a file expands and the layout splits,
	// where the row resolves on both halves.
	if got := m.cursorAnchors(); !slices.Equal(got, []lineAnchor{at85, {head: "abc", file: "a.go", side: sideOld, line: 85}}) || !shown(m) {
		t.Fatalf("split cursor resolves to %v", got)
	}
	// A hunk header has no line of its own, and keeps its place by the next.
	m.diffCursorTo(m.detailHunks[1])
	next, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = settleDetail(t, next.(Model))
	if m.detailEntries[m.entryCursor] != m.detailHunks[1] {
		t.Fatalf("hunk header cursor moved to %q", m.detailLines[m.detailEntries[m.entryCursor]])
	}
	// A Commits entry opens its commit's Diff under the change, headed by its
	// wrapped message, which j, ], and review actions pass over.
	m, _ = detailKey(m, tea.KeyTab, 0)
	m = settleDetail(t, m)
	m, _ = detailKey(m, 'j', 0)
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	if m.change == nil || m.change.ID != "commit:abc1234" || m.detailTab != tabChangeDiff {
		t.Fatalf("Commits enter opened %v on tab %d", m.change, m.detailTab)
	}
	wrapped := 0
	for _, l := range m.detailLines[:m.detailFiles[0]] {
		if strings.Contains(l, "Explains why") {
			wrapped++
		}
	}
	if !strings.Contains(m.detailLines[0], "abc1234") || !strings.Contains(m.detailLines[0], "ann") || wrapped < 2 || m.detailEntries[0] != m.detailFiles[0] || m.entryCursor != 0 {
		t.Fatalf("commit Diff starts %q with %d body lines, entry %d at file %d", m.detailLines[:m.detailFiles[0]], wrapped, m.detailEntries[0], m.detailFiles[0])
	}
	m.detailScroll = 0
	m, _ = detailKey(m, '[', 0)
	if m.detailEntries[m.entryCursor] != m.detailFiles[0] {
		t.Fatalf("[ moved the cursor onto line %d", m.detailEntries[m.entryCursor])
	}
	m, _ = detailKey(m, 'k', 0)
	m, _ = detailKey(m, 'c', 0)
	if m.entryCursor != 0 || !strings.Contains(m.notice, "Disabled: ") {
		t.Fatalf("k moved the cursor to %d; c noticed %q", m.entryCursor, m.notice)
	}
	m, _ = detailKey(m, tea.KeyBackspace, 0)
	m = settleDetail(t, m)
	if m.change == nil || m.change.ID != change.ID || m.detailTab != tabChangeCommits || m.detailIDs[m.entryCursor] != "abc1234" {
		t.Fatalf("backspace left %v on tab %d cursor %d", m.change, m.detailTab, m.entryCursor)
	}
	m, _ = detailKey(m, tea.KeyBackspace, 0)
	m = settleDetail(t, m)
	_ = m.switchDetailTab(tabHistory)
	m = settleDetail(t, m)
	m.entryCursor = slices.Index(m.detailIDs, "git:abc1234")
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	if m.change == nil || m.change.ID != "commit:abc1234" || m.detailTab != tabChangeDiff || len(m.detailLines) < 10000 {
		t.Fatalf("History enter opened %v on tab %d with %d lines", m.change, m.detailTab, len(m.detailLines))
	}
	samples := make([]time.Duration, 0, 2000)
	for range 2000 {
		start := time.Now()
		m, _ = detailKey(m, 'j', 0)
		_ = m.View()
		samples = append(samples, time.Since(start))
	}
	if m.entryCursor != 2000 || !shown(m) || m.detailScroll == 0 {
		t.Fatalf("held j moved the cursor to %d at scroll %d", m.entryCursor, m.detailScroll)
	}
	if os.Getenv("BL_TUI_MEASURE") == "1" {
		slices.Sort(samples)
		t.Logf("held j in a %d-line diff Update+View p95=%s max=%s", len(m.detailLines), samples[(len(samples)*95-1)/100], samples[len(samples)-1])
	}
	m, _ = detailKey(m, tea.KeyBackspace, 0)
	m = settleDetail(t, m)
	if m.change != nil || m.detailTab != tabHistory || m.detailIDs[m.entryCursor] != "git:abc1234" {
		t.Fatalf("backspace left tab %d cursor %d", m.detailTab, m.entryCursor)
	}
}

// ]t and [t step through a change's tour in its order, each step's callout
// above its line, a step outside every hunk or on an untouched file showing
// its line with context, and a tour for another head showing only that it is
// stale.
func TestChangeTour(t *testing.T) {
	t.Parallel()
	m := detailFixture(t, 1, RenderMarkdown)
	head := strings.Repeat("ab", 20)
	change := changes.Change{ID: "branch:bl-1-fix", Stage: changes.StageBranch, State: changes.StateOpen, Branch: "bl-1-fix", Head: head}
	m.data.rows[len(m.data.rows)-1].row.Changes = []changes.Change{change}
	patch := "@@ -10,2 +10,3 @@\n line 10\n-old 11\n+line 11\n+line 12\n"
	m.detailWorker.changeDetail = func(_ context.Context, _ changes.Change, withPatch bool) (changes.Detail, error) {
		return changes.Detail{Files: []changes.File{{Path: "a.go", Status: changes.FileModified, Additions: 2, Deletions: 1, Patch: patch}}, Patched: withPatch}, nil
	}
	var content strings.Builder
	for i := range 40 {
		fmt.Fprintf(&content, "line %d\n", i+1)
	}
	m.detailWorker.fileAt = func(context.Context, changes.Change, string) ([]byte, error) { return []byte(content.String()), nil }
	ref, stored := head, true
	m.detailWorker.tour = func(model.Ref, string) (tour.Stored, bool, error) {
		if !stored {
			return tour.Stored{}, false, nil
		}
		return tour.Stored{Tour: tour.Tour{Ref: ref, Steps: []tour.Step{
			{File: "a.go", Line: 11, Description: "The fix.\x1b]52;c;cHduZWQ=\x07", Criterion: 1},
			{File: "a.go", Line: 30, Description: "Its caller."},
			{File: "b.go", Line: 2, Side: tour.SideOld, Description: "Untouched."},
			{File: "a.go", Line: 11, Side: tour.SideOld, Description: "What it replaced."},
			{File: "a.go", Line: 11, Selection: &tour.Selection{Start: tour.Position{Line: 11}, End: tour.Position{Line: 16}}, Description: "The fix and what follows."},
			{File: "a.go", Line: 39, Selection: &tour.Selection{Start: tour.Position{Line: 39}, End: tour.Position{Line: 42}}, Description: "Past the end."},
		}}}, true, nil
	}
	m.width = 100
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	_ = m.switchDetailTab(tabChanges)
	m = settleDetail(t, m)
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	m, _ = detailKey(m, tea.KeyTab, 0)
	m, _ = detailKey(m, tea.KeyTab, 0)
	m = settleDetail(t, m)
	if m.detailTab != tabChangeDiff || len(m.detailSteps) != 6 {
		t.Fatalf("Diff tab %d steps %v", m.detailTab, m.detailSteps)
	}
	for _, l := range m.detailLines {
		if strings.Contains(l, "\x1b]52") {
			t.Fatalf("tour text kept a control sequence: %q", l)
		}
	}
	for _, step := range []struct {
		keys   string
		index  int
		anchor lineAnchor
		text   string
	}{
		{"]t", 0, lineAnchor{file: "a.go", side: sideNew, line: 11}, "Keep input responsive"},
		{"]t", 1, lineAnchor{file: "a.go", side: sideNew, line: 30}, "Its caller."},
		{"]t", 2, lineAnchor{file: "b.go", side: sideOld, line: 2}, "Untouched."},
		{"]t", 3, lineAnchor{file: "a.go", side: sideOld, line: 11}, "What it replaced."},
		{"]t", 4, lineAnchor{file: "a.go", side: sideNew, line: 11}, "The fix and what follows."},
		{"[t", 3, lineAnchor{file: "a.go", side: sideOld, line: 11}, "What it replaced."},
		{"[t", 2, lineAnchor{file: "b.go", side: sideOld, line: 2}, "Untouched."},
	} {
		for _, r := range step.keys {
			m, _ = detailKey(m, r, 0)
		}
		top := m.detailSteps[step.index].callout
		callout := ansi.Strip(strings.Join(m.detailLines[top:m.detailEntries[m.entryCursor]], "\n"))
		if top < m.detailScroll || m.detailEntries[m.entryCursor] >= m.detailScroll+m.detailVisible() || !strings.Contains(callout, fmt.Sprintf("Step %d/6", step.index+1)) || !strings.Contains(callout, step.text) {
			t.Fatalf("%s scrolled to %d (step at %d) under %q", step.keys, m.detailScroll, top, callout)
		}
		if !slices.ContainsFunc(m.cursorAnchors(), func(a lineAnchor) bool { a.head = ""; return a == step.anchor }) {
			t.Fatalf("%s left the cursor on %v, want %v", step.keys, m.cursorAnchors(), step.anchor)
		}
		if row := ansi.Strip(m.detailLines[m.detailEntries[m.entryCursor]]); step.anchor.side == sideNew && !strings.Contains(row, fmt.Sprintf("line %d", step.anchor.line)) {
			t.Fatalf("%s row %q", step.keys, row)
		}
	}
	// A range marks each of its lines in the gutter on its side, brings the
	// lines outside the hunk in with context, notes lines the file lacks, and
	// stays in view when stepped to.
	marks := func(m Model) {
		t.Helper()
		for n := 10; n <= 19; n++ {
			row := ""
			for _, line := range m.detailEntries {
				if text := strings.TrimRight(ansi.Strip(m.detailLines[line]), " "); strings.HasSuffix(text, fmt.Sprintf("line %d", n)) {
					row = text
				}
			}
			if marked := strings.Contains(row, fmt.Sprintf("%d▎", n)); row == "" || marked != (n >= 11 && n <= 16) {
				t.Fatalf("line %d row %q", n, row)
			}
		}
	}
	marks(m)
	if !slices.ContainsFunc(m.detailLines, func(l string) bool { return ansi.Strip(l) == "Step 6: lines 41–42 aren't in this diff" }) {
		t.Fatal("no note for the range's lines past the end of a.go")
	}
	m.height = 18
	m, _ = detailKey(m, ']', 0)
	m, _ = detailKey(m, 't', 0)
	m, _ = detailKey(m, ']', 0)
	m, _ = detailKey(m, 't', 0)
	if span, cursor := m.detailSteps[4], m.detailEntries[m.entryCursor]; m.tourStep != 4 || cursor < m.detailScroll || span.last >= m.detailScroll+m.detailVisible() || span.last-cursor != 6 {
		t.Fatalf("range step %+v cursor %d scroll %d visible %d", span, cursor, m.detailScroll, m.detailVisible())
	}
	next, _ := m.Update(tea.WindowSizeMsg{Width: 400, Height: 24})
	m = settleDetail(t, next.(Model))
	marks(m)
	next, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = settleDetail(t, next.(Model))
	// Context lines past the hunk are numbered on both sides.
	if anchors := m.anchorsAt(t, "line 30"); !slices.Contains(anchors, lineAnchor{file: "a.go", side: sideOld, line: 29}) {
		t.Fatalf("line 30 resolves to %v", anchors)
	}
	ref = strings.Repeat("cd", 20)
	m, _ = detailKey(m, tea.KeyBackspace, 0)
	m = settleDetail(t, m)
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	m, _ = detailKey(m, tea.KeyTab, 0)
	m, _ = detailKey(m, tea.KeyTab, 0)
	m = settleDetail(t, m)
	m, _ = detailKey(m, ']', 0)
	m, _ = detailKey(m, 't', 0)
	if len(m.detailSteps) != 0 || !strings.Contains(m.notice, "Tour is stale: written for cdcdcdc, the change is now at ababab") || !strings.Contains(ansi.Strip(m.detailLines[0]), "Tour is stale") {
		t.Fatalf("stale tour: steps %v notice %q first line %q", m.detailSteps, m.notice, m.detailLines[0])
	}
	// Uncommitted edits to a step's file move its lines off the tour's ref.
	ref = head
	d := changes.Detail{Files: []changes.File{{Path: "a.go", Status: changes.FileUncommitted, Patch: patch}}}
	if view := m.detailWorker.loadTour(context.Background(), detailRequest{}, change, &d); view == nil || !strings.Contains(view.stale, "a.go has uncommitted changes") {
		t.Fatalf("uncommitted tour: %+v", view)
	}
	// A removed tour is gone from the Diff's next render, not kept from an
	// earlier one.
	stored = false
	m, _ = detailKey(m, tea.KeyBackspace, 0)
	m = settleDetail(t, m)
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	m, _ = detailKey(m, tea.KeyTab, 0)
	m, _ = detailKey(m, tea.KeyTab, 0)
	m = settleDetail(t, m)
	if m.detailTab != tabChangeDiff || len(m.detailSteps) != 0 || m.detailTour != "" || slices.ContainsFunc(m.detailLines, func(l string) bool { return strings.Contains(ansi.Strip(l), "Step ") }) {
		t.Fatalf("removed tour: tab %d steps %v tour %q", m.detailTab, m.detailSteps, m.detailTour)
	}
	// A tour for an ancestor of the head is carried forward: an unchanged
	// line to where it moved, a renamed file's to its new path, and an edited
	// line kept as of the ref, outdated, its file's header under the cursor.
	ref = strings.Repeat("ef", 20)
	m.detailWorker.tour = func(model.Ref, string) (tour.Stored, bool, error) {
		return tour.Stored{Tour: tour.Tour{Ref: ref, Steps: []tour.Step{
			{File: "a.go", Line: 28, Description: "Carried."},
			{File: "a.go", Line: 20, Description: "Edited since."},
			{File: "b.go", Line: 2, Description: "Renamed since."},
		}}}, true, nil
	}
	m.detailWorker.moves = func(_ context.Context, _ changes.Change, from string) (changes.Moves, bool, error) {
		return changes.Moves{Ref: from, OldKnown: true, New: []changes.File{
			{Path: "a.go", Status: changes.FileModified, Patch: "@@ -1,0 +1,2 @@\n+n1\n+n2\n@@ -20 +22 @@\n-ref line 20\n+line 22\n"},
			{Path: "e.go", From: "b.go", Status: changes.FileRenamed},
		}}, true, nil
	}
	m.detailWorker.movedFile = func(_ changes.Moves, _ context.Context, path string, _ bool) ([]byte, bool, error) {
		return []byte(strings.ReplaceAll(content.String(), "line", "ref line")), true, nil
	}
	m, _ = detailKey(m, tea.KeyBackspace, 0)
	m = settleDetail(t, m)
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	m, _ = detailKey(m, tea.KeyTab, 0)
	m, _ = detailKey(m, tea.KeyTab, 0)
	m = settleDetail(t, m)
	if len(m.detailSteps) != 3 || ansi.Strip(m.detailLines[0]) != "Tour carried forward from efefefe to abababa: 1 of 3 steps outdated." {
		t.Fatalf("carried tour: steps %v first line %q", m.detailSteps, m.detailLines[0])
	}
	m.tourStep = -1
	for _, step := range []struct {
		index  int
		anchor *lineAnchor
		text   string
	}{
		{0, &lineAnchor{file: "a.go", side: sideNew, line: 30}, "Carried."},
		{1, nil, "20 ref line 20"},
		{2, &lineAnchor{file: "e.go", side: sideNew, line: 2}, "Renamed since."},
	} {
		m, _ = detailKey(m, ']', 0)
		m, _ = detailKey(m, 't', 0)
		span := m.detailSteps[step.index]
		callout := ansi.Strip(strings.Join(m.detailLines[span.callout:span.callout+5], "\n"))
		if !strings.Contains(callout, step.text) {
			t.Fatalf("step %d callout %q", step.index+1, callout)
		}
		anchors := m.cursorAnchors()
		if step.anchor == nil {
			if row := ansi.Strip(m.detailLines[m.detailEntries[m.entryCursor]]); !span.outdated || slices.ContainsFunc(anchors, func(a lineAnchor) bool { return a.line != 0 }) || !strings.Contains(row, "a.go") || !strings.Contains(callout, "Outdated: changed since efefefe") {
				t.Fatalf("outdated step: span %+v cursor row %q anchors %v callout %q", span, row, anchors, callout)
			}
			continue
		}
		if !slices.ContainsFunc(anchors, func(a lineAnchor) bool { a.head = ""; return a == *step.anchor }) {
			t.Fatalf("step %d left the cursor on %v, want %v", step.index+1, anchors, *step.anchor)
		}
	}
}

// anchorsAt is what the Diff row containing text resolves to.
func (m Model) anchorsAt(t *testing.T, text string) []lineAnchor {
	t.Helper()
	for i, line := range m.detailEntries {
		if strings.Contains(ansi.Strip(m.detailLines[line]), text) {
			m.entryCursor = i
			var out []lineAnchor
			for _, a := range m.cursorAnchors() {
				a.head = ""
				out = append(out, a)
			}
			return out
		}
	}
	t.Fatalf("no Diff row with %q", text)
	return nil
}

// A pull request's change view shows its verdict and reasons, failing checks
// first, reviewers, About, and description, each reason, check, and reviewer
// an entry that O opens and enter follows; passing checks fold past six; its
// Conversation lists unresolved threads first; its Changes entry counts the
// unresolved threads; and an action's return reads the pull request again.
func TestChangeViewReview(t *testing.T) {
	t.Parallel()
	m := detailFixture(t, 1, RenderMarkdown)
	pr := changes.Change{ID: "pr:45", Stage: changes.StagePR, State: changes.StateOpen, Number: 45, Title: "Fix", URL: "https://github.com/o/r/pull/45", Review: changes.ReviewChanges, Checks: changes.ChecksFailing}
	m.data.rows[len(m.data.rows)-1].row.Changes = []changes.Change{pr}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	review := changes.Review{
		Body:      "Closes BL-1 with **care**",
		Checks:    []changes.Check{{Name: "test", State: changes.ChecksPassing, URL: "https://ci/test"}, {ID: "CR_push", Name: "lint", State: changes.ChecksPassing, URL: "https://ci/lint-push"}, {ID: "CR_pr", Name: "lint", State: changes.ChecksFailing, URL: "https://ci/lint"}},
		Reviewers: []changes.Reviewer{{Login: "ann", State: changes.ReviewApproved}, {Login: "bo", State: changes.ReviewChanges}},
		Comments:  []changes.Comment{{Author: "cy", Body: "first comment", Time: at}, {Author: "bo", State: changes.ReviewChanges, Body: "please fix", Time: at.Add(30 * time.Minute), URL: "https://github.com/o/r/pull/45#review-2"}},
		Threads: []changes.Thread{
			{Path: "a.go", Line: 3, Resolved: true, Comments: []changes.Comment{{Author: "ann", Body: "settled", Time: at.Add(2 * time.Hour)}}},
			{ID: "T_b", Path: "b.go", Line: 7, Comments: []changes.Comment{{Author: "bo", Body: "why this? " + strings.Repeat("and this ", 400), Time: at.Add(time.Hour), URL: "https://github.com/o/r/pull/45#r1"}}},
		},
	}
	m.detailWorker.changeDetail = func(context.Context, changes.Change, bool) (changes.Detail, error) {
		return changes.Detail{Files: []changes.File{{Path: "b.go", Status: changes.FileModified, Patch: "@@ -5,3 +5,4 @@\n a\n b\n+c\n d\n"}}}, nil
	}
	var fresh atomic.Int32
	m.detailWorker.changeReview = func(_ context.Context, _ changes.Change, refresh bool) (changes.Review, error) {
		if refresh {
			fresh.Add(1)
		}
		return review, nil
	}
	m.detailWorker.enrich = func(_ context.Context, cs []changes.Change, _ bool) []changes.Change {
		out := slices.Clone(cs)
		n := review.Unresolved()
		out[0].Unresolved = &n
		return out
	}
	var opened string
	m.opts.OpenURL = func(_ context.Context, value string) error { opened = value; return nil }
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	_ = m.switchDetailTab(tabChanges)
	m = settleDetail(t, m)
	if content := m.View().Content; !strings.Contains(content, "changes requested  1 unresolved") {
		t.Fatalf("Changes entry lacks unresolved count\n%s", content)
	}
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	content := m.View().Content
	last := -1
	for _, want := range []string{"✕ Blocked  1 failing · changes requested", "Merge      ✕ Blocked", "✕ lint failed", "✎ bo requested changes", "● 1 unresolved thread", "Checks", "✕ lint", "✓ test", "Reviews", "ann  approved", "bo   changes requested", "About", "Closes BL-1"} {
		i := strings.Index(content[last+1:], want)
		if i < 0 {
			t.Fatalf("Overview lacks %q after the line before it\n%s", want, content)
		}
		last += 1 + i
	}
	// Entries: the three reasons, the three checks, then the two reviewers.
	// Enter on the failing check's reason opens its check view one level
	// under Overview, whose log yl copies and whose steps O opens; backspace
	// returns to the reason.
	m.detailWorker.changeCheck = func(_ context.Context, _ changes.Change, check changes.Check, _ bool) (changes.CheckDetail, error) {
		// The passing push run shares the failing check's name.
		if check.ID != "CR_pr" {
			return changes.CheckDetail{}, errors.New("read " + check.ID)
		}
		return changes.CheckDetail{Steps: []changes.Step{{Number: 1, Name: "Run lint", Status: changes.CheckFailed, URL: "https://ci/lint#step:1:1"}},
			Annotations: []changes.Annotation{{Path: "a.go", Line: 3, Level: "failure", Message: "unused x"}}, Log: "lint ./...\n##[error]Process completed with exit code 1."}, nil
	}
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	content = m.View().Content
	last = -1
	for _, want := range []string{"✕ lint", "failing", "Steps", "✕ Run lint", "Annotations", "a.go:3  unused x", "Log", "lint ./...", "##[error]Process completed"} {
		i := strings.Index(content[last+1:], want)
		if i < 0 || strings.Contains(content, "Merge ") {
			t.Fatalf("check view lacks %q after the line before it\n%s", want, content)
		}
		last += 1 + i
	}
	m, _ = detailKey(m, 'j', 0)
	if _, cmd := detailKey(m, 'O', 0); cmd == nil || cmd() == nil || opened != "https://ci/lint#step:1:1" {
		t.Fatalf("O opened %q, not the step under the cursor", opened)
	}
	m, _ = detailKey(m, 'y', 0)
	if m, _ = detailKey(m, 'l', 0); m.notice != "Copied the log excerpt." {
		t.Fatalf("yl: %q", m.notice)
	}
	m, _ = detailKey(m, tea.KeyBackspace, 0)
	m = settleDetail(t, m)
	if content = m.View().Content; m.check != nil || m.entryCursor != 0 || !strings.Contains(content, "Merge      ✕ Blocked") {
		t.Fatalf("backspace left the check view: cursor %d\n%s", m.entryCursor, content)
	}
	for range 4 {
		m, _ = detailKey(m, 'j', 0)
	}
	if _, cmd := detailKey(m, 'O', 0); cmd == nil || cmd() == nil || opened != "https://ci/test" {
		t.Fatalf("O opened %q, not the check under the cursor", opened)
	}
	for range 3 {
		m, _ = detailKey(m, 'j', 0)
	}
	m, _ = detailKey(m, tea.KeyEnter, 0)
	if m = settleDetail(t, m); m.detailTab != tabChangeConversation || m.detailIDs[m.entryCursor] != "https://github.com/o/r/pull/45#review-2" {
		t.Fatalf("enter on bo opened tab %d at %d of %q", m.detailTab, m.entryCursor, m.detailIDs)
	}
	_ = m.switchDetailTab(tabChangeOverview)
	m = settleDetail(t, m)
	m, _ = detailKey(m, 'j', 0)
	m, _ = detailKey(m, 'j', 0)
	m, _ = detailKey(m, tea.KeyEnter, 0)
	if m = settleDetail(t, m); m.detailTab != tabChangeDiff || m.cursorThread() != "T_b" {
		t.Fatalf("enter on unresolved threads opened tab %d at %d", m.detailTab, m.entryCursor)
	}
	// backspace returns to the reason it came from, then closes the change.
	if m, _ = detailKey(m, tea.KeyBackspace, 0); m.detailTab != tabChangeOverview || m.entryCursor != 2 || m.change == nil {
		t.Fatalf("backspace from the Diff: tab %d at %d", m.detailTab, m.entryCursor)
	}
	// ann approved without a comment, so has no Conversation entry, but has
	// reviewed.
	_ = m.switchDetailTab(tabChangeOverview)
	m = settleDetail(t, m)
	m.entryCursor = slices.Index(m.detailLinks, linkReview+"ann")
	m, _ = detailKey(m, tea.KeyEnter, 0)
	if m = settleDetail(t, m); m.detailTab != tabChangeConversation || strings.Contains(m.notice, "hasn't reviewed") {
		t.Fatalf("enter on ann's approval: tab %d, notice %q", m.detailTab, m.notice)
	}

	// Past six checks, passing ones fold into one entry that enter and za
	// toggle; a conflict's enter opens ! on the change's actions, and the
	// action's return reads the pull request again.
	checks := review.Checks
	for i := range 6 {
		review.Checks = append(review.Checks, changes.Check{Name: "unit-" + strconv.Itoa(i), State: changes.ChecksPassing, Status: changes.CheckPassed})
	}
	review.MergeState = "dirty"
	_ = m.switchDetailTab(tabChangeOverview)
	m = settleDetail(t, m)
	if content := m.View().Content; !strings.Contains(content, "✓ 8 passing") || strings.Contains(content, "unit-0") || !strings.Contains(content, "⚠ Conflicts") {
		t.Fatalf("Overview didn't fold passing checks\n%s", content)
	}
	fold := slices.Index(m.detailLinks, linkFold)
	m.entryCursor = fold
	m, _ = detailKey(m, tea.KeyEnter, 0)
	if m = settleDetail(t, m); !strings.Contains(m.View().Content, "unit-0") || m.entryCursor != fold {
		t.Fatalf("enter didn't unfold the checks\n%s", m.View().Content)
	}
	m, _ = detailKey(m, 'z', 0)
	m, _ = detailKey(m, 'a', 0)
	if m = settleDetail(t, m); strings.Contains(m.View().Content, "unit-0") {
		t.Fatalf("za didn't fold the checks\n%s", m.View().Content)
	}
	m.entryCursor = slices.Index(m.detailLinks, linkActions)
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m = next.(Model); !m.launcher.open || m.actionChange == nil || m.actionChange.Number != "45" {
		t.Fatalf("enter on conflicts: launcher %v, change %+v", m.launcher.open, m.actionChange)
	}
	m.launcher = launcherState{}
	before := fresh.Load()
	next, _ = m.Update(actionFinishedMsg{message: "merged"})
	if m = settleDetail(t, next.(Model)); fresh.Load() == before {
		t.Fatal("an action's return didn't read the pull request again")
	}
	// Held j over 300 unfolded checks stays within the §11 navigation
	// budget, whose in-process time BL_TUI_MEASURE=1 logs.
	review.Checks = nil
	for i := range 300 {
		review.Checks = append(review.Checks, changes.Check{Name: "job-" + strconv.Itoa(i), State: changes.ChecksFailing, Status: changes.CheckFailed, StartedAt: at, CompletedAt: at.Add(time.Minute)})
	}
	m.submitDetail(true)
	m = settleDetail(t, m)
	m.entryCursor = 0
	samples := make([]time.Duration, 0, len(m.detailEntries))
	for range len(m.detailLines) {
		if m.entryCursor == len(m.detailEntries)-1 {
			break
		}
		start := time.Now()
		m, _ = detailKey(m, 'j', 0)
		_ = m.View()
		samples = append(samples, time.Since(start))
	}
	if m.entryCursor != len(m.detailEntries)-1 || len(m.detailEntries) < 600 {
		t.Fatalf("held j over %d entries stopped at %d", len(m.detailEntries), m.entryCursor)
	}
	if os.Getenv("BL_TUI_MEASURE") == "1" {
		slices.Sort(samples)
		t.Logf("held j over 300 checks Update+View p95=%s max=%s", samples[(len(samples)*95-1)/100], samples[len(samples)-1])
	}
	review.Checks, review.MergeState = checks, ""
	_ = m.switchDetailTab(tabChangeConversation)
	m = settleDetail(t, m)
	content = strings.Join(m.detailLines, "\n")
	if b, c, a := strings.Index(content, "b.go:7"), strings.Index(content, "first comment"), strings.Index(content, "✓ 1 resolved thread"); b < 0 || c < b || a < c || strings.Contains(content, "a.go:3") {
		t.Fatalf("Conversation not unresolved first, resolved folded\n%s", content)
	}
	if !strings.Contains(m.View().Content, "Conversation 1") {
		t.Fatalf("Conversation tab lacks its unresolved count\n%s", m.View().Content)
	}
	folded := m
	folded.entryCursor = len(folded.detailEntries) - 1
	folded, _ = detailKey(folded, tea.KeyEnter, 0)
	if folded = settleDetail(t, folded); !strings.Contains(strings.Join(folded.detailLines, "\n"), "a.go:3") || folded.entryCursor != len(folded.detailEntries)-2 {
		t.Fatalf("enter didn't open the resolved threads\n%s", strings.Join(folded.detailLines, "\n"))
	}
	if _, cmd := detailKey(m, 'O', 0); cmd == nil || cmd() == nil || opened != "https://github.com/o/r/pull/45#r1" {
		t.Fatalf("O opened %q, not the thread under the cursor", opened)
	}
	// A thread taller than the view scrolls before the cursor moves on.
	if m, _ = detailKey(m, 'j', 0); m.detailScroll != 1 || m.entryCursor != 0 {
		t.Fatalf("j on a tall thread: scroll %d, cursor %d", m.detailScroll, m.entryCursor)
	}

	// c on a thread drafts a reply to it, into the review draft rather than
	// the item's comments, and r submits the draft with the chosen event.
	drafts := &fakeReviewer{draft: changes.Draft{URL: pr.URL}}
	m.reviewer, m.detailWorker.changeDraft = drafts, drafts.Draft
	m.submitDetail(true)
	m = settleDetail(t, m)
	m, cmd := detailKey(m, 'c', 0)
	prepared, ok := cmd().(reviewPreparedMsg)
	if !ok || prepared.err != nil || prepared.edit.reply == nil || prepared.edit.reply.Thread != "T_b" {
		t.Fatalf("c on a thread prepared %+v", prepared)
	}
	t.Cleanup(func() { _ = os.Remove(prepared.edit.path) })
	next, _ = m.Update(prepared)
	if err := os.WriteFile(prepared.edit.path, []byte("fixed in abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	next, cmd = next.Update(editFinishedMsg{})
	next, _ = next.Update(cmd())
	m = settleDetail(t, next.(Model))
	if d := drafts.saved(); len(d.Replies) != 1 || d.Replies[0].Body != "fixed in abc" || d.Replies[0].Path != "b.go" {
		t.Fatalf("saved draft %+v", d)
	}
	_ = m.switchDetailTab(tabChangeOverview)
	if m = settleDetail(t, m); !strings.Contains(m.View().Content, "1 reply") {
		t.Fatalf("Overview lacks the draft\n%s", m.View().Content)
	}
	// A Diff line comment anchors to the head's line, never to an
	// uncommitted file's, whose lines may be other lines at head.
	diff := m
	diff.detailTab, diff.detailRows, diff.detailDirty, diff.entryCursor = tabChangeDiff, []diffRow{{file: "a.go", old: 2, new: 3}}, []string{"a.go"}, 0
	if next, cmd := detailKey(diff, 'c', 0); cmd != nil || !strings.Contains(next.notice, "uncommitted") {
		t.Fatalf("c on an uncommitted line: %q", next.notice)
	}
	diff.detailDirty = nil
	_, cmd = detailKey(diff, 'c', 0)
	line, ok := cmd().(reviewPreparedMsg)
	t.Cleanup(func() { _ = os.Remove(line.edit.path) })
	if !ok || line.edit.comment == nil || line.edit.comment.Line != 3 || line.edit.comment.Old || line.edit.comment.Path != "a.go" {
		t.Fatalf("c on a Diff line prepared %+v", line)
	}
	m, _ = detailKey(m, 'r', 0)
	if !m.review.prompt || !strings.Contains(m.View().Content, "Request changes") {
		t.Fatalf("r opened no submit prompt\n%s", m.View().Content)
	}
	m, cmd = detailKey(m, 'a', 0)
	submitted, ok := cmd().(reviewSubmittedMsg)
	if !ok || submitted.err != nil || drafts.event != changes.EventApprove {
		t.Fatalf("a submitted %q: %+v", drafts.event, submitted)
	}
	review.Blocked = "bl-cli lacks Pull requests: write"
	next, _ = m.Update(submitted)
	m = settleDetail(t, next.(Model))
	if m, cmd = detailKey(m, 'c', 0); cmd != nil || !strings.Contains(m.notice, "Pull requests: write") {
		t.Fatalf("blocked c: %q", m.notice)
	}
	if m, cmd = detailKey(m, 'x', 0); cmd != nil || !strings.Contains(m.notice, "Pull requests: write") {
		t.Fatalf("blocked x: %q", m.notice)
	}
}

// TestDiffThreads checks that review threads sit under their line on their
// side, in either layout and on a renamed file, that ]u steps through the
// unresolved ones, and that held j over a long diff with threads stays
// within budget.
func TestDiffThreads(t *testing.T) {
	t.Parallel()
	m := detailFixture(t, 1, RenderMarkdown)
	pr := changes.Change{ID: "pr:45", Stage: changes.StagePR, State: changes.StateOpen, Number: 45, Head: "abc", URL: "https://github.com/o/r/pull/45"}
	m.data.rows[len(m.data.rows)-1].row.Changes = []changes.Change{pr}
	comment := func(author, body string) []changes.Comment {
		return []changes.Comment{{Author: author, Body: body}}
	}
	review := changes.Review{Head: "abc", Threads: []changes.Thread{
		{ID: "T1", Path: "a.go", Line: 2, Comments: comment("ann", "fix z")},
		{ID: "T2", Path: "a.go", Line: 2, Old: true, Comments: comment("bo", "why y")},
		{ID: "T3", Path: "old.go", Line: 10, Comments: comment("cy", "rename q")},
		{ID: "T4", Path: "a.go", Line: 3, Resolved: true, Comments: comment("ann", "fine w")},
		{ID: "T5", Path: "a.go", Line: 1, Outdated: true, Comments: comment("bo", "gone")},
	}}
	files := []changes.File{
		{Path: "a.go", Status: changes.FileModified, Patch: "@@ -1,3 +1,3 @@\n x\n-y\n+z\n w\n"},
		{Path: "new.go", From: "old.go", Status: changes.FileRenamed, Patch: "@@ -10,2 +10,2 @@\n-p\n+q\n r\n"},
	}
	var mu sync.Mutex
	m.detailWorker.changeDetail = func(context.Context, changes.Change, bool) (changes.Detail, error) {
		mu.Lock()
		defer mu.Unlock()
		return changes.Detail{Files: files}, nil
	}
	freshReads := 0
	m.detailWorker.changeReview = func(_ context.Context, _ changes.Change, fresh bool) (changes.Review, error) {
		mu.Lock()
		defer mu.Unlock()
		if fresh {
			freshReads++
		}
		return review, nil
	}
	drafts := &fakeReviewer{draft: changes.Draft{URL: pr.URL, Comments: []changes.LineComment{{Head: "abc", Path: "a.go", Line: 3, Body: "draft note"}}}}
	m.reviewer, m.detailWorker.changeDraft = drafts, drafts.Draft
	m.width = 100
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	_ = m.switchDetailTab(tabChanges)
	m = settleDetail(t, m)
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)

	// Files counts each file's unresolved threads, the outdated one too, and
	// enter opens the Diff at the file, which backspace returns from.
	_ = m.switchDetailTab(tabChangeFiles)
	m = settleDetail(t, m)
	if l := m.detailLines[m.detailEntries[0]]; !strings.Contains(l, "● 3") {
		t.Fatalf("Files row lacks its unresolved count: %q", l)
	}
	m, _ = detailKey(m, 'j', 0)
	m, _ = detailKey(m, tea.KeyEnter, 0)
	if m = settleDetail(t, m); m.detailTab != tabChangeDiff || m.detailEntries[m.entryCursor] != m.detailFiles[1] {
		t.Fatalf("enter on new.go opened tab %d at line %d", m.detailTab, m.detailEntries[m.entryCursor])
	}
	rowOf := func(m Model, key string) int {
		return slices.IndexFunc(m.detailRows, func(r diffRow) bool { return r.thread == key })
	}
	under := func(m Model, key string) diffRow {
		n := rowOf(m, key)
		if n < 1 {
			t.Fatalf("no thread %s in the Diff", key)
		}
		return m.detailRows[n-1]
	}
	// Each thread is under the row showing its line on its side; the
	// renamed file's thread names its old path.
	for key, want := range map[string]diffRow{"T1": {file: "a.go", new: 2}, "T2": {file: "a.go", old: 2}, "T3": {file: "new.go", new: 10}} {
		if got := under(m, key); got != want {
			t.Fatalf("%s under %+v, want %+v", key, got, want)
		}
	}
	if rowOf(m, "T5") >= 0 {
		t.Fatal("the outdated thread shows in the Diff")
	}
	text := strings.Join(m.detailLines, "\n")
	for _, want := range []string{"fix z", "why y", "rename q", "✎ draft", "draft note"} {
		if !strings.Contains(text, want) {
			t.Fatalf("Diff lacks %q\n%s", want, text)
		}
	}
	folded := func(m Model) bool {
		for _, l := range m.detailLines {
			if strings.Contains(l, "fine w") {
				return strings.Contains(l, "✓")
			}
		}
		t.Fatal("Diff lacks the resolved thread")
		return false
	}
	if !folded(m) {
		t.Fatal("the resolved thread isn't folded")
	}
	m, _ = detailKey(m, tea.KeyBackspace, 0)
	if m = settleDetail(t, m); m.detailTab != tabChangeFiles || m.entryCursor != 1 {
		t.Fatalf("backspace returned to tab %d at %d", m.detailTab, m.entryCursor)
	}
	// A tab chosen directly drops the return, so backspace closes the change.
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	_ = m.switchDetailTab(tabChangeOverview)
	if _ = m.switchDetailTab(tabChangeDiff); m.changeReturn != nil {
		t.Fatalf("a directly chosen Diff returns to %+v", *m.changeReturn)
	}

	// ]u and [u step through unresolved threads in diff order, wrapping and
	// skipping resolved and outdated ones; a thread has no line to comment on.
	_ = m.switchDetailTab(tabChangeDiff)
	m = settleDetail(t, m)
	for i, step := range []struct{ keys, want, notice string }{
		{"]u", "T2", ""}, {"]u", "T1", ""}, {"]u", "T3", ""}, {"]u", "T2", "Wrapped"}, {"[u", "T3", "Wrapped"}, {"[u", "T1", ""},
	} {
		m.notice = ""
		for _, r := range step.keys {
			m, _ = detailKey(m, r, 0)
		}
		if m.cursorThread() != step.want || !strings.Contains(m.notice, step.notice) || step.notice == "" && m.notice != "" {
			t.Fatalf("step %d %s: on %q, notice %q", i, step.keys, m.cursorThread(), m.notice)
		}
	}
	if anchors := m.cursorAnchors(); len(anchors) != 0 {
		t.Fatalf("a thread resolves to %v", anchors)
	}
	// enter shows the resolved thread whole and keeps the cursor on it; the
	// cursor stays on a thread as the layout splits, where the old side's
	// thread is in the left half and the new side's in the right.
	m.entryCursor = rowOf(m, "T4")
	m, _ = detailKey(m, tea.KeyEnter, 0)
	if m = settleDetail(t, m); folded(m) || m.cursorThread() != "T4" {
		t.Fatalf("enter on a resolved thread: folded %v, cursor on %q", folded(m), m.cursorThread())
	}
	m.entryCursor = rowOf(m, "T1")
	next, _ := m.Update(tea.WindowSizeMsg{Width: 400, Height: 24})
	m = settleDetail(t, next.(Model))
	if m.cursorThread() != "T1" {
		t.Fatalf("split moved the cursor to %q", m.cursorThread())
	}
	half := (m.detailWidth() - 2*detailPad - 1) / 2
	for key, left := range map[string]bool{"T1": false, "T2": true} {
		head := ansi.Strip(m.detailLines[m.detailEntries[rowOf(m, key)]])
		if column := ansi.StringWidth(head[:strings.Index(head, "●")]); column < half != left {
			t.Fatalf("%s at column %d of a %d-column half", key, column, half)
		}
	}
	if got := under(m, "T2"); got.old != 2 {
		t.Fatalf("split T2 under %+v", got)
	}

	// x resolves the Diff thread under the cursor once: it shows pending, a
	// second x sends nothing that could toggle it back, and after an unknown
	// outcome a fresh re-read decides what shows.
	written := func(cmd tea.Cmd) threadWrittenMsg {
		t.Helper()
		if cmd != nil {
			for _, c := range cmd().(tea.BatchMsg) {
				if c == nil {
					continue
				}
				if msg, ok := c().(threadWrittenMsg); ok {
					return msg
				}
			}
		}
		t.Fatal("x sent no thread write")
		return threadWrittenMsg{}
	}
	drafts.resolveErr = source.Refuse("unknown-outcome", "sent but unconfirmed")
	m, cmd := detailKey(m, 'x', 0)
	write := written(cmd)
	if m = settleDetail(t, m); !strings.Contains(strings.Join(m.detailLines, "\n"), "… resolving") {
		t.Fatalf("x shows no pending mark\n%s", strings.Join(m.detailLines, "\n"))
	}
	if m, cmd = detailKey(m, 'x', 0); cmd != nil || !strings.Contains(m.notice, "being confirmed") {
		t.Fatalf("second x while pending: %q", m.notice)
	}
	mu.Lock()
	review.Threads[0].Resolved = true // GitHub applied it despite the lost reply.
	reads := freshReads
	mu.Unlock()
	next, _ = m.Update(write)
	m = settleDetail(t, next.(Model))
	mu.Lock()
	reads = freshReads - reads
	mu.Unlock()
	if text := strings.Join(m.detailLines, "\n"); reads == 0 || strings.Contains(text, "resolving") || len(m.threadWrites) != 0 || !slices.Equal(drafts.resolved, []string{"T1 true"}) {
		t.Fatalf("re-read after an unknown outcome: %d fresh reads, writes %v, sent %v\n%s", reads, m.threadWrites, drafts.resolved, text)
	}
	// A refusal stays on the thread with GitHub's reason, and x in
	// Conversation tries the thread under its cursor again.
	m.entryCursor = rowOf(m, "T2")
	drafts.resolveErr = source.Refuse("rejected", "GitHub refused: thread is locked")
	m, cmd = detailKey(m, 'x', 0)
	next, _ = m.Update(written(cmd))
	if m = settleDetail(t, next.(Model)); !strings.Contains(strings.Join(m.detailLines, "\n"), "✕ GitHub refused: thread is locked") {
		t.Fatalf("refusal not shown\n%s", strings.Join(m.detailLines, "\n"))
	}
	_ = m.switchDetailTab(tabChangeConversation)
	m = settleDetail(t, m)
	m.entryCursor = slices.Index(m.detailLinks, linkThread+"T2")
	if text := strings.Join(m.detailLines, "\n"); m.entryCursor < 0 || !strings.Contains(text, "✕ GitHub refused") {
		t.Fatalf("Conversation lacks the refusal at %d\n%s", m.entryCursor, text)
	}
	drafts.resolveErr = nil
	m, cmd = detailKey(m, 'x', 0)
	_ = written(cmd)
	if m = settleDetail(t, m); !slices.Equal(drafts.resolved, []string{"T1 true", "T2 true", "T2 true"}) || !strings.Contains(strings.Join(m.detailLines, "\n"), "… resolving") {
		t.Fatalf("x in Conversation sent %v\n%s", drafts.resolved, strings.Join(m.detailLines, "\n"))
	}
	m.threadWrites = nil
	_ = m.switchDetailTab(tabChangeDiff)
	m = settleDetail(t, m)

	// Held j over a 10,000-line diff with 100 threads stays within the §11
	// navigation budget, whose in-process time BL_TUI_MEASURE=1 logs.
	var patch strings.Builder
	patch.WriteString("@@ -0,0 +1,10000 @@\n")
	mu.Lock()
	review.Threads = nil
	for i := 1; i <= 10000; i++ {
		fmt.Fprintf(&patch, "+\tline := %d\n", i)
		if i%100 == 0 {
			review.Threads = append(review.Threads, changes.Thread{ID: "L" + strconv.Itoa(i), Path: "long.go", Line: i, Comments: comment("ann", "note on "+strconv.Itoa(i))})
		}
	}
	files = []changes.File{{Path: "long.go", Status: changes.FileAdded, Patch: patch.String()}}
	mu.Unlock()
	next, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = next.(Model)
	m.detailExpanded = true
	m.submitDetail(true)
	m = settleDetail(t, m)
	if len(m.detailThreads) != 100 {
		t.Fatalf("long diff shows %d of 100 threads", len(m.detailThreads))
	}
	m.entryCursor, m.detailScroll = 0, 0
	samples := make([]time.Duration, 0, len(m.detailEntries))
	for m.entryCursor < len(m.detailEntries)-1 {
		start := time.Now()
		m, _ = detailKey(m, 'j', 0)
		_ = m.View()
		samples = append(samples, time.Since(start))
	}
	if len(samples) != len(m.detailEntries)-1 {
		t.Fatalf("held j took %d presses over %d entries", len(samples), len(m.detailEntries))
	}
	if os.Getenv("BL_TUI_MEASURE") == "1" {
		slices.Sort(samples)
		t.Logf("held j over 10,000 lines and 100 threads Update+View p95=%s max=%s", samples[(len(samples)*95-1)/100], samples[len(samples)-1])
	}
}

// fakeReviewer keeps one draft in memory and records the submitted event
// and each thread write, which answers resolveErr.
type fakeReviewer struct {
	mu         sync.Mutex
	draft      changes.Draft
	event      string
	resolved   []string
	resolveErr error
}

func (f *fakeReviewer) ResolveThread(_ context.Context, _ changes.Change, thread string, resolve bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resolved = append(f.resolved, thread+" "+strconv.FormatBool(resolve))
	return f.resolveErr
}

func (f *fakeReviewer) Draft(changes.Change) (changes.Draft, error) { return f.saved(), nil }
func (f *fakeReviewer) saved() changes.Draft {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.draft
}
func (f *fakeReviewer) SaveDraft(d changes.Draft) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.draft = d
	return nil
}
func (f *fakeReviewer) Submit(_ context.Context, _ changes.Change, event string) (changes.Draft, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.event = event
	return changes.Draft{URL: f.draft.URL}, nil
}

// Catches a shown pull request's reader leaking after its view closes or the
// selection moves, which burns the account's rate limit, a pull request that
// isn't shown being read, and a finished check or new verdict not reaching the
// status bar.
func TestChangeViewPoll(t *testing.T) {
	t.Parallel()
	m := detailFixture(t, 2, RenderMarkdown)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	m.opts.Now = func() time.Time { return now }
	pr := func(n int) changes.Change {
		return changes.Change{ID: "pr:" + strconv.Itoa(n), Stage: changes.StagePR, State: changes.StateOpen, Number: n, URL: "https://github.com/o/r/pull/" + strconv.Itoa(n)}
	}
	last := len(m.data.rows) - 1
	m.data.rows[last-1].row.Changes = []changes.Change{pr(46)}
	m.data.rows[last].row.Changes = []changes.Change{pr(45)}
	m.selected = last
	var mu sync.Mutex
	reads := map[int]int{}
	state := "blocked"
	checks := []changes.Check{{Name: "test", State: changes.ChecksPending, Status: changes.CheckRunning}, {Name: "lint", State: changes.ChecksPassing, Status: changes.CheckPassed}}
	set := func(merge string, test, lint changes.Check) {
		mu.Lock()
		defer mu.Unlock()
		state, checks = merge, []changes.Check{test, lint}
	}
	read := func(n int) int {
		mu.Lock()
		defer mu.Unlock()
		return reads[n]
	}
	m.detailWorker.changeDetail = func(context.Context, changes.Change, bool) (changes.Detail, error) { return changes.Detail{}, nil }
	m.detailWorker.changeReview = func(_ context.Context, c changes.Change, fresh bool) (changes.Review, error) {
		mu.Lock()
		defer mu.Unlock()
		if fresh {
			reads[c.Number]++
		}
		return changes.Review{MergeState: state, Checks: slices.Clone(checks)}, nil
	}
	review := m.detailWorker.changeReview
	m.detailWorker.enrich = func(ctx context.Context, cs []changes.Change, fresh bool) []changes.Change {
		out := slices.Clone(cs)
		for i := range out {
			r, _ := review(ctx, out[i], fresh)
			merge := changes.Verdict(out[i], r)
			out[i].CheckRuns, out[i].Merge = r.Checks, &merge
		}
		return out
	}
	refresh := func(m Model) Model {
		t.Helper()
		now = now.Add(time.Minute)
		next, _ := m.Update(forgedMsg{})
		return settleDetail(t, next.(Model))
	}
	idle := func(m Model) Model {
		t.Helper()
		now = now.Add(time.Minute)
		next, _ := m.Update(forgedMsg{})
		m = next.(Model)
		select {
		case <-m.detailWorker.results:
			t.Fatal("a forge refresh read a pull request that isn't shown")
		case <-time.After(100 * time.Millisecond):
		}
		return m
	}
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	_ = m.switchDetailTab(tabChanges)
	m = settleDetail(t, m)
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	if m.change == nil || m.change.Number != 45 {
		t.Fatalf("change view not open on #45: %+v", m.change)
	}
	before := read(45)
	for range 3 {
		m = refresh(m)
	}
	if read(45) != before+3 || read(46) != 0 || m.notice != "" {
		t.Fatalf("three refreshes read #45 %d times and #46 %d times, notice %q", read(45)-before, read(46), m.notice)
	}

	passed := changes.Check{Name: "test", State: changes.ChecksPassing, Status: changes.CheckPassed}
	lint := changes.Check{Name: "lint", State: changes.ChecksPassing, Status: changes.CheckPassed}
	set("clean", passed, lint)
	if m = refresh(m); m.notice != "✓ checks passed · #45 ready" {
		t.Fatalf("checks finishing: notice %q", m.notice)
	}
	if m, _ = detailKey(m, 'j', 0); m.notice != "" {
		t.Fatalf("a key kept the notice %q", m.notice)
	}
	set("blocked", passed, changes.Check{Name: "lint", State: changes.ChecksPending, Status: changes.CheckRunning})
	if m = refresh(m); m.notice != "#45 running" {
		t.Fatalf("a rerun: notice %q", m.notice)
	}
	set("blocked", passed, changes.Check{Name: "lint", State: changes.ChecksFailing, Status: changes.CheckTimedOut})
	if m = refresh(m); m.notice != "✕ lint timed out · #45 blocked" {
		t.Fatalf("a failed check: notice %q", m.notice)
	}

	// The Changes tab shows #45 too; its Overview, another item, or a closed
	// detail shows none.
	m, _ = detailKey(m, tea.KeyBackspace, 0)
	m = settleDetail(t, m)
	before = read(45)
	if m = refresh(m); m.change != nil || read(45) != before+1 {
		t.Fatalf("the Changes tab read #45 %d times on a refresh", read(45)-before)
	}
	_ = m.switchDetailTab(tabOverview)
	m = settleDetail(t, m)
	m = idle(m)
	m, _ = detailKey(m, 'K', 0)
	m = settleDetail(t, m)
	m = idle(m)
	m, _ = detailKey(m, 'q', 0)
	m = idle(m)
	if read(45) != before+1 || read(46) != 0 {
		t.Fatalf("after the view moved and closed, #45 was read %d more times and #46 %d", read(45)-before-1, read(46))
	}
}

// Supported Mermaid captions open a full-screen diagram that scrolls both ways
// and returns to detail where it was; unsupported and nested ones stay source.
func TestDetailDiagrams(t *testing.T) {
	t.Parallel()
	wide := "graph TD\nA --> B\nB --> C\nC --> D\nD --> E\n"
	for i := range 14 {
		wide += fmt.Sprintf("A --> W%d\n", i)
	}
	description := "Intro\n\n```mermaid\n" + wide + "```\n\n```mermaid\npie title Pets\n\"Dogs\" : 3\n```\n\n" +
		"````markdown\n```mermaid\ngraph TD\nX --> Y\n```\n````\n\n```mermaid\ngraph XY\nA --> B\n```\n"
	m := detailFixture(t, 1, nil)
	m.width, m.height = 100, 30
	m.detailWorker.read = func(_ context.Context, ref model.Ref) (model.Item, error) {
		return model.Item{Ref: ref, Version: "v1", Title: "Diagrams", Status: "todo", Category: model.Todo, Description: description}, nil
	}
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	if len(m.detailDiagrams) != 2 || m.detailDiagrams[0].source != strings.TrimSuffix(wide, "\n") || !strings.HasPrefix(m.detailDiagrams[1].source, "graph XY") {
		t.Fatalf("diagrams = %+v", m.detailDiagrams)
	}
	for _, d := range m.detailDiagrams {
		if line := ansi.Strip(m.detailLines[d.line]); line != "mermaid  g d open" {
			t.Fatalf("caption %q", line)
		}
	}
	if opens := strings.Count(strings.Join(m.detailLines, "\n"), "g d open"); opens != 2 || !slices.Contains(m.detailLines, "  pie title Pets") || !slices.Contains(m.detailLines, "  ```mermaid") {
		t.Fatalf("unsupported or nested diagram changed:\n%s", strings.Join(m.detailLines, "\n"))
	}
	keys := func(m Model, s string) (Model, tea.Cmd) {
		var cmds []tea.Cmd
		for _, r := range s {
			var cmd tea.Cmd
			m, cmd = detailKey(m, r, 0)
			cmds = append(cmds, cmd)
		}
		next, _ := m.Update(tea.BatchMsg(nil))
		return next.(Model), tea.Batch(cmds...)
	}
	run := func(m Model, cmd tea.Cmd) Model {
		t.Helper()
		if cmd == nil {
			t.Fatal("no render command")
		}
		var msg tea.Msg = cmd()
		for batch, ok := msg.(tea.BatchMsg); ok; batch, ok = msg.(tea.BatchMsg) {
			msg = nil
			for _, c := range batch {
				if c != nil {
					if out := c(); out != nil {
						if _, diagram := out.(diagramMsg); diagram {
							msg = out
						}
					}
				}
			}
		}
		next, _ := m.Update(msg)
		return next.(Model)
	}
	// g d opens the first diagram at or below the top of the viewport.
	m.detailScroll = m.detailDiagrams[0].line + 1
	m, cmd := keys(m, "gd")
	m = run(m, cmd)
	if !m.diagram.open || !strings.Contains(m.View().Content, "! failed to parse graph diagram: unsupported graph direction 'XY'") {
		t.Fatalf("parse error not shown:\n%s", m.View().Content)
	}
	m, _ = detailKey(m, tea.KeyEscape, 0)
	if m.diagram.open || m.detailScroll != m.detailDiagrams[0].line+1 {
		t.Fatal("esc did not return to detail in place")
	}
	m.detailScroll = 1
	m, cmd = keys(m, "gd")
	m = run(m, cmd)
	rows, inner := m.bodyRows(), m.width-2*detailPad
	if m.diagram.err != "" || len(m.diagram.lines) <= rows || m.diagram.wide <= inner {
		t.Fatalf("diagram %dx%d doesn't exceed %dx%d: %s", m.diagram.wide, len(m.diagram.lines), inner, rows, m.diagram.err)
	}
	before := m.View().Content
	m, _ = keys(m, "jjl")
	if m.diagram.y != 2 || m.diagram.x != 4 || m.View().Content == before {
		t.Fatalf("scroll = %d,%d", m.diagram.x, m.diagram.y)
	}
	m, _ = keys(m, "G$")
	if m.diagram.y != len(m.diagram.lines)-rows || m.diagram.x != m.diagram.wide-inner {
		t.Fatalf("far edge = %d,%d", m.diagram.x, m.diagram.y)
	}
	m, _ = keys(m, "q")
	if m.diagram.open || m.detailScroll != 1 || !strings.Contains(m.View().Content, "g d open") {
		t.Fatal("q did not return to detail in place")
	}
	// A click on the caption reopens it from the cache, and the wheel scrolls.
	y := m.bodyY() + m.detailBodyTop() + m.detailDiagrams[0].line - m.detailScroll
	next, cmd := m.Update(tea.MouseClickMsg{X: 4, Y: y, Button: tea.MouseLeft})
	m = next.(Model)
	if !m.diagram.open || m.diagram.loading || cmd != nil {
		t.Fatalf("caption click: open=%v loading=%v", m.diagram.open, m.diagram.loading)
	}
	next, _ = m.Update(tea.MouseWheelMsg{X: 4, Y: y, Button: tea.MouseWheelDown})
	if m = next.(Model); m.diagram.y != 3 {
		t.Fatalf("wheel y = %d", m.diagram.y)
	}
	// Oversized input and renderer panics show their reason.
	var dense strings.Builder
	dense.WriteString("graph TD\n")
	for i := 0; dense.Len() < 4018; i++ {
		fmt.Fprintf(&dense, "N%d --> N%d\n", i%40, (i*13+5)%97)
	}
	if _, err := renderDiagram(dense.String(), 200, "no-color"); err == nil || !strings.Contains(err.Error(), "diagram renderer failed") {
		t.Fatalf("panic: %v", err)
	}
	if _, err := renderDiagram(strings.Repeat("A --> B\n", 600), 200, "no-color"); err == nil || !strings.Contains(err.Error(), "over the 4 KiB limit") {
		t.Fatalf("cap: %v", err)
	}
}

// Catches criteria or DoD entries losing text kind/state markers under NO_COLOR,
// repeating stamp prefixes, or leaking commit/reason on current evidence.
func TestDetailEvidenceMarkers(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	gitRun := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	gitRun("init", "-q", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(root, "backlog.yaml"), []byte("version: 1\nproject: {id: p}\nsources: [{id: tasks, type: native, path: backlog}]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "app.txt"), []byte("v0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun("add", "backlog.yaml", "app.txt")
	gitRun("commit", "-q", "-m", "initial")

	gitRun("checkout", "-q", "-b", "bl-1-evidence-markers")
	if err := os.WriteFile(filepath.Join(root, "app.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun("add", "app.txt")
	gitRun("commit", "-q", "-m", "feat: step 1")
	staleHead := gitRun("rev-parse", "HEAD")[:12]

	if err := os.WriteFile(filepath.Join(root, "app.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun("add", "app.txt")
	gitRun("commit", "-q", "-m", "feat: step 2")
	currentHead := gitRun("rev-parse", "HEAD")[:12]

	unknownCommit := "deadbeefcafe"
	item := model.Item{
		Ref:      model.Ref{Source: "tasks", ID: "BL-1"},
		Version:  "v1",
		Title:    "Evidence markers",
		Status:   "doing",
		Category: model.Active,
		Criteria: []model.Criterion{
			{Text: "Observed current", Checked: true, Evidence: "ran " + currentHead + ": go test ./internal/tui # p95 9.8 ms"},
			{Text: "Claimed current", Checked: true, Evidence: "claimed " + currentHead + ": tour step 4"},
			{Text: "Unknown no commit", Checked: true, Evidence: "manual check"},
		},
		DoD: []model.Criterion{
			{Text: "Stale gate", Checked: true, Evidence: "ran " + staleHead + ": task ci"},
			{Text: "Unknown commit", Checked: true, Evidence: "ran " + unknownCommit + ": go test ./..."},
		},
	}

	disc, err := project.Discover(root)
	if err != nil {
		t.Fatal(err)
	}
	cfg := project.Config{Project: project.ProjectConfig{ID: "p"}, Discovery: disc, Changes: project.ChangesConfig{Git: true}}
	localData := changes.LoadLocal(context.Background(), changes.Options{Discovery: disc, Git: true}, changes.Data{})
	linked := engine.LinkChanges(cfg, []model.Item{item}, &changes.State{Projects: map[string]changes.Data{"p": localData}})[item.Ref]
	if len(linked) == 0 {
		t.Fatal("expected linked branch change for BL-1")
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	m := New(Options{
		Context: ctx, NoColor: true, Project: "fixture", Workspace: &cfg,
		Read: func(_ context.Context, _ model.Ref) (model.Item, error) { return item, nil },
	})
	m.width, m.height = 140, 36
	row := engine.Row{Ref: item.Ref, Version: item.Version, Title: item.Title, Status: item.Status, Category: item.Category, Changes: linked}
	m.data = prepareGroupedRows([]engine.RowGroup{{Value: "doing", Rows: []engine.Row{row}}}, nil, false, "", nil)
	m.data.widths = measure(m.data.rows, nil)
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	m, _ = detailKey(m, tea.KeyTab, 0)
	m = settleDetail(t, m)

	view := ansi.Strip(m.View().Content)
	for _, want := range []string{
		"↳ ran · current · go test ./internal/tui # p95 9.8 ms",
		"↳ claimed · current · tour step 4",
		"↳ claimed · unknown (no-commit) · manual check",
		"↳ ran · stale (" + staleHead + ") · task ci",
		"↳ ran · unknown (" + unknownCommit + ", not-in-change) · go test ./...",
	} {
		if !strings.Contains(view, want) {
			t.Fatalf("missing %q in Criteria view:\n%s", want, view)
		}
	}
	for _, unwanted := range []string{
		currentHead,
		"ran " + currentHead + ":",
		"claimed " + currentHead + ":",
		"ran " + staleHead + ":",
		"ran " + unknownCommit + ":",
	} {
		if strings.Contains(view, unwanted) {
			t.Fatalf("unexpected %q in Criteria view:\n%s", unwanted, view)
		}
	}
}

// Catches evidence state derivation running on the update loop, rendering
// state before changes arrive, or failing to invalidate cached Criteria renders
// when changes arrive or move.
func TestDetailEvidenceWorkerAndUpdateLoop(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	head1 := "111111111111"
	head2 := "222222222222"
	item := model.Item{
		Ref:      model.Ref{Source: "tasks", ID: "BL-1"},
		Version:  "v1",
		Title:    "Async evidence",
		Status:   "doing",
		Category: model.Active,
		Criteria: []model.Criterion{
			{Text: "Run test", Checked: true, Evidence: "ran " + head1 + ": go test ./internal/tui"},
			{Text: "Tour", Checked: true, Evidence: "claimed " + head1 + ": tour step 1"},
		},
	}

	var reads, derivations atomic.Int32
	m := New(Options{
		Context: ctx, NoColor: true, Project: "fixture",
		Read: func(_ context.Context, _ model.Ref) (model.Item, error) {
			reads.Add(1)
			return item, nil
		},
	})
	m.detailWorker.evidence = func(_ context.Context, it model.Item, linked []changes.Change) ([]*model.EvidenceProof, []*model.EvidenceProof) {
		derivations.Add(1)
		criteria := make([]*model.EvidenceProof, len(it.Criteria))
		for i, c := range it.Criteria {
			p, ok := model.ParseEvidence(c.Evidence)
			if !ok {
				continue
			}
			if len(linked) > 0 {
				if linked[0].Head == p.Commit {
					p.State = model.EvidenceCurrent
				} else {
					p.State = model.EvidenceStale
				}
			}
			criteria[i] = &p
		}
		return criteria, nil
	}
	m.width, m.height = 140, 30

	rowNoChanges := engine.Row{Ref: item.Ref, Version: item.Version, Title: item.Title, Status: item.Status, Category: item.Category}
	m.data = prepareGroupedRows([]engine.RowGroup{{Value: "doing", Rows: []engine.Row{rowNoChanges}}}, nil, false, "", nil)
	m.data.widths = measure(m.data.rows, nil)

	// Open detail and switch to Criteria without settling: Update and View must
	// not read files or derive evidence state synchronously.
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	reads.Store(0)
	derivations.Store(0)

	// Switch to Criteria via Tab (submits to worker goroutine, not update loop).
	// Hold worker until after we render View() to verify Update/View do no work.
	gate := make(chan struct{})
	origEvidence := m.detailWorker.evidence
	m.detailWorker.evidence = func(ctx context.Context, it model.Item, linked []changes.Change) ([]*model.EvidenceProof, []*model.EvidenceProof) {
		<-gate
		return origEvidence(ctx, it, linked)
	}
	m, _ = detailKey(m, tea.KeyTab, 0)
	_ = m.View()
	if reads.Load() != 0 || derivations.Load() != 0 {
		t.Fatalf("update/view performed worker work: reads=%d derivations=%d", reads.Load(), derivations.Load())
	}
	close(gate)
	m = settleDetail(t, m)

	// Before changes arrive, Criteria renders kind alone (no state, no commit).
	view := ansi.Strip(m.View().Content)
	if !strings.Contains(view, "↳ ran · go test ./internal/tui") || !strings.Contains(view, "↳ claimed · tour step 1") {
		t.Fatalf("expected kind-only markers before changes arrive:\n%s", view)
	}
	for _, stateWord := range []string{"current", "stale", "unknown", head1} {
		if strings.Contains(view, stateWord) {
			t.Fatalf("unexpected %q before changes arrive:\n%s", stateWord, view)
		}
	}

	// Changes arrive via foldedMsg: Update schedules detail without doing I/O,
	// and Criteria cache invalidates so derived state appears.
	m.detailWorker.evidence = origEvidence
	reads.Store(0)
	derivations.Store(0)
	rowWithHead1 := rowNoChanges
	rowWithHead1.Changes = []changes.Change{{ID: "branch:bl-1", Stage: changes.StageBranch, State: changes.StateOpen, Head: head1}}
	dataHead1 := prepareGroupedRows([]engine.RowGroup{{Value: "doing", Rows: []engine.Row{rowWithHead1}}}, nil, false, "", nil)
	dataHead1.widths = measure(dataHead1.rows, nil)
	next, cmd := m.Update(foldedMsg{serial: m.serial, data: dataHead1, selected: 1})
	m = next.(Model)
	_ = m.View()
	if cmd == nil {
		t.Fatal("expected foldedMsg with new changes to schedule detail refresh")
	}
	if reads.Load() != 0 || derivations.Load() != 0 {
		t.Fatalf("foldedMsg Update/View performed worker work: reads=%d derivations=%d", reads.Load(), derivations.Load())
	}
	m = settleDetail(t, m)
	if derivations.Load() != 1 {
		t.Fatalf("expected 1 worker derivation after changes arrived, got %d", derivations.Load())
	}
	view = ansi.Strip(m.View().Content)
	if !strings.Contains(view, "↳ ran · current · go test ./internal/tui") || !strings.Contains(view, "↳ claimed · current · tour step 1") {
		t.Fatalf("expected current state after changes arrived:\n%s", view)
	}

	// Linked change head moves: Criteria cache invalidates again and turns stale.
	rowWithHead2 := rowNoChanges
	rowWithHead2.Changes = []changes.Change{{ID: "branch:bl-1", Stage: changes.StageBranch, State: changes.StateOpen, Head: head2}}
	dataHead2 := prepareGroupedRows([]engine.RowGroup{{Value: "doing", Rows: []engine.Row{rowWithHead2}}}, nil, false, "", nil)
	dataHead2.widths = measure(dataHead2.rows, nil)
	next, _ = m.Update(foldedMsg{serial: m.serial, data: dataHead2, selected: 1})
	m = next.(Model)
	m = settleDetail(t, m)
	view = ansi.Strip(m.View().Content)
	if !strings.Contains(view, "↳ ran · stale ("+head1+") · go test ./internal/tui") || !strings.Contains(view, "↳ claimed · stale ("+head1+") · tour step 1") {
		t.Fatalf("expected stale state with commit after head moved:\n%s", view)
	}
}
