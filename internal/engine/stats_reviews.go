package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/brettinternet/backlog/internal/changes"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/stats"
)

// statsReadBudget bounds how long bl stats / MCP stats waits for a forge
// review-stats backfill before returning partial progress.
const statsReadBudget = 15 * time.Second

type projectForge struct {
	projectID string
	resolved  ResolvedForge
}

func collectForges(cfg project.Config, scopeProject string) ([]projectForge, *ForgeGap) {
	projects := []project.Config{cfg}
	if cfg.Workspace != nil {
		projects = nil
		for _, p := range cfg.Workspace.Projects {
			if scopeProject != "" && p.Project.ID != scopeProject {
				continue
			}
			projects = append(projects, p)
		}
	}
	var out []projectForge
	var firstGap *ForgeGap
	seen := map[string]bool{}
	for _, p := range projects {
		resolved, gap := ResolveForges(p)
		if gap != nil && firstGap == nil {
			firstGap = gap
		}
		for _, rf := range resolved {
			key := rf.Cache
			if key == "" {
				key = rf.Type + "\x00" + strings.ToLower(rf.Host) + "\x00" + strings.ToLower(rf.Repo)
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, projectForge{projectID: p.Project.ID, resolved: rf})
		}
	}
	return out, firstGap
}

func forgeGapReason(gap *ForgeGap) string {
	if gap == nil {
		return "no forge configured"
	}
	if len(gap.Accounts) == 0 {
		return fmt.Sprintf("no %s account configured for %s", gap.Type, gap.Host)
	}
	return fmt.Sprintf("several %s accounts for %s; configure changes.forges", gap.Type, gap.Host)
}

// loadReviewsPanel fetches (up to statsReadBudget) and aggregates the Reviews
// panel for bl stats and MCP stats (design.md D48).
func loadReviewsPanel(ctx context.Context, cfg project.Config, w stats.Window, now time.Time) stats.ReviewsPanel {
	forges, gap := collectForges(cfg, "")
	if len(forges) == 0 {
		return stats.UnavailableReviews(forgeGapReason(gap))
	}
	inputs := make([]stats.ForgeInput, 0, len(forges))
	for _, pf := range forges {
		inputs = append(inputs, loadOneForgeReviews(ctx, pf.resolved, w))
	}
	return stats.ComputeReviews(inputs, w, now)
}

