// Package tui adapts immutable engine projections to a viewport-only UI.
package tui

import (
	"context"
	"image/color"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/brettinternet/backlog/internal/changes"
	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/history"
	"github.com/brettinternet/backlog/internal/hooks"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/query"
	"github.com/brettinternet/backlog/internal/stats"
	"github.com/brettinternet/backlog/internal/tour"
)

type Options struct {
	Workspace                  *project.Config
	WorkspaceScope             bool
	Automation                 *project.Config
	HighContrast, NoColor      bool
	Project                    string // display name
	Store                      *engine.Store
	Projector                  *engine.Projector
	Stats                      *engine.StatsWorker
	Changes                    *changes.Tracker // nil when no project reads changes
	Tour                       func(model.Ref, string) (tour.Stored, bool, error)
	Context                    context.Context
	Sources                    []string
	Statuses                   []project.StatusConfig
	Labels                     []string
	Milestones                 []project.Milestone
	Me                         map[string]string // source ID to the caller's assignee value there
	CreateSource, CreateStatus string
	ValidateItem               func(model.Item) error
	ResolveRef                 func(context.Context, string, model.Ref) (model.Ref, error)
	DuplicateTitle             func(ctx context.Context, source, title string) error // engine.DuplicateTitle, run in a command
	NativeBytes                func(context.Context, model.Item) ([]byte, error)
	NativeSource               func(string) bool
	EditorDir                  string
	OpenURL                    func(context.Context, string) error
	Read                       func(context.Context, model.Ref) (model.Item, error)
	History                    func(context.Context, model.Item, []changes.Change, func(context.Context, changes.Change) (changes.Review, error)) history.Result
	HistoryPosition            func(model.Ref) string // changes when the item's event log grows
	Render                     func(string, int) (string, error)
	Views                      []project.SavedView
	Filter                     string // ANDed with every tab's declared query
	View                       string // starting tab; overrides the restored one
	Session                    *Session
	Warning                    string
	TrustWarning               string
	SaveView                   func(project.ViewConfig, bool) (project.SavedView, error)
	Keys                       map[string]string
	GoToItems                  func(context.Context) ([]GoToItem, error)
	// BranchItem is the one item the checkout's branch names, if any; startup
	// opens its detail as go-to does.
	BranchItem func(context.Context) (GoToItem, bool)
	// ResumeReport builds an OSC 7577 sequence for the active view name, or
	// returns "" when program resume reporting is disabled.
	ResumeReport func(view string) string
	Now          func() time.Time
}

type screenRow struct {
	row   engine.Row
	group int
	value string // group value; folds and selection survive live projections
	// header is the display label of a group header row; empty for items.
	header   string
	groupKey string // query group field of a header
	category model.StatusCategory
	count    int // items in a header's group
	ordinal  int // 1-based item position, including folded items
	// guide is a tree row's ancestor connectors, prepared off the update loop.
	guide                      string
	depth, parent              int
	branch, collapsed, context bool
}

type prepared struct {
	rows   []screenRow
	starts []int
	// open holds the header rows of groups that show items, so J and K can
	// skip folded groups without scanning them.
	open            []int
	pending, failed int
	items           int
	widths          widths
	board           bool
}

type snapshotMsg struct {
	snapshot   *engine.Snapshot
	sources    []sourceBadge
	syncing    bool
	refreshing bool
}

type projectionMsg engine.Projection
type changesMsg *changes.State

// forgedMsg is a per-minute forge refresh, which reads the shown pull
// request again.
type forgedMsg struct{}

type foldedMsg struct {
	serial uint64
	data   prepared
	// selected is the anchor's new index, or -1. It applies only while the
	// cursor still sits at from, so moves made during preparation win.
	selected, from int
}

type viewDue uint64

// Immutable fold requests avoid copying a backlog-sized map on Update.
type foldState struct {
	group    string
	previous *foldState
}

