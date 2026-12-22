package stats

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/changes"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/query"
)

func TestNewWindow(t *testing.T) {
	t.Parallel()
	denver, err := time.LoadLocation("America/Denver")
	if err != nil {
		t.Fatal(err)
	}
	mst := time.FixedZone("MST", -7*3600)

	cases := []struct {
		name        string
		now         time.Time
		dur         time.Duration
		wantBucket  string
		wantSince   string
		wantUntil   string
		wantBuckets []string
	}{
		{
			name:        "1d single day bucket",
			now:         time.Date(2026, 12, 21, 15, 30, 0, 0, mst),
			dur:         24 * time.Hour,
			wantBucket:  BucketDay,
			wantSince:   "2026-12-21T00:00:00-07:00",
			wantUntil:   "2026-12-22T00:00:00-07:00",
			wantBuckets: []string{"2026-12-21"},
		},
		{
			name:        "sub-day rounds up to today",
			now:         time.Date(2026, 12, 21, 15, 30, 0, 0, mst),
			dur:         6 * time.Hour,
			wantBucket:  BucketDay,
			wantSince:   "2026-12-21T00:00:00-07:00",
			wantUntil:   "2026-12-22T00:00:00-07:00",
			wantBuckets: []string{"2026-12-21"},
		},
		{
			name:        "7d calendar days",
			now:         time.Date(2026, 12, 21, 10, 0, 0, 0, mst),
			dur:         7 * 24 * time.Hour,
			wantBucket:  BucketDay,
			wantSince:   "2026-12-15T00:00:00-07:00",
			wantUntil:   "2026-12-22T00:00:00-07:00",
			wantBuckets: []string{"2026-12-15", "2026-12-16", "2026-12-17", "2026-12-18", "2026-12-19", "2026-12-20", "2026-12-21"},
		},
		{
			name:        "14d boundary stays day buckets",
			now:         time.Date(2026, 12, 21, 10, 0, 0, 0, mst),
			dur:         14 * 24 * time.Hour,
			wantBucket:  BucketDay,
			wantSince:   "2026-12-08T00:00:00-07:00",
			wantUntil:   "2026-12-22T00:00:00-07:00",
			wantBuckets: []string{"2026-12-08", "2026-12-09", "2026-12-10", "2026-12-11", "2026-12-12", "2026-12-13", "2026-12-14", "2026-12-15", "2026-12-16", "2026-12-17", "2026-12-18", "2026-12-19", "2026-12-20", "2026-12-21"},
		},
		{
			name:        "15d crosses to 3 week buckets",
			now:         time.Date(2026, 12, 21, 10, 0, 0, 0, mst),
			dur:         15 * 24 * time.Hour,
			wantBucket:  BucketWeek,
			wantSince:   "2026-12-01T00:00:00-07:00",
			wantUntil:   "2026-12-22T00:00:00-07:00",
			wantBuckets: []string{"2026-12-07", "2026-12-14", "2026-12-21"},
		},
		{
			name:        "4w matches docs/stats.md example",
			now:         time.Date(2026, 12, 21, 12, 0, 0, 0, mst),
			dur:         4 * 7 * 24 * time.Hour,
			wantBucket:  BucketWeek,
			wantSince:   "2026-11-24T00:00:00-07:00",
			wantUntil:   "2026-12-22T00:00:00-07:00",
			wantBuckets: []string{"2026-11-30", "2026-12-07", "2026-12-14", "2026-12-21"},
		},
		{
			name:        "30d extends back to 5 week buckets",
			now:         time.Date(2026, 12, 21, 12, 0, 0, 0, mst),
			dur:         30 * 24 * time.Hour,
			wantBucket:  BucketWeek,
			wantSince:   "2026-11-17T00:00:00-07:00",
			wantUntil:   "2026-12-22T00:00:00-07:00",
			wantBuckets: []string{"2026-11-23", "2026-11-30", "2026-12-07", "2026-12-14", "2026-12-21"},
		},
		{
			name:        "DST fall-back boundary (25h day on 2026-11-01)",
			now:         time.Date(2026, 11, 3, 9, 0, 0, 0, denver),
			dur:         5 * 24 * time.Hour,
			wantBucket:  BucketDay,
			wantSince:   "2026-10-30T00:00:00-06:00",
			wantUntil:   "2026-11-04T00:00:00-07:00",
			wantBuckets: []string{"2026-10-30", "2026-10-31", "2026-11-01", "2026-11-02", "2026-11-03"},
		},
		{
			name:        "DST spring-forward boundary (23h day on 2026-03-08)",
			now:         time.Date(2026, 3, 10, 9, 0, 0, 0, denver),
			dur:         5 * 24 * time.Hour,
			wantBucket:  BucketDay,
			wantSince:   "2026-03-06T00:00:00-07:00",
			wantUntil:   "2026-03-11T00:00:00-06:00",
			wantBuckets: []string{"2026-03-06", "2026-03-07", "2026-03-08", "2026-03-09", "2026-03-10"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w, err := NewWindow(tc.now, tc.dur)
			if err != nil {
				t.Fatalf("NewWindow: %v", err)
			}
			if w.Bucket != tc.wantBucket {
				t.Errorf("Bucket = %q, want %q", w.Bucket, tc.wantBucket)
			}
			if got := w.Since.Format(time.RFC3339); got != tc.wantSince {
				t.Errorf("Since = %q, want %q", got, tc.wantSince)
			}
			if got := w.Until.Format(time.RFC3339); got != tc.wantUntil {
				t.Errorf("Until = %q, want %q", got, tc.wantUntil)
			}
			if !slices.Equal(w.Buckets, tc.wantBuckets) {
				t.Errorf("Buckets = %v, want %v", w.Buckets, tc.wantBuckets)
			}
			// Verify contiguous non-overlapping bounds aligned to local midnight.
			for i, b := range w.Bounds {
				if b.Start.Hour() != 0 || b.Start.Minute() != 0 || b.End.Hour() != 0 || b.End.Minute() != 0 {
					t.Errorf("bucket %d not midnight-aligned: %v .. %v", i, b.Start, b.End)
				}
				if i > 0 && !b.Start.Equal(w.Bounds[i-1].End) {
					t.Errorf("gap/overlap between bucket %d and %d", i-1, i)
				}
				if got := w.BucketIndex(b.Start); got != i {
					t.Errorf("BucketIndex(start %v) = %d, want %d", b.Start, got, i)
				}
				if got := w.BucketIndex(b.End.Add(-time.Nanosecond)); got != i {
					t.Errorf("BucketIndex(end-1ns) = %d, want %d", got, i)
				}
			}
			if got := w.BucketIndex(w.Since.Add(-time.Nanosecond)); got != -1 {
				t.Errorf("before window: got %d, want -1", got)
			}
			if got := w.BucketIndex(w.Until); got != -1 {
				t.Errorf("at until: got %d, want -1", got)
			}
		})
	}

	// Verify DST fall-back day spans 25h and spring-forward day spans 23h.
	fall, _ := NewWindow(time.Date(2026, 11, 3, 9, 0, 0, 0, denver), 5*24*time.Hour)
	if got := fall.Bounds[2].End.Sub(fall.Bounds[2].Start); got != 25*time.Hour {
		t.Errorf("fall-back day duration = %v, want 25h", got)
	}
	spring, _ := NewWindow(time.Date(2026, 3, 10, 9, 0, 0, 0, denver), 5*24*time.Hour)
	if got := spring.Bounds[2].End.Sub(spring.Bounds[2].Start); got != 23*time.Hour {
		t.Errorf("spring-forward day duration = %v, want 23h", got)
	}

	if _, err := NewWindow(time.Now(), 0); err == nil {
		t.Error("expected error for zero duration")
	}
	if _, err := NewWindow(time.Now(), -time.Hour); err == nil {
		t.Error("expected error for negative duration")
	}
}

func TestComputeDist(t *testing.T) {
	t.Parallel()
	empty := ComputeDist(nil, 3, true)
	if empty.N != 0 || empty.Unknown != 3 || empty.P50 != nil || empty.P85 != nil || empty.Max != nil {
		t.Fatalf("empty dist = %+v", empty)
	}
	// 1..10 unsorted: nearest-rank p50 = ceil(5.0) = 5, p85 = ceil(8.5) = 9, max = 10.
	d := ComputeDist([]int64{10, 2, 8, 4, 6, 1, 9, 3, 7, 5}, 1, true)
	if d.N != 10 || d.Unknown != 1 || *d.P50 != 5 || *d.P85 != 9 || *d.Max != 10 {
		t.Fatalf("dist = %+v", d)
	}
	// Zero-second sample keeps pointers non-nil so JSON emits 0.
	zero := ComputeDist([]int64{0}, 0, true)
	if zero.P50 == nil || *zero.P50 != 0 || zero.P85 == nil || *zero.P85 != 0 || zero.Max == nil || *zero.Max != 0 {
		t.Fatalf("zero dist = %+v", zero)
	}
}

