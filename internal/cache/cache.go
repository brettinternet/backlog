// Package cache provides disposable, stat-validated native item snapshots.
package cache

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/gob"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/brettinternet/backlog/internal/filelock"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/query"
	_ "modernc.org/sqlite"
)

const schema = 6

const (
	bucketCount = 64
	previewSize = 256
)

func bucketOf(path string) int {
	var h uint32 = 2166136261
	for i := 0; i < len(path); i++ {
		h ^= uint32(path[i])
		h *= 16777619
	}
	return int(h & (bucketCount - 1))
}

// build identifies the executable that wrote cached rows. Parsed items are
// opaque gob values, so a parser or model change in a new binary must discard
// them; an unknown executable never matches and always reparses.
var build = func() string {
	path, err := os.Executable()
	if err == nil {
		var info os.FileInfo
		if info, err = os.Stat(path); err == nil {
			return fmt.Sprintf("%s:%d:%d", path, info.Size(), info.ModTime().UnixNano())
		}
	}
	return rand.Text()
}()

func init() {
	gob.Register(map[string]any{})
	gob.Register([]any{})
	gob.Register(time.Time{})
}

type Record struct {
	// Identity is the validated file identity, empty if the file raced parsing.
	Identity string
	Path     string
	Item     *model.Item
	Err      error // failed parses are deliberately not cached
}

type Snapshot struct {
	Records    []Record
	Generation string
	// Revision changes only when source content changes; Generation also fences
	// search closures after an unchanged refresh.
	Revision string
}

type Store struct{ Path string }

// New separates sources and checkout paths as well as project identities.
func New(root, project, source, path string) Store {
	return Store{filepath.Join(root, "projects", fmt.Sprintf("%x", sha256.Sum256([]byte(project))), fmt.Sprintf("%x.sqlite", sha256.Sum256([]byte(source+"\x00"+path))))}
}

// FindPaths returns files whose names map to key. It persists a directory-name
// index so detail lookups avoid reading every item directory on each invocation.
// identify receives a filename and returns its normalized key when it is an item.
func (s Store) FindPaths(ctx context.Context, directories []string, key string, identify func(string) (string, bool)) ([]string, error) {
	lock, err := s.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock(lock)
	db, err := s.open(ctx)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	identities := make(map[string]string, len(directories))
	for _, dir := range directories {
		if _, exists := identities[dir]; exists {
			continue
		}
		identity, e := directoryIdentity(dir)
		if e != nil {
			return nil, e
		}
		identities[dir] = identity
	}
	indexed := make(map[string]string, len(directories))
	rows, err := tx.QueryContext(ctx, `SELECT path,identity FROM id_directories`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var path, identity string
		if err = rows.Scan(&path, &identity); err != nil {
			_ = rows.Close()
			return nil, err
		}
		indexed[path] = identity
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	stale := len(indexed) != len(identities)
	if !stale {
		for dir, identity := range identities {
			stat, _, _ := strings.Cut(indexed[dir], "/")
			if stat != identity {
				stale = true
				break
			}
		}
	}
	if stale {
		namesByDir := make(map[string][]string, len(identities))
		validated := make(map[string]string, len(identities))
		sameNames := len(indexed) == len(identities)
		for dir, identity := range identities {
			var names []string
			directory, e := os.Open(dir)
			if e == nil {
				names, e = directory.Readdirnames(-1)
				_ = directory.Close()
			}
			if e != nil && !errors.Is(e, os.ErrNotExist) {
				return nil, e
			}
			// Atomic replacement changes directory stats but not the filename
			// index. Hash names before deciding to rebuild SQL rows. A change in
			// enumeration order conservatively rebuilds too; sorting is unnecessary
			// for correctness. NUL separates names and cannot occur in a filename.
			// File types are checked only for matching paths below.
			namesByDir[dir] = names
			digest := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(names, "\x00"))))
			_, oldDigest, _ := strings.Cut(indexed[dir], "/")
			sameNames = sameNames && oldDigest == digest
			validated[dir] = identity + "/" + digest
		}
		if !sameNames {
			if _, err = tx.ExecContext(ctx, `DELETE FROM id_items`); err != nil {
				return nil, err
			}
			for dir, names := range namesByDir {
				for _, name := range names {
					if err = ctx.Err(); err != nil {
						return nil, err
					}
					id, ok := identify(name)
					if !ok {
						continue
					}
					if _, err = tx.ExecContext(ctx, `INSERT INTO id_items(id,path) VALUES(?,?)`, id, filepath.Join(dir, name)); err != nil {
						return nil, err
					}
				}
			}
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM id_directories`); err != nil {
			return nil, err
		}
		for dir, identity := range identities {
			current, e := directoryIdentity(dir)
			if e != nil {
				return nil, e
			}
			if current != identity {
				return nil, fmt.Errorf("item directory changed while indexing")
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO id_directories(path,identity) VALUES(?,?)`, dir, validated[dir]); err != nil {
				return nil, err
			}
		}
	}
	rows, err = tx.QueryContext(ctx, `SELECT path FROM id_items WHERE id=? ORDER BY path`, key)
	if err != nil {
		return nil, err
	}
	paths := []string{}
	for rows.Next() {
		var path string
		if err = rows.Scan(&path); err != nil {
			_ = rows.Close()
			return nil, err
		}
		info, e := os.Lstat(path)
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			_ = rows.Close()
			return nil, e
		}
		if info.Mode().IsRegular() {
			paths = append(paths, path)
		}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return paths, nil
}

