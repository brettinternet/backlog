package tui

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/query"
	"github.com/brettinternet/backlog/internal/source"
)

func prepareBoard(m Model) Model {
	next, _ := m.Update(m.prepare()())
	return next.(Model)
}
func boardFixture(count int) Model {
	m := shellFixture(count)
	m.view = 4
	m.query = m.views[4].Config.Query
	m.groups = append(m.groups[:1], append([]engine.RowGroup{{Value: "Empty"}}, m.groups[1:]...)...)
	m.opts.Statuses = []project.StatusConfig{{Key: "To Do"}, {Key: "Empty"}, {Key: "Active"}, {Key: "Done"}}
	return prepareBoard(m)
}

// Catches searches hiding workflow columns, and is:open or negated filters
// leaving columns that can never hold a card.
func TestBoardEmptyColumns(t *testing.T) {
	t.Parallel()
	statuses := []project.StatusConfig{{Key: "draft", Category: "backlog"}, {Key: "todo", Category: "todo"}, {Key: "active", Category: "active"}, {Key: "done", Category: "done"}, {Key: "canceled", Category: "canceled"}}
	for text, want := range map[string]string{
		"144":                         "draft todo active done canceled",
		"is:open,closed 144":          "draft todo active done canceled",
		"is:closed":                   "done canceled",
		"is:open -category:backlog":   "todo active",
		"status:todo,done":            "todo done",
		"is:open,mine":                "draft todo active done canceled",
		"-status:done assignee:alice": "draft todo active canceled",
	} {
		q, err := query.Parse(text, query.Options{})
		if err != nil {
			t.Fatal(err)
		}
		empty := boardEmpty(q, statuses)
		var got []string
		for _, s := range statuses {
			if empty(s) {
				got = append(got, s.Key)
			}
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%s: %v", text, got)
		}
	}
}

// Catches crossing column boundaries vertically, skipping empty columns, shared
// scroll offsets, and losing a column's cursor while horizontally offscreen.
func TestBoardNavigation(t *testing.T) {
	t.Parallel()
	m := boardFixture(30)
	m = send(m, "2", "5", "j")
	want, _ := m.selectedRow()
	if want.Ref.ID != "BL-26" {
		t.Fatal(want)
	}
	m = send(m, "l")
	if _, ok := m.selectedRow(); ok || m.boardColumn() != 1 {
		t.Fatal("empty column cannot be focused")
	}
	m = send(m, "j", "G", "k")
	if m.boardColumn() != 1 {
		t.Fatal("vertical motion left empty column")
	}
	// At 80 cells the narrow empty column leaves room for three columns, so
	// reaching the fourth scrolls by one.
	m = send(m, "l", "j", "l")
	if m.board.left != 1 || len(m.boardColumns(m.board.left)) != 3 {
		t.Fatalf("horizontal scroll: %d", m.board.left)
	}
	m = send(m, "h", "h", "h")
	if got, _ := m.selectedRow(); got.Ref != want.Ref {
		t.Fatalf("column cursor lost: %+v", got)
	}
	if m.board.positions["To Do"].top == 0 || m.board.positions["Active"].top != 0 {
		t.Fatal("columns share scroll")
	}
	m = send(m, "G", "j")
	if got, _ := m.selectedRow(); got.Ref.ID != "BL-30" {
		t.Fatal(got)
	}
	// An all-empty board never has items, so a restored column must not
	// reclaim the cursor on every later refresh.
	m.groups, m.restore = nil, &selection{Group: "Active", Header: true}
	m = prepareBoard(m)
	if m.boardColumn() != 2 {
		t.Fatalf("restored column: %d", m.boardColumn())
	}
	m = prepareBoard(send(m, "h"))
	if m.boardColumn() != 1 {
		t.Fatalf("refresh moved the cursor to column %d", m.boardColumn())
	}
	for _, width := range []int{80, 160} {
		m = boardFixture(3)
		next, _ := m.Update(tea.WindowSizeMsg{Width: width, Height: 12})
		m = next.(Model)
		golden(t, fmt.Sprintf("board-%d", width), m.View().Content)
	}
	// Help replaces the board; the column header must not repeat its first action.
	if help := send(m, "?").View().Content; strings.Count(help, "Move down") != 1 {
		t.Fatalf("help header duplicated:\n%s", help)
	}
}

type boardWriteSource struct {
	*editFakeSource
	entered, release chan struct{}
	fail             bool
	once             sync.Once
}

