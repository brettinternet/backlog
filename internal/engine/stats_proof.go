package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"time"

	"github.com/brettinternet/backlog/internal/cache"
	"github.com/brettinternet/backlog/internal/changes"
	"github.com/brettinternet/backlog/internal/git"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/query"
	"github.com/brettinternet/backlog/internal/stats"
)

const (
	// StatsProofLoadingReason is reported while proof state derivation runs
	// asynchronously on the TUI stats worker (design.md D48, D49).
	StatsProofLoadingReason = "deriving proof state"

	proofCacheSchema = 1
)

type proofOptions struct {
	gitRun gitRunFunc
}

type proofCacheEntry struct {
	Version string
	Status  stats.ItemProofStatus
}

type proofCacheSnapshot struct {
	Schema  int
	Head    string
	Entries map[model.Ref]proofCacheEntry
}

type workerProofEntry struct {
	head    string
	entries map[model.Ref]proofCacheEntry
}

type proofRefreshTask struct {
	cfg        project.Config
	candidates []model.Item
	state      *changes.State
}

func proofCachePath(cfg project.Config) string {
	if cfg.Paths.CacheDir == "" {
		return ""
	}
	key := cfg.Discovery.CommonDir
	if key == "" {
		key = cfg.Discovery.ControlRoot
	}
	if key == "" {
		key = cfg.Project.ID
	}
	if key == "" {
		return ""
	}
	return filepath.Join(
		cfg.Paths.CacheDir,
		"proof",
		fmt.Sprintf("%x.gob", sha256.Sum256([]byte(filepath.Clean(key)))),
	)
}

func readProofCache(path string) (proofCacheSnapshot, bool) {
	if path == "" {
		return proofCacheSnapshot{}, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return proofCacheSnapshot{}, false
	}
	var snap proofCacheSnapshot
	if err := gob.NewDecoder(bytes.NewReader(data)).Decode(&snap); err != nil {
		return proofCacheSnapshot{}, false
	}
	if snap.Schema != proofCacheSchema || snap.Head == "" {
		return proofCacheSnapshot{}, false
	}
	return snap, true
}

func writeProofCache(path string, snap proofCacheSnapshot) {
	if path == "" || snap.Head == "" {
		return
	}
	snap.Schema = proofCacheSchema
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(snap); err != nil {
		return
	}
	_ = cache.WriteFile(path, buf.Bytes())
}

// projectCriteriaSources returns the set of source IDs in cfg (plus workspace
// aliases when provided) that support criteria and definition-of-done entries.
func projectCriteriaSources(cfg project.Config, aliasByLocal map[string]string, items []model.Item) map[string]bool {
	out := map[string]bool{}
	external := map[string]bool{}
	for _, c := range cfg.Sources {
		switch c.Type {
		case "native", "backlog-md":
			out[c.ID] = true
			if alias, ok := aliasByLocal[c.ID]; ok {
				out[alias] = true
			}
		case "external":
			external[c.ID] = true
			if alias, ok := aliasByLocal[c.ID]; ok {
				external[alias] = true
			}
		}
	}
	if len(external) > 0 {
		for _, item := range items {
			if external[item.Ref.Source] && (len(item.Criteria) > 0 || len(item.DoD) > 0) {
				out[item.Ref.Source] = true
			}
		}
	}
	return out
}

func hasCheckedNonHumanEntry(item model.Item) bool {
	for _, list := range [][]model.Criterion{item.Criteria, item.DoD} {
		for _, c := range list {
			if c.Checked && !model.IsHumanStep(c.Text) {
				return true
			}
		}
	}
	return false
}

