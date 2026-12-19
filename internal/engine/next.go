package engine

import (
	"context"
	"slices"
	"strings"

	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/source"
)

// NextOutcome separates selection/ownership from the optional status write.
// Attempts records candidate claim decisions, in order; held/run resumes need none.
type NextOutcome struct {
	Attempts []NextAttempt      `json:"attempts"`
	Resumed  bool               `json:"resumed"`
	Claim    *model.ClaimResult `json:"claim,omitempty"`
	Status   string             `json:"status"`
}
type NextAttempt struct {
	Ref   model.Ref         `json:"ref"`
	Claim model.ClaimResult `json:"claim"`
}
type NextExplanation struct {
	Explanation
	Included bool `json:"included"`
}
type NextClaimResult struct {
	Items        []model.Item      `json:"items"`
	Explanations []NextExplanation `json:"explanations,omitempty"`
	NextOutcome
}
type NextClaimOptions struct {
	Query   string
	Start   bool
	Explain bool
}

// NextClaim inspects ownership before selecting work. Only an authoritative
// empty session enters one ranked snapshot, with one no-wait acquire per item.
// The coordinator, not a cached overlay, decides contention and ownership.
func NextClaim(ctx context.Context, cfg project.Config, options NextClaimOptions) (out NextClaimResult, err error) {
	out.Items = []model.Item{}
	out.Attempts = []NextAttempt{}
	out.Status = "not-requested"
	if options.Start {
		out.Status = "not-written"
	}
	c, caller := Coordination(ctx)
	if err = RequireSession(caller); err != nil {
		return out, err
	}
	if cfg.Workspace != nil {
		return nextClaimWorkspace(ctx, cfg, caller, options)
	}
	if c == nil || !cfg.Coordination.Enabled() {
		return out, source.Refuse("unavailable", "coordination is not configured")
	}
	if message := claimsUnsupported(c); message != "" {
		return out, source.Refuse("unavailable", message)
	}
	var item model.Item
	var claim model.ClaimResult
	// The start status resolves per source before any acquire (D35).
	start := ""
	if caller.Run != "" {
		claim = c.VerifyRun(ctx, caller, "")
		out.Claim = &claim
		if claim.Outcome != model.ClaimRunManaged {
			return out, claimError(claim)
		}
		item, err = claimedNextItem(ctx, cfg, c, claim.Claim)
		if err != nil {
			return out, err
		}
		// A worker that already finished its item must not reopen it with --start.
		if closed(item) {
			return out, source.Refuse("claim-held", "run holds closed item "+item.Ref.Source+":"+item.Ref.ID)
		}
		out.Resumed = true
	} else {
		state := c.InspectSession(ctx, caller)
		switch state.State {
		case model.SessionHeld, model.SessionPending:
			item, err = claimedNextItem(ctx, cfg, c, state.Claim)
			if err != nil {
				return out, err
			}
			if closed(item) {
				return out, source.Refuse("claim-held", "session holds closed item "+item.Ref.Source+":"+item.Ref.ID)
			}
			if state.State == model.SessionPending {
				claim = c.ResumeAcquire(ctx, caller, state.Recovery)
				claim = nextAcquireResult(claim)
				out.Attempts = append(out.Attempts, NextAttempt{item.Ref, claim})
				out.Claim = &claim
				if !ClaimSucceeded(claim) {
					return out, claimError(claim)
				}
				if claim.Claim == nil || state.Claim.ID != claim.Claim.ID || !slices.Equal(state.Claim.Resources, claim.Claim.Resources) {
					claim.Outcome, claim.Reason, claim.Message = model.ClaimUncertain, "unknown-outcome", "replay did not confirm the retained claim identity"
					out.Attempts[len(out.Attempts)-1].Claim = claim
					return out, claimError(claim)
				}
				recordClaimEvent(ctx, item, "claim.acquired", &claim)
				out.Attempts[len(out.Attempts)-1].Claim = claim
			} else {
				resource, _ := c.Resource(item)
				claim = model.ClaimResult{Outcome: model.ClaimHeld, Resource: resource, Claim: state.Claim, ExpiresAt: state.Claim.ExpiresAt}
				out.Claim = &claim
			}
			out.Resumed = true
		case model.SessionAbsent:
			// Ignore the claim overlay for selection: known contention must be
			// observable as an attempt, and List cannot authorize an acquire.
			selection := cfg
			selection.Coordination = project.CoordinationConfig{}
			snap, e := LoadReads(ctx, selection, false, options.Query)
			if e != nil {
				return out, e
			}
			q, e := snap.Parse(options.Query)
			if e != nil {
				return out, source.Refuse("usage", e.Error())
			}
			if len(q.Sort) > 0 || q.Group != "" {
				return out, source.Refuse("usage", "next uses readiness ranking; sort and group are not supported")
			}
			// changed records remote candidates a fresh read made unready.
			changed := map[model.Ref]bool{}
			byRef := make(map[model.Ref]model.Item, len(snap.Query.Items))
			for _, candidate := range snap.Query.Items {
				byRef[candidate.Ref] = candidate
			}
			if options.Explain {
				defer func() {
					attempts := map[model.Ref]model.ClaimResult{}
					for _, attempt := range out.Attempts {
						attempts[attempt.Ref] = attempt.Claim
					}
					for _, explanation := range snap.Ranking.Items {
						candidate := byRef[explanation.Ref]
						included := len(out.Items) == 1 && out.Items[0].Ref == explanation.Ref
						if explanation.Readiness == Ready && !included {
							code := "selection-stopped"
							if !q.Match(candidate, snap.Query, nil) {
								code = "query"
							} else if changed[explanation.Ref] {
								code = "changed"
							} else if attempt, ok := attempts[explanation.Ref]; ok {
								code = string(attempt.Outcome)
								if attempt.Reason != "" {
									code = attempt.Reason
								}
							}
							explanation.Reasons = append(slices.Clone(explanation.Reasons), Reason{Code: code})
						}
						out.Explanations = append(out.Explanations, NextExplanation{explanation, included})
					}
				}()
			}
			for _, ref := range snap.Ranking.Candidates {
				candidate := byRef[ref]
				if !q.Match(candidate, snap.Query, nil) {
					continue
				}
				// A provider's minute change window can miss relation edits and
				// deletions, so confirm the cached row before acquiring it.
				if remoteSource(cfg, ref.Source) {
					fresh, e := ReadItem(ctx, selection, ref)
					if e != nil && ErrorReason(e) != "not-found" {
						return out, e
					}
					if e != nil || snap.reassess(fresh).Readiness != Ready || !q.Match(fresh, snap.Query, nil) {
						changed[ref] = true
						continue
					}
					candidate = fresh
				}
				if options.Start {
					if start, e = WorkflowStatus(ctx, cfg, candidate, model.Active); e != nil {
						return out, e
					}
				}
				// Reinspect for each attempt so a same-session inspection race
				// cannot authorize walking past newly held/pending ownership.
				var resumed bool
				claim, resumed = claimItem(ctx, candidate)
				claim = nextAcquireResult(claim)
				out.Attempts = append(out.Attempts, NextAttempt{ref, claim})
				out.Claim = &claim
				if claim.Outcome == model.ClaimContended {
					continue
				}
				if !ClaimSucceeded(claim) {
					return out, claimError(claim)
				}
				out.Resumed = resumed
				item = candidate
				break
			}
			if item.Ref.ID == "" {
				// Contention is an attempted candidate outcome, not failure to
				// execute next. The caller can see an exhausted snapshot.
				out.Claim = nil
				return out, nil
			}
		default:
			return out, source.Refuse("unavailable", "session ownership unresolved; "+state.Message)
		}
	}
	out.Items = append(out.Items, item)
	if !options.Start {
		return out, nil
	}
	if start == "" {
		if start, err = WorkflowStatus(ctx, cfg, item, model.Active); err != nil {
			return out, err
		}
	}
	transition := TransitionResult{}
	updated, err := ApplyWrite(WithTransitionResult(ctx, &transition), cfg, model.Mutation{Ref: item.Ref, Op: model.Set, Field: "status", Value: start, ExpectedVersion: item.Version})
	if transition.Status != "" {
		out.Status = transition.Status
	}
	if err != nil {
		if out.Status != "written" {
			out.Status = "failed"
		}
		return out, err
	}
	out.Items[0] = updated
	return out, nil
}

