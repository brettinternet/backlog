// Package engine computes source-independent projections over loaded items.
package engine

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/query"
)

type Readiness string

const (
	Ready      Readiness = "ready"
	Blocked    Readiness = "blocked"
	Waiting    Readiness = "waiting"
	Unknown    Readiness = "unknown"
	Ineligible Readiness = "ineligible"
)

type Claim string

const (
	ClaimNone    Claim = "none"
	ClaimMine    Claim = "mine"
	ClaimOthers  Claim = "others"
	ClaimUnknown Claim = "unknown"
)

// Input contains a complete loaded snapshot and resolved configuration. Missing
// targets are unknown even when a source's load was otherwise complete. Stale
// marks individual cached targets whose freshness cannot be established.
// No input maps or items are modified. Refs with an empty source are local to
// the referring item. Claims are ignored unless Coordination is enabled.
type Input struct {
	Projects        map[string]project.Config // Per-item policy in a composed workspace.
	Items           []model.Item
	Config          project.ReadyConfig
	Me              map[string]string // source ID to the caller's assignee value there
	Archived, Stale map[model.Ref]bool
	Coordination    bool
	Claims          map[model.Ref]Claim
	Sprints         []model.Sprint // catalog for ready.sprint
	// Sources are keyed like item refs; ready.sprint gates only sprint sources.
	Sources []project.SourceConfig
	// ExternalBlockers supplies read-only cross-project blocker targets loaded
	// from sibling workspace projects during single-project readiness checks.
	// They are never ranked, returned, or counted as local items.
	ExternalBlockers map[model.Ref]model.Item
}
type Reason struct {
	Code   string            `json:"code"`
	Refs   []model.Ref       `json:"refs,omitempty"`
	Values []string          `json:"values,omitempty"`
	names  map[string]string // display names of opaque Values, for text only
}
type Explanation struct {
	Ref           model.Ref      `json:"ref"`
	Readiness     Readiness      `json:"readiness"`
	Reasons       []Reason       `json:"reasons"`
	Priority      model.Priority `json:"priority"`
	Rank          string         `json:"rank,omitempty"`
	UnblockImpact int            `json:"unblockImpact"`
	Unblocks      []model.Ref    `json:"unblocks,omitempty"` // first two in natural order
}
type ReadinessSummary struct {
	ReadyUnclaimed    int `json:"readyUnclaimed"`
	ActiveClaims      int `json:"activeClaims"`
	BlockedByInFlight int `json:"blockedByInFlight"`
	BlockedExternally int `json:"blockedExternally"`
}
type Result struct {
	Items      []Explanation    `json:"items"`            // all items in ranking order
	Candidates []model.Ref      `json:"candidates"`       // ready items in the same order
	Summary    ReadinessSummary `json:"summary"`          // readiness counts over open items
	Cycles     [][]model.Ref    `json:"cycles,omitempty"` // blocked-by strongly connected components
}

// Evaluate computes readiness and a total order, including excluded items.
// Impact walks only open dependents, with a reusable visited array; it stores
// counts and a bounded preview, not a quadratic transitive-closure matrix.
func Evaluate(in Input) Result {
	out, deps, reverse, extUnsatisfied := assessWithExternal(in)
	out.Summary = summarize(in, out.Items, deps, extUnsatisfied)
	return rank(in, out, deps, reverse)
}

func assess(in Input) (Result, [][]int, [][]int) {
	out, deps, reverse, _ := assessWithExternal(in)
	return out, deps, reverse
}

