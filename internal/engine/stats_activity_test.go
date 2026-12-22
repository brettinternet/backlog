package engine

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/git"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/stats"
	"github.com/brettinternet/backlog/internal/testkit"
)

func runGitActivity(t *testing.T, dir string, at time.Time, authorName, authorEmail string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "commit.gpgSign=false"}, args...)...)
	env := append(os.Environ(),
		"GIT_AUTHOR_NAME="+authorName,
		"GIT_AUTHOR_EMAIL="+authorEmail,
		"GIT_COMMITTER_NAME="+authorName,
		"GIT_COMMITTER_EMAIL="+authorEmail,
	)
	if !at.IsZero() {
		ts := at.UTC().Format(time.RFC3339)
		env = append(env, "GIT_AUTHOR_DATE="+ts, "GIT_COMMITTER_DATE="+ts)
	}
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func makeActivityRepo(t *testing.T, now time.Time) (string, project.Config) {
	t.Helper()
	testkit.Isolate(t)
	root := t.TempDir()
	runGitActivity(t, root, time.Time{}, "Init", "init@example.com", "init", "-b", "main")
	runGitActivity(t, root, time.Time{}, "Init", "init@example.com", "config", "user.email", "bob@example.com")
	runGitActivity(t, root, time.Time{}, "Init", "init@example.com", "config", "user.name", "Bob")

	if err := os.MkdirAll(filepath.Join(root, "items"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfgYAML := "version: 1\nproject: {id: demo}\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\n" +
		"statuses: [{key: todo, name: To Do, category: todo}, {key: done, name: Done, category: done}]\n"
	if err := os.WriteFile(filepath.Join(root, "backlog.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	// .mailmap maps bob-old@example.com -> Bob <bob@example.com>
	if err := os.WriteFile(filepath.Join(root, ".mailmap"), []byte("Bob <bob@example.com> <bob-old@example.com>\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	day := 24 * time.Hour

	// Commit 1 (20 days ago, bucket 1 of 4w): bob-old adds 4 lines to a.txt + binary file.
	t1 := now.Add(-20 * day)
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("one\ntwo\nthree\nfour\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "blob.bin"), []byte{0x00, 0x01, 0x02, 0x03, 0xff}, 0o600); err != nil {
		t.Fatal(err)
	}
	runGitActivity(t, root, t1, "Old Bob", "bob-old@example.com", "add", "backlog.yaml", ".mailmap", "a.txt", "blob.bin")
	runGitActivity(t, root, t1, "Old Bob", "bob-old@example.com", "commit", "-m", "initial")

	// Commit 2 (3 days ago, bucket 3): bob adds 2 lines, deletes 1 line in a.txt.
	t2 := now.Add(-3 * day)
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("one\ntwo\nthree\nfour-mod\nfive\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitActivity(t, root, t2, "Bob", "bob@example.com", "add", "a.txt")
	runGitActivity(t, root, t2, "Bob", "bob@example.com", "commit", "-m", "bob edit")

	// Commit 3 on a feature branch merged with --no-ff (2 days ago, bucket 3):
	// Alice adds 20 lines in big.txt. The merge commit itself must be excluded (--no-merges).
	t3 := now.Add(-2 * day)
	runGitActivity(t, root, t3, "Alice", "alice@example.com", "checkout", "-b", "feat")
	var big strings.Builder
	for i := range 20 {
		big.WriteString("line ")
		big.WriteString(string(rune('a' + i)))
		big.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(root, "big.txt"), []byte(big.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitActivity(t, root, t3, "Alice", "alice@example.com", "add", "big.txt")
	runGitActivity(t, root, t3, "Alice", "alice@example.com", "commit", "-m", "alice big file")

	t4 := now.Add(-1 * day)
	runGitActivity(t, root, t4, "Bob", "bob@example.com", "checkout", "main")
	runGitActivity(t, root, t4, "Bob", "bob@example.com", "merge", "--no-ff", "feat", "-m", "merge feat")

	paths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := project.Resolve(paths, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	return root, cfg
}

// Catches regressions in mailmap resolution, binary numstat handling, merge
// exclusion, viewer "me" flagging, and commit-count author sorting.
func TestLoadActivityPanelMailmapBinaryAndMerge(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	_, cfg := makeActivityRepo(t, now)
	w, err := stats.NewWindow(now, 4*7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	panel := loadActivityPanel(context.Background(), cfg, w, activityOptions{})
	if panel.Status != stats.StatusOK || len(panel.Repos) != 1 {
		t.Fatalf("panel = %+v", panel)
	}
	repo := panel.Repos[0]
	if repo.Branch != "main" {
		t.Errorf("branch = %q, want main", repo.Branch)
	}
	// Commit 1 (20d ago) -> bucket 1; Commit 2 (3d ago) + Commit 3 (2d ago) -> bucket 3.
	// Merge commit excluded.
	if !slices.Equal(repo.Commits, []int{0, 1, 0, 2}) {
		t.Errorf("commits = %v, want [0 1 0 2]", repo.Commits)
	}
	// Commit 1 added: backlog.yaml (4 lines) + .mailmap (1 line) + a.txt (4 lines) + blob.bin (binary = 0) = 9.
	if repo.Added[1] != 9 || repo.Removed[1] != 0 {
		t.Errorf("bucket 1 lines = +%d -%d, want +9 -0 (binary must add 0)", repo.Added[1], repo.Removed[1])
	}
	// Bucket 3: bob (+2 -1) + alice (+20 -0) = +22 -1.
	if repo.Added[3] != 22 || repo.Removed[3] != 1 {
		t.Errorf("bucket 3 lines = +%d -%d, want +22 -1", repo.Added[3], repo.Removed[3])
	}
	// Mailmap merged bob-old and bob -> 2 authors: Bob (2 commits, me=true, +11 -1) before Alice (1 commit, +20 -0).
	if len(repo.Authors) != 2 {
		t.Fatalf("authors = %+v, want 2 mailmap-resolved authors", repo.Authors)
	}
	if repo.Authors[0].Name != "Bob" || !repo.Authors[0].Me || repo.Authors[0].Commits != 2 || repo.Authors[0].Added != 11 || repo.Authors[0].Removed != 1 {
		t.Errorf("authors[0] = %+v, want Bob me commits=2 +11 -1", repo.Authors[0])
	}
	if repo.Authors[1].Name != "Alice" || repo.Authors[1].Me || repo.Authors[1].Commits != 1 || repo.Authors[1].Added != 20 || repo.Authors[1].Removed != 0 {
		t.Errorf("authors[1] = %+v, want Alice commits=1 +20 -0", repo.Authors[1])
	}
}

// Catches regressions in head-keyed caching, shorter-window cache reuse (zero
// git calls), incremental OLD..NEW reads, and non-descendant head rebuilds.
func TestActivityCacheIncrementalWindowAndRebase(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	root, cfg := makeActivityRepo(t, now)
	w12, _ := stats.NewWindow(now, 12*7*24*time.Hour)
	w4, _ := stats.NewWindow(now, 4*7*24*time.Hour)
	w7d, _ := stats.NewWindow(now, 7*24*time.Hour)

	var streamCalls [][]string
	opts := activityOptions{
		stream: func(ctx context.Context, dir string, consume func(io.Reader) error, args ...string) error {
			streamCalls = append(streamCalls, slices.Clone(args))
			return git.Stream(ctx, dir, consume, args...)
		},
	}

	// 1. Cold 12w read -> 1 git log call.
	p1 := loadActivityPanel(context.Background(), cfg, w12, opts)
	if p1.Status != stats.StatusOK || len(streamCalls) != 1 {
		t.Fatalf("cold 12w: status=%q calls=%d", p1.Status, len(streamCalls))
	}

	// 2. Shorter windows (4w, 7d) at same head -> 0 git log calls!
	p4 := loadActivityPanel(context.Background(), cfg, w4, opts)
	p7 := loadActivityPanel(context.Background(), cfg, w7d, opts)
	if p4.Status != stats.StatusOK || p7.Status != stats.StatusOK {
		t.Fatalf("shorter windows failed: p4=%+v p7=%+v", p4, p7)
	}
	if len(streamCalls) != 1 {
		t.Fatalf("shorter window triggered git log: calls=%d, want 1", len(streamCalls))
	}
	if len(p7.Repos[0].Commits) != 7 || sumSlice(p7.Repos[0].Commits) != 2 {
		t.Errorf("7d commits = %v, want sum 2", p7.Repos[0].Commits)
	}

	// 3. New commit on main -> incremental OLD..NEW read!
	tNew := now.Add(-1 * time.Hour)
	if err := os.WriteFile(filepath.Join(root, "inc.txt"), []byte("hello\nworld\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitActivity(t, root, tNew, "Bob", "bob@example.com", "add", "inc.txt")
	runGitActivity(t, root, tNew, "Bob", "bob@example.com", "commit", "-m", "incremental commit")

	pInc := loadActivityPanel(context.Background(), cfg, w4, opts)
	if pInc.Status != stats.StatusOK || len(streamCalls) != 2 {
		t.Fatalf("incremental: status=%q calls=%d", pInc.Status, len(streamCalls))
	}
	lastArgs := streamCalls[len(streamCalls)-1]
	hasRange := slices.ContainsFunc(lastArgs, func(a string) bool { return strings.Contains(a, "..") })
	if !hasRange {
		t.Errorf("expected OLD..NEW incremental rev range, got args=%v", lastArgs)
	}
	if sumSlice(pInc.Repos[0].Commits) != 4 {
		t.Errorf("after incremental commit, total commits = %d, want 4", sumSlice(pInc.Repos[0].Commits))
	}

	// 4. Non-descendant head (reset --hard HEAD~1 + amend/new commit) -> full rebuild without "..".
	runGitActivity(t, root, tNew, "Bob", "bob@example.com", "reset", "--hard", "HEAD~1")
	if err := os.WriteFile(filepath.Join(root, "rebased.txt"), []byte("rebuilt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitActivity(t, root, tNew, "Bob", "bob@example.com", "add", "rebased.txt")
	runGitActivity(t, root, tNew, "Bob", "bob@example.com", "commit", "-m", "non-descendant commit")

	pRebuilt := loadActivityPanel(context.Background(), cfg, w4, opts)
	if pRebuilt.Status != stats.StatusOK || len(streamCalls) != 3 {
		t.Fatalf("rebuild: status=%q calls=%d", pRebuilt.Status, len(streamCalls))
	}
	rebuildArgs := streamCalls[len(streamCalls)-1]
	if slices.ContainsFunc(rebuildArgs, func(a string) bool { return strings.Contains(a, "..") }) {
		t.Errorf("non-descendant head should do full rebuild, got args=%v", rebuildArgs)
	}
	if sumSlice(pRebuilt.Repos[0].Commits) != 4 {
		t.Errorf("after rebuild, total commits = %d, want 4", sumSlice(pRebuilt.Repos[0].Commits))
	}
}

// Catches truncated reads (commit cap and deadline) failing to report partial,
// and missing Git repositories failing to report unavailable.
func TestActivityTruncationTimeoutAndNoGit(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	_, cfg := makeActivityRepo(t, now)
	w, _ := stats.NewWindow(now, 4*7*24*time.Hour)

	// Truncation at maxCommits=2 (repo has 3 non-merge commits).
	cfg.Paths.CacheDir = t.TempDir()
	trunc := loadActivityPanel(context.Background(), cfg, w, activityOptions{maxCommits: 2})
	if trunc.Status != stats.StatusPartial || !strings.Contains(trunc.Reason, "exceeded") {
		t.Fatalf("truncated = status:%q reason:%q, want partial exceeded", trunc.Status, trunc.Reason)
	}
	if sumSlice(trunc.Repos[0].Commits) != 2 {
		t.Errorf("truncated commits = %d, want 2", sumSlice(trunc.Repos[0].Commits))
	}

	// Timeout returns partial and does not persist as complete.
	cfg.Paths.CacheDir = t.TempDir()
	timedOut := loadActivityPanel(context.Background(), cfg, w, activityOptions{
		deadline: time.Nanosecond,
		stream: func(ctx context.Context, dir string, consume func(io.Reader) error, args ...string) error {
			return context.DeadlineExceeded
		},
	})
	if timedOut.Status != stats.StatusPartial || !strings.Contains(timedOut.Reason, "timed out") {
		t.Fatalf("timedOut = status:%q reason:%q, want partial timed out", timedOut.Status, timedOut.Reason)
	}

	// No Git repository -> unavailable.
	noGitCfg := cfg
	noGitCfg.Discovery.GitDir = ""
	noGitCfg.Discovery.CommonDir = ""
	unavail := loadActivityPanel(context.Background(), noGitCfg, w, activityOptions{})
	if unavail.Status != stats.StatusUnavailable || unavail.Reason == "" {
		t.Fatalf("no git = %+v, want unavailable with reason", unavail)
	}
}

// Catches StatsWorker blocking the first frame on a cold Git activity read.
func TestStatsWorkerActivityFirstFrameNonBlocking(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	_, cfg := makeActivityRepo(t, now)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	snap := &Snapshot{
		Generation: 1,
		records: map[model.Ref]*record{
			{Source: "tasks", ID: "BL-1"}: {item: &model.Item{
				Ref:      model.Ref{Source: "tasks", ID: "BL-1"},
				Title:    "Item",
				Status:   "todo",
				Category: model.Todo,
				Created:  now.Add(-24 * time.Hour),
				Updated:  now.Add(-24 * time.Hour),
			}},
		},
	}

	gate := make(chan struct{})
	var mu sync.Mutex
	calls := 0
	worker := NewStatsWorkerWithPanels(ctx, cfg, func() time.Time { return now }, StatsPanels{
		Flow: func(context.Context) (stats.FlowPanel, error) {
			return stats.FlowPanel{Status: stats.StatusOK}, nil
		},
		Reviews: func(context.Context) (stats.ReviewsPanel, error) {
			return stats.UnavailableReviews("no forge"), nil
		},
		Agents: func(context.Context) (stats.AgentsPanel, error) {
			return stats.UnavailableAgents("no log"), nil
		},
	})
	defer worker.Close()
	worker.activityOpts = activityOptions{
		stream: func(gctx context.Context, dir string, consume func(io.Reader) error, args ...string) error {
			mu.Lock()
			calls++
			mu.Unlock()
			select {
			case <-gate:
			case <-gctx.Done():
				return gctx.Err()
			}
			return git.Stream(gctx, dir, consume, args...)
		},
	}

	reqID := worker.Request(snap, StatsQuery{Since: "4w"})

	// First frame arrives immediately while git log is blocked on gate.
	select {
	case first := <-worker.Results():
		if first.Request != reqID || first.Error != nil {
			t.Fatalf("first = %+v", first)
		}
		if first.Report.Activity.Status != stats.StatusPartial || first.Report.Activity.Reason != StatsActivityLoadingReason {
			t.Fatalf("first activity = status:%q reason:%q, want partial %q", first.Report.Activity.Status, first.Report.Activity.Reason, StatsActivityLoadingReason)
		}
		if len(first.Report.Activity.Repos) != 1 || first.Report.Activity.Repos[0].Branch != "main" {
			t.Errorf("first activity repos = %+v, want main", first.Report.Activity.Repos)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for non-blocking first frame")
	}

	close(gate)
	select {
	case second := <-worker.Results():
		if second.Request != reqID || second.Error != nil {
			t.Fatalf("second = %+v", second)
		}
		if second.Report.Activity.Status != stats.StatusOK {
			t.Fatalf("second activity = status:%q reason:%q, want ok", second.Report.Activity.Status, second.Report.Activity.Reason)
		}
		if sumSlice(second.Report.Activity.Repos[0].Commits) != 3 {
			t.Errorf("second commits = %v, want sum 3", second.Report.Activity.Repos[0].Commits)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for completed activity frame")
	}
}

func sumSlice(xs []int) int {
	total := 0
	for _, x := range xs {
		total += x
	}
	return total
}

// Catches stats.activity.exclude re-running git log instead of applying on the
// cached per-file snapshot, and verifies rename/area extraction through real git.
func TestActivityExcludeWithoutRerunningGitAndAreas(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	root, cfg := makeActivityRepo(t, now)
	w, err := stats.NewWindow(now, 4*7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	// Add a commit with a generated file (go.sum) and a nested file in internal/stats.
	if err := os.MkdirAll(filepath.Join(root, "internal", "stats"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "go.sum"), []byte("a\nb\nc\nd\ne\nf\ng\nh\ni\nj\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "internal", "stats", "gen.go"), []byte("package stats\n// one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitActivity(t, root, now.Add(-6*time.Hour), "Bob", "bob@example.com", "add", "go.sum", "internal/stats/gen.go")
	runGitActivity(t, root, now.Add(-6*time.Hour), "Bob", "bob@example.com", "commit", "-m", "add generated and stats")

	// Rename internal/stats/gen.go -> internal/tui/view.go to exercise git --numstat rename output.
	if err := os.MkdirAll(filepath.Join(root, "internal", "tui"), 0o700); err != nil {
		t.Fatal(err)
	}
	runGitActivity(t, root, now.Add(-5*time.Hour), "Bob", "bob@example.com", "mv", "internal/stats/gen.go", "internal/tui/view.go")
	runGitActivity(t, root, now.Add(-5*time.Hour), "Bob", "bob@example.com", "commit", "-m", "rename into internal/tui")

	streamCalls := 0
	opts := activityOptions{
		stream: func(ctx context.Context, dir string, consume func(io.Reader) error, args ...string) error {
			streamCalls++
			return git.Stream(ctx, dir, consume, args...)
		},
	}

	// First load populates schema-2 cache (1 git log call).
	p1 := loadActivityPanel(context.Background(), cfg, w, opts)
	if p1.Status != stats.StatusOK || streamCalls != 1 {
		t.Fatalf("first load: status=%q calls=%d", p1.Status, streamCalls)
	}
	beforeAdded := sumSlice(p1.Repos[0].Added)
	beforeCommits := sumSlice(p1.Repos[0].Commits)

	// Verify areas include "." and "internal/tui" (from the rename destination).
	areaPaths := map[string]int{}
	for _, a := range p1.Repos[0].Areas {
		areaPaths[a.Path] = a.Commits
	}
	if areaPaths["."] < 1 || areaPaths["internal/tui"] != 1 {
		t.Errorf("areas = %+v, want '.' >= 1 and 'internal/tui' == 1", p1.Repos[0].Areas)
	}

	// Apply stats.activity.exclude without changing HEAD: MUST NOT re-run git log!
	cfg.Settings.Stats.Activity.Exclude = []string{"go.sum"}
	p2 := loadActivityPanel(context.Background(), cfg, w, opts)
	if p2.Status != stats.StatusOK {
		t.Fatalf("second load status=%q", p2.Status)
	}
	if streamCalls != 1 {
		t.Fatalf("changing stats.activity.exclude re-ran git log: calls=%d, want 1", streamCalls)
	}
	if got := sumSlice(p2.Repos[0].Commits); got != beforeCommits {
		t.Errorf("commits changed after exclude: got %d, want %d", got, beforeCommits)
	}
	if got := sumSlice(p2.Repos[0].Added); got != beforeAdded-10 {
		t.Errorf("added after excluding 10-line go.sum = %d, want %d", got, beforeAdded-10)
	}
}
