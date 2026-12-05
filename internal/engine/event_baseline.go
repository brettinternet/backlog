package engine

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/brettinternet/backlog/internal/hooks"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/source"
)

var errIncompleteEvents = errors.New("incomplete event snapshot")

type eventDelta struct {
	Delta          source.Delta
	IncludeArchive bool
	HasSeq         bool
	BaselineSeq    int64
}

type eventRecord struct {
	Item     *model.Item
	Archived bool
}

type eventIdentity struct {
	Version  string
	Archived bool
}

type eventTransition struct {
	Before, After eventRecord
	Deleted       bool
}

type sourceMeta struct {
	id                 string
	delta              eventDelta
	fullDelete         bool
	initialized        bool
	archiveInitialized bool
	priorRevision      string
	priorArchive       bool
	seq                int64
}

func eventDBPath(cfg project.Config) string {
	// The log is shared by project ID, but the diff baseline belongs to the
	// control root that built it. A copy of backlog.yaml in another
	// directory, or a root: checkout worktree, keeps its own baseline, and
	// its first full snapshot builds it without emitting events.
	key := sha256.Sum256([]byte(cfg.Project.ID + "\x00" + cfg.Discovery.ControlRoot))
	return filepath.Join(cfg.Paths.CacheDir, "events", fmt.Sprintf("%x.sqlite", key))
}

func readEventSourceSeqs(ctx context.Context, cfg project.Config) map[string]int64 {
	seqs := map[string]int64{}
	path := eventDBPath(cfg)
	if _, err := os.Stat(path); err != nil {
		return seqs
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return seqs
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, _ = db.ExecContext(ctx, `PRAGMA busy_timeout=5000;`)
	rows, err := db.QueryContext(ctx, `SELECT source, seq FROM event_sources`)
	if err != nil {
		return seqs
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var seq int64
		if rows.Scan(&id, &seq) == nil {
			seqs[id] = seq
		}
	}
	return seqs
}

func readEventSourceSeq(ctx context.Context, cfg project.Config, sourceID string) int64 {
	return readEventSourceSeqs(ctx, cfg)[sourceID]
}

func bumpEventSourceSeq(ctx context.Context, db *sql.DB, sourceID string) error {
	_, err := db.ExecContext(ctx, `UPDATE event_sources SET seq = seq + 1 WHERE source=?`, sourceID)
	return err
}

func needsEventBaseline(ctx context.Context, cfg project.Config, sourceID string) bool {
	path := eventDBPath(cfg)
	if _, err := os.Stat(path); err != nil {
		return true
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return true
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, _ = db.ExecContext(ctx, `PRAGMA busy_timeout=5000;`)
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM event_sources WHERE source=? AND initialized > 0`, sourceID).Scan(&count); err == nil && count > 0 {
		return false
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM event_metadata WHERE initialized > 0`).Scan(&count); err == nil && count > 0 {
		return false
	}
	return true
}

func loadEventSources(ctx context.Context, cfg project.Config, reuse source.Source) (map[string]eventDelta, error) {
	deltas := map[string]eventDelta{}
	for n, c := range cfg.Sources {
		// An inert source cannot establish a complete cross-source event snapshot.
		// Keep trusted sources browsable without interpreting its absence as deletion.
		if cfg.RequireTrusted(fmt.Sprintf("sources[%d]", n)) != nil {
			return nil, errIncompleteEvents
		}
		var backend source.Source
		if reuse != nil && reuse.Info().ID == c.ID {
			backend = reuse
		}
		if backend == nil {
			var err error
			backend, err = openRawSource(cfg, c)
			if err != nil {
				return nil, err
			}
		}
		delta, err := backend.Load(ctx, source.Cursor{IncludeArchive: true})
		if err != nil {
			return nil, err
		}
		if delta.Coverage != source.Complete {
			return nil, errIncompleteEvents
		}
		deltas[c.ID] = eventDelta{Delta: delta, IncludeArchive: true}
	}
	return deltas, nil
}

func reconcileEventDeltas(ctx context.Context, cfg project.Config, deltas map[string]eventDelta) error {
	eligible := make(map[string]eventDelta, len(deltas))
	for id, d := range deltas {
		if d.Delta.Coverage == source.Complete {
			eligible[id] = d
		}
	}
	if len(eligible) == 0 {
		return nil
	}
	appended, err := eventTransaction(ctx, cfg, func(tx *hooks.Transaction, db *sql.DB) error {
		return reconcileSourceDeltas(ctx, cfg, tx, db, eligible, "sync", false)
	})
	if err == nil && len(appended) > 0 {
		startHookRunners(cfg, appended, eventCWD(ctx, cfg))
	}
	return err
}

func seedUninitializedSources(ctx context.Context, cfg project.Config, log *hooks.Transaction, db *sql.DB, deltas map[string]eventDelta) error {
	return reconcileSourceDeltas(ctx, cfg, log, db, deltas, "sync", true)
}

const eventDBSchema = `CREATE TABLE IF NOT EXISTS event_records (ref TEXT PRIMARY KEY, version TEXT NOT NULL, archived INTEGER NOT NULL, item BLOB NOT NULL, graph BLOB NOT NULL); CREATE TABLE IF NOT EXISTS event_metadata (initialized INTEGER NOT NULL, revision TEXT NOT NULL DEFAULT ''); CREATE TABLE IF NOT EXISTS event_sources (source TEXT PRIMARY KEY, initialized INTEGER NOT NULL, revision TEXT NOT NULL DEFAULT '', include_archive INTEGER NOT NULL DEFAULT 0, archive_initialized INTEGER NOT NULL DEFAULT 0, seq INTEGER NOT NULL DEFAULT 0); CREATE TABLE IF NOT EXISTS event_edges (item TEXT NOT NULL, owner TEXT NOT NULL, target TEXT NOT NULL); CREATE INDEX IF NOT EXISTS event_edge_target ON event_edges(target); CREATE INDEX IF NOT EXISTS event_edge_owner ON event_edges(owner); CREATE INDEX IF NOT EXISTS event_edge_item ON event_edges(item);`

func openEventDB(ctx context.Context, path string) (*sql.DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	for attempt := 0; attempt < 2; attempt++ {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			return nil, err
		}
		db.SetMaxOpenConns(1)
		// WAL with NORMAL synchronization keeps transactions atomic, and
		// busy_timeout avoids transient SQLITE_BUSY under concurrent access.
		// This baseline database is disposable cache and rebuilds from sources.
		_, err = db.ExecContext(ctx, `PRAGMA busy_timeout=5000; PRAGMA journal_mode=WAL; PRAGMA synchronous=NORMAL;`)
		if err == nil {
			_, err = db.ExecContext(ctx, eventDBSchema)
		}
		if err == nil {
			return db, nil
		}
		_ = db.Close()
		if attempt > 0 || !corruptEventDB(err) {
			return nil, err
		}
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if e := os.Remove(path + suffix); e != nil && !errors.Is(e, os.ErrNotExist) {
				return nil, e
			}
		}
	}
	return nil, fmt.Errorf("cannot open event baseline database")
}

