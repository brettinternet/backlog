package cli_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/cli"
	"github.com/brettinternet/backlog/internal/hooks"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/stats"
	"github.com/brettinternet/backlog/internal/testkit"
)

func statsFixture(t *testing.T) string {
	t.Helper()
	testkit.Isolate(t)
	root := t.TempDir()
	for _, d := range []string{".git", "items", "items/archive"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0700); err != nil {
			t.Fatal(err)
		}
	}
	put(t, filepath.Join(root, ".git", "config"), "[core]\n bare = false\n")
	paths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0700); err != nil {
		t.Fatal(err)
	}
	put(t, paths.ConfigFile, "me:\n  default: alice\n")
	put(t, filepath.Join(root, "backlog.yaml"),
		"version: 1\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\n"+
			"statuses:\n"+
			"  - {key: draft, name: Draft, category: backlog}\n"+
			"  - {key: todo, name: To Do, category: todo}\n"+
			"  - {key: active, name: In Progress, category: active}\n"+
			"  - {key: done, name: Done, category: done}\n")

	now := time.Now().UTC()
	ts := func(daysAgo int) string {
		return now.Add(-time.Duration(daysAgo) * 24 * time.Hour).Format(time.RFC3339)
	}
	put(t, filepath.Join(root, "items", "BL-1.md"), "---\nid: BL-1\ntitle: First\nstatus: todo\nassignees: [alice]\ncreated: "+ts(2)+"\nupdated: "+ts(2)+"\n---\n")
	put(t, filepath.Join(root, "items", "BL-2.md"), "---\nid: BL-2\ntitle: Second\nstatus: active\nassignees: [alice]\ncreated: "+ts(10)+"\nupdated: "+ts(10)+"\n---\n")
	put(t, filepath.Join(root, "items", "BL-3.md"), "---\nid: BL-3\ntitle: Closed\nstatus: done\nassignees: [alice]\ncreated: "+ts(5)+"\nupdated: "+ts(1)+"\n---\n")
	put(t, filepath.Join(root, "items", "BL-4.md"), "---\nid: BL-4\ntitle: Other\nstatus: todo\nassignees: [bob]\ncreated: "+ts(3)+"\nupdated: "+ts(3)+"\n---\n")
	put(t, filepath.Join(root, "items", "archive", "BL-5.md"), "---\nid: BL-5\ntitle: Archived\nstatus: todo\nassignees: [alice]\ncreated: "+ts(2)+"\nupdated: "+ts(2)+"\n---\n")
	return root
}

