package tui

import (
	"sort"
	"time"

	tea "charm.land/bubbletea/v2"
)

// canonicalKey keeps the established contextual action semantics in one place.
func (m Model) canonicalKey(s string) (tea.Model, tea.Cmd) {
	if !m.detailOpen {
		m.detached = nil
	}
	if s == "pagedown" {
		s = "ctrl+d"
	}
	if s == "pageup" {
		s = "ctrl+u"
	}
	if s == "ctrl+s" {
		m.save = savePrompt{open: true, name: newLine(m.views[m.view].Config.Name)}
		m.notice = ""
		return m, nil
	}
	if m.detailOpen && m.width >= 120 && (s == "ctrl+left" || s == "ctrl+right") {
		delta := 5
		if s == "ctrl+left" {
			delta = -5
		}
		m.splitWidth = max(30, min(m.listWidth()+delta, m.width-31))
		return m, m.scheduleDetail()
	}
	if m.prefix == "g" && (s == "t" || s == "T") {
		m.prefix = ""
		m.count = 0
		m.inputSerial++
		if s == "t" {
			m.switchView((m.view + 1) % len(m.views))
		} else {
			m.switchView((m.view + len(m.views) - 1) % len(m.views))
		}
		return m, nil
	}
	if m.prefix == "y" && s != "esc" {
		m.prefix = ""
		m.count = 0
		m.inputSerial++
		return m, m.yank(s)
	}
	if m.prefix == "d" && s != "esc" {
		m.prefix = ""
		m.count = 0
		m.inputSerial++
		if s == "d" {
			m.archivePrompt()
		} else if s == "u" {
			return m, m.beginPicker(pickerDue)
		}
		return m, nil
	}
	if (m.prefix == "f" || m.prefix == "o" || m.prefix == "z") && s != "esc" {
		prefix := m.prefix
		m.prefix = ""
		m.count = 0
		m.inputSerial++
		_, cmd := m.queryMenu(prefix, s)
		return m, cmd
	}
	if s == "/" && m.detailFocus {
		m.openFind()
		return m, nil
	}
	// View keys act on the list wherever it shows, including beside detail.
	if !m.detailFocus || m.split() {
		switch s {
		case "/":
			// A trailing space starts a new clause instead of extending the last.
			text := m.query
			if text != "" {
				text += " "
			}
			m.editQuery(text)
			return m, nil
		case "f", "o", "z":
			m.prefix = s
			m.count = 0
			m.inputSerial++
			return m, nil
		case "B", "T", "I":
			m.count = 0
			m.inputSerial++
			return m, m.toggleLayout(map[string]string{"B": "board", "T": "tree", "I": "stats"}[s])
		case "=":
			if m.isStats() {
				m.count = 0
				m.inputSerial++
				m.cycleStatsWindow()
				return m, nil
			}
		case "F":
			// Reset returns the tab to its definition, clearing the • mark.
			v := &m.views[m.view]
			v.Config = v.Base
			m.query = v.Base.Query
			m.queryError = ""
			m.queryWarning = ""
			m.folded = nil
			m.foldAll = false
			m.statsCursor = 0
			m.statsScroll = 0
			m.statsReturn = nil
			m.board = boardState{}
			m.serial++
			m.project()
			return m, nil
		}
	}
	if s == "J" || s == "K" {
		return m, m.stepItem(s == "J")
	}
	if s == "esc" {
		if m.detailFocus && m.find.text != "" {
			m.find = findState{}
			return m, nil
		}
		if m.detailOpen {
			m.closeDetail()
			return m, nil
		}
		m.count = 0
		m.prefix = ""
		m.inputSerial++
		m.visual = false
		if m.marks != nil && m.marks.size() > 0 {
			m.marks.clear()
			m.notice = "Marks cleared."
		}
		return m, nil
	}
	if m.detailOpen && m.detailFocus {
		return m.detailKey(s)
	}
	if s == "backspace" && m.statsReturn != nil {
		m.count = 0
		m.inputSerial++
		m.popStatsReturn()
		return m, nil
	}
	if m.isStats() && s == "enter" {
		m.count = 0
		m.inputSerial++
		return m, m.enterStats()
	}
	// enter, l and right open detail from a list; they never close it.
	openDetail := s == "enter" || !m.isTree() && !m.isBoard() && (s == "l" || s == "right")
	if openDetail {
		if _, ok := m.selectedRow(); !ok && !m.detailOpen {
			// A group header has no item to open; enter folds it.
			if s == "enter" && m.selected < len(m.data.rows) && m.data.rows[m.selected].header != "" {
				return m, m.fold("fold")
			}
			return m, nil
		}
		opened := !m.detailOpen
		m.detailOpen, m.detailFocus = true, true
		if opened {
			return m, m.showDetail()
		}
		return m, nil
	}
	if m.detailOpen && !m.isTree() && !m.isBoard() && (s == "h" || s == "left") {
		m.closeDetail()
		return m, nil
	}
	if s == "tab" || s == "shift+tab" {
		if !m.detailOpen {
			m.detailOpen = true
			m.detailFocus = true
			m.detailTab = tabOverview
			return m, m.showDetail()
		}
		m.detailFocus = true
		return m, nil
	}
	if s == "q" {
		return m.quit()
	}
	if !m.detailFocus {
		if s == "space" || s == " " {
			m.markCurrent()
			return m, nil
		}
		if s == "V" {
			m.visual = !m.visual
			if m.visual {
				m.visualAnchor = m.selected
			}
			return m, nil
		}
		if s == "ctrl+a" {
			return m, m.markAll()
		}
		if m.isTree() && (s == "h" || s == "l" || s == "left" || s == "right") {
			m.count = 0
			m.inputSerial++
			cmd := m.navigateTree(s)
			m.keepSelectionVisible()
			return m, cmd
		}
		if m.isBoard() && (s == "h" || s == "l" || s == "left" || s == "right") {
			previous := m.selected
			m.navigateBoard(s, max(1, m.count), m.count > 0, "")
			m.count = 0
			m.inputSerial++
			if m.detailOpen && m.selected != previous {
				return m, m.scheduleDetail()
			}
			return m, nil
		}
		if cmd, handled := m.updateItemKey(s); handled {
			return m, cmd
		}
	}
	if len(s) == 1 && s[0] >= '0' && s[0] <= '9' {
		m.count = min(1000000, m.count*10+int(s[0]-'0'))
		m.inputSerial++
		serial := m.inputSerial
		return m, tea.Tick(350*time.Millisecond, func(time.Time) tea.Msg { return viewDue(serial) })
	}
	previousSelection := m.selected
	n := max(1, m.count)
	hadCount := m.count > 0
	m.count = 0
	m.inputSerial++
	prefix := m.prefix
	m.prefix = ""
	page := m.page()
	if m.isStats() {
		switch {
		case prefix == "g" && s == "g", s == "home":
			m.statsCursor = 0
			m.keepStatsCursorVisible()
		case prefix == "g" && s == "t":
			m.switchView((m.view + 1) % len(m.views))
		case prefix == "g" && s == "T":
			m.switchView((m.view + len(m.views) - 1) % len(m.views))
		case s == "g":
			m.prefix = s
			m.count = n
			if !hadCount {
				m.count = 0
			}
		case s == "j" || s == "down":
			m.moveStatsCursor(n)
		case s == "k" || s == "up":
			m.moveStatsCursor(-n)
		case s == "G" || s == "end":
			if s == "G" && hadCount {
				m.statsCursor = max(0, min(n-1, max(0, len(m.statsLines)-1)))
			} else {
				m.statsCursor = max(0, len(m.statsLines)-1)
			}
			m.keepStatsCursorVisible()
		case s == "ctrl+d":
			m.moveStatsCursor(max(1, m.bodyRows()/2) * n)
		case s == "ctrl+u":
			m.moveStatsCursor(-max(1, m.bodyRows()/2) * n)
		case s == "ctrl+f":
			m.moveStatsCursor(max(1, m.bodyRows()) * n)
		case s == "ctrl+b":
			m.moveStatsCursor(-max(1, m.bodyRows()) * n)
		case s == "]":
			m.jumpStatsPanel(true, n)
		case s == "[":
			m.jumpStatsPanel(false, n)
		case s == "R":
			if m.opts.Store != nil {
				m.opts.Store.Refresh()
			}
			if m.opts.Changes != nil {
				m.opts.Changes.Refresh()
			}
		}
		return m, nil
	}
	if m.isBoard() && m.navigateBoard(s, n, hadCount, prefix) {
		if m.detailOpen && m.selected != previousSelection {
			return m, m.scheduleDetail()
		}
		return m, nil
	}
	switch {
	case prefix == "g" && s == "g", s == "home":
		m.selected = 0
	case prefix == "g" && s == "t":
		m.switchView((m.view + 1) % len(m.views))
	case prefix == "g" && s == "T":
		m.switchView((m.view + len(m.views) - 1) % len(m.views))
	case s == "g":
		m.prefix = s
		m.count = n
		if !hadCount {
			m.count = 0
		}
	case s == "j" || s == "down":
		m.selected += n
	case s == "k" || s == "up":
		m.selected -= n
	case s == "end":
		m.selected = len(m.data.rows) - 1
	case s == "G":
		if hadCount {
			m.selected = n - 1
		} else {
			m.selected = len(m.data.rows) - 1
		}
	case s == "H" || s == "M" || s == "L":
		m.selected = m.top + screenOffset(s, min(page, len(m.data.rows)-m.top), n)
	case s == "ctrl+d":
		m.selected += max(1, page/2) * n
	case s == "ctrl+u":
		m.selected -= max(1, page/2) * n
	case s == "ctrl+f":
		m.selected += page * n
	case s == "ctrl+b":
		m.selected -= page * n
	case s == "]":
		g := sort.SearchInts(m.data.starts, m.selected+1)
		if g < len(m.data.starts) {
			m.selected = m.data.starts[g]
		}
	case s == "[":
		g := sort.SearchInts(m.data.starts, m.selected) - 1
		if g >= 0 {
			m.selected = m.data.starts[g]
		}
	case s == "R":
		if m.opts.Store != nil {
			m.opts.Store.Refresh()
		}
		if m.opts.Changes != nil {
			m.opts.Changes.Refresh()
		}
	}
	m.selected = max(0, min(m.selected, len(m.data.rows)-1))
	m.keepSelectionVisible()
	if m.detailOpen && m.selected != previousSelection {
		return m, m.scheduleDetail()
	}
	m.keepBoardVisible()
	m.keepSelectionVisible()
	return m, nil
}

