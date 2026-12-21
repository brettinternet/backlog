package stats

import (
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
