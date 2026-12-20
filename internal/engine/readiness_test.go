package engine_test

import (
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
)

func ref(id string) model.Ref   { return model.Ref{Source: "tasks", ID: id} }
func item(id string) model.Item { return model.Item{Ref: ref(id), Category: model.Todo} }
func input(items ...model.Item) engine.Input {
	return engine.Input{Items: items, Config: project.ReadyConfig{Statuses: []string{"todo"}, SatisfiedBy: []string{"done", "canceled"}, SkipContainers: true}, Me: map[string]string{"tasks": "@me"}}
}
func explanation(result engine.Result, id string) engine.Explanation {
	for _, e := range result.Items {
		if e.Ref == ref(id) {
			return e
		}
	}
	panic(id)
}

// Prevent unsafe next-item selection when blockers, ownership, or cached
// references are unresolved; a known blocker must not be masked by unknowns.
func TestReadiness(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		change  func(*engine.Input)
		state   engine.Readiness
		reasons []string
	}{
		{"candidate", func(*engine.Input) {}, engine.Ready, []string{"candidate"}},
		{"status", func(in *engine.Input) { in.Items[0].Category = model.Active }, engine.Ineligible, []string{"status"}},
		{"archived", func(in *engine.Input) { in.Archived = map[model.Ref]bool{ref("BL-1"): true} }, engine.Ineligible, []string{"archived"}},
		{"missing", func(in *engine.Input) { in.Items[0].BlockedBy = []model.Ref{ref("BL-99")} }, engine.Unknown, []string{"blocker-unknown"}},
		{"stale", func(in *engine.Input) {
			in.Items[0].BlockedBy = []model.Ref{ref("BL-2")}
			in.Stale = map[model.Ref]bool{ref("BL-2"): true}
		}, engine.Unknown, []string{"blocker-unknown"}},
		{"blocker beats unknown", func(in *engine.Input) { in.Items[0].BlockedBy = []model.Ref{ref("BL-2"), ref("BL-99")} }, engine.Blocked, []string{"blocker", "blocker-unknown"}},
		{"done", func(in *engine.Input) {
			in.Items[0].BlockedBy = []model.Ref{ref("BL-2")}
			in.Items[1].Category = model.Done
		}, engine.Ready, []string{"candidate"}},
		{"canceled", func(in *engine.Input) {
			in.Items[0].BlockedBy = []model.Ref{ref("BL-2")}
			in.Items[1].Category = model.Canceled
		}, engine.Ready, []string{"candidate"}},
		{"custom satisfied", func(in *engine.Input) {
			in.Items[0].BlockedBy = []model.Ref{ref("BL-2")}
			in.Config.SatisfiedBy = []string{"todo"}
		}, engine.Ready, []string{"candidate"}},
		{"cross source resolved", func(in *engine.Input) {
			in.Items[1].Ref.Source = "remote"
			in.Items[1].Category = model.Done
			in.Items[0].BlockedBy = []model.Ref{in.Items[1].Ref}
		}, engine.Ready, []string{"candidate"}},
		{"cross source blocked", func(in *engine.Input) {
			in.Items[1].Ref.Source = "remote"
			in.Items[0].BlockedBy = []model.Ref{in.Items[1].Ref}
		}, engine.Blocked, []string{"blocker"}},
		{"cross source missing", func(in *engine.Input) { in.Items[0].BlockedBy = []model.Ref{{Source: "remote", ID: "BL-2"}} }, engine.Unknown, []string{"blocker-unknown"}},
		// Provider IDs from native files resolve exactly, never by native grammar.
		{"provider blocker", func(in *engine.Input) {
			in.Items = append(in.Items, model.Item{Ref: model.Ref{Source: "issues", ID: "128"}, Category: model.Active})
			in.Items[0].BlockedBy = []model.Ref{{Source: "issues", ID: "128"}}
		}, engine.Blocked, []string{"blocker"}},
		{"provider blocker unloaded", func(in *engine.Input) { in.Items[0].BlockedBy = []model.Ref{{Source: "jira", ID: "10001"}} }, engine.Unknown, []string{"blocker-unknown"}},
		{"local padded", func(in *engine.Input) { in.Items[0].BlockedBy = []model.Ref{{ID: "BL-002"}} }, engine.Blocked, []string{"blocker"}},
		{"ambiguous padded", func(in *engine.Input) {
			in.Items = append(in.Items, item("BL-002"))
			in.Items[0].BlockedBy = []model.Ref{ref("BL-2")}
		}, engine.Unknown, []string{"blocker-unknown"}},
		{"container", func(in *engine.Input) { r := ref("BL-1"); in.Items[1].Parent = &r }, engine.Ineligible, []string{"container"}},
		{"explicit children", func(in *engine.Input) { in.Items[0].Children = []model.Ref{ref("BL-2")} }, engine.Ineligible, []string{"container"}},
		{"missing child", func(in *engine.Input) { in.Items[0].Children = []model.Ref{{ID: "BL-99"}} }, engine.Ineligible, []string{"container"}},
		{"closed child", func(in *engine.Input) {
			in.Items[0].Children = []model.Ref{ref("BL-2")}
			in.Items[1].Category = model.Done
		}, engine.Ready, []string{"candidate"}},
		{"containers allowed", func(in *engine.Input) {
			in.Items[0].Children = []model.Ref{ref("BL-2")}
			in.Config.SkipContainers = false
		}, engine.Ready, []string{"candidate"}},
		{"excluded label", func(in *engine.Input) {
			in.Items[0].Labels = []string{"human"}
			in.Config.ExcludeLabels = []string{"human"}
		}, engine.Ineligible, []string{"excluded-label"}},
		{"excluded label and blocker", func(in *engine.Input) {
			in.Items[0].Labels = []string{"human"}
			in.Config.ExcludeLabels = []string{"human"}
			in.Items[0].BlockedBy = []model.Ref{ref("BL-2")}
		}, engine.Ineligible, []string{"blocker", "excluded-label"}},
		{"outside sprint", func(in *engine.Input) {
			in.Config.Sprint = "current"
			in.Sources = []project.SourceConfig{{ID: "tasks", Type: "linear"}}
			in.Sprints = []model.Sprint{{Key: "s1", State: model.SprintActive}, {Key: "s2", State: model.SprintFuture}}
			in.Items[0].Sprint = "s2"
		}, engine.Ineligible, []string{"sprint"}},
		// A native item in a mixed project must not be gated by ready.sprint.
		{"sprint gate skips other sources", func(in *engine.Input) {
			in.Config.Sprint = "current"
			in.Sources = []project.SourceConfig{{ID: "tasks", Type: "native"}, {ID: "eng", Type: "linear"}}
			in.Sprints = []model.Sprint{{Key: "s1", State: model.SprintActive, Source: "eng"}}
		}, engine.Ready, []string{"candidate"}},
		{"in sprint", func(in *engine.Input) {
			in.Config.Sprint = "current"
			in.Sources = []project.SourceConfig{{ID: "tasks", Type: "linear"}}
			in.Sprints = []model.Sprint{{Key: "s1", State: model.SprintActive}}
			in.Items[0].Sprint = "s1"
		}, engine.Ready, []string{"candidate"}},
		{"assigned others", func(in *engine.Input) { in.Items[0].Assignees = []string{"@other"} }, engine.Waiting, []string{"assignee"}},
		{"assigned me", func(in *engine.Input) { in.Items[0].Assignees = []string{"@me"} }, engine.Ready, []string{"candidate"}},
		{"assigned both", func(in *engine.Input) { in.Items[0].Assignees = []string{"@other", "@me"} }, engine.Ready, []string{"candidate"}},
		{"human step criterion", func(in *engine.Input) {
			in.Items[0].Criteria = []model.Criterion{{Text: "Human: approve production deploy"}}
		}, engine.Waiting, []string{"human-step"}},
		{"human step dod case-insensitive", func(in *engine.Input) {
			in.Items[0].DoD = []model.Criterion{{Text: "  hUmAn: confirm billing"}}
		}, engine.Waiting, []string{"human-step"}},
		{"human step checked", func(in *engine.Input) {
			in.Items[0].Criteria = []model.Criterion{{Text: "Human: approve", Checked: true}}
			in.Items[0].DoD = []model.Criterion{{Text: "human: verify", Checked: true}}
		}, engine.Ready, []string{"candidate"}},
		{"non-human unchecked criterion", func(in *engine.Input) {
			in.Items[0].Criteria = []model.Criterion{{Text: "Human review mentioned without prefix"}}
		}, engine.Ready, []string{"candidate"}},
		{"human step and blocker", func(in *engine.Input) {
			in.Items[0].BlockedBy = []model.Ref{ref("BL-2")}
			in.Items[0].Criteria = []model.Criterion{{Text: "Human: sign off"}}
		}, engine.Blocked, []string{"blocker", "human-step"}},
		{"claim others", func(in *engine.Input) {
			in.Coordination = true
			in.Claims = map[model.Ref]engine.Claim{ref("BL-1"): engine.ClaimOthers}
		}, engine.Waiting, []string{"claimed"}},
		{"claim mine", func(in *engine.Input) {
			in.Coordination = true
			in.Claims = map[model.Ref]engine.Claim{ref("BL-1"): engine.ClaimMine}
		}, engine.Ready, []string{"candidate"}},
		{"claim free", func(in *engine.Input) {
			in.Coordination = true
			in.Claims = map[model.Ref]engine.Claim{ref("BL-1"): engine.ClaimNone}
		}, engine.Ready, []string{"candidate"}},
		{"claim unknown", func(in *engine.Input) {
			in.Coordination = true
			in.Claims = map[model.Ref]engine.Claim{ref("BL-1"): engine.ClaimUnknown}
		}, engine.Unknown, []string{"claim-unknown"}},
		{"claim absent", func(in *engine.Input) { in.Coordination = true }, engine.Unknown, []string{"claim-unknown"}},
		{"coordination disabled", func(in *engine.Input) { in.Claims = map[model.Ref]engine.Claim{ref("BL-1"): engine.ClaimOthers} }, engine.Ready, []string{"candidate"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			in := input(item("BL-1"), item("BL-2"))
			tc.change(&in)
			got := explanation(engine.Evaluate(in), "BL-1")
			var codes []string
			for _, r := range got.Reasons {
				codes = append(codes, r.Code)
			}
			if got.Readiness != tc.state || !reflect.DeepEqual(codes, tc.reasons) {
				t.Fatalf("got %s %v; want %s %v", got.Readiness, codes, tc.state, tc.reasons)
			}
			for _, r := range got.Reasons {
				if slices.ContainsFunc(r.Refs, func(x model.Ref) bool { return x.Source == "" }) {
					t.Fatalf("reason %s has unqualified refs: %v", r.Code, r.Refs)
				}
			}
		})
	}
}

