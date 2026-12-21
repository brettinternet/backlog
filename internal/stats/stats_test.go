package stats

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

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
