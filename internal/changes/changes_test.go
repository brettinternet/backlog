package changes

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/testkit"
)

// Catches packed refs or linked worktrees read wrongly from .git, git status
// or a working tree diff running a filter that repository config names, a
// change's files counted from the default branch's tip instead of its merge
// base or missing uncommitted, renamed, or binary files, a merge that leaves
// the worktree and landed commits as separate changes, and a change lost once
// its branch is deleted.
func TestWorktreeToLanded(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	testkit.Isolate(t)
	repo := t.TempDir()
	worktree := filepath.Join(t.TempDir(), "wt")
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=Tester", "-c", "user.email=t@example.com", "-c", "commit.gpgSign=false"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	write := func(dir, name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git(repo, "init", "-q", "-b", "main")
	write(repo, "old", "1\n2\n3\n4\n5\n")
	git(repo, "add", ".")
	git(repo, "commit", "-q", "-m", "start")
	git(repo, "worktree", "add", "-q", "-b", "bl-12-fix", worktree)
	for name, text := range map[string]string{"a": "a\n", ".gitattributes": "a filter=x\n", "bin": "\x00\x01"} {
		write(worktree, name, text)
	}
	git(worktree, "mv", "old", "new")
	git(worktree, "add", ".")
	git(worktree, "commit", "-q", "-m", "fix")
	write(repo, "main-only", "m\n")
	git(repo, "add", ".")
	git(repo, "commit", "-q", "-m", "elsewhere")
	write(worktree, "a", "a\nb\n")
	write(worktree, "untracked", "x\ny")
	git(repo, "pack-refs", "--all")
	d, err := project.Discover(repo)
	if err != nil {
		t.Fatal(err)
	}
	o := Options{Discovery: d, CacheDir: t.TempDir(), Git: true}
	items := []Item{{Ref: model.Ref{Source: "tasks", ID: "BL-12"}}}
	load := func(previous Data) (Data, Change) {
		t.Helper()
		data := LoadLocal(context.Background(), o, previous)
		if len(data.Statuses) != 1 || data.Statuses[0].State != OK {
			t.Fatalf("git status: %+v", data.Statuses)
		}
		cs := Link(items, data)[items[0].Ref]
		if len(cs) != 1 {
			t.Fatalf("want one change, got %+v", cs)
		}
		return data, cs[0]
	}
	data, c := load(Data{})
	physical, _ := filepath.EvalSymlinks(worktree)
	if got, _ := filepath.EvalSymlinks(c.Worktree); c.Stage != StageWorktree || c.State != StateOpen || c.Link != "branch" || got != physical {
		t.Fatalf("before merge: %+v", c)
	}
	// A tour's old side is the merge base, not the default branch's tip.
	if s, ok, err := ReadSides(context.Background(), c, c.Head); err != nil || !ok || s.Renamed["new"] != "old" {
		t.Fatalf("sides: %+v %v %v", s, ok, err)
	} else if _, _, err := s.File(context.Background(), "main-only", true); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old side read the default branch's tip: %v", err)
	}
	marker := filepath.Join(t.TempDir(), "ran")
	git(repo, "config", "filter.x.clean", "touch "+marker+"; cat")
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(worktree, "a"), later, later); err != nil {
		t.Fatal(err)
	}
	enriched := Enrich(context.Background(), []Change{c}, nil, false)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("git status ran the repository's filter")
	}
	if enriched[0].Dirty != nil {
		t.Fatalf("counted changes through a repository filter: %d", *enriched[0].Dirty)
	}
	if d, err := LoadDetail(context.Background(), c, nil, false); err != nil || d.Reason == "" || len(d.Files) != 4 {
		t.Fatalf("detail through a repository filter: %+v %v", d, err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the working tree diff ran the repository's filter")
	}
	git(repo, "config", "--unset", "filter.x.clean")
	if enriched = Enrich(context.Background(), []Change{c}, nil, false); enriched[0].Dirty == nil {
		t.Fatal("no dirty count without a repository filter")
	}
	detail, err := LoadDetail(context.Background(), c, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	want := []File{
		{Path: ".gitattributes", Status: FileAdded, Additions: 1},
		{Path: "a", Status: FileUncommitted, Additions: 2},
		{Path: "bin", Status: FileBinary},
		{Path: "new", From: "old", Status: FileRenamed},
		{Path: "untracked", Status: FileUncommitted, Additions: 2},
	}
	if !slices.Equal(detail.Files, want) || detail.Reason != "" || len(detail.Commits) != 1 || detail.Commits[0].Subject != "fix" || detail.Commits[0].Author != "Tester" {
		t.Fatalf("worktree detail: %+v", detail)
	}
	// Patches never run an external diff, a textconv, or a filter that
	// repository config names.
	script := filepath.Join(t.TempDir(), "run.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	git(repo, "config", "diff.external", script)
	git(repo, "config", "diff.t.textconv", script)
	write(filepath.Join(repo, ".git", "info"), "attributes", "* diff=t\n")
	git(repo, "config", "filter.x.clean", script)
	if d, err := LoadDetail(context.Background(), c, nil, true); err != nil || d.Reason == "" || !d.Patched || !strings.Contains(d.Files[0].Patch, "+a filter=x") {
		t.Fatalf("patches through a repository filter: %+v %v", d, err)
	}
	git(repo, "config", "--unset", "filter.x.clean")
	patched, err := LoadDetail(context.Background(), c, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a patch ran a command repository config names")
	}
	patches := map[string]string{}
	for _, f := range patched.Files {
		patches[f.Path] = f.Patch
	}
	if patches["a"] != "@@ -0,0 +1,2 @@\n+a\n+b\n" || patches["untracked"] != "@@ -0,0 +1,2 @@\n+x\n+y\n\\ No newline at end of file\n" || patches["bin"] != "" || patches["new"] != "" {
		t.Fatalf("worktree patches: %q", patches)
	}
	if enriched[0].Additions != 5 || enriched[0].Deletions != 0 {
		t.Fatalf("worktree size: +%d −%d", enriched[0].Additions, enriched[0].Deletions)
	}
	git(repo, "merge", "-q", "--no-ff", "-m", "Merge branch 'bl-12-fix'", "-m", "Lands the fix.", "bl-12-fix")
	data, c = load(data)
	if c.Stage != StageLanded || c.State != StateMerged || c.Worktree == "" || len(c.Commits) != 1 {
		t.Fatalf("after merge: %+v", c)
	}
	if d, err := LoadDetail(context.Background(), c, nil, false); err != nil || len(d.Files) != 4 || d.Files[3].Path != "new" || len(d.Commits) != 2 || d.Commits[1].Subject != "fix" {
		t.Fatalf("landed detail: %+v %v", d, err)
	}
	if d, err := LoadDetail(context.Background(), c, nil, true); err != nil || d.Files[1].Path != "a" || d.Files[1].Patch != "@@ -0,0 +1 @@\n+a\n" {
		t.Fatalf("landed patches: %+v %v", d, err)
	}
	// A commit shown on its own reads its body, and no other commit's.
	if d, err := LoadDetail(context.Background(), CommitChange(repo, Commit{SHA: c.Commits[0].SHA}), nil, true); err != nil || len(d.Files) != 4 || len(d.Commits) != 2 || d.Commits[0].Body != "Lands the fix." || d.Commits[1].Body != "" {
		t.Fatalf("commit patches: %+v %v", d, err)
	}
	root, err := exec.Command("git", "-C", repo, "rev-list", "--max-parents=0", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	if d, err := LoadDetail(context.Background(), CommitChange(repo, Commit{SHA: strings.TrimSpace(string(root))}), nil, true); err != nil || len(d.Files) == 0 || len(d.Commits) != 1 || d.Files[0].Patch == "" {
		t.Fatalf("root commit patches: %+v %v", d, err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a landed patch ran a command repository config names")
	}
	git(repo, "worktree", "remove", "--force", worktree)
	git(repo, "branch", "-q", "-d", "bl-12-fix")
	if _, c = load(data); c.Stage != StageLanded || c.Link != "merge" || c.Worktree != "" {
		t.Fatalf("after branch deleted: %+v", c)
	}
}

// Catches a link that reads as merged or passing when it is ambiguous, stale,
// for another commit, or another repository's pull request with the merged
// one's number, a refs URL that vanishes when bl can't resolve it, and a
// GitLab merge request in a nested group that a refs URL misses.
func TestLinkStates(t *testing.T) {
	ref := func(source, id string) model.Ref { return model.Ref{Source: source, ID: id} }
	day := func(n int) time.Time { return time.Date(2026, 1, n, 0, 0, 0, 0, time.UTC) }
	items := []Item{
		{Ref: ref("a", "BL-12")}, {Ref: ref("a", "BL-7")}, {Ref: ref("a", "BL-9")}, {Ref: ref("b", "BL-9")},
		{Ref: ref("a", "BL-30"), Refs: []string{"https://github.com/acme/app/pull/99"}},
		{Ref: ref("a", "BL-31"), NodeID: "I_31"}, {Ref: ref("a", "BL-20")},
		{Ref: ref("a", "BL-40"), Refs: []string{"https://gitlab.com/grp/sub/app/-/merge_requests/7"}},
	}
	merge := Commit{SHA: "c1", Subject: "Merge pull request #52 from acme/bl-12-y", Time: day(5)}
	merge.Branch, merge.PR = MergedBranch(merge.Subject)
	if merge.Branch != "bl-12-y" || merge.PR != 52 {
		t.Fatalf("merge subject: %q %d", merge.Branch, merge.PR)
	}
	for subject, want := range map[string]string{"Merge branch 'bl-7-a' into main": "bl-7-a", "Merge remote-tracking branch 'origin/feat/bl-7-b'": "feat/bl-7-b", "Revert \"Merge branch 'x'\"": ""} {
		if got, _ := MergedBranch(subject); got != want {
			t.Fatalf("%s: %q", subject, got)
		}
	}
	d := Data{
		Default: "main", DefaultRef: "refs/heads/main", Repo: "acme/app",
		Branches: []Branch{{Name: "feat/bl-12-x", Local: "bbb", Remote: "aaa", RemoteRef: "refs/remotes/origin/feat/bl-12-x"}},
		PullRequests: []PullRequest{
			{Repo: "acme/app", Number: 45, URL: "https://github.com/acme/app/pull/45", State: StateOpen, Head: "feat/bl-12-x", HeadSHA: "aaa", Checks: ChecksPassing, Created: day(1), Updated: day(1)},
			{Repo: "acme/app", Number: 46, URL: "https://github.com/acme/app/pull/46", State: StateOpen, Draft: true, Head: "x", Title: "Fix BL-7 crash", Created: day(2), Updated: day(2)},
			{Repo: "acme/app", Number: 47, URL: "https://github.com/acme/app/pull/47", State: StateOpen, Head: "y", Body: "Fixes BL-9", Checks: ChecksFailing, Created: day(1), Updated: day(1)},
			{Repo: "acme/app", Number: 48, URL: "https://github.com/acme/app/pull/48", State: StateMerged, Head: "bl-7-old", Checks: ChecksPassing, Stale: "github refresh failed: boom", Created: day(1), Updated: day(1)},
			{Repo: "acme/app", Number: 50, URL: "https://github.com/acme/app/pull/50", State: StateOpen, Head: "z", Closes: []string{"I_31"}, Created: day(1), Updated: day(1)},
			{Repo: "acme/lib", Number: 52, URL: "https://github.com/acme/lib/pull/52", State: StateOpen, Head: "x", Title: "BL-20 new API", Created: day(1), Updated: day(1)},
			{Repo: "grp/sub/app", Number: 7, URL: "https://gitlab.com/grp/sub/app/-/merge_requests/7", State: StateOpen, Head: "w", Created: day(1), Updated: day(1)},
		},
		Landed: []Commit{merge},
	}
	got := map[model.Ref][]string{}
	for r, cs := range Link(items, d) {
		for _, c := range cs {
			got[r] = append(got[r], strings.Join([]string{Label(c), c.Stage, c.State, c.Checks, c.Link}, " "))
		}
	}
	want := map[model.Ref][]string{
		ref("a", "BL-12"): {"bl-12-y landed merged  merge", "#45 pr open stale branch"},
		ref("a", "BL-7"):  {"#46 pr draft  title", "#48 pr stale stale branch"},
		ref("a", "BL-9"):  {"#47 pr unknown  closes"},
		ref("b", "BL-9"):  {"#47 pr unknown  closes"},
		ref("a", "BL-30"): {"#99 pr unknown  ref"},
		ref("a", "BL-31"): {"#50 pr open  provider"},
		ref("a", "BL-20"): {"#52 pr open  title"},
		ref("a", "BL-40"): {"!7 pr open  ref"},
	}
	for r, w := range want {
		if !slices.Equal(got[r], w) {
			t.Errorf("%s: got %q want %q", r.ID, got[r], w)
		}
	}
	if len(got) != len(want) {
		t.Errorf("linked %d items, want %d: %v", len(got), len(want), got)
	}
}

type reviewForge struct{ review Review }

func (reviewForge) Name() string { return "fake" }
func (reviewForge) Web() string  { return "https://github.com/o/r" }
func (reviewForge) PullRequests(context.Context) ([]PullRequest, error) {
	return nil, nil
}
func (reviewForge) Verdicts(context.Context, []PullID) (map[PullID]PullVerdict, error) {
	return nil, nil
}
func (reviewForge) Pull(context.Context, int) (Detail, error) { return Detail{}, nil }
func (f reviewForge) Review(context.Context, int, string, bool) (Review, bool, error) {
	return f.review, true, nil
}
func (reviewForge) ReviewStats(context.Context, time.Time) (ReviewStatsData, error) {
	return ReviewStatsData{}, ErrReviewStatsUnsupported
}

// Catches a check run reading passing on an open pull request whose checks
// ran on another commit than the local branch head (D43).
func TestEnrichStaleChecks(t *testing.T) {
	forge := reviewForge{Review{Checks: []Check{{Name: "test", State: ChecksPassing}}}}
	c := Change{Stage: StagePR, State: StateOpen, Checks: ChecksStale, Number: 1, URL: "https://github.com/o/r/pull/1"}
	got := Enrich(context.Background(), []Change{c}, []Forge{forge}, false)[0]
	if len(got.CheckRuns) != 1 || got.CheckRuns[0].State != ChecksStale || forge.review.Checks[0].State != ChecksPassing {
		t.Fatalf("check runs %+v, kept %+v", got.CheckRuns, forge.review.Checks)
	}
}

// Catches merge: and the list glyph reading an unknown merge state, a draft, or
// stale checks as ready.
func TestListMerge(t *testing.T) {
	open := Change{Stage: StagePR, State: StateOpen, Number: 1}
	with := func(c Change, merge, checks string) Change { c.MergeState, c.Checks = merge, checks; return c }
	draft := open
	draft.State = StateDraft
	for _, tc := range []struct {
		c    Change
		want string
	}{
		{with(open, "clean", ChecksPassing), VerdictReady},
		{with(open, "has_hooks", ""), VerdictReady},
		{with(open, "dirty", ChecksPassing), VerdictConflicts},
		{with(open, "behind", ""), VerdictBehind},
		{with(open, "unstable", ChecksFailing), VerdictUnstable},
		{with(open, "blocked", ""), VerdictBlocked},
		{with(open, "unknown", ChecksPassing), ""},
		{with(open, "", ChecksPassing), ""},
		{with(open, "clean", ChecksStale), ""},
		{with(draft, "clean", ChecksPassing), ""},
	} {
		c, want := tc.c, tc.want
		if got := ListMerge(c); got != want {
			t.Errorf("%s/%s/%s = %q, want %q", c.State, c.MergeState, c.Checks, got, want)
		}
	}
}

// Catches a pull request reading Ready from a stale read or while a draft,
// UNSTABLE read as blocked, and reasons out of fix-first order.
func TestVerdict(t *testing.T) {
	open := Change{Stage: StagePR, State: StateOpen, Number: 1}
	checks := []Check{
		{Name: "lint", State: ChecksPending, Status: CheckRunning},
		{Name: "test", State: ChecksFailing, Status: CheckTimedOut},
		{Name: "docs", State: ChecksPassing, Status: CheckPassed},
	}
	threads := []Thread{{Comments: []Comment{{Author: "bo"}}}}
	for _, tc := range []struct {
		name    string
		c       Change
		r       Review
		verdict string
		kinds   []string
	}{
		{"clean", open, Review{MergeState: "clean"}, VerdictReady, []string{ReasonReady}},
		{"stale read", open, Review{MergeState: "clean", Stale: "pull request detail unavailable"}, VerdictChecking, []string{ReasonStale}},
		{"stale checks", Change{Stage: StagePR, State: StateOpen, Number: 1, Checks: ChecksStale}, Review{MergeState: "clean"}, VerdictChecking, []string{ReasonStale}},
		{"unstable", open, Review{MergeState: "unstable", Checks: checks[1:]}, VerdictUnstable, []string{ReasonFailing}},
		{"draft", Change{Stage: StagePR, State: StateDraft, Number: 1}, Review{MergeState: "clean"}, VerdictDraft, []string{}},
		{"only pending", open, Review{MergeState: "blocked", Checks: checks[:1]}, VerdictRunning, []string{ReasonPending}},
		{"protection", open, Review{MergeState: "blocked"}, VerdictBlocked, []string{ReasonProtection}},
		{"reason order", Change{Stage: StagePR, State: StateOpen, Number: 1, Review: ReviewChanges}, Review{MergeState: "dirty", Mergeable: "conflicting", Checks: checks, Threads: threads, Reviewers: []Reviewer{{Login: "bo", State: ReviewChanges}}},
			VerdictConflicts, []string{ReasonFailing, ReasonChanges, ReasonThreads, ReasonPending, ReasonConflicts}},
		{"no merge state", open, Review{Checks: checks[:1], Mergeable: "mergeable"}, VerdictRunning, []string{ReasonPending}},
		{"merged", Change{Stage: StagePR, State: StateMerged, Number: 1}, Review{MergeState: "clean"}, VerdictMerged, []string{}},
	} {
		got := Verdict(tc.c, tc.r)
		var kinds []string
		for _, reason := range got.Reasons {
			kinds = append(kinds, reason.Kind)
		}
		if got.Verdict != tc.verdict || !slices.Equal(kinds, tc.kinds) && len(kinds)+len(tc.kinds) > 0 {
			t.Errorf("%s: %s %v, want %s %v", tc.name, got.Verdict, kinds, tc.verdict, tc.kinds)
		}
	}
}

// Catches a draft lost or exposed across restarts, an edit of one line's
// comment replacing another's, an emptied draft left on disk, and a stale or
// orphaned part not reported as a conflict.
func TestDraftPersistence(t *testing.T) {
	state := t.TempDir()
	url := "https://github.com/owner/repo/pull/45"
	d, err := LoadDraft(state, url)
	if err != nil || !d.Empty() || d.URL != url {
		t.Fatalf("missing draft: %+v %v", d, err)
	}
	d = d.WithBody(" LGTM \n").
		WithComment(LineComment{Head: "aaa", Path: "a.go", Line: 2, Body: "new side"}).
		WithComment(LineComment{Head: "aaa", Path: "a.go", Old: true, Line: 2, Body: "old side"}).
		WithComment(LineComment{Head: "aaa", Path: "a.go", Line: 2, Body: "edited"}).
		WithReply(Reply{Thread: "T_1", Path: "b.go", Body: "done"})
	if err := SaveDraft(state, d); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(draftPath(state, url))
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("draft file: %v %v", info, err)
	}
	// Windows reports writable files as 0666; Unix mode bits do not apply.
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("draft permissions: %v", info.Mode())
	}
	got, err := LoadDraft(state, url)
	if err != nil || got.Body != "LGTM" || len(got.Comments) != 2 || got.Comments[1].Body != "edited" || !got.Comments[0].Old || len(got.Replies) != 1 {
		t.Fatalf("reloaded: %+v %v", got, err)
	}
	if reason := got.Conflict(Review{Head: "bbb", Threads: []Thread{{ID: "T_1"}}}); !strings.Contains(reason, "2 line comments") {
		t.Fatalf("moved head: %q", reason)
	}
	if reason := got.Conflict(Review{Head: "aaa"}); !strings.Contains(reason, "b.go") {
		t.Fatalf("gone thread: %q", reason)
	}
	got = got.WithBody("").WithReply(Reply{Thread: "T_1"})
	for _, c := range got.Comments {
		c.Body = ""
		got = got.WithComment(c)
	}
	if err := SaveDraft(state, got); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(draftPath(state, url)); !os.IsNotExist(err) {
		t.Fatalf("emptied draft kept: %v", err)
	}
}

// A tour's lines carry from its ref to a later head as a forge carries
// review comments: shifted past lines added before them, to a renamed file's
// new path, and through a merge that moves the old side; a line edited,
// deleted, or with lines added inside its range is outdated, and a ref that
// rewritten history left behind carries nothing.
func TestReadMoves(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	testkit.Isolate(t)
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=Tester", "-c", "user.email=t@example.com", "-c", "commit.gpgSign=false"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	lines := func(n int, prefix string) string {
		var b strings.Builder
		for i := range n {
			b.WriteString(prefix + strconv.Itoa(i+1) + "\n")
		}
		return b.String()
	}
	git("init", "-q", "-b", "main")
	write("a.go", lines(10, "a"))
	write("b.go", lines(8, "b"))
	write("c.go", lines(3, "c"))
	git("add", ".")
	git("commit", "-q", "-m", "start")
	git("switch", "-q", "-c", "bl-1-fix")
	write("a.go", strings.Replace(lines(10, "a"), "a3\n", "three\n", 1))
	git("commit", "-q", "-am", "ref")
	ref := git("rev-parse", "HEAD")
	git("switch", "-q", "main")
	write("c.go", "c1\ntwo\nc3\n")
	git("commit", "-q", "-am", "main moves")
	git("switch", "-q", "bl-1-fix")
	git("merge", "-q", "--no-edit", "main")
	text := strings.Replace(strings.Replace(lines(10, "a"), "a3\n", "three\n", 1), "a1\n", "a1\nx\ny\n", 1)
	write("a.go", strings.Replace(text, "a6\n", "six\n", 1))
	git("mv", "b.go", "d.go")
	write("d.go", strings.Replace(lines(8, "b"), "b5\n", "five\n", 1))
	git("add", ".")
	git("commit", "-q", "-m", "head")
	c := Change{Head: git("rev-parse", "HEAD"), dir: repo, base: "main"}
	moves, ok, err := ReadMoves(context.Background(), c, ref)
	if err != nil || !ok {
		t.Fatalf("moves: ok %v err %v", ok, err)
	}
	type at struct {
		path string
		line int
		ok   bool
	}
	for _, step := range []struct {
		path   string
		old    bool
		lo, hi int
		want   at
	}{
		{"a.go", false, 1, 1, at{"a.go", 1, true}},
		{"a.go", false, 4, 5, at{"a.go", 6, true}},
		{"a.go", false, 10, 10, at{"a.go", 12, true}},
		{"a.go", false, 6, 6, at{"a.go", 0, false}},
		{"a.go", false, 5, 7, at{"a.go", 0, false}},
		{"a.go", false, 1, 2, at{"a.go", 0, false}},
		{"b.go", false, 2, 4, at{"d.go", 2, true}},
		{"b.go", false, 5, 5, at{"d.go", 0, false}},
		{"c.go", true, 3, 3, at{"c.go", 3, true}},
		{"c.go", true, 2, 2, at{"c.go", 0, false}},
		{"b.go", true, 5, 5, at{"d.go", 5, true}},
	} {
		path, line, ok := moves.Range(step.path, step.old, step.lo, step.hi)
		if got := (at{path, line, ok}); got != step.want {
			t.Errorf("%s old %v lines %d–%d: got %+v, want %+v", step.path, step.old, step.lo, step.hi, got, step.want)
		}
	}
	if content, ok, err := moves.File(context.Background(), "a.go", false); err != nil || !ok || !strings.Contains(string(content), "a6\n") {
		t.Fatalf("a.go at ref: %q %v %v", content, ok, err)
	}
	// Rewritten history leaves the ref out of the head's ancestry.
	git("reset", "-q", "--hard", "main")
	write("a.go", "rewritten\n")
	git("commit", "-q", "-am", "rewritten")
	c.Head = git("rev-parse", "HEAD")
	if _, ok, err := ReadMoves(context.Background(), c, ref); ok || err != nil {
		t.Fatalf("rewritten history: ok %v err %v", ok, err)
	}
}

// partialForge reads partial while left is above zero, counting down, and
// records when each read began.
type partialForge struct {
	reviewForge
	mu    sync.Mutex
	left  int
	loads []time.Time
}

func (f *partialForge) PullRequests(context.Context) ([]PullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loads = append(f.loads, time.Now())
	if f.left > 0 {
		f.left--
		return nil, &PartialPulls{Read: 100 * len(f.loads)}
	}
	return nil, nil
}

// Catches a large repository's backfill, a few pages per refresh, waiting a
// minute between refreshes, and a tracker that keeps reloading forges every
// few seconds once none is partial.
func TestTrackerPartialCadence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		forge := &partialForge{left: 2}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		tracker := Track(ctx, map[string]Options{"p": {Forges: []Forge{forge}}})
		start := time.Now()
		check := func(after time.Duration, loads int, status Status) {
			t.Helper()
			time.Sleep(after - time.Since(start))
			synctest.Wait()
			forge.mu.Lock()
			defer forge.mu.Unlock()
			if len(forge.loads) != loads {
				t.Fatalf("at %v: %d loads, want %d: %v", after, len(forge.loads), loads, forge.loads)
			}
			if got := tracker.Latest().Projects["p"].Statuses; !slices.Equal(got, []Status{status}) {
				t.Fatalf("at %v: published %+v, want %+v", after, got, status)
			}
		}
		check(0, 1, Status{Provider: "fake", State: Partial, Reason: "reading older pull requests, 100 read, will resume"})
		check(4*time.Second, 1, Status{Provider: "fake", State: Partial, Reason: "reading older pull requests, 100 read, will resume"})
		check(5*time.Second, 2, Status{Provider: "fake", State: Partial, Reason: "reading older pull requests, 200 read, will resume"})
		check(10*time.Second, 3, Status{Provider: "fake", State: OK})
		check(59*time.Second, 3, Status{Provider: "fake", State: OK})
		check(time.Minute, 4, Status{Provider: "fake", State: OK})
	})
}

