package tui

import (
	"cmp"
	"strconv"
	"strings"

	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/query"
	"github.com/brettinternet/backlog/internal/textutil"
	"github.com/charmbracelet/x/ansi"
)

// Cards are two rows: priority, ID and signals, then the title.
const (
	cardHeight        = 2
	boardGap          = 2
	boardMinWidth     = 28
	boardNoItemsWidth = 11 // cursor, two spaces, "No items"
	boardRuleWidth    = 3  // the shortest header rule and the space before it
)

// Column offsets and flattened rows are prepared in a command, just like lists.
// Navigation and rendering touch only the focused column or visible cards.
type boardPosition struct{ cursor, top int }
type boardState struct {
	positions map[string]boardPosition
	left      int
}

func (m Model) isBoard() bool { return m.views[m.view].Config.Layout == "board" }
func (m Model) boardStatusGroup() bool {
	text := m.query
	if m.editor.open {
		text = m.editor.text
	}
	q, _ := query.Parse(text, query.Options{})
	return q.Group == "status" || q.Group == "" || q.Group == "none"
}

// boardEmpty reports which declared statuses keep a column without cards: those
// the query's status, category, and is:open/closed terms admit. Other terms
// filter cards, not columns, so a search keeps the workflow's columns while
// the Board tab's is:open -category:backlog drops Draft, Done, and Canceled.
func boardEmpty(q query.Query, statuses []project.StatusConfig) func(project.StatusConfig) bool {
	var columns query.Query
	for _, term := range q.Terms {
		if term.Field == "status" || term.Field == "category" || term.Field == "is" && statusOnly(term) {
			columns.Terms = append(columns.Terms, term)
		}
	}
	snapshot := query.Snapshot{Settings: project.Settings{Statuses: statuses}}
	return func(s project.StatusConfig) bool {
		return columns.Match(model.Item{Status: s.Key, Category: model.StatusCategory(s.Category)}, snapshot, nil)
	}
}

// statusOnly reports whether an is: term depends only on status category.
func statusOnly(term query.Term) bool {
	for _, v := range term.Values {
		if !strings.EqualFold(v.Text, "open") && !strings.EqualFold(v.Text, "closed") {
			return false
		}
	}
	return true
}

// boardGroups orders status columns by workflow, followed by undeclared
// statuses. Included keys share their entry's column (D36). Declared statuses
// without cards appear only where empty allows.
func boardGroups(groups []engine.RowGroup, statuses []project.StatusConfig, status bool, empty func(project.StatusConfig) bool) []engine.RowGroup {
	if !status {
		return groups
	}
	settings := project.Settings{Statuses: statuses}
	byValue := make(map[string][]engine.Row, len(groups))
	for _, g := range groups {
		for _, r := range g.Rows {
			entry := settings.StatusEntry(r.Status)
			byValue[entry] = append(byValue[entry], r)
		}
	}
	result := make([]engine.RowGroup, 0, len(byValue)+len(statuses))
	for _, s := range statuses {
		if rows := byValue[s.Key]; len(rows) > 0 || empty(s) {
			result = append(result, engine.RowGroup{Value: s.Key, Rows: rows})
		}
		delete(byValue, s.Key)
	}
	// Preserve projection order for undeclared provider statuses.
	for _, g := range groups {
		for _, r := range g.Rows {
			if rows, ok := byValue[r.Status]; ok {
				result = append(result, engine.RowGroup{Value: r.Status, Rows: rows})
				delete(byValue, r.Status)
			}
		}
	}
	return result
}
func (m Model) boardColumn() int {
	if len(m.data.starts) == 0 || len(m.data.rows) == 0 {
		return 0
	}
	return m.data.rows[min(m.selected, len(m.data.rows)-1)].group
}
func (m Model) boardEnd(column int) int {
	if column+1 < len(m.data.starts) {
		return m.data.starts[column+1]
	}
	return len(m.data.rows)
}
func (m Model) boardWidth() int {
	if m.detailOpen && m.width >= 120 {
		return m.listWidth()
	}
	return m.width
}

// boardColumns returns the widths of the columns shown from left. A column
// without cards is only as wide as its header or No items line; columns with
// cards share the rest, each at least boardMinWidth cells. Every header keeps
// room for a rule, so even an all-empty board has one.
func (m Model) boardColumns(left int) []int {
	total := m.boardWidth()
	var widths []int
	used, cards := 0, 0
	for c := left; c < len(m.data.starts); c++ {
		width := boardMinWidth
		empty := m.boardEnd(c) == m.data.starts[c]+1
		if empty {
			width = max(boardNoItemsWidth, ansi.StringWidth(m.boardHeader(c, false))+boardRuleWidth)
		}
		if len(widths) > 0 {
			if used+boardGap+width > total {
				break
			}
			used += boardGap
		}
		used += width
		widths = append(widths, width)
		if !empty {
			cards++
		}
	}
	if used > total {
		widths[0] = max(1, total)
	} else if cards > 0 {
		share := (total - used) / cards
		for i, c := 0, left; i < len(widths); i, c = i+1, c+1 {
			if m.boardEnd(c) > m.data.starts[c]+1 {
				widths[i] += share
			}
		}
	}
	return widths
}