func (s Store) lock(ctx context.Context) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(s.Path), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(s.Path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = filelock.Lock(ctx, f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// tryLock acquires the refresh lock only if it is free.
func (s Store) tryLock() (*os.File, bool, error) {
	f, err := os.OpenFile(s.Path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, false, err
	}
	ok, err := filelock.TryLock(f)
	if err != nil || !ok {
		_ = f.Close()
		return nil, false, err
	}
	return f, true, nil
}
func unlock(f *os.File) { _ = filelock.Unlock(f); _ = f.Close() }

func (s Store) open(ctx context.Context) (*sql.DB, error) {
	db, err := sql.Open("sqlite", s.Path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	fail := func(err error) (*sql.DB, error) { _ = db.Close(); return nil, err }
	// WAL with NORMAL synchronization keeps transactions atomic, but may lose
	// recent cache updates on power loss. This cache is disposable; item writes
	// retain their independent fsync and version checks.
	if _, err = db.ExecContext(ctx, `PRAGMA busy_timeout=5000; PRAGMA journal_mode=WAL; PRAGMA synchronous=NORMAL;`); err != nil {
		return fail(err)
	}
	var version int
	if err = db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return fail(err)
	}
	if version != 0 && version != 2 && version != 3 && version != 4 && version != 5 && version != schema {
		return fail(fmt.Errorf("cache schema %d, expected %d", version, schema))
	}
	if version == 0 {
		_, err = db.ExecContext(ctx, `CREATE TABLE items(bucket INTEGER PRIMARY KEY, data BLOB NOT NULL);
CREATE TABLE preview(id INTEGER PRIMARY KEY CHECK(id=1), data BLOB NOT NULL);
CREATE VIRTUAL TABLE search USING fts5(path UNINDEXED, text, tokenize='trigram case_sensitive 1');
CREATE TABLE metadata(generation TEXT NOT NULL, build TEXT NOT NULL, revision TEXT NOT NULL);
INSERT INTO metadata VALUES ('','','');
CREATE TABLE id_directories(path TEXT PRIMARY KEY, identity TEXT NOT NULL);
CREATE TABLE id_items(id TEXT NOT NULL, path TEXT NOT NULL, PRIMARY KEY(id,path));
CREATE TABLE titles(path TEXT PRIMARY KEY, key TEXT NOT NULL);
CREATE INDEX titles_key ON titles(key);
PRAGMA user_version=6;`)
		if err != nil {
			return fail(err)
		}
	} else if version != schema {
		migration := ""
		if version < 4 {
			migration = `CREATE TABLE IF NOT EXISTS id_directories(path TEXT PRIMARY KEY, identity TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS id_items(id TEXT NOT NULL, path TEXT NOT NULL, PRIMARY KEY(id,path));
ALTER TABLE metadata ADD COLUMN revision TEXT NOT NULL DEFAULT '';
`
		}
		if version < 5 {
			migration += `CREATE TABLE IF NOT EXISTS titles(path TEXT PRIMARY KEY, key TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS titles_key ON titles(key);
`
		}
		// Recreating items with bucket keys and clearing build makes the next
		// refresh repopulate bucketed item rows, preview, and title index.
		_, err = db.ExecContext(ctx, migration+`DROP TABLE IF EXISTS items;
CREATE TABLE items(bucket INTEGER PRIMARY KEY, data BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS preview(id INTEGER PRIMARY KEY CHECK(id=1), data BLOB NOT NULL);
DELETE FROM preview;
UPDATE metadata SET build='';
PRAGMA user_version=6;`)
		if err != nil {
			return fail(err)
		}
	}
	return db, nil
}

// Refresh holds the source lock from directory enumeration through commit. A
// second process therefore observes the first process's newly parsed rows.
// covered defines the paths this view can delete (e.g. excluding archives).
// Errors are cache failures: the caller must fall back to authoritative files.
func (s Store) Refresh(ctx context.Context, paths func() ([]string, error), covered func(string) bool, parse func(string) (model.Item, error)) (Snapshot, []string, error) {
	lock, err := s.lock(ctx)
	if err != nil {
		return Snapshot{}, nil, err
	}
	defer unlock(lock)
	// Enumeration failures are source errors, not cache damage.
	files, err := paths()
	if err != nil {
		return Snapshot{}, nil, err
	}
	var warnings []string
	for attempt := 0; attempt < 2; attempt++ {
		db, e := s.open(ctx)
		if e == nil {
			var snapshot Snapshot
			snapshot, e = refresh(ctx, db, files, covered, parse)
			_ = db.Close()
			if e == nil {
				return snapshot, warnings, nil
			}
		}
		err = e
		if ctx.Err() != nil {
			break
		}
		warnings = append(warnings, "rebuilding disposable cache: "+e.Error())
		// Discard rather than reuse a damaged database or its WAL sidecars. The
		// cache is disposable, and kept copies would grow without bound.
		for _, extra := range []string{"", "-wal", "-shm"} {
			if e := os.Remove(s.Path + extra); e != nil && !errors.Is(e, os.ErrNotExist) {
				return Snapshot{}, warnings, e
			}
		}
	}
	return Snapshot{}, warnings, err
}

// Bounded gob batches amortize type metadata without holding the entire encoded
// snapshot in Go and SQLite buffers alongside its decoded items.
const batchSize = 128

type cachedRecord struct {
	Path, Identity string
	Item           model.Item
}

func refresh(ctx context.Context, db *sql.DB, files []string, covered func(string) bool, parse func(string) (model.Item, error)) (Snapshot, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return Snapshot{}, err
	}
	defer tx.Rollback()
	var written, revision string
	if err = tx.QueryRowContext(ctx, `SELECT build,revision FROM metadata`).Scan(&written, &revision); err != nil {
		return Snapshot{}, err
	}
	changed := written != build
	previewDirty := changed
	// Decoded buckets otherwise allocate identical body text repeatedly. The
	// table is refresh-local: items retain strings, never the lookup table.
	bodies := map[string]string{}
	shareBody := func(text string) string {
		if text == "" {
			return ""
		}
		if prior, ok := bodies[text]; ok {
			return prior
		}
		bodies[text] = text
		return text
	}
	shareBodies := func(item *model.Item) {
		item.Description = shareBody(item.Description)
		item.Plan = shareBody(item.Plan)
		item.Notes = shareBody(item.Notes)
		item.Summary = shareBody(item.Summary)
	}
	old := make(map[string]*cachedRecord, len(files))
	if changed {
		if _, err = tx.ExecContext(ctx, `DELETE FROM items; DELETE FROM search; DELETE FROM titles; DELETE FROM preview;`); err != nil {
			return Snapshot{}, err
		}
	} else {
		rows, err := tx.QueryContext(ctx, `SELECT data FROM items`)
		if err != nil {
			return Snapshot{}, err
		}
		workers := min(runtime.GOMAXPROCS(0), 8)
		free := make(chan []byte, workers)
		for range workers {
			free <- nil
		}
		jobs := make(chan []byte, workers)
		var (
			mu       sync.Mutex
			decoded  [][]cachedRecord
			parseErr error
			wg       sync.WaitGroup
		)
		for range workers {
			wg.Go(func() {
				var reader bytes.Reader
				for buf := range jobs {
					var batch []cachedRecord
					reader.Reset(buf)
					err := gob.NewDecoder(&reader).Decode(&batch)
					free <- buf
					mu.Lock()
					if err != nil && parseErr == nil {
						parseErr = err
					} else if err == nil {
						decoded = append(decoded, batch)
					}
					mu.Unlock()
				}
			})
		}
		for rows.Next() {
			if err = ctx.Err(); err != nil {
				break
			}
			mu.Lock()
			failed := parseErr != nil
			mu.Unlock()
			if failed {
				break
			}
			var raw sql.RawBytes
			if err = rows.Scan(&raw); err != nil {
				break
			}
			buf := <-free
			buf = append(buf[:0], raw...)
			jobs <- buf
		}
		close(jobs)
		wg.Wait()
		rowsErr := rows.Err()
		_ = rows.Close()
		if err == nil {
			err = parseErr
		}
		if err == nil {
			err = rowsErr
		}
		if err != nil {
			return Snapshot{}, err
		}
		for _, batch := range decoded {
			for i := range batch {
				shareBodies(&batch[i].Item)
				old[batch[i].Path] = &batch[i]
			}
		}
	}
	var dirty [bucketCount]bool
	anyDirty := false
	markDirty := func(path string) {
		dirty[bucketOf(path)] = true
		anyDirty = true
	}
	previewLimit := min(previewSize, len(files))
	snapshot := Snapshot{Generation: rand.Text(), Revision: revision, Records: make([]Record, 0, len(files))}
	for i, path := range files {
		if err = ctx.Err(); err != nil {
			return Snapshot{}, err
		}
		r, exists := old[path]
		delete(old, path)
		identity, e := FileIdentity(path)
		var item model.Item
		if exists {
			item = r.Item
		}
		if e == nil && (!exists || r.Identity != identity) {
			item, e = parse(path)
			changed = true
			if e == nil {
				after, statErr := FileIdentity(path)
				// Never associate old content with a newer stat identity.
				if statErr != nil || after != identity {
					identity = ""
				}
			}
		}
		if e != nil {
			changed = true
			if exists {
				markDirty(path)
			}
			if i < previewLimit {
				previewDirty = true
			}
			snapshot.Records = append(snapshot.Records, Record{Path: path, Err: e})
			if _, err = tx.ExecContext(ctx, `DELETE FROM search WHERE path=?`, path); err != nil {
				return Snapshot{}, err
			}
			if _, err = tx.ExecContext(ctx, `DELETE FROM titles WHERE path=?`, path); err != nil {
				return Snapshot{}, err
			}
			continue
		}
		if !exists || r.Identity != identity {
			markDirty(path)
			if i < previewLimit {
				previewDirty = true
			}
			// path is UNINDEXED in FTS5. A new record has no search row to remove;
			// scanning all preceding rows for every insert makes cold loads O(N²).
			if exists {
				if _, err = tx.ExecContext(ctx, `DELETE FROM search WHERE path=?`, path); err != nil {
					return Snapshot{}, err
				}
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO search(path,text) VALUES(?,?)`, path, strings.ToLower(query.SearchText(item))); err != nil {
				return Snapshot{}, err
			}
			if _, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO titles(path,key) VALUES(?,?)`, path, model.TitleKey(item.Title)); err != nil {
				return Snapshot{}, err
			}
			shareBodies(&item)
			r = &cachedRecord{Path: path, Identity: identity, Item: item}
		}
		snapshot.Records = append(snapshot.Records, Record{Path: path, Item: &r.Item, Identity: r.Identity})
	}
	var preserved []*cachedRecord
	for path, r := range old {
		// A partial native view must not evict cached archive rows.
		if !covered(path) {
			preserved = append(preserved, r)
			continue
		}
		changed = true
		markDirty(path)
		previewDirty = true
		if _, err = tx.ExecContext(ctx, `DELETE FROM search WHERE path=?`, path); err != nil {
			return Snapshot{}, err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM titles WHERE path=?`, path); err != nil {
			return Snapshot{}, err
		}
	}
	var buf bytes.Buffer
	if anyDirty {
		dirtyBuckets := make(map[int][]cachedRecord)
		for _, rec := range snapshot.Records {
			if rec.Err != nil {
				continue
			}
			b := bucketOf(rec.Path)
			if dirty[b] {
				dirtyBuckets[b] = append(dirtyBuckets[b], cachedRecord{Path: rec.Path, Identity: rec.Identity, Item: *rec.Item})
			}
		}
		for _, r := range preserved {
			b := bucketOf(r.Path)
			if dirty[b] {
				dirtyBuckets[b] = append(dirtyBuckets[b], *r)
			}
		}
		for b, isDirty := range dirty {
			if !isDirty {
				continue
			}
			bucket := dirtyBuckets[b]
			if len(bucket) == 0 {
				if _, err = tx.ExecContext(ctx, `DELETE FROM items WHERE bucket=?`, b); err != nil {
					return Snapshot{}, err
				}
				continue
			}
			buf.Reset()
			if err = gob.NewEncoder(&buf).Encode(bucket); err != nil {
				return Snapshot{}, err
			}
			if _, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO items(bucket,data) VALUES(?,?)`, b, buf.Bytes()); err != nil {
				return Snapshot{}, err
			}
		}
	}
	if previewDirty {
		previewRecords := make([]cachedRecord, 0, previewLimit)
		for _, rec := range snapshot.Records[:previewLimit] {
			if rec.Err == nil {
				previewRecords = append(previewRecords, cachedRecord{Path: rec.Path, Identity: rec.Identity, Item: *rec.Item})
			}
		}
		if len(previewRecords) == 0 {
			if _, err = tx.ExecContext(ctx, `DELETE FROM preview`); err != nil {
				return Snapshot{}, err
			}
		} else {
			buf.Reset()
			if err = gob.NewEncoder(&buf).Encode(previewRecords); err != nil {
				return Snapshot{}, err
			}
			if _, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO preview(id,data) VALUES(1,?)`, buf.Bytes()); err != nil {
				return Snapshot{}, err
			}
		}
	}
	if changed || snapshot.Revision == "" {
		snapshot.Revision = rand.Text()
	}
	if _, err = tx.ExecContext(ctx, `UPDATE metadata SET generation=?,build=?,revision=?`, snapshot.Generation, build, snapshot.Revision); err != nil {
		return Snapshot{}, err
	}
	return snapshot, tx.Commit()
}

// TitlePaths returns the cached paths whose title has key (model.TitleKey).
// Rows can be stale: callers reread each path. indexed is false until a
// refresh by this build has filled the index, including for a missing cache.
func (s Store) TitlePaths(ctx context.Context, key string) (paths []string, indexed bool, err error) {
	if _, err := os.Stat(s.Path); err != nil {
		return nil, false, nil
	}
	db, err := s.open(ctx)
	if err != nil {
		return nil, false, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	var written string
	if err = tx.QueryRowContext(ctx, `SELECT build FROM metadata`).Scan(&written); err != nil || written != build {
		return nil, false, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT path FROM titles WHERE key=? ORDER BY path`, key)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var path string
		if err = rows.Scan(&path); err != nil {
			return nil, false, err
		}
		paths = append(paths, path)
	}
	return paths, true, rows.Err()
}