// Catch ordering regressions at each level, including natural IDs, fractional
// ranks, timestamp order, and deterministic source/padded-ID fallbacks.
func TestRanking(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		change func(*model.Item, *model.Item)
		want   string
	}{
		{"priority", func(a, b *model.Item) { a.Priority = model.Low; b.Priority = model.Urgent }, "BL-10"},
		{"unset priority", func(a, b *model.Item) { b.Priority = model.Low }, "BL-10"},
		{"rank", func(a, b *model.Item) { a.Rank = "a4"; b.Rank = "a3" }, "BL-10"},
		{"ranked first", func(a, b *model.Item) { b.Rank = "a3" }, "BL-10"},
		{"created", func(a, b *model.Item) { a.Created = time.Unix(2, 0); b.Created = time.Unix(1, 0) }, "BL-10"},
		{"natural", func(a, b *model.Item) {}, "BL-9"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a, b := item("BL-9"), item("BL-10")
			tc.change(&a, &b)
			in := input(a, b)
			got := engine.Evaluate(in)
			if got.Candidates[0].ID != tc.want {
				t.Fatalf("%v", got.Candidates)
			}
			slices.Reverse(in.Items)
			if !reflect.DeepEqual(got, engine.Evaluate(in)) {
				t.Fatal("input order changed result")
			}
		})
	}
	a, b, c := item("BL-9"), item("BL-10"), item("BL-11")
	c.BlockedBy = []model.Ref{b.Ref}
	in := input(a, b, c, item("BL-007"), item("BL-7"))
	other := item("BL-7")
	other.Ref.Source = "remote"
	in.Items = append(in.Items, other)
	want := engine.Evaluate(in)
	if want.Candidates[0] != b.Ref {
		t.Fatalf("impact tie-break: %v", want.Candidates)
	}
	rng := rand.New(rand.NewPCG(1, 2))
	for range 100 {
		rng.Shuffle(len(in.Items), func(i, j int) { in.Items[i], in.Items[j] = in.Items[j], in.Items[i] })
		if !reflect.DeepEqual(want, engine.Evaluate(in)) {
			t.Fatal("shuffled ranking changed")
		}
	}
}

