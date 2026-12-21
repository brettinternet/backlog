package engine

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/brettinternet/backlog/internal/hooks"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/source"
)

type eventContext struct {
	Origin string
	Cause  *string
	Depth  int
}
type eventContextKey struct{}
type eventCWDKey struct{}
type beforeHooksKey struct{}

// WithEventCWD preserves the caller's invocation directory through event dispatch.
func WithEventCWD(ctx context.Context, cwd string) context.Context {
	return context.WithValue(ctx, eventCWDKey{}, cwd)
}

func eventCWD(ctx context.Context, cfg project.Config) string {
	if cwd, _ := ctx.Value(eventCWDKey{}).(string); cwd != "" {
		return cwd
	}
	if cwd, err := os.Getwd(); err == nil {
		return cwd
	}
	return cfg.Discovery.ControlRoot
}

// WithEventOrigin identifies a caller without changing the mutation contract.
func WithEventOrigin(ctx context.Context, origin string) context.Context {
	e := eventContext{Origin: origin}
	if cause := os.Getenv("BL_EVENT_ID"); cause != "" {
		e.Cause = &cause
		depth, err := strconv.Atoi(os.Getenv("BL_HOOK_DEPTH"))
		if err != nil || depth < 0 {
			e.Depth = -1
		} else {
			e.Depth = depth + 1
		}
		inherited := os.Getenv("BL_EVENT_ORIGIN")
		if inherited == "hook" || inherited == "action" {
			e.Origin = inherited
		} else {
			e.Origin = "hook"
		}
	}
	return context.WithValue(ctx, eventContextKey{}, e)
}

type eventSource struct {
	source.Source
	cfg project.Config
}

func (s *eventSource) Initialize(ctx context.Context) error {
	if initializer, ok := s.Source.(interface{ Initialize(context.Context) error }); ok {
		return initializer.Initialize(ctx)
	}
	return nil
}

func (s *eventSource) LoadInitial(ctx context.Context) (source.Delta, error) {
	if loader, ok := s.Source.(source.InitialLoader); ok {
		return loader.LoadInitial(ctx)
	}
	return source.Delta{Coverage: source.Partial}, nil
}

func (s *eventSource) FindTitle(ctx context.Context, key string) ([]model.Item, error) {
	return findTitle(ctx, s.Source, key)
}

func (s *eventSource) readState(ctx context.Context, id string) (model.Item, bool, error) {
	if reader, ok := s.Source.(interface {
		ReadState(context.Context, string) (model.Item, bool, error)
	}); ok {
		return reader.ReadState(ctx, id)
	}
	item, err := s.Source.Read(ctx, id)
	return item, false, err
}

func (s *eventSource) Prepare(ctx context.Context, m model.Mutation) (source.Prepared, error) {
	if preparer, ok := s.Source.(source.Preparer); ok {
		return preparer.Prepare(ctx, m)
	}
	return source.Prepared{}, source.Refuse("unavailable", "provider preparation unavailable")
}

func (s *eventSource) StatusChoices(ctx context.Context, item model.Item) ([]model.StatusChoice, bool, error) {
	if chooser, ok := s.Source.(source.StatusChooser); ok {
		return chooser.StatusChoices(ctx, item)
	}
	return nil, false, nil
}

func (s *eventSource) Watch(ctx context.Context, changed func()) error {
	if watcher, ok := s.Source.(source.Watcher); ok {
		return watcher.Watch(ctx, changed)
	}
	<-ctx.Done()
	return ctx.Err()
}

func (s *eventSource) Load(ctx context.Context, c source.Cursor) (source.Delta, error) {
	beforeSeq := readEventSourceSeq(ctx, s.cfg, s.Info().ID)
	delta, err := s.Source.Load(ctx, c)
	if err != nil {
		return delta, err
	}
	if err := reconcileEventDeltas(ctx, s.cfg, map[string]eventDelta{
		s.Info().ID: {Delta: delta, IncludeArchive: c.IncludeArchive, HasSeq: true, BaselineSeq: beforeSeq},
	}); err != nil {
		return delta, err
	}
	return delta, nil
}

