package hooks_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/hooks"
)

// Catches interleaved lines, duplicate dispatch ownership, and lost/duplicated
// cursor replay when concurrent appenders rotate the current segment.
func TestEventConcurrentRotation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ctx := context.Background()
	type child struct {
		cmd    *exec.Cmd
		output bytes.Buffer
	}
	children := make([]*child, 8)
	for n := range children {
		c := &child{cmd: exec.Command(os.Args[0], "-test.run=^TestEventAppendProcess$")}
		c.cmd.Env = append(os.Environ(), "BL_APPEND_ROOT="+root, "BL_APPEND_WORKER="+strconv.Itoa(n))
		c.cmd.Stdout = &c.output
		c.cmd.Stderr = &c.output
		if err := c.cmd.Start(); err != nil {
			t.Fatal(err)
		}
		children[n] = c
	}
	for _, c := range children {
		if err := c.cmd.Wait(); err != nil {
			t.Fatalf("append child: %v %s", err, c.output.String())
		}
	}
	log := hooks.Log{Dir: root, MaxBytes: 900}
	events, err := log.Read(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 81 {
		t.Fatalf("want 80 unique events plus one shared event, got %d", len(events))
	}
	for n, e := range events {
		if len(e.ID) != 26 || n > 0 && e.ID <= events[n-1].ID {
			t.Fatalf("unordered ULID: %s", e.ID)
		}
		replay, err := log.Read(ctx, e.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(replay) != len(events)-n-1 {
			t.Fatalf("cursor gap at %d: %d", n, len(replay))
		}
		for k, r := range replay {
			if r.ID != events[n+k+1].ID {
				t.Fatalf("cursor duplicate/gap at %d", n)
			}
		}
	}
	paths, _ := filepath.Glob(filepath.Join(root, "*.jsonl"))
	if len(paths) < 2 {
		t.Fatal("test did not rotate")
	}
	if _, err = log.Read(ctx, "unknown"); err == nil {
		t.Fatal("unknown cursor silently skipped history")
	}
}

// Catches a killed producer leaving a partial line or losing its derived index.
func TestEventInterruptedAppend(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	log := hooks.Log{Dir: t.TempDir()}
	appendEvent := func(version string) {
		t.Helper()
		if err := log.Update(ctx, func(tx *hooks.Transaction) error {
			_, err := tx.Append(hooks.Event{Type: "item.updated", Ref: "tasks:BL-1", Versions: []string{version}})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	appendEvent("one")
	path := filepath.Join(log.Dir, "current.jsonl")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteString(`{"id":"interrupted`); err != nil {
		t.Fatal(err)
	}
	f.Close()
	appendEvent("two")
	// An index is not a second dedupe authority: rebuild entirely from JSONL.
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err = os.Remove(filepath.Join(log.Dir, "index-1.sqlite") + suffix); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	if err = log.Update(ctx, func(tx *hooks.Transaction) error {
		owned, err := tx.Append(hooks.Event{Type: "item.updated", Ref: "tasks:BL-1", Versions: []string{"one"}})
		if owned {
			t.Fatal("lost dedupe after index rebuild")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	events, err := log.Read(ctx, "")
	if err != nil || len(events) != 2 {
		t.Fatalf("interrupted append: %d %v", len(events), err)
	}
	// An index from before the per-item ref column records every file as
	// indexed, so reusing it would leave per-item reads empty, and adding the
	// column would break an older bl still writing it.
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err = os.Remove(filepath.Join(log.Dir, "index-1.sqlite") + suffix); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(log.Dir, "index.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE events(id TEXT PRIMARY KEY, identity TEXT NOT NULL UNIQUE, data BLOB NOT NULL); CREATE TABLE files(path TEXT PRIMARY KEY, size INTEGER NOT NULL, modified INTEGER NOT NULL); INSERT INTO files VALUES(?,?,?)`, path, info.Size(), info.ModTime().UnixNano())
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if events, err = log.ItemEvents(ctx, "tasks:BL-1"); err != nil || len(events) != 2 {
		t.Fatalf("old index: %d %v", len(events), err)
	}
	if db, err = sql.Open("sqlite", filepath.Join(log.Dir, "index.sqlite")); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO events(id,identity,data) VALUES('old','old','{}')`)
	db.Close()
	if err != nil {
		t.Fatalf("an older bl can no longer write its index: %v", err)
	}
}

func TestEventAppendProcess(t *testing.T) {
	root := os.Getenv("BL_APPEND_ROOT")
	if root == "" {
		return
	}
	worker := os.Getenv("BL_APPEND_WORKER")
	log := hooks.Log{Dir: root, MaxBytes: 900}
	for n := 0; n < 10; n++ {
		err := log.Update(context.Background(), func(tx *hooks.Transaction) error {
			e := hooks.Event{Type: "item.updated", Ref: "tasks:BL-1", Origin: "cli", Versions: []string{worker, fmt.Sprint(n)}}
			if appended, err := tx.Append(e); err != nil {
				return err
			} else if !appended {
				t.Fatal("unique event deduplicated")
			}
			shared := hooks.Event{Type: "item.updated", Ref: "tasks:BL-2", Origin: "sync", Versions: []string{"v1", "v2"}}
			_, err := tx.Append(shared)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// Catches Visit scanning past an early stop, mis-ordering rotated segments,
// or failing to reject an unknown cursor with ErrUnknownCursor.
func TestEventVisitEarlyStop(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	log := hooks.Log{Dir: t.TempDir(), MaxBytes: 300}
	var ids []string
	for n := range 12 {
		err := log.Update(ctx, func(tx *hooks.Transaction) error {
			_, err := tx.Append(hooks.Event{Type: "item.updated", Ref: fmt.Sprintf("tasks:BL-%d", n+1), Origin: "cli", Versions: []string{strconv.Itoa(n)}})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	all, err := log.Read(ctx, "")
	if err != nil || len(all) != 12 {
		t.Fatalf("read all: %d %v", len(all), err)
	}
	for _, e := range all {
		ids = append(ids, e.ID)
	}
	var seen []string
	if err := log.Visit(ctx, "", func(e hooks.Event) bool {
		seen = append(seen, e.ID)
		return len(seen) < 3
	}); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 3 || seen[0] != ids[0] || seen[1] != ids[1] || seen[2] != ids[2] {
		t.Fatalf("early stop from start: got %v, want %v", seen, ids[:3])
	}
	seen = nil
	if err := log.Visit(ctx, ids[2], func(e hooks.Event) bool {
		seen = append(seen, e.ID)
		return len(seen) < 2
	}); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || seen[0] != ids[3] || seen[1] != ids[4] {
		t.Fatalf("early stop from cursor: got %v, want %v", seen, ids[3:5])
	}
	called := false
	err = log.Visit(ctx, "01ZZZZZZZZZZZZZZZZZZZZZZZZ", func(hooks.Event) bool {
		called = true
		return true
	})
	if !errors.Is(err, hooks.ErrUnknownCursor) || called {
		t.Fatalf("unknown cursor: err=%v called=%v", err, called)
	}
}

// Catches misclassified since inputs (malformed durations/dates falling through
// to unknown cursor, or valid cursors rejected as usage) and off-by-one time
// cutoff filtering in Log.ReadSince.
func TestParseSinceAndReadSince(t *testing.T) {
	t.Parallel()
	loc := time.FixedZone("MST", -7*3600)
	now := time.Date(2026, 12, 5, 15, 30, 0, 0, loc)

	for _, tc := range []struct {
		raw  string
		want time.Time
	}{
		{"45s", now.Add(-45 * time.Second)},
		{"30m", now.Add(-30 * time.Minute)},
		{"12h", now.Add(-12 * time.Hour)},
		{"12H", now.Add(-12 * time.Hour)},
		{"7d", now.Add(-7 * 24 * time.Hour)},
		{"2w", now.Add(-14 * 24 * time.Hour)},
		{"2026-12-05", time.Date(2026, 12, 5, 0, 0, 0, 0, loc)},
		{"2026-12-05T12:00:00Z", time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)},
		{"2026-12-05T12:00:00-07:00", time.Date(2026, 12, 5, 12, 0, 0, 0, loc)},
		{"2026-12-05T12:00:00.25Z", time.Date(2026, 12, 5, 12, 0, 0, 250_000_000, time.UTC)},
	} {
		got, err := hooks.ParseSince(tc.raw, now)
		if err != nil {
			t.Fatalf("ParseSince(%q): %v", tc.raw, err)
		}
		if !got.IsTime() || !got.Time.Equal(tc.want) {
			t.Fatalf("ParseSince(%q) = %+v, want time %v", tc.raw, got, tc.want)
		}
	}

	for _, invalid := range []string{
		"0s", "0m", "0h", "0d", "0w",
		"-1h", "-30m", "+1h", "1.5h", "99999999999999999999h",
		"2026-02-30", "2026-13-01", "2026-1-5",
		"2026-12-05T25:00:00Z", "2026-12-05T12:00:00", "2026-02-30T12:00:00Z",
	} {
		if got, err := hooks.ParseSince(invalid, now); !errors.Is(err, hooks.ErrInvalidSince) {
			t.Fatalf("ParseSince(%q) = (%+v, %v), want ErrInvalidSince", invalid, got, err)
		}
	}

	for _, cursor := range []string{"01K8JHW1J00000000000000000", "01ZZZZZZZZZZZZZZZZZZZZZZZZ", "unknown"} {
		got, err := hooks.ParseSince(cursor, now)
		if err != nil || got.IsTime() || got.Cursor != cursor {
			t.Fatalf("ParseSince(%q) = (%+v, %v), want cursor", cursor, got, err)
		}
	}
	if got, err := hooks.ParseSince("", now); err != nil || got.IsTime() || got.Cursor != "" {
		t.Fatalf("ParseSince(\"\") = (%+v, %v), want zero", got, err)
	}

	// Write events with controlled timestamps directly to current.jsonl so
	// ReadSince exercises inclusive time >= cutoff filtering in log order.
	ctx := context.Background()
	log := hooks.Log{Dir: t.TempDir()}
	base := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	fixtures := []hooks.Event{
		{SchemaVersion: 1, ID: "01K8JHW1J00000000000000001", Type: "item.updated", Time: base.Add(-24 * time.Hour), Ref: "tasks:BL-1", Versions: []string{"1"}},
		{SchemaVersion: 1, ID: "01K8JHW1J00000000000000002", Type: "item.updated", Time: base.Add(-1 * time.Nanosecond), Ref: "tasks:BL-1", Versions: []string{"2"}},
		{SchemaVersion: 1, ID: "01K8JHW1J00000000000000003", Type: "item.updated", Time: base, Ref: "tasks:BL-1", Versions: []string{"3"}},
		{SchemaVersion: 1, ID: "01K8JHW1J00000000000000004", Type: "item.updated", Time: base.Add(2 * time.Hour), Ref: "tasks:BL-1", Versions: []string{"4"}},
	}
	var buf bytes.Buffer
	for _, e := range fixtures {
		line, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(log.Dir, "current.jsonl"), buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	got, lastID, err := log.ReadSince(ctx, hooks.Since{Time: base})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != fixtures[2].ID || got[1].ID != fixtures[3].ID || lastID != fixtures[3].ID {
		t.Fatalf("ReadSince(base) = (%+v, %q), want [3,4] last=4", got, lastID)
	}

	got, lastID, err = log.ReadSince(ctx, hooks.Since{Time: base.Add(10 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 || lastID != fixtures[3].ID {
		t.Fatalf("ReadSince(after all) = (%+v, %q), want [] last=4", got, lastID)
	}

	got, lastID, err = log.ReadSince(ctx, hooks.Since{Cursor: fixtures[2].ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != fixtures[3].ID || lastID != fixtures[3].ID {
		t.Fatalf("ReadSince(cursor 3) = (%+v, %q), want [4] last=4", got, lastID)
	}
	if _, _, err = log.ReadSince(ctx, hooks.Since{Cursor: "01ZZZZZZZZZZZZZZZZZZZZZZZZ"}); !errors.Is(err, hooks.ErrUnknownCursor) {
		t.Fatalf("ReadSince(unknown) err = %v, want ErrUnknownCursor", err)
	}
}