func TestStatsCLI(t *testing.T) {
	root := statsFixture(t)

	// State terms are ignored: assignee:me is:open and assignee:me return identical flow data.
	code1, out1, err1 := run("-C", root, "stats", "assignee:me is:open", "--since", "4w", "--json")
	code2, out2, err2 := run("-C", root, "stats", "assignee:me", "--since", "4w", "--json")
	if code1 != 0 || err1 != "" || code2 != 0 || err2 != "" {
		t.Fatalf("stats failed: (%d %q) (%d %q)", code1, err1, code2, err2)
	}
	var env1, env2 struct {
		SchemaVersion int          `json:"schemaVersion"`
		OK            bool         `json:"ok"`
		Command       string       `json:"command"`
		Data          stats.Report `json:"data"`
	}
	if err := json.Unmarshal([]byte(out1), &env1); err != nil {
		t.Fatalf("unmarshal 1: %v\n%s", err, out1)
	}
	if err := json.Unmarshal([]byte(out2), &env2); err != nil {
		t.Fatalf("unmarshal 2: %v\n%s", err, out2)
	}
	if !env1.OK || env1.Command != "stats" || env1.SchemaVersion != 1 {
		t.Fatalf("envelope = %+v", env1)
	}
	if env1.Data.Window.Bucket != "week" || len(env1.Data.Window.Buckets) != 4 {
		t.Errorf("window = %+v", env1.Data.Window)
	}
	if env1.Data.Flow.Query != "assignee:me" || env2.Data.Flow.Query != "assignee:me" {
		t.Errorf("applied query = %q / %q, want assignee:me", env1.Data.Flow.Query, env2.Data.Flow.Query)
	}
	if env1.Data.Flow.Open.Count != 2 || env2.Data.Flow.Open.Count != 2 {
		t.Errorf("open counts = %d / %d, want 2", env1.Data.Flow.Open.Count, env2.Data.Flow.Open.Count)
	}
	// Workflow order: Draft (0), To Do (1), In Progress (1).
	if len(env1.Data.Flow.Open.ByStatus) != 3 || env1.Data.Flow.Open.ByStatus[0].Status != "draft" || env1.Data.Flow.Open.ByStatus[1].Count != 1 || env1.Data.Flow.Open.ByStatus[2].Count != 1 {
		t.Errorf("byStatus = %+v", env1.Data.Flow.Open.ByStatus)
	}
	// Compare full flow JSON between the two calls (modulo 1s clock tick on age).
	if env1.Data.Flow.Open.Age.N != 2 || env1.Data.Flow.Open.Age.P50 == nil || env1.Data.Flow.Open.Age.P85 == nil || env1.Data.Flow.Open.Age.Max == nil {
		t.Errorf("age = %+v", env1.Data.Flow.Open.Age)
	}
	if len(env1.Data.Flow.Created) != 4 || env1.Data.Flow.Created[0]+env1.Data.Flow.Created[1]+env1.Data.Flow.Created[2]+env1.Data.Flow.Created[3] != 3 {
		t.Errorf("created = %v, want sum 3 (BL-1, BL-2, BL-3; BL-5 archived excluded)", env1.Data.Flow.Created)
	}
	// Secondary panels are unavailable with a reason.
	for name, panel := range map[string]struct{ status, reason string }{
		"reviews":  {env1.Data.Reviews.Status, env1.Data.Reviews.Reason},
		"activity": {env1.Data.Activity.Status, env1.Data.Activity.Reason},
		"agents":   {env1.Data.Agents.Status, env1.Data.Agents.Reason},
	} {
		if panel.status != stats.StatusUnavailable || panel.reason == "" {
			t.Errorf("%s = %+v, want unavailable with reason", name, panel)
		}
	}

	// --since 30d reports five week buckets.
	code30, out30, err30 := run("-C", root, "stats", "--since", "30d", "--json")
	if code30 != 0 || err30 != "" {
		t.Fatalf("30d: %d %s", code30, err30)
	}
	var env30 struct{ Data stats.Report }
	if err := json.Unmarshal([]byte(out30), &env30); err != nil {
		t.Fatal(err)
	}
	if env30.Data.Window.Bucket != "week" || len(env30.Data.Window.Buckets) != 5 {
		t.Errorf("30d window = %+v, want 5 week buckets", env30.Data.Window)
	}

	// Text output prints compact tables and unavailable panels.
	codeText, outText, errText := run("-C", root, "stats", "assignee:me")
	if codeText != 0 || errText != "" {
		t.Fatalf("text: %d %s", codeText, errText)
	}
	for _, want := range []string{"Flow · assignee:me", "To Do", "Age of open", "WEEK TO", "Reviews", "Activity", "Agents", "unavailable"} {
		if !strings.Contains(outText, want) {
			t.Errorf("text output missing %q:\n%s", want, outText)
		}
	}

	// Invalid --since exits 2 with usage reason.
	codeBad, outBad, _ := run("-C", root, "stats", "--since", "bogus", "--json")
	if codeBad != 2 || !strings.Contains(outBad, `"reason":"usage"`) {
		t.Errorf("bad since: code=%d out=%s", codeBad, outBad)
	}
}

