package engine_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/atomicfile"
	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/format"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/testkit"
)

type waitCoordinator struct {
	mu       sync.Mutex
	claims   map[string]model.ClaimInfo
	session  model.SessionState
	watchCh  chan struct{}
	watchHit chan []string
}

func newWaitCoordinator() *waitCoordinator {
	return &waitCoordinator{
		claims:   map[string]model.ClaimInfo{},
		session:  model.SessionState{State: model.SessionAbsent},
		watchCh:  make(chan struct{}),
		watchHit: make(chan []string, 8),
	}
}

func (c *waitCoordinator) Resource(item model.Item) (string, error) {
	return "res:" + item.Ref.ID, nil
}

func (c *waitCoordinator) InspectSession(_ context.Context, _ model.CallerContext) model.SessionState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.session
}

func (c *waitCoordinator) ResumeAcquire(_ context.Context, _ model.CallerContext, _ model.RecoveryRef) model.ClaimResult {
	return model.ClaimResult{Outcome: model.ClaimUnavailable}
}

func (c *waitCoordinator) Acquire(_ context.Context, caller model.CallerContext, item model.Item) model.ClaimResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	res := "res:" + item.Ref.ID
	if existing, ok := c.claims[res]; ok && existing.ExpiresAt.After(time.Now()) && existing.Session != caller.Session {
		return model.ClaimResult{Outcome: model.ClaimContended, Reason: "contention", Resource: res, Claim: &existing}
	}
	info := model.ClaimInfo{
		ID:        "claim-" + item.Ref.ID,
		Resources: []string{res},
		Session:   caller.Session,
		Agent:     "agent",
		Item:      item.Ref.Source + ":" + item.Ref.ID,
		ExpiresAt: time.Now().Add(time.Hour),
	}
	c.claims[res] = info
	c.session = model.SessionState{State: model.SessionHeld, Claim: &info}
	return model.ClaimResult{Outcome: model.ClaimAcquired, Resource: res, Claim: &info, ExpiresAt: info.ExpiresAt}
}

func (c *waitCoordinator) Release(_ context.Context, _ model.CallerContext, item model.Item, _ string) model.ClaimResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.claims, "res:"+item.Ref.ID)
	c.session = model.SessionState{State: model.SessionAbsent}
	return model.ClaimResult{Outcome: model.ClaimReleased}
}

func (c *waitCoordinator) Heartbeat(_ context.Context, _ model.CallerContext) model.ClaimResult {
	return model.ClaimResult{Outcome: model.ClaimRenewed}
}

func (c *waitCoordinator) List(_ context.Context) ([]model.ClaimInfo, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]model.ClaimInfo, 0, len(c.claims))
	for _, info := range c.claims {
		out = append(out, info)
	}
	return out, nil
}

func (c *waitCoordinator) History(_ context.Context, _ string) ([]model.ClaimEpoch, error) {
	return nil, nil
}

func (c *waitCoordinator) VerifyRun(_ context.Context, _ model.CallerContext, _ string) model.ClaimResult {
	return model.ClaimResult{Outcome: model.ClaimUnavailable}
}

func (c *waitCoordinator) Transfer(_ context.Context, _ model.CallerContext, _ model.Item, _, _, _ string) model.ClaimResult {
	return model.ClaimResult{Outcome: model.ClaimUnavailable}
}

func (c *waitCoordinator) WatchClaims(ctx context.Context, resources []string, _ time.Duration) error {
	select {
	case c.watchHit <- resources:
	default:
	}
	c.mu.Lock()
	ch := c.watchCh
	c.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-ch:
		return nil
	}
}

func (c *waitCoordinator) hold(id, session string, expiresAt time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	res := "res:" + id
	c.claims[res] = model.ClaimInfo{
		ID:        "other-" + id,
		Resources: []string{res},
		Session:   session,
		Agent:     "other-agent",
		Item:      "tasks:" + id,
		ExpiresAt: expiresAt,
	}
}

