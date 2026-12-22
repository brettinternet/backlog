package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/brettinternet/backlog/internal/hooks"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/query"
	"github.com/brettinternet/backlog/internal/source"
	"github.com/brettinternet/backlog/internal/stats"
)

var statsLongDurationRe = regexp.MustCompile(`^(?i)([+-]?\d+(?:\.\d+)?)(y|mo)$`)

// StatsPanels lets callers or future panel implementations supply non-Flow
// panels. Any nil callback yields unavailable with reason "not-implemented".
// A callback that returns an error marks only its own panel unavailable and
// never fails the report.
type StatsPanels struct {
	Flow     func(context.Context) (stats.FlowPanel, error)
	Reviews  func(context.Context) (stats.ReviewsPanel, error)
	Activity func(context.Context) (stats.ActivityPanel, error)
	Agents   func(context.Context) (stats.AgentsPanel, error)
}

// ParseStatsWindow resolves a --since duration string against now. It accepts
// y (52 weeks / 364 days, yielding 13 whole 4w buckets for 1y) and mo (30 days)
// before falling through to hooks.ParseSince (keeping m as minutes everywhere).
func ParseStatsWindow(raw string, now time.Time) (stats.Window, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = stats.DefaultSince
	}
	if now.IsZero() {
		now = time.Now()
	}
	if m := statsLongDurationRe.FindStringSubmatch(raw); m != nil {
		num, unit := m[1], strings.ToLower(m[2])
		if strings.HasPrefix(num, "+") || strings.HasPrefix(num, "-") || strings.Contains(num, ".") {
			return stats.Window{}, fmt.Errorf("invalid since %q: must be a positive integer duration (e.g. 7d, 4w, 6mo, 1y)", raw)
		}
		var scale time.Duration
		switch unit {
		case "y":
			scale = 364 * 24 * time.Hour
		case "mo":
			scale = 30 * 24 * time.Hour
		}
		n, err := strconv.ParseUint(num, 10, 64)
		if err != nil || n == 0 || n > uint64((1<<63-1)/scale) {
			return stats.Window{}, fmt.Errorf("invalid since %q: must be a positive integer duration (e.g. 7d, 4w, 6mo, 1y)", raw)
		}
		return stats.NewWindow(now, time.Duration(n)*scale)
	}
	since, err := hooks.ParseSince(raw, now)
	if err != nil {
		return stats.Window{}, fmt.Errorf("invalid since %q: %w", raw, err)
	}
	if !since.IsTime() {
		return stats.Window{}, fmt.Errorf("invalid since %q: expected a positive duration (e.g. 7d, 4w, 12w, 26w, 1y)", raw)
	}
	dur := now.Sub(since.Time)
	if dur <= 0 {
		return stats.Window{}, fmt.Errorf("invalid since %q: must be in the past", raw)
	}
	return stats.NewWindow(now, dur)
}

// ComputeStats computes a stats.Report over an immutable query.Snapshot,
// returning early with ctx.Err() if ctx is cancelled (design.md D14).
// Individual panel providers in panels (when non-nil) are isolated so a
// failing or panel-cancelled provider marks only that panel unavailable.
func ComputeStats(ctx context.Context, snap query.Snapshot, q query.Query, w stats.Window, now time.Time, panels StatsPanels) (stats.Report, error) {
	return ComputeStatsWithTimelines(ctx, snap, q, w, now, nil, panels)
}

// ComputeStatsWithTimelines computes a stats.Report over snap using the
// supplied per-source status timelines for Flow metrics.
func ComputeStatsWithTimelines(ctx context.Context, snap query.Snapshot, q query.Query, w stats.Window, now time.Time, timelines map[string]stats.SourceTimeline, panels StatsPanels) (stats.Report, error) {
	return ComputeStatsWithInputs(ctx, snap, q, w, now, stats.FlowInputs{Timelines: timelines}, panels)
}