// Catches bl stats --json and text output regressing on Agents metrics over a
// synthetic event log (sessions p50/p85/single, claim-to-done and closed per
// agent kind, handed over vs claim.transferred, tui: -> person, and pre-window
// claims having unknown claim time).
func TestStatsCLIAgents(t *testing.T) {
	testkit.Isolate(t)
	root := t.TempDir()
	for _, d := range []string{".git", "items"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0700); err != nil {
			t.Fatal(err)
		}
	}
	put(t, filepath.Join(root, ".git", "config"), "[core]\n bare = false\n")
	put(t, filepath.Join(root, "backlog.yaml"),
		"version: 1\nproject: {id: cli-agents}\ncoordination: {worklease: {}}\n"+
			"sources: [{id: tasks, type: native, path: items, prefix: BL}]\n"+
			"statuses:\n"+
			"  - {key: active, name: In Progress, category: active}\n"+
			"  - {key: done, name: Done, category: done}\n")

	now := time.Now().UTC().Truncate(time.Second)
	ts := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	for _, id := range []string{"BL-1", "BL-2", "BL-3", "BL-4"} {
		put(t, filepath.Join(root, "items", id+".md"), "---\nid: "+id+"\ntitle: "+id+"\nstatus: done\nassignees: [alice]\ncreated: "+ts(-60*24*time.Hour)+"\nupdated: "+ts(-time.Hour)+"\n---\n")
	}

	paths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}
	log := hooks.New(paths.StateDir, "cli-agents")
	if err := os.MkdirAll(log.Dir, 0700); err != nil {
		t.Fatal(err)
	}
	events := []hooks.Event{
		// BL-1: waited 2h on human-step, then single claude session, 1h claim-to-done.
		{Type: "item.readiness", Time: now.Add(-5 * time.Hour), Ref: "tasks:BL-1", Changes: map[string]hooks.Change{"readiness": {From: "ready", To: "waiting", Reason: []map[string]any{{"code": "human-step"}}}}},
		{Type: "item.readiness", Time: now.Add(-3 * time.Hour), Ref: "tasks:BL-1", Changes: map[string]hooks.Change{"readiness": {From: "waiting", To: "ready", Reason: []map[string]any{{"code": "candidate"}}}}},
		{Type: "claim.acquired", Time: now.Add(-3 * time.Hour), Ref: "tasks:BL-1", Session: &hooks.Session{ID: "s1", Agent: "claude"}},
		{Type: "item.updated", Time: now.Add(-2 * time.Hour), Ref: "tasks:BL-1", Session: &hooks.Session{ID: "s1", Agent: "claude"}, Changes: map[string]hooks.Change{"category": {From: "active", To: "done"}}},
		// BL-2: claim.transferred from sup to worker -> not handed over, 2h claim-to-done.
		{Type: "claim.acquired", Time: now.Add(-4 * time.Hour), Ref: "tasks:BL-2", Session: &hooks.Session{ID: "sup", Agent: "pi"}},
		{Type: "claim.transferred", Time: now.Add(-3 * time.Hour), Ref: "tasks:BL-2", Session: &hooks.Session{ID: "sup", Agent: "pi"}},
		{Type: "item.updated", Time: now.Add(-2 * time.Hour), Ref: "tasks:BL-2", Session: &hooks.Session{ID: "wrk", Agent: "claude"}, Changes: map[string]hooks.Change{"category": {From: "active", To: "done"}}},
		// BL-3: handed over without transfer (s3a acquired, s3b finished), tui: -> person, 30m claim-to-done.
		{Type: "claim.acquired", Time: now.Add(-90 * time.Minute), Ref: "tasks:BL-3", Session: &hooks.Session{ID: "s3a", Agent: "codex"}},
		{Type: "item.updated", Time: now.Add(-60 * time.Minute), Ref: "tasks:BL-3", Session: &hooks.Session{ID: "tui:1234"}, Changes: map[string]hooks.Change{"category": {From: "active", To: "done"}}},
		// BL-4: claimed before 7d window -> claim time unknown.
		{Type: "claim.acquired", Time: now.Add(-20 * 24 * time.Hour), Ref: "tasks:BL-4", Session: &hooks.Session{ID: "s4", Agent: "codex"}},
		{Type: "item.updated", Time: now.Add(-2 * time.Hour), Ref: "tasks:BL-4", Session: &hooks.Session{ID: "s4", Agent: "codex"}, Changes: map[string]hooks.Change{"category": {From: "active", To: "done"}}},
	}
	var b strings.Builder
	for i, e := range events {
		e.SchemaVersion = 1
		e.ID = fmt.Sprintf("01CLI%021d", i+1)
		e.Project = "cli-agents"
		e.Source = "tasks"
		e.Origin = "cli"
		e.Versions = []string{e.ID}
		line, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	put(t, filepath.Join(log.Dir, "current.jsonl"), b.String())

	code, out, errOut := run("-C", root, "stats", "--since", "7d", "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("bl stats --json failed: code=%d err=%q out=%s", code, errOut, out)
	}
	var env struct {
		OK   bool         `json:"ok"`
		Data stats.Report `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, out)
	}
	a := env.Data.Agents
	if a.Status != stats.StatusOK || a.Host == "" || a.Closed != 4 {
		t.Fatalf("agents = %+v", a)
	}
	// Session counts: [1, 2, 2, 1] -> sorted [1, 1, 2, 2] -> p50=1, p85=2, single=0.5.
	if a.Sessions == nil || *a.Sessions.P50 != 1 || *a.Sessions.P85 != 2 || math.Abs(a.Sessions.Single-0.5) > 1e-9 {
		t.Fatalf("sessions = %+v, want p50=1 p85=2 single=0.5", a.Sessions)
	}
	if a.HandedOver == nil || a.HandedOver.Count != 1 || a.HandedOver.Of != 4 {
		t.Fatalf("handedOver = %+v, want 1 of 4", a.HandedOver)
	}
	if a.Concurrency == nil || a.Concurrency.Peak != 2 || a.Concurrency.N != 3 {
		t.Fatalf("concurrency = %+v, want peak=2 n=3", a.Concurrency)
	}
	if a.HumanWait == nil || a.HumanWait.N != 1 || *a.HumanWait.P50 != 7200 {
		t.Fatalf("humanWait = %+v, want n=1 p50=7200", a.HumanWait)
	}
	byKind := map[string]stats.AgentKind{}
	for _, k := range a.Kinds {
		byKind[k.Agent] = k
	}
	if k := byKind["claude"]; k.Closed != 2 || k.ClaimToDone == nil || k.ClaimToDone.N != 2 || *k.ClaimToDone.P50 != 3600 || *k.ClaimToDone.P85 != 7200 {
		t.Errorf("claude = %+v", k)
	}
	if k := byKind["person"]; k.Closed != 1 || k.ClaimToDone == nil || k.ClaimToDone.N != 1 || *k.ClaimToDone.P50 != 1800 {
		t.Errorf("person = %+v", k)
	}
	if k := byKind["codex"]; k.Closed != 1 || k.ClaimToDone == nil || k.ClaimToDone.N != 0 || k.ClaimToDone.Unknown != 1 {
		t.Errorf("codex = %+v", k)
	}

	// Text output prints Agents header with host, sessions, handed over, and table.
	codeText, outText, errText := run("-C", root, "stats", "--since", "7d")
	if codeText != 0 || errText != "" {
		t.Fatalf("text: code=%d err=%q", codeText, errText)
	}
	for _, want := range []string{"Agents · this host (" + a.Host + ")", "Sessions per item", "Handed over", "1 of 4", "Concurrency  peak 2", "Human gate wait  p50 2h", "CLAIM TO DONE", "claude", "person", "codex"} {
		if !strings.Contains(outText, want) {
			t.Errorf("text output missing %q:\n%s", want, outText)
		}
	}
}

func TestStatsReviewsTextAndListDemandOnly(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	win, err := stats.NewWindow(now, 28*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	i64 := func(v int64) *int64 { return &v }
	report := stats.Report{
		Window: win,
		Flow:   stats.UnavailableFlow("none"),
		Reviews: stats.ReviewsPanel{
			Status: stats.StatusPartial,
			Reason: "read 120 of 340 pull requests",
			Forges: []stats.ForgeStats{{
				Name:             "github acme/app",
				Status:           stats.StatusPartial,
				Reason:           "read 120 of 340 pull requests",
				Opened:           []int{12, 8, 15, 7},
				Merged:           []int{10, 9, 12, 16},
				ClosedUnmerged:   []int{8, 4, 7, 3},
				FirstReview:      &stats.Dist{P50: i64(18000), P85: i64(172800), N: 44},
				Merge:            &stats.Dist{P50: i64(86400), P85: i64(345600), N: 47},
				Size:             &stats.Dist{P50: i64(142), P85: i64(680), N: 47},
				ChangesRequested: &stats.RatioCount{Count: 9, Of: 47},
				Unreviewed:       &stats.WaitCount{Count: 5, Oldest: i64(518400)},
				OpenHealth:       &stats.OpenPRHealth{Unreviewed: 5, ApprovedWaitingMerge: 2, FailingChecks: 3, Draft: 4},
				Bot:              &stats.BotPRCounts{Opened: 24, Merged: 3, ClosedUnmerged: 21},
				Reviewers: []stats.ReviewerStats{
					{Login: "review-bot", Bot: true, Reviewed: 52, Comments: 140, FirstReview: i64(120)},
					{Login: "bob", Me: true, Reviewed: 18, Approved: 15, ChangesRequested: 2, Comments: 31, FirstReview: i64(32400), Waiting: &stats.WaitCount{Count: 7, Oldest: i64(518400)}},
				},
				Authors: []stats.AuthorStats{
					{Login: "bob", Me: true, Open: 2, Opened: 22, Merged: 24, Merge: i64(86400), SizeP50: i64(184)},
				},
			}},
		},
		Activity: stats.UnavailableActivity(stats.NotImplementedReason),
		Agents:   stats.UnavailableAgents(stats.NotImplementedReason),
	}
	var buf bytes.Buffer
	if err := cli.WriteStats(&buf, report); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{
		"Reviews · github acme/app",
		"partial · read 120 of 340 pull requests",
		"OPENED", "MERGED", "CLOSED",
		"First review", "Merge", "PR size          p50 142  p85 680 lines",
		"Changes req      9 of 47 (19%)",
		"Unreviewed", "5 open · oldest 6d",
		"Open PRs         2 approved · 3 failing · 4 draft",
		"Closed unmerged  22 (21 bot)",
		"REVIEWER", "review-bot  bot", "bob  me", "7 · 6d",
		"AUTHOR", "OPEN", "SIZE", "184",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("reviews text output missing %q:\n%s", want, out)
		}
	}

	// AC4: bl ls must never trigger a review-stats read even when a trusted forge
	// and account are configured (whereas bl stats on the exact same project does).
	home := testkit.Isolate(t)
	root := t.TempDir()
	for _, d := range []string{".git", "backlog"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	put(t, filepath.Join(root, ".git", "config"), "[core]\n bare = false\n[remote \"origin\"]\n url = https://github.com/acme/app.git\n")
	marker := filepath.Join(t.TempDir(), "cred-called")
	paths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	put(t, paths.ConfigFile, "accounts:\n  github:\n    - name: gh\n      host: github.com\n      user: bob\n      credential: [sh, -c, 'touch \"$1\"; exit 1', sh, "+marker+"]\n")
	put(t, filepath.Join(root, "backlog.yaml"), "version: 1\nsources: [{id: tasks, type: native, path: backlog, prefix: BL}]\n")
	put(t, filepath.Join(root, "backlog", "BL-1.md"), "---\nid: BL-1\ntitle: Task\nstatus: todo\ncreated: 2026-12-20T00:00:00Z\nupdated: 2026-12-20T00:00:00Z\n---\n")

	code, stdout, stderr := run("-C", root, "ls", "--json")
	if code != 0 || stderr != "" {
		t.Fatalf("bl ls: code=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("bl ls invoked forge credential helper; must issue no stats request")
	}
	var foundStats []string
	_ = filepath.WalkDir(home, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".review-stats.json") {
			foundStats = append(foundStats, p)
		}
		return nil
	})
	if len(foundStats) != 0 {
		t.Fatalf("bl ls created review-stats cache files: %v", foundStats)
	}

	// Sanity check: bl stats on the exact same config DOES resolve the forge and invoke the credential helper.
	_, _, _ = run("-C", root, "stats", "--json")
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("bl stats did not resolve the configured forge (test would be vacuous): %v", err)
	}
}

// Catches bl stats --json missing or miscomputing timeline-backed Flow fields
// (closed, canceled, lead, cycle with unknown-never-zero, inStatus, pastP85,
// and forecast omission / slow-rate-zero rules).
func TestStatsCLIFlowTimelineJSON(t *testing.T) {
	testkit.Isolate(t)
	root := t.TempDir()
	gitCmd := func(at time.Time, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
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
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	gitCmd(time.Time{}, "init", "-b", "main")
	if err := os.MkdirAll(filepath.Join(root, "items"), 0o700); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(root, "backlog.yaml"),
		"version: 1\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\n"+
			"statuses:\n"+
			"  - {key: todo, name: To Do, category: todo}\n"+
			"  - {key: active, name: In Progress, category: active}\n"+
			"  - {key: done, name: Done, category: done}\n"+
			"  - {key: canceled, name: Canceled, category: canceled}\n")

	now := time.Now().UTC().Truncate(time.Second)
	day := 24 * time.Hour
	writeItem := func(id, status string, created, updated time.Time) {
		put(t, filepath.Join(root, "items", id+".md"),
			fmt.Sprintf("---\nid: %s\ntitle: %s\nstatus: %s\ncreated: %s\nupdated: %s\n---\n",
				id, id, status, created.Format(time.RFC3339), updated.Format(time.RFC3339)))
	}

	// Build 4-week history with closed counts [0, 1, 1, 2] -> median=1, slow(p15)=0!
	tStart := now.Add(-25 * day)
	writeItem("BL-1", "todo", now.Add(-20*day), now.Add(-20*day))
	writeItem("BL-2", "todo", now.Add(-14*day), now.Add(-14*day))
	writeItem("BL-3", "todo", now.Add(-5*day), now.Add(-5*day))
	writeItem("BL-4", "todo", now.Add(-4*day), now.Add(-4*day))
	writeItem("BL-5", "todo", now.Add(-6*day), now.Add(-6*day))
	writeItem("BL-6", "todo", now.Add(-3*day), now.Add(-3*day))
	gitCmd(tStart, "add", "-A")
	gitCmd(tStart, "commit", "-m", "c1: initial")

	writeItem("BL-1", "active", now.Add(-20*day), now.Add(-18*day))
	writeItem("BL-2", "active", now.Add(-14*day), now.Add(-12*day))
	writeItem("BL-4", "active", now.Add(-4*day), now.Add(-3*day))
	writeItem("BL-5", "active", now.Add(-6*day), now.Add(-5*day))
	gitCmd(now.Add(-18*day), "add", "-A")
	gitCmd(now.Add(-18*day), "commit", "-m", "c2: active")

	writeItem("BL-1", "done", now.Add(-20*day), now.Add(-17*day))
	writeItem("BL-2", "canceled", now.Add(-14*day), now.Add(-10*day))
	writeItem("BL-3", "done", now.Add(-5*day), now.Add(-2*day))
	writeItem("BL-4", "done", now.Add(-4*day), now.Add(-2*day))
	gitCmd(now.Add(-2*day), "add", "-A")
	gitCmd(now.Add(-2*day), "commit", "-m", "c3: close")

	// 4w window: full Flow metrics + forecast median-only (slow rate == 0).
	code, out, stderr := run("-C", root, "stats", "--since", "4w", "--json")
	if code != 0 || stderr != "" {
		t.Fatalf("stats 4w failed: %d %s", code, stderr)
	}
	var env struct {
		Data stats.Report `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, out)
	}
	f := env.Data.Flow
	if f.Status != stats.StatusOK {
		t.Fatalf("flow status = %q reason=%q, want ok", f.Status, f.Reason)
	}
	if !slices.Equal(f.Closed, []int{0, 1, 1, 2}) {
		t.Errorf("closed = %v, want [0 1 1 2]", f.Closed)
	}
	if !slices.Equal(f.Canceled, []int{0, 0, 1, 0}) {
		t.Errorf("canceled = %v, want [0 0 1 0]", f.Canceled)
	}
	if f.Lead == nil || f.Lead.N != 4 || f.Lead.Unknown != 0 || f.Lead.P50 == nil || f.Lead.P85 == nil {
		t.Errorf("lead = %+v, want n=4 unknown=0", f.Lead)
	}
	if f.Cycle == nil || f.Cycle.N != 3 || f.Cycle.Unknown != 1 || *f.Cycle.P50 != 86400 || *f.Cycle.P85 != 2*86400 {
		t.Errorf("cycle = %+v, want n=3 unknown=1 p50=1d p85=2d", f.Cycle)
	}
	if len(f.InStatus) == 0 {
		t.Errorf("inStatus empty, want todo and active")
	}
	if f.PastP85 == nil || *f.PastP85 != 1 {
		t.Errorf("pastP85 = %v, want 1 (BL-5)", f.PastP85)
	}
	// 2 open items, weekly closed [0, 1, 1, 2] -> median rate=1 (2w), slow rate=0 (omitted).
	if f.Forecast == nil || f.Forecast.Open != 2 || f.Forecast.Rate != 1 || f.Forecast.Weeks != 2 || f.Forecast.RateSlow != 0 || f.Forecast.WeeksSlow != 0 {
		t.Errorf("forecast = %+v, want open=2 rate=1 weeks=2 slow omitted", f.Forecast)
	}
	if strings.Contains(out, `"weeksSlow"`) || strings.Contains(out, `"rateSlow"`) {
		t.Errorf("slow forecast fields should be omitted when slow rate is 0:\n%s", out)
	}

	// 7d window (< 4 week buckets): forecast must be omitted.
	code7, out7, err7 := run("-C", root, "stats", "--since", "7d", "--json")
	if code7 != 0 || err7 != "" {
		t.Fatalf("stats 7d failed: %d %s", code7, err7)
	}
	var env7 struct {
		Data stats.Report `json:"data"`
	}
	if err := json.Unmarshal([]byte(out7), &env7); err != nil {
		t.Fatal(err)
	}
	if env7.Data.Flow.Forecast != nil {
		t.Errorf("7d forecast = %+v, want nil (< 4 week buckets)", env7.Data.Flow.Forecast)
	}
}