func loadOneForgeReviews(ctx context.Context, rf ResolvedForge, w stats.Window) stats.ForgeInput {
	name := rf.Type + " " + rf.Repo
	if rf.Forge != nil {
		name = rf.Forge.Name()
	}
	input := stats.ForgeInput{
		Name:           name,
		Viewer:         rf.User,
		StatsSupported: rf.Type != "gitlab",
	}
	if rf.Err != nil {
		pulls, _, hasPulls := changes.ReadPullsCache(rf.Cache, rf.Repo, providerSecrets.Redact)
		cached, hasStats := changes.ReadReviewStatsCache(rf.Cache, rf.Repo, providerSecrets.Redact)
		input.Pulls = pulls
		input.Stats = cached.Rows
		if hasPulls || hasStats {
			input.Status = stats.StatusStale
		} else {
			input.Status = stats.StatusUnavailable
		}
		input.Reason = rf.Err.Error()
		return input
	}

	readCtx, cancel := context.WithTimeout(ctx, statsReadBudget)
	defer cancel()

	if rf.Type == "gitlab" {
		pulls, pullErr := rf.Forge.PullRequests(readCtx)
		if len(pulls) == 0 {
			if cachedPulls, _, ok := changes.ReadPullsCache(rf.Cache, rf.Repo, providerSecrets.Redact); ok {
				pulls = cachedPulls
			}
		}
		input.Pulls = pulls
		input.StatsSupported = false
		if pullErr != nil {
			if partial := (*changes.PartialPulls)(nil); !errors.As(pullErr, &partial) {
				if readCtx.Err() != nil && ctx.Err() == nil {
					input.Status = stats.StatusPartial
					input.Reason = "backfilling merge requests"
					return input
				}
				input.Status = stats.StatusStale
				input.Reason = pullErr.Error()
				return input
			}
		}
		input.Status = stats.StatusPartial
		input.Reason = "reviewers not supported for GitLab"
		return input
	}

	// On GitHub, ReviewStatsRow carries full PR metadata; read cached pulls
	// from disk (never blocking the stats budget on a cold list backfill) so
	// the entire statsReadBudget goes to ReviewStats.
	if cachedPulls, _, ok := changes.ReadPullsCache(rf.Cache, rf.Repo, providerSecrets.Redact); ok {
		input.Pulls = cachedPulls
	}

	// Loop ReviewStats until backfill finishes, low-quota triggers, error occurs,
	// or the bounded wait expires.
	var rsData changes.ReviewStatsData
	var rsErr error
	for {
		rsData, rsErr = rf.Forge.ReviewStats(readCtx, w.Since)
		if errors.Is(rsErr, changes.ErrReviewStatsUnsupported) {
			input.StatsSupported = false
			input.Status = stats.StatusPartial
			input.Reason = "reviewers not supported for " + rf.Type
			return input
		}
		partial := (*changes.PartialReviewStats)(nil)
		if errors.As(rsErr, &partial) {
			if partial.LowQuota || partial.Err != nil || readCtx.Err() != nil {
				break
			}
			continue
		}
		break
	}
	if len(rsData.Rows) == 0 {
		if cached, ok := changes.ReadReviewStatsCache(rf.Cache, rf.Repo, providerSecrets.Redact); ok {
			rsData = cached
		}
	}
	if rsData.Viewer != "" {
		input.Viewer = rsData.Viewer
	}
	input.Stats = rsData.Rows
	input.HitBound = rsData.Progress.HitBound
	input.CoveredSince = rsData.Progress.CoveredSince

	totalInWindow := countPullsInWindow(input.Pulls, w.Since)
	readInWindow := countRowsInWindow(rsData.Rows, w.Since)

	if rsErr != nil {
		if partial := (*changes.PartialReviewStats)(nil); errors.As(rsErr, &partial) {
			input.Backfilling = true
			input.ReadCount = readInWindow
			input.TotalCount = max(totalInWindow, readInWindow)
			if partial.LowQuota {
				input.Status = stats.StatusPartial
				if input.TotalCount > input.ReadCount {
					input.Reason = fmt.Sprintf("read %d of %d pull requests (low quota)", input.ReadCount, input.TotalCount)
				} else {
					input.Reason = fmt.Sprintf("read %d pull requests (low quota)", input.ReadCount)
				}
			}
			return input
		}
		// If our own bounded wait (statsReadBudget) expired while backfilling,
		// report partial progress rather than stale.
		if readCtx.Err() != nil && ctx.Err() == nil {
			input.Backfilling = true
			input.ReadCount = readInWindow
			input.TotalCount = max(totalInWindow, readInWindow)
			return input
		}
		// Non-partial error: return cached rows as stale.
		input.Status = stats.StatusStale
		input.Reason = rsErr.Error()
		return input
	}
	return input
}

