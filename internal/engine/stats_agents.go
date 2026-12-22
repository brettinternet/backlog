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
	return loadAgentsPanelWithProof(ctx, cfg, snap, applied, w, nil, nil)
}

func loadAgentsPanelWithProof(ctx context.Context, cfg project.Config, snap query.Snapshot, applied query.Query, w stats.Window, localByAlias map[string]string, proofIn *stats.ProofInput) (stats.AgentsPanel, error) {
	samples, err := loadProjectAgents(ctx, cfg, snap, applied, w, localByAlias, proofIn)
	if err != nil {
		return stats.AgentsPanel{}, err
	}
	return stats.BuildAgents(samples), nil
}

func loadWorkspaceAgentsPanel(ctx context.Context, cfg project.Config, snaps map[string]query.Snapshot, applied query.Query, w stats.Window) (stats.AgentsPanel, error) {
	return loadWorkspaceAgentsPanelWithProof(ctx, cfg, snaps, applied, w, nil)
}

func loadWorkspaceAgentsPanelWithProof(ctx context.Context, cfg project.Config, snaps map[string]query.Snapshot, applied query.Query, w stats.Window, proofByProject map[string]*stats.ProofInput) (stats.AgentsPanel, error) {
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
		samples, err := loadProjectAgents(ctx, p, ps, applied, w, localByProject[p.Project.ID], proofByProject[p.Project.ID])
		if err != nil {
			return stats.AgentsPanel{}, err
		}
		parts = append(parts, samples)
	}
	return stats.MergeAgents(hostname(), parts...), nil
}

func loadProjectAgents(ctx context.Context, cfg project.Config, snap query.Snapshot, applied query.Query, w stats.Window, localByAlias map[string]string, proofIn *stats.ProofInput) (stats.AgentSamples, error) {
	host := hostname()
	if cfg.Paths.StateDir == "" {
		return stats.AgentSamples{Host: host, HasLog: false}, nil
	}
	log := hooks.New(cfg.Paths.StateDir, cfg.Project.ID)
	segments := listEventSegments(log.Dir)
	if len(segments) == 0 {
		return stats.AgentSamples{Host: host, HasLog: false}, nil
	}

	matchedRefs, checkedEntries, err := matchedItemsForAgents(ctx, snap, applied, localByAlias)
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
				Type:            ce.Type,
				Time:            ce.Time,
				Ref:             ref,
				SessionID:       ce.SessionID,
				SessionAgent:    ce.SessionAgent,
				TransferTo:      ce.TransferTo,
				FromCategory:    fromCat,
				ToCategory:      toCat,
				Changed:         ce.Changed,
				CriteriaChange:  cachedToStatsCriteria(ce.CriteriaChange),
				DoDChange:       cachedToStatsCriteria(ce.DoDChange),
				ReadinessFrom:   ce.ReadinessFrom,
				ReadinessTo:     ce.ReadinessTo,
				ReadinessReason: ce.ReadinessReason,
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

	in := stats.AgentInputs{
		Proof:          normalizeProofForAgents(proofIn, localByAlias),
		CheckedEntries: checkedEntries,
	}
	return stats.ComputeAgentsWithInputs(ctx, events, matchedRefs, nil, w, host, cfg.Coordination.Enabled(), in)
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
	} else if e.Type == "item.created" {
		if itemMap, ok := e.Item.(map[string]any); ok {
			if catStr, ok := itemMap["category"].(string); ok && catStr == string(model.Active) {
				ce.ToCategory = catStr
			}
		}
	}
	if e.Type == "claim.transferred" {
		if ch, ok := e.Changes["session"]; ok {
			ce.TransferTo, _ = ch.To.(string)
		}
	}
	if len(e.Changes) > 0 {
		ce.Changed = make([]string, 0, len(e.Changes))
		for k := range e.Changes {
			ce.Changed = append(ce.Changed, k)
		}
		if ch, ok := e.Changes["criteria"]; ok {
			ce.CriteriaChange = toCachedCriteriaChange(parseEventCriteria(ch.From), parseEventCriteria(ch.To))
		}
		if ch, ok := e.Changes["dod"]; ok {
			ce.DoDChange = toCachedCriteriaChange(parseEventCriteria(ch.From), parseEventCriteria(ch.To))
		}
	}
	if e.Type == "item.readiness" {
		ce.ReadinessFrom, ce.ReadinessTo, ce.ReadinessReason = eventReadinessTransition(e)
	}
	return ce
}