// Catches bl stats --json and text output regressing on Activity metrics over a
// generated Git repository with .mailmap, binary files, user.email ("me"), and
// commit-count author sorting (never sorting by lines).
func TestStatsCLIActivityMailmapBinaryAndText(t *testing.T) {
	testkit.Isolate(t)
	root := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)
	day := 24 * time.Hour

	gitCmd := func(at time.Time, authorName, authorEmail string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root, "-c", "commit.gpgSign=false"}, args...)...)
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

	gitCmd(time.Time{}, "Init", "init@example.com", "init", "-b", "main")
	gitCmd(time.Time{}, "Init", "init@example.com", "config", "user.email", "bob@example.com")
	gitCmd(time.Time{}, "Init", "init@example.com", "config", "user.name", "Bob")

	if err := os.MkdirAll(filepath.Join(root, "items"), 0o700); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(root, "backlog.yaml"),
		"version: 1\nproject: {id: actdemo}\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\n"+
			"statuses: [{key: todo, name: To Do, category: todo}, {key: done, name: Done, category: done}]\n")
	put(t, filepath.Join(root, ".mailmap"), "Bob <bob@example.com> <bob-alias@example.com>\n")
	put(t, filepath.Join(root, "code.txt"), "a\nb\nc\n")
	if err := os.WriteFile(filepath.Join(root, "img.bin"), []byte{0x00, 0x01, 0x02, 0xff}, 0o600); err != nil {
		t.Fatal(err)
	}
	gitCmd(now.Add(-10*day), "Bob Alias", "bob-alias@example.com", "add", "backlog.yaml", ".mailmap", "code.txt", "img.bin")
	gitCmd(now.Add(-10*day), "Bob Alias", "bob-alias@example.com", "commit", "-m", "c1: bob alias + binary")

	put(t, filepath.Join(root, "code.txt"), "a\nb-mod\nc\nd\n")
	gitCmd(now.Add(-2*day), "Bob", "bob@example.com", "add", "code.txt")
	gitCmd(now.Add(-2*day), "Bob", "bob@example.com", "commit", "-m", "c2: bob edit")

	// Alice has 1 commit with 30 lines (more lines than Bob, fewer commits -> must sort AFTER Bob).
	var lines strings.Builder
	for i := range 30 {
		fmt.Fprintf(&lines, "line %d\n", i)
	}
	put(t, filepath.Join(root, "alice.txt"), lines.String())
	gitCmd(now.Add(-1*day), "Alice", "alice@example.com", "add", "alice.txt")
	gitCmd(now.Add(-1*day), "Alice", "alice@example.com", "commit", "-m", "c3: alice large commit")

	code, out, stderr := run("-C", root, "stats", "--since", "4w", "--json")
	if code != 0 || stderr != "" {
		t.Fatalf("stats json failed: %d %s", code, stderr)
	}
	var env struct {
		Data stats.Report `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, out)
	}
	act := env.Data.Activity
	if act.Status != stats.StatusOK || len(act.Repos) != 1 {
		t.Fatalf("activity = %+v", act)
	}
	repo := act.Repos[0]
	if repo.Branch != "main" {
		t.Errorf("branch = %q, want main", repo.Branch)
	}
	// Total commits = 3; binary file added 0 lines; c1 added backlog.yaml(4)+.mailmap(1)+code.txt(3)=8,
	// c2 added 2 removed 1, c3 added 30 removed 0 -> total added = 40, removed = 1.
	totalCommits, totalAdded, totalRemoved := 0, 0, 0
	for i := range repo.Commits {
		totalCommits += repo.Commits[i]
		totalAdded += repo.Added[i]
		totalRemoved += repo.Removed[i]
	}
	if totalCommits != 3 || totalAdded != 40 || totalRemoved != 1 {
		t.Errorf("bucket totals = commits:%d +%d -%d, want 3 +40 -1", totalCommits, totalAdded, totalRemoved)
	}
	if len(repo.Authors) != 2 {
		t.Fatalf("authors = %+v, want 2 mailmap-resolved authors", repo.Authors)
	}
	// Bob (2 commits, 2 active days, share 2/3, +10 -1, me=true) MUST precede Alice (1 commit, 1 active day, share 1/3, +30 -0).
	if repo.Authors[0].Name != "Bob" || !repo.Authors[0].Me || repo.Authors[0].Commits != 2 || repo.Authors[0].ActiveDays != 2 || repo.Authors[0].Share < 0.66 || repo.Authors[0].Share > 0.67 || repo.Authors[0].Added != 10 || repo.Authors[0].Removed != 1 {
		t.Errorf("authors[0] = %+v, want Bob me commits=2 activeDays=2 share~0.67 +10 -1", repo.Authors[0])
	}
	if repo.Authors[1].Name != "Alice" || repo.Authors[1].Me || repo.Authors[1].Commits != 1 || repo.Authors[1].ActiveDays != 1 || repo.Authors[1].Share < 0.33 || repo.Authors[1].Share > 0.34 || repo.Authors[1].Added != 30 || repo.Authors[1].Removed != 0 {
		t.Errorf("authors[1] = %+v, want Alice commits=1 activeDays=1 share~0.33 +30 -0", repo.Authors[1])
	}
	if len(repo.Areas) != 1 || repo.Areas[0].Path != "." || repo.Areas[0].Commits != 3 || repo.Areas[0].Added != 40 || repo.Areas[0].Removed != 1 {
		t.Errorf("areas = %+v, want [{Path:. Commits:3 Added:40 Removed:1}]", repo.Areas)
	}

	// Text output includes Activity header with branch, bucket table, author table with DAYS & "me", and AREA table.
	codeT, outT, errT := run("-C", root, "stats", "--since", "4w")
	if codeT != 0 || errT != "" {
		t.Fatalf("stats text failed: %d %s", codeT, errT)
	}
	for _, want := range []string{"Activity · main", "3 commits", "COMMITS", "DAYS", "ADDED", "REMOVED", "Bob  me", "Alice", "AREA"} {
		if !strings.Contains(outT, want) {
			t.Errorf("text output missing %q:\n%s", want, outT)
		}
	}
}

// Catches bl stats --json and text output regressing on Flow proof metrics
// (observed kinds/share and derived proved share/unknown).
func TestStatsCLIFlowProofJSONAndText(t *testing.T) {
	testkit.Isolate(t)
	root := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)
	day := 24 * time.Hour

	gitRun := func(at time.Time, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		env := append(os.Environ(),
			"GIT_AUTHOR_NAME=Tester",
			"GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=Tester",
			"GIT_COMMITTER_EMAIL=tester@example.com",
		)
		if !at.IsZero() {
			ts := at.Format(time.RFC3339)
			env = append(env, "GIT_AUTHOR_DATE="+ts, "GIT_COMMITTER_DATE="+ts)
		}
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	gitRun(time.Time{}, "init", "-b", "main")
	if err := os.MkdirAll(filepath.Join(root, "items"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfgYAML := "version: 1\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\n" +
		"statuses: [{key: todo, name: To Do, category: todo}, {key: active, name: In Progress, category: active}, {key: done, name: Done, category: done}]\n"
	if err := os.WriteFile(filepath.Join(root, "backlog.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "app.go"), []byte("package app\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitRun(now.Add(-5*day), "add", "-A")
	gitRun(now.Add(-5*day), "commit", "-m", "init")

	gitRun(now.Add(-2*day), "checkout", "-b", "bl-1-proof")
	if err := os.WriteFile(filepath.Join(root, "app.go"), []byte("package app\n// bl-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitRun(now.Add(-2*day), "add", "app.go")
	gitRun(now.Add(-2*day), "commit", "-m", "BL-1 work")
	head := gitRun(now.Add(-2*day), "rev-parse", "HEAD")
	gitRun(now.Add(-2*day), "checkout", "main")

	write := func(id, ev1, ev2 string) {
		body := fmt.Sprintf("---\nid: %s\ntitle: %s\nstatus: done\ncreated: %s\nupdated: %s\n---\n\n## Acceptance Criteria\n\n- [x] First\n  Evidence: %s\n- [x] Second\n  Evidence: %s\n- [x] Human: sign off\n- [ ] Unchecked\n",
			id, id, now.Add(-4*day).Format(time.RFC3339), now.Add(-1*day).Format(time.RFC3339), ev1, ev2)
		if err := os.WriteFile(filepath.Join(root, "items", id+".md"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// BL-1: linked branch, 2 ran current -> proved (1/1).
	write("BL-1", fmt.Sprintf("ran %s: go test ./...", head[:12]), fmt.Sprintf("ran %s: task ci", head[:12]))
	// BL-2: no linked branch, 1 claimed + 1 missing -> unknown (1 unknown, never unproved).
	write("BL-2", "manual check", "")
	gitRun(now.Add(-1*day), "add", "items/")
	gitRun(now.Add(-1*day), "commit", "-m", "close BL-1 and BL-2")

	code, out, stderr := run("-C", root, "stats", "--since", "4w", "--json")
	if code != 0 || stderr != "" {
		t.Fatalf("stats --json failed: %d %s", code, stderr)
	}
	var env struct {
		Data stats.Report `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, out)
	}
	p := env.Data.Flow.Proof
	if p == nil {
		t.Fatalf("expected data.flow.proof in JSON:\n%s", out)
	}
	if !slices.Equal(p.Observed.Ran, []int{0, 0, 0, 2}) || !slices.Equal(p.Observed.Claimed, []int{0, 0, 0, 1}) || !slices.Equal(p.Observed.Missing, []int{0, 0, 0, 1}) {
		t.Errorf("observed = %+v, want ran:[0 0 0 2] claimed:[0 0 0 1] missing:[0 0 0 1]", p.Observed)
	}
	if p.Observed.Share == nil || *p.Observed.Share != 0.5 {
		t.Errorf("observed.share = %v, want 0.5", p.Observed.Share)
	}
	if p.Proved.Status != stats.StatusOK || !slices.Equal(p.Proved.Current, []int{0, 0, 0, 1}) || !slices.Equal(p.Proved.Of, []int{0, 0, 0, 1}) || !slices.Equal(p.Proved.Unknown, []int{0, 0, 0, 1}) {
		t.Errorf("proved = %+v, want ok current:[0 0 0 1] of:[0 0 0 1] unknown:[0 0 0 1]", p.Proved)
	}
	if p.Proved.Share == nil || *p.Proved.Share != 1.0 {
		t.Errorf("proved.share = %v, want 1.0", p.Proved.Share)
	}

	codeT, outT, errT := run("-C", root, "stats", "--since", "4w")
	if codeT != 0 || errT != "" {
		t.Fatalf("stats text failed: %d %s", codeT, errT)
	}
	if !strings.Contains(outT, "Proof") || !strings.Contains(outT, "ran 50% (2/4)") || !strings.Contains(outT, "proved 100% (1 unknown)") {
		t.Errorf("stats text missing Proof line:\n%s", outT)
	}
}
