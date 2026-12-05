package tui

import (
	"maps"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/brettinternet/backlog/internal/changes"
	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/source"
	"github.com/brettinternet/backlog/internal/textutil"
)

// scheduleDetail loads the selected item's detail once the selection rests.
// The previous body stays until the new one arrives, or until the load is
// slow enough to show as loading.
func (m *Model) scheduleDetail() tea.Cmd {
	m.routeSelectedProject()
	m.detailGeneration++
	row, ok := m.selectedRow()
	if m.change != nil && (!ok || row.Ref != m.changeRef) {
		m.change, m.changeParent, m.detailTab, m.entryCursor = nil, nil, m.changeTab, 0
		m.check, m.shownCheck = nil, nil
	}
	// A pull request item opens in its pull request's change view once each
	// time it's selected, so backspace keeps its item tabs (design.md D44).
	if !ok || row.Ref != m.pullShown {
		m.pullShown = model.Ref{}
	}
	if m.detailOpen && ok && m.change == nil && m.pullShown != row.Ref && m.pullItem(row) {
		if c, at, n := furthestPull(row.Changes); n > 0 {
			m.showChange(row, c, at, tabChangeOverview)
			m.pullShown = row.Ref
		}
	}
	m.detailIdentity = identityFor(row, ok)
	m.detailError = ""
	m.detailLoading = m.detailOpen && ok
	if !m.detailOpen {
		return nil
	}
	if !m.detailPending {
		m.detailPending = true
		generation := m.detailGeneration
		return tea.Tick(50*time.Millisecond, func(time.Time) tea.Msg { return detailDue(generation) })
	}
	return nil
}

// showDetail renders another tab or length of the same item at once; only a
// moving selection waits to settle.
func (m *Model) showDetail() tea.Cmd {
	cmd := m.scheduleDetail()
	if m.detailOpen {
		m.submitDetail(false)
	}
	return cmd
}

func (m *Model) submitDetail(fresh bool) {
	m.detailSubmitted = m.detailGeneration
	row, ok := m.selectedRow()
	if !ok {
		m.detailLoading = false
		m.detailError = "Select an item to view details."
		return
	}
	if m.detailWorker == nil {
		m.detailLoading = false
		m.detailError = "detail reading is unavailable"
		return
	}
	m.detailLoading = true
	request := m.detailRequest(row)
	request.fresh = fresh
	m.detailWorker.submit(request)
}

func (m Model) detailRequest(row engine.Row) detailRequest {
	var sprints []model.Sprint
	if m.snapshot != nil {
		sprints = m.snapshot.Source(row.Ref.Source).Sprints
	}
	var change *changes.Change
	if m.change != nil {
		shown := m.shownChange()
		change = &shown
	}
	return detailRequest{
		change: change, generation: m.detailGeneration, row: row, width: max(1, m.detailWidth()-2*detailPad),
		tab: m.detailTab, expanded: m.detailExpanded, open: m.historyOpenIDs(row.Ref), milestones: m.opts.Milestones,
		sprints: sprints, statuses: m.opts.Statuses, theme: m.theme, now: m.now(), checksOpen: m.checksOpen, check: m.check,
		threads: strings.Join(slices.Sorted(maps.Keys(m.threadsToggled)), "\n"), resolved: m.resolvedOpen,
		marks: m.threadMarks(), poll: m.rereadThreads(),
	}
}

