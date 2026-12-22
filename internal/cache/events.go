package cache

import (
	"bytes"
	"crypto/sha256"
	"encoding/gob"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const eventSegmentSchema = 1

// AgentEvent is the minimal cached projection of one rotated event-log line
// needed for Agents stats aggregation (design.md D22, D48).
type AgentEvent struct {
	Type         string
	Time         time.Time
	Source       string
	ID           string
	SessionID    string
	SessionAgent string
	FromStatus   string
	ToStatus     string
	FromCategory string
	ToCategory   string
}

// EventSegmentSnapshot is one disposable cached summary of a rotated .jsonl
// event-log segment, validated by platform file identity, size, and schema.
type EventSegmentSnapshot struct {
	Schema   int
	Identity string
	Size     int64
	MinTime  time.Time
	MaxTime  time.Time
	Events   []AgentEvent
}

// EventSegmentStore persists extracted AgentEvents for one rotated event-log
// segment in the disposable XDG cache (design.md D22).
type EventSegmentStore struct {
	Path string
}

// NewEventSegment returns the disposable cache store for one rotated segment.
func NewEventSegment(root, project, segmentName string) EventSegmentStore {
	if root == "" || project == "" || segmentName == "" {
		return EventSegmentStore{}
	}
	return EventSegmentStore{
		Path: filepath.Join(
			root,
			"projects",
			fmt.Sprintf("%x", sha256.Sum256([]byte(project))),
			"events",
			fmt.Sprintf("%x.gob", sha256.Sum256([]byte(segmentName))),
		),
	}
}

// Read loads the cached segment snapshot if the on-disk file identity, size,
// and schema match segmentPath. Any mismatch or corruption returns ok=false.
func (s EventSegmentStore) Read(segmentPath string) (EventSegmentSnapshot, bool) {
	if s.Path == "" || segmentPath == "" {
		return EventSegmentSnapshot{}, false
	}
	ident, err := FileIdentity(segmentPath)
	if err != nil {
		return EventSegmentSnapshot{}, false
	}
	info, err := os.Stat(segmentPath)
	if err != nil {
		return EventSegmentSnapshot{}, false
	}
	data, err := os.ReadFile(s.Path)
	if err != nil {
		return EventSegmentSnapshot{}, false
	}
	var snap EventSegmentSnapshot
	if err := gob.NewDecoder(bytes.NewReader(data)).Decode(&snap); err != nil {
		return EventSegmentSnapshot{}, false
	}
	if snap.Schema != eventSegmentSchema || snap.Identity != ident || snap.Size != info.Size() {
		return EventSegmentSnapshot{}, false
	}
	return snap, true
}

// Write atomically replaces the cached segment file, stamping segmentPath's
// current file identity and size. Errors are ignored by callers when treating
// the cache as disposable.
func (s EventSegmentStore) Write(segmentPath string, snap EventSegmentSnapshot) error {
	if s.Path == "" || segmentPath == "" {
		return nil
	}
	ident, err := FileIdentity(segmentPath)
	if err != nil {
		return err
	}
	info, err := os.Stat(segmentPath)
	if err != nil {
		return err
	}
	snap.Schema = eventSegmentSchema
	snap.Identity = ident
	snap.Size = info.Size()
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(snap); err != nil {
		return err
	}
	return WriteFile(s.Path, buf.Bytes())
}
