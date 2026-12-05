package tui

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/brettinternet/backlog/internal/changes"
	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/history"
	"github.com/brettinternet/backlog/internal/hooks"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/testkit"
)

// A slow preparation must not consume confirmation input intended for a newer modal.
func TestActionPreparationCannotOverlayNewModal(t *testing.T) {
	t.Parallel()
	choice := engine.ActionChoice{Name: "confirm-work", Confirm: true}
	m := shellFixture(3)
	m.actionSerial = 1
	// A new query opens while the action's worker is preparing its invocation.
	next, _ := m.Update(tea.KeyPressMsg{Code: '/'})
	m = next.(Model)
	next, cmd := m.Update(actionPreparedMsg{serial: 1, choice: choice})
	m = next.(Model)
	if cmd != nil || m.actionConfirm != nil || !m.editor.open {
		t.Fatal("stale preparation installed a confirmation over query input")
	}
	if strings.Contains(m.View().Content, "Run confirm-work") {
		t.Fatal("stale prompt became visible")
	}
	// Independently arriving modal state also wins, even without a new key.
	m = shellFixture(3)
	m.actionSerial = 2
	m.capture.open = true
	next, cmd = m.Update(actionPreparedMsg{serial: 2, choice: choice})
	m = next.(Model)
	if cmd != nil || m.actionConfirm != nil || !m.capture.open {
		t.Fatal("preparation installed an invisible confirmation over quick-add")
	}
}

// Typing before worker discovery completes must not discard the action catalog,
// and an action menu must keep its target even when live selection changes.
func TestActionDiscoverySurvivesEarlyTyping(t *testing.T) {
	t.Parallel()
	m := shellFixture(3)
	m.opts.Automation = &project.Config{Settings: project.Settings{Actions: []project.ActionConfig{{Name: "work"}}}}
	m.keymap, m.keyError = buildKeymap(nil, m.opts.Automation.Actions...)
	next, _ := m.openConfiguredActions()
	m = next.(Model)
	serial := m.actionCatalogSerial
	next, _ = m.updateLauncher("w", "w")
	m = next.(Model)
	next, filter := m.receiveActionChoices(actionChoicesMsg{serial: serial, choices: []engine.ActionChoice{{Name: "work", Invocation: hooks.ActionInvocation{Event: hooks.Event{Ref: "tasks:BL-1"}}}}})
	m = next.(Model)
	if filter == nil {
		t.Fatal("early typing discarded discovery")
	}
	next, _ = m.Update(filter())
	m = next.(Model)
	if len(m.launcher.rows) != 1 || m.launcher.rows[0].actionRef != "tasks:BL-1" || m.launcher.query.text != "w" {
		t.Fatalf("lost catalog or captured target: %+v", m.launcher)
	}
}

// A reopened menu shows the item's last sessions at once, but never another
// item's: picking one would resume the wrong agent session.
func TestItemChoicesCacheByItem(t *testing.T) {
	t.Parallel()
	m := shellFixture(3)
	m.opts.Automation = &project.Config{}
	m.selected = 1
	open := func() Model {
		next, _ := m.openConfiguredActions()
		return next.(Model)
	}
	m = open()
	if !m.launcher.hidden {
		t.Fatalf("first open drew the menu before its sessions: %+v", m.launcher)
	}
	next, _ := m.receiveActionChoices(actionChoicesMsg{serial: m.actionCatalogSerial, key: m.choicesKey(), resumes: []engine.ResumeChoice{{Command: "resume", Session: model.ItemSession{Agent: "claude"}}}})
	m = next.(Model)
	if m.launcher.hidden || m.launcher.rows[0].resume == nil {
		t.Fatalf("sessions not shown: %+v", m.launcher)
	}
	m.launcher = launcherState{}
	m.selected = 2
	if m = open(); !m.launcher.hidden || slices.ContainsFunc(m.launcher.rows, func(r launcherRow) bool { return r.resume != nil }) {
		t.Fatal("another item's sessions were offered")
	}
	m.launcher = launcherState{}
	m.selected = 1
	if m = open(); m.launcher.hidden || m.launcher.rows[0].resume == nil {
		t.Fatal("reopened menu waited for sessions it had")
	}
}

