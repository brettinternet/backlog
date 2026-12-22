package cache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/gob"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/brettinternet/backlog/internal/filelock"
)

const activitySchema = 2

// ActivityFile is one touched file path and its line counts from git log --numstat.
// Binary files are retained with Added: 0, Removed: 0 so area commit counts stay accurate.
type ActivityFile struct {
	Path    string
	Added   int
	Removed int
}

// ActivityCommit is one cached non-merge commit row from git log --numstat.
type ActivityCommit struct {
	Hash        string
	AuthorTime  time.Time
	AuthorName  string
	AuthorEmail string
	Added       int
	Removed     int
	Files       []ActivityFile
}

// ActivitySnapshot is one disposable cached activity read for a repository's
// default branch at Head, covering commits back to Since.
type ActivitySnapshot struct {
	Schema  int
	Branch  string
	Head    string
	Since   time.Time
	Partial bool
	Reason  string
	Commits []ActivityCommit
}

// Covers reports whether s satisfies a request for branch at head covering
// wantSince without needing a new Git read.
func (s ActivitySnapshot) Covers(branch, head string, wantSince time.Time) bool {
	if s.Schema != activitySchema || s.Head == "" || head == "" {
		return false
	}
	if s.Branch != branch || s.Head != head {
		return false
	}
	return !s.Since.IsZero() && !wantSince.Before(s.Since)
}

// ActivityStore persists a repository's default-branch Git activity in the
// disposable XDG cache, keyed by repository commonDir, with cross-process
// single-flight locking on refresh.
type ActivityStore struct {
	Path string
}

// NewActivity returns the disposable cache store for one repository's activity.
func NewActivity(root, commonDir string) ActivityStore {
	if root == "" || commonDir == "" {
		return ActivityStore{}
	}
	return ActivityStore{
		Path: filepath.Join(
			root,
			"activity",
			fmt.Sprintf("%x.gob", sha256.Sum256([]byte(filepath.Clean(commonDir)))),
		),
	}
}

// Read loads the cached activity snapshot without taking the refresh lock.
// Because writes replace the file atomically via WriteFile, readers never see
// partial bytes. A missing, corrupt, or older-schema file returns ok=false.
func (s ActivityStore) Read() (ActivitySnapshot, bool) {
	if s.Path == "" {
		return ActivitySnapshot{}, false
	}
	data, err := os.ReadFile(s.Path)
	if err != nil {
		return ActivitySnapshot{}, false
	}
	var snap ActivitySnapshot
	if err := gob.NewDecoder(bytes.NewReader(data)).Decode(&snap); err != nil {
		return ActivitySnapshot{}, false
	}
	if snap.Schema != activitySchema || snap.Head == "" {
		return ActivitySnapshot{}, false
	}
	return snap, true
}

// Write atomically replaces the cached activity file. Errors are ignored by
// callers when treating the cache as disposable.
func (s ActivityStore) Write(snap ActivitySnapshot) error {
	if s.Path == "" {
		return nil
	}
	snap.Schema = activitySchema
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(snap); err != nil {
		return err
	}
	return WriteFile(s.Path, buf.Bytes())
}

// SingleFlight ensures at most one process refreshes activity for the
// repository at a time. Warm hits covering (branch, head, wantSince) return
// without taking the lock. When refresh returns save=true, the new snapshot is
// written atomically before releasing the lock.
func (s ActivityStore) SingleFlight(
	ctx context.Context,
	branch, head string,
	wantSince time.Time,
	refresh func(prev ActivitySnapshot, hasPrev bool) (next ActivitySnapshot, save bool, err error),
) (ActivitySnapshot, error) {
	if prev, ok := s.Read(); ok && prev.Covers(branch, head, wantSince) {
		return prev, nil
	}
	if s.Path == "" {
		next, _, err := refresh(ActivitySnapshot{}, false)
		return next, err
	}
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o700); err != nil {
		next, _, refreshErr := refresh(ActivitySnapshot{}, false)
		return next, refreshErr
	}
	lockFile, err := os.OpenFile(s.Path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		next, _, refreshErr := refresh(ActivitySnapshot{}, false)
		return next, refreshErr
	}
	defer func() {
		_ = filelock.Unlock(lockFile)
		_ = lockFile.Close()
	}()
	if err := filelock.Lock(ctx, lockFile); err != nil {
		return ActivitySnapshot{}, err
	}
	prev, ok := s.Read()
	if ok && prev.Covers(branch, head, wantSince) {
		return prev, nil
	}
	next, save, err := refresh(prev, ok)
	if err != nil {
		return ActivitySnapshot{}, err
	}
	if save && next.Head != "" {
		next.Schema = activitySchema
		_ = s.Write(next)
	}
	return next, nil
}
