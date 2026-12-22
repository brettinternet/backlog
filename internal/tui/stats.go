package tui

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/brettinternet/backlog/internal/changes"
	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/stats"
	"github.com/brettinternet/backlog/internal/textutil"
	"github.com/charmbracelet/x/ansi"
)

const statsWideThreshold = 100

var statsWindows = []string{"7d", "4w", "12w", "26w", "1y"}

type statsCacheKey struct {
	generation uint64
	changes    *changes.State
	project    string
	query      string
	since      string
}

type statsResultMsg engine.StatsResult

func (m Model) isStats() bool { return m.views[m.view].Config.Layout == "stats" }

func (m Model) statsSince() string {
	if s := strings.TrimSpace(m.views[m.view].Config.Since); s != "" {
		return s
	}
	return stats.DefaultSince
}

func nextStatsWindow(cur string) string {
	for i, w := range statsWindows {
		if w == cur {
			return statsWindows[(i+1)%len(statsWindows)]
		}
	}
	return statsWindows[0]
}

func (m *Model) syncStatsDemand() {
	if m.opts.Changes == nil {
		return
	}
	if !m.isStats() {
		m.opts.Changes.SetStatsWindow(time.Time{})
		return
	}
	win, err := engine.ParseStatsWindow(m.statsSince(), time.Now())
	if err != nil {
		return
	}
	m.opts.Changes.SetStatsWindow(win.Since)
}

func (m *Model) cycleStatsWindow() {
	m.views = slices.Clone(m.views)
	v := &m.views[m.view].Config
	v.Since = nextStatsWindow(m.statsSince())
	m.statsScroll = 0
	m.syncStatsDemand()
	m.requestStats()
}

func (m Model) statsPending() bool {
	return m.isStats() && m.statsError == "" && (m.statsApplied != m.statsRequest || m.statsReport == nil && m.syncing)
}

func (m *Model) requestStats() {
	m.syncStatsDemand()
	if !m.isStats() || m.snapshot == nil || m.opts.Stats == nil {
		return
	}
	qText := m.query
	if m.editor.open {
		qText = m.editor.text
	}
	scope := ""
	if m.hasWorkspace() {
		scope = m.scopeProject()
	}
	since := m.statsSince()
	key := statsCacheKey{
		generation: m.snapshot.Generation,
		changes:    m.changes,
		project:    scope,
		query:      qText,
		since:      since,
	}
	if m.statsCache != nil {
		if cached, ok := m.statsCache[key]; ok {
			report := cached
			m.statsRequest++
			m.statsApplied = m.statsRequest
			m.statsReport = &report
			m.statsError = ""
			m.statsLines = renderStatsReport(report, m.width, m.theme)
			m.clampStatsScroll()
			return
		}
	}
	m.statsRequest = m.opts.Stats.Request(m.snapshot, engine.StatsQuery{
		Project: scope,
		Query:   qText,
		Since:   since,
		Changes: m.changes,
	})
}

func (m Model) waitStats() tea.Cmd {
	if m.opts.Stats == nil {
		return nil
	}
	worker := m.opts.Stats
	return func() tea.Msg {
		select {
		case <-m.opts.Context.Done():
			return nil
		case res := <-worker.Results():
			return statsResultMsg(res)
		}
	}
}

func (m *Model) receiveStats(msg statsResultMsg) {
	if msg.Request != m.statsRequest {
		return
	}
	m.statsApplied = msg.Request
	if msg.Error != nil {
		m.statsError = textutil.Line(msg.Error.Error())
		m.statsReport = nil
		m.statsLines = nil
		m.statsScroll = 0
		return
	}
	m.statsError = ""
	report := msg.Report
	m.statsReport = &report
	if m.statsCache == nil || m.statsCacheGen != msg.Generation {
		m.statsCache = map[statsCacheKey]stats.Report{}
		m.statsCacheGen = msg.Generation
	}
	scope := ""
	if m.hasWorkspace() {
		scope = m.scopeProject()
	}
	loadingFlow := report.Flow.Status == stats.StatusPartial && report.Flow.Reason == engine.StatsTimelineLoadingReason
	loadingProof := report.Flow.Proof != nil && report.Flow.Proof.Proved.Status == stats.StatusPartial && report.Flow.Proof.Proved.Reason == engine.StatsProofLoadingReason
	loadingActivity := report.Activity.Status == stats.StatusPartial && report.Activity.Reason == engine.StatsActivityLoadingReason
	if !loadingFlow && !loadingProof && !loadingActivity {
		m.statsCache[statsCacheKey{
			generation: msg.Generation,
			changes:    m.changes,
			project:    scope,
			query:      msg.Query,
			since:      msg.Since,
		}] = report
	}
	m.statsLines = renderStatsReport(report, m.width, m.theme)
	m.clampStatsScroll()
}

func (m *Model) rerenderStats() {
	if m.statsReport == nil {
		return
	}
	m.statsLines = renderStatsReport(*m.statsReport, m.width, m.theme)
	m.clampStatsScroll()
}

func (m *Model) clampStatsScroll() {
	maxScroll := max(0, len(m.statsLines)-m.bodyRows())
	m.statsScroll = max(0, min(m.statsScroll, maxScroll))
}

func (m *Model) scrollStats(delta int) {
	maxScroll := max(0, len(m.statsLines)-m.bodyRows())
	m.statsScroll = max(0, min(m.statsScroll+delta, maxScroll))
}

// statsPane returns the viewport slice of pre-rendered stats lines.
// Cost is O(rows) per frame regardless of backlog size (design.md D14).
func (m Model) statsPane(width, rows int) []string {
	out := make([]string, rows)
	if rows == 0 {
		return out
	}
	t := m.theme
	switch {
	case m.statsError != "":
		for i := range out {
			out[i] = blank(width)
		}
		out[rows/2] = center(t.red.render("! "+m.statsError), width)
		return out
	case m.statsReport == nil && m.loads[listLoad].shown:
		for i := range out {
			out[i] = blank(width)
		}
		out[rows/2] = center(t.muted.render("Loading…"), width)
		return out
	case m.statsReport == nil:
		for i := range out {
			out[i] = blank(width)
		}
		return out
	}
	for i := range out {
		if idx := m.statsScroll + i; idx < len(m.statsLines) {
			out[i] = fit(m.statsLines[idx], width)
		} else {
			out[i] = blank(width)
		}
	}
	return out
}

// renderStatsReport formats a stats.Report into terminal lines matching
// docs/stats.md "Layout". At width >= 100 charts sit beside their figures;
// narrower, they stack.
func renderStatsReport(report stats.Report, width int, t theme) []string {
	if width < 20 {
		width = 20
	}
	wide := width >= statsWideThreshold
	var lines []string
	appendPanel := func(panelLines []string) {
		if len(panelLines) == 0 {
			return
		}
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, panelLines...)
	}

	appendPanel(renderFlowPanel(report.Window, report.Flow, width, wide, t))
	appendPanel(renderReviewsPanel(report.Window, report.Reviews, width, wide, t))
	appendPanel(renderActivityPanel(report.Window, report.Activity, width, wide, t))
	appendPanel(renderAgentsPanel(report.Agents, width, wide, t))
	return lines
}

