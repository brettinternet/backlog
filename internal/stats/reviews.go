package stats

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/brettinternet/backlog/internal/changes"
)

// ForgeInput supplies one forge's cached pull requests and review stats rows
// to ComputeReviews (pure aggregation, zero I/O; design.md D48).
type ForgeInput struct {
	Name           string
	Viewer         string
	Pulls          []changes.PullRequest
	Stats          map[int]changes.ReviewStatsRow
	StatsSupported bool
	Status         string
	Reason         string
	HitBound       bool
	Backfilling    bool
	ReadCount      int
	TotalCount     int
	CoveredSince   time.Time
}

type mergedPR struct {
	number         int
	state          string
	draft          bool
	author         string
	bot            bool
	created        time.Time
	updated        time.Time
	merged         time.Time
	closed         time.Time
	readyForReview time.Time
	hasPull        bool
	additions      int
	deletions      int
	review         string
	checks         string
	hasRow         bool
	row            changes.ReviewStatsRow
}

// ComputeReviews aggregates pull request flow, wait times, reviewer load, and
// author counts per forge over window w (docs/stats.md "Reviews").
func ComputeReviews(forges []ForgeInput, w Window, now time.Time) ReviewsPanel {
	if len(forges) == 0 {
		return UnavailableReviews("no forge configured")
	}
	if now.IsZero() {
		now = time.Now()
	}
	out := make([]ForgeStats, 0, len(forges))
	for _, f := range forges {
		out = append(out, computeForgeReviews(f, w, now))
	}
	status, reason := summarizeForgeStatuses(out)
	return ReviewsPanel{
		Status: status,
		Reason: reason,
		Forges: out,
	}
}

