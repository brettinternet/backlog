package changes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/brettinternet/backlog/internal/cache"
	"github.com/brettinternet/backlog/internal/filelock"
)

// ErrReviewStatsUnsupported is returned by forges that do not implement the
// demand-gated review-stats read (e.g. GitLab).
var ErrReviewStatsUnsupported = errors.New("review stats not supported")

// ReviewStatsRow is one pull request's cached review activity for the Reviews
// stats panel (design.md D48), keyed by pull request number and update time.
type ReviewStatsRow struct {
	Number         int                  `json:"number"`
	State          string               `json:"state"`
	Draft          bool                 `json:"draft,omitempty"`
	Author         string               `json:"author,omitempty"`
	Bot            bool                 `json:"bot,omitempty"`
	Created        time.Time            `json:"created,omitzero"`
	Updated        time.Time            `json:"updated,omitzero"`
	Merged         time.Time            `json:"merged,omitzero"`
	Closed         time.Time            `json:"closed,omitzero"`
	ReadyForReview time.Time            `json:"readyForReview,omitzero"`
	Reviews        []ReviewEvent        `json:"reviews,omitempty"`
	Comments       []ReviewCommentEvent `json:"comments,omitempty"`
	ReviewRequests []ReviewRequest      `json:"reviewRequests,omitempty"`
	Truncated      bool                 `json:"truncated,omitempty"`
}

// ReviewEvent is one submitted (or pending) pull request review.
type ReviewEvent struct {
	Author       string    `json:"author,omitempty"`
	Bot          bool      `json:"bot,omitempty"`
	State        string    `json:"state"`
	SubmittedAt  time.Time `json:"submittedAt,omitzero"`
	CommentCount int       `json:"commentCount,omitempty"`
}

// ReviewCommentEvent is one pull request conversation comment.
type ReviewCommentEvent struct {
	Author    string    `json:"author,omitempty"`
	Bot       bool      `json:"bot,omitempty"`
	CreatedAt time.Time `json:"createdAt,omitzero"`
}

// ReviewRequest is one open review request on a pull request.
type ReviewRequest struct {
	Login string `json:"login"`
	Bot   bool   `json:"bot,omitempty"`
	Team  bool   `json:"team,omitempty"`
}

// ReviewStatsProgress tracks incremental update cursor and backfill resume
// state for a forge's review-stats read (following PullProgress).
type ReviewStatsProgress struct {
	Cursor       time.Time `json:"cursor,omitzero"`
	CoveredSince time.Time `json:"coveredSince,omitzero"`
	Resume       string    `json:"resume,omitempty"`
	Oldest       time.Time `json:"oldest,omitzero"`
	TargetSince  time.Time `json:"targetSince,omitzero"`
	HitBound     bool      `json:"hitBound,omitempty"`
}

// ReviewStatsData is a forge's cached review-stats rows and progress.
type ReviewStatsData struct {
	Repo     string                 `json:"repo"`
	Viewer   string                 `json:"viewer,omitempty"`
	Progress ReviewStatsProgress    `json:"progress"`
	Fetched  time.Time              `json:"fetched,omitzero"`
	Rows     map[int]ReviewStatsRow `json:"rows,omitempty"`
}

// ForgeReviewStats holds one forge's latest review-stats snapshot in Tracker
// state.
type ForgeReviewStats struct {
	Data        ReviewStatsData
	Status      string
	Reason      string
	Unsupported bool
	Backfilling bool
}

// PartialReviewStats indicates a review-stats refresh saved partial progress
// and has more pages to resume (either bounded per call, low quota, or error).
type PartialReviewStats struct {
	Read     int
	LowQuota bool
	Err      error
}

func (p *PartialReviewStats) Error() string {
	msg := fmt.Sprintf("read %d pull requests", p.Read)
	if p.LowQuota {
		msg += " (paused: low rate-limit quota)"
	} else if p.Err != nil {
		msg += " (will resume after: " + p.Err.Error() + ")"
	}
	return msg
}

func (p *PartialReviewStats) Unwrap() error { return p.Err }

// ReviewStatsCachePath returns the review-stats cache path beside pullsPath,
// using the same directory and naming scheme as .reviews.json.
func ReviewStatsCachePath(pullsPath string) string {
	if pullsPath == "" {
		return ""
	}
	return strings.TrimSuffix(pullsPath, ".pulls.json") + ".review-stats.json"
}

// ReadReviewStatsCache reads repo's cached review stats from disk without
// issuing any network request.
func ReadReviewStatsCache(pullsPath, repo string, redact func(string) string) (ReviewStatsData, bool) {
	path := ReviewStatsCachePath(pullsPath)
	if path == "" {
		return ReviewStatsData{}, false
	}
	var cached ReviewStatsData
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &cached) != nil || cached.Repo != repo {
		return ReviewStatsData{}, false
	}
	if redact != nil {
		out, err := redactReviewStats(cached, redact)
		if err != nil {
			return ReviewStatsData{}, false
		}
		cached = out
	}
	return cached, true
}