func (c *waitCoordinator) releaseExternal(id string) {
	c.mu.Lock()
	delete(c.claims, "res:"+id)
	ch := c.watchCh
	c.watchCh = make(chan struct{})
	c.mu.Unlock()
	close(ch)
}

func waitFixture(t *testing.T, coord bool, items ...model.Item) (project.Config, string) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "items")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := project.Config{Settings: project.Settings{
		Project:  project.ProjectConfig{ID: "test"},
		Sources:  []project.SourceConfig{{ID: "tasks", Type: "native", Path: dir, Prefix: "BL"}},
		Statuses: []project.StatusConfig{{Key: "todo", Category: "todo"}, {Key: "doing", Category: "active"}, {Key: "done", Category: "done"}},
		Workflow: project.WorkflowConfig{Start: "doing", Done: "done"},
		Ready:    project.ReadyConfig{Statuses: []string{"todo"}, SatisfiedBy: []string{"done"}, ExcludeLabels: []string{"human"}},
	}, Discovery: project.Discovery{ControlRoot: root, CommonDir: filepath.Join(root, ".git")}}
	if coord {
		cfg.Coordination = project.CoordinationConfig{Worklease: &struct{}{}}
	}
	for _, item := range items {
		writeNativeItem(t, dir, item)
	}
	return cfg, dir
}