func assessWithExternal(in Input) (Result, [][]int, [][]int, []bool) {
	n := len(in.Items)
	index := make(map[model.Ref]int, n)
	for i, item := range in.Items {
		key := canonical(item.Ref)
		if _, exists := index[key]; exists {
			index[key] = -1
		} else {
			index[key] = i
		}
	}
	externalIndex := make(map[model.Ref]model.Item, len(in.ExternalBlockers))
	externalAmbiguous := map[model.Ref]bool{}
	for ref, item := range in.ExternalBlockers {
		key := canonical(ref)
		if _, exists := externalIndex[key]; exists {
			externalAmbiguous[key] = true
		} else {
			item.Ref = ref
			externalIndex[key] = item
		}
	}
	// resolve qualifies a source-local ref and returns its index, or -1 when
	// it is missing or ambiguous.
	resolve := func(ref model.Ref, owner model.Ref) (model.Ref, int) {
		if ref.Source == "" {
			ref.Source = owner.Source
		}
		if i, ok := index[canonical(ref)]; ok {
			return ref, i
		}
		return ref, -1
	}
	deps, reverse, children := make([][]int, n), make([][]int, n), make([][]int, n)
	extDeps := make([][]model.Item, n)
	extUnsatisfied := make([]bool, n)
	missing, missingChildren := make([][]model.Ref, n), make([][]model.Ref, n)
	for i, item := range in.Items {
		for _, ref := range item.BlockedBy {
			ref, j := resolve(ref, item.Ref)
			if j < 0 {
				key := canonical(ref)
				if target, ok := externalIndex[key]; ok && !externalAmbiguous[key] {
					extDeps[i] = append(extDeps[i], target)
					continue
				}
				missing[i] = append(missing[i], ref)
				continue
			}
			deps[i] = append(deps[i], j)
			reverse[j] = append(reverse[j], i)
		}
		for _, ref := range item.Children {
			if ref, j := resolve(ref, item.Ref); j < 0 {
				missingChildren[i] = append(missingChildren[i], ref)
			} else {
				children[i] = append(children[i], j)
			}
		}
		if item.Parent != nil {
			if _, j := resolve(*item.Parent, item.Ref); j >= 0 {
				children[j] = append(children[j], i)
			}
		}
	}
	out := Result{Items: make([]Explanation, n), Candidates: []model.Ref{}}
	sprints := query.Snapshot{Sprints: in.Sprints}
	sprintSources := map[string]bool{}
	for _, source := range in.Sources {
		sprintSources[source.ID] = source.Sprints()
	}
	for i, item := range in.Items {
		config, coordination := in.Config, in.Coordination
		if p, ok := in.Projects[item.Project]; ok {
			config, coordination = p.Ready, p.Coordination.Enabled()
		}
		e := Explanation{Ref: item.Ref, Readiness: Ready, Reasons: []Reason{}, Priority: item.Priority, Rank: item.Rank}
		add := func(code string, refs []model.Ref, values []string) {
			slices.SortFunc(refs, compareRef)
			refs = slices.Compact(refs)
			slices.Sort(values)
			values = slices.Compact(values)
			e.Reasons = append(e.Reasons, Reason{Code: code, Refs: refs, Values: values})
		}
		if in.Stale[item.Ref] {
			add("stale", nil, nil)
		}
		if in.Archived[item.Ref] {
			add("archived", nil, nil)
		}
		if !slices.Contains(config.Statuses, string(item.Category)) {
			add("status", nil, []string{string(item.Category)})
		}
		if config.SkipContainers {
			open := slices.Clone(missingChildren[i])
			for _, j := range children[i] {
				if !closed(in.Items[j]) && !in.Archived[in.Items[j].Ref] {
					open = append(open, in.Items[j].Ref)
				}
			}
			if len(open) > 0 {
				add("container", open, nil)
			}
		}
		var blockers, unknown []model.Ref
		unknown = append(unknown, missing[i]...)
		for _, j := range deps[i] {
			target := in.Items[j]
			if in.Stale[target.Ref] {
				unknown = append(unknown, target.Ref)
			} else if !slices.Contains(config.SatisfiedBy, string(target.Category)) {
				blockers = append(blockers, target.Ref)
			}
		}
		for _, target := range extDeps[i] {
			if in.Stale[target.Ref] || in.Archived[target.Ref] {
				unknown = append(unknown, target.Ref)
			} else if !slices.Contains(config.SatisfiedBy, string(target.Category)) {
				blockers = append(blockers, target.Ref)
				extUnsatisfied[i] = true
			}
		}
		if len(blockers) > 0 {
			add("blocker", blockers, nil)
		}
		var labels []string
		for _, label := range item.Labels {
			if slices.Contains(config.ExcludeLabels, label) {
				labels = append(labels, label)
			}
		}
		if len(labels) > 0 {
			add("excluded-label", nil, labels)
		}
		if config.Sprint != "" && sprintSources[item.Ref.Source] {
			if _, role, _ := sprints.Sprint(item.Sprint); role != config.Sprint {
				var values []string
				if item.Sprint != "" {
					values = []string{item.Sprint}
				}
				add("sprint", nil, values)
				e.Reasons[len(e.Reasons)-1].names = item.Names
			}
		}
		if len(item.Assignees) > 0 {
			if me := in.Me[item.Ref.Source]; me == "" || !slices.Contains(item.Assignees, me) {
				add("assignee", nil, slices.Clone(item.Assignees))
				e.Reasons[len(e.Reasons)-1].names = item.Names
			}
		}
		if model.HasUncheckedHumanStep(item) {
			add("human-step", nil, nil)
		}
		if coordination {
			switch in.Claims[item.Ref] {
			case ClaimMine, ClaimNone: // owned by this caller or known free
			case ClaimOthers:
				add("claimed", nil, nil)
			default:
				add("claim-unknown", nil, nil)
			}
		}
		if len(unknown) > 0 {
			add("blocker-unknown", unknown, nil)
		}
		// Precedence keeps known unsatisfied blockers dominant over unknown edges.
		for _, reason := range e.Reasons {
			state := Unknown
			switch reason.Code {
			case "archived", "status", "container", "excluded-label", "sprint":
				state = Ineligible
			case "blocker":
				state = Blocked
			case "assignee", "claimed", "human-step":
				state = Waiting
			}
			if severity(state) > severity(e.Readiness) {
				e.Readiness = state
			}
		}
		if e.Readiness == Ready {
			add("candidate", nil, nil)
		}
		out.Items[i] = e
	}
	return out, deps, reverse, extUnsatisfied
}