func TestComputeFlowAndMerge(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	w, err := NewWindow(now, 4*7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	statuses := []project.StatusConfig{
		{Key: "draft", Name: "Draft", Category: "backlog"},
		{Key: "todo", Name: "To Do", Category: "todo", Includes: []string{"queued"}},
		{Key: "in-progress", Name: "In Progress", Category: "active"},
		{Key: "done", Name: "Done", Category: "done"},
	}
	snap := query.Snapshot{
		Now:      now,
		Me:       map[string]string{"tasks": "@me"},
		Settings: project.Settings{Statuses: statuses},
		States: map[model.Ref]query.State{
			{Source: "tasks", ID: "BL-ARCH"}: {Archived: true},
		},
		Items: []model.Item{
			{Ref: model.Ref{Source: "tasks", ID: "BL-1"}, Status: "todo", Category: model.Todo, Assignees: []string{"@me"}, Created: now.Add(-2 * 24 * time.Hour)},
			{Ref: model.Ref{Source: "tasks", ID: "BL-2"}, Status: "queued", Category: model.Todo, Assignees: []string{"@me"}, Created: now.Add(-10 * 24 * time.Hour)},
			{Ref: model.Ref{Source: "tasks", ID: "BL-3"}, Status: "custom-open", Category: model.Active, Assignees: []string{"@me"}, Created: now.Add(-1 * 24 * time.Hour)},
			{Ref: model.Ref{Source: "tasks", ID: "BL-4"}, Status: "done", Category: model.Done, Assignees: []string{"@me"}, Created: now.Add(-3 * 24 * time.Hour)},
			{Ref: model.Ref{Source: "tasks", ID: "BL-5"}, Status: "todo", Category: model.Todo, Assignees: []string{"@other"}, Created: now.Add(-4 * 24 * time.Hour)},
			{Ref: model.Ref{Source: "tasks", ID: "BL-6"}, Status: "in-progress", Category: model.Active, Assignees: []string{"@me"}}, // unknown created
			{Ref: model.Ref{Source: "tasks", ID: "BL-ARCH"}, Status: "todo", Category: model.Todo, Assignees: []string{"@me"}, Created: now.Add(-2 * 24 * time.Hour)},
		},
	}

	q1, _ := query.Parse("assignee:me is:open", query.Options{})
	q2, _ := query.Parse("assignee:me", query.Options{})
	s1, err := ComputeFlow(context.Background(), snap, q1, w, now)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := ComputeFlow(context.Background(), snap, q2, w, now)
	if err != nil {
		t.Fatal(err)
	}
	f1, f2 := BuildFlow(s1), BuildFlow(s2)
	b1, _ := json.Marshal(f1)
	b2, _ := json.Marshal(f2)
	if string(b1) != string(b2) {
		t.Fatalf("state term changed flow:\n%s\nvs\n%s", b1, b2)
	}
	if f1.Query != "assignee:me" {
		t.Errorf("Query = %q, want assignee:me", f1.Query)
	}
	// Open for @me (excluding BL-4 done, BL-5 @other, BL-ARCH archived): BL-1, BL-2, BL-3, BL-6 = 4 open.
	if f1.Open.Count != 4 {
		t.Errorf("Open.Count = %d, want 4", f1.Open.Count)
	}
	// Workflow order: draft (0), todo (2: BL-1 + queued BL-2), in-progress (1: BL-6), custom-open (1: BL-3). Done omitted.
	wantStatuses := []struct {
		key   string
		count int
	}{{"draft", 0}, {"todo", 2}, {"in-progress", 1}, {"custom-open", 1}}
	if len(f1.Open.ByStatus) != len(wantStatuses) {
		t.Fatalf("ByStatus = %+v", f1.Open.ByStatus)
	}
	for i, want := range wantStatuses {
		got := f1.Open.ByStatus[i]
		if got.Status != want.key || got.Count != want.count {
			t.Errorf("ByStatus[%d] = %+v, want %+v", i, got, want)
		}
	}
	// Ages for BL-1 (2d), BL-2 (10d), BL-3 (1d); BL-6 unknown.
	if f1.Open.Age.N != 3 || f1.Open.Age.Unknown != 1 || *f1.Open.Age.P50 != 2*86400 || *f1.Open.Age.P85 != 10*86400 || *f1.Open.Age.Max != 10*86400 {
		t.Errorf("Age = %+v", f1.Open.Age)
	}
	// Created for @me (excluding BL-ARCH): BL-1 (-2d), BL-3 (-1d), BL-4 (-3d) in last week; BL-2 (-10d) in previous week.
	if !slices.Equal(f1.Created, []int{0, 0, 1, 3}) {
		t.Errorf("Created = %v, want [0 0 1 3]", f1.Created)
	}

	// Cancellation returns early.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ComputeFlow(cancelled, snap, q1, w, now); err != context.Canceled {
		t.Errorf("cancelled ComputeFlow err = %v, want context.Canceled", err)
	}

	// MergeFlow merges raw samples rather than per-project percentiles:
	// Project A has 1 sample [100]; Project B has 9 samples [1,2,3,4,5,6,7,8,9].
	// Average of medians (100 and 5) would be 52; true merged median of 10 samples is 5, p85 is 9, max is 100.
	merged := MergeFlow("", 4,
		FlowSamples{
			OpenCount:    1,
			OpenByStatus: []StatusCount{{Status: "todo", Name: "To Do", Category: "todo", Count: 1, Configured: true}},
			AgeSamples:   []int64{100},
			Created:      []int{1, 0, 0, 0},
		},
		FlowSamples{
			OpenCount:    9,
			OpenByStatus: []StatusCount{{Status: "todo", Name: "To Do", Category: "todo", Count: 9, Configured: true}},
			AgeSamples:   []int64{1, 2, 3, 4, 5, 6, 7, 8, 9},
			AgeUnknown:   2,
			Created:      []int{0, 2, 3, 4},
		},
	)
	if merged.Open.Count != 10 || !slices.Equal(merged.Created, []int{1, 2, 3, 4}) {
		t.Fatalf("merged counts = %+v, created=%v", merged.Open, merged.Created)
	}
	if merged.Open.Age.N != 10 || merged.Open.Age.Unknown != 2 || *merged.Open.Age.P50 != 5 || *merged.Open.Age.P85 != 9 || *merged.Open.Age.Max != 100 {
		t.Fatalf("merged age = %+v (must merge raw samples, not per-project percentiles)", merged.Open.Age)
	}
}

func TestFormatDuration(t *testing.T) {
	t.Parallel()
	cases := []struct {
		sec  int64
		want string
	}{
		{-5, "0s"},
		{0, "0s"},
		{45, "45s"},
		{2280, "38m"},
		{3590, "1h"},
		{18000, "5h"},
		{86300, "1d"},
		{259200, "3d"},
		{2937600, "34d"},
		{42 * 86400, "6w"},
	}
	for _, tc := range cases {
		if got := FormatDuration(tc.sec); got != tc.want {
			t.Errorf("FormatDuration(%d) = %q, want %q", tc.sec, got, tc.want)
		}
	}
}

func TestUnavailablePanelsJSONShape(t *testing.T) {
	t.Parallel()
	raw, err := json.Marshal(Report{
		Flow:     UnavailableFlow("boom"),
		Reviews:  UnavailableReviews(NotImplementedReason),
		Activity: UnavailableActivity(NotImplementedReason),
		Agents:   UnavailableAgents(NotImplementedReason),
	})
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"flow", "reviews", "activity", "agents"} {
		panel := decoded[name]
		if len(panel) != 2 || panel["status"] != StatusUnavailable || panel["reason"] == "" {
			t.Errorf("%s unavailable JSON = %v, want only status and reason", name, panel)
		}
	}
}

