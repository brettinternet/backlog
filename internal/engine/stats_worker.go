package engine

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/brettinternet/backlog/internal/changes"
	"github.com/brettinternet/backlog/internal/git"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/query"
	"github.com/brettinternet/backlog/internal/source"
	"github.com/brettinternet/backlog/internal/stats"
)

// StatsQuery describes one TUI stats aggregation request.
type StatsQuery struct {
	Project string
	Query   string
	Since   string
	Changes *changes.State
}

// StatsResult is the asynchronous outcome of a StatsWorker request.
type StatsResult struct {
	Request    uint64
	Generation uint64
	Query      string
	Since      string
	Report     stats.Report
	Error      error
}

type statsRequest struct {
	id       uint64
	snapshot *Snapshot
	query    StatsQuery
	ctx      context.Context
}

// StatsWorker runs stats aggregation on one bounded latest-wins worker, off the
// Bubble Tea update loop (design.md D14, D48). Newer requests cancel older ones
// and background sends never block waiting on the UI (design.md §11 hazard 6).
type workerTimelineEntry struct {
	head      string
	timelines map[string]stats.SourceTimeline
}

type StatsWorker struct {
	now                func() time.Time
	ctx                context.Context
	cancel             context.CancelFunc
	cfg                project.Config
	panels             StatsPanels
	timelineOpts       timelineOptions
	activityOpts       activityOptions
	proofOpts          proofOptions
	requests           chan statsRequest
	results            chan StatsResult
	timelineDone       chan struct{}
	activityDone       chan struct{}
	proofDone          chan struct{}
	mu                 sync.Mutex
	serial             uint64
	active             context.CancelFunc
	refreshing         bool
	activityRefreshing bool
	proofRefreshing    bool
	memTimelines       map[string]workerTimelineEntry
	memActivity        map[string]workerActivityEntry
	memProof           map[string]workerProofEntry
	refreshWG          sync.WaitGroup
	done               chan struct{}
}

func NewStatsWorker(ctx context.Context, cfg project.Config) *StatsWorker {
	return NewStatsWorkerWithPanels(ctx, cfg, time.Now, StatsPanels{})
}

func NewStatsWorkerWithClock(ctx context.Context, cfg project.Config, now func() time.Time) *StatsWorker {
	return NewStatsWorkerWithPanels(ctx, cfg, now, StatsPanels{})
}

func NewStatsWorkerWithPanels(ctx context.Context, cfg project.Config, now func() time.Time, panels StatsPanels) *StatsWorker {
	if now == nil {
		now = time.Now
	}
	ctx, cancel := context.WithCancel(ctx)
	w := &StatsWorker{
		now:          now,
		ctx:          ctx,
		cancel:       cancel,
		cfg:          cfg,
		panels:       panels,
		requests:     make(chan statsRequest, 1),
		results:      make(chan StatsResult, 1),
		timelineDone: make(chan struct{}, 1),
		activityDone: make(chan struct{}, 1),
		proofDone:    make(chan struct{}, 1),
		memTimelines: map[string]workerTimelineEntry{},
		memActivity:  map[string]workerActivityEntry{},
		memProof:     map[string]workerProofEntry{},
		done:         make(chan struct{}),
	}
	go w.run()
	return w
}

// Request schedules a latest-wins stats aggregation and returns its serial ID.
// Any in-flight request is cancelled immediately.
func (w *StatsWorker) Request(snapshot *Snapshot, q StatsQuery) uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.active != nil {
		w.active()
	}
	ctx, cancel := context.WithCancel(w.ctx)
	w.active = cancel
	w.serial++
	select {
	case <-w.results:
	default:
	}
	select {
	case <-w.requests:
	default:
	}
	w.requests <- statsRequest{
		id:       w.serial,
		snapshot: snapshot,
		query:    q,
		ctx:      ctx,
	}
	return w.serial
}

func (w *StatsWorker) Results() <-chan StatsResult { return w.results }

