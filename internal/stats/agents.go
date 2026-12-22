package stats

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/brettinternet/backlog/internal/model"
)

// LapsedClaimCap bounds an unclosed claim interval after the holder session's
// last event on that item so a crashed session never leaks across days (docs/stats.md).
const LapsedClaimCap = 2 * time.Hour

// CriterionChange holds the before/after criterion list from an item.updated
// event so D49 independent-session checks can attribute each entry's latest
// evidence write in one pass over the event log.
type CriterionChange struct {
	From []model.Criterion
	To   []model.Criterion
}

// AgentEvent is the minimal projection of an event log entry needed for the
// Agents panel: only type, time, ref, session, category transition, changed
// fields, and readiness transition are retained during the single pass over
// the event log (design.md D48).
type AgentEvent struct {
	Type            string
	Time            time.Time
	Ref             model.Ref
	SessionID       string
	SessionAgent    string
	TransferTo      string
	FromCategory    model.StatusCategory
	ToCategory      model.StatusCategory
	Changed         []string
	CriteriaChange  *CriterionChange
	DoDChange       *CriterionChange
	ReadinessFrom   string
	ReadinessTo     string
	ReadinessReason []string
}

// CheckedEntry identifies one checked non-Human criterion or definition-of-done
// entry on a matched item for D49 independent-session verification.
type CheckedEntry struct {
	List     string // "criteria" or "dod"
	Index    int    // 0-based index in List
	Text     string
	Evidence string
}

// AgentInputs bundles optional cached inputs for Agents aggregation (BL-252).
// Aggregation reads only from these inputs and never starts Git or Worklease.
type AgentInputs struct {
	Proof          *ProofInput
	CheckedEntries map[model.Ref][]CheckedEntry
}

// ClaimInterval represents one active claim span [Start, End) on a matched item.
type ClaimInterval struct {
	Start time.Time
	End   time.Time
}

// AgentKindSamples holds raw claim-to-done samples for one agent kind so
// workspace projects can merge underlying samples before computing percentiles.
type AgentKindSamples struct {
	Agent        string
	Closed       int
	ClaimSamples []int64
	ClaimUnknown int
	ByBucket     []int
}

// AgentSamples holds raw per-project agent metrics before percentile reduction.
type AgentSamples struct {
	Host             string
	BucketCount      int
	HasLog           bool
	Coordination     bool
	ProofPartial     bool
	ProofReason      string
	Closed           int
	Unknown          int
	SessionCounts    []int64
	SingleSession    int
	HandedOver       int
	ItemsWithEvents  int
	IndependentCount int
	IndependentOf    int
	ClaimIntervals   []ClaimInterval
	ClaimAcquires    []time.Time
	HumanWaitSamples []int64
	Kinds            map[string]*AgentKindSamples
}

// ComputeAgents aggregates raw Agents panel samples from a single-pass slice of
// window-filtered AgentEvents (in log order). Only events whose Ref is in
// matchedRefs (when non-nil) are included. When closedRefs is non-nil (e.g.
// from a status timeline), matched items in closedRefs with no local closing
// event count as unknown.
func ComputeAgents(ctx context.Context, events []AgentEvent, matchedRefs, closedRefs map[model.Ref]bool, w Window, host string, coordination bool) (AgentSamples, error) {
	return ComputeAgentsWithInputs(ctx, events, matchedRefs, closedRefs, w, host, coordination, AgentInputs{})
}