func corruptEventDB(err error) bool {
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "malformed") || strings.Contains(message, "not a database")
}

func eventTransaction(ctx context.Context, cfg project.Config, fn func(*hooks.Transaction, *sql.DB) error) ([]hooks.Event, error) {
	var appended []hooks.Event
	err := hooks.New(cfg.Paths.StateDir, cfg.Project.ID).Update(ctx, func(log *hooks.Transaction) error {
		db, err := openEventDB(ctx, eventDBPath(cfg))
		if err != nil {
			return err
		}
		defer db.Close()
		if err := fn(log, db); err != nil {
			return err
		}
		appended = log.Appended()
		return nil
	})
	return appended, err
}

func orderedDeltaSources(cfg project.Config, deltas map[string]eventDelta) []string {
	ids := make([]string, 0, len(deltas))
	seen := make(map[string]bool, len(deltas))
	for _, sc := range cfg.Sources {
		if _, ok := deltas[sc.ID]; ok {
			ids = append(ids, sc.ID)
			seen[sc.ID] = true
		}
	}
	var extra []string
	for id := range deltas {
		if !seen[id] {
			extra = append(extra, id)
		}
	}
	sort.Strings(extra)
	return append(ids, extra...)
}

func deltaEventRecords(d source.Delta) []eventRecord {
	records := make([]eventRecord, 0, len(d.Items))
	for n := range d.Items {
		item := &d.Items[n]
		if d.Stale[item.Ref] {
			continue
		}
		records = append(records, eventRecord{Item: item, Archived: d.Archived[item.Ref]})
	}
	return records
}

