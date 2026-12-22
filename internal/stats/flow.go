package stats

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/query"
)

// StatusDistSamples holds raw time-in-status samples for one status so
// workspace projects can merge underlying samples before computing percentiles.
type StatusDistSamples struct {
	Status     string
	Name       string
	Configured bool
	Samples    []int64
	Unknown    int
}

// FlowAssigneeSamples holds raw per-assignee counts and cycle-time samples so
// workspace projects can merge underlying samples before computing medians.
type FlowAssigneeSamples struct {
	Assignee     string
	Name         string
	Me           bool
	Open         int
	Active       int
	Blocked      int
	Closed       int
	CycleSamples []int64
}

// FlowSamples holds raw counts and sample slices for one project so multiple
// workspace projects can merge from underlying samples rather than percentiles.
type FlowSamples struct {
	Query              string
	BucketKind         string
	HasTimelines       bool
	HasFullTimeline    bool
	Partial            bool
	Reasons            []string
	OpenCount          int
	OpenByStatus       []StatusCount
	OpenReadiness      FlowReadiness
	OpenByPriority     [5]int
	OpenSeries         []int
	ActiveSeries       []int
	AgeSamples         []int64
	AgeUnknown         int
	Created            []int
	Closed             []int
	Canceled           []int
	LeadSamples        []int64
	LeadByBucket       [][]int64
	LeadUnknown        int
	CycleSamples       []int64
	CycleByBucket      [][]int64
	CycleUnknown       int
	InStatus           []StatusDistSamples
	ActiveAges         []int64
	ActiveRefs         []string
	HasCriteriaSources bool
	ProofRan           []int
	ProofClaimed       []int
	ProofMissing       []int
	ProofCurrent       []int
	ProofOf            []int
	ProofUnknown       []int
	ProofPartial       bool
	ProofReasons       []string
	Assignees          []FlowAssigneeSamples
	Unassigned         FlowAssigneeSamples
	ClosedByType       map[string]int
	ClosedByLabel      map[string]int
	ReopenedCount      int
	ReopenedOf         int
	PrevCovered        bool
	PrevClosed         int
	PrevLeadSamples    []int64
	PrevCycleSamples   []int64
}

const maxClosedLabels = 6

var canonicalPriorities = [5]string{"urgent", "high", "medium", "low", "none"}

func priorityIndex(p model.Priority) int {
	switch strings.ToLower(string(p)) {
	case "urgent":
		return 0
	case "high":
		return 1
	case "medium":
		return 2
	case "low":
		return 3
	default:
		return 4
	}
}

// HasSingleAssigneeFilter reports whether the applied Flow query narrows the
// population to a single assignee (e.g. assignee:me, assignee:alice, is:mine).
// Used by CLI text and TUI to omit a redundant single-row Assignees table.
func HasSingleAssigneeFilter(appliedQuery string) bool {
	if strings.TrimSpace(appliedQuery) == "" {
		return false
	}
	q, err := query.Parse(appliedQuery, query.Options{})
	if err != nil {
		return false
	}
	for _, t := range q.Terms {
		if t.Negated {
			continue
		}
		if t.Field == "assignee" && len(t.Values) == 1 {
			return true
		}
		if t.Field == "is" && len(t.Values) == 1 && strings.EqualFold(t.Values[0].Text, "mine") {
			return true
		}
	}
	return false
}

// ComputeFlow computes snapshot-only Flow counts and age samples for one
// snapshot. State terms in q are ignored (stats.md "Population"). Archived
// items are excluded from open, age, and created counts (they count only in
// closed-side metrics). Returns ctx.Err() early if ctx is cancelled.
func ComputeFlow(ctx context.Context, snap query.Snapshot, q query.Query, w Window, now time.Time) (FlowSamples, error) {
	return ComputeFlowWithInputs(ctx, snap, q, w, now, FlowInputs{})
}

// ComputeFlowWithTimelines computes Flow counts and timeline-derived metrics
// (closed, canceled, lead time, cycle time, time in status, active ages for
// past-p85, and forecast inputs) for one snapshot. Passing nil timelines
// produces snapshot-only Flow metrics.
func ComputeFlowWithTimelines(ctx context.Context, snap query.Snapshot, q query.Query, w Window, now time.Time, timelines map[string]SourceTimeline) (FlowSamples, error) {
	return ComputeFlowWithInputs(ctx, snap, q, w, now, FlowInputs{Timelines: timelines})
}

