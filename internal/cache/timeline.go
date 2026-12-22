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

const timelineSchema = 2

// TimelineTransition records one committed status entry for an item.
type TimelineTransition struct {
	Time   time.Time
	Status string
}

// TimelineItem holds an item's committed transitions and the last seen
// committed status and updated timestamp for incremental merges.
type TimelineItem struct {
	Transitions []TimelineTransition
	LastStatus  string
	LastUpdated time.Time
}

// TimelineSnapshot is one disposable cached timeline for a source at Head.
type TimelineSnapshot struct {
	Schema  int
	Head    string
	Since   time.Time
	Partial bool
	Reason  string
	Items   map[string]TimelineItem
}

// TimelineStore persists a source's Git status timeline in the disposable XDG
// cache, keyed by project, source ID, and source path, with cross-process
// single-flight locking on refresh.
type TimelineStore struct {
	Path string
}

// NewTimeline returns the disposable cache store for one source's timeline.
func NewTimeline(root, project, source, path string) TimelineStore {
	if root == "" {
		return TimelineStore{}
	}
	return TimelineStore{
		Path: filepath.Join(
			root,
			"projects",
			fmt.Sprintf("%x", sha256.Sum256([]byte(project))),
			"timelines",
			fmt.Sprintf("%x.gob", sha256.Sum256([]byte(source+"\x00"+path))),
		),
	}
}

// Read loads the cached timeline without taking the refresh lock. Because
// writes replace the file atomically via WriteFile, readers never see partial
// bytes. A missing, corrupt, or older-schema file returns ok=false.
func (s TimelineStore) Read() (TimelineSnapshot, bool) {
	if s.Path == "" {
		return TimelineSnapshot{}, false
	}
	data, err := os.ReadFile(s.Path)
	if err != nil {
		return TimelineSnapshot{}, false
	}
	var snap TimelineSnapshot
	if err := gob.NewDecoder(bytes.NewReader(data)).Decode(&snap); err != nil {
		return TimelineSnapshot{}, false
	}
	if snap.Schema != timelineSchema || snap.Head == "" {
		return TimelineSnapshot{}, false
	}
	if snap.Items == nil {
		snap.Items = map[string]TimelineItem{}
	}
	return snap, true
}

// Write atomically replaces the cached timeline file. Errors are ignored by
// callers when treating the cache as disposable.
func (s TimelineStore) Write(snap TimelineSnapshot) error {
	if s.Path == "" {
		return nil
	}
	snap.Schema = timelineSchema
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(snap); err != nil {
		return err
	}
	return WriteFile(s.Path, buf.Bytes())
}

// SingleFlight ensures at most one process refreshes the timeline for head at
// a time. Warm hits at head return without taking the lock. When refresh
// returns save=true, the new snapshot is written atomically before releasing
// the lock.
func (s TimelineStore) SingleFlight(ctx context.Context, head string, refresh func(prev TimelineSnapshot, hasPrev bool) (next TimelineSnapshot, save bool, err error)) (TimelineSnapshot, error) {
	if head != "" {
		if prev, ok := s.Read(); ok && prev.Head == head {
			return prev, nil
		}
	}
	if s.Path == "" {
		next, _, err := refresh(TimelineSnapshot{}, false)
		return next, err
	}
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o700); err != nil {
		next, _, refreshErr := refresh(TimelineSnapshot{}, false)
		return next, refreshErr
	}
	lockFile, err := os.OpenFile(s.Path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		next, _, refreshErr := refresh(TimelineSnapshot{}, false)
		return next, refreshErr
	}
	defer func() {
		_ = filelock.Unlock(lockFile)
		_ = lockFile.Close()
	}()
	if err := filelock.Lock(ctx, lockFile); err != nil {
		return TimelineSnapshot{}, err
	}
	prev, ok := s.Read()
	if ok && head != "" && prev.Head == head {
		return prev, nil
	}
	next, save, err := refresh(prev, ok)
	if err != nil {
		return TimelineSnapshot{}, err
	}
	if save && next.Head != "" {
		_ = s.Write(next)
	}
	return next, nil
}