// RefreshReviewStats merges newly fetched review-stats rows into the cache
// beside pullsPath, holding a cross-process file lock so concurrent processes
// share one single-flight read. A cache refreshed within fresh that already
// covers since is returned without calling fetch. On a failed fetch with no
// new rows, cached rows are preserved and returned alongside the error so the
// panel renders as stale.
func RefreshReviewStats(
	ctx context.Context,
	pullsPath, repo, viewer string,
	since time.Time,
	fresh time.Duration,
	redact func(string) string,
	fetch func(prev ReviewStatsProgress, since time.Time) ([]ReviewStatsRow, ReviewStatsProgress, bool, error),
) (ReviewStatsData, error) {
	waitStarted := time.Now()
	statsPath := ReviewStatsCachePath(pullsPath)
	if statsPath != "" {
		if err := os.MkdirAll(filepath.Dir(statsPath), 0o700); err == nil {
			lockFile, err := os.OpenFile(statsPath+".lock", os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				return ReviewStatsData{}, err
			}
			defer func() {
				_ = filelock.Unlock(lockFile)
				_ = lockFile.Close()
			}()
			if err := filelock.Lock(ctx, lockFile); err != nil {
				return ReviewStatsData{}, err
			}
		}
	}

	var cached ReviewStatsData
	if statsPath != "" {
		if data, err := os.ReadFile(statsPath); err == nil && json.Unmarshal(data, &cached) == nil && cached.Repo != repo {
			cached = ReviewStatsData{}
		}
	}
	cached.Viewer = viewer

	started := time.Now()
	covered := cached.Repo == repo &&
		cached.Progress.Resume == "" &&
		!cached.Progress.CoveredSince.IsZero() &&
		!since.Before(cached.Progress.CoveredSince)
	// Reuse the cache without a network read if it is within fresh, or if
	// another process completed a refresh while we waited on the file lock.
	if covered && ((fresh > 0 && started.Sub(cached.Fetched) < fresh) || cached.Fetched.After(waitStarted)) {
		out, err := redactReviewStats(cached, redact)
		if err != nil {
			return ReviewStatsData{}, err
		}
		out.Viewer = viewer
		return out, nil
	}

	updated, next, lowQuota, fetchErr := fetch(cached.Progress, since)
	if fetchErr != nil && len(updated) == 0 && !lowQuota && next.Resume == cached.Progress.Resume {
		out, rerr := redactReviewStats(cached, redact)
		if rerr != nil {
			return ReviewStatsData{Repo: repo, Viewer: viewer}, fetchErr
		}
		out.Viewer = viewer
		return out, fetchErr
	}

	rows := make(map[int]ReviewStatsRow, len(cached.Rows)+len(updated))
	for k, v := range cached.Rows {
		rows[k] = v
	}
	for _, row := range updated {
		if existing, ok := rows[row.Number]; !ok || !row.Updated.Before(existing.Updated) {
			rows[row.Number] = row
		}
	}
	if len(rows) >= MaxPulls {
		keys := make([]int, 0, len(rows))
		for k := range rows {
			keys = append(keys, k)
		}
		slices.SortFunc(keys, func(a, b int) int { return rows[b].Updated.Compare(rows[a].Updated) })
		// What is left to resume would all fall past the kept MaxPulls rows.
		if next.Resume != "" && !next.Oldest.IsZero() && !rows[keys[MaxPulls-1]].Updated.Before(next.Oldest) {
			next.Resume = ""
			next.Oldest = time.Time{}
			next.TargetSince = time.Time{}
			if next.CoveredSince.IsZero() || since.Before(next.CoveredSince) {
				next.CoveredSince = since
			}
			next.HitBound = true
		}
		for _, k := range keys[MaxPulls:] {
			delete(rows, k)
		}
	}

	fetchedAt := time.Now()
	kept := ReviewStatsData{
		Repo:     repo,
		Viewer:   viewer,
		Progress: next,
		Fetched:  fetchedAt,
		Rows:     rows,
	}
	if fetchErr != nil && len(updated) == 0 {
		kept.Fetched = cached.Fetched
	}

	redacted, raw, err := marshalRedactedReviewStats(kept, redact)
	if err != nil {
		return ReviewStatsData{}, errors.New("invalid review stats data")
	}
	if statsPath != "" {
		cache.WriteFile(statsPath, raw)
	}
	redacted.Viewer = viewer

	if next.Resume != "" || lowQuota {
		return redacted, &PartialReviewStats{
			Read:     len(redacted.Rows),
			LowQuota: lowQuota,
			Err:      fetchErr,
		}
	}
	return redacted, fetchErr
}

func redactReviewStats(d ReviewStatsData, redact func(string) string) (ReviewStatsData, error) {
	if redact == nil {
		return d, nil
	}
	out, _, err := marshalRedactedReviewStats(d, redact)
	return out, err
}

func marshalRedactedReviewStats(d ReviewStatsData, redact func(string) string) (ReviewStatsData, []byte, error) {
	raw, err := json.Marshal(d)
	if err != nil {
		return ReviewStatsData{}, nil, err
	}
	if redact != nil {
		raw = []byte(redact(string(raw)))
	}
	var out ReviewStatsData
	if err := json.Unmarshal(raw, &out); err != nil {
		return ReviewStatsData{}, nil, err
	}
	return out, raw, nil
}