func (m Model) detailKey(s string) (tea.Model, tea.Cmd) {
	if prefix := m.prefix; prefix == "[" || prefix == "]" {
		m.prefix = ""
		switch s {
		case "c":
			m.detailScroll, m.entryCursor = m.diffOrigin, m.diffCursor
			m.jumpDiff(m.detailHunks, prefix == "]")
			return m, nil
		case "t":
			m.detailScroll, m.entryCursor = m.diffOrigin, m.diffCursor
			m.stepTour(prefix == "]")
			return m, nil
		case "u":
			m.detailScroll, m.entryCursor = m.diffOrigin, m.diffCursor
			m.stepThread(prefix == "]")
			return m, nil
		}
	}
	// The change view drafts and submits a pull request review, and x
	// resolves or unresolves the thread under the cursor.
	if m.change != nil && (s == "c" || s == "r" || s == "x") {
		switch s {
		case "c":
			return m, m.beginReviewDraft()
		case "x":
			return m, m.resolveThread()
		}
		return m, m.beginSubmitReview()
	}
	switch s {
	case "[", "]":
		if m.detailTab == tabChangeDiff {
			m.diffOrigin, m.diffCursor = m.detailScroll, m.entryCursor
			m.jumpDiff(m.detailFiles, s == "]")
			m.prefix = s
			return m, nil
		}
		cmd, _ := m.updateItemKey(s)
		return m, cmd
	case "h", "left":
		if !m.split() {
			m.closeDetail()
			return m, nil
		}
		m.detailFocus = false
		if m.detached != nil {
			m.detached = nil
			return m, m.scheduleDetail()
		}
		return m, nil
	case "enter":
		if m.detailTab == tabRelations && len(m.detailTargets) > 0 {
			return m, m.followRelation()
		}
		if m.detailTab == tabHistory && len(m.detailIDs) > 0 {
			if cmd, ok := m.openCommit(); ok {
				return m, cmd
			}
			return m, m.toggleHistoryEntry()
		}
		if m.change != nil && (m.detailTab == tabChangeOverview || m.detailTab == tabChangeFiles || m.detailTab == tabChangeConversation) {
			return m.followChangeLink()
		}
		if key := m.cursorThread(); m.change != nil && key != "" {
			return m, m.foldThread(key, "fold")
		}
		if m.change != nil {
			return m, m.openChangeCommit()
		}
		if c, ok := m.selectedChange(); ok {
			return m, m.openChange(c)
		}
		m.closeDetail()
		return m, nil
	case "q":
		m.closeDetail()
		return m, nil
	case "backspace":
		return m, m.followBack()
	case "R":
		// The focused item rereads from its source; the list resyncs from the list.
		cmd := m.scheduleDetail()
		m.submitDetail(true)
		if m.opts.Changes != nil {
			m.opts.Changes.Refresh()
		}
		return m, cmd
	case "n", "N":
		if m.find.text != "" {
			m.stepFind(s == "n")
			return m, nil
		}
		cmd, _ := m.updateItemKey(s)
		return m, cmd
	case "tab":
		return m, m.switchDetailTab(m.cycleTab(1))
	case "shift+tab":
		return m, m.switchDetailTab(m.cycleTab(-1))
	case "m":
		if m.detailTruncated || m.detailExpanded {
			return m, m.toggleMore()
		}
		cmd, _ := m.updateItemKey(s)
		return m, cmd
	case "x", "space", " ":
		if m.detailTab == tabCriteria {
			return m, m.toggleCriterion()
		}
	case "j", "down":
		// Entries taller than the view, and the description past the
		// last check, scroll until the next entry shows or starts just
		// below the view, so one-line entries move one press each.
		if m.scrollsEntries() {
			if next := m.entryCursor + 1; next < len(m.detailEntries) && m.detailEntries[next] <= m.detailScroll+m.detailVisible() {
				m.entryCursor = next
				m.keepEntryVisible()
			} else {
				m.scrollDetail(1)
			}
			return m, nil
		}
		if count, ok := m.entryCount(); ok {
			if count > 0 {
				m.entryCursor = min(count-1, m.entryCursor+1)
				m.keepEntryVisible()
			}
			return m, nil
		}
		m.scrollDetail(1)
	case "k", "up":
		if m.scrollsEntries() {
			if m.entryCursor > 0 && m.entryCursor < len(m.detailEntries) && m.detailEntries[m.entryCursor] > m.detailScroll {
				m.entryCursor--
			} else {
				m.scrollDetail(-1)
			}
			return m, nil
		}
		if _, ok := m.entryCount(); ok {
			m.entryCursor = max(0, m.entryCursor-1)
			m.keepEntryVisible()
			return m, nil
		}
		m.scrollDetail(-1)
	case "ctrl+d", "pagedown":
		m.scrollDetail(max(1, m.detailVisible()/2))
	case "ctrl+u", "pageup":
		m.scrollDetail(-max(1, m.detailVisible()/2))
	case "ctrl+f":
		m.scrollDetail(m.detailVisible())
	case "ctrl+b":
		m.scrollDetail(-m.detailVisible())
	case "g":
		if m.prefix == "g" {
			m.prefix = ""
			m.detailScroll = 0
			m.entryCursor = 0
		} else {
			m.prefix = "g"
		}
	case "G":
		m.scrollDetail(len(m.detailLines))
		m.entryCursor = max(0, len(m.detailEntries)-1)
	default:
		cmd, _ := m.updateItemKey(s)
		return m, cmd
	}
	return m, nil
}

