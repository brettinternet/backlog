package tui

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/hooks"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/textutil"
)

type hookRerunChoice struct {
	EventID  string
	Name     string
	Source   string
	Disabled string
}

type actionChoicesMsg struct {
	serial    uint64
	key       string
	choices   []engine.ActionChoice
	resumes   []engine.ResumeChoice
	hookRerun *hookRerunChoice
	err       error
}
type actionChoicesReveal uint64
type actionPreparedMsg struct {
	serial uint64
	choice engine.ActionChoice
	err    error
}
type actionFinishedMsg struct {
	message  string
	err      error
	attached bool
}

// openConfiguredActions opens the ! menu: the item's configured actions and
// agent sessions, then the built-in actions likely to apply. A History session
// row narrows it to that session, and a Changes entry to that change's actions.
func (m Model) openConfiguredActions() (tea.Model, tea.Cmd) {
	m.keyPrefix = ""
	m.count = 0
	m.inputSerial++
	m.launcherSerial++
	var rows []launcherRow
	if m.actionSession == "" && m.actionChange == nil && m.actionHookEvent == "" {
		rows = m.itemMenuRows()
	}
	m.launcher = launcherState{open: true, item: true, rows: rows, all: rows}
	if _, ok := m.selectedRow(); !ok {
		m.launcher.err = "select an item"
		return m, nil
	}
	if m.opts.Automation == nil {
		return m, nil
	}
	return m.loadItemChoices()
}

// choicesHold is how long a menu waits, hidden, for the item's actions and
// sessions before it shows without them.
const choicesHold = 150 * time.Millisecond

// loadItemChoices fetches the selected item's configured actions and sessions
// into the open launcher. It shows the ones last fetched for the item at once
// and replaces them when the fetch returns. With none, a menu stays hidden
// until then, for at most choicesHold, so rows don't arrive under the cursor.
func (m Model) loadItemChoices() (tea.Model, tea.Cmd) {
	m.actionCatalogSerial++
	m.launcher.base = m.launcher.all
	load := m.loadConfiguredActions()
	if cached, ok := m.itemChoices[m.choicesKey()]; ok {
		return m.withItemChoices(cached), load
	}
	m.launcher.loading = true
	if m.launcher.help {
		return m, load
	}
	m.launcher.hidden = true
	serial := m.actionCatalogSerial
	return m, tea.Batch(load, tea.Tick(choicesHold, func(time.Time) tea.Msg { return actionChoicesReveal(serial) }))
}

// choicesKey names the selected item's choices in the cache: its source ID,
// and the session or change a History or Changes row narrowed the menu to.
func (m Model) choicesKey() string {
	row, _ := m.selectedRow()
	if m.hasWorkspace() {
		_, row.Ref.Source = m.opts.Workspace.SourceProject(row.Ref.Source)
	}
	key := row.Ref.Source + ":" + row.Ref.ID + "\x00" + m.actionSession + "\x00" + m.actionHookEvent
	if m.actionChange != nil {
		key += "\x00" + fmt.Sprintf("%+v", *m.actionChange)
	}
	return key
}

func (m Model) automationConfig(source string) project.Config {
	cfg := *m.opts.Automation
	if m.hasWorkspace() {
		p, _ := m.opts.Workspace.SourceProject(source)
		if p.Workspace == nil {
			return p
		}
	}
	return cfg
}

func (m Model) loadConfiguredActions() tea.Cmd {
	row, ok := m.selectedRow()
	rawSource := row.Ref.Source
	cfg, ctx, serial, session, change, hookEvent, key := m.opts.Automation, m.opts.Context, m.actionCatalogSerial, m.actionSession, m.actionChange, m.actionHookEvent, m.choicesKey()
	var projectCfg project.Config
	if cfg != nil {
		projectCfg = m.automationConfig(rawSource)
	}
	if m.hasWorkspace() {
		_, row.Ref.Source = m.opts.Workspace.SourceProject(row.Ref.Source)
	}
	return func() tea.Msg {
		if cfg == nil {
			return actionChoicesMsg{serial: serial, err: fmt.Errorf("no actions configured")}
		}
		if !ok {
			return actionChoicesMsg{serial: serial, err: fmt.Errorf("select an item")}
		}
		if hookEvent != "" {
			eventID, name, err := hooks.RerunTarget(ctx, projectCfg, hookEvent)
			if err != nil {
				return actionChoicesMsg{serial: serial, key: key, hookRerun: &hookRerunChoice{Source: rawSource, Disabled: err.Error()}}
			}
			_, previewErr := hooks.PreviewRerun(ctx, projectCfg, eventID, name, m.opts.EditorDir)
			disabled := ""
			if previewErr != nil {
				disabled = previewErr.Error()
			}
			return actionChoicesMsg{serial: serial, key: key, hookRerun: &hookRerunChoice{EventID: eventID, Name: name, Source: rawSource, Disabled: disabled}}
		}
		ctx, id := engine.WithEventCWD(ctx, m.opts.EditorDir), row.Ref.Source+":"+row.Ref.ID
		if change != nil {
			choices, err := engine.ChangeActionChoices(ctx, *cfg, id, *change)
			if err == nil && len(choices) == 0 {
				err = fmt.Errorf("no actions name a {change.*} placeholder")
			}
			return actionChoicesMsg{serial: serial, key: key, choices: choices, err: err}
		}
		var choices []engine.ActionChoice
		var err error
		if len(cfg.Actions) > 0 {
			choices, err = engine.ActionChoices(ctx, *cfg, id)
		}
		var resumes []engine.ResumeChoice
		var resumeErr error
		if session != "" {
			resumes, resumeErr = engine.SessionChoices(ctx, *cfg, id, session)
		} else {
			resumes, resumeErr = engine.ResumeChoices(ctx, *cfg, id, "")
		}
		return actionChoicesMsg{serial: serial, key: key, choices: choices, resumes: resumes, err: cmp.Or(err, resumeErr)}
	}
}