func reconcileSourceDeltas(ctx context.Context, cfg project.Config, log *hooks.Transaction, db *sql.DB, deltas map[string]eventDelta, origin string, seedOnly bool) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var legacyInit, sourceRows int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM event_metadata`).Scan(&legacyInit); err != nil {
		return err
	}
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM event_sources`).Scan(&sourceRows); err != nil {
		return err
	}
	if legacyInit > 0 && sourceRows == 0 {
		for _, sc := range cfg.Sources {
			if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO event_sources(source, initialized, revision, include_archive, archive_initialized, seq) VALUES(?, 1, '', 0, 1, 1)`, sc.ID); err != nil {
				return err
			}
		}
	}
	var uninitialized, initialized []sourceMeta
	for _, id := range orderedDeltaSources(cfg, deltas) {
		d := deltas[id]
		fullDelete := d.Delta.Coverage == source.Complete && d.IncludeArchive && !d.Delta.Incremental && len(d.Delta.Stale) == 0
		var initInt, archInt, archInitInt int
		var priorRev string
		var seq int64
		err = tx.QueryRowContext(ctx, `SELECT initialized, revision, include_archive, archive_initialized, seq FROM event_sources WHERE source=?`, id).Scan(&initInt, &priorRev, &archInt, &archInitInt, &seq)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if d.HasSeq && seq != d.BaselineSeq {
			// Another load or mutation committed while this load was in flight;
			// skip reconciliation so a stale snapshot cannot emit a reversed change.
			continue
		}
		meta := sourceMeta{
			id:                 id,
			delta:              d,
			fullDelete:         fullDelete,
			initialized:        initInt > 0,
			archiveInitialized: archInitInt > 0,
			priorRevision:      priorRev,
			priorArchive:       archInt != 0,
			seq:                seq,
		}
		if meta.initialized {
			if seedOnly {
				continue
			}
			if d.Delta.Cursor.Value != "" && meta.priorRevision == d.Delta.Cursor.Value && (!fullDelete || meta.priorArchive) {
				continue
			}
			initialized = append(initialized, meta)
		} else {
			uninitialized = append(uninitialized, meta)
		}
	}
	if len(uninitialized) == 0 && len(initialized) == 0 {
		return tx.Commit()
	}
	if len(uninitialized) > 0 {
		var seedTransitions []eventTransition
		for _, meta := range uninitialized {
			ts, err := diffSourceRecords(ctx, tx, meta.id, deltaEventRecords(meta.delta.Delta), meta.fullDelete)
			if err != nil {
				return err
			}
			seedTransitions = append(seedTransitions, ts...)
			archInt := 0
			if meta.fullDelete {
				archInt = 1
			}
			if _, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO event_sources(source, initialized, revision, include_archive, archive_initialized, seq) VALUES(?, 1, ?, ?, ?, ?)`, meta.id, meta.delta.Delta.Cursor.Value, archInt, archInt, meta.seq+1); err != nil {
				return err
			}
		}
		if err = applyEventTransitions(ctx, cfg, log, tx, seedTransitions, false, origin); err != nil {
			return err
		}
		if legacyInit == 0 {
			if _, err = tx.ExecContext(ctx, `INSERT INTO event_metadata(initialized) VALUES(1)`); err != nil {
				return err
			}
			legacyInit = 1
		}
	}
	if len(initialized) > 0 {
		var silentArchiveSeeds, transitions []eventTransition
		for _, meta := range initialized {
			ts, err := diffSourceRecords(ctx, tx, meta.id, deltaEventRecords(meta.delta.Delta), meta.fullDelete)
			if err != nil {
				return err
			}
			if !meta.archiveInitialized && meta.fullDelete {
				for _, t := range ts {
					if t.Before.Item.Version == "" && t.After.Archived && !t.Deleted {
						silentArchiveSeeds = append(silentArchiveSeeds, t)
					} else {
						transitions = append(transitions, t)
					}
				}
			} else {
				transitions = append(transitions, ts...)
			}
			archInt := 0
			if meta.fullDelete || (meta.priorRevision == meta.delta.Delta.Cursor.Value && meta.priorArchive) {
				archInt = 1
			}
			archInitInt := 0
			if meta.archiveInitialized || meta.fullDelete {
				archInitInt = 1
			}
			nextSeq := meta.seq
			if len(ts) > 0 {
				nextSeq++
			}
			if _, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO event_sources(source, initialized, revision, include_archive, archive_initialized, seq) VALUES(?, 1, ?, ?, ?, ?)`, meta.id, meta.delta.Delta.Cursor.Value, archInt, archInitInt, nextSeq); err != nil {
				return err
			}
		}
		if err = applyEventTransitions(ctx, cfg, log, tx, silentArchiveSeeds, false, origin); err != nil {
			return err
		}
		if err = applyEventTransitions(ctx, cfg, log, tx, transitions, true, origin); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func diffSourceRecords(ctx context.Context, tx *sql.Tx, sourceID string, records []eventRecord, fullDelete bool) ([]eventTransition, error) {
	old := map[string]eventIdentity{}
	if fullDelete && sourceID != "" {
		rows, err := tx.QueryContext(ctx, `SELECT ref,version,archived FROM event_records WHERE ref >= ? AND ref < ?`, sourceID+":", sourceID+";")
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var ref string
			var v eventIdentity
			if err = rows.Scan(&ref, &v.Version, &v.Archived); err != nil {
				rows.Close()
				return nil, err
			}
			old[ref] = v
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	} else {
		for _, r := range records {
			var v eventIdentity
			err := tx.QueryRowContext(ctx, `SELECT version,archived FROM event_records WHERE ref=?`, eventKey(r.Item.Ref)).Scan(&v.Version, &v.Archived)
			if err == nil {
				old[eventKey(r.Item.Ref)] = v
			} else if err != sql.ErrNoRows {
				return nil, err
			}
		}
	}
	transitions := make([]eventTransition, 0, len(records))
	empty := eventRecord{Item: new(model.Item)}
	for _, r := range records {
		ref := eventKey(r.Item.Ref)
		identity, exists := old[ref]
		delete(old, ref)
		if exists && identity.Version == r.Item.Version && identity.Archived == r.Archived {
			continue
		}
		change := eventTransition{Before: empty, After: r}
		if exists {
			change.Before = eventRecord{Item: new(model.Item)}
			var data []byte
			if err := tx.QueryRowContext(ctx, `SELECT item FROM event_records WHERE ref=?`, ref).Scan(&data); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(data, &change.Before.Item); err != nil {
				return nil, err
			}
			change.Before.Archived = identity.Archived
		}
		transitions = append(transitions, change)
	}
	if fullDelete {
		refs := make([]string, 0, len(old))
		for ref := range old {
			refs = append(refs, ref)
		}
		sort.Strings(refs)
		for _, ref := range refs {
			var data []byte
			var r eventRecord
			if err := tx.QueryRowContext(ctx, `SELECT item FROM event_records WHERE ref=?`, ref).Scan(&data); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(data, &r.Item); err != nil {
				return nil, err
			}
			r.Archived = old[ref].Archived
			transitions = append(transitions, eventTransition{Before: r, After: empty, Deleted: true})
		}
	}
	return transitions, nil
}

// The baseline is per item: unchanged snapshots read only identities, and a
// mutation touches one full item. Readiness reads a compact graph, never bodies.
func reconcileEvents(ctx context.Context, cfg project.Config, log *hooks.Transaction, db *sql.DB, records []eventRecord, origin string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	transitions, err := diffSourceRecords(ctx, tx, "", records, false)
	if err != nil {
		return err
	}
	if origin == "sync" {
		var silent, emit []eventTransition
		for _, t := range transitions {
			if t.Before.Item.Version == "" && t.After.Archived && !t.Deleted {
				var archInit int
				if err := tx.QueryRowContext(ctx, `SELECT archive_initialized FROM event_sources WHERE source=?`, t.After.Item.Ref.Source).Scan(&archInit); err == nil && archInit == 0 {
					silent = append(silent, t)
					continue
				}
			}
			emit = append(emit, t)
		}
		if err = applyEventTransitions(ctx, cfg, log, tx, silent, false, origin); err != nil {
			return err
		}
		transitions = emit
	}
	if err = applyEventTransitions(ctx, cfg, log, tx, transitions, true, origin); err != nil {
		return err
	}
	return tx.Commit()
}

func applyEventTransitions(ctx context.Context, cfg project.Config, log *hooks.Transaction, tx *sql.Tx, transitions []eventTransition, emit bool, origin string) error {
	if len(transitions) == 0 {
		return nil
	}
	var beforeGraph map[model.Ref]graphRecord
	var affected map[string]bool
	needsGraph := false
	for _, change := range transitions {
		needsGraph = needsGraph || change.Deleted || !reflect.DeepEqual(graphOf(change.Before), graphOf(change.After))
	}
	var err error
	if emit && needsGraph {
		affected, err = affectedEventGraph(ctx, tx, transitions)
		if err != nil {
			return err
		}
		beforeGraph, err = loadEventGraph(ctx, tx, affected)
		if err != nil {
			return err
		}
	}
	if emit {
		for _, change := range transitions {
			r := change.After
			kind := "item.updated"
			if change.Before.Item.Version == "" {
				kind = "item.created"
			}
			if r.Archived && !change.Before.Archived || change.Deleted {
				kind = "item.archived"
			}
			if change.Deleted {
				r = change.Before
			}
			versions := transitionVersions(change)
			e := makeEvent(ctx, cfg, *r.Item, kind, origin, versions)
			e.Changes = itemChanges(*change.Before.Item, *change.After.Item)
			if change.Before.Archived != change.After.Archived {
				e.Changes["archived"] = hooks.Change{From: change.Before.Archived, To: change.After.Archived}
			}
			if change.Deleted {
				e.Changes = map[string]hooks.Change{"present": {From: true, To: false}}
			}
			if _, err = log.Append(e); err != nil {
				return err
			}
		}
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO event_records(ref,version,archived,item,graph) VALUES(?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	edgeStmt, err := tx.PrepareContext(ctx, `INSERT INTO event_edges(item,owner,target) VALUES(?,?,?)`)
	if err != nil {
		return err
	}
	defer edgeStmt.Close()
	for _, change := range transitions {
		ref := change.After.Item.Ref
		if change.Deleted {
			ref = change.Before.Item.Ref
		}
		if needsGraph {
			if _, err = tx.ExecContext(ctx, `DELETE FROM event_edges WHERE item=?`, eventKey(ref)); err != nil {
				return err
			}
		}
		if needsGraph && !change.Deleted {
			if err = writeEventEdges(ctx, edgeStmt, *change.After.Item); err != nil {
				return err
			}
		}
		if change.Deleted {
			if _, err = tx.ExecContext(ctx, `DELETE FROM event_records WHERE ref=?`, eventKey(change.Before.Item.Ref)); err != nil {
				return err
			}
			continue
		}
		r := change.After
		item, e := json.Marshal(r.Item)
		if e != nil {
			return e
		}
		graph, e := json.Marshal(graphOf(r))
		if e != nil {
			return e
		}
		if _, err = stmt.ExecContext(ctx, eventKey(r.Item.Ref), r.Item.Version, r.Archived, item, graph); err != nil {
			return err
		}
	}
	if emit && needsGraph {
		from := graphReadiness(cfg, beforeGraph)
		afterGraph, e := loadEventGraph(ctx, tx, affected)
		if e != nil {
			return e
		}
		to := graphReadiness(cfg, afterGraph)
		var versions []string
		for _, change := range transitions {
			versions = append(versions, transitionVersions(change)...)
		}
		refs := make([]model.Ref, 0, len(to))
		for ref := range to {
			refs = append(refs, ref)
		}
		sort.Slice(refs, func(i, j int) bool { return refString(refs[i]) < refString(refs[j]) })
		for _, ref := range refs {
			prior, exists := from[ref]
			next := to[ref]
			if !affected[eventKey(ref)] || !exists || prior.Readiness == next.Readiness {
				continue
			}
			var data []byte
			if err = tx.QueryRowContext(ctx, `SELECT item FROM event_records WHERE ref=?`, eventKey(ref)).Scan(&data); err != nil {
				return err
			}
			var item model.Item
			if err = json.Unmarshal(data, &item); err != nil {
				return err
			}
			e := makeEvent(ctx, cfg, item, "item.readiness", origin, versions)
			e.Changes = map[string]hooks.Change{"readiness": {From: prior.Readiness, To: next.Readiness, Reason: next.Reasons}}
			if _, err = log.Append(e); err != nil {
				return err
			}
		}
	}
	return nil
}

func transitionVersions(c eventTransition) []string {
	ref := c.After.Item.Ref
	if c.Deleted {
		ref = c.Before.Item.Ref
	}
	return []string{refString(ref), c.Before.Item.Version, c.After.Item.Version, strconv.FormatBool(c.Before.Archived), strconv.FormatBool(c.After.Archived), strconv.FormatBool(c.Deleted)}
}