func toCachedCriteriaChange(from, to []model.Criterion) *cache.CachedCriterionChange {
	conv := func(in []model.Criterion) []cache.CachedCriterion {
		if len(in) == 0 {
			return nil
		}
		out := make([]cache.CachedCriterion, len(in))
		for i, c := range in {
			out[i] = cache.CachedCriterion{Text: c.Text, Checked: c.Checked, Evidence: c.Evidence}
		}
		return out
	}
	return &cache.CachedCriterionChange{From: conv(from), To: conv(to)}
}

func cachedToStatsCriteria(in *cache.CachedCriterionChange) *stats.CriterionChange {
	if in == nil {
		return nil
	}
	conv := func(src []cache.CachedCriterion) []model.Criterion {
		if len(src) == 0 {
			return nil
		}
		out := make([]model.Criterion, len(src))
		for i, c := range src {
			out[i] = model.Criterion{Text: c.Text, Checked: c.Checked, Evidence: c.Evidence}
		}
		return out
	}
	return &stats.CriterionChange{From: conv(in.From), To: conv(in.To)}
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

func matchedItemsForAgents(ctx context.Context, snap query.Snapshot, applied query.Query, localByAlias map[string]string) (map[model.Ref]bool, map[model.Ref][]stats.CheckedEntry, error) {
	hasTerms := len(applied.Terms) > 0
	matched := make(map[model.Ref]bool, len(snap.Items))
	entries := map[model.Ref][]stats.CheckedEntry{}
	for i, item := range snap.Items {
		if i&255 == 0 && ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if hasTerms && !applied.Match(item, snap, nil) {
			continue
		}
		ref := item.Ref
		if local, ok := localByAlias[ref.Source]; ok {
			ref.Source = local
		}
		matched[ref] = true
		if ce := checkedNonHumanEntries(item); len(ce) > 0 {
			entries[ref] = ce
		}
	}
	return matched, entries, nil
}

func checkedNonHumanEntries(item model.Item) []stats.CheckedEntry {
	var out []stats.CheckedEntry
	for i, c := range item.Criteria {
		if c.Checked && !model.IsHumanStep(c.Text) {
			out = append(out, stats.CheckedEntry{
				List:     "criteria",
				Index:    i,
				Text:     c.Text,
				Evidence: c.Evidence,
			})
		}
	}
	for i, c := range item.DoD {
		if c.Checked && !model.IsHumanStep(c.Text) {
			out = append(out, stats.CheckedEntry{
				List:     "dod",
				Index:    i,
				Text:     c.Text,
				Evidence: c.Evidence,
			})
		}
	}
	return out
}

func normalizeProofForAgents(in *stats.ProofInput, localByAlias map[string]string) *stats.ProofInput {
	if in == nil || len(localByAlias) == 0 {
		return in
	}
	out := &stats.ProofInput{
		CriteriaSources: make(map[string]bool, len(in.CriteriaSources)),
		Items:           make(map[model.Ref]stats.ItemProofStatus, len(in.Items)),
		Partial:         in.Partial,
		Reason:          in.Reason,
	}
	for src, ok := range in.CriteriaSources {
		if local, mapped := localByAlias[src]; mapped {
			out.CriteriaSources[local] = ok
		} else {
			out.CriteriaSources[src] = ok
		}
	}
	for ref, st := range in.Items {
		if local, mapped := localByAlias[ref.Source]; mapped {
			ref.Source = local
		}
		out.Items[ref] = st
	}
	return out
}

func eventReadinessTransition(e hooks.Event) (from, to string, reasons []string) {
	ch, ok := e.Changes["readiness"]
	if !ok {
		return "", "", nil
	}
	if ch.From != nil {
		from = fmt.Sprint(ch.From)
	}
	if ch.To != nil {
		to = fmt.Sprint(ch.To)
	}
	reasons = extractReadinessReasons(ch.Reason)
	return from, to, reasons
}

func extractReadinessReasons(raw any) []string {
	switch v := raw.(type) {
	case string:
		if v != "" {
			return []string{v}
		}
	case []string:
		return v
	case []Reason:
		out := make([]string, 0, len(v))
		for _, r := range v {
			if r.Code != "" {
				out = append(out, r.Code)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(v))
		for _, elem := range v {
			switch item := elem.(type) {
			case string:
				if item != "" {
					out = append(out, item)
				}
			case map[string]any:
				if code, _ := item["code"].(string); code != "" {
					out = append(out, code)
				}
			}
		}
		return out
	case map[string]any:
		if code, _ := v["code"].(string); code != "" {
			return []string{code}
		}
	}
	return nil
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
