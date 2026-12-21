package engine

import (
	"context"
	"fmt"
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

type testGitRepo struct {
	t    *testing.T
	root string
}

func newTestGitRepo(t *testing.T) *testGitRepo {
	t.Helper()
	testkit.Isolate(t)
	root := t.TempDir()
	r := &testGitRepo{t: t, root: root}
	r.git(time.Time{}, "init", "-b", "main")
	return r
}

func (r *testGitRepo) write(rel, content string) {
	r.t.Helper()
	full := filepath.Join(r.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r *testGitRepo) remove(rel string) {
	r.t.Helper()
	if err := os.Remove(filepath.Join(r.root, filepath.FromSlash(rel))); err != nil {
		r.t.Fatal(err)
	}
}

func (r *testGitRepo) git(at time.Time, args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", r.root}, args...)...)
	env := append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	if !at.IsZero() {
		ts := at.UTC().Format(time.RFC3339)
		env = append(env, "GIT_AUTHOR_DATE="+ts, "GIT_COMMITTER_DATE="+ts)
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *testGitRepo) commitAll(at time.Time, msg string) string {
	r.t.Helper()
	r.git(at, "add", "-A")
	r.git(at, "commit", "-m", msg)
	return r.git(time.Time{}, "rev-parse", "HEAD")
}

func nativeItem(id, title, status string, created, updated time.Time, body string) string {
	return fmt.Sprintf("---\nid: %s\ntitle: %s\nstatus: %s\ncreated: %s\nupdated: %s\n---\n%s",
		id, title, status, created.UTC().Format(time.RFC3339), updated.UTC().Format(time.RFC3339), body)
}

func resolveRepoConfig(t *testing.T, root string) project.Config {
	t.Helper()
	paths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := project.Resolve(paths, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// Catches regressions in native timeline timing (advanced updated vs commit
// author time on unchanged updated), body status: lines, archived items keeping
// one timeline, and uncommitted working-tree status changes.
func TestTimelineNativeTimingBodyArchiveAndWorkingTree(t *testing.T) {
	r := newTestGitRepo(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour

	r.write("backlog.yaml", "version: 1\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\n"+
		"statuses:\n"+
		"  - {key: todo, name: To Do, category: todo}\n"+
		"  - {key: active, name: In Progress, category: active}\n"+
		"  - {key: done, name: Done, category: done}\n")

	t1 := now.Add(-10 * day)
	c1 := now.Add(-10*day + 2*time.Hour)
	r.write("items/BL-1.md", nativeItem("BL-1", "Main", "todo", t1, t1, ""))
	r.write("items/BL-2.md", nativeItem("BL-2", "Archived", "todo", t1, t1, ""))
	r.write("items/BL-3.md", nativeItem("BL-3", "Hand edited", "todo", t1, t1, ""))
	r.write("items/BL-4.md", nativeItem("BL-4", "Title then hand edit", "todo", t1, t1, ""))
	r.commitAll(c1, "c1: initial")

	// Commit 2:
	// - BL-1 advances updated -> timed by t2 (not c2).
	// - BL-2 moves to active with advanced updated t2.
	// - BL-3 is hand-edited to active with UNCHANGED updated t1 -> must be timed by c2!
	// - BL-4 only edits its title and advances updated to t2 (skipped by -G^status:).
	t2 := now.Add(-6 * day)
	c2 := now.Add(-6*day + 3*time.Hour)
	r.write("items/BL-1.md", nativeItem("BL-1", "Main", "active", t1, t2, ""))
	r.write("items/BL-2.md", nativeItem("BL-2", "Archived", "active", t1, t2, ""))
	r.write("items/BL-3.md", nativeItem("BL-3", "Hand edited", "active", t1, t1, ""))
	r.write("items/BL-4.md", nativeItem("BL-4", "Renamed title", "todo", t1, t2, ""))
	r.commitAll(c2, "c2: activate")

	// Commit 3:
	// - BL-1 adds a body line starting with "status: done" while frontmatter remains "active".
	// - BL-2 is archived to items/archive/BL-2.md with status: done and updated t3.
	// - BL-4 is hand-edited to active leaving updated at t2 (unchanged from skipped commit c2) -> must be timed by c3!
	t3 := now.Add(-3 * day)
	c3 := now.Add(-3*day + time.Hour)
	r.write("items/BL-1.md", nativeItem("BL-1", "Main", "active", t1, t3, "Notes:\nstatus: done\n"))
	r.remove("items/BL-2.md")
	r.write("items/archive/BL-2.md", nativeItem("BL-2", "Archived", "done", t1, t3, ""))
	r.write("items/BL-4.md", nativeItem("BL-4", "Renamed title", "active", t1, t2, ""))
	r.commitAll(c3, "c3: body status line, archive, and hand edit after skipped commit")

	cfg := resolveRepoConfig(t, r.root)
	timelines := loadProjectTimelines(context.Background(), cfg, timelineOptions{now: now})
	tl := timelines["tasks"]
	if tl.Partial {
		t.Fatalf("unexpected partial timeline: %q", tl.Reason)
	}

	// BL-1: todo@t1, active@t2 (body "status: done" must NOT create a transition).
	wantBL1 := []stats.StatusTransition{
		{Time: t1, Status: "todo"},
		{Time: t2, Status: "active"},
	}
	if !slices.Equal(tl.Transitions["BL-1"], wantBL1) {
		t.Errorf("BL-1 transitions = %+v, want %+v", tl.Transitions["BL-1"], wantBL1)
	}

	// BL-2 (archived): single timeline todo@t1 -> active@t2 -> done@t3.
	wantBL2 := []stats.StatusTransition{
		{Time: t1, Status: "todo"},
		{Time: t2, Status: "active"},
		{Time: t3, Status: "done"},
	}
	if !slices.Equal(tl.Transitions["BL-2"], wantBL2) {
		t.Errorf("BL-2 transitions = %+v, want %+v", tl.Transitions["BL-2"], wantBL2)
	}

	// BL-3 (hand-edited with unchanged updated): todo@t1 -> active@c2 (commit author time).
	wantBL3 := []stats.StatusTransition{
		{Time: t1, Status: "todo"},
		{Time: c2, Status: "active"},
	}
	if !slices.Equal(tl.Transitions["BL-3"], wantBL3) {
		t.Errorf("BL-3 transitions = %+v, want %+v", tl.Transitions["BL-3"], wantBL3)
	}

	// BL-4 (title commit bumped updated to t2, then hand-edited status with unchanged updated t2):
	// must be timed by c3 (commit author time), not t2.
	wantBL4 := []stats.StatusTransition{
		{Time: t1, Status: "todo"},
		{Time: c3, Status: "active"},
	}
	if !slices.Equal(tl.Transitions["BL-4"], wantBL4) {
		t.Errorf("BL-4 transitions = %+v, want %+v", tl.Transitions["BL-4"], wantBL4)
	}

	// Uncommitted working-tree status change on BL-1: active -> done timed by t4 (item.Updated).
	t4 := now.Add(-1 * day)
	r.write("items/BL-1.md", nativeItem("BL-1", "Main", "done", t1, t4, "Notes:\nstatus: done\n"))

	report, _, err := LoadStats(context.Background(), cfg, "", "4w", now)
	if err != nil {
		t.Fatalf("LoadStats: %v", err)
	}
	if report.Flow.Status != stats.StatusOK {
		t.Fatalf("flow status = %q reason=%q", report.Flow.Status, report.Flow.Reason)
	}
	// Both BL-1 (uncommitted done@t4, 1d ago) and BL-2 (archived done@t3, 3d ago) closed in week 4.
	if !slices.Equal(report.Flow.Closed, []int{0, 0, 0, 2}) {
		t.Errorf("closed = %v, want [0 0 0 2]", report.Flow.Closed)
	}
	// Lead times: BL-2 = 7d, BL-1 = 9d -> p50=7d, p85=9d.
	if report.Flow.Lead == nil || report.Flow.Lead.N != 2 || *report.Flow.Lead.P50 != 7*86400 || *report.Flow.Lead.P85 != 9*86400 {
		t.Errorf("lead = %+v, want n=2 p50=7d p85=9d", report.Flow.Lead)
	}
	// Cycle times: BL-2 = 3d (t2->t3), BL-1 = 5d (t2->t4) -> p50=3d, p85=5d.
	if report.Flow.Cycle == nil || report.Flow.Cycle.N != 2 || *report.Flow.Cycle.P50 != 3*86400 || *report.Flow.Cycle.P85 != 5*86400 {
		t.Errorf("cycle = %+v, want n=2 p50=3d p85=5d", report.Flow.Cycle)
	}
}

// Catches Backlog.md folder moves splitting an item's timeline across tasks/,
// completed/, and archive/, while draft promotion allocating a new ID starts a
// new timeline.
func TestTimelineBacklogMDFolderMoves(t *testing.T) {
	r := newTestGitRepo(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour

	r.write("backlog/config.yml", "project_name: demo\ndefault_status: To Do\nstatuses:\n  - To Do\n  - In Progress\n  - Done\n")
	r.write("backlog.yaml", "version: 1\nsources: [{id: legacy, type: backlog-md, path: backlog}]\n"+
		"statuses:\n"+
		"  - {key: draft, name: Draft, category: backlog}\n"+
		"  - {key: To Do, name: To Do, category: todo}\n"+
		"  - {key: In Progress, name: In Progress, category: active}\n"+
		"  - {key: Done, name: Done, category: done}\n")

	t1 := now.Add(-9 * day)
	r.write("backlog/tasks/task-1 - First.md", "---\nid: task-1\ntitle: First\nstatus: To Do\ncreated_date: "+t1.Format("2006-01-02 15:04")+"\nupdated_date: "+t1.Format("2006-01-02 15:04")+"\n---\n")
	r.write("backlog/drafts/draft-1 - Idea.md", "---\nid: draft-1\ntitle: Idea\nstatus: Draft\ncreated_date: "+t1.Format("2006-01-02 15:04")+"\nupdated_date: "+t1.Format("2006-01-02 15:04")+"\n---\n")
	r.commitAll(t1, "c1: backlogmd initial")

	t2 := now.Add(-5 * day)
	r.write("backlog/tasks/task-1 - First.md", "---\nid: task-1\ntitle: First\nstatus: In Progress\ncreated_date: "+t1.Format("2006-01-02 15:04")+"\nupdated_date: "+t2.Format("2006-01-02 15:04")+"\n---\n")
	r.commitAll(t2, "c2: start task-1")

	// Move task-1 to completed/ (status becomes Done even if moved verbatim)
	// and promote draft-1 to task-2 (new ID starts a new timeline).
	t3 := now.Add(-2 * day)
	r.remove("backlog/tasks/task-1 - First.md")
	r.write("backlog/completed/task-1 - First.md", "---\nid: task-1\ntitle: First\nstatus: Done\ncreated_date: "+t1.Format("2006-01-02 15:04")+"\nupdated_date: "+t3.Format("2006-01-02 15:04")+"\n---\n")
	r.remove("backlog/drafts/draft-1 - Idea.md")
	r.write("backlog/tasks/task-2 - Idea.md", "---\nid: task-2\ntitle: Idea\nstatus: To Do\ncreated_date: "+t1.Format("2006-01-02 15:04")+"\nupdated_date: "+t3.Format("2006-01-02 15:04")+"\n---\n")
	r.commitAll(t3, "c3: complete task-1 and promote draft-1")

	// Move task-1 again into archive/completed/ (same status Done -> no duplicate transition).
	t4 := now.Add(-1 * day)
	r.remove("backlog/completed/task-1 - First.md")
	r.write("backlog/archive/completed/task-1 - First.md", "---\nid: task-1\ntitle: First\nstatus: Done\ncreated_date: "+t1.Format("2006-01-02 15:04")+"\nupdated_date: "+t4.Format("2006-01-02 15:04")+"\n---\n")
	r.commitAll(t4, "c4: archive task-1")

	cfg := resolveRepoConfig(t, r.root)
	timelines := loadProjectTimelines(context.Background(), cfg, timelineOptions{now: now})
	tl := timelines["legacy"]
	if tl.Partial {
		t.Fatalf("unexpected partial: %q", tl.Reason)
	}
	wantTask1 := []stats.StatusTransition{
		{Time: t1.Truncate(time.Minute), Status: "To Do"},
		{Time: t2.Truncate(time.Minute), Status: "In Progress"},
		{Time: t3.Truncate(time.Minute), Status: "Done"},
	}
	if !slices.Equal(tl.Transitions["TASK-1"], wantTask1) {
		t.Errorf("TASK-1 transitions = %+v, want %+v", tl.Transitions["TASK-1"], wantTask1)
	}
	wantTask2 := []stats.StatusTransition{
		{Time: t3.Truncate(time.Minute), Status: "To Do"},
	}
	if !slices.Equal(tl.Transitions["TASK-2"], wantTask2) {
		t.Errorf("TASK-2 transitions = %+v, want %+v", tl.Transitions["TASK-2"], wantTask2)
	}
}

// Catches exceeding the two-process-per-source bound, re-reading full history
// on a descendant head, or failing to rebuild on a non-descendant head.
func TestTimelineProcessBoundIncrementalAndRebuild(t *testing.T) {
	r := newTestGitRepo(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour

	r.write("backlog.yaml", "version: 1\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\n"+
		"statuses: [{key: todo, name: To Do, category: todo}, {key: active, name: In Progress, category: active}, {key: done, name: Done, category: done}]\n")

	t1 := now.Add(-10 * day)
	for i := 1; i <= 20; i++ {
		id := fmt.Sprintf("BL-%d", i)
		r.write("items/"+id+".md", nativeItem(id, "Item "+id, "todo", t1, t1, ""))
	}
	head1 := r.commitAll(t1, "c1: 20 items")

	var mu sync.Mutex
	var recorded [][]string
	opts := timelineOptions{
		now: now,
		stream: func(ctx context.Context, dir string, consume func(io.Reader) error, args ...string) error {
			mu.Lock()
			recorded = append(recorded, slices.Clone(args))
			mu.Unlock()
			return git.Stream(ctx, dir, consume, args...)
		},
		streamIO: func(ctx context.Context, dir string, run func(stdin io.WriteCloser, stdout io.Reader) error, args ...string) error {
			mu.Lock()
			recorded = append(recorded, slices.Clone(args))
			mu.Unlock()
			return git.StreamIO(ctx, dir, run, args...)
		},
	}
	resetRecorded := func() [][]string {
		mu.Lock()
		defer mu.Unlock()
		out := recorded
		recorded = nil
		return out
	}

	cfg := resolveRepoConfig(t, r.root)

	// 1. First read: <= 2 Git processes for 20 items.
	tl1 := loadProjectTimelines(context.Background(), cfg, opts)["tasks"]
	calls1 := resetRecorded()
	if len(calls1) == 0 || len(calls1) > 2 {
		t.Fatalf("first read started %d Git processes (want 1..2): %v", len(calls1), calls1)
	}
	if len(tl1.Transitions) != 20 {
		t.Fatalf("first read items = %d, want 20", len(tl1.Transitions))
	}

	// 2. Warm read at same HEAD: 0 Git processes.
	_ = loadProjectTimelines(context.Background(), cfg, opts)
	if callsWarm := resetRecorded(); len(callsWarm) != 0 {
		t.Fatalf("warm read started %d Git processes, want 0: %v", len(callsWarm), callsWarm)
	}

	// 3. Descendant HEAD2: <= 2 Git processes, git log reads only HEAD1..HEAD2.
	t2 := now.Add(-5 * day)
	r.write("items/BL-1.md", nativeItem("BL-1", "Item BL-1", "active", t1, t2, ""))
	head2 := r.commitAll(t2, "c2: activate BL-1")

	tl2 := loadProjectTimelines(context.Background(), cfg, opts)["tasks"]
	calls2 := resetRecorded()
	if len(calls2) > 2 {
		t.Fatalf("incremental read started %d Git processes (want <= 2): %v", len(calls2), calls2)
	}
	wantRange := head1 + ".." + head2
	sawIncremental := false
	for _, args := range calls2 {
		if len(args) > 0 && args[0] == "log" && slices.Contains(args, wantRange) {
			sawIncremental = true
		}
	}
	if !sawIncremental {
		t.Errorf("incremental read did not pass %q to git log; calls=%v", wantRange, calls2)
	}
	if len(tl2.Transitions["BL-1"]) != 2 || tl2.Transitions["BL-1"][1].Status != "active" {
		t.Errorf("BL-1 after incremental = %+v, want todo->active", tl2.Transitions["BL-1"])
	}

	// 4. Non-descendant HEAD3 (reset to HEAD1 and commit a different change):
	// <= 2 Git processes, git log rebuilds from HEAD3 (no ".."), and BL-1's
	// dropped active transition is gone.
	r.git(time.Time{}, "reset", "--hard", head1)
	t3 := now.Add(-2 * day)
	r.write("items/BL-2.md", nativeItem("BL-2", "Item BL-2", "done", t1, t3, ""))
	head3 := r.commitAll(t3, "c3: alternate history")

	tl3 := loadProjectTimelines(context.Background(), cfg, opts)["tasks"]
	calls3 := resetRecorded()
	if len(calls3) > 2 {
		t.Fatalf("rebuild read started %d Git processes (want <= 2): %v", len(calls3), calls3)
	}
	sawRebuild := false
	for _, args := range calls3 {
		if len(args) > 0 && args[0] == "log" {
			for _, a := range args {
				if strings.Contains(a, "..") {
					t.Errorf("non-descendant rebuild unexpectedly used range %q: %v", a, args)
				}
			}
			if slices.Contains(args, head3) {
				sawRebuild = true
			}
		}
	}
	if !sawRebuild {
		t.Errorf("rebuild did not pass %q to git log; calls=%v", head3, calls3)
	}
	if len(tl3.Transitions["BL-1"]) != 1 || tl3.Transitions["BL-1"][0].Status != "todo" {
		t.Errorf("BL-1 after rebuild = %+v, want only todo", tl3.Transitions["BL-1"])
	}
	if len(tl3.Transitions["BL-2"]) != 2 || tl3.Transitions["BL-2"][1].Status != "done" {
		t.Errorf("BL-2 after rebuild = %+v, want todo->done", tl3.Transitions["BL-2"])
	}
}

// Catches failing to mark Flow partial when the timeline read hits its
// one-year, commit-count, or deadline bound.
func TestTimelineBoundsReportPartial(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour

	t.Run("one-year", func(t *testing.T) {
		r := newTestGitRepo(t)
		r.write("backlog.yaml", "version: 1\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\n"+
			"statuses: [{key: todo, name: To Do, category: todo}, {key: done, name: Done, category: done}]\n")
		old := now.Add(-400 * day)
		r.write("items/BL-1.md", nativeItem("BL-1", "Old", "todo", old, old, ""))
		r.write("items/BL-2.md", nativeItem("BL-2", "Closed long ago", "done", old, old, ""))
		r.commitAll(old, "old commit")
		recent := now.Add(-2 * day)
		r.write("items/BL-1.md", nativeItem("BL-1", "Old", "done", old, recent, ""))
		// BL-2 closed > 1 year ago and only had a body line starting with
		// "status:" added 2 days ago (matching -G^status:): must NOT emit a
		// transition or count as closed in the 4w window, and must count as unknown.
		r.write("items/BL-2.md", nativeItem("BL-2", "Closed long ago", "done", old, recent, "Notes:\nstatus: active\n"))
		r.commitAll(recent, "recent commit")

		cfg := resolveRepoConfig(t, r.root)
		tl := loadProjectTimelines(context.Background(), cfg, timelineOptions{now: now})["tasks"]
		if !tl.Partial || !strings.Contains(tl.Reason, "1 year") {
			t.Errorf("1-year bound = partial:%v reason:%q, want partial with 1 year reason", tl.Partial, tl.Reason)
		}
		if len(tl.Transitions["BL-1"]) != 1 || tl.Transitions["BL-1"][0].Status != "done" {
			t.Errorf("kept transitions = %+v, want only recent done", tl.Transitions["BL-1"])
		}
		if len(tl.Transitions["BL-2"]) != 0 {
			t.Errorf("BL-2 transitions = %+v, want empty (body status: line on old closed item must not emit transition)", tl.Transitions["BL-2"])
		}
		report, _, err := LoadStats(context.Background(), cfg, "", "4w", now)
		if err != nil {
			t.Fatalf("LoadStats: %v", err)
		}
		if report.Flow.Status != stats.StatusPartial {
			t.Errorf("flow status = %q, want partial", report.Flow.Status)
		}
		if !slices.Equal(report.Flow.Closed, []int{0, 0, 0, 1}) {
			t.Errorf("closed = %v, want [0 0 0 1] (BL-2 closed before 1y bound excluded)", report.Flow.Closed)
		}
		if report.Flow.Lead == nil || report.Flow.Lead.N != 1 || report.Flow.Lead.Unknown != 1 {
			t.Errorf("lead = %+v, want n=1 unknown=1 (BL-2)", report.Flow.Lead)
		}
	})

	t.Run("commit-limit", func(t *testing.T) {
		r := newTestGitRepo(t)
		r.write("backlog.yaml", "version: 1\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\n"+
			"statuses: [{key: todo, name: To Do, category: todo}, {key: active, name: In Progress, category: active}, {key: done, name: Done, category: done}]\n")
		for i, st := range []string{"todo", "active", "done"} {
			at := now.Add(-time.Duration(10-i) * day)
			r.write("items/BL-1.md", nativeItem("BL-1", "Item", st, now.Add(-10*day), at, ""))
			r.commitAll(at, "c"+fmt.Sprint(i+1))
		}
		cfg := resolveRepoConfig(t, r.root)
		tl := loadProjectTimelines(context.Background(), cfg, timelineOptions{now: now, maxCommits: 2})["tasks"]
		if !tl.Partial || !strings.Contains(tl.Reason, "20,000") {
			t.Errorf("commit bound = partial:%v reason:%q, want partial with commit limit reason", tl.Partial, tl.Reason)
		}
		if len(tl.Transitions["BL-1"]) != 2 {
			t.Errorf("kept transitions = %+v, want 2 newest", tl.Transitions["BL-1"])
		}
	})

	t.Run("deadline", func(t *testing.T) {
		r := newTestGitRepo(t)
		r.write("backlog.yaml", "version: 1\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\n"+
			"statuses: [{key: todo, name: To Do, category: todo}, {key: done, name: Done, category: done}]\n")
		at := now.Add(-2 * day)
		r.write("items/BL-1.md", nativeItem("BL-1", "Item", "done", at, at, ""))
		r.commitAll(at, "c1")

		cfg := resolveRepoConfig(t, r.root)
		tl := loadProjectTimelines(context.Background(), cfg, timelineOptions{
			now:      now,
			deadline: time.Nanosecond,
		})["tasks"]
		if !tl.Partial || !strings.Contains(tl.Reason, "timed out") {
			t.Errorf("deadline bound = partial:%v reason:%q, want partial with timed out reason", tl.Partial, tl.Reason)
		}
		// Timed-out read must not have been cached as complete for HEAD.
		tlRetry := loadProjectTimelines(context.Background(), cfg, timelineOptions{now: now})["tasks"]
		if tlRetry.Partial {
			t.Errorf("retry after timeout = partial:%v reason:%q, want ok", tlRetry.Partial, tlRetry.Reason)
		}
	})
}

// Catches StatsWorker blocking the first frame on Git or failing to transition
// Flow from partial ("reading git timeline") to ok once the read finishes.
func TestStatsWorkerTimelinePartialThenComplete(t *testing.T) {
	r := newTestGitRepo(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour

	r.write("backlog.yaml", "version: 1\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\n"+
		"statuses: [{key: todo, name: To Do, category: todo}, {key: active, name: In Progress, category: active}, {key: done, name: Done, category: done}]\n")
	t1 := now.Add(-5 * day)
	t2 := now.Add(-3 * day)
	t3 := now.Add(-1 * day)
	r.write("items/BL-1.md", nativeItem("BL-1", "Done item", "todo", t1, t1, ""))
	r.commitAll(t1, "c1")
	r.write("items/BL-1.md", nativeItem("BL-1", "Done item", "active", t1, t2, ""))
	r.commitAll(t2, "c2")
	r.write("items/BL-1.md", nativeItem("BL-1", "Done item", "done", t1, t3, ""))
	r.commitAll(t3, "c3")

	cfg := resolveRepoConfig(t, r.root)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	snap := &Snapshot{
		Generation: 1,
		records: map[model.Ref]*record{
			{Source: "tasks", ID: "BL-1"}: {item: &model.Item{
				Ref:      model.Ref{Source: "tasks", ID: "BL-1"},
				Title:    "Done item",
				Status:   "done",
				Category: model.Done,
				Created:  t1,
				Updated:  t3,
			}},
		},
	}

	gate := make(chan struct{})
	worker := NewStatsWorkerWithClock(ctx, cfg, func() time.Time { return now })
	defer worker.Close()
	worker.timelineOpts = timelineOptions{
		now: now,
		stream: func(gctx context.Context, dir string, consume func(io.Reader) error, args ...string) error {
			select {
			case <-gate:
			case <-gctx.Done():
				return gctx.Err()
			}
			return git.Stream(gctx, dir, consume, args...)
		},
	}

	reqID := worker.Request(snap, StatsQuery{Since: "4w"})

	// First result arrives immediately while Git is blocked on gate, marked partial.
	select {
	case first := <-worker.Results():
		if first.Request != reqID || first.Error != nil {
			t.Fatalf("first result = %+v", first)
		}
		if first.Report.Flow.Status != stats.StatusPartial || first.Report.Flow.Reason != StatsTimelineLoadingReason {
			t.Fatalf("first flow = status:%q reason:%q, want partial %q", first.Report.Flow.Status, first.Report.Flow.Reason, StatsTimelineLoadingReason)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for immediate partial first frame")
	}

	// Unblock Git; wait for the completed timeline result for the same request
	// (an independent Activity refresh may publish an intermediate update first).
	close(gate)
	deadline := time.After(5 * time.Second)
	var second StatsResult
	for {
		select {
		case second = <-worker.Results():
			if second.Request != reqID || second.Error != nil {
				t.Fatalf("result = %+v", second)
			}
			if second.Report.Flow.Reason == StatsTimelineLoadingReason {
				continue
			}
		case <-deadline:
			t.Fatal("timed out waiting for completed timeline stats result")
		}
		break
	}
	if second.Report.Flow.Status != stats.StatusOK {
		t.Fatalf("second flow = status:%q reason:%q, want ok", second.Report.Flow.Status, second.Report.Flow.Reason)
	}
	if !slices.Equal(second.Report.Flow.Closed, []int{0, 0, 0, 1}) {
		t.Errorf("second closed = %v, want [0 0 0 1]", second.Report.Flow.Closed)
	}
	if second.Report.Flow.Cycle == nil || second.Report.Flow.Cycle.N != 1 || *second.Report.Flow.Cycle.P50 != 2*86400 {
		t.Errorf("second cycle = %+v, want n=1 p50=2d", second.Report.Flow.Cycle)
	}
}

// Catches StatsWorker spinning in a tight loop when a timeline read times out
// or fails, instead of publishing the partial reason once for that HEAD.
func TestStatsWorkerTimelineTimeoutNoSpin(t *testing.T) {
	r := newTestGitRepo(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour

	r.write("backlog.yaml", "version: 1\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\n"+
		"statuses: [{key: todo, name: To Do, category: todo}, {key: done, name: Done, category: done}]\n")
	t1 := now.Add(-2 * day)
	r.write("items/BL-1.md", nativeItem("BL-1", "Item", "done", t1, t1, ""))
	r.commitAll(t1, "c1")

	cfg := resolveRepoConfig(t, r.root)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	snap := &Snapshot{
		Generation: 1,
		records: map[model.Ref]*record{
			{Source: "tasks", ID: "BL-1"}: {item: &model.Item{
				Ref:      model.Ref{Source: "tasks", ID: "BL-1"},
				Title:    "Item",
				Status:   "done",
				Category: model.Done,
				Created:  t1,
				Updated:  t1,
			}},
		},
	}

	var mu sync.Mutex
	calls := 0
	worker := NewStatsWorkerWithClock(ctx, cfg, func() time.Time { return now })
	defer worker.Close()
	worker.timelineOpts = timelineOptions{
		now:      now,
		deadline: time.Nanosecond,
		stream: func(gctx context.Context, dir string, consume func(io.Reader) error, args ...string) error {
			mu.Lock()
			calls++
			mu.Unlock()
			return context.DeadlineExceeded
		},
	}

	reqID := worker.Request(snap, StatsQuery{Since: "4w"})

	// First result: immediate partial ("reading git timeline").
	select {
	case first := <-worker.Results():
		if first.Request != reqID || first.Report.Flow.Status != stats.StatusPartial || first.Report.Flow.Reason != StatsTimelineLoadingReason {
			t.Fatalf("first = %+v", first.Report.Flow)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first partial result")
	}

	// Subsequent result: partial with "read timed out", NOT spinning.
	deadline := time.After(3 * time.Second)
	for {
		select {
		case second := <-worker.Results():
			if second.Request != reqID {
				t.Fatalf("second = %+v", second)
			}
			if second.Report.Flow.Reason == StatsTimelineLoadingReason {
				continue
			}
			if second.Report.Flow.Status != stats.StatusPartial || !strings.Contains(second.Report.Flow.Reason, "timed out") {
				t.Fatalf("second = status:%q reason:%q, want partial timed out", second.Report.Flow.Status, second.Report.Flow.Reason)
			}
		case <-deadline:
			t.Fatal("timed out waiting for timed-out partial result")
		}
		break
	}

	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	gotCalls := calls
	mu.Unlock()
	if gotCalls != 1 {
		t.Fatalf("git timeline read ran %d times on timeout, want 1 (no spin loop)", gotCalls)
	}
}
