package github

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/brettinternet/backlog/internal/changes"
	"github.com/brettinternet/backlog/internal/source"
	"github.com/brettinternet/backlog/internal/source/remote"
)

// reviewStatsQuery reads pull request review, comment, review-request, and
// last ready-for-review timestamps in one shallow paged GraphQL query ordered
// by UPDATED_AT descending (design.md D48). Review threads are never paged.
const reviewStatsQuery = `query($owner:String!,$repo:String!,$first:Int!,$after:String){repository(owner:$owner,name:$repo){pullRequests(first:$first,after:$after,orderBy:{field:UPDATED_AT,direction:DESC}){pageInfo{hasNextPage endCursor} nodes{number state isDraft createdAt updatedAt mergedAt closedAt author{login __typename} reviews(first:100){pageInfo{hasNextPage} nodes{author{login __typename} state submittedAt comments{totalCount}}} comments(first:100){pageInfo{hasNextPage} nodes{author{login __typename} createdAt}} reviewRequests(first:20){pageInfo{hasNextPage} nodes{requestedReviewer{__typename ... on User{login} ... on Bot{login} ... on Mannequin{login} ... on Team{slug}}}} timelineItems(last:1,itemTypes:[READY_FOR_REVIEW_EVENT]){nodes{... on ReadyForReviewEvent{createdAt}}}}}}}`

const (
	reviewStatsPage    = 50
	minReviewStatsPage = 10
	reviewStatsPages   = 5
)

type reviewStatsNode struct {
	Number               int
	State                string
	IsDraft              bool
	CreatedAt, UpdatedAt time.Time
	MergedAt, ClosedAt   *time.Time
	Author               *struct {
		Login    string
		Typename string `json:"__typename"`
	}
	Reviews struct {
		PageInfo struct{ HasNextPage bool }
		Nodes    []struct {
			Author *struct {
				Login    string
				Typename string `json:"__typename"`
			}
			State       string
			SubmittedAt *time.Time
			Comments    struct{ TotalCount int }
		}
	}
	Comments struct {
		PageInfo struct{ HasNextPage bool }
		Nodes    []struct {
			Author *struct {
				Login    string
				Typename string `json:"__typename"`
			}
			CreatedAt time.Time
		}
	}
	ReviewRequests struct {
		PageInfo struct{ HasNextPage bool }
		Nodes    []struct {
			RequestedReviewer *struct {
				Typename string `json:"__typename"`
				Login    string
				Slug     string
			}
		}
	}
	TimelineItems struct {
		Nodes []struct {
			CreatedAt *time.Time
		}
	}
}

func (n reviewStatsNode) row() changes.ReviewStatsRow {
	r := changes.ReviewStatsRow{
		Number:    n.Number,
		State:     strings.ToLower(n.State),
		Draft:     n.IsDraft,
		Created:   n.CreatedAt.UTC(),
		Updated:   n.UpdatedAt.UTC(),
		Truncated: n.Reviews.PageInfo.HasNextPage || n.Comments.PageInfo.HasNextPage,
	}
	if n.Author != nil {
		r.Author = n.Author.Login
		r.Bot = n.Author.Typename == "Bot"
	}
	if n.MergedAt != nil {
		r.Merged = n.MergedAt.UTC()
	}
	if n.ClosedAt != nil {
		r.Closed = n.ClosedAt.UTC()
	}
	for _, ev := range n.TimelineItems.Nodes {
		if ev.CreatedAt != nil && ev.CreatedAt.After(r.ReadyForReview) {
			r.ReadyForReview = ev.CreatedAt.UTC()
		}
	}
	for _, rev := range n.Reviews.Nodes {
		e := changes.ReviewEvent{
			State:        strings.ToUpper(rev.State),
			CommentCount: rev.Comments.TotalCount,
		}
		if rev.Author != nil {
			e.Author = rev.Author.Login
			e.Bot = rev.Author.Typename == "Bot"
		}
		if rev.SubmittedAt != nil {
			e.SubmittedAt = rev.SubmittedAt.UTC()
		}
		r.Reviews = append(r.Reviews, e)
	}
	for _, cmt := range n.Comments.Nodes {
		e := changes.ReviewCommentEvent{
			CreatedAt: cmt.CreatedAt.UTC(),
		}
		if cmt.Author != nil {
			e.Author = cmt.Author.Login
			e.Bot = cmt.Author.Typename == "Bot"
		}
		r.Comments = append(r.Comments, e)
	}
	for _, rr := range n.ReviewRequests.Nodes {
		if rr.RequestedReviewer == nil {
			continue
		}
		switch rr.RequestedReviewer.Typename {
		case "Team":
			if rr.RequestedReviewer.Slug != "" {
				r.ReviewRequests = append(r.ReviewRequests, changes.ReviewRequest{
					Login: rr.RequestedReviewer.Slug,
					Team:  true,
				})
			}
		default:
			if rr.RequestedReviewer.Login != "" {
				r.ReviewRequests = append(r.ReviewRequests, changes.ReviewRequest{
					Login: rr.RequestedReviewer.Login,
					Bot:   rr.RequestedReviewer.Typename == "Bot",
				})
			}
		}
	}
	return r
}

