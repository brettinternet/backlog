package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/brettinternet/backlog/internal/cache"
	"github.com/brettinternet/backlog/internal/hooks"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/query"
	"github.com/brettinternet/backlog/internal/stats"
)

// agentsVisitHook, when non-nil in tests, runs once per event log pass.
var agentsVisitHook func()

// agentsSegmentParseHook, when non-nil in tests, runs with the segment
// filename whenever a .jsonl segment is parsed from disk (not served from cache).
var agentsSegmentParseHook func(segment string)

func listEventSegments(dir string) []string {
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var rotated []string
	hasCurrent := false
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		if e.Name() == "current.jsonl" {
			hasCurrent = true
			continue
		}
		rotated = append(rotated, e.Name())
	}
	slices.Sort(rotated)
	if hasCurrent {
		rotated = append(rotated, "current.jsonl")
	}
	return rotated
}

func loadAgentsPanel(ctx context.Context, cfg project.Config, snap query.Snapshot, applied query.Query, w stats.Window) (stats.AgentsPanel, error) {
	return loadAgentsPanelWithAliases(ctx, cfg, snap, applied, w, nil)
}

func loadAgentsPanelWithAliases(ctx context.Context, cfg project.Config, snap query.Snapshot, applied query.Query, w stats.Window, localByAlias map[string]string) (stats.AgentsPanel, error) {
	samples, err := loadProjectAgents(ctx, cfg, snap, applied, w, localByAlias)
	if err != nil {
		return stats.AgentsPanel{}, err
	}
	return stats.BuildAgents(samples), nil
}

func loadWorkspaceAgentsPanel(ctx context.Context, cfg project.Config, snaps map[string]query.Snapshot, applied query.Query, w stats.Window) (stats.AgentsPanel, error) {
	localByProject := make(map[string]map[string]string, len(cfg.Workspace.Projects))
	for alias, entry := range cfg.Workspace.Sources {
		pid := cfg.Workspace.Projects[entry.Project].Project.ID
		if localByProject[pid] == nil {
			localByProject[pid] = map[string]string{}
		}
		localByProject[pid][alias] = entry.ID
	}

	parts := make([]stats.AgentSamples, 0, len(cfg.Workspace.Projects))
	for _, p := range cfg.Workspace.Projects {
		ps := snaps[p.Project.ID]
		samples, err := loadProjectAgents(ctx, p, ps, applied, w, localByProject[p.Project.ID])
		if err != nil {
			return stats.AgentsPanel{}, err
		}
		parts = append(parts, samples)
	}
	return stats.MergeAgents(hostname(), parts...), nil
}

func loadProjectAgents(ctx context.Context, cfg project.Config, snap query.Snapshot, applied query.Query, w stats.Window, localByAlias map[string]string) (stats.AgentSamples, error) {
	host := hostname()
	if cfg.Paths.StateDir == "" {
		return stats.AgentSamples{Host: host, HasLog: false}, nil
	}
	log := hooks.New(cfg.Paths.StateDir, cfg.Project.ID)
	segments := listEventSegments(log.Dir)
	if len(segments) == 0 {
		return stats.AgentSamples{Host: host, HasLog: false}, nil
	}

	matchedRefs, err := matchedRefsForAgents(ctx, snap, applied, localByAlias)
	if err != nil {
		return stats.AgentSamples{}, err
	}

	statusCats := make(map[string]model.StatusCategory, len(cfg.Settings.Statuses)*2)
	for _, st := range cfg.Settings.Statuses {
		cat := model.StatusCategory(st.Category)
		statusCats[st.Key] = cat
		for _, inc := range st.Includes {
			if _, exists := statusCats[inc]; !exists {
				statusCats[inc] = cat
			}
		}
	}

	if agentsVisitHook != nil {
		agentsVisitHook()
	}

	var events []stats.AgentEvent
	appendCached := func(seg cache.EventSegmentSnapshot) {
		if len(seg.Events) == 0 {
			return
		}
		if !seg.MaxTime.IsZero() && seg.MaxTime.Before(w.Since) {
			return
		}
		if !seg.MinTime.IsZero() && !seg.MinTime.Before(w.Until) {
			return
		}
		for _, ce := range seg.Events {
			if ce.Time.Before(w.Since) || !ce.Time.Before(w.Until) {
				continue
			}
			ref := model.Ref{Source: ce.Source, ID: ce.ID}
			if !matchedRefs[ref] {
				continue
			}
			fromCat, toCat := resolveCachedCategories(ce, statusCats)
			events = append(events, stats.AgentEvent{
				Type:         ce.Type,
				Time:         ce.Time,
				Ref:          ref,
				SessionID:    ce.SessionID,
				SessionAgent: ce.SessionAgent,
				FromCategory: fromCat,
				ToCategory:   toCat,
			})
		}
	}

	for _, name := range segments {
		if ctx.Err() != nil {
			return stats.AgentSamples{}, ctx.Err()
		}
		segPath := filepath.Join(log.Dir, name)
		isTip := name == "current.jsonl"
		if !isTip {
			store := cache.NewEventSegment(cfg.Paths.CacheDir, cfg.Project.ID, name)
			if cached, ok := store.Read(segPath); ok {
				appendCached(cached)
				continue
			}
			parsed, parseErr := parseEventSegmentFile(ctx, segPath, false)
			if parseErr != nil {
				if os.IsNotExist(parseErr) {
					continue
				}
				return stats.AgentSamples{}, parseErr
			}
			_ = store.Write(segPath, parsed)
			appendCached(parsed)
			continue
		}
		parsed, parseErr := parseEventSegmentFile(ctx, segPath, true)
		if parseErr != nil {
			if os.IsNotExist(parseErr) {
				continue
			}
			return stats.AgentSamples{}, parseErr
		}
		appendCached(parsed)
	}
	if ctx.Err() != nil {
		return stats.AgentSamples{}, ctx.Err()
	}

	return stats.ComputeAgents(ctx, events, matchedRefs, nil, w, host, cfg.Coordination.Enabled())
}

