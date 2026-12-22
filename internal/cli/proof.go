package cli

import (
	"cmp"
	"fmt"
	"io"
	"strings"

	"github.com/brettinternet/backlog/internal/changes"
	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/textutil"
)

func writeProof(out io.Writer, res engine.ProofResult) error {
	var b strings.Builder
	summary := formatProofSummary(res.Summary)
	headerParts := []string{"**Proof** " + textutil.Line(res.Item.ID)}
	if len(res.Changes) == 1 {
		headerParts = append(headerParts, formatProofChange(res.Changes[0]))
	}
	if summary != "" {
		headerParts = append(headerParts, summary)
	}
	b.WriteString(strings.Join(headerParts, " · "))
	b.WriteByte('\n')

	if len(res.Changes) > 1 {
		b.WriteByte('\n')
		for _, c := range res.Changes {
			b.WriteString("- ")
			b.WriteString(formatProofChange(c))
			b.WriteByte('\n')
		}
	}

	if len(res.Entries) > 0 {
		b.WriteString("\n| | Entry | Evidence |\n| --- | --- | --- |\n")
		for _, e := range res.Entries {
			fmt.Fprintf(&b, "| %s | %s | %s |\n",
				proofEntryStatus(e),
				gfmTableText(e.Text),
				formatProofEvidence(e),
			)
		}
		for _, r := range res.Runs {
			fmt.Fprintf(&b, "| ran | (run) | %s |\n", formatProofRun(r, true))
		}
	} else if len(res.Runs) > 0 {
		b.WriteByte('\n')
		for _, r := range res.Runs {
			b.WriteString("ran ")
			b.WriteString(formatProofRun(r, false))
			b.WriteByte('\n')
		}
	}

	_, err := io.WriteString(out, b.String())
	return err
}

func formatProofChange(c engine.ProofChange) string {
	label := gfmCodeSpan(cmp.Or(c.Label, c.ID))
	if c.Head != "" {
		head := model.ShortCommit(c.Head)
		if head == "" {
			head = c.Head
		}
		label += " at " + gfmCodeSpan(head)
	}
	parts := []string{label}
	switch c.State {
	case changes.StateUnknown, changes.StateStale:
		state := c.State
		if c.Reason != "" {
			state += " (" + textutil.Line(c.Reason) + ")"
		}
		parts = append(parts, state)
	case changes.StateMerged, changes.StateClosed, changes.StateDraft:
		parts = append(parts, c.State)
	}
	if c.Checks != "" {
		parts = append(parts, "checks "+textutil.Line(c.Checks))
	}
	if c.Tour != nil {
		if c.Tour.Stale {
			parts = append(parts, "tour stale")
		} else {
			parts = append(parts, "tour current")
		}
	}
	return strings.Join(parts, " · ")
}

func formatProofSummary(s engine.ProofSummary) string {
	var parts []string
	if s.Ran > 0 {
		parts = append(parts, fmt.Sprintf("%d ran", s.Ran))
	}
	if s.Claimed > 0 {
		parts = append(parts, fmt.Sprintf("%d claimed", s.Claimed))
	}
	if s.Stale > 0 {
		parts = append(parts, fmt.Sprintf("%d stale", s.Stale))
	}
	if s.Unknown > 0 {
		parts = append(parts, fmt.Sprintf("%d unknown", s.Unknown))
	}
	if s.Missing > 0 {
		parts = append(parts, fmt.Sprintf("%d missing", s.Missing))
	}
	return strings.Join(parts, " · ")
}

func proofEntryStatus(e engine.ProofEntry) string {
	if !e.Checked {
		return "unchecked"
	}
	if e.Proof == nil {
		return "missing"
	}
	parts := []string{string(e.Proof.Kind)}
	if e.Proof.State == model.EvidenceStale || e.Proof.State == model.EvidenceUnknown {
		parts = append(parts, string(e.Proof.State))
	}
	if e.Proof.Independent {
		parts = append(parts, "independent")
	}
	return strings.Join(parts, ", ")
}

func formatProofEvidence(e engine.ProofEntry) string {
	if e.Proof == nil {
		return ""
	}
	p := e.Proof
	var parts []string
	if p.Kind == model.EvidenceRan {
		parts = append(parts, gfmTableCodeSpan(p.Command))
		if p.Note != "" {
			parts = append(parts, gfmTableCodeSpan(p.Note))
		}
	} else if p.Note != "" {
		parts = append(parts, gfmTableCodeSpan(p.Note))
	}
	if p.State == model.EvidenceStale || p.State == model.EvidenceUnknown {
		if p.Commit != "" {
			parts = append(parts, "at "+gfmTableCodeSpan(p.Commit))
		}
		if p.State == model.EvidenceUnknown && p.Reason != "" {
			parts = append(parts, "("+gfmTableText(p.Reason)+")")
		}
	}
	return strings.Join(parts, " ")
}

func formatProofRun(r engine.ProofRun, inTable bool) string {
	code := gfmCodeSpan
	text := textutil.Line
	if inTable {
		code = gfmTableCodeSpan
		text = gfmTableText
	}
	out := code(r.Command)
	if r.Commit != "" {
		out += " at " + code(r.Commit)
	} else if r.Reason != "" {
		out += " (" + text(r.Reason) + ")"
	}
	return out
}

func gfmTableText(raw string) string {
	return strings.ReplaceAll(textutil.Line(raw), "|", `\|`)
}

func gfmTableCodeSpan(raw string) string {
	return wrapCodeSpan(strings.ReplaceAll(textutil.Line(raw), "|", `\|`))
}

func gfmCodeSpan(raw string) string {
	return wrapCodeSpan(textutil.Line(raw))
}

// wrapCodeSpan wraps s in a GFM-safe inline code span using N+1 backticks
// where N is the longest contiguous run of backticks in s.
func wrapCodeSpan(s string) string {
	maxRun, cur := 0, 0
	for i := 0; i < len(s); i++ {
		if s[i] == '`' {
			cur++
			if cur > maxRun {
				maxRun = cur
			}
		} else {
			cur = 0
		}
	}
	fence := strings.Repeat("`", maxRun+1)
	pad := false
	if len(s) > 0 {
		first, last := s[0], s[len(s)-1]
		if first == '`' || last == '`' {
			pad = true
		} else if first == ' ' && last == ' ' && strings.Trim(s, " ") != "" {
			pad = true
		}
	}
	if pad {
		return fence + " " + s + " " + fence
	}
	return fence + s + fence
}