func (w *StatsWorker) Close() {
	w.mu.Lock()
	if w.active != nil {
		w.active()
	}
	w.mu.Unlock()
	w.cancel()
	<-w.done
	w.refreshWG.Wait()
}

func (w *StatsWorker) startTimelineRefresh(projects []project.Config, now time.Time) {
	w.mu.Lock()
	if w.refreshing {
		w.mu.Unlock()
		return
	}
	w.refreshing = true
	w.refreshWG.Add(1)
	w.mu.Unlock()

	opts := w.timelineOpts
	opts.now = now
	go func() {
		defer w.refreshWG.Done()
		defer func() {
			w.mu.Lock()
			w.refreshing = false
			w.mu.Unlock()
			select {
			case w.timelineDone <- struct{}{}:
			default:
			}
		}()
		for _, p := range projects {
			if w.ctx.Err() != nil {
				return
			}
			head := ""
			if p.Discovery.GitDir != "" {
				head = git.Head(p.Discovery)
			}
			tls := loadProjectTimelines(w.ctx, p, opts)
			w.mu.Lock()
			w.memTimelines[p.Project.ID] = workerTimelineEntry{head: head, timelines: tls}
			w.mu.Unlock()
		}
	}()
}

func (w *StatsWorker) timelinesForProject(p project.Config) (map[string]stats.SourceTimeline, bool) {
	tls, needs := readCachedProjectTimelines(p)
	if !needs {
		return tls, false
	}
	head := ""
	if p.Discovery.GitDir != "" {
		head = git.Head(p.Discovery)
	}
	w.mu.Lock()
	entry, ok := w.memTimelines[p.Project.ID]
	w.mu.Unlock()
	if ok && entry.head == head {
		return entry.timelines, false
	}
	return tls, true
}

func (w *StatsWorker) startActivityRefresh(repos []activityRepo, wantSince time.Time) {
	w.mu.Lock()
	if w.activityRefreshing {
		w.mu.Unlock()
		return
	}
	w.activityRefreshing = true
	w.refreshWG.Add(1)
	w.mu.Unlock()

	opts := w.activityOpts
	go func() {
		defer w.refreshWG.Done()
		defer func() {
			w.mu.Lock()
			w.activityRefreshing = false
			w.mu.Unlock()
			select {
			case w.activityDone <- struct{}{}:
			default:
			}
		}()
		for _, repo := range repos {
			if w.ctx.Err() != nil {
				return
			}
			in := loadRepoActivityInput(w.ctx, repo, wantSince, opts)
			w.mu.Lock()
			w.memActivity[repo.commonDir] = workerActivityEntry{
				branch: repo.branch,
				head:   repo.head,
				since:  wantSince,
				input:  in,
			}
			w.mu.Unlock()
		}
	}()
}

func (w *StatsWorker) activityForScope(scopeProject string, win stats.Window) (stats.ActivityPanel, []activityRepo) {
	w.mu.Lock()
	mem := maps.Clone(w.memActivity)
	w.mu.Unlock()
	return readCachedActivityPanel(w.cfg, scopeProject, win, mem)
}

func (w *StatsWorker) startProofRefresh(tasks []proofRefreshTask) {
	w.mu.Lock()
	if w.proofRefreshing {
		w.mu.Unlock()
		return
	}
	w.proofRefreshing = true
	w.refreshWG.Add(1)
	w.mu.Unlock()

	opts := w.proofOpts
	go func() {
		defer w.refreshWG.Done()
		defer func() {
			w.mu.Lock()
			w.proofRefreshing = false
			w.mu.Unlock()
			select {
			case w.proofDone <- struct{}{}:
			default:
			}
		}()
		for _, task := range tasks {
			if w.ctx.Err() != nil {
				return
			}
			w.mu.Lock()
			mem := maps.Clone(w.memProof)
			w.mu.Unlock()
			criteriaSources := projectCriteriaSources(task.cfg, nil, task.candidates)
			_, entry := loadProjectProofInput(w.ctx, task.cfg, criteriaSources, task.candidates, task.state, mem, opts)
			if entry.head != "" {
				w.mu.Lock()
				w.memProof[task.cfg.Project.ID] = entry
				w.mu.Unlock()
			}
		}
	}()
}

