package hooks_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/hooks"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/source"
	"github.com/brettinternet/backlog/internal/testkit"
)

func isRejected(err error) bool {
	var se *source.Error
	return errors.As(err, &se) && se.Reason == "rejected"
}

func appendTestEvent(t *testing.T, cfg project.Config, event hooks.Event) hooks.Event {
	t.Helper()
	var logged hooks.Event
	err := hooks.New(cfg.Paths.StateDir, cfg.Project.ID).Update(context.Background(), func(tx *hooks.Transaction) error {
		ok, err := tx.Append(event)
		if err != nil {
			return err
		}
		if !ok {
			t.Fatal("expected event append to succeed")
		}
		logged = tx.Appended()[0]
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return logged
}

// Catches regressions where rerun collapses into the original hook.finished
// dedupe key, loses cause/depth, or allows re-running an already-ok hook.
func TestRerunFailedTimedOutRefusedAndRefusesOk(t *testing.T) {
	testkit.Unix(t, "shell-script hooks")
	ctx := context.Background()

	// 1. Failed hook -> fix cause -> rerun succeeds -> second rerun refused.
	marker := filepath.Join(t.TempDir(), "allow")
	script := filepath.Join(t.TempDir(), "hook.sh")
	executable(t, script, "#!/bin/sh\nif [ ! -f "+marker+" ]; then echo 'not ready' >&2; exit 1; fi\necho '{\"ran\":\"yes\"}'\n")

	cfg := runnerConfig(t, project.HookConfig{
		Name: "deploy",
		On:   "item.updated",
		Run:  []string{script, "{id}"},
	})
	ev := appendTestEvent(t, cfg, hooks.Event{
		Type: "item.updated", Project: cfg.Project.ID, Source: "tasks", Ref: "tasks:BL-12",
		Item:     automationEvent("", "item.updated").Item,
		Origin:   "cli",
		Depth:    1,
		Versions: []string{"v1"},
	})
	if err := hooks.RunEvent(ctx, cfg, ev, cfg.Discovery.ControlRoot); err != nil {
		t.Fatal(err)
	}
	before := finishedEvents(t, cfg)
	if len(before) != 1 || before[0].Outcome != "failed" || before[0].Depth != 2 {
		t.Fatalf("expected 1 failed hook.finished at depth 2, got %+v", before)
	}

	// Fix the cause and re-run.
	if err := os.WriteFile(marker, []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}
	res, err := hooks.Rerun(ctx, cfg, ev.ID, "deploy", cfg.Discovery.ControlRoot)
	if err != nil {
		t.Fatalf("rerun failed hook: %v", err)
	}
	if res.Event.Outcome != "ok" || res.Event.Cause == nil || *res.Event.Cause != ev.ID || res.Event.Depth != 2 {
		t.Fatalf("unexpected rerun event: %+v", res.Event)
	}
	after := finishedEvents(t, cfg)
	if len(after) != 2 {
		t.Fatalf("expected 2 hook.finished events (no dedupe collapse), got %d", len(after))
	}

	// Re-running after an ok outcome must be refused.
	if _, err := hooks.Rerun(ctx, cfg, ev.ID, "deploy", cfg.Discovery.ControlRoot); err == nil {
		t.Fatal("expected rerun after ok to be refused")
	} else if !isRejected(err) {
		t.Fatalf("expected rejected refusal, got %v", err)
	}

	// 2. Timed-out hook -> rerun succeeds.
	fast := filepath.Join(t.TempDir(), "fast")
	slowScript := filepath.Join(t.TempDir(), "slow.sh")
	executable(t, slowScript, "#!/bin/sh\nif [ ! -f "+fast+" ]; then sleep 2; fi\n")
	timeoutCfg := runnerConfig(t, project.HookConfig{
		Name:    "slow",
		On:      "item.updated",
		Run:     []string{slowScript},
		Timeout: "100ms",
	})
	timeoutEv := appendTestEvent(t, timeoutCfg, hooks.Event{
		Type: "item.updated", Project: timeoutCfg.Project.ID, Source: "tasks", Ref: "tasks:BL-13",
		Item: automationEvent("", "item.updated").Item, Origin: "cli", Depth: 0, Versions: []string{"v1"},
	})
	if err := hooks.RunEvent(ctx, timeoutCfg, timeoutEv, timeoutCfg.Discovery.ControlRoot); err != nil {
		t.Fatal(err)
	}
	if got := finishedEvents(t, timeoutCfg); len(got) != 1 || got[0].Outcome != "timeout" {
		t.Fatalf("expected timeout hook.finished, got %+v", got)
	}
	if err := os.WriteFile(fast, []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}
	timeoutCfg.Hooks[0].Timeout = (2 * time.Second).String()
	res, err = hooks.Rerun(ctx, timeoutCfg, timeoutEv.ID, "slow", timeoutCfg.Discovery.ControlRoot)
	if err != nil || res.Event.Outcome != "ok" {
		t.Fatalf("expected rerun after timeout to succeed, got %+v err=%v", res, err)
	}

	// 3. Refused hook (recorded outcome=refused) -> rerun after fix succeeds.
	refusedCfg := runnerConfig(t, project.HookConfig{
		Name: "need-res",
		On:   "item.updated",
		Run:  []string{script, "{resource}"},
	})
	refusedEv := appendTestEvent(t, refusedCfg, hooks.Event{
		Type: "item.updated", Project: refusedCfg.Project.ID, Source: "tasks", Ref: "tasks:BL-14",
		Item: automationEvent("", "item.updated").Item, Origin: "cli", Depth: 0, Versions: []string{"v1"},
	})
	if err := hooks.RunEvent(ctx, refusedCfg, refusedEv, refusedCfg.Discovery.ControlRoot); err != nil {
		t.Fatal(err)
	}
	if got := finishedEvents(t, refusedCfg); len(got) != 1 || got[0].Outcome != "refused" {
		t.Fatalf("expected refused hook.finished, got %+v", got)
	}
	refusedCfg.Hooks[0].Run = []string{script, "{id}"}
	res, err = hooks.Rerun(ctx, refusedCfg, refusedEv.ID, "need-res", refusedCfg.Discovery.ControlRoot)
	if err != nil || res.Event.Outcome != "ok" {
		t.Fatalf("expected rerun after refused to succeed, got %+v err=%v", res, err)
	}
}

// Catches any eligibility bypass: untrusted hooks, before hooks, mismatched
// on/if, and depth-capped events must all be refused without executing.
func TestRerunRefusals(t *testing.T) {
	testkit.Unix(t, "shell-script hooks")
	ctx := context.Background()
	touched := filepath.Join(t.TempDir(), "ran")
	script := filepath.Join(t.TempDir(), "touch.sh")
	executable(t, script, "#!/bin/sh\necho ran > "+touched+"\n")

	cfg := runnerConfig(t,
		project.HookConfig{Name: "untrusted", On: "item.updated", Run: []string{script}},
		project.HookConfig{Name: "guard", Phase: "before", On: "item.updated", Run: []string{script}},
		project.HookConfig{Name: "wrong-on", On: "item.created", Run: []string{script}},
		project.HookConfig{Name: "wrong-if", On: "item.updated", If: "status:done", Run: []string{script}},
		project.HookConfig{Name: "ok-hook", On: "item.updated", Run: []string{script}},
	)
	cfg.Privileged = []project.Privileged{{Key: "hooks[0]", Trusted: false}}

	ev := appendTestEvent(t, cfg, hooks.Event{
		Type: "item.updated", Project: cfg.Project.ID, Source: "tasks", Ref: "tasks:BL-12",
		Item: automationEvent("", "item.updated").Item, Origin: "cli", Depth: 0, Versions: []string{"v1"},
	})
	deepEv := appendTestEvent(t, cfg, hooks.Event{
		Type: "item.updated", Project: cfg.Project.ID, Source: "tasks", Ref: "tasks:BL-12",
		Item: automationEvent("", "item.updated").Item, Origin: "cli", Depth: 4, Versions: []string{"v2"},
	})

	cases := []struct {
		name    string
		eventID string
		hook    string
		want    string
	}{
		{"untrusted", ev.ID, "untrusted", "untrusted"},
		{"before", ev.ID, "guard", "before"},
		{"wrong-on", ev.ID, "wrong-on", "listens for item.created"},
		{"wrong-if", ev.ID, "wrong-if", "no longer matches"},
		{"depth-cap", deepEv.ID, "ok-hook", "depth cap"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := hooks.Rerun(ctx, cfg, tc.eventID, tc.hook, cfg.Discovery.ControlRoot)
			if err == nil {
				t.Fatalf("expected refusal containing %q, got nil", tc.want)
			}
			if !isRejected(err) {
				t.Fatalf("expected rejected refusal, got %v", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %q", tc.want, err.Error())
			}
		})
	}
	if _, err := os.Stat(touched); !os.IsNotExist(err) {
		t.Fatal("refused hook executed its command")
	}
}

// Catches broken chaining on rerun or dry-run executing side effects.
func TestRerunChainsAndDryRun(t *testing.T) {
	testkit.Unix(t, "shell-script hooks")
	ctx := context.Background()
	dir := t.TempDir()
	allow := filepath.Join(dir, "allow")
	chainedOut := filepath.Join(dir, "chained")

	firstScript := filepath.Join(dir, "first.sh")
	executable(t, firstScript, "#!/bin/sh\nif [ ! -f "+allow+" ]; then exit 1; fi\necho '{\"step\":\"one\"}'\n")
	secondScript := filepath.Join(dir, "second.sh")
	executable(t, secondScript, "#!/bin/sh\necho \"$1\" > "+chainedOut+"\n")

	cfg := runnerConfig(t,
		project.HookConfig{Name: "first", On: "item.updated", Run: []string{firstScript, "{id}"}},
		project.HookConfig{Name: "second", On: "hook.finished", If: "hook:first outcome:ok", Run: []string{secondScript, "{result.step}"}},
		project.HookConfig{Name: "other", On: "hook.finished", If: "hook:unrelated outcome:ok", Run: []string{secondScript, "no"}},
	)
	ev := appendTestEvent(t, cfg, hooks.Event{
		Type: "item.updated", Project: cfg.Project.ID, Source: "tasks", Ref: "tasks:BL-12",
		Item: automationEvent("", "item.updated").Item, Origin: "cli", Depth: 0, Versions: []string{"v1"},
	})
	if err := hooks.RunEvent(ctx, cfg, ev, cfg.Discovery.ControlRoot); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(chainedOut); !os.IsNotExist(err) {
		t.Fatal("chained hook should not have run after failed first hook")
	}

	// Dry-run lists expanded argv and chained hooks without running anything.
	if err := os.WriteFile(allow, []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}
	preview, err := hooks.PreviewRerun(ctx, cfg, ev.ID, "first", cfg.Discovery.ControlRoot)
	if err != nil {
		t.Fatalf("PreviewRerun: %v", err)
	}
	if !slices.Equal(preview.Argv, []string{firstScript, "BL-12"}) {
		t.Fatalf("unexpected preview argv: %+v", preview.Argv)
	}
	if !slices.Equal(preview.Chained, []string{"second"}) {
		t.Fatalf("unexpected preview chained hooks: %+v", preview.Chained)
	}
	if len(finishedEvents(t, cfg)) != 1 {
		t.Fatalf("dry-run appended events: %d", len(finishedEvents(t, cfg)))
	}
	if _, err := os.Stat(chainedOut); !os.IsNotExist(err) {
		t.Fatal("dry-run executed chained hook")
	}

	// Real rerun executes first and chains second.
	res, err := hooks.Rerun(ctx, cfg, ev.ID, "first", cfg.Discovery.ControlRoot)
	if err != nil || res.Event.Outcome != "ok" {
		t.Fatalf("Rerun: res=%+v err=%v", res, err)
	}
	data, err := os.ReadFile(chainedOut)
	if err != nil || strings.TrimSpace(string(data)) != "one" {
		t.Fatalf("expected chained hook output 'one', got %q err=%v", string(data), err)
	}
	if got := finishedEvents(t, cfg); len(got) != 3 {
		t.Fatalf("expected 3 hook.finished events (failed first, ok first, ok second), got %d", len(got))
	}
}
