package cache

import (
	"context"
	"testing"

	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/source"
)

// Catches an upgrade blanking the remote warm start, and the new build reusing
// a cursor or rows it did not write instead of re-enumerating.
func TestRemoteInitialAcrossBuilds(t *testing.T) {
	ctx := context.Background()
	store := New(t.TempDir(), "project", "remote", "account")
	item := model.Item{Ref: model.Ref{Source: "remote", ID: "A"}, Title: "A", Version: "v1"}
	previous := build
	t.Cleanup(func() { build = previous })
	build = "old"
	if _, err := store.RemoteRefresh(ctx, func(source.Cursor) (source.Delta, error) {
		return source.Delta{Items: []model.Item{item}, Coverage: source.Complete, Cursor: source.Cursor{Value: "old-cursor"}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	build = "new"
	initial, err := store.RemoteInitial(ctx)
	if err != nil || len(initial.Items) != 1 || initial.Cursor.Value != "" || initial.Coverage != source.Unknown {
		t.Fatalf("upgrade warm start: %+v %v", initial, err)
	}
	var cursor source.Cursor
	refreshed, err := store.RemoteRefresh(ctx, func(c source.Cursor) (source.Delta, error) {
		cursor = c
		return source.Delta{Coverage: source.Complete, Cursor: source.Cursor{Value: "new-cursor"}}, nil
	})
	if err != nil || cursor.Value != "" || len(refreshed.Items) != 0 {
		t.Fatalf("refresh reused another build's state: cursor=%+v %+v %v", cursor, refreshed, err)
	}
}

// Catches a remote row schema bump failing to invalidate an older cache written
// by the bare build string, or losing the warm start on first open.
func TestRemoteRowVersionBumpRefetchesOnce(t *testing.T) {
	ctx := context.Background()
	store := New(t.TempDir(), "project", "remote", "account")
	item := model.Item{Ref: model.Ref{Source: "remote", ID: "A"}, Title: "A", Version: "v1"}
	if _, err := store.RemoteRefresh(ctx, func(source.Cursor) (source.Delta, error) {
		return source.Delta{Items: []model.Item{item}, Coverage: source.Complete, Cursor: source.Cursor{Value: "c1"}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	// Simulate a pre-upgrade cache written with an older row version (":v2").
	db, err := store.open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, `UPDATE remote_state SET build=? WHERE id=1`, build+":v2"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	initial, err := store.RemoteInitial(ctx)
	if err != nil || len(initial.Items) != 1 || initial.Cursor.Value != "" {
		t.Fatalf("pre-upgrade warm start: %+v %v", initial, err)
	}
	var seenCursor source.Cursor
	if _, err = store.RemoteRefresh(ctx, func(c source.Cursor) (source.Delta, error) {
		seenCursor = c
		return source.Delta{Items: []model.Item{item}, Coverage: source.Complete, Cursor: source.Cursor{Value: "c2"}}, nil
	}); err != nil || seenCursor.Value != "" {
		t.Fatalf("expected full refetch after row version bump: cursor=%+v err=%v", seenCursor, err)
	}
	// Second refresh reuses the new cursor.
	if _, err = store.RemoteRefresh(ctx, func(c source.Cursor) (source.Delta, error) {
		seenCursor = c
		return source.Delta{Items: []model.Item{item}, Coverage: source.Complete, Cursor: source.Cursor{Value: "c2"}}, nil
	}); err != nil || seenCursor.Value != "c2" {
		t.Fatalf("second refresh did not reuse cursor: cursor=%+v err=%v", seenCursor, err)
	}
}

// Catches a moved Jira issue or renamed Linear team key leaving a stale or
// archived duplicate row in RemoteObserve or source.Merge.
func TestRemoteObserveAndMergeReplaceByStableID(t *testing.T) {
	ctx := context.Background()
	store := New(t.TempDir(), "project", "remote", "account")
	oldJira := model.Item{Ref: model.Ref{Source: "jira", ID: "KAN-1"}, Title: "One", Version: "v1", Fields: map[string]any{"id": "10001"}}
	oldLin := model.Item{Ref: model.Ref{Source: "lin", ID: "OLD-1"}, Title: "Lin", Version: "v1", Fields: map[string]any{"uuid": "u-1"}}
	if _, err := store.RemoteRefresh(ctx, func(source.Cursor) (source.Delta, error) {
		return source.Delta{
			Items:    []model.Item{oldJira, oldLin},
			Coverage: source.Partial,
			Stale:    map[model.Ref]bool{oldJira.Ref: true},
			Archived: map[model.Ref]bool{oldLin.Ref: true},
		}, nil
	}); err != nil {
		t.Fatal(err)
	}

	movedJira := model.Item{Ref: model.Ref{Source: "jira", ID: "MOVED-72"}, Title: "One", Version: "v2", Fields: map[string]any{"id": "10001"}}
	ok, err := store.RemoteObserve(ctx, movedJira.Ref, &movedJira)
	if err != nil || !ok {
		t.Fatalf("RemoteObserve(movedJira): ok=%v err=%v", ok, err)
	}
	movedLin := model.Item{Ref: model.Ref{Source: "lin", ID: "NEW-1"}, Title: "Lin", Version: "v2", Fields: map[string]any{"uuid": "u-1", "archived": false}}
	ok, err = store.RemoteObserve(ctx, movedLin.Ref, &movedLin)
	if err != nil || !ok {
		t.Fatalf("RemoteObserve(movedLin): ok=%v err=%v", ok, err)
	}

	cached, err := store.RemoteCached(ctx)
	if err != nil || len(cached.Items) != 2 || cached.Items[0].Ref != movedJira.Ref || cached.Items[1].Ref != movedLin.Ref {
		t.Fatalf("RemoteCached after moves: %+v %v", cached.Items, err)
	}
	if cached.Stale[oldJira.Ref] || cached.Stale[movedJira.Ref] || cached.Archived[oldLin.Ref] || cached.Archived[movedLin.Ref] {
		t.Fatalf("stale/archived leaked old refs: stale=%v archived=%v", cached.Stale, cached.Archived)
	}
}