func (w *StatsWorker) proofForProject(p project.Config, criteriaSources map[string]bool, candidates []model.Item) (*stats.ProofInput, bool) {
	w.mu.Lock()
	mem := maps.Clone(w.memProof)
	w.mu.Unlock()
	return readCachedProofInput(p, criteriaSources, candidates, mem)
}

func (w *StatsWorker) publish(res StatsResult) {
	// Never block on UI sends (design.md §11 hazard 6).
	select {
	case <-w.results:
	default:
	}
	select {
	case w.results <- res:
	default:
	}
}

func (w *StatsWorker) run() {
	defer close(w.done)

	var archivedGen uint64
	var archivedScope string
	var archivedLoaded bool
	var archivedItems []model.Item
	var lastReq statsRequest

	handle := func(req statsRequest) {
		if req.snapshot == nil || req.ctx.Err() != nil {
			return
		}
		now := w.now()
		win, err := ParseStatsWindow(req.query.Since, now)
		if err != nil {
			w.publish(StatsResult{Request: req.id, Generation: req.snapshot.Generation, Query: req.query.Query, Since: req.query.Since, Error: err})
			return
		}
		parsed, err := query.Parse(req.query.Query, query.Options{})
		if err != nil {
			w.publish(StatsResult{Request: req.id, Generation: req.snapshot.Generation, Query: req.query.Query, Since: req.query.Since, Error: err})
			return
		}
		_, _, applied := parsed.SplitState()
		applied.Sort = nil
		applied.Group = ""
		appliedText := applied.String()

		if !archivedLoaded || archivedGen != req.snapshot.Generation || archivedScope != req.query.Project {
			items, loadErr := loadArchivedForStats(req.ctx, w.cfg, req.query.Project)
			if req.ctx.Err() != nil {
				return
			}
			if loadErr == nil {
				archivedItems = items
				archivedGen = req.snapshot.Generation
				archivedScope = req.query.Project
				archivedLoaded = true
			}
		}

		var report stats.Report
		var refreshProjects []project.Config
		var refreshActivity []activityRepo
		var refreshProof []proofRefreshTask
		if w.cfg.Workspace != nil && req.query.Project == "" {
			report, refreshProjects, refreshActivity, refreshProof, err = w.computeWorkspace(req.ctx, req.snapshot, req.query.Changes, archivedItems, applied, appliedText, win, now)
		} else {
			report, refreshProjects, refreshActivity, refreshProof, err = w.computeSingle(req.ctx, req.snapshot, req.query.Project, req.query.Changes, archivedItems, applied, win, now)
		}
		if req.ctx.Err() != nil {
			return
		}
		if err != nil {
			w.publish(StatsResult{Request: req.id, Generation: req.snapshot.Generation, Query: req.query.Query, Since: req.query.Since, Error: err})
			return
		}
		w.publish(StatsResult{
			Request:    req.id,
			Generation: req.snapshot.Generation,
			Query:      req.query.Query,
			Since:      req.query.Since,
			Report:     report,
		})
		if len(refreshProjects) > 0 {
			w.startTimelineRefresh(refreshProjects, now)
		}
		if len(refreshActivity) > 0 {
			w.startActivityRefresh(refreshActivity, win.Since)
		}
		if len(refreshProof) > 0 {
			w.startProofRefresh(refreshProof)
		}
	}

	for {
		select {
		case <-w.ctx.Done():
			return
		case req := <-w.requests:
			lastReq = req
			handle(req)
		case <-w.timelineDone:
			if lastReq.snapshot != nil && lastReq.ctx.Err() == nil {
				handle(lastReq)
			}
		case <-w.activityDone:
			if lastReq.snapshot != nil && lastReq.ctx.Err() == nil {
				handle(lastReq)
			}
		case <-w.proofDone:
			if lastReq.snapshot != nil && lastReq.ctx.Err() == nil {
				handle(lastReq)
			}
		}
	}
}