func (s *eventSource) Apply(ctx context.Context, m model.Mutation) (model.Item, error) {
	if event, ok := ctx.Value(eventContextKey{}).(eventContext); ok && event.Depth < 0 {
		return model.Item{}, source.Refuse("rejected", "invalid causal depth")
	}
	var err error
	ctx, err = runBeforeMutation(ctx, s.cfg, m, s.Source)
	if err != nil {
		return model.Item{}, err
	}
	var bootstrap map[string]eventDelta
	if needsEventBaseline(ctx, s.cfg, s.Info().ID) {
		if deltas, loadErr := loadEventSources(ctx, s.cfg, s.Source); loadErr == nil {
			bootstrap = deltas
		}
	}
	var result model.Item
	appended, err := eventTransaction(ctx, s.cfg, func(log *hooks.Transaction, db *sql.DB) error {
		if len(bootstrap) > 0 {
			if err := seedUninitializedSources(ctx, s.cfg, log, db, bootstrap); err != nil {
				return err
			}
		}
		prior := eventRecord{Item: new(model.Item)}
		if m.Op != model.Create {
			item, archived, err := s.readState(ctx, m.Ref.ID)
			prior = eventRecord{Item: &item, Archived: archived}
			if err != nil {
				return err
			}
			if err = reconcileEvents(ctx, s.cfg, log, db, []eventRecord{prior}, "sync"); err != nil {
				return err
			}
		}
		var err error
		result, err = s.Source.Apply(ctx, m)
		if err != nil {
			return err
		}
		if m.Op == model.Delete && result.Version == "" {
			// The next full sync records the removal.
			return nil
		}
		archived := prior.Archived
		if m.Op == model.Archive {
			archived = true
		}
		if m.Op == model.Unarchive {
			archived = false
		}
		origin := "cli"
		if e, ok := ctx.Value(eventContextKey{}).(eventContext); ok {
			origin = e.Origin
		}
		if prior.Item.Version == result.Version && prior.Archived == archived {
			e := makeEvent(ctx, s.cfg, result, "item.updated", origin, []string{result.Version, "noop", rand.Text()})
			if _, err = log.Append(e); err != nil {
				return err
			}
			return bumpEventSourceSeq(ctx, db, s.Info().ID)
		}
		if err = reconcileEvents(ctx, s.cfg, log, db, []eventRecord{{Item: &result, Archived: archived}}, origin); err != nil {
			return err
		}
		return bumpEventSourceSeq(ctx, db, s.Info().ID)
	})
	if err == nil && len(appended) > 0 {
		startHookRunners(s.cfg, appended, eventCWD(ctx, s.cfg))
	}
	return result, err
}

func startHookRunners(cfg project.Config, events []hooks.Event, cwd string) {
	var synced, originated []hooks.Event
	for _, event := range events {
		if event.Origin == "sync" {
			synced = append(synced, event)
		} else {
			originated = append(originated, event)
		}
	}
	if len(synced) > 0 {
		syncCWD := cfg.Discovery.ControlRoot
		if syncCWD == "" {
			syncCWD = cwd
		}
		if err := hooks.StartRunner(cfg, synced, syncCWD); err != nil {
			fmt.Fprintf(os.Stderr, "bl: warning: cannot start hook runner: %v\n", err)
		}
	}
	if err := hooks.StartRunner(cfg, originated, cwd); err != nil {
		fmt.Fprintf(os.Stderr, "bl: warning: cannot start hook runner: %v\n", err)
	}
}

func runBeforeMutation(ctx context.Context, cfg project.Config, m model.Mutation, backend source.Source) (context.Context, error) {
	if done, _ := ctx.Value(beforeHooksKey{}).(bool); done {
		return ctx, nil
	}
	eventType := "item.updated"
	if m.Op == model.Create {
		eventType = "item.created"
	} else if m.Op == model.Archive || m.Op == model.Delete {
		eventType = "item.archived"
	}
	ctx = context.WithValue(ctx, beforeHooksKey{}, true)
	if current, ok := ctx.Value(eventContextKey{}).(eventContext); ok && current.Depth > 3 {
		return ctx, nil
	}
	if !hooks.HasBefore(cfg, eventType) {
		return ctx, nil
	}
	var before *model.Item
	var after model.Item
	if m.Op == model.Create {
		if m.Item == nil {
			return ctx, source.Refuse("rejected", "create item template required")
		}
		after = *m.Item
		after.Ref.Source = m.Ref.Source
		for _, status := range cfg.Statuses {
			if after.Status == status.Key || slices.Contains(status.Includes, after.Status) {
				after.Category = model.StatusCategory(status.Category)
			}
		}
	} else {
		prior, err := backend.Read(ctx, m.Ref.ID)
		if err != nil {
			return ctx, err
		}
		before = &prior
		preparer, ok := backend.(source.Preparer)
		if !ok {
			return ctx, source.Refuse("unavailable", "source cannot prepare a before-hook event")
		}
		prepared, err := preparer.Prepare(ctx, m)
		if err != nil {
			return ctx, err
		}
		after = prepared.Item
	}
	origin := "cli"
	if current, ok := ctx.Value(eventContextKey{}).(eventContext); ok && current.Origin != "" {
		origin = current.Origin
	}
	versions := []string{"", after.Version}
	if before != nil {
		versions[0] = before.Version
	}
	event := makeEvent(ctx, cfg, after, eventType, origin, versions)
	prior := model.Item{}
	if before != nil {
		prior = *before
	}
	event.Changes = itemChanges(prior, after)
	if m.Op == model.Archive {
		event.Changes["archived"] = hooks.Change{From: false, To: true}
	} else if m.Op == model.Delete {
		event.Changes = map[string]hooks.Change{"present": {From: true, To: false}}
	} else if m.Op == model.Unarchive {
		event.Changes["archived"] = hooks.Change{From: true, To: false}
	}
	if err := hooks.Before(ctx, cfg, event, eventCWD(ctx, cfg)); err != nil {
		return ctx, err
	}
	return ctx, nil
}