type blockerKind uint8

const (
	kindUnvisited blockerKind = iota
	kindVisiting
	kindReady
	kindInFlight
	kindExternal
)

// summarize aggregates open-item readiness counts from the same D12 graph.
func summarize(in Input, explanations []Explanation, deps [][]int, extUnsatisfied []bool) ReadinessSummary {
	n := len(in.Items)
	open := make([]bool, n)
	claimed := make([]bool, n)
	readyUnclaimed := make([]bool, n)
	inFlight := make([]bool, n)
	hasStatus := make([]bool, n)
	hasContainer := make([]bool, n)
	hasBlocker := make([]bool, n)
	hasExternal := make([]bool, n)
	configs := make([]project.ReadyConfig, n)
	for i, item := range in.Items {
		config, coordination := in.Config, in.Coordination
		if p, ok := in.Projects[item.Project]; ok {
			config, coordination = p.Ready, p.Coordination.Enabled()
		}
		configs[i] = config
		open[i] = !closed(item) && !in.Archived[item.Ref]
		claimed[i] = open[i] && coordination && (in.Claims[item.Ref] == ClaimMine || in.Claims[item.Ref] == ClaimOthers)
		readyUnclaimed[i] = explanations[i].Readiness == Ready && !claimed[i]
		inFlight[i] = claimed[i] || (open[i] && !coordination && item.Category == model.Active)
		for _, r := range explanations[i].Reasons {
			switch r.Code {
			case "status":
				hasStatus[i] = true
			case "container":
				hasContainer[i] = true
			case "blocker":
				hasBlocker[i] = true
			case "excluded-label", "assignee", "sprint", "stale", "claim-unknown", "blocker-unknown", "human-step":
				hasExternal[i] = true
			}
		}
	}
	state := make([]blockerKind, n)
	var classify func(int) blockerKind
	classify = func(i int) blockerKind {
		if state[i] == kindVisiting {
			return kindExternal
		}
		if state[i] != kindUnvisited {
			return state[i]
		}
		if inFlight[i] {
			state[i] = kindInFlight
			return kindInFlight
		}
		if readyUnclaimed[i] {
			state[i] = kindReady
			return kindReady
		}
		if !open[i] || hasExternal[i] || hasStatus[i] || hasContainer[i] || !hasBlocker[i] || extUnsatisfied[i] {
			state[i] = kindExternal
			return kindExternal
		}
		state[i] = kindVisiting
		sawInFlight := false
		result := kindReady
		for _, j := range deps[i] {
			target := in.Items[j]
			if in.Stale[target.Ref] || slices.Contains(configs[i].SatisfiedBy, string(target.Category)) {
				continue
			}
			switch classify(j) {
			case kindExternal:
				result = kindExternal
			case kindInFlight:
				sawInFlight = true
			}
			if result == kindExternal {
				break
			}
		}
		if result != kindExternal && sawInFlight {
			result = kindInFlight
		}
		state[i] = result
		return result
	}
	var summary ReadinessSummary
	for i := range in.Items {
		if !open[i] {
			continue
		}
		if claimed[i] {
			summary.ActiveClaims++
			continue
		}
		if readyUnclaimed[i] {
			summary.ReadyUnclaimed++
			continue
		}
		if hasContainer[i] || hasStatus[i] {
			continue
		}
		switch classify(i) {
		case kindInFlight:
			summary.BlockedByInFlight++
		case kindExternal:
			summary.BlockedExternally++
		}
	}
	return summary
}