func panelHeaderLine(name, subtitle, status, reason, summary string, width int, t theme) string {
	left := t.bold.render(textutil.Line(name))
	if subtitle != "" {
		left += t.muted.render(" · ") + textutil.Line(subtitle)
	}
	var right string
	switch status {
	case stats.StatusOK, "":
		if summary != "" {
			right = t.muted.render(textutil.Line(summary))
		}
	case stats.StatusUnavailable:
		label := stats.StatusUnavailable
		if reason != "" {
			label += " · " + textutil.Line(reason)
		}
		right = t.muted.render(label)
	default:
		// partial or stale
		label := textutil.Line(status)
		if reason != "" {
			label += " · " + textutil.Line(reason)
		}
		right = t.yellow.render(label)
	}
	inner := max(1, width-2)
	if right == "" {
		return fit(" "+left, width)
	}
	rw := ansi.StringWidth(right)
	lw := ansi.StringWidth(left)
	if lw+2+rw <= inner {
		return fit(" "+left+strings.Repeat(" ", inner-lw-rw)+right+" ", width)
	}
	// Narrow width: truncate left first so status/reason stays visible.
	availLeft := max(8, inner-rw-2)
	if lw > availLeft {
		left = ansi.Truncate(left, availLeft, "…")
		lw = ansi.StringWidth(left)
	}
	if lw+2+rw > inner {
		right = ansi.Truncate(right, max(1, inner-lw-2), "…")
		rw = ansi.StringWidth(right)
	}
	return fit(" "+left+strings.Repeat(" ", max(1, inner-lw-rw))+right+" ", width)
}

func renderFlowPanel(w stats.Window, f stats.FlowPanel, width int, wide bool, t theme) []string {
	summary := ""
	if f.Open != nil {
		summary = formatInt(f.Open.Count) + " open"
		if len(f.Closed) > 0 {
			closedTotal := sumInts(f.Closed)
			summary += " · " + formatInt(closedTotal) + " closed"
			if f.Previous != nil {
				if d := formatDelta(int64(closedTotal), int64(f.Previous.Closed)); d != "" {
					summary += " " + d
				}
			}
		}
	}
	header := panelHeaderLine("Flow", f.Query, f.Status, f.Reason, summary, width, t)
	if f.Status == stats.StatusUnavailable {
		return []string{header}
	}
	lines := []string{header}

	// Top section: Open by status (left) + Created/Closed buckets (right).
	var openLines []string
	if f.Open != nil {
		openLines = renderOpenByStatus(f.Open.ByStatus, t)
	}
	bucketLines := renderFlowBuckets(w, f.Created, f.Closed, f.Canceled, t)
	if len(openLines) > 0 || len(bucketLines) > 0 {
		lines = append(lines, "")
		lines = append(lines, combineSections(openLines, bucketLines, width, wide)...)
	}

	// Middle section: Durations/forecast (left) + Time in status (right).
	metricsLines := renderFlowMetrics(f, t)
	inStatusLines := renderTimeInStatus(f.InStatus, wide, t)
	if len(metricsLines) > 0 || len(inStatusLines) > 0 {
		lines = append(lines, "")
		lines = append(lines, combineSections(metricsLines, inStatusLines, width, wide)...)
	}

	// Workload breakdown: readiness bar, priority mix, closed type/label mix.
	if mixLines := renderFlowWorkloadMix(f, width, wide, t); len(mixLines) > 0 {
		lines = append(lines, "")
		lines = append(lines, mixLines...)
	}

	// Assignees table (hidden when all unassigned or filtered to one assignee).
	if assigneeLines := renderFlowAssignees(f, t); len(assigneeLines) > 0 {
		lines = append(lines, "")
		lines = append(lines, assigneeLines...)
	}
	return lines
}

func renderOpenByStatus(statuses []stats.StatusCount, t theme) []string {
	if len(statuses) == 0 {
		return []string{"   " + t.muted.render("Open") + "  " + t.muted.render("0")}
	}
	maxName := len("Open")
	maxCount := 0
	maxNumWidth := 1
	for _, s := range statuses {
		if w := ansi.StringWidth(textutil.Line(s.Name)); w > maxName {
			maxName = w
		}
		if s.Count > maxCount {
			maxCount = s.Count
		}
		if w := len(formatInt(s.Count)); w > maxNumWidth {
			maxNumWidth = w
		}
	}
	maxName = min(maxName, 18)
	const barWidth = 10
	out := make([]string, 0, len(statuses)+1)
	out = append(out, "   "+t.muted.render("Open"))
	for _, s := range statuses {
		name := cell(s.Name, maxName)
		num := padLeft(formatInt(s.Count), maxNumWidth)
		bar := renderBar(s.Count, maxCount, barWidth, t.accent)
		row := "   " + name + "  " + num
		if bar != "" {
			row += "  " + bar
		}
		out = append(out, row)
	}
	return out
}

func renderFlowBuckets(w stats.Window, created, closed, canceled []int, t theme) []string {
	if len(w.Buckets) == 0 || (len(created) == 0 && len(closed) == 0) {
		return nil
	}
	hasClosed := len(closed) > 0
	maxVal := max(maxInts(created), maxInts(closed))
	numWidth := max(2, len(formatInt(maxVal)))
	const barWidth = 12
	colWidth := barWidth + 2 + numWidth

	dateHeader := bucketDateHeader(w.Bucket)
	head := "   " + cell(dateHeader, 10) + t.muted.render(cell("Created", colWidth))
	if hasClosed {
		head += "   " + t.muted.render("Closed")
	}
	out := make([]string, 0, len(w.Buckets)+2)
	out = append(out, t.muted.render("   "+cell(dateHeader, 10))+strings.TrimPrefix(head, "   "+cell(dateHeader, 10)))

	for i, b := range w.Buckets {
		c := sliceAt(created, i)
		cBar := padBar(renderBar(c, maxVal, barWidth, t.accent), barWidth)
		row := "   " + cell(formatBucketDate(b), 10) + cBar + "  " + padLeft(formatInt(c), numWidth)
		if hasClosed {
			cl := sliceAt(closed, i)
			clBar := padBar(renderBar(cl, maxVal, barWidth, t.green), barWidth)
			row += "   " + clBar + "  " + padLeft(formatInt(cl), numWidth)
		}
		out = append(out, row)
	}
	if hasClosed {
		totalCreated := sumInts(created)
		totalClosed := sumInts(closed)
		net := totalCreated - totalClosed
		netStr := "0"
		if net > 0 {
			netStr = "+" + formatInt(net)
		} else if net < 0 {
			netStr = "-" + formatInt(-net)
		}
		summary := "+" + formatInt(totalCreated) + " / -" + formatInt(totalClosed) + " · net " + netStr
		if totalCanceled := sumInts(canceled); totalCanceled > 0 {
			summary += " · " + formatInt(totalCanceled) + " canceled"
		}
		out = append(out, "   "+t.muted.render(cell("Total", 10))+summary)
	}
	return out
}

func renderFlowMetrics(f stats.FlowPanel, t theme) []string {
	const labelW = 14
	var out []string
	if f.Open != nil {
		out = append(out, "   "+t.muted.render(cell("Age of open", labelW))+formatDistLine(f.Open.Age, true, t))
	}
	if f.Lead != nil {
		var prevP50 *int64
		if f.Previous != nil {
			prevP50 = f.Previous.LeadP50
		}
		out = append(out, "   "+t.muted.render(cell("Lead time", labelW))+formatDistLineWithDelta(*f.Lead, false, prevP50, t))
	}
	if f.Cycle != nil {
		var prevP50 *int64
		if f.Previous != nil {
			prevP50 = f.Previous.CycleP50
		}
		out = append(out, "   "+t.muted.render(cell("Cycle time", labelW))+formatDistLineWithDelta(*f.Cycle, false, prevP50, t))
	}
	if f.PastP85 != nil {
		out = append(out, "   "+t.muted.render(cell("Past p85", labelW))+formatInt(*f.PastP85)+" active")
	}
	if f.Forecast != nil {
		out = append(out, "   "+t.muted.render(cell("Clears in", labelW))+formatForecast(*f.Forecast))
	}
	if f.Reopened != nil && f.Reopened.Count > 0 {
		val := formatInt(f.Reopened.Count)
		if f.Reopened.Of > 0 {
			pct := float64(f.Reopened.Count) * 100 / float64(f.Reopened.Of)
			val = fmt.Sprintf("%s of %s (%.0f%%)", formatInt(f.Reopened.Count), formatInt(f.Reopened.Of), pct)
		}
		out = append(out, "   "+t.muted.render(cell("Reopened", labelW))+val)
	}
	if f.Proof != nil {
		out = append(out, "   "+t.muted.render(cell("Proof", labelW))+formatFlowProof(*f.Proof, t))
	}
	if len(f.OpenSeries) > 0 {
		out = append(out, "   "+t.muted.render(cell("Open trend", labelW))+formatTrendLine(f.OpenSeries, t.accent, t.muted))
	}
	if len(f.ActiveSeries) > 0 {
		out = append(out, "   "+t.muted.render(cell("WIP trend", labelW))+formatTrendLine(f.ActiveSeries, t.green, t.muted))
	}
	return out
}