// ComputeAgentsWithInputs aggregates raw Agents panel samples using optional
// cached proof inputs without starting Git or Worklease (design.md D48, D49).
func ComputeAgentsWithInputs(ctx context.Context, events []AgentEvent, matchedRefs, closedRefs map[model.Ref]bool, w Window, host string, coordination bool, in AgentInputs) (AgentSamples, error) {
	samples := AgentSamples{
		Host:         host,
		BucketCount:  len(w.Bounds),
		HasLog:       true,
		Coordination: coordination,
		Kinds:        map[string]*AgentKindSamples{},
	}
	if in.Proof != nil && in.Proof.Partial {
		samples.ProofPartial = true
		samples.ProofReason = in.Proof.Reason
	}

	byRef := map[model.Ref][]AgentEvent{}
	var refOrder []model.Ref
	for i, e := range events {
		if i&255 == 0 && ctx.Err() != nil {
			return AgentSamples{}, ctx.Err()
		}
		if matchedRefs != nil && !matchedRefs[e.Ref] {
			continue
		}
		if _, exists := byRef[e.Ref]; !exists {
			refOrder = append(refOrder, e.Ref)
		}
		byRef[e.Ref] = append(byRef[e.Ref], e)
	}
	if ctx.Err() != nil {
		return AgentSamples{}, ctx.Err()
	}

	closedLocally := map[model.Ref]bool{}
	for i, ref := range refOrder {
		if i&255 == 0 && ctx.Err() != nil {
			return AgentSamples{}, ctx.Err()
		}
		evs := byRef[ref]

		// Human-gate wait intervals (D47) apply to all matched items in the window.
		samples.HumanWaitSamples = append(samples.HumanWaitSamples, collectHumanWait(evs)...)

		// Active claim intervals for concurrency apply to all matched items in the window.
		if coordination {
			ivs, acqs := collectClaimIntervals(evs, w.Until)
			samples.ClaimIntervals = append(samples.ClaimIntervals, ivs...)
			samples.ClaimAcquires = append(samples.ClaimAcquires, acqs...)
		}

		doneIdx := -1
		for idx, e := range evs {
			if e.ToCategory == model.Done && e.FromCategory != model.Done {
				doneIdx = idx
			}
		}
		if doneIdx < 0 {
			continue
		}
		closedLocally[ref] = true
		samples.Closed++

		if in.Proof != nil && !in.Proof.Partial && in.Proof.Items[ref] == ItemProofCurrent {
			if entries := in.CheckedEntries[ref]; len(entries) > 0 {
				samples.IndependentOf++
				if isIndependentlyVerified(evs, entries) {
					samples.IndependentCount++
				}
			}
		}

		distinct := map[string]bool{}
		sessionAgent := map[string]string{}
		for _, e := range evs {
			if e.SessionID == "" {
				continue
			}
			distinct[e.SessionID] = true
			if e.SessionAgent != "" {
				sessionAgent[e.SessionID] = e.SessionAgent
			}
		}
		if len(distinct) == 0 {
			samples.Unknown++
			continue
		}

		samples.ItemsWithEvents++
		samples.SessionCounts = append(samples.SessionCounts, int64(len(distinct)))
		if len(distinct) == 1 {
			samples.SingleSession++
		}

		doneEv := evs[doneIdx]
		finishSession := doneEv.SessionID
		finishAgent := doneEv.SessionAgent
		if finishAgent == "" && finishSession != "" {
			finishAgent = sessionAgent[finishSession]
		}
		kind := agentKind(finishSession, finishAgent)
		ks := samples.Kinds[kind]
		if ks == nil {
			ks = &AgentKindSamples{Agent: kind}
			if len(w.Bounds) > 0 {
				ks.ByBucket = make([]int, len(w.Bounds))
			}
			samples.Kinds[kind] = ks
		}
		ks.Closed++
		if b := w.BucketIndex(doneEv.Time); b >= 0 && b < len(ks.ByBucket) {
			ks.ByBucket[b]++
		}

		if !coordination {
			continue
		}

		// Claim-to-done: first claim.acquired in the window to the done
		// transition. If a claim.released or claim.transferred appears before
		// any claim.acquired, or no claim.acquired was seen in the window, the
		// item was claimed before the window and its claim time is unknown.
		var firstAcquire time.Time
		seenClaimBeforeAcquire := false
		untransferred := map[string]bool{}
		lastAcquirer := ""

		for idx := 0; idx <= doneIdx; idx++ {
			e := evs[idx]
			switch e.Type {
			case "claim.acquired":
				if firstAcquire.IsZero() && !seenClaimBeforeAcquire {
					firstAcquire = e.Time
				}
				if e.SessionID != "" {
					untransferred[e.SessionID] = true
					lastAcquirer = e.SessionID
				}
			case "claim.released":
				if firstAcquire.IsZero() {
					seenClaimBeforeAcquire = true
				}
				if e.SessionID != "" {
					untransferred[e.SessionID] = true
				}
			case "claim.transferred":
				if firstAcquire.IsZero() {
					seenClaimBeforeAcquire = true
				}
				if e.SessionID != "" && untransferred[e.SessionID] {
					delete(untransferred, e.SessionID)
				} else if lastAcquirer != "" {
					delete(untransferred, lastAcquirer)
				}
			}
		}

		if !firstAcquire.IsZero() && !doneEv.Time.Before(firstAcquire) {
			dur := int64(doneEv.Time.Sub(firstAcquire) / time.Second)
			ks.ClaimSamples = append(ks.ClaimSamples, dur)
		} else {
			ks.ClaimUnknown++
		}

		if finishSession != "" {
			for acqSession := range untransferred {
				if acqSession != finishSession {
					samples.HandedOver++
					break
				}
			}
		}
	}

	for ref := range closedRefs {
		if matchedRefs != nil && !matchedRefs[ref] {
			continue
		}
		if !closedLocally[ref] {
			samples.Closed++
			samples.Unknown++
		}
	}

	if ctx.Err() != nil {
		return AgentSamples{}, ctx.Err()
	}
	return samples, nil
}

