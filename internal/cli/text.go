package cli

import (
	"cmp"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/brettinternet/backlog/internal/changes"
	"github.com/brettinternet/backlog/internal/contact"
	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/history"
	"github.com/brettinternet/backlog/internal/itemjson"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/stats"
	"github.com/brettinternet/backlog/internal/textutil"
	"github.com/brettinternet/backlog/internal/tour"
)

// Human output is aligned and sanitized. Color is added only on a terminal,
// never under NO_COLOR, and uses the terminal's own palette like the TUI.
type palette bool

func paletteFor(out io.Writer) palette {
	return palette(terminal(out) && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb")
}

func (p palette) paint(sgr, text string) string {
	if !p || text == "" {
		return text
	}
	return "\x1b[" + sgr + "m" + text + "\x1b[0m"
}

func (p palette) category(c model.StatusCategory, text string) string {
	switch c {
	case model.Active:
		return p.paint("33", text)
	case model.Done:
		return p.paint("32", text)
	}
	return text
}

func (p palette) priority(v model.Priority, text string) string {
	switch v {
	case model.Urgent:
		return p.paint("1;31", text)
	case model.High:
		return p.paint("33", text)
	}
	return text
}

// pad left-aligns already painted text to width terminal cells of plain text.
func pad(painted, plain string, width int) string {
	return painted + strings.Repeat(" ", max(0, width-ansi.StringWidth(plain)))
}

// refs names items by bare ID unless the project has several sources;
// workspace rows also name their project.
type refs struct{ qualify bool }

func refsFor(cfg project.Config) refs {
	return refs{qualify: cfg.Workspace != nil || len(cfg.Sources) > 1}
}

func (r refs) item(i readItem) string {
	if i.Project != "" {
		source := i.Source
		if index := strings.LastIndex(source, "/"); index >= 0 {
			source = source[index+1:]
		}
		return textutil.Line(filepath.Base(i.Project) + " " + source + ":" + i.ID)
	}
	return r.ref(model.Ref{Source: i.Source, ID: i.ID}, i.Source)
}

// ref qualifies a reference stored on an item of local source when needed.
func (r refs) ref(ref model.Ref, local string) string {
	if ref.Source == "" || ref.Source == local && !r.qualify {
		return textutil.Line(ref.ID)
	}
	return textutil.Line(ref.Source + ":" + ref.ID)
}

// itemTable aligns ID, status, priority, and title across every row it will
// print, truncating rows to the terminal width (80 columns off-terminal).
type itemTable struct {
	out                  io.Writer
	p                    palette
	refs                 refs
	width                int
	id, status, priority int
}

func newItemTable(out io.Writer, cfg project.Config, groups ...[]readItem) itemTable {
	t := itemTable{out: out, p: paletteFor(out), refs: refsFor(cfg), width: outputWidth(out)}
	for _, items := range groups {
		for _, i := range items {
			t.id = max(t.id, ansi.StringWidth(t.refs.item(i)))
			t.status = max(t.status, ansi.StringWidth(textutil.Line(cmp.Or(i.StatusName, i.Status))))
			t.priority = max(t.priority, ansi.StringWidth(textutil.Line(string(i.Priority))))
		}
	}
	return t
}

func (t itemTable) write(i readItem) error {
	id, status := t.refs.item(i), textutil.Line(cmp.Or(i.StatusName, i.Status))
	line := pad(id, id, t.id) + "  " + pad(t.p.category(i.Category, status), status, t.status)
	if t.priority > 0 {
		priority := textutil.Line(string(i.Priority))
		line += "  " + pad(t.p.priority(i.Priority, priority), priority, t.priority)
	}
	line += "  " + textutil.Line(i.Title)
	_, err := fmt.Fprintln(t.out, ansi.Truncate(line, t.width, "…"))
	return err
}

// writeItemRow prints one item as a table row.
func writeItemRow(out io.Writer, cfg project.Config, i readItem) error {
	return newItemTable(out, cfg, []readItem{i}).write(i)
}

func (t itemTable) writeAll(items []readItem) error {
	for _, i := range items {
		if err := t.write(i); err != nil {
			return err
		}
	}
	return nil
}

// writeEmpty tells a person at a terminal that nothing matched; pipes get no
// output, so line counts stay exact.
func writeEmpty(out io.Writer, message string) error {
	if !terminal(out) {
		return nil
	}
	_, err := fmt.Fprintln(out, message)
	return err
}

// writeNext says when nothing is ready even in a pipe, where silence looks like
// a hang or failure, but there on stderr so stdout stays a pure item list.
func writeNext(out, errOut io.Writer, cfg project.Config, data nextData) error {
	table := newItemTable(out, cfg, data.Items)
	if err := table.writeAll(data.Items); err != nil {
		return err
	}
	if len(data.Items) == 0 && len(data.Explanations) == 0 {
		message := "No ready items. Run bl next --explain to see why."
		switch data.Reason {
		case string(engine.NextWaitTimeout):
			message = "Timed out waiting for a ready item."
		case string(engine.NextWaitEmpty):
			message = "Backlog settled: no ready or active items remain."
		case string(engine.NextWaitAllBlocked):
			message = "Backlog settled: all remaining items are blocked. Run bl next --explain to see why."
		}
		if !terminal(out) {
			out = errOut
		}
		_, err := fmt.Fprintln(out, message)
		return err
	}
	if len(data.Explanations) == 0 {
		return nil
	}
	if len(data.Items) > 0 {
		if _, err := fmt.Fprintln(out); err != nil {
			return err
		}
	}
	p, names := table.p, refsFor(cfg)
	id, state := 0, 0
	for _, e := range data.Explanations {
		id = max(id, ansi.StringWidth(names.ref(e.Ref, e.Ref.Source)))
		state = max(state, len(e.Readiness))
	}
	for _, e := range data.Explanations {
		ref, readiness := names.ref(e.Ref, e.Ref.Source), string(e.Readiness)
		colored := readiness
		switch e.Readiness {
		case engine.Ready:
			colored = p.paint("32", readiness)
		case engine.Blocked:
			colored = p.paint("31", readiness)
		case engine.Waiting:
			colored = p.paint("33", readiness)
		}
		// Reasons are the point of --explain, so these lines wrap rather than truncate.
		if _, err := fmt.Fprintln(out, pad(ref, ref, id)+"  "+pad(colored, readiness, state)+"  "+textutil.Line(e.Text())); err != nil {
			return err
		}
	}
	return nil
}

// sectionTitles are the native file headings, in file order.
var sectionTitles = [][2]string{
	{"description", "Description"}, {"criteria", "Acceptance criteria"}, {"dod", "Definition of done"},
	{"plan", "Plan"}, {"notes", "Notes"}, {"summary", "Summary"}, {"comments", "Comments"},
}

// writeShow prints the item's set fields, aligned, then its nonempty sections.
func writeShow(out io.Writer, cfg project.Config, i model.Item, detail itemjson.Detail) error {
	sections := detail.Sections
	p, names := paletteFor(out), refsFor(cfg)
	ref := func(r *model.Ref) string {
		if r == nil {
			return ""
		}
		return names.ref(*r, i.Ref.Source)
	}
	list := func(values []model.Ref) string {
		out := make([]string, len(values))
		for n, v := range values {
			out[n] = names.ref(v, i.Ref.Source)
		}
		return strings.Join(out, ", ")
	}
	assignees := make([]string, len(i.Assignees))
	for n, v := range i.Assignees {
		assignees[n] = cmp.Or(i.Names[v], v)
	}
	fields := [][2]string{
		{"status", cmp.Or(i.Names[i.Status], i.Status)}, {"priority", string(i.Priority)}, {"type", i.Type},
		{"assignees", strings.Join(assignees, ", ")}, {"labels", strings.Join(i.Labels, ", ")},
		{"milestone", i.Milestone}, {"sprint", cmp.Or(i.Names[i.Sprint], i.Sprint)}, {"due", i.Due}, {"parent", ref(i.Parent)},
		{"children", list(i.Children)}, {"blocked by", list(i.BlockedBy)}, {"blocks", list(i.Blocks)},
		{"related", list(i.Related)}, {"duplicate of", ref(i.DuplicateOf)},
		{"refs", strings.Join(i.Refs, ", ")}, {"files", strings.Join(i.Files, ", ")},
		{"created", timestamp(i.Created)}, {"updated", timestamp(i.Updated)}, {"url", i.URL},
	}
	label := 0
	for _, f := range fields {
		if f[1] != "" {
			label = max(label, len(f[0]))
		}
	}
	var b strings.Builder
	b.WriteString(p.paint("1", names.ref(i.Ref, i.Ref.Source)+"  "+textutil.Line(i.Title)) + "\n")
	for _, f := range fields {
		if f[1] == "" {
			continue
		}
		value := textutil.Line(f[1])
		switch f[0] {
		case "status":
			value = p.category(i.Category, value)
		case "priority":
			value = p.priority(i.Priority, value)
		}
		b.WriteString(fmt.Sprintf("%-*s  %s\n", label, f[0], value))
	}
	for _, s := range sectionTitles {
		if text := sections[s[0]]; text != "" {
			b.WriteString("\n" + p.paint("1", "## "+s[1]) + "\n" + textutil.Sanitize(text) + "\n")
		}
	}
	if len(detail.Sessions) > 0 || detail.ClaimsError != "" || detail.SessionsError != "" {
		b.WriteString("\n" + p.paint("1", "## Sessions") + "\n")
		for _, message := range []string{detail.ClaimsError, detail.SessionsError} {
			if message != "" {
				b.WriteString(textutil.Line(message) + "\n")
			}
		}
		for _, s := range detail.Sessions {
			b.WriteString(textutil.Line(sessionLine(s)) + "\n")
			if line := contact.Line(s.Contact); line != "" {
				b.WriteString("  contact: " + textutil.Line(line) + "\n")
			}
			if s.Handoff != "" {
				b.WriteString("  " + strings.ReplaceAll(textutil.Sanitize(s.Handoff), "\n", "\n  ") + "\n")
			}
		}
	}
	_, err := io.WriteString(out, b.String())
	return err
}

// writeHistory prints non-ok providers first, then one line per entry with
// its source label, with group members indented under their head.
func writeHistory(out io.Writer, page history.Page) error {
	p := paletteFor(out)
	var b strings.Builder
	for _, s := range page.Providers {
		if s.State != history.OK {
			b.WriteString(p.paint("2", textutil.Line(fmt.Sprintf("%s: %s (%s)", s.Provider, s.State, s.Reason))) + "\n")
		}
	}
	for _, e := range page.Entries {
		indent := ""
		if e.Group != "" {
			indent = "  "
		}
		line := indent + timestamp(e.Time) + "  " + fmt.Sprintf("%-*s", history.LabelWidth, history.Label(e)) + "  " + e.Summary
		if e.Actor != "" && e.Span == nil {
			line += "  " + e.Actor
		}
		b.WriteString(textutil.Line(line) + "\n")
	}
	if page.More {
		b.WriteString(p.paint("2", "more: --cursor "+textutil.Line(page.Cursor)) + "\n")
	}
	_, err := io.WriteString(out, b.String())
	return err
}

// writeChanges prints non-ok providers, then one line per change: label,
// stage and state, checks, review, title, and URL; then why it is unknown or
// stale.
func writeChanges(out io.Writer, result engine.ChangesResult) error {
	p := paletteFor(out)
	var b strings.Builder
	for _, s := range result.Providers {
		if s.State != changes.OK {
			b.WriteString(p.paint("2", textutil.Line(fmt.Sprintf("%s: %s (%s)", s.Provider, s.State, s.Reason))) + "\n")
		}
	}
	if len(result.Changes) == 0 {
		b.WriteString("No linked changes.\n")
	}
	for _, c := range result.Changes {
		state := c.Stage
		if c.Stage == changes.StagePR || c.State == changes.StateUnknown || c.State == changes.StateStale {
			state += " " + c.State
		}
		fields := []string{changes.Label(c), state}
		if c.Checks != "" {
			fields = append(fields, "checks "+c.Checks)
		}
		if c.Review != "" {
			fields = append(fields, "review "+c.Review)
		}
		if c.Title != "" && c.Title != changes.Label(c) {
			fields = append(fields, c.Title)
		}
		if c.URL != "" {
			fields = append(fields, c.URL)
		}
		b.WriteString(textutil.Line(strings.Join(fields, "  ")) + "\n")
		if c.Reason != "" {
			b.WriteString(p.paint("2", "  "+textutil.Line(c.Reason)) + "\n")
		}
		// --detail: the verdict, then one reason per line.
		if c.Merge != nil {
			b.WriteString("  " + textutil.Line(c.Merge.Verdict) + "\n")
			for _, r := range c.Merge.Reasons {
				b.WriteString("    " + textutil.Line(r.Text) + "\n")
			}
		}
	}
	_, err := io.WriteString(out, b.String())
	return err
}

func writeTours(out io.Writer, result engine.ToursResult) error {
	p := paletteFor(out)
	var b strings.Builder
	if len(result.Tours) == 0 {
		b.WriteString("No stored tours.\n")
	}
	for i, s := range result.Tours {
		if i > 0 {
			b.WriteString("\n")
		}
		head := fmt.Sprintf("%s  at %s  %d steps", s.Change, s.Ref[:7], len(s.Tour.Steps))
		if s.Stale {
			head += "  stale"
		}
		b.WriteString(p.paint("1", textutil.Line(head)) + "\n")
		if s.Tour.Title != "" {
			b.WriteString(textutil.Line(s.Tour.Title) + "\n")
		}
		if s.Tour.Description != "" {
			b.WriteString(textutil.Sanitize(s.Tour.Description) + "\n")
		}
		for n, step := range s.Tour.Steps {
			at := fmt.Sprintf("%d. %s:%d", n+1, step.File, step.Line)
			if step.Side == tour.SideOld {
				at += " (old)"
			}
			if step.Criterion > 0 {
				at += fmt.Sprintf(" AC#%d", step.Criterion)
			}
			if step.Title != "" {
				at += "  " + step.Title
			}
			b.WriteString(textutil.Line(at) + "\n")
			b.WriteString("   " + strings.ReplaceAll(textutil.Sanitize(step.Description), "\n", "\n   ") + "\n")
		}
	}
	_, err := io.WriteString(out, b.String())
	return err
}

func timestamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339)
}

