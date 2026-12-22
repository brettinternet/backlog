// Package stats aggregates read-only backlog metrics over a time window.
// All functions here are pure and perform no I/O (design.md D48).
package stats

import (
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/brettinternet/backlog/internal/model"
)

const (
	DefaultSince = "4w"

	StatusOK          = "ok"
	StatusPartial     = "partial"
	StatusStale       = "stale"
	StatusUnavailable = "unavailable"

	BucketDay      = "day"
	BucketWeek     = "week"
	BucketFourWeek = "4w"

	NotImplementedReason = "not-implemented"

	dayBucketsMaxDays  = 14
	weekBucketsMaxDays = 112
	maxWindowDays      = 36500
)

// Bucket is one half-open time interval [Start, End) labeled by its last day.
type Bucket struct {
	Start time.Time
	End   time.Time
	Label string
}

// Window describes the time range and buckets of a stats report.
type Window struct {
	Since   time.Time `json:"since"`
	Until   time.Time `json:"until"`
	Bucket  string    `json:"bucket"`
	Buckets []string  `json:"buckets"`
	Bounds  []Bucket  `json:"-"`
}

// NewWindow builds a calendar-aligned window ending at the end of now's local
// day. Windows of 14 days or less use calendar-day buckets; windows of 15 to
// 112 days use seven-day buckets; longer windows use 28-day (4w) buckets ending
// today, extending back to the start of the oldest bucket so every bucket is
// whole (stats.md "Window and buckets").
func NewWindow(now time.Time, dur time.Duration) (Window, error) {
	if dur <= 0 {
		return Window{}, fmt.Errorf("window duration must be positive")
	}
	const day = 24 * time.Hour
	days := int((dur + day - 1) / day)
	if days < 1 {
		days = 1
	}
	if days > maxWindowDays {
		return Window{}, fmt.Errorf("window duration %s exceeds maximum (%d days)", dur, maxWindowDays)
	}
	loc := now.Location()
	y, m, d := now.Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, loc)
	until := today.AddDate(0, 0, 1)

	kind := BucketDay
	span := 1
	count := days
	if days > weekBucketsMaxDays {
		kind = BucketFourWeek
		span = 28
		count = (days + 27) / 28
	} else if days > dayBucketsMaxDays {
		kind = BucketWeek
		span = 7
		count = (days + 6) / 7
	}
	bounds := make([]Bucket, count)
	labels := make([]string, count)
	for i := range count {
		start := until.AddDate(0, 0, -(count-i)*span)
		end := until.AddDate(0, 0, -(count-1-i)*span)
		label := end.AddDate(0, 0, -1).Format(time.DateOnly)
		bounds[i] = Bucket{Start: start, End: end, Label: label}
		labels[i] = label
	}
	return Window{
		Since:   bounds[0].Start,
		Until:   until,
		Bucket:  kind,
		Buckets: labels,
		Bounds:  bounds,
	}, nil
}

// BucketSpanDays returns the calendar-day length of one bucket in w.
func (w Window) BucketSpanDays() int {
	switch w.Bucket {
	case BucketWeek:
		return 7
	case BucketFourWeek:
		return 28
	default:
		return 1
	}
}

// Previous returns the immediately preceding equal-length window
// [prevSince, w.Since) using the same bucket kind and count.
func (w Window) Previous() Window {
	count := len(w.Bounds)
	if count == 0 {
		return Window{}
	}
	span := w.BucketSpanDays()
	until := w.Since
	bounds := make([]Bucket, count)
	labels := make([]string, count)
	for i := range count {
		start := until.AddDate(0, 0, -(count-i)*span)
		end := until.AddDate(0, 0, -(count-1-i)*span)
		label := end.AddDate(0, 0, -1).Format(time.DateOnly)
		bounds[i] = Bucket{Start: start, End: end, Label: label}
		labels[i] = label
	}
	return Window{
		Since:   bounds[0].Start,
		Until:   until,
		Bucket:  w.Bucket,
		Buckets: labels,
		Bounds:  bounds,
	}
}

