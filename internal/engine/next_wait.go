package engine

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/source"
)

type NextWaitReason string

const (
	NextWaitReady      NextWaitReason = "ready"
	NextWaitTimeout    NextWaitReason = "timeout"
	NextWaitEmpty      NextWaitReason = "empty"
	NextWaitAllBlocked NextWaitReason = "all-blocked"
)

type NextWaitOptions struct {
	Query           string
	Limit           int
	Explain         bool
	Claim           bool
	Start           bool
	Timeout         time.Duration
	Poll            time.Duration
	ExitWhenSettled bool
	Now             func() time.Time
}

type NextWaitResult struct {
	Items        []model.Item      `json:"items"`
	Summary      ReadinessSummary  `json:"summary"`
	Explanations []NextExplanation `json:"explanations,omitempty"`
	Waited       bool              `json:"waited"`
	Reason       NextWaitReason    `json:"reason"`
	Warnings     []string          `json:"-"`
	*NextOutcome
}

type claimWatcher interface {
	WatchClaims(ctx context.Context, resources []string, timeout time.Duration) error
}

const defaultNextWaitPoll = 5 * time.Second

type projectClaimWatch struct {
	cfg       project.Config
	resources []string
}

type nextEval struct {
	items            []model.Item
	summary          ReadinessSummary
	explanations     []NextExplanation
	outcome          *NextOutcome
	warnings         []string
	activeResources  []string
	projectClaims    []projectClaimWatch
	externalWatchers []externalBlockerSource
	nextExpiry       time.Time
	contended        bool
}