func (m Model) historyOpenIDs(ref model.Ref) string {
	if ref != m.historyRef {
		return ""
	}
	ids := make([]string, 0, len(m.historyOpen))
	for id, open := range m.historyOpen {
		if open {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return strings.Join(ids, "\n")
}

// toggleMore raises or restores the limit on a cut-off body.
func (m *Model) toggleMore() tea.Cmd {
	m.detailExpanded = !m.detailExpanded
	return m.showDetail()
}

// toggleHistoryEntry expands or collapses the History entry under the cursor.
func (m *Model) toggleHistoryEntry() tea.Cmd {
	if !m.detailCurrent() || m.entryCursor < 0 || m.entryCursor >= len(m.detailIDs) {
		return nil
	}
	if m.historyRef != m.detailIdentity.Ref {
		m.historyRef, m.historyOpen = m.detailIdentity.Ref, map[string]bool{}
	}
	id := m.detailIDs[m.entryCursor]
	m.historyOpen[id] = !m.historyOpen[id]
	return m.showDetail()
}

// switchDetailTab shows another tab of the item in view.
func (m *Model) switchDetailTab(tab detailTab) tea.Cmd {
	m.detailTab = tab
	m.check, m.shownCheck = nil, nil
	m.detailExpanded = false
	m.entryCursor = 0
	// A tab chosen directly leaves the entry a link came from.
	m.changeReturn = nil
	return m.showDetail()
}

func (m *Model) closeDetail() {
	m.detailOpen = false
	m.detailFocus = false
	m.detailGeneration++
	m.detailLoading = false
	m.detailLines = nil
	m.detailEntries, m.detailTargets, m.detailIDs, m.detailHints, m.detailHooks = nil, nil, nil, nil, nil
	m.detailLinks, m.changeFacts = nil, nil
	m.detailChanges, m.detailCommits = nil, nil
	m.detailFiles, m.detailHunks = nil, nil
	m.detailRows, m.detailHead = nil, ""
	m.detailSteps, m.detailTour, m.tourStep, m.detailThreads = nil, "", -1, nil
	m.detailDiagrams = nil
	m.historyOpen, m.historyRef = nil, model.Ref{}
	m.detailHistory = nil
	m.pullShown = model.Ref{}
	if m.change != nil {
		m.change, m.changeParent, m.detailTab, m.entryCursor = nil, nil, m.changeTab, m.changeCursor
	}
	m.check, m.shownCheck, m.detailShownCheck = nil, nil, ""
	m.detailTruncated = false
	m.find = findState{}
}

// detailStop is an item detail followed a relation from: a detached row, or
// nil for the list selection.
type detailStop struct {
	row    *engine.Row
	cursor int
	place  int // heldPlace of row
}

// followRelation opens the relation under the cursor as go-to does, keeping the
// view and list selection, and remembers the item for followBack. The catalog
// prepares the target's row from the item alone (D14).
func (m *Model) followRelation() tea.Cmd {
	if !m.detailCurrent() || m.entryCursor < 0 || m.entryCursor >= len(m.detailTargets) {
		return nil
	}
	target := m.detailTargets[m.entryCursor]
	var row engine.Row
	ok := false
	if m.catalog != nil {
		row, ok = m.catalog.Row(target.Ref)
	}
	if !ok {
		m.notice = textutil.Line(target.Ref.ID) + " can't open: " + m.unloadedReason(target.Ref) + "."
		return nil
	}
	if m.detached == nil {
		m.detailHistory = nil // a chain starts at the list selection
	}
	m.detailHistory = append(m.detailHistory, detailStop{row: m.detached, cursor: m.entryCursor, place: m.heldPlace})
	m.detached, m.heldPlace = &row, 0
	m.entryCursor = 0
	return m.showDetail()
}

// followBack leaves the change view, returns to the item a relation was
// followed from, or closes detail.
func (m *Model) followBack() tea.Cmd {
	if m.change != nil {
		return m.closeChange()
	}
	if m.detached == nil || len(m.detailHistory) == 0 {
		m.closeDetail()
		return nil
	}
	stop := m.detailHistory[len(m.detailHistory)-1]
	m.detailHistory = m.detailHistory[:len(m.detailHistory)-1]
	m.detached, m.heldPlace = stop.row, stop.place
	m.refreshDetached()
	m.entryCursor = stop.cursor
	return m.showDetail()
}

// refreshDetached keeps a detached item current, since no projection lists it.
func (m *Model) refreshDetached() {
	if m.detached != nil && m.catalog != nil {
		if row, ok := m.catalog.Row(m.detached.Ref); ok {
			m.detached = &row
		}
	}
}

// unloadedReason says why a relation's target isn't in the snapshot.
func (m Model) unloadedReason(ref model.Ref) string {
	if m.catalog == nil || m.snapshot == nil {
		return "items are still loading"
	}
	state := m.snapshot.Source(ref.Source)
	name := textutil.Line(ref.Source)
	switch {
	case state.Error != "":
		return name + " failed to load"
	case state.Coverage == "":
		return name + " isn't a configured source"
	case state.Initial || state.Coverage == source.Unknown:
		return name + " is still loading"
	case state.Coverage == source.Partial:
		return name + " isn't fully loaded"
	}
	return "it isn't in " + name
}

func identityForSelected(m Model) detailIdentity {
	row, ok := m.selectedRow()
	return identityFor(row, ok)
}

func (m *Model) scrollDetail(delta int) {
	m.detailScroll = max(0, min(m.detailScroll+delta, max(0, len(m.detailLines)-m.detailVisible())))
	if m.detailTab == tabChangeDiff {
		m.diffCursorInView()
	}
}
