// Package hooks owns the shared event log and automation event contract.
package hooks

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/brettinternet/backlog/internal/atomicfile"
	"github.com/brettinternet/backlog/internal/filelock"
	_ "modernc.org/sqlite"
)

type Change struct {
	From   any `json:"from"`
	To     any `json:"to"`
	Reason any `json:"reason,omitempty"`
}

type Event struct {
	SchemaVersion int               `json:"schemaVersion"`
	ID            string            `json:"id"`
	Type          string            `json:"type"`
	Time          time.Time         `json:"time"`
	Project       string            `json:"project"`
	Source        string            `json:"source"`
	Ref           string            `json:"ref"`
	Resource      string            `json:"resource,omitempty"`
	Changes       map[string]Change `json:"changes,omitempty"`
	Item          any               `json:"item,omitempty"`
	Actor         string            `json:"actor,omitempty"`
	Origin        string            `json:"origin"`
	Cause         *string           `json:"cause"`
	Depth         int               `json:"depth"`
	Versions      []string          `json:"versions"`
	Name          string            `json:"name,omitempty"`
	Outcome       string            `json:"outcome,omitempty"`
	ExitCode      *int              `json:"exitCode,omitempty"`
	Duration      time.Duration     `json:"duration,omitempty"`
	Result        map[string]any    `json:"result,omitempty"`
	Message       string            `json:"message,omitempty"`
	Session       *Session          `json:"session,omitempty"`
	Handoff       string            `json:"handoff,omitempty"`
}

// Session identifies the caller session behind an event, so its item's
// history can say which agent worked it and where (design.md D40). Only ID is
// set for sessions that aren't agent sessions, such as the TUI's.
type Session struct {
	ID           string `json:"id"`
	Agent        string `json:"agent,omitempty"`
	AgentSession string `json:"agentSession,omitempty"`
	Host         string `json:"host,omitempty"`
	CWD          string `json:"cwd,omitempty"`
	Branch       string `json:"branch,omitempty"`
}

// Checked drops each value that fails the D21 checks rather than failing the
// event that carries it. Without a valid ID there is no session.
func (s Session) Checked() *Session {
	for _, value := range []*string{&s.ID, &s.Agent, &s.AgentSession, &s.Host, &s.CWD, &s.Branch} {
		if *value != "" && validateValue(*value) != nil {
			*value = ""
		}
	}
	if s.ID == "" {
		return nil
	}
	return &s
}

// Log retains rotated segments: cursors and dedupe identities never silently
// expire. Removing project state explicitly discards replay history.
type Log struct {
	Dir      string
	MaxBytes int64
}

func New(stateDir, project string) Log {
	key := sha256.Sum256([]byte(project))
	return Log{Dir: filepath.Join(stateDir, "events", fmt.Sprintf("%x", key)), MaxBytes: 8 << 20}
}

type Transaction struct {
	log        Log
	db         *sql.Tx
	ctx        context.Context
	connection *sql.DB
	appended   []Event
}

