// Package model defines source-independent backlog items and edits.
package model

import (
	"strings"
	"time"

	"golang.org/x/text/cases"
)

type Ref struct {
	Source string `json:"source"`
	ID     string `json:"id"`
}
type StatusCategory string

const (
	Backlog  StatusCategory = "backlog"
	Todo     StatusCategory = "todo"
	Active   StatusCategory = "active"
	Done     StatusCategory = "done"
	Canceled StatusCategory = "canceled"
)

// Open reports a backlog, todo, or active category: work not yet finished.
func (c StatusCategory) Open() bool { return c == Backlog || c == Todo || c == Active }

// TitleKey normalizes a title for duplicate detection: Unicode case-folded,
// trimmed, and inner whitespace collapsed to one space (design.md D33).
func TitleKey(title string) string {
	return strings.Join(strings.Fields(cases.Fold().String(title)), " ")
}

// StatusChoice is one status key a source accepts, with its category.
// Default marks the source's own pick when start or done is ambiguous.
type StatusChoice struct {
	Key      string
	Category StatusCategory
	Default  bool
}

type Priority string

const (
	Urgent Priority = "urgent"
	High   Priority = "high"
	Medium Priority = "medium"
	Low    Priority = "low"
)

type EdgeKind string

const (
	Parent      EdgeKind = "parent"
	BlockedBy   EdgeKind = "blocked_by"
	Related     EdgeKind = "related"
	DuplicateOf EdgeKind = "duplicate_of"
)

type Edge struct {
	Kind   EdgeKind
	Target Ref
}
type Criterion struct {
	Text     string `json:"text"`
	Checked  bool   `json:"checked"`
	Evidence string `json:"evidence,omitempty"`
}

const humanStepPrefix = "human:"

// IsHumanStep reports whether a checklist entry's trimmed text starts with
// "Human:" (case-insensitive), marking a step a person must complete before
// automated work continues (design.md D47).
func IsHumanStep(text string) bool {
	trimmed := strings.TrimSpace(text)
	return len(trimmed) >= len(humanStepPrefix) && strings.EqualFold(trimmed[:len(humanStepPrefix)], humanStepPrefix)
}

// HasUncheckedHumanStep reports whether item has any unchecked acceptance
// criterion or definition-of-done entry that is a human step (design.md D47).
func HasUncheckedHumanStep(item Item) bool {
	for _, c := range item.Criteria {
		if !c.Checked && IsHumanStep(c.Text) {
			return true
		}
	}
	for _, c := range item.DoD {
		if !c.Checked && IsHumanStep(c.Text) {
			return true
		}
	}
	return false
}

type Comment struct {
	Time         time.Time
	Author, Body string
}

// Activity is one change a provider recorded on an item, by anyone: a label,
// assignee, or status change, or a cross-reference. ID is the provider's own,
// stable across reads.
type Activity struct {
	ID, Actor, Summary, Detail string
	Time                       time.Time
}
type Item struct {
	Project                              string // Present in composed workspace views, never written to providers.
	Ref                                  Ref
	Title, Type, Status                  string
	Category                             StatusCategory
	Priority                             Priority
	Rank                                 string
	Assignees, Labels                    []string
	Milestone, Due                       string
	Sprint                               string // Stable provider key; resolve state through a Sprint catalog.
	Parent                               *Ref
	Children, BlockedBy, Blocks, Related []Ref
	DuplicateOf                          *Ref
	Edges                                []Edge
	Refs, Files                          []string
	Description                          string
	Criteria, DoD                        []Criterion
	Plan, Notes, Summary                 string
	Comments                             []Comment
	Created, Updated                     time.Time
	// Started and Closed are optional provider timestamps read by stats only.
	// Zero when unknown; excluded from item versions and the frozen JSON shape.
	Started, Closed time.Time `json:",omitzero"`
	URL, Version    string
	Fields          map[string]any
	// Names maps opaque Status, Assignees and Sprint values to provider display
	// names. Display only: queries, @me, claims and writes use the values.
	Names map[string]string
}

// SprintState is the sprint's own lifecycle, not the item's. Providers report
// it in a catalog refreshed every sync, because it changes without bumping
// any issue's updated time.
type SprintState string

const (
	SprintActive SprintState = "active"
	SprintFuture SprintState = "future"
	SprintClosed SprintState = "closed"
)

// Sprint is one catalog entry: a Linear cycle or a Jira sprint.
type Sprint struct {
	Key    string      `json:"key"`
	Name   string      `json:"name"`
	State  SprintState `json:"state"`
	Start  time.Time   `json:"start,omitzero"`
	End    time.Time   `json:"end,omitzero"`
	Source string      `json:"source"`
}

// Capabilities is deny-by-default: absent operations are unavailable.
type Capabilities map[Operation]bool

func (c Capabilities) Allows(op Operation) bool { return c[op] }

type Operation string

const (
	Batch            Operation = "batch"
	Create           Operation = "create"
	Archive          Operation = "archive"
	Unarchive        Operation = "unarchive"
	Set              Operation = "set"
	Add              Operation = "add"
	Remove           Operation = "remove"
	Unset            Operation = "unset"
	ReplaceSection   Operation = "replace-section"
	AppendNote       Operation = "append-note"
	AppendComment    Operation = "append-comment"
	CheckCriterion   Operation = "check-criterion"
	UncheckCriterion Operation = "uncheck-criterion"
	AddCriterion     Operation = "add-criterion"
	RemoveCriterion  Operation = "remove-criterion"
	SetCriterion     Operation = "set-criterion"
	Restore          Operation = "restore"
	// Delete undoes a create on a source without archive. Only engine undo
	// sends it. Apply returns an item without a version when it deleted the
	// item, or the item it kept instead.
	Delete Operation = "delete"
	// ReadActivity is read-only: the source implements source.ActivityReader.
	ReadActivity Operation = "read-activity"
)

// Mutation targets a field or section. Index is one-based. Apply binds an
// inverse to the resulting version; it cannot overwrite subsequent edits.
type Mutation struct {
	Ref             Ref
	ExpectedVersion string
	// ExpectedSprint is the sprint key the caller observed ("" for none).
	// Versions exclude the sprint (D31), so sprint writes check it instead.
	ExpectedSprint *string
	Confirmed      bool // Explicit acknowledgement for destructive provider replacements.
	Op             Operation
	Field          string
	Value          any
	Section, Text  string
	Index          int
	Evidence       *string    // nil preserves evidence on check; uncheck always removes it
	Changes        []Mutation // atomic same-item Batch
	Comment        Comment
	Original       []byte // only for a version-bound Restore returned by the codec
	Item           *Item  // template for Create; the source allocates its ID
}