func itemProofVersion(item model.Item) string {
	if item.Version != "" {
		return item.Version
	}
	h := sha256.New()
	for _, list := range [][]model.Criterion{item.Criteria, item.DoD} {
		for _, c := range list {
			if !c.Checked || model.IsHumanStep(c.Text) {
				continue
			}
			_, _ = h.Write([]byte(c.Text))
			_, _ = h.Write([]byte{0})
			_, _ = h.Write([]byte(c.Evidence))
			_, _ = h.Write([]byte{1})
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// proofCandidates returns matched items closed in win on criteria-capable
// sources that have at least one checked non-Human entry.
func proofCandidates(
	snap query.Snapshot,
	applied query.Query,
	win stats.Window,
	timelines map[string]stats.SourceTimeline,
	criteriaSources map[string]bool,
) []model.Item {
	if timelines == nil || len(criteriaSources) == 0 {
		return nil
	}
	catByStatus := make(map[string]model.StatusCategory, len(snap.Settings.Statuses)*2)
	for _, st := range snap.Settings.Statuses {
		cat := model.StatusCategory(st.Category)
		catByStatus[st.Key] = cat
		for _, inc := range st.Includes {
			if _, exists := catByStatus[inc]; !exists {
				catByStatus[inc] = cat
			}
		}
	}
	categoryOf := func(status string, item model.Item) model.StatusCategory {
		if cat, ok := catByStatus[status]; ok {
			return cat
		}
		if status == item.Status {
			return item.Category
		}
		return ""
	}
	hasTerms := len(applied.Terms) > 0
	var out []model.Item
	for _, item := range snap.Items {
		if !criteriaSources[item.Ref.Source] || !hasCheckedNonHumanEntry(item) {
			continue
		}
		if hasTerms && !applied.Match(item, snap, nil) {
			continue
		}
		archived := snap.States[item.Ref].Archived
		srcTL, hasSrc := timelines[item.Ref.Source]
		if !hasSrc || !srcTL.Full {
			closedAt := item.Closed
			openCat := item.Category == model.Backlog || item.Category == model.Todo || item.Category == model.Active
			if !closedAt.IsZero() && (archived || !openCat) && win.BucketIndex(closedAt) >= 0 {
				out = append(out, item)
			}
			continue
		}
		committed := srcTL.Transitions[item.Ref.ID]
		lastCommitted := ""
		if len(committed) > 0 {
			lastCommitted = committed[len(committed)-1].Status
		}
		var firstClosedAt time.Time
		for _, tr := range committed {
			cat := categoryOf(tr.Status, item)
			if cat == model.Done || cat == model.Canceled {
				firstClosedAt = tr.Time
				break
			}
		}
		if firstClosedAt.IsZero() && item.Status != "" && item.Status != lastCommitted && !item.Updated.IsZero() && (len(committed) > 0 || !srcTL.Partial) {
			cat := categoryOf(item.Status, item)
			if cat == model.Done || cat == model.Canceled {
				firstClosedAt = item.Updated
			}
		}
		if !firstClosedAt.IsZero() && win.BucketIndex(firstClosedAt) >= 0 {
			out = append(out, item)
		}
	}
	return out
}

func cachedProofEntriesForHead(cfg project.Config, head string, mem map[string]workerProofEntry) map[model.Ref]proofCacheEntry {
	if head == "" {
		return nil
	}
	if mem != nil {
		if entry, ok := mem[cfg.Project.ID]; ok && entry.head == head {
			return entry.entries
		}
	}
	if disk, ok := readProofCache(proofCachePath(cfg)); ok && disk.Head == head {
		return disk.Entries
	}
	return nil
}

// readCachedProofInput builds a stats.ProofInput from memory/disk cache without
// starting any Git process. needsRefresh is true when any candidate lacks a
// cached entry for (head, ref, version).
func readCachedProofInput(
	cfg project.Config,
	criteriaSources map[string]bool,
	candidates []model.Item,
	mem map[string]workerProofEntry,
) (*stats.ProofInput, bool) {
	if len(criteriaSources) == 0 {
		return nil, false
	}
	out := &stats.ProofInput{
		CriteriaSources: criteriaSources,
		Items:           make(map[model.Ref]stats.ItemProofStatus, len(candidates)),
	}
	if len(candidates) == 0 {
		return out, false
	}
	head := ""
	if cfg.Discovery.GitDir != "" {
		head = git.Head(cfg.Discovery)
	}
	if head == "" {
		return out, false
	}
	cached := cachedProofEntriesForHead(cfg, head, mem)
	missing := false
	for _, item := range candidates {
		ver := itemProofVersion(item)
		if e, ok := cached[item.Ref]; ok && e.Version == ver {
			out.Items[item.Ref] = e.Status
		} else {
			missing = true
		}
	}
	if missing {
		out.Partial = true
		out.Reason = StatsProofLoadingReason
		return out, true
	}
	return out, false
}

// loadProjectProofInput returns a complete stats.ProofInput for candidates,
// reusing cached (head, ref, version) entries and deriving only uncached items
// with the bl proof deriver (internal/engine/proof.go).
func loadProjectProofInput(
	ctx context.Context,
	cfg project.Config,
	criteriaSources map[string]bool,
	candidates []model.Item,
	state *changes.State,
	mem map[string]workerProofEntry,
	opts proofOptions,
) (*stats.ProofInput, workerProofEntry) {
	if len(criteriaSources) == 0 {
		return nil, workerProofEntry{}
	}
	out := &stats.ProofInput{
		CriteriaSources: criteriaSources,
		Items:           make(map[model.Ref]stats.ItemProofStatus, len(candidates)),
	}
	if len(candidates) == 0 {
		return out, workerProofEntry{}
	}
	head := ""
	if cfg.Discovery.GitDir != "" {
		head = git.Head(cfg.Discovery)
	}
	if head == "" {
		return out, workerProofEntry{}
	}

	prev := cachedProofEntriesForHead(cfg, head, mem)
	entries := make(map[model.Ref]proofCacheEntry, max(len(prev), len(candidates)))
	maps.Copy(entries, prev)

	var uncached []model.Item
	for _, item := range candidates {
		ver := itemProofVersion(item)
		if e, ok := entries[item.Ref]; ok && e.Version == ver {
			out.Items[item.Ref] = e.Status
		} else {
			uncached = append(uncached, item)
		}
	}
	if len(uncached) == 0 {
		return out, workerProofEntry{head: head, entries: entries}
	}

	changesState := state
	projKey := cfg.Project.ID
	if changesState == nil {
		o := changes.Options{
			Discovery: cfg.Discovery,
			CacheDir:  cfg.Paths.CacheDir,
			StateDir:  cfg.Paths.StateDir,
			Trailer:   cfg.History.CommitTrailer,
			Git:       cfg.Changes.Git,
		}
		d := changes.LoadLocal(ctx, o, changes.Data{})
		if resolved, _ := ResolveForges(cfg); len(resolved) > 0 {
			for _, f := range resolved {
				if f.Err != nil || f.Cache == "" {
					continue
				}
				if pulls, _, ok := changes.ReadPullsCache(f.Cache, f.Repo, nil); ok {
					d.PullRequests = append(d.PullRequests, pulls...)
				}
			}
		}
		changesState = &changes.State{Projects: map[string]changes.Data{projKey: d}}
	}

	linkedByRef := LinkChanges(cfg, uncached, changesState)
	landed := changesState.Projects[projKey].Landed
	itemDirs := ProjectItemDirs(cfg)
	for _, item := range uncached {
		if ctx.Err() != nil {
			out.Partial = true
			out.Reason = "cancelled"
			break
		}
		status := deriveItemProofStatus(ctx, item, linkedByRef[item.Ref], landed, itemDirs, opts.gitRun)
		entries[item.Ref] = proofCacheEntry{
			Version: itemProofVersion(item),
			Status:  status,
		}
		out.Items[item.Ref] = status
	}
	writeProofCache(proofCachePath(cfg), proofCacheSnapshot{
		Head:    head,
		Entries: entries,
	})
	return out, workerProofEntry{head: head, entries: entries}
}

// deriveItemProofStatus derives whether every checked non-Human entry on item
// has current evidence against its linked changes, using the same deriver as
// bl proof (internal/engine/proof.go). Items with no linked change or whose
// linked changes are unknown/stale return ItemProofUnknown, never unproved.
func deriveItemProofStatus(
	ctx context.Context,
	item model.Item,
	linked []changes.Change,
	landed []changes.Commit,
	itemDirs []string,
	run gitRunFunc,
) stats.ItemProofStatus {
	if len(linked) == 0 {
		return stats.ItemProofUnknown
	}
	hasDerivable := false
	for _, c := range linked {
		if c.State != changes.StateUnknown && c.State != changes.StateStale {
			hasDerivable = true
			break
		}
	}
	if !hasDerivable {
		return stats.ItemProofUnknown
	}
	deriver := newEvidenceStateDeriver(linked, landed, itemDirs, run)
	for _, list := range [][]model.Criterion{item.Criteria, item.DoD} {
		for _, c := range list {
			if !c.Checked || model.IsHumanStep(c.Text) {
				continue
			}
			proof, ok := model.ParseEvidence(c.Evidence)
			if !ok {
				return stats.ItemProofUnproved
			}
			state, reason := deriver.derive(ctx, proof.Commit)
			switch state {
			case model.EvidenceCurrent:
				continue
			case model.EvidenceStale:
				return stats.ItemProofUnproved
			default:
				if reason == "no-commit" || reason == "not-in-change" {
					return stats.ItemProofUnproved
				}
				return stats.ItemProofUnknown
			}
		}
	}
	return stats.ItemProofCurrent
}