func renderFlowWorkloadMix(f stats.FlowPanel, width int, wide bool, t theme) []string {
	labelW := 14
	barW := 13
	barGap := "   "
	if !wide {
		labelW = 11
		barW = 10
		barGap = "  "
	}
	clampLine := func(line string) string {
		if ansi.StringWidth(line) > width {
			return ansi.Truncate(line, width, "…")
		}
		return line
	}
	var out []string
	appendParts := func(label, prefix string, parts []string) {
		head := "   " + t.muted.render(cell(label, labelW)) + prefix
		contIndent := "   " + strings.Repeat(" ", labelW)
		cur := head
		for i, part := range parts {
			sep := " · "
			if i == 0 {
				sep = ""
			}
			cand := cur + sep + part
			if i > 0 && ansi.StringWidth(cand) > width {
				out = append(out, clampLine(cur))
				cur = contIndent + part
			} else {
				cur = cand
			}
		}
		out = append(out, clampLine(cur))
	}
	if f.Open != nil && f.Open.Readiness != nil {
		rd := *f.Open.Readiness
		total := rd.Ready + rd.Active + rd.Blocked + rd.HumanGated + rd.Waiting + rd.Unknown
		if total > 0 {
			bar := renderReadinessBar(rd, barW, t)
			var parts []string
			if rd.Ready > 0 {
				parts = append(parts, formatInt(rd.Ready)+" ready")
			}
			if rd.Active > 0 {
				parts = append(parts, formatInt(rd.Active)+" active")
			}
			if rd.Blocked > 0 {
				parts = append(parts, formatInt(rd.Blocked)+" blocked")
			}
			if rd.HumanGated > 0 {
				parts = append(parts, formatInt(rd.HumanGated)+" human")
			}
			if rd.Waiting > 0 {
				parts = append(parts, formatInt(rd.Waiting)+" waiting")
			}
			if rd.Unknown > 0 {
				parts = append(parts, formatInt(rd.Unknown)+" unknown")
			}
			if rd.Overdue > 0 {
				parts = append(parts, t.red.render(formatInt(rd.Overdue)+" overdue"))
			}
			appendParts("Readiness", bar+barGap, parts)
		}
	}
	if f.Open != nil && len(f.Open.ByPriority) > 0 {
		parts := make([]string, 0, len(f.Open.ByPriority))
		for _, p := range f.Open.ByPriority {
			name := p.Priority
			if name == "medium" {
				name = "med"
			}
			parts = append(parts, formatInt(p.Count)+" "+name)
		}
		appendParts("Priority", "", parts)
	}
	if len(f.ClosedByType) > 0 {
		parts := make([]string, 0, len(f.ClosedByType))
		for _, tc := range f.ClosedByType {
			parts = append(parts, formatInt(tc.Count)+" "+textutil.Line(tc.Type))
		}
		appendParts("Closed mix", "", parts)
	}
	if len(f.ClosedByLabel) > 0 {
		parts := make([]string, 0, len(f.ClosedByLabel))
		for _, lc := range f.ClosedByLabel {
			parts = append(parts, formatInt(lc.Count)+" "+textutil.Line(lc.Label))
		}
		appendParts("Top labels", "", parts)
	}
	return out
}

// renderReadinessBar draws a proportional single-line glyph bar using distinct
// block characters so color is never the only signal:
// █ ready, ▓ active, ▒ blocked/human, ░ waiting/unknown.
func renderReadinessBar(rd stats.FlowReadiness, barWidth int, t theme) string {
	counts := [4]int{
		rd.Ready,
		rd.Active,
		rd.Blocked + rd.HumanGated,
		rd.Waiting + rd.Unknown,
	}
	total := counts[0] + counts[1] + counts[2] + counts[3]
	if total <= 0 || barWidth <= 0 {
		return ""
	}
	glyphs := [4]string{"█", "▓", "▒", "░"}
	styles := [4]paint{t.green, t.accent, t.red, t.muted}

	var cells [4]int
	var rem [4]float64
	used := 0
	for i, c := range counts {
		if c == 0 {
			continue
		}
		exact := float64(c) * float64(barWidth) / float64(total)
		n := int(math.Floor(exact))
		if n < 1 {
			n = 1
		}
		cells[i] = n
		rem[i] = exact - float64(n)
		used += n
	}
	for used < barWidth {
		best := -1
		for i, c := range counts {
			if c == 0 {
				continue
			}
			if best < 0 || rem[i] > rem[best] {
				best = i
			}
		}
		if best < 0 {
			break
		}
		cells[best]++
		rem[best]--
		used++
	}
	for used > barWidth {
		best := -1
		for i := range counts {
			if cells[i] <= 1 {
				continue
			}
			if best < 0 || rem[i] < rem[best] {
				best = i
			}
		}
		if best < 0 {
			break
		}
		cells[best]--
		rem[best]++
		used--
	}

	var b strings.Builder
	for i, n := range cells {
		if n > 0 {
			b.WriteString(styles[i].render(strings.Repeat(glyphs[i], n)))
		}
	}
	return b.String()
}

func renderFlowAssignees(f stats.FlowPanel, t theme) []string {
	if len(f.Assignees) == 0 || stats.HasSingleAssigneeFilter(f.Query) {
		return nil
	}
	hasAssigned := false
	for _, a := range f.Assignees {
		if !a.Unassigned {
			hasAssigned = true
			break
		}
	}
	if !hasAssigned {
		return nil
	}
	const nameW = 16
	out := make([]string, 0, len(f.Assignees)+1)
	out = append(out, "   "+t.muted.render(
		cell("Assignee", nameW)+"  "+
			padLeft("Open", 4)+"  "+
			padLeft("Active", 6)+"  "+
			padLeft("Blocked", 7)+"  "+
			padLeft("Closed", 6)+"  "+
			padLeft("Cycle", 5),
	))
	for _, a := range f.Assignees {
		var name string
		if a.Unassigned {
			name = t.muted.render(cell("unassigned", nameW))
		} else {
			name = formatPersonLabel(cmp.Or(a.Name, a.Assignee), a.Me, false, nameW, t)
		}
		cyc := "—"
		if a.Cycle != nil {
			cyc = stats.FormatDuration(*a.Cycle)
		}
		out = append(out, "   "+name+"  "+
			padLeft(formatInt(a.Open), 4)+"  "+
			padLeft(formatInt(a.Active), 6)+"  "+
			padLeft(formatInt(a.Blocked), 7)+"  "+
			padLeft(formatInt(a.Closed), 6)+"  "+
			padLeft(cyc, 5))
	}
	return out
}

