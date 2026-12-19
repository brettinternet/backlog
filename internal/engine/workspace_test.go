package engine_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/testkit"
)

// Real native files catch project/source collisions, status-policy leakage,
// accidental execution of untrusted sources, and writes routed to a sibling.
func TestWorkspaceIsolationAndReadiness(t *testing.T) {
	testkit.Isolate(t)
	base := t.TempDir()
	write := func(path, value string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	roots := []string{filepath.Join(base, "a"), filepath.Join(base, "b"), filepath.Join(base, "c")}
	statuses := []string{"queued", "finished", "ready"}
	sources := []string{"tasks", "upstream", "tasks"}
	categories := []string{"todo", "done", "todo"}
	for n, root := range roots {
		write(filepath.Join(root, ".git", "config"), "[core]\n bare = false\n")
		config := fmt.Sprintf("version: 1\nproject: {id: project-%d, name: Project%d}\nsources: [{id: %s, type: native, path: items, prefix: BL}]\nstatuses: [{key: %s, name: Custom, category: %s}, {key: complete, name: Complete, category: done}]\n", n, n, sources[n], statuses[n], categories[n])
		if n == 1 {
			config = strings.Replace(config, "prefix: BL}]", "prefix: BL}, {id: inert, type: external, run: [must-not-run]}]", 1)
		}
		write(filepath.Join(root, "backlog.yaml"), config)
		edge := ""
		if n == 0 {
			edge = "blocked_by: [upstream:BL-1]\n"
		}
		write(filepath.Join(root, "items", "BL-1.md"), fmt.Sprintf("---\nid: BL-1\ntitle: Project%d item\nstatus: %s\ncreated: 2026-10-22T00:00:00Z\nupdated: 2026-10-22T00:00:00Z\n%s---\n", n, statuses[n], edge))
	}
	paths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}
	write(paths.ConfigFile, fmt.Sprintf("workspaces:\n  - name: all\n    projects: [%q, %q, %q]\ndefaultWorkspace: all\n", roots[0], roots[1], roots[2]))
	cfg, err := project.Resolve(paths, roots[0], nil)
	if err != nil {
		t.Fatal(err)
	}
	local, err := engine.LoadReads(context.Background(), cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	if local.Ranking.Items[0].Readiness != engine.Unknown {
		t.Fatalf("project scope: %+v", local.Ranking)
	}
	cfg, err = project.OpenWorkspace(cfg, "all", nil)
	if err != nil {
		t.Fatal(err)
	}
	reads, err := engine.LoadReads(context.Background(), cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(reads.Query.Items) != 3 || len(reads.Warnings) == 0 {
		t.Fatalf("workspace: %+v", reads)
	}
	refs := map[string]model.Ref{}
	for _, i := range reads.Query.Items {
		refs[i.Project] = i.Ref
		if i.Status != statuses[int(i.Project[len(i.Project)-1]-'0')] {
			t.Fatalf("raw status changed: %+v", i)
		}
	}
	for _, e := range reads.Ranking.Items {
		if e.Ref == refs["project-0"] && e.Readiness != engine.Ready {
			t.Fatalf("cross-project blocker: %+v", e)
		}
	}
	// A qualified source/ID collision must not silently pick either project.
	write(filepath.Join(roots[1], "items", "BL-2.md"), "---\nid: BL-2\ntitle: Ambiguous\nstatus: finished\nblocked_by: [tasks:BL-1]\ncreated: 2026-10-22T00:00:00Z\nupdated: 2026-10-22T00:00:00Z\n---\n")
	reads, err = engine.LoadReads(context.Background(), cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range reads.Query.Items {
		if i.Ref.ID == "BL-2" && i.BlockedBy[0].Source != "tasks" {
			t.Fatalf("ambiguous edge guessed: %+v", i.BlockedBy)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store, err := engine.OpenProjectStore(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	snapshot := awaitSnapshot(t, store, func(s *engine.Snapshot) bool { return s.Len() == 4 })
	item, _, ok := snapshot.Get(refs["project-2"])
	if !ok {
		t.Fatal("missing third project")
	}
	requireSuccess(t, store.Mutate(model.Mutation{Ref: item.Ref, ExpectedVersion: item.Version, Op: model.Set, Field: "status", Value: "complete"}))
	updated, err := engine.ReadItem(ctx, cfg, item.Ref)
	if err != nil || updated.Status != "complete" || updated.Category != model.Done {
		t.Fatalf("routed status write: %+v %v", updated, err)
	}
	original, err := engine.ReadItem(ctx, cfg, refs["project-0"])
	if err != nil || original.Status != "queued" {
		t.Fatalf("sibling changed: %+v %v", original, err)
	}
	outside, err := project.Resolve(paths, base, nil)
	if err != nil {
		t.Fatal(err)
	}
	outside, err = project.OpenWorkspace(outside, "", nil)
	if err != nil || outside.Workspace == nil || outside.Workspace.Name != "all" {
		t.Fatalf("default workspace: %+v %v", outside.Workspace, err)
	}
}

// Single-project LoadReads must resolve qualified cross-project blocked_by
// references read-only against configured user workspaces, without leaking
// sibling items into local results or resolving untrusted/missing/ambiguous targets.
func TestSingleProjectCrossProjectBlockerResolution(t *testing.T) {
	testkit.Isolate(t)
	base := t.TempDir()
	write := func(path, value string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	appRoot := filepath.Join(base, "app")
	upRoot := filepath.Join(base, "upstream")
	for _, spec := range []struct {
		root, id, extraSource string
	}{
		{appRoot, "github.com/acme/app", ""},
		{upRoot, "github.com/acme/upstream", ", {id: untrusted, type: external, run: [must-not-run]}"},
	} {
		write(filepath.Join(spec.root, ".git", "config"), "[core]\n bare = false\n")
		write(filepath.Join(spec.root, "backlog.yaml"), fmt.Sprintf(
			"version: 1\nproject: {id: %s, name: P}\nsources: [{id: tasks, type: native, path: items, prefix: BL}%s]\nstatuses: [{key: todo, name: Todo, category: todo}, {key: done, name: Done, category: done}]\n",
			spec.id, spec.extraSource,
		))
	}
	write(filepath.Join(upRoot, "items", "BL-1.md"), "---\nid: BL-1\ntitle: Upstream open\nstatus: todo\ncreated: 2026-10-22T00:00:00Z\nupdated: 2026-10-22T00:00:00Z\n---\n")
	write(filepath.Join(appRoot, "items", "BL-1.md"), "---\nid: BL-1\ntitle: App blocked by upstream\nstatus: todo\nblocked_by: [\"github.com%2Facme%2Fupstream/tasks:BL-1\"]\ncreated: 2026-10-22T00:00:00Z\nupdated: 2026-10-22T00:00:00Z\n---\n")
	write(filepath.Join(appRoot, "items", "BL-2.md"), "---\nid: BL-2\ntitle: App blocked by untrusted sibling source\nstatus: todo\nblocked_by: [\"github.com%2Facme%2Fupstream/untrusted:EXT-1\"]\ncreated: 2026-10-22T00:00:00Z\nupdated: 2026-10-22T00:00:00Z\n---\n")
	write(filepath.Join(appRoot, "items", "BL-3.md"), "---\nid: BL-3\ntitle: App blocked by missing project\nstatus: todo\nblocked_by: [\"github.com%2Facme%2Fmissing/tasks:BL-1\"]\ncreated: 2026-10-22T00:00:00Z\nupdated: 2026-10-22T00:00:00Z\n---\n")

	paths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}
	write(paths.ConfigFile, fmt.Sprintf("workspaces:\n  - name: suite\n    projects: [%q, %q]\n", appRoot, upRoot))
	cfg, err := project.Resolve(paths, appRoot, nil)
	if err != nil {
		t.Fatal(err)
	}

	snap, err := engine.LoadReads(context.Background(), cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Query.Items) != 3 {
		t.Fatalf("sibling items must not leak into local snapshot: got %d", len(snap.Query.Items))
	}
	byID := map[string]engine.Explanation{}
	for _, e := range snap.Ranking.Items {
		byID[e.Ref.ID] = e
	}
	if byID["BL-1"].Readiness != engine.Blocked || byID["BL-1"].Reasons[0].Code != "blocker" {
		t.Fatalf("BL-1 should be blocked while upstream BL-1 is todo: %+v", byID["BL-1"])
	}
	if byID["BL-2"].Readiness != engine.Unknown || byID["BL-2"].Reasons[0].Code != "blocker-unknown" {
		t.Fatalf("BL-2 should fail closed on untrusted sibling source: %+v", byID["BL-2"])
	}
	if byID["BL-3"].Readiness != engine.Unknown || byID["BL-3"].Reasons[0].Code != "blocker-unknown" {
		t.Fatalf("BL-3 should fail closed on missing sibling project: %+v", byID["BL-3"])
	}

	// Mark upstream BL-1 done -> BL-1 becomes ready.
	write(filepath.Join(upRoot, "items", "BL-1.md"), "---\nid: BL-1\ntitle: Upstream done\nstatus: done\ncreated: 2026-10-22T00:00:00Z\nupdated: 2026-10-22T00:00:00Z\n---\n")
	snap, err = engine.LoadReads(context.Background(), cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	byID = map[string]engine.Explanation{}
	for _, e := range snap.Ranking.Items {
		byID[e.Ref.ID] = e
	}
	if byID["BL-1"].Readiness != engine.Ready {
		t.Fatalf("BL-1 should become ready once upstream BL-1 is done: %+v", byID["BL-1"])
	}

	// Duplicate project.id across two workspaces must fail closed as blocker-unknown.
	dupRoot := filepath.Join(base, "upstream-dup")
	write(filepath.Join(dupRoot, ".git", "config"), "[core]\n bare = false\n")
	write(filepath.Join(dupRoot, "backlog.yaml"), "version: 1\nproject: {id: github.com/acme/upstream, name: Dup}\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\nstatuses: [{key: todo, name: Todo, category: todo}, {key: done, name: Done, category: done}]\n")
	write(filepath.Join(dupRoot, "items", "BL-1.md"), "---\nid: BL-1\ntitle: Dup\nstatus: done\ncreated: 2026-10-22T00:00:00Z\nupdated: 2026-10-22T00:00:00Z\n---\n")
	write(paths.ConfigFile, fmt.Sprintf("workspaces:\n  - name: suite\n    projects: [%q, %q]\n  - name: other\n    projects: [%q]\n", appRoot, upRoot, dupRoot))
	cfg, err = project.Resolve(paths, appRoot, nil)
	if err != nil {
		t.Fatal(err)
	}
	snap, err = engine.LoadReads(context.Background(), cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range snap.Ranking.Items {
		if e.Ref.ID == "BL-1" && (e.Readiness != engine.Unknown || e.Reasons[0].Code != "blocker-unknown") {
			t.Fatalf("ambiguous workspace project.id must fail closed: %+v", e)
		}
	}
}