// BuildAgents reduces raw AgentSamples into an AgentsPanel. It sorts sample
// slices in place.
func BuildAgents(samples AgentSamples) AgentsPanel {
	if !samples.HasLog {
		return UnavailableAgents("no event log")
	}
	panel := AgentsPanel{
		Status:  StatusOK,
		Host:    samples.Host,
		Closed:  samples.Closed,
		Unknown: samples.Unknown,
	}
	var reasons []string
	if !samples.Coordination {
		reasons = append(reasons, "claim metrics unavailable")
	}
	if samples.ProofPartial {
		reason := samples.ProofReason
		if reason == "" {
			reason = "deriving proof state"
		}
		reasons = append(reasons, reason)
	}
	if len(reasons) > 0 {
		panel.Status = StatusPartial
		panel.Reason = strings.Join(reasons, "; ")
	}
	if len(samples.SessionCounts) > 0 {
		slices.Sort(samples.SessionCounts)
		p50 := NearestRank(samples.SessionCounts, 50)
		p85 := NearestRank(samples.SessionCounts, 85)
		panel.Sessions = &SessionStats{
			P50:    &p50,
			P85:    &p85,
			Single: float64(samples.SingleSession) / float64(len(samples.SessionCounts)),
		}
	}
	if samples.Coordination && samples.ItemsWithEvents > 0 {
		panel.HandedOver = &RatioCount{
			Count: samples.HandedOver,
			Of:    samples.ItemsWithEvents,
		}
	}
	if !samples.ProofPartial && samples.IndependentOf > 0 {
		panel.Independent = &RatioCount{
			Count: samples.IndependentCount,
			Of:    samples.IndependentOf,
		}
	}
	if samples.Coordination {
		panel.Concurrency = computeConcurrency(samples.ClaimIntervals, samples.ClaimAcquires)
	}
	if len(samples.HumanWaitSamples) > 0 {
		d := ComputeDist(samples.HumanWaitSamples, 0, false)
		panel.HumanWait = &d
	}
	if len(samples.Kinds) > 0 {
		kinds := make([]AgentKind, 0, len(samples.Kinds))
		for _, ks := range samples.Kinds {
			ak := AgentKind{
				Agent:    ks.Agent,
				Closed:   ks.Closed,
				ByBucket: ks.ByBucket,
			}
			if samples.Coordination {
				d := ComputeDist(ks.ClaimSamples, ks.ClaimUnknown, false)
				ak.ClaimToDone = &d
			}
			kinds = append(kinds, ak)
		}
		slices.SortFunc(kinds, func(a, b AgentKind) int {
			if c := cmp.Compare(b.Closed, a.Closed); c != 0 {
				return c
			}
			return cmp.Compare(a.Agent, b.Agent)
		})
		panel.Kinds = kinds
	}
	return panel
}