func rank(in Input, out Result, deps, reverse [][]int) Result {
	n := len(in.Items)
	created := make(map[model.Ref]int, n)
	for i, item := range in.Items {
		created[item.Ref] = i
	}
	seen := make([]int, n)
	stack := make([]int, 0, n)
	for i := range in.Items {
		generation := i + 1
		seen[i] = generation
		stack = append(stack[:0], reverse[i]...)
		var first []model.Ref
		for len(stack) > 0 {
			j := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if seen[j] == generation {
				continue
			}
			seen[j] = generation
			if closed(in.Items[j]) || in.Archived[in.Items[j].Ref] {
				continue
			}
			out.Items[i].UnblockImpact++
			first = append(first, in.Items[j].Ref)
			slices.SortFunc(first, compareRef)
			if len(first) > 2 {
				first = first[:2]
			}
			stack = append(stack, reverse[j]...)
		}
		out.Items[i].Unblocks = slices.Clone(first)
	}
	out.Cycles = cycles(in.Items, deps)
	slices.SortFunc(out.Items, func(a, b Explanation) int {
		if c := cmp.Compare(priority(a.Priority), priority(b.Priority)); c != 0 {
			return c
		}
		if a.Rank != b.Rank {
			if a.Rank == "" {
				return 1
			}
			if b.Rank == "" {
				return -1
			}
			return strings.Compare(a.Rank, b.Rank)
		}
		if c := cmp.Compare(b.UnblockImpact, a.UnblockImpact); c != 0 {
			return c
		}
		ai, bi := created[a.Ref], created[b.Ref]
		if c := in.Items[ai].Created.Compare(in.Items[bi].Created); c != 0 {
			return c
		}
		return compareRef(a.Ref, b.Ref)
	})
	for _, e := range out.Items {
		if e.Readiness == Ready {
			out.Candidates = append(out.Candidates, e.Ref)
		}
	}
	return out
}
func closed(item model.Item) bool {
	return item.Category == model.Done || item.Category == model.Canceled
}
func severity(s Readiness) int {
	switch s {
	case Ineligible:
		return 4
	case Blocked:
		return 3
	case Waiting:
		return 2
	case Unknown:
		return 1
	}
	return 0
}
func priority(p model.Priority) int {
	switch p {
	case model.Urgent:
		return 0
	case model.High:
		return 1
	case model.Medium:
		return 2
	case model.Low:
		return 3
	}
	return 4
}

// Text is the compact ranking explanation: priority, unblock impact, and the
// reasons that keep an item out, with their refs or values. Opaque rank keys
// stay in the structured explanation.
func (e Explanation) Text() string {
	p := string(e.Priority)
	if p == "" {
		p = "unset"
	}
	parts := []string{p}
	impact := fmt.Sprintf("unblocks %d", e.UnblockImpact)
	if len(e.Unblocks) > 0 {
		refs := make([]string, 0, 3)
		for _, ref := range e.Unblocks {
			refs = append(refs, ref.ID)
		}
		if e.UnblockImpact > len(refs) {
			refs = append(refs, fmt.Sprintf("+%d", e.UnblockImpact-len(refs)))
		}
		impact += " (" + strings.Join(refs, ", ") + ")"
	}
	parts = append(parts, impact)
	var reasons []string
	for _, reason := range e.Reasons {
		if reason.Code != "candidate" {
			reasons = append(reasons, reason.text())
		}
	}
	if len(reasons) > 0 {
		parts = append(parts, strings.Join(reasons, "; "))
	}
	return strings.Join(parts, " · ")
}