func renderTimeInStatus(list []stats.StatusDist, wide bool, t theme) []string {
	if len(list) == 0 {
		return nil
	}
	maxName := len("Time in status")
	var maxP85 int64
	hasRange := false
	for _, s := range list {
		if w := ansi.StringWidth(textutil.Line(s.Name)); w > maxName {
			maxName = w
		}
		if wide {
			if s.P85 != nil {
				hasRange = true
				if *s.P85 > maxP85 {
					maxP85 = *s.P85
				}
			}
			if s.P50 != nil {
				hasRange = true
				if *s.P50 > maxP85 {
					maxP85 = *s.P50
				}
			}
		}
	}
	maxName = min(maxName, 18)
	out := make([]string, 0, len(list)+1)
	out = append(out, "   "+t.muted.render(cell("Time in status", maxName)+"  "+padLeft("p50", 5)+"  "+padLeft("p85", 5)))
	for _, s := range list {
		p50, p85 := "—", "—"
		if s.P50 != nil {
			p50 = stats.FormatDuration(*s.P50)
		}
		if s.P85 != nil {
			p85 = stats.FormatDuration(*s.P85)
		}
		row := "   " + cell(s.Name, maxName) + "  " + padLeft(p50, 5) + "  " + padLeft(p85, 5)
		if wide && hasRange {
			if bar := renderWhiskerBar(s.P50, s.P85, maxP85, t); bar != "" {
				row += "   " + bar
			}
		}
		out = append(out, row)
	}
	return out
}

func renderReviewsPanel(w stats.Window, r stats.ReviewsPanel, width int, wide bool, t theme) []string {
	if r.Status == stats.StatusUnavailable || len(r.Forges) == 0 {
		return []string{panelHeaderLine("Reviews", "", r.Status, r.Reason, "", width, t)}
	}
	var lines []string
	for i, forge := range r.Forges {
		if i > 0 {
			lines = append(lines, "")
		}
		status := forge.Status
		reason := forge.Reason
		if status == "" {
			status = r.Status
			reason = r.Reason
		}
		summary := ""
		if status == stats.StatusOK || status == "" {
			mergedTotal := sumInts(forge.Merged)
			summary = formatInt(mergedTotal) + " merged"
			if forge.Previous != nil {
				if d := formatDelta(int64(mergedTotal), int64(forge.Previous.Merged)); d != "" {
					summary += " " + d
				}
			}
			if forge.Bot != nil && forge.Bot.Merged > 0 {
				summary += " (" + formatInt(forge.Bot.Merged) + " bot)"
			}
		}
		lines = append(lines, panelHeaderLine("Reviews", forge.Name, status, reason, summary, width, t))
		if status == stats.StatusUnavailable {
			continue
		}

		bucketLines := renderReviewBuckets(w, forge, t)
		metricLines := renderReviewMetrics(forge, t)
		if len(bucketLines) > 0 || len(metricLines) > 0 {
			lines = append(lines, "")
			lines = append(lines, combineSections(bucketLines, metricLines, width, wide)...)
		}
		if tbl := renderReviewerTable(forge.Reviewers, width, t); len(tbl) > 0 {
			lines = append(lines, "")
			lines = append(lines, tbl...)
		}
		if tbl := renderAuthorTable(forge.Authors, wide, t); len(tbl) > 0 {
			lines = append(lines, "")
			lines = append(lines, tbl...)
		}
	}
	return lines
}

func renderReviewBuckets(w stats.Window, forge stats.ForgeStats, t theme) []string {
	if len(w.Buckets) == 0 {
		return nil
	}
	maxVal := max(maxInts(forge.Opened), maxInts(forge.Merged))
	numWidth := max(2, len(formatInt(maxVal)))
	const barWidth = 10
	colWidth := barWidth + 2 + numWidth
	dateHeader := bucketDateHeader(w.Bucket)
	out := make([]string, 0, len(w.Buckets)+1)
	out = append(out, "   "+t.muted.render(cell(dateHeader, 10)+cell("Opened", colWidth)+"   Merged"))
	for i, b := range w.Buckets {
		op := sliceAt(forge.Opened, i)
		mg := sliceAt(forge.Merged, i)
		opBar := padBar(renderBar(op, maxVal, barWidth, t.accent), barWidth)
		mgBar := padBar(renderBar(mg, maxVal, barWidth, t.green), barWidth)
		out = append(out, "   "+cell(formatBucketDate(b), 10)+opBar+"  "+padLeft(formatInt(op), numWidth)+"   "+mgBar+"  "+padLeft(formatInt(mg), numWidth))
	}
	return out
}

func renderReviewMetrics(forge stats.ForgeStats, t theme) []string {
	const labelW = 16
	var out []string
	if forge.FirstReview != nil {
		var prevP50 *int64
		if forge.Previous != nil {
			prevP50 = forge.Previous.FirstReviewP50
		}
		out = append(out, "   "+t.muted.render(cell("First review", labelW))+formatDistLineWithDelta(*forge.FirstReview, false, prevP50, t))
	}
	if forge.Merge != nil {
		var prevP50 *int64
		if forge.Previous != nil {
			prevP50 = forge.Previous.MergeP50
		}
		out = append(out, "   "+t.muted.render(cell("Merge", labelW))+formatDistLineWithDelta(*forge.Merge, false, prevP50, t))
	}
	if forge.Size != nil && (forge.Size.N > 0 || forge.Size.Unknown > 0) {
		out = append(out, "   "+t.muted.render(cell("PR size", labelW))+formatSizeDistLine(*forge.Size, t))
	}
	if forge.ChangesRequested != nil && forge.ChangesRequested.Of > 0 {
		pct := float64(forge.ChangesRequested.Count) * 100 / float64(forge.ChangesRequested.Of)
		val := fmt.Sprintf("%s of %s (%.0f%%)", formatInt(forge.ChangesRequested.Count), formatInt(forge.ChangesRequested.Of), pct)
		out = append(out, "   "+t.muted.render(cell("Changes req", labelW))+val)
	}
	if forge.Unreviewed != nil {
		val := formatInt(forge.Unreviewed.Count) + " open"
		if forge.Unreviewed.Oldest != nil && forge.Unreviewed.Count > 0 {
			val += " · oldest " + stats.FormatDuration(*forge.Unreviewed.Oldest)
		}
		out = append(out, "   "+t.muted.render(cell("Unreviewed", labelW))+val)
	}
	if summary := formatOpenHealthSummary(forge.OpenHealth, forge.Unreviewed == nil); summary != "" {
		out = append(out, "   "+t.muted.render(cell("Open PRs", labelW))+summary)
	}
	if len(forge.ClosedUnmerged) > 0 {
		val := formatInt(sumInts(forge.ClosedUnmerged))
		if forge.Bot != nil && forge.Bot.ClosedUnmerged > 0 {
			val += " (" + formatInt(forge.Bot.ClosedUnmerged) + " bot)"
		}
		out = append(out, "   "+t.muted.render(cell("Closed unmerged", labelW))+val)
	}
	return out
}

func formatSizeDistLine(d stats.Dist, t theme) string {
	if d.N == 0 {
		if d.Unknown > 0 {
			return t.muted.render(fmt.Sprintf("—  %s unknown", formatInt(d.Unknown)))
		}
		return t.muted.render("—")
	}
	parts := []string{}
	if d.P50 != nil {
		parts = append(parts, t.muted.render("p50")+" "+formatInt(int(*d.P50)))
	}
	if d.P85 != nil {
		parts = append(parts, t.muted.render("p85")+" "+formatInt(int(*d.P85))+" "+t.muted.render("lines"))
	}
	if d.Unknown > 0 {
		parts = append(parts, t.muted.render(formatInt(d.Unknown)+" unknown"))
	}
	return strings.Join(parts, "   ")
}

func formatOpenHealthSummary(h *stats.OpenPRHealth, includeUnreviewed bool) string {
	if h == nil {
		return ""
	}
	var parts []string
	if includeUnreviewed && h.Unreviewed > 0 {
		parts = append(parts, formatInt(h.Unreviewed)+" unreviewed")
	}
	if h.ApprovedWaitingMerge > 0 {
		parts = append(parts, formatInt(h.ApprovedWaitingMerge)+" approved")
	}
	if h.ChangesRequested > 0 {
		parts = append(parts, formatInt(h.ChangesRequested)+" changes")
	}
	if h.FailingChecks > 0 {
		parts = append(parts, formatInt(h.FailingChecks)+" failing")
	}
	if h.Draft > 0 {
		parts = append(parts, formatInt(h.Draft)+" draft")
	}
	return strings.Join(parts, " · ")
}