func (m Model) receiveActionChoices(msg actionChoicesMsg) (tea.Model, tea.Cmd) {
	if msg.err == nil && msg.key != "" {
		if m.itemChoices == nil {
			m.itemChoices = map[string]actionChoicesMsg{}
		}
		m.itemChoices[msg.key] = msg
	}
	if !m.launcher.open || m.launcher.goTo || msg.serial != m.actionCatalogSerial {
		return m, nil
	}
	m.launcher.loading, m.launcher.hidden = false, false
	if msg.err != nil {
		m.launcher.err = boundedLine(msg.err.Error())
	}
	m = m.withItemChoices(msg)
	if m.launcher.query.text == "" {
		return m, nil
	}
	return m, m.filterLauncher()
}

// withItemChoices lists the item's choices with the launcher's built-in rows.
// Unfiltered rows keep the cursor, so refreshed choices that match the shown
// ones change nothing.
func (m Model) withItemChoices(msg actionChoicesMsg) Model {
	var found []launcherRow
	for _, choice := range msg.choices {
		for _, a := range m.keymap {
			if a.id == "action:"+choice.Name {
				found = append(found, launcherRow{label: textutil.Line(choice.Name), keywords: strings.Join(a.bindings, " "), reason: textutil.Line(choice.Disabled), action: a, actionRef: choice.Invocation.Event.Ref, change: choice.Invocation.Change, group: "Actions"})
				break
			}
		}
	}
	for _, choice := range msg.resumes {
		label := strings.ToUpper(choice.Command[:1]) + choice.Command[1:] + " " + cmp.Or(choice.Session.Agent, "agent") + " · " + age(choice.Session.LastSeen, m.now())
		found = append(found, launcherRow{label: textutil.Line(label), reason: textutil.Line(choice.Disabled), resume: &choice, group: "Sessions"})
	}
	if msg.hookRerun != nil {
		label := "Re-run"
		if msg.hookRerun.Name != "" {
			label = "Re-run " + msg.hookRerun.Name
		}
		found = append(found, launcherRow{label: textutil.Line(label), reason: textutil.Line(msg.hookRerun.Disabled), rerun: msg.hookRerun, group: "Hooks"})
	}
	// Menus lead with what only this item has; help keeps them as its last
	// sections.
	if m.launcher.help {
		m.launcher.all = slices.Concat(m.launcher.base, found)
	} else {
		m.launcher.all = slices.Concat(found, m.launcher.base)
	}
	m.launcher.rows = m.launcher.all
	m.launcher.cursor = min(m.launcher.cursor, max(0, len(m.launcher.rows)-1))
	return m
}

func (m Model) prepareConfiguredAction(name string) (tea.Model, tea.Cmd) {
	row, ok := m.selectedRow()
	if !ok || m.opts.Automation == nil {
		m.notice = "Select an item with configured actions."
		return m, nil
	}
	if m.hasWorkspace() {
		_, row.Ref.Source = m.opts.Workspace.SourceProject(row.Ref.Source)
	}
	var change *hooks.LinkedChange
	if c, ok := m.selectedChange(); ok {
		change = new(m.actionTarget(c))
	}
	return m.prepareConfiguredActionForID(name, row.Ref.Source+":"+row.Ref.ID, change)
}

// prepareConfiguredActionForID resolves an action for id, with the change it
// runs on when one is selected.
func (m Model) prepareConfiguredActionForID(name, id string, change *hooks.LinkedChange) (tea.Model, tea.Cmd) {
	m.actionSerial++
	serial, cfg, ctx, cwd := m.actionSerial, *m.opts.Automation, m.opts.Context, m.opts.EditorDir
	return m, func() tea.Msg {
		ctx := engine.WithEventCWD(ctx, cwd)
		if change != nil {
			choice, err := engine.PrepareChangeAction(ctx, cfg, name, id, *change)
			return actionPreparedMsg{serial: serial, choice: choice, err: err}
		}
		choice, err := engine.PrepareAction(ctx, cfg, name, id, true)
		return actionPreparedMsg{serial: serial, choice: choice, err: err}
	}
}

