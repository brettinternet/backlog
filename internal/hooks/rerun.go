package hooks

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/source"
)

// RerunPreview is what bl hooks rerun --dry-run would run, and the trusted
// after hooks that would chain on its hook.finished event.
type RerunPreview struct {
	EventID string   `json:"eventId"`
	Name    string   `json:"name"`
	Ref     string   `json:"ref,omitempty"`
	Argv    []string `json:"argv"`
	CWD     string   `json:"cwd"`
	Env     []string `json:"env"`
	Depth   int      `json:"depth"`
	Chained []string `json:"chained"`
}

// RerunResult is the hook.finished event recorded by Rerun.
type RerunResult struct {
	Event   Event  `json:"event"`
	Message string `json:"message,omitempty"`
}

// RerunTarget resolves a hook.finished event ID (such as a TUI History row)
// into the triggering event ID and hook name needed to re-run it.
func RerunTarget(ctx context.Context, cfg project.Config, finishedEventID string) (string, string, error) {
	log := New(cfg.Paths.StateDir, cfg.Project.ID)
	event, err := log.Event(ctx, finishedEventID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", source.Refuse("not-found", fmt.Sprintf("unknown event %q", finishedEventID))
		}
		return "", "", err
	}
	if event.Type != "hook.finished" {
		return "", "", source.Refuse("rejected", fmt.Sprintf("event %s is %s, not hook.finished", finishedEventID, event.Type))
	}
	if event.Cause == nil || *event.Cause == "" || event.Name == "" {
		return "", "", source.Refuse("rejected", fmt.Sprintf("event %s has no triggering event or hook name", finishedEventID))
	}
	return *event.Cause, event.Name, nil
}

// PreviewRerun validates a manual hook re-run and returns its expanded argv,
// cwd, env names, and chained hooks without running anything or logging events.
func PreviewRerun(ctx context.Context, cfg project.Config, eventID, name, cwd string) (RerunPreview, error) {
	log := New(cfg.Paths.StateDir, cfg.Project.ID)
	event, hook, run, err := validateRerun(ctx, cfg, log, eventID, name, cwd)
	if err != nil {
		return RerunPreview{}, err
	}
	preview := RerunPreview{
		EventID: event.ID,
		Name:    hook.Name,
		Ref:     event.Ref,
		Argv:    run.argv,
		CWD:     run.cwd,
		Depth:   event.Depth + 1,
		Chained: chainedHooks(cfg, event, hook.Name),
	}
	for _, entry := range hookEnvironment(cfg, event, "") {
		key, _, _ := strings.Cut(entry, "=")
		preview.Env = append(preview.Env, key)
	}
	return preview, nil
}

// Rerun runs one trusted after hook against a stored event, appends a new
// hook.finished event with cause eventID and the original run's depth, and
// triggers hooks chained on that hook.finished event.
func Rerun(ctx context.Context, cfg project.Config, eventID, name, cwd string) (RerunResult, error) {
	log := New(cfg.Paths.StateDir, cfg.Project.ID)
	event, hook, _, err := validateRerun(ctx, cfg, log, eventID, name, cwd)
	if err != nil {
		return RerunResult{}, err
	}
	result := execute(ctx, cfg, hook, event, cwd, true)
	finished := Event{
		Type: "hook.finished", Project: event.Project, Source: event.Source,
		Ref: event.Ref, Resource: event.Resource, Item: event.Item, Actor: event.Actor,
		Origin: "hook", Cause: stringPointer(event.ID), Depth: event.Depth + 1,
		Name: hook.Name, Outcome: result.outcome,
		ExitCode: intPointer(result.exitCode), Duration: result.duration,
		Result: result.result, Message: finishedMessage(result),
		Versions: []string{event.ID, hook.Name, hookVersion(hook), "rerun", rand.Text()},
	}
	var appended bool
	var logged Event
	if err := log.Update(ctx, func(tx *Transaction) error {
		var err error
		appended, err = tx.Append(finished)
		if appended && err == nil {
			logged = tx.Appended()[0]
		}
		return err
	}); err != nil {
		return RerunResult{}, err
	}
	if appended && logged.Depth <= 3 {
		if err := runEvent(ctx, cfg, log, logged, cwd); err != nil {
			return RerunResult{Event: logged, Message: logged.Message}, err
		}
	}
	return RerunResult{Event: logged, Message: logged.Message}, nil
}

