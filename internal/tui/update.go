package tui

import (
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/brettinternet/backlog/internal/changes"
	"github.com/brettinternet/backlog/internal/query"
	"github.com/brettinternet/backlog/internal/textutil"
)

// NoticeMsg shows a background warning in the status line. Writing it to the
// terminal instead would corrupt the alternate screen.
type NoticeMsg string

// Update times loading indicators around every change, so no handler has to
// remember to.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	regainedTerminal := false
	switch msg := msg.(type) {
	case resumeSentMsg:
		m.resumeBusy = false
	case resumeInitMsg, tea.ResumeMsg, editFinishedMsg:
		regainedTerminal = true
	case actionFinishedMsg:
		regainedTerminal = msg.attached
	}
	next, cmd := m.update(msg)
	m = next.(Model)
	busy := [loadKinds]bool{listLoad: m.listPending(), statusLoad: m.stale() || m.syncing || m.refreshing, detailLoad: m.detailLoading}
	commands := []tea.Cmd{cmd}
	for kind := range m.loads {
		commands = append(commands, m.loads[kind].track(loadKind(kind), busy[kind]))
	}
	viewChanged := false
	if view := m.activeViewName(); view != m.reportedView {
		m.reportedView = view
		viewChanged = true
	}
	if !m.userQuit && (regainedTerminal || viewChanged || (!m.resumeBusy && m.resumeDirty)) {
		commands = append(commands, m.queueResumeReport())
	}
	// Reloading the page in view keeps its body; another item's or tab's body
	// gives way. Either choice holds while the indicator shows.
	shown := m.loads[detailLoad].shown
	m.detailMasked = shown && (m.detailMasked || m.detailLoading && (len(m.detailLines) == 0 || m.detailShownRef != m.detailIdentity.Ref || m.detailShownTab != m.detailTab))
	return m, tea.Batch(commands...)
}