func nextAcquireResult(claim model.ClaimResult) model.ClaimResult {
	if claim.Outcome == model.ClaimUncertain {
		claim.Reason = "unknown-outcome"
		if claim.Message == "" {
			claim.Message = "acquire outcome unknown; retain this session for recovery"
		}
	}
	return claim
}

func stripWorkspaceCoordination(cfg project.Config) project.Config {
	selection := cfg
	selection.Coordination = project.CoordinationConfig{}
	if cfg.Workspace == nil {
		return selection
	}
	ws := *cfg.Workspace
	ws.Projects = slices.Clone(cfg.Workspace.Projects)
	for i := range ws.Projects {
		ws.Projects[i].Coordination = project.CoordinationConfig{}
	}
	selection.Workspace = &ws
	return selection
}

func qualifyWorkspaceItem(cfg, owner project.Config, item model.Item) model.Item {
	for alias, entry := range cfg.Workspace.Sources {
		if cfg.Workspace.Projects[entry.Project].Project.ID == owner.Project.ID && entry.ID == item.Ref.Source {
			item.Ref.Source = alias
			item.Project = owner.Project.ID
			return item
		}
	}
	item.Ref.Source = project.WorkspaceSourceKey(owner.Project.ID, item.Ref.Source)
	item.Project = owner.Project.ID
	return item
}

