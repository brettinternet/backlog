package stats

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/brettinternet/backlog/internal/model"
)

// AgentEvent is the minimal projection of an event log entry needed for the
// Agents panel: only type, time, ref, session, and category transition are
// retained during the single pass over the event log (design.md D48).
type AgentEvent struct {
	Type         string
	Time         time.Time
	Ref          model.Ref
	SessionID    string
	SessionAgent string
	FromCategory model.StatusCategory
	ToCategory   model.StatusCategory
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
	Host            string
	BucketCount     int
	HasLog          bool
	Coordination    bool
	Closed          int
	Unknown         int
	SessionCounts   []int64
	SingleSession   int
	HandedOver      int
	ItemsWithEvents int
	Kinds           map[string]*AgentKindSamples
}

// ComputeAgents aggregates raw Agents panel samples from a single-pass slice of
// window-filtered AgentEvents (in log order). Only events whose Ref is in
// matchedRefs (when non-nil) are included. When closedRefs is non-nil (e.g.
// from a status timeline), matched items in closedRefs with no local closing
// event count as unknown.
func ComputeAgents(ctx context.Context, events []AgentEvent, matchedRefs, closedRefs map[model.Ref]bool, w Window, host string, coordination bool) (AgentSamples, error) {
	samples := AgentSamples{
		Host:         host,
		BucketCount:  len(w.Bounds),
		HasLog:       true,
		Coordination: coordination,
		Kinds:        map[string]*AgentKindSamples{},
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
	if !samples.Coordination {
		panel.Status = StatusPartial
		panel.Reason = "claim metrics unavailable"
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
		merged.Closed += p.Closed
		merged.Unknown += p.Unknown
		merged.SingleSession += p.SingleSession
		if p.Coordination {
			merged.HandedOver += p.HandedOver
			merged.ItemsWithEvents += p.ItemsWithEvents
		}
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
	panel := BuildAgents(merged)

	var reasons []string
	if withCoord == 0 {
		reasons = append(reasons, "claim metrics unavailable")
	} else if withoutCoord > 0 {
		reasons = append(reasons, "claim metrics unavailable for some projects")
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