type Model struct {
	baseContext              context.Context
	claimExpiry              time.Time
	claimTimerAt             time.Time
	mineClaims               map[engine.ClaimKey]time.Time
	renewTimerAt             time.Time
	renewing                 bool
	width, height            int
	opts                     Options
	theme                    theme
	fg, bg                   color.Color
	query                    string
	shown                    query.Query // parsed query of the displayed rows
	editor                   queryEditor
	queryError, queryWarning string
	highlights               []string
	foldAll                  bool
	ungrouped                bool
	selected, top, view      int
	count                    int
	prefix                   string
	serial                   uint64
	inputSerial              uint64
	groups                   []engine.RowGroup
	folded                   *foldState
	data                     prepared
	loading                  bool
	loads                    [loadKinds]indicator
	held                     *heldFrame
	failure                  string
	sources                  []sourceBadge
	syncing                  bool
	refreshing               bool // a source load is running; only the status bar shows it
	snapshots                <-chan *engine.Snapshot
	snapshot                 *engine.Snapshot
	changes                  *changes.State // linked into each projection
	request                  uint64
	applied, prepared        uint64 // latest projection and preparation shown
	statsRequest             uint64
	statsApplied             uint64
	statsReport              *stats.Report
	statsError               string
	statsLines               []statsLine
	statsCursor              int
	statsScroll              int
	statsFolded              map[string]bool
	statsReturn              *statsReturnFrame
	statsCache               map[statsCacheKey]stats.Report
	statsCacheGen            uint64
	detailOpen               bool
	detailFocus              bool
	detailTab                detailTab
	detailExpanded           bool
	detailPending            bool
	detailLoading            bool
	detailMasked             bool   // the loading placeholder covers the body
	detailSubmitted          uint64 // the last generation sent to the worker
	detailTruncated          bool
	detailFiles, detailHunks []int      // the Diff tab's file and hunk header lines
	detailRows               []diffRow  // what each Diff entry shows
	detailHead               string     // the commit the Diff shows
	detailSteps              []stepSpan // where the Diff shows each tour step
	detailTour               string     // why the change's tour is hidden
	tourStep                 int        // the tour step ]t and [t last went to
	detailDirty              []string   // the Diff's uncommitted files
	diffOrigin, diffCursor   int        // the scroll and cursor before [ or ], which [c and ]c restore
	detailLines              []string   // the last body, kept while the next loads
	detailEntries            []int      // detailLines index of each criterion or relation
	detailTargets            []engine.Relation
	detailChanges            []changes.Change
	detailCommits            []changes.Commit
	detailIDs                []string        // the history entry of each History entry
	detailHints              []string        // the key hint of each History entry
	detailHooks              []bool          // true for failed/timed-out/refused hook.finished History rows
	historyOpen              map[string]bool // expanded History entries of historyRef
	historyRef               model.Ref
	actionSession            string              // the History session row ! opened the actions menu on
	actionHookEvent          string              // the History hook.finished event ID ! opened the actions menu on
	actionChange             *hooks.LinkedChange // the Changes entry ! or enter opened the actions menu on
	detailShownRef           model.Ref
	detailShownTab           detailTab
	detailError              string
	detailScroll             int
	entryCursor              int
	detailGeneration         uint64
	detailIdentity           detailIdentity
	detailWorker             *detailWorker
	views                    []viewState
	restore                  *selection
	splitWidth               int
	save                     savePrompt
	find                     findState
	notice                   string
	picker                   pickerState
	pickerSerial             int
	marks                    *markSet
	visual                   bool
	visualAnchor             int
	lastEdit                 *editAction
	archiveConfirm           bool
	actionConfirm            *engine.ActionChoice
	actionSerial             uint64
	actionCatalogSerial      uint64
	itemChoices              map[string]actionChoicesMsg // by choicesKey, the last fetched
	capture                  captureState
	longEdit                 longEditState
	board                    boardState
	keymap                   []action
	keyError                 error
	keyPrefix                string
	follows                  string // the sequence just run that a following action may replace
	launcher                 launcherState
	launcherSerial           uint64
	goToSession              uint64
	// input is set by the first key or mouse event, after which the branch
	// item no longer opens.
	input      bool
	goToWorker *goToWorker
	// detached is an item detail shows outside the list: a go-to result, a
	// followed relation, or an item focused detail held when it left the view.
	// heldPlace says where a held item was: 1 where the list selection is now,
	// -1 after the last row, 0 nowhere.
	detached      *engine.Row
	heldPlace     int
	detailHistory []detailStop // items followed from, oldest first
	catalog       *engine.Catalog
	// pullShown is the pull request item last opened in its change view.
	pullShown model.Ref
	mouse     mouseState
	// change is the linked change or commit the change view shows, opened
	// from changeTab of changeRef: the Changes entry at changeCursor, or the
	// History entry changeEntry, found by ID as History rows shift.
	// changeParent is the change view a Commits entry at parentCursor opened
	// change from.
	change       *changes.Change
	changeRef    model.Ref
	changeTab    detailTab
	changeCursor int
	changeEntry  string
	changeParent *changes.Change
	parentCursor int
	reviewer     reviewer
	review       reviewState
	detailLinks  []string        // where enter goes from each change Overview entry
	changeFacts  *changes.Change // the change view's change as last read, for the verdict strip
	checksOpen   bool            // the change Overview shows passing and skipped checks
	// check is the check the check view shows, one level under the change
	// Overview entry at checkCursor; shownCheck is it as last read, with its
	// detail, which yl copies and {check.*} names.
	check            *changes.Check
	checkCursor      int
	shownCheck       *changes.Check
	detailShownCheck string // the check view the page in view shows, else ""
	reviewEntry      string // the Conversation entry to select when it arrives
	// threadsToggled are the Diff's review threads shown or folded against
	// their default; resolvedOpen shows Conversation's resolved threads.
	threadsToggled map[string]bool
	resolvedOpen   bool
	threadWrites   map[string]threadWrite // x's resolve or unresolve writes by thread ID
	detailThreads  []int                  // the Diff's entry of each unresolved review thread
	detailDiagrams []diagramCaption       // the diagram captions of the body in view
	diagram        diagramView            // the diagram opened full screen from detail
	diagrams       map[diagramKey]diagramMsg
	diffTarget     string   // the link the Diff opens at when it arrives
	changeReturn   *tabStop // the entry backspace returns to from a Diff opened at a link
	reportedView   string   // view name last queued for OSC 7577
	resumeBusy     bool     // an OSC 7577 write is in flight; coalesces rapid tab switches in order
	resumeDirty    bool     // a newer view or terminal regain needs reporting after the in-flight write
	userQuit       bool     // true only when the user explicitly quit via key/action
}