func nextClaimWorkspace(ctx context.Context, cfg project.Config, caller model.CallerContext, options NextClaimOptions) (out NextClaimResult, err error) {
	out.Items = []model.Item{}
	out.Attempts = []NextAttempt{}
	out.Status = "not-requested"
	if options.Start {
		out.Status = "not-written"
	}
	type projectCoord struct {
		cfg   project.Config
		ctx   context.Context
		coord model.Coordinator
	}
	var enabled []projectCoord
	var unsupportedMsg string
	for _, p := range cfg.Workspace.Projects {
		if !p.Coordination.Enabled() {
			continue
		}
		pctx := ProjectContext(ctx, p)
		pc, _ := Coordination(pctx)
		if pc == nil {
			continue
		}
		if msg := claimsUnsupported(pc); msg != "" {
			if unsupportedMsg == "" {
				unsupportedMsg = msg
			}
			continue
		}
		enabled = append(enabled, projectCoord{cfg: p, ctx: pctx, coord: pc})
	}
	if len(enabled) == 0 {
		if unsupportedMsg != "" {
			return out, source.Refuse("unavailable", unsupportedMsg)
		}
		return out, source.Refuse("unavailable", "coordination is not configured")
	}

	var item model.Item
	var winCfg project.Config
	var winCtx context.Context
	var winLocalSource string
	var claim model.ClaimResult
	start := ""

	if caller.Run != "" {
		type runMatch struct {
			pc    projectCoord
			claim model.ClaimResult
		}
		var matches []runMatch
		var firstErr model.ClaimResult
		for _, pc := range enabled {
			res := pc.coord.VerifyRun(pc.ctx, caller, "")
			if res.Outcome == model.ClaimRunManaged {
				matches = append(matches, runMatch{pc: pc, claim: res})
			} else if firstErr.Outcome == "" {
				firstErr = res
			}
		}
		if len(matches) > 1 {
			return out, source.Refuse("unavailable", "run holds claims in multiple workspace projects")
		}
		if len(matches) == 0 {
			out.Claim = &firstErr
			return out, claimError(firstErr)
		}
		m := matches[0]
		claim = m.claim
		out.Claim = &claim
		localItem, e := claimedNextItem(m.pc.ctx, m.pc.cfg, m.pc.coord, claim.Claim)
		if e != nil {
			return out, e
		}
		if closed(localItem) {
			return out, source.Refuse("claim-held", "run holds closed item "+localItem.Ref.Source+":"+localItem.Ref.ID)
		}
		winCfg, winCtx, winLocalSource = m.pc.cfg, m.pc.ctx, localItem.Ref.Source
		item = qualifyWorkspaceItem(cfg, winCfg, localItem)
		out.Resumed = true
	} else {
		type heldMatch struct {
			pc    projectCoord
			state model.SessionState
		}
		var held []heldMatch
		for _, pc := range enabled {
			state := pc.coord.InspectSession(pc.ctx, caller)
			switch state.State {
			case model.SessionAbsent:
			case model.SessionHeld, model.SessionPending:
				held = append(held, heldMatch{pc: pc, state: state})
			default:
				return out, source.Refuse("unavailable", "session ownership unresolved; "+state.Message)
			}
		}
		if len(held) > 1 {
			return out, source.Refuse("unavailable", "session holds claims in multiple workspace projects; resolve in the owning project")
		}
		if len(held) == 1 {
			h := held[0]
			localItem, e := claimedNextItem(h.pc.ctx, h.pc.cfg, h.pc.coord, h.state.Claim)
			if e != nil {
				return out, e
			}
			if closed(localItem) {
				return out, source.Refuse("claim-held", "session holds closed item "+localItem.Ref.Source+":"+localItem.Ref.ID)
			}
			winCfg, winCtx, winLocalSource = h.pc.cfg, h.pc.ctx, localItem.Ref.Source
			item = qualifyWorkspaceItem(cfg, winCfg, localItem)
			if h.state.State == model.SessionPending {
				claim = h.pc.coord.ResumeAcquire(h.pc.ctx, caller, h.state.Recovery)
				claim = nextAcquireResult(claim)
				out.Attempts = append(out.Attempts, NextAttempt{item.Ref, claim})
				out.Claim = &claim
				if !ClaimSucceeded(claim) {
					return out, claimError(claim)
				}
				if claim.Claim == nil || h.state.Claim.ID != claim.Claim.ID || !slices.Equal(h.state.Claim.Resources, claim.Claim.Resources) {
					claim.Outcome, claim.Reason, claim.Message = model.ClaimUncertain, "unknown-outcome", "replay did not confirm the retained claim identity"
					out.Attempts[len(out.Attempts)-1].Claim = claim
					return out, claimError(claim)
				}
				recordClaimEvent(h.pc.ctx, localItem, "claim.acquired", &claim)
				out.Attempts[len(out.Attempts)-1].Claim = claim
			} else {
				resource, _ := h.pc.coord.Resource(localItem)
				claim = model.ClaimResult{Outcome: model.ClaimHeld, Resource: resource, Claim: h.state.Claim, ExpiresAt: h.state.Claim.ExpiresAt}
				out.Claim = &claim
			}
			out.Resumed = true
		} else {
			selection := stripWorkspaceCoordination(cfg)
			snap, e := LoadReads(ctx, selection, false, options.Query)
			if e != nil {
				return out, e
			}
			q, e := snap.Parse(options.Query)
			if e != nil {
				return out, source.Refuse("usage", e.Error())
			}
			if len(q.Sort) > 0 || q.Group != "" {
				return out, source.Refuse("usage", "next uses readiness ranking; sort and group are not supported")
			}
			changed := map[model.Ref]bool{}
			byRef := make(map[model.Ref]model.Item, len(snap.Query.Items))
			for _, candidate := range snap.Query.Items {
				byRef[candidate.Ref] = candidate
			}
			if options.Explain {
				defer func() {
					attempts := map[model.Ref]model.ClaimResult{}
					for _, attempt := range out.Attempts {
						attempts[attempt.Ref] = attempt.Claim
					}
					for _, explanation := range snap.Ranking.Items {
						candidate := byRef[explanation.Ref]
						included := len(out.Items) == 1 && out.Items[0].Ref == explanation.Ref
						if explanation.Readiness == Ready && !included {
							code := "selection-stopped"
							if !q.Match(candidate, snap.Query, nil) {
								code = "query"
							} else if changed[explanation.Ref] {
								code = "changed"
							} else if attempt, ok := attempts[explanation.Ref]; ok {
								code = string(attempt.Outcome)
								if attempt.Reason != "" {
									code = attempt.Reason
								}
							}
							explanation.Reasons = append(slices.Clone(explanation.Reasons), Reason{Code: code})
						}
						out.Explanations = append(out.Explanations, NextExplanation{explanation, included})
					}
				}()
			}
			for _, ref := range snap.Ranking.Candidates {
				candidate := byRef[ref]
				if !q.Match(candidate, snap.Query, nil) {
					continue
				}
				if remoteSource(cfg, ref.Source) {
					fresh, e := ReadItem(ctx, selection, ref)
					if e != nil && ErrorReason(e) != "not-found" {
						return out, e
					}
					if e != nil || snap.reassess(fresh).Readiness != Ready || !q.Match(fresh, snap.Query, nil) {
						changed[ref] = true
						continue
					}
					candidate = fresh
				}
				ownerCfg, localSource := cfg.SourceProject(ref.Source)
				if ownerCfg.Workspace != nil {
					return out, source.Refuse("unavailable", "unknown workspace source "+ref.Source)
				}
				ownerCtx := ProjectContext(ctx, ownerCfg)
				localCandidate := candidate
				localCandidate.Ref.Source = localSource
				localCandidate.Project = ""
				if options.Start {
					if start, e = WorkflowStatus(ownerCtx, ownerCfg, localCandidate, model.Active); e != nil {
						return out, e
					}
				}
				var resumed bool
				claim, resumed = claimItem(ownerCtx, localCandidate)
				claim = nextAcquireResult(claim)
				out.Attempts = append(out.Attempts, NextAttempt{ref, claim})
				out.Claim = &claim
				if claim.Outcome == model.ClaimContended {
					continue
				}
				if !ClaimSucceeded(claim) {
					return out, claimError(claim)
				}
				out.Resumed = resumed
				item = candidate
				winCfg, winCtx, winLocalSource = ownerCfg, ownerCtx, localSource
				break
			}
			if item.Ref.ID == "" {
				out.Claim = nil
				return out, nil
			}
		}
	}

	out.Items = append(out.Items, item)
	if !options.Start {
		return out, nil
	}
	if start == "" {
		localItem := item
		localItem.Ref.Source = winLocalSource
		localItem.Project = ""
		if start, err = WorkflowStatus(winCtx, winCfg, localItem, model.Active); err != nil {
			return out, err
		}
	}
	transition := TransitionResult{}
	localRef := model.Ref{Source: winLocalSource, ID: item.Ref.ID}
	updated, err := ApplyWrite(WithTransitionResult(winCtx, &transition), winCfg, model.Mutation{Ref: localRef, Op: model.Set, Field: "status", Value: start, ExpectedVersion: item.Version})
	if transition.Status != "" {
		out.Status = transition.Status
	}
	if err != nil {
		if out.Status != "written" {
			out.Status = "failed"
		}
		return out, err
	}
	updated.Ref.Source = item.Ref.Source
	updated.Project = winCfg.Project.ID
	out.Items[0] = updated
	return out, nil
}