func (m Model) receiveActionPrepared(msg actionPreparedMsg) (tea.Model, tea.Cmd) {
	if msg.serial != m.actionSerial || m.launcher.open || m.capture.open || m.picker.open || m.editor.open || m.save.open || m.find.open || m.archiveConfirm || m.longEdit.path != "" || m.actionConfirm != nil {
		return m, nil
	}
	if msg.err != nil {
		m.notice = "Action: " + boundedLine(msg.err.Error())
		return m, nil
	}
	if msg.choice.Confirm {
		m.actionConfirm = &msg.choice
		return m, nil
	}
	return m, m.runConfiguredAction(msg.choice)
}

func actionMessage(result hooks.ActionResult, err error, attached bool) tea.Msg {
	if err != nil {
		return actionFinishedMsg{err: err, attached: attached}
	}
	if result.Detached {
		return actionFinishedMsg{message: "Action started.", attached: attached}
	}
	return actionFinishedMsg{message: "Action " + result.Event.Outcome + ". " + boundedLine(result.Message), attached: attached}
}

func (m Model) runConfiguredAction(choice engine.ActionChoice) tea.Cmd {
	cfg, ctx := *m.opts.Automation, m.opts.Context
	if choice.Detach {
		return func() tea.Msg {
			result, err := engine.ExecuteAction(ctx, cfg, choice)
			return actionMessage(result, err, false)
		}
	}
	command := &attachedAction{ctx: ctx, cfg: cfg, invocation: choice.Invocation}
	return tea.Exec(command, func(err error) tea.Msg { return actionMessage(command.result, err, true) })
}

// runResume reopens a recorded agent session: in the background when its
// agent detaches, otherwise attached to the terminal like $EDITOR.
func (m Model) runResume(choice engine.ResumeChoice) tea.Cmd {
	cfg, ctx := *m.opts.Automation, m.opts.Context
	if choice.Detach {
		return func() tea.Msg {
			result, err := hooks.StartAction(cfg, choice.Invocation)
			return resumeMessage(choice, result, err, false)
		}
	}
	command := &attachedAction{ctx: ctx, cfg: cfg, invocation: choice.Invocation, agent: true}
	return tea.Exec(command, func(err error) tea.Msg { return resumeMessage(choice, command.result, err, true) })
}

func (m Model) runHookRerun(choice hookRerunChoice) tea.Cmd {
	cfg, ctx, cwd := m.automationConfig(choice.Source), m.opts.Context, m.opts.EditorDir
	return func() tea.Msg {
		result, err := hooks.Rerun(ctx, cfg, choice.EventID, choice.Name, cwd)
		if err != nil {
			return actionFinishedMsg{err: err}
		}
		if result.Event.Outcome == "ok" {
			return actionFinishedMsg{message: "Hook " + choice.Name + " ok."}
		}
		msg := "Hook " + choice.Name + " " + result.Event.Outcome
		if detail := boundedLine(cmp.Or(result.Event.Message, result.Message)); detail != "" {
			msg += ". " + detail
		}
		return actionFinishedMsg{message: msg}
	}
}

// resumeMessage reports a failed agent command's exit status and stderr tail.
func resumeMessage(choice engine.ResumeChoice, result hooks.ActionResult, err error, attached bool) tea.Msg {
	label := strings.ToUpper(choice.Command[:1]) + choice.Command[1:]
	switch {
	case err != nil:
		return actionFinishedMsg{err: err, attached: attached}
	case result.Detached:
		return actionFinishedMsg{message: label + " started.", attached: attached}
	case result.Event.Outcome == "ok":
		return actionFinishedMsg{message: label + " finished.", attached: attached}
	}
	message := label + " " + result.Event.Outcome
	if code := result.Event.ExitCode; code != nil && *code > 0 {
		message += fmt.Sprintf(" (exit %d)", *code)
	}
	return actionFinishedMsg{message: message + ". " + boundedLine(cmp.Or(result.Event.Message, result.Message)), attached: attached}
}

// Bubble Tea releases the terminal around Run and restores it before the callback.
// SetStdin ignores the terminal for actions, which receive JSON stdin; an
// agent session gets the terminal.
type attachedAction struct {
	ctx         context.Context
	cfg         project.Config
	invocation  hooks.ActionInvocation
	agent       bool
	in          io.Reader
	out, errOut io.Writer
	result      hooks.ActionResult
}

func (a *attachedAction) SetStdin(r io.Reader)  { a.in = r }
func (a *attachedAction) SetStdout(w io.Writer) { a.out = w }
func (a *attachedAction) SetStderr(w io.Writer) { a.errOut = w }
func (a *attachedAction) Run() error {
	var err error
	if a.agent {
		a.result, err = hooks.RunAgent(a.ctx, a.cfg, a.invocation, a.in, a.out, a.errOut)
		return err
	}
	a.result, err = hooks.RunAction(a.ctx, a.cfg, a.invocation, a.out, a.errOut)
	return err
}