func (w *StatsWorker) computeSingle(ctx context.Context, snap *Snapshot, scopeProject string, state *changes.State, archived []model.Item, applied query.Query, win stats.Window, now time.Time) (stats.Report, []project.Config, []activityRepo, []proofRefreshTask, error) {
	cfg := w.cfg
	var localByAlias map[string]string
	if w.cfg.Workspace != nil && scopeProject != "" {
		snap = workspaceSnapshot(w.cfg, snap, scopeProject)
		for _, p := range w.cfg.Workspace.Projects {
			if p.Project.ID == scopeProject {
				cfg = p
				break
			}
		}
		localByAlias = map[string]string{}
		for alias, entry := range w.cfg.Workspace.Sources {
			if w.cfg.Workspace.Projects[entry.Project].Project.ID == scopeProject {
				localByAlias[alias] = entry.ID
			}
		}
	}
	base := query.Snapshot{
		Settings:     cfg.Settings,
		Me:           cfg.Identities(),
		Now:          now,
		Items:        make([]model.Item, 0, snap.Len()+len(archived)),
		States:       make(map[model.Ref]query.State, snap.Len()+len(archived)),
		Sprints:      snap.Sprints(),
		Coordination: false,
	}
	for ref, r := range snap.records {
		if ctx.Err() != nil {
			return stats.Report{}, nil, nil, nil, ctx.Err()
		}
		base.Items = append(base.Items, *r.item)
		base.States[ref] = query.State{Pending: r.edit.Pending, Archived: r.archived}
	}
	for _, item := range archived {
		if ctx.Err() != nil {
			return stats.Report{}, nil, nil, nil, ctx.Err()
		}
		if _, exists := base.States[item.Ref]; exists {
			continue
		}
		base.Items = append(base.Items, item)
		base.States[item.Ref] = query.State{Archived: true}
	}
	if errs := applied.Validate(base); len(errs) > 0 {
		return stats.Report{}, nil, nil, nil, errs[0]
	}
	panels := w.panels
	if panels.Reviews == nil {
		panels.Reviews = func(context.Context) (stats.ReviewsPanel, error) {
			return cachedReviewsPanel(w.cfg, scopeProject, state, win, now), nil
		}
	}
	var refreshActivity []activityRepo
	if panels.Activity == nil {
		actPanel, needsAct := w.activityForScope(scopeProject, win)
		refreshActivity = needsAct
		panels.Activity = func(context.Context) (stats.ActivityPanel, error) {
			return actPanel, nil
		}
	}
	var flowIn stats.FlowInputs
	var proofIn *stats.ProofInput
	var refresh []project.Config
	var refreshProof []proofRefreshTask
	if panels.Flow == nil {
		timelines, needs := w.timelinesForProject(cfg)
		if needs {
			refresh = []project.Config{cfg}
		}
		criteriaSources := projectCriteriaSources(cfg, nil, base.Items)
		candidates := proofCandidates(base, applied, win, timelines, criteriaSources)
		var needsProof bool
		proofIn, needsProof = w.proofForProject(cfg, criteriaSources, candidates)
		if needsProof {
			refreshProof = []proofRefreshTask{{cfg: cfg, candidates: candidates, state: state}}
		}
		flowIn = stats.FlowInputs{Timelines: timelines, Proof: proofIn}
	}
	if panels.Agents == nil {
		panels.Agents = func(pctx context.Context) (stats.AgentsPanel, error) {
			return loadAgentsPanelWithProof(pctx, cfg, base, applied, win, localByAlias, proofIn)
		}
	}
	report, err := ComputeStatsWithInputs(ctx, base, applied, win, now, flowIn, panels)
	return report, refresh, refreshActivity, refreshProof, err
}

