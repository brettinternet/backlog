package engine

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/brettinternet/backlog/internal/hooks"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/query"
	"github.com/brettinternet/backlog/internal/source"
)

type eventContext struct {
	Origin string
	Cause  *string
	Depth  int
}
type eventContextKey struct{}
type eventCWDKey struct{}
type beforeHooksKey struct{}

// WithEventCWD preserves the caller's invocation directory through event dispatch.
func WithEventCWD(ctx context.Context, cwd string) context.Context {
	return context.WithValue(ctx, eventCWDKey{}, cwd)
}

func eventCWD(ctx context.Context, cfg project.Config) string {
	if cwd, _ := ctx.Value(eventCWDKey{}).(string); cwd != "" {
		return cwd
	}
	if cwd, err := os.Getwd(); err == nil {
		return cwd
	}
	return cfg.Discovery.ControlRoot
}

// WithEventOrigin identifies a caller without changing the mutation contract.
func WithEventOrigin(ctx context.Context, origin string) context.Context {
	e := eventContext{Origin: origin}
	if cause := os.Getenv("BL_EVENT_ID"); cause != "" {
		e.Cause = &cause
		depth, err := strconv.Atoi(os.Getenv("BL_HOOK_DEPTH"))
		if err != nil || depth < 0 {
			e.Depth = -1
		} else {
			e.Depth = depth + 1
		}
		inherited := os.Getenv("BL_EVENT_ORIGIN")
		if inherited == "hook" || inherited == "action" {
			e.Origin = inherited
		} else {
			e.Origin = "hook"
		}
	}
	return context.WithValue(ctx, eventContextKey{}, e)
}

type eventSource struct {
	source.Source
	cfg project.Config
}

func (s *eventSource) Initialize(ctx context.Context) error {
	if initializer, ok := s.Source.(interface{ Initialize(context.Context) error }); ok {
		return initializer.Initialize(ctx)
	}
	return nil
}

func (s *eventSource) LoadInitial(ctx context.Context) (source.Delta, error) {
	if loader, ok := s.Source.(source.InitialLoader); ok {
		return loader.LoadInitial(ctx)
	}
	return source.Delta{Coverage: source.Partial}, nil
}
func (s *eventSource) FindTitle(ctx context.Context, key string) ([]model.Item, error) {
	return findTitle(ctx, s.Source, key)
}
func (s *eventSource) readState(ctx context.Context, id string) (model.Item, bool, error) {
	if reader, ok := s.Source.(interface {
		ReadState(context.Context, string) (model.Item, bool, error)
	}); ok {
		return reader.ReadState(ctx, id)
	}
	item, err := s.Source.Read(ctx, id)
	return item, false, err
}
func (s *eventSource) Prepare(ctx context.Context, m model.Mutation) (source.Prepared, error) {
	if preparer, ok := s.Source.(source.Preparer); ok {
		return preparer.Prepare(ctx, m)
	}
	return source.Prepared{}, source.Refuse("unavailable", "provider preparation unavailable")
}
func (s *eventSource) StatusChoices(ctx context.Context, item model.Item) ([]model.StatusChoice, bool, error) {
	if chooser, ok := s.Source.(source.StatusChooser); ok {
		return chooser.StatusChoices(ctx, item)
	}
	return nil, false, nil
}
func (s *eventSource) Watch(ctx context.Context, changed func()) error {
	if watcher, ok := s.Source.(source.Watcher); ok {
		return watcher.Watch(ctx, changed)
	}
	<-ctx.Done()
	return ctx.Err()
}

var errIncompleteEvents = errors.New("incomplete event snapshot")

type eventDelta struct {
	Delta          source.Delta
	IncludeArchive bool
	HasSeq         bool
	BaselineSeq    int64
}

