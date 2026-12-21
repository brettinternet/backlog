// Package native reads and writes native v1 item files.
package native

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/brettinternet/backlog/internal/atomicfile"
	"github.com/brettinternet/backlog/internal/autocommit"
	"github.com/brettinternet/backlog/internal/cache"
	"github.com/brettinternet/backlog/internal/format"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/source"
)

var idPattern = regexp.MustCompile(`^[A-Z][A-Z0-9]*-[0-9]+(\.[0-9]+)*$`)
var prefixPattern = regexp.MustCompile(`^[A-Z][A-Z0-9]*$`)
var sourcePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*$`)

// maxItemFileBytes bounds native item file reads to prevent memory exhaustion
// on untrusted repositories.
const maxItemFileBytes = 4 << 20

type Options struct {
	ID, Path, Prefix  string
	AutoCommit        bool
	AutoCommitBlocked string
	ControlRoot       string
	// CommonDir is Discovery.CommonDir; Path must already use the control root.
	CommonDir, ProjectID string
	Statuses             map[string]model.StatusCategory
	Now                  func() time.Time
	CacheDir             string                       // empty disables the disposable cache
	ReadFile             func(string) ([]byte, error) // optional item-read instrumentation
}
type Source struct {
	options  Options
	state    string
	loadMu   sync.Mutex
	loaded   map[string]loadedItem
	watching atomic.Bool
}

var _ source.Source = (*Source)(nil)

func New(o Options) (*Source, error) {
	if !sourcePattern.MatchString(o.ID) || !prefixPattern.MatchString(o.Prefix) || !filepath.IsAbs(o.Path) {
		return nil, source.Refuse("invalid-source", "absolute path, safe source ID, and uppercase prefix required")
	}
	state := filepath.Join(o.CommonDir, "backlog")
	if o.CommonDir == "" {
		if o.ProjectID == "" {
			return nil, source.Refuse("invalid-source", "project identity required outside Git")
		}
		paths, err := project.UserPaths()
		if err != nil {
			return nil, err
		}
		state = filepath.Join(paths.StateDir, "projects", fmt.Sprintf("%x", sha256.Sum256([]byte(o.ProjectID))))
	}
	if o.ReadFile == nil {
		o.ReadFile = readItemFile
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	statuses := make(map[string]model.StatusCategory, len(o.Statuses))
	for k, v := range o.Statuses {
		statuses[k] = v
	}
	o.Statuses = statuses
	return &Source{options: o, state: state}, nil
}
func (s *Source) Info() source.Info {
	caps := model.Capabilities{}
	for _, op := range []model.Operation{model.Batch, model.Create, model.Archive, model.Unarchive, model.Set, model.Add, model.Remove, model.Unset, model.ReplaceSection, model.AppendNote, model.AppendComment, model.CheckCriterion, model.UncheckCriterion, model.AddCriterion, model.RemoveCriterion, model.SetCriterion, model.Restore} {
		caps[op] = true
	}
	return source.Info{ID: s.options.ID, Kind: "native", Display: s.options.Path, Capabilities: caps}
}

func canonicalSegment(p string) string {
	if n, err := strconv.ParseUint(p, 10, 64); err == nil {
		return strconv.FormatUint(n, 10)
	}
	if n, ok := new(big.Int).SetString(p, 10); ok {
		return n.String()
	}
	return p
}

func canonical(id string) string {
	prefix, number, ok := strings.Cut(id, "-")
	if !ok {
		return id
	}
	if !strings.ContainsRune(number, '.') {
		return prefix + "-" + canonicalSegment(number)
	}
	parts := strings.Split(number, ".")
	for i, p := range parts {
		parts[i] = canonicalSegment(p)
	}
	return prefix + "-" + strings.Join(parts, ".")
}

func readItemFile(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxItemFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxItemFileBytes {
		return nil, source.Refuse("too-large", fmt.Sprintf("item exceeds %d bytes", maxItemFileBytes))
	}
	return data, nil
}

// Only native ID filenames are items. Hidden files, symlinks and directories
// are not followed. A missing source directory is an empty source.
func itemPaths(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, entry := range entries {
		if entry.Type().IsRegular() && strings.HasSuffix(entry.Name(), ".md") && idPattern.MatchString(strings.TrimSuffix(entry.Name(), ".md")) {
			paths = append(paths, filepath.Join(dir, entry.Name()))
		}
	}
	return paths, nil
}
func (s *Source) paths(archive bool) ([]string, error) {
	paths, err := itemPaths(s.options.Path)
	if err != nil || !archive {
		return paths, err
	}
	dir := filepath.Join(s.options.Path, "archive")
	if info, e := os.Lstat(dir); e == nil && !info.IsDir() {
		return nil, source.Refuse("invalid-path", "archive is not a directory")
	}
	archived, err := itemPaths(dir)
	return append(paths, archived...), err
}
func (s *Source) document(path string) (*format.Document, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, source.Refuse("invalid-path", "item is not a regular file")
	}
	if info.Size() > maxItemFileBytes {
		return nil, source.Refuse("too-large", fmt.Sprintf("item exceeds %d bytes", maxItemFileBytes))
	}
	data, err := s.options.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) > maxItemFileBytes {
		return nil, source.Refuse("too-large", fmt.Sprintf("item exceeds %d bytes", maxItemFileBytes))
	}
	doc, err := format.Parse(data)
	if err != nil {
		return nil, err
	}
	if filepath.Base(path) != doc.ID()+".md" {
		return nil, source.Refuse("filename-mismatch", "filename does not match id")
	}
	if len(s.options.Statuses) > 0 {
		if _, ok := s.options.Statuses[doc.Status()]; !ok {
			return nil, source.Refuse("unknown-status", doc.Status())
		}
	}
	return doc, nil
}
func (s *Source) item(doc *format.Document) model.Item {
	item := doc.Item()
	item.Ref.Source = s.options.ID
	item.Category = s.options.Statuses[item.Status]
	return item
}

// loadFinding classifies a per-file Load failure with a stable code.
func loadFinding(path string, err error) source.Finding {
	var refusal *source.Error
	var pathErr *fs.PathError
	f := source.Finding{Code: format.ErrorCode(err), Severity: "error", Path: path, Line: 1, Message: err.Error()}
	switch {
	case errors.As(err, &refusal):
		f.Code = refusal.Reason
	case errors.As(err, &pathErr):
		f.Code = "unreadable"
	default:
		f.Line = format.ErrorLine(err)
	}
	return f
}
func (s *Source) Load(ctx context.Context, cursor source.Cursor) (source.Delta, error) {
	s.loadMu.Lock()
	defer s.loadMu.Unlock()
	// A live source already owns validated records. Re-stat those on refresh;
	// rebuilding the disposable disk cache is only useful to a future process.
	if s.options.CacheDir == "" || s.watching.Load() && s.loaded != nil {
		return s.load(ctx, cursor)
	}
	store := cache.New(s.options.CacheDir, s.options.ProjectID, s.options.ID, s.options.Path)
	snapshot, warnings, err := store.Refresh(ctx, func() ([]string, error) { return s.paths(cursor.IncludeArchive) }, func(path string) bool { return cursor.IncludeArchive || filepath.Dir(path) == s.options.Path }, func(path string) (model.Item, error) {
		doc, e := s.document(path)
		if e != nil {
			return model.Item{}, e
		}
		return s.item(doc), nil
	})
	if err != nil {
		result, e := s.load(ctx, cursor)
		result.Findings = append(result.Findings, source.Finding{Code: "cache-unavailable", Severity: "warning", Message: err.Error()})
		return result, e
	}
	result := source.Delta{Archived: map[model.Ref]bool{}, Coverage: source.Complete, Cursor: source.Cursor{Value: snapshot.Revision, IncludeArchive: cursor.IncludeArchive}, Items: make([]model.Item, 0, len(snapshot.Records))}
	byPath := map[string]model.Ref{}
	nextLoaded := make(map[string]loadedItem, len(snapshot.Records))
	for _, record := range snapshot.Records {
		e := record.Err
		if e == nil && len(s.options.Statuses) > 0 {
			if _, ok := s.options.Statuses[record.Item.Status]; !ok {
				e = source.Refuse("unknown-status", record.Item.Status)
			}
		}
		if e != nil {
			result.Findings = append(result.Findings, loadFinding(record.Path, e))
			result.Coverage = source.Partial
			continue
		}
		item := *record.Item
		item.Category = s.options.Statuses[item.Status]
		record.Item.Category = item.Category
		result.Items = append(result.Items, item)
		result.Archived[item.Ref] = filepath.Dir(record.Path) != s.options.Path
		byPath[record.Path] = item.Ref
		if record.Identity != "" {
			nextLoaded[record.Path] = loadedItem{record.Identity, record.Item}
		}
	}
	s.loaded = nextLoaded
	for _, warning := range warnings {
		result.Findings = append(result.Findings, source.Finding{Code: "cache-rebuilt", Severity: "warning", Message: warning})
	}
	sort.Slice(result.Items, func(i, j int) bool { return result.Items[i].Ref.ID < result.Items[j].Ref.ID })
	sort.Slice(result.Findings, func(i, j int) bool { return result.Findings[i].Path < result.Findings[j].Path })
	// Retain only the generation in the search closure, not the full cache
	// snapshot and its duplicate item records for the lifetime of the delta.
	s.shareItems(&result)
	generation := snapshot.Generation
	result.TextSearch = func(ctx context.Context, text string) (map[model.Ref]bool, error) {
		paths, e := store.Search(ctx, generation, text)
		if e != nil || paths == nil {
			return nil, e
		}
		matches := map[model.Ref]bool{}
		for path := range paths {
			if ref, ok := byPath[path]; ok {
				matches[ref] = true
			}
		}
		return matches, nil
	}
	return result, nil
}

type loadedItem struct {
	identity string
	item     *model.Item
}

func (s *Source) load(ctx context.Context, cursor source.Cursor) (source.Delta, error) {
	nextLoaded := map[string]loadedItem{}
	result := source.Delta{Archived: map[model.Ref]bool{}, Coverage: source.Complete, Cursor: source.Cursor{IncludeArchive: cursor.IncludeArchive}}
	paths, err := s.paths(cursor.IncludeArchive)
	if err != nil {
		result.Coverage = source.Unknown
		return result, err
	}
	result.Items = make([]model.Item, 0, len(paths))
	nextLoaded = make(map[string]loadedItem, len(paths))
	var mu sync.Mutex
	jobs := make(chan string)
	var wg sync.WaitGroup
	for i := 0; i < min(runtime.GOMAXPROCS(0), len(paths)); i++ {
		wg.Go(func() {
			for path := range jobs {
				if ctx.Err() != nil {
					continue
				}
				identity, e := cache.FileIdentity(path)
				var item model.Item
				var retained *model.Item
				if e == nil {
					old, ok := s.loaded[path]
					if ok && identity == old.identity {
						item = *old.item
						retained = old.item
					} else {
						var doc *format.Document
						doc, e = s.document(path)
						if e == nil {
							item = s.item(doc)
							if after, err := cache.FileIdentity(path); err != nil || after != identity {
								identity = "" // Never reuse content under a newer identity.
							}
						}
					}
				}
				mu.Lock()
				if e != nil {
					result.Findings = append(result.Findings, loadFinding(path, e))
					result.Coverage = source.Partial
				} else {
					result.Items = append(result.Items, item)
					result.Archived[item.Ref] = filepath.Dir(path) != s.options.Path
					if retained == nil {
						retained = &item
					}
					nextLoaded[path] = loadedItem{identity, retained}
				}
				mu.Unlock()
			}
		})
	}
	for _, path := range paths {
		select {
		case jobs <- path:
		case <-ctx.Done():
		}
	}
	close(jobs)
	wg.Wait()
	if err := ctx.Err(); err != nil {
		result.Coverage = source.Partial
		return result, err
	}
	s.loaded = nextLoaded
	sort.Slice(result.Items, func(i, j int) bool { return result.Items[i].Ref.ID < result.Items[j].Ref.ID })
	sort.Slice(result.Findings, func(i, j int) bool { return result.Findings[i].Path < result.Findings[j].Path })
	s.shareItems(&result)
	return result, nil
}

// Each shared item has independent storage: pointing into the full delta slice
// would retain an entire old backlog array for every subsequently edited item.
func (s *Source) shareItems(delta *source.Delta) {
	delta.ImmutableItems = make([]*model.Item, len(delta.Items))
	for n, item := range delta.Items {
		dir := s.options.Path
		if delta.Archived[item.Ref] {
			dir = filepath.Join(dir, "archive")
		}
		delta.ImmutableItems[n] = s.loaded[filepath.Join(dir, item.Ref.ID+".md")].item
	}
}

func (s *Source) locate(ctx context.Context, id string) (string, error) {
	if !idPattern.MatchString(id) {
		return "", source.Refuse("invalid-id", id)
	}
	want := canonical(id)
	find := func(paths []string) (string, error) {
		found := ""
		for _, path := range paths {
			if canonical(strings.TrimSuffix(filepath.Base(path), ".md")) == want {
				if found != "" {
					return "", source.Refuse("duplicate-id", id)
				}
				found = path
			}
		}
		if found == "" {
			return "", source.Refuse("not-found", id)
		}
		return found, nil
	}
	if s.options.CacheDir != "" {
		archive := filepath.Join(s.options.Path, "archive")
		if info, err := os.Lstat(archive); err == nil && !info.IsDir() {
			return "", source.Refuse("invalid-path", "archive is not a directory")
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		store := cache.New(s.options.CacheDir, s.options.ProjectID, s.options.ID, s.options.Path)
		paths, err := store.FindPaths(ctx, []string{s.options.Path, archive}, canonical(id), func(name string) (string, bool) {
			if !strings.HasSuffix(name, ".md") {
				return "", false
			}
			fileID := strings.TrimSuffix(name, ".md")
			if !idPattern.MatchString(fileID) {
				return "", false
			}
			return canonical(fileID), true
		})
		// Trust the index only for one hit that still exists. A miss, duplicate, or
		// vanished path rechecks the directories, so a stale index (identity
		// unchanged on a coarse-timestamp filesystem) never decides the outcome.
		if err == nil {
			if path, e := find(paths); e == nil {
				if _, e = os.Stat(path); e == nil {
					return path, nil
				}
			}
		}
	}
	paths, err := s.paths(true)
	if err != nil {
		return "", err
	}
	return find(paths)
}

// ItemFile is the active or archived file that stores id.
func (s *Source) ItemFile(ctx context.Context, id string) (string, error) { return s.locate(ctx, id) }
func (s *Source) Read(ctx context.Context, id string) (model.Item, error) {
	item, _, err := s.ReadState(ctx, id)
	return item, err
}

// ReadState includes location without loading or parsing unrelated items.
func (s *Source) ReadState(ctx context.Context, id string) (model.Item, bool, error) {
	if err := ctx.Err(); err != nil {
		return model.Item{}, false, err
	}
	path, err := s.locate(ctx, id)
	if err != nil {
		return model.Item{}, false, err
	}
	doc, err := s.document(path)
	if err != nil {
		return model.Item{}, false, err
	}
	return s.item(doc), filepath.Dir(path) != s.options.Path, nil
}

// allocate persists the reservation before publishing an item. Failed creates
// may leave gaps, but no reservation is reused, including across worktrees.
func (s *Source) allocate() (string, error) {
	paths, err := s.paths(true)
	if err != nil {
		return "", err
	}
	next := big.NewInt(1)
	for _, path := range paths {
		id := strings.TrimSuffix(filepath.Base(path), ".md")
		prefix, rest, _ := strings.Cut(id, "-")
		if prefix != s.options.Prefix {
			continue
		}
		first, _, _ := strings.Cut(rest, ".")
		n, _ := new(big.Int).SetString(first, 10)
		n.Add(n, big.NewInt(1))
		if n.Cmp(next) > 0 {
			next = n
		}
	}
	counter := filepath.Join(s.state, "next", s.options.ID)
	data, err := os.ReadFile(counter)
	if err == nil {
		n, ok := new(big.Int).SetString(strings.TrimSpace(string(data)), 10)
		if !ok || n.Sign() <= 0 {
			return "", source.Refuse("invalid-counter", counter)
		}
		if n.Cmp(next) > 0 {
			next = n
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	id := s.options.Prefix + "-" + next.String()
	next.Add(next, big.NewInt(1))
	if err := os.MkdirAll(filepath.Dir(counter), 0700); err != nil {
		return "", err
	}
	if err := atomicWrite(counter, []byte(next.String()+"\n"), 0600); err != nil {
		return "", err
	}
	return id, nil
}
func (s *Source) Apply(ctx context.Context, m model.Mutation) (model.Item, error) {
	if s.options.AutoCommit {
		var close func()
		ctx, close = autocommit.Ensure(ctx)
		defer close()
	}
	fail := func(e error) (model.Item, error) { return model.Item{}, e }
	if m.Ref.Source != "" && m.Ref.Source != s.options.ID {
		return fail(source.Refuse("source-mismatch", m.Ref.Source))
	}
	if !s.Info().Capabilities.Allows(m.Op) {
		return fail(source.Refuse("unsupported", string(m.Op)))
	}
	lock, err := s.lock(ctx)
	if err != nil {
		return fail(err)
	}
	defer unlock(lock)
	if m.Op == model.Create {
		if m.Item == nil || m.Item.Ref.ID != "" || m.Ref.ID != "" {
			return fail(source.Refuse("invalid-create", "template without an ID required"))
		}
		item := *m.Item
		item.Created = s.options.Now().UTC().Truncate(time.Second)
		item.Updated = item.Created
		// Validate before reserving an ID.
		item.Ref = model.Ref{Source: s.options.ID, ID: s.options.Prefix + "-1"}
		if _, err := format.Serialize(item); err != nil {
			return fail(err)
		}
		if len(s.options.Statuses) > 0 {
			if _, ok := s.options.Statuses[item.Status]; !ok {
				return fail(source.Refuse("unknown-status", item.Status))
			}
		}
		id, err := s.allocate()
		if err != nil {
			return fail(err)
		}
		item.Ref.ID = id
		data, err := format.Serialize(item)
		if err != nil {
			return fail(err)
		}
		if err := os.MkdirAll(s.options.Path, 0755); err != nil {
			return fail(err)
		}
		path := filepath.Join(s.options.Path, id+".md")
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return fail(source.Refuse("conflict", "creation target exists or is inaccessible"))
		}
		if err := s.commitWrite(ctx, m, item, []string{path}, func() error { return atomicWrite(path, data, 0644) }); err != nil {
			return fail(err)
		}
		s.indexTitle(ctx, path, item.Title)
		doc, err := format.Parse(data)
		if err != nil {
			return fail(err)
		}
		return s.item(doc), nil
	}
	path, err := s.locate(ctx, m.Ref.ID)
	if err != nil {
		return fail(err)
	}
	doc, err := s.document(path)
	if err != nil {
		return fail(err)
	}
	if m.ExpectedVersion == "" || m.ExpectedVersion != doc.Version() {
		return fail(source.Refuse("conflict", "expected version does not match current content"))
	}
	if m.Op == model.Archive || m.Op == model.Unarchive {
		dir := s.options.Path
		if m.Op == model.Archive {
			dir = filepath.Join(dir, "archive")
		}
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fail(err)
		}
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
			return fail(source.Refuse("invalid-path", "archive target is not a directory"))
		}
		target := filepath.Join(dir, filepath.Base(path))
		if target == path {
			return s.item(doc), nil
		}
		if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
			return fail(source.Refuse("conflict", "archive target exists or is inaccessible"))
		}
		if err := s.commitWrite(ctx, m, s.item(doc), []string{path, target}, func() error {
			if err := atomicfile.Rename(path, target); err != nil {
				return err
			}
			if err := atomicfile.SyncDir(dir); err != nil {
				return err
			}
			return atomicfile.SyncDir(filepath.Dir(path))
		}); err != nil {
			return fail(err)
		}
		if m.Op == model.Unarchive {
			s.indexTitle(ctx, target, doc.Item().Title)
		}
		return s.item(doc), nil
	}
	m.Ref.ID = doc.ID() // permit natural-ID lookup of padded imports
	next, _, err := doc.Apply(m, s.options.Now())
	if err != nil {
		return fail(err)
	}
	if next.ID() != doc.ID() {
		return fail(source.Refuse("invalid-value", "ID changes require renumber"))
	}
	if len(s.options.Statuses) > 0 {
		if _, ok := s.options.Statuses[next.Status()]; !ok {
			return fail(source.Refuse("unknown-status", next.Status()))
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		return fail(err)
	}
	if err := s.commitWrite(ctx, m, s.item(next), []string{path}, func() error { return atomicWrite(path, next.Bytes(), info.Mode()) }); err != nil {
		return fail(err)
	}
	if next.Item().Title != doc.Item().Title {
		s.indexTitle(ctx, path, next.Item().Title)
	}
	return s.item(next), nil
}

// indexTitle keeps the cache's title index current for this write. The cache
// is disposable, so a failure only lets a duplicate-title check miss the item.
func (s *Source) indexTitle(ctx context.Context, path, title string) {
	if s.options.CacheDir != "" {
		_ = cache.New(s.options.CacheDir, s.options.ProjectID, s.options.ID, s.options.Path).IndexTitle(ctx, path, title)
	}
}

// FindTitle reads the cache's title index and rereads each candidate, so a
// stale row never matches. Without a cache it parses every active item.
func (s *Source) FindTitle(ctx context.Context, key string) ([]model.Item, error) {
	var paths []string
	indexed := false
	if s.options.CacheDir != "" {
		var err error
		if paths, indexed, err = cache.New(s.options.CacheDir, s.options.ProjectID, s.options.ID, s.options.Path).TitlePaths(ctx, key); err != nil {
			return nil, err
		}
	}
	// Before the first refresh fills the index, every item is a candidate.
	if !indexed {
		var err error
		if paths, err = s.paths(false); err != nil {
			return nil, err
		}
	}
	var items []model.Item
	for _, path := range paths {
		if filepath.Dir(path) != s.options.Path {
			continue
		}
		// A vanished or invalid file isn't an open item; bl check reports it.
		doc, err := s.document(path)
		if err != nil {
			continue
		}
		if item := s.item(doc); model.TitleKey(item.Title) == key {
			items = append(items, item)
		}
	}
	return items, nil
}

func (s *Source) commitWrite(ctx context.Context, m model.Mutation, item model.Item, paths []string, write func() error) error {
	if !s.options.AutoCommit {
		return write()
	}
	if s.options.AutoCommitBlocked != "" {
		autocommit.Warning(ctx, s.options.AutoCommitBlocked)
		return write()
	}
	return autocommit.Write(ctx, s.options.ControlRoot, paths, string(m.Op), item.Ref.ID, item.Title, write)
}

// ItemIDFromRelPath extracts the item ID from a slash-separated path relative
// to a native source directory (<ID>.md or archive/<ID>.md).
func ItemIDFromRelPath(rel string) (string, bool) {
	base := strings.TrimPrefix(rel, "archive/")
	if strings.Contains(base, "/") || !strings.HasSuffix(base, ".md") {
		return "", false
	}
	id := strings.TrimSuffix(base, ".md")
	if !idPattern.MatchString(id) {
		return "", false
	}
	return id, true
}

// ParseTimelineBlob parses a native item blob with the native frontmatter
// parser and returns its status and updated timestamp.
func ParseTimelineBlob(data []byte) (status string, updated time.Time, ok bool) {
	doc, err := format.Parse(data)
	if err != nil {
		return "", time.Time{}, false
	}
	item := doc.Item()
	if item.Status == "" {
		return "", time.Time{}, false
	}
	return item.Status, item.Updated, true
}