// Catches regressions where ! on a failed History hook row fails to offer
// Re-run, hides its refusal reason, or offers Re-run on an ok hook row.
func TestHistoryFailedHookOffersRerun(t *testing.T) {
	testkit.Unix(t, "shell-script hooks")
	ctx := context.Background()
	dir := t.TempDir()
	allow := filepath.Join(dir, "allow")
	script := filepath.Join(dir, "hook.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nif [ ! -f "+allow+" ]; then echo 'nope' >&2; exit 1; fi\n"), 0700); err != nil {
		t.Fatal(err)
	}
	cfg := project.Config{
		Settings:  project.Settings{Project: project.ProjectConfig{ID: "example/project"}, Hooks: []project.HookConfig{{Name: "deploy", On: "item.updated", Run: []string{script}}}},
		Paths:     project.Paths{StateDir: filepath.Join(dir, "state")},
		Discovery: project.Discovery{ControlRoot: dir},
	}
	var trigger hooks.Event
	if err := hooks.New(cfg.Paths.StateDir, cfg.Project.ID).Update(ctx, func(tx *hooks.Transaction) error {
		_, err := tx.Append(hooks.Event{
			Type: "item.updated", Project: cfg.Project.ID, Source: "tasks", Ref: "tasks:BL-1",
			Item:     map[string]any{"ref": map[string]any{"source": "tasks", "id": "BL-1"}, "title": "First", "status": "todo", "category": "todo"},
			Origin:   "cli",
			Depth:    0,
			Versions: []string{"v1"},
		})
		if err == nil && len(tx.Appended()) > 0 {
			trigger = tx.Appended()[0]
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := hooks.RunEvent(ctx, cfg, trigger, dir); err != nil {
		t.Fatal(err)
	}
	events, err := hooks.New(cfg.Paths.StateDir, cfg.Project.ID).ItemEvents(ctx, "tasks:BL-1")
	if err != nil {
		t.Fatal(err)
	}
	var failedEvent hooks.Event
	for _, e := range events {
		if e.Type == "hook.finished" && e.Outcome == "failed" {
			failedEvent = e
		}
	}
	if failedEvent.ID == "" {
		t.Fatal("missing failed hook.finished event")
	}

	m := detailFixture(t, 1, RenderMarkdown)
	m.opts.Context = ctx
	m.opts.EditorDir = dir
	m.opts.Automation = &cfg
	m.detailWorker.history = func(context.Context, model.Item, []changes.Change, func(context.Context, changes.Change) (changes.Review, error)) history.Result {
		return history.Result{Entries: []history.Entry{
			{ID: "event:ok1", Time: time.Now().Add(-2 * time.Minute), Kind: "hook.finished", Summary: "other ok", Provider: "events"},
			{ID: "event:" + failedEvent.ID, Time: time.Now().Add(-time.Minute), Kind: "hook.finished", Summary: "deploy failed", Detail: "nope", Provider: "events"},
		}}
	}
	m, _ = detailKey(m, tea.KeyEnter, 0)
	m = settleDetail(t, m)
	_ = m.switchDetailTab(tabHistory)
	m = settleDetail(t, m)

	// History opens on the newest entry (the failed hook row) with ! re-run hint.
	if m.detailHints[m.entryCursor] != "! re-run" || !m.detailHooks[m.entryCursor] {
		t.Fatalf("expected ! re-run on failed hook row, got hint=%q hook=%v", m.detailHints[m.entryCursor], m.detailHooks[m.entryCursor])
	}
	if m.detailHints[0] != "" || m.detailHooks[0] {
		t.Fatalf("ok hook row should not offer re-run: hint=%q hook=%v", m.detailHints[0], m.detailHooks[0])
	}

	// Pressing ! on the failed hook row when untrusted offers Re-run disabled with reason.
	cfg.Privileged = []project.Privileged{{Key: "hooks[0]", Trusted: false}}
	next, cmd := m.Update(tea.KeyPressMsg{Code: '!', Text: "!"})
	m = next.(Model)
	if m.actionHookEvent != failedEvent.ID {
		t.Fatalf("expected actionHookEvent=%q, got %q", failedEvent.ID, m.actionHookEvent)
	}
	msg := findActionChoices(t, cmd)
	next, _ = m.Update(msg)
	m = next.(Model)
	if len(m.launcher.rows) != 1 || m.launcher.rows[0].label != "Re-run deploy" || !strings.Contains(m.launcher.rows[0].reason, "untrusted") {
		t.Fatalf("expected disabled Re-run deploy with untrusted reason, got %+v", m.launcher.rows)
	}

	// Trust the hook and fix its cause: Re-run is enabled and runs the hook.
	cfg.Privileged = nil
	if err := os.WriteFile(allow, []byte("1"), 0600); err != nil {
		t.Fatal(err)
	}
	m.launcher = launcherState{}
	m.itemChoices = nil
	next, cmd = m.Update(tea.KeyPressMsg{Code: '!', Text: "!"})
	m = next.(Model)
	msg = findActionChoices(t, cmd)
	next, _ = m.Update(msg)
	m = next.(Model)
	if len(m.launcher.rows) != 1 || m.launcher.rows[0].label != "Re-run deploy" || m.launcher.rows[0].reason != "" {
		t.Fatalf("expected enabled Re-run deploy, got %+v", m.launcher.rows)
	}
	next, runCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if runCmd == nil {
		t.Fatal("expected enter on Re-run deploy to return a tea.Cmd")
	}
	fin, ok := runCmd().(actionFinishedMsg)
	if !ok || fin.err != nil || fin.message != "Hook deploy ok." {
		t.Fatalf("unexpected rerun finished msg: %+v", fin)
	}
}

func findActionChoices(t *testing.T, cmd tea.Cmd) actionChoicesMsg {
	t.Helper()
	if cmd == nil {
		t.Fatal("expected tea.Cmd")
	}
	msg := cmd()
	if choices, ok := msg.(actionChoicesMsg); ok {
		return choices
	}
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, sub := range batch {
			if sub == nil {
				continue
			}
			if choices, ok := sub().(actionChoicesMsg); ok {
				return choices
			}
		}
	}
	t.Fatalf("no actionChoicesMsg in %T", msg)
	return actionChoicesMsg{}
}
