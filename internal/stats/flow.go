package stats

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/query"
)

// FlowSamples holds raw counts and sample slices for one project so multiple
// workspace projects can merge from underlying samples rather than percentiles.
type FlowSamples struct {
	Query        string
	OpenCount    int
	OpenByStatus []StatusCount
	AgeSamples   []int64
	AgeUnknown   int
	Created      []int
}

// ComputeFlow computes snapshot-only Flow counts and age samples for one
// snapshot. State terms in q are ignored (stats.md "Population"). Archived
// items are excluded from open, age, and created counts (they count only in
// closed-side metrics). Returns ctx.Err() early if ctx is cancelled.
func ComputeFlow(ctx context.Context, snap query.Snapshot, q query.Query, w Window, now time.Time) (FlowSamples, error) {
	_, _, applied := q.SplitState()
	applied.Sort = nil
	applied.Group = ""
	appliedText := applied.String()

	if now.IsZero() {
		now = snap.Now
	}

	byStatus := make([]StatusCount, 0, len(snap.Settings.Statuses))
	statusIdx := make(map[string]int, len(snap.Settings.Statuses)*2)
	for _, st := range snap.Settings.Statuses {
		cat := model.StatusCategory(st.Category)
		if !isOpenCategory(cat) {
			continue
		}
		idx := len(byStatus)
		byStatus = append(byStatus, StatusCount{
			Status:     st.Key,
			Name:       cmp.Or(st.Name, st.Key),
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

	var undeclared map[string]StatusCount
	created := make([]int, len(w.Bounds))
	ages := make([]int64, 0, min(len(snap.Items), 1024))
	openCount := 0
	ageUnknown := 0
	hasTerms := len(applied.Terms) > 0

	for i, item := range snap.Items {
		if i&255 == 0 && ctx.Err() != nil {
			return FlowSamples{}, ctx.Err()
		}
		if hasTerms && !applied.Match(item, snap, nil) {
			continue
		}
		if snap.States[item.Ref].Archived {
			continue
		}
		if !item.Created.IsZero() {
			if bucket := w.BucketIndex(item.Created); bucket >= 0 {
				created[bucket]++
			}
		}
		if !isOpenCategory(item.Category) {
			continue
		}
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
	if ctx.Err() != nil {
		return FlowSamples{}, ctx.Err()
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

	return FlowSamples{
		Query:        appliedText,
		OpenCount:    openCount,
		OpenByStatus: byStatus,
		AgeSamples:   ages,
		AgeUnknown:   ageUnknown,
		Created:      created,
	}, nil
}

// BuildFlow builds a FlowPanel from raw FlowSamples. It sorts AgeSamples in place.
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
	return FlowPanel{
		Status: StatusOK,
		Query:  samples.Query,
		Open: &FlowOpen{
			Count:    samples.OpenCount,
			ByStatus: byStatus,
			Age:      age,
		},
		Created: created,
	}
}

// MergeFlow combines FlowSamples across workspace projects by summing counts
// and merging raw age samples before computing percentiles (design.md D30).
func MergeFlow(appliedQuery string, bucketCount int, parts ...FlowSamples) FlowPanel {
	merged := FlowSamples{
		Query:   appliedQuery,
		Created: make([]int, bucketCount),
	}
	var configured []StatusCount
	configuredIdx := map[string]int{}
	var undeclared []StatusCount
	undeclaredIdx := map[string]int{}

	totalAges := 0
	for _, p := range parts {
		totalAges += len(p.AgeSamples)
	}
	merged.AgeSamples = make([]int64, 0, totalAges)

	for _, p := range parts {
		merged.OpenCount += p.OpenCount
		merged.AgeUnknown += p.AgeUnknown
		merged.AgeSamples = append(merged.AgeSamples, p.AgeSamples...)
		for i := 0; i < len(p.Created) && i < len(merged.Created); i++ {
			merged.Created[i] += p.Created[i]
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
	// fold the undeclared count into the configured entry.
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
	return BuildFlow(merged)
}

func isOpenCategory(c model.StatusCategory) bool {
	return c == model.Backlog || c == model.Todo || c == model.Active
}