// BucketIndex returns the index of the bucket containing t, or -1 if t lies
// outside [Since, Until).
func (w Window) BucketIndex(t time.Time) int {
	if len(w.Bounds) == 0 || t.Before(w.Since) || !t.Before(w.Until) {
		return -1
	}
	lo, hi := 0, len(w.Bounds)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if !t.Before(w.Bounds[mid].End) {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(w.Bounds) && !t.Before(w.Bounds[lo].Start) && t.Before(w.Bounds[lo].End) {
		return lo
	}
	return -1
}

// Dist summarizes a sample of durations (integer seconds) using nearest-rank
// percentiles. P50, P85, and Max are omitted when N is zero. ByBucket holds
// nearest-rank p50 per window bucket (nil for empty buckets) when populated
// for multi-bucket duration series.
type Dist struct {
	P50      *int64   `json:"p50,omitempty"`
	P85      *int64   `json:"p85,omitempty"`
	Max      *int64   `json:"max,omitempty"`
	N        int      `json:"n"`
	Unknown  int      `json:"unknown"`
	ByBucket []*int64 `json:"byBucket,omitempty"`
}

// ComputeBucketP50 computes nearest-rank p50 per bucket from per-bucket sample
// slices, sorting each non-empty slice in place. Returns nil when fewer than
// two buckets exist or when every bucket is empty.
func ComputeBucketP50(byBucket [][]int64) []*int64 {
	if len(byBucket) < 2 {
		return nil
	}
	hasAny := false
	for _, s := range byBucket {
		if len(s) > 0 {
			hasAny = true
			break
		}
	}
	if !hasAny {
		return nil
	}
	out := make([]*int64, len(byBucket))
	for i, s := range byBucket {
		if len(s) == 0 {
			continue
		}
		slices.Sort(s)
		p50 := NearestRank(s, 50)
		out[i] = &p50
	}
	return out
}

// ComputeDist computes a Dist from samples, sorting samples in place.
func ComputeDist(samples []int64, unknown int, includeMax bool) Dist {
	d := Dist{N: len(samples), Unknown: unknown}
	if len(samples) == 0 {
		return d
	}
	slices.Sort(samples)
	p50 := NearestRank(samples, 50)
	p85 := NearestRank(samples, 85)
	d.P50 = &p50
	d.P85 = &p85
	if includeMax {
		mx := samples[len(samples)-1]
		d.Max = &mx
	}
	return d
}

// NearestRank returns the p-th percentile (1..100) from a nonempty sorted slice.
func NearestRank(sorted []int64, p int) int64 {
	idx := (len(sorted)*p+99)/100 - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// FormatDuration formats an integer-second duration as a compact human string
// (e.g. "38m", "5h", "3d", "6w").
func FormatDuration(seconds int64) string {
	if seconds < 0 {
		seconds = 0
	}
	if seconds < 60 {
		return fmt.Sprintf("%ds", seconds)
	}
	if seconds < 3600 {
		m := (seconds + 30) / 60
		if m < 60 {
			return fmt.Sprintf("%dm", m)
		}
		return "1h"
	}
	if seconds < 86400 {
		h := (seconds + 1800) / 3600
		if h < 24 {
			return fmt.Sprintf("%dh", h)
		}
		return "1d"
	}
	const week = 7 * 86400
	if seconds < 6*week {
		d := (seconds + 43200) / 86400
		if d < 42 {
			return fmt.Sprintf("%dd", d)
		}
		return "6w"
	}
	w := (seconds + week/2) / week
	return fmt.Sprintf("%dw", w)
}

// ProjectRef identifies a workspace project included in a report.
type ProjectRef struct {
	ID   string `json:"id"`
	Root string `json:"root,omitempty"`
}

// Report is the unified stats result shared across CLI, MCP, and TUI.
type Report struct {
	Window   Window        `json:"window"`
	Projects []ProjectRef  `json:"projects,omitempty"`
	Flow     FlowPanel     `json:"flow"`
	Reviews  ReviewsPanel  `json:"reviews"`
	Activity ActivityPanel `json:"activity"`
	Agents   AgentsPanel   `json:"agents"`
}

// FlowPanel reports item flow metrics for the applied query.
type FlowPanel struct {
	Status        string         `json:"status"`
	Reason        string         `json:"reason,omitempty"`
	Query         string         `json:"query"`
	Open          *FlowOpen      `json:"open,omitempty"`
	OpenSeries    []int          `json:"openSeries,omitempty"`
	ActiveSeries  []int          `json:"activeSeries,omitempty"`
	Created       []int          `json:"created,omitempty"`
	Closed        []int          `json:"closed,omitempty"`
	Canceled      []int          `json:"canceled,omitempty"`
	Lead          *Dist          `json:"lead,omitempty"`
	Cycle         *Dist          `json:"cycle,omitempty"`
	InStatus      []StatusDist   `json:"inStatus,omitempty"`
	PastP85       *int           `json:"pastP85,omitempty"`
	PastP85Refs   []string       `json:"-"`
	Forecast      *FlowForecast  `json:"forecast,omitempty"`
	Proof         *FlowProof     `json:"proof,omitempty"`
	Assignees     []FlowAssignee `json:"assignees,omitempty"`
	ClosedByType  []TypeCount    `json:"closedByType,omitempty"`
	ClosedByLabel []LabelCount   `json:"closedByLabel,omitempty"`
	Reopened      *RatioCount    `json:"reopened,omitempty"`
	Previous      *FlowPrevious  `json:"previous,omitempty"`
}

// FlowPrevious summarizes the immediately preceding equal-length window when
// covered by already-cached inputs (design.md D48).
type FlowPrevious struct {
	Closed   int    `json:"closed"`
	LeadP50  *int64 `json:"leadP50,omitempty"`
	CycleP50 *int64 `json:"cycleP50,omitempty"`
}

// MarshalJSON ensures an unavailable FlowPanel emits only status and reason,
// while available panels always include the applied query string.
func (f FlowPanel) MarshalJSON() ([]byte, error) {
	if f.Status == StatusUnavailable {
		return json.Marshal(struct {
			Status string `json:"status"`
			Reason string `json:"reason,omitempty"`
		}{Status: f.Status, Reason: f.Reason})
	}
	type wire FlowPanel
	return json.Marshal(wire(f))
}

type FlowOpen struct {
	Count      int             `json:"count"`
	ByStatus   []StatusCount   `json:"byStatus"`
	Age        Dist            `json:"age"`
	Readiness  *FlowReadiness  `json:"readiness,omitempty"`
	ByPriority []PriorityCount `json:"byPriority,omitempty"`
}

// FlowReadiness partitions open non-archived matched items into mutually
// exclusive readiness buckets summing to FlowOpen.Count, plus overdue items.
type FlowReadiness struct {
	Ready      int `json:"ready"`
	Active     int `json:"active"`
	Blocked    int `json:"blocked"`
	HumanGated int `json:"humanGated"`
	Waiting    int `json:"waiting"`
	Unknown    int `json:"unknown"`
	Overdue    int `json:"overdue,omitempty"`
}

type PriorityCount struct {
	Priority string `json:"priority"`
	Count    int    `json:"count"`
}

type TypeCount struct {
	Type  string `json:"type"`
	Count int    `json:"count"`
}

type LabelCount struct {
	Label string `json:"label"`
	Count int    `json:"count"`
}

// FlowAssignee reports per-assignee workload and ownership counts plus median
// cycle time for matched items closed in the window (design.md D42, D48).
type FlowAssignee struct {
	Assignee   string `json:"assignee"`
	Name       string `json:"name"`
	Me         bool   `json:"me,omitempty"`
	Unassigned bool   `json:"unassigned,omitempty"`
	Open       int    `json:"open"`
	Active     int    `json:"active"`
	Blocked    int    `json:"blocked"`
	Closed     int    `json:"closed"`
	Cycle      *int64 `json:"cycle,omitempty"`
}

type StatusCount struct {
	Status     string `json:"status"`
	Name       string `json:"name"`
	Category   string `json:"category"`
	Count      int    `json:"count"`
	Configured bool   `json:"-"`
}

type StatusDist struct {
	Status string `json:"status"`
	Name   string `json:"name"`
	Dist
}

type FlowForecast struct {
	Open      int `json:"open"`
	Weeks     int `json:"weeks"`
	WeeksSlow int `json:"weeksSlow,omitempty"`
	Rate      int `json:"rate"`
	RateSlow  int `json:"rateSlow,omitempty"`
}

// FlowProof reports observed evidence kinds and derived proof state for items
// closed in the window on sources with criteria (design.md D48, docs/stats.md).
type FlowProof struct {
	Observed FlowProofObserved `json:"observed"`
	Proved   FlowProofProved   `json:"proved"`
}

// FlowProofObserved counts checked non-Human criteria and definition-of-done
// entries per bucket by evidence kind and reports the window-wide ran share.
type FlowProofObserved struct {
	Ran     []int    `json:"ran"`
	Claimed []int    `json:"claimed"`
	Missing []int    `json:"missing"`
	Share   *float64 `json:"share,omitempty"`
}

// FlowProofProved counts items per bucket whose every checked non-Human entry
// has current evidence, out of items whose proof state could be derived. Items
// with no linked change or underivable state count in Unknown and stay out of
// Of and Share.
type FlowProofProved struct {
	Status  string   `json:"status"`
	Reason  string   `json:"reason,omitempty"`
	Current []int    `json:"current"`
	Of      []int    `json:"of"`
	Unknown []int    `json:"unknown"`
	Share   *float64 `json:"share,omitempty"`
}

// ItemProofStatus is the pre-derived proof state of one item's checked
// non-Human entries against its linked changes (design.md D48, D49).
type ItemProofStatus uint8

const (
	// ItemProofUnknown means the item's proof state could not be derived
	// (no linked change, change outside bounded reads, or still loading).
	ItemProofUnknown ItemProofStatus = iota
	// ItemProofUnproved means the item has at least one derivable linked
	// change and at least one checked non-Human entry is not current.
	ItemProofUnproved
	// ItemProofCurrent means the item has at least one derivable linked
	// change and every checked non-Human entry has current evidence.
	ItemProofCurrent
)

// ProofInput holds cached per-item derived proof states for Flow aggregation.
// Aggregation reads only from this map and never starts Git (design.md D14, D48).
type ProofInput struct {
	CriteriaSources map[string]bool
	Items           map[model.Ref]ItemProofStatus
	Partial         bool
	Reason          string
}

// FlowInputs bundles cached inputs for Flow aggregation.
type FlowInputs struct {
	Timelines map[string]SourceTimeline
	Proof     *ProofInput
}

// StatusTransition records one observed entry into a status at Time.
type StatusTransition struct {
	Time   time.Time
	Status string
}

// SourceTimeline holds committed status timelines for one source.
type SourceTimeline struct {
	Transitions  map[string][]StatusTransition
	Full         bool
	Partial      bool
	Reason       string
	CoveredSince time.Time
}

type ReviewsPanel struct {
	Status string       `json:"status"`
	Reason string       `json:"reason,omitempty"`
	Forges []ForgeStats `json:"forges,omitempty"`
}

type ForgeStats struct {
	Name             string           `json:"name"`
	Status           string           `json:"status,omitempty"`
	Reason           string           `json:"reason,omitempty"`
	Opened           []int            `json:"opened"`
	Merged           []int            `json:"merged"`
	ClosedUnmerged   []int            `json:"closedUnmerged"`
	FirstReview      *Dist            `json:"firstReview,omitempty"`
	Merge            *Dist            `json:"merge,omitempty"`
	Size             *Dist            `json:"size,omitempty"`
	ChangesRequested *RatioCount      `json:"changesRequested,omitempty"`
	Unreviewed       *WaitCount       `json:"unreviewed,omitempty"`
	OpenHealth       *OpenPRHealth    `json:"openHealth,omitempty"`
	Bot              *BotPRCounts     `json:"bot,omitempty"`
	Reviewers        []ReviewerStats  `json:"reviewers,omitempty"`
	Authors          []AuthorStats    `json:"authors,omitempty"`
	Previous         *ReviewsPrevious `json:"previous,omitempty"`
}

// ReviewsPrevious summarizes the immediately preceding equal-length window for
// one forge when covered by already-cached inputs (design.md D48).
type ReviewsPrevious struct {
	Merged         int    `json:"merged"`
	FirstReviewP50 *int64 `json:"firstReviewP50,omitempty"`
	MergeP50       *int64 `json:"mergeP50,omitempty"`
}

type OpenPRHealth struct {
	Unreviewed           int `json:"unreviewed"`
	ApprovedWaitingMerge int `json:"approvedWaitingMerge"`
	ChangesRequested     int `json:"changesRequested"`
	FailingChecks        int `json:"failingChecks"`
	Draft                int `json:"draft"`
}

type BotPRCounts struct {
	Opened         int `json:"opened"`
	Merged         int `json:"merged"`
	ClosedUnmerged int `json:"closedUnmerged"`
}

type WaitCount struct {
	Count  int    `json:"count"`
	Oldest *int64 `json:"oldest,omitempty"`
}

type ReviewerStats struct {
	Login            string     `json:"login"`
	Me               bool       `json:"me,omitempty"`
	Bot              bool       `json:"bot,omitempty"`
	Reviewed         int        `json:"reviewed"`
	Approved         int        `json:"approved"`
	ChangesRequested int        `json:"changesRequested"`
	Comments         int        `json:"comments"`
	FirstReview      *int64     `json:"firstReview,omitempty"`
	Waiting          *WaitCount `json:"waiting,omitempty"`
	ByBucket         []int      `json:"byBucket,omitempty"`
}

type AuthorStats struct {
	Login    string `json:"login"`
	Me       bool   `json:"me,omitempty"`
	Bot      bool   `json:"bot,omitempty"`
	Open     int    `json:"open"`
	Opened   int    `json:"opened"`
	Merged   int    `json:"merged"`
	Merge    *int64 `json:"merge,omitempty"`
	SizeP50  *int64 `json:"sizeP50,omitempty"`
	ByBucket []int  `json:"byBucket,omitempty"`
}

type ActivityPanel struct {
	Status string      `json:"status"`
	Reason string      `json:"reason,omitempty"`
	Repos  []RepoStats `json:"repos,omitempty"`
}

type RepoStats struct {
	Name     string            `json:"name"`
	Branch   string            `json:"branch"`
	Commits  []int             `json:"commits"`
	Added    []int             `json:"added"`
	Removed  []int             `json:"removed"`
	Daily    []int             `json:"daily,omitempty"`
	Authors  []CommitStats     `json:"authors,omitempty"`
	Areas    []AreaStats       `json:"areas,omitempty"`
	Previous *ActivityPrevious `json:"previous,omitempty"`
}

// ActivityPrevious summarizes the immediately preceding equal-length window for
// one repository when covered by already-cached inputs (design.md D48).
type ActivityPrevious struct {
	Commits int `json:"commits"`
}

type CommitStats struct {
	Name       string  `json:"name"`
	Me         bool    `json:"me,omitempty"`
	Commits    int     `json:"commits"`
	ActiveDays int     `json:"activeDays"`
	Share      float64 `json:"share"`
	Added      int     `json:"added"`
	Removed    int     `json:"removed"`
	ByBucket   []int   `json:"byBucket,omitempty"`
}

type AreaStats struct {
	Path    string `json:"path"`
	Commits int    `json:"commits"`
	Added   int    `json:"added"`
	Removed int    `json:"removed"`
}

type AgentsPanel struct {
	Status      string            `json:"status"`
	Reason      string            `json:"reason,omitempty"`
	Host        string            `json:"host,omitempty"`
	Closed      int               `json:"closed,omitempty"`
	Unknown     int               `json:"unknown,omitempty"`
	Sessions    *SessionStats     `json:"sessions,omitempty"`
	HandedOver  *RatioCount       `json:"handedOver,omitempty"`
	Independent *RatioCount       `json:"independent,omitempty"`
	Concurrency *ConcurrencyStats `json:"concurrency,omitempty"`
	HumanWait   *Dist             `json:"humanWait,omitempty"`
	Kinds       []AgentKind       `json:"kinds,omitempty"`
}

type ConcurrencyStats struct {
	Peak int `json:"peak"`
	P50  int `json:"p50"`
	P85  int `json:"p85"`
	N    int `json:"n"`
}

type SessionStats struct {
	P50    *int64  `json:"p50,omitempty"`
	P85    *int64  `json:"p85,omitempty"`
	Single float64 `json:"single"`
}

type RatioCount struct {
	Count int `json:"count"`
	Of    int `json:"of"`
}

type AgentKind struct {
	Agent       string `json:"agent"`
	Closed      int    `json:"closed"`
	ClaimToDone *Dist  `json:"claimToDone,omitempty"`
	ByBucket    []int  `json:"byBucket,omitempty"`
}

func UnavailableFlow(reason string) FlowPanel {
	return FlowPanel{Status: StatusUnavailable, Reason: reason}
}

func UnavailableReviews(reason string) ReviewsPanel {
	return ReviewsPanel{Status: StatusUnavailable, Reason: reason}
}

func UnavailableActivity(reason string) ActivityPanel {
	return ActivityPanel{Status: StatusUnavailable, Reason: reason}
}

func UnavailableAgents(reason string) AgentsPanel {
	return AgentsPanel{Status: StatusUnavailable, Reason: reason}
}