// NextWait evaluates readiness immediately and, when no ready item is available
// (and not settled under ExitWhenSettled), blocks on native source watchers,
// Worklease claim lifecycle watching, claim expiry timers, and poll ticks
// without a daemon.
func NextWait(ctx context.Context, cfg project.Config, opts NextWaitOptions) (NextWaitResult, error) {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	poll := opts.Poll
	if poll <= 0 {
		poll = defaultNextWaitPoll
	}
	var deadline time.Time
	if opts.Timeout > 0 {
		deadline = nowFn().Add(opts.Timeout)
	}

	evaluate := func(evalCtx context.Context) (nextEval, error) {
		if opts.Claim {
			return evaluateNextClaim(evalCtx, cfg, opts, nowFn())
		}
		return evaluateNextRead(evalCtx, cfg, opts, nowFn())
	}

	finish := func(ev nextEval, waited bool, reason NextWaitReason) NextWaitResult {
		items := ev.items
		if items == nil {
			items = []model.Item{}
		}
		return NextWaitResult{
			Items:        items,
			Summary:      ev.summary,
			Explanations: ev.explanations,
			Waited:       waited,
			Reason:       reason,
			Warnings:     ev.warnings,
			NextOutcome:  ev.outcome,
		}
	}

	settledReason := func(ev nextEval) (NextWaitReason, bool) {
		if !opts.ExitWhenSettled {
			return "", false
		}
		if ev.contended || ev.summary.ReadyUnclaimed > 0 || ev.summary.ActiveClaims > 0 || ev.summary.BlockedByInFlight > 0 {
			return "", false
		}
		if ev.summary.BlockedExternally > 0 {
			return NextWaitAllBlocked, true
		}
		return NextWaitEmpty, true
	}

	ev, err := evaluate(ctx)
	if err != nil {
		return finish(ev, false, ""), err
	}
	if len(ev.items) > 0 {
		return finish(ev, false, NextWaitReady), nil
	}
	if reason, ok := settledReason(ev); ok {
		return finish(ev, false, reason), nil
	}
	if opts.Timeout > 0 && !nowFn().Before(deadline) {
		return finish(ev, false, NextWaitTimeout), nil
	}

	watchCtx, cancelWatch := context.WithCancel(ctx)
	var watchWG sync.WaitGroup
	defer func() {
		cancelWatch()
		watchWG.Wait()
	}()

	fileWake := make(chan struct{}, 1)
	startNextWatchers(watchCtx, cfg, ev.externalWatchers, fileWake, &watchWG)

	c, _ := Coordination(ctx)
	cw, hasClaimWatcher := c.(claimWatcher)
	var lastWatched []string
	var lastWatchFast bool

	for {
		if opts.Claim && ev.contended && ev.summary.ReadyUnclaimed > 0 {
			if opts.Timeout > 0 && !nowFn().Before(deadline) {
				return finish(ev, true, NextWaitTimeout), nil
			}
			ev, err = evaluate(ctx)
			if err != nil {
				return finish(ev, true, ""), err
			}
			if len(ev.items) > 0 {
				return finish(ev, true, NextWaitReady), nil
			}
			if reason, ok := settledReason(ev); ok {
				return finish(ev, true, reason), nil
			}
		}

		now := nowFn()
		var remaining time.Duration
		var timeoutCh <-chan time.Time
		var timeoutTimer *time.Timer
		if opts.Timeout > 0 {
			remaining = deadline.Sub(now)
			if remaining <= 0 {
				return finish(ev, true, NextWaitTimeout), nil
			}
			timeoutTimer = time.NewTimer(remaining)
			timeoutCh = timeoutTimer.C
		}

		pollTimer := time.NewTimer(poll)
		var expiryTimer *time.Timer
		var expiryCh <-chan time.Time
		var untilExpiry time.Duration
		if !ev.nextExpiry.IsZero() {
			untilExpiry = ev.nextExpiry.Sub(now)
			if untilExpiry <= 0 {
				untilExpiry = 10 * time.Millisecond
			} else {
				untilExpiry += 10 * time.Millisecond
			}
			expiryTimer = time.NewTimer(untilExpiry)
			expiryCh = expiryTimer.C
		}

		var claimWake chan struct{}
		var cancelClaim context.CancelFunc
		var claimWG sync.WaitGroup
		var claimStart time.Time
		skipClaimWatch := lastWatchFast && slices.Equal(lastWatched, ev.activeResources)
		if !skipClaimWatch {
			watchTimeout := time.Hour
			if opts.Timeout > 0 && remaining < watchTimeout {
				watchTimeout = remaining
			}
			if untilExpiry > 0 && untilExpiry+time.Second < watchTimeout {
				watchTimeout = untilExpiry + time.Second
			}
			if cfg.Workspace != nil && len(ev.projectClaims) > 0 {
				var claimCtx context.Context
				for _, pw := range ev.projectClaims {
					if len(pw.resources) == 0 || !pw.cfg.Coordination.Enabled() {
						continue
					}
					pc, _ := Coordination(ProjectContext(ctx, pw.cfg))
					pcw, ok := pc.(claimWatcher)
					if !ok {
						continue
					}
					if claimWake == nil {
						claimWake = make(chan struct{}, 1)
						claimCtx, cancelClaim = context.WithCancel(watchCtx)
						claimStart = nowFn()
					}
					resources := slices.Clone(pw.resources)
					claimWG.Go(func() {
						if err := pcw.WatchClaims(claimCtx, resources, watchTimeout); err == nil {
							latest(claimWake, struct{}{})
						}
					})
				}
			} else if hasClaimWatcher && len(ev.activeResources) > 0 {
				claimWake = make(chan struct{}, 1)
				var claimCtx context.Context
				claimCtx, cancelClaim = context.WithCancel(watchCtx)
				resources := slices.Clone(ev.activeResources)
				claimStart = nowFn()
				claimWG.Go(func() {
					if err := cw.WatchClaims(claimCtx, resources, watchTimeout); err == nil {
						latest(claimWake, struct{}{})
					}
				})
			}
		}

		var timedOut bool
		var wokeByClaim bool
		select {
		case <-ctx.Done():
			stopTimer(timeoutTimer)
			stopTimer(pollTimer)
			stopTimer(expiryTimer)
			if cancelClaim != nil {
				cancelClaim()
				claimWG.Wait()
			}
			return finish(ev, true, ""), ctx.Err()
		case <-timeoutCh:
			timedOut = true
		case <-fileWake:
		case <-claimWake:
			wokeByClaim = true
		case <-expiryCh:
		case <-pollTimer.C:
		}

		stopTimer(timeoutTimer)
		stopTimer(pollTimer)
		stopTimer(expiryTimer)
		if cancelClaim != nil {
			cancelClaim()
			claimWG.Wait()
		}
		if wokeByClaim {
			lastWatched = slices.Clone(ev.activeResources)
			lastWatchFast = nowFn().Sub(claimStart) < 20*time.Millisecond
		} else {
			lastWatched = nil
			lastWatchFast = false
		}

		if timedOut {
			return finish(ev, true, NextWaitTimeout), nil
		}

		ev, err = evaluate(ctx)
		if err != nil {
			return finish(ev, true, ""), err
		}
		if len(ev.items) > 0 {
			return finish(ev, true, NextWaitReady), nil
		}
		if reason, ok := settledReason(ev); ok {
			return finish(ev, true, reason), nil
		}
	}
}

func evaluateNextRead(ctx context.Context, cfg project.Config, opts NextWaitOptions, now time.Time) (nextEval, error) {
	snap, err := LoadReads(ctx, cfg, false, opts.Query)
	if err != nil {
		return nextEval{}, err
	}
	q, err := snap.Parse(opts.Query)
	if err != nil {
		return nextEval{}, source.Refuse("usage", err.Error())
	}
	if len(q.Sort) > 0 || q.Group != "" {
		return nextEval{}, source.Refuse("usage", "next uses readiness ranking; sort and group are not supported")
	}
	byRef := make(map[model.Ref]int, len(snap.Query.Items))
	for n, i := range snap.Query.Items {
		byRef[i.Ref] = n
	}
	out := nextEval{
		items:    []model.Item{},
		summary:  snap.Ranking.Summary,
		warnings: snap.Warnings,
	}
	for _, e := range snap.Ranking.Items {
		i := snap.Query.Items[byRef[e.Ref]]
		match := q.Match(i, snap.Query, nil)
		included := e.Readiness == Ready && match && (opts.Limit == 0 || len(out.items) < opts.Limit)
		if included {
			out.items = append(out.items, i)
		} else if e.Readiness == Ready {
			code := "limit"
			if !match {
				code = "query"
			}
			e.Reasons = append(slices.Clone(e.Reasons), Reason{Code: code})
		}
		if opts.Explain {
			out.explanations = append(out.explanations, NextExplanation{Explanation: e, Included: included})
		}
	}
	out.activeResources, out.projectClaims, out.nextExpiry = snap.activeClaimWatch(cfg, now)
	out.externalWatchers = snap.externalWatchers
	return out, nil
}