// ReviewStats runs the demand-gated review-stats read for pull requests
// updated since since, incrementally by update time, single-flight across
// processes, and cached redacted beside .pulls.json (design.md D48).
func (f *Forge) ReviewStats(ctx context.Context, since time.Time) (changes.ReviewStatsData, error) {
	return f.refreshReviewStats(ctx, since, 0)
}

func (f *Forge) refreshReviewStats(ctx context.Context, since time.Time, fresh time.Duration) (changes.ReviewStatsData, error) {
	f.statsMu.Lock()
	defer f.statsMu.Unlock()
	return changes.RefreshReviewStats(
		ctx,
		f.cache,
		f.s.o.Repo,
		f.s.o.Account.User,
		since.UTC(),
		fresh,
		f.s.o.Secrets.Redact,
		func(prev changes.ReviewStatsProgress, targetSince time.Time) ([]changes.ReviewStatsRow, changes.ReviewStatsProgress, bool, error) {
			c, err := f.s.authenticateRead(ctx)
			if err != nil {
				return nil, prev, false, err
			}
			return f.fetchReviewStats(ctx, c, prev, targetSince)
		},
	)
}

func (f *Forge) fetchReviewStats(ctx context.Context, c remote.Credential, prev changes.ReviewStatsProgress, since time.Time) ([]changes.ReviewStatsRow, changes.ReviewStatsProgress, bool, error) {
	pages := reviewStatsPages
	next := prev

	needFull := prev.Cursor.IsZero() || (prev.Resume == "" && (prev.CoveredSince.IsZero() || since.Before(prev.CoveredSince)))
	if needFull {
		updated, after, hitBound, lowQuota, err := f.pageReviewStats(ctx, c, "", since, &pages)
		if len(updated) == 0 && err != nil {
			return nil, prev, lowQuota, err
		}
		if len(updated) > 0 && updated[0].Updated.After(next.Cursor) {
			next.Cursor = updated[0].Updated
		}
		if after != "" {
			next.Resume = after
			if len(updated) > 0 {
				next.Oldest = updated[len(updated)-1].Updated
			}
			next.TargetSince = since
			next.HitBound = false
			return updated, next, lowQuota, err
		}
		next.Resume = ""
		next.Oldest = time.Time{}
		next.TargetSince = time.Time{}
		if next.CoveredSince.IsZero() || since.Before(next.CoveredSince) {
			next.CoveredSince = since
		}
		next.HitBound = hitBound
		return updated, next, lowQuota, err
	}

	// Incremental head pass down to prev.Cursor.
	updated, after, _, lowQuota, err := f.pageReviewStats(ctx, c, "", prev.Cursor, &pages)
	if len(updated) == 0 && err != nil {
		return nil, prev, lowQuota, err
	}
	if len(updated) > 0 && updated[0].Updated.After(next.Cursor) {
		next.Cursor = updated[0].Updated
	}
	target := prev.TargetSince
	if target.IsZero() || since.Before(target) {
		target = since
	}
	if after != "" {
		if prev.Resume == "" && !prev.CoveredSince.IsZero() && !since.Before(prev.CoveredSince) {
			target = prev.Cursor
		}
		next.Resume = after
		if len(updated) > 0 {
			next.Oldest = updated[len(updated)-1].Updated
		}
		next.TargetSince = target
		return updated, next, lowQuota, err
	}
	if prev.Resume == "" || pages <= 0 || lowQuota {
		return updated, next, lowQuota, err
	}

	// Continue interrupted backfill from prev.Resume down to target.
	rest, after, hitBound, lq2, err2 := f.pageReviewStats(ctx, c, prev.Resume, target, &pages)
	lowQuota = lowQuota || lq2
	updated = append(updated, rest...)
	if after != "" {
		next.Resume = after
		if len(rest) > 0 {
			next.Oldest = rest[len(rest)-1].Updated
		}
		next.TargetSince = target
		return updated, next, lowQuota, err2
	}
	next.Resume = ""
	next.Oldest = time.Time{}
	next.TargetSince = time.Time{}
	if next.CoveredSince.IsZero() || target.Before(next.CoveredSince) {
		next.CoveredSince = target
	}
	next.HitBound = hitBound
	return updated, next, lowQuota, err2
}