func computeForgeReviews(f ForgeInput, w Window, now time.Time) ForgeStats {
	buckets := len(w.Bounds)
	fs := ForgeStats{
		Name:           f.Name,
		Opened:         make([]int, buckets),
		Merged:         make([]int, buckets),
		ClosedUnmerged: make([]int, buckets),
	}

	// Combine list pull requests and review-stats rows by pull request number.
	byNum := make(map[int]mergedPR, max(len(f.Pulls), len(f.Stats)))
	for _, pr := range f.Pulls {
		byNum[pr.Number] = mergedPR{
			number:    pr.Number,
			state:     pr.State,
			draft:     pr.Draft,
			author:    pr.Author,
			bot:       pr.Bot,
			created:   pr.Created,
			updated:   pr.Updated,
			merged:    pr.Merged,
			closed:    pr.Closed,
			hasPull:   true,
			additions: pr.Additions,
			deletions: pr.Deletions,
			review:    pr.Review,
			checks:    pr.Checks,
		}
	}
	for num, row := range f.Stats {
		m, ok := byNum[num]
		if !ok || row.Updated.After(m.updated) {
			if row.State != "" {
				m.state = row.State
			}
			m.draft = row.Draft
			if row.Author != "" {
				m.author = row.Author
				m.bot = row.Bot
			}
			if !row.Created.IsZero() {
				m.created = row.Created
			}
			if !row.Updated.IsZero() {
				m.updated = row.Updated
			}
			if !row.Merged.IsZero() {
				m.merged = row.Merged
			}
			if !row.Closed.IsZero() {
				m.closed = row.Closed
			}
		}
		m.number = num
		m.readyForReview = row.ReadyForReview
		m.hasRow = true
		m.row = row
		byNum[num] = m
	}

	type reviewerAcc struct {
		login              string
		me                 bool
		bot                bool
		reviewed           int
		approved           int
		changesRequested   int
		comments           int
		firstReviewSamples []int64
		waitingCount       int
		waitingOldest      int64
		hasWaitingOldest   bool
		byBucket           []int
	}
	type authorAcc struct {
		login        string
		me           bool
		bot          bool
		open         int
		opened       int
		merged       int
		mergeSamples []int64
		sizeSamples  []int64
		byBucket     []int
	}

	reviewers := map[string]*reviewerAcc{}
	getReviewer := func(key, login string, bot, team bool) *reviewerAcc {
		if r := reviewers[key]; r != nil {
			if bot {
				r.bot = true
			}
			return r
		}
		r := &reviewerAcc{
			login:    login,
			me:       !team && f.Viewer != "" && strings.EqualFold(login, f.Viewer),
			bot:      bot,
			byBucket: make([]int, buckets),
		}
		reviewers[key] = r
		return r
	}

	authors := map[string]*authorAcc{}
	getAuthor := func(login string, bot bool) *authorAcc {
		key := strings.ToLower(login)
		if a := authors[key]; a != nil {
			if bot {
				a.bot = true
			}
			return a
		}
		a := &authorAcc{
			login:    login,
			me:       f.Viewer != "" && strings.EqualFold(login, f.Viewer),
			bot:      bot,
			byBucket: make([]int, buckets),
		}
		authors[key] = a
		return a
	}

	var firstRevSamples []int64
	firstRevByBucket := make([][]int64, buckets)
	firstRevUnknown := 0
	var mergeSamples []int64
	mergeByBucket := make([][]int64, buckets)
	mergeUnknown := 0
	var sizeSamples []int64
	sizeUnknown := 0
	changesReqCount := 0
	changesReqOf := 0
	var openHealth OpenPRHealth
	var botCounts BotPRCounts
	unreviewedCount := 0
	var unreviewedOldest int64
	hasUnreviewedOldest := false
	truncatedInWindow := false
	truncatedInPrev := false

	prev := w.Previous()
	prevCovered := len(prev.Bounds) > 0 &&
		f.Status != StatusUnavailable &&
		f.Status != StatusStale &&
		!f.HitBound &&
		!f.Backfilling &&
		!pullsExceedWindow(f.Pulls, prev)
	if !f.CoveredSince.IsZero() && prev.Since.Before(f.CoveredSince) {
		prevCovered = false
	}
	prevMerged := 0
	var prevMergeSamples []int64
	var prevFirstRevSamples []int64

	for _, pr := range byNum {
		start := prStart(pr.created, pr.readyForReview)

		if idx := w.BucketIndex(pr.created); idx >= 0 {
			fs.Opened[idx]++
			if pr.bot {
				botCounts.Opened++
			}
			if pr.author != "" {
				a := getAuthor(pr.author, pr.bot)
				a.opened++
				a.byBucket[idx]++
			}
		}
		if pr.state == changes.StateOpen {
			if pr.author != "" {
				getAuthor(pr.author, pr.bot).open++
			}
			if pr.draft {
				openHealth.Draft++
			} else {
				switch strings.ToLower(pr.review) {
				case changes.ReviewApproved:
					openHealth.ApprovedWaitingMerge++
				case changes.ReviewChanges, "changes_requested":
					openHealth.ChangesRequested++
				}
				if strings.ToLower(pr.checks) == changes.ChecksFailing {
					openHealth.FailingChecks++
				}
			}
		}
		mergedInWindow := false
		if pr.state == changes.StateMerged {
			if idx := w.BucketIndex(pr.merged); idx >= 0 {
				mergedInWindow = true
				fs.Merged[idx]++
				if pr.bot {
					botCounts.Merged++
				}
				if pr.hasPull {
					sz := max(int64(0), int64(pr.additions)+int64(pr.deletions))
					sizeSamples = append(sizeSamples, sz)
					if pr.author != "" {
						getAuthor(pr.author, pr.bot).sizeSamples = append(getAuthor(pr.author, pr.bot).sizeSamples, sz)
					}
				} else {
					sizeUnknown++
				}
				if start.IsZero() {
					mergeUnknown++
				} else {
					dur := durationSeconds(pr.merged, start)
					mergeSamples = append(mergeSamples, dur)
					mergeByBucket[idx] = append(mergeByBucket[idx], dur)
					if pr.author != "" {
						a := getAuthor(pr.author, pr.bot)
						a.merged++
						a.mergeSamples = append(a.mergeSamples, dur)
					}
				}
				if start.IsZero() && pr.author != "" {
					getAuthor(pr.author, pr.bot).merged++
				}
			} else if prevCovered && prev.BucketIndex(pr.merged) >= 0 {
				prevMerged++
				if !start.IsZero() {
					prevMergeSamples = append(prevMergeSamples, durationSeconds(pr.merged, start))
				}
			}
		} else if pr.state == changes.StateClosed {
			if idx := w.BucketIndex(pr.closed); idx >= 0 {
				fs.ClosedUnmerged[idx]++
				if pr.bot {
					botCounts.ClosedUnmerged++
				}
			}
		}

		if !f.StatsSupported || !pr.hasRow {
			continue
		}

		if pr.row.Truncated && prTouchesWindow(pr, w) {
			truncatedInWindow = true
		}
		if prevCovered && pr.row.Truncated && prTouchesWindow(pr, prev) {
			truncatedInPrev = true
		}

		// Scan reviews: ignore PENDING and own-PR activity.
		var earliestAny time.Time
		hasHumanReview := false
		hadChangesRequested := false
		earliestByRev := map[string]time.Time{}
		revMeta := map[string]struct {
			login string
			bot   bool
		}{}
		reviewedInWindow := map[string]bool{}
		type revBucketKey struct {
			key    string
			bucket int
		}
		reviewedInBucket := map[revBucketKey]bool{}

		for _, rev := range pr.row.Reviews {
			if strings.EqualFold(rev.State, "PENDING") || rev.SubmittedAt.IsZero() {
				continue
			}
			if rev.Author == "" || (pr.author != "" && strings.EqualFold(rev.Author, pr.author)) {
				continue
			}
			if strings.EqualFold(rev.State, "CHANGES_REQUESTED") {
				hadChangesRequested = true
			}
			if earliestAny.IsZero() || rev.SubmittedAt.Before(earliestAny) {
				earliestAny = rev.SubmittedAt
			}
			if !rev.Bot {
				hasHumanReview = true
			}
			key := strings.ToLower(rev.Author)
			if prev, ok := earliestByRev[key]; !ok || rev.SubmittedAt.Before(prev) {
				earliestByRev[key] = rev.SubmittedAt
			}
			if _, ok := revMeta[key]; !ok {
				revMeta[key] = struct {
					login string
					bot   bool
				}{login: rev.Author, bot: rev.Bot}
			} else if rev.Bot {
				meta := revMeta[key]
				meta.bot = true
				revMeta[key] = meta
			}
			if bIdx := w.BucketIndex(rev.SubmittedAt); bIdx >= 0 {
				reviewedInWindow[key] = true
				reviewedInBucket[revBucketKey{key: key, bucket: bIdx}] = true
				acc := getReviewer(key, rev.Author, rev.Bot, false)
				switch strings.ToUpper(rev.State) {
				case "APPROVED":
					acc.approved++
				case "CHANGES_REQUESTED":
					acc.changesRequested++
				}
				acc.comments += rev.CommentCount
			}
		}

		if mergedInWindow {
			changesReqOf++
			if hadChangesRequested {
				changesReqCount++
			}
		}

		if !earliestAny.IsZero() {
			if bIdx := w.BucketIndex(earliestAny); bIdx >= 0 {
				if start.IsZero() {
					firstRevUnknown++
				} else {
					dur := durationSeconds(earliestAny, start)
					firstRevSamples = append(firstRevSamples, dur)
					firstRevByBucket[bIdx] = append(firstRevByBucket[bIdx], dur)
				}
			} else if prevCovered && prev.BucketIndex(earliestAny) >= 0 && !start.IsZero() {
				prevFirstRevSamples = append(prevFirstRevSamples, durationSeconds(earliestAny, start))
			}
		}

		for key := range reviewedInWindow {
			meta := revMeta[key]
			getReviewer(key, meta.login, meta.bot, false).reviewed++
		}
		for rb := range reviewedInBucket {
			meta := revMeta[rb.key]
			getReviewer(rb.key, meta.login, meta.bot, false).byBucket[rb.bucket]++
		}
		for key, firstT := range earliestByRev {
			if w.BucketIndex(firstT) >= 0 && !start.IsZero() {
				meta := revMeta[key]
				acc := getReviewer(key, meta.login, meta.bot, false)
				acc.firstReviewSamples = append(acc.firstReviewSamples, durationSeconds(firstT, start))
			}
		}

		// Conversation comments on others' pull requests in the window.
		for _, cmt := range pr.row.Comments {
			if cmt.Author == "" || (pr.author != "" && strings.EqualFold(cmt.Author, pr.author)) {
				continue
			}
			if w.BucketIndex(cmt.CreatedAt) < 0 {
				continue
			}
			key := strings.ToLower(cmt.Author)
			getReviewer(key, cmt.Author, cmt.Bot, false).comments++
		}

		// Unreviewed: open, non-draft PRs with no review from a human other than author.
		if pr.state == changes.StateOpen && !pr.draft && !hasHumanReview {
			unreviewedCount++
			if !start.IsZero() {
				age := durationSeconds(now, start)
				if !hasUnreviewedOldest || age > unreviewedOldest {
					unreviewedOldest = age
					hasUnreviewedOldest = true
				}
			}
		}

		// Open review requests waiting on reviewers / teams.
		if pr.state == changes.StateOpen {
			seenReq := map[string]bool{}
			for _, req := range pr.row.ReviewRequests {
				if req.Login == "" {
					continue
				}
				if !req.Team && pr.author != "" && strings.EqualFold(req.Login, pr.author) {
					continue
				}
				key := strings.ToLower(req.Login)
				if req.Team {
					key = "team:" + key
				}
				if seenReq[key] {
					continue
				}
				seenReq[key] = true
				acc := getReviewer(key, req.Login, req.Bot, req.Team)
				acc.waitingCount++
				if !start.IsZero() {
					age := durationSeconds(now, start)
					if !acc.hasWaitingOldest || age > acc.waitingOldest {
						acc.waitingOldest = age
						acc.hasWaitingOldest = true
					}
				}
			}
		}
	}

	mergeDist := ComputeDist(mergeSamples, mergeUnknown, false)
	mergeDist.ByBucket = ComputeBucketP50(mergeByBucket)
	fs.Merge = &mergeDist
	sizeDist := ComputeDist(sizeSamples, sizeUnknown, false)
	fs.Size = &sizeDist
	fs.Bot = &botCounts

	if f.StatsSupported {
		firstRevDist := ComputeDist(firstRevSamples, firstRevUnknown, false)
		firstRevDist.ByBucket = ComputeBucketP50(firstRevByBucket)
		fs.FirstReview = &firstRevDist

		if changesReqOf > 0 {
			fs.ChangesRequested = &RatioCount{Count: changesReqCount, Of: changesReqOf}
		}

		unrev := WaitCount{Count: unreviewedCount}
		if unreviewedCount > 0 && hasUnreviewedOldest {
			oldest := unreviewedOldest
			unrev.Oldest = &oldest
		}
		fs.Unreviewed = &unrev
		openHealth.Unreviewed = unreviewedCount

		if len(reviewers) > 0 {
			list := make([]ReviewerStats, 0, len(reviewers))
			for _, r := range reviewers {
				rs := ReviewerStats{
					Login:            r.login,
					Me:               r.me,
					Bot:              r.bot,
					Reviewed:         r.reviewed,
					Approved:         r.approved,
					ChangesRequested: r.changesRequested,
					Comments:         r.comments,
					ByBucket:         r.byBucket,
				}
				if len(r.firstReviewSamples) > 0 {
					slices.Sort(r.firstReviewSamples)
					med := NearestRank(r.firstReviewSamples, 50)
					rs.FirstReview = &med
				}
				if r.waitingCount > 0 {
					wc := &WaitCount{Count: r.waitingCount}
					if r.hasWaitingOldest {
						oldest := r.waitingOldest
						wc.Oldest = &oldest
					}
					rs.Waiting = wc
				}
				list = append(list, rs)
			}
			slices.SortFunc(list, func(a, b ReviewerStats) int {
				if c := cmp.Compare(b.Reviewed, a.Reviewed); c != 0 {
					return c
				}
				aw, bw := 0, 0
				if a.Waiting != nil {
					aw = a.Waiting.Count
				}
				if b.Waiting != nil {
					bw = b.Waiting.Count
				}
				if c := cmp.Compare(bw, aw); c != 0 {
					return c
				}
				if c := cmp.Compare(b.Comments, a.Comments); c != 0 {
					return c
				}
				return cmp.Compare(strings.ToLower(a.Login), strings.ToLower(b.Login))
			})
			fs.Reviewers = list
		}
	}
	fs.OpenHealth = &openHealth

	if len(authors) > 0 {
		list := make([]AuthorStats, 0, len(authors))
		for _, a := range authors {
			as := AuthorStats{
				Login:    a.login,
				Me:       a.me,
				Bot:      a.bot,
				Open:     a.open,
				Opened:   a.opened,
				Merged:   a.merged,
				ByBucket: a.byBucket,
			}
			if len(a.mergeSamples) > 0 {
				slices.Sort(a.mergeSamples)
				med := NearestRank(a.mergeSamples, 50)
				as.Merge = &med
			}
			if len(a.sizeSamples) > 0 {
				slices.Sort(a.sizeSamples)
				med := NearestRank(a.sizeSamples, 50)
				as.SizeP50 = &med
			}
			list = append(list, as)
		}
		slices.SortFunc(list, func(a, b AuthorStats) int {
			if c := cmp.Compare(b.Opened, a.Opened); c != 0 {
				return c
			}
			if c := cmp.Compare(b.Merged, a.Merged); c != 0 {
				return c
			}
			if c := cmp.Compare(b.Open, a.Open); c != 0 {
				return c
			}
			return cmp.Compare(strings.ToLower(a.Login), strings.ToLower(b.Login))
		})
		fs.Authors = list
	}

	fs.Status, fs.Reason = resolveForgeStatus(f, w, truncatedInWindow)
	if prevCovered && !truncatedInWindow && !truncatedInPrev && fs.Status != StatusUnavailable && fs.Status != StatusStale {
		rp := &ReviewsPrevious{Merged: prevMerged}
		if len(prevFirstRevSamples) > 0 {
			slices.Sort(prevFirstRevSamples)
			p50 := NearestRank(prevFirstRevSamples, 50)
			rp.FirstReviewP50 = &p50
		}
		if len(prevMergeSamples) > 0 {
			slices.Sort(prevMergeSamples)
			p50 := NearestRank(prevMergeSamples, 50)
			rp.MergeP50 = &p50
		}
		fs.Previous = rp
	}
	return fs
}