func (s *boardWriteSource) Apply(ctx context.Context, mutation model.Mutation) (model.Item, error) {
	s.once.Do(func() {
		close(s.entered)
		select {
		case <-s.release:
		case <-ctx.Done():
		}
	})
	if ctx.Err() != nil {
		return model.Item{}, ctx.Err()
	}
	if s.fail {
		return model.Item{}, source.Refuse("offline", "write failed")
	}
	return s.editFakeSource.Apply(ctx, mutation)
}

// Catches optimistic moves selecting the old row index, rollback losing the
// card, and treating a non-status group as the status workflow.
func TestBoardStatusMoves(t *testing.T) {
	t.Parallel()
	for _, group := range []string{"status", "priority"} {
		for _, fail := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fail=%t", group, fail), func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				item := editItem("BL-1", "Move me")
				other := editItem("BL-2", "Stay here")
				other.Priority = model.Low
				statuses := []project.StatusConfig{{Key: "todo", Category: "todo"}, {Key: "active", Category: "active"}, {Key: "done", Category: "done"}}
				cfg := project.Config{Settings: project.Settings{Statuses: statuses}}
				backend := &boardWriteSource{editFakeSource: newEditFakeSource([]model.Item{item, other}, allEditCapabilities), entered: make(chan struct{}), release: make(chan struct{}), fail: fail}
				store := engine.OpenStore(ctx, cfg, source.Registry{"tasks": backend})
				defer store.Close()
				waitEdit(t, func() bool { return store.Current().Len() == 2 })
				projector := engine.NewProjector(ctx, cfg)
				defer projector.Close()
				m := New(Options{NoColor: true, Store: store, Context: ctx, Statuses: statuses})
				m.view = 4
				m.query = "is:open group:" + group
				projectRows := func() {
					projector.Request(store.Current(), m.query)
					p := <-projector.Results()
					if p.Error != nil {
						t.Fatal(p.Error)
					}
					m.groups = p.Groups
					m.ungrouped = p.Ungrouped
					m = prepareBoard(m)
				}
				projectRows()
				if group == "priority" {
					m = send(m, "j", "k", "l")
					if row, ok := m.selectedRow(); !ok || row.Ref != other.Ref {
						t.Fatalf("non-status column navigation: %+v", row)
					}
					m = send(m, "h")
					if m.picker.open {
						t.Fatal("l opened labels instead of navigating")
					}
				}
				next, cmd := m.Update(editKeyMessage(">"))
				m = next.(Model)
				result := make(chan tea.Msg, 1)
				go func() { result <- cmd() }()
				<-backend.entered
				projectRows()
				row, ok := m.selectedRow()
				if !ok || row.Ref != item.Ref || !row.Pending || row.Status != "active" {
					t.Fatalf("optimistic move: %+v", row)
				}
				close(backend.release)
				next, _ = m.Update(<-result)
				m = next.(Model)
				projectRows()
				row, ok = m.selectedRow()
				want := "active"
				if fail {
					want = "todo"
				}
				if !ok || row.Ref != item.Ref || row.Pending || row.Status != want || (row.Error != "") != fail {
					t.Fatalf("settled move: %+v", row)
				}
				if !fail {
					m = editPress(m, "<")
					projectRows()
					row, _ = m.selectedRow()
					if row.Status != "todo" || row.Ref != item.Ref {
						t.Fatal(row)
					}
				}
			})
		}
	}
}

// Catches quick-add falling back to the project default in an empty column;
// non-status grouping must not supply an invalid status.
func TestBoardCaptureStatus(t *testing.T) {
	t.Parallel()
	caps := model.Capabilities{model.Create: true}
	m, _ := editFixture(t, []model.Item{editItem("BL-1", "First")}, caps, Options{CreateSource: "tasks", CreateStatus: "todo"})
	m.view = 4
	m.query = "is:open group:status"
	m = prepareBoard(m)
	m = send(m, "l", "n")
	m.capture.line = newLine("New card")
	m.expandCapture(false)
	item, err := captureItem(m.capture.fields, "tasks")
	if err != nil || item.Status != "active" {
		t.Fatalf("column default: %+v %v", item, err)
	}
	m.query = "is:open group:priority"
	m.capture.line = newLine("Another")
	m.expandCapture(false)
	item, err = captureItem(m.capture.fields, "tasks")
	if err != nil || item.Status != "todo" {
		t.Fatalf("non-status default: %+v %v", item, err)
	}
}