func (s *eventSource) Load(ctx context.Context, c source.Cursor) (source.Delta, error) {
	beforeSeq := readEventSourceSeq(ctx, s.cfg, s.Info().ID)
	delta, err := s.Source.Load(ctx, c)
	if err != nil {
		return delta, err
	}
	if err := reconcileEventDeltas(ctx, s.cfg, map[string]eventDelta{
		s.Info().ID: {Delta: delta, IncludeArchive: c.IncludeArchive, HasSeq: true, BaselineSeq: beforeSeq},
	}); err != nil {
		return delta, err
	}
	return delta, nil
}
func (s *eventSource) Apply(ctx context.Context, m model.Mutation) (model.Item, error) {
	if event, ok := ctx.Value(eventContextKey{}).(eventContext); ok && event.Depth < 0 {
		return model.Item{}, source.Refuse("rejected", "invalid causal depth")
	}
	var err error
	ctx, err = runBeforeMutation(ctx, s.cfg, m, s.Source)
	if err != nil {
		return model.Item{}, err
	}
	var bootstrap map[string]eventDelta
	if needsEventBaseline(ctx, s.cfg, s.Info().ID) {
		if deltas, loadErr := loadEventSources(ctx, s.cfg, s.Source); loadErr == nil {
			bootstrap = deltas
		}
	}
	var result model.Item
	appended, err := eventTransaction(ctx, s.cfg, func(log *hooks.Transaction, db *sql.DB) error {
		if len(bootstrap) > 0 {
			if err := seedUninitializedSources(ctx, s.cfg, log, db, bootstrap); err != nil {
				return err
			}
		}
		prior := eventRecord{Item: new(model.Item)}
		if m.Op != model.Create {
			item, archived, err := s.readState(ctx, m.Ref.ID)
			prior = eventRecord{Item: &item, Archived: archived}
			if err != nil {
				return err
			}
			if err = reconcileEvents(ctx, s.cfg, log, db, []eventRecord{prior}, "sync"); err != nil {
				return err
			}
		}
		var err error
		result, err = s.Source.Apply(ctx, m)
		if err != nil {
			return err
		}
		if m.Op == model.Delete && result.Version == "" {
			// The next full sync records the removal.
			return nil
		}
		archived := prior.Archived
		if m.Op == model.Archive {
			archived = true
		}
		if m.Op == model.Unarchive {
			archived = false
		}
		origin := "cli"
		if e, ok := ctx.Value(eventContextKey{}).(eventContext); ok {
			origin = e.Origin
		}
		if prior.Item.Version == result.Version && prior.Archived == archived {
			e := makeEvent(ctx, s.cfg, result, "item.updated", origin, []string{result.Version, "noop", rand.Text()})
			if _, err = log.Append(e); err != nil {
				return err
			}
			return bumpEventSourceSeq(ctx, db, s.Info().ID)
		}
		if err = reconcileEvents(ctx, s.cfg, log, db, []eventRecord{{Item: &result, Archived: archived}}, origin); err != nil {
			return err
		}
		return bumpEventSourceSeq(ctx, db, s.Info().ID)
	})
	if err == nil && len(appended) > 0 {
		startHookRunners(s.cfg, appended, eventCWD(ctx, s.cfg))
	}
	return result, err
}

func startHookRunners(cfg project.Config, events []hooks.Event, cwd string) {
	var synced, originated []hooks.Event
	for _, event := range events {
		if event.Origin == "sync" {
			synced = append(synced, event)
		} else {
			originated = append(originated, event)
		}
	}
	if len(synced) > 0 {
		syncCWD := cfg.Discovery.ControlRoot
		if syncCWD == "" {
			syncCWD = cwd
		}
		if err := hooks.StartRunner(cfg, synced, syncCWD); err != nil {
			fmt.Fprintf(os.Stderr, "bl: warning: cannot start hook runner: %v\n", err)
		}
	}
	if err := hooks.StartRunner(cfg, originated, cwd); err != nil {
		fmt.Fprintf(os.Stderr, "bl: warning: cannot start hook runner: %v\n", err)
	}
}