// tabStop is an entry of a change view tab.
type tabStop struct {
	tab    detailTab
	cursor int
}

// Next is a ranked list, so it is never grouped. Board hides drafts, which are
// never ready to work; fb toggles them.
var viewNames = []string{"Next", "Active", "Mine", "Open", "Board"}

// BuiltinViews names the tabs every TUI has, before saved views.
func BuiltinViews() []string { return slices.Clone(viewNames) }

var viewQueries = []string{"is:ready sort:next", "category:active group:status", "assignee:me is:open group:status", "is:open group:status", "is:open " + hideDrafts + " group:status"}

// hideDrafts excludes drafts: items in a backlog-category status (design.md D29).
const hideDrafts = "-category:backlog"

func New(opts Options) Model {
	if opts.Context == nil {
		opts.Context = context.Background()
	}
	model := Model{baseContext: opts.Context, width: 80, height: 24, opts: opts, folded: nil, loading: opts.Store != nil, query: viewQueries[0], marks: newMarkSet()}
	model.theme = newTheme(opts.NoColor, opts.HighContrast, nil, nil)
	if opts.Read != nil {
		render := renderMarkdown
		if custom := opts.Render; custom != nil {
			render = func(body string, width int, _ string) (string, error) { return custom(body, width) }
		}
		model.detailWorker = newDetailWorker(opts.Context, opts.Read, render)
		model.detailWorker.history, model.detailWorker.position = opts.History, opts.HistoryPosition
		model.detailWorker.evidence = deriveEvidence(opts.Workspace)
		if tracker := opts.Changes; tracker != nil {
			model.detailWorker.changeDetail, model.detailWorker.changeReview, model.detailWorker.enrich = tracker.Detail, tracker.Review, tracker.Enrich
			model.detailWorker.changeDraft, model.detailWorker.changeCheck = tracker.Draft, tracker.Check
		}
		model.detailWorker.tour = opts.Tour
	}
	if opts.Changes != nil {
		model.reviewer = opts.Changes
	}
	model.initViews()
	model.reportedView = model.activeViewName()
	model.shown, _ = query.Parse(model.query, query.Options{})
	model.notice = opts.Warning
	var configured []project.ActionConfig
	if opts.Automation != nil {
		configured = opts.Automation.Actions
	}
	model.keymap, model.keyError = buildKeymap(opts.Keys, configured...)
	if opts.GoToItems != nil {
		model.goToWorker = newGoToWorker(opts.Context, opts.GoToItems)
	}
	return model
}