func evaluateNextClaim(ctx context.Context, cfg project.Config, opts NextWaitOptions, now time.Time) (nextEval, error) {
	res, err := NextClaim(ctx, cfg, NextClaimOptions{Query: opts.Query, Start: opts.Start, Explain: opts.Explain})
	out := nextEval{
		items:        res.Items,
		explanations: res.Explanations,
		outcome:      &res.NextOutcome,
	}
	for _, attempt := range res.Attempts {
		if attempt.Claim.Outcome == model.ClaimContended {
			out.contended = true
			break
		}
	}
	if err != nil {
		return out, err
	}
	snap, snapErr := LoadReads(ctx, cfg, false, opts.Query)
	if snapErr != nil {
		if len(out.items) > 0 {
			return out, nil
		}
		return out, snapErr
	}
	out.summary = snap.Ranking.Summary
	out.warnings = snap.Warnings
	out.activeResources, out.projectClaims, out.nextExpiry = snap.activeClaimWatch(cfg, now)
	out.externalWatchers = snap.externalWatchers
	return out, nil
}

func (s ReadSnapshot) activeClaimWatch(cfg project.Config, now time.Time) (resources []string, perProject []projectClaimWatch, nextExpiry time.Time) {
	seen := map[string]bool{}
	byProject := map[string]map[string]bool{}
	projectCfg := map[string]project.Config{}
	if cfg.Workspace != nil {
		for _, p := range cfg.Workspace.Projects {
			projectCfg[p.Project.ID] = p
		}
	}
	for _, item := range s.Query.Items {
		if closed(item) {
			continue
		}
		claim, ok := s.claims[item.Ref]
		if !ok || !claim.ExpiresAt.After(now) {
			continue
		}
		if nextExpiry.IsZero() || claim.ExpiresAt.Before(nextExpiry) {
			nextExpiry = claim.ExpiresAt
		}
		for _, r := range claim.Resources {
			if r != "" && !strings.Contains(r, "[REDACTED]") {
				if !seen[r] {
					seen[r] = true
					resources = append(resources, r)
				}
				if cfg.Workspace != nil && item.Project != "" {
					if byProject[item.Project] == nil {
						byProject[item.Project] = map[string]bool{}
					}
					byProject[item.Project][r] = true
				}
			}
		}
	}
	slices.Sort(resources)
	if cfg.Workspace != nil {
		for _, p := range cfg.Workspace.Projects {
			set := byProject[p.Project.ID]
			if len(set) == 0 {
				continue
			}
			var list []string
			for r := range set {
				list = append(list, r)
			}
			slices.Sort(list)
			perProject = append(perProject, projectClaimWatch{cfg: projectCfg[p.Project.ID], resources: list})
		}
	}
	return resources, perProject, nextExpiry
}

func startNextWatchers(ctx context.Context, cfg project.Config, external []externalBlockerSource, wake chan struct{}, wg *sync.WaitGroup) {
	for i, configured := range cfg.Sources {
		if cfg.Workspace != nil && !workspaceSourceTrusted(cfg, configured.ID) || cfg.Workspace == nil && cfg.RequireTrusted(fmt.Sprintf("sources[%d]", i)) != nil {
			continue
		}
		backend, err := readSource(cfg, configured)
		if err != nil {
			continue
		}
		watcher, ok := backend.(source.Watcher)
		if !ok {
			continue
		}
		wg.Go(func() {
			_ = watcher.Watch(ctx, func() { latest(wake, struct{}{}) })
		})
	}
	seenExt := map[[2]string]bool{}
	for _, ext := range external {
		key := [2]string{ext.cfg.Discovery.ControlRoot, ext.source.ID}
		if seenExt[key] {
			continue
		}
		seenExt[key] = true
		backend, err := openRawSource(ext.cfg, ext.source)
		if err != nil {
			continue
		}
		watcher, ok := backend.(source.Watcher)
		if !ok {
			continue
		}
		wg.Go(func() {
			_ = watcher.Watch(ctx, func() { latest(wake, struct{}{}) })
		})
	}
}

func stopTimer(t *time.Timer) {
	if t != nil {
		t.Stop()
	}
}
