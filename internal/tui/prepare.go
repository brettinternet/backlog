package tui

import (
	"slices"
	"sort"

	tea "charm.land/bubbletea/v2"
	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/textutil"
)

// Flattening and folding are commands: even a single giant group cannot put
// backlog-sized work on Update. Each result is fenced by the model's serial.
func (m Model) prepare() tea.Cmd {
	groups, folded, serial, from := m.groups, m.folded, m.serial, m.selected
	foldAll, ungrouped := m.foldAll, m.ungrouped
	board, statusGroup := m.isBoard(), m.boardStatusGroup()
	tree, snapshot := m.isTree(), m.snapshot
	groupKey, statuses := m.shown.Group, m.opts.Statuses
	if groupKey == "" && !ungrouped {
		groupKey = "status"
	}
	if board && statusGroup {
		groupKey = "status"
	}
	empty := boardEmpty(m.shown, statuses)
	var anchor screenRow
	if m.loading || from >= len(m.data.rows) {
		from = -1 // a new view starts at the top
	} else {
		anchor = m.data.rows[from]
	}
	var restore *selection
	if m.restore != nil {
		copy := *m.restore
		restore = &copy
		from = m.selected
	}
	return func() tea.Msg {
		states := map[string]bool{}
		if foldAll {
			for _, g := range groups {
				states[g.Value] = true
			}
		}
		for f := folded; f != nil; f = f.previous {
			states[f.group] = !states[f.group]
		}
		if board {
			groups = boardGroups(groups, statuses, statusGroup, empty)
			states = nil // board columns never fold
		}
		data := prepareGroupedRows(groups, states, board || !ungrouped, groupKey, statuses)
		if tree {
			data = prepareTree(groups, snapshot, folded, foldAll)
		}
		data.board = board
		data.widths = measure(data.rows, statusNames(statuses))
		selected, moved := -1, -1
		for i, r := range data.rows {
			matches := (board || tree || r.value == anchor.value) && r.row.Ref == anchor.row.Ref && (r.header == "") == (anchor.header == "")
			if board && anchor.header != "" {
				matches = r.value == anchor.value && r.header != ""
			}
			if restore != nil {
				matches = (restore.Header && r.header != "" && r.value == restore.Group) || (!restore.Header && r.header == "" && r.row.Ref == restore.Ref)
			}
			if matches {
				selected = i
				break
			}
			// An item that left its group, such as after a status edit, is
			// followed to its new one.
			if moved < 0 && restore == nil && anchor.header == "" && r.header == "" && r.row.Ref == anchor.row.Ref {
				moved = i
			}
		}
		if selected < 0 {
			selected = moved
		}
		return foldedMsg{serial, data, selected, from}
	}
}

func prepareRows(groups []engine.RowGroup, folded map[string]bool) prepared {
	p := prepareGroupedRows(groups, folded, true, "status", nil)
	p.widths = measure(p.rows, nil)
	return p
}

func prepareGroupedRows(groups []engine.RowGroup, folded map[string]bool, grouped bool, groupKey string, statuses []project.StatusConfig) prepared {
	p := prepared{}
	categories := make(map[string]model.StatusCategory, len(statuses))
	for _, s := range statuses {
		categories[s.Key] = model.StatusCategory(s.Category)
	}
	for _, group := range groups {
		if !grouped && len(group.Rows) == 0 {
			continue
		}
		g := len(p.starts)
		p.starts = append(p.starts, len(p.rows))
		if grouped {
			label := textutil.Line(group.Value)
			if label == "" {
				label = "None"
			}
			header := screenRow{group: g, value: group.Value, header: label, groupKey: groupKey, count: len(group.Rows), collapsed: folded[group.Value], ordinal: p.items + min(1, len(group.Rows))}
			// A header names its value like its rows: the first provider name wins.
			if groupKey == "status" || groupKey == "assignee" || groupKey == "sprint" {
				for _, row := range group.Rows {
					if name := row.Names[group.Value]; name != "" {
						header.row.Names = map[string]string{group.Value: name}
						break
					}
				}
			}
			if groupKey == "status" {
				header.category = categories[group.Value]
				if len(group.Rows) > 0 {
					header.category = group.Rows[0].Category
				}
			}
			p.rows = append(p.rows, header)
		}
		for _, row := range group.Rows {
			p.items++
			if row.Pending {
				p.pending++
			}
			if row.Error != "" {
				p.failed++
			}
			if !grouped || !folded[group.Value] {
				p.rows = append(p.rows, screenRow{row: row, group: g, value: group.Value, ordinal: p.items})
			}
		}
		if grouped && !folded[group.Value] && len(group.Rows) > 0 {
			p.open = append(p.open, p.starts[g])
		}
	}
	return p
}