func BenchmarkBoardRender(b *testing.B) {
	for _, items := range []int{100, 50000} {
		b.Run(fmt.Sprint(items), func(b *testing.B) {
			m := boardFixture(items / 3)
			for i := 0; i < items%3; i++ {
				m.groups[0].Rows = append(m.groups[0].Rows, engine.Row{Ref: model.Ref{Source: "tasks", ID: fmt.Sprintf("EXTRA-%d", i)}, Status: "To Do", Title: "Extra card"})
			}
			m = prepareBoard(m)
			m.width = 160
			m.keepBoardVisible()
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				v := m.View()
				if !strings.Contains(v.Content, "To Do") {
					b.Fatal("missing board")
				}
			}
		})
	}
}

// Catches a drag path that bypasses per-source status resolution, a drop that
// writes after esc or on a refused column, marks left behind, and a drop at a
// position that changes status without placing the card by rank.
func TestBoardCardDrag(t *testing.T) {
	t.Parallel()
	items := []model.Item{editItem("BL-1", "One"), editItem("BL-2", "Two"), editItem("BL-3", "Three")}
	items[0].Rank, items[1].Rank, items[2].Rank = "a", "b", "c"
	items[1].Status, items[2].Status = "active", "active"
	cfg := project.Config{Settings: project.Settings{Sources: []project.SourceConfig{{ID: "tasks", Type: "native"}}}}
	board := func(t *testing.T, sort string) (Model, *editFakeSource) {
		t.Helper()
		m, backend := editFixture(t, items, allEditCapabilities, Options{Workspace: &cfg})
		m.view = 4
		m.query = "group:status " + sort
		m.shown, _ = query.Parse(m.query, query.Options{})
		return prepareBoard(m), backend
	}
	mouse := func(m Model, msg tea.Msg) (Model, tea.Cmd) {
		next, cmd := m.Update(msg)
		return next.(Model), cmd
	}
	// drag presses on card id and releases on the row of target, or on its
	// header row, after moving onto it.
	drag := func(t *testing.T, m Model, id, target string, below int) (Model, tea.Cmd) {
		t.Helper()
		y := drawnRow(t, m, id+" ")
		m, _ = mouse(m, tea.MouseClickMsg{X: drawnAt(t, m, y, id), Y: y, Button: tea.MouseLeft})
		header := drawnRow(t, m, "To Do")
		x := drawnAt(t, m, header, target)
		m, _ = mouse(m, tea.MouseMotionMsg{X: x, Y: header + below, Button: tea.MouseLeft})
		return mouse(m, tea.MouseReleaseMsg{X: x, Y: header + below, Button: tea.MouseLeft})
	}
	statuses := func(backend *editFakeSource) string {
		var out []string
		for _, mutation := range backend.applied() {
			out = append(out, fmt.Sprint(mutation.Ref.ID, " ", mutation.Op, " ", mutation.Field, " ", mutation.Value))
		}
		return strings.Join(out, "; ")
	}

	keyed, keyBackend := board(t, "")
	editPress(keyed, ">")
	m, backend := board(t, "")
	m, cmd := drag(t, m, "BL-1", "In Progress", 1)
	if cmd == nil {
		t.Fatalf("drop issued nothing: %q", m.notice)
	}
	editPressMessage(m, cmd)
	if got, want := statuses(backend), statuses(keyBackend); got != want || got != "BL-1 set status active" {
		t.Fatalf("drop wrote %q, > wrote %q", got, want)
	}

	// The source refuses the column: nothing is written and the source is named.
	m, backend = board(t, "")
	backend.choices = []model.StatusChoice{{Key: "todo", Category: model.Todo}, {Key: "done", Category: model.Done}}
	m, cmd = drag(t, m, "BL-1", "In Progress", 1)
	m = editPressMessage(m, cmd)
	if len(backend.applied()) != 0 || !strings.Contains(m.notice, "source tasks accepts no active status") {
		t.Fatalf("refused drop: %q %q", statuses(backend), m.notice)
	}

	// esc, a header, and the card's own slot write nothing.
	m, backend = board(t, "sort:rank")
	y := drawnRow(t, m, "BL-1 ")
	m, _ = mouse(m, tea.MouseClickMsg{X: 4, Y: y, Button: tea.MouseLeft})
	header := drawnRow(t, m, "To Do")
	m, _ = mouse(m, tea.MouseMotionMsg{X: drawnAt(t, m, header, "In Progress"), Y: header + 1, Button: tea.MouseLeft})
	if !strings.Contains(m.View().Content, "━━━") {
		t.Fatal("no insertion marker while dragging")
	}
	m = send(m, "esc")
	if strings.Contains(m.View().Content, "━━━") {
		t.Fatal("esc left the marker")
	}
	if m, cmd = mouse(m, tea.MouseReleaseMsg{X: 40, Y: header + 1, Button: tea.MouseLeft}); cmd != nil {
		t.Fatal("release after esc dropped the card")
	}
	if _, cmd = drag(t, m, "BL-1", "In Progress", 0); cmd != nil {
		t.Fatal("header drop issued a command")
	}
	if _, cmd = drag(t, m, "BL-1", "To Do", 2); cmd != nil {
		t.Fatal("own-slot drop issued a command")
	}
	if len(backend.applied()) != 0 {
		t.Fatal(statuses(backend))
	}

	// Past the right edge of a narrow board, the drag scrolls a column per motion.
	m, _ = board(t, "")
	m.width = 40
	y = drawnRow(t, m, "BL-1 ")
	m, _ = mouse(m, tea.MouseClickMsg{X: 4, Y: y, Button: tea.MouseLeft})
	m, _ = mouse(m, tea.MouseMotionMsg{X: 39, Y: y, Button: tea.MouseLeft})
	if m.board.left != 1 {
		t.Fatalf("edge drag scrolled to column %d", m.board.left)
	}
	m, _ = mouse(m, tea.MouseMotionMsg{X: 0, Y: y, Button: tea.MouseLeft})
	if m.board.left != 0 {
		t.Fatalf("left edge drag scrolled to column %d", m.board.left)
	}
	m = send(m, "esc")

	// Under sort:rank, a drop between BL-2 and BL-3 sets status and rank in one write.
	m, backend = board(t, "sort:rank")
	m, cmd = drag(t, m, "BL-1", "In Progress", 3)
	m = editPressMessage(m, cmd)
	moved := itemFrom(t, backend, "BL-1")
	if moved.Status != "active" || moved.Rank <= "b" || moved.Rank >= "c" || len(backend.applied()) != 1 {
		t.Fatalf("ranked drop: %+v; %s; %q", moved, statuses(backend), m.notice)
	}

	// A marked card drags every mark.
	m, backend = board(t, "sort:rank")
	m.marks.toggle(items[1].Ref, items[1].Version)
	m.marks.toggle(items[2].Ref, items[2].Version)
	m, cmd = drag(t, m, "BL-2", "To Do", 1)
	m = editPressMessage(m, cmd)
	if itemFrom(t, backend, "BL-2").Status != "todo" || itemFrom(t, backend, "BL-3").Status != "todo" {
		t.Fatalf("marked drop: %s; %q", statuses(backend), m.notice)
	}
}