// MergeAgents combines AgentSamples across workspace projects by summing counts
// and merging raw sample slices before computing percentiles (design.md D30).
func MergeAgents(host string, parts ...AgentSamples) AgentsPanel {
	merged := AgentSamples{
		Host:  host,
		Kinds: map[string]*AgentKindSamples{},
	}
	withLog := 0
	withoutLog := 0
	withCoord := 0
	withoutCoord := 0
	proofPartial := false
	proofReason := ""

	bucketCount := 0
	for _, p := range parts {
		if !p.HasLog {
			continue
		}
		if p.BucketCount > bucketCount {
			bucketCount = p.BucketCount
		}
		for _, ks := range p.Kinds {
			if len(ks.ByBucket) > bucketCount {
				bucketCount = len(ks.ByBucket)
			}
		}
	}
	merged.BucketCount = bucketCount

	for _, p := range parts {
		if !p.HasLog {
			withoutLog++
			continue
		}
		withLog++
		if p.Coordination {
			withCoord++
		} else {
			withoutCoord++
		}
		if p.ProofPartial {
			proofPartial = true
			if proofReason == "" && p.ProofReason != "" {
				proofReason = p.ProofReason
			}
		} else {
			merged.IndependentCount += p.IndependentCount
			merged.IndependentOf += p.IndependentOf
		}
		merged.Closed += p.Closed
		merged.Unknown += p.Unknown
		merged.SingleSession += p.SingleSession
		if p.Coordination {
			merged.HandedOver += p.HandedOver
			merged.ItemsWithEvents += p.ItemsWithEvents
			merged.ClaimIntervals = append(merged.ClaimIntervals, p.ClaimIntervals...)
			merged.ClaimAcquires = append(merged.ClaimAcquires, p.ClaimAcquires...)
		}
		merged.HumanWaitSamples = append(merged.HumanWaitSamples, p.HumanWaitSamples...)
		merged.SessionCounts = append(merged.SessionCounts, p.SessionCounts...)
		for name, ks := range p.Kinds {
			dst := merged.Kinds[name]
			if dst == nil {
				dst = &AgentKindSamples{Agent: name}
				if bucketCount > 0 {
					dst.ByBucket = make([]int, bucketCount)
				}
				merged.Kinds[name] = dst
			}
			dst.Closed += ks.Closed
			dst.ClaimUnknown += ks.ClaimUnknown
			dst.ClaimSamples = append(dst.ClaimSamples, ks.ClaimSamples...)
			for i := 0; i < len(ks.ByBucket) && i < len(dst.ByBucket); i++ {
				dst.ByBucket[i] += ks.ByBucket[i]
			}
		}
	}

	if withLog == 0 {
		return UnavailableAgents("no event log")
	}
	merged.HasLog = true
	merged.Coordination = withCoord > 0
	merged.ProofPartial = proofPartial
	merged.ProofReason = proofReason
	panel := BuildAgents(merged)

	var reasons []string
	if withCoord == 0 {
		reasons = append(reasons, "claim metrics unavailable")
	} else if withoutCoord > 0 {
		reasons = append(reasons, "claim metrics unavailable for some projects")
	}
	if proofPartial {
		if proofReason == "" {
			proofReason = "deriving proof state"
		}
		reasons = append(reasons, proofReason)
	}
	if withoutLog > 0 {
		reasons = append(reasons, "no event log for some projects")
	}
	if len(reasons) > 0 {
		panel.Status = StatusPartial
		panel.Reason = strings.Join(reasons, "; ")
	}
	return panel
}

