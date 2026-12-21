package query

import "strings"

// SplitState separates terms about an item's current workflow state from the
// rest of the query (stats.md "Population"). StatusOnly holds the subset of
// state terms that depend only on status or category (status:, category:, and
// is:open/closed), which board columns use to decide which empty columns to
// keep.
func (q Query) SplitState() (state, statusOnly, rest Query) {
	rest.Sort = q.Sort
	rest.Group = q.Group
	rest.GroupPos = q.GroupPos
	for _, term := range q.Terms {
		switch term.Field {
		case "status", "category":
			state.Terms = append(state.Terms, term)
			statusOnly.Terms = append(statusOnly.Terms, term)
		case "claimed":
			state.Terms = append(state.Terms, term)
		case "is":
			var stateVals, restVals []Value
			allStatusOnly := len(term.Values) > 0
			for _, v := range term.Values {
				if isStateValue(v.Text) {
					stateVals = append(stateVals, v)
				} else {
					restVals = append(restVals, v)
				}
				if !isStatusOnlyValue(v.Text) {
					allStatusOnly = false
				}
			}
			if allStatusOnly {
				state.Terms = append(state.Terms, term)
				statusOnly.Terms = append(statusOnly.Terms, term)
				continue
			}
			if len(stateVals) > 0 {
				t := term
				t.Values = stateVals
				state.Terms = append(state.Terms, t)
			}
			if len(restVals) > 0 {
				t := term
				t.Values = restVals
				rest.Terms = append(rest.Terms, t)
			}
		default:
			rest.Terms = append(rest.Terms, term)
		}
	}
	return state, statusOnly, rest
}

func isStatusOnlyValue(text string) bool {
	return strings.EqualFold(text, "open") || strings.EqualFold(text, "closed")
}

func isStateValue(text string) bool {
	switch strings.ToLower(text) {
	case "open", "closed", "ready", "blocked", "waiting", "unknown", "claimed", "pending":
		return true
	}
	return false
}

// String formats the query in canonical query-language syntax.
func (q Query) String() string {
	parts := make([]string, 0, len(q.Terms)+2)
	for _, t := range q.Terms {
		parts = append(parts, formatTerm(t))
	}
	if len(q.Sort) > 0 {
		keys := make([]string, len(q.Sort))
		for i, k := range q.Sort {
			if k.Desc {
				keys[i] = "-" + k.Field
			} else {
				keys[i] = k.Field
			}
		}
		parts = append(parts, "sort:"+strings.Join(keys, ","))
	}
	if q.Group != "" {
		parts = append(parts, "group:"+q.Group)
	}
	return strings.Join(parts, " ")
}

func formatTerm(t Term) string {
	var b strings.Builder
	if t.Negated {
		b.WriteByte('-')
	}
	if t.Field != "" {
		b.WriteString(t.Field)
		b.WriteByte(':')
	}
	for i, v := range t.Values {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(v.Op)
		b.WriteString(formatValue(v.Text, t.Field != ""))
	}
	return b.String()
}

func formatValue(text string, hasField bool) string {
	needsQuote := text == ""
	if !hasField && (text == "|" || text == "||" || text == "&" || text == "&&" || strings.HasPrefix(text, "-")) {
		needsQuote = true
	}
	for _, r := range text {
		if r <= ' ' || r == '"' || r == '\\' || (hasField && r == ',') || (!hasField && r == ':') {
			needsQuote = true
			break
		}
	}
	if !needsQuote {
		return text
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range text {
		if r == '"' || r == '\\' {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	b.WriteByte('"')
	return b.String()
}
