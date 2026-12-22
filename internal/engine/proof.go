package engine

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/brettinternet/backlog/internal/changes"
	"github.com/brettinternet/backlog/internal/git"
	"github.com/brettinternet/backlog/internal/hooks"
	"github.com/brettinternet/backlog/internal/itemjson"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/source/backlogmd"
)

// ProofResult is the JSON and rendering model for bl proof and MCP proof
// (docs/proof.md).
type ProofResult struct {
	Item    itemjson.Summary `json:"item"`
	Changes []ProofChange    `json:"changes"`
	Entries []ProofEntry     `json:"entries"`
	Runs    []ProofRun       `json:"runs"`
	Summary ProofSummary     `json:"summary"`
}

// ProofChange is one linked change at its furthest stage as reported by proof.
type ProofChange struct {
	ID     string        `json:"id"`
	Stage  string        `json:"stage"`
	State  string        `json:"state"`
	Reason string        `json:"reason,omitempty"`
	Head   string        `json:"head,omitempty"`
	Checks string        `json:"checks,omitempty"`
	Tour   *changes.Tour `json:"tour,omitempty"`
	Label  string        `json:"-"`
}

// ProofEntry is one criterion or definition-of-done entry in bl proof.
type ProofEntry struct {
	List     string               `json:"list"`
	Index    int                  `json:"index"`
	Text     string               `json:"text"`
	Checked  bool                 `json:"checked"`
	Human    bool                 `json:"human"`
	Evidence string               `json:"evidence,omitempty"`
	Proof    *model.EvidenceProof `json:"proof,omitempty"`
}