// text is a reason code with the refs or values it names.
func (r Reason) text() string {
	if len(r.Refs) > 0 {
		ids := make([]string, len(r.Refs))
		for i, ref := range r.Refs {
			ids[i] = ref.ID
		}
		return r.Code + ": " + strings.Join(ids, ", ")
	}
	if len(r.Values) > 0 {
		values := make([]string, len(r.Values))
		for i, v := range r.Values {
			values[i] = cmp.Or(r.names[v], v)
		}
		return r.Code + ": " + strings.Join(values, ", ")
	}
	return r.Code
}

// canonical preserves source identity while treating padded numeric segments as
// equal for lookup. Natural comparison avoids integer overflow for imported IDs.
func canonical(ref model.Ref) model.Ref {
	var b strings.Builder
	for i := 0; i < len(ref.ID); {
		if ref.ID[i] < '0' || ref.ID[i] > '9' {
			b.WriteByte(ref.ID[i])
			i++
			continue
		}
		j := i
		for j < len(ref.ID) && ref.ID[j] >= '0' && ref.ID[j] <= '9' {
			j++
		}
		digits := strings.TrimLeft(ref.ID[i:j], "0")
		if digits == "" {
			digits = "0"
		}
		b.WriteString(digits)
		i = j
	}
	ref.ID = b.String()
	return ref
}
func compareRef(a, b model.Ref) int {
	x, y := canonical(a).ID, canonical(b).ID
	for i, j := 0, 0; i < len(x) || j < len(y); {
		if i == len(x) {
			return -1
		}
		if j == len(y) {
			return 1
		}
		if x[i] >= '0' && x[i] <= '9' && y[j] >= '0' && y[j] <= '9' {
			ii, jj := i, j
			for ii < len(x) && x[ii] >= '0' && x[ii] <= '9' {
				ii++
			}
			for jj < len(y) && y[jj] >= '0' && y[jj] <= '9' {
				jj++
			}
			if c := cmp.Compare(ii-i, jj-j); c != 0 {
				return c
			}
			if c := strings.Compare(x[i:ii], y[j:jj]); c != 0 {
				return c
			}
			i, j = ii, jj
		} else {
			if c := cmp.Compare(x[i], y[j]); c != 0 {
				return c
			}
			i++
			j++
		}
	}
	if c := strings.Compare(a.Source, b.Source); c != 0 {
		return c
	}
	return strings.Compare(a.ID, b.ID)
}

// Tarjan's algorithm reports actual cycle members, not downstream victims.
func cycles(items []model.Item, deps [][]int) [][]model.Ref {
	n := len(items)
	number, low := make([]int, n), make([]int, n)
	active := make([]bool, n)
	stack := []int{}
	next := 0
	var result [][]model.Ref
	var visit func(int)
	visit = func(v int) {
		next++
		number[v], low[v] = next, next
		stack = append(stack, v)
		active[v] = true
		for _, w := range deps[v] {
			if number[w] == 0 {
				visit(w)
				low[v] = min(low[v], low[w])
			} else if active[w] {
				low[v] = min(low[v], number[w])
			}
		}
		if low[v] != number[v] {
			return
		}
		var component []model.Ref
		for {
			w := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			active[w] = false
			component = append(component, items[w].Ref)
			if w == v {
				break
			}
		}
		if len(component) > 1 || slices.Contains(deps[v], v) {
			slices.SortFunc(component, compareRef)
			result = append(result, component)
		}
	}
	for v := range items {
		if number[v] == 0 {
			visit(v)
		}
	}
	slices.SortFunc(result, func(a, b []model.Ref) int { return compareRef(a[0], b[0]) })
	return result
}