func renderReviewerTable(reviewers []stats.ReviewerStats, width int, t theme) []string {
	if len(reviewers) == 0 {
		return nil
	}
	compact := width < statsWideThreshold
	nameW, firstW, waitW, sep := 18, 12, 15, "  "
	firstHead, waitHead := "First review", "Waiting on them"
	if compact {
		nameW, firstW, waitW, sep = 15, 8, 9, " "
		firstHead, waitHead = "1st rev", "Waiting"
	}
	trendW := 0
	if !compact {
		maxLen := 0
		for _, r := range reviewers {
			if len(r.ByBucket) > maxLen {
				maxLen = len(r.ByBucket)
			}
		}
		if maxLen >= 2 {
			trendW = max(len("Trend"), maxLen)
			baseW := 3 + nameW + len(sep) + 8 + len(sep) + 8 + len(sep) + 7 + len(sep) + 8 + len(sep) + firstW + len(sep) + waitW
			if overflow := baseW + len(sep) + trendW - width; overflow > 0 {
				if nameW-overflow >= 12 {
					nameW -= overflow
				} else {
					trendW = 0
				}
			}
		}
	}
	headText := cell("Reviewer", nameW) + sep +
		padLeft("Reviewed", 8) + sep +
		padLeft("Approved", 8) + sep +
		padLeft("Changes", 7) + sep +
		padLeft("Comments", 8) + sep +
		padLeft(firstHead, firstW) + sep +
		padLeft(waitHead, waitW)
	if trendW > 0 {
		headText += sep + cell("Trend", trendW)
	}
	head := "   " + t.muted.render(headText)
	out := make([]string, 0, len(reviewers)+1)
	out = append(out, head)
	for _, r := range reviewers {
		name := formatPersonLabel(r.Login, r.Me, r.Bot, nameW, t)
		fr := "—"
		if r.FirstReview != nil {
			fr = stats.FormatDuration(*r.FirstReview)
		}
		wait := ""
		if r.Waiting != nil && r.Waiting.Count > 0 {
			wait = formatInt(r.Waiting.Count)
			if r.Waiting.Oldest != nil {
				wait += " · " + stats.FormatDuration(*r.Waiting.Oldest)
			}
		}
		row := "   " + name + sep +
			padLeft(formatInt(r.Reviewed), 8) + sep +
			padLeft(formatInt(r.Approved), 8) + sep +
			padLeft(formatInt(r.ChangesRequested), 7) + sep +
			padLeft(formatInt(r.Comments), 8) + sep +
			padLeft(fr, firstW) + sep +
			padLeft(wait, waitW)
		if trendW > 0 {
			row += sep + padBar(renderCountSparkline(r.ByBucket, t.accent, t.muted), trendW)
		}
		out = append(out, row)
	}
	return out
}

func renderAuthorTable(authors []stats.AuthorStats, wide bool, t theme) []string {
	if len(authors) == 0 {
		return nil
	}
	const nameW = 16
	trendW := 0
	if wide {
		maxLen := 0
		for _, a := range authors {
			if len(a.ByBucket) > maxLen {
				maxLen = len(a.ByBucket)
			}
		}
		if maxLen >= 2 {
			trendW = max(len("Trend"), maxLen)
		}
	}
	headText := cell("Author", nameW) + "  " + padLeft("Open", 4) + "  " + padLeft("Opened", 6) + "  " + padLeft("Merged", 6) + "  " + padLeft("Merge", 6) + "  " + padLeft("Size", 7)
	if trendW > 0 {
		headText += "  " + cell("Trend", trendW)
	}
	out := make([]string, 0, len(authors)+1)
	out = append(out, "   "+t.muted.render(headText))
	for _, a := range authors {
		name := formatPersonLabel(a.Login, a.Me, a.Bot, nameW, t)
		mg := "—"
		if a.Merge != nil {
			mg = stats.FormatDuration(*a.Merge)
		}
		sz := "—"
		if a.SizeP50 != nil {
			sz = formatInt(int(*a.SizeP50))
		}
		row := "   " + name + "  " + padLeft(formatInt(a.Open), 4) + "  " + padLeft(formatInt(a.Opened), 6) + "  " + padLeft(formatInt(a.Merged), 6) + "  " + padLeft(mg, 6) + "  " + padLeft(sz, 7)
		if trendW > 0 {
			row += "  " + padBar(renderCountSparkline(a.ByBucket, t.accent, t.muted), trendW)
		}
		out = append(out, row)
	}
	return out
}

func renderActivityPanel(w stats.Window, a stats.ActivityPanel, width int, wide bool, t theme) []string {
	if a.Status == stats.StatusUnavailable || len(a.Repos) == 0 {
		return []string{panelHeaderLine("Activity", "", a.Status, a.Reason, "", width, t)}
	}
	var lines []string
	multi := len(a.Repos) > 1
	for i, repo := range a.Repos {
		if i > 0 {
			lines = append(lines, "")
		}
		subtitle := repo.Branch
		if multi && repo.Name != "" {
			subtitle = repo.Name + " · " + repo.Branch
		}
		commitTotal := sumInts(repo.Commits)
		summary := formatInt(commitTotal) + " commits"
		if repo.Previous != nil {
			if d := formatDelta(int64(commitTotal), int64(repo.Previous.Commits)); d != "" {
				summary += " " + d
			}
		}
		lines = append(lines, panelHeaderLine("Activity", subtitle, a.Status, a.Reason, summary, width, t))

		bucketLines := renderActivityBuckets(w, repo, t)
		authorLines := renderActivityAuthors(repo.Authors, wide, t)
		if len(bucketLines) > 0 || len(authorLines) > 0 {
			lines = append(lines, "")
			lines = append(lines, combineSections(bucketLines, authorLines, width, wide)...)
		}
		if areaLines := renderActivityAreas(repo.Areas, t); len(areaLines) > 0 {
			lines = append(lines, "")
			lines = append(lines, areaLines...)
		}
		if heatLines := renderActivityHeatmap(w, repo.Daily, width, t); len(heatLines) > 0 {
			lines = append(lines, "")
			lines = append(lines, heatLines...)
		}
	}
	return lines
}

func renderActivityBuckets(w stats.Window, repo stats.RepoStats, t theme) []string {
	if len(w.Buckets) == 0 {
		return nil
	}
	maxCommits := maxInts(repo.Commits)
	numW := max(2, len(formatInt(maxCommits)))
	addW := max(7, len(formatInt(maxInts(repo.Added))))
	remW := max(7, len(formatInt(maxInts(repo.Removed))))
	const barWidth = 12
	dateHeader := bucketDateHeader(w.Bucket)
	out := make([]string, 0, len(w.Buckets)+1)
	out = append(out, "   "+t.muted.render(cell(dateHeader, 10)+cell("Commits", barWidth+2+numW)+"  "+padLeft("Added", addW)+"  "+padLeft("Removed", remW)))
	for i, b := range w.Buckets {
		c := sliceAt(repo.Commits, i)
		bar := padBar(renderBar(c, maxCommits, barWidth, t.accent), barWidth)
		out = append(out, "   "+cell(formatBucketDate(b), 10)+bar+"  "+padLeft(formatInt(c), numW)+"  "+padLeft(formatInt(sliceAt(repo.Added, i)), addW)+"  "+padLeft(formatInt(sliceAt(repo.Removed, i)), remW))
	}
	return out
}