// boardPage is the number of cards visible in one column.
func (m Model) boardPage() int { return max(1, m.page()/cardHeight) }
func (m *Model) keepBoardVisible() {
	if !m.isBoard() || len(m.data.starts) == 0 {
		return
	}
	column := m.boardColumn()
	start, end := m.data.starts[column], m.boardEnd(column)
	m.selected = max(start+min(1, end-start-1), min(m.selected, end-1))
	if m.board.positions == nil {
		m.board.positions = map[string]boardPosition{}
	}
	key := m.data.rows[start].value
	p := m.board.positions[key]
	p.cursor = max(0, m.selected-start-1)
	page := m.boardPage()
	p.top = max(0, min(p.top, max(0, end-start-1-page)))
	if p.cursor < p.top {
		p.top = p.cursor
	}
	if p.cursor >= p.top+page {
		p.top = p.cursor - page + 1
	}
	m.board.positions[key] = p
	// Scroll back while the columns from one further left still reach the
	// last, so a data change leaves no space after it.
	m.board.left = min(m.board.left, len(m.data.starts)-1)
	for m.board.left > 0 && m.board.left-1+len(m.boardColumns(m.board.left-1)) >= len(m.data.starts) {
		m.board.left--
	}
	m.board.left = min(m.board.left, column)
	for column >= m.board.left+len(m.boardColumns(m.board.left)) {
		m.board.left++
	}
}
func (m *Model) navigateBoard(key string, n int, counted bool, prefix string) bool {
	if len(m.data.starts) == 0 {
		return false
	}
	column := m.boardColumn()
	start, end := m.data.starts[column], m.boardEnd(column)
	switch {
	case key == "h" || key == "left" || key == "l" || key == "right" || key == "[" || key == "]":
		delta := n
		if key == "h" || key == "left" || key == "[" {
			delta = -n
		}
		column = max(0, min(column+delta, len(m.data.starts)-1))
		start, end = m.data.starts[column], m.boardEnd(column)
		p := m.board.positions[m.data.rows[start].value]
		m.selected = min(end-1, start+1+p.cursor)
	case key == "j" || key == "down":
		m.selected += n
	case key == "k" || key == "up":
		m.selected -= n
	case prefix == "g" && key == "g", key == "home":
		m.selected = start + 1
	case key == "end":
		m.selected = end - 1
	case key == "G":
		m.selected = end - 1
		if counted {
			m.selected = start + n
		}
	case key == "H" || key == "M" || key == "L":
		top := m.board.positions[m.data.rows[start].value].top
		m.selected = start + 1 + top + screenOffset(key, min(m.boardPage(), end-start-1-top), n)
	case key == "ctrl+d":
		m.selected += max(1, m.boardPage()/2) * n
	case key == "ctrl+u":
		m.selected -= max(1, m.boardPage()/2) * n
	case key == "ctrl+f":
		m.selected += m.boardPage() * n
	case key == "ctrl+b":
		m.selected -= m.boardPage() * n
	default:
		return false
	}
	m.selected = max(start+min(1, end-start-1), min(m.selected, end-1))
	m.keepBoardVisible()
	return true
}

// boardPane draws the visible columns. Only on-screen cards are rendered, so
// cost is independent of backlog size.
func (m Model) boardPane(width, rows int) []string {
	t := m.theme
	widths := m.boardColumns(m.board.left)
	count := len(widths)
	focused := m.boardColumn()
	var columns [][]string
	for i, columnWidth := range widths {
		c := m.board.left + i
		columns = append(columns, m.boardColumnLines(c, columnWidth, rows, c == focused))
	}
	out := make([]string, rows)
	gap := blank(boardGap)
	for i := range out {
		var b strings.Builder
		for j, column := range columns {
			if j > 0 {
				b.WriteString(gap)
			}
			b.WriteString(column[i])
		}
		out[i] = fit(b.String(), width)
	}
	if rows > 0 && width > 2 {
		// Hidden columns are hinted at the header row's edges.
		if m.board.left > 0 {
			out[0] = t.accent.render("\u2039") + ansi.TruncateLeft(out[0], 1, "")
		}
		if m.board.left+count < len(m.data.starts) {
			out[0] = ansi.Truncate(out[0], width-1, "") + t.accent.render("\u203a")
		}
	}
	return out
}