func agentKind(sessionID, agent string) string {
	if strings.HasPrefix(sessionID, "tui:") {
		return "person"
	}
	if agent != "" {
		return agent
	}
	return "other"
}

// EventWroteEvidence reports whether a criteria or DoD change event wrote
// evidence onto the entry at index (or increased the count of matching
// text+evidence entries). Shared by bl proof and stats Agents (D49).
func EventWroteEvidence(before, after []model.Criterion, index int, text, evidence string) bool {
	if index >= 0 && index < len(after) && after[index].Evidence == evidence {
		if index >= len(before) || before[index].Evidence != evidence {
			return true
		}
	}
	beforeCount, afterCount := 0, 0
	for _, c := range before {
		if c.Text == text && c.Evidence == evidence {
			beforeCount++
		}
	}
	for _, c := range after {
		if c.Text == text && c.Evidence == evidence {
			afterCount++
		}
	}
	return afterCount > beforeCount
}

// isIndependentlyVerified applies D49's independent-session rule: every checked
// non-Human entry's current evidence was written by a non-empty session that
// never claimed the item (including receiving a transferred claim) or moved it
// into an active status, while some other non-empty session did.
func isIndependentlyVerified(evs []AgentEvent, entries []CheckedEntry) bool {
	if len(evs) == 0 || len(entries) == 0 {
		return false
	}
	implementers := map[string]bool{}
	for _, e := range evs {
		if e.Type == "claim.transferred" {
			if e.TransferTo == "" {
				// Without Worklease claim history, an unattributed transfer
				// cannot rule out the recorder as an implementer (D49).
				return false
			}
			implementers[e.TransferTo] = true
		}
		if e.SessionID == "" {
			continue
		}
		switch e.Type {
		case "claim.acquired", "claim.released", "claim.transferred":
			implementers[e.SessionID] = true
			continue
		}
		if e.ToCategory == model.Active {
			implementers[e.SessionID] = true
		}
	}
	if len(implementers) == 0 {
		return false
	}
	for _, entry := range entries {
		if entry.Evidence == "" {
			return false
		}
		recorder := latestEvidenceRecorder(evs, entry)
		if recorder == "" || implementers[recorder] {
			return false
		}
	}
	return true
}

func latestEvidenceRecorder(evs []AgentEvent, entry CheckedEntry) string {
	for i := len(evs) - 1; i >= 0; i-- {
		e := evs[i]
		var ch *CriterionChange
		switch entry.List {
		case "criteria":
			ch = e.CriteriaChange
		case "dod":
			ch = e.DoDChange
		}
		if ch == nil {
			continue
		}
		if !EventWroteEvidence(ch.From, ch.To, entry.Index, entry.Text, entry.Evidence) {
			continue
		}
		return e.SessionID
	}
	return ""
}

func collectClaimIntervals(evs []AgentEvent, windowUntil time.Time) ([]ClaimInterval, []time.Time) {
	var intervals []ClaimInterval
	var acquires []time.Time

	open := false
	var start, lastActivity time.Time
	session := ""

	closeUnclosed := func(at time.Time) {
		end := at
		capEnd := lastActivity.Add(LapsedClaimCap)
		if end.After(capEnd) {
			end = capEnd
		}
		if end.Before(start) {
			end = start
		}
		intervals = append(intervals, ClaimInterval{Start: start, End: end})
		open = false
		session = ""
	}

	for _, e := range evs {
		switch e.Type {
		case "claim.acquired":
			if open {
				closeUnclosed(e.Time)
			}
			open = true
			start = e.Time
			lastActivity = e.Time
			session = e.SessionID
			acquires = append(acquires, e.Time)
		case "claim.released":
			if open && (e.SessionID == "" || session == "" || e.SessionID == session) {
				end := e.Time
				if end.Before(start) {
					end = start
				}
				intervals = append(intervals, ClaimInterval{Start: start, End: end})
				open = false
				session = ""
			}
		case "claim.transferred":
			if open {
				if e.TransferTo != "" {
					session = e.TransferTo
				}
				if e.Time.Sub(lastActivity) <= LapsedClaimCap {
					lastActivity = e.Time
				}
			} else if e.TransferTo != "" {
				open = true
				start = e.Time
				lastActivity = e.Time
				session = e.TransferTo
			}
		default:
			if !open {
				continue
			}
			if e.ToCategory == model.Done || e.ToCategory == model.Canceled {
				closeUnclosed(e.Time)
				continue
			}
			if e.SessionID != "" && e.SessionID == session && e.Time.Sub(lastActivity) <= LapsedClaimCap {
				lastActivity = e.Time
			}
		}
	}

	if open {
		end := lastActivity.Add(LapsedClaimCap)
		if !windowUntil.IsZero() && end.After(windowUntil) {
			end = windowUntil
		}
		if end.Before(start) {
			end = start
		}
		intervals = append(intervals, ClaimInterval{Start: start, End: end})
	}
	return intervals, acquires
}