// sessionLine reads: session, agent, where it ran, when, phases, and how it
// ended or when its claim expires. A claim-only session shows its claim holder.
func sessionLine(s model.ItemSession) string {
	fields := []string{s.ID}
	if s.Agent != "" {
		fields = append(fields, s.Agent)
	} else if s.Claim != nil && s.Claim.Agent != "" {
		fields = append(fields, s.Claim.Agent)
	}
	where := s.Host
	if s.CWD != "" {
		where = strings.TrimPrefix(where+":"+s.CWD, ":")
	}
	if s.Branch != "" {
		where += " (" + s.Branch + ")"
	}
	if where != "" {
		fields = append(fields, where)
	}
	fields = append(fields, timestamp(s.FirstSeen))
	if len(s.Phases) > 0 {
		fields = append(fields, strings.Join(s.Phases, ","))
	}
	switch {
	case s.Ended != "":
		fields = append(fields, s.Ended+" "+timestamp(s.LastSeen))
	case s.Claim != nil && !s.Claim.ExpiresAt.IsZero():
		fields = append(fields, "expires "+timestamp(s.Claim.ExpiresAt))
	default:
		fields = append(fields, "open")
	}
	return strings.Join(fields, "  ")
}

// writeDoctor prints one aligned line per check; a fix follows only the
// checks that need action.
func writeAccountStatus(out io.Writer, accounts []accountStatus) error {
	if len(accounts) == 0 {
		_, err := io.WriteString(out, "No accounts configured\n")
		return err
	}
	p := paletteFor(out)
	widths := [4]int{len("PROVIDER"), len("ACCOUNT"), len("USER"), len("METHOD")}
	for _, a := range accounts {
		for i, v := range []string{a.Provider, a.Account, a.User, a.Method} {
			widths[i] = max(widths[i], len(textutil.Line(v)))
		}
	}
	var b strings.Builder
	row := func(provider, account, user, method, state string) {
		b.WriteString(fmt.Sprintf("%-*s  %-*s  %-*s  %-*s  %s\n", widths[0], provider, widths[1], account, widths[2], user, widths[3], method, state))
	}
	row("PROVIDER", "ACCOUNT", "USER", "METHOD", "STATE")
	for _, a := range accounts {
		state := textutil.Line(a.State)
		if !a.Ready {
			state = p.paint("31", state)
		}
		row(textutil.Line(a.Provider), textutil.Line(a.Account), textutil.Line(a.User), a.Method, state)
	}
	for _, a := range accounts {
		if a.Fix != "" {
			b.WriteString(fmt.Sprintf("Fix %s %s: %s\n", textutil.Line(a.Provider), textutil.Line(a.Account), textutil.Line(a.Fix)))
		}
	}
	_, err := io.WriteString(out, b.String())
	return err
}