// boardHeader is a column's label and card count.
func (m Model) boardHeader(column int, focused bool) string {
	start := m.data.starts[column]
	return " " + m.groupLabel(m.data.rows[start], focused) + "  " + m.theme.muted.render(strconv.Itoa(m.boardEnd(column)-start-1))
}

func (m Model) boardColumnLines(column, width, rows int, focused bool) []string {
	t := m.theme
	start, end := m.data.starts[column], m.boardEnd(column)
	header := m.data.rows[start]
	lines := make([]string, rows)
	if rows == 0 {
		return lines
	}
	// A rule after the count sets the header apart from the tabs above it
	// without styling, so it holds under NO_COLOR and high contrast.
	label := m.boardHeader(column, focused)
	if rule := width - ansi.StringWidth(label) - 1; rule > 0 {
		label += " " + t.faint.render(strings.Repeat("\u2500", rule))
	}
	lines[0] = fit(label, width)
	drag := m.mouse.card
	target := drag.active && drag.column == column
	if target {
		lines[0] = t.selected(lines[0])
	}
	for i := 1; i < rows; i++ {
		lines[i] = blank(width)
	}
	top := m.board.positions[header.value].top
	if target {
		// The marker shows where the card lands, pushing the cards below it down.
		defer func() {
			if at := 1 + (drag.slot-top)*cardHeight; at >= 1 && at < rows {
				copy(lines[at+1:], lines[at:])
				lines[at] = t.accent.render(strings.Repeat("\u2501", width))
			}
		}()
	}
	if end == start+1 {
		if rows > 1 {
			cursor := " "
			if focused {
				cursor = m.cursorBar()
			}
			lines[1] = fit(cursor+"  "+t.faint.render("No items"), width)
		}
		return lines
	}
	for k := 0; 1+k*cardHeight < rows; k++ {
		index := start + 1 + top + k
		if index >= end {
			break
		}
		meta, title := m.card(index, width)
		lines[1+k*cardHeight] = meta
		if 2+k*cardHeight < rows {
			lines[2+k*cardHeight] = title
		}
	}
	return lines
}

// card renders one board card as a signal row and a title row.
func (m Model) card(index, width int) (string, string) {
	t := m.theme
	row := m.data.rows[index].row
	selected := index == m.selected
	cursor, mark := " ", " "
	if selected {
		cursor = m.cursorBar()
	}
	if m.isMarked(index, row.Ref) {
		mark = t.mark.render("\u2022")
	}
	left := t.priority(row.Priority).render(priorityGlyph(row.Priority)) + " " + t.muted.render(textutil.Line(row.Ref.ID))
	switch {
	case row.Error != "":
		left += " " + t.failed.render("!")
	case row.Pending:
		left += " " + t.pending.render("\u25cf")
	}
	var right []string
	if row.OpenBlockers > 0 {
		right = append(right, t.red.render("\u2298 "+strconv.Itoa(row.OpenBlockers)))
	}
	if dueText, overdue := formatDue(row.Due, row.Category, m.now()); dueText != "" {
		style := t.muted
		if overdue {
			style = t.red
		}
		right = append(right, style.render(dueText))
	}
	if row.ChildrenTotal > 0 {
		style := t.muted
		if row.ChildrenDone == row.ChildrenTotal {
			style = t.green
		}
		right = append(right, style.render("\u25a3 "+strconv.Itoa(row.ChildrenDone)+"/"+strconv.Itoa(row.ChildrenTotal)))
	}
	if len(row.Assignees) > 0 {
		style := t.muted
		if m.isMe(row.Ref.Source, row.Assignees[0]) {
			style = t.accent
		}
		right = append(right, style.render(ansi.Truncate(textutil.Line(cmp.Or(row.Names[row.Assignees[0]], row.Assignees[0])), 12, "\u2026")))
	}
	inner := max(1, width-gutter-1)
	// Drop signals from the end (assignee, children, blockers), matching the list's column drop order.
	for ; len(right) > 0; right = right[:len(right)-1] {
		signals := strings.Join(right, " ")
		if gap := inner - ansi.StringWidth(left) - ansi.StringWidth(signals); gap >= 1 {
			left += blank(gap) + signals
			break
		}
	}
	base := paint{}
	if selected {
		base = t.selectedTitle
	}
	if row.Category == model.Canceled {
		base = t.muted
	}
	title := m.highlightText(ansi.Truncate(textutil.Line(row.Title), inner, "\u2026"), base)
	meta := fit(cursor+mark+" "+left, width)
	body := fit(cursor+"  "+title, width)
	if selected {
		meta, body = t.selected(meta), t.selected(body)
	}
	return meta, body
}