// IndexTitle records path's title after a write, so the next TitlePaths sees
// it before any refresh. The next refresh replaces the row.
func (s Store) IndexTitle(ctx context.Context, path, title string) error {
	db, err := s.open(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.ExecContext(ctx, `INSERT OR REPLACE INTO titles(path,key) VALUES(?,?)`, path, model.TitleKey(title))
	return err
}

// Initial reads the cached preview without refreshing or changing the search
// generation. Only requested paths with matching current file identities are
// returned. A missing, obsolete or damaged cache simply yields no preview.
func (s Store) Initial(ctx context.Context, files []string) map[string]model.Item {
	result := map[string]model.Item{}
	if _, err := os.Stat(s.Path); err != nil {
		return result
	}
	db, err := sql.Open("sqlite", s.Path)
	if err != nil {
		return result
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return result
	}
	defer tx.Rollback()
	var version int
	if err = tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != schema {
		return result
	}
	var written string
	if err = tx.QueryRowContext(ctx, "SELECT build FROM metadata").Scan(&written); err != nil || written != build {
		return result
	}
	wanted := make(map[string]bool, len(files))
	for _, path := range files {
		wanted[path] = true
	}
	rows, err := tx.QueryContext(ctx, "SELECT data FROM preview WHERE id=1")
	if err != nil {
		return result
	}
	defer rows.Close()
	for rows.Next() {
		var raw sql.RawBytes
		var batch []cachedRecord
		if err = rows.Scan(&raw); err == nil {
			err = gob.NewDecoder(bytes.NewReader(raw)).Decode(&batch)
		}
		if err != nil {
			return nil
		}
		for _, r := range batch {
			if !wanted[r.Path] {
				continue
			}
			identity, err := FileIdentity(r.Path)
			if err == nil && identity == r.Identity {
				result[r.Path] = r.Item
			}
		}
	}
	if rows.Err() != nil {
		return nil
	}
	return result
}

// Search returns candidate paths from precisely this snapshot's generation.
// Short strings and NULs cannot safely use the trigram index; nil means fallback.
func (s Store) Search(ctx context.Context, generation, text string) (map[string]bool, error) {
	text = strings.ToLower(text)
	if utf8.RuneCountInString(text) < 3 || strings.ContainsRune(text, 0) {
		return nil, nil
	}
	db, err := sql.Open("sqlite", s.Path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = db.ExecContext(ctx, `PRAGMA busy_timeout=5000`); err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var current string
	if err = tx.QueryRowContext(ctx, `SELECT generation FROM metadata`).Scan(&current); err != nil {
		return nil, err
	}
	if current != generation {
		return nil, fmt.Errorf("cache snapshot changed")
	}
	rows, err := tx.QueryContext(ctx, `SELECT path FROM search WHERE search MATCH ?`, `"`+strings.ReplaceAll(text, `"`, `""`)+`"`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	matches := map[string]bool{}
	for rows.Next() {
		var path string
		if err = rows.Scan(&path); err != nil {
			return nil, err
		}
		matches[path] = true
	}
	return matches, rows.Err()
}