// pageReviewStats pages pull requests newest updated first from cursor after
// down to since (or changes.MaxPulls), reusing pulls.go's page-halving on
// failed pages and low-quota stop.
func (f *Forge) pageReviewStats(ctx context.Context, c remote.Credential, after string, since time.Time, pages *int) ([]changes.ReviewStatsRow, string, bool, bool, error) {
	vars := f.s.variables()
	first := reviewStatsPage
	client := f.s.client
	client.Refusals = true
	var out []changes.ReviewStatsRow
	lowQuota := false
	for {
		if pages != nil && *pages <= 0 {
			return out, after, false, lowQuota, nil
		}
		if after != "" {
			vars["after"] = after
		} else {
			delete(vars, "after")
		}
		vars["first"] = first
		var result struct {
			Repository *struct {
				PullRequests struct {
					PageInfo struct {
						HasNextPage bool
						EndCursor   string
					}
					Nodes []reviewStatsNode
				}
			}
		}
		response, err := f.s.requestWith(ctx, client, c, http.MethodPost, f.s.endpoint(), map[string]any{"query": reviewStatsQuery, "variables": vars})
		if err == nil && response.Status >= 500 && first > minReviewStatsPage {
			first /= 2
			continue
		}
		if err == nil && response.Status >= 300 {
			err = client.Refusal(response.Status, response.Body)
		}
		if err != nil {
			return out, after, false, lowQuota, err
		}
		if err := decodeAllowing(response.Body, &result, nil); err != nil {
			if first > minReviewStatsPage {
				first /= 2
				continue
			}
			return out, after, false, lowQuota, err
		}
		if result.Repository == nil {
			return out, after, false, lowQuota, source.Refuse("not-found", "repository unavailable")
		}
		page := result.Repository.PullRequests
		for _, n := range page.Nodes {
			if !since.IsZero() && n.UpdatedAt.Before(since) {
				return out, "", false, lowQuota, nil
			}
			out = append(out, n.row())
			if len(out) >= changes.MaxPulls {
				hitBound := page.PageInfo.HasNextPage || len(page.Nodes) > 0 && !n.UpdatedAt.Before(since)
				return out, "", hitBound, lowQuota, nil
			}
		}
		if !page.PageInfo.HasNextPage || page.PageInfo.EndCursor == "" {
			return out, "", false, lowQuota, nil
		}
		after = page.PageInfo.EndCursor
		if pages != nil {
			*pages--
			limit, _ := strconv.Atoi(response.Header.Get("X-RateLimit-Limit"))
			if remaining, err := strconv.Atoi(response.Header.Get("X-RateLimit-Remaining")); err == nil && limit > 0 && remaining*10 < limit {
				*pages = 0
				lowQuota = true
			}
		}
	}
}
