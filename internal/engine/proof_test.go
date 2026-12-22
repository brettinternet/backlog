package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/changes"
	"github.com/brettinternet/backlog/internal/git"
	"github.com/brettinternet/backlog/internal/hooks"
	"github.com/brettinternet/backlog/internal/itemjson"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/testkit"
)

func initProofTestRepo(t *testing.T) (string, func(args ...string) string) {
	t.Helper()
	testkit.Isolate(t)
	repo := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{
			"-C", repo,
			"-c", "user.name=Tester",
			"-c", "user.email=tester@example.com",
			"-c", "commit.gpgSign=false",
		}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-b", "main")
	if err := os.MkdirAll(filepath.Join(repo, "backlog", "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "backlog.yaml"), "sources:\n  - id: tasks\n    type: native\n    path: backlog\n")
	writeFile(t, filepath.Join(repo, "app.go"), "package app\n\nfunc V() int { return 1 }\n")
	runGit("add", ".")
	runGit("commit", "-m", "initial")
	return repo, runGit
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Catches regressions in every row of the docs/proof.md state table over a
// generated Git repository: open branch head, earlier commit with only item
// files changed (including git.autoCommit), earlier commit with non-item
// changes, default-branch commit containing landed commit, two-parent merge
// commit M^2 vs earlier branch commit, commit in no linked change, and
// commitless evidence. Also records every Git invocation to verify bounded
// ancestor/diff checks.
func TestDeriveEvidenceStateGeneratedRepo(t *testing.T) {
	repo, runGit := initProofTestRepo(t)
	ctx := context.Background()

	// Unrelated commit on an unrelated branch (not linked to BL-1 or BL-2).
	runGit("checkout", "-b", "other-work")
	writeFile(t, filepath.Join(repo, "other.txt"), "other\n")
	runGit("add", "other.txt")
	runGit("commit", "-m", "unrelated work")
	unrelatedSHA := runGit("rev-parse", "HEAD")

	// Open branch for BL-1:
	//   c1: changes app.go
	//   c2: changes only backlog/tasks/BL-1.md (simulates manual or git.autoCommit item commit)
	//   c3: changes app.go again -> c1 and c2 become stale relative to c3
	//   c4: changes only backlog/tasks/BL-1.md -> c3 stays current relative to c4!
	runGit("checkout", "main")
	runGit("checkout", "-b", "bl-1-open-feature")
	writeFile(t, filepath.Join(repo, "app.go"), "package app\n\nfunc V() int { return 2 }\n")
	runGit("add", "app.go")
	runGit("commit", "-m", "feat: step 1")
	openC1 := runGit("rev-parse", "HEAD")

	writeFile(t, filepath.Join(repo, "backlog", "tasks", "BL-1.md"), "---\nid: BL-1\ntitle: Open feature\nstatus: in-progress\n---\n")
	runGit("add", "backlog/tasks/BL-1.md")
	runGit("commit", "-m", "chore(backlog): autoCommit BL-1")
	openC2 := runGit("rev-parse", "HEAD")

	// Verify openC1 is current while only item files changed between openC1 and openC2.
	paths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := project.Resolve(paths, repo, nil)
	if err != nil {
		t.Fatal(err)
	}
	item1 := model.Item{Ref: model.Ref{Source: "tasks", ID: "BL-1"}, Title: "Open feature"}
	o := ChangesOptions(cfg)[cfg.Project.ID]
	d := changes.LoadLocal(ctx, o, changes.Data{})
	linked1 := LinkChanges(cfg, []model.Item{item1}, &changes.State{Projects: map[string]changes.Data{cfg.Project.ID: d}})[item1.Ref]
	if len(linked1) != 1 {
		t.Fatalf("expected 1 linked change for BL-1, got %d", len(linked1))
	}

	var recorded [][]string
	recRun := func(ctx context.Context, dir string, args ...string) ([]byte, error) {
		recorded = append(recorded, slices.Clone(args))
		return git.Run(ctx, dir, args...)
	}
	deriver := newEvidenceStateDeriver(linked1, d.Landed, ProjectItemDirs(cfg), recRun)

	// Head match: current with 0 Git calls.
	if st, r := deriver.derive(ctx, model.ShortCommit(openC2)); st != model.EvidenceCurrent || r != "" {
		t.Fatalf("open head: got (%q, %q), want (current, \"\")", st, r)
	}
	if len(recorded) != 0 {
		t.Fatalf("head match should start 0 git processes, started: %v", recorded)
	}

	// Earlier commit with only item files changed since (git.autoCommit case): current.
	if st, r := deriver.derive(ctx, model.ShortCommit(openC1)); st != model.EvidenceCurrent || r != "" {
		t.Fatalf("earlier commit with only item files changed: got (%q, %q), want (current, \"\")", st, r)
	}
	// Verify only bounded ancestor + diff --name-only calls ran.
	for _, args := range recorded {
		if args[0] != "merge-base" && args[0] != "diff" {
			t.Fatalf("unexpected git subcommand %v", args)
		}
	}

	// Now commit a non-item file on bl-1-open-feature: openC1 and openC2 must become stale.
	writeFile(t, filepath.Join(repo, "app.go"), "package app\n\nfunc V() int { return 3 }\n")
	runGit("add", "app.go")
	runGit("commit", "-m", "feat: step 2")
	openC3 := runGit("rev-parse", "HEAD")

	d = changes.LoadLocal(ctx, o, changes.Data{})
	linked1 = LinkChanges(cfg, []model.Item{item1}, &changes.State{Projects: map[string]changes.Data{cfg.Project.ID: d}})[item1.Ref]
	recorded = nil
	deriver = newEvidenceStateDeriver(linked1, d.Landed, ProjectItemDirs(cfg), recRun)

	if st, r := deriver.derive(ctx, model.ShortCommit(openC3)); st != model.EvidenceCurrent || r != "" {
		t.Fatalf("new open head: got (%q, %q), want (current, \"\")", st, r)
	}
	if st, r := deriver.derive(ctx, model.ShortCommit(openC1)); st != model.EvidenceStale || r != "" {
		t.Fatalf("earlier commit after non-item change: got (%q, %q), want (stale, \"\")", st, r)
	}
	if st, r := deriver.derive(ctx, model.ShortCommit(unrelatedSHA)); st != model.EvidenceUnknown || r != "not-in-change" {
		t.Fatalf("unrelated commit: got (%q, %q), want (unknown, not-in-change)", st, r)
	}
	if st, r := deriver.derive(ctx, ""); st != model.EvidenceUnknown || r != "no-commit" {
		t.Fatalf("no commit: got (%q, %q), want (unknown, no-commit)", st, r)
	}

	// Memoization check: repeating openC1 starts no additional Git processes.
	beforeCount := len(recorded)
	if st, _ := deriver.derive(ctx, model.ShortCommit(openC1)); st != model.EvidenceStale {
		t.Fatalf("cached openC1: got %q, want stale", st)
	}
	if len(recorded) != beforeCount {
		t.Fatalf("repeated commit check started %d extra git processes", len(recorded)-beforeCount)
	}

	// Two-parent local merge commit for BL-2:
	//   branch bl-2-merged has f1 -> f2 (M^2)
	//   merged into main with --no-ff -> M
	//   then main advances with postMerge -> default-branch commit containing M
	//   delete branch bl-2-merged so only the landed merge commit links BL-2.
	runGit("checkout", "main")
	runGit("checkout", "-b", "bl-2-merged")
	writeFile(t, filepath.Join(repo, "feat2.go"), "package app\n\nfunc F2() int { return 1 }\n")
	runGit("add", "feat2.go")
	runGit("commit", "-m", "feat2: part 1")
	branchF1 := runGit("rev-parse", "HEAD")

	writeFile(t, filepath.Join(repo, "feat2.go"), "package app\n\nfunc F2() int { return 2 }\n")
	runGit("add", "feat2.go")
	runGit("commit", "-m", "feat2: part 2")
	branchF2 := runGit("rev-parse", "HEAD")

	runGit("checkout", "main")
	runGit("merge", "--no-ff", "bl-2-merged", "-m", "Merge branch 'bl-2-merged'")
	mergeM := runGit("rev-parse", "HEAD")
	runGit("branch", "-d", "bl-2-merged")

	writeFile(t, filepath.Join(repo, "after.txt"), "after merge\n")
	runGit("add", "after.txt")
	runGit("commit", "-m", "chore: after merge")
	postMergeMain := runGit("rev-parse", "HEAD")

	item2 := model.Item{Ref: model.Ref{Source: "tasks", ID: "BL-2"}, Title: "Merged feature"}
	d = changes.LoadLocal(ctx, o, changes.Data{})
	linked2 := LinkChanges(cfg, []model.Item{item2}, &changes.State{Projects: map[string]changes.Data{cfg.Project.ID: d}})[item2.Ref]
	if len(linked2) != 1 || linked2[0].Stage != changes.StageLanded {
		t.Fatalf("expected 1 landed change for BL-2, got %+v", linked2)
	}

	recorded = nil
	deriver2 := newEvidenceStateDeriver(linked2, d.Landed, ProjectItemDirs(cfg), recRun)

	// Landed merge commit itself: current, 0 Git calls.
	if st, r := deriver2.derive(ctx, model.ShortCommit(mergeM)); st != model.EvidenceCurrent || r != "" {
		t.Fatalf("merge commit M: got (%q, %q), want (current, \"\")", st, r)
	}
	// Default-branch commit containing M: current, 0 Git calls (from d.Landed).
	if st, r := deriver2.derive(ctx, model.ShortCommit(postMergeMain)); st != model.EvidenceCurrent || r != "" {
		t.Fatalf("default-branch commit containing M: got (%q, %q), want (current, \"\")", st, r)
	}
	if len(recorded) != 0 {
		t.Fatalf("in-memory landed checks should start 0 git processes, started: %v", recorded)
	}

	// Second parent M^2 (branchF2): current.
	if st, r := deriver2.derive(ctx, model.ShortCommit(branchF2)); st != model.EvidenceCurrent || r != "" {
		t.Fatalf("M^2 (branchF2): got (%q, %q), want (current, \"\")", st, r)
	}
	// Earlier branch commit branchF1: stale.
	if st, r := deriver2.derive(ctx, model.ShortCommit(branchF1)); st != model.EvidenceStale || r != "" {
		t.Fatalf("earlier branch commit branchF1: got (%q, %q), want (stale, \"\")", st, r)
	}
	// Unrelated commit: unknown with not-in-change.
	if st, r := deriver2.derive(ctx, model.ShortCommit(unrelatedSHA)); st != model.EvidenceUnknown || r != "not-in-change" {
		t.Fatalf("unrelated commit on landed item: got (%q, %q), want (unknown, not-in-change)", st, r)
	}
	for _, args := range recorded {
		if args[0] != "merge-base" && args[0] != "rev-list" && args[0] != "diff" {
			t.Fatalf("unexpected git subcommand %v", args)
		}
	}
}

// Catches an unknown or stale linked change reading as current, and an item
// with no linked change reporting a state instead of kind-only.
func TestDeriveEvidenceStateUnknownStaleAndNoChange(t *testing.T) {
	ctx := context.Background()
	item := model.Item{
		Ref:   model.Ref{Source: "tasks", ID: "BL-9"},
		Title: "Edge cases",
		Criteria: []model.Criterion{
			{Text: "ran check", Checked: true, Evidence: "ran 111111111111: go test ./..."},
			{Text: "claimed check", Checked: true, Evidence: "claimed 222222222222: verified"},
		},
	}

	// 1. No linked change -> kind without state, summary counts ran/claimed with state counts at 0.
	res := buildItemProof(ctx, item, nil, nil, nil, nil, nil, false, nil)
	if len(res.Entries) != 2 {
		t.Fatalf("entries len=%d, want 2", len(res.Entries))
	}
	for _, e := range res.Entries {
		if e.Proof == nil || e.Proof.State != "" || e.Proof.Reason != "" {
			t.Fatalf("no linked change should omit state/reason: %+v", e.Proof)
		}
	}
	if res.Summary.Ran != 1 || res.Summary.Claimed != 1 || res.Summary.Current != 0 || res.Summary.Stale != 0 || res.Summary.Unknown != 0 {
		t.Fatalf("unexpected no-change summary: %+v", res.Summary)
	}

	// 2. Linked change that is itself unknown -> evidence is unknown with that reason.
	unknownChange := []changes.Change{{
		ID:     "ref:https://github.com/acme/app/pull/42",
		Stage:  changes.StagePR,
		State:  changes.StateUnknown,
		Reason: "pull request not in forge data",
		Head:   "1111111111110000000000000000000000000000",
	}}
	res = buildItemProof(ctx, item, unknownChange, nil, nil, nil, nil, false, nil)
	if res.Entries[0].Proof.State != model.EvidenceUnknown || res.Entries[0].Proof.Reason != "pull request not in forge data" {
		t.Fatalf("unknown change: got %+v", res.Entries[0].Proof)
	}

	// 3. Linked change that is itself stale -> evidence is unknown with that reason (never current).
	staleChange := []changes.Change{{
		ID:     "pr:https://github.com/acme/app/pull/43",
		Stage:  changes.StagePR,
		State:  changes.StateStale,
		Reason: "github acme/app refresh failed: 503",
		Head:   "1111111111110000000000000000000000000000",
	}}
	res = buildItemProof(ctx, item, staleChange, nil, nil, nil, nil, false, nil)
	if res.Entries[0].Proof.State != model.EvidenceUnknown || res.Entries[0].Proof.Reason != "github acme/app refresh failed: 503" {
		t.Fatalf("stale change: got %+v", res.Entries[0].Proof)
	}

	// 4. Multiple linked changes: current > stale > unknown, and unknown change reason beats not-in-change.
	multi := []changes.Change{
		{ID: "branch:other", Stage: changes.StageBranch, State: changes.StateOpen, Head: "9999999999990000000000000000000000000000"},
		staleChange[0],
	}
	res = buildItemProof(ctx, item, multi, nil, nil, nil, nil, false, nil)
	if res.Entries[1].Proof.State != model.EvidenceUnknown || res.Entries[1].Proof.Reason != "github acme/app refresh failed: 503" {
		t.Fatalf("multi-change unknown preference: got %+v", res.Entries[1].Proof)
	}
}

// Catches bl show / MCP show issuing remote forge HTTP requests or loading
// changes when no entry has a commit stamp.
func TestShowProofOfflineNoForgeNetworkRequests(t *testing.T) {
	repo, runGit := initProofTestRepo(t)
	ctx := context.Background()

	runGit("checkout", "-b", "bl-5-offline")
	writeFile(t, filepath.Join(repo, "app.go"), "package app\n\nfunc V() int { return 5 }\n")
	runGit("add", "app.go")
	runGit("commit", "-m", "feat: offline")
	headSHA := runGit("rev-parse", "HEAD")

	// Set up a mock HTTP forge server that fails the test on ANY request.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected remote forge HTTP request during ShowProof: %s %s", r.Method, r.URL.Path)
		http.Error(w, "forbidden", http.StatusInternalServerError)
	}))
	defer srv.Close()

	paths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := project.Resolve(paths, repo, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Changes.Forges = []project.ForgeConfig{{Type: "github", Host: strings.TrimPrefix(srv.URL, "http://"), Repo: "acme/app"}}

	// Case 1: Entry without commit stamp -> skips change loading completely, no state set.
	itemUnstamped := model.Item{
		Ref:      model.Ref{Source: "tasks", ID: "BL-5"},
		Criteria: []model.Criterion{{Text: "manual", Checked: true, Evidence: "verified manually"}},
	}
	detailUnstamped := itemjson.NewDetail(itemUnstamped, "")
	ShowProof(ctx, cfg, itemUnstamped, &detailUnstamped)
	if detailUnstamped.Criteria[0].Proof.State != "" {
		t.Fatalf("unstamped show should skip change loading, got state=%q", detailUnstamped.Criteria[0].Proof.State)
	}

	// Case 2: Entry with commit stamp -> derives state from local Git without hitting forge server.
	itemStamped := model.Item{
		Ref: model.Ref{Source: "tasks", ID: "BL-5"},
		Criteria: []model.Criterion{
			{Text: "auto", Checked: true, Evidence: "ran " + model.ShortCommit(headSHA) + ": go test ./..."},
			{Text: "manual", Checked: true, Evidence: "verified manually"},
		},
	}
	detailStamped := itemjson.NewDetail(itemStamped, "")
	ShowProof(ctx, cfg, itemStamped, &detailStamped)
	if detailStamped.Criteria[0].Proof.State != model.EvidenceCurrent {
		t.Fatalf("stamped show: got %+v, want current", detailStamped.Criteria[0].Proof)
	}
	if detailStamped.Criteria[1].Proof.State != model.EvidenceUnknown || detailStamped.Criteria[1].Proof.Reason != "no-commit" {
		t.Fatalf("unstamped sibling on stamped show: got %+v, want unknown/no-commit", detailStamped.Criteria[1].Proof)
	}
}

// Catches false independent marks (implementing session, empty recording
// session, no implementing session, missing events) and ensures session IDs
// and hostnames are never published in ProofResult.
func TestIndependentVerifierMark(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	item := model.Item{
		Ref:   model.Ref{Source: "tasks", ID: "BL-7"},
		Title: "Independent check",
		Criteria: []model.Criterion{
			{Text: "AC 1: verified by reviewer", Checked: true, Evidence: "ran 111111111111: go test ./a"},
			{Text: "AC 2: verified by implementer", Checked: true, Evidence: "ran 111111111111: go test ./b"},
			{Text: "AC 3: verified without session", Checked: true, Evidence: "claimed 111111111111: manual"},
		},
	}

	cBefore := []model.Criterion{
		{Text: "AC 1: verified by reviewer"},
		{Text: "AC 2: verified by implementer"},
		{Text: "AC 3: verified without session"},
	}
	cAfterImpl := []model.Criterion{
		{Text: "AC 1: verified by reviewer"},
		{Text: "AC 2: verified by implementer", Checked: true, Evidence: "ran 111111111111: go test ./b"},
		{Text: "AC 3: verified without session"},
	}
	cAfterVerifier := []model.Criterion{
		{Text: "AC 1: verified by reviewer", Checked: true, Evidence: "ran 111111111111: go test ./a"},
		{Text: "AC 2: verified by implementer", Checked: true, Evidence: "ran 111111111111: go test ./b"},
		{Text: "AC 3: verified without session"},
	}
	cAfterAnon := []model.Criterion{
		{Text: "AC 1: verified by reviewer", Checked: true, Evidence: "ran 111111111111: go test ./a"},
		{Text: "AC 2: verified by implementer", Checked: true, Evidence: "ran 111111111111: go test ./b"},
		{Text: "AC 3: verified without session", Checked: true, Evidence: "claimed 111111111111: manual"},
	}

	events := []hooks.Event{
		{
			ID: "01", Type: "claim.acquired", Time: now, Ref: "tasks:BL-7",
			Session: &hooks.Session{ID: "impl-session-secret", Host: "impl-host.local"},
		},
		{
			ID: "02", Type: "item.updated", Time: now.Add(time.Minute), Ref: "tasks:BL-7",
			Session: &hooks.Session{ID: "impl-session-secret", Host: "impl-host.local"},
			Changes: map[string]hooks.Change{"criteria": {From: cBefore, To: cAfterImpl}},
		},
		{
			ID: "03", Type: "item.updated", Time: now.Add(2 * time.Minute), Ref: "tasks:BL-7",
			Session: &hooks.Session{ID: "verifier-session-secret", Host: "verifier-host.local"},
			Changes: map[string]hooks.Change{"criteria": {From: cAfterImpl, To: cAfterVerifier}},
		},
		{
			ID: "04", Type: "item.updated", Time: now.Add(3 * time.Minute), Ref: "tasks:BL-7",
			Session: nil,
			Changes: map[string]hooks.Change{"criteria": {From: cAfterVerifier, To: cAfterAnon}},
		},
	}

	res := buildItemProof(ctx, item, nil, nil, nil, events, nil, false, nil)
	if !res.Entries[0].Proof.Independent {
		t.Fatalf("AC 1 recorded by distinct non-implementing session should be independent")
	}
	if res.Entries[1].Proof.Independent {
		t.Fatalf("AC 2 recorded by implementing session must not be independent")
	}
	if res.Entries[2].Proof.Independent {
		t.Fatalf("AC 3 recorded without session must not be independent")
	}

	// Ensure no session IDs or hostnames appear anywhere in serialized JSON.
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"impl-session-secret", "verifier-session-secret", "impl-host.local", "verifier-host.local"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("ProofResult JSON leaked %q: %s", secret, raw)
		}
	}

	// No implementing session at all -> independent omitted.
	onlyVerifier := []hooks.Event{
		{
			ID: "03", Type: "item.updated", Time: now, Ref: "tasks:BL-7",
			Session: &hooks.Session{ID: "verifier-session-secret"},
			Changes: map[string]hooks.Change{"criteria": {From: cBefore, To: cAfterVerifier}},
		},
	}
	resNoImpl := buildItemProof(ctx, item, nil, nil, nil, onlyVerifier, nil, false, nil)
	if resNoImpl.Entries[0].Proof.Independent {
		t.Fatalf("without any implementing session, entry must not be marked independent")
	}

	// Events absent -> independent omitted.
	resNoEvents := buildItemProof(ctx, item, nil, nil, nil, nil, nil, false, nil)
	if resNoEvents.Entries[0].Proof.Independent {
		t.Fatalf("without events, entry must not be marked independent")
	}

	// Session that moved item into active status (without claim) counts as implementing.
	activeMoveEvents := []hooks.Event{
		{
			ID: "01", Type: "item.updated", Time: now, Ref: "tasks:BL-7",
			Session: &hooks.Session{ID: "starter-session"},
			Changes: map[string]hooks.Change{"category": {From: "todo", To: "active"}},
		},
		{
			ID: "02", Type: "item.updated", Time: now.Add(time.Minute), Ref: "tasks:BL-7",
			Session: &hooks.Session{ID: "starter-session"},
			Changes: map[string]hooks.Change{"criteria": {From: cBefore, To: cAfterImpl}},
		},
		{
			ID: "03", Type: "item.updated", Time: now.Add(2 * time.Minute), Ref: "tasks:BL-7",
			Session: &hooks.Session{ID: "verifier-session"},
			Changes: map[string]hooks.Change{"criteria": {From: cAfterImpl, To: cAfterVerifier}},
		},
	}
	resActive := buildItemProof(ctx, item, nil, nil, nil, activeMoveEvents, nil, false, nil)
	if !resActive.Entries[0].Proof.Independent {
		t.Fatalf("AC 1 recorded by non-starter session should be independent")
	}
	if resActive.Entries[1].Proof.Independent {
		t.Fatalf("AC 2 recorded by session that moved item into active must not be independent")
	}
}

