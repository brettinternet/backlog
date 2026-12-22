package cache

import (
	"bytes"
	"context"
	"encoding/gob"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Catches schema-1 activity caches failing to trigger a clean rebuild after
// activitySchema bumped to 2 with per-file entries.
func TestActivitySchemaRebuild(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := NewActivity(dir, "/repo/.git")
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	// Write a legacy schema-1 snapshot directly to disk.
	type legacyCommit struct {
		Hash        string
		AuthorTime  time.Time
		AuthorName  string
		AuthorEmail string
		Added       int
		Removed     int
	}
	type legacySnapshot struct {
		Schema  int
		Branch  string
		Head    string
		Since   time.Time
		Partial bool
		Reason  string
		Commits []legacyCommit
	}
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(legacySnapshot{
		Schema: 1,
		Branch: "main",
		Head:   "abc123",
		Since:  since,
		Commits: []legacyCommit{{
			Hash:       "abc123",
			AuthorTime: since.Add(time.Hour),
			Added:      10,
			Removed:    2,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(store.Path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.Path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, ok := store.Read(); ok {
		t.Fatal("Read() accepted schema-1 cache; must return ok=false to force rebuild")
	}

	refreshed := false
	snap, err := store.SingleFlight(context.Background(), "main", "abc123", since, func(prev ActivitySnapshot, hasPrev bool) (ActivitySnapshot, bool, error) {
		if hasPrev {
			t.Errorf("SingleFlight passed hasPrev=true for schema-1 cache: %+v", prev)
		}
		refreshed = true
		return ActivitySnapshot{
			Branch: "main",
			Head:   "abc123",
			Since:  since,
			Commits: []ActivityCommit{{
				Hash:       "abc123",
				AuthorTime: since.Add(time.Hour),
				Added:      10,
				Removed:    2,
				Files:      []ActivityFile{{Path: "internal/stats/activity.go", Added: 10, Removed: 2}},
			}},
		}, true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !refreshed || snap.Schema != 2 || len(snap.Commits) != 1 || len(snap.Commits[0].Files) != 1 {
		t.Fatalf("rebuilt snap = %+v (refreshed=%v)", snap, refreshed)
	}

	// Reload from disk: schema-2 snapshot must round-trip with Files intact.
	reloaded, ok := store.Read()
	if !ok || !reloaded.Covers("main", "abc123", since) {
		t.Fatalf("reloaded = %+v (ok=%v)", reloaded, ok)
	}
	if len(reloaded.Commits) != 1 || len(reloaded.Commits[0].Files) != 1 || reloaded.Commits[0].Files[0].Path != "internal/stats/activity.go" {
		t.Fatalf("reloaded files = %+v", reloaded.Commits)
	}
}