// verdictForge lists two open pull requests and records each load and
// verdict read.
type verdictForge struct {
	reviewForge
	mu    sync.Mutex
	loads int
	asked [][]PullID
}

func (f *verdictForge) PullRequests(context.Context) ([]PullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loads++
	return []PullRequest{{Repo: "o/r", Number: 1, State: StateOpen}, {Repo: "o/r", Number: 2, State: StateOpen}}, nil
}

func (f *verdictForge) Verdicts(_ context.Context, pulls []PullID) (map[PullID]PullVerdict, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, pulls)
	out := map[PullID]PullVerdict{}
	for _, k := range pulls {
		out[k] = PullVerdict{MergeState: "clean"}
	}
	return out, nil
}

// Catches a pull request newly linked in the TUI waiting up to a minute for
// its verdict, an unchanged link pass reloading forges on every projection,
// and an unlinked pull request keeping a merge state.
func TestTrackerLinked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		forge := &verdictForge{}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		tracker := Track(ctx, map[string]Options{"p": {Forges: []Forge{forge}}})
		check := func(loads int, asked [][]PullID, merge ...string) {
			t.Helper()
			synctest.Wait()
			forge.mu.Lock()
			defer forge.mu.Unlock()
			var got []string
			for _, pr := range tracker.Latest().Projects["p"].PullRequests {
				got = append(got, pr.MergeState)
			}
			if forge.loads != loads || !reflect.DeepEqual(forge.asked, asked) || !slices.Equal(got, merge) {
				t.Fatalf("%d loads, asked %v, merge states %q", forge.loads, forge.asked, got)
			}
		}
		check(1, nil, "", "")
		tracker.SetLinked([]PullID{{Repo: "O/R", Number: 2}})
		check(2, [][]PullID{{{Repo: "O/R", Number: 2}}}, "", "clean")
		tracker.SetLinked([]PullID{{Repo: "o/r", Number: 2}})
		check(2, [][]PullID{{{Repo: "O/R", Number: 2}}}, "", "clean")
	})
}

