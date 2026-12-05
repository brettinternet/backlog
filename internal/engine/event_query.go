package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/brettinternet/backlog/internal/hooks"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/query"
	"github.com/brettinternet/backlog/internal/source"
)

// EventMatcher evaluates q, parsed with query.Options{Hook: true}, against
// logged events. Readiness and archive state come from each event's changes.
func EventMatcher(cfg project.Config, q query.Query) func(hooks.Event) bool {
	if len(q.Terms) == 0 {
		return func(hooks.Event) bool { return true }
	}
	settings := cfg.Settings
	me := cfg.Identities()
	return func(e hooks.Event) bool {
		item := decodeEventItem(e.Item)
		state := query.State{}
		if change, ok := e.Changes["readiness"]; ok {
			state.Readiness = fmt.Sprint(change.To)
		}
		if change, ok := e.Changes["archived"]; ok {
			state.Archived = change.To == true
		}
		var states map[model.Ref]query.State
		if state.Readiness != "" || state.Archived {
			states = map[model.Ref]query.State{item.Ref: state}
		}
		snapshot := query.Snapshot{
			Settings: settings,
			Me:       me,
			Now:      e.Time,
			States:   states,
		}
		event := query.Event{Type: e.Type, Outcome: e.Outcome}
		if e.Type == "hook.finished" {
			event.Hook = e.Name
		}
		if e.Type == "action.finished" {
			event.Action = e.Name
		}
		if len(e.Changes) > 0 {
			event.Changed = make([]string, 0, len(e.Changes))
			for field := range e.Changes {
				event.Changed = append(event.Changed, field)
			}
		}
		return q.Match(item, snapshot, &event)
	}
}

func decodeEventItem(raw any) model.Item {
	switch v := raw.(type) {
	case nil:
		return model.Item{}
	case model.Item:
		return v
	case *model.Item:
		if v == nil {
			return model.Item{}
		}
		return *v
	case json.RawMessage:
		var item model.Item
		_ = json.Unmarshal(v, &item)
		return item
	case map[string]any:
		return decodeEventItemMap(v)
	default:
		var item model.Item
		if data, err := json.Marshal(v); err == nil {
			_ = json.Unmarshal(data, &item)
		}
		return item
	}
}

func decodeEventItemMap(m map[string]any) model.Item {
	var item model.Item
	for k, v := range m {
		if v == nil {
			continue
		}
		switch strings.ToLower(k) {
		case "project":
			item.Project, _ = v.(string)
		case "ref":
			if ref, ok := decodeEventRef(v); ok {
				item.Ref = ref
			}
		case "title":
			item.Title, _ = v.(string)
		case "type":
			item.Type, _ = v.(string)
		case "status":
			item.Status, _ = v.(string)
		case "category":
			switch c := v.(type) {
			case model.StatusCategory:
				item.Category = c
			case string:
				item.Category = model.StatusCategory(c)
			}
		case "priority":
			switch p := v.(type) {
			case model.Priority:
				item.Priority = p
			case string:
				item.Priority = model.Priority(p)
			}
		case "rank":
			item.Rank, _ = v.(string)
		case "assignees":
			item.Assignees = decodeEventStrings(v)
		case "labels":
			item.Labels = decodeEventStrings(v)
		case "milestone":
			item.Milestone, _ = v.(string)
		case "due":
			item.Due, _ = v.(string)
		case "sprint":
			item.Sprint, _ = v.(string)
		case "parent":
			if ref, ok := decodeEventRef(v); ok {
				item.Parent = &ref
			}
		case "children":
			item.Children = decodeEventRefs(v)
		case "blockedby":
			item.BlockedBy = decodeEventRefs(v)
		case "blocks":
			item.Blocks = decodeEventRefs(v)
		case "related":
			item.Related = decodeEventRefs(v)
		case "duplicateof":
			if ref, ok := decodeEventRef(v); ok {
				item.DuplicateOf = &ref
			}
		case "refs":
			item.Refs = decodeEventStrings(v)
		case "files":
			item.Files = decodeEventStrings(v)
		case "description":
			item.Description, _ = v.(string)
		case "criteria":
			item.Criteria = decodeEventCriteria(v)
		case "dod":
			item.DoD = decodeEventCriteria(v)
		case "plan":
			item.Plan, _ = v.(string)
		case "notes":
			item.Notes, _ = v.(string)
		case "summary":
			item.Summary, _ = v.(string)
		case "comments":
			item.Comments = decodeEventComments(v)
		case "created":
			item.Created = decodeEventTime(v)
		case "updated":
			item.Updated = decodeEventTime(v)
		case "url":
			item.URL, _ = v.(string)
		case "version":
			item.Version, _ = v.(string)
		case "fields":
			item.Fields, _ = v.(map[string]any)
		case "names":
			item.Names = decodeEventStringMap(v)
		}
	}
	return item
}

func decodeEventRef(v any) (model.Ref, bool) {
	switch r := v.(type) {
	case model.Ref:
		return r, true
	case *model.Ref:
		if r == nil {
			return model.Ref{}, false
		}
		return *r, true
	case map[string]any:
		var ref model.Ref
		for k, val := range r {
			switch strings.ToLower(k) {
			case "source":
				ref.Source, _ = val.(string)
			case "id":
				ref.ID, _ = val.(string)
			}
		}
		return ref, true
	default:
		return model.Ref{}, false
	}
}

