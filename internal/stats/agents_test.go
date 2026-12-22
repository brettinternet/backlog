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

// Catches regressions in D49 independent-session verification for Agents stats:
// attributing each checked non-Human entry's latest evidence write, rejecting
// implementing/claiming/transfer-receiving sessions and unattributed transfers,
// excluding non-current proof items, marking partial while proof state loads,
// and merging across workspace projects.
func TestAgentsIndependent(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	ref := func(id string) model.Ref { return model.Ref{Source: "tasks", ID: id} }
	w, err := NewWindow(base, 4*7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	evOK := "ran abc123: go test ./..."
	events := []AgentEvent{
		// BL-1: impl acquired & moved active; verifier wrote both criteria & dod evidence -> independent.
		{Type: "claim.acquired", Time: base, Ref: ref("BL-1"), SessionID: "impl-1", SessionAgent: "claude"},
		{Type: "item.updated", Time: base.Add(10 * time.Minute), Ref: ref("BL-1"), SessionID: "impl-1", SessionAgent: "claude", FromCategory: model.Todo, ToCategory: model.Active},
		{
			Type: "item.updated", Time: base.Add(20 * time.Minute), Ref: ref("BL-1"), SessionID: "ver-1", SessionAgent: "codex",
			Changed: []string{"criteria", "dod"},
			CriteriaChange: &CriterionChange{
				From: []model.Criterion{{Text: "Tests pass", Checked: false}},
				To:   []model.Criterion{{Text: "Tests pass", Checked: true, Evidence: evOK}},
			},
			DoDChange: &CriterionChange{
				From: []model.Criterion{{Text: "CI green", Checked: false}},
				To:   []model.Criterion{{Text: "CI green", Checked: true, Evidence: evOK}},
			},
		},
		{Type: "item.updated", Time: base.Add(30 * time.Minute), Ref: ref("BL-1"), SessionID: "impl-1", SessionAgent: "claude", FromCategory: model.Active, ToCategory: model.Done},

		// BL-2: impl wrote its own evidence -> NOT independent.
		{Type: "claim.acquired", Time: base, Ref: ref("BL-2"), SessionID: "impl-2", SessionAgent: "claude"},
		{
			Type: "item.updated", Time: base.Add(10 * time.Minute), Ref: ref("BL-2"), SessionID: "impl-2", SessionAgent: "claude",
			Changed: []string{"criteria"},
			CriteriaChange: &CriterionChange{
				From: []model.Criterion{{Text: "Works", Checked: false}},
				To:   []model.Criterion{{Text: "Works", Checked: true, Evidence: evOK}},
			},
		},
		{Type: "item.updated", Time: base.Add(20 * time.Minute), Ref: ref("BL-2"), SessionID: "impl-2", SessionAgent: "claude", FromCategory: model.Active, ToCategory: model.Done},

		// BL-3: claim transferred to ver-3 -> ver-3 is an implementer, so NOT independent.
		{Type: "claim.acquired", Time: base, Ref: ref("BL-3"), SessionID: "sup-3", SessionAgent: "pi"},
		{Type: "claim.transferred", Time: base.Add(5 * time.Minute), Ref: ref("BL-3"), SessionID: "sup-3", SessionAgent: "pi", TransferTo: "ver-3"},
		{
			Type: "item.updated", Time: base.Add(10 * time.Minute), Ref: ref("BL-3"), SessionID: "ver-3", SessionAgent: "codex",
			Changed: []string{"criteria"},
			CriteriaChange: &CriterionChange{
				From: []model.Criterion{{Text: "Works", Checked: false}},
				To:   []model.Criterion{{Text: "Works", Checked: true, Evidence: evOK}},
			},
		},
		{Type: "item.updated", Time: base.Add(20 * time.Minute), Ref: ref("BL-3"), SessionID: "ver-3", SessionAgent: "codex", FromCategory: model.Active, ToCategory: model.Done},

		// BL-4: unattributed claim.transferred (empty TransferTo) -> NOT independent without Worklease.
		{Type: "claim.acquired", Time: base, Ref: ref("BL-4"), SessionID: "sup-4", SessionAgent: "pi"},
		{Type: "claim.transferred", Time: base.Add(5 * time.Minute), Ref: ref("BL-4"), SessionID: "sup-4", SessionAgent: "pi"},
		{
			Type: "item.updated", Time: base.Add(10 * time.Minute), Ref: ref("BL-4"), SessionID: "ver-4", SessionAgent: "codex",
			Changed: []string{"criteria"},
			CriteriaChange: &CriterionChange{
				From: []model.Criterion{{Text: "Works", Checked: false}},
				To:   []model.Criterion{{Text: "Works", Checked: true, Evidence: evOK}},
			},
		},
		{Type: "item.updated", Time: base.Add(20 * time.Minute), Ref: ref("BL-4"), SessionID: "sup-4", SessionAgent: "pi", FromCategory: model.Active, ToCategory: model.Done},

		// BL-5: proof is unproved -> excluded from Independent.Of.
		{Type: "claim.acquired", Time: base, Ref: ref("BL-5"), SessionID: "impl-5", SessionAgent: "claude"},
		{
			Type: "item.updated", Time: base.Add(10 * time.Minute), Ref: ref("BL-5"), SessionID: "ver-5", SessionAgent: "codex",
			Changed: []string{"criteria"},
			CriteriaChange: &CriterionChange{
				From: []model.Criterion{{Text: "Works", Checked: false}},
				To:   []model.Criterion{{Text: "Works", Checked: true, Evidence: evOK}},
			},
		},
		{Type: "item.updated", Time: base.Add(20 * time.Minute), Ref: ref("BL-5"), SessionID: "impl-5", SessionAgent: "claude", FromCategory: model.Active, ToCategory: model.Done},
	}

	matched := map[model.Ref]bool{
		ref("BL-1"): true, ref("BL-2"): true, ref("BL-3"): true, ref("BL-4"): true, ref("BL-5"): true,
	}
	checked := map[model.Ref][]CheckedEntry{
		ref("BL-1"): {
			{List: "criteria", Index: 0, Text: "Tests pass", Evidence: evOK},
			{List: "dod", Index: 0, Text: "CI green", Evidence: evOK},
		},
		ref("BL-2"): {{List: "criteria", Index: 0, Text: "Works", Evidence: evOK}},
		ref("BL-3"): {{List: "criteria", Index: 0, Text: "Works", Evidence: evOK}},
		ref("BL-4"): {{List: "criteria", Index: 0, Text: "Works", Evidence: evOK}},
		ref("BL-5"): {{List: "criteria", Index: 0, Text: "Works", Evidence: evOK}},
	}
	proof := &ProofInput{
		CriteriaSources: map[string]bool{"tasks": true},
		Items: map[model.Ref]ItemProofStatus{
			ref("BL-1"): ItemProofCurrent,
			ref("BL-2"): ItemProofCurrent,
			ref("BL-3"): ItemProofCurrent,
			ref("BL-4"): ItemProofCurrent,
			ref("BL-5"): ItemProofUnproved,
		},
	}

	samples, err := ComputeAgentsWithInputs(context.Background(), events, matched, nil, w, "studio", true, AgentInputs{
		Proof:          proof,
		CheckedEntries: checked,
	})
	if err != nil {
		t.Fatalf("ComputeAgentsWithInputs: %v", err)
	}
	panel := BuildAgents(samples)
	if panel.Status != StatusOK {
		t.Fatalf("status = %q reason = %q, want ok", panel.Status, panel.Reason)
	}
	if panel.Independent == nil || panel.Independent.Count != 1 || panel.Independent.Of != 4 {
		t.Fatalf("independent = %+v, want 1 of 4", panel.Independent)
	}

	// While proof state is loading, omit Independent and mark Agents partial.
	loading, err := ComputeAgentsWithInputs(context.Background(), events, matched, nil, w, "studio", true, AgentInputs{
		Proof: &ProofInput{
			CriteriaSources: map[string]bool{"tasks": true},
			Partial:         true,
			Reason:          "deriving proof state",
		},
		CheckedEntries: checked,
	})
	if err != nil {
		t.Fatalf("ComputeAgentsWithInputs(loading): %v", err)
	}
	loadingPanel := BuildAgents(loading)
	if loadingPanel.Status != StatusPartial || loadingPanel.Reason != "deriving proof state" {
		t.Fatalf("loading panel = %+v, want partial deriving proof state", loadingPanel)
	}
	if loadingPanel.Independent != nil {
		t.Fatalf("loading panel must omit Independent, got %+v", loadingPanel.Independent)
	}

	// Workspace merge sums Independent counts and propagates loading partial state.
	merged := MergeAgents("studio", samples, AgentSamples{
		Host: "studio", HasLog: true, Coordination: true,
		IndependentCount: 2, IndependentOf: 3,
	})
	if merged.Independent == nil || merged.Independent.Count != 3 || merged.Independent.Of != 7 {
		t.Fatalf("merged independent = %+v, want 3 of 7", merged.Independent)
	}
	mergedLoading := MergeAgents("studio", samples, loading)
	if mergedLoading.Status != StatusPartial || mergedLoading.Independent != nil {
		t.Fatalf("mergedLoading = %+v, want partial with nil Independent", mergedLoading)
	}
}

// Catches regressions in concurrent active claim reconstruction: overlapping
// claims, half-open release/acquire boundaries, bounded lapsed-claim caps so
// crashed sessions never leak across days, omission when coordination is
// disabled, and cross-project interval merging in workspaces.
func TestAgentsConcurrency(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	ref := func(id string) model.Ref { return model.Ref{Source: "tasks", ID: id} }
	w, err := NewWindow(base.Add(48*time.Hour), 4*7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	events := []AgentEvent{
		// BL-1: acquired at t+0, released at t+30m -> [0, 30m)
		{Type: "claim.acquired", Time: base, Ref: ref("BL-1"), SessionID: "s1", SessionAgent: "claude"},
		{Type: "claim.released", Time: base.Add(30 * time.Minute), Ref: ref("BL-1"), SessionID: "s1", SessionAgent: "claude"},

		// BL-2: acquired at t+10m, done at t+40m (unclosed, closed by done) -> [10m, 40m)
		{Type: "claim.acquired", Time: base.Add(10 * time.Minute), Ref: ref("BL-2"), SessionID: "s2", SessionAgent: "claude"},
		{Type: "item.updated", Time: base.Add(40 * time.Minute), Ref: ref("BL-2"), SessionID: "s2", SessionAgent: "claude", FromCategory: model.Active, ToCategory: model.Done},

		// BL-3: acquired at t+20m, transferred at t+25m (no new sample), released at t+50m -> [20m, 50m)
		{Type: "claim.acquired", Time: base.Add(20 * time.Minute), Ref: ref("BL-3"), SessionID: "sup", SessionAgent: "pi"},
		{Type: "claim.transferred", Time: base.Add(25 * time.Minute), Ref: ref("BL-3"), SessionID: "sup", SessionAgent: "pi", TransferTo: "s3"},
		{Type: "claim.released", Time: base.Add(50 * time.Minute), Ref: ref("BL-3"), SessionID: "s3", SessionAgent: "codex"},

		// BL-4: acquired at t+30m (BL-1 released at exact t+30m, so BL-1 is NOT active; BL-2, BL-3, BL-4 active -> 3).
		// Crashed session: never released or done -> capped at t+30m + 2h = t+2h30m.
		{Type: "claim.acquired", Time: base.Add(30 * time.Minute), Ref: ref("BL-4"), SessionID: "crashed", SessionAgent: "claude"},

		// BL-5: acquired 24h later -> BL-4 must have expired under LapsedClaimCap, so concurrency is 1, never 2!
		{Type: "claim.acquired", Time: base.Add(24 * time.Hour), Ref: ref("BL-5"), SessionID: "s5", SessionAgent: "claude"},
		{Type: "claim.released", Time: base.Add(24*time.Hour + 15*time.Minute), Ref: ref("BL-5"), SessionID: "s5", SessionAgent: "claude"},
	}

	samples, err := ComputeAgents(context.Background(), events, nil, nil, w, "studio", true)
	if err != nil {
		t.Fatalf("ComputeAgents: %v", err)
	}
	panel := BuildAgents(samples)
	// Samples at acquires:
	// t+0 (BL-1): 1
	// t+10m (BL-2): 2 (BL-1, BL-2)
	// t+20m (BL-3): 3 (BL-1, BL-2, BL-3)
	// t+30m (BL-4): 3 (BL-2, BL-3, BL-4; BL-1 released at t+30m)
	// t+24h (BL-5): 1 (BL-4 lapsed after 2h cap)
	// Sorted: [1, 1, 2, 3, 3] -> n=5, peak=3, p50=2 (idx 2), p85=3 (idx 4).
	if panel.Concurrency == nil {
		t.Fatal("concurrency = nil, want non-nil")
	}
	if panel.Concurrency.Peak != 3 || panel.Concurrency.P50 != 2 || panel.Concurrency.P85 != 3 || panel.Concurrency.N != 5 {
		t.Fatalf("concurrency = %+v, want peak=3 p50=2 p85=3 n=5", panel.Concurrency)
	}

	// Coordination disabled omits Concurrency.
	noCoord, err := ComputeAgents(context.Background(), events, nil, nil, w, "studio", false)
	if err != nil {
		t.Fatal(err)
	}
	noCoordPanel := BuildAgents(noCoord)
	if noCoordPanel.Concurrency != nil {
		t.Fatalf("concurrency without coordination = %+v, want nil", noCoordPanel.Concurrency)
	}

	// Workspace merge combines timestamped intervals across projects before reducing.
	p1, err := ComputeAgents(context.Background(), []AgentEvent{
		{Type: "claim.acquired", Time: base, Ref: ref("A-1"), SessionID: "sa"},
		{Type: "claim.released", Time: base.Add(30 * time.Minute), Ref: ref("A-1"), SessionID: "sa"},
	}, nil, nil, w, "studio", true)
	if err != nil {
		t.Fatal(err)
	}
	p2, err := ComputeAgents(context.Background(), []AgentEvent{
		{Type: "claim.acquired", Time: base.Add(10 * time.Minute), Ref: ref("B-1"), SessionID: "sb"},
		{Type: "claim.released", Time: base.Add(40 * time.Minute), Ref: ref("B-1"), SessionID: "sb"},
	}, nil, nil, w, "studio", true)
	if err != nil {
		t.Fatal(err)
	}
	merged := MergeAgents("studio", p1, p2)
	if merged.Concurrency == nil || merged.Concurrency.Peak != 2 || merged.Concurrency.N != 2 {
		t.Fatalf("workspace merged concurrency = %+v, want peak=2 n=2", merged.Concurrency)
	}
}

// Catches regressions in D47 human-step wait intervals: measuring waiting
// (human-step) until leaving human-step or closing, ignoring non-human-step
// waiting reasons, omitting when n == 0, and merging raw samples across
// workspaces.
func TestAgentsHumanWait(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	ref := func(id string) model.Ref { return model.Ref{Source: "tasks", ID: id} }
	w, err := NewWindow(base.Add(48*time.Hour), 4*7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	events := []AgentEvent{
		// BL-1: enters human-step wait, becomes ready 2h (7200s) later.
		{Type: "item.readiness", Time: base, Ref: ref("BL-1"), ReadinessFrom: "ready", ReadinessTo: "waiting", ReadinessReason: []string{"human-step"}},
		{Type: "item.readiness", Time: base.Add(2 * time.Hour), Ref: ref("BL-1"), ReadinessFrom: "waiting", ReadinessTo: "ready", ReadinessReason: []string{"candidate"}},

		// BL-2: enters human-step wait, closes directly into done 6h (21600s) later.
		{Type: "item.readiness", Time: base, Ref: ref("BL-2"), ReadinessFrom: "ready", ReadinessTo: "waiting", ReadinessReason: []string{"human-step"}},
		{Type: "item.updated", Time: base.Add(6 * time.Hour), Ref: ref("BL-2"), FromCategory: model.Active, ToCategory: model.Done},

		// BL-3: waiting for assignee (NOT human-step), ignored.
		{Type: "item.readiness", Time: base, Ref: ref("BL-3"), ReadinessFrom: "ready", ReadinessTo: "waiting", ReadinessReason: []string{"assignee"}},
		{Type: "item.readiness", Time: base.Add(10 * time.Hour), Ref: ref("BL-3"), ReadinessFrom: "waiting", ReadinessTo: "ready", ReadinessReason: []string{"candidate"}},

		// BL-4: enters human-step wait and never leaves in window -> not counted.
		{Type: "item.readiness", Time: base, Ref: ref("BL-4"), ReadinessFrom: "ready", ReadinessTo: "waiting", ReadinessReason: []string{"human-step"}},
	}

	samples, err := ComputeAgents(context.Background(), events, nil, nil, w, "studio", false)
	if err != nil {
		t.Fatalf("ComputeAgents: %v", err)
	}
	panel := BuildAgents(samples)
	if panel.HumanWait == nil || panel.HumanWait.N != 2 || *panel.HumanWait.P50 != 7200 || *panel.HumanWait.P85 != 21600 {
		t.Fatalf("humanWait = %+v, want n=2 p50=7200 p85=21600", panel.HumanWait)
	}

	// No completed human-step waits -> omitted.
	emptySamples, err := ComputeAgents(context.Background(), []AgentEvent{
		{Type: "item.readiness", Time: base, Ref: ref("BL-4"), ReadinessFrom: "ready", ReadinessTo: "waiting", ReadinessReason: []string{"human-step"}},
	}, nil, nil, w, "studio", true)
	if err != nil {
		t.Fatal(err)
	}
	if emptyPanel := BuildAgents(emptySamples); emptyPanel.HumanWait != nil {
		t.Fatalf("empty humanWait = %+v, want nil", emptyPanel.HumanWait)
	}

	// Workspace merge combines raw wait samples before percentiles.
	other, err := ComputeAgents(context.Background(), []AgentEvent{
		{Type: "item.readiness", Time: base, Ref: ref("B-1"), ReadinessFrom: "ready", ReadinessTo: "waiting", ReadinessReason: []string{"human-step"}},
		{Type: "item.readiness", Time: base.Add(1 * time.Hour), Ref: ref("B-1"), ReadinessFrom: "waiting", ReadinessTo: "ready"},
	}, nil, nil, w, "studio", true)
	if err != nil {
		t.Fatal(err)
	}
	// Merged samples: [3600, 7200, 21600] -> p50=7200, p85=21600, n=3.
	merged := MergeAgents("studio", samples, other)
	if merged.HumanWait == nil || merged.HumanWait.N != 3 || *merged.HumanWait.P50 != 7200 || *merged.HumanWait.P85 != 21600 {
		t.Fatalf("merged humanWait = %+v, want n=3 p50=7200 p85=21600", merged.HumanWait)
	}
}