func (m Model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case resumeInitMsg, tea.ResumeMsg, resumeSentMsg:
		return m, nil
	case indicatorDue:
		return m, m.loads[msg.kind].due(msg)
	case NoticeMsg:
		m.notice = boundedLine(string(msg))
		return m, nil
	case goToResult:
		return m.receiveGoTo(msg)
	case branchItemMsg:
		// Whatever the person does first wins.
		if m.input {
			return m, nil
		}
		cmd := m.openDetached(GoToItem(msg))
		return m, cmd
	case launcherFiltered:
		if m.launcher.open && msg.serial == m.launcherSerial {
			m.launcher.rows, m.launcher.cursor, m.launcher.loading = msg.rows, 0, false
		}
		return m, nil
	case tea.MouseMsg:
		m.input = true
		return m.updateMouse(msg)
	case tea.BackgroundColorMsg:
		m.bg = msg.Color
		return m, m.retheme()
	case tea.ForegroundColorMsg:
		m.fg = msg.Color
		return m, m.retheme()
	case tea.WindowSizeMsg:
		oldDetailWidth := m.detailWidth()
		oldWidth := m.width
		m.width, m.height = max(1, msg.Width), max(1, msg.Height)
		m.held = nil
		if m.width < 120 {
			m.detailFocus = m.detailOpen // the detail pane replaces the list
		}
		if m.statsReport != nil && m.width != oldWidth {
			m.rerenderStats()
		} else if m.statsReport != nil {
			m.clampStatsScroll()
		}
		diagram := m.loadDiagram()
		if m.detailOpen && m.detailWidth() != oldDetailWidth {
			return m, tea.Batch(diagram, m.scheduleDetail())
		}
		if diagram != nil {
			return m, diagram
		}
	case claimsPoll:
		m.refreshClaims()
		return m, m.claimPoll()
	case claimsExpiry:
		if time.Time(msg).Equal(m.claimTimerAt) {
			m.claimTimerAt = time.Time{}
		}
		if time.Time(msg).Equal(m.claimExpiry) {
			m.project()
		}
		return m, nil
	case claimOperationMsg:
		m.notice = textutil.Line(msg.message)
		m.refreshClaims()
		return m, nil
	case claimsRenew:
		renew := m.renew(time.Time(msg))
		return m, renew
	case claimRenewed:
		// The refreshed claim list reschedules; a failure retries while the
		// lease is live.
		m.renewing = false
		if msg.message != "" {
			m.notice = textutil.Line(msg.message)
		}
		m.refreshClaims()
		return m, nil
	case snapshotMsg:
		// Nothing matched before the sync finished, which proves nothing; the
		// synced rows are loading.
		if m.syncing && !msg.syncing && len(m.data.rows) == 0 {
			m.loading = true
		}
		m.snapshot, m.sources, m.syncing, m.refreshing = msg.snapshot, msg.sources, msg.syncing, msg.refreshing
		m.project()
		return m, m.waitSnapshot()
	case changesMsg:
		m.changes = (*changes.State)(msg)
		m.project()
		return m, m.waitChanges()
	case forgedMsg:
		m.pollPull()
		return m, m.waitChanges()
	case statsResultMsg:
		m.receiveStats(msg)
		if m.isStats() && m.statsApplied == m.statsRequest {
			m.held = nil
		}
		return m, m.waitStats()
	case projectionMsg:
		if msg.Request != m.request {
			return m, m.waitProjection()
		}
		m.applied = msg.Request
		m.opts.Changes.SetLinked(msg.Linked)
		m.claimExpiry, m.mineClaims = msg.NextClaimExpiry, msg.MineClaims
		// While candidates guide the word being typed, its error or unknown
		// value would only flash; enter reports it.
		guided := func(error) bool { return false }
		if m.editor.open {
			m.editor.receive(msg.Completions)
			guided = func(err error) bool { return len(m.editor.candidates) > 0 && m.editor.inWord(err) }
			m.editor.unfinished = guided(msg.Error) || guided(msg.Warning)
		}
		if msg.Error != nil {
			m.queryError = textutil.Line(msg.Error.Error())
			if guided(msg.Error) {
				m.queryError = ""
			}
			m.loading = false
			m.held = nil
			// Nothing is in flight: the last valid rows stay, without a spinner.
			m.prepared = m.serial
			expiry, renew := m.expiryCommand(), m.renewCommand()
			return m, tea.Batch(m.waitProjection(), expiry, renew)
		}
		m.queryError = ""
		m.queryWarning = ""
		if msg.Warning != nil && !guided(msg.Warning) {
			m.queryWarning = textutil.Line(msg.Warning.Error())
		}
		text := m.query
		if m.editor.open {
			text = m.editor.text
		}
		parsed, _ := query.Parse(text, query.Options{})
		m.shown = parsed
		m.highlights = nil
		for _, term := range parsed.Terms {
			if term.Field == "" && !term.Negated {
				for _, value := range term.Values {
					m.highlights = append(m.highlights, value.Text)
				}
			}
		}
		m.failure = ""
		m.catalog = msg.Catalog
		m.refreshDetached()
		m.groups = msg.Groups
		m.ungrouped = msg.Ungrouped
		m.serial++
		expiry, renew := m.expiryCommand(), m.renewCommand()
		return m, tea.Batch(m.prepare(), m.waitProjection(), expiry, renew)
	case viewSaved:
		m.saved(msg)
		return m, nil
	case foldedMsg:
		if msg.serial != m.serial {
			return m, nil
		}
		shown, holding := m.selectedRow()
		holding = holding && m.detailOpen && m.detailFocus && m.detached == nil && m.selected == msg.from
		m.data = msg.data
		m.prepared = msg.serial
		m.loading = false
		m.held = nil
		// The store can publish its empty loading snapshot before source data.
		// Keep the restart anchor until rows exist to resolve it against, or
		// until it resolves: an empty board's headers never become items.
		if m.data.items > 0 || msg.selected >= 0 {
			m.restore = nil
		}
		if msg.selected >= 0 && m.selected == msg.from {
			m.selected = msg.selected
		}
		// Focused detail keeps its item when an edit moves it out of the view,
		// so the next key can't act on the neighbor that took its place.
		if holding && msg.selected < 0 && m.catalog != nil {
			if row, ok := m.catalog.Row(shown.Ref); ok {
				m.detached, m.heldPlace, m.detailHistory = &row, 1, nil
				if m.selected >= len(m.data.rows) {
					m.heldPlace = -1
				}
			}
		}
		m.selected = max(0, min(m.selected, len(m.data.rows)-1))
		m.keepBoardVisible()
		if m.detailOpen && identityForSelected(m) != m.detailIdentity {
			return m, m.scheduleDetail()
		}
	case viewDue:
		if uint64(msg) == m.inputSerial && m.count > 0 && m.prefix == "" {
			m.switchView(m.count - 1)
			m.count = 0
		}
		return m, nil
	case detailDue:
		if !m.detailOpen || m.detailSubmitted == m.detailGeneration {
			m.detailPending = false
			return m, nil
		}
		if uint64(msg) != m.detailGeneration {
			generation := m.detailGeneration
			return m, tea.Tick(50*time.Millisecond, func(time.Time) tea.Msg { return detailDue(generation) })
		}
		m.detailPending = false
		m.submitDetail(false)
		return m, nil
	case detailResultMsg:
		confirmed := m.applyDetailResult(detailResult(msg))
		if confirmed {
			// Redraw without the settled writes' pending marks.
			return m, tea.Batch(m.waitDetail(), m.showDetail())
		}
		return m, m.waitDetail()
	case pickerChoicesMsg:
		if m.picker.open && msg.generation == m.picker.generation && msg.notice != "" {
			m.picker, m.notice = pickerState{}, msg.notice
		} else if m.picker.open && msg.generation == m.picker.generation {
			updatePickerChoices(&m.picker, msg)
			if m.picker.query.text != "" {
				return m, m.filterPicker()
			}
		}
		return m, nil
	case pickerFilterMsg:
		if m.picker.open && msg.generation == m.picker.generation && msg.query == m.picker.query.text {
			m.picker.filtered = msg.choices
			m.picker.loading = false
			m.picker.cursor = msg.cursor
		}
		return m, nil
	case actionChoicesMsg:
		return m.receiveActionChoices(msg)
	case actionChoicesReveal:
		if m.launcher.open && uint64(msg) == m.actionCatalogSerial {
			m.launcher.hidden = false
		}
		return m, nil
	case actionPreparedMsg:
		return m.receiveActionPrepared(msg)
	case actionFinishedMsg:
		m.itemChoices = nil
		if msg.err != nil {
			m.notice = "Action: " + boundedLine(msg.err.Error())
		} else {
			m.notice = msg.message
		}
		// An action may have merged, updated, or readied the shown pull
		// request, so it and the list are read again, as R does.
		if m.detailOpen && m.change != nil && m.change.Number > 0 {
			cmd := m.scheduleDetail()
			m.submitDetail(true)
			if m.opts.Changes != nil {
				m.opts.Changes.Refresh()
			}
			return m, cmd
		}
		if m.detailOpen && m.detailTab == tabHistory {
			cmd := m.scheduleDetail()
			m.submitDetail(true)
			return m, cmd
		}
		return m, nil
	case editPreparedMsg:
		return m.editorPrepared(msg)
	case editFinishedMsg:
		if m.review.edit != nil {
			return m.reviewEditorFinished(msg)
		}
		return m.editorFinished(msg)
	case reviewPreparedMsg:
		return m.reviewPrepared(msg)
	case reviewSavedMsg:
		return m.reviewSaved(msg)
	case reviewSubmittedMsg:
		return m.reviewSubmitted(msg)
	case threadWrittenMsg:
		return m.threadWritten(msg)
	case editSavedMsg:
		return m.editorSaved(msg)
	case titleCheckedMsg:
		return m, m.titleChecked(msg)
	case editResultMsg:
		m.editResult(msg)
		m.refreshClaims()
		return m, nil
	case openResultMsg:
		m.notice = msg.err
		return m, nil
	case diagramMsg:
		m.receiveDiagram(msg)
		return m, nil
	case tea.KeyPressMsg:
		m.input = true
		// Any new input supersedes action preparation still running on a worker.
		// In particular, Enter in a newer modal must never confirm an older action.
		m.actionSerial++
		// A notice lasts until the next key, then the query shows again.
		m.notice = ""
		s := keyString(msg)
		// A key ends a card drag; esc only cancels it.
		if m.mouse.card.pressed {
			m.mouse.card = cardDrag{}
			if s == "esc" {
				return m, nil
			}
		}
		if code, ok := emacsInputKeys[s]; ok && m.modalOpen() && !(m.plainField() && (s == "ctrl+j" || s == "ctrl+k")) {
			msg = tea.KeyPressMsg{Code: code}
			s = msg.String()
		}
		if s == "ctrl+c" && (m.longEdit.choice != "" || m.review.prompt || m.capture.open || m.picker.open || m.archiveConfirm || m.actionConfirm != nil || m.save.open || m.find.open || m.editor.open) {
			return m.quit()
		}
		if m.actionConfirm != nil {
			switch s {
			case "y", "enter":
				choice := *m.actionConfirm
				m.actionConfirm = nil
				return m, m.runConfiguredAction(choice)
			case "n", "esc":
				m.actionConfirm = nil
			}
			return m, nil
		}
		if m.launcher.open {
			return m.updateLauncher(s, msg.Text)
		}
		if m.longEdit.choice != "" {
			return m, m.updateLongEdit(s)
		}
		if m.review.prompt {
			return m, m.updateReviewPrompt(s)
		}
		if m.capture.open {
			return m, m.updateCapture(s)
		}
		if m.picker.open {
			return m, m.updatePickerKey(s)
		}
		if m.archiveConfirm {
			switch s {
			case "esc", "n":
				m.archiveConfirm = false
				return m, nil
			case "enter", "y":
				return m, m.confirmArchive()
			default:
				return m, nil
			}
		}
		if m.save.open {
			return m.updateSave(msg)
		}
		if m.find.open {
			return m.updateFind(msg)
		}
		if m.editor.open {
			return m.updateQuery(msg)
		}
		if m.diagram.open {
			return m.updateDiagramKey(s)
		}
		return m.dispatchKey(s)
	default:
		return m, nil
	}
	m.keepBoardVisible()
	m.keepSelectionVisible()
	return m, nil
}