func runBeforeMutation(ctx context.Context, cfg project.Config, m model.Mutation, backend source.Source) (context.Context, error) {
	if done, _ := ctx.Value(beforeHooksKey{}).(bool); done {
		return ctx, nil
	}
	eventType := "item.updated"
	if m.Op == model.Create {
		eventType = "item.created"
	} else if m.Op == model.Archive || m.Op == model.Delete {
		eventType = "item.archived"
	}
	ctx = context.WithValue(ctx, beforeHooksKey{}, true)
	if current, ok := ctx.Value(eventContextKey{}).(eventContext); ok && current.Depth > 3 {
		return ctx, nil
	}
	if !hooks.HasBefore(cfg, eventType) {
		return ctx, nil
	}
	var before *model.Item
	var after model.Item
	if m.Op == model.Create {
		if m.Item == nil {
			return ctx, source.Refuse("rejected", "create item template required")
		}
		after = *m.Item
		after.Ref.Source = m.Ref.Source
		for _, status := range cfg.Statuses {
			if after.Status == status.Key || slices.Contains(status.Includes, after.Status) {
				after.Category = model.StatusCategory(status.Category)
			}
		}
	} else {
		prior, err := backend.Read(ctx, m.Ref.ID)
		if err != nil {
			return ctx, err
		}
		before = &prior
		preparer, ok := backend.(source.Preparer)
		if !ok {
			return ctx, source.Refuse("unavailable", "source cannot prepare a before-hook event")
		}
		prepared, err := preparer.Prepare(ctx, m)
		if err != nil {
			return ctx, err
		}
		after = prepared.Item
	}
	origin := "cli"
	if current, ok := ctx.Value(eventContextKey{}).(eventContext); ok && current.Origin != "" {
		origin = current.Origin
	}
	versions := []string{"", after.Version}
	if before != nil {
		versions[0] = before.Version
	}
	event := makeEvent(ctx, cfg, after, eventType, origin, versions)
	prior := model.Item{}
	if before != nil {
		prior = *before
	}
	event.Changes = itemChanges(prior, after)
	if m.Op == model.Archive {
		event.Changes["archived"] = hooks.Change{From: false, To: true}
	} else if m.Op == model.Delete {
		event.Changes = map[string]hooks.Change{"present": {From: true, To: false}}
	} else if m.Op == model.Unarchive {
		event.Changes["archived"] = hooks.Change{From: true, To: false}
	}
	if err := hooks.Before(ctx, cfg, event, eventCWD(ctx, cfg)); err != nil {
		return ctx, err
	}
	return ctx, nil
}

type eventRecord struct {
	Item     *model.Item
	Archived bool
}

func refString(r model.Ref) string { return r.Source + ":" + r.ID }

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

type graphRecord struct {
	Ref                 model.Ref
	Category            model.StatusCategory
	Parent              *model.Ref
	Children, BlockedBy []model.Ref
	Labels, Assignees   []string
	Archived            bool
}