func renderActivityAuthors(authors []stats.CommitStats, wide bool, t theme) []string {
	if len(authors) == 0 {
		return nil
	}
	const nameW = 14
	commitsW, daysW, addW, remW := 7, 4, 7, 7
	trendW := 0
	maxLen := 0
	for _, a := range authors {
		commitsW = max(commitsW, len(formatInt(a.Commits)))
		daysW = max(daysW, len(formatInt(a.ActiveDays)))
		addW = max(addW, len(formatInt(a.Added)))
		remW = max(remW, len(formatInt(a.Removed)))
		if wide && len(a.ByBucket) > maxLen {
			maxLen = len(a.ByBucket)
		}
	}
	if wide && maxLen >= 2 {
		trendW = max(len("Trend"), maxLen)
	}
	headText := cell("Author", nameW) + "  " + padLeft("Commits", commitsW) + "  " + padLeft("Days", daysW) + "  " + padLeft("Added", addW) + "  " + padLeft("Removed", remW)
	if trendW > 0 {
		headText += "  " + cell("Trend", trendW)
	}
	out := make([]string, 0, len(authors)+1)
	out = append(out, "   "+t.muted.render(headText))
	for _, a := range authors {
		name := formatPersonLabel(a.Name, a.Me, false, nameW, t)
		row := "   " + name + "  " + padLeft(formatInt(a.Commits), commitsW) + "  " + padLeft(formatInt(a.ActiveDays), daysW) + "  " + padLeft(formatInt(a.Added), addW) + "  " + padLeft(formatInt(a.Removed), remW)
		if trendW > 0 {
			row += "  " + padBar(renderCountSparkline(a.ByBucket, t.accent, t.muted), trendW)
		}
		out = append(out, row)
	}
	return out
}

func renderActivityAreas(areas []stats.AreaStats, t theme) []string {
	if len(areas) == 0 {
		return nil
	}
	pathW := len("Areas")
	maxCommits := 0
	maxAdded := 0
	maxRemoved := 0
	for _, a := range areas {
		if w := ansi.StringWidth(textutil.Line(a.Path)); w > pathW {
			pathW = w
		}
		if a.Commits > maxCommits {
			maxCommits = a.Commits
		}
		if a.Added > maxAdded {
			maxAdded = a.Added
		}
		if a.Removed > maxRemoved {
			maxRemoved = a.Removed
		}
	}
	pathW = min(pathW, 22)
	const barWidth = 12
	numW := max(2, len(formatInt(maxCommits)))
	addW := max(7, len(formatInt(maxAdded)))
	remW := max(7, len(formatInt(maxRemoved)))

	out := make([]string, 0, len(areas)+1)
	out = append(out, "   "+t.muted.render(cell("Areas", pathW)+"  "+cell("Commits", barWidth+2+numW)+"  "+padLeft("Added", addW)+"  "+padLeft("Removed", remW)))
	for _, a := range areas {
		bar := padBar(renderBar(a.Commits, maxCommits, barWidth, t.accent), barWidth)
		out = append(out, "   "+cell(a.Path, pathW)+"  "+bar+"  "+padLeft(formatInt(a.Commits), numW)+"  "+padLeft(formatInt(a.Added), addW)+"  "+padLeft(formatInt(a.Removed), remW))
	}
	return out
}

func renderAgentsPanel(a stats.AgentsPanel, width int, wide bool, t theme) []string {
	subtitle := ""
	if a.Host != "" {
		subtitle = "this host (" + a.Host + ")"
	}
	summary := formatInt(a.Closed) + " closed"
	if a.Unknown > 0 {
		summary += " · " + formatInt(a.Unknown) + " unknown"
	}
	header := panelHeaderLine("Agents", subtitle, a.Status, a.Reason, summary, width, t)
	if a.Status == stats.StatusUnavailable {
		return []string{header}
	}
	lines := []string{header}
	var meta []string
	labelW := 20
	if a.Independent != nil && a.Independent.Of > 0 {
		labelW = 24
	}
	if a.Sessions != nil {
		parts := []string{}
		if a.Sessions.P50 != nil {
			parts = append(parts, t.muted.render("p50")+" "+strconv.FormatInt(*a.Sessions.P50, 10))
		}
		if a.Sessions.P85 != nil {
			parts = append(parts, t.muted.render("p85")+" "+strconv.FormatInt(*a.Sessions.P85, 10))
		}
		parts = append(parts, t.muted.render("one session")+" "+fmt.Sprintf("%.0f%%", a.Sessions.Single*100))
		meta = append(meta, "   "+t.muted.render(cell("Sessions per item", labelW))+strings.Join(parts, "   "))
	}
	if a.HandedOver != nil {
		meta = append(meta, "   "+t.muted.render(cell("Handed over", labelW))+fmt.Sprintf("%s of %s", formatInt(a.HandedOver.Count), formatInt(a.HandedOver.Of)))
	}
	if a.Independent != nil && a.Independent.Of > 0 {
		pct := float64(a.Independent.Count) * 100 / float64(a.Independent.Of)
		meta = append(meta, "   "+t.muted.render(cell("Verified independently", labelW))+fmt.Sprintf("%s of %s (%.0f%%)", formatInt(a.Independent.Count), formatInt(a.Independent.Of), pct))
	}
	if a.Concurrency != nil && a.Concurrency.N > 0 {
		parts := []string{
			t.muted.render("peak") + " " + formatInt(a.Concurrency.Peak),
			t.muted.render("p50") + " " + formatInt(a.Concurrency.P50),
			t.muted.render("p85") + " " + formatInt(a.Concurrency.P85),
		}
		meta = append(meta, "   "+t.muted.render(cell("Concurrency", labelW))+strings.Join(parts, "   "))
	}
	if a.HumanWait != nil && a.HumanWait.N > 0 {
		meta = append(meta, "   "+t.muted.render(cell("Human gate wait", labelW))+formatDistLine(*a.HumanWait, false, t))
	}
	if len(meta) > 0 {
		lines = append(lines, "")
		lines = append(lines, meta...)
	}
	if len(a.Kinds) > 0 {
		hasClaims := false
		maxLen := 0
		for _, k := range a.Kinds {
			if k.ClaimToDone != nil {
				hasClaims = true
			}
			if wide && len(k.ByBucket) > maxLen {
				maxLen = len(k.ByBucket)
			}
		}
		trendW := 0
		if wide && maxLen >= 2 {
			trendW = max(len("Trend"), maxLen)
		}
		lines = append(lines, "")
		head := cell("Agent", 10) + "  " + padLeft("Closed", 6)
		if trendW > 0 {
			head += "  " + cell("Trend", trendW)
		}
		if hasClaims {
			head += "   Claim to done"
		}
		lines = append(lines, "   "+t.muted.render(head))
		for _, k := range a.Kinds {
			row := "   " + cell(k.Agent, 10) + "  " + padLeft(formatInt(k.Closed), 6)
			if trendW > 0 {
				row += "  " + padBar(renderCountSparkline(k.ByBucket, t.accent, t.muted), trendW)
			}
			if hasClaims {
				ctd := ""
				if k.ClaimToDone != nil {
					ctd = formatDistLine(*k.ClaimToDone, false, t)
				}
				row += "   " + ctd
			}
			lines = append(lines, row)
		}
	}
	return lines
}

// combineSections places left beside right when wide is true and both fit
// cleanly within width; otherwise it stacks left above right with a blank line.
func combineSections(left, right []string, width int, wide bool) []string {
	if len(left) == 0 {
		return right
	}
	if len(right) == 0 {
		return left
	}
	if wide {
		leftMax := maxLineWidth(left)
		rightMax := maxLineWidth(right)
		const gap = 4
		// Strip right's leading 3-space indent when placed beside left.
		trimmedRight := make([]string, len(right))
		for i, line := range right {
			trimmedRight[i] = strings.TrimPrefix(line, "   ")
		}
		trimmedRightMax := max(0, rightMax-3)
		if leftMax+gap+trimmedRightMax <= width {
			rows := max(len(left), len(trimmedRight))
			out := make([]string, rows)
			for i := range rows {
				var l, r string
				if i < len(left) {
					l = left[i]
				}
				if i < len(trimmedRight) {
					r = trimmedRight[i]
				}
				if r == "" {
					out[i] = l
					continue
				}
				pad := max(1, leftMax-ansi.StringWidth(l)+gap)
				out[i] = l + strings.Repeat(" ", pad) + r
			}
			return out
		}
	}
	out := make([]string, 0, len(left)+1+len(right))
	out = append(out, left...)
	out = append(out, "")
	out = append(out, right...)
	return out
}