// cachedReviewsPanel builds the Reviews panel strictly from in-memory Tracker
// state and on-disk caches, never performing network I/O (design.md D14, D48).
func cachedReviewsPanel(cfg project.Config, scopeProject string, state *changes.State, w stats.Window, now time.Time) stats.ReviewsPanel {
	forges, gap := collectForges(cfg, scopeProject)
	if len(forges) == 0 {
		return stats.UnavailableReviews(forgeGapReason(gap))
	}
	inputs := make([]stats.ForgeInput, 0, len(forges))
	for _, pf := range forges {
		rf := pf.resolved
		name := rf.Type + " " + rf.Repo
		if rf.Forge != nil {
			name = rf.Forge.Name()
		}
		input := stats.ForgeInput{
			Name:           name,
			Viewer:         rf.User,
			StatsSupported: rf.Type != "gitlab",
		}
		var projData changes.Data
		hasProjData := false
		if state != nil {
			projData, hasProjData = state.Projects[pf.projectID]
		}
		if hasProjData {
			for _, pr := range projData.PullRequests {
				if strings.EqualFold(pr.Repo, rf.Repo) {
					input.Pulls = append(input.Pulls, pr)
				}
			}
		}
		if len(input.Pulls) == 0 {
			if cachedPulls, _, ok := changes.ReadPullsCache(rf.Cache, rf.Repo, providerSecrets.Redact); ok {
				input.Pulls = cachedPulls
			}
		}

		if rf.Err != nil {
			if cached, ok := changes.ReadReviewStatsCache(rf.Cache, rf.Repo, providerSecrets.Redact); ok {
				input.Stats = cached.Rows
			}
			if len(input.Pulls) > 0 || len(input.Stats) > 0 {
				input.Status = stats.StatusStale
			} else {
				input.Status = stats.StatusUnavailable
			}
			input.Reason = rf.Err.Error()
			inputs = append(inputs, input)
			continue
		}

		if rf.Type == "gitlab" {
			input.StatsSupported = false
			input.Status = stats.StatusPartial
			input.Reason = "reviewers not supported for GitLab"
			if hasProjData {
				for _, st := range projData.Statuses {
					if st.Provider == name && st.State == changes.Unavailable && st.Reason != "" {
						input.Status = stats.StatusStale
						input.Reason = st.Reason
						break
					}
				}
			}
			inputs = append(inputs, input)
			continue
		}

		// Check live Tracker review stats first, then disk cache.
		live, hasLive := projData.ReviewStats[name]
		if hasLive {
			if live.Data.Viewer != "" {
				input.Viewer = live.Data.Viewer
			}
			input.Stats = live.Data.Rows
			input.HitBound = live.Data.Progress.HitBound
			input.CoveredSince = live.Data.Progress.CoveredSince
			if live.Unsupported {
				input.StatsSupported = false
				input.Status = stats.StatusPartial
				input.Reason = live.Reason
			} else if live.Status == changes.StateStale {
				input.Status = stats.StatusStale
				input.Reason = live.Reason
			} else if live.Backfilling || live.Data.Progress.Resume != "" || live.Data.Progress.CoveredSince.IsZero() || w.Since.Before(live.Data.Progress.CoveredSince) {
				readInWindow := countRowsInWindow(live.Data.Rows, w.Since)
				totalInWindow := countPullsInWindow(input.Pulls, w.Since)
				input.Backfilling = true
				input.ReadCount = readInWindow
				input.TotalCount = max(totalInWindow, readInWindow)
			}
			inputs = append(inputs, input)
			continue
		}

		cached, hasDisk := changes.ReadReviewStatsCache(rf.Cache, rf.Repo, providerSecrets.Redact)
		if hasDisk {
			if cached.Viewer != "" {
				input.Viewer = cached.Viewer
			}
			input.Stats = cached.Rows
			input.HitBound = cached.Progress.HitBound
			input.CoveredSince = cached.Progress.CoveredSince
			if cached.Progress.Resume != "" || cached.Progress.CoveredSince.IsZero() || w.Since.Before(cached.Progress.CoveredSince) {
				readInWindow := countRowsInWindow(cached.Rows, w.Since)
				totalInWindow := countPullsInWindow(input.Pulls, w.Since)
				input.Backfilling = true
				input.ReadCount = readInWindow
				input.TotalCount = max(totalInWindow, readInWindow)
			}
		} else {
			totalInWindow := countPullsInWindow(input.Pulls, w.Since)
			input.Backfilling = true
			input.ReadCount = 0
			input.TotalCount = totalInWindow
		}
		inputs = append(inputs, input)
	}
	return stats.ComputeReviews(inputs, w, now)
}

func countPullsInWindow(pulls []changes.PullRequest, since time.Time) int {
	n := 0
	for _, pr := range pulls {
		if pr.State == changes.StateOpen || !pr.Updated.Before(since) {
			n++
		}
	}
	return n
}

func countRowsInWindow(rows map[int]changes.ReviewStatsRow, since time.Time) int {
	n := 0
	for _, r := range rows {
		if r.State == changes.StateOpen || !r.Updated.Before(since) {
			n++
		}
	}
	return n
}