func computeConcurrency(intervals []ClaimInterval, acquires []time.Time) *ConcurrencyStats {
	if len(acquires) == 0 {
		return nil
	}
	// Sweep-line event ordering at identical timestamps:
	// 0: end of non-zero-duration interval [Start, End) (half-open)
	// 1: start of interval
	// 2: claim.acquired sample point
	// 3: end of zero-duration interval [Start, Start]
	const (
		evEnd     = 0
		evStart   = 1
		evSample  = 2
		evZeroEnd = 3
	)
	type sweepEvent struct {
		t    time.Time
		kind uint8
	}
	events := make([]sweepEvent, 0, len(intervals)*2+len(acquires))
	for _, iv := range intervals {
		if iv.End.After(iv.Start) {
			events = append(events, sweepEvent{t: iv.Start, kind: evStart}, sweepEvent{t: iv.End, kind: evEnd})
		} else {
			events = append(events, sweepEvent{t: iv.Start, kind: evStart}, sweepEvent{t: iv.Start, kind: evZeroEnd})
		}
	}
	for _, t := range acquires {
		events = append(events, sweepEvent{t: t, kind: evSample})
	}
	slices.SortFunc(events, func(a, b sweepEvent) int {
		if c := a.t.Compare(b.t); c != 0 {
			return c
		}
		return cmp.Compare(a.kind, b.kind)
	})

	counts := make([]int64, 0, len(acquires))
	active := 0
	peak := 0
	for _, ev := range events {
		switch ev.kind {
		case evEnd, evZeroEnd:
			active--
		case evStart:
			active++
		case evSample:
			c := active
			if c < 1 {
				c = 1
			}
			counts = append(counts, int64(c))
			if c > peak {
				peak = c
			}
		}
	}
	if len(counts) == 0 {
		return nil
	}
	slices.Sort(counts)
	return &ConcurrencyStats{
		Peak: peak,
		P50:  int(NearestRank(counts, 50)),
		P85:  int(NearestRank(counts, 85)),
		N:    len(counts),
	}
}

func collectHumanWait(evs []AgentEvent) []int64 {
	var out []int64
	var waitingSince time.Time
	for _, e := range evs {
		if e.Type == "item.readiness" {
			isHumanWait := e.ReadinessTo == "waiting" && slices.Contains(e.ReadinessReason, "human-step")
			if isHumanWait {
				if waitingSince.IsZero() {
					waitingSince = e.Time
				}
			} else if !waitingSince.IsZero() {
				if !e.Time.Before(waitingSince) {
					out = append(out, int64(e.Time.Sub(waitingSince)/time.Second))
				}
				waitingSince = time.Time{}
			}
			continue
		}
		if !waitingSince.IsZero() && (e.ToCategory == model.Done || e.ToCategory == model.Canceled) && e.FromCategory != e.ToCategory {
			if !e.Time.Before(waitingSince) {
				out = append(out, int64(e.Time.Sub(waitingSince)/time.Second))
			}
			waitingSince = time.Time{}
		}
	}
	return out
}