// Catches a worker receiving a transferred claim from a supervisor session
// being omitted from implementingSessions and having its own evidence falsely
// marked independent (both via Worklease ClaimHistory and via claim.transferred
// event metadata, and failing closed when transfer attribution is unavailable).
func TestIndependentVerifierMarkTransferredClaim(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 16, 56, 0, 0, time.UTC)
	item := model.Item{
		Ref:   model.Ref{Source: "tasks", ID: "BL-237"},
		Title: "Transferred claim test",
		Criteria: []model.Criterion{
			{Text: "AC 1: recorded by transferred worker", Checked: true, Evidence: "ran 111111111111: go test ./a"},
			{Text: "AC 2: recorded by independent verifier", Checked: true, Evidence: "ran 111111111111: go test ./b"},
		},
	}

	c0 := []model.Criterion{
		{Text: "AC 1: recorded by transferred worker"},
		{Text: "AC 2: recorded by independent verifier"},
	}
	c1 := []model.Criterion{
		{Text: "AC 1: recorded by transferred worker", Checked: true, Evidence: "ran 111111111111: go test ./a"},
		{Text: "AC 2: recorded by independent verifier"},
	}
	c2 := []model.Criterion{
		{Text: "AC 1: recorded by transferred worker", Checked: true, Evidence: "ran 111111111111: go test ./a"},
		{Text: "AC 2: recorded by independent verifier", Checked: true, Evidence: "ran 111111111111: go test ./b"},
	}

	// Case 1: Legacy claim.transferred event without Changes["session"].To,
	// resolved through Worklease ClaimHistory containing the transferee epoch.
	legacyEvents := []hooks.Event{
		{
			ID: "01", Type: "claim.acquired", Time: now, Ref: "tasks:BL-237",
			Session: &hooks.Session{ID: "sup-session", Host: "sup.local"},
		},
		{
			ID: "02", Type: "claim.transferred", Time: now.Add(10 * time.Second), Ref: "tasks:BL-237",
			Session: &hooks.Session{ID: "sup-session", Host: "sup.local"},
		},
		{
			ID: "03", Type: "item.updated", Time: now.Add(time.Minute), Ref: "tasks:BL-237",
			Session: &hooks.Session{ID: "worker-session", Host: "worker.local"},
			Changes: map[string]hooks.Change{"criteria": {From: c0, To: c1}},
		},
		{
			ID: "04", Type: "item.updated", Time: now.Add(2 * time.Minute), Ref: "tasks:BL-237",
			Session: &hooks.Session{ID: "verifier-session", Host: "verifier.local"},
			Changes: map[string]hooks.Change{"criteria": {From: c1, To: c2}},
		},
	}
	claims := []model.ClaimEpoch{
		{ID: "c1", Session: "sup-session", AcquiredAt: now, EndedAt: now.Add(10 * time.Second), EndReason: "transferred"},
		{ID: "c2", Session: "worker-session", AcquiredAt: now.Add(10 * time.Second)},
	}

	res := buildItemProof(ctx, item, nil, nil, nil, legacyEvents, claims, false, nil)
	if res.Entries[0].Proof.Independent {
		t.Fatalf("transferred worker's own evidence must NOT be marked independent")
	}
	if !res.Entries[1].Proof.Independent {
		t.Fatalf("separate verifier session's evidence should be marked independent")
	}

	// Case 2: Fail closed when legacy claim.transferred lacks transferee in
	// events AND Worklease claim history is unavailable.
	resUnavailable := buildItemProof(ctx, item, nil, nil, nil, legacyEvents, nil, true, nil)
	if resUnavailable.Entries[0].Proof.Independent || resUnavailable.Entries[1].Proof.Independent {
		t.Fatalf("unattributed transfer with unavailable claims must fail closed: %+v", resUnavailable.Entries)
	}

	// Case 3: New claim.transferred event with Changes["session"].To recorded
	// in local event log identifies transferee even without Worklease claims.
	attributedEvents := slices.Clone(legacyEvents)
	attributedEvents[1].Changes = map[string]hooks.Change{
		"session": {From: "sup-session", To: "worker-session"},
	}
	resAttributed := buildItemProof(ctx, item, nil, nil, nil, attributedEvents, nil, false, nil)
	if resAttributed.Entries[0].Proof.Independent {
		t.Fatalf("transferred worker recorded in claim.transferred event must NOT be marked independent")
	}
	if !resAttributed.Entries[1].Proof.Independent {
		t.Fatalf("separate verifier session's evidence should be marked independent")
	}

	// Never leak any session IDs or hostnames.
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"sup-session", "worker-session", "verifier-session", "sup.local", "worker.local", "verifier.local"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("ProofResult JSON leaked %q: %s", secret, raw)
		}
	}
}