func (w *StatsWorker) computeWorkspace(ctx context.Context, snap *Snapshot, state *changes.State, archived []model.Item, applied query.Query, appliedText string, win stats.Window, now time.Time) (stats.Report, []project.Config, []activityRepo, []proofRefreshTask, error) {
	wsSnap := workspaceSnapshot(w.cfg, snap, "")
	byProject := make(map[string]*query.Snapshot, len(w.cfg.Workspace.Projects))
	aliasByProject := make(map[string]map[string]string, len(w.cfg.Workspace.Projects))
	for alias, entry := range w.cfg.Workspace.Sources {
		pid := w.cfg.Workspace.Projects[entry.Project].Project.ID
		if aliasByProject[pid] == nil {
			aliasByProject[pid] = map[string]string{}
		}
		aliasByProject[pid][entry.ID] = alias
	}
	combined := query.Snapshot{
		Settings:     w.cfg.Settings,
		Me:           w.cfg.Identities(),
		Now:          now,
		States:       make(map[model.Ref]query.State, wsSnap.Len()+len(archived)),
		Sprints:      wsSnap.Sprints(),
		Coordination: false,
	}
	for _, p := range w.cfg.Workspace.Projects {
		me := maps.Clone(p.Identities())
		for local, alias := range aliasByProject[p.Project.ID] {
			if v, ok := me[local]; ok {
				me[alias] = v
			}
		}
		byProject[p.Project.ID] = &query.Snapshot{
			Settings: p.Settings,
			Me:       me,
			Now:      now,
			States:   map[model.Ref]query.State{},
			Sprints:  wsSnap.Sprints(),
		}
	}
	for ref, r := range wsSnap.records {
		if ctx.Err() != nil {
			return stats.Report{}, nil, nil, nil, ctx.Err()
		}
		item := *r.item
		st := query.State{Pending: r.edit.Pending, Archived: r.archived}
		combined.Items = append(combined.Items, item)
		combined.States[ref] = st
		if ps := byProject[item.Project]; ps != nil {
			ps.Items = append(ps.Items, item)
			ps.States[ref] = st
		}
	}
	for _, item := range archived {
		if ctx.Err() != nil {
			return stats.Report{}, nil, nil, nil, ctx.Err()
		}
		if _, exists := combined.States[item.Ref]; exists {
			continue
		}
		st := query.State{Archived: true}
		combined.Items = append(combined.Items, item)
		combined.States[item.Ref] = st
		if ps := byProject[item.Project]; ps != nil {
			ps.Items = append(ps.Items, item)
			ps.States[item.Ref] = st
		}
	}
	if errs := applied.Validate(combined); len(errs) > 0 {
		return stats.Report{}, nil, nil, nil, errs[0]
	}

	parts := make([]stats.FlowSamples, 0, len(w.cfg.Workspace.Projects))
	projects := make([]stats.ProjectRef, 0, len(w.cfg.Workspace.Projects))
	proofByProject := make(map[string]*stats.ProofInput, len(w.cfg.Workspace.Projects))
	var refresh []project.Config
	var refreshProof []proofRefreshTask
	for _, p := range w.cfg.Workspace.Projects {
		projects = append(projects, stats.ProjectRef{ID: p.Project.ID, Root: p.Discovery.ControlRoot})
		ps := byProject[p.Project.ID]
		var flowIn stats.FlowInputs
		if w.panels.Flow == nil {
			rawTL, needs := w.timelinesForProject(p)
			if needs {
				refresh = append(refresh, p)
			}
			timelines := make(map[string]stats.SourceTimeline, len(rawTL)*2)
			for local, tl := range rawTL {
				timelines[local] = tl
				if alias, ok := aliasByProject[p.Project.ID][local]; ok {
					timelines[alias] = tl
				}
			}
			criteriaSources := projectCriteriaSources(p, aliasByProject[p.Project.ID], ps.Items)
			candidates := proofCandidates(*ps, applied, win, timelines, criteriaSources)
			proofIn, needsProof := w.proofForProject(p, criteriaSources, candidates)
			if needsProof {
				refreshProof = append(refreshProof, proofRefreshTask{cfg: p, candidates: candidates, state: state})
			}
			proofByProject[p.Project.ID] = proofIn
			flowIn = stats.FlowInputs{Timelines: timelines, Proof: proofIn}
		}
		samples, err := stats.ComputeFlowWithInputs(ctx, *ps, applied, win, now, flowIn)
		if err != nil {
			return stats.Report{}, nil, nil, nil, err
		}
		parts = append(parts, samples)
	}

	report := stats.Report{
		Window:   win,
		Projects: projects,
		Flow:     stats.MergeFlow(appliedText, len(win.Bounds), parts...),
		Reviews:  stats.UnavailableReviews(stats.NotImplementedReason),
		Activity: stats.UnavailableActivity(stats.NotImplementedReason),
		Agents:   stats.UnavailableAgents(stats.NotImplementedReason),
	}
	panels := w.panels
	if panels.Reviews == nil {
		panels.Reviews = func(context.Context) (stats.ReviewsPanel, error) {
			return cachedReviewsPanel(w.cfg, "", state, win, now), nil
		}
	}
	var refreshActivity []activityRepo
	if panels.Activity == nil {
		actPanel, needsAct := w.activityForScope("", win)
		refreshActivity = needsAct
		panels.Activity = func(context.Context) (stats.ActivityPanel, error) {
			return actPanel, nil
		}
	}
	if panels.Flow != nil {
		if panel, err := panels.Flow(ctx); err != nil {
			report.Flow = stats.UnavailableFlow(panelErrorReason(err))
		} else {
			report.Flow = panel
		}
	}
	if panels.Agents == nil {
		snaps := make(map[string]query.Snapshot, len(byProject))
		for pid, ps := range byProject {
			snaps[pid] = *ps
		}
		panels.Agents = func(pctx context.Context) (stats.AgentsPanel, error) {
			return loadWorkspaceAgentsPanelWithProof(pctx, w.cfg, snaps, applied, win, proofByProject)
		}
	}
	populateSecondaryPanels(ctx, &report, panels)
	return report, refresh, refreshActivity, refreshProof, nil
}

