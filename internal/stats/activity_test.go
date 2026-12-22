package stats

import (
	"math"
	"slices"
	"testing"
	"time"
)

// Catches regressions in Activity bucket aggregation, email-based author
// grouping, viewer "me" flagging, and the D48 rule that authors sort strictly
// by commit count (never by lines added or removed).
func TestComputeActivityBucketsAuthorsAndSort(t *testing.T) {
	now := time.Date(2026, 12, 21, 15, 0, 0, 0, time.UTC)
	w, err := NewWindow(now, 4*7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	day := 24 * time.Hour

	panel := ComputeActivity([]RepoActivityInput{{
		Name:        "acme/app",
		Branch:      "main",
		ViewerEmail: "BOB@example.com",
		Status:      StatusOK,
		Commits: []ActivityCommit{
			// Outside window (too old): must be ignored.
			{AuthorTime: w.Since.Add(-time.Second), AuthorName: "Old", AuthorEmail: "old@example.com", Added: 999, Removed: 999},
			// Bucket 3 (most recent week): bob (2 commits, small lines), alice (1 commit, huge lines).
			{AuthorTime: now.Add(-1 * day), AuthorName: "Bob", AuthorEmail: "bob@example.com", Added: 10, Removed: 2},
			{AuthorTime: now.Add(-2 * day), AuthorName: "Bob Smith", AuthorEmail: "Bob@Example.com", Added: 5, Removed: 1},
			{AuthorTime: now.Add(-3 * day), AuthorName: "Alice", AuthorEmail: "alice@example.com", Added: 50000, Removed: 20000},
			// Bucket 0 (oldest week): carol (1 commit, fewer lines than alice).
			{AuthorTime: w.Since.Add(time.Hour), AuthorName: "Carol", AuthorEmail: "carol@example.com", Added: 100, Removed: 50},
		},
	}}, w)

	if panel.Status != StatusOK || len(panel.Repos) != 1 {
		t.Fatalf("panel = %+v", panel)
	}
	repo := panel.Repos[0]
	if repo.Name != "acme/app" || repo.Branch != "main" {
		t.Errorf("repo identity = %q / %q", repo.Name, repo.Branch)
	}
	if !slices.Equal(repo.Commits, []int{1, 0, 0, 3}) {
		t.Errorf("commits = %v, want [1 0 0 3]", repo.Commits)
	}
	if !slices.Equal(repo.Added, []int{100, 0, 0, 50015}) {
		t.Errorf("added = %v, want [100 0 0 50015]", repo.Added)
	}
	if !slices.Equal(repo.Removed, []int{50, 0, 0, 20003}) {
		t.Errorf("removed = %v, want [50 0 0 20003]", repo.Removed)
	}
	if len(repo.Authors) != 3 {
		t.Fatalf("authors = %+v, want 3", repo.Authors)
	}
	// Bob has 2 commits (15 added) -> MUST sort first ahead of Alice (1 commit, 50,000 added).
	// Alice and Carol tie at 1 commit -> tie-break by name ascending (Alice, Carol), never lines.
	if repo.Authors[0].Name != "Bob" || !repo.Authors[0].Me || repo.Authors[0].Commits != 2 || repo.Authors[0].Added != 15 || repo.Authors[0].Removed != 3 {
		t.Errorf("authors[0] = %+v, want Bob me commits=2 +15 -3", repo.Authors[0])
	}
	if repo.Authors[1].Name != "Alice" || repo.Authors[1].Me || repo.Authors[1].Commits != 1 || repo.Authors[1].Added != 50000 {
		t.Errorf("authors[1] = %+v, want Alice commits=1 +50000", repo.Authors[1])
	}
	if repo.Authors[2].Name != "Carol" || repo.Authors[2].Me || repo.Authors[2].Commits != 1 || repo.Authors[2].Added != 100 {
		t.Errorf("authors[2] = %+v, want Carol commits=1 +100", repo.Authors[2])
	}
}

// Catches status aggregation across workspace repositories (unavailable when
// none have Git, partial when a repo is partial or another has no Git).
func TestComputeActivityStatuses(t *testing.T) {
	now := time.Date(2026, 12, 21, 15, 0, 0, 0, time.UTC)
	w, err := NewWindow(now, 7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	none := ComputeActivity(nil, w)
	if none.Status != StatusUnavailable || none.Reason == "" {
		t.Errorf("empty = %+v, want unavailable", none)
	}

	allUnavail := ComputeActivity([]RepoActivityInput{
		{Name: "a", Status: StatusUnavailable, Reason: "no git repository"},
	}, w)
	if allUnavail.Status != StatusUnavailable || allUnavail.Reason != "no git repository" {
		t.Errorf("allUnavail = %+v", allUnavail)
	}

	mixed := ComputeActivity([]RepoActivityInput{
		{Name: "a", Branch: "main", Status: StatusOK},
		{Name: "b", Status: StatusUnavailable, Reason: "no git repository"},
	}, w)
	if mixed.Status != StatusPartial || mixed.Reason != "no git repository" || len(mixed.Repos) != 1 {
		t.Errorf("mixed = %+v, want partial with 1 repo", mixed)
	}

	stale := ComputeActivity([]RepoActivityInput{
		{Name: "a", Branch: "main", Status: StatusPartial, Reason: "exceeded 20,000 commits"},
		{Name: "b", Branch: "main", Status: StatusStale, Reason: "git failed"},
	}, w)
	if stale.Status != StatusStale || stale.Reason != "git failed" || len(stale.Repos) != 2 {
		t.Errorf("stale = %+v, want stale with 2 repos", stale)
	}
}

// Catches activeDays counting UTC days instead of w.Since.Location() local days,
// share miscalculation, or sorting by activeDays/lines instead of commits desc.
func TestActivityAuthorDays(t *testing.T) {
	loc := time.FixedZone("MST", -7*3600)
	now := time.Date(2026, 12, 21, 15, 0, 0, 0, loc)
	w, err := NewWindow(now, 14*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	panel := ComputeActivity([]RepoActivityInput{{
		Name:   "acme/app",
		Branch: "main",
		Status: StatusOK,
		Commits: []ActivityCommit{
			// Bob: 3 commits, all on the SAME local day (2026-12-20 MST), even though the
			// last one is 2026-12-21T05:30Z (different UTC day). Must count as 1 local day.
			{AuthorTime: time.Date(2026, 12, 20, 9, 0, 0, 0, loc).UTC(), AuthorName: "Bob", AuthorEmail: "bob@example.com", Added: 5, Removed: 1},
			{AuthorTime: time.Date(2026, 12, 20, 14, 0, 0, 0, loc).UTC(), AuthorName: "Bob", AuthorEmail: "bob@example.com", Added: 5, Removed: 1},
			{AuthorTime: time.Date(2026, 12, 20, 22, 30, 0, 0, loc).UTC(), AuthorName: "Bob", AuthorEmail: "bob@example.com", Added: 5, Removed: 1},
			// Alice: 2 commits on two DIFFERENT local days (2026-12-19 23:30 MST and
			// 2026-12-20 00:30 MST), which are both 2026-12-20 in UTC! Must count as 2 local days.
			{AuthorTime: time.Date(2026, 12, 19, 23, 30, 0, 0, loc).UTC(), AuthorName: "Alice", AuthorEmail: "alice@example.com", Added: 1000, Removed: 500},
			{AuthorTime: time.Date(2026, 12, 20, 0, 30, 0, 0, loc).UTC(), AuthorName: "Alice", AuthorEmail: "alice@example.com", Added: 1000, Removed: 500},
		},
	}}, w)

	if panel.Status != StatusOK || len(panel.Repos) != 1 {
		t.Fatalf("panel = %+v", panel)
	}
	authors := panel.Repos[0].Authors
	if len(authors) != 2 {
		t.Fatalf("authors = %+v, want 2", authors)
	}
	// Bob (3 commits, 1 active day, share 0.6) MUST sort before Alice (2 commits, 2 active days, share 0.4).
	if authors[0].Name != "Bob" || authors[0].Commits != 3 || authors[0].ActiveDays != 1 || math.Abs(authors[0].Share-0.6) > 1e-9 {
		t.Errorf("authors[0] = %+v, want Bob commits=3 activeDays=1 share=0.6", authors[0])
	}
	if authors[1].Name != "Alice" || authors[1].Commits != 2 || authors[1].ActiveDays != 2 || math.Abs(authors[1].Share-0.4) > 1e-9 {
		t.Errorf("authors[1] = %+v, want Alice commits=2 activeDays=2 share=0.4", authors[1])
	}
}

// Catches depth <= 2 area key derivation, git --numstat rename normalization,
// distinct-commit counting per area, binary file inclusion, and top-6 cap/sort.
func TestActivityAreas(t *testing.T) {
	now := time.Date(2026, 12, 21, 15, 0, 0, 0, time.UTC)
	w, err := NewWindow(now, 7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	at := now.Add(-2 * time.Hour)

	panel := ComputeActivity([]RepoActivityInput{{
		Name:   "acme/app",
		Branch: "main",
		Status: StatusOK,
		Commits: []ActivityCommit{
			// Commit 1 touches 3 files in internal/tui (depth 2 and depth 3+) -> 1 commit for internal/tui,
			// plus a brace rename into internal/stats and a root file rename.
			{
				AuthorTime: at, AuthorName: "Bob", AuthorEmail: "bob@example.com",
				Files: []ActivityFile{
					{Path: "internal/tui/stats.go", Added: 10, Removed: 2},
					{Path: "internal/tui/sub/deep.go", Added: 5, Removed: 1},
					{Path: "internal/{old => stats}/activity.go", Added: 20, Removed: 3},
					{Path: "old.md => README.md", Added: 4, Removed: 0},
				},
			},
			// Commit 2 touches internal/tui again (via binary file) and docs via empty-source brace rename.
			{
				AuthorTime: at, AuthorName: "Bob", AuthorEmail: "bob@example.com",
				Files: []ActivityFile{
					{Path: "internal/tui/icon.png", Added: 0, Removed: 0},
					{Path: "{ => docs}/stats.md", Added: 30, Removed: 5},
				},
			},
			// Commit 3 touches internal/tui a 3rd time and collapses empty-dest brace rename to depth-1 "internal".
			{
				AuthorTime: at, AuthorName: "Alice", AuthorEmail: "alice@example.com",
				Files: []ActivityFile{
					{Path: "internal/tui/model.go", Added: 8, Removed: 0},
					{Path: "internal/{sub => }/root.go", Added: 12, Removed: 4},
				},
			},
			// Commit 4 touches 5 more distinct areas (total 9 areas) so top-6 cap and tie-break by path asc are exercised.
			{
				AuthorTime: at, AuthorName: "Alice", AuthorEmail: "alice@example.com",
				Files: []ActivityFile{
					{Path: "cmd/bl/main.go", Added: 1, Removed: 0},
					{Path: "internal/cli/text.go", Added: 2, Removed: 0},
					{Path: "internal/engine/stats.go", Added: 3, Removed: 0},
					{Path: "scripts/check.py", Added: 4, Removed: 0},
					{Path: "web/app/index.ts", Added: 5, Removed: 0},
				},
			},
			// Commit 5 bumps docs to 2 commits and "." to 2 commits.
			{
				AuthorTime: at, AuthorName: "Alice", AuthorEmail: "alice@example.com",
				Files: []ActivityFile{
					{Path: "docs/cli.md", Added: 7, Removed: 1},
					{Path: "{old => }/go.mod", Added: 2, Removed: 1},
				},
			},
		},
	}}, w)

	if panel.Status != StatusOK || len(panel.Repos) != 1 {
		t.Fatalf("panel = %+v", panel)
	}
	areas := panel.Repos[0].Areas
	if len(areas) != 6 {
		t.Fatalf("len(areas) = %d, want top 6: %+v", len(areas), areas)
	}
	want := []AreaStats{
		{Path: "internal/tui", Commits: 3, Added: 23, Removed: 3},
		{Path: ".", Commits: 2, Added: 6, Removed: 1},
		{Path: "docs", Commits: 2, Added: 37, Removed: 6},
		{Path: "cmd/bl", Commits: 1, Added: 1, Removed: 0},
		{Path: "internal", Commits: 1, Added: 12, Removed: 4},
		{Path: "internal/cli", Commits: 1, Added: 2, Removed: 0},
	}
	if !slices.Equal(areas, want) {
		t.Fatalf("areas =\n%+v\nwant:\n%+v", areas, want)
	}
}

// Catches stats.activity.exclude glob matching (including ** wildcards) failing
// to zero added/removed across repo buckets, authors, and areas or dropping commits.
func TestActivityExclude(t *testing.T) {
	now := time.Date(2026, 12, 21, 15, 0, 0, 0, time.UTC)
	w, err := NewWindow(now, 7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	at := now.Add(-2 * time.Hour)

	panel := ComputeActivity([]RepoActivityInput{{
		Name:    "acme/app",
		Branch:  "main",
		Status:  StatusOK,
		Exclude: []string{"go.sum", "**/package-lock.json", "vendor/**", "*.pb.go", "gen/**/out.txt"},
		Commits: []ActivityCommit{
			// Commit 1: only excluded files -> still counts as 1 commit and 1 active day, but +0 -0 lines.
			{
				AuthorTime: at, AuthorName: "Bob", AuthorEmail: "bob@example.com",
				Files: []ActivityFile{
					{Path: "go.sum", Added: 500, Removed: 200},
					{Path: "package-lock.json", Added: 1000, Removed: 500},
					{Path: "web/app/package-lock.json", Added: 2000, Removed: 1000},
					{Path: "vendor/pkg/dep.go", Added: 300, Removed: 100},
					{Path: "api/v1/service.pb.go", Added: 400, Removed: 50},
					{Path: "gen/out.txt", Added: 10, Removed: 5},
					{Path: "gen/a/b/out.txt", Added: 20, Removed: 10},
				},
			},
			// Commit 2: mix of excluded and non-excluded files.
			{
				AuthorTime: at.Add(-24 * time.Hour), AuthorName: "Bob", AuthorEmail: "bob@example.com",
				Files: []ActivityFile{
					{Path: "internal/stats/activity.go", Added: 42, Removed: 7},
					{Path: "internal/stats/generated.pb.go", Added: 999, Removed: 888},
					{Path: "src/vendor/keep.go", Added: 11, Removed: 2}, // vendor/** is root-anchored
				},
			},
		},
	}}, w)

	if panel.Status != StatusOK || len(panel.Repos) != 1 {
		t.Fatalf("panel = %+v", panel)
	}
	repo := panel.Repos[0]
	totalCommits, totalAdded, totalRemoved := 0, 0, 0
	for i := range repo.Commits {
		totalCommits += repo.Commits[i]
		totalAdded += repo.Added[i]
		totalRemoved += repo.Removed[i]
	}
	if totalCommits != 2 || totalAdded != 53 || totalRemoved != 9 {
		t.Errorf("repo totals = commits:%d +%d -%d, want commits:2 +53 -9", totalCommits, totalAdded, totalRemoved)
	}
	if len(repo.Authors) != 1 {
		t.Fatalf("authors = %+v", repo.Authors)
	}
	bob := repo.Authors[0]
	if bob.Commits != 2 || bob.ActiveDays != 2 || bob.Added != 53 || bob.Removed != 9 {
		t.Errorf("bob = %+v, want commits=2 activeDays=2 +53 -9", bob)
	}
	areaByPath := map[string]AreaStats{}
	for _, a := range repo.Areas {
		areaByPath[a.Path] = a
	}
	if a, ok := areaByPath["internal/stats"]; !ok || a.Commits != 1 || a.Added != 42 || a.Removed != 7 {
		t.Errorf("internal/stats area = %+v (ok=%v), want commits=1 +42 -7", a, ok)
	}
	if a, ok := areaByPath["."]; !ok || a.Commits != 1 || a.Added != 0 || a.Removed != 0 {
		t.Errorf("root area = %+v (ok=%v), want commits=1 +0 -0", a, ok)
	}
}
