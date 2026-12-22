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
	HasCriteriaSources bool
	ProofRan           []int
	ProofClaimed       []int
	ProofMissing       []int
	ProofCurrent       []int
	ProofOf            []int
	ProofUnknown       []int
	ProofPartial       bool
	ProofReasons       []string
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
	if hasTimelines {
		for _, st := range timelines {
			if st.Full {
				hasFullTimeline = true
			}
			if st.Partial {
				partial = true
				if st.Reason != "" && !slices.Contains(reasons, st.Reason) {
					reasons = append(reasons, st.Reason)
				}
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
	var closed, canceled []int
	var leadSamples, cycleSamples, activeAges []int64
	var leadByBucket, cycleByBucket [][]int64
	var proofRan, proofClaimed, proofMissing []int
	var proofCurrent, proofOf, proofUnknown []int
	if hasTimelines {
		closed = make([]int, len(w.Bounds))
		canceled = make([]int, len(w.Bounds))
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
	ageUnknown := 0
	leadUnknown := 0
	cycleUnknown := 0
	hasTerms := len(applied.Terms) > 0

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
					if item.Started.IsZero() || closedAt.Before(item.Started) {
						cycleUnknown++
					} else {
						dur := int64(closedAt.Sub(item.Started) / time.Second)
						cycleSamples = append(cycleSamples, dur)
						cycleByBucket[bucket] = append(cycleByBucket[bucket], dur)
					}
					recordProof(item, bucket)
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

		for k := range nTr {
			tr := getTr(k)
			cat := categoryOf(tr.Status, item)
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

		if !firstClosedAt.IsZero() {
			if bucket := w.BucketIndex(firstClosedAt); bucket >= 0 {
				closed[bucket]++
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
				if firstActiveAt.IsZero() || firstClosedAt.Before(firstActiveAt) {
					cycleUnknown++
				} else {
					dur := int64(firstClosedAt.Sub(firstActiveAt) / time.Second)
					cycleSamples = append(cycleSamples, dur)
					cycleByBucket[bucket] = append(cycleByBucket[bucket], dur)
				}
				recordProof(item, bucket)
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

	return FlowSamples{
		Query:              appliedText,
		BucketKind:         w.Bucket,
		HasTimelines:       hasTimelines,
		HasFullTimeline:    hasFullTimeline,
		Partial:            partial,
		Reasons:            reasons,
		OpenCount:          openCount,
		OpenByStatus:       byStatus,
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
		HasCriteriaSources: hasCriteriaSources,
		ProofRan:           proofRan,
		ProofClaimed:       proofClaimed,
		ProofMissing:       proofMissing,
		ProofCurrent:       proofCurrent,
		ProofOf:            proofOf,
		ProofUnknown:       proofUnknown,
		ProofPartial:       proofPartial,
		ProofReasons:       proofReasons,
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
	panel := FlowPanel{
		Status: status,
		Reason: reason,
		Query:  samples.Query,
		Open: &FlowOpen{
			Count:    samples.OpenCount,
			ByStatus: byStatus,
			Age:      age,
		},
		Created: created,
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
	panel.Lead = &lead
	panel.Cycle = &cycle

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
	}

	if cycle.P85 != nil {
		past := 0
		threshold := *cycle.P85
		for _, age := range samples.ActiveAges {
			if age > threshold {
				past++
			}
		}
		panel.PastP85 = &past
	}

	if samples.BucketKind == BucketWeek && len(closed) >= 4 {
		rates := make([]int64, len(closed))
		for i, c := range closed {
			rates[i] = int64(c)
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

	totalAges, totalLead, totalCycle, totalActive := 0, 0, 0, 0
	for _, p := range parts {
		totalAges += len(p.AgeSamples)
		totalLead += len(p.LeadSamples)
		totalCycle += len(p.CycleSamples)
		totalActive += len(p.ActiveAges)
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
		merged.LeadSamples = make([]int64, 0, totalLead)
		merged.LeadByBucket = make([][]int64, bucketCount)
		merged.CycleSamples = make([]int64, 0, totalCycle)
		merged.CycleByBucket = make([][]int64, bucketCount)
		merged.ActiveAges = make([]int64, 0, totalActive)
		if merged.HasCriteriaSources {
			merged.ProofRan = make([]int, bucketCount)
			merged.ProofClaimed = make([]int, bucketCount)
			merged.ProofMissing = make([]int, bucketCount)
			merged.ProofCurrent = make([]int, bucketCount)
			merged.ProofOf = make([]int, bucketCount)
			merged.ProofUnknown = make([]int, bucketCount)
		}
	}

	for _, p := range parts {
		merged.OpenCount += p.OpenCount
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

	return BuildFlow(merged)
}

func isOpenCategory(c model.StatusCategory) bool {
	return c == model.Backlog || c == model.Todo || c == model.Active
}