// Catches closed/canceled bucketing, cycle-time unknown-never-zero, time in
// status, past-p85, working-tree overlay, and unknown counts for sources
// without timelines.
func TestComputeFlowWithTimelinesMetricsAndUnknowns(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	w, err := NewWindow(now, 4*7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	statuses := []project.StatusConfig{
		{Key: "todo", Name: "To Do", Category: "todo"},
		{Key: "active", Name: "In Progress", Category: "active"},
		{Key: "done", Name: "Done", Category: "done"},
		{Key: "canceled", Name: "Canceled", Category: "canceled"},
	}
	day := 24 * time.Hour
	snap := query.Snapshot{
		Now:      now,
		Settings: project.Settings{Statuses: statuses},
		States: map[model.Ref]query.State{
			{Source: "tasks", ID: "BL-2"}: {Archived: true},
		},
		Items: []model.Item{
			// BL-1: todo -> active -> done (lead 4d, cycle 1d), closed in week 3.
			{Ref: model.Ref{Source: "tasks", ID: "BL-1"}, Status: "done", Category: model.Done, Created: now.Add(-14 * day), Updated: now.Add(-10 * day)},
			// BL-2 (archived): todo -> active -> canceled (lead 5d, cycle 2d), closed in week 4.
			{Ref: model.Ref{Source: "tasks", ID: "BL-2"}, Status: "canceled", Category: model.Canceled, Created: now.Add(-7 * day), Updated: now.Add(-2 * day)},
			// BL-3: todo -> done with NO active status (lead 3d, cycle MUST be unknown, never 0).
			{Ref: model.Ref{Source: "tasks", ID: "BL-3"}, Status: "done", Category: model.Done, Created: now.Add(-4 * day), Updated: now.Add(-1 * day)},
			// BL-4: active for 5d (exceeds cycle p85 of 2d -> counts in pastP85).
			{Ref: model.Ref{Source: "tasks", ID: "BL-4"}, Status: "active", Category: model.Active, Created: now.Add(-6 * day), Updated: now.Add(-5 * day)},
			// BL-5: active for 1d (does NOT exceed cycle p85 of 2d).
			{Ref: model.Ref{Source: "tasks", ID: "BL-5"}, Status: "active", Category: model.Active, Created: now.Add(-2 * day), Updated: now.Add(-1 * day)},
			// BL-6: uncommitted move from active -> done in working tree (lead 2d, cycle 1d).
			{Ref: model.Ref{Source: "tasks", ID: "BL-6"}, Status: "done", Category: model.Done, Created: now.Add(-3 * day), Updated: now.Add(-1 * day)},
			// GH-1: closed item on a remote source without a timeline -> unknown in lead and cycle.
			{Ref: model.Ref{Source: "remote", ID: "GH-1"}, Status: "done", Category: model.Done, Created: now.Add(-5 * day), Updated: now.Add(-1 * day)},
		},
	}

	timelines := map[string]SourceTimeline{
		"tasks": {
			Full: true,
			Transitions: map[string][]StatusTransition{
				"BL-1": {
					{Time: now.Add(-14 * day), Status: "todo"},
					{Time: now.Add(-11 * day), Status: "active"},
					{Time: now.Add(-10 * day), Status: "done"},
				},
				"BL-2": {
					{Time: now.Add(-7 * day), Status: "todo"},
					{Time: now.Add(-4 * day), Status: "active"},
					{Time: now.Add(-2 * day), Status: "canceled"},
				},
				"BL-3": {
					{Time: now.Add(-4 * day), Status: "todo"},
					{Time: now.Add(-1 * day), Status: "done"},
				},
				"BL-4": {
					{Time: now.Add(-6 * day), Status: "todo"},
					{Time: now.Add(-5 * day), Status: "active"},
				},
				"BL-5": {
					{Time: now.Add(-2 * day), Status: "todo"},
					{Time: now.Add(-1 * day), Status: "active"},
				},
				"BL-6": {
					{Time: now.Add(-3 * day), Status: "todo"},
					{Time: now.Add(-2 * day), Status: "active"},
				},
			},
		},
		"remote": {Full: false},
	}

	samples, err := ComputeFlowWithTimelines(context.Background(), snap, query.Query{}, w, now, timelines)
	if err != nil {
		t.Fatal(err)
	}
	flow := BuildFlow(samples)
	if flow.Status != StatusPartial || flow.Reason != "no time in status for remote" {
		t.Fatalf("status = %q reason=%q, want partial (no time in status for remote)", flow.Status, flow.Reason)
	}
	// Week 3: BL-1 (1 closed). Week 4: BL-2, BL-3, BL-6 (3 closed, 1 canceled).
	if !slices.Equal(flow.Closed, []int{0, 0, 1, 3}) {
		t.Errorf("closed = %v, want [0 0 1 3]", flow.Closed)
	}
	if !slices.Equal(flow.Canceled, []int{0, 0, 0, 1}) {
		t.Errorf("canceled = %v, want [0 0 0 1]", flow.Canceled)
	}
	// Lead samples: [2d, 3d, 4d, 5d] -> n=4, unknown=1 (GH-1), p50=3d, p85=5d.
	if flow.Lead == nil || flow.Lead.N != 4 || flow.Lead.Unknown != 1 || *flow.Lead.P50 != 3*86400 || *flow.Lead.P85 != 5*86400 {
		t.Errorf("lead = %+v, want n=4 unknown=1 p50=3d p85=5d", flow.Lead)
	}
	// Cycle samples: [1d, 1d, 2d] -> n=3, unknown=2 (BL-3 never active + GH-1 no timeline), p50=1d, p85=2d.
	if flow.Cycle == nil || flow.Cycle.N != 3 || flow.Cycle.Unknown != 2 || *flow.Cycle.P50 != 86400 || *flow.Cycle.P85 != 2*86400 {
		t.Errorf("cycle = %+v, want n=3 unknown=2 p50=1d p85=2d", flow.Cycle)
	}
	// Past p85: BL-4 (5d > 2d) yes, BL-5 (1d <= 2d) no -> 1 active.
	if flow.PastP85 == nil || *flow.PastP85 != 1 {
		t.Errorf("pastP85 = %v, want 1", flow.PastP85)
	}
	if !slices.Equal(flow.PastP85Refs, []string{"tasks:BL-4"}) {
		t.Errorf("pastP85Refs = %v, want [tasks:BL-4]", flow.PastP85Refs)
	}
	if raw, err := json.Marshal(flow); err != nil {
		t.Fatalf("marshal flow: %v", err)
	} else if strings.Contains(string(raw), "PastP85Refs") || strings.Contains(string(raw), "pastP85Refs") {
		t.Errorf("PastP85Refs must be excluded from JSON: %s", raw)
	}
	// Time in status: todo (6 departures) and active (3 departures) in workflow order.
	if len(flow.InStatus) != 2 || flow.InStatus[0].Status != "todo" || flow.InStatus[0].N != 6 || flow.InStatus[1].Status != "active" || flow.InStatus[1].N != 3 {
		t.Errorf("inStatus = %+v", flow.InStatus)
	}

	// Single item closed without active status must report cycle P50==nil, N==0, Unknown==1 (never 0).
	noActiveSnap := query.Snapshot{
		Now:      now,
		Settings: project.Settings{Statuses: statuses},
		Items: []model.Item{
			{Ref: model.Ref{Source: "tasks", ID: "BL-3"}, Status: "done", Category: model.Done, Created: now.Add(-4 * day), Updated: now.Add(-1 * day)},
		},
	}
	noActiveSamples, err := ComputeFlowWithTimelines(context.Background(), noActiveSnap, query.Query{}, w, now, map[string]SourceTimeline{
		"tasks": {Full: true, Transitions: map[string][]StatusTransition{
			"BL-3": {{Time: now.Add(-4 * day), Status: "todo"}, {Time: now.Add(-1 * day), Status: "done"}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	noActiveFlow := BuildFlow(noActiveSamples)
	if noActiveFlow.Cycle == nil || noActiveFlow.Cycle.N != 0 || noActiveFlow.Cycle.Unknown != 1 || noActiveFlow.Cycle.P50 != nil || noActiveFlow.Cycle.P85 != nil {
		t.Errorf("no-active cycle = %+v, want n=0 unknown=1 p50=nil p85=nil", noActiveFlow.Cycle)
	}
	if noActiveFlow.PastP85 != nil {
		t.Errorf("pastP85 without cycle p85 = %v, want nil", *noActiveFlow.PastP85)
	}
}

// Catches forecast omission under 4 week buckets and median-only output when
// the 15th-percentile slow rate is zero.
func TestComputeFlowForecastRules(t *testing.T) {
	t.Parallel()

	// Fewer than 4 week buckets -> omitted.
	fDay := BuildFlow(FlowSamples{
		BucketKind:   BucketDay,
		HasTimelines: true,
		OpenCount:    10,
		Closed:       []int{2, 2, 2, 2, 2, 2, 2},
	})
	if fDay.Forecast != nil {
		t.Errorf("day-bucket forecast = %+v, want nil", fDay.Forecast)
	}
	fThreeWeeks := BuildFlow(FlowSamples{
		BucketKind:   BucketWeek,
		HasTimelines: true,
		OpenCount:    10,
		Closed:       []int{3, 4, 5},
	})
	if fThreeWeeks.Forecast != nil {
		t.Errorf("3-week forecast = %+v, want nil", fThreeWeeks.Forecast)
	}

	// Docs example: 31 open, closed [9, 14, 12, 23] -> rate=12 (3w), rateSlow=9 (4w).
	fBoth := BuildFlow(FlowSamples{
		BucketKind:   BucketWeek,
		HasTimelines: true,
		OpenCount:    31,
		Closed:       []int{9, 14, 12, 23},
	})
	if fBoth.Forecast == nil || fBoth.Forecast.Open != 31 || fBoth.Forecast.Weeks != 3 || fBoth.Forecast.WeeksSlow != 4 || fBoth.Forecast.Rate != 12 || fBoth.Forecast.RateSlow != 9 {
		t.Errorf("forecast = %+v, want open=31 weeks=3 weeksSlow=4 rate=12 rateSlow=9", fBoth.Forecast)
	}

	// Slow rate == 0 -> median only, slow fields omitted in JSON.
	fZeroSlow := BuildFlow(FlowSamples{
		BucketKind:   BucketWeek,
		HasTimelines: true,
		OpenCount:    31,
		Closed:       []int{0, 12, 14, 23},
	})
	if fZeroSlow.Forecast == nil || fZeroSlow.Forecast.Weeks != 3 || fZeroSlow.Forecast.Rate != 12 || fZeroSlow.Forecast.WeeksSlow != 0 || fZeroSlow.Forecast.RateSlow != 0 {
		t.Fatalf("zero-slow forecast = %+v, want weeks=3 rate=12 slow omitted", fZeroSlow.Forecast)
	}
	raw, err := json.Marshal(fZeroSlow.Forecast)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"open":31,"weeks":3,"rate":12}` {
		t.Errorf("zero-slow JSON = %s, want {\"open\":31,\"weeks\":3,\"rate\":12}", raw)
	}

	// Median rate == 0 -> omitted.
	fZeroMedian := BuildFlow(FlowSamples{
		BucketKind:   BucketWeek,
		HasTimelines: true,
		OpenCount:    10,
		Closed:       []int{0, 0, 0, 2},
	})
	if fZeroMedian.Forecast != nil {
		t.Errorf("zero-median forecast = %+v, want nil", fZeroMedian.Forecast)
	}
}

func TestComputeFlowRemoteThreePointTimelines(t *testing.T) {
	now := time.Date(2026, 12, 21, 15, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	w, err := NewWindow(now, 28*day)
	if err != nil {
		t.Fatal(err)
	}
	statuses := []project.StatusConfig{
		{Key: "todo", Name: "Todo", Category: "todo"},
		{Key: "active", Name: "In Progress", Category: "active"},
		{Key: "done", Name: "Done", Category: "done"},
		{Key: "canceled", Name: "Canceled", Category: "canceled"},
	}

	snap := query.Snapshot{
		Now:      now,
		Settings: project.Settings{Statuses: statuses},
		States: map[model.Ref]query.State{
			{Source: "linear", ID: "ENG-2"}: {Archived: true},
		},
		Items: []model.Item{
			// Native item with full timeline: lead 4d, cycle 1d, closed week 3.
			{Ref: model.Ref{Source: "tasks", ID: "BL-1"}, Status: "done", Category: model.Done, Created: now.Add(-14 * day), Updated: now.Add(-10 * day)},
			// Linear done item: lead 3d, cycle 1d, closed week 4.
			{Ref: model.Ref{Source: "linear", ID: "ENG-1"}, Status: "done", Category: model.Done, Created: now.Add(-4 * day), Started: now.Add(-2 * day), Closed: now.Add(-1 * day), Updated: now.Add(-1 * day)},
			// Linear archived canceled item (Category forced to Backlog by adapter, stateType=canceled): lead 5d, cycle 2d, closed week 4.
			{Ref: model.Ref{Source: "linear", ID: "ENG-2"}, Status: "canceled", Category: model.Backlog, Created: now.Add(-7 * day), Started: now.Add(-4 * day), Closed: now.Add(-2 * day), Updated: now.Add(-2 * day), Fields: map[string]any{"stateType": "canceled"}},
			// Linear active item started 5d ago (> cycle p85 of 2d -> counts in pastP85).
			{Ref: model.Ref{Source: "linear", ID: "ENG-3"}, Status: "active", Category: model.Active, Created: now.Add(-6 * day), Started: now.Add(-5 * day), Updated: now.Add(-5 * day)},
			// GitHub closed issue: lead 6d, no start -> cycle unknown, closed week 4.
			{Ref: model.Ref{Source: "gh", ID: "12"}, Status: "done", Category: model.Done, Created: now.Add(-8 * day), Closed: now.Add(-2 * day), Updated: now.Add(-2 * day)},
			// Jira closed issue with missing resolutiondate: MUST be unknown, never timed by Updated.
			{Ref: model.Ref{Source: "jira", ID: "1001"}, Status: "done", Category: model.Done, Created: now.Add(-5 * day), Updated: now.Add(-1 * day)},
			// Reopened GitHub issue (open, zero Closed): must not count as closed.
			{Ref: model.Ref{Source: "gh", ID: "13"}, Status: "todo", Category: model.Todo, Created: now.Add(-9 * day), Updated: now.Add(-1 * day)},
		},
	}

	timelines := map[string]SourceTimeline{
		"tasks": {
			Full: true,
			Transitions: map[string][]StatusTransition{
				"BL-1": {
					{Time: now.Add(-14 * day), Status: "todo"},
					{Time: now.Add(-11 * day), Status: "active"},
					{Time: now.Add(-10 * day), Status: "done"},
				},
			},
		},
		"linear": {Full: false},
		"gh":     {Full: false},
		"jira":   {Full: false},
	}

	// Mixed population: native + remote merge; Flow is partial naming each remote source.
	samples, err := ComputeFlowWithTimelines(context.Background(), snap, query.Query{}, w, now, timelines)
	if err != nil {
		t.Fatal(err)
	}
	flow := BuildFlow(samples)
	if flow.Status != StatusPartial {
		t.Fatalf("mixed status = %q, want partial", flow.Status)
	}
	wantReason := "no time in status for gh; no time in status for jira; no time in status for linear"
	if flow.Reason != wantReason {
		t.Errorf("mixed reason = %q, want %q", flow.Reason, wantReason)
	}
	// Week 3: BL-1 (1). Week 4: ENG-1, ENG-2, gh:12 (3 closed, 1 canceled). jira:1001 has no close time -> not in closed.
	if !slices.Equal(flow.Closed, []int{0, 0, 1, 3}) {
		t.Errorf("closed = %v, want [0 0 1 3]", flow.Closed)
	}
	if !slices.Equal(flow.Canceled, []int{0, 0, 0, 1}) {
		t.Errorf("canceled = %v, want [0 0 0 1]", flow.Canceled)
	}
	// Lead samples: [3d, 4d, 5d, 6d] -> n=4, unknown=1 (jira:1001), p50=4d, p85=6d.
	if flow.Lead == nil || flow.Lead.N != 4 || flow.Lead.Unknown != 1 || *flow.Lead.P50 != 4*86400 || *flow.Lead.P85 != 6*86400 {
		t.Errorf("lead = %+v, want n=4 unknown=1 p50=4d p85=6d", flow.Lead)
	}
	// Cycle samples: [1d, 1d, 2d] -> n=3, unknown=2 (gh:12 no start + jira:1001 no close), p50=1d, p85=2d.
	if flow.Cycle == nil || flow.Cycle.N != 3 || flow.Cycle.Unknown != 2 || *flow.Cycle.P50 != 86400 || *flow.Cycle.P85 != 2*86400 {
		t.Errorf("cycle = %+v, want n=3 unknown=2 p50=1d p85=2d", flow.Cycle)
	}
	// Past p85: ENG-3 (active 5d > 2d) -> 1.
	if flow.PastP85 == nil || *flow.PastP85 != 1 {
		t.Errorf("pastP85 = %v, want 1", flow.PastP85)
	}
	// Time in status comes only from native tasks (BL-1: todo 3d, active 1d).
	if len(flow.InStatus) != 2 || flow.InStatus[0].Status != "todo" || flow.InStatus[0].N != 1 || flow.InStatus[1].Status != "active" || flow.InStatus[1].N != 1 {
		t.Errorf("inStatus = %+v, want todo(1) and active(1)", flow.InStatus)
	}

	// Native-only query excludes remote sources from the population -> status ok, no partial reason.
	nativeOnly, err := query.Parse("source:tasks", query.Options{})
	if err != nil {
		t.Fatal(err)
	}
	nativeSamples, err := ComputeFlowWithTimelines(context.Background(), snap, nativeOnly, w, now, timelines)
	if err != nil {
		t.Fatal(err)
	}
	nativeFlow := BuildFlow(nativeSamples)
	if nativeFlow.Status != StatusOK || nativeFlow.Reason != "" {
		t.Errorf("native-only status = %q reason = %q, want ok with empty reason", nativeFlow.Status, nativeFlow.Reason)
	}
}

// Catches regressions in Flow proof aggregation: miscounting Human or unchecked
// entries, classifying unknown/unlinked items as unproved, or dropping partial
// proof state during loading or workspace merges.
func TestFlowProof(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	w, err := NewWindow(now, 4*7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	day := 24 * time.Hour
	bucket2 := now.Add(-10 * day) // week 3 (index 2)
	bucket3 := now.Add(-2 * day)  // week 4 (index 3)
	before := now.Add(-40 * day)

	snap := query.Snapshot{
		Settings: project.Settings{
			Statuses: []project.StatusConfig{
				{Key: "todo", Name: "To Do", Category: "todo"},
				{Key: "active", Name: "In Progress", Category: "active"},
				{Key: "done", Name: "Done", Category: "done"},
			},
		},
		Now:    now,
		States: map[model.Ref]query.State{},
		Items: []model.Item{
			// Bucket 2, proved (all checked non-Human entries current):
			// 2 ran (1 criterion + 1 DoD), 1 claimed, 0 missing; Human and unchecked ignored.
			{
				Ref:      model.Ref{Source: "tasks", ID: "BL-1"},
				Status:   "done",
				Category: model.Done,
				Created:  bucket2.Add(-3 * day),
				Updated:  bucket2,
				Criteria: []model.Criterion{
					{Text: "Unit tests pass", Checked: true, Evidence: "ran 111111111111: go test ./..."},
					{Text: "Tour checked", Checked: true, Evidence: "claimed 111111111111: tour step 1"},
					{Text: "Human: sign off release", Checked: true, Evidence: "signed by owner"},
					{Text: "Not done yet", Checked: false, Evidence: "ran 111111111111: ignored"},
				},
				DoD: []model.Criterion{
					{Text: "task ci passes", Checked: true, Evidence: "ran 111111111111: task ci"},
				},
			},
			// Bucket 3, unproved (linked change derivable, has missing entry):
			// 1 ran, 0 claimed, 1 missing.
			{
				Ref:      model.Ref{Source: "tasks", ID: "BL-2"},
				Status:   "done",
				Category: model.Done,
				Created:  bucket3.Add(-2 * day),
				Updated:  bucket3,
				Criteria: []model.Criterion{
					{Text: "Checks run", Checked: true, Evidence: "ran 222222222222: go test ./internal/stats"},
					{Text: "Docs updated", Checked: true, Evidence: ""},
				},
			},
			// Bucket 3, unknown (no linked change or underivable state):
			// 1 claimed (unstamped plain text), counted in unknown, never as unproved.
			{
				Ref:      model.Ref{Source: "tasks", ID: "BL-3"},
				Status:   "done",
				Category: model.Done,
				Created:  bucket3.Add(-2 * day),
				Updated:  bucket3,
				Criteria: []model.Criterion{
					{Text: "Verified manually", Checked: true, Evidence: "checked locally"},
				},
			},
			// Bucket 3, only Human + unchecked entries: contributes 0 entries and 0 proved/unknown items.
			{
				Ref:      model.Ref{Source: "tasks", ID: "BL-4"},
				Status:   "done",
				Category: model.Done,
				Created:  bucket3.Add(-2 * day),
				Updated:  bucket3,
				Criteria: []model.Criterion{
					{Text: "Human: publish notes", Checked: true, Evidence: ""},
					{Text: "Optional follow-up", Checked: false},
				},
			},
			// Bucket 3, source without criteria: excluded from proof entirely.
			{
				Ref:      model.Ref{Source: "github", ID: "42"},
				Status:   "done",
				Category: model.Done,
				Created:  bucket3.Add(-2 * day),
				Closed:   bucket3,
				Criteria: []model.Criterion{
					{Text: "Ignored remote", Checked: true, Evidence: "ran 333333333333: noop"},
				},
			},
			// Closed before window: excluded.
			{
				Ref:      model.Ref{Source: "tasks", ID: "BL-5"},
				Status:   "done",
				Category: model.Done,
				Created:  before.Add(-2 * day),
				Updated:  before,
				Criteria: []model.Criterion{
					{Text: "Old check", Checked: true, Evidence: "ran 444444444444: old"},
				},
			},
			// Still open: excluded.
			{
				Ref:      model.Ref{Source: "tasks", ID: "BL-6"},
				Status:   "todo",
				Category: model.Todo,
				Created:  bucket3,
				Updated:  bucket3,
				Criteria: []model.Criterion{
					{Text: "Open check", Checked: true, Evidence: "ran 555555555555: open"},
				},
			},
		},
	}

	timelines := map[string]SourceTimeline{
		"tasks": {
			Full: true,
			Transitions: map[string][]StatusTransition{
				"BL-1": {{Time: bucket2.Add(-3 * day), Status: "todo"}, {Time: bucket2, Status: "done"}},
				"BL-2": {{Time: bucket3.Add(-2 * day), Status: "todo"}, {Time: bucket3, Status: "done"}},
				"BL-3": {{Time: bucket3.Add(-2 * day), Status: "todo"}, {Time: bucket3, Status: "done"}},
				"BL-4": {{Time: bucket3.Add(-2 * day), Status: "todo"}, {Time: bucket3, Status: "done"}},
				"BL-5": {{Time: before.Add(-2 * day), Status: "todo"}, {Time: before, Status: "done"}},
				"BL-6": {{Time: bucket3, Status: "todo"}},
			},
		},
		"github": {Full: false},
	}
	proofIn := &ProofInput{
		CriteriaSources: map[string]bool{"tasks": true},
		Items: map[model.Ref]ItemProofStatus{
			{Source: "tasks", ID: "BL-1"}: ItemProofCurrent,
			{Source: "tasks", ID: "BL-2"}: ItemProofUnproved,
			{Source: "tasks", ID: "BL-3"}: ItemProofUnknown,
		},
	}

	samples, err := ComputeFlowWithInputs(context.Background(), snap, query.Query{}, w, now, FlowInputs{
		Timelines: timelines,
		Proof:     proofIn,
	})
	if err != nil {
		t.Fatal(err)
	}
	flow := BuildFlow(samples)
	if flow.Proof == nil {
		t.Fatal("expected Flow.Proof to be populated")
	}

	// Observed: bucket 2 has 2 ran, 1 claimed, 0 missing; bucket 3 has 1 ran, 1 claimed, 1 missing.
	// Total: 3 ran, 2 claimed, 1 missing -> share = 3/6 = 0.5.
	obs := flow.Proof.Observed
	if !slices.Equal(obs.Ran, []int{0, 0, 2, 1}) {
		t.Errorf("observed.ran = %v, want [0 0 2 1]", obs.Ran)
	}
	if !slices.Equal(obs.Claimed, []int{0, 0, 1, 1}) {
		t.Errorf("observed.claimed = %v, want [0 0 1 1]", obs.Claimed)
	}
	if !slices.Equal(obs.Missing, []int{0, 0, 0, 1}) {
		t.Errorf("observed.missing = %v, want [0 0 0 1]", obs.Missing)
	}
	if obs.Share == nil || *obs.Share != 0.5 {
		t.Errorf("observed.share = %v, want 0.5", obs.Share)
	}

	// Proved: bucket 2 has 1/1 current, 0 unknown; bucket 3 has 0/1 current, 1 unknown (BL-3).
	// Total: 1/2 current (share = 0.5), 1 unknown (never counted in Of).
	prv := flow.Proof.Proved
	if prv.Status != StatusOK || prv.Reason != "" {
		t.Errorf("proved status/reason = %q/%q, want ok/empty", prv.Status, prv.Reason)
	}
	if !slices.Equal(prv.Current, []int{0, 0, 1, 0}) {
		t.Errorf("proved.current = %v, want [0 0 1 0]", prv.Current)
	}
	if !slices.Equal(prv.Of, []int{0, 0, 1, 1}) {
		t.Errorf("proved.of = %v, want [0 0 1 1]", prv.Of)
	}
	if !slices.Equal(prv.Unknown, []int{0, 0, 0, 1}) {
		t.Errorf("proved.unknown = %v, want [0 0 0 1]", prv.Unknown)
	}
	if prv.Share == nil || *prv.Share != 0.5 {
		t.Errorf("proved.share = %v, want 0.5", prv.Share)
	}

	// Partial proof state while loading marks only proved partial (never the
	// Flow panel itself when timelines are complete) and merges cleanly across
	// workspace projects.
	loadingProof := &ProofInput{
		CriteriaSources: map[string]bool{"tasks": true},
		Partial:         true,
		Reason:          "deriving proof state",
	}
	loadingSamples, err := ComputeFlowWithInputs(context.Background(), snap, query.Query{
		Terms: []query.Term{{Field: "source", Values: []query.Value{{Text: "tasks"}}}},
	}, w, now, FlowInputs{
		Timelines: timelines,
		Proof:     loadingProof,
	})
	if err != nil {
		t.Fatal(err)
	}
	loadingFlow := BuildFlow(loadingSamples)
	if loadingFlow.Status != StatusOK || loadingFlow.Reason != "" {
		t.Errorf("loading flow status/reason = %q/%q, want ok/empty (only proved should be partial)", loadingFlow.Status, loadingFlow.Reason)
	}
	if loadingFlow.Proof == nil || loadingFlow.Proof.Proved.Status != StatusPartial || loadingFlow.Proof.Proved.Reason != "deriving proof state" {
		t.Errorf("loading proved = %+v, want partial/deriving proof state", loadingFlow.Proof)
	}
	merged := MergeFlow("", len(w.Bounds), samples, loadingSamples)
	if merged.Proof == nil {
		t.Fatal("merged Flow.Proof is nil")
	}
	if merged.Proof.Proved.Status != StatusPartial || merged.Proof.Proved.Reason != "deriving proof state" {
		t.Errorf("merged proved status/reason = %q/%q, want partial/deriving proof state", merged.Proof.Proved.Status, merged.Proof.Proved.Reason)
	}
	// Observed ran doubled: [0 0 4 2].
	if !slices.Equal(merged.Proof.Observed.Ran, []int{0, 0, 4, 2}) {
		t.Errorf("merged observed.ran = %v, want [0 0 4 2]", merged.Proof.Observed.Ran)
	}
	// Loading pass had all 3 items unknown; merged unknown = [0 0 1 3].
	if !slices.Equal(merged.Proof.Proved.Unknown, []int{0, 0, 1, 3}) {
		t.Errorf("merged proved.unknown = %v, want [0 0 1 3]", merged.Proof.Proved.Unknown)
	}
}

// Catches regressions in per-bucket p50 duration trends (Flow lead/cycle,
// Reviews firstReview/merge), workspace raw-sample merging per bucket, single-
// bucket omission, and per-person/per-agent byBucket count slices across
// Reviews, Activity, and Agents.
func TestStatsBucketTrends(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	w, err := NewWindow(now, 4*7*24*time.Hour) // 4 week buckets: [0..3]
	if err != nil {
		t.Fatal(err)
	}
	bMid := func(i int) time.Time { return w.Bounds[i].Start.Add(3 * 24 * time.Hour) }

	// 1. Flow lead/cycle byBucket + empty bucket null + workspace raw-sample merge.
	// Project A closes one item in bucket 0 (lead 100s, cycle 10s) and one in bucket 2 (lead 900s, cycle 90s).
	// Project B closes three items in bucket 0 (lead 10s, 20s, 30s; cycle 1s, 2s, 3s).
	// Merged bucket 0 lead samples: [10, 20, 30, 100] -> nearest-rank p50 = 20 (NOT median of medians).
	// Bucket 1 and 3 have 0 samples -> nil (JSON null).
	settings := project.Settings{
		Statuses: []project.StatusConfig{
			{Key: "todo", Name: "To Do", Category: "todo"},
			{Key: "active", Name: "Active", Category: "active"},
			{Key: "done", Name: "Done", Category: "done"},
		},
	}
	makeItem := func(id string, created time.Time) model.Item {
		return model.Item{
			Ref:      model.Ref{Source: "tasks", ID: id},
			Status:   "done",
			Category: model.Done,
			Created:  created,
			Updated:  created.Add(time.Hour),
		}
	}
	snapA := query.Snapshot{
		Settings: settings,
		Now:      now,
		Items: []model.Item{
			makeItem("A-1", bMid(0).Add(-100*time.Second)),
			makeItem("A-2", bMid(2).Add(-900*time.Second)),
		},
		States: map[model.Ref]query.State{},
	}
	tlA := map[string]SourceTimeline{
		"tasks": {
			Full: true,
			Transitions: map[string][]StatusTransition{
				"A-1": {{Time: bMid(0).Add(-10 * time.Second), Status: "active"}, {Time: bMid(0), Status: "done"}},
				"A-2": {{Time: bMid(2).Add(-90 * time.Second), Status: "active"}, {Time: bMid(2), Status: "done"}},
			},
		},
	}
	snapB := query.Snapshot{
		Settings: settings,
		Now:      now,
		Items: []model.Item{
			makeItem("B-1", bMid(0).Add(-10*time.Second)),
			makeItem("B-2", bMid(0).Add(-20*time.Second)),
			makeItem("B-3", bMid(0).Add(-30*time.Second)),
		},
		States: map[model.Ref]query.State{},
	}
	tlB := map[string]SourceTimeline{
		"tasks": {
			Full: true,
			Transitions: map[string][]StatusTransition{
				"B-1": {{Time: bMid(0).Add(-1 * time.Second), Status: "active"}, {Time: bMid(0), Status: "done"}},
				"B-2": {{Time: bMid(0).Add(-2 * time.Second), Status: "active"}, {Time: bMid(0), Status: "done"}},
				"B-3": {{Time: bMid(0).Add(-3 * time.Second), Status: "active"}, {Time: bMid(0), Status: "done"}},
			},
		},
	}
	sA, err := ComputeFlowWithTimelines(context.Background(), snapA, query.Query{}, w, now, tlA)
	if err != nil {
		t.Fatal(err)
	}
	sB, err := ComputeFlowWithTimelines(context.Background(), snapB, query.Query{}, w, now, tlB)
	if err != nil {
		t.Fatal(err)
	}
	mergedFlow := MergeFlow("", len(w.Bounds), sA, sB)
	checkBucketP50 := func(name string, got []*int64, want []int64, present []bool) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s len = %d, want %d", name, len(got), len(want))
		}
		for i := range want {
			if !present[i] {
				if got[i] != nil {
					t.Errorf("%s[%d] = %d, want nil", name, i, *got[i])
				}
				continue
			}
			if got[i] == nil {
				t.Errorf("%s[%d] = nil, want %d", name, i, want[i])
			} else if *got[i] != want[i] {
				t.Errorf("%s[%d] = %d, want %d", name, i, *got[i], want[i])
			}
		}
	}
	checkBucketP50("flow.lead.byBucket", mergedFlow.Lead.ByBucket, []int64{20, 0, 900, 0}, []bool{true, false, true, false})
	checkBucketP50("flow.cycle.byBucket", mergedFlow.Cycle.ByBucket, []int64{2, 0, 90, 0}, []bool{true, false, true, false})

	// JSON encodes empty buckets as null.
	rawFlow, err := json.Marshal(mergedFlow.Lead)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(mergedFlow.Lead.ByBucket[1:2], []*int64{nil}) || string(rawFlow) == "" {
		t.Fatalf("unexpected lead JSON: %s", rawFlow)
	}
	var decoded struct {
		ByBucket []*int64 `json:"byBucket"`
	}
	if err := json.Unmarshal(rawFlow, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.ByBucket) != 4 || decoded.ByBucket[0] == nil || *decoded.ByBucket[0] != 20 || decoded.ByBucket[1] != nil || decoded.ByBucket[2] == nil || *decoded.ByBucket[2] != 900 || decoded.ByBucket[3] != nil {
		t.Fatalf("decoded lead.byBucket = %+v", decoded.ByBucket)
	}

	// Single-bucket window omits byBucket.
	w1, err := NewWindow(now, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if got := ComputeBucketP50([][]int64{{100}}); got != nil {
		t.Errorf("single-bucket ComputeBucketP50 = %v, want nil", got)
	}
	if got := ComputeBucketP50([][]int64{nil, nil}); got != nil {
		t.Errorf("empty ComputeBucketP50 = %v, want nil", got)
	}
	_ = w1

	// 2. Reviews firstReview/merge byBucket + reviewers/authors byBucket.
	revPanel := ComputeReviews([]ForgeInput{{
		Name:           "github acme/app",
		StatsSupported: true,
		Pulls: []changes.PullRequest{
			{Number: 1, State: changes.StateMerged, Author: "bob", Created: bMid(0), Merged: bMid(0).Add(100 * time.Second)},
			{Number: 2, State: changes.StateMerged, Author: "bob", Created: bMid(2), Merged: bMid(2).Add(400 * time.Second)},
			{Number: 3, State: changes.StateOpen, Author: "bob", Created: bMid(3)},
		},
		Stats: map[int]changes.ReviewStatsRow{
			1: {
				Number: 1, State: changes.StateMerged, Author: "bob", Created: bMid(0), Merged: bMid(0).Add(100 * time.Second),
				// Two reviews by alice on PR #1 in bucket 0 must count as 1 distinct PR in bucket 0.
				Reviews: []changes.ReviewEvent{
					{Author: "alice", State: "COMMENTED", SubmittedAt: bMid(0).Add(30 * time.Second)},
					{Author: "alice", State: "APPROVED", SubmittedAt: bMid(0).Add(60 * time.Second)},
				},
			},
			2: {
				Number: 2, State: changes.StateMerged, Author: "bob", Created: bMid(2), Merged: bMid(2).Add(400 * time.Second),
				Reviews: []changes.ReviewEvent{
					{Author: "alice", State: "APPROVED", SubmittedAt: bMid(2).Add(120 * time.Second)},
				},
			},
		},
	}}, w, now)
	fg := revPanel.Forges[0]
	checkBucketP50("reviews.firstReview.byBucket", fg.FirstReview.ByBucket, []int64{30, 0, 120, 0}, []bool{true, false, true, false})
	checkBucketP50("reviews.merge.byBucket", fg.Merge.ByBucket, []int64{100, 0, 400, 0}, []bool{true, false, true, false})
	if len(fg.Reviewers) != 1 || !slices.Equal(fg.Reviewers[0].ByBucket, []int{1, 0, 1, 0}) {
		t.Errorf("reviewer byBucket = %+v, want [1 0 1 0]", fg.Reviewers)
	}
	if len(fg.Authors) != 1 || !slices.Equal(fg.Authors[0].ByBucket, []int{1, 0, 1, 1}) {
		t.Errorf("author byBucket = %+v, want [1 0 1 1]", fg.Authors)
	}

	// 3. Activity authors byBucket.
	actPanel := ComputeActivity([]RepoActivityInput{{
		Name:   "acme/app",
		Branch: "main",
		Commits: []ActivityCommit{
			{AuthorTime: bMid(0), AuthorName: "Bob", AuthorEmail: "bob@example.com", Added: 10},
			{AuthorTime: bMid(0).Add(time.Hour), AuthorName: "Bob", AuthorEmail: "bob@example.com", Added: 5},
			{AuthorTime: bMid(3), AuthorName: "Bob", AuthorEmail: "bob@example.com", Added: 2},
		},
	}}, w)
	if len(actPanel.Repos) != 1 || len(actPanel.Repos[0].Authors) != 1 || !slices.Equal(actPanel.Repos[0].Authors[0].ByBucket, []int{2, 0, 0, 1}) {
		t.Errorf("activity author byBucket = %+v, want [2 0 0 1]", actPanel.Repos)
	}

	// 4. Agents kinds byBucket + workspace MergeAgents.
	ref := func(id string) model.Ref { return model.Ref{Source: "tasks", ID: id} }
	a1, err := ComputeAgents(context.Background(), []AgentEvent{
		{Type: "item.updated", Time: bMid(0), Ref: ref("BL-1"), SessionID: "s1", SessionAgent: "claude", FromCategory: model.Active, ToCategory: model.Done},
		{Type: "item.updated", Time: bMid(2), Ref: ref("BL-2"), SessionID: "s2", SessionAgent: "claude", FromCategory: model.Active, ToCategory: model.Done},
	}, nil, nil, w, "studio", false)
	if err != nil {
		t.Fatal(err)
	}
	a2, err := ComputeAgents(context.Background(), []AgentEvent{
		{Type: "item.updated", Time: bMid(2), Ref: ref("BL-3"), SessionID: "s3", SessionAgent: "claude", FromCategory: model.Active, ToCategory: model.Done},
		{Type: "item.updated", Time: bMid(3), Ref: ref("BL-4"), SessionID: "tui:1", FromCategory: model.Active, ToCategory: model.Done},
	}, nil, nil, w, "studio", false)
	if err != nil {
		t.Fatal(err)
	}
	mergedAgents := MergeAgents("studio", a1, a2)
	byKind := map[string][]int{}
	for _, k := range mergedAgents.Kinds {
		byKind[k.Agent] = k.ByBucket
	}
	if !slices.Equal(byKind["claude"], []int{1, 0, 2, 0}) {
		t.Errorf("agents claude byBucket = %v, want [1 0 2 0]", byKind["claude"])
	}
	if !slices.Equal(byKind["person"], []int{0, 0, 0, 1}) {
		t.Errorf("agents person byBucket = %v, want [0 0 0 1]", byKind["person"])
	}
}

// Catches regressions in per-assignee workload sorting (open desc, active desc,
// never closed), per-source me resolution, multi-assignee counting, unassigned
// row inclusion rules, and raw cycle-sample merging across workspaces.
func TestFlowAssignees(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	w, err := NewWindow(now, 4*7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	settings := project.Settings{
		Statuses: []project.StatusConfig{
			{Key: "todo", Name: "To Do", Category: "todo"},
			{Key: "active", Name: "In Progress", Category: "active"},
			{Key: "done", Name: "Done", Category: "done"},
		},
	}

	t0 := now.Add(-10 * 24 * time.Hour)
	snap := query.Snapshot{
		Now:      now,
		Settings: settings,
		Me:       map[string]string{"tasks": "bob", "linear": "lin-bob"},
		States: map[model.Ref]query.State{
			{Source: "tasks", ID: "BL-1"}: {Readiness: "ready"},
			{Source: "tasks", ID: "BL-2"}: {Readiness: "blocked"},
			{Source: "tasks", ID: "BL-3"}: {Readiness: "waiting"},
			{Source: "tasks", ID: "BL-4"}: {Readiness: "ready"},
		},
		Items: []model.Item{
			// Multi-assignee active item: counts under both alice and bob.
			{
				Ref:       model.Ref{Source: "tasks", ID: "BL-1"},
				Status:    "active",
				Category:  model.Active,
				Assignees: []string{"alice", "bob"},
				Names:     map[string]string{"alice": "Alice A", "bob": "Bob B"},
				Created:   t0,
			},
			// alice has 2 open (1 active, 1 blocked).
			{
				Ref:       model.Ref{Source: "tasks", ID: "BL-2"},
				Status:    "todo",
				Category:  model.Todo,
				Assignees: []string{"alice"},
				Created:   t0,
			},
			// bob has 1 open (1 active, 0 blocked) from BL-1 plus 1 human-gated item -> 2 open, 1 active, 1 blocked.
			// Wait: give carol 1 open (0 active) and 3 closed so closed desc would rank carol first if wrong.
			{
				Ref:       model.Ref{Source: "tasks", ID: "BL-3"},
				Status:    "todo",
				Category:  model.Todo,
				Assignees: []string{"carol"},
				Created:   t0,
			},
			// Unassigned open item with unchecked human step (counts as blocked).
			{
				Ref:      model.Ref{Source: "tasks", ID: "BL-4"},
				Status:   "todo",
				Category: model.Todo,
				Criteria: []model.Criterion{{Text: "Human: approve release", Checked: false}},
				Created:  t0,
			},
			// Closed items in window: carol closes 3, bob closes 1 (cycle 100s), unassigned closes 1 (cycle 500s).
			{Ref: model.Ref{Source: "tasks", ID: "BL-5"}, Status: "done", Category: model.Done, Assignees: []string{"carol"}, Created: t0},
			{Ref: model.Ref{Source: "tasks", ID: "BL-6"}, Status: "done", Category: model.Done, Assignees: []string{"carol"}, Created: t0},
			{Ref: model.Ref{Source: "tasks", ID: "BL-7"}, Status: "done", Category: model.Done, Assignees: []string{"carol"}, Created: t0},
			{Ref: model.Ref{Source: "tasks", ID: "BL-8"}, Status: "done", Category: model.Done, Assignees: []string{"bob"}, Created: t0},
			{Ref: model.Ref{Source: "tasks", ID: "BL-9"}, Status: "done", Category: model.Done, Created: t0},
		},
	}
	timelines := map[string]SourceTimeline{
		"tasks": {
			Full: true,
			Transitions: map[string][]StatusTransition{
				"BL-5": {{Time: now.Add(-48 * time.Hour), Status: "active"}, {Time: now.Add(-47 * time.Hour), Status: "done"}},
				"BL-6": {{Time: now.Add(-36 * time.Hour), Status: "active"}, {Time: now.Add(-34 * time.Hour), Status: "done"}},
				"BL-7": {{Time: now.Add(-24 * time.Hour), Status: "active"}, {Time: now.Add(-21 * time.Hour), Status: "done"}},
				"BL-8": {{Time: now.Add(-10 * time.Hour), Status: "active"}, {Time: now.Add(-10*time.Hour + 100*time.Second), Status: "done"}},
				"BL-9": {{Time: now.Add(-10 * time.Hour), Status: "active"}, {Time: now.Add(-10*time.Hour + 500*time.Second), Status: "done"}},
			},
		},
	}

	samples, err := ComputeFlowWithTimelines(context.Background(), snap, query.Query{}, w, now, timelines)
	if err != nil {
		t.Fatal(err)
	}
	flow := BuildFlow(samples)

	// Open count is 4, while row open counts sum to 2+1+1+1=5 due to multi-assignee BL-1.
	if flow.Open.Count != 4 {
		t.Fatalf("open.count = %d, want 4", flow.Open.Count)
	}
	// Expected order: alice (2 open, 1 active), bob (1 open, 1 active, me), carol (1 open, 0 active, 3 closed), unassigned (last).
	if len(flow.Assignees) != 4 {
		t.Fatalf("assignees len = %d, want 4: %+v", len(flow.Assignees), flow.Assignees)
	}
	if flow.Assignees[0].Assignee != "alice" || flow.Assignees[0].Name != "Alice A" || flow.Assignees[0].Open != 2 || flow.Assignees[0].Active != 1 || flow.Assignees[0].Blocked != 1 || flow.Assignees[0].Me {
		t.Errorf("row[0] = %+v, want alice(Alice A) open=2 active=1 blocked=1", flow.Assignees[0])
	}
	if flow.Assignees[1].Assignee != "bob" || !flow.Assignees[1].Me || flow.Assignees[1].Open != 1 || flow.Assignees[1].Active != 1 || flow.Assignees[1].Closed != 1 || flow.Assignees[1].Cycle == nil || *flow.Assignees[1].Cycle != 100 {
		t.Errorf("row[1] = %+v, want bob me=true open=1 active=1 closed=1 cycle=100", flow.Assignees[1])
	}
	if flow.Assignees[2].Assignee != "carol" || flow.Assignees[2].Open != 1 || flow.Assignees[2].Active != 0 || flow.Assignees[2].Blocked != 1 || flow.Assignees[2].Closed != 3 {
		t.Errorf("row[2] = %+v, want carol open=1 active=0 blocked=1 closed=3", flow.Assignees[2])
	}
	u := flow.Assignees[3]
	if !u.Unassigned || u.Assignee != "" || u.Name != "unassigned" || u.Open != 1 || u.Blocked != 1 || u.Closed != 1 || u.Cycle == nil || *u.Cycle != 500 {
		t.Errorf("row[3] = %+v, want unassigned open=1 blocked=1 closed=1 cycle=500", u)
	}

	// All-unassigned population omits assignees entirely.
	onlyUnassignedSnap := query.Snapshot{
		Now:      now,
		Settings: settings,
		Items:    []model.Item{{Ref: model.Ref{Source: "tasks", ID: "BL-1"}, Status: "todo", Category: model.Todo, Created: t0}},
	}
	uSamples, err := ComputeFlow(context.Background(), onlyUnassignedSnap, query.Query{}, w, now)
	if err != nil {
		t.Fatal(err)
	}
	if uFlow := BuildFlow(uSamples); len(uFlow.Assignees) != 0 {
		t.Errorf("all-unassigned assignees = %+v, want omitted", uFlow.Assignees)
	}

	// Workspace MergeFlow merges raw cycle samples per assignee before taking p50:
	// Project A bob samples [100] (p50=100), Project B bob samples [500, 600, 700] (p50=600).
	// Merged samples [100, 500, 600, 700] -> nearest-rank p50 = 500 (not average of 100 and 600).
	merged := MergeFlow("", len(w.Bounds),
		FlowSamples{
			HasTimelines: true,
			Assignees:    []FlowAssigneeSamples{{Assignee: "bob", Name: "bob", Me: true, Open: 1, Closed: 1, CycleSamples: []int64{100}}},
		},
		FlowSamples{
			HasTimelines: true,
			Assignees:    []FlowAssigneeSamples{{Assignee: "bob", Name: "Bob B", Open: 2, Closed: 3, CycleSamples: []int64{500, 600, 700}}},
		},
	)
	if len(merged.Assignees) != 1 || merged.Assignees[0].Cycle == nil || *merged.Assignees[0].Cycle != 500 || !merged.Assignees[0].Me || merged.Assignees[0].Name != "Bob B" {
		t.Errorf("merged assignees = %+v, want bob(Bob B) me=true cycle=500", merged.Assignees)
	}

	// Single-assignee query filter detection for TUI/CLI hiding rule.
	for _, tc := range []struct {
		q    string
		want bool
	}{
		{"", false},
		{"label:bug", false},
		{"assignee:me", true},
		{"assignee:alice label:bug", true},
		{"is:mine", true},
		{"assignee:alice,bob", false},
		{"-assignee:alice", false},
	} {
		if got := HasSingleAssigneeFilter(tc.q); got != tc.want {
			t.Errorf("HasSingleAssigneeFilter(%q) = %v, want %v", tc.q, got, tc.want)
		}
	}
}

// Catches regressions in open readiness partitioning (summing to open.count,
// separating D47 humanGated from waiting, overdue due-date comparison),
// canonical priority order, closedByType, and top-6 closedByLabel across merges.
func TestFlowWorkloadMix(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	w, err := NewWindow(now, 4*7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	settings := project.Settings{
		Statuses: []project.StatusConfig{
			{Key: "draft", Name: "Draft", Category: "backlog"},
			{Key: "todo", Name: "To Do", Category: "todo"},
			{Key: "active", Name: "In Progress", Category: "active"},
			{Key: "done", Name: "Done", Category: "done"},
		},
	}
	t0 := now.Add(-5 * 24 * time.Hour)
	snap := query.Snapshot{
		Now:      now,
		Settings: settings,
		States: map[model.Ref]query.State{
			{Source: "tasks", ID: "BL-1"}: {Readiness: "waiting"}, // humanGated takes precedence over waiting/active
			{Source: "tasks", ID: "BL-2"}: {Readiness: "blocked"},
			{Source: "tasks", ID: "BL-3"}: {Readiness: "ready"}, // active category takes precedence over ready
			{Source: "tasks", ID: "BL-4"}: {Readiness: "ready"},
			{Source: "tasks", ID: "BL-5"}: {Readiness: "waiting"},
			{Source: "tasks", ID: "BL-6"}: {Readiness: "unknown"},
		},
		Items: []model.Item{
			// 6 open items, one in each readiness bucket.
			{Ref: model.Ref{Source: "tasks", ID: "BL-1"}, Status: "active", Category: model.Active, Priority: model.Urgent, Due: "2026-12-20", Criteria: []model.Criterion{{Text: "Human: sign off", Checked: false}}, Created: t0},
			{Ref: model.Ref{Source: "tasks", ID: "BL-2"}, Status: "todo", Category: model.Todo, Priority: model.High, Due: "2026-12-01", Created: t0},
			{Ref: model.Ref{Source: "tasks", ID: "BL-3"}, Status: "active", Category: model.Active, Priority: model.Medium, Due: "2026-12-21", Created: t0}, // today is NOT overdue
			{Ref: model.Ref{Source: "tasks", ID: "BL-4"}, Status: "todo", Category: model.Todo, Priority: model.Low, Due: "2026-12-25", Created: t0},        // future is NOT overdue
			{Ref: model.Ref{Source: "tasks", ID: "BL-5"}, Status: "todo", Category: model.Todo, Priority: "", Due: "not-a-date", Created: t0},               // unparseable ignored
			{Ref: model.Ref{Source: "tasks", ID: "BL-6"}, Status: "draft", Category: model.Backlog, Priority: model.High, Created: t0},
			// Closed items in window with types and 7 distinct labels (top 6 kept).
			{Ref: model.Ref{Source: "tasks", ID: "BL-10"}, Status: "done", Category: model.Done, Type: "feature", Labels: []string{"l1", "l2", "l3", "l4", "l5", "l6", "l7"}, Created: t0, Closed: now.Add(-24 * time.Hour)},
			{Ref: model.Ref{Source: "tasks", ID: "BL-11"}, Status: "done", Category: model.Done, Type: "feature", Labels: []string{"l2", "l3", "l4", "l5", "l6", "l7"}, Created: t0, Closed: now.Add(-24 * time.Hour)},
			{Ref: model.Ref{Source: "tasks", ID: "BL-12"}, Status: "done", Category: model.Done, Type: "bug", Labels: []string{"l7"}, Created: t0, Closed: now.Add(-24 * time.Hour)},
		},
	}

	samples, err := ComputeFlowWithTimelines(context.Background(), snap, query.Query{}, w, now, map[string]SourceTimeline{})
	if err != nil {
		t.Fatal(err)
	}
	flow := BuildFlow(samples)

	if flow.Open == nil || flow.Open.Readiness == nil {
		t.Fatalf("missing open.readiness: %+v", flow.Open)
	}
	rd := *flow.Open.Readiness
	sum := rd.Ready + rd.Active + rd.Blocked + rd.HumanGated + rd.Waiting + rd.Unknown
	if sum != flow.Open.Count || sum != 6 {
		t.Fatalf("readiness sum = %d, open.count = %d, want 6 (%+v)", sum, flow.Open.Count, rd)
	}
	wantRD := FlowReadiness{Ready: 1, Active: 1, Blocked: 1, HumanGated: 1, Waiting: 1, Unknown: 1, Overdue: 2}
	if rd != wantRD {
		t.Errorf("readiness = %+v, want %+v", rd, wantRD)
	}

	wantPrio := []PriorityCount{
		{Priority: "urgent", Count: 1},
		{Priority: "high", Count: 2},
		{Priority: "medium", Count: 1},
		{Priority: "low", Count: 1},
		{Priority: "none", Count: 1},
	}
	if !slices.Equal(flow.Open.ByPriority, wantPrio) {
		t.Errorf("byPriority = %+v, want %+v", flow.Open.ByPriority, wantPrio)
	}

	wantTypes := []TypeCount{{Type: "feature", Count: 2}, {Type: "bug", Count: 1}}
	if !slices.Equal(flow.ClosedByType, wantTypes) {
		t.Errorf("closedByType = %+v, want %+v", flow.ClosedByType, wantTypes)
	}

	// l7=3, l2..l6=2 (alphabetical tiebreak), l1=1 dropped as 7th.
	wantLabels := []LabelCount{
		{Label: "l7", Count: 3},
		{Label: "l2", Count: 2},
		{Label: "l3", Count: 2},
		{Label: "l4", Count: 2},
		{Label: "l5", Count: 2},
		{Label: "l6", Count: 2},
	}
	if !slices.Equal(flow.ClosedByLabel, wantLabels) {
		t.Errorf("closedByLabel = %+v, want %+v", flow.ClosedByLabel, wantLabels)
	}

	// All-none priorities and no overdue omit byPriority and overdue in JSON.
	noneSnap := query.Snapshot{
		Now:      now,
		Settings: settings,
		Items:    []model.Item{{Ref: model.Ref{Source: "tasks", ID: "BL-1"}, Status: "todo", Category: model.Todo, Created: t0}},
	}
	noneSamples, err := ComputeFlow(context.Background(), noneSnap, query.Query{}, w, now)
	if err != nil {
		t.Fatal(err)
	}
	noneFlow := BuildFlow(noneSamples)
	if len(noneFlow.Open.ByPriority) != 0 {
		t.Errorf("all-none byPriority = %+v, want omitted", noneFlow.Open.ByPriority)
	}
	raw, err := json.Marshal(noneFlow)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"overdue"`) || strings.Contains(string(raw), `"byPriority"`) {
		t.Errorf("JSON unexpectedly contains overdue/byPriority: %s", raw)
	}
}

// Catches regressions in reopened-item counting on full-timeline sources
// (including working-tree overlay, deduplicating multiple reopens on one item,
// ignoring canceled->open and out-of-window reopens) and omission without full
// timelines.
func TestFlowReopened(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	w, err := NewWindow(now, 4*7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	settings := project.Settings{
		Statuses: []project.StatusConfig{
			{Key: "todo", Name: "To Do", Category: "todo"},
			{Key: "active", Name: "In Progress", Category: "active"},
			{Key: "done", Name: "Done", Category: "done"},
			{Key: "canceled", Name: "Canceled", Category: "canceled"},
		},
	}
	t0 := now.Add(-10 * 24 * time.Hour)
	snap := query.Snapshot{
		Now:      now,
		Settings: settings,
		Items: []model.Item{
			// BL-1: done -> todo -> done -> active inside window (counted once, also closed in window).
			{Ref: model.Ref{Source: "tasks", ID: "BL-1"}, Status: "active", Category: model.Active, Created: t0, Updated: now.Add(-1 * time.Hour)},
			// BL-2: committed done inside window, working-tree overlay moved back to todo inside window (reopened).
			{Ref: model.Ref{Source: "tasks", ID: "BL-2"}, Status: "todo", Category: model.Todo, Created: t0, Updated: now.Add(-2 * time.Hour)},
			// BL-3: canceled -> todo inside window (NOT reopened, canceled is not done).
			{Ref: model.Ref{Source: "tasks", ID: "BL-3"}, Status: "todo", Category: model.Todo, Created: t0, Updated: now.Add(-2 * time.Hour)},
			// BL-4: done -> todo BEFORE window (NOT counted).
			{Ref: model.Ref{Source: "tasks", ID: "BL-4"}, Status: "todo", Category: model.Todo, Created: now.Add(-60 * 24 * time.Hour), Updated: now.Add(-40 * 24 * time.Hour)},
			// BL-5: closed cleanly in window on full-timeline source.
			{Ref: model.Ref{Source: "tasks", ID: "BL-5"}, Status: "done", Category: model.Done, Created: t0, Updated: now.Add(-3 * time.Hour)},
			// LIN-1: closed in window on non-full-timeline source (must not enter reopened.of).
			{Ref: model.Ref{Source: "linear", ID: "LIN-1"}, Status: "done", Category: model.Done, Created: t0, Closed: now.Add(-3 * time.Hour)},
		},
	}
	timelines := map[string]SourceTimeline{
		"tasks": {
			Full: true,
			Transitions: map[string][]StatusTransition{
				"BL-1": {
					{Time: now.Add(-8 * 24 * time.Hour), Status: "done"},
					{Time: now.Add(-6 * 24 * time.Hour), Status: "todo"},
					{Time: now.Add(-4 * 24 * time.Hour), Status: "done"},
					{Time: now.Add(-1 * time.Hour), Status: "active"},
				},
				"BL-2": {
					{Time: now.Add(-5 * 24 * time.Hour), Status: "done"},
				},
				"BL-3": {
					{Time: now.Add(-5 * 24 * time.Hour), Status: "canceled"},
					{Time: now.Add(-2 * time.Hour), Status: "todo"},
				},
				"BL-4": {
					{Time: now.Add(-50 * 24 * time.Hour), Status: "done"},
					{Time: now.Add(-40 * 24 * time.Hour), Status: "todo"},
				},
				"BL-5": {
					{Time: now.Add(-5 * 24 * time.Hour), Status: "active"},
					{Time: now.Add(-3 * time.Hour), Status: "done"},
				},
			},
		},
		"linear": {Full: false},
	}

	samples, err := ComputeFlowWithTimelines(context.Background(), snap, query.Query{}, w, now, timelines)
	if err != nil {
		t.Fatal(err)
	}
	flow := BuildFlow(samples)
	// Full-timeline items closed in window: BL-1, BL-2, BL-3 (canceled counts as closed), BL-5 -> of = 4.
	// Reopened items in window: BL-1, BL-2 -> count = 2.
	if flow.Reopened == nil || flow.Reopened.Count != 2 || flow.Reopened.Of != 4 {
		t.Fatalf("reopened = %+v, want {Count:2 Of:4}", flow.Reopened)
	}

	// Without any full timeline, reopened must be omitted.
	noFullSamples, err := ComputeFlowWithTimelines(context.Background(), snap, query.Query{}, w, now, map[string]SourceTimeline{"linear": {Full: false}})
	if err != nil {
		t.Fatal(err)
	}
	if noFullFlow := BuildFlow(noFullSamples); noFullFlow.Reopened != nil {
		t.Errorf("reopened without full timeline = %+v, want nil", noFullFlow.Reopened)
	}
}

// Catches 4w bucket boundaries (>112d), Previous() alignment, and 4w forecast
// weekly rate normalization.
func TestWindowFourWeekAndForecast(t *testing.T) {
	t.Parallel()
	mst := time.FixedZone("MST", -7*3600)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, mst)
	const day = 24 * time.Hour

	// 112d (16w) stays weekly buckets.
	w112, err := NewWindow(now, 112*day)
	if err != nil {
		t.Fatal(err)
	}
	if w112.Bucket != BucketWeek || len(w112.Buckets) != 16 {
		t.Fatalf("112d = %s (%d buckets), want week (16)", w112.Bucket, len(w112.Buckets))
	}

	// 113d crosses to 5 four-week buckets (140d).
	w113, err := NewWindow(now, 113*day)
	if err != nil {
		t.Fatal(err)
	}
	if w113.Bucket != BucketFourWeek || len(w113.Buckets) != 5 {
		t.Fatalf("113d = %s (%d buckets), want 4w (5)", w113.Bucket, len(w113.Buckets))
	}

	// 26w (182d) produces 7 whole 28-day buckets (196d / 28w).
	w26, err := NewWindow(now, 26*7*day)
	if err != nil {
		t.Fatal(err)
	}
	if w26.Bucket != BucketFourWeek || len(w26.Buckets) != 7 {
		t.Fatalf("26w = %s (%d buckets), want 4w (7)", w26.Bucket, len(w26.Buckets))
	}
	if got := w26.Buckets[len(w26.Buckets)-1]; got != "2026-12-21" {
		t.Errorf("26w last bucket = %q, want 2026-12-21", got)
	}

	// 52w / 364d produces 13 whole 28-day buckets (364d).
	w1y, err := NewWindow(now, 364*day)
	if err != nil {
		t.Fatal(err)
	}
	if w1y.Bucket != BucketFourWeek || len(w1y.Buckets) != 13 {
		t.Fatalf("364d = %s (%d buckets), want 4w (13)", w1y.Bucket, len(w1y.Buckets))
	}
	for i, b := range w1y.Bounds {
		if want := b.Start.AddDate(0, 0, 28); !b.End.Equal(want) {
			t.Fatalf("bucket %d end = %s, want %s (28 days)", i, b.End, want)
		}
	}

	// Previous() returns immediately preceding equal-length window.
	prev := w26.Previous()
	if prev.Bucket != BucketFourWeek || len(prev.Bounds) != len(w26.Bounds) {
		t.Fatalf("prev = %s (%d), want 4w (%d)", prev.Bucket, len(prev.Bounds), len(w26.Bounds))
	}
	if !prev.Until.Equal(w26.Since) {
		t.Fatalf("prev.Until = %s, want %s", prev.Until, w26.Since)
	}
	if wantSince := w26.Since.AddDate(0, 0, -7*28); !prev.Since.Equal(wantSince) {
		t.Fatalf("prev.Since = %s, want %s", prev.Since, wantSince)
	}

	// Forecast on 4w buckets normalizes 28-day closed counts to weekly rates.
	panel := BuildFlow(FlowSamples{
		BucketKind:   BucketFourWeek,
		HasTimelines: true,
		OpenCount:    40,
		Created:      make([]int, 7),
		Closed:       []int{12, 16, 20, 20, 24, 28, 32},
		Canceled:     make([]int, 7),
	})
	if panel.Forecast == nil {
		t.Fatal("expected forecast on 4w buckets")
	}
	if panel.Forecast.Rate != 5 || panel.Forecast.Weeks != 8 || panel.Forecast.RateSlow != 4 || panel.Forecast.WeeksSlow != 10 {
		t.Fatalf("4w forecast = %+v, want rate=5 weeks=8 rateSlow=4 weeksSlow=10", panel.Forecast)
	}
}

// Catches regressions in period-over-period previous window figures and bound
// omission across Flow, Reviews, and Activity without stored metric history.
func TestStatsPreviousWindow(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	const day = 24 * time.Hour
	w, err := NewWindow(now, 4*7*day)
	if err != nil {
		t.Fatal(err)
	}
	prev := w.Previous()

	snap := query.Snapshot{
		Now: now,
		Settings: project.Settings{
			Statuses: []project.StatusConfig{
				{Key: "todo", Name: "To Do", Category: "todo"},
				{Key: "active", Name: "In Progress", Category: "active"},
				{Key: "done", Name: "Done", Category: "done"},
			},
		},
		Items: []model.Item{
			{Ref: model.Ref{Source: "tasks", ID: "BL-1"}, Status: "done", Category: model.Done, Created: now.Add(-10 * day), Updated: now.Add(-2 * day)},
			{Ref: model.Ref{Source: "tasks", ID: "BL-2"}, Status: "done", Category: model.Done, Created: prev.Since.Add(1 * day), Updated: prev.Since.Add(5 * day)},
			{Ref: model.Ref{Source: "tasks", ID: "BL-3"}, Status: "done", Category: model.Done, Created: prev.Since.Add(2 * day), Updated: prev.Since.Add(8 * day)},
			{Ref: model.Ref{Source: "tasks", ID: "BL-4"}, Status: "done", Category: model.Done, Created: prev.Since.Add(3 * day), Updated: prev.Since.Add(5 * day)},
		},
		States: map[model.Ref]query.State{},
	}
	tl := map[string]SourceTimeline{
		"tasks": {
			Full:         true,
			CoveredSince: prev.Since.Add(-7 * day),
			Transitions: map[string][]StatusTransition{
				"BL-1": {
					{Time: now.Add(-10 * day), Status: "todo"},
					{Time: now.Add(-4 * day), Status: "active"},
					{Time: now.Add(-2 * day), Status: "done"},
				},
				"BL-2": {
					{Time: prev.Since.Add(1 * day), Status: "todo"},
					{Time: prev.Since.Add(3 * day), Status: "active"},
					{Time: prev.Since.Add(5 * day), Status: "done"},
				},
				"BL-3": {
					{Time: prev.Since.Add(2 * day), Status: "todo"},
					{Time: prev.Since.Add(4 * day), Status: "active"},
					{Time: prev.Since.Add(8 * day), Status: "done"},
				},
				"BL-4": {
					{Time: prev.Since.Add(3 * day), Status: "todo"},
					{Time: prev.Since.Add(4 * day), Status: "active"},
					{Time: prev.Since.Add(5 * day), Status: "done"},
				},
			},
		},
	}

	samples, err := ComputeFlowWithTimelines(context.Background(), snap, query.Query{}, w, now, tl)
	if err != nil {
		t.Fatal(err)
	}
	flow := BuildFlow(samples)
	if flow.Previous == nil {
		t.Fatal("expected flow.Previous when timeline covers prev.Since")
	}
	if flow.Previous.Closed != 3 || flow.Previous.LeadP50 == nil || *flow.Previous.LeadP50 != 4*86400 || flow.Previous.CycleP50 == nil || *flow.Previous.CycleP50 != 2*86400 {
		t.Fatalf("flow.Previous = %+v, want closed=3 leadP50=4d cycleP50=2d", flow.Previous)
	}

	// Out-of-bound CoveredSince -> omit flow.Previous.
	oobTL := map[string]SourceTimeline{
		"tasks": {
			Full:         true,
			CoveredSince: prev.Since.Add(24 * time.Hour),
			Transitions:  tl["tasks"].Transitions,
		},
	}
	oobSamples, err := ComputeFlowWithTimelines(context.Background(), snap, query.Query{}, w, now, oobTL)
	if err != nil {
		t.Fatal(err)
	}
	if oobFlow := BuildFlow(oobSamples); oobFlow.Previous != nil {
		t.Fatalf("expected nil flow.Previous when out of bound, got %+v", oobFlow.Previous)
	}

	// Truncated / partial timeline -> omit flow.Previous.
	partialTL := map[string]SourceTimeline{
		"tasks": {
			Full:         true,
			Partial:      true,
			Reason:       "hit bound",
			CoveredSince: prev.Since.Add(-7 * day),
			Transitions:  tl["tasks"].Transitions,
		},
	}
	pSamples, err := ComputeFlowWithTimelines(context.Background(), snap, query.Query{}, w, now, partialTL)
	if err != nil {
		t.Fatal(err)
	}
	if pFlow := BuildFlow(pSamples); pFlow.Previous != nil {
		t.Fatalf("expected nil flow.Previous when partial, got %+v", pFlow.Previous)
	}

	// Reviews: covered previous window reports merged, firstReviewP50, mergeP50.
	revPanel := ComputeReviews([]ForgeInput{{
		Name:           "github acme/app",
		StatsSupported: true,
		CoveredSince:   prev.Since.Add(-day),
		Pulls: []changes.PullRequest{
			{Number: 1, State: changes.StateMerged, Author: "alice", Created: now.Add(-3 * day), Merged: now.Add(-2 * day), Updated: now.Add(-2 * day)},
			{Number: 2, State: changes.StateMerged, Author: "alice", Created: prev.Since.Add(2 * day), Merged: prev.Since.Add(3 * day), Updated: prev.Since.Add(3 * day)},
		},
		Stats: map[int]changes.ReviewStatsRow{
			2: {
				Number: 2, State: changes.StateMerged, Author: "alice",
				Created: prev.Since.Add(2 * day), Merged: prev.Since.Add(3 * day), Updated: prev.Since.Add(3 * day),
				Reviews: []changes.ReviewEvent{
					{Author: "bob", State: "APPROVED", SubmittedAt: prev.Since.Add(2*day + 6*time.Hour)},
				},
			},
		},
	}}, w, now)
	if len(revPanel.Forges) != 1 || revPanel.Forges[0].Previous == nil {
		t.Fatalf("expected reviews previous, got %+v", revPanel)
	}
	rp := revPanel.Forges[0].Previous
	if rp.Merged != 1 || rp.FirstReviewP50 == nil || *rp.FirstReviewP50 != 6*3600 || rp.MergeP50 == nil || *rp.MergeP50 != 24*3600 {
		t.Fatalf("reviews.Previous = %+v, want merged=1 firstReviewP50=6h mergeP50=24h", rp)
	}

	// Reviews out-of-bound CoveredSince -> omit previous.
	revOOB := ComputeReviews([]ForgeInput{{
		Name:           "github acme/app",
		StatsSupported: true,
		CoveredSince:   w.Since,
		Pulls:          []changes.PullRequest{{Number: 2, State: changes.StateMerged, Created: prev.Since.Add(2 * day), Merged: prev.Since.Add(3 * day), Updated: prev.Since.Add(3 * day)}},
	}}, w, now)
	if revOOB.Forges[0].Previous != nil {
		t.Fatalf("expected nil reviews previous when out of bound, got %+v", revOOB.Forges[0].Previous)
	}

	// Activity: covered previous window reports commits; out-of-bound or partial omits it.
	actPanel := ComputeActivity([]RepoActivityInput{{
		Name:         "app",
		Branch:       "main",
		CoveredSince: prev.Since,
		Commits: []ActivityCommit{
			{AuthorTime: now.Add(-2 * day), AuthorName: "Alice", AuthorEmail: "a@x.com"},
			{AuthorTime: prev.Since.Add(2 * day), AuthorName: "Alice", AuthorEmail: "a@x.com"},
			{AuthorTime: prev.Since.Add(5 * day), AuthorName: "Alice", AuthorEmail: "a@x.com"},
		},
	}}, w)
	if len(actPanel.Repos) != 1 || actPanel.Repos[0].Previous == nil || actPanel.Repos[0].Previous.Commits != 2 {
		t.Fatalf("activity.Previous = %+v, want commits=2", actPanel.Repos)
	}
	if len(actPanel.Repos[0].Daily) != 28 {
		t.Fatalf("activity.Daily len = %d, want 28", len(actPanel.Repos[0].Daily))
	}

	actOOB := ComputeActivity([]RepoActivityInput{{
		Name:         "app",
		Branch:       "main",
		CoveredSince: w.Since,
		Commits:      []ActivityCommit{{AuthorTime: prev.Since.Add(2 * day), AuthorName: "Alice"}},
	}}, w)
	if actOOB.Repos[0].Previous != nil {
		t.Fatalf("expected nil activity previous when out of bound, got %+v", actOOB.Repos[0].Previous)
	}
}

// Catches historical Open/WIP series misalignment, remote activeSeries leakage,
// and workspace summation errors.
func TestFlowHistoricalWIP(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	const day = 24 * time.Hour
	w, err := NewWindow(now, 4*7*day)
	if err != nil {
		t.Fatal(err)
	}
	settings := project.Settings{
		Statuses: []project.StatusConfig{
			{Key: "todo", Name: "To Do", Category: "todo"},
			{Key: "active", Name: "In Progress", Category: "active"},
			{Key: "done", Name: "Done", Category: "done"},
		},
	}

	snapA := query.Snapshot{
		Now:      now,
		Settings: settings,
		Items: []model.Item{
			{Ref: model.Ref{Source: "tasks", ID: "BL-1"}, Status: "done", Category: model.Done, Created: w.Bounds[0].Start.Add(-4 * day), Updated: w.Bounds[3].Start.Add(day)},
			{Ref: model.Ref{Source: "tasks", ID: "BL-2"}, Status: "active", Category: model.Active, Created: w.Bounds[1].Start.Add(day), Updated: w.Bounds[1].Start.Add(day)},
			{Ref: model.Ref{Source: "tasks", ID: "BL-3"}, Status: "todo", Category: model.Todo, Created: w.Bounds[0].Start.Add(-14 * day), Updated: w.Bounds[0].Start.Add(-14 * day)},
		},
		States: map[model.Ref]query.State{
			{Source: "tasks", ID: "BL-1"}: {Archived: true},
		},
	}
	tlA := map[string]SourceTimeline{
		"tasks": {
			Full: true,
			Transitions: map[string][]StatusTransition{
				"BL-1": {
					{Time: w.Bounds[0].Start.Add(-4 * day), Status: "todo"},
					{Time: w.Bounds[1].Start.Add(2 * day), Status: "active"},
					{Time: w.Bounds[3].Start.Add(day), Status: "done"},
				},
				"BL-2": {
					{Time: w.Bounds[1].Start.Add(day), Status: "active"},
				},
			},
		},
	}

	samplesA, err := ComputeFlowWithTimelines(context.Background(), snapA, query.Query{}, w, now, tlA)
	if err != nil {
		t.Fatal(err)
	}
	flowA := BuildFlow(samplesA)
	if !slices.Equal(flowA.OpenSeries, []int{2, 3, 3, 2}) {
		t.Fatalf("Project A openSeries = %v, want [2 3 3 2]", flowA.OpenSeries)
	}
	if !slices.Equal(flowA.ActiveSeries, []int{0, 2, 2, 1}) {
		t.Fatalf("Project A activeSeries = %v, want [0 2 2 1]", flowA.ActiveSeries)
	}

	snapB := query.Snapshot{
		Now:      now,
		Settings: settings,
		Items: []model.Item{
			{Ref: model.Ref{Source: "gh", ID: "1"}, Status: "done", Category: model.Done, Created: w.Bounds[0].Start.Add(day), Closed: w.Bounds[2].Start.Add(2 * day)},
			{Ref: model.Ref{Source: "gh", ID: "2"}, Status: "todo", Category: model.Todo, Created: w.Bounds[2].Start.Add(4 * day)},
		},
		States: map[model.Ref]query.State{},
	}
	tlB := map[string]SourceTimeline{"gh": {Full: false}}
	samplesB, err := ComputeFlowWithTimelines(context.Background(), snapB, query.Query{}, w, now, tlB)
	if err != nil {
		t.Fatal(err)
	}
	flowB := BuildFlow(samplesB)
	if !slices.Equal(flowB.OpenSeries, []int{1, 1, 1, 1}) {
		t.Fatalf("Project B openSeries = %v, want [1 1 1 1]", flowB.OpenSeries)
	}
	if flowB.ActiveSeries != nil {
		t.Fatalf("remote-only Project B activeSeries = %v, want nil", flowB.ActiveSeries)
	}

	merged := MergeFlow("", len(w.Bounds), samplesA, samplesB)
	if !slices.Equal(merged.OpenSeries, []int{3, 4, 4, 3}) {
		t.Fatalf("merged openSeries = %v, want [3 4 4 3]", merged.OpenSeries)
	}
	if !slices.Equal(merged.ActiveSeries, []int{0, 2, 2, 1}) {
		t.Fatalf("merged activeSeries = %v, want [0 2 2 1]", merged.ActiveSeries)
	}
}