func writeDoctor(out io.Writer, checks []doctorCheck) error {
	p, name := paletteFor(out), 0
	for _, c := range checks {
		name = max(name, len(c.Name))
	}
	var b strings.Builder
	for _, c := range checks {
		status := c.Status
		switch status {
		case "pass":
			status = p.paint("32", status)
		case "warn":
			status = p.paint("33", status)
		case "fail":
			status = p.paint("31", status)
		}
		b.WriteString(fmt.Sprintf("%s  %-*s  %s\n", status, name, c.Name, textutil.Line(c.Message)))
		if c.Status != "pass" && c.Fix != "" {
			b.WriteString(strings.Repeat(" ", name+8) + "Fix: " + textutil.Line(c.Fix) + "\n")
		}
	}
	_, err := io.WriteString(out, b.String())
	return err
}

func writeStats(out io.Writer, r stats.Report) error {
	p := paletteFor(out)
	var b strings.Builder

	panelHeader := func(title, right string) {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		if right != "" {
			fmt.Fprintf(&b, "%s  %s\n", p.paint("1", textutil.Line(title)), textutil.Line(right))
		} else {
			fmt.Fprintf(&b, "%s\n", p.paint("1", textutil.Line(title)))
		}
	}
	statusNote := func(status, reason string) string {
		if reason != "" {
			return status + " · " + reason
		}
		return status
	}

	// Flow
	flowTitle := "Flow"
	if r.Flow.Query != "" {
		flowTitle += " · " + r.Flow.Query
	}
	if r.Flow.Status != stats.StatusOK {
		panelHeader(flowTitle, statusNote(r.Flow.Status, r.Flow.Reason))
	} else {
		summary := ""
		if r.Flow.Open != nil {
			summary = fmt.Sprintf("%d open", r.Flow.Open.Count)
			if len(r.Flow.Closed) > 0 {
				closedTotal := 0
				for _, c := range r.Flow.Closed {
					closedTotal += c
				}
				summary += fmt.Sprintf(" · %d closed", closedTotal)
				if r.Flow.Previous != nil {
					if d := formatStatsDelta(int64(closedTotal), int64(r.Flow.Previous.Closed)); d != "" {
						summary += " " + d
					}
				}
			}
		}
		panelHeader(flowTitle, summary)
	}
	writeDist := func(label string, d stats.Dist, includeMax bool, prevP50 *int64) {
		if d.N > 0 {
			p50Part := "p50 " + stats.FormatDuration(*d.P50)
			if prevP50 != nil {
				if delta := formatStatsDelta(*d.P50, *prevP50); delta != "" {
					p50Part += " " + delta
				}
			}
			line := fmt.Sprintf("  %-12s  %s  p85 %s", label, p50Part, stats.FormatDuration(*d.P85))
			if includeMax && d.Max != nil {
				line += "  oldest " + stats.FormatDuration(*d.Max)
			}
			if d.Unknown > 0 {
				line += fmt.Sprintf("  %d unknown", d.Unknown)
			}
			b.WriteString(line + "\n")
		} else if d.Unknown > 0 {
			fmt.Fprintf(&b, "  %-12s  %d unknown\n", label, d.Unknown)
		}
	}
	if r.Flow.Open != nil {
		if len(r.Flow.Open.ByStatus) > 0 {
			nameWidth := len("STATUS")
			for _, st := range r.Flow.Open.ByStatus {
				nameWidth = max(nameWidth, ansi.StringWidth(textutil.Line(cmp.Or(st.Name, st.Status))))
			}
			fmt.Fprintf(&b, "  %-*s  %s\n", nameWidth, "STATUS", "OPEN")
			for _, st := range r.Flow.Open.ByStatus {
				label := textutil.Line(cmp.Or(st.Name, st.Status))
				fmt.Fprintf(&b, "  %s  %d\n", pad(p.category(model.StatusCategory(st.Category), label), label, nameWidth), st.Count)
			}
		}
		writeDist("Age of open", r.Flow.Open.Age, true, nil)
		if r.Flow.Open.Readiness != nil {
			rd := *r.Flow.Open.Readiness
			if rd.Ready+rd.Active+rd.Blocked+rd.HumanGated+rd.Waiting+rd.Unknown > 0 {
				var parts []string
				if rd.Ready > 0 {
					parts = append(parts, fmt.Sprintf("%d ready", rd.Ready))
				}
				if rd.Active > 0 {
					parts = append(parts, fmt.Sprintf("%d active", rd.Active))
				}
				if rd.Blocked > 0 {
					parts = append(parts, fmt.Sprintf("%d blocked", rd.Blocked))
				}
				if rd.HumanGated > 0 {
					parts = append(parts, fmt.Sprintf("%d human", rd.HumanGated))
				}
				if rd.Waiting > 0 {
					parts = append(parts, fmt.Sprintf("%d waiting", rd.Waiting))
				}
				if rd.Unknown > 0 {
					parts = append(parts, fmt.Sprintf("%d unknown", rd.Unknown))
				}
				if rd.Overdue > 0 {
					parts = append(parts, fmt.Sprintf("%d overdue", rd.Overdue))
				}
				fmt.Fprintf(&b, "  %-12s  %s\n", "Readiness", strings.Join(parts, " · "))
			}
		}
		if len(r.Flow.Open.ByPriority) > 0 {
			parts := make([]string, 0, len(r.Flow.Open.ByPriority))
			for _, pr := range r.Flow.Open.ByPriority {
				name := pr.Priority
				if name == "medium" {
					name = "med"
				}
				parts = append(parts, fmt.Sprintf("%d %s", pr.Count, name))
			}
			fmt.Fprintf(&b, "  %-12s  %s\n", "Priority", strings.Join(parts, " · "))
		}
	}
	if r.Flow.Lead != nil {
		var prevP50 *int64
		if r.Flow.Previous != nil {
			prevP50 = r.Flow.Previous.LeadP50
		}
		writeDist("Lead time", *r.Flow.Lead, false, prevP50)
	}
	if r.Flow.Cycle != nil {
		var prevP50 *int64
		if r.Flow.Previous != nil {
			prevP50 = r.Flow.Previous.CycleP50
		}
		writeDist("Cycle time", *r.Flow.Cycle, false, prevP50)
	}
	if r.Flow.PastP85 != nil {
		fmt.Fprintf(&b, "  %-12s  %d active\n", "Past p85", *r.Flow.PastP85)
	}
	if r.Flow.Forecast != nil {
		fc := r.Flow.Forecast
		if fc.WeeksSlow > 0 && fc.WeeksSlow != fc.Weeks {
			fmt.Fprintf(&b, "  %-12s  %d to %d weeks at %d to %d closed a week\n", "Clears in", fc.Weeks, fc.WeeksSlow, fc.Rate, fc.RateSlow)
		} else {
			unit := "weeks"
			if fc.Weeks == 1 {
				unit = "week"
			}
			fmt.Fprintf(&b, "  %-12s  %d %s at %d closed a week\n", "Clears in", fc.Weeks, unit, fc.Rate)
		}
	}
	if r.Flow.Reopened != nil && r.Flow.Reopened.Count > 0 {
		if r.Flow.Reopened.Of > 0 {
			pct := float64(r.Flow.Reopened.Count) * 100 / float64(r.Flow.Reopened.Of)
			fmt.Fprintf(&b, "  %-12s  %d of %d (%.0f%%)\n", "Reopened", r.Flow.Reopened.Count, r.Flow.Reopened.Of, pct)
		} else {
			fmt.Fprintf(&b, "  %-12s  %d\n", "Reopened", r.Flow.Reopened.Count)
		}
	}
	if len(r.Flow.ClosedByType) > 0 {
		parts := make([]string, 0, len(r.Flow.ClosedByType))
		for _, tc := range r.Flow.ClosedByType {
			parts = append(parts, fmt.Sprintf("%d %s", tc.Count, textutil.Line(tc.Type)))
		}
		fmt.Fprintf(&b, "  %-12s  %s\n", "Closed mix", strings.Join(parts, " · "))
	}
	if len(r.Flow.ClosedByLabel) > 0 {
		parts := make([]string, 0, len(r.Flow.ClosedByLabel))
		for _, lc := range r.Flow.ClosedByLabel {
			parts = append(parts, fmt.Sprintf("%d %s", lc.Count, textutil.Line(lc.Label)))
		}
		fmt.Fprintf(&b, "  %-12s  %s\n", "Top labels", strings.Join(parts, " · "))
	}
	if r.Flow.Proof != nil {
		b.WriteString(formatCLIStatsProof(*r.Flow.Proof) + "\n")
	}
	if len(r.Flow.OpenSeries) > 0 {
		fmt.Fprintf(&b, "  %-12s  %s\n", "Open trend", formatStatsTrend(r.Flow.OpenSeries))
	}
	if len(r.Flow.ActiveSeries) > 0 {
		fmt.Fprintf(&b, "  %-12s  %s\n", "WIP trend", formatStatsTrend(r.Flow.ActiveSeries))
	}
	if len(r.Flow.InStatus) > 0 {
		nameWidth := len("TIME IN STATUS")
		for _, st := range r.Flow.InStatus {
			nameWidth = max(nameWidth, ansi.StringWidth(textutil.Line(cmp.Or(st.Name, st.Status))))
		}
		fmt.Fprintf(&b, "  %-*s  %5s  %5s\n", nameWidth, "TIME IN STATUS", "P50", "P85")
		for _, st := range r.Flow.InStatus {
			p50, p85 := "—", "—"
			if st.P50 != nil {
				p50 = stats.FormatDuration(*st.P50)
			}
			if st.P85 != nil {
				p85 = stats.FormatDuration(*st.P85)
			}
			label := textutil.Line(cmp.Or(st.Name, st.Status))
			fmt.Fprintf(&b, "  %s  %5s  %5s\n", pad(label, label, nameWidth), p50, p85)
		}
	}
	if len(r.Flow.Created) > 0 && len(r.Window.Buckets) == len(r.Flow.Created) {
		col := statsBucketColHeader(r.Window.Bucket)
		hasClosed := len(r.Flow.Closed) == len(r.Window.Buckets)
		hasCanceled := false
		if len(r.Flow.Canceled) == len(r.Window.Buckets) {
			for _, c := range r.Flow.Canceled {
				if c > 0 {
					hasCanceled = true
					break
				}
			}
		}
		if hasClosed && hasCanceled {
			fmt.Fprintf(&b, "  %-10s  %7s  %6s  %8s\n", col, "CREATED", "CLOSED", "CANCELED")
			for i, label := range r.Window.Buckets {
				fmt.Fprintf(&b, "  %-10s  %7d  %6d  %8d\n", label, r.Flow.Created[i], r.Flow.Closed[i], r.Flow.Canceled[i])
			}
		} else if hasClosed {
			fmt.Fprintf(&b, "  %-10s  %7s  %6s\n", col, "CREATED", "CLOSED")
			for i, label := range r.Window.Buckets {
				fmt.Fprintf(&b, "  %-10s  %7d  %6d\n", label, r.Flow.Created[i], r.Flow.Closed[i])
			}
		} else {
			fmt.Fprintf(&b, "  %-10s  %s\n", col, "CREATED")
			for i, label := range r.Window.Buckets {
				fmt.Fprintf(&b, "  %-10s  %d\n", label, r.Flow.Created[i])
			}
		}
		if hasClosed {
			totalCreated, totalClosed, totalCanceled := 0, 0, 0
			for _, c := range r.Flow.Created {
				totalCreated += c
			}
			for _, c := range r.Flow.Closed {
				totalClosed += c
			}
			for _, c := range r.Flow.Canceled {
				totalCanceled += c
			}
			net := totalCreated - totalClosed
			netStr := "0"
			if net > 0 {
				netStr = fmt.Sprintf("+%d", net)
			} else if net < 0 {
				netStr = fmt.Sprintf("%d", net)
			}
			line := fmt.Sprintf("  %-12s  +%d / -%d · net %s", "Net flow", totalCreated, totalClosed, netStr)
			if totalCanceled > 0 {
				line += fmt.Sprintf(" · %d canceled", totalCanceled)
			}
			b.WriteString(line + "\n")
		}
	}
	if len(r.Flow.Assignees) > 0 && !stats.HasSingleAssigneeFilter(r.Flow.Query) {
		hasAssigned := false
		for _, a := range r.Flow.Assignees {
			if !a.Unassigned {
				hasAssigned = true
				break
			}
		}
		if hasAssigned {
			nameWidth := len("ASSIGNEE")
			labels := make([]string, len(r.Flow.Assignees))
			for i, a := range r.Flow.Assignees {
				lbl := textutil.Line(cmp.Or(a.Name, a.Assignee))
				if a.Unassigned {
					lbl = "unassigned"
				} else if a.Me {
					lbl += "  me"
				}
				labels[i] = lbl
				nameWidth = max(nameWidth, ansi.StringWidth(lbl))
			}
			fmt.Fprintf(&b, "  %-*s  %4s  %6s  %7s  %6s  %5s\n", nameWidth, "ASSIGNEE", "OPEN", "ACTIVE", "BLOCKED", "CLOSED", "CYCLE")
			for i, a := range r.Flow.Assignees {
				cyc := "—"
				if a.Cycle != nil {
					cyc = stats.FormatDuration(*a.Cycle)
				}
				fmt.Fprintf(&b, "  %s  %4d  %6d  %7d  %6d  %5s\n", pad(labels[i], labels[i], nameWidth), a.Open, a.Active, a.Blocked, a.Closed, cyc)
			}
		}
	}

	// Reviews
	if r.Reviews.Status == stats.StatusUnavailable || len(r.Reviews.Forges) == 0 {
		panelHeader("Reviews", statusNote(r.Reviews.Status, r.Reviews.Reason))
	} else {
		for _, forge := range r.Reviews.Forges {
			st := cmp.Or(forge.Status, r.Reviews.Status)
			rsn := forge.Reason
			if forge.Status == "" {
				rsn = r.Reviews.Reason
			}
			right := ""
			if st != stats.StatusOK && st != "" {
				right = statusNote(st, rsn)
			} else {
				mergedTotal := 0
				for _, n := range forge.Merged {
					mergedTotal += n
				}
				right = fmt.Sprintf("%d merged", mergedTotal)
				if forge.Previous != nil {
					if d := formatStatsDelta(int64(mergedTotal), int64(forge.Previous.Merged)); d != "" {
						right += " " + d
					}
				}
				if forge.Bot != nil && forge.Bot.Merged > 0 {
					right += fmt.Sprintf(" (%d bot)", forge.Bot.Merged)
				}
			}
			panelHeader("Reviews · "+forge.Name, right)
			if st == stats.StatusUnavailable {
				continue
			}
			if len(r.Window.Buckets) > 0 && len(r.Window.Buckets) == len(forge.Opened) {
				col := statsBucketColHeader(r.Window.Bucket)
				fmt.Fprintf(&b, "  %-10s  %6s  %6s  %6s\n", col, "OPENED", "MERGED", "CLOSED")
				for i, label := range r.Window.Buckets {
					m, c := 0, 0
					if i < len(forge.Merged) {
						m = forge.Merged[i]
					}
					if i < len(forge.ClosedUnmerged) {
						c = forge.ClosedUnmerged[i]
					}
					fmt.Fprintf(&b, "  %-10s  %6d  %6d  %6d\n", label, forge.Opened[i], m, c)
				}
			}
			if forge.FirstReview != nil && forge.FirstReview.N > 0 {
				p50Part := "p50 " + stats.FormatDuration(*forge.FirstReview.P50)
				if forge.Previous != nil && forge.Previous.FirstReviewP50 != nil {
					if d := formatStatsDelta(*forge.FirstReview.P50, *forge.Previous.FirstReviewP50); d != "" {
						p50Part += " " + d
					}
				}
				line := fmt.Sprintf("  First review     %s  p85 %s", p50Part, stats.FormatDuration(*forge.FirstReview.P85))
				if forge.FirstReview.Unknown > 0 {
					line += fmt.Sprintf("  %d unknown", forge.FirstReview.Unknown)
				}
				b.WriteString(line + "\n")
			}
			if forge.Merge != nil && forge.Merge.N > 0 {
				p50Part := "p50 " + stats.FormatDuration(*forge.Merge.P50)
				if forge.Previous != nil && forge.Previous.MergeP50 != nil {
					if d := formatStatsDelta(*forge.Merge.P50, *forge.Previous.MergeP50); d != "" {
						p50Part += " " + d
					}
				}
				line := fmt.Sprintf("  Merge            %s  p85 %s", p50Part, stats.FormatDuration(*forge.Merge.P85))
				if forge.Merge.Unknown > 0 {
					line += fmt.Sprintf("  %d unknown", forge.Merge.Unknown)
				}
				b.WriteString(line + "\n")
			}
			if forge.Size != nil && (forge.Size.N > 0 || forge.Size.Unknown > 0) {
				if forge.Size.N > 0 {
					line := fmt.Sprintf("  PR size          p50 %d  p85 %d lines", *forge.Size.P50, *forge.Size.P85)
					if forge.Size.Unknown > 0 {
						line += fmt.Sprintf("  %d unknown", forge.Size.Unknown)
					}
					b.WriteString(line + "\n")
				} else {
					fmt.Fprintf(&b, "  PR size          —  %d unknown\n", forge.Size.Unknown)
				}
			}
			if forge.ChangesRequested != nil && forge.ChangesRequested.Of > 0 {
				pct := float64(forge.ChangesRequested.Count) * 100 / float64(forge.ChangesRequested.Of)
				fmt.Fprintf(&b, "  Changes req      %d of %d (%.0f%%)\n", forge.ChangesRequested.Count, forge.ChangesRequested.Of, pct)
			}
			if forge.Unreviewed != nil {
				line := fmt.Sprintf("  Unreviewed       %d open", forge.Unreviewed.Count)
				if forge.Unreviewed.Count > 0 && forge.Unreviewed.Oldest != nil {
					line += " · oldest " + stats.FormatDuration(*forge.Unreviewed.Oldest)
				}
				b.WriteString(line + "\n")
			}
			if summary := openHealthText(forge.OpenHealth, forge.Unreviewed == nil); summary != "" {
				fmt.Fprintf(&b, "  Open PRs         %s\n", summary)
			}
			if len(forge.ClosedUnmerged) > 0 {
				closedTotal := 0
				for _, n := range forge.ClosedUnmerged {
					closedTotal += n
				}
				if forge.Bot != nil && forge.Bot.ClosedUnmerged > 0 {
					fmt.Fprintf(&b, "  Closed unmerged  %d (%d bot)\n", closedTotal, forge.Bot.ClosedUnmerged)
				} else {
					fmt.Fprintf(&b, "  Closed unmerged  %d\n", closedTotal)
				}
			}
			if len(forge.Reviewers) > 0 {
				nameW := len("REVIEWER")
				labels := make([]string, len(forge.Reviewers))
				for i, rev := range forge.Reviewers {
					lbl := textutil.Line(rev.Login)
					if rev.Me {
						lbl += "  me"
					}
					if rev.Bot {
						lbl += "  bot"
					}
					labels[i] = lbl
					nameW = max(nameW, ansi.StringWidth(lbl))
				}
				fmt.Fprintf(&b, "  %-*s  %8s  %8s  %7s  %8s  %12s  %s\n", nameW, "REVIEWER", "REVIEWED", "APPROVED", "CHANGES", "COMMENTS", "FIRST REVIEW", "WAITING")
				for i, rev := range forge.Reviewers {
					fr := "—"
					if rev.FirstReview != nil {
						fr = stats.FormatDuration(*rev.FirstReview)
					}
					wait := ""
					if rev.Waiting != nil && rev.Waiting.Count > 0 {
						wait = fmt.Sprintf("%d", rev.Waiting.Count)
						if rev.Waiting.Oldest != nil {
							wait += " · " + stats.FormatDuration(*rev.Waiting.Oldest)
						}
					}
					fmt.Fprintf(&b, "  %-*s  %8d  %8d  %7d  %8d  %12s  %s\n", nameW, labels[i], rev.Reviewed, rev.Approved, rev.ChangesRequested, rev.Comments, fr, wait)
				}
			}
			if len(forge.Authors) > 0 {
				nameW := len("AUTHOR")
				labels := make([]string, len(forge.Authors))
				for i, a := range forge.Authors {
					lbl := textutil.Line(a.Login)
					if a.Me {
						lbl += "  me"
					}
					if a.Bot {
						lbl += "  bot"
					}
					labels[i] = lbl
					nameW = max(nameW, ansi.StringWidth(lbl))
				}
				fmt.Fprintf(&b, "  %-*s  %4s  %6s  %6s  %6s  %7s\n", nameW, "AUTHOR", "OPEN", "OPENED", "MERGED", "MERGE", "SIZE")
				for i, a := range forge.Authors {
					mg := "—"
					if a.Merge != nil {
						mg = stats.FormatDuration(*a.Merge)
					}
					sz := "—"
					if a.SizeP50 != nil {
						sz = fmt.Sprintf("%d", *a.SizeP50)
					}
					fmt.Fprintf(&b, "  %-*s  %4d  %6d  %6d  %6s  %7s\n", nameW, labels[i], a.Open, a.Opened, a.Merged, mg, sz)
				}
			}
		}
	}

	// Activity
	if r.Activity.Status == stats.StatusUnavailable || len(r.Activity.Repos) == 0 {
		panelHeader("Activity", statusNote(r.Activity.Status, r.Activity.Reason))
	} else {
		multi := len(r.Activity.Repos) > 1
		for _, repo := range r.Activity.Repos {
			title := "Activity"
			if multi && repo.Name != "" && repo.Branch != "" {
				title += " · " + repo.Name + " · " + repo.Branch
			} else if repo.Branch != "" {
				title += " · " + repo.Branch
			} else if repo.Name != "" {
				title += " · " + repo.Name
			}
			var right string
			if r.Activity.Status != stats.StatusOK && r.Activity.Status != "" {
				right = statusNote(r.Activity.Status, r.Activity.Reason)
			} else {
				total := 0
				for _, n := range repo.Commits {
					total += n
				}
				right = fmt.Sprintf("%d commits", total)
				if repo.Previous != nil {
					if d := formatStatsDelta(int64(total), int64(repo.Previous.Commits)); d != "" {
						right += " " + d
					}
				}
			}
			panelHeader(title, right)
			if len(r.Window.Buckets) > 0 && len(r.Window.Buckets) == len(repo.Commits) {
				col := statsBucketColHeader(r.Window.Bucket)
				fmt.Fprintf(&b, "  %-10s  %7s  %7s  %7s\n", col, "COMMITS", "ADDED", "REMOVED")
				for i, label := range r.Window.Buckets {
					add, rem := 0, 0
					if i < len(repo.Added) {
						add = repo.Added[i]
					}
					if i < len(repo.Removed) {
						rem = repo.Removed[i]
					}
					fmt.Fprintf(&b, "  %-10s  %7d  %7d  %7d\n", label, repo.Commits[i], add, rem)
				}
			}
			if len(repo.Authors) > 0 {
				nameW := len("AUTHOR")
				labels := make([]string, len(repo.Authors))
				for i, a := range repo.Authors {
					lbl := textutil.Line(a.Name)
					if a.Me {
						lbl += "  me"
					}
					labels[i] = lbl
					nameW = max(nameW, ansi.StringWidth(lbl))
				}
				fmt.Fprintf(&b, "  %-*s  %7s  %4s  %7s  %7s\n", nameW, "AUTHOR", "COMMITS", "DAYS", "ADDED", "REMOVED")
				for i, a := range repo.Authors {
					fmt.Fprintf(&b, "  %-*s  %7d  %4d  %7d  %7d\n", nameW, labels[i], a.Commits, a.ActiveDays, a.Added, a.Removed)
				}
			}
			if len(repo.Areas) > 0 {
				pathW := len("AREA")
				for _, ar := range repo.Areas {
					pathW = max(pathW, ansi.StringWidth(textutil.Line(ar.Path)))
				}
				fmt.Fprintf(&b, "  %-*s  %7s  %7s  %7s\n", pathW, "AREA", "COMMITS", "ADDED", "REMOVED")
				for _, ar := range repo.Areas {
					fmt.Fprintf(&b, "  %-*s  %7d  %7d  %7d\n", pathW, textutil.Line(ar.Path), ar.Commits, ar.Added, ar.Removed)
				}
			}
		}
	}

	// Agents

	agentsTitle := "Agents"
	if r.Agents.Host != "" {
		agentsTitle += " · this host (" + r.Agents.Host + ")"
	}
	if r.Agents.Status != stats.StatusOK {
		panelHeader(agentsTitle, statusNote(r.Agents.Status, r.Agents.Reason))
	} else {
		summary := fmt.Sprintf("%d closed", r.Agents.Closed)
		if r.Agents.Unknown > 0 {
			summary += fmt.Sprintf(" · %d unknown", r.Agents.Unknown)
		}
		panelHeader(agentsTitle, summary)
	}
	if r.Agents.Status != stats.StatusUnavailable {
		if r.Agents.Sessions != nil {
			var parts []string
			if r.Agents.Sessions.P50 != nil {
				parts = append(parts, fmt.Sprintf("p50 %d", *r.Agents.Sessions.P50))
			}
			if r.Agents.Sessions.P85 != nil {
				parts = append(parts, fmt.Sprintf("p85 %d", *r.Agents.Sessions.P85))
			}
			parts = append(parts, fmt.Sprintf("one session %.0f%%", r.Agents.Sessions.Single*100))
			fmt.Fprintf(&b, "  Sessions per item  %s\n", strings.Join(parts, "  "))
		}
		if r.Agents.HandedOver != nil {
			fmt.Fprintf(&b, "  Handed over  %d of %d\n", r.Agents.HandedOver.Count, r.Agents.HandedOver.Of)
		}
		if r.Agents.Independent != nil && r.Agents.Independent.Of > 0 {
			pct := float64(r.Agents.Independent.Count) * 100 / float64(r.Agents.Independent.Of)
			fmt.Fprintf(&b, "  Verified independently  %d of %d (%.0f%%)\n", r.Agents.Independent.Count, r.Agents.Independent.Of, pct)
		}
		if r.Agents.Concurrency != nil && r.Agents.Concurrency.N > 0 {
			fmt.Fprintf(&b, "  Concurrency  peak %d  p50 %d  p85 %d\n", r.Agents.Concurrency.Peak, r.Agents.Concurrency.P50, r.Agents.Concurrency.P85)
		}
		if r.Agents.HumanWait != nil && r.Agents.HumanWait.N > 0 {
			fmt.Fprintf(&b, "  Human gate wait  %s\n", formatStatsDist(*r.Agents.HumanWait))
		}
		if len(r.Agents.Kinds) > 0 {
			nameWidth := len("AGENT")
			hasClaims := false
			for _, k := range r.Agents.Kinds {
				nameWidth = max(nameWidth, ansi.StringWidth(textutil.Line(k.Agent)))
				if k.ClaimToDone != nil {
					hasClaims = true
				}
			}
			if hasClaims {
				fmt.Fprintf(&b, "  %-*s  %6s  %s\n", nameWidth, "AGENT", "CLOSED", "CLAIM TO DONE")
			} else {
				fmt.Fprintf(&b, "  %-*s  %6s\n", nameWidth, "AGENT", "CLOSED")
			}
			for _, k := range r.Agents.Kinds {
				label := textutil.Line(k.Agent)
				if hasClaims {
					ctd := "—"
					if k.ClaimToDone != nil {
						ctd = formatStatsDist(*k.ClaimToDone)
					}
					fmt.Fprintf(&b, "  %-*s  %6d  %s\n", nameWidth, label, k.Closed, ctd)
				} else {
					fmt.Fprintf(&b, "  %-*s  %6d\n", nameWidth, label, k.Closed)
				}
			}
		}
	}

	_, err := io.WriteString(out, b.String())
	return err
}