// ProofRun is one item-level observed command run from bl proof ID -- COMMAND.
type ProofRun struct {
	Command string `json:"command"`
	Commit  string `json:"commit,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// ProofSummary counts proof entries by kind and derived state.
type ProofSummary struct {
	Ran       int `json:"ran"`
	Claimed   int `json:"claimed"`
	Current   int `json:"current"`
	Stale     int `json:"stale"`
	Unknown   int `json:"unknown"`
	Missing   int `json:"missing"`
	Unchecked int `json:"unchecked"`
}

// ProjectItemDirs returns the slash-separated paths of all native and
// Backlog.md source directories relative to cfg.Discovery.CheckoutRoot.
func ProjectItemDirs(cfg project.Config) []string {
	checkoutRoot := cfg.Discovery.CheckoutRoot
	if checkoutRoot == "" {
		return nil
	}
	checkoutResolved, err := filepath.EvalSymlinks(checkoutRoot)
	if err != nil {
		checkoutResolved = filepath.Clean(checkoutRoot)
	}
	var dirs []string
	addFrom := func(p project.Config) {
		base := p.Discovery.ControlRoot
		if base == "" {
			base = p.Discovery.CheckoutRoot
		}
		for _, src := range p.Sources {
			if (src.Type != "native" && src.Type != "backlog-md") || src.Path == "" {
				continue
			}
			var candidates []string
			if filepath.IsAbs(src.Path) {
				candidates = append(candidates, src.Path)
			} else {
				if base != "" {
					candidates = append(candidates, filepath.Join(base, src.Path))
				}
				candidates = append(candidates, filepath.Join(checkoutRoot, src.Path))
			}
			for _, cand := range candidates {
				cand = filepath.Clean(cand)
				if src.Type == "backlog-md" {
					if resolved, err := backlogmd.ResolveRoot(cand); err == nil {
						cand = filepath.Clean(resolved)
					}
				}
				if resolved, err := filepath.EvalSymlinks(cand); err == nil {
					cand = resolved
				}
				rel, err := filepath.Rel(checkoutResolved, cand)
				if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
					continue
				}
				slash := filepath.ToSlash(rel)
				if !slices.Contains(dirs, slash) {
					dirs = append(dirs, slash)
				}
			}
		}
	}
	addFrom(cfg)
	if cfg.Workspace != nil {
		for _, member := range cfg.Workspace.Projects {
			addFrom(member)
		}
	}
	return dirs
}

// IsItemPath reports whether a slash-separated repository-relative path lies
// under any directory in itemDirs.
func IsItemPath(path string, itemDirs []string) bool {
	path = strings.TrimPrefix(filepath.ToSlash(filepath.Clean(path)), "./")
	for _, raw := range itemDirs {
		dir := strings.Trim(filepath.ToSlash(filepath.Clean(raw)), "/")
		if dir == "" || dir == "." || dir == ".." || strings.HasPrefix(dir, "../") {
			continue
		}
		if path == dir || strings.HasPrefix(path, dir+"/") {
			return true
		}
	}
	return false
}

// ShowProof populates derived proof state and reason on detail's Criteria and
// DoD entries for bl show and MCP show. It skips change loading when no entry
// has a commit stamp, and otherwise uses local Git and cached forge pull
// request data only, never issuing remote forge network requests.
func ShowProof(ctx context.Context, cfg project.Config, item model.Item, detail *itemjson.Detail) {
	if detail == nil || !hasStampedEntry(detail.Criteria) && !hasStampedEntry(detail.DoD) {
		return
	}
	key := item.Project
	if key == "" {
		key = cfg.Project.ID
	}
	projCfg := projectConfigFor(cfg, key)
	o := changes.Options{
		Discovery: projCfg.Discovery,
		CacheDir:  projCfg.Paths.CacheDir,
		StateDir:  projCfg.Paths.StateDir,
		Trailer:   projCfg.History.CommitTrailer,
		Git:       projCfg.Changes.Git,
	}
	d := changes.LoadLocal(ctx, o, changes.Data{})
	if resolved, _ := ResolveForges(projCfg); len(resolved) > 0 {
		for _, f := range resolved {
			if f.Err != nil || f.Cache == "" {
				continue
			}
			if pulls, _, ok := changes.ReadPullsCache(f.Cache, f.Repo, nil); ok {
				d.PullRequests = append(d.PullRequests, pulls...)
			}
		}
	}
	state := &changes.State{Projects: map[string]changes.Data{key: d}}
	linked := LinkChanges(cfg, []model.Item{item}, state)[item.Ref]
	if len(linked) == 0 {
		return
	}
	deriver := newEvidenceStateDeriver(linked, d.Landed, ProjectItemDirs(projCfg), git.Run)
	applyStateToCriteria(ctx, deriver, detail.Criteria)
	applyStateToCriteria(ctx, deriver, detail.DoD)
}

func hasStampedEntry(entries []itemjson.Criterion) bool {
	for _, e := range entries {
		if e.Proof != nil && e.Proof.Commit != "" {
			return true
		}
	}
	return false
}

func applyStateToCriteria(ctx context.Context, deriver *evidenceStateDeriver, entries []itemjson.Criterion) {
	for i := range entries {
		if entries[i].Proof == nil {
			continue
		}
		state, reason := deriver.derive(ctx, entries[i].Proof.Commit)
		entries[i].Proof.State = state
		entries[i].Proof.Reason = reason
	}
}

// DeriveCriteriaProof parses each criterion and definition-of-done entry's
// evidence and, when linked is non-empty, derives its state and reason against
// linked changes. It runs Git only when needed to compare commits against
// linked changes and is intended for background workers (design.md D14).
func DeriveCriteriaProof(ctx context.Context, cfg *project.Config, item model.Item, linked []changes.Change) ([]*model.EvidenceProof, []*model.EvidenceProof) {
	criteria := parseCriteriaProof(item.Criteria)
	dod := parseCriteriaProof(item.DoD)
	if len(linked) == 0 || (!hasAnyProof(criteria) && !hasAnyProof(dod)) {
		return criteria, dod
	}
	var itemDirs []string
	if cfg != nil {
		key := item.Project
		if key == "" {
			key = cfg.Project.ID
		}
		itemDirs = ProjectItemDirs(projectConfigFor(*cfg, key))
	}
	deriver := newEvidenceStateDeriver(linked, nil, itemDirs, git.Run)
	deriveProofSlice(ctx, deriver, criteria)
	deriveProofSlice(ctx, deriver, dod)
	return criteria, dod
}

func parseCriteriaProof(entries []model.Criterion) []*model.EvidenceProof {
	if len(entries) == 0 {
		return nil
	}
	out := make([]*model.EvidenceProof, len(entries))
	for i, c := range entries {
		if proof, ok := model.ParseEvidence(c.Evidence); ok {
			out[i] = &proof
		}
	}
	return out
}

func hasAnyProof(entries []*model.EvidenceProof) bool {
	for _, p := range entries {
		if p != nil {
			return true
		}
	}
	return false
}

func deriveProofSlice(ctx context.Context, deriver *evidenceStateDeriver, entries []*model.EvidenceProof) {
	for _, p := range entries {
		if p == nil {
			continue
		}
		p.State, p.Reason = deriver.derive(ctx, p.Commit)
	}
}

// ItemProof loads an item's linked changes, derives evidence state and
// independent verifier marks, and returns the ProofResult for bl proof and MCP
// proof. It writes nothing and runs no commands.
func ItemProof(ctx context.Context, cfg project.Config, item model.Item) (ProofResult, error) {
	res, d, projCfg, err := loadItemChangesWithData(ctx, cfg, item.Ref, false)
	if err != nil {
		return ProofResult{}, err
	}
	var events []hooks.Event
	if projCfg.Paths.StateDir != "" {
		if ev, evErr := hooks.New(projCfg.Paths.StateDir, projCfg.Project.ID).ItemEvents(ctx, refString(item.Ref)); evErr == nil {
			events = ev
		}
	}
	var claims []model.ClaimEpoch
	claimsUnavailable := false
	c, _ := Coordination(ctx)
	if c == nil {
		c = NewCoordinator(projCfg)
	}
	if c != nil {
		if resource, resErr := c.Resource(item); resErr == nil && resource != "" {
			var claimsErr string
			claims, claimsErr = ClaimHistory(ctx, c, resource)
			claimsUnavailable = claimsErr != ""
		}
	}
	return buildItemProof(ctx, item, res.Changes, d.Landed, ProjectItemDirs(projCfg), events, claims, claimsUnavailable, git.Run), nil
}

func buildItemProof(
	ctx context.Context,
	item model.Item,
	linked []changes.Change,
	landed []changes.Commit,
	itemDirs []string,
	events []hooks.Event,
	claims []model.ClaimEpoch,
	claimsUnavailable bool,
	run gitRunFunc,
) ProofResult {
	proofChanges := make([]ProofChange, 0, len(linked))
	for _, c := range linked {
		proofChanges = append(proofChanges, ProofChange{
			ID:     c.ID,
			Stage:  c.Stage,
			State:  c.State,
			Reason: c.Reason,
			Head:   c.Head,
			Checks: c.Checks,
			Tour:   c.Tour,
			Label:  changes.Label(c),
		})
	}
	entries := make([]ProofEntry, 0, len(item.Criteria)+len(item.DoD))
	for i, c := range item.Criteria {
		entries = append(entries, newProofEntry("criteria", i+1, c))
	}
	for i, c := range item.DoD {
		entries = append(entries, newProofEntry("dod", i+1, c))
	}
	if len(linked) > 0 {
		deriver := newEvidenceStateDeriver(linked, landed, itemDirs, run)
		for i := range entries {
			if entries[i].Proof == nil {
				continue
			}
			state, reason := deriver.derive(ctx, entries[i].Proof.Commit)
			entries[i].Proof.State = state
			entries[i].Proof.Reason = reason
		}
	}
	markIndependentEntries(entries, events, claims, claimsUnavailable)
	return ProofResult{
		Item:    itemjson.NewSummary(item),
		Changes: proofChanges,
		Entries: entries,
		Runs:    []ProofRun{},
		Summary: summarizeProofEntries(entries),
	}
}

func newProofEntry(list string, index int, c model.Criterion) ProofEntry {
	entry := ProofEntry{
		List:     list,
		Index:    index,
		Text:     c.Text,
		Checked:  c.Checked,
		Human:    model.IsHumanStep(c.Text),
		Evidence: c.Evidence,
	}
	if proof, ok := model.ParseEvidence(c.Evidence); ok {
		entry.Proof = &proof
	}
	return entry
}

func summarizeProofEntries(entries []ProofEntry) ProofSummary {
	var s ProofSummary
	for _, e := range entries {
		if !e.Checked {
			s.Unchecked++
			continue
		}
		if e.Proof == nil {
			s.Missing++
			continue
		}
		if e.Proof.Kind == model.EvidenceRan {
			s.Ran++
		} else {
			s.Claimed++
		}
		switch e.Proof.State {
		case model.EvidenceCurrent:
			s.Current++
		case model.EvidenceStale:
			s.Stale++
		case model.EvidenceUnknown:
			s.Unknown++
		}
	}
	return s
}

type gitRunFunc func(ctx context.Context, dir string, args ...string) ([]byte, error)

const maxEvidenceGitCalls = 64

type evidenceStateDeriver struct {
	linked     []changes.Change
	landed     []changes.Commit
	landedIdx  map[string]int
	itemDirs   []string
	run        gitRunFunc
	gitCalls   int
	results    map[string]derivedState
	ancestors  map[[3]string]bool
	parentList map[[2]string][]string
	itemOnly   map[[3]string]bool
}

type derivedState struct {
	state  model.EvidenceState
	reason string
}

func newEvidenceStateDeriver(linked []changes.Change, landed []changes.Commit, itemDirs []string, run gitRunFunc) *evidenceStateDeriver {
	if run == nil {
		run = git.Run
	}
	idx := make(map[string]int, len(landed))
	for i, c := range landed {
		idx[strings.ToLower(c.SHA)] = i
	}
	return &evidenceStateDeriver{
		linked:     linked,
		landed:     landed,
		landedIdx:  idx,
		itemDirs:   itemDirs,
		run:        run,
		results:    map[string]derivedState{},
		ancestors:  map[[3]string]bool{},
		parentList: map[[2]string][]string{},
		itemOnly:   map[[3]string]bool{},
	}
}

func (d *evidenceStateDeriver) derive(ctx context.Context, evCommit string) (model.EvidenceState, string) {
	if len(d.linked) == 0 {
		return "", ""
	}
	if evCommit == "" {
		return model.EvidenceUnknown, "no-commit"
	}
	key := strings.ToLower(evCommit)
	if cached, ok := d.results[key]; ok {
		return cached.state, cached.reason
	}
	var bestState model.EvidenceState
	bestReason := ""
	for _, c := range d.linked {
		state, reason := d.evalChange(ctx, key, c)
		if state == model.EvidenceCurrent {
			d.results[key] = derivedState{model.EvidenceCurrent, ""}
			return model.EvidenceCurrent, ""
		}
		if state == model.EvidenceStale {
			bestState = model.EvidenceStale
			bestReason = ""
			continue
		}
		if bestState == "" {
			bestState = model.EvidenceUnknown
			bestReason = reason
		} else if bestState == model.EvidenceUnknown && bestReason == "not-in-change" && reason != "" && reason != "not-in-change" {
			bestReason = reason
		}
	}
	if bestState == "" {
		bestState = model.EvidenceUnknown
		bestReason = "not-in-change"
	}
	d.results[key] = derivedState{bestState, bestReason}
	return bestState, bestReason
}

func (d *evidenceStateDeriver) evalChange(ctx context.Context, evCommit string, c changes.Change) (model.EvidenceState, string) {
	if c.State == changes.StateUnknown || c.State == changes.StateStale {
		return model.EvidenceUnknown, cmp.Or(c.Reason, c.State)
	}
	if commitMatches(evCommit, c.Head) {
		return model.EvidenceCurrent, ""
	}
	for _, lc := range c.Commits {
		if commitMatches(evCommit, lc.SHA) {
			return model.EvidenceCurrent, ""
		}
	}
	if len(c.Commits) > 0 {
		// In-memory fast path: if evCommit is in default branch first-parent
		// history at or above any landed commit of c, it contains that commit.
		if evIdx, ok := d.findLandedIndex(evCommit); ok {
			for _, lc := range c.Commits {
				if lcIdx, ok := d.landedIdx[strings.ToLower(lc.SHA)]; ok && evIdx <= lcIdx {
					return model.EvidenceCurrent, ""
				}
			}
		}
		if c.Dir() != "" {
			for _, lc := range c.Commits {
				if d.isAncestor(ctx, c.Dir(), lc.SHA, evCommit) {
					return model.EvidenceCurrent, ""
				}
				parents := d.parents(ctx, c.Dir(), lc.SHA)
				if len(parents) == 2 {
					if commitMatches(evCommit, parents[1]) {
						return model.EvidenceCurrent, ""
					}
					if d.isAncestor(ctx, c.Dir(), evCommit, parents[1]) && !d.isAncestor(ctx, c.Dir(), evCommit, parents[0]) {
						if d.onlyItemFilesChanged(ctx, c.Dir(), evCommit, parents[1]) {
							return model.EvidenceCurrent, ""
						}
						return model.EvidenceStale, ""
					}
				}
			}
		}
		return model.EvidenceUnknown, "not-in-change"
	}
	if c.Head != "" && c.Dir() != "" {
		if d.isAncestor(ctx, c.Dir(), evCommit, c.Head) {
			if c.Base() == "" || !d.isAncestor(ctx, c.Dir(), evCommit, c.Base()) {
				if d.onlyItemFilesChanged(ctx, c.Dir(), evCommit, c.Head) {
					return model.EvidenceCurrent, ""
				}
				return model.EvidenceStale, ""
			}
		}
	}
	return model.EvidenceUnknown, "not-in-change"
}

func (d *evidenceStateDeriver) findLandedIndex(evCommit string) (int, bool) {
	if idx, ok := d.landedIdx[evCommit]; ok {
		return idx, true
	}
	for i, c := range d.landed {
		if commitMatches(evCommit, c.SHA) {
			return i, true
		}
	}
	return 0, false
}

func (d *evidenceStateDeriver) runBounded(ctx context.Context, dir string, args ...string) ([]byte, error) {
	if d.gitCalls >= maxEvidenceGitCalls {
		return nil, context.Canceled
	}
	d.gitCalls++
	return d.run(ctx, dir, args...)
}

func (d *evidenceStateDeriver) isAncestor(ctx context.Context, dir, ancestor, descendant string) bool {
	key := [3]string{dir, ancestor, descendant}
	if v, ok := d.ancestors[key]; ok {
		return v
	}
	_, err := d.runBounded(ctx, dir, "merge-base", "--is-ancestor", ancestor, descendant)
	ok := err == nil
	d.ancestors[key] = ok
	return ok
}

func (d *evidenceStateDeriver) parents(ctx context.Context, dir, sha string) []string {
	key := [2]string{dir, sha}
	if v, ok := d.parentList[key]; ok {
		return v
	}
	out, err := d.runBounded(ctx, dir, "rev-list", "--parents", "-n", "1", sha)
	if err != nil {
		d.parentList[key] = nil
		return nil
	}
	fields := strings.Fields(string(out))
	var parents []string
	if len(fields) > 1 {
		parents = fields[1:]
	}
	d.parentList[key] = parents
	return parents
}

func (d *evidenceStateDeriver) onlyItemFilesChanged(ctx context.Context, dir, from, to string) bool {
	key := [3]string{dir, from, to}
	if v, ok := d.itemOnly[key]; ok {
		return v
	}
	out, err := d.runBounded(ctx, dir, "diff", "--no-ext-diff", "--no-textconv", "--name-only", "-z", from, to, "--")
	if err != nil {
		d.itemOnly[key] = false
		return false
	}
	onlyItems := true
	for path := range strings.SplitSeq(string(out), "\x00") {
		if path == "" {
			continue
		}
		if !IsItemPath(path, d.itemDirs) {
			onlyItems = false
			break
		}
	}
	d.itemOnly[key] = onlyItems
	return onlyItems
}

func commitMatches(evCommit, sha string) bool {
	if evCommit == "" || sha == "" {
		return false
	}
	return strings.HasPrefix(strings.ToLower(sha), strings.ToLower(evCommit))
}

// markIndependentEntries sets Proof.Independent on each entry whose current
// evidence was written by a non-empty session that never claimed the item
// (including receiving a transferred claim) or moved it into an active status,
// while some other non-empty session did.
func markIndependentEntries(entries []ProofEntry, events []hooks.Event, claims []model.ClaimEpoch, claimsUnavailable bool) {
	if len(events) == 0 {
		return
	}
	if claimsUnavailable && hasUnattributedTransfer(events) {
		return
	}
	implementers := implementingSessions(events, claims)
	if len(implementers) == 0 {
		return
	}
	for i := range entries {
		if entries[i].Proof == nil || entries[i].Evidence == "" {
			continue
		}
		recorder := latestEvidenceRecorder(events, entries[i].List, entries[i].Index-1, entries[i].Text, entries[i].Evidence)
		if recorder != "" && !implementers[recorder] {
			entries[i].Proof.Independent = true
		}
	}
}

func hasUnattributedTransfer(events []hooks.Event) bool {
	for _, e := range events {
		if e.Type != "claim.transferred" {
			continue
		}
		to, _ := e.Changes["session"].To.(string)
		if to == "" {
			return true
		}
	}
	return false
}

func implementingSessions(events []hooks.Event, claims []model.ClaimEpoch) map[string]bool {
	out := map[string]bool{}
	for _, c := range claims {
		if c.Session != "" {
			out[c.Session] = true
		}
	}
	for _, e := range events {
		if e.Type == "claim.transferred" {
			if to, _ := e.Changes["session"].To.(string); to != "" {
				out[to] = true
			}
		}
		if e.Session == nil || e.Session.ID == "" {
			continue
		}
		switch e.Type {
		case "claim.acquired", "claim.released", "claim.transferred":
			out[e.Session.ID] = true
			continue
		}
		if ch, ok := e.Changes["category"]; ok {
			if to, _ := ch.To.(string); to == string(model.Active) {
				out[e.Session.ID] = true
				continue
			}
		}
		if e.Type == "item.created" {
			if m, ok := e.Item.(map[string]any); ok {
				if cat, _ := m["category"].(string); cat == string(model.Active) {
					out[e.Session.ID] = true
				}
			}
		}
	}
	return out
}

func latestEvidenceRecorder(events []hooks.Event, list string, index int, text, evidence string) string {
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		ch, ok := e.Changes[list]
		if !ok {
			continue
		}
		before := parseEventCriteria(ch.From)
		after := parseEventCriteria(ch.To)
		if !eventWroteEvidence(before, after, index, text, evidence) {
			continue
		}
		if e.Session == nil {
			return ""
		}
		return e.Session.ID
	}
	return ""
}

func eventWroteEvidence(before, after []model.Criterion, index int, text, evidence string) bool {
	if index >= 0 && index < len(after) && after[index].Evidence == evidence {
		if index >= len(before) || before[index].Evidence != evidence {
			return true
		}
	}
	beforeCount, afterCount := 0, 0
	for _, c := range before {
		if c.Text == text && c.Evidence == evidence {
			beforeCount++
		}
	}
	for _, c := range after {
		if c.Text == text && c.Evidence == evidence {
			afterCount++
		}
	}
	return afterCount > beforeCount
}

func parseEventCriteria(raw any) []model.Criterion {
	switch v := raw.(type) {
	case []model.Criterion:
		return v
	case []any:
		out := make([]model.Criterion, 0, len(v))
		for _, elem := range v {
			m, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			var c model.Criterion
			c.Text, _ = m["text"].(string)
			c.Checked, _ = m["checked"].(bool)
			c.Evidence, _ = m["evidence"].(string)
			out = append(out, c)
		}
		return out
	default:
		return nil
	}
}

// PendingEvidence is one checked non-Human criterion or definition-of-done
// entry whose evidence is missing or not current against the item's linked
// changes (design.md D49).
type PendingEvidence struct {
	List   string
	Index  int
	Text   string
	State  model.EvidenceState // "" when missing, else stale or unknown
	Reason string
}

// EvidencePending lists item's checked non-Human criteria and DoD entries
// whose evidence does not satisfy the project's evidence.mode gate, along with
// that mode. Sources without criteria (hasCriteria == false) and modes other
// than suggest/require return no pending entries without reading Git or
// changes. Items with no linked change require only non-empty evidence on each
// checked entry.
func EvidencePending(ctx context.Context, cfg project.Config, item model.Item, hasCriteria bool) (string, []PendingEvidence, error) {
	p, _ := cfg.SourceProject(item.Ref.Source)
	mode := p.Evidence.Mode
	if !hasCriteria || mode != "suggest" && mode != "require" {
		return mode, nil, nil
	}
	type candidate struct {
		list     string
		index    int
		text     string
		evidence string
	}
	var checked []candidate
	for i, c := range item.Criteria {
		if c.Checked && !model.IsHumanStep(c.Text) {
			checked = append(checked, candidate{list: "criteria", index: i + 1, text: c.Text, evidence: c.Evidence})
		}
	}
	for i, c := range item.DoD {
		if c.Checked && !model.IsHumanStep(c.Text) {
			checked = append(checked, candidate{list: "dod", index: i + 1, text: c.Text, evidence: c.Evidence})
		}
	}
	if len(checked) == 0 {
		return mode, nil, nil
	}
	res, d, projCfg, err := loadItemChangesWithData(ctx, cfg, item.Ref, false)
	if err != nil {
		return mode, nil, err
	}
	var deriver *evidenceStateDeriver
	if len(res.Changes) > 0 {
		deriver = newEvidenceStateDeriver(res.Changes, d.Landed, ProjectItemDirs(projCfg), git.Run)
	}
	var pending []PendingEvidence
	for _, c := range checked {
		proof, ok := model.ParseEvidence(c.evidence)
		if !ok {
			pending = append(pending, PendingEvidence{List: c.list, Index: c.index, Text: c.text})
			continue
		}
		if deriver == nil {
			continue
		}
		state, reason := deriver.derive(ctx, proof.Commit)
		if state != model.EvidenceCurrent {
			pending = append(pending, PendingEvidence{
				List:   c.list,
				Index:  c.index,
				Text:   c.text,
				State:  state,
				Reason: reason,
			})
		}
	}
	return mode, pending, nil
}

// EvidenceRequest formats the pending entries for suggest and require gate
// messages, naming each entry and the command to record evidence.
func EvidenceRequest(id string, pending []PendingEvidence) string {
	names := make([]string, len(pending))
	for i, p := range pending {
		status := "missing"
		if p.State != "" {
			status = string(p.State)
			if p.Reason != "" {
				status += ": " + p.Reason
			}
		}
		names[i] = fmt.Sprintf("%s #%d %q (%s)", p.List, p.Index, clipEvidenceLabel(p.Text, 60), status)
	}
	return "record current evidence for " + strings.Join(names, ", ") + " with `bl ac " + id + " check N -- COMMAND` (or `--evidence TEXT`); `bl proof " + id + "` shows current state"
}

// EvidenceSuggestion is the done response's request for evidence under
// evidence.mode suggest, or "" when nothing is pending. It never fails a write
// that already applied, so a read error suggests nothing.
func EvidenceSuggestion(ctx context.Context, cfg project.Config, item model.Item) string {
	p, _ := cfg.SourceProject(item.Ref.Source)
	if p.Evidence.Mode != "suggest" {
		return ""
	}
	backend, err := writeBackend(ctx, cfg, item.Ref.Source)
	if err != nil || !backend.Info().Capabilities.Allows(model.CheckCriterion) {
		return ""
	}
	_, pending, err := EvidencePending(ctx, cfg, item, true)
	if err != nil || len(pending) == 0 {
		return ""
	}
	return "Evidence is suggested: " + EvidenceRequest(item.Ref.ID, pending) + "."
}

func clipEvidenceLabel(text string, maxRunes int) string {
	text = strings.Join(strings.Fields(text), " ")
	runes := []rune(text)
	if len(runes) <= maxRunes {
		return text
	}
	return string(runes[:maxRunes-1]) + "…"
}