// ComputeStatsWithInputs computes a stats.Report over snap using the supplied
// cached Flow inputs (timelines and proof state) without starting Git.
func ComputeStatsWithInputs(ctx context.Context, snap query.Snapshot, q query.Query, w stats.Window, now time.Time, in stats.FlowInputs, panels StatsPanels) (stats.Report, error) {
	if now.IsZero() {
		now = snap.Now
	}
	if now.IsZero() {
		now = time.Now()
	}
	report := stats.Report{
		Window:   w,
		Reviews:  stats.UnavailableReviews(stats.NotImplementedReason),
		Activity: stats.UnavailableActivity(stats.NotImplementedReason),
		Agents:   stats.UnavailableAgents(stats.NotImplementedReason),
	}

	if panels.Flow != nil {
		panel, err := panels.Flow(ctx)
		if err != nil {
			report.Flow = stats.UnavailableFlow(panelErrorReason(err))
		} else {
			report.Flow = panel
		}
	} else {
		samples, err := stats.ComputeFlowWithInputs(ctx, snap, q, w, now, in)
		if err != nil {
			return stats.Report{}, err
		}
		report.Flow = stats.BuildFlow(samples)
	}

	populateSecondaryPanels(ctx, &report, panels)
	return report, nil
}

func populateSecondaryPanels(ctx context.Context, report *stats.Report, panels StatsPanels) {
	if panels.Reviews != nil {
		if panel, err := panels.Reviews(ctx); err != nil {
			report.Reviews = stats.UnavailableReviews(panelErrorReason(err))
		} else {
			report.Reviews = panel
		}
	}
	if panels.Activity != nil {
		if panel, err := panels.Activity(ctx); err != nil {
			report.Activity = stats.UnavailableActivity(panelErrorReason(err))
		} else {
			report.Activity = panel
		}
	}
	if panels.Agents != nil {
		if panel, err := panels.Agents(ctx); err != nil {
			report.Agents = stats.UnavailableAgents(panelErrorReason(err))
		} else {
			report.Agents = panel
		}
	}
}

func panelErrorReason(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "cancelled"
	}
	return err.Error()
}

// LoadStats loads active and archived items for cfg (or each project in a
// workspace) and computes a stats.Report for queryText and since.
func LoadStats(ctx context.Context, cfg project.Config, queryText, since string, now time.Time) (stats.Report, []string, error) {
	return loadStatsWithPanels(ctx, cfg, queryText, since, now, StatsPanels{})
}

func loadStatsWithPanels(ctx context.Context, cfg project.Config, queryText, since string, now time.Time, panels StatsPanels) (stats.Report, []string, error) {
	if now.IsZero() {
		now = time.Now()
	}
	w, err := ParseStatsWindow(since, now)
	if err != nil {
		return stats.Report{}, nil, source.Refuse("usage", err.Error())
	}
	parsed, err := query.Parse(queryText, query.Options{})
	if err != nil {
		return stats.Report{}, nil, source.Refuse("usage", err.Error())
	}
	_, _, applied := parsed.SplitState()
	applied.Sort = nil
	applied.Group = ""
	appliedText := applied.String()

	if panels.Reviews == nil {
		panels.Reviews = func(rctx context.Context) (stats.ReviewsPanel, error) {
			return loadReviewsPanel(rctx, cfg, w, now), nil
		}
	}
	if panels.Activity == nil {
		panels.Activity = func(actx context.Context) (stats.ActivityPanel, error) {
			return loadActivityPanel(actx, cfg, w, activityOptions{}), nil
		}
	}

	if cfg.Workspace != nil {
		return loadWorkspaceStats(ctx, cfg, applied, appliedText, w, now, panels)
	}
	// Stats never starts a Worklease process (stats.md "Inputs").
	loadCfg := cfg
	loadCfg.Coordination = project.CoordinationConfig{}
	snap, err := LoadReads(ctx, loadCfg, true, appliedText)
	if err != nil {
		return stats.Report{}, nil, err
	}
	snap.Query.Now = now
	if errs := applied.Validate(snap.Query); len(errs) > 0 {
		return stats.Report{}, snap.Warnings, source.Refuse("usage", errs[0].Error())
	}
	prepareTextMatches(&snap, applied)
	var flowIn stats.FlowInputs
	var proofIn *stats.ProofInput
	if panels.Flow == nil {
		timelines := loadProjectTimelines(ctx, cfg, timelineOptions{now: now})
		criteriaSources := projectCriteriaSources(cfg, nil, snap.Query.Items)
		candidates := proofCandidates(snap.Query, applied, w, timelines, criteriaSources)
		proofIn, _ = loadProjectProofInput(ctx, cfg, criteriaSources, candidates, nil, nil, proofOptions{})
		flowIn = stats.FlowInputs{Timelines: timelines, Proof: proofIn}
	}
	if panels.Agents == nil {
		panels.Agents = func(pctx context.Context) (stats.AgentsPanel, error) {
			return loadAgentsPanelWithProof(pctx, cfg, snap.Query, applied, w, nil, proofIn)
		}
	}
	report, err := ComputeStatsWithInputs(ctx, snap.Query, applied, w, now, flowIn, panels)
	if err != nil {
		return stats.Report{}, snap.Warnings, err
	}
	return report, snap.Warnings, nil
}

