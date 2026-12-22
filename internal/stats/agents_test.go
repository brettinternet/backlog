package stats

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/model"
)

// Catches regressions in sessions-per-item percentiles, single-session share,
// claim-to-done per agent kind, handover vs claim.transferred, tui: -> person
// grouping, empty agent -> other, and pre-window claims having unknown duration.
func TestComputeAgentsCoreMetrics(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	ref := func(id string) model.Ref { return model.Ref{Source: "tasks", ID: id} }

	events := []AgentEvent{
		// BL-1: single claude session, acquired + done in 1h (3600s).
		{Type: "claim.acquired", Time: base, Ref: ref("BL-1"), SessionID: "s1", SessionAgent: "claude"},
		{Type: "item.updated", Time: base.Add(1 * time.Hour), Ref: ref("BL-1"), SessionID: "s1", SessionAgent: "claude", FromCategory: model.Active, ToCategory: model.Done},

		// BL-2: two sessions, handed over (s2 acquired and lapsed, s3 acquired and finished as claude).
		// Claim-to-done = first claim.acquired (base) to done (base+3h) = 10800s.
		{Type: "claim.acquired", Time: base, Ref: ref("BL-2"), SessionID: "s2", SessionAgent: "codex"},
		{Type: "claim.acquired", Time: base.Add(2 * time.Hour), Ref: ref("BL-2"), SessionID: "s3", SessionAgent: "claude"},
		{Type: "item.updated", Time: base.Add(3 * time.Hour), Ref: ref("BL-2"), SessionID: "s3", SessionAgent: "claude", FromCategory: model.Active, ToCategory: model.Done},

		// BL-3: two sessions with claim.transferred between them (NOT handed over), finished by codex in 2h (7200s).
		{Type: "claim.acquired", Time: base, Ref: ref("BL-3"), SessionID: "sup-1", SessionAgent: "pi"},
		{Type: "claim.transferred", Time: base.Add(10 * time.Minute), Ref: ref("BL-3"), SessionID: "sup-1", SessionAgent: "pi"},
		{Type: "item.updated", Time: base.Add(2 * time.Hour), Ref: ref("BL-3"), SessionID: "w-1", SessionAgent: "codex", FromCategory: model.Active, ToCategory: model.Done},

		// BL-4: TUI session (tui:...) grouped as person, single session, 30m (1800s).
		{Type: "claim.acquired", Time: base, Ref: ref("BL-4"), SessionID: "tui:abc123"},
		{Type: "item.updated", Time: base.Add(30 * time.Minute), Ref: ref("BL-4"), SessionID: "tui:abc123", FromCategory: model.Active, ToCategory: model.Done},

		// BL-5: claimed before window (no claim.acquired in window), finished by session with no agent kind -> other, claim time unknown.
		{Type: "item.updated", Time: base.Add(4 * time.Hour), Ref: ref("BL-5"), SessionID: "manual-1", FromCategory: model.Active, ToCategory: model.Done},

		// BL-6: claimed before window (claim.released before second session's claim.acquired), handed over, claim time unknown.
		{Type: "claim.released", Time: base.Add(10 * time.Minute), Ref: ref("BL-6"), SessionID: "old-s", SessionAgent: "pi"},
		{Type: "claim.acquired", Time: base.Add(20 * time.Minute), Ref: ref("BL-6"), SessionID: "new-s", SessionAgent: "pi"},
		{Type: "item.updated", Time: base.Add(1 * time.Hour), Ref: ref("BL-6"), SessionID: "new-s", SessionAgent: "pi", FromCategory: model.Active, ToCategory: model.Done},

		// BL-7: open item (never transitioned to done), ignored.
		{Type: "claim.acquired", Time: base, Ref: ref("BL-7"), SessionID: "s7", SessionAgent: "claude"},

		// BL-8: unmatched item, ignored.
		{Type: "claim.acquired", Time: base, Ref: ref("BL-8"), SessionID: "s8", SessionAgent: "claude"},
		{Type: "item.updated", Time: base.Add(10 * time.Minute), Ref: ref("BL-8"), SessionID: "s8", SessionAgent: "claude", FromCategory: model.Active, ToCategory: model.Done},
	}

	matched := map[model.Ref]bool{
		ref("BL-1"): true,
		ref("BL-2"): true,
		ref("BL-3"): true,
		ref("BL-4"): true,
		ref("BL-5"): true,
		ref("BL-6"): true,
		ref("BL-7"): true,
		ref("BL-9"): true, // closed via timeline with no local events
	}
	closedRefs := map[model.Ref]bool{
		ref("BL-9"): true,
	}

	w, err := NewWindow(base, 4*7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	samples, err := ComputeAgents(context.Background(), events, matched, closedRefs, w, "studio", true)
	if err != nil {
		t.Fatalf("ComputeAgents: %v", err)
	}
	panel := BuildAgents(samples)

	if panel.Status != StatusOK || panel.Host != "studio" {
		t.Fatalf("panel header = %+v, want status=ok host=studio", panel)
	}
	if panel.Closed != 7 || panel.Unknown != 1 {
		t.Fatalf("closed=%d unknown=%d, want 7 and 1", panel.Closed, panel.Unknown)
	}
	// Session counts for BL-1..BL-6: [1, 2, 2, 1, 1, 2] -> sorted [1,1,1,2,2,2].
	// p50 = idx 2 -> 1; p85 = idx 5 -> 2; single = 3/6 = 0.5.
	if panel.Sessions == nil || *panel.Sessions.P50 != 1 || *panel.Sessions.P85 != 2 || math.Abs(panel.Sessions.Single-0.5) > 1e-9 {
		t.Fatalf("sessions = %+v, want p50=1 p85=2 single=0.5", panel.Sessions)
	}
	// Handed over: BL-2 and BL-6 (NOT BL-3 which had claim.transferred), out of 6 items with events.
	if panel.HandedOver == nil || panel.HandedOver.Count != 2 || panel.HandedOver.Of != 6 {
		t.Fatalf("handedOver = %+v, want 2 of 6", panel.HandedOver)
	}

	byKind := map[string]AgentKind{}
	for _, k := range panel.Kinds {
		byKind[k.Agent] = k
	}
	// claude: 2 closed (BL-1: 3600s, BL-2: 10800s) -> p50=3600, p85=10800, n=2, unknown=0.
	if k := byKind["claude"]; k.Closed != 2 || k.ClaimToDone == nil || k.ClaimToDone.N != 2 || *k.ClaimToDone.P50 != 3600 || *k.ClaimToDone.P85 != 10800 || k.ClaimToDone.Unknown != 0 {
		t.Errorf("claude = %+v", k)
	}
	// codex: 1 closed (BL-3: 7200s).
	if k := byKind["codex"]; k.Closed != 1 || k.ClaimToDone == nil || k.ClaimToDone.N != 1 || *k.ClaimToDone.P50 != 7200 {
		t.Errorf("codex = %+v", k)
	}
	// person: 1 closed (BL-4: 1800s).
	if k := byKind["person"]; k.Closed != 1 || k.ClaimToDone == nil || k.ClaimToDone.N != 1 || *k.ClaimToDone.P50 != 1800 {
		t.Errorf("person = %+v", k)
	}
	// other: 1 closed (BL-5: claim time unknown).
	if k := byKind["other"]; k.Closed != 1 || k.ClaimToDone == nil || k.ClaimToDone.N != 0 || k.ClaimToDone.Unknown != 1 {
		t.Errorf("other = %+v", k)
	}
	// pi: 1 closed (BL-6: claim.released before claim.acquired -> claim time unknown).
	if k := byKind["pi"]; k.Closed != 1 || k.ClaimToDone == nil || k.ClaimToDone.N != 0 || k.ClaimToDone.Unknown != 1 {
		t.Errorf("pi = %+v", k)
	}
}

// Catches a project without coordination reporting claim metrics or a project
// with no event log leaking extra fields on an unavailable panel.
func TestComputeAgentsWithoutCoordinationAndNoLog(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	ref := model.Ref{Source: "tasks", ID: "BL-1"}
	events := []AgentEvent{
		{Type: "item.updated", Time: base, Ref: ref, SessionID: "s1", SessionAgent: "claude", FromCategory: model.Active, ToCategory: model.Done},
	}

	w, err := NewWindow(base, 4*7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	samples, err := ComputeAgents(context.Background(), events, map[model.Ref]bool{ref: true}, nil, w, "studio", false)
	if err != nil {
		t.Fatalf("ComputeAgents: %v", err)
	}
	panel := BuildAgents(samples)
	if panel.Status != StatusPartial || panel.Reason != "claim metrics unavailable" || panel.Host != "studio" {
		t.Fatalf("without coordination = %+v", panel)
	}
	if panel.HandedOver != nil {
		t.Errorf("HandedOver should be nil without coordination: %+v", panel.HandedOver)
	}
	if panel.Sessions == nil || *panel.Sessions.P50 != 1 || panel.Sessions.Single != 1 {
		t.Errorf("Sessions should still report without coordination: %+v", panel.Sessions)
	}
	if len(panel.Kinds) != 1 || panel.Kinds[0].Agent != "claude" || panel.Kinds[0].ClaimToDone != nil {
		t.Errorf("Kinds without coordination = %+v", panel.Kinds)
	}

	noLog := BuildAgents(AgentSamples{Host: "studio", HasLog: false})
	if noLog.Status != StatusUnavailable || noLog.Reason == "" {
		t.Fatalf("noLog = %+v, want unavailable", noLog)
	}
	raw, err := json.Marshal(noLog)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if len(m) != 2 || m["status"] != StatusUnavailable || m["reason"] == "" {
		t.Fatalf("unavailable JSON must carry only status and reason, got %s", raw)
	}
}

// Catches workspace merge averaging percentiles instead of merging raw samples.
func TestMergeAgentsWorkspace(t *testing.T) {
	t.Parallel()
	p1 := AgentSamples{
		Host: "studio", HasLog: true, Coordination: true,
		Closed: 1, SessionCounts: []int64{5}, SingleSession: 0,
		HandedOver: 1, ItemsWithEvents: 1,
		Kinds: map[string]*AgentKindSamples{
			"claude": {Agent: "claude", Closed: 1, ClaimSamples: []int64{10000}},
		},
	}
	p2 := AgentSamples{
		Host: "studio", HasLog: true, Coordination: true,
		Closed: 3, SessionCounts: []int64{1, 1, 1}, SingleSession: 3,
		HandedOver: 0, ItemsWithEvents: 3,
		Kinds: map[string]*AgentKindSamples{
			"claude": {Agent: "claude", Closed: 3, ClaimSamples: []int64{100, 200, 300}},
		},
	}

	panel := MergeAgents("studio", p1, p2)
	if panel.Status != StatusOK || panel.Closed != 4 {
		t.Fatalf("merged = %+v", panel)
	}
	if *panel.Sessions.P50 != 1 || *panel.Sessions.P85 != 5 || math.Abs(panel.Sessions.Single-0.75) > 1e-9 {
		t.Fatalf("merged sessions = %+v, want p50=1 p85=5 single=0.75", panel.Sessions)
	}
	if panel.HandedOver.Count != 1 || panel.HandedOver.Of != 4 {
		t.Fatalf("merged handedOver = %+v, want 1 of 4", panel.HandedOver)
	}
	// Merged claude samples: [100, 200, 300, 10000] -> p50=200, p85=10000.
	if len(panel.Kinds) != 1 || *panel.Kinds[0].ClaimToDone.P50 != 200 || *panel.Kinds[0].ClaimToDone.P85 != 10000 {
		t.Fatalf("merged kinds = %+v", panel.Kinds)
	}
}