// Catches switching from an empty ungrouped list (e.g. Next with no ready
// items) to Board via g+T or B before Board's projection prepares, when
// unhandled Bubble Tea messages (such as tea.RawMsg from the resume report) or
// a resize arrive against stale list data.
func TestBoardSwitchFromEmptyUngroupedList(t *testing.T) {
	t.Parallel()
	if got := prepareGroupedRows([]engine.RowGroup{{}}, nil, false, "", nil); len(got.starts) != 0 || len(got.rows) != 0 {
		t.Fatalf("empty ungrouped prepare produced dangling starts: %+v", got)
	}

	m := New(Options{Statuses: []project.StatusConfig{{Key: "todo", Category: "todo"}, {Key: "in-progress", Category: "active"}}})
	m.loading = false
	m.ungrouped = true
	// Simulate stale empty ungrouped list data before switching to Board.
	m.data = prepared{starts: []int{0}}
	m = send(m, "g", "T")
	if !m.isBoard() {
		t.Fatalf("expected Board view after g+T, got %s", m.views[m.view].Config.Name)
	}
	for _, msg := range []tea.Msg{
		tea.RawMsg{Msg: "\x1b]9999;test\x07"},
		tea.WindowSizeMsg{Width: 100, Height: 30},
		viewDue(m.inputSerial),
	} {
		next, _ := m.Update(msg)
		m = next.(Model)
	}
	// Also verify toggling Board layout directly on a non-empty ungrouped list
	// before its board prepare completes.
	m = shellFixture(3)
	m.ungrouped = true
	m.data = prepareGroupedRows(m.groups, nil, false, "", nil)
	m = send(m, "B")
	next, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = next.(Model)
	if len(m.board.positions) != 0 {
		t.Fatalf("board state mutated against stale list rows: %+v", m.board.positions)
	}
	_ = m.View()
}