// Bind subscribes before the program starts. The caller owns unsubscribe and
// closes the engine after Run, never on Bubble Tea's update loop.
func (m *Model) Bind(ch <-chan *engine.Snapshot) { m.snapshots = ch }

func (m Model) Init() tea.Cmd {
	var commands []tea.Cmd
	if m.opts.ResumeReport != nil {
		commands = append(commands, func() tea.Msg { return resumeInitMsg{} })
	}
	commands = append(commands, m.claimPoll())
	if !m.opts.NoColor {
		// Neutral shades are mixed from the terminal's own colors once known.
		commands = append(commands, tea.RequestBackgroundColor, tea.RequestForegroundColor)
	}
	if m.opts.Store != nil {
		commands = append(commands, m.waitSnapshot(), m.waitProjection())
	}
	if m.opts.Stats != nil {
		commands = append(commands, m.waitStats())
	}
	if m.goToWorker != nil {
		commands = append(commands, m.waitGoTo())
	}
	if load := m.opts.BranchItem; load != nil {
		ctx := m.opts.Context
		commands = append(commands, func() tea.Msg {
			if item, ok := load(ctx); ok {
				return branchItemMsg(item)
			}
			return nil
		})
	}
	if m.opts.Changes != nil {
		commands = append(commands, m.waitChanges())
	}
	if m.detailWorker != nil {
		m.detailWorker.start()
		commands = append(commands, m.waitDetail())
	}
	return tea.Batch(commands...)
}

func (m Model) waitSnapshot() tea.Cmd {
	return func() tea.Msg {
		select {
		case <-m.opts.Context.Done():
			return nil
		case s := <-m.snapshots:
			sources := make([]sourceBadge, 0, len(m.opts.Sources))
			syncing, refreshing := false, false
			for _, id := range m.opts.Sources {
				status := s.Source(id)
				refreshing = refreshing || status.Loading
				badge := sourceBadge{id: id, state: "synced"}
				switch {
				case status.Error != "":
					badge.state, badge.err = "error", status.Error
				case status.Coverage == "unknown" || status.Initial || status.SprintsPending:
					badge.state = "syncing"
					syncing = true
				case status.Coverage != "complete":
					badge.state = "partial"
				}
				sources = append(sources, badge)
			}
			return snapshotMsg{s, sources, syncing, refreshing}
		}
	}
}

