package engine_test

import (
	"context"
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