// Shared dependents must not inflate impact, cycles must terminate, and cycle
// reporting must exclude a dependent that is not itself in the cycle.
func TestImpactAndCycles(t *testing.T) {
	t.Parallel()
	a, b, c, d, e := item("BL-1"), item("BL-2"), item("BL-3"), item("BL-4"), item("BL-5")
	b.BlockedBy = []model.Ref{a.Ref}
	c.BlockedBy = []model.Ref{a.Ref}
	d.BlockedBy = []model.Ref{b.Ref, c.Ref}
	e.Category = model.Done
	e.BlockedBy = []model.Ref{a.Ref}
	got := engine.Evaluate(input(a, b, c, d, e))
	x := explanation(got, "BL-1")
	if x.UnblockImpact != 3 || !reflect.DeepEqual(x.Unblocks, []model.Ref{b.Ref, c.Ref}) {
		t.Fatalf("diamond: %+v", x)
	}
	a.BlockedBy = []model.Ref{b.Ref}
	got = engine.Evaluate(input(a, b, c, d, e))
	if explanation(got, "BL-1").UnblockImpact != 3 || !reflect.DeepEqual(got.Cycles, [][]model.Ref{{a.Ref, b.Ref}}) {
		t.Fatalf("cycle: %+v", got)
	}
	a.BlockedBy = []model.Ref{a.Ref}
	got = engine.Evaluate(input(a))
	if explanation(got, "BL-1").UnblockImpact != 0 || !reflect.DeepEqual(got.Cycles, [][]model.Ref{{a.Ref}}) {
		t.Fatalf("self cycle: %+v", got)
	}
}
func TestExplanationText(t *testing.T) {
	t.Parallel()
	a := item("BL-1")
	a.Priority = model.High
	a.Rank = "a3"
	in := input(a)
	for _, id := range []string{"BL-9", "BL-12", "BL-15", "BL-20"} {
		b := item(id)
		b.BlockedBy = []model.Ref{a.Ref}
		in.Items = append(in.Items, b)
	}
	e := explanation(engine.Evaluate(in), "BL-1")
	if got := e.Text(); got != "high · unblocks 4 (BL-9, BL-12, +2)" {
		t.Fatal(got)
	}
	in.Items[0].BlockedBy = []model.Ref{ref("BL-99")}
	if got := explanation(engine.Evaluate(in), "BL-1").Text(); got != "high · unblocks 4 (BL-9, BL-12, +2) · blocker-unknown: BL-99" {
		t.Fatal(got)
	}
	in.Items[0].BlockedBy = nil
	in.Items[0].Criteria = []model.Criterion{{Text: "Human: approve release"}}
	e = explanation(engine.Evaluate(in), "BL-1")
	if len(e.Reasons) != 1 || e.Reasons[0].Code != "human-step" || len(e.Reasons[0].Values) != 0 || len(e.Reasons[0].Refs) != 0 {
		t.Fatalf("unexpected human-step reason: %+v", e.Reasons)
	}
	if got := e.Text(); got != "high · unblocks 4 (BL-9, BL-12, +2) · human-step" {
		t.Fatal(got)
	}
}