func formatCLIStatsProof(p stats.FlowProof) string {
	sum := func(vs []int) int {
		t := 0
		for _, v := range vs {
			t += v
		}
		return t
	}
	ran := sum(p.Observed.Ran)
	total := ran + sum(p.Observed.Claimed) + sum(p.Observed.Missing)
	ranStr := "ran —"
	if total > 0 && p.Observed.Share != nil {
		ranStr = fmt.Sprintf("ran %d%% (%d/%d)", int(math.Round(*p.Observed.Share*100)), ran, total)
	}
	of := sum(p.Proved.Of)
	unknown := sum(p.Proved.Unknown)
	var provedStr string
	if of > 0 && p.Proved.Share != nil {
		provedStr = fmt.Sprintf("proved %d%%", int(math.Round(*p.Proved.Share*100)))
		if unknown > 0 {
			provedStr += fmt.Sprintf(" (%d unknown)", unknown)
		}
		if p.Proved.Status == stats.StatusPartial {
			provedStr += " partial"
		}
	} else {
		switch {
		case p.Proved.Status == stats.StatusPartial:
			provedStr = "proved partial"
		case unknown > 0:
			provedStr = fmt.Sprintf("proved — (%d unknown)", unknown)
		default:
			provedStr = "proved —"
		}
	}
	return fmt.Sprintf("  %-12s  %s  %s", "Proof", ranStr, provedStr)
}