// nextItem is the nearest item row after (or before) row from. A header row is
// followed by its group's items, so past a header it searches the open groups.
func (p prepared) nextItem(from int, forward bool) (int, bool) {
	step := 1
	if !forward {
		step = -1
	}
	i := from + step
	if i < 0 || i >= len(p.rows) {
		return 0, false
	}
	if p.rows[i].header == "" {
		return i, true
	}
	g := sort.SearchInts(p.open, i)
	if forward {
		if g == len(p.open) {
			return 0, false
		}
		return p.open[g] + 1, true
	}
	if g == 0 {
		return 0, false
	}
	// The last item of an open group sits just before the next group's header.
	end := len(p.rows)
	if next := sort.SearchInts(p.starts, p.open[g-1]+1); next < len(p.starts) {
		end = p.starts[next]
	}
	return end - 1, true
}

func (m *Model) project() { m.requestProjection(false) }

// requestProjection asks for the rows of the query, or of the draft and its
// completions while the editor is open. Every request carries the draft, so a
// background refresh can't empty the completion list.
func (m *Model) requestProjection(refreshClaims bool) {
	m.syncStatsDemand()
	if m.isStats() {
		m.requestStats()
	}
	if m.snapshot == nil || m.opts.Projector == nil {
		return
	}
	q := engine.ProjectionQuery{Text: m.query, RefreshClaims: refreshClaims, Changes: m.changes}
	if m.hasWorkspace() {
		q.Project = m.scopeProject()
	}
	if m.editor.open {
		q.Text, q.Complete = m.editor.text, true
		q.Field, q.Prefix, _, _ = m.editor.completion()
	}
	if m.opts.Store != nil && (q.Field == "sprint" || engine.MentionsSprint(q.Text)) {
		m.opts.Store.UseSprints()
	}
	m.request = m.opts.Projector.RequestQuery(m.snapshot, q)
}

func (m *Model) switchView(n int) {
	if n < 0 || n >= len(m.views) {
		return
	}
	if m.held == nil && !m.unsettled() && !m.loads[listLoad].shown {
		m.held = &heldFrame{body: m.body(m.bodyRows()), position: m.position()}
	}
	m.captureView()
	m.serial++
	m.view = n
	m.detached = nil
	m.query = m.views[n].Config.Query
	m.restore = &m.views[n].Selection
	m.editor = queryEditor{}
	m.queryError = "" // a warning stays until the new result replaces it
	m.highlights = nil
	m.foldAll = m.views[n].foldAll
	m.selected = 0
	m.top = 0
	m.statsCursor = 0
	m.statsScroll = 0
	m.statsReturn = nil
	m.board = boardState{}
	m.loading = true
	m.folded = m.views[n].folded
	if m.isStats() {
		m.closeDetail()
	}
	m.project()
	if m.isStats() && m.statsApplied == m.statsRequest && m.statsReport != nil {
		m.held = nil
	}
}

// toggleLayout switches the current view between list and layout. The view's
// session state keeps the choice.
func (m *Model) toggleLayout(layout string) tea.Cmd {
	m.views = slices.Clone(m.views)
	v := &m.views[m.view].Config
	if v.Layout == layout {
		v.Layout = "list"
	} else {
		v.Layout = layout
	}
	m.board = boardState{}
	m.statsReturn = nil
	if v.Layout == "stats" {
		m.closeDetail()
		m.statsCursor = 0
		m.statsScroll = 0
		m.requestStats()
		return nil
	}
	m.syncStatsDemand()
	m.serial++
	return m.prepare()
}