// Catches a sprint write landing in the wrong sprint: roles must follow the
// catalog, names must not shadow keys, and closed or ambiguous targets refuse.
func TestResolveSprint(t *testing.T) {
	catalog := []model.Sprint{
		{Key: "s1", Name: "Sprint 1", State: model.SprintClosed},
		{Key: "s2", Name: "Sprint 2", State: model.SprintActive},
		{Key: "s3", Name: "s2", State: model.SprintFuture},
		{Key: "s4", Name: "Later", State: model.SprintFuture},
		{Key: "s5", Name: "later", State: model.SprintFuture},
	}
	for value, want := range map[string]string{"current": "s2", "Next": "s3", "none": "", "": "", "s2": "s2", "sprint 2": "s2", "s3": "s3"} {
		if got, err := engine.ResolveSprint(catalog, value); err != nil || got != want {
			t.Errorf("%q: got %q %v, want %q", value, got, err, want)
		}
	}
	for _, value := range []string{"Sprint 1", "later", "missing"} {
		if got, err := engine.ResolveSprint(catalog, value); err == nil {
			t.Errorf("%q resolved to %q", value, got)
		}
	}
}

// Supervisors rely on readiness summary counts to decide whether to spawn
// workers, wait on in-flight work, or escalate external blockers.
func TestReadinessSummary(t *testing.T) {
	t.Parallel()
	t.Run("mixed coordinated graph", func(t *testing.T) {
		t.Parallel()
		ready := item("BL-1")
		waitReady := item("BL-2")
		waitReady.BlockedBy = []model.Ref{ready.Ref}

		claimedActive := item("BL-3")
		claimedActive.Category = model.Active
		claimedMine := item("BL-4")
		blockedDirect := item("BL-5")
		blockedDirect.BlockedBy = []model.Ref{claimedActive.Ref}
		blockedTransitive := item("BL-6")
		blockedTransitive.BlockedBy = []model.Ref{blockedDirect.Ref}

		human := item("BL-7")
		human.Labels = []string{"human"}
		humanStep := item("BL-18")
		humanStep.Criteria = []model.Criterion{{Text: "Human: approve"}}
		blockedByHumanStep := item("BL-19")
		blockedByHumanStep.BlockedBy = []model.Ref{humanStep.Ref}
		blockedByHuman := item("BL-8")
		blockedByHuman.BlockedBy = []model.Ref{human.Ref}
		blockedMixed := item("BL-9")
		blockedMixed.BlockedBy = []model.Ref{claimedActive.Ref, human.Ref}
		blockedUnknown := item("BL-10")
		blockedUnknown.BlockedBy = []model.Ref{ref("BL-999")}
		assignedOther := item("BL-11")
		assignedOther.Assignees = []string{"@other"}
		cycleA, cycleB := item("BL-12"), item("BL-13")
		cycleA.BlockedBy = []model.Ref{cycleB.Ref}
		cycleB.BlockedBy = []model.Ref{cycleA.Ref}

		container := item("BL-14")
		container.Children = []model.Ref{ready.Ref}
		draft := item("BL-15")
		draft.Category = model.Backlog
		done := item("BL-16")
		done.Category = model.Done
		archived := item("BL-17")

		in := input(
			ready, waitReady,
			claimedActive, claimedMine, blockedDirect, blockedTransitive,
			human, humanStep, blockedByHumanStep, blockedByHuman, blockedMixed, blockedUnknown, assignedOther, cycleA, cycleB,
			container, draft, done, archived,
		)
		in.Config.ExcludeLabels = []string{"human"}
		in.Archived = map[model.Ref]bool{archived.Ref: true}
		in.Coordination = true
		in.Claims = map[model.Ref]engine.Claim{
			ready.Ref:              engine.ClaimNone,
			waitReady.Ref:          engine.ClaimNone,
			claimedActive.Ref:      engine.ClaimOthers,
			claimedMine.Ref:        engine.ClaimMine,
			blockedDirect.Ref:      engine.ClaimNone,
			blockedTransitive.Ref:  engine.ClaimNone,
			human.Ref:              engine.ClaimNone,
			humanStep.Ref:          engine.ClaimNone,
			blockedByHumanStep.Ref: engine.ClaimNone,
			blockedByHuman.Ref:     engine.ClaimNone,
			blockedMixed.Ref:       engine.ClaimNone,
			blockedUnknown.Ref:     engine.ClaimNone,
			assignedOther.Ref:      engine.ClaimNone,
			cycleA.Ref:             engine.ClaimNone,
			cycleB.Ref:             engine.ClaimNone,
			container.Ref:          engine.ClaimNone,
			draft.Ref:              engine.ClaimNone,
			done.Ref:               engine.ClaimNone,
			archived.Ref:           engine.ClaimNone,
		}
		got := engine.Evaluate(in).Summary
		want := engine.ReadinessSummary{
			ReadyUnclaimed:    1, // BL-1
			ActiveClaims:      2, // BL-3, BL-4
			BlockedByInFlight: 2, // BL-5, BL-6
			BlockedExternally: 9, // BL-7, BL-18, BL-19, BL-8, BL-9, BL-10, BL-11, BL-12, BL-13
		}
		if got != want {
			t.Fatalf("summary = %+v, want %+v", got, want)
		}
	})

	t.Run("uncoordinated active item counts as in-flight blocker", func(t *testing.T) {
		t.Parallel()
		active := item("BL-1")
		active.Category = model.Active
		waiting := item("BL-2")
		waiting.BlockedBy = []model.Ref{active.Ref}
		got := engine.Evaluate(input(active, waiting)).Summary
		want := engine.ReadinessSummary{BlockedByInFlight: 1}
		if got != want {
			t.Fatalf("summary = %+v, want %+v", got, want)
		}
	})

	t.Run("multi-project workspace applies per-project policy", func(t *testing.T) {
		t.Parallel()
		projA := project.Config{}
		projA.Project.ID = "proj-a"
		projA.Ready = project.ReadyConfig{Statuses: []string{"todo"}, SatisfiedBy: []string{"done", "canceled"}, SkipContainers: true}
		projA.Coordination.Worklease = &struct{}{}

		projB := project.Config{}
		projB.Project.ID = "proj-b"
		projB.Ready = project.ReadyConfig{Statuses: []string{"todo"}, SatisfiedBy: []string{"done", "canceled"}, ExcludeLabels: []string{"human"}, SkipContainers: true}

		a1 := model.Item{Project: "proj-a", Ref: model.Ref{Source: "proj-a/tasks", ID: "A-1"}, Category: model.Active}
		a2 := model.Item{Project: "proj-a", Ref: model.Ref{Source: "proj-a/tasks", ID: "A-2"}, Category: model.Todo, BlockedBy: []model.Ref{a1.Ref}}
		b1 := model.Item{Project: "proj-b", Ref: model.Ref{Source: "proj-b/tasks", ID: "B-1"}, Category: model.Todo}
		b2 := model.Item{Project: "proj-b", Ref: model.Ref{Source: "proj-b/tasks", ID: "B-2"}, Category: model.Todo, Labels: []string{"human"}}

		got := engine.Evaluate(engine.Input{
			Items:    []model.Item{a1, a2, b1, b2},
			Projects: map[string]project.Config{"proj-a": projA, "proj-b": projB},
			Claims:   map[model.Ref]engine.Claim{a1.Ref: engine.ClaimOthers, a2.Ref: engine.ClaimNone},
		}).Summary
		want := engine.ReadinessSummary{
			ReadyUnclaimed:    1, // B-1
			ActiveClaims:      1, // A-1
			BlockedByInFlight: 1, // A-2
			BlockedExternally: 1, // B-2
		}
		if got != want {
			t.Fatalf("workspace summary = %+v, want %+v", got, want)
		}
	})
}

