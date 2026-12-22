package stats

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/changes"
)

func TestComputeReviewsMetricsAndEdgeCases(t *testing.T) {
	now := time.Date(2026, 12, 21, 18, 0, 0, 0, time.UTC)
	w, err := NewWindow(now, 28*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	// PR 1: opened as draft Dec 10 00:00, marked ready Dec 12 00:00,
	// first human review by alice Dec 12 06:00 (6h from ready, NOT 54h from created),
	// approved by alice with 3 review comments + 1 conversation comment,
	// bob (author) also leaves a self-review and self-comment (must be ignored!),
	// merged Dec 13 00:00 (24h from ready).
	pr1Created := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	pr1Ready := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	pr1Rev := time.Date(2026, 12, 12, 6, 0, 0, 0, time.UTC)
	pr1Merged := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)

	// PR 2: opened by alice Dec 15 00:00, bot reviews at Dec 15 00:10 (10m) with 4 comments,
	// carol leaves a PENDING review (must be ignored!),
	// bob (me) requests changes at Dec 15 12:00 (12h) with 2 comments,
	// merged Dec 17 00:00 (48h).
	pr2Created := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	pr2BotRev := time.Date(2026, 12, 15, 0, 10, 0, 0, time.UTC)
	pr2BobRev := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	pr2Merged := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)

	// PR 3: open non-draft PR by dana opened Dec 19 18:00 (48h old at now),
	// reviewed ONLY by review-bot (must STILL count as unreviewed!),
	// review requested from bob (me) and team "platform".
	pr3Created := time.Date(2026, 12, 19, 18, 0, 0, 0, time.UTC)
	pr3BotRev := time.Date(2026, 12, 19, 18, 5, 0, 0, time.UTC)

	// PR 4: open DRAFT PR by dana opened Dec 18 18:00 (72h old) — must NOT count as unreviewed.
	pr4Created := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)

	// PR 5: closed unmerged PR by bob opened Dec 14, closed Dec 16.
	pr5Created := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	pr5Closed := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)

	rows := map[int]changes.ReviewStatsRow{
		1: {
			Number: 1, State: changes.StateMerged, Author: "bob",
			Created: pr1Created, Updated: pr1Merged, Merged: pr1Merged, ReadyForReview: pr1Ready,
			Reviews: []changes.ReviewEvent{
				{Author: "bob", State: "COMMENTED", SubmittedAt: pr1Ready.Add(time.Hour), CommentCount: 5}, // own PR: ignored
				{Author: "alice", State: "APPROVED", SubmittedAt: pr1Rev, CommentCount: 3},
			},
			Comments: []changes.ReviewCommentEvent{
				{Author: "bob", CreatedAt: pr1Ready.Add(2 * time.Hour)},   // own PR: ignored
				{Author: "alice", CreatedAt: pr1Ready.Add(3 * time.Hour)}, // +1 comment for alice
			},
		},
		2: {
			Number: 2, State: changes.StateMerged, Author: "alice",
			Created: pr2Created, Updated: pr2Merged, Merged: pr2Merged,
			Reviews: []changes.ReviewEvent{
				{Author: "review-bot", Bot: true, State: "COMMENTED", SubmittedAt: pr2BotRev, CommentCount: 4},
				{Author: "carol", State: "PENDING", CommentCount: 9}, // pending: ignored
				{Author: "bob", State: "CHANGES_REQUESTED", SubmittedAt: pr2BobRev, CommentCount: 2},
			},
		},
		3: {
			Number: 3, State: changes.StateOpen, Draft: false, Author: "dana",
			Created: pr3Created, Updated: pr3BotRev,
			Reviews: []changes.ReviewEvent{
				{Author: "review-bot", Bot: true, State: "COMMENTED", SubmittedAt: pr3BotRev, CommentCount: 1},
			},
			ReviewRequests: []changes.ReviewRequest{
				{Login: "bob"},
				{Login: "platform", Team: true},
			},
		},
		4: {
			Number: 4, State: changes.StateOpen, Draft: true, Author: "dana",
			Created: pr4Created, Updated: pr4Created,
		},
		5: {
			Number: 5, State: changes.StateClosed, Author: "bob",
			Created: pr5Created, Updated: pr5Closed, Closed: pr5Closed,
		},
	}

	panel := ComputeReviews([]ForgeInput{{
		Name:           "github acme/app",
		Viewer:         "BOB", // case-insensitive match for "bob"
		Stats:          rows,
		StatsSupported: true,
	}}, w, now)

	if panel.Status != StatusOK {
		t.Fatalf("status = %q reason = %q, want ok", panel.Status, panel.Reason)
	}
	if len(panel.Forges) != 1 {
		t.Fatalf("forges = %d, want 1", len(panel.Forges))
	}
	fg := panel.Forges[0]

	// Totals across buckets: 5 opened, 2 merged, 1 closed unmerged.
	sum := func(xs []int) int {
		n := 0
		for _, x := range xs {
			n += x
		}
		return n
	}
	if got := sum(fg.Opened); got != 5 {
		t.Errorf("opened total = %d, want 5", got)
	}
	if got := sum(fg.Merged); got != 2 {
		t.Errorf("merged total = %d, want 2", got)
	}
	if got := sum(fg.ClosedUnmerged); got != 1 {
		t.Errorf("closedUnmerged total = %d, want 1", got)
	}

	// First review samples: PR1=6h (21600s, measured from ReadyForReview), PR2=10m (600s), PR3=5m (300s).
	// Sorted: [300, 600, 21600] -> p50=600, p85=21600.
	if fg.FirstReview == nil || fg.FirstReview.N != 3 || *fg.FirstReview.P50 != 600 || *fg.FirstReview.P85 != 21600 {
		t.Errorf("firstReview = %+v, want n=3 p50=600 p85=21600", fg.FirstReview)
	}

	// Merge samples: PR1=24h (86400s, from ReadyForReview), PR2=48h (172800s).
	// Sorted: [86400, 172800] -> p50=86400, p85=172800.
	if fg.Merge == nil || fg.Merge.N != 2 || *fg.Merge.P50 != 86400 || *fg.Merge.P85 != 172800 {
		t.Errorf("merge = %+v, want n=2 p50=86400 p85=172800", fg.Merge)
	}

	// Unreviewed: only PR3 (PR4 is draft; PR3's bot review does not clear it). Oldest = 48h (172800s).
	if fg.Unreviewed == nil || fg.Unreviewed.Count != 1 || fg.Unreviewed.Oldest == nil || *fg.Unreviewed.Oldest != 172800 {
		t.Errorf("unreviewed = %+v, want count=1 oldest=172800", fg.Unreviewed)
	}

	// Reviewers sorted by reviewed desc:
	// 1. review-bot (reviewed=2, bot=true, comments=5)
	// 2. bob (reviewed=1, me=true, changes=1, comments=2, firstReview=12h=43200s, waiting=1 oldest=48h=172800s)
	// 3. alice (reviewed=1, approved=1, comments=4, firstReview=6h=21600s)
	// 4. platform (reviewed=0, waiting=1 oldest=48h=172800s)
	// carol must NOT appear (only PENDING review).
	if len(fg.Reviewers) != 4 {
		t.Fatalf("reviewers = %+v, want 4", fg.Reviewers)
	}
	if fg.Reviewers[0].Login != "review-bot" || !fg.Reviewers[0].Bot || fg.Reviewers[0].Reviewed != 2 || fg.Reviewers[0].Comments != 5 {
		t.Errorf("reviewer[0] = %+v", fg.Reviewers[0])
	}
	if fg.Reviewers[1].Login != "bob" || !fg.Reviewers[1].Me || fg.Reviewers[1].Reviewed != 1 || fg.Reviewers[1].ChangesRequested != 1 || fg.Reviewers[1].Comments != 2 || *fg.Reviewers[1].FirstReview != 43200 || fg.Reviewers[1].Waiting == nil || fg.Reviewers[1].Waiting.Count != 1 || *fg.Reviewers[1].Waiting.Oldest != 172800 {
		t.Errorf("reviewer[1] = %+v", fg.Reviewers[1])
	}
	if fg.Reviewers[2].Login != "alice" || fg.Reviewers[2].Me || fg.Reviewers[2].Bot || fg.Reviewers[2].Reviewed != 1 || fg.Reviewers[2].Approved != 1 || fg.Reviewers[2].Comments != 4 || *fg.Reviewers[2].FirstReview != 21600 {
		t.Errorf("reviewer[2] = %+v", fg.Reviewers[2])
	}
	if fg.Reviewers[3].Login != "platform" || fg.Reviewers[3].Reviewed != 0 || fg.Reviewers[3].Waiting == nil || fg.Reviewers[3].Waiting.Count != 1 {
		t.Errorf("reviewer[3] = %+v", fg.Reviewers[3])
	}

	// Authors sorted by opened desc: bob (opened=2, merged=1, merge=86400, me=true), dana (opened=2, merged=0), alice (opened=1, merged=1, merge=172800).
	if len(fg.Authors) != 3 {
		t.Fatalf("authors = %+v, want 3", fg.Authors)
	}
	if fg.Authors[0].Login != "bob" || !fg.Authors[0].Me || fg.Authors[0].Opened != 2 || fg.Authors[0].Merged != 1 || *fg.Authors[0].Merge != 86400 {
		t.Errorf("author[0] = %+v", fg.Authors[0])
	}
	if fg.Authors[1].Login != "dana" || fg.Authors[1].Opened != 2 || fg.Authors[1].Merged != 0 || fg.Authors[1].Merge != nil {
		t.Errorf("author[1] = %+v", fg.Authors[1])
	}
	if fg.Authors[2].Login != "alice" || fg.Authors[2].Opened != 1 || fg.Authors[2].Merged != 1 || *fg.Authors[2].Merge != 172800 {
		t.Errorf("author[2] = %+v", fg.Authors[2])
	}
}