// ComputeFlowWithInputs computes Flow counts, timeline-derived metrics, and
// proof metrics (when in.Proof names criteria-capable sources) over cached
// inputs without performing any I/O (design.md D14, D48).
func ComputeFlowWithInputs(ctx context.Context, snap query.Snapshot, q query.Query, w Window, now time.Time, in FlowInputs) (FlowSamples, error) {
	timelines := in.Timelines
	proofIn := in.Proof
	_, _, applied := q.SplitState()
	applied.Sort = nil
	applied.Group = ""
	appliedText := applied.String()

	if now.IsZero() {
		now = snap.Now
	}

	byStatus := make([]StatusCount, 0, len(snap.Settings.Statuses))
	statusIdx := make(map[string]int, len(snap.Settings.Statuses)*2)
	catByStatus := make(map[string]model.StatusCategory, len(snap.Settings.Statuses)*2)
	inStatus := make([]StatusDistSamples, 0, len(snap.Settings.Statuses))
	inStatusIdx := make(map[string]int, len(snap.Settings.Statuses)*2)

	for _, st := range snap.Settings.Statuses {
		cat := model.StatusCategory(st.Category)
		name := cmp.Or(st.Name, st.Key)
		catByStatus[st.Key] = cat
		isIdx := len(inStatus)
		inStatus = append(inStatus, StatusDistSamples{
			Status:     st.Key,
			Name:       name,
			Configured: true,
		})
		inStatusIdx[st.Key] = isIdx
		for _, inc := range st.Includes {
			if _, exists := catByStatus[inc]; !exists {
				catByStatus[inc] = cat
			}
			if _, exists := inStatusIdx[inc]; !exists {
				inStatusIdx[inc] = isIdx
			}
		}
		if !isOpenCategory(cat) {
			continue
		}
		idx := len(byStatus)
		byStatus = append(byStatus, StatusCount{
			Status:     st.Key,
			Name:       name,
			Category:   st.Category,
			Configured: true,
		})
		statusIdx[st.Key] = idx
		for _, inc := range st.Includes {
			if _, exists := statusIdx[inc]; !exists {
				statusIdx[inc] = idx
			}
		}
	}

	hasTimelines := timelines != nil
	hasCriteriaSources := hasTimelines && proofIn != nil && len(proofIn.CriteriaSources) > 0
	hasFullTimeline := false
	partial := false
	var reasons []string
	proofPartial := false
	var proofReasons []string
	prev := w.Previous()
	prevCovered := hasTimelines && len(prev.Bounds) > 0
	if hasTimelines {
		for _, st := range timelines {
			if st.Full {
				hasFullTimeline = true
			}
			if st.Partial {
				partial = true
				prevCovered = false
				if st.Reason != "" && !slices.Contains(reasons, st.Reason) {
					reasons = append(reasons, st.Reason)
				}
			}
			if !st.CoveredSince.IsZero() && prev.Since.Before(st.CoveredSince) {
				prevCovered = false
			}
		}
		if hasCriteriaSources && proofIn.Partial {
			proofPartial = true
			if proofIn.Reason != "" {
				proofReasons = append(proofReasons, proofIn.Reason)
			}
		}
		slices.Sort(reasons)
	}

	var undeclared map[string]StatusCount
	var undeclaredInStatus map[string]*StatusDistSamples
	var noFullTimelineSources map[string]bool
	created := make([]int, len(w.Bounds))
	var closed, canceled, openSeries, activeSeries []int
	var leadSamples, cycleSamples, activeAges []int64
	var activeRefs []string
	var leadByBucket, cycleByBucket [][]int64
	var proofRan, proofClaimed, proofMissing []int
	var proofCurrent, proofOf, proofUnknown []int
	var prevClosed int
	var prevLeadSamples, prevCycleSamples []int64
	if hasTimelines {
		closed = make([]int, len(w.Bounds))
		canceled = make([]int, len(w.Bounds))
		openSeries = make([]int, len(w.Bounds))
		if hasFullTimeline {
			activeSeries = make([]int, len(w.Bounds))
		}
		leadSamples = make([]int64, 0, min(len(snap.Items), 1024))
		cycleSamples = make([]int64, 0, min(len(snap.Items), 1024))
		leadByBucket = make([][]int64, len(w.Bounds))
		cycleByBucket = make([][]int64, len(w.Bounds))
		if hasCriteriaSources {
			proofRan = make([]int, len(w.Bounds))
			proofClaimed = make([]int, len(w.Bounds))
			proofMissing = make([]int, len(w.Bounds))
			proofCurrent = make([]int, len(w.Bounds))
			proofOf = make([]int, len(w.Bounds))
			proofUnknown = make([]int, len(w.Bounds))
		}
	}
	recordProof := func(item model.Item, bucket int) {
		if !hasCriteriaSources || !proofIn.CriteriaSources[item.Ref.Source] {
			return
		}
		checked := 0
		for _, list := range [][]model.Criterion{item.Criteria, item.DoD} {
			for _, c := range list {
				if !c.Checked || model.IsHumanStep(c.Text) {
					continue
				}
				checked++
				if ev, ok := model.ParseEvidence(c.Evidence); ok {
					if ev.Kind == model.EvidenceRan {
						proofRan[bucket]++
					} else {
						proofClaimed[bucket]++
					}
				} else {
					proofMissing[bucket]++
				}
			}
		}
		if checked == 0 {
			return
		}
		switch proofIn.Items[item.Ref] {
		case ItemProofCurrent:
			proofCurrent[bucket]++
			proofOf[bucket]++
		case ItemProofUnproved:
			proofOf[bucket]++
		default:
			proofUnknown[bucket]++
		}
	}
	ages := make([]int64, 0, min(len(snap.Items), 1024))
	openCount := 0
	var openReadiness FlowReadiness
	var openByPriority [5]int
	ageUnknown := 0
	leadUnknown := 0
	cycleUnknown := 0
	reopenedCount := 0
	reopenedOf := 0
	hasTerms := len(applied.Terms) > 0

	todayY, todayM, todayD := now.Date()
	todayMidnight := time.Date(todayY, todayM, todayD, 0, 0, 0, 0, now.Location())

	var assigneeMap map[string]*FlowAssigneeSamples
	var unassigned FlowAssigneeSamples
	var closedByType map[string]int
	var closedByLabel map[string]int

	getAssignee := func(a string, item model.Item) *FlowAssigneeSamples {
		if assigneeMap == nil {
			assigneeMap = map[string]*FlowAssigneeSamples{}
		}
		entry, ok := assigneeMap[a]
		if !ok {
			name := a
			if n := item.Names[a]; n != "" {
				name = n
			}
			entry = &FlowAssigneeSamples{
				Assignee: a,
				Name:     name,
			}
			assigneeMap[a] = entry
		} else if entry.Name == entry.Assignee {
			if n := item.Names[a]; n != "" {
				entry.Name = n
			}
		}
		if me := snap.Me[item.Ref.Source]; me != "" && a == me {
			entry.Me = true
		}
		return entry
	}

	recordOpenAssignees := func(item model.Item, isActive, isBlocked bool) {
		assigned := false
		for j, a := range item.Assignees {
			if a == "" || slices.Contains(item.Assignees[:j], a) {
				continue
			}
			assigned = true
			entry := getAssignee(a, item)
			entry.Open++
			if isActive {
				entry.Active++
			}
			if isBlocked {
				entry.Blocked++
			}
		}
		if !assigned {
			unassigned.Open++
			if isActive {
				unassigned.Active++
			}
			if isBlocked {
				unassigned.Blocked++
			}
		}
	}

	recordClosedItem := func(item model.Item, hasCycle bool, cycleSec int64) {
		if typ := strings.TrimSpace(item.Type); typ != "" {
			if closedByType == nil {
				closedByType = map[string]int{}
			}
			closedByType[typ]++
		}
		for j, lbl := range item.Labels {
			if lbl == "" || slices.Contains(item.Labels[:j], lbl) {
				continue
			}
			if closedByLabel == nil {
				closedByLabel = map[string]int{}
			}
			closedByLabel[lbl]++
		}
		assigned := false
		for j, a := range item.Assignees {
			if a == "" || slices.Contains(item.Assignees[:j], a) {
				continue
			}
			assigned = true
			entry := getAssignee(a, item)
			entry.Closed++
			if hasCycle {
				entry.CycleSamples = append(entry.CycleSamples, cycleSec)
			}
		}
		if !assigned {
			unassigned.Closed++
			if hasCycle {
				unassigned.CycleSamples = append(unassigned.CycleSamples, cycleSec)
			}
		}
	}

	categoryOf := func(status string, item model.Item) model.StatusCategory {
		if cat, ok := catByStatus[status]; ok {
			return cat
		}
		if status == item.Status {
			return item.Category
		}
		return ""
	}

	for i, item := range snap.Items {
		if i&255 == 0 && ctx.Err() != nil {
			return FlowSamples{}, ctx.Err()
		}
		if hasTerms && !applied.Match(item, snap, nil) {
			continue
		}
		archived := snap.States[item.Ref].Archived
		if !archived {
			if !item.Created.IsZero() {
				if bucket := w.BucketIndex(item.Created); bucket >= 0 {
					created[bucket]++
				}
			}
			if isOpenCategory(item.Category) {
				openCount++
				if idx, ok := statusIdx[item.Status]; ok {
					byStatus[idx].Count++
				} else {
					if undeclared == nil {
						undeclared = map[string]StatusCount{}
					}
					entry, ok := undeclared[item.Status]
					if !ok {
						entry = StatusCount{
							Status:   item.Status,
							Name:     cmp.Or(item.Names[item.Status], item.Status),
							Category: string(item.Category),
						}
					}
					entry.Count++
					undeclared[item.Status] = entry
				}
				if item.Created.IsZero() {
					ageUnknown++
				} else {
					age := int64(now.Sub(item.Created) / time.Second)
					if age < 0 {
						age = 0
					}
					ages = append(ages, age)
				}
				openByPriority[priorityIndex(item.Priority)]++
				rd := snap.States[item.Ref].Readiness
				humanGated := model.HasUncheckedHumanStep(item)
				switch {
				case humanGated:
					openReadiness.HumanGated++
				case rd == "blocked":
					openReadiness.Blocked++
				case item.Category == model.Active:
					openReadiness.Active++
				case rd == "ready":
					openReadiness.Ready++
				case rd == "waiting":
					openReadiness.Waiting++
				default:
					openReadiness.Unknown++
				}
				if len(item.Due) == 10 && item.Due[4] == '-' && item.Due[7] == '-' {
					if dueDate, err := time.ParseInLocation(time.DateOnly, item.Due, now.Location()); err == nil && dueDate.Before(todayMidnight) {
						openReadiness.Overdue++
					}
				}
				recordOpenAssignees(item, item.Category == model.Active, humanGated || rd == "blocked" || rd == "waiting")
			}
		}

		if !hasTimelines {
			continue
		}
		srcTL, hasSrc := timelines[item.Ref.Source]
		if !hasSrc || !srcTL.Full {
			if !srcTL.Partial && item.Ref.Source != "" {
				if noFullTimelineSources == nil {
					noFullTimelineSources = map[string]bool{}
				}
				noFullTimelineSources[item.Ref.Source] = true
			}
			closedAt := item.Closed
			if !item.Created.IsZero() {
				closedUnknown := closedAt.IsZero() && (archived || !isOpenCategory(item.Category))
				if !closedUnknown {
					for b, bound := range w.Bounds {
						if item.Created.After(bound.End) {
							continue
						}
						if !closedAt.IsZero() && !closedAt.After(bound.End) {
							continue
						}
						openSeries[b]++
					}
				}
			}
			if !closedAt.IsZero() && (archived || !isOpenCategory(item.Category)) {
				if bucket := w.BucketIndex(closedAt); bucket >= 0 {
					closed[bucket]++
					canceledItem := item.Category == model.Canceled
					if !canceledItem && archived {
						if st, ok := item.Fields["stateType"].(string); ok && st == "canceled" {
							canceledItem = true
						}
					}
					if canceledItem {
						canceled[bucket]++
					}
					if item.Created.IsZero() || closedAt.Before(item.Created) {
						leadUnknown++
					} else {
						dur := int64(closedAt.Sub(item.Created) / time.Second)
						leadSamples = append(leadSamples, dur)
						leadByBucket[bucket] = append(leadByBucket[bucket], dur)
					}
					var hasCycle bool
					var cycleSec int64
					if item.Started.IsZero() || closedAt.Before(item.Started) {
						cycleUnknown++
					} else {
						hasCycle = true
						cycleSec = int64(closedAt.Sub(item.Started) / time.Second)
						cycleSamples = append(cycleSamples, cycleSec)
						cycleByBucket[bucket] = append(cycleByBucket[bucket], cycleSec)
					}
					recordClosedItem(item, hasCycle, cycleSec)
					recordProof(item, bucket)
				} else if prevCovered && prev.BucketIndex(closedAt) >= 0 {
					prevClosed++
					if !item.Created.IsZero() && !closedAt.Before(item.Created) {
						prevLeadSamples = append(prevLeadSamples, int64(closedAt.Sub(item.Created)/time.Second))
					}
					if !item.Started.IsZero() && !closedAt.Before(item.Started) {
						prevCycleSamples = append(prevCycleSamples, int64(closedAt.Sub(item.Started)/time.Second))
					}
				}
			} else if item.Category == model.Done || item.Category == model.Canceled {
				leadUnknown++
				cycleUnknown++
			}
			if !archived && item.Category == model.Active && !item.Started.IsZero() {
				age := int64(now.Sub(item.Started) / time.Second)
				if age < 0 {
					age = 0
				}
				activeAges = append(activeAges, age)
				activeRefs = append(activeRefs, formatFlowRef(item.Ref))
			}
			continue
		}

		committed := srcTL.Transitions[item.Ref.ID]
		var extra StatusTransition
		hasExtra := false
		lastCommitted := ""
		if len(committed) > 0 {
			lastCommitted = committed[len(committed)-1].Status
		}
		// Only apply the working-tree overlay when we observed a prior
		// committed status or when the timeline is complete; under a partial
		// read, an item with no observed transitions may have closed before
		// the read bound and must count as unknown rather than closed at updated.
		if item.Status != "" && item.Status != lastCommitted && !item.Updated.IsZero() && (len(committed) > 0 || !srcTL.Partial) {
			extra = StatusTransition{Time: item.Updated, Status: item.Status}
			hasExtra = true
		}

		nTr := len(committed)
		if hasExtra {
			nTr++
		}
		getTr := func(k int) StatusTransition {
			if k < len(committed) {
				return committed[k]
			}
			return extra
		}

		var firstActiveAt time.Time
		var firstClosedAt time.Time
		var firstClosedCat model.StatusCategory
		var prevCat model.StatusCategory
		reopened := false

		for k := range nTr {
			tr := getTr(k)
			cat := categoryOf(tr.Status, item)
			if k > 0 && !reopened && prevCat == model.Done && isOpenCategory(cat) && w.BucketIndex(tr.Time) >= 0 {
				reopened = true
			}
			prevCat = cat
			if firstActiveAt.IsZero() && cat == model.Active {
				firstActiveAt = tr.Time
			}
			if firstClosedAt.IsZero() && (cat == model.Done || cat == model.Canceled) {
				firstClosedAt = tr.Time
				firstClosedCat = cat
			}
			if k+1 < nTr {
				next := getTr(k + 1)
				if w.BucketIndex(next.Time) >= 0 {
					dur := next.Time.Sub(tr.Time)
					if idx, ok := inStatusIdx[tr.Status]; ok {
						if dur < 0 {
							inStatus[idx].Unknown++
						} else {
							inStatus[idx].Samples = append(inStatus[idx].Samples, int64(dur/time.Second))
						}
					} else {
						if undeclaredInStatus == nil {
							undeclaredInStatus = map[string]*StatusDistSamples{}
						}
						entry, ok := undeclaredInStatus[tr.Status]
						if !ok {
							entry = &StatusDistSamples{
								Status: tr.Status,
								Name:   cmp.Or(item.Names[tr.Status], tr.Status),
							}
							undeclaredInStatus[tr.Status] = entry
						}
						if dur < 0 {
							entry.Unknown++
						} else {
							entry.Samples = append(entry.Samples, int64(dur/time.Second))
						}
					}
				}
			}
		}

		if reopened {
			reopenedCount++
		}
		if nTr == 0 {
			if !srcTL.Partial && !archived && isOpenCategory(item.Category) {
				isAct := item.Category == model.Active
				for b, bound := range w.Bounds {
					if !item.Created.IsZero() && item.Created.After(bound.End) {
						continue
					}
					openSeries[b]++
					if isAct && activeSeries != nil {
						activeSeries[b]++
					}
				}
			}
		} else {
			trIdx := 0
			for b, bound := range w.Bounds {
				if !item.Created.IsZero() && item.Created.After(bound.End) {
					continue
				}
				for trIdx < nTr && !getTr(trIdx).Time.After(bound.End) {
					trIdx++
				}
				if trIdx == 0 {
					continue
				}
				cat := categoryOf(getTr(trIdx-1).Status, item)
				if isOpenCategory(cat) {
					openSeries[b]++
					if cat == model.Active && activeSeries != nil {
						activeSeries[b]++
					}
				}
			}
		}
		if !firstClosedAt.IsZero() {
			if bucket := w.BucketIndex(firstClosedAt); bucket >= 0 {
				closed[bucket]++
				reopenedOf++
				if firstClosedCat == model.Canceled {
					canceled[bucket]++
				}
				if item.Created.IsZero() || firstClosedAt.Before(item.Created) {
					leadUnknown++
				} else {
					dur := int64(firstClosedAt.Sub(item.Created) / time.Second)
					leadSamples = append(leadSamples, dur)
					leadByBucket[bucket] = append(leadByBucket[bucket], dur)
				}
				var hasCycle bool
				var cycleSec int64
				if firstActiveAt.IsZero() || firstClosedAt.Before(firstActiveAt) {
					cycleUnknown++
				} else {
					hasCycle = true
					cycleSec = int64(firstClosedAt.Sub(firstActiveAt) / time.Second)
					cycleSamples = append(cycleSamples, cycleSec)
					cycleByBucket[bucket] = append(cycleByBucket[bucket], cycleSec)
				}
				recordClosedItem(item, hasCycle, cycleSec)
				recordProof(item, bucket)
			} else if prevCovered && prev.BucketIndex(firstClosedAt) >= 0 {
				prevClosed++
				if !item.Created.IsZero() && !firstClosedAt.Before(item.Created) {
					prevLeadSamples = append(prevLeadSamples, int64(firstClosedAt.Sub(item.Created)/time.Second))
				}
				if !firstActiveAt.IsZero() && !firstClosedAt.Before(firstActiveAt) {
					prevCycleSamples = append(prevCycleSamples, int64(firstClosedAt.Sub(firstActiveAt)/time.Second))
				}
			}
		} else if item.Category == model.Done || item.Category == model.Canceled {
			leadUnknown++
			cycleUnknown++
		}

		if !archived && item.Category == model.Active && !firstActiveAt.IsZero() {
			age := int64(now.Sub(firstActiveAt) / time.Second)
			if age < 0 {
				age = 0
			}
			activeAges = append(activeAges, age)
			activeRefs = append(activeRefs, formatFlowRef(item.Ref))
		}
	}
	if ctx.Err() != nil {
		return FlowSamples{}, ctx.Err()
	}

	if len(noFullTimelineSources) > 0 {
		partial = true
		srcs := make([]string, 0, len(noFullTimelineSources))
		for s := range noFullTimelineSources {
			srcs = append(srcs, s)
		}
		slices.Sort(srcs)
		for _, s := range srcs {
			reason := "no time in status for " + s
			if !slices.Contains(reasons, reason) {
				reasons = append(reasons, reason)
			}
		}
		slices.Sort(reasons)
	}

	if len(undeclared) > 0 {
		keys := make([]string, 0, len(undeclared))
		for k := range undeclared {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			byStatus = append(byStatus, undeclared[k])
		}
	}
	if len(undeclaredInStatus) > 0 {
		keys := make([]string, 0, len(undeclaredInStatus))
		for k := range undeclaredInStatus {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			inStatus = append(inStatus, *undeclaredInStatus[k])
		}
	}

	var assignees []FlowAssigneeSamples
	if len(assigneeMap) > 0 {
		assignees = make([]FlowAssigneeSamples, 0, len(assigneeMap))
		for _, entry := range assigneeMap {
			assignees = append(assignees, *entry)
		}
	}

	return FlowSamples{
		Query:              appliedText,
		BucketKind:         w.Bucket,
		HasTimelines:       hasTimelines,
		HasFullTimeline:    hasFullTimeline,
		Partial:            partial,
		Reasons:            reasons,
		OpenCount:          openCount,
		OpenByStatus:       byStatus,
		OpenReadiness:      openReadiness,
		OpenByPriority:     openByPriority,
		OpenSeries:         openSeries,
		ActiveSeries:       activeSeries,
		AgeSamples:         ages,
		AgeUnknown:         ageUnknown,
		Created:            created,
		Closed:             closed,
		Canceled:           canceled,
		LeadSamples:        leadSamples,
		LeadByBucket:       leadByBucket,
		LeadUnknown:        leadUnknown,
		CycleSamples:       cycleSamples,
		CycleByBucket:      cycleByBucket,
		CycleUnknown:       cycleUnknown,
		InStatus:           inStatus,
		ActiveAges:         activeAges,
		ActiveRefs:         activeRefs,
		HasCriteriaSources: hasCriteriaSources,
		ProofRan:           proofRan,
		ProofClaimed:       proofClaimed,
		ProofMissing:       proofMissing,
		ProofCurrent:       proofCurrent,
		ProofOf:            proofOf,
		ProofUnknown:       proofUnknown,
		ProofPartial:       proofPartial,
		ProofReasons:       proofReasons,
		Assignees:          assignees,
		Unassigned:         unassigned,
		ClosedByType:       closedByType,
		ClosedByLabel:      closedByLabel,
		ReopenedCount:      reopenedCount,
		ReopenedOf:         reopenedOf,
		PrevCovered:        prevCovered,
		PrevClosed:         prevClosed,
		PrevLeadSamples:    prevLeadSamples,
		PrevCycleSamples:   prevCycleSamples,
	}, nil
}

