package stats

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

// ActivityCommit is one non-merge commit on a repository's default branch.
type ActivityCommit struct {
	AuthorTime  time.Time
	AuthorName  string
	AuthorEmail string
	Added       int
	Removed     int
}

// RepoActivityInput is one repository's raw commits for Activity aggregation.
type RepoActivityInput struct {
	Name        string
	Branch      string
	ViewerEmail string
	Status      string
	Reason      string
	Commits     []ActivityCommit
}

// ComputeActivity aggregates commits and line counts per bucket and per author
// for each repository in inputs (docs/stats.md "Activity", design.md D48).
// Authors are sorted strictly by commit count descending; line counts are never
// used as a sort key.
func ComputeActivity(inputs []RepoActivityInput, w Window) ActivityPanel {
	if len(inputs) == 0 {
		return UnavailableActivity("no git repository")
	}

	n := len(w.Bounds)
	repos := make([]RepoStats, 0, len(inputs))
	panelStatus := StatusOK
	panelReason := ""
	firstUnavailableReason := ""
	sawUnavailable := false

	for _, in := range inputs {
		if in.Status == StatusUnavailable {
			sawUnavailable = true
			if firstUnavailableReason == "" {
				firstUnavailableReason = in.Reason
			}
			continue
		}

		commits := make([]int, n)
		added := make([]int, n)
		removed := make([]int, n)

		type authorAcc struct {
			key     string
			name    string
			me      bool
			commits int
			added   int
			removed int
		}
		byAuthor := map[string]*authorAcc{}
		viewer := strings.ToLower(strings.TrimSpace(in.ViewerEmail))

		for _, c := range in.Commits {
			idx := w.BucketIndex(c.AuthorTime)
			if idx < 0 {
				continue
			}
			commits[idx]++
			added[idx] += c.Added
			removed[idx] += c.Removed

			email := strings.ToLower(strings.TrimSpace(c.AuthorEmail))
			name := strings.TrimSpace(c.AuthorName)
			key := email
			if key == "" {
				key = strings.ToLower(name)
			}
			acc := byAuthor[key]
			if acc == nil {
				display := name
				if display == "" {
					display = strings.TrimSpace(c.AuthorEmail)
				}
				acc = &authorAcc{
					key:  key,
					name: display,
					me:   viewer != "" && email != "" && email == viewer,
				}
				byAuthor[key] = acc
			} else if acc.name == "" && name != "" {
				acc.name = name
			}
			acc.commits++
			acc.added += c.Added
			acc.removed += c.Removed
		}

		accs := make([]*authorAcc, 0, len(byAuthor))
		for _, acc := range byAuthor {
			accs = append(accs, acc)
		}
		// Sort by commits descending, then name ascending; never sort by lines (D48).
		slices.SortFunc(accs, func(a, b *authorAcc) int {
			if c := cmp.Compare(b.commits, a.commits); c != 0 {
				return c
			}
			if c := strings.Compare(strings.ToLower(a.name), strings.ToLower(b.name)); c != 0 {
				return c
			}
			if c := strings.Compare(a.name, b.name); c != 0 {
				return c
			}
			return strings.Compare(a.key, b.key)
		})

		authors := make([]CommitStats, len(accs))
		for i, acc := range accs {
			authors[i] = CommitStats{
				Name:    acc.name,
				Me:      acc.me,
				Commits: acc.commits,
				Added:   acc.added,
				Removed: acc.removed,
			}
		}

		repos = append(repos, RepoStats{
			Name:    in.Name,
			Branch:  in.Branch,
			Commits: commits,
			Added:   added,
			Removed: removed,
			Authors: authors,
		})

		switch in.Status {
		case StatusStale:
			if panelStatus != StatusStale {
				panelStatus = StatusStale
				panelReason = in.Reason
			}
		case StatusPartial:
			if panelStatus == StatusOK {
				panelStatus = StatusPartial
				panelReason = in.Reason
			}
		}
	}

	if len(repos) == 0 {
		if firstUnavailableReason == "" {
			firstUnavailableReason = "no git repository"
		}
		return UnavailableActivity(firstUnavailableReason)
	}
	if sawUnavailable && panelStatus == StatusOK {
		panelStatus = StatusPartial
		panelReason = firstUnavailableReason
	}

	return ActivityPanel{
		Status: panelStatus,
		Reason: panelReason,
		Repos:  repos,
	}
}