// Prefer a source-qualified public work key. Otherwise match the one verified
// resource against source data, never treating missing/ambiguous state as free.
// This is identity resolution, not a readiness ranking or acquisition walk.
func claimedNextItem(ctx context.Context, cfg project.Config, c model.Coordinator, claim *model.ClaimInfo) (model.Item, error) {
	if claim == nil || claim.ID == "" || len(claim.Resources) != 1 {
		return model.Item{}, source.Refuse("unavailable", "claim item identity is unresolved")
	}
	var items []model.Item
	// Worklease supervisors may use a human label such as "run ID" as the
	// work key. Only a source-qualified bl ref is an item locator; the
	// verified resource remains authoritative for all other labels.
	sourceID, id, qualified := strings.Cut(claim.Item, ":")
	if qualified && id != "" && slices.ContainsFunc(cfg.Sources, func(s project.SourceConfig) bool { return s.ID == sourceID }) {
		var err error
		items, err = ReadDetail(ctx, cfg, claim.Item)
		if err != nil {
			return model.Item{}, err
		}
	} else {
		for _, configured := range cfg.Sources {
			backend, err := readSource(cfg, configured)
			if err != nil {
				return model.Item{}, err
			}
			delta, err := loadObservation(ctx, backend, source.Cursor{IncludeArchive: true})
			if err != nil {
				return model.Item{}, source.Refuse("unavailable", err.Error())
			}
			for _, item := range delta.Items {
				if !delta.Stale[item.Ref] {
					items = append(items, item)
				}
			}
		}
	}
	matches := []model.Item{}
	for _, item := range items {
		resource, err := c.Resource(item)
		if err != nil {
			return model.Item{}, source.Refuse("unavailable", err.Error())
		}
		if resource == claim.Resources[0] {
			matches = append(matches, item)
		}
	}
	if len(matches) != 1 {
		return model.Item{}, source.Refuse("unavailable", "claim item is missing or ambiguous; retain the session for recovery ("+strings.Join(claim.Resources, ", ")+")")
	}
	return matches[0], nil
}