// BuildFlow builds a FlowPanel from raw FlowSamples. It sorts sample slices in place.
func BuildFlow(samples FlowSamples) FlowPanel {
	byStatus := samples.OpenByStatus
	if byStatus == nil {
		byStatus = []StatusCount{}
	}
	created := samples.Created
	if created == nil {
		created = []int{}
	}
	age := ComputeDist(samples.AgeSamples, samples.AgeUnknown, true)
	status := StatusOK
	reason := ""
	if samples.Partial {
		status = StatusPartial
		reason = strings.Join(samples.Reasons, "; ")
	}
	readiness := samples.OpenReadiness
	var byPriority []PriorityCount
	if samples.OpenByPriority[0] > 0 || samples.OpenByPriority[1] > 0 || samples.OpenByPriority[2] > 0 || samples.OpenByPriority[3] > 0 {
		for idx, count := range samples.OpenByPriority {
			if count > 0 {
				byPriority = append(byPriority, PriorityCount{
					Priority: canonicalPriorities[idx],
					Count:    count,
				})
			}
		}
	}
	panel := FlowPanel{
		Status: status,
		Reason: reason,
		Query:  samples.Query,
		Open: &FlowOpen{
			Count:      samples.OpenCount,
			ByStatus:   byStatus,
			Age:        age,
			Readiness:  &readiness,
			ByPriority: byPriority,
		},
		Created: created,
	}

	if len(samples.Assignees) > 0 {
		rows := make([]FlowAssignee, 0, len(samples.Assignees)+1)
		for _, a := range samples.Assignees {
			if a.Open == 0 && a.Closed == 0 {
				continue
			}
			var cycle *int64
			if len(a.CycleSamples) > 0 {
				slices.Sort(a.CycleSamples)
				p50 := NearestRank(a.CycleSamples, 50)
				cycle = &p50
			}
			rows = append(rows, FlowAssignee{
				Assignee: a.Assignee,
				Name:     cmp.Or(a.Name, a.Assignee),
				Me:       a.Me,
				Open:     a.Open,
				Active:   a.Active,
				Blocked:  a.Blocked,
				Closed:   a.Closed,
				Cycle:    cycle,
			})
		}
		// Sort by open desc, then active desc, then name asc — never closed desc (D48).
		slices.SortFunc(rows, func(a, b FlowAssignee) int {
			if c := cmp.Compare(b.Open, a.Open); c != 0 {
				return c
			}
			if c := cmp.Compare(b.Active, a.Active); c != 0 {
				return c
			}
			if c := cmp.Compare(a.Name, b.Name); c != 0 {
				return c
			}
			return cmp.Compare(a.Assignee, b.Assignee)
		})
		if len(rows) > 0 && (samples.Unassigned.Open > 0 || samples.Unassigned.Closed > 0) {
			var uCycle *int64
			if len(samples.Unassigned.CycleSamples) > 0 {
				slices.Sort(samples.Unassigned.CycleSamples)
				p50 := NearestRank(samples.Unassigned.CycleSamples, 50)
				uCycle = &p50
			}
			rows = append(rows, FlowAssignee{
				Assignee:   "",
				Name:       "unassigned",
				Unassigned: true,
				Open:       samples.Unassigned.Open,
				Active:     samples.Unassigned.Active,
				Blocked:    samples.Unassigned.Blocked,
				Closed:     samples.Unassigned.Closed,
				Cycle:      uCycle,
			})
		}
		if len(rows) > 0 {
			panel.Assignees = rows
		}
	}

	if !samples.HasTimelines {
		return panel
	}
	closed := samples.Closed
	if closed == nil {
		closed = []int{}
	}
	canceled := samples.Canceled
	if canceled == nil {
		canceled = []int{}
	}
	lead := ComputeDist(samples.LeadSamples, samples.LeadUnknown, false)
	lead.ByBucket = ComputeBucketP50(samples.LeadByBucket)
	cycle := ComputeDist(samples.CycleSamples, samples.CycleUnknown, false)
	cycle.ByBucket = ComputeBucketP50(samples.CycleByBucket)
	panel.Closed = closed
	panel.Canceled = canceled
	panel.OpenSeries = samples.OpenSeries
	if samples.HasFullTimeline {
		panel.ActiveSeries = samples.ActiveSeries
	}
	panel.Lead = &lead
	panel.Cycle = &cycle

	if samples.PrevCovered {
		fp := &FlowPrevious{Closed: samples.PrevClosed}
		if len(samples.PrevLeadSamples) > 0 {
			slices.Sort(samples.PrevLeadSamples)
			p50 := NearestRank(samples.PrevLeadSamples, 50)
			fp.LeadP50 = &p50
		}
		if len(samples.PrevCycleSamples) > 0 {
			slices.Sort(samples.PrevCycleSamples)
			p50 := NearestRank(samples.PrevCycleSamples, 50)
			fp.CycleP50 = &p50
		}
		panel.Previous = fp
	}

	if samples.HasFullTimeline {
		for _, entry := range samples.InStatus {
			if len(entry.Samples) == 0 && entry.Unknown == 0 {
				continue
			}
			panel.InStatus = append(panel.InStatus, StatusDist{
				Status: entry.Status,
				Name:   entry.Name,
				Dist:   ComputeDist(entry.Samples, entry.Unknown, false),
			})
		}
		panel.Reopened = &RatioCount{
			Count: samples.ReopenedCount,
			Of:    samples.ReopenedOf,
		}
	}

	if len(samples.ClosedByType) > 0 {
		types := make([]TypeCount, 0, len(samples.ClosedByType))
		for typ, count := range samples.ClosedByType {
			if count > 0 {
				types = append(types, TypeCount{Type: typ, Count: count})
			}
		}
		slices.SortFunc(types, func(a, b TypeCount) int {
			if c := cmp.Compare(b.Count, a.Count); c != 0 {
				return c
			}
			return cmp.Compare(a.Type, b.Type)
		})
		if len(types) > 0 {
			panel.ClosedByType = types
		}
	}

	if len(samples.ClosedByLabel) > 0 {
		labels := make([]LabelCount, 0, len(samples.ClosedByLabel))
		for lbl, count := range samples.ClosedByLabel {
			if count > 0 {
				labels = append(labels, LabelCount{Label: lbl, Count: count})
			}
		}
		slices.SortFunc(labels, func(a, b LabelCount) int {
			if c := cmp.Compare(b.Count, a.Count); c != 0 {
				return c
			}
			return cmp.Compare(a.Label, b.Label)
		})
		if len(labels) > maxClosedLabels {
			labels = labels[:maxClosedLabels]
		}
		if len(labels) > 0 {
			panel.ClosedByLabel = labels
		}
	}

	const maxPastP85Refs = 50
	if cycle.P85 != nil {
		past := 0
		threshold := *cycle.P85
		var pastRefs []string
		hasRefs := len(samples.ActiveRefs) == len(samples.ActiveAges)
		for i, age := range samples.ActiveAges {
			if age > threshold {
				past++
				if hasRefs && len(pastRefs) < maxPastP85Refs && samples.ActiveRefs[i] != "" {
					pastRefs = append(pastRefs, samples.ActiveRefs[i])
				}
			}
		}
		panel.PastP85 = &past
		if len(pastRefs) > 0 {
			panel.PastP85Refs = pastRefs
		}
	}

	if (samples.BucketKind == BucketWeek || samples.BucketKind == BucketFourWeek) && len(closed) >= 4 {
		rates := make([]int64, len(closed))
		for i, c := range closed {
			if samples.BucketKind == BucketFourWeek {
				// Normalize 28-day bucket count to a weekly rate (round half up).
				rates[i] = int64((c + 2) / 4)
			} else {
				rates[i] = int64(c)
			}
		}
		slices.Sort(rates)
		rate := int(NearestRank(rates, 50))
		rateSlow := int(NearestRank(rates, 15))
		if rate > 0 {
			weeks := 0
			if samples.OpenCount > 0 {
				weeks = (samples.OpenCount + rate - 1) / rate
			}
			fc := &FlowForecast{
				Open:  samples.OpenCount,
				Weeks: weeks,
				Rate:  rate,
			}
			if rateSlow > 0 {
				weeksSlow := 0
				if samples.OpenCount > 0 {
					weeksSlow = (samples.OpenCount + rateSlow - 1) / rateSlow
				}
				fc.WeeksSlow = weeksSlow
				fc.RateSlow = rateSlow
			}
			panel.Forecast = fc
		}
	}

	if samples.HasCriteriaSources {
		ran := nonNilInts(samples.ProofRan)
		claimed := nonNilInts(samples.ProofClaimed)
		missing := nonNilInts(samples.ProofMissing)
		current := nonNilInts(samples.ProofCurrent)
		of := nonNilInts(samples.ProofOf)
		unknown := nonNilInts(samples.ProofUnknown)

		totalRan := sumIntSlice(ran)
		totalObserved := totalRan + sumIntSlice(claimed) + sumIntSlice(missing)
		var ranShare *float64
		if totalObserved > 0 {
			s := float64(totalRan) / float64(totalObserved)
			ranShare = &s
		}

		totalCurrent := sumIntSlice(current)
		totalOf := sumIntSlice(of)
		var provedShare *float64
		if totalOf > 0 {
			s := float64(totalCurrent) / float64(totalOf)
			provedShare = &s
		}

		provedStatus := StatusOK
		provedReason := ""
		if samples.ProofPartial {
			provedStatus = StatusPartial
			provedReason = strings.Join(samples.ProofReasons, "; ")
		}

		panel.Proof = &FlowProof{
			Observed: FlowProofObserved{
				Ran:     ran,
				Claimed: claimed,
				Missing: missing,
				Share:   ranShare,
			},
			Proved: FlowProofProved{
				Status:  provedStatus,
				Reason:  provedReason,
				Current: current,
				Of:      of,
				Unknown: unknown,
				Share:   provedShare,
			},
		}
	}
	return panel
}