// loadArchivedForStats loads archived items from local sources (native and
// backlog-md) on the stats worker without touching the live Store snapshot.
// Remote sources are never queried over the network from the stats worker.
func loadArchivedForStats(ctx context.Context, cfg project.Config, scopeProject string) ([]model.Item, error) {
	if cfg.Workspace != nil {
		var all []model.Item
		for alias, entry := range cfg.Workspace.Sources {
			p := cfg.Workspace.Projects[entry.Project]
			if scopeProject != "" && p.Project.ID != scopeProject {
				continue
			}
			for _, c := range p.Sources {
				if c.ID != entry.ID {
					continue
				}
				items, err := loadLocalSourceArchive(ctx, p, c)
				if err != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					continue
				}
				for _, item := range items {
					if scopeProject == "" {
						item.Ref.Source = alias
					}
					item.Project = p.Project.ID
					all = append(all, item)
				}
			}
		}
		return all, nil
	}
	var all []model.Item
	for _, c := range cfg.Sources {
		items, err := loadLocalSourceArchive(ctx, cfg, c)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue
		}
		all = append(all, items...)
	}
	return all, nil
}

func loadLocalSourceArchive(ctx context.Context, cfg project.Config, c project.SourceConfig) ([]model.Item, error) {
	if c.Type != "native" && c.Type != "backlog-md" {
		return nil, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	path := c.Path
	if !filepath.IsAbs(path) {
		path = filepath.Join(cfg.Discovery.ControlRoot, path)
	}
	archiveDir := filepath.Join(path, "archive")
	if c.Type == "backlog-md" {
		archiveDir = filepath.Join(path, "archive", "tasks")
	}
	if !dirHasMarkdown(archiveDir) {
		return nil, nil
	}
	backend, err := readSource(cfg, c)
	if err != nil {
		return nil, err
	}
	delta, err := loadObservation(ctx, backend, source.Cursor{IncludeArchive: true})
	if err != nil {
		return nil, err
	}
	var archived []model.Item
	for _, item := range delta.Items {
		if delta.Archived[item.Ref] {
			archived = append(archived, item)
		}
	}
	return archived, nil
}

func dirHasMarkdown(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
			return true
		}
	}
	return false
}
