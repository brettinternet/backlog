package engine

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/brettinternet/backlog/internal/hooks"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/query"
	"github.com/brettinternet/backlog/internal/stats"
)

// agentsVisitHook, when non-nil in tests, runs once per event log pass.
var agentsVisitHook func()

func hasEventLog(dir string) bool {
	if dir == "" {
		return false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".jsonl") {
			return true
		}
	}
	return false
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
	if !hasEventLog(log.Dir) {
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
	_, err = log.VisitSince(ctx, hooks.Since{Time: w.Since}, func(e hooks.Event) bool {
		if ctx.Err() != nil {
			return false
		}
		if !e.Time.Before(w.Until) {
			return true
		}
		ref, ok := parseEventRef(e.Source, e.Ref)
		if !ok || !matchedRefs[ref] {
			return true
		}
		fromCat, toCat := eventCategoryTransition(e, statusCats)
		var sessID, sessAgent string
		if e.Session != nil {
			sessID = e.Session.ID
			sessAgent = e.Session.Agent
		}
		events = append(events, stats.AgentEvent{
			Type:         e.Type,
			Time:         e.Time,
			Ref:          ref,
			SessionID:    sessID,
			SessionAgent: sessAgent,
			FromCategory: fromCat,
			ToCategory:   toCat,
		})
		return true
	})
	if ctx.Err() != nil {
		return stats.AgentSamples{}, ctx.Err()
	}
	if err != nil {
		return stats.AgentSamples{}, err
	}

	return stats.ComputeAgents(ctx, events, matchedRefs, nil, w, host, cfg.Coordination.Enabled())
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

func eventCategoryTransition(e hooks.Event, statusCats map[string]model.StatusCategory) (from, to model.StatusCategory) {
	if c, ok := e.Changes["category"]; ok {
		if c.From != nil {
			from = model.StatusCategory(fmt.Sprint(c.From))
		}
		if c.To != nil {
			to = model.StatusCategory(fmt.Sprint(c.To))
		}
		return from, to
	}
	if s, ok := e.Changes["status"]; ok {
		if s.From != nil {
			fromKey := fmt.Sprint(s.From)
			if cat, ok := statusCats[fromKey]; ok {
				from = cat
			} else if fromKey == string(model.Done) {
				from = model.Done
			}
		}
		if s.To != nil {
			toKey := fmt.Sprint(s.To)
			if cat, ok := statusCats[toKey]; ok {
				to = cat
			} else if itemMap, ok := e.Item.(map[string]any); ok {
				if catStr, ok := itemMap["category"].(string); ok {
					to = model.StatusCategory(catStr)
				}
			}
			if to == "" && toKey == string(model.Done) {
				to = model.Done
			}
		}
	}
	return from, to
}
