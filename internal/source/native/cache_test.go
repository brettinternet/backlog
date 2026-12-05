package native_test

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/cache"
	"github.com/brettinternet/backlog/internal/fixtures"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/query"
	"github.com/brettinternet/backlog/internal/source"
	"github.com/brettinternet/backlog/internal/source/native"
)

func cachedSource(t *testing.T, root string, readFile func(string) ([]byte, error)) *native.Source {
	t.Helper()
	s, err := native.New(native.Options{ID: "tasks", Prefix: "BL", Path: filepath.Join(root, "backlog"), CommonDir: filepath.Join(root, "common"), ProjectID: "cache-test", CacheDir: filepath.Join(root, "cache"), ReadFile: readFile, Statuses: map[string]model.StatusCategory{"todo": model.Todo, "done": model.Done}})
	if err != nil {
		t.Fatal(err)
	}
	return s
}
func cachedLoad(t *testing.T, s *native.Source) source.Delta {
	t.Helper()
	d, err := s.Load(context.Background(), source.Cursor{IncludeArchive: true})
	if err != nil || d.Coverage != source.Complete {
		t.Fatalf("load: %+v %v", d, err)
	}
	// Shared storage must remain aligned after sorting, archive filtering and
	// configuration reinterpretation, without dropping body or raw-field data.
	if len(d.ImmutableItems) != len(d.Items) {
		t.Fatal("missing immutable items")
	}
	for n, item := range d.Items {
		if d.ImmutableItems[n] == nil || !reflect.DeepEqual(*d.ImmutableItems[n], item) {
			t.Fatalf("shared item differs at %d", n)
		}
	}
	return d
}
func cachePath(root string) string {
	return cache.New(filepath.Join(root, "cache"), "cache-test", "tasks", filepath.Join(root, "backlog")).Path
}