func validateRerun(ctx context.Context, cfg project.Config, log Log, eventID, name, cwd string) (Event, project.HookConfig, prepared, error) {
	event, err := log.Event(ctx, eventID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Event{}, project.HookConfig{}, prepared{}, source.Refuse("not-found", fmt.Sprintf("unknown event %q", eventID))
		}
		return Event{}, project.HookConfig{}, prepared{}, err
	}
	idx := -1
	for i, candidate := range cfg.Hooks {
		if candidate.Name == name {
			idx = i
			break
		}
	}
	if idx < 0 {
		return Event{}, project.HookConfig{}, prepared{}, source.Refuse("not-found", fmt.Sprintf("unknown hook %q", name))
	}
	hook := cfg.Hooks[idx]
	if p := phase(hook); p != "after" {
		return Event{}, project.HookConfig{}, prepared{}, source.Refuse("rejected", fmt.Sprintf("hook %q is a %s hook; only after hooks can be re-run", name, p))
	}
	if err := cfg.RequireTrusted(fmt.Sprintf("hooks[%d]", idx)); err != nil {
		return Event{}, project.HookConfig{}, prepared{}, source.Refuse("rejected", err.Error())
	}
	if event.Depth < 0 || event.Depth > 3 {
		return Event{}, project.HookConfig{}, prepared{}, source.Refuse("rejected", fmt.Sprintf("event depth %d exceeds hook depth cap (3)", event.Depth))
	}
	if hook.On != event.Type {
		return Event{}, project.HookConfig{}, prepared{}, source.Refuse("rejected", fmt.Sprintf("hook %q listens for %s, not %s", name, hook.On, event.Type))
	}
	matched, err := matches(cfg, hook, event)
	if err != nil {
		return Event{}, project.HookConfig{}, prepared{}, source.Refuse("rejected", err.Error())
	}
	if !matched {
		return Event{}, project.HookConfig{}, prepared{}, source.Refuse("rejected", fmt.Sprintf("hook %q if query no longer matches event %s", name, event.ID))
	}
	latest, found, err := log.latestHookFinished(ctx, event.Ref, event.ID, hook.Name)
	if err != nil {
		return Event{}, project.HookConfig{}, prepared{}, err
	}
	if found && latest.Outcome == "ok" {
		return Event{}, project.HookConfig{}, prepared{}, source.Refuse("rejected", fmt.Sprintf("hook %q already succeeded for event %s", name, event.ID))
	}
	run, failure := prepare(cfg, hook, event, cwd, runOptions{})
	if failure.outcome == "refused" {
		return Event{}, project.HookConfig{}, prepared{}, source.Refuse("rejected", failure.message)
	}
	if failure.outcome != "" {
		return Event{}, project.HookConfig{}, prepared{}, errors.New(failure.message)
	}
	return event, hook, run, nil
}

// chainedHooks lists trusted after hooks that would match the hook.finished
// event produced by re-running name on event, for any outcome.
func chainedHooks(cfg project.Config, event Event, name string) []string {
	chained := []string{}
	nextDepth := event.Depth + 1
	if nextDepth < 0 || nextDepth > 3 {
		return chained
	}
	base := Event{
		Type: "hook.finished", Project: event.Project, Source: event.Source,
		Ref: event.Ref, Resource: event.Resource, Item: event.Item, Actor: event.Actor,
		Origin: "hook", Cause: stringPointer(event.ID), Depth: nextDepth,
		Name: name,
	}
	outcomes := []string{"ok", "failed", "timeout", "refused"}
	for i, hook := range cfg.Hooks {
		if phase(hook) != "after" || hook.On != "hook.finished" || cfg.RequireTrusted(fmt.Sprintf("hooks[%d]", i)) != nil {
			continue
		}
		for _, outcome := range outcomes {
			candidate := base
			candidate.Outcome = outcome
			if matched, err := matches(cfg, hook, candidate); err == nil && matched {
				chained = append(chained, hook.Name)
				break
			}
		}
	}
	return chained
}

func (l Log) latestHookFinished(ctx context.Context, ref, causeID, name string) (Event, bool, error) {
	var latest Event
	var found bool
	err := l.Update(ctx, func(tx *Transaction) error {
		if err := tx.ensureIndex(); err != nil {
			return err
		}
		rows, err := tx.db.QueryContext(ctx, `SELECT data FROM events WHERE ref=? AND id>? ORDER BY id DESC`, ref, causeID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var data []byte
			if err = rows.Scan(&data); err != nil {
				return err
			}
			var e Event
			if err = json.Unmarshal(data, &e); err != nil {
				return err
			}
			if e.Type == "hook.finished" && e.Cause != nil && *e.Cause == causeID && e.Name == name {
				latest = e
				found = true
				return nil
			}
		}
		return rows.Err()
	})
	return latest, found, err
}