// Update serializes producers and readers, including their cache publication.
func (l Log) Update(ctx context.Context, fn func(*Transaction) error) error {
	if err := os.MkdirAll(l.Dir, 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(l.Dir, "lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err = filelock.Lock(ctx, f); err != nil {
		return err
	}
	defer filelock.Unlock(f) //nolint:errcheck
	tx := &Transaction{log: l, ctx: ctx}
	defer func() {
		if tx.db != nil {
			tx.db.Rollback()
		}
		if tx.connection != nil {
			tx.connection.Close()
		}
	}()
	if err = fn(tx); err != nil {
		return err
	}
	if tx.db != nil {
		return tx.db.Commit()
	}
	return nil
}

// Appended returns only events owned by this producer, including their IDs.
func (tx *Transaction) Appended() []Event { return append([]Event(nil), tx.appended...) }
func (tx *Transaction) ensureIndex() error {
	if tx.db != nil {
		return nil
	}
	db, err := tx.log.openIndex(tx.ctx)
	if err != nil {
		return err
	}
	tx.connection = db
	tx.db, err = db.BeginTx(tx.ctx, nil)
	if err != nil {
		return err
	}
	return tx.syncIndex()
}
func identity(e Event) string {
	b, _ := json.Marshal([]any{e.Type, e.Ref, e.Versions})
	return string(b)
}

// The SQLite index is disposable. JSONL remains the authority: under the log
// lock every transaction first indexes new complete lines, including appends
// whose producer died before publishing its index/cache transaction. Each
// schema version has its own file, so an older bl sharing the state directory
// keeps its own index rather than failing on, or dropping, a newer one.
// Version 1 adds the per-item ref column.
const indexVersion = 1

func (l Log) openIndex(ctx context.Context) (*sql.DB, error) {
	path := filepath.Join(l.Dir, fmt.Sprintf("index-%d.sqlite", indexVersion))
	for attempt := 0; attempt < 2; attempt++ {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			return nil, err
		}
		db.SetMaxOpenConns(1)
		_, err = db.ExecContext(ctx, `PRAGMA journal_mode=WAL; PRAGMA synchronous=NORMAL;`)
		if err == nil {
			_, err = db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS events(id TEXT PRIMARY KEY, identity TEXT NOT NULL UNIQUE, ref TEXT NOT NULL, data BLOB NOT NULL); CREATE INDEX IF NOT EXISTS events_ref ON events(ref, id); CREATE TABLE IF NOT EXISTS files(path TEXT PRIMARY KEY, size INTEGER NOT NULL, modified INTEGER NOT NULL);`)
		}
		if err == nil {
			return db, nil
		}
		db.Close()
		if attempt > 0 || !corruptIndex(err) {
			return nil, err
		}
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if e := os.Remove(path + suffix); e != nil && !errors.Is(e, os.ErrNotExist) {
				return nil, e
			}
		}
	}
	return nil, fmt.Errorf("cannot open event index")
}
func corruptIndex(err error) bool {
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "malformed") || strings.Contains(message, "not a database")
}
func (tx *Transaction) syncIndex() error {
	paths, err := filepath.Glob(filepath.Join(tx.log.Dir, "*.jsonl"))
	if err != nil {
		return err
	}
	sort.Strings(paths)
	type stamp struct{ size, modified int64 }
	known := map[string]stamp{}
	rows, err := tx.db.QueryContext(tx.ctx, `SELECT path,size,modified FROM files`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var path string
		var s stamp
		if err = rows.Scan(&path, &s.size, &s.modified); err != nil {
			rows.Close()
			return err
		}
		known[path] = s
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	present := map[string]bool{}
	for _, path := range paths {
		present[path] = true
	}
	rebuild := false
	for path := range known {
		if !present[path] && filepath.Base(path) != "current.jsonl" {
			rebuild = true
		}
	}
	if rebuild {
		if _, err = tx.db.ExecContext(tx.ctx, `DELETE FROM events; DELETE FROM files`); err != nil {
			return err
		}
		known = map[string]stamp{}
	}
	for _, path := range paths {
		if filepath.Base(path) == "current.jsonl" {
			if err = repairTail(path); err != nil {
				return err
			}
		}
		info, e := os.Stat(path)
		if e != nil {
			return e
		}
		prior := known[path]
		if prior.size == info.Size() && prior.modified == info.ModTime().UnixNano() {
			continue
		}
		offset := prior.size
		if offset > info.Size() || prior.size == info.Size() {
			offset = 0
		}
		f, e := os.Open(path)
		if e != nil {
			return e
		}
		if _, e = f.Seek(offset, io.SeekStart); e != nil {
			f.Close()
			return e
		}
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 4096), 16<<20)
		for scanner.Scan() {
			var event Event
			data := append([]byte(nil), scanner.Bytes()...)
			if e = json.Unmarshal(data, &event); e != nil {
				f.Close()
				return fmt.Errorf("event log %s: %w", path, e)
			}
			if _, e = tx.db.ExecContext(tx.ctx, `INSERT OR IGNORE INTO events(id,identity,ref,data) VALUES(?,?,?,?)`, event.ID, identity(event), event.Ref, data); e != nil {
				f.Close()
				return e
			}
		}
		e = scanner.Err()
		f.Close()
		if e != nil {
			return e
		}
		if _, err = tx.db.ExecContext(tx.ctx, `INSERT OR REPLACE INTO files(path,size,modified) VALUES(?,?,?)`, path, info.Size(), info.ModTime().UnixNano()); err != nil {
			return err
		}
	}
	return nil
}

// Append returns true only to the producer that owns dispatch of this event.
func (tx *Transaction) Append(e Event) (bool, error) {
	if err := tx.ensureIndex(); err != nil {
		return false, err
	}
	key := identity(e)
	var exists int
	if err := tx.db.QueryRowContext(tx.ctx, `SELECT count(*) FROM events WHERE identity=?`, key).Scan(&exists); err != nil {
		return false, err
	}
	if exists > 0 {
		return false, nil
	}
	if e.Depth < 0 {
		return false, fmt.Errorf("negative event depth")
	}
	e.SchemaVersion = 1
	e.Time = time.Now().UTC()
	var last string
	if err := tx.db.QueryRowContext(tx.ctx, `SELECT coalesce(max(id),'') FROM events`).Scan(&last); err != nil {
		return false, err
	}
	e.ID = newID(e.Time, last)
	data, err := json.Marshal(e)
	if err != nil {
		return false, err
	}
	data = append(data, '\n')
	if len(data) > 16<<20 {
		return false, fmt.Errorf("event exceeds 16 MiB")
	}
	path := filepath.Join(tx.log.Dir, "current.jsonl")
	if info, err := os.Stat(path); err == nil && tx.log.MaxBytes > 0 && info.Size() > 0 && info.Size()+int64(len(data)) > tx.log.MaxBytes {
		if err = atomicfile.Rename(path, filepath.Join(tx.log.Dir, last+".jsonl")); err != nil {
			return false, err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return false, err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return false, err
	}
	if closeErr != nil {
		return false, closeErr
	}
	if err = atomicfile.SyncDir(tx.log.Dir); err != nil {
		return false, err
	}
	if _, err = tx.db.ExecContext(tx.ctx, `INSERT INTO events(id,identity,ref,data) VALUES(?,?,?,?)`, e.ID, key, e.Ref, data); err != nil {
		return false, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	if _, err = tx.db.ExecContext(tx.ctx, `INSERT OR REPLACE INTO files(path,size,modified) VALUES(?,?,?)`, path, info.Size(), info.ModTime().UnixNano()); err != nil {
		return false, err
	}
	tx.appended = append(tx.appended, e)
	return true, nil
}

// Event reads one complete event by ID from the durable log.
func (l Log) Event(ctx context.Context, id string) (Event, error) {
	var event Event
	err := l.Update(ctx, func(tx *Transaction) error {
		if err := tx.ensureIndex(); err != nil {
			return err
		}
		var data []byte
		if err := tx.db.QueryRowContext(ctx, `SELECT data FROM events WHERE id=?`, id).Scan(&data); err != nil {
			return fmt.Errorf("unknown event %q: %w", id, err)
		}
		return json.Unmarshal(data, &event)
	})
	return event, err
}

// Position identifies the end of the log without reading it, so a view built
// from the log can tell when events were appended.
func (l Log) Position() string {
	info, err := os.Stat(filepath.Join(l.Dir, "current.jsonl"))
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d:%d", info.Size(), info.ModTime().UnixNano())
}

// ItemEvents reads one item's events in log order through the ref index, so
// an item's history costs the same however long the log grows.
func (l Log) ItemEvents(ctx context.Context, ref string) ([]Event, error) {
	var result []Event
	err := l.Update(ctx, func(tx *Transaction) error {
		if err := tx.ensureIndex(); err != nil {
			return err
		}
		rows, err := tx.db.QueryContext(ctx, `SELECT data FROM events WHERE ref=? ORDER BY id`, ref)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var data []byte
			if err = rows.Scan(&data); err != nil {
				return err
			}
			var e Event
			if err = json.Unmarshal(data, &e); err != nil {
				return err
			}
			result = append(result, e)
		}
		return rows.Err()
	})
	return result, err
}

// ErrUnknownCursor reports a since ID the log does not hold.
var ErrUnknownCursor = errors.New("unknown event cursor")

// ErrInvalidSince reports a malformed or non-positive since duration,
// timestamp, or date.
var ErrInvalidSince = errors.New("invalid since")

// Since selects the starting point for reading the event log: an exclusive
// event ID cursor, an inclusive timestamp cutoff, or the start of the log when
// zero.
type Since struct {
	Cursor string
	Time   time.Time
}

func (s Since) IsTime() bool { return !s.Time.IsZero() }

var (
	sinceDurationRe = regexp.MustCompile(`^[+-]?\d+(?:\.\d+)?[smhdwSMHDW]$`)
	sinceDateRe     = regexp.MustCompile(`^\d{4}-\d{1,2}-\d{1,2}$`)
	sinceDateTimeRe = regexp.MustCompile(`^\d{4}-\d{1,2}-\d{1,2}[Tt ]`)
)

// ParseSince parses a since value as a positive relative duration (s, m, h, d,
// w), an RFC3339 timestamp, a YYYY-MM-DD local calendar date, or an event ID
// cursor. Malformed or non-positive durations, timestamps, and dates return
// ErrInvalidSince.
func ParseSince(raw string, now time.Time) (Since, error) {
	if raw == "" {
		return Since{}, nil
	}
	if sinceDurationRe.MatchString(raw) {
		unit := raw[len(raw)-1]
		num := raw[:len(raw)-1]
		var scale time.Duration
		switch unit {
		case 's', 'S':
			scale = time.Second
		case 'm', 'M':
			scale = time.Minute
		case 'h', 'H':
			scale = time.Hour
		case 'd', 'D':
			scale = 24 * time.Hour
		case 'w', 'W':
			scale = 7 * 24 * time.Hour
		}
		if strings.HasPrefix(num, "+") || strings.HasPrefix(num, "-") || strings.Contains(num, ".") {
			return Since{}, fmt.Errorf("%w duration %q: must be a positive integer duration (s, m, h, d, w)", ErrInvalidSince, raw)
		}
		n, err := strconv.ParseUint(num, 10, 64)
		if err != nil || n == 0 || n > uint64((1<<63-1)/scale) {
			return Since{}, fmt.Errorf("%w duration %q: must be a positive integer duration (s, m, h, d, w)", ErrInvalidSince, raw)
		}
		return Since{Time: now.Add(-time.Duration(n) * scale)}, nil
	}
	if sinceDateRe.MatchString(raw) {
		d, err := time.ParseInLocation(time.DateOnly, raw, now.Location())
		if err != nil {
			return Since{}, fmt.Errorf("%w date %q: expected YYYY-MM-DD", ErrInvalidSince, raw)
		}
		return Since{Time: d}, nil
	}
	if sinceDateTimeRe.MatchString(raw) {
		t, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return Since{}, fmt.Errorf("%w timestamp %q: expected RFC3339", ErrInvalidSince, raw)
		}
		return Since{Time: t}, nil
	}
	return Since{Cursor: raw}, nil
}

// Visit streams events after since in log order, stopping early when fn
// returns false. An unknown since returns ErrUnknownCursor.
func (l Log) Visit(ctx context.Context, since string, fn func(Event) bool) error {
	_, err := l.VisitSince(ctx, Since{Cursor: since}, fn)
	return err
}

// VisitSince streams events in log order starting from since, stopping early
// when fn returns false. For a cursor, it streams events strictly after that ID
// (returning ErrUnknownCursor if absent). For a time cutoff, it streams events
// with time >= since.Time and returns the latest event ID scanned.
func (l Log) VisitSince(ctx context.Context, since Since, fn func(Event) bool) (string, error) {
	var lastID string
	err := l.Update(ctx, func(tx *Transaction) error {
		if err := tx.ensureIndex(); err != nil {
			return err
		}
		if since.IsTime() {
			rows, err := tx.db.QueryContext(ctx, `SELECT id, data FROM events ORDER BY id`)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				var data []byte
				if err = rows.Scan(&id, &data); err != nil {
					return err
				}
				lastID = id
				var e Event
				if err = json.Unmarshal(data, &e); err != nil {
					return err
				}
				if !e.Time.Before(since.Time) && !fn(e) {
					return nil
				}
			}
			return rows.Err()
		}
		if since.Cursor != "" {
			var exists int
			if err := tx.db.QueryRowContext(ctx, `SELECT count(*) FROM events WHERE id=?`, since.Cursor).Scan(&exists); err != nil {
				return err
			}
			if exists == 0 {
				return fmt.Errorf("%w %q", ErrUnknownCursor, since.Cursor)
			}
			lastID = since.Cursor
		}
		rows, err := tx.db.QueryContext(ctx, `SELECT id, data FROM events WHERE id>? ORDER BY id`, since.Cursor)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var data []byte
			if err = rows.Scan(&id, &data); err != nil {
				return err
			}
			lastID = id
			var e Event
			if err = json.Unmarshal(data, &e); err != nil {
				return err
			}
			if !fn(e) {
				return nil
			}
		}
		return rows.Err()
	})
	return lastID, err
}

func (l Log) Read(ctx context.Context, since string) ([]Event, error) {
	var result []Event
	err := l.Visit(ctx, since, func(e Event) bool {
		result = append(result, e)
		return true
	})
	return result, err
}

// ReadSince reads events in log order starting from since. For a cursor, it
// returns events strictly after that ID (and ErrUnknownCursor if absent). For a
// time cutoff, it returns events with time >= since.Time along with the latest
// event ID in the log (empty if the log is empty).
func (l Log) ReadSince(ctx context.Context, since Since) ([]Event, string, error) {
	var result []Event
	lastID, err := l.VisitSince(ctx, since, func(e Event) bool {
		result = append(result, e)
		return true
	})
	return result, lastID, err
}

// An interrupted append is not an event. Discard only the unterminated tail;
// corruption in a completed line remains an explicit error.
func repairTail(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	end := info.Size()
	if end == 0 {
		return nil
	}
	var last [1]byte
	if _, err = f.ReadAt(last[:], end-1); err != nil {
		return err
	}
	if last[0] == '\n' {
		return nil
	}
	for end > 0 {
		start := max(int64(0), end-4096)
		chunk := make([]byte, end-start)
		if _, err = f.ReadAt(chunk, start); err != nil {
			return err
		}
		if n := bytes.LastIndexByte(chunk, '\n'); n >= 0 {
			if err = f.Truncate(start + int64(n) + 1); err != nil {
				return err
			}
			return f.Sync()
		}
		end = start
	}
	if err = f.Truncate(0); err != nil {
		return err
	}
	return f.Sync()
}

const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

func newID(now time.Time, last string) string {
	var b [16]byte
	_, err := rand.Read(b[6:])
	if err != nil {
		panic(err)
	}
	ms := uint64(now.UnixMilli())
	for n := 5; n >= 0; n-- {
		b[n] = byte(ms)
		ms >>= 8
	}
	value := new(big.Int).SetBytes(b[:])
	text := encodeID(value)
	if text <= last {
		value.SetInt64(0)
		for _, c := range last {
			value.Lsh(value, 5)
			value.Add(value, big.NewInt(int64(strings.IndexRune(alphabet, c))))
		}
		value.Add(value, big.NewInt(1))
		text = encodeID(value)
	}
	return text
}
func encodeID(value *big.Int) string {
	var out [26]byte
	v := new(big.Int).Set(value)
	mask := big.NewInt(31)
	for n := 25; n >= 0; n-- {
		out[n] = alphabet[new(big.Int).And(v, mask).Int64()]
		v.Rsh(v, 5)
	}
	return string(out[:])
}