// renderDurationSparkline scales non-nil duration buckets [0..max] into [0..1]
// and delegates to the shared renderSparkline helper. Returns "" for < 2 buckets.
func renderDurationSparkline(values []*int64, style, muted paint) string {
	if len(values) < 2 {
		return ""
	}
	var maxVal int64
	for _, p := range values {
		if p != nil && *p > maxVal {
			maxVal = *p
		}
	}
	norm := make([]*float64, len(values))
	for i, p := range values {
		if p == nil {
			continue
		}
		var v float64
		if *p > 0 && maxVal > 0 {
			v = float64(*p) / float64(maxVal)
		}
		norm[i] = &v
	}
	return renderSparkline(norm, style, muted)
}

// renderCountSparkline renders a sparkline for an integer count series where
// 0 renders as · and positive counts scale across ▁..█ against the series max.
func renderCountSparkline(values []int, style, muted paint) string {
	if len(values) < 2 {
		return ""
	}
	maxVal := 0
	for _, v := range values {
		if v > maxVal {
			maxVal = v
		}
	}
	norm := make([]*float64, len(values))
	for i, v := range values {
		if v > 0 && maxVal > 0 {
			f := float64(v) / float64(maxVal)
			norm[i] = &f
		}
	}
	return renderSparkline(norm, style, muted)
}

const whiskerWidth = 10

// renderWhiskerBar renders a shared-scale, log1p-normalized 10-cell range bar
// with ─ leading track, █ at p50, ─ span, and ┤ at p85 (single █ when
// p50 == p85). Returns "" when either percentile is missing.
func renderWhiskerBar(p50, p85 *int64, maxP85 int64, t theme) string {
	if p50 == nil || p85 == nil {
		return ""
	}
	maxLog := math.Log1p(float64(max(int64(0), maxP85)))
	p50Val := max(int64(0), *p50)
	p85Val := max(p50Val, *p85)

	posFloor := func(sec int64) int {
		if sec <= 0 || maxLog <= 0 {
			return 0
		}
		p := int(math.Floor(math.Log1p(float64(sec)) / maxLog * float64(whiskerWidth-1)))
		return max(0, min(whiskerWidth-1, p))
	}
	posRound := func(sec int64) int {
		if sec <= 0 || maxLog <= 0 {
			return 0
		}
		p := int(math.Round(math.Log1p(float64(sec)) / maxLog * float64(whiskerWidth-1)))
		return max(0, min(whiskerWidth-1, p))
	}

	p50Pos := posFloor(p50Val)
	p85Pos := posRound(p85Val)
	if p85Val == p50Val {
		p50Pos = p85Pos
	} else {
		if p85Pos < p50Pos {
			p85Pos = p50Pos
		}
		if p85Pos == p50Pos {
			if p50Pos > 0 {
				p50Pos--
			} else if p85Pos < whiskerWidth-1 {
				p85Pos++
			}
		}
	}

	var b strings.Builder
	if p50Pos > 0 {
		b.WriteString(t.muted.render(strings.Repeat("─", p50Pos)))
	}
	b.WriteString(t.accent.render("█"))
	if p85Pos > p50Pos {
		if span := p85Pos - p50Pos - 1; span > 0 {
			b.WriteString(t.muted.render(strings.Repeat("─", span)))
		}
		b.WriteString(t.muted.render("┤"))
	}
	return b.String()
}

func renderBar(value, maxVal, maxWidth int, style paint) string {
	if value <= 0 || maxVal <= 0 || maxWidth <= 0 {
		return ""
	}
	// Half-cell resolution using full block █ and left half block ▌.
	halves := (value*maxWidth*2 + maxVal/2) / maxVal
	if halves < 1 {
		halves = 1
	}
	if halves > maxWidth*2 {
		halves = maxWidth * 2
	}
	bar := strings.Repeat("█", halves/2)
	if halves%2 == 1 {
		bar += "▌"
	}
	return style.render(bar)
}

func padBar(bar string, width int) string {
	w := ansi.StringWidth(bar)
	if w >= width {
		return bar
	}
	return bar + strings.Repeat(" ", width-w)
}

func formatDistLine(d stats.Dist, includeMax bool, t theme) string {
	return formatDistLineWithDelta(d, includeMax, nil, t)
}

func formatDistLineWithDelta(d stats.Dist, includeMax bool, prevP50 *int64, t theme) string {
	if d.N == 0 {
		if d.Unknown > 0 {
			return t.muted.render(fmt.Sprintf("—  %s unknown", formatInt(d.Unknown)))
		}
		return t.muted.render("—")
	}
	parts := []string{}
	if d.P50 != nil {
		p50Text := t.muted.render("p50") + " " + padLeft(stats.FormatDuration(*d.P50), 3)
		if prevP50 != nil {
			if delta := formatDelta(*d.P50, *prevP50); delta != "" {
				p50Text += " " + t.muted.render(delta)
			}
		}
		parts = append(parts, p50Text)
	}
	if d.P85 != nil {
		parts = append(parts, t.muted.render("p85")+" "+padLeft(stats.FormatDuration(*d.P85), 3))
	}
	if includeMax && d.Max != nil {
		parts = append(parts, t.muted.render("oldest")+" "+stats.FormatDuration(*d.Max))
	}
	if d.Unknown > 0 {
		parts = append(parts, t.muted.render(formatInt(d.Unknown)+" unknown"))
	}
	if spark := renderDurationSparkline(d.ByBucket, t.accent, t.muted); spark != "" {
		parts = append(parts, spark)
	}
	return strings.Join(parts, "   ")
}

var sparklineGlyphs = []rune{'▁', '▂', '▃', '▄', '▅', '▆', '▇', '█'}

// renderSparkline renders normalized [0, 1] values as an inline Unicode block
// sparkline, using '·' for nil (empty or underivable) buckets. It remains
// legible under NO_COLOR and --high-contrast.
func renderSparkline(values []*float64, style, muted paint) string {
	if len(values) == 0 {
		return ""
	}
	var b strings.Builder
	for _, v := range values {
		if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) {
			b.WriteString(muted.render("·"))
			continue
		}
		clamped := max(0.0, min(1.0, *v))
		idx := int(math.Round(clamped * float64(len(sparklineGlyphs)-1)))
		b.WriteString(style.render(string(sparklineGlyphs[idx])))
	}
	return b.String()
}

