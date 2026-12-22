package stats

import (
	"cmp"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

const maxActivityAreas = 6

// ActivityFile is one touched file path and its line counts from git log --numstat.
// Binary files carry Added: 0, Removed: 0 so area commit counts stay accurate.
type ActivityFile struct {
	Path    string
	Added   int
	Removed int
}

// ActivityCommit is one non-merge commit on a repository's default branch.
type ActivityCommit struct {
	AuthorTime  time.Time
	AuthorName  string
	AuthorEmail string
	Added       int
	Removed     int
	Files       []ActivityFile
}

// RepoActivityInput is one repository's raw commits for Activity aggregation.
type RepoActivityInput struct {
	Name         string
	Branch       string
	ViewerEmail  string
	Status       string
	Reason       string
	Commits      []ActivityCommit
	Exclude      []string
	CoveredSince time.Time
}

// NormalizeNumstatPath normalizes a git --numstat file path to its
// slash-normalized destination path, resolving rename notation
// ("old => new" and "prefix/{old => new}/suffix").
func NormalizeNumstatPath(raw string) string {
	p := raw
	if len(p) >= 2 && p[0] == '"' && p[len(p)-1] == '"' {
		if unq, err := strconv.Unquote(p); err == nil {
			p = unq
		}
	}
	if open := strings.IndexByte(p, '{'); open >= 0 {
		if relClose := strings.IndexByte(p[open:], '}'); relClose > 0 {
			inner := p[open+1 : open+relClose]
			if _, after, ok := strings.Cut(inner, " => "); ok {
				p = p[:open] + after + p[open+relClose+1:]
			}
		}
	} else if _, after, ok := strings.Cut(p, " => "); ok {
		p = after
	}
	p = strings.ReplaceAll(p, "\\", "/")
	for strings.Contains(p, "//") {
		p = strings.ReplaceAll(p, "//", "/")
	}
	for strings.HasPrefix(p, "./") {
		p = p[2:]
	}
	p = strings.TrimPrefix(p, "/")
	p = strings.TrimSuffix(p, "/")
	return p
}

func areaKey(normPath string) string {
	if normPath == "" {
		return ""
	}
	i := strings.IndexByte(normPath, '/')
	if i < 0 {
		return "."
	}
	rest := normPath[i+1:]
	j := strings.IndexByte(rest, '/')
	if j < 0 {
		return normPath[:i]
	}
	return normPath[:i+1+j]
}

type excludePattern struct {
	anchored bool
	base     string
	segs     []string
}

func compileExcludePatterns(patterns []string) []excludePattern {
	if len(patterns) == 0 {
		return nil
	}
	out := make([]excludePattern, 0, len(patterns))
	for _, raw := range patterns {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		p = strings.ReplaceAll(p, "\\", "/")
		anchored := strings.ContainsRune(p, '/')
		for strings.HasPrefix(p, "./") {
			p = p[2:]
		}
		p = strings.TrimPrefix(p, "/")
		p = strings.TrimSuffix(p, "/")
		if p == "" {
			continue
		}
		if anchored {
			out = append(out, excludePattern{
				anchored: true,
				segs:     strings.Split(p, "/"),
			})
		} else {
			out = append(out, excludePattern{
				anchored: false,
				base:     p,
			})
		}
	}
	return out
}

func matchExclude(normPath string, patterns []excludePattern) bool {
	if len(patterns) == 0 || normPath == "" {
		return false
	}
	base := normPath
	if idx := strings.LastIndexByte(normPath, '/'); idx >= 0 {
		base = normPath[idx+1:]
	}
	var pathSegs []string
	for _, pat := range patterns {
		if !pat.anchored {
			if ok, err := path.Match(pat.base, base); err == nil && ok {
				return true
			}
			continue
		}
		if pathSegs == nil {
			pathSegs = strings.Split(normPath, "/")
		}
		if matchSegments(pat.segs, pathSegs) {
			return true
		}
	}
	return false
}

// matchSegments matches glob segments pat against path segments segs, where "**"
// matches zero or more whole segments and other segments use path.Match.
func matchSegments(pat, segs []string) bool {
	pn, sn := len(pat), len(segs)
	// dp[j] reports whether pat[i:] matches segs[j:].
	next := make([]bool, sn+1)
	cur := make([]bool, sn+1)
	next[sn] = true
	for i := pn - 1; i >= 0; i-- {
		clear(cur)
		if pat[i] == "**" {
			cur[sn] = next[sn]
			for j := sn - 1; j >= 0; j-- {
				cur[j] = next[j] || cur[j+1]
			}
		} else {
			for j := sn - 1; j >= 0; j-- {
				if next[j+1] {
					if ok, err := path.Match(pat[i], segs[j]); err == nil && ok {
						cur[j] = true
					}
				}
			}
		}
		next, cur = cur, next
	}
	return next[0]
}

// ComputeActivity aggregates commits, line counts, active days, commit share,
// and top codebase areas per bucket, per author, and per area for each
// repository in inputs (docs/stats.md "Activity", design.md D48).
// Authors and areas are sorted strictly by commit count descending; line counts
// are never used as a sort key.
func ComputeActivity(inputs []RepoActivityInput, w Window) ActivityPanel {
	if len(inputs) == 0 {
		return UnavailableActivity("no git repository")
	}

	loc := w.Since.Location()
	if loc == nil {
		loc = time.UTC
	}
	n := len(w.Bounds)
	span := w.BucketSpanDays()
	totalDays := n * span
	prev := w.Previous()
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
		var daily []int
		if totalDays > 0 {
			daily = make([]int, totalDays)
		}
		excludes := compileExcludePatterns(in.Exclude)
		prevCovered := len(prev.Bounds) > 0 &&
			in.Status != StatusPartial &&
			in.Status != StatusStale &&
			in.Status != StatusUnavailable &&
			(in.CoveredSince.IsZero() || !prev.Since.Before(in.CoveredSince))
		prevCommits := 0

		type authorAcc struct {
			key      string
			name     string
			me       bool
			commits  int
			days     map[int]struct{}
			added    int
			removed  int
			byBucket []int
		}
		type areaAcc struct {
			path    string
			commits int
			added   int
			removed int
		}

		byAuthor := map[string]*authorAcc{}
		byArea := map[string]*areaAcc{}
		touchedAreas := map[string]struct{}{}
		viewer := strings.ToLower(strings.TrimSpace(in.ViewerEmail))
		totalCommits := 0

		for _, c := range in.Commits {
			idx := w.BucketIndex(c.AuthorTime)
			if idx < 0 {
				if prevCovered && prev.BucketIndex(c.AuthorTime) >= 0 {
					prevCommits++
				}
				continue
			}

			localTime := c.AuthorTime.In(loc)
			y, m, d := localTime.Date()
			if len(daily) > 0 {
				cMidnight := time.Date(y, m, d, 0, 0, 0, 0, loc)
				dayOff := int(math.Round(cMidnight.Sub(w.Bounds[idx].Start).Hours() / 24))
				if dayOff < 0 {
					dayOff = 0
				} else if dayOff >= span {
					dayOff = span - 1
				}
				dayIdx := idx*span + dayOff
				if dayIdx >= 0 && dayIdx < len(daily) {
					daily[dayIdx]++
				}
			}

			var commitAdded, commitRemoved int
			if len(c.Files) > 0 {
				clear(touchedAreas)
				for _, f := range c.Files {
					norm := NormalizeNumstatPath(f.Path)
					area := areaKey(norm)
					a, r := f.Added, f.Removed
					if matchExclude(norm, excludes) {
						a, r = 0, 0
					}
					commitAdded += a
					commitRemoved += r
					if area != "" {
						aa := byArea[area]
						if aa == nil {
							aa = &areaAcc{path: area}
							byArea[area] = aa
						}
						if _, seen := touchedAreas[area]; !seen {
							touchedAreas[area] = struct{}{}
							aa.commits++
						}
						aa.added += a
						aa.removed += r
					}
				}
			} else {
				commitAdded = c.Added
				commitRemoved = c.Removed
			}

			totalCommits++
			commits[idx]++
			added[idx] += commitAdded
			removed[idx] += commitRemoved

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
					key:      key,
					name:     display,
					me:       viewer != "" && email != "" && email == viewer,
					days:     map[int]struct{}{},
					byBucket: make([]int, n),
				}
				byAuthor[key] = acc
			} else if acc.name == "" && name != "" {
				acc.name = name
			}
			acc.days[y*10000+int(m)*100+d] = struct{}{}
			acc.commits++
			acc.added += commitAdded
			acc.removed += commitRemoved
			acc.byBucket[idx]++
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
			var share float64
			if totalCommits > 0 {
				share = float64(acc.commits) / float64(totalCommits)
			}
			authors[i] = CommitStats{
				Name:       acc.name,
				Me:         acc.me,
				Commits:    acc.commits,
				ActiveDays: len(acc.days),
				Share:      share,
				Added:      acc.added,
				Removed:    acc.removed,
				ByBucket:   acc.byBucket,
			}
		}

		areaList := make([]*areaAcc, 0, len(byArea))
		for _, aa := range byArea {
			areaList = append(areaList, aa)
		}
		// Sort areas by commits descending, then path ascending; keep top 6.
		slices.SortFunc(areaList, func(a, b *areaAcc) int {
			if c := cmp.Compare(b.commits, a.commits); c != 0 {
				return c
			}
			return strings.Compare(a.path, b.path)
		})
		if len(areaList) > maxActivityAreas {
			areaList = areaList[:maxActivityAreas]
		}
		var areas []AreaStats
		if len(areaList) > 0 {
			areas = make([]AreaStats, len(areaList))
			for i, aa := range areaList {
				areas[i] = AreaStats{
					Path:    aa.path,
					Commits: aa.commits,
					Added:   aa.added,
					Removed: aa.removed,
				}
			}
		}

		var prevStats *ActivityPrevious
		if prevCovered {
			prevStats = &ActivityPrevious{Commits: prevCommits}
		}

		repos = append(repos, RepoStats{
			Name:     in.Name,
			Branch:   in.Branch,
			Commits:  commits,
			Added:    added,
			Removed:  removed,
			Daily:    daily,
			Authors:  authors,
			Areas:    areas,
			Previous: prevStats,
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