func decodeEventRefs(v any) []model.Ref {
	switch rs := v.(type) {
	case []model.Ref:
		return rs
	case []any:
		if len(rs) == 0 {
			return nil
		}
		out := make([]model.Ref, 0, len(rs))
		for _, elem := range rs {
			if ref, ok := decodeEventRef(elem); ok {
				out = append(out, ref)
			}
		}
		return out
	default:
		return nil
	}
}

func decodeEventStrings(v any) []string {
	switch ss := v.(type) {
	case []string:
		return ss
	case []any:
		if len(ss) == 0 {
			return nil
		}
		out := make([]string, 0, len(ss))
		for _, elem := range ss {
			if s, ok := elem.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func decodeEventCriteria(v any) []model.Criterion {
	switch cs := v.(type) {
	case []model.Criterion:
		return cs
	case []any:
		if len(cs) == 0 {
			return nil
		}
		out := make([]model.Criterion, 0, len(cs))
		for _, elem := range cs {
			m, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			var c model.Criterion
			for k, val := range m {
				switch strings.ToLower(k) {
				case "text":
					c.Text, _ = val.(string)
				case "checked":
					c.Checked, _ = val.(bool)
				case "evidence":
					c.Evidence, _ = val.(string)
				}
			}
			out = append(out, c)
		}
		return out
	default:
		return nil
	}
}

func decodeEventComments(v any) []model.Comment {
	switch cs := v.(type) {
	case []model.Comment:
		return cs
	case []any:
		if len(cs) == 0 {
			return nil
		}
		out := make([]model.Comment, 0, len(cs))
		for _, elem := range cs {
			m, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			var c model.Comment
			for k, val := range m {
				switch strings.ToLower(k) {
				case "time":
					c.Time = decodeEventTime(val)
				case "author":
					c.Author, _ = val.(string)
				case "body":
					c.Body, _ = val.(string)
				}
			}
			out = append(out, c)
		}
		return out
	default:
		return nil
	}
}

func decodeEventTime(v any) time.Time {
	switch t := v.(type) {
	case time.Time:
		return t
	case string:
		parsed, err := time.Parse(time.RFC3339Nano, t)
		if err == nil {
			return parsed
		}
		return time.Time{}
	default:
		return time.Time{}
	}
}

func decodeEventStringMap(v any) map[string]string {
	switch m := v.(type) {
	case map[string]string:
		return m
	case map[string]any:
		if len(m) == 0 {
			return nil
		}
		out := make(map[string]string, len(m))
		for k, val := range m {
			if s, ok := val.(string); ok {
				out[k] = s
			}
		}
		return out
	default:
		return nil
	}
}

// EventPage is one bounded read of the event log. Cursor is the event ID to
// pass as the next since: the last returned event when More, otherwise the last
// scanned event (or the latest logged event for a non-future time cutoff with
// no newer events), or since itself when nothing is newer.
type EventPage struct {
	Events []hooks.Event
	Cursor string
	More   bool
}

// ReadEvents returns events after since (event ID cursor, positive duration,
// RFC3339 timestamp, or YYYY-MM-DD date) that match, at most limit (0: all).
// Malformed or non-positive durations/timestamps/dates are usage refusals; an
// unknown cursor ID is a not-found refusal.
func ReadEvents(ctx context.Context, cfg project.Config, since string, match func(hooks.Event) bool, limit int) (EventPage, error) {
	now := time.Now()
	parsed, err := hooks.ParseSince(since, now)
	if err != nil {
		return EventPage{}, source.Refuse("usage", err.Error())
	}
	return ReadEventsSince(ctx, cfg, parsed, now, match, limit)
}

// ReadEventsSince reads matching events starting from a pre-parsed hooks.Since
// at reference time now. Callers such as --follow parse once and keep the fixed
// cutoff until an event ID cursor is returned.
func ReadEventsSince(ctx context.Context, cfg project.Config, since hooks.Since, now time.Time, match func(hooks.Event) bool, limit int) (EventPage, error) {
	page := EventPage{Events: []hooks.Event{}, Cursor: since.Cursor}
	lastID, err := hooks.New(cfg.Paths.StateDir, cfg.Project.ID).VisitSince(ctx, since, func(e hooks.Event) bool {
		if match != nil && !match(e) {
			page.Cursor = e.ID
			return true
		}
		if limit > 0 && len(page.Events) == limit {
			page.More = true
			return false
		}
		page.Events = append(page.Events, e)
		page.Cursor = e.ID
		return true
	})
	if errors.Is(err, hooks.ErrUnknownCursor) {
		return EventPage{}, source.Refuse("not-found", err.Error())
	}
	if err != nil {
		return EventPage{}, source.Refuse("unavailable", err.Error())
	}
	if since.IsTime() && page.Cursor == "" && lastID != "" && !since.Time.After(now) {
		page.Cursor = lastID
	}
	return page, nil
}
