package source

import "github.com/brettinternet/backlog/internal/model"

// StableID returns the provider's immutable item identity when present
// (Fields["id"] for Jira/GitHub/external or Fields["uuid"] for Linear).
func StableID(item model.Item) (string, bool) {
	for _, key := range []string{"id", "uuid"} {
		if id, ok := item.Fields[key].(string); ok && id != "" {
			return key + ":" + id, true
		}
	}
	return "", false
}

// Merge combines a remote enumeration or incremental response with cached rows.
// Only a fresh, complete enumeration can remove an unseen row. An incomplete
// response makes unseen rows stale, even if they were formerly known done.
func Merge(previous, next Delta) Delta {
	complete := next.Coverage == Complete && len(next.Stale) == 0
	if complete && !next.Incremental {
		return next
	}
	out := next
	out.Stale = make(map[model.Ref]bool)
	// Keep cached order and append new rows, so the cache and its bounded warm
	// preview are stable across refreshes.
	type stableKey struct {
		source string
		id     string
	}
	index := make(map[model.Ref]int, len(previous.Items)+len(next.Items))
	byStable := make(map[stableKey]int, len(previous.Items)+len(next.Items))
	superseded := make(map[model.Ref]bool)
	out.Items = make([]model.Item, 0, len(previous.Items)+len(next.Items))
	put := func(item model.Item) {
		if i, ok := index[item.Ref]; ok {
			out.Items[i] = item
			if sid, ok := StableID(item); ok {
				byStable[stableKey{item.Ref.Source, sid}] = i
			}
			return
		}
		if sid, ok := StableID(item); ok {
			sk := stableKey{item.Ref.Source, sid}
			if i, ok := byStable[sk]; ok {
				oldRef := out.Items[i].Ref
				delete(index, oldRef)
				delete(out.Stale, oldRef)
				superseded[oldRef] = true
				out.Items[i] = item
				index[item.Ref] = i
				return
			}
			byStable[sk] = len(out.Items)
		}
		index[item.Ref] = len(out.Items)
		out.Items = append(out.Items, item)
	}
	for _, item := range previous.Items {
		put(item)
		if previous.Stale[item.Ref] || next.Stale[item.Ref] || !next.RetainUnseen && (!complete || previous.Coverage != Complete) {
			out.Stale[item.Ref] = true
		}
	}
	for _, item := range next.Items {
		put(item)
		delete(out.Stale, item.Ref)
		if next.Stale[item.Ref] {
			out.Stale[item.Ref] = true
		}
	}
	out.ImmutableItems = nil
	out.Incremental = false // the returned rows now represent the merged snapshot
	out.RetainUnseen = false
	if complete && previous.Coverage != Complete {
		out.Coverage = Partial
	}
	if len(out.Stale) > 0 && out.Coverage == Complete {
		out.Coverage = Partial
	}
	out.Archived = make(map[model.Ref]bool)
	for ref, value := range previous.Archived {
		if !superseded[ref] {
			out.Archived[ref] = value
		}
	}
	// A default view omits newly archived rows; flag their cached copies.
	for ref, value := range next.Archived {
		if !superseded[ref] {
			out.Archived[ref] = value
		}
	}
	for _, item := range next.Items {
		out.Archived[item.Ref] = next.Archived[item.Ref]
	}
	if next.Cursor.Value == "" {
		out.Cursor = previous.Cursor
		out.Cursor.Sprints = previous.Cursor.Sprints || next.Cursor.Sprints
	}
	return out
}