// Catches stale startup items, unbounded startup parsing, or a lossy cached
// preview whose version matches but whose body differs from authoritative data.
func TestInitialLoadBoundedAndFresh(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for n := 1; n <= 260; n++ {
		id := fmt.Sprintf("BL-%d", n)
		write(t, filepath.Join(root, "backlog", id+".md"), fixture(t, id))
	}
	var reads atomic.Int64
	s := cachedSource(t, root, func(path string) ([]byte, error) { reads.Add(1); return os.ReadFile(path) })
	initial, err := s.LoadInitial(context.Background())
	if err != nil || initial.Coverage != source.Partial || len(initial.Items) != 256 || reads.Load() != 256 {
		t.Fatalf("cold initial: items=%d reads=%d coverage=%s err=%v", len(initial.Items), reads.Load(), initial.Coverage, err)
	}
	full := cachedLoad(t, s)
	if len(full.Items) != 260 {
		t.Fatalf("full load lost items: %d", len(full.Items))
	}
	reads.Store(0)
	warm, err := s.LoadInitial(context.Background())
	if err != nil || reads.Load() != 0 || !reflect.DeepEqual(warm.Items, initial.Items) {
		t.Fatalf("warm initial: reads=%d equal=%t err=%v", reads.Load(), reflect.DeepEqual(warm.Items, initial.Items), err)
	}
	path := filepath.Join(root, "backlog", "BL-1.md")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Same size and restored mtime must not resurrect the cached title/version.
	write(t, path, bytes.Replace(data, []byte("Imported"), []byte("Modified"), 1))
	if err := os.Chtimes(path, now, now); err != nil {
		t.Fatal(err)
	}
	deleted := filepath.Join(root, "backlog", "BL-10.md")
	if err := os.Remove(deleted); err != nil {
		t.Fatal(err)
	}
	changed, err := s.LoadInitial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range changed.Items {
		if item.Ref.ID == "BL-10" {
			t.Fatal("deleted cached item resurrected")
		}
		if item.Ref.ID == "BL-1" && (item.Title != "Modified" || item.Version == initial.Items[0].Version) {
			t.Fatal("stale initial content/version")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.LoadInitial(ctx); err != context.Canceled {
		t.Fatalf("canceled startup: %v", err)
	}
}

// Catches a full filename-index rebuild after every atomic item replacement.
func TestFilenameIndexSurvivesAtomicReplacement(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "backlog", "BL-1.md")
	write(t, path, fixture(t, "BL-1"))
	s := cachedSource(t, root, nil)
	item, err := s.Read(context.Background(), "BL-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(context.Background(), model.Mutation{Ref: item.Ref, ExpectedVersion: item.Version, Op: model.Set, Field: "title", Value: "Replaced atomically"}); err != nil {
		t.Fatal(err)
	}
	store := cache.New(filepath.Join(root, "cache"), "cache-test", "tasks", filepath.Join(root, "backlog"))
	identified := 0
	paths, err := store.FindPaths(context.Background(), []string{filepath.Dir(path), filepath.Join(root, "backlog", "archive")}, "BL-1", func(name string) (string, bool) {
		identified++
		return strings.TrimSuffix(name, ".md"), strings.HasSuffix(name, ".md")
	})
	if err != nil || !reflect.DeepEqual(paths, []string{path}) || identified != 0 {
		t.Fatalf("lookup after replacement: paths=%v identified=%d err=%v", paths, identified, err)
	}
}

// Catches warm reparsing and lossy serialization of raw fields/body metadata.
func TestCacheWarmAndChanges(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "backlog", "BL-1.md")
	data := fixture(t, "BL-1")
	data = bytes.Replace(data, []byte("custom: retained"), []byte("custom: [retained, 42, true]\r\nextra: {nested: value}"), 1)
	write(t, path, data)
	// Keep the timestamp in one second, then restore it after a same-size edit.
	if err := os.Chtimes(path, now, now); err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int64
	s := cachedSource(t, root, func(path string) ([]byte, error) { reads.Add(1); return os.ReadFile(path) })
	cold := cachedLoad(t, s)
	if reads.Load() != 1 {
		t.Fatalf("cold reads: %d", reads.Load())
	}
	reads.Store(0)
	warm := cachedLoad(t, s)
	if reads.Load() != 0 || !reflect.DeepEqual(cold.Items, warm.Items) {
		t.Fatalf("warm reads=%d; items equal=%t", reads.Load(), reflect.DeepEqual(cold.Items, warm.Items))
	}
	assertFresh := func(wantReads int64) source.Delta {
		t.Helper()
		reads.Store(0)
		got := cachedLoad(t, s)
		direct, err := openSource(t, root, filepath.Join(root, "common")).Load(context.Background(), source.Cursor{IncludeArchive: true})
		if err != nil || !reflect.DeepEqual(got.Items, direct.Items) || reads.Load() != wantReads {
			t.Fatalf("fresh reads=%d want=%d equal=%t err=%v", reads.Load(), wantReads, reflect.DeepEqual(got.Items, direct.Items), err)
		}
		return got
	}
	write(t, path, bytes.Replace(data, []byte("Imported"), []byte("Modified"), 1))
	if err := os.Chtimes(path, now, now); err != nil {
		t.Fatal(err)
	}
	if got := assertFresh(1); got.Items[0].Title != "Modified" {
		t.Fatal("same-size edit missed")
	}
	added := filepath.Join(root, "backlog", "BL-2.md")
	write(t, added, fixture(t, "BL-2"))
	assertFresh(1)
	archive := filepath.Join(root, "backlog", "archive", "BL-2.md")
	if err := os.MkdirAll(filepath.Dir(archive), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(added, archive); err != nil {
		t.Fatal(err)
	}
	assertFresh(1)
	reads.Store(0)
	active, err := s.Load(context.Background(), source.Cursor{})
	if err != nil || len(active.Items) != 1 || reads.Load() != 0 {
		t.Fatalf("active view: %+v reads=%d err=%v", active, reads.Load(), err)
	}
	// Switching views must share rows and the refresh lock, not parse twice.
	assertFresh(0)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got := assertFresh(0); len(got.Items) != 1 || got.Items[0].Ref.ID != "BL-2" {
		t.Fatal("deletion missed")
	}
	// A failed parse must evict the item from the batch snapshot, and repair
	// must be visible on the next load rather than reusing its previous value.
	write(t, archive, []byte("invalid item"))
	partial, err := s.Load(context.Background(), source.Cursor{IncludeArchive: true})
	if err != nil || partial.Coverage != source.Partial || len(partial.Items) != 0 {
		t.Fatalf("invalid cached item: %+v err=%v", partial, err)
	}
	write(t, archive, fixture(t, "BL-2"))
	assertFresh(1)
	assertFresh(0)
	// Cross cache-batch boundaries: a partial view must preserve archived rows,
	// and changing/deleting entries must not leave stale batches or lose a tail.
	for n := 3; n <= 132; n++ {
		id := fmt.Sprintf("BL-%d", n)
		write(t, filepath.Join(root, "backlog", id+".md"), fixture(t, id))
	}
	assertFresh(130)
	assertFresh(0)
	if _, err := s.Load(context.Background(), source.Cursor{}); err != nil {
		t.Fatal(err)
	}
	assertFresh(0)
	write(t, filepath.Join(root, "backlog", "BL-130.md"), bytes.Replace(fixture(t, "BL-130"), []byte("Imported"), []byte("Modified"), 1))
	if err := os.Remove(filepath.Join(root, "backlog", "BL-132.md")); err != nil {
		t.Fatal(err)
	}
	assertFresh(1)
	assertFresh(0)
	// A warm item must be interpreted against current configuration, not the
	// category that was in effect when it was cached.
	changed, err := native.New(native.Options{ID: "tasks", Prefix: "BL", Path: filepath.Join(root, "backlog"), CommonDir: filepath.Join(root, "common"), ProjectID: "cache-test", CacheDir: filepath.Join(root, "cache"), Statuses: map[string]model.StatusCategory{"todo": model.Active}})
	if err != nil {
		t.Fatal(err)
	}
	if got := cachedLoad(t, changed); got.Items[0].Category != model.Active {
		t.Fatal("cached stale category")
	}
	if !reflect.DeepEqual(*cold.ImmutableItems[0], cold.Items[0]) {
		t.Fatal("refresh mutated a previously published immutable item")
	}
}

// Catches concurrent processes both reparsing the same changed file or leaking
// SQLite busy errors instead of joining the source refresh lock.
func TestCacheSingleFlight(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "backlog", "BL-1.md")
	write(t, path, fixture(t, "BL-1"))
	cachedLoad(t, cachedSource(t, root, nil))
	write(t, path, bytes.Replace(fixture(t, "BL-1"), []byte("Imported"), []byte("Modified"), 1))
	type child struct {
		cmd    *exec.Cmd
		gate   *os.File
		output bytes.Buffer
	}
	children := make([]*child, 2)
	for i := range children {
		input, gate, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		c := &child{cmd: exec.Command(os.Args[0], "-test.run=^TestCacheRefreshProcess$"), gate: gate}
		c.cmd.Env = append(os.Environ(), "BL_CACHE_TEST_ROOT="+root)
		c.cmd.Stdin = input
		c.cmd.Stdout = &c.output
		c.cmd.Stderr = &c.output
		if err = c.cmd.Start(); err != nil {
			t.Fatal(err)
		}
		_ = input.Close()
		children[i] = c
	}
	for _, c := range children {
		_, err := c.gate.Write([]byte("x"))
		_ = c.gate.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range children {
		if err := c.cmd.Wait(); err != nil {
			t.Fatalf("child: %v\n%s", err, c.output.String())
		}
	}
	parsed := read(t, filepath.Join(root, "parses"))
	if strings.Count(string(parsed), "BL-1.md\n") != 1 {
		t.Fatalf("expected one parse across both processes: %q", parsed)
	}
}
func TestCacheRefreshProcess(t *testing.T) {
	root := os.Getenv("BL_CACHE_TEST_ROOT")
	if root == "" {
		return
	}
	if _, err := io.ReadFull(os.Stdin, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	s := cachedSource(t, root, func(path string) ([]byte, error) {
		log, err := os.OpenFile(filepath.Join(root, "parses"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			return nil, err
		}
		_, err = fmt.Fprintln(log, filepath.Base(path))
		_ = log.Close()
		if err != nil {
			return nil, err
		}
		return os.ReadFile(path)
	})
	d := cachedLoad(t, s)
	if len(d.Findings) != 0 || len(d.Items) != 1 || d.Items[0].Title != "Modified" {
		t.Fatalf("child result: %+v", d)
	}
}

// Catches cache damage preventing otherwise valid source files from loading.
func TestCacheRecovery(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	write(t, filepath.Join(root, "backlog", "BL-1.md"), fixture(t, "BL-1"))
	s := cachedSource(t, root, nil)
	original := cachedLoad(t, s)
	for _, kind := range []string{"corrupt", "schema"} {
		if kind == "corrupt" {
			write(t, cachePath(root), []byte("not a SQLite database"))
		} else {
			db, err := sql.Open("sqlite", cachePath(root))
			if err != nil {
				t.Fatal(err)
			}
			_, err = db.Exec(`PRAGMA user_version=999`)
			_ = db.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
		got := cachedLoad(t, s)
		if !reflect.DeepEqual(original.Items, got.Items) || len(got.Findings) != 1 || got.Findings[0].Code != "cache-rebuilt" {
			t.Fatalf("%s recovery: %+v", kind, got)
		}
	}
	// Rows written by another binary may reflect an older parser and must be
	// reparsed silently, even though their stat identities still match.
	db, err := sql.Open("sqlite", cachePath(root))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`UPDATE metadata SET build='older-binary'`)
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int64
	counted := cachedSource(t, root, func(path string) ([]byte, error) { reads.Add(1); return os.ReadFile(path) })
	if got := cachedLoad(t, counted); reads.Load() != 1 || len(got.Findings) != 0 {
		t.Fatalf("other binary rows reused: reads=%d %+v", reads.Load(), got)
	}
	if cachedLoad(t, counted); reads.Load() != 1 {
		t.Fatalf("same binary rows not reused: reads=%d", reads.Load())
	}
	// A cache location that cannot be opened must also leave source loading usable.
	blocked := filepath.Join(root, "blocked")
	write(t, blocked, []byte("file"))
	fallback, err := native.New(native.Options{ID: "tasks", Prefix: "BL", Path: filepath.Join(root, "backlog"), CommonDir: filepath.Join(root, "common"), ProjectID: "cache-test", CacheDir: blocked, Statuses: map[string]model.StatusCategory{"todo": model.Todo}})
	if err != nil {
		t.Fatal(err)
	}
	got := cachedLoad(t, fallback)
	if !reflect.DeepEqual(original.Items, got.Items) || len(got.Findings) != 1 || got.Findings[0].Code != "cache-unavailable" {
		t.Fatalf("fallback: %+v", got)
	}
}

// Catches FTS token/phrase semantics silently changing literal substring search,
// including Unicode folding, punctuation, negation, and body section boundaries.
func TestCacheTextParity(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	data := fixture(t, "BL-1")
	data = append(data, []byte("\r\n## Description\r\n\r\nHello WORLD: café 日本語 a*b \"quotes\"\r\n\r\n## Plan\r\n\r\nStraße İSTANBUL\r\n\r\n## Acceptance criteria\r\n\r\n- [ ] Criterion phrase\r\n")...)
	write(t, filepath.Join(root, "backlog", "BL-1.md"), data)
	write(t, filepath.Join(root, "backlog", "BL-2.md"), fixture(t, "BL-2"))
	s := cachedSource(t, root, nil)
	d := cachedLoad(t, s)
	indexed := 0
	for _, text := range []string{"port", "WORLD:", "world: café", "日本語", "a*b", `"quotes"`, "İSTANBUL", "Straße", "criterion phrase", "missing", "ed\nHello", "a", "日本"} {
		matches, err := d.TextSearch(context.Background(), text)
		if err != nil {
			t.Fatalf("search %q: %v", text, err)
		}
		if matches != nil {
			indexed++
		}
		for _, negated := range []bool{false, true} {
			q := query.Query{Terms: []query.Term{{Field: "text", Negated: negated, Values: []query.Value{{Text: text}}}}}
			plain := query.Snapshot{Items: d.Items}
			accelerated := plain
			if matches != nil {
				accelerated.TextMatches = map[string]map[model.Ref]bool{text: matches}
			}
			for _, item := range d.Items {
				if q.Match(item, plain, nil) != q.Match(item, accelerated, nil) {
					t.Fatalf("FTS mismatch for %q negated=%t id=%s candidates=%v", text, negated, item.Ref.ID, matches)
				}
			}
		}
	}
	if indexed < 10 {
		t.Fatalf("index was bypassed: %d indexed searches", indexed)
	}
	cachedLoad(t, s)
	if _, err := d.TextSearch(context.Background(), "world"); err == nil {
		t.Fatal("stale generation accepted")
	}
}

// Catches a regression back to full-table DELETE FROM items / full re-encoding
// when a single native item file is modified, added, or deleted.
func TestCacheIncrementalBucketRewrite(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for n := 1; n <= 200; n++ {
		id := fmt.Sprintf("BL-%d", n)
		write(t, filepath.Join(root, "backlog", id+".md"), fixture(t, id))
	}
	archivePath := filepath.Join(root, "backlog", "archive", "BL-999.md")
	write(t, archivePath, fixture(t, "BL-999"))
	var reads atomic.Int64
	s := cachedSource(t, root, func(path string) ([]byte, error) { reads.Add(1); return os.ReadFile(path) })
	cachedLoad(t, s)

	db, err := sql.Open("sqlite", cachePath(root))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var totalBuckets int
	if err := db.QueryRow(`SELECT COUNT(*) FROM items`).Scan(&totalBuckets); err != nil {
		t.Fatal(err)
	}
	if totalBuckets < 10 {
		t.Fatalf("expected items spread across buckets, got %d", totalBuckets)
	}
	if _, err := db.Exec(`CREATE TABLE _audit(op TEXT, bucket INTEGER);
CREATE TRIGGER _audit_ins AFTER INSERT ON items BEGIN INSERT INTO _audit VALUES('insert', NEW.bucket); END;
CREATE TRIGGER _audit_upd AFTER UPDATE ON items BEGIN INSERT INTO _audit VALUES('update', NEW.bucket); END;
CREATE TRIGGER _audit_del AFTER DELETE ON items BEGIN INSERT INTO _audit VALUES('delete', OLD.bucket); END;`); err != nil {
		t.Fatal(err)
	}
	resetAudit := func() {
		t.Helper()
		if _, err := db.Exec(`DELETE FROM _audit`); err != nil {
			t.Fatal(err)
		}
	}
	assertSingleBucket := func(label string) int {
		t.Helper()
		var distinct, ops, bucket int
		if err := db.QueryRow(`SELECT COUNT(DISTINCT bucket), COUNT(*), COALESCE(MIN(bucket), -1) FROM _audit`).Scan(&distinct, &ops, &bucket); err != nil {
			t.Fatal(err)
		}
		if distinct != 1 || ops > 2 {
			t.Fatalf("%s: expected 1 bucket touched (<=2 ops), got distinct=%d ops=%d", label, distinct, ops)
		}
		return bucket
	}

	// Modify 1 file.
	resetAudit()
	reads.Store(0)
	target := filepath.Join(root, "backlog", "BL-200.md")
	write(t, target, bytes.Replace(fixture(t, "BL-200"), []byte("Imported"), []byte("Updated"), 1))
	got := cachedLoad(t, s)
	if reads.Load() != 1 {
		t.Fatalf("modify: reads=%d want 1", reads.Load())
	}
	assertSingleBucket("modify")
	found := false
	for _, item := range got.Items {
		if item.Ref.ID == "BL-200" && item.Title == "Updated" {
			found = true
		}
	}
	if !found {
		t.Fatal("modified item missing or stale")
	}

	// Add 1 file.
	resetAudit()
	reads.Store(0)
	added := filepath.Join(root, "backlog", "BL-201.md")
	write(t, added, fixture(t, "BL-201"))
	got = cachedLoad(t, s)
	if reads.Load() != 1 || len(got.Items) != 202 {
		t.Fatalf("add: reads=%d items=%d", reads.Load(), len(got.Items))
	}
	assertSingleBucket("add")

	// Delete 1 file.
	resetAudit()
	reads.Store(0)
	if err := os.Remove(added); err != nil {
		t.Fatal(err)
	}
	got = cachedLoad(t, s)
	if reads.Load() != 0 || len(got.Items) != 201 {
		t.Fatalf("delete: reads=%d items=%d", reads.Load(), len(got.Items))
	}
	assertSingleBucket("delete")

	// Partial view (IncludeArchive: false) modifying an active item must
	// preserve archived rows without reparsing them on the next full load.
	resetAudit()
	reads.Store(0)
	write(t, target, bytes.Replace(fixture(t, "BL-200"), []byte("Imported"), []byte("PartialUpdate"), 1))
	if _, err := s.Load(context.Background(), source.Cursor{IncludeArchive: false}); err != nil {
		t.Fatal(err)
	}
	assertSingleBucket("partial-modify")
	reads.Store(0)
	got = cachedLoad(t, s)
	if reads.Load() != 0 || len(got.Items) != 201 {
		t.Fatalf("archive lost across partial dirty refresh: reads=%d items=%d", reads.Load(), len(got.Items))
	}

	// Deleting the only item in a cache removes its bucket row cleanly.
	soloRoot := t.TempDir()
	soloPath := filepath.Join(soloRoot, "backlog", "BL-1.md")
	write(t, soloPath, fixture(t, "BL-1"))
	solo := cachedSource(t, soloRoot, nil)
	cachedLoad(t, solo)
	if err := os.Remove(soloPath); err != nil {
		t.Fatal(err)
	}
	if d := cachedLoad(t, solo); len(d.Items) != 0 {
		t.Fatalf("expected 0 items after deleting last file, got %d", len(d.Items))
	}
	soloDB, err := sql.Open("sqlite", cachePath(soloRoot))
	if err != nil {
		t.Fatal(err)
	}
	defer soloDB.Close()
	var remaining int
	if err := soloDB.QueryRow(`SELECT COUNT(*) FROM items`).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("expected 0 item buckets after deleting last file, got %d", remaining)
	}
}

// Catches broken automatic migration from schema v5 caches without manual cleanup.
func TestCacheSchemaV5Migration(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for n := 1; n <= 5; n++ {
		id := fmt.Sprintf("BL-%d", n)
		write(t, filepath.Join(root, "backlog", id+".md"), fixture(t, id))
	}
	cp := cachePath(root)
	if err := os.MkdirAll(filepath.Dir(cp), 0700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", cp)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE items(path TEXT PRIMARY KEY, identity TEXT NOT NULL, data BLOB NOT NULL);
CREATE VIRTUAL TABLE search USING fts5(path UNINDEXED, text, tokenize='trigram case_sensitive 1');
CREATE TABLE metadata(generation TEXT NOT NULL, build TEXT NOT NULL, revision TEXT NOT NULL);
INSERT INTO metadata VALUES ('old-gen','old-build','old-rev');
INSERT INTO items VALUES ('0','',X'deadbeef');
CREATE TABLE id_directories(path TEXT PRIMARY KEY, identity TEXT NOT NULL);
CREATE TABLE id_items(id TEXT NOT NULL, path TEXT NOT NULL, PRIMARY KEY(id,path));
CREATE TABLE titles(path TEXT PRIMARY KEY, key TEXT NOT NULL);
CREATE INDEX titles_key ON titles(key);
PRAGMA user_version=5;`)
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int64
	s := cachedSource(t, root, func(path string) ([]byte, error) { reads.Add(1); return os.ReadFile(path) })
	// LoadInitial on a v5 cache must not fail on missing preview table.
	initial, err := s.LoadInitial(context.Background())
	if err != nil || len(initial.Items) != 5 {
		t.Fatalf("initial on v5 cache: items=%d err=%v", len(initial.Items), err)
	}
	reads.Store(0)
	got := cachedLoad(t, s)
	if len(got.Findings) != 0 || len(got.Items) != 5 || reads.Load() != 5 {
		t.Fatalf("v5 migration load: items=%d reads=%d findings=%+v", len(got.Items), reads.Load(), got.Findings)
	}
	db, err = sql.Open("sqlite", cp)
	if err != nil {
		t.Fatal(err)
	}
	var version int
	err = db.QueryRow(`PRAGMA user_version`).Scan(&version)
	_ = db.Close()
	if err != nil || version != 6 {
		t.Fatalf("expected user_version=6 after migration, got %d err=%v", version, err)
	}
	reads.Store(0)
	warmInitial, err := s.LoadInitial(context.Background())
	if err != nil || reads.Load() != 0 || len(warmInitial.Items) != 5 {
		t.Fatalf("warm initial after v5 migration: items=%d reads=%d err=%v", len(warmInitial.Items), reads.Load(), err)
	}
}

func BenchmarkCacheSingleFileEdit(b *testing.B) {
	root := filepath.Join(b.TempDir(), "fixture")
	if err := fixtures.Generate(root, 10000, 1); err != nil {
		b.Fatal(err)
	}
	s, err := native.New(native.Options{
		ID:        "tasks",
		Prefix:    "BL",
		Path:      filepath.Join(root, "backlog"),
		CommonDir: filepath.Join(root, ".git"),
		ProjectID: root,
		CacheDir:  filepath.Join(root, "cache"),
		Statuses: map[string]model.StatusCategory{
			"backlog":     model.Backlog,
			"todo":        model.Todo,
			"in-progress": model.Active,
			"active":      model.Active,
			"done":        model.Done,
			"canceled":    model.Canceled,
		},
	})
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	d, err := s.Load(ctx, source.Cursor{IncludeArchive: true})
	if err != nil {
		b.Fatal(err)
	}
	if len(d.Findings) != 0 {
		b.Fatalf("cold load findings (%d): %+v", len(d.Findings), d.Findings[:min(3, len(d.Findings))])
	}
	b.Run("unchanged", func(b *testing.B) {
		samples := make([]time.Duration, 0, b.N)
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			start := time.Now()
			d, err := s.Load(ctx, source.Cursor{IncludeArchive: true})
			if err != nil {
				b.Fatal(err)
			}
			if len(d.Findings) != 0 {
				b.Fatalf("unchanged findings (%d): %+v", len(d.Findings), d.Findings[:min(3, len(d.Findings))])
			}
			samples = append(samples, time.Since(start))
		}
		b.StopTimer()
		reportBenchP95(b, samples)
	})
	target := filepath.Join(root, "backlog", "BL-5000.md")
	original, err := os.ReadFile(target)
	if err != nil {
		b.Fatal(err)
	}
	b.Run("single-edit", func(b *testing.B) {
		samples := make([]time.Duration, 0, b.N)
		b.ReportAllocs()
		b.ResetTimer()
		for i := range b.N {
			b.StopTimer()
			updated := append(append([]byte(nil), original...), fmt.Sprintf("\n<!-- edit %d -->\n", i)...)
			if err := os.WriteFile(target, updated, 0644); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
			start := time.Now()
			d, err := s.Load(ctx, source.Cursor{IncludeArchive: true})
			if err != nil {
				b.Fatal(err)
			}
			if len(d.Findings) != 0 {
				b.Fatalf("single-edit findings (%d): %+v", len(d.Findings), d.Findings[:min(3, len(d.Findings))])
			}
			samples = append(samples, time.Since(start))
		}
		b.StopTimer()
		reportBenchP95(b, samples)
	})
}

func reportBenchP95(b *testing.B, samples []time.Duration) {
	b.Helper()
	if len(samples) == 0 {
		return
	}
	sorted := append([]time.Duration(nil), samples...)
	for i := 1; i < len(sorted); i++ {
		for j := i; j > 0 && sorted[j] < sorted[j-1]; j-- {
			sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
		}
	}
	idx := (95*len(sorted)+99)/100 - 1
	idx = max(0, min(idx, len(sorted)-1))
	b.ReportMetric(float64(sorted[idx])/float64(time.Millisecond), "p95-ms")
}