func nonNilInts(v []int) []int {
	if v == nil {
		return []int{}
	}
	return v
}

func sumIntSlice(v []int) int {
	total := 0
	for _, n := range v {
		total += n
	}
	return total
}

// MergeFlow combines FlowSamples across workspace projects by summing counts
// and merging raw samples before computing percentiles (design.md D30).
func MergeFlow(appliedQuery string, bucketCount int, parts ...FlowSamples) FlowPanel {
	merged := FlowSamples{
		Query:   appliedQuery,
		Created: make([]int, bucketCount),
	}
	var configured []StatusCount
	configuredIdx := map[string]int{}
	var undeclared []StatusCount
	undeclaredIdx := map[string]int{}

	var configuredInStatus []StatusDistSamples
	configuredInStatusIdx := map[string]int{}
	var undeclaredInStatus []StatusDistSamples
	undeclaredInStatusIdx := map[string]int{}
	var mergedAssignees map[string]*FlowAssigneeSamples

	totalAges, totalLead, totalCycle, totalActive := 0, 0, 0, 0
	totalPrevLead, totalPrevCycle := 0, 0
	allPrevCovered := len(parts) > 0
	for _, p := range parts {
		totalAges += len(p.AgeSamples)
		totalLead += len(p.LeadSamples)
		totalCycle += len(p.CycleSamples)
		totalActive += len(p.ActiveAges)
		totalPrevLead += len(p.PrevLeadSamples)
		totalPrevCycle += len(p.PrevCycleSamples)
		if !p.PrevCovered {
			allPrevCovered = false
		}
		if p.BucketKind != "" && merged.BucketKind == "" {
			merged.BucketKind = p.BucketKind
		}
		if p.HasTimelines {
			merged.HasTimelines = true
		}
		if p.HasFullTimeline {
			merged.HasFullTimeline = true
		}
		if p.HasCriteriaSources {
			merged.HasCriteriaSources = true
		}
		if p.ProofPartial {
			merged.ProofPartial = true
			for _, r := range p.ProofReasons {
				if r != "" && !slices.Contains(merged.ProofReasons, r) {
					merged.ProofReasons = append(merged.ProofReasons, r)
				}
			}
		}
		if p.Partial {
			merged.Partial = true
			for _, r := range p.Reasons {
				if r != "" && !slices.Contains(merged.Reasons, r) {
					merged.Reasons = append(merged.Reasons, r)
				}
			}
		}
	}
	slices.Sort(merged.Reasons)
	slices.Sort(merged.ProofReasons)
	merged.AgeSamples = make([]int64, 0, totalAges)
	if merged.HasTimelines {
		merged.Closed = make([]int, bucketCount)
		merged.Canceled = make([]int, bucketCount)
		merged.OpenSeries = make([]int, bucketCount)
		if merged.HasFullTimeline {
			merged.ActiveSeries = make([]int, bucketCount)
		}
		merged.LeadSamples = make([]int64, 0, totalLead)
		merged.LeadByBucket = make([][]int64, bucketCount)
		merged.CycleSamples = make([]int64, 0, totalCycle)
		merged.CycleByBucket = make([][]int64, bucketCount)
		merged.ActiveAges = make([]int64, 0, totalActive)
		merged.ActiveRefs = make([]string, 0, totalActive)
		if merged.HasCriteriaSources {
			merged.ProofRan = make([]int, bucketCount)
			merged.ProofClaimed = make([]int, bucketCount)
			merged.ProofMissing = make([]int, bucketCount)
			merged.ProofCurrent = make([]int, bucketCount)
			merged.ProofOf = make([]int, bucketCount)
			merged.ProofUnknown = make([]int, bucketCount)
		}
		if allPrevCovered {
			merged.PrevCovered = true
			merged.PrevLeadSamples = make([]int64, 0, totalPrevLead)
			merged.PrevCycleSamples = make([]int64, 0, totalPrevCycle)
		}
	}

	for _, p := range parts {
		merged.OpenCount += p.OpenCount
		merged.OpenReadiness.Ready += p.OpenReadiness.Ready
		merged.OpenReadiness.Active += p.OpenReadiness.Active
		merged.OpenReadiness.Blocked += p.OpenReadiness.Blocked
		merged.OpenReadiness.HumanGated += p.OpenReadiness.HumanGated
		merged.OpenReadiness.Waiting += p.OpenReadiness.Waiting
		merged.OpenReadiness.Unknown += p.OpenReadiness.Unknown
		merged.OpenReadiness.Overdue += p.OpenReadiness.Overdue
		for idx := range merged.OpenByPriority {
			merged.OpenByPriority[idx] += p.OpenByPriority[idx]
		}
		merged.Unassigned.Open += p.Unassigned.Open
		merged.Unassigned.Active += p.Unassigned.Active
		merged.Unassigned.Blocked += p.Unassigned.Blocked
		merged.Unassigned.Closed += p.Unassigned.Closed
		merged.Unassigned.CycleSamples = append(merged.Unassigned.CycleSamples, p.Unassigned.CycleSamples...)
		for _, a := range p.Assignees {
			if mergedAssignees == nil {
				mergedAssignees = map[string]*FlowAssigneeSamples{}
			}
			entry, ok := mergedAssignees[a.Assignee]
			if !ok {
				entry = &FlowAssigneeSamples{
					Assignee:     a.Assignee,
					Name:         a.Name,
					Me:           a.Me,
					Open:         a.Open,
					Active:       a.Active,
					Blocked:      a.Blocked,
					Closed:       a.Closed,
					CycleSamples: slices.Clone(a.CycleSamples),
				}
				mergedAssignees[a.Assignee] = entry
			} else {
				if entry.Name == entry.Assignee && a.Name != "" && a.Name != a.Assignee {
					entry.Name = a.Name
				}
				entry.Me = entry.Me || a.Me
				entry.Open += a.Open
				entry.Active += a.Active
				entry.Blocked += a.Blocked
				entry.Closed += a.Closed
				entry.CycleSamples = append(entry.CycleSamples, a.CycleSamples...)
			}
		}
		merged.AgeUnknown += p.AgeUnknown
		merged.AgeSamples = append(merged.AgeSamples, p.AgeSamples...)
		for i := 0; i < len(p.Created) && i < len(merged.Created); i++ {
			merged.Created[i] += p.Created[i]
		}
		if merged.HasTimelines {
			merged.LeadUnknown += p.LeadUnknown
			merged.CycleUnknown += p.CycleUnknown
			merged.LeadSamples = append(merged.LeadSamples, p.LeadSamples...)
			merged.CycleSamples = append(merged.CycleSamples, p.CycleSamples...)
			for i := 0; i < len(p.LeadByBucket) && i < len(merged.LeadByBucket); i++ {
				merged.LeadByBucket[i] = append(merged.LeadByBucket[i], p.LeadByBucket[i]...)
			}
			for i := 0; i < len(p.CycleByBucket) && i < len(merged.CycleByBucket); i++ {
				merged.CycleByBucket[i] = append(merged.CycleByBucket[i], p.CycleByBucket[i]...)
			}
			merged.ActiveAges = append(merged.ActiveAges, p.ActiveAges...)
			if len(p.ActiveRefs) == len(p.ActiveAges) {
				merged.ActiveRefs = append(merged.ActiveRefs, p.ActiveRefs...)
			} else if len(p.ActiveAges) > 0 {
				merged.ActiveRefs = append(merged.ActiveRefs, make([]string, len(p.ActiveAges))...)
			}
			merged.ReopenedCount += p.ReopenedCount
			merged.ReopenedOf += p.ReopenedOf
			for typ, count := range p.ClosedByType {
				if merged.ClosedByType == nil {
					merged.ClosedByType = map[string]int{}
				}
				merged.ClosedByType[typ] += count
			}
			for lbl, count := range p.ClosedByLabel {
				if merged.ClosedByLabel == nil {
					merged.ClosedByLabel = map[string]int{}
				}
				merged.ClosedByLabel[lbl] += count
			}
			for i := 0; i < len(p.Closed) && i < len(merged.Closed); i++ {
				merged.Closed[i] += p.Closed[i]
			}
			for i := 0; i < len(p.Canceled) && i < len(merged.Canceled); i++ {
				merged.Canceled[i] += p.Canceled[i]
			}
			if merged.HasCriteriaSources {
				for i := 0; i < len(p.ProofRan) && i < len(merged.ProofRan); i++ {
					merged.ProofRan[i] += p.ProofRan[i]
				}
				for i := 0; i < len(p.ProofClaimed) && i < len(merged.ProofClaimed); i++ {
					merged.ProofClaimed[i] += p.ProofClaimed[i]
				}
				for i := 0; i < len(p.ProofMissing) && i < len(merged.ProofMissing); i++ {
					merged.ProofMissing[i] += p.ProofMissing[i]
				}
				for i := 0; i < len(p.ProofCurrent) && i < len(merged.ProofCurrent); i++ {
					merged.ProofCurrent[i] += p.ProofCurrent[i]
				}
				for i := 0; i < len(p.ProofOf) && i < len(merged.ProofOf); i++ {
					merged.ProofOf[i] += p.ProofOf[i]
				}
				for i := 0; i < len(p.ProofUnknown) && i < len(merged.ProofUnknown); i++ {
					merged.ProofUnknown[i] += p.ProofUnknown[i]
				}
			}
			for i := 0; i < len(p.OpenSeries) && i < len(merged.OpenSeries); i++ {
				merged.OpenSeries[i] += p.OpenSeries[i]
			}
			for i := 0; i < len(p.ActiveSeries) && i < len(merged.ActiveSeries); i++ {
				merged.ActiveSeries[i] += p.ActiveSeries[i]
			}
			if merged.PrevCovered {
				merged.PrevClosed += p.PrevClosed
				merged.PrevLeadSamples = append(merged.PrevLeadSamples, p.PrevLeadSamples...)
				merged.PrevCycleSamples = append(merged.PrevCycleSamples, p.PrevCycleSamples...)
			}
			for _, is := range p.InStatus {
				if is.Configured {
					if idx, ok := configuredInStatusIdx[is.Status]; ok {
						configuredInStatus[idx].Samples = append(configuredInStatus[idx].Samples, is.Samples...)
						configuredInStatus[idx].Unknown += is.Unknown
					} else {
						configuredInStatusIdx[is.Status] = len(configuredInStatus)
						configuredInStatus = append(configuredInStatus, StatusDistSamples{
							Status:     is.Status,
							Name:       is.Name,
							Configured: true,
							Samples:    slices.Clone(is.Samples),
							Unknown:    is.Unknown,
						})
					}
				} else {
					if idx, ok := undeclaredInStatusIdx[is.Status]; ok {
						undeclaredInStatus[idx].Samples = append(undeclaredInStatus[idx].Samples, is.Samples...)
						undeclaredInStatus[idx].Unknown += is.Unknown
					} else {
						undeclaredInStatusIdx[is.Status] = len(undeclaredInStatus)
						undeclaredInStatus = append(undeclaredInStatus, StatusDistSamples{
							Status:  is.Status,
							Name:    is.Name,
							Samples: slices.Clone(is.Samples),
							Unknown: is.Unknown,
						})
					}
				}
			}
		}
		for _, sc := range p.OpenByStatus {
			if sc.Configured {
				if idx, ok := configuredIdx[sc.Status]; ok {
					configured[idx].Count += sc.Count
				} else {
					configuredIdx[sc.Status] = len(configured)
					configured = append(configured, sc)
				}
			} else {
				if idx, ok := undeclaredIdx[sc.Status]; ok {
					undeclared[idx].Count += sc.Count
				} else {
					undeclaredIdx[sc.Status] = len(undeclared)
					undeclared = append(undeclared, sc)
				}
			}
		}
	}

	// If a status was configured in one project and undeclared in another,
	// fold the undeclared entry into the configured entry.
	var remainingUndeclared []StatusCount
	for _, sc := range undeclared {
		if idx, ok := configuredIdx[sc.Status]; ok {
			configured[idx].Count += sc.Count
		} else {
			remainingUndeclared = append(remainingUndeclared, sc)
		}
	}
	slices.SortFunc(remainingUndeclared, func(a, b StatusCount) int {
		return cmp.Compare(a.Status, b.Status)
	})
	merged.OpenByStatus = append(configured, remainingUndeclared...)

	var remainingUndeclaredInStatus []StatusDistSamples
	for _, is := range undeclaredInStatus {
		if idx, ok := configuredInStatusIdx[is.Status]; ok {
			configuredInStatus[idx].Samples = append(configuredInStatus[idx].Samples, is.Samples...)
			configuredInStatus[idx].Unknown += is.Unknown
		} else {
			remainingUndeclaredInStatus = append(remainingUndeclaredInStatus, is)
		}
	}
	slices.SortFunc(remainingUndeclaredInStatus, func(a, b StatusDistSamples) int {
		return cmp.Compare(a.Status, b.Status)
	})
	merged.InStatus = append(configuredInStatus, remainingUndeclaredInStatus...)

	if len(mergedAssignees) > 0 {
		merged.Assignees = make([]FlowAssigneeSamples, 0, len(mergedAssignees))
		for _, entry := range mergedAssignees {
			merged.Assignees = append(merged.Assignees, *entry)
		}
	}

	return BuildFlow(merged)
}

func isOpenCategory(c model.StatusCategory) bool {
	return c == model.Backlog || c == model.Todo || c == model.Active
}

func formatFlowRef(ref model.Ref) string {
	if ref.ID == "" {
		return ""
	}
	if ref.Source != "" {
		return ref.Source + ":" + ref.ID
	}
	return ref.ID
}