func formatFlowProof(p stats.FlowProof, t theme) string {
	ran := sumInts(p.Observed.Ran)
	total := ran + sumInts(p.Observed.Claimed) + sumInts(p.Observed.Missing)
	ranStr := t.muted.render("ran") + " " + t.muted.render("—")
	if total > 0 && p.Observed.Share != nil {
		ranStr = t.muted.render("ran") + " " + fmt.Sprintf("%d%% (%s/%s)", int(math.Round(*p.Observed.Share*100)), formatInt(ran), formatInt(total))
	}

	unknown := sumInts(p.Proved.Unknown)
	of := sumInts(p.Proved.Of)
	var provedStr string
	if of > 0 && p.Proved.Share != nil {
		provedStr = t.muted.render("proved") + " " + fmt.Sprintf("%d%%", int(math.Round(*p.Proved.Share*100)))
		if unknown > 0 {
			provedStr += " " + t.muted.render(fmt.Sprintf("(%s unknown)", formatInt(unknown)))
		}
		if p.Proved.Status == stats.StatusPartial {
			provedStr += " " + t.yellow.render("partial")
		}
	} else {
		switch {
		case p.Proved.Status == stats.StatusPartial:
			provedStr = t.muted.render("proved") + " " + t.yellow.render("partial")
		case unknown > 0:
			provedStr = t.muted.render("proved") + " " + t.muted.render(fmt.Sprintf("— (%s unknown)", formatInt(unknown)))
		default:
			provedStr = t.muted.render("proved") + " " + t.muted.render("—")
		}
	}

	buckets := max(len(p.Proved.Of), len(p.Observed.Ran))
	vals := make([]*float64, buckets)
	if of > 0 {
		for i := range buckets {
			denom := sliceAt(p.Proved.Of, i)
			if denom > 0 {
				s := float64(sliceAt(p.Proved.Current, i)) / float64(denom)
				vals[i] = &s
			}
		}
	} else {
		for i := range buckets {
			r := sliceAt(p.Observed.Ran, i)
			denom := r + sliceAt(p.Observed.Claimed, i) + sliceAt(p.Observed.Missing, i)
			if denom > 0 {
				s := float64(r) / float64(denom)
				vals[i] = &s
			}
		}
	}
	spark := renderSparkline(vals, t.accent, t.muted)
	if spark == "" {
		return ranStr + "   " + provedStr
	}
	return ranStr + "   " + provedStr + "   " + spark
}

func bucketDateHeader(bucket string) string {
	switch bucket {
	case stats.BucketDay:
		return "Day"
	case stats.BucketFourWeek:
		return "4w to"
	default:
		return "Week to"
	}
}

func formatDelta(cur, prev int64) string {
	if prev <= 0 {
		return ""
	}
	pct := int64(math.Round(float64(cur-prev) * 100 / float64(prev)))
	if pct > 0 {
		return fmt.Sprintf("(+%d%%)", pct)
	}
	return fmt.Sprintf("(%d%%)", pct)
}

func formatTrendLine(series []int, style, muted paint) string {
	if len(series) == 0 {
		return ""
	}
	spark := renderCountSparkline(series, style, muted)
	if spark == "" {
		return fmt.Sprintf("%s → %s", formatInt(series[0]), formatInt(series[len(series)-1]))
	}
	return fmt.Sprintf("%s → %s   %s", formatInt(series[0]), formatInt(series[len(series)-1]), spark)
}

var heatmapDays = [7]string{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"}
var heatmapGlyphs = [5]string{"·", "░", "▒", "▓", "█"}

// renderActivityHeatmap renders a 7-row Mon–Sun calendar heatmap using 5
// monotonic fill glyphs (· ░ ▒ ▓ █) on windows >= 12w when the viewport fits
// cleanly (>= 70 cols for 12w, >= 100 cols for 26w/1y), dropping cleanly on
// narrower terminals with no color dependence.
func renderActivityHeatmap(w stats.Window, daily []int, width int, t theme) []string {
	if len(daily) < 84 || w.Since.IsZero() {
		return nil
	}
	if len(daily) > 112 {
		if width < 100 {
			return nil
		}
	} else if width < 70 {
		return nil
	}

	firstWD := (int(w.Since.Weekday()) + 6) % 7 // Mon=0 .. Sun=6
	weeks := (firstWD + len(daily) + 6) / 7
	const prefixW = 8 // "   Mon  "
	if prefixW+weeks > width {
		return nil
	}

	maxDay := maxInts(daily)

	// Month labels across the top row, skipping overlapping labels.
	monthRow := make([]byte, weeks)
	for i := range monthRow {
		monthRow[i] = ' '
	}
	var lastMonth time.Month
	nextAvail := 0
	for col := range weeks {
		dayIdx := col*7 - firstWD
		if dayIdx < 0 {
			dayIdx = 0
		}
		if dayIdx >= len(daily) {
			break
		}
		dt := w.Since.AddDate(0, 0, dayIdx)
		m := dt.Month()
		if col == 0 {
			lastMonth = m
			// Skip labeling a short partial month at col 0 if a new month
			// starts within the next two weeks, so the full month isn't hidden.
			if w.Since.AddDate(0, 0, 14).Month() == m && col+3 <= weeks {
				copy(monthRow[col:col+3], dt.Format("Jan"))
				nextAvail = col + 4
			}
		} else if m != lastMonth {
			lastMonth = m
			if col >= nextAvail && col+3 <= weeks {
				copy(monthRow[col:col+3], dt.Format("Jan"))
				nextAvail = col + 4
			}
		}
	}

	out := make([]string, 0, 9)
	out = append(out, strings.Repeat(" ", prefixW)+t.muted.render(strings.TrimRight(string(monthRow), " ")))
	for row := range 7 {
		var line strings.Builder
		line.WriteString("   ")
		line.WriteString(t.muted.render(heatmapDays[row]))
		line.WriteString("  ")
		for col := range weeks {
			dayIdx := col*7 + row - firstWD
			if dayIdx < 0 || dayIdx >= len(daily) {
				line.WriteByte(' ')
				continue
			}
			v := daily[dayIdx]
			if v <= 0 || maxDay <= 0 {
				line.WriteString(t.muted.render(heatmapGlyphs[0]))
				continue
			}
			level := (v*4 + maxDay - 1) / maxDay
			level = max(1, min(4, level))
			line.WriteString(t.green.render(heatmapGlyphs[level]))
		}
		out = append(out, line.String())
	}
	out = append(out, "   "+t.muted.render("Less  · ░ ▒ ▓ █  More"))
	return out
}

func formatForecast(f stats.FlowForecast) string {
	if f.WeeksSlow > 0 && f.WeeksSlow != f.Weeks {
		return fmt.Sprintf("%d to %d weeks at %s to %s closed a week", f.Weeks, f.WeeksSlow, formatInt(f.Rate), formatInt(f.RateSlow))
	}
	unit := "weeks"
	if f.Weeks == 1 {
		unit = "week"
	}
	return fmt.Sprintf("%d %s at %s closed a week", f.Weeks, unit, formatInt(f.Rate))
}

func formatPersonLabel(name string, me, bot bool, width int, t theme) string {
	tag := ""
	switch {
	case me:
		tag = "  " + t.accent.render("me")
	case bot:
		tag = "  " + t.muted.render("bot")
	}
	tagW := ansi.StringWidth(tag)
	clean := textutil.Line(name)
	maxName := max(1, width-tagW)
	if ansi.StringWidth(clean) > maxName {
		clean = ansi.Truncate(clean, maxName, "…")
	}
	out := clean + tag
	if pad := width - ansi.StringWidth(out); pad > 0 {
		out += strings.Repeat(" ", pad)
	}
	return out
}

func formatBucketDate(iso string) string {
	parsed, err := time.Parse(time.DateOnly, iso)
	if err != nil {
		return textutil.Line(iso)
	}
	return parsed.Format("Jan _2")
}

func formatInt(n int) string {
	neg := n < 0
	if neg {
		n = -n
	}
	s := strconv.Itoa(n)
	if len(s) <= 3 {
		if neg {
			return "-" + s
		}
		return s
	}
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
		if len(s) > rem {
			b.WriteByte(',')
		}
	}
	for i := rem; i < len(s); i += 3 {
		if i > rem {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

func padLeft(s string, width int) string {
	w := ansi.StringWidth(s)
	if w >= width {
		return s
	}
	return strings.Repeat(" ", width-w) + s
}

func maxLineWidth(lines []string) int {
	m := 0
	for _, line := range lines {
		if w := ansi.StringWidth(line); w > m {
			m = w
		}
	}
	return m
}

func maxInts(xs []int) int {
	m := 0
	for _, x := range xs {
		if x > m {
			m = x
		}
	}
	return m
}

func sumInts(xs []int) int {
	s := 0
	for _, x := range xs {
		s += x
	}
	return s
}

func sliceAt(xs []int, i int) int {
	if i >= 0 && i < len(xs) {
		return xs[i]
	}
	return 0
}