func resolveForgeStatus(f ForgeInput, w Window, truncatedInWindow bool) (string, string) {
	switch f.Status {
	case StatusStale, StatusUnavailable, StatusPartial:
		return f.Status, f.Reason
	}
	if !f.StatsSupported {
		reason := f.Reason
		if reason == "" {
			reason = "reviewers not supported for this forge"
		}
		return StatusPartial, reason
	}
	if f.Backfilling {
		if f.TotalCount > f.ReadCount && f.TotalCount > 0 {
			return StatusPartial, fmt.Sprintf("read %d of %d pull requests", f.ReadCount, f.TotalCount)
		}
		return StatusPartial, fmt.Sprintf("read %d pull requests", f.ReadCount)
	}
	if f.HitBound || pullsExceedWindow(f.Pulls, w) {
		return StatusPartial, fmt.Sprintf("window exceeds %d pull requests", changes.MaxPulls)
	}
	if truncatedInWindow {
		return StatusPartial, "pull request exceeded 100 reviews or comments"
	}
	return StatusOK, ""
}

func pullsExceedWindow(pulls []changes.PullRequest, w Window) bool {
	if len(pulls) < changes.MaxPulls {
		return false
	}
	oldest := pulls[len(pulls)-1].Updated
	return !oldest.IsZero() && !oldest.Before(w.Since)
}

func prStart(created, readyForReview time.Time) time.Time {
	if readyForReview.After(created) {
		return readyForReview
	}
	return created
}

func prTouchesWindow(pr mergedPR, w Window) bool {
	return pr.state == changes.StateOpen ||
		!pr.updated.Before(w.Since) ||
		w.BucketIndex(pr.created) >= 0 ||
		w.BucketIndex(pr.merged) >= 0 ||
		w.BucketIndex(pr.closed) >= 0
}

func durationSeconds(end, start time.Time) int64 {
	if end.Before(start) {
		return 0
	}
	return int64(end.Sub(start) / time.Second)
}

func summarizeForgeStatuses(forges []ForgeStats) (string, string) {
	if len(forges) == 0 {
		return StatusUnavailable, "no forge configured"
	}
	if len(forges) == 1 {
		return forges[0].Status, forges[0].Reason
	}
	rank := func(s string) int {
		switch s {
		case StatusStale:
			return 3
		case StatusPartial:
			return 2
		case StatusUnavailable:
			return 1
		default:
			return 0
		}
	}
	best := forges[0]
	for _, f := range forges[1:] {
		if rank(f.Status) > rank(best.Status) {
			best = f
		}
	}
	return best.Status, best.Reason
}