// stepItem moves to the next or previous item, skipping group headers, without
// changing focus, so detail can page through items in place.
func (m *Model) stepItem(forward bool) tea.Cmd {
	from, _ := m.selectedRow()
	tab, viewing := m.detailTab, m.detailOpen && m.change != nil
	cmd := m.stepRow(forward)
	// The change view stays on its tab over the next item's furthest pull
	// request; an item without one shows its item tabs.
	if row, ok := m.selectedRow(); viewing && ok && row.Ref != from.Ref {
		if c, at, n := furthestPull(row.Changes); n > 0 {
			m.showChange(row, c, at, tab)
			m.pullShown = row.Ref
		}
	}
	return cmd
}

func (m *Model) stepRow(forward bool) tea.Cmd {
	m.count = 0
	m.inputSerial++
	if m.detached != nil {
		if m.heldPlace == 0 {
			return nil // go-to and followed items have no place in the list
		}
		// The held item sat just before the list selection, or after the last row.
		target := m.selected
		if target >= len(m.data.rows) || m.data.rows[target].header != "" || forward != (m.heldPlace > 0) {
			next, ok := m.data.nextItem(m.selected, forward)
			if !ok {
				return nil
			}
			target = next
		}
		m.detached, m.selected = nil, target
		if m.isBoard() {
			m.keepBoardVisible()
		} else {
			m.keepSelectionVisible()
		}
		return m.scheduleDetail()
	}
	previous := m.selected
	if m.isBoard() {
		key := "k"
		if forward {
			key = "j"
		}
		m.navigateBoard(key, 1, false, "")
	} else {
		if i, ok := m.data.nextItem(m.selected, forward); ok {
			m.selected = i
		}
		m.keepSelectionVisible()
	}
	if m.detailOpen && m.selected != previous {
		return m.scheduleDetail()
	}
	return nil
}