func formatStatsDist(d stats.Dist) string {
	if d.N == 0 {
		if d.Unknown > 0 {
			return fmt.Sprintf("—  %d unknown", d.Unknown)
		}
		return "—"
	}
	line := fmt.Sprintf("p50 %s  p85 %s", stats.FormatDuration(*d.P50), stats.FormatDuration(*d.P85))
	if d.Unknown > 0 {
		line += fmt.Sprintf("  %d unknown", d.Unknown)
	}
	return line
}

func statsBucketColHeader(bucket string) string {
	switch bucket {
	case stats.BucketWeek:
		return "WEEK TO"
	case stats.BucketFourWeek:
		return "4W TO"
	default:
		return "DAY"
	}
}

func formatStatsDelta(cur, prev int64) string {
	if prev <= 0 {
		return ""
	}
	pct := int64(math.Round(float64(cur-prev) * 100 / float64(prev)))
	if pct > 0 {
		return fmt.Sprintf("(+%d%%)", pct)
	}
	return fmt.Sprintf("(%d%%)", pct)
}

func formatStatsTrend(series []int) string {
	if len(series) == 0 {
		return ""
	}
	blocks := []rune{'▁', '▂', '▃', '▄', '▅', '▆', '▇', '█'}
	minVal, maxVal := series[0], series[0]
	for _, v := range series[1:] {
		if v < minVal {
			minVal = v
		}
		if v > maxVal {
			maxVal = v
		}
	}
	var spark strings.Builder
	for _, v := range series {
		var idx int
		switch {
		case maxVal == 0:
			idx = 0
		case minVal == maxVal:
			idx = 3
		default:
			idx = ((v-minVal)*7 + (maxVal-minVal)/2) / (maxVal - minVal)
			idx = max(0, min(7, idx))
		}
		spark.WriteRune(blocks[idx])
	}
	return fmt.Sprintf("%d → %d   %s", series[0], series[len(series)-1], spark.String())
}

func openHealthText(h *stats.OpenPRHealth, includeUnreviewed bool) string {
	if h == nil {
		return ""
	}
	var parts []string
	if includeUnreviewed && h.Unreviewed > 0 {
		parts = append(parts, fmt.Sprintf("%d unreviewed", h.Unreviewed))
	}
	if h.ApprovedWaitingMerge > 0 {
		parts = append(parts, fmt.Sprintf("%d approved", h.ApprovedWaitingMerge))
	}
	if h.ChangesRequested > 0 {
		parts = append(parts, fmt.Sprintf("%d changes", h.ChangesRequested))
	}
	if h.FailingChecks > 0 {
		parts = append(parts, fmt.Sprintf("%d failing", h.FailingChecks))
	}
	if h.Draft > 0 {
		parts = append(parts, fmt.Sprintf("%d draft", h.Draft))
	}
	return strings.Join(parts, " · ")
}