func parseEventSegmentFile(ctx context.Context, path string, isTip bool) (cache.EventSegmentSnapshot, error) {
	if agentsSegmentParseHook != nil {
		agentsSegmentParseHook(filepath.Base(path))
	}
	f, err := os.Open(path)
	if err != nil {
		return cache.EventSegmentSnapshot{}, err
	}
	defer f.Close()

	var out []cache.AgentEvent
	var minTime, maxTime time.Time
	br := bufio.NewReaderSize(f, 64<<10)
	lineNo := 0
	for {
		if lineNo&255 == 0 && ctx.Err() != nil {
			return cache.EventSegmentSnapshot{}, ctx.Err()
		}
		lineNo++
		raw, readErr := br.ReadBytes('\n')
		if len(raw) > 0 {
			hasNewline := raw[len(raw)-1] == '\n'
			trimmed := bytes.TrimSpace(raw)
			if len(trimmed) > 0 {
				var e hooks.Event
				if err := json.Unmarshal(trimmed, &e); err != nil {
					// On the active tip segment, an unterminated trailing line
					// is an interrupted append (hooks/events.go repairTail).
					if isTip && !hasNewline && readErr == io.EOF {
						break
					}
					return cache.EventSegmentSnapshot{}, fmt.Errorf("event log %s: %w", path, err)
				}
				if ref, ok := parseEventRef(e.Source, e.Ref); ok {
					ce := extractCachedAgentEvent(e, ref)
					if minTime.IsZero() || ce.Time.Before(minTime) {
						minTime = ce.Time
					}
					if maxTime.IsZero() || ce.Time.After(maxTime) {
						maxTime = ce.Time
					}
					out = append(out, ce)
				}
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			return cache.EventSegmentSnapshot{}, readErr
		}
	}
	return cache.EventSegmentSnapshot{
		MinTime: minTime,
		MaxTime: maxTime,
		Events:  out,
	}, nil
}

func extractCachedAgentEvent(e hooks.Event, ref model.Ref) cache.AgentEvent {
	ce := cache.AgentEvent{
		Type:   e.Type,
		Time:   e.Time,
		Source: ref.Source,
		ID:     ref.ID,
	}
	if e.Session != nil {
		ce.SessionID = e.Session.ID
		ce.SessionAgent = e.Session.Agent
	}
	if c, ok := e.Changes["category"]; ok {
		if c.From != nil {
			ce.FromCategory = fmt.Sprint(c.From)
		}
		if c.To != nil {
			ce.ToCategory = fmt.Sprint(c.To)
		}
	} else if s, ok := e.Changes["status"]; ok {
		if s.From != nil {
			ce.FromStatus = fmt.Sprint(s.From)
		}
		if s.To != nil {
			ce.ToStatus = fmt.Sprint(s.To)
		}
		if itemMap, ok := e.Item.(map[string]any); ok {
			if catStr, ok := itemMap["category"].(string); ok {
				ce.ToCategory = catStr
			}
		}
	}
	return ce
}

func resolveCachedCategories(ce cache.AgentEvent, statusCats map[string]model.StatusCategory) (from, to model.StatusCategory) {
	from = model.StatusCategory(ce.FromCategory)
	to = model.StatusCategory(ce.ToCategory)
	if from == "" && ce.FromStatus != "" {
		if cat, ok := statusCats[ce.FromStatus]; ok {
			from = cat
		} else if ce.FromStatus == string(model.Done) {
			from = model.Done
		}
	}
	if to == "" && ce.ToStatus != "" {
		if cat, ok := statusCats[ce.ToStatus]; ok {
			to = cat
		} else if ce.ToStatus == string(model.Done) {
			to = model.Done
		}
	}
	return from, to
}

func matchedRefsForAgents(ctx context.Context, snap query.Snapshot, applied query.Query, localByAlias map[string]string) (map[model.Ref]bool, error) {
	hasTerms := len(applied.Terms) > 0
	matched := make(map[model.Ref]bool, len(snap.Items))
	for i, item := range snap.Items {
		if i&255 == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if hasTerms && !applied.Match(item, snap, nil) {
			continue
		}
		ref := item.Ref
		if local, ok := localByAlias[ref.Source]; ok {
			ref.Source = local
		}
		matched[ref] = true
	}
	return matched, nil
}

func parseEventRef(src, ref string) (model.Ref, bool) {
	if s, id, ok := strings.Cut(ref, ":"); ok && s != "" && id != "" {
		return model.Ref{Source: s, ID: id}, true
	}
	if src != "" && ref != "" {
		return model.Ref{Source: src, ID: ref}, true
	}
	return model.Ref{}, false
}