func makeEvent(ctx context.Context, cfg project.Config, item model.Item, kind, origin string, versions []string) hooks.Event {
	e := hooks.Event{Project: cfg.Project.ID, Source: item.Ref.Source, Ref: refString(item.Ref), Item: eventItemData(item), Type: kind, Origin: origin, Actor: cfg.Me.Default, Versions: versions}
	if c, _ := Coordination(ctx); c != nil {
		e.Resource, _ = c.Resource(item)
	}
	if origin != "sync" {
		if c, ok := ctx.Value(eventContextKey{}).(eventContext); ok {
			e.Cause = c.Cause
			e.Depth = c.Depth
		}
		e.Session = eventSession(ctx, cfg, e.Resource)
	}
	return e
}

var hostname = sync.OnceValue(func() string { host, _ := os.Hostname(); return host })

// eventSession identifies the caller session behind an event (design.md D40).
// A TUI session isn't an agent session, so it records only its ID and can
// never look resumable.
func eventSession(ctx context.Context, cfg project.Config, resource string) *hooks.Session {
	_, caller := Coordination(ctx)
	if caller.Session == "" {
		return nil
	}
	if c, _ := ctx.Value(eventContextKey{}).(eventContext); caller.PerItem || c.Origin == "tui" {
		if caller.PerItem {
			if resource == "" {
				return nil
			}
			caller = caller.For(resource)
		}
		return hooks.Session{ID: caller.Session}.Checked()
	}
	return hooks.Session{ID: caller.Session, Agent: caller.Agent, AgentSession: cmp.Or(caller.AgentSession, caller.Session),
		Host: hostname(), CWD: cfg.Discovery.CheckoutRoot, Branch: cfg.Discovery.Branch()}.Checked()
}

func eventItemData(item model.Item) map[string]any {
	out := map[string]any{}
	v := reflect.ValueOf(item)
	typ := v.Type()
	for n := 0; n < v.NumField(); n++ {
		name := typ.Field(n).Name
		if name == "Edges" || name == "Started" || name == "Closed" || name == "Sprint" && item.Sprint == "" {
			continue
		}
		name = eventFieldName(name)
		out[name] = v.Field(n).Interface()
	}
	return out
}

func eventFieldName(name string) string {
	if name == "URL" {
		return "url"
	}
	if name == "DoD" {
		return "dod"
	}
	return strings.ToLower(name[:1]) + name[1:]
}

func itemChanges(before, after model.Item) map[string]hooks.Change {
	out := map[string]hooks.Change{}
	a, b := reflect.ValueOf(before), reflect.ValueOf(after)
	typ := a.Type()
	for n := 0; n < a.NumField(); n++ {
		name := typ.Field(n).Name
		if name == "Version" || name == "Ref" || name == "Edges" || name == "Children" || name == "Blocks" || name == "Started" || name == "Closed" {
			continue
		}
		if !reflect.DeepEqual(a.Field(n).Interface(), b.Field(n).Interface()) {
			name = eventFieldName(name)
			switch name {
			case "blockedBy":
				name = "blocked_by"
			case "duplicateOf":
				name = "duplicate_of"
			}
			out[name] = hooks.Change{From: a.Field(n).Interface(), To: b.Field(n).Interface()}
		}
	}
	return out
}