func loadWorkspaceStats(ctx context.Context, cfg project.Config, applied query.Query, appliedText string, w stats.Window, now time.Time, panels StatsPanels) (stats.Report, []string, error) {
	sprints := WantsSprints(cfg, appliedText)
	wantsChanges := MentionsChanges(appliedText)

	type projectData struct {
		snap            ReadSnapshot
		timelines       map[string]stats.SourceTimeline
		criteriaSources map[string]bool
	}
	loaded := make([]projectData, 0, len(cfg.Workspace.Projects))
	combined := query.Snapshot{
		Settings:     cfg.Settings,
		Me:           cfg.Identities(),
		Now:          now,
		States:       map[model.Ref]query.State{},
		Coordination: false,
	}
	var warnings []string

	for _, p := range cfg.Workspace.Projects {
		// Stats never starts a Worklease process (stats.md "Inputs").
		loadProject := p
		loadProject.Coordination = project.CoordinationConfig{}
		reads, err := loadReads(ctx, loadProject, true, true, sprints)
		if err != nil {
			return stats.Report{}, warnings, err
		}
		deriveBlocks(reads.Query.Items)
		if wantsChanges {
			linkReads(ctx, p, &reads)
		}
		warnings = append(warnings, reads.Warnings...)

		// Alias source IDs to workspace keys so source:PROJECT/SRC and
		// source:SRC both match, while keeping each project's own Settings.
		aliasByLocal := map[string]string{}
		for alias, entry := range cfg.Workspace.Sources {
			if cfg.Workspace.Projects[entry.Project].Project.ID == p.Project.ID {
				aliasByLocal[entry.ID] = alias
			}
		}
		reads.Query.Now = now
		me := maps.Clone(reads.Query.Me)
		for local, alias := range aliasByLocal {
			if v, ok := reads.Query.Me[local]; ok {
				me[alias] = v
			}
		}
		reads.Query.Me = me

		aliasedStates := make(map[model.Ref]query.State, len(reads.Query.States))
		for n, item := range reads.Query.Items {
			oldRef := item.Ref
			if alias, ok := aliasByLocal[item.Ref.Source]; ok {
				item.Ref.Source = alias
			}
			item.Project = p.Project.ID
			reads.Query.Items[n] = item
			state := reads.Query.States[oldRef]
			aliasedStates[item.Ref] = state
			combined.States[item.Ref] = state
			combined.Items = append(combined.Items, item)
		}
		reads.Query.States = aliasedStates
		for n, sp := range reads.Query.Sprints {
			if alias, ok := aliasByLocal[sp.Source]; ok {
				reads.Query.Sprints[n].Source = alias
			}
			combined.Sprints = append(combined.Sprints, reads.Query.Sprints[n])
		}
		if len(reads.searchers) > 0 {
			aliased := make([]func(context.Context, string) (map[model.Ref]bool, error), len(reads.searchers))
			for idx, fn := range reads.searchers {
				if fn == nil {
					continue
				}
				searchFn := fn
				aliased[idx] = func(sctx context.Context, text string) (map[model.Ref]bool, error) {
					found, err := searchFn(sctx, text)
					if found == nil || err != nil {
						return found, err
					}
					out := make(map[model.Ref]bool, len(found))
					for ref, ok := range found {
						if alias, exists := aliasByLocal[ref.Source]; exists {
							ref.Source = alias
						}
						out[ref] = ok
					}
					return out, nil
				}
			}
			reads.searchers = aliased
		}
		var timelines map[string]stats.SourceTimeline
		var criteriaSources map[string]bool
		if panels.Flow == nil {
			rawTL := loadProjectTimelines(ctx, p, timelineOptions{now: now})
			timelines = make(map[string]stats.SourceTimeline, len(rawTL)*2)
			for local, tl := range rawTL {
				timelines[local] = tl
				if alias, ok := aliasByLocal[local]; ok {
					timelines[alias] = tl
				}
			}
			criteriaSources = projectCriteriaSources(p, aliasByLocal, reads.Query.Items)
		}
		loaded = append(loaded, projectData{snap: reads, timelines: timelines, criteriaSources: criteriaSources})
	}

	if errs := applied.Validate(combined); len(errs) > 0 {
		return stats.Report{}, warnings, source.Refuse("usage", errs[0].Error())
	}

	parts := make([]stats.FlowSamples, 0, len(loaded))
	snaps := make(map[string]query.Snapshot, len(loaded))
	proofByProject := make(map[string]*stats.ProofInput, len(loaded))
	for i := range loaded {
		prepareTextMatches(&loaded[i].snap, applied)
		pid := cfg.Workspace.Projects[i].Project.ID
		snaps[pid] = loaded[i].snap.Query
		var proofIn *stats.ProofInput
		if panels.Flow == nil {
			candidates := proofCandidates(loaded[i].snap.Query, applied, w, loaded[i].timelines, loaded[i].criteriaSources)
			proofIn, _ = loadProjectProofInput(ctx, cfg.Workspace.Projects[i], loaded[i].criteriaSources, candidates, nil, nil, proofOptions{})
			proofByProject[pid] = proofIn
		}
		samples, err := stats.ComputeFlowWithInputs(ctx, loaded[i].snap.Query, applied, w, now, stats.FlowInputs{
			Timelines: loaded[i].timelines,
			Proof:     proofIn,
		})
		if err != nil {
			return stats.Report{}, warnings, err
		}
		parts = append(parts, samples)
	}

	projects := make([]stats.ProjectRef, 0, len(cfg.Workspace.Projects))
	for _, p := range cfg.Workspace.Projects {
		projects = append(projects, stats.ProjectRef{ID: p.Project.ID, Root: p.Discovery.ControlRoot})
	}

	report := stats.Report{
		Window:   w,
		Projects: projects,
		Flow:     stats.MergeFlow(appliedText, len(w.Bounds), parts...),
		Reviews:  stats.UnavailableReviews(stats.NotImplementedReason),
		Activity: stats.UnavailableActivity(stats.NotImplementedReason),
		Agents:   stats.UnavailableAgents(stats.NotImplementedReason),
	}
	if panels.Flow != nil {
		if panel, err := panels.Flow(ctx); err != nil {
			report.Flow = stats.UnavailableFlow(panelErrorReason(err))
		} else {
			report.Flow = panel
		}
	}
	if panels.Agents == nil {
		panels.Agents = func(pctx context.Context) (stats.AgentsPanel, error) {
			return loadWorkspaceAgentsPanelWithProof(pctx, cfg, snaps, applied, w, proofByProject)
		}
	}
	populateSecondaryPanels(ctx, &report, panels)
	return report, warnings, nil
}

func prepareTextMatches(s *ReadSnapshot, q query.Query) {
	if !slices.ContainsFunc(q.Terms, func(t query.Term) bool { return t.Field == "text" }) {
		return
	}
	s.Query.TextMatches = map[string]map[model.Ref]bool{}
	for _, term := range q.Terms {
		if term.Field != "text" {
			continue
		}
		for _, value := range term.Values {
			if _, ok := s.Query.TextMatches[value.Text]; ok {
				continue
			}
			matches := map[model.Ref]bool{}
			complete := len(s.searchers) > 0
			for _, search := range s.searchers {
				if search == nil {
					complete = false
					break
				}
				found, e := search(s.ctx, value.Text)
				if e != nil || found == nil {
					complete = false
					break
				}
				for ref := range found {
					matches[ref] = true
				}
			}
			if complete {
				s.Query.TextMatches[value.Text] = matches
			}
		}
	}
}