func (m Model) waitChanges() tea.Cmd {
	return func() tea.Msg {
		select {
		case <-m.opts.Context.Done():
			return nil
		case <-m.opts.Changes.Updates():
			return changesMsg(m.opts.Changes.Latest())
		case <-m.opts.Changes.Forged():
			return forgedMsg{}
		}
	}
}

func (m Model) waitProjection() tea.Cmd {
	return func() tea.Msg {
		select {
		case <-m.opts.Context.Done():
			return nil
		case p := <-m.opts.Projector.Results():
			return projectionMsg(p)
		}
	}
}

func (m Model) waitDetail() tea.Cmd {
	if m.detailWorker == nil {
		return nil
	}
	worker := m.detailWorker
	return func() tea.Msg {
		select {
		case <-worker.ctx.Done():
			return nil
		case result := <-worker.results:
			return detailResultMsg(result)
		}
	}
}

// isMe reports whether assignee is the caller's identity in source.
func (m Model) isMe(source, assignee string) bool {
	me := m.opts.Me[source]
	return me != "" && assignee == me
}

func (m Model) selectedRow() (engine.Row, bool) {
	if m.isStats() {
		return engine.Row{}, false
	}
	if m.detached != nil && m.detailOpen {
		return *m.detached, true
	}
	if m.selected < 0 || m.selected >= len(m.data.rows) {
		return engine.Row{}, false
	}
	row := m.data.rows[m.selected]
	return row.row, row.header == ""
}

func (m Model) detailWidth() int {
	if m.width >= 120 {
		listWidth := m.listWidth()
		return max(1, m.width-listWidth-1)
	}
	return max(1, m.width)
}

// retheme rebuilds the palette once the terminal reports its colors. Rendered
// detail lines embed theme colors, so an open detail is prepared again.
func (m *Model) retheme() tea.Cmd {
	previous := m.theme.key()
	m.theme = newTheme(m.opts.NoColor, m.opts.HighContrast, m.fg, m.bg)
	if m.theme.key() == previous {
		return nil
	}
	m.rerenderStats()
	diagram := m.loadDiagram()
	if m.detailOpen {
		return tea.Batch(diagram, m.scheduleDetail())
	}
	return diagram
}

// keepSelectionVisible scrolls the list viewport to the cursor.
func (m *Model) keepSelectionVisible() {
	page := m.page()
	if m.selected < m.top {
		m.top = m.selected
	}
	if m.selected >= m.top+page {
		m.top = m.selected - page + 1
	}
	m.top = max(0, min(m.top, max(0, len(m.data.rows)-page)))
}

type (
	resumeInitMsg struct{}
	resumeSentMsg struct{}
)

// UserQuit reports whether the program exited from an explicit user quit key
// rather than an external signal or terminal loss.
func (m Model) UserQuit() bool { return m.userQuit }

func (m Model) quit() (tea.Model, tea.Cmd) {
	m.userQuit = true
	return m, tea.Quit
}

func (m Model) activeViewName() string {
	if m.view < 0 || m.view >= len(m.views) {
		return ""
	}
	return m.views[m.view].Base.Name
}

func (m *Model) queueResumeReport() tea.Cmd {
	if m.opts.ResumeReport == nil || m.userQuit {
		return nil
	}
	if m.resumeBusy {
		m.resumeDirty = true
		return nil
	}
	m.resumeBusy = true
	m.resumeDirty = false
	seq := m.opts.ResumeReport(m.activeViewName())
	if seq == "" {
		return func() tea.Msg { return resumeSentMsg{} }
	}
	return tea.Sequence(tea.Raw(seq), func() tea.Msg { return resumeSentMsg{} })
}

// screenOffset is the visible row H, M or L selects. A count N selects the Nth
// row from the top (H) or bottom (L), as in Vim.
func screenOffset(key string, visible, n int) int {
	visible = max(1, visible)
	switch key {
	case "H":
		return min(n, visible) - 1
	case "L":
		return max(0, visible-n)
	}
	return (visible - 1) / 2
}