func TestComputeReviewsStatusesAndGitLab(t *testing.T) {
	now := time.Date(2026, 12, 21, 18, 0, 0, 0, time.UTC)
	w, err := NewWindow(now, 28*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	// GitLab: list-derived numbers only, partial with reason for reviewers.
	gl := ComputeReviews([]ForgeInput{{
		Name:   "gitlab grp/app",
		Viewer: "alice",
		Pulls: []changes.PullRequest{
			{Number: 1, State: changes.StateMerged, Author: "alice", Created: now.Add(-48 * time.Hour), Merged: now.Add(-24 * time.Hour), Updated: now.Add(-24 * time.Hour)},
			{Number: 2, State: changes.StateClosed, Author: "bob", Created: now.Add(-36 * time.Hour), Closed: now.Add(-12 * time.Hour), Updated: now.Add(-12 * time.Hour)},
		},
		StatsSupported: false,
		Reason:         "reviewers not supported for GitLab",
	}}, w, now)
	if gl.Status != StatusPartial || gl.Reason != "reviewers not supported for GitLab" {
		t.Fatalf("gitlab panel = %+v", gl)
	}
	fg := gl.Forges[0]
	if fg.FirstReview != nil || fg.Unreviewed != nil || len(fg.Reviewers) != 0 {
		t.Errorf("gitlab should omit reviewer stats: %+v", fg)
	}
	if fg.Merge == nil || fg.Merge.N != 1 || *fg.Merge.P50 != 86400 {
		t.Errorf("gitlab merge = %+v", fg.Merge)
	}
	if len(fg.Authors) != 2 || fg.Authors[0].Login != "alice" || !fg.Authors[0].Me {
		t.Errorf("gitlab authors = %+v", fg.Authors)
	}

	// Backfilling -> partial with progress.
	bf := ComputeReviews([]ForgeInput{{
		Name:           "github acme/app",
		StatsSupported: true,
		Backfilling:    true,
		ReadCount:      120,
		TotalCount:     340,
	}}, w, now)
	if bf.Status != StatusPartial || bf.Reason != "read 120 of 340 pull requests" {
		t.Errorf("backfill = %+v", bf)
	}

	// Truncated PR (>100 reviews/comments) -> partial.
	tr := ComputeReviews([]ForgeInput{{
		Name:           "github acme/app",
		StatsSupported: true,
		Stats: map[int]changes.ReviewStatsRow{
			1: {Number: 1, State: changes.StateOpen, Created: now.Add(-time.Hour), Updated: now, Truncated: true},
		},
	}}, w, now)
	if tr.Status != StatusPartial || tr.Reason == "" {
		t.Errorf("truncated = %+v", tr)
	}
}

func TestReviewsOpenHealth(t *testing.T) {
	now := time.Date(2026, 12, 21, 18, 0, 0, 0, time.UTC)
	w, err := NewWindow(now, 28*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	pulls := []changes.PullRequest{
		// PR 1: open non-draft, approved, passing checks, reviewed by human -> approvedWaitingMerge
		{Number: 1, State: changes.StateOpen, Author: "alice", Review: changes.ReviewApproved, Checks: changes.ChecksPassing, Created: now.Add(-48 * time.Hour), Updated: now.Add(-time.Hour)},
		// PR 2: open non-draft, approved + failing checks -> approvedWaitingMerge + failingChecks
		{Number: 2, State: changes.StateOpen, Author: "bob", Review: changes.ReviewApproved, Checks: changes.ChecksFailing, Created: now.Add(-24 * time.Hour), Updated: now.Add(-time.Hour)},
		// PR 3: open non-draft, changes requested (canonical "changes") -> changesRequested
		{Number: 3, State: changes.StateOpen, Author: "carol", Review: changes.ReviewChanges, Checks: changes.ChecksPassing, Created: now.Add(-36 * time.Hour), Updated: now.Add(-time.Hour)},
		// PR 4: open non-draft, changes_requested alias + failing checks -> changesRequested + failingChecks
		{Number: 4, State: changes.StateOpen, Author: "dana", Review: "changes_requested", Checks: changes.ChecksFailing, Created: now.Add(-12 * time.Hour), Updated: now.Add(-time.Hour)},
		// PR 5: open non-draft, only bot review + failing checks -> unreviewed + failingChecks
		{Number: 5, State: changes.StateOpen, Author: "erin", Checks: changes.ChecksFailing, Created: now.Add(-72 * time.Hour), Updated: now.Add(-time.Hour)},
		// PR 6: open draft with failing checks and approved review -> counts ONLY in draft
		{Number: 6, State: changes.StateOpen, Draft: true, Author: "frank", Review: changes.ReviewApproved, Checks: changes.ChecksFailing, Created: now.Add(-96 * time.Hour), Updated: now.Add(-time.Hour)},
		// PR 7: merged PR with failing checks -> must NOT count in openHealth
		{Number: 7, State: changes.StateMerged, Author: "alice", Review: changes.ReviewApproved, Checks: changes.ChecksFailing, Created: now.Add(-96 * time.Hour), Merged: now.Add(-24 * time.Hour), Updated: now.Add(-24 * time.Hour)},
	}
	rows := map[int]changes.ReviewStatsRow{
		1: {Number: 1, State: changes.StateOpen, Author: "alice", Created: now.Add(-48 * time.Hour), Updated: now.Add(-time.Hour), Reviews: []changes.ReviewEvent{{Author: "bob", State: "APPROVED", SubmittedAt: now.Add(-24 * time.Hour)}}},
		2: {Number: 2, State: changes.StateOpen, Author: "bob", Created: now.Add(-24 * time.Hour), Updated: now.Add(-time.Hour), Reviews: []changes.ReviewEvent{{Author: "alice", State: "APPROVED", SubmittedAt: now.Add(-12 * time.Hour)}}},
		3: {Number: 3, State: changes.StateOpen, Author: "carol", Created: now.Add(-36 * time.Hour), Updated: now.Add(-time.Hour), Reviews: []changes.ReviewEvent{{Author: "alice", State: "CHANGES_REQUESTED", SubmittedAt: now.Add(-12 * time.Hour)}}},
		4: {Number: 4, State: changes.StateOpen, Author: "dana", Created: now.Add(-12 * time.Hour), Updated: now.Add(-time.Hour), Reviews: []changes.ReviewEvent{{Author: "bob", State: "CHANGES_REQUESTED", SubmittedAt: now.Add(-6 * time.Hour)}}},
		5: {Number: 5, State: changes.StateOpen, Author: "erin", Created: now.Add(-72 * time.Hour), Updated: now.Add(-time.Hour), Reviews: []changes.ReviewEvent{{Author: "review-bot", Bot: true, State: "COMMENTED", SubmittedAt: now.Add(-70 * time.Hour)}}},
		6: {Number: 6, State: changes.StateOpen, Draft: true, Author: "frank", Created: now.Add(-96 * time.Hour), Updated: now.Add(-time.Hour)},
		7: {Number: 7, State: changes.StateMerged, Author: "alice", Created: now.Add(-96 * time.Hour), Merged: now.Add(-24 * time.Hour), Updated: now.Add(-24 * time.Hour)},
	}

	panel := ComputeReviews([]ForgeInput{{
		Name:           "github acme/app",
		Pulls:          pulls,
		Stats:          rows,
		StatsSupported: true,
	}}, w, now)

	fg := panel.Forges[0]
	if fg.Unreviewed == nil || fg.Unreviewed.Count != 1 || fg.Unreviewed.Oldest == nil || *fg.Unreviewed.Oldest != 72*3600 {
		t.Fatalf("unreviewed = %+v, want count=1 oldest=%d", fg.Unreviewed, 72*3600)
	}
	want := OpenPRHealth{
		Unreviewed:           1,
		ApprovedWaitingMerge: 2,
		ChangesRequested:     2,
		FailingChecks:        3,
		Draft:                1,
	}
	if fg.OpenHealth == nil || *fg.OpenHealth != want {
		t.Fatalf("openHealth = %+v, want %+v", fg.OpenHealth, want)
	}

	// Verify JSON shape preserves both unreviewed and openHealth.
	raw, err := json.Marshal(fg)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	oh, ok := decoded["openHealth"].(map[string]any)
	if !ok {
		t.Fatalf("missing openHealth in JSON: %s", raw)
	}
	for k, wantV := range map[string]float64{
		"unreviewed":           1,
		"approvedWaitingMerge": 2,
		"changesRequested":     2,
		"failingChecks":        3,
		"draft":                1,
	} {
		if oh[k] != wantV {
			t.Errorf("json openHealth.%s = %v, want %v", k, oh[k], wantV)
		}
	}
	if _, ok := decoded["unreviewed"].(map[string]any); !ok {
		t.Fatalf("missing unreviewed in JSON: %s", raw)
	}
}

func TestReviewsSizeReworkAndAuthors(t *testing.T) {
	now := time.Date(2026, 12, 21, 18, 0, 0, 0, time.UTC)
	w, err := NewWindow(now, 28*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	// Merged PRs in window:
	// PR 1 (alice): 0 additions + 0 deletions (genuine 0-line PR from Pulls) -> size 0; had CHANGES_REQUESTED from bob
	// PR 2 (alice): 60 + 40 = 100 lines; only PENDING CHANGES_REQUESTED + self CHANGES_REQUESTED -> NOT reworked
	// PR 3 (bob): 800 + 200 = 1000 lines; had 2 CHANGES_REQUESTED reviews from alice -> counts once
	// PR 4 (carol): only in Stats (missing from Pulls) -> counts in size.unknown; no CHANGES_REQUESTED
	// PR 5 (bob): merged BEFORE window -> excluded from size and changesRequested
	// Open PRs:
	// PR 6 (alice): open non-draft
	// PR 7 (alice): open draft -> counts in alice.open (total open=2)
	pulls := []changes.PullRequest{
		{Number: 1, State: changes.StateMerged, Author: "alice", Additions: 0, Deletions: 0, Created: now.Add(-72 * time.Hour), Merged: now.Add(-48 * time.Hour), Updated: now.Add(-48 * time.Hour)},
		{Number: 2, State: changes.StateMerged, Author: "alice", Additions: 60, Deletions: 40, Created: now.Add(-60 * time.Hour), Merged: now.Add(-36 * time.Hour), Updated: now.Add(-36 * time.Hour)},
		{Number: 3, State: changes.StateMerged, Author: "bob", Additions: 800, Deletions: 200, Created: now.Add(-50 * time.Hour), Merged: now.Add(-24 * time.Hour), Updated: now.Add(-24 * time.Hour)},
		{Number: 5, State: changes.StateMerged, Author: "bob", Additions: 5000, Deletions: 5000, Created: now.Add(-60 * 24 * time.Hour), Merged: now.Add(-40 * 24 * time.Hour), Updated: now.Add(-40 * 24 * time.Hour)},
		{Number: 6, State: changes.StateOpen, Author: "alice", Created: now.Add(-20 * time.Hour), Updated: now.Add(-10 * time.Hour)},
		{Number: 7, State: changes.StateOpen, Draft: true, Author: "alice", Created: now.Add(-18 * time.Hour), Updated: now.Add(-8 * time.Hour)},
	}
	rows := map[int]changes.ReviewStatsRow{
		1: {
			Number: 1, State: changes.StateMerged, Author: "alice",
			Created: now.Add(-72 * time.Hour), Merged: now.Add(-48 * time.Hour), Updated: now.Add(-48 * time.Hour),
			Reviews: []changes.ReviewEvent{{Author: "bob", State: "CHANGES_REQUESTED", SubmittedAt: now.Add(-60 * time.Hour)}},
		},
		2: {
			Number: 2, State: changes.StateMerged, Author: "alice",
			Created: now.Add(-60 * time.Hour), Merged: now.Add(-36 * time.Hour), Updated: now.Add(-36 * time.Hour),
			Reviews: []changes.ReviewEvent{
				{Author: "alice", State: "CHANGES_REQUESTED", SubmittedAt: now.Add(-50 * time.Hour)}, // own PR: ignored
				{Author: "bob", State: "PENDING"}, // pending: ignored
				{Author: "bob", State: "APPROVED", SubmittedAt: now.Add(-40 * time.Hour)},
			},
		},
		3: {
			Number: 3, State: changes.StateMerged, Author: "bob",
			Created: now.Add(-50 * time.Hour), Merged: now.Add(-24 * time.Hour), Updated: now.Add(-24 * time.Hour),
			Reviews: []changes.ReviewEvent{
				{Author: "alice", State: "CHANGES_REQUESTED", SubmittedAt: now.Add(-40 * time.Hour)},
				{Author: "carol", State: "CHANGES_REQUESTED", SubmittedAt: now.Add(-35 * time.Hour)},
			},
		},
		4: {
			Number: 4, State: changes.StateMerged, Author: "carol",
			Created: now.Add(-48 * time.Hour), Merged: now.Add(-12 * time.Hour), Updated: now.Add(-12 * time.Hour),
			Reviews: []changes.ReviewEvent{{Author: "alice", State: "APPROVED", SubmittedAt: now.Add(-24 * time.Hour)}},
		},
		5: {
			Number: 5, State: changes.StateMerged, Author: "bob",
			Created: now.Add(-60 * 24 * time.Hour), Merged: now.Add(-40 * 24 * time.Hour), Updated: now.Add(-40 * 24 * time.Hour),
			Reviews: []changes.ReviewEvent{{Author: "alice", State: "CHANGES_REQUESTED", SubmittedAt: now.Add(-45 * 24 * time.Hour)}},
		},
	}

	panel := ComputeReviews([]ForgeInput{{
		Name:           "github acme/app",
		Pulls:          pulls,
		Stats:          rows,
		StatsSupported: true,
	}}, w, now)
	fg := panel.Forges[0]

	// Size samples: [0, 100, 1000] -> n=3, unknown=1 (PR4), p50=100, p85=1000.
	if fg.Size == nil || fg.Size.N != 3 || fg.Size.Unknown != 1 || *fg.Size.P50 != 100 || *fg.Size.P85 != 1000 {
		t.Fatalf("size = %+v, want n=3 unknown=1 p50=100 p85=1000", fg.Size)
	}

	// Rework share: PR1 and PR3 out of 4 merged PRs with rows loaded -> 2 of 4.
	if fg.ChangesRequested == nil || fg.ChangesRequested.Count != 2 || fg.ChangesRequested.Of != 4 {
		t.Fatalf("changesRequested = %+v, want 2 of 4", fg.ChangesRequested)
	}

	// Authors must stay sorted by Opened desc (NEVER by SizeP50):
	// 1. alice: opened=4, merged=2, open=2, sizeP50=0 (nearest-rank p50 of [0, 100] is index 0 -> 0)
	// 2. bob:   opened=1, merged=1, open=0, sizeP50=1000
	// 3. carol: opened=1, merged=1, open=0, sizeP50=nil (only in Stats)
	if len(fg.Authors) != 3 {
		t.Fatalf("authors = %+v, want 3", fg.Authors)
	}
	if fg.Authors[0].Login != "alice" || fg.Authors[0].Opened != 4 || fg.Authors[0].Open != 2 || fg.Authors[0].SizeP50 == nil || *fg.Authors[0].SizeP50 != 0 {
		t.Errorf("author[0] = %+v", fg.Authors[0])
	}
	if fg.Authors[1].Login != "bob" || fg.Authors[1].Opened != 1 || fg.Authors[1].Open != 0 || fg.Authors[1].SizeP50 == nil || *fg.Authors[1].SizeP50 != 1000 {
		t.Errorf("author[1] = %+v", fg.Authors[1])
	}
	if fg.Authors[2].Login != "carol" || fg.Authors[2].Opened != 1 || fg.Authors[2].Open != 0 || fg.Authors[2].SizeP50 != nil {
		t.Errorf("author[2] = %+v", fg.Authors[2])
	}

	// When no merged PRs have rows loaded, changesRequested must be omitted (nil).
	empty := ComputeReviews([]ForgeInput{{Name: "github acme/app", StatsSupported: true}}, w, now)
	if empty.Forges[0].ChangesRequested != nil {
		t.Errorf("empty forge changesRequested = %+v, want nil", empty.Forges[0].ChangesRequested)
	}
}

func TestReviewsBotSeparation(t *testing.T) {
	now := time.Date(2026, 12, 21, 18, 0, 0, 0, time.UTC)
	w, err := NewWindow(now, 28*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	pulls := []changes.PullRequest{
		// Bot PR 1: opened & merged in window
		{Number: 1, State: changes.StateMerged, Author: "dependabot[bot]", Bot: true, Additions: 4, Deletions: 4, Created: now.Add(-48 * time.Hour), Merged: now.Add(-24 * time.Hour), Updated: now.Add(-24 * time.Hour)},
		// Bot PR 2: opened & closed unmerged in window
		{Number: 2, State: changes.StateClosed, Author: "dependabot[bot]", Bot: true, Created: now.Add(-36 * time.Hour), Closed: now.Add(-12 * time.Hour), Updated: now.Add(-12 * time.Hour)},
		// Bot PR 3: opened before window, closed unmerged in window -> counts in closedUnmerged, not opened
		{Number: 3, State: changes.StateClosed, Author: "renovate[bot]", Bot: true, Created: now.Add(-40 * 24 * time.Hour), Closed: now.Add(-6 * time.Hour), Updated: now.Add(-6 * time.Hour)},
		// Human PR 4: opened & closed unmerged in window -> not bot
		{Number: 4, State: changes.StateClosed, Author: "alice", Created: now.Add(-24 * time.Hour), Closed: now.Add(-4 * time.Hour), Updated: now.Add(-4 * time.Hour)},
		// Human PR 5: opened & merged in window -> not bot
		{Number: 5, State: changes.StateMerged, Author: "alice", Additions: 20, Deletions: 10, Created: now.Add(-20 * time.Hour), Merged: now.Add(-2 * time.Hour), Updated: now.Add(-2 * time.Hour)},
	}
	rows := map[int]changes.ReviewStatsRow{
		5: {
			Number: 5, State: changes.StateMerged, Author: "alice",
			Created: now.Add(-20 * time.Hour), Merged: now.Add(-2 * time.Hour), Updated: now.Add(-2 * time.Hour),
			Reviews: []changes.ReviewEvent{{Author: "review-bot", Bot: true, State: "COMMENTED", SubmittedAt: now.Add(-10 * time.Hour), CommentCount: 3}},
		},
	}

	panel := ComputeReviews([]ForgeInput{{
		Name:           "github acme/app",
		Pulls:          pulls,
		Stats:          rows,
		StatsSupported: true,
	}}, w, now)
	fg := panel.Forges[0]

	wantBot := BotPRCounts{Opened: 2, Merged: 1, ClosedUnmerged: 2}
	if fg.Bot == nil || *fg.Bot != wantBot {
		t.Fatalf("bot = %+v, want %+v", fg.Bot, wantBot)
	}

	// Bots remain listed and marked bot in both Reviewer and Author tables (D48).
	foundBotReviewer := false
	for _, r := range fg.Reviewers {
		if r.Login == "review-bot" && r.Bot {
			foundBotReviewer = true
		}
	}
	if !foundBotReviewer {
		t.Errorf("review-bot not listed/marked bot in reviewers: %+v", fg.Reviewers)
	}
	foundBotAuthor := false
	for _, a := range fg.Authors {
		if a.Login == "dependabot[bot]" && a.Bot {
			foundBotAuthor = true
		}
	}
	if !foundBotAuthor {
		t.Errorf("dependabot[bot] not listed/marked bot in authors: %+v", fg.Authors)
	}
}