func graphOf(r eventRecord) graphRecord {
	i := r.Item
	return graphRecord{i.Ref, i.Category, i.Parent, i.Children, i.BlockedBy, i.Labels, i.Assignees, r.Archived}
}
func eventKey(ref model.Ref) string { return refString(canonical(ref)) }
func qualifiedEventRef(ref, owner model.Ref) model.Ref {
	if ref.Source == "" {
		ref.Source = owner.Source
	}
	return ref
}
func writeEventEdges(ctx context.Context, stmt *sql.Stmt, item model.Item) error {
	key := eventKey(item.Ref)
	for _, ref := range append(append([]model.Ref{}, item.BlockedBy...), item.Children...) {
		if _, err := stmt.ExecContext(ctx, key, key, eventKey(qualifiedEventRef(ref, item.Ref))); err != nil {
			return err
		}
	}
	if item.Parent != nil {
		if _, err := stmt.ExecContext(ctx, key, eventKey(qualifiedEventRef(*item.Parent, item.Ref)), key); err != nil {
			return err
		}
	}
	return nil
}
func eventKeyQuery(ctx context.Context, tx *sql.Tx, query string, keys map[string]bool, visit func(*sql.Rows) error) error {
	list := make([]string, 0, len(keys))
	for key := range keys {
		list = append(list, key)
	}
	sort.Strings(list)
	for start := 0; start < len(list); start += 400 {
		batch := list[start:min(start+400, len(list))]
		args := make([]any, len(batch))
		for n, key := range batch {
			args[n] = key
		}
		rows, err := tx.QueryContext(ctx, query+" ("+strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")+")", args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			if err = visit(rows); err != nil {
				rows.Close()
				return err
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	return nil
}
func affectedEventGraph(ctx context.Context, tx *sql.Tx, changes []eventTransition) (map[string]bool, error) {
	affected := map[string]bool{}
	for _, change := range changes {
		for _, r := range []eventRecord{change.Before, change.After} {
			if r.Item.Ref.ID != "" {
				affected[eventKey(r.Item.Ref)] = true
			}
			if r.Item.Parent != nil {
				affected[eventKey(qualifiedEventRef(*r.Item.Parent, r.Item.Ref))] = true
			}
		}
	}
	frontier := affected
	for len(frontier) > 0 {
		next := map[string]bool{}
		err := eventKeyQuery(ctx, tx, `SELECT owner FROM event_edges WHERE target IN`, frontier, func(rows *sql.Rows) error {
			var key string
			if err := rows.Scan(&key); err != nil {
				return err
			}
			if !affected[key] {
				affected[key] = true
				next[key] = true
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		frontier = next
	}
	return affected, nil
}
func loadEventGraph(ctx context.Context, tx *sql.Tx, affected map[string]bool) (map[model.Ref]graphRecord, error) {
	keys := map[string]bool{}
	for key := range affected {
		keys[key] = true
	}
	if err := eventKeyQuery(ctx, tx, `SELECT target FROM event_edges WHERE owner IN`, affected, func(rows *sql.Rows) error {
		var key string
		if err := rows.Scan(&key); err != nil {
			return err
		}
		keys[key] = true
		return nil
	}); err != nil {
		return nil, err
	}
	graph := map[model.Ref]graphRecord{}
	err := eventKeyQuery(ctx, tx, `SELECT graph FROM event_records WHERE ref IN`, keys, func(rows *sql.Rows) error {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return err
		}
		var r graphRecord
		if err := json.Unmarshal(data, &r); err != nil {
			return err
		}
		graph[canonical(r.Ref)] = r
		return nil
	})
	return graph, err
}
func graphReadiness(cfg project.Config, graph map[model.Ref]graphRecord) map[model.Ref]Explanation {
	// Events carry no sprint catalog, so sprint-source items stay ineligible
	// under ready.sprint rather than reporting ready for out-of-sprint work.
	in := Input{Config: cfg.Ready, Me: cfg.Identities(), Archived: map[model.Ref]bool{}, Sources: cfg.Sources}
	for ref, r := range graph {
		in.Items = append(in.Items, model.Item{Ref: ref, Category: r.Category, Parent: r.Parent, Children: r.Children, BlockedBy: r.BlockedBy, Labels: r.Labels, Assignees: r.Assignees})
		in.Archived[ref] = r.Archived
	}
	result, _, _ := assess(in)
	out := map[model.Ref]Explanation{}
	for _, e := range result.Items {
		out[e.Ref] = e
	}
	return out
}
func makeEvent(ctx context.Context, cfg project.Config, item model.Item, kind, origin string, versions []string) hooks.Event {
	e := hooks.Event{Project: cfg.Project.ID, Source: item.Ref.Source, Ref: refString(item.Ref), Item: eventItemData(item), Type: kind, Origin: origin, Actor: cfg.Me.Default, Versions: versions}
	if c, _ := Coordination(ctx); c != nil {
		e.Resource, _ = c.Resource(item)
	}
	if origin != "sync" {
		if c, ok := ctx.Value(eventContextKey{}).(eventContext); ok {
			e.Cause = c.Cause
			e.Depth = c.Depth
		}
		e.Session = eventSession(ctx, cfg, e.Resource)
	}
	return e
}

var hostname = sync.OnceValue(func() string { host, _ := os.Hostname(); return host })

// eventSession identifies the caller session behind an event (design.md D40).
// A TUI session isn't an agent session, so it records only its ID and can
// never look resumable.
func eventSession(ctx context.Context, cfg project.Config, resource string) *hooks.Session {
	_, caller := Coordination(ctx)
	if caller.Session == "" {
		return nil
	}
	if c, _ := ctx.Value(eventContextKey{}).(eventContext); caller.PerItem || c.Origin == "tui" {
		if caller.PerItem {
			if resource == "" {
				return nil
			}
			caller = caller.For(resource)
		}
		return hooks.Session{ID: caller.Session}.Checked()
	}
	return hooks.Session{ID: caller.Session, Agent: caller.Agent, AgentSession: cmp.Or(caller.AgentSession, caller.Session),
		Host: hostname(), CWD: cfg.Discovery.CheckoutRoot, Branch: cfg.Discovery.Branch()}.Checked()
}
func eventItemData(item model.Item) map[string]any {
	out := map[string]any{}
	v := reflect.ValueOf(item)
	typ := v.Type()
	for n := 0; n < v.NumField(); n++ {
		name := typ.Field(n).Name
		if name == "Edges" || name == "Sprint" && item.Sprint == "" {
			continue
		}
		name = eventFieldName(name)
		out[name] = v.Field(n).Interface()
	}
	return out
}
func eventFieldName(name string) string {
	if name == "URL" {
		return "url"
	}
	if name == "DoD" {
		return "dod"
	}
	return strings.ToLower(name[:1]) + name[1:]
}
func itemChanges(before, after model.Item) map[string]hooks.Change {
	out := map[string]hooks.Change{}
	a, b := reflect.ValueOf(before), reflect.ValueOf(after)
	typ := a.Type()
	for n := 0; n < a.NumField(); n++ {
		name := typ.Field(n).Name
		if name == "Version" || name == "Ref" || name == "Edges" || name == "Children" || name == "Blocks" {
			continue
		}
		if !reflect.DeepEqual(a.Field(n).Interface(), b.Field(n).Interface()) {
			name = eventFieldName(name)
			switch name {
			case "blockedBy":
				name = "blocked_by"
			case "duplicateOf":
				name = "duplicate_of"
			}
			out[name] = hooks.Change{From: a.Field(n).Interface(), To: b.Field(n).Interface()}
		}
	}
	return out
}

// EventMatcher evaluates q, parsed with query.Options{Hook: true}, against
// logged events. Readiness and archive state come from each event's changes.
func EventMatcher(cfg project.Config, q query.Query) func(hooks.Event) bool {
	if len(q.Terms) == 0 {
		return func(hooks.Event) bool { return true }
	}
	settings := cfg.Settings
	me := cfg.Identities()
	return func(e hooks.Event) bool {
		item := decodeEventItem(e.Item)
		state := query.State{}
		if change, ok := e.Changes["readiness"]; ok {
			state.Readiness = fmt.Sprint(change.To)
		}
		if change, ok := e.Changes["archived"]; ok {
			state.Archived = change.To == true
		}
		var states map[model.Ref]query.State
		if state.Readiness != "" || state.Archived {
			states = map[model.Ref]query.State{item.Ref: state}
		}
		snapshot := query.Snapshot{
			Settings: settings,
			Me:       me,
			Now:      e.Time,
			States:   states,
		}
		event := query.Event{Type: e.Type, Outcome: e.Outcome}
		if e.Type == "hook.finished" {
			event.Hook = e.Name
		}
		if e.Type == "action.finished" {
			event.Action = e.Name
		}
		if len(e.Changes) > 0 {
			event.Changed = make([]string, 0, len(e.Changes))
			for field := range e.Changes {
				event.Changed = append(event.Changed, field)
			}
		}
		return q.Match(item, snapshot, &event)
	}
}

func decodeEventItem(raw any) model.Item {
	switch v := raw.(type) {
	case nil:
		return model.Item{}
	case model.Item:
		return v
	case *model.Item:
		if v == nil {
			return model.Item{}
		}
		return *v
	case json.RawMessage:
		var item model.Item
		_ = json.Unmarshal(v, &item)
		return item
	case map[string]any:
		return decodeEventItemMap(v)
	default:
		var item model.Item
		if data, err := json.Marshal(v); err == nil {
			_ = json.Unmarshal(data, &item)
		}
		return item
	}
}

func decodeEventItemMap(m map[string]any) model.Item {
	var item model.Item
	for k, v := range m {
		if v == nil {
			continue
		}
		switch strings.ToLower(k) {
		case "project":
			item.Project, _ = v.(string)
		case "ref":
			if ref, ok := decodeEventRef(v); ok {
				item.Ref = ref
			}
		case "title":
			item.Title, _ = v.(string)
		case "type":
			item.Type, _ = v.(string)
		case "status":
			item.Status, _ = v.(string)
		case "category":
			switch c := v.(type) {
			case model.StatusCategory:
				item.Category = c
			case string:
				item.Category = model.StatusCategory(c)
			}
		case "priority":
			switch p := v.(type) {
			case model.Priority:
				item.Priority = p
			case string:
				item.Priority = model.Priority(p)
			}
		case "rank":
			item.Rank, _ = v.(string)
		case "assignees":
			item.Assignees = decodeEventStrings(v)
		case "labels":
			item.Labels = decodeEventStrings(v)
		case "milestone":
			item.Milestone, _ = v.(string)
		case "due":
			item.Due, _ = v.(string)
		case "sprint":
			item.Sprint, _ = v.(string)
		case "parent":
			if ref, ok := decodeEventRef(v); ok {
				item.Parent = &ref
			}
		case "children":
			item.Children = decodeEventRefs(v)
		case "blockedby":
			item.BlockedBy = decodeEventRefs(v)
		case "blocks":
			item.Blocks = decodeEventRefs(v)
		case "related":
			item.Related = decodeEventRefs(v)
		case "duplicateof":
			if ref, ok := decodeEventRef(v); ok {
				item.DuplicateOf = &ref
			}
		case "refs":
			item.Refs = decodeEventStrings(v)
		case "files":
			item.Files = decodeEventStrings(v)
		case "description":
			item.Description, _ = v.(string)
		case "criteria":
			item.Criteria = decodeEventCriteria(v)
		case "dod":
			item.DoD = decodeEventCriteria(v)
		case "plan":
			item.Plan, _ = v.(string)
		case "notes":
			item.Notes, _ = v.(string)
		case "summary":
			item.Summary, _ = v.(string)
		case "comments":
			item.Comments = decodeEventComments(v)
		case "created":
			item.Created = decodeEventTime(v)
		case "updated":
			item.Updated = decodeEventTime(v)
		case "url":
			item.URL, _ = v.(string)
		case "version":
			item.Version, _ = v.(string)
		case "fields":
			item.Fields, _ = v.(map[string]any)
		case "names":
			item.Names = decodeEventStringMap(v)
		}
	}
	return item
}

func decodeEventRef(v any) (model.Ref, bool) {
	switch r := v.(type) {
	case model.Ref:
		return r, true
	case *model.Ref:
		if r == nil {
			return model.Ref{}, false
		}
		return *r, true
	case map[string]any:
		var ref model.Ref
		for k, val := range r {
			switch strings.ToLower(k) {
			case "source":
				ref.Source, _ = val.(string)
			case "id":
				ref.ID, _ = val.(string)
			}
		}
		return ref, true
	default:
		return model.Ref{}, false
	}
}

func decodeEventRefs(v any) []model.Ref {
	switch rs := v.(type) {
	case []model.Ref:
		return rs
	case []any:
		if len(rs) == 0 {
			return nil
		}
		out := make([]model.Ref, 0, len(rs))
		for _, elem := range rs {
			if ref, ok := decodeEventRef(elem); ok {
				out = append(out, ref)
			}
		}
		return out
	default:
		return nil
	}
}

func decodeEventStrings(v any) []string {
	switch ss := v.(type) {
	case []string:
		return ss
	case []any:
		if len(ss) == 0 {
			return nil
		}
		out := make([]string, 0, len(ss))
		for _, elem := range ss {
			if s, ok := elem.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func decodeEventCriteria(v any) []model.Criterion {
	switch cs := v.(type) {
	case []model.Criterion:
		return cs
	case []any:
		if len(cs) == 0 {
			return nil
		}
		out := make([]model.Criterion, 0, len(cs))
		for _, elem := range cs {
			m, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			var c model.Criterion
			for k, val := range m {
				switch strings.ToLower(k) {
				case "text":
					c.Text, _ = val.(string)
				case "checked":
					c.Checked, _ = val.(bool)
				case "evidence":
					c.Evidence, _ = val.(string)
				}
			}
			out = append(out, c)
		}
		return out
	default:
		return nil
	}
}

func decodeEventComments(v any) []model.Comment {
	switch cs := v.(type) {
	case []model.Comment:
		return cs
	case []any:
		if len(cs) == 0 {
			return nil
		}
		out := make([]model.Comment, 0, len(cs))
		for _, elem := range cs {
			m, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			var c model.Comment
			for k, val := range m {
				switch strings.ToLower(k) {
				case "time":
					c.Time = decodeEventTime(val)
				case "author":
					c.Author, _ = val.(string)
				case "body":
					c.Body, _ = val.(string)
				}
			}
			out = append(out, c)
		}
		return out
	default:
		return nil
	}
}

func decodeEventTime(v any) time.Time {
	switch t := v.(type) {
	case time.Time:
		return t
	case string:
		parsed, err := time.Parse(time.RFC3339Nano, t)
		if err == nil {
			return parsed
		}
		return time.Time{}
	default:
		return time.Time{}
	}
}

func decodeEventStringMap(v any) map[string]string {
	switch m := v.(type) {
	case map[string]string:
		return m
	case map[string]any:
		if len(m) == 0 {
			return nil
		}
		out := make(map[string]string, len(m))
		for k, val := range m {
			if s, ok := val.(string); ok {
				out[k] = s
			}
		}
		return out
	default:
		return nil
	}
}

// EventPage is one bounded read of the event log. Cursor is the event ID to
// pass as the next since: the last returned event when More, otherwise the last
// scanned event (or the latest logged event for a non-future time cutoff with
// no newer events), or since itself when nothing is newer.
type EventPage struct {
	Events []hooks.Event
	Cursor string
	More   bool
}

// ReadEvents returns events after since (event ID cursor, positive duration,
// RFC3339 timestamp, or YYYY-MM-DD date) that match, at most limit (0: all).
// Malformed or non-positive durations/timestamps/dates are usage refusals; an
// unknown cursor ID is a not-found refusal.
func ReadEvents(ctx context.Context, cfg project.Config, since string, match func(hooks.Event) bool, limit int) (EventPage, error) {
	now := time.Now()
	parsed, err := hooks.ParseSince(since, now)
	if err != nil {
		return EventPage{}, source.Refuse("usage", err.Error())
	}
	return ReadEventsSince(ctx, cfg, parsed, now, match, limit)
}

// ReadEventsSince reads matching events starting from a pre-parsed hooks.Since
// at reference time now. Callers such as --follow parse once and keep the fixed
// cutoff until an event ID cursor is returned.
func ReadEventsSince(ctx context.Context, cfg project.Config, since hooks.Since, now time.Time, match func(hooks.Event) bool, limit int) (EventPage, error) {
	page := EventPage{Events: []hooks.Event{}, Cursor: since.Cursor}
	lastID, err := hooks.New(cfg.Paths.StateDir, cfg.Project.ID).VisitSince(ctx, since, func(e hooks.Event) bool {
		if match != nil && !match(e) {
			page.Cursor = e.ID
			return true
		}
		if limit > 0 && len(page.Events) == limit {
			page.More = true
			return false
		}
		page.Events = append(page.Events, e)
		page.Cursor = e.ID
		return true
	})
	if errors.Is(err, hooks.ErrUnknownCursor) {
		return EventPage{}, source.Refuse("not-found", err.Error())
	}
	if err != nil {
		return EventPage{}, source.Refuse("unavailable", err.Error())
	}
	if since.IsTime() && page.Cursor == "" && lastID != "" && !since.Time.After(now) {
		page.Cursor = lastID
	}
	return page, nil
}