func writeNativeItem(t *testing.T, dir string, item model.Item) {
	t.Helper()
	data, err := format.Serialize(item)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, item.Ref.ID+".md")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := atomicfile.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func TestNextWaitImmediateReady(t *testing.T) {
	t.Parallel()
	cfg, _ := waitFixture(t, false, model.Item{Ref: model.Ref{ID: "BL-1"}, Title: "Ready", Status: "todo"})
	res, err := engine.NextWait(context.Background(), cfg, engine.NextWaitOptions{Limit: 1, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("NextWait: %v", err)
	}
	if res.Waited || res.Reason != engine.NextWaitReady || len(res.Items) != 1 || res.Items[0].Ref.ID != "BL-1" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if res.Summary.ReadyUnclaimed != 1 {
		t.Fatalf("summary: %+v", res.Summary)
	}
}

func TestNextWaitNativeUnblock(t *testing.T) {
	t.Parallel()
	cfg, dir := waitFixture(t, false,
		model.Item{Ref: model.Ref{ID: "BL-1"}, Title: "Blocker", Status: "doing"},
		model.Item{Ref: model.Ref{ID: "BL-2"}, Title: "Blocked", Status: "todo", BlockedBy: []model.Ref{{ID: "BL-1"}}},
	)
	done := make(chan engine.NextWaitResult, 1)
	errCh := make(chan error, 1)
	go func() {
		res, err := engine.NextWait(context.Background(), cfg, engine.NextWaitOptions{
			Limit:   1,
			Timeout: 5 * time.Second,
			Poll:    10 * time.Second,
		})
		if err != nil {
			errCh <- err
			return
		}
		done <- res
	}()

	time.Sleep(80 * time.Millisecond)
	writeNativeItem(t, dir, model.Item{Ref: model.Ref{ID: "BL-1"}, Title: "Blocker", Status: "done"})

	select {
	case err := <-errCh:
		t.Fatalf("NextWait error: %v", err)
	case res := <-done:
		if !res.Waited || res.Reason != engine.NextWaitReady || len(res.Items) != 1 || res.Items[0].Ref.ID != "BL-2" {
			t.Fatalf("unexpected unblock result: %+v", res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for native unblock wake")
	}
}

func TestNextWaitClaimReleaseWake(t *testing.T) {
	t.Parallel()
	cfg, _ := waitFixture(t, true, model.Item{Ref: model.Ref{ID: "BL-1"}, Title: "Claimed", Status: "todo"})
	c := newWaitCoordinator()
	c.hold("BL-1", "other", time.Now().Add(10*time.Minute))
	ctx := engine.WithCoordination(context.Background(), c, model.CallerContext{Session: "loop"})

	done := make(chan engine.NextWaitResult, 1)
	errCh := make(chan error, 1)
	go func() {
		res, err := engine.NextWait(ctx, cfg, engine.NextWaitOptions{
			Limit:   1,
			Timeout: 5 * time.Second,
			Poll:    10 * time.Second,
		})
		if err != nil {
			errCh <- err
			return
		}
		done <- res
	}()

	select {
	case <-c.watchHit:
	case <-time.After(2 * time.Second):
		t.Fatal("WatchClaims was not called")
	}
	c.releaseExternal("BL-1")

	select {
	case err := <-errCh:
		t.Fatalf("NextWait error: %v", err)
	case res := <-done:
		if !res.Waited || res.Reason != engine.NextWaitReady || len(res.Items) != 1 || res.Items[0].Ref.ID != "BL-1" {
			t.Fatalf("unexpected claim release wake: %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for claim release wake")
	}
}

func TestNextWaitClaimExpiryWake(t *testing.T) {
	t.Parallel()
	cfg, _ := waitFixture(t, true, model.Item{Ref: model.Ref{ID: "BL-1"}, Title: "Expiring", Status: "todo"})
	c := newWaitCoordinator()
	c.hold("BL-1", "other", time.Now().Add(120*time.Millisecond))
	ctx := engine.WithCoordination(context.Background(), c, model.CallerContext{Session: "loop"})

	res, err := engine.NextWait(ctx, cfg, engine.NextWaitOptions{
		Limit:   1,
		Timeout: 3 * time.Second,
		Poll:    10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NextWait error: %v", err)
	}
	if !res.Waited || res.Reason != engine.NextWaitReady || len(res.Items) != 1 || res.Items[0].Ref.ID != "BL-1" {
		t.Fatalf("unexpected expiry wake result: %+v", res)
	}
}

func TestNextWaitTimeout(t *testing.T) {
	t.Parallel()
	cfg, _ := waitFixture(t, false, model.Item{Ref: model.Ref{ID: "BL-1"}, Title: "Human", Status: "todo", Labels: []string{"human"}})
	res, err := engine.NextWait(context.Background(), cfg, engine.NextWaitOptions{
		Limit:   1,
		Timeout: 80 * time.Millisecond,
		Poll:    5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NextWait: %v", err)
	}
	if !res.Waited || res.Reason != engine.NextWaitTimeout || len(res.Items) != 0 || res.Summary.BlockedExternally != 1 {
		t.Fatalf("unexpected timeout result: %+v", res)
	}
}

func TestNextWaitExitWhenSettled(t *testing.T) {
	t.Parallel()
	t.Run("immediate-empty", func(t *testing.T) {
		cfg, _ := waitFixture(t, false, model.Item{Ref: model.Ref{ID: "BL-1"}, Title: "Done", Status: "done"})
		res, err := engine.NextWait(context.Background(), cfg, engine.NextWaitOptions{
			Limit:           1,
			Timeout:         5 * time.Second,
			ExitWhenSettled: true,
		})
		if err != nil {
			t.Fatalf("NextWait: %v", err)
		}
		if res.Waited || res.Reason != engine.NextWaitEmpty || len(res.Items) != 0 {
			t.Fatalf("unexpected empty result: %+v", res)
		}
	})

	t.Run("immediate-all-blocked", func(t *testing.T) {
		cfg, _ := waitFixture(t, false, model.Item{Ref: model.Ref{ID: "BL-1"}, Title: "Human", Status: "todo", Labels: []string{"human"}})
		res, err := engine.NextWait(context.Background(), cfg, engine.NextWaitOptions{
			Limit:           1,
			Timeout:         5 * time.Second,
			ExitWhenSettled: true,
		})
		if err != nil {
			t.Fatalf("NextWait: %v", err)
		}
		if res.Waited || res.Reason != engine.NextWaitAllBlocked || len(res.Items) != 0 || res.Summary.BlockedExternally != 1 {
			t.Fatalf("unexpected all-blocked result: %+v", res)
		}
	})

	t.Run("immediate-all-blocked-human-step", func(t *testing.T) {
		cfg, _ := waitFixture(t, false, model.Item{
			Ref:      model.Ref{ID: "BL-1"},
			Title:    "Human step",
			Status:   "todo",
			Criteria: []model.Criterion{{Text: "Human: approve deploy"}},
		})
		res, err := engine.NextWait(context.Background(), cfg, engine.NextWaitOptions{
			Limit:           1,
			Timeout:         5 * time.Second,
			ExitWhenSettled: true,
		})
		if err != nil {
			t.Fatalf("NextWait: %v", err)
		}
		if res.Waited || res.Reason != engine.NextWaitAllBlocked || len(res.Items) != 0 || res.Summary.BlockedExternally != 1 {
			t.Fatalf("unexpected human-step all-blocked result: %+v", res)
		}
	})

	t.Run("waits-for-active-claim-then-settles-all-blocked", func(t *testing.T) {
		cfg, dir := waitFixture(t, true,
			model.Item{Ref: model.Ref{ID: "BL-1"}, Title: "Active", Status: "doing"},
			model.Item{Ref: model.Ref{ID: "BL-2"}, Title: "Human", Status: "todo", Labels: []string{"human"}},
		)
		c := newWaitCoordinator()
		c.hold("BL-1", "other", time.Now().Add(10*time.Minute))
		ctx := engine.WithCoordination(context.Background(), c, model.CallerContext{Session: "loop"})

		done := make(chan engine.NextWaitResult, 1)
		errCh := make(chan error, 1)
		go func() {
			res, err := engine.NextWait(ctx, cfg, engine.NextWaitOptions{
				Limit:           1,
				Timeout:         5 * time.Second,
				Poll:            10 * time.Second,
				ExitWhenSettled: true,
			})
			if err != nil {
				errCh <- err
				return
			}
			done <- res
		}()

		select {
		case <-c.watchHit:
		case <-time.After(2 * time.Second):
			t.Fatal("expected watch while active claim exists")
		}
		writeNativeItem(t, dir, model.Item{Ref: model.Ref{ID: "BL-1"}, Title: "Active", Status: "done"})
		c.releaseExternal("BL-1")

		select {
		case err := <-errCh:
			t.Fatalf("NextWait error: %v", err)
		case res := <-done:
			if !res.Waited || res.Reason != engine.NextWaitAllBlocked || len(res.Items) != 0 || res.Summary.BlockedExternally != 1 || res.Summary.ActiveClaims != 0 {
				t.Fatalf("unexpected settled result: %+v", res)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for settled exit")
		}
	})
}

func TestNextWaitClaimContentionThenAcquire(t *testing.T) {
	t.Parallel()
	cfg, _ := waitFixture(t, true, model.Item{Ref: model.Ref{ID: "BL-1"}, Title: "Contended", Status: "todo"})
	c := newWaitCoordinator()
	c.hold("BL-1", "other", time.Now().Add(10*time.Minute))
	ctx := engine.WithCoordination(context.Background(), c, model.CallerContext{Session: "loop"})

	done := make(chan engine.NextWaitResult, 1)
	errCh := make(chan error, 1)
	go func() {
		res, err := engine.NextWait(ctx, cfg, engine.NextWaitOptions{
			Claim:   true,
			Start:   true,
			Timeout: 5 * time.Second,
			Poll:    10 * time.Second,
		})
		if err != nil {
			errCh <- err
			return
		}
		done <- res
	}()

	select {
	case <-c.watchHit:
	case <-time.After(2 * time.Second):
		t.Fatal("expected claim watch after contention")
	}
	c.releaseExternal("BL-1")

	select {
	case err := <-errCh:
		t.Fatalf("NextWait --claim error: %v", err)
	case res := <-done:
		if !res.Waited || res.Reason != engine.NextWaitReady || len(res.Items) != 1 || res.Items[0].Ref.ID != "BL-1" || res.Items[0].Status != "doing" {
			t.Fatalf("unexpected claim wait result: %+v", res)
		}
		if res.NextOutcome == nil || res.Claim == nil || res.Claim.Outcome != model.ClaimAcquired || res.Status != "written" {
			t.Fatalf("unexpected claim outcome: %+v", res.NextOutcome)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for contended claim to acquire")
	}
}

const perCwdWorkleasePy = `#!/usr/bin/env python3
import fcntl, json, pathlib, sys
argv = sys.argv[1:]
if argv == ["version", "--json"]:
    print(json.dumps(dict(schemaVersion=2, ok=True, version="1.10.1")))
    sys.exit(0)
if argv == ["--json", "profile", "show"]:
    print(json.dumps(dict(schemaVersion=2, ok=True, builtin=True, profile=dict(builtin=True, name="local"))))
    sys.exit(0)
op = argv[1]
session = argv[argv.index("--session") + 1] if "--session" in argv else None
state_path = pathlib.Path.cwd() / ".worklease-fake.json"
lock = open(str(state_path) + ".lock", "a+")
fcntl.flock(lock, fcntl.LOCK_EX)
state = json.loads(state_path.read_text()) if state_path.exists() else dict(claims={})
claim = state["claims"].get(session)
resp = dict(schemaVersion=2, ok=True)
if op == "handle":
    if claim is None:
        resp.update(ok=False, error=dict(reason="handle-malformed", message="handle is missing"))
    else:
        resp.update(claim, authorityId="a", selectedAuthorityId="a", authorityMatchesSelection=True, selectorType="contextual", selectorProvenance="resolved", selectorSession=session, recordedState="ready", handlePath="/h/" + session, pendingRequestPresent=False)
elif op == "runs":
    resp["runs"] = []
elif op in ("status", "verify"):
    resp["claim"] = claim
elif op == "acquire":
    res = argv[argv.index("--resource") + 1]
    holder = next((c for c in state["claims"].values() if res in c["resources"]), None)
    if holder:
        resp.update(ok=False, error=dict(reason="already-claimed", message="held", details=dict(holder=holder)))
    else:
        key = argv[argv.index("--work-key") + 1]
        claim = dict(claimId="c-" + session, resources=[res], workKey=key, sessionId=session, agentId="agent", authorityId="a", active=True, expiresAt="2030-01-01T00:00:00Z")
        state["claims"][session] = claim
        resp.update(claim)
elif op == "list":
    resp["claims"] = list(state["claims"].values())
    (pathlib.Path.cwd() / ".worklease-listed").write_text("1")
elif op == "release":
    del state["claims"][session]
elif op == "watch":
    sys.exit(0)
state_path.write_text(json.dumps(state))
print(json.dumps(resp))
sys.exit(0 if resp["ok"] else 2)
`

func installPerCwdWorklease(t *testing.T) {
	t.Helper()
	testkit.Unix(t, "a Python fake Worklease")
	bin := t.TempDir()
	path := filepath.Join(bin, "worklease")
	if err := os.WriteFile(path, []byte(perCwdWorkleasePy), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// Workspace NextWait --claim --start must wake when a sibling project's blocker
// transitions to a satisfiedBy status, claim only in the winning item's owning
// project control root, and apply the owning project's workflow status policy.
func TestNextWaitWorkspaceClaimUnblocksOnSiblingDone(t *testing.T) {
	testkit.Isolate(t)
	installPerCwdWorklease(t)
	base := t.TempDir()
	write := func(path, value string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	upRoot := filepath.Join(base, "upstream")
	appRoot := filepath.Join(base, "app")
	write(filepath.Join(upRoot, ".git", "config"), "[core]\n bare = false\n")
	write(filepath.Join(appRoot, ".git", "config"), "[core]\n bare = false\n")
	write(filepath.Join(upRoot, "backlog.yaml"), "version: 1\nproject: {id: github.com/acme/upstream, name: Up}\nsources: [{id: tasks, type: native, path: items, prefix: UP}]\nstatuses: [{key: todo, name: Todo, category: todo}, {key: working, name: Working, category: active}, {key: done, name: Done, category: done}]\nworkflow: {start: working, done: done}\ncoordination: {worklease: {}}\n")
	write(filepath.Join(appRoot, "backlog.yaml"), "version: 1\nproject: {id: github.com/acme/app, name: App}\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\nstatuses: [{key: todo, name: Todo, category: todo}, {key: doing, name: Doing, category: active}, {key: done, name: Done, category: done}]\nworkflow: {start: doing, done: done}\ncoordination: {worklease: {}}\n")
	write(filepath.Join(upRoot, "items", "UP-1.md"), "---\nid: UP-1\ntitle: Upstream task\nstatus: todo\ncreated: 2026-10-22T00:00:00Z\nupdated: 2026-10-22T00:00:00Z\n---\n")
	write(filepath.Join(appRoot, "items", "BL-1.md"), "---\nid: BL-1\ntitle: App task\nstatus: todo\nblocked_by: [\"github.com%2Facme%2Fupstream/tasks:UP-1\"]\ncreated: 2026-10-22T00:00:00Z\nupdated: 2026-10-22T00:00:00Z\n---\n")

	paths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}
	write(paths.ConfigFile, fmt.Sprintf("workspaces:\n  - name: suite\n    projects: [%q, %q]\n", upRoot, appRoot))
	baseCfg, err := project.Resolve(paths, appRoot, nil)
	if err != nil {
		t.Fatal(err)
	}
	wsCfg, err := project.OpenWorkspace(baseCfg, "suite", nil)
	if err != nil {
		t.Fatal(err)
	}

	ctx := engine.WithCoordination(context.Background(), engine.NewCoordinator(baseCfg), model.CallerContext{Session: "loop"})
	done := make(chan engine.NextWaitResult, 1)
	errCh := make(chan error, 1)
	go func() {
		res, err := engine.NextWait(ctx, wsCfg, engine.NextWaitOptions{
			Query:   "source:github.com%2Facme%2Fapp/tasks",
			Claim:   true,
			Start:   true,
			Timeout: 5 * time.Second,
			Poll:    10 * time.Second,
		})
		if err != nil {
			errCh <- err
			return
		}
		done <- res
	}()

	// Wait until the initial workspace evaluation has completed (worklease list
	// runs during evaluateNextClaim's post-selection LoadReads) so NextWait is
	// guaranteed to enter the wait loop before we unblock UP-1.
	waitForFile(t, filepath.Join(appRoot, ".worklease-listed"))
	time.Sleep(50 * time.Millisecond)
	write(filepath.Join(upRoot, "items", "UP-1.md"), "---\nid: UP-1\ntitle: Upstream task\nstatus: done\ncreated: 2026-10-22T00:00:00Z\nupdated: 2026-10-22T00:00:01Z\n---\n")

	select {
	case err := <-errCh:
		t.Fatalf("workspace NextWait error: %v", err)
	case res := <-done:
		if !res.Waited || res.Reason != engine.NextWaitReady || len(res.Items) != 1 {
			t.Fatalf("unexpected workspace NextWait result: %+v", res)
		}
		if res.Items[0].Ref.Source != "github.com%2Facme%2Fapp/tasks" || res.Items[0].Ref.ID != "BL-1" || res.Items[0].Status != "doing" {
			t.Fatalf("wrong item or status policy: %+v", res.Items[0])
		}
		if res.NextOutcome == nil || res.Claim == nil || res.Claim.Outcome != model.ClaimAcquired || res.Status != "written" {
			t.Fatalf("unexpected workspace claim outcome: %+v", res.NextOutcome)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for workspace NextWait to wake on sibling unblock")
	}

	// Verify claim landed in appRoot's Worklease state and did NOT leak into upRoot.
	appState, err := os.ReadFile(filepath.Join(appRoot, ".worklease-fake.json"))
	if err != nil || !contains(string(appState), `"c-loop"`) {
		t.Fatalf("expected claim in app control root: %v %s", err, appState)
	}
	if upState, err := os.ReadFile(filepath.Join(upRoot, ".worklease-fake.json")); err == nil && contains(string(upState), `"c-loop"`) {
		t.Fatalf("claim leaked into upstream control root: %s", upState)
	}
}

// Single-project NextWait --claim --start must attach a watcher to referenced
// sibling workspace native directories and wake when the upstream blocker is done.
func TestNextWaitSingleProjectCrossProjectUnblock(t *testing.T) {
	testkit.Isolate(t)
	installPerCwdWorklease(t)
	base := t.TempDir()
	write := func(path, value string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	upRoot := filepath.Join(base, "upstream")
	appRoot := filepath.Join(base, "app")
	write(filepath.Join(upRoot, ".git", "config"), "[core]\n bare = false\n")
	write(filepath.Join(appRoot, ".git", "config"), "[core]\n bare = false\n")
	write(filepath.Join(upRoot, "backlog.yaml"), "version: 1\nproject: {id: github.com/acme/upstream, name: Up}\nsources: [{id: tasks, type: native, path: items, prefix: UP}]\nstatuses: [{key: todo, name: Todo, category: todo}, {key: done, name: Done, category: done}]\n")
	write(filepath.Join(appRoot, "backlog.yaml"), "version: 1\nproject: {id: github.com/acme/app, name: App}\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\nstatuses: [{key: todo, name: Todo, category: todo}, {key: doing, name: Doing, category: active}, {key: done, name: Done, category: done}]\nworkflow: {start: doing, done: done}\ncoordination: {worklease: {}}\n")
	write(filepath.Join(upRoot, "items", "UP-1.md"), "---\nid: UP-1\ntitle: Upstream task\nstatus: todo\ncreated: 2026-10-22T00:00:00Z\nupdated: 2026-10-22T00:00:00Z\n---\n")
	write(filepath.Join(appRoot, "items", "BL-1.md"), "---\nid: BL-1\ntitle: App task\nstatus: todo\nblocked_by: [\"github.com%2Facme%2Fupstream/tasks:UP-1\"]\ncreated: 2026-10-22T00:00:00Z\nupdated: 2026-10-22T00:00:00Z\n---\n")

	paths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}
	write(paths.ConfigFile, fmt.Sprintf("workspaces:\n  - name: suite\n    projects: [%q, %q]\n", upRoot, appRoot))
	appCfg, err := project.Resolve(paths, appRoot, nil)
	if err != nil {
		t.Fatal(err)
	}

	ctx := engine.WithCoordination(context.Background(), engine.NewCoordinator(appCfg), model.CallerContext{Session: "solo"})
	done := make(chan engine.NextWaitResult, 1)
	errCh := make(chan error, 1)
	go func() {
		res, err := engine.NextWait(ctx, appCfg, engine.NextWaitOptions{
			Claim:   true,
			Start:   true,
			Timeout: 5 * time.Second,
			Poll:    10 * time.Second,
		})
		if err != nil {
			errCh <- err
			return
		}
		done <- res
	}()

	waitForFile(t, filepath.Join(appRoot, ".worklease-listed"))
	time.Sleep(50 * time.Millisecond)
	write(filepath.Join(upRoot, "items", "UP-1.md"), "---\nid: UP-1\ntitle: Upstream task\nstatus: done\ncreated: 2026-10-22T00:00:00Z\nupdated: 2026-10-22T00:00:01Z\n---\n")

	select {
	case err := <-errCh:
		t.Fatalf("single-project NextWait error: %v", err)
	case res := <-done:
		if !res.Waited || res.Reason != engine.NextWaitReady || len(res.Items) != 1 || res.Items[0].Ref.ID != "BL-1" || res.Items[0].Status != "doing" {
			t.Fatalf("unexpected single-project cross-project NextWait result: %+v", res)
		}
		if res.NextOutcome == nil || res.Claim == nil || res.Claim.Outcome != model.ClaimAcquired || res.Status != "written" {
			t.Fatalf("unexpected claim outcome: %+v", res.NextOutcome)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for single-project NextWait to wake on sibling watcher")
	}
}

// Checking the last Human: checklist entry wakes NextWait with reason ready
// and emits an item.readiness transition in the event log; holding a claim on
// a human-gated item still resumes it through NextWait --claim.
func TestNextWaitHumanStepUnblockAndResume(t *testing.T) {
	testkit.Isolate(t)
	cfg, _ := waitFixture(t, false, model.Item{
		Ref:      model.Ref{ID: "BL-1"},
		Title:    "Human gated",
		Status:   "todo",
		Criteria: []model.Criterion{{Text: "Human: approve release"}},
	})
	cfg.Paths.StateDir = t.TempDir()
	cfg.Paths.CacheDir = t.TempDir()

	// Seed the event baseline before waiting so checking the criterion records
	// a waiting -> ready item.readiness transition.
	snap, err := engine.LoadReads(context.Background(), cfg, false)
	if err != nil {
		t.Fatalf("LoadReads: %v", err)
	}
	if len(snap.Query.Items) != 1 {
		t.Fatalf("expected 1 item, got %d", len(snap.Query.Items))
	}
	ver := snap.Query.Items[0].Version

	done := make(chan engine.NextWaitResult, 1)
	errCh := make(chan error, 1)
	go func() {
		res, err := engine.NextWait(context.Background(), cfg, engine.NextWaitOptions{
			Limit:   1,
			Timeout: 5 * time.Second,
			Poll:    10 * time.Second,
		})
		if err != nil {
			errCh <- err
			return
		}
		done <- res
	}()

	time.Sleep(80 * time.Millisecond)
	evidence := "Approved in release ticket #42"
	if _, err := engine.ApplyWrite(context.Background(), cfg, model.Mutation{
		Ref:             model.Ref{Source: "tasks", ID: "BL-1"},
		ExpectedVersion: ver,
		Op:              model.CheckCriterion,
		Section:         "Acceptance criteria",
		Index:           1,
		Evidence:        &evidence,
	}); err != nil {
		t.Fatalf("ApplyWrite check human step: %v", err)
	}

	select {
	case err := <-errCh:
		t.Fatalf("NextWait error: %v", err)
	case res := <-done:
		if !res.Waited || res.Reason != engine.NextWaitReady || len(res.Items) != 1 || res.Items[0].Ref.ID != "BL-1" {
			t.Fatalf("unexpected NextWait result after human step check: %+v", res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for NextWait to wake on human step check")
	}

	page, err := engine.ReadEvents(context.Background(), cfg, "", nil, 100)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	sawReadiness := false
	for _, ev := range page.Events {
		if ev.Type == "item.readiness" && ev.Ref == "tasks:BL-1" && ev.Changes["readiness"].From == "waiting" && ev.Changes["readiness"].To == "ready" {
			sawReadiness = true
			break
		}
	}
	if !sawReadiness {
		t.Fatalf("expected item.readiness waiting->ready event, got %+v", page.Events)
	}

	// A session holding a claim on a human-gated item still resumes it.
	coordCfg, _ := waitFixture(t, true, model.Item{
		Ref:      model.Ref{ID: "BL-2"},
		Title:    "Held human gated",
		Status:   "doing",
		Criteria: []model.Criterion{{Text: "Human: verify staging"}},
	})
	c := newWaitCoordinator()
	c.hold("BL-2", "loop", time.Now().Add(10*time.Minute))
	info := c.claims["res:BL-2"]
	c.session = model.SessionState{State: model.SessionHeld, Claim: &info}
	ctx := engine.WithCoordination(context.Background(), c, model.CallerContext{Session: "loop"})
	res, err := engine.NextWait(ctx, coordCfg, engine.NextWaitOptions{
		Claim:   true,
		Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NextWait resume human-gated: %v", err)
	}
	if res.Waited || res.Reason != engine.NextWaitReady || !res.Resumed || len(res.Items) != 1 || res.Items[0].Ref.ID != "BL-2" {
		t.Fatalf("expected held human-gated item to resume, got %+v", res)
	}
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(sub) == 0 || func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	}())
}