func (m *Model) applyDetailResult(result detailResult) bool {
	if !m.detailOpen || result.generation != m.detailGeneration || result.identity.Ref != m.detailIdentity.Ref {
		return false
	}
	// A new version or length of the page in view keeps its scroll.
	same := m.detailLines != nil && m.detailShownRef == result.identity.Ref && m.detailShownTab == m.detailTab && m.detailShownCheck == result.checkView
	// History read at its end stays there as entries expand or arrive.
	pinned := same && m.detailTab == tabHistory && m.detailScroll >= len(m.detailLines)-m.detailVisible()
	m.detailLoading = false
	m.detailError = result.err
	m.detailLines = result.lines
	// History keeps the cursor on its entry: expanding a group or a new
	// entry shifts the rows, and the newest-first window drops some.
	if same && m.detailTab == tabHistory && m.entryCursor >= 0 && m.entryCursor < len(m.detailIDs) {
		if n := slices.Index(result.ids, m.detailIDs[m.entryCursor]); n >= 0 {
			m.entryCursor = n
		}
	}
	// The Diff keeps the cursor on its line as files expand or the
	// layout changes.
	var place diffPlace
	keep := same && m.detailTab == tabChangeDiff && result.head == m.detailHead && m.detailCurrent()
	if keep {
		place = placeOf(m.detailRows, m.entryCursor)
	}
	m.detailEntries, m.detailTargets, m.detailIDs, m.detailHints, m.detailHooks = result.entries, result.targets, result.ids, result.hints, result.hooks
	m.detailChanges, m.detailCommits = result.changes, result.commits
	m.detailFiles, m.detailHunks = result.files, result.hunks
	m.detailRows, m.detailHead, m.detailDirty = result.rows, result.head, result.dirty
	if notice := m.pullNotice(result); notice != "" {
		m.notice = notice
	}
	m.review.read, m.review.draft, m.review.failed = result.review, result.draft, result.draftErr
	confirmed := m.threadsConfirmed(result)
	m.detailLinks, m.changeFacts = result.links, result.facts
	m.shownCheck, m.detailShownCheck = result.check, result.checkView
	m.detailSteps, m.detailTour, m.detailThreads = result.steps, result.tour, result.threads
	m.detailDiagrams = result.diagrams
	if !keep {
		m.tourStep = -1
	}
	if keep {
		if n := place.find(m.detailRows); n >= 0 {
			m.entryCursor = n
		}
	}
	m.detailTruncated = result.truncated
	m.detailShownRef, m.detailShownTab = result.identity.Ref, m.detailTab
	if !same {
		m.detailScroll = 0
		// History opens on its newest entry, at the bottom, or on the
		// commit the change view returns from.
		if m.detailTab == tabHistory {
			m.entryCursor = max(0, len(m.detailIDs)-1)
			m.detailScroll = len(m.detailLines)
			if n := slices.Index(m.detailIDs, m.changeEntry); m.changeEntry != "" && n >= 0 {
				m.entryCursor = n
			}
			m.changeEntry = ""
		}
		// Conversation opens on the review or thread enter followed.
		if m.detailTab == tabChangeConversation && m.reviewEntry != "" {
			if n := slices.Index(m.detailIDs, m.reviewEntry); n >= 0 {
				m.entryCursor = n
			}
		}
		m.reviewEntry = ""
		if m.detailTab == tabChangeDiff && m.diffTarget != "" {
			m.landDiff(m.diffTarget)
		}
		m.diffTarget = ""
	}
	if pinned {
		m.detailScroll = len(m.detailLines)
	}
	if m.detailTab == tabChangeDiff {
		// Scroll to the cursor before the scroll pulls it in.
		m.keepEntryVisible()
	}
	m.scrollDetail(0)
	if !same || !m.scrollsEntries() {
		m.keepEntryVisible()
	}
	current := m.find.current
	m.findMatches()
	if same && current < len(m.find.lines) {
		m.find.current = current
	}
	return confirmed
}

// Prompts, pickers and menus own their keys, so the keymap's Emacs aliases
// don't reach them; these translate to the keys every input handles. ctrl+j
// and ctrl+k move as in fzf, except in a plain field, where ctrl+k deletes to
// the end.
var emacsInputKeys = map[string]rune{"ctrl+g": tea.KeyEscape, "ctrl+n": tea.KeyDown, "ctrl+p": tea.KeyUp, "ctrl+j": tea.KeyDown, "ctrl+k": tea.KeyUp}

// modalOpen reports an input or prompt that takes every key and the mouse.
func (m Model) modalOpen() bool {
	return m.launcher.open || m.picker.open || m.capture.open || m.longEdit.choice != "" || m.review.prompt || m.editor.open || m.save.open || m.find.open || m.archiveConfirm || m.actionConfirm != nil
}

// plainField reports that keys go to a text field without a list to move
// through. It follows Update's modal order.
func (m Model) plainField() bool {
	switch {
	case m.actionConfirm != nil, m.launcher.open, m.longEdit.choice != "", m.review.prompt:
		return false
	case m.capture.open:
		return !m.capture.choosing
	case m.picker.open:
		return m.picker.inputOnly
	case m.archiveConfirm:
		return false
	}
	return m.save.open || m.find.open
}