func TestEvaluateExternalBlockers(t *testing.T) {
	t.Parallel()
	extDone := model.Ref{Source: "upstream/tasks", ID: "UP-1"}
	extOpen := model.Ref{Source: "upstream/tasks", ID: "UP-2"}
	extStale := model.Ref{Source: "upstream/tasks", ID: "UP-3"}
	extMissing := model.Ref{Source: "upstream/tasks", ID: "UP-4"}

	a := item("BL-1")
	a.BlockedBy = []model.Ref{extDone}
	b := item("BL-2")
	b.BlockedBy = []model.Ref{extOpen}
	c := item("BL-3")
	c.BlockedBy = []model.Ref{extStale}
	d := item("BL-4")
	d.BlockedBy = []model.Ref{extMissing}

	in := input(a, b, c, d)
	in.ExternalBlockers = map[model.Ref]model.Item{
		extDone:  {Ref: extDone, Category: model.Done},
		extOpen:  {Ref: extOpen, Category: model.Todo},
		extStale: {Ref: extStale, Category: model.Done},
	}
	in.Stale = map[model.Ref]bool{extStale: true}

	res := engine.Evaluate(in)
	byID := map[string]engine.Explanation{}
	for _, e := range res.Items {
		byID[e.Ref.ID] = e
	}
	if byID["BL-1"].Readiness != engine.Ready {
		t.Fatalf("BL-1 should be ready when external blocker is done: %+v", byID["BL-1"])
	}
	if byID["BL-2"].Readiness != engine.Blocked || byID["BL-2"].Reasons[0].Code != "blocker" {
		t.Fatalf("BL-2 should be blocked by open external blocker: %+v", byID["BL-2"])
	}
	if byID["BL-3"].Readiness != engine.Unknown || byID["BL-3"].Reasons[0].Code != "blocker-unknown" {
		t.Fatalf("BL-3 should fail closed as blocker-unknown for stale external target: %+v", byID["BL-3"])
	}
	if byID["BL-4"].Readiness != engine.Unknown || byID["BL-4"].Reasons[0].Code != "blocker-unknown" {
		t.Fatalf("BL-4 should fail closed as blocker-unknown for missing external target: %+v", byID["BL-4"])
	}
	wantSummary := engine.ReadinessSummary{ReadyUnclaimed: 1, BlockedExternally: 3}
	if res.Summary != wantSummary {
		t.Fatalf("summary = %+v, want %+v", res.Summary, wantSummary)
	}
}