// Catches a first refresh whose older pages failed partway leaving Fetched at
// the zero time, though it read every open pull request and can resume.
func TestRefreshPullsPartialFetched(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r.pulls.json")
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	started := time.Now()
	prs, err := RefreshPulls(path, "o/r", 0, func(s string) string { return s },
		func() ([]PullRequest, error) { return []PullRequest{{Number: 2, State: StateOpen, Updated: at}}, nil },
		func(PullProgress) ([]PullRequest, PullProgress, error) {
			return []PullRequest{{Number: 1, State: StateMerged, Updated: at}}, PullProgress{Cursor: at, Resume: "c1", Oldest: at}, errors.New("502")
		})
	var partial *PartialPulls
	if !errors.As(err, &partial) || partial.Read != 1 || partial.Err == nil || len(prs) != 2 {
		t.Fatalf("refresh: %v, %+v", err, prs)
	}
	var kept pullCache
	if data, err := os.ReadFile(path); err != nil || json.Unmarshal(data, &kept) != nil || kept.Fetched.Before(started) || kept.Resume != "c1" {
		t.Fatalf("kept: %v %+v", err, kept)
	}
}

// Catches Jira key items failing to link from lowercase branches or PR titles
// and bodies (D43).
func TestJiraKeyBranchAndPRLinking(t *testing.T) {
	ref := model.Ref{Source: "jira", ID: "SMART-1234"}
	if got := BranchItems([]model.Ref{ref}, "feat/smart-1234-fix"); !reflect.DeepEqual(got, []model.Ref{ref}) {
		t.Fatalf("BranchItems = %+v, want [%+v]", got, ref)
	}
	now := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	linked := Link([]Item{{Ref: ref}}, Data{
		Repo:     "acme/app",
		Branches: []Branch{{Name: "feat/smart-1234-fix"}},
		PullRequests: []PullRequest{{
			Repo:    "acme/app",
			Number:  42,
			Title:   "SMART-1234: fix sync",
			Body:    "Fixes SMART-1234",
			Head:    "feat/smart-1234-fix",
			URL:     "https://github.com/acme/app/pull/42",
			State:   StateOpen,
			Created: now,
		}, {
			Repo:    "acme/app",
			Number:  43,
			Title:   "Follow-up for SMART-1234",
			Head:    "misc/follow-up",
			URL:     "https://github.com/acme/app/pull/43",
			State:   StateOpen,
			Created: now.Add(time.Minute),
		}, {
			Repo:    "acme/app",
			Number:  44,
			Title:   "Cleanup",
			Body:    "Closes SMART-1234",
			Head:    "misc/cleanup",
			URL:     "https://github.com/acme/app/pull/44",
			State:   StateOpen,
			Created: now.Add(2 * time.Minute),
		}},
	})
	if cs := linked[ref]; len(cs) != 3 || cs[0].Number != 44 || cs[0].Link != "closes" || cs[1].Number != 43 || cs[1].Link != "title" || cs[2].Number != 42 {
		t.Fatalf("Link(jira key) = %+v", cs)
	}
}
