package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/source"
	"github.com/brettinternet/backlog/internal/testkit"
)

const (
	integrationOrgID   = "10000000-0000-0000-0000-000000000011"
	integrationTeamID  = "20000000-0000-0000-0000-000000000011"
	integrationUserID  = "30000000-0000-0000-0000-000000000011"
	integrationTodoID  = "40000000-0000-0000-0000-000000000011"
	integrationDoneID  = "40000000-0000-0000-0000-000000000012"
	integrationCycleID = "70000000-0000-0000-0000-000000000011"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type fakeLinearIssue struct {
	UUID       string
	Identifier string
	Title      string
	StateID    string
	StateName  string
	StateType  string
	UpdatedAt  string
	InCycle    bool
	ArchivedAt string
}

type fakeLinearServer struct {
	mu          sync.Mutex
	issues      []fakeLinearIssue
	fullLoads   atomic.Int32
	incLoads    atomic.Int32
	cycleLoads  atomic.Int32
	allRequests atomic.Int32
}

func newFakeLinearServer(t *testing.T, issues []fakeLinearIssue) *fakeLinearServer {
	t.Helper()
	srv := &fakeLinearServer{issues: issues}
	ts := httptest.NewTLSServer(http.HandlerFunc(srv.serve))
	t.Cleanup(ts.Close)

	u, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	baseTransport := http.DefaultTransport
	tlsTransport := ts.Client().Transport
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "api.linear.app" {
			clone := r.Clone(r.Context())
			clone.URL.Host = u.Host
			return tlsTransport.RoundTrip(clone)
		}
		return baseTransport.RoundTrip(r)
	})
	t.Cleanup(func() { http.DefaultTransport = baseTransport })
	return srv
}

func (s *fakeLinearServer) setIssues(issues []fakeLinearIssue) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.issues = append([]fakeLinearIssue(nil), issues...)
}

func (s *fakeLinearServer) serve(w http.ResponseWriter, r *http.Request) {
	s.allRequests.Add(1)
	if r.Header.Get("Authorization") != "linear-integration-token" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var req struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	emit := func(data any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}
	if strings.Contains(req.Query, "viewer{") {
		emit(map[string]any{
			"viewer": map[string]any{
				"id":           integrationUserID,
				"active":       true,
				"organization": map[string]string{"id": integrationOrgID},
			},
			"team": map[string]string{"id": integrationTeamID},
		})
		return
	}
	if strings.Contains(req.Query, "team(id:$team)") {
		wantsCycles := strings.Contains(req.Query, "cycles(")
		if wantsCycles {
			s.cycleLoads.Add(1)
		}
		isIncremental := req.Variables["since"] != nil
		if isIncremental {
			s.incLoads.Add(1)
		} else {
			s.fullLoads.Add(1)
		}
		var sinceTime time.Time
		if raw, ok := req.Variables["since"].(string); ok && raw != "" {
			sinceTime, _ = time.Parse(time.RFC3339Nano, raw)
		}
		wantsIssueCycle := strings.Contains(req.Query, "cycle{id name number}")

		s.mu.Lock()
		issues := append([]fakeLinearIssue(nil), s.issues...)
		s.mu.Unlock()

		nodes := make([]any, 0, len(issues))
		for _, issue := range issues {
			if isIncremental && !sinceTime.IsZero() {
				updated, _ := time.Parse(time.RFC3339Nano, issue.UpdatedAt)
				archived, _ := time.Parse(time.RFC3339Nano, issue.ArchivedAt)
				if updated.Before(sinceTime) && (archived.IsZero() || archived.Before(sinceTime)) {
					continue
				}
			}
			nodes = append(nodes, linearIssueRow(issue, wantsIssueCycle))
		}
		team := map[string]any{
			"id": integrationTeamID,
			"issues": map[string]any{
				"nodes":    nodes,
				"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
			},
		}
		if wantsCycles {
			now := time.Now().UTC()
			team["cycles"] = map[string]any{
				"nodes": []any{
					map[string]any{
						"id":       integrationCycleID,
						"number":   1,
						"name":     "Sprint 1",
						"startsAt": now.Add(-24 * time.Hour).Format(time.RFC3339),
						"endsAt":   now.Add(6 * 24 * time.Hour).Format(time.RFC3339),
						"isActive": true,
						"isFuture": false,
					},
				},
			}
		}
		emit(map[string]any{"team": team})
		return
	}
	if strings.HasPrefix(req.Query, "query($id0:String!") {
		wantsIssueCycle := strings.Contains(req.Query, "cycle{id name number}")
		s.mu.Lock()
		byID := make(map[string]fakeLinearIssue, len(s.issues))
		for _, issue := range s.issues {
			byID[issue.UUID] = issue
		}
		s.mu.Unlock()
		data := map[string]any{}
		for i := 0; i < len(req.Variables); i++ {
			id, _ := req.Variables[fmt.Sprintf("id%d", i)].(string)
			issue, ok := byID[id]
			if !ok {
				continue
			}
			row := linearIssueRow(issue, wantsIssueCycle)
			row["relations"] = map[string]any{"nodes": []any{}, "pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""}}
			row["inverseRelations"] = map[string]any{"nodes": []any{}, "pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""}}
			data[fmt.Sprintf("i%d", i)] = row
		}
		emit(data)
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

func linearIssueRow(issue fakeLinearIssue, wantsCycle bool) map[string]any {
	row := map[string]any{
		"id":          issue.UUID,
		"identifier":  issue.Identifier,
		"team":        map[string]string{"id": integrationTeamID},
		"title":       issue.Title,
		"description": "Remote issue body",
		"updatedAt":   issue.UpdatedAt,
		"priority":    2,
		"state": map[string]string{
			"id":   issue.StateID,
			"name": issue.StateName,
			"type": issue.StateType,
		},
		"labels": map[string]any{
			"nodes":    []any{},
			"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
		},
	}
	if issue.ArchivedAt != "" {
		row["archivedAt"] = issue.ArchivedAt
	}
	if wantsCycle && issue.InCycle {
		row["cycle"] = map[string]any{"id": integrationCycleID, "name": "Sprint 1", "number": 1}
	}
	return row
}

func setupIntegrationProject(t *testing.T, forgeRepo string) (project.Paths, string) {
	t.Helper()
	testkit.Isolate(t)
	t.Setenv("BL_INTEGRATION_LINEAR_TOKEN", "linear-integration-token")
	t.Setenv("BL_INTEGRATION_GITHUB_TOKEN", "github-integration-token")

	base := t.TempDir()
	root := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(root, "backlog"), 0755); err != nil {
		t.Fatal(err)
	}
	initCmd := exec.Command("git", "init", "-b", "main")
	initCmd.Dir = root
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	paths := project.Paths{
		ConfigFile: filepath.Join(base, "config", "config.yaml"),
		StateDir:   filepath.Join(base, "state"),
		CacheDir:   filepath.Join(base, "cache"),
	}
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0755); err != nil {
		t.Fatal(err)
	}
	userConfig := fmt.Sprintf(`accounts:
  linear:
    - name: test-linear
      user: %s
      env: BL_INTEGRATION_LINEAR_TOKEN
  github:
    - name: test-github
      host: github.com
      user: octocat
      env: BL_INTEGRATION_GITHUB_TOKEN
`, integrationUserID)
	if err := os.WriteFile(paths.ConfigFile, []byte(userConfig), 0600); err != nil {
		t.Fatal(err)
	}
	writeIntegrationBacklogYAML(t, root, forgeRepo)
	nativeTask := `---
id: BL-1
title: Local native task
type: task
status: todo
priority: high
created: 2026-10-01T00:00:00Z
updated: 2026-10-01T00:00:00Z
---
Native description.
`
	if err := os.WriteFile(filepath.Join(root, "backlog", "BL-1.md"), []byte(nativeTask), 0644); err != nil {
		t.Fatal(err)
	}
	return paths, root
}

func writeIntegrationBacklogYAML(t *testing.T, root, forgeRepo string) {
	t.Helper()
	content := fmt.Sprintf(`version: 1
project:
  id: integration-proj
  name: Integration Project
sources:
  - id: tasks
    type: native
    path: backlog
    prefix: BL
  - id: lin
    type: linear
    site: %s
    team: %s
    account: test-linear
changes:
  forges:
    - type: github
      repo: %s
      account: test-github
`, integrationOrgID, integrationTeamID, forgeRepo)
	if err := os.WriteFile(filepath.Join(root, "backlog.yaml"), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func waitForSnapshot(t *testing.T, store *Store, timeout time.Duration, pred func(*Snapshot) bool) *Snapshot {
	t.Helper()
	ch, unsub := store.Subscribe()
	defer unsub()
	if snap := store.Current(); pred(snap) {
		return snap
	}
	deadline := time.After(timeout)
	for {
		select {
		case snap := <-ch:
			if pred(snap) {
				return snap
			}
		case <-deadline:
			t.Fatalf("timed out waiting for snapshot condition; current sources: %+v", store.Current().sources)
		}
	}
}

func TestProductionWiredTrustAndForges(t *testing.T) {
	srv := newFakeLinearServer(t, []fakeLinearIssue{
		{
			UUID:       "60000000-0000-0000-0000-000000000001",
			Identifier: "ENG-1",
			Title:      "Remote sprint issue",
			StateID:    integrationTodoID,
			StateName:  "Todo",
			StateType:  "unstarted",
			UpdatedAt:  "2026-10-20T00:00:00Z",
			InCycle:    true,
		},
	})
	paths, root := setupIntegrationProject(t, "acme/app")

	// Before trust: both remote source and changes.forges[0] must be untrusted.
	cfg, err := project.Resolve(paths, root, nil)
	if err != nil {
		t.Fatalf("Resolve untrusted: %v", err)
	}
	if cfg.RequireTrusted("sources[1]") == nil {
		t.Fatal("expected linear source sources[1] to require trust")
	}
	if cfg.RequireTrusted("changes.forges[0]") == nil {
		t.Fatal("expected changes.forges[0] to require trust")
	}

	forges, _ := ResolveForges(cfg)
	if len(forges) != 1 || !forges[0].Untrusted || forges[0].Err == nil || forges[0].Forge != nil {
		t.Fatalf("expected untrusted forge, got %+v", forges)
	}

	// LoadReads must refuse untrusted remote source rather than hitting the network.
	if _, err := LoadReads(context.Background(), cfg, false); err == nil {
		t.Fatal("expected LoadReads to refuse untrusted linear source")
	}
	if srv.allRequests.Load() != 0 {
		t.Fatalf("untrusted LoadReads made %d HTTP requests, want 0", srv.allRequests.Load())
	}

	// OpenProjectStore keeps untrusted remote sources inert while loading native.
	store, err := OpenProjectStore(context.Background(), cfg)
	if err != nil {
		t.Fatalf("OpenProjectStore untrusted: %v", err)
	}
	snap := waitForSnapshot(t, store, 5*time.Second, func(s *Snapshot) bool {
		return s.Source("tasks").Coverage == source.Complete
	})
	if snap.Source("lin").Coverage != "" {
		t.Fatalf("expected untrusted linear source to remain inert, got %+v", snap.Source("lin"))
	}
	store.Close()
	if srv.allRequests.Load() != 0 {
		t.Fatalf("untrusted OpenProjectStore made %d HTTP requests, want 0", srv.allRequests.Load())
	}

	// Grant trust into StateDir and re-resolve.
	if err := cfg.GrantTrust(); err != nil {
		t.Fatalf("GrantTrust: %v", err)
	}
	cfg, err = project.Resolve(paths, root, nil)
	if err != nil {
		t.Fatalf("Resolve trusted: %v", err)
	}
	if err := cfg.RequireTrusted("sources[1]"); err != nil {
		t.Fatalf("expected trusted sources[1]: %v", err)
	}
	if err := cfg.RequireTrusted("changes.forges[0]"); err != nil {
		t.Fatalf("expected trusted changes.forges[0]: %v", err)
	}
	forges, _ = ResolveForges(cfg)
	if len(forges) != 1 || forges[0].Untrusted || forges[0].Err != nil || forges[0].Forge == nil {
		t.Fatalf("expected resolved trusted forge, got %+v", forges)
	}

	// Changing changes.forges in backlog.yaml must invalidate the trust digest.
	writeIntegrationBacklogYAML(t, root, "evil/other-repo")
	cfg, err = project.Resolve(paths, root, nil)
	if err != nil {
		t.Fatalf("Resolve after forge edit: %v", err)
	}
	if cfg.RequireTrusted("changes.forges[0]") == nil {
		t.Fatal("expected modified changes.forges[0] to invalidate trust")
	}
	forges, _ = ResolveForges(cfg)
	if len(forges) != 1 || !forges[0].Untrusted || forges[0].Forge != nil {
		t.Fatalf("expected modified forge to be untrusted, got %+v", forges)
	}
}

func TestProductionWiredLoadReadsSprintsAndEvents(t *testing.T) {
	now := time.Now().UTC()
	t1 := now.Add(-10 * time.Minute).Format(time.RFC3339)
	t2 := now.Add(time.Minute).Format(time.RFC3339)

	srv := newFakeLinearServer(t, []fakeLinearIssue{
		{
			UUID:       "60000000-0000-0000-0000-000000000001",
			Identifier: "ENG-1",
			Title:      "In-sprint task",
			StateID:    integrationTodoID,
			StateName:  "Todo",
			StateType:  "unstarted",
			UpdatedAt:  t1,
			InCycle:    true,
		},
		{
			UUID:       "60000000-0000-0000-0000-000000000002",
			Identifier: "ENG-2",
			Title:      "Backlog task without sprint",
			StateID:    integrationTodoID,
			StateName:  "Todo",
			StateType:  "unstarted",
			UpdatedAt:  t1,
			InCycle:    false,
		},
	})
	paths, root := setupIntegrationProject(t, "acme/app")
	cfg, err := project.Resolve(paths, root, nil)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if err := cfg.GrantTrust(); err != nil {
		t.Fatalf("GrantTrust: %v", err)
	}
	cfg, err = project.Resolve(paths, root, nil)
	if err != nil {
		t.Fatalf("Resolve trusted: %v", err)
	}

	ctx := context.Background()

	// 1. Multi-source LoadReads without sprint query: no cycle queries, baseline seeded silently.
	snap, err := LoadReads(ctx, cfg, false)
	if err != nil {
		t.Fatalf("LoadReads initial: %v", err)
	}
	if len(snap.Query.Items) != 3 {
		t.Fatalf("got %d items, want 3 (1 native + 2 linear)", len(snap.Query.Items))
	}
	if srv.cycleLoads.Load() != 0 {
		t.Fatalf("initial non-sprint LoadReads made %d cycle queries, want 0", srv.cycleLoads.Load())
	}
	page, err := ReadEvents(ctx, cfg, "", nil, 0)
	if err != nil {
		t.Fatalf("ReadEvents initial: %v", err)
	}
	if len(page.Events) != 0 {
		t.Fatalf("expected 0 events on initial baseline seed, got %d", len(page.Events))
	}

	// 2. Sprint query: fetches cycle catalog and matches only the in-sprint issue.
	sprintSnap, err := LoadReads(ctx, cfg, false, "sprint:current")
	if err != nil {
		t.Fatalf("LoadReads sprint:current: %v", err)
	}
	if srv.cycleLoads.Load() == 0 {
		t.Fatal("expected sprint:current LoadReads to fetch Linear cycles")
	}
	if len(sprintSnap.Query.Sprints) == 0 {
		t.Fatal("expected sprint catalog to be populated in ReadSnapshot")
	}
	q, err := sprintSnap.Parse("sprint:current")
	if err != nil {
		t.Fatalf("Parse sprint:current: %v", err)
	}
	var matched []model.Ref
	for _, item := range sprintSnap.Query.Items {
		if q.Match(item, sprintSnap.Query, nil) {
			matched = append(matched, item.Ref)
		}
	}
	if len(matched) != 1 || matched[0] != (model.Ref{Source: "lin", ID: "ENG-1"}) {
		t.Fatalf("sprint:current matched %+v, want [lin:ENG-1]", matched)
	}

	// 3. Updating a native item on disk emits an item.updated event into StateDir on next LoadReads,
	// while a remote Linear update is observed in the reloaded snapshot.
	updatedNative := `---
id: BL-1
title: Local native task (updated)
type: task
status: in-progress
priority: high
created: 2026-10-01T00:00:00Z
updated: 2026-10-02T00:00:00Z
---
Native description updated.
`
	if err := os.WriteFile(filepath.Join(root, "backlog", "BL-1.md"), []byte(updatedNative), 0644); err != nil {
		t.Fatal(err)
	}
	srv.setIssues([]fakeLinearIssue{
		{
			UUID:       "60000000-0000-0000-0000-000000000001",
			Identifier: "ENG-1",
			Title:      "In-sprint task (updated)",
			StateID:    integrationDoneID,
			StateName:  "Done",
			StateType:  "completed",
			UpdatedAt:  t2,
			InCycle:    true,
		},
		{
			UUID:       "60000000-0000-0000-0000-000000000002",
			Identifier: "ENG-2",
			Title:      "Backlog task without sprint",
			StateID:    integrationTodoID,
			StateName:  "Todo",
			StateType:  "unstarted",
			UpdatedAt:  t1,
			InCycle:    false,
		},
	})
	afterSnap, err := LoadReads(ctx, cfg, false)
	if err != nil {
		t.Fatalf("LoadReads after update: %v", err)
	}
	foundRemoteTitle := false
	for _, item := range afterSnap.Query.Items {
		if item.Ref == (model.Ref{Source: "lin", ID: "ENG-1"}) && item.Title == "In-sprint task (updated)" {
			foundRemoteTitle = true
		}
	}
	if !foundRemoteTitle {
		t.Fatal("expected updated remote item lin:ENG-1 in LoadReads snapshot")
	}
	page, err = ReadEvents(ctx, cfg, "", nil, 0)
	if err != nil {
		t.Fatalf("ReadEvents after update: %v", err)
	}
	foundUpdated := false
	for _, ev := range page.Events {
		if ev.Type == "item.updated" && ev.Ref == "tasks:BL-1" {
			foundUpdated = true
			break
		}
	}
	if !foundUpdated {
		t.Fatalf("expected item.updated event for tasks:BL-1, got %+v", page.Events)
	}
}

func TestProductionWiredOpenProjectStoreSprintsAndReconcile(t *testing.T) {
	now := time.Now().UTC()
	t1 := now.Add(-10 * time.Minute).Format(time.RFC3339)
	t2 := now.Add(time.Minute).Format(time.RFC3339)

	srv := newFakeLinearServer(t, []fakeLinearIssue{
		{
			UUID:       "60000000-0000-0000-0000-000000000001",
			Identifier: "ENG-1",
			Title:      "Initial remote title",
			StateID:    integrationTodoID,
			StateName:  "Todo",
			StateType:  "unstarted",
			UpdatedAt:  t1,
			InCycle:    true,
		},
		{
			UUID:       "60000000-0000-0000-0000-000000000002",
			Identifier: "ENG-2",
			Title:      "Soon removed remote issue",
			StateID:    integrationTodoID,
			StateName:  "Todo",
			StateType:  "unstarted",
			UpdatedAt:  t1,
			InCycle:    false,
		},
	})
	paths, root := setupIntegrationProject(t, "acme/app")
	cfg, err := project.Resolve(paths, root, nil)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if err := cfg.GrantTrust(); err != nil {
		t.Fatalf("GrantTrust: %v", err)
	}
	cfg, err = project.Resolve(paths, root, nil)
	if err != nil {
		t.Fatalf("Resolve trusted: %v", err)
	}

	ctx := context.Background()
	store, err := OpenProjectStore(ctx, cfg)
	if err != nil {
		t.Fatalf("OpenProjectStore: %v", err)
	}
	defer store.Close()

	// 1. Wait for both native (Complete) and linear (Partial) sources to load.
	snap := waitForSnapshot(t, store, 5*time.Second, func(s *Snapshot) bool {
		return s.Source("tasks").Coverage == source.Complete &&
			s.Source("lin").Coverage == source.Partial &&
			len(s.records) == 3
	})
	if snap.records[model.Ref{Source: "tasks", ID: "BL-1"}] == nil {
		t.Fatal("missing native item tasks:BL-1 in store snapshot")
	}
	if snap.records[model.Ref{Source: "lin", ID: "ENG-1"}] == nil {
		t.Fatal("missing remote item lin:ENG-1 in store snapshot")
	}

	// 2. Enable sprints on demand via UseSprints and verify sprint catalog arrives.
	store.UseSprints()
	snap = waitForSnapshot(t, store, 5*time.Second, func(s *Snapshot) bool {
		st := s.Source("lin")
		return st.Coverage == source.Partial && !st.SprintsPending && len(st.Sprints) > 0
	})
	if srv.cycleLoads.Load() == 0 {
		t.Fatal("expected UseSprints to fetch Linear cycles")
	}
	if snap.Source("lin").Sprints[0].Source != "lin" {
		t.Fatalf("expected sprint Source=lin, got %+v", snap.Source("lin").Sprints[0])
	}

	// 3. Manual reconcile via Refresh: update ENG-1 and remove ENG-2 on server,
	// and update BL-1 on disk so event emission is also verified through Store.Refresh.
	fullBefore := srv.fullLoads.Load()
	updatedNative := `---
id: BL-1
title: Reconciled native title
type: task
status: in-progress
priority: high
created: 2026-10-01T00:00:00Z
updated: 2026-10-02T00:00:00Z
---
Reconciled native description.
`
	if err := os.WriteFile(filepath.Join(root, "backlog", "BL-1.md"), []byte(updatedNative), 0644); err != nil {
		t.Fatal(err)
	}
	srv.setIssues([]fakeLinearIssue{
		{
			UUID:       "60000000-0000-0000-0000-000000000001",
			Identifier: "ENG-1",
			Title:      "Reconciled remote title",
			StateID:    integrationTodoID,
			StateName:  "Todo",
			StateType:  "unstarted",
			UpdatedAt:  t2,
			InCycle:    true,
		},
		{
			UUID:       "60000000-0000-0000-0000-000000000002",
			Identifier: "ENG-2",
			Title:      "Soon archived remote issue",
			StateID:    integrationTodoID,
			StateName:  "Todo",
			StateType:  "unstarted",
			UpdatedAt:  t1,
			ArchivedAt: t2,
			InCycle:    false,
		},
	})
	store.Refresh()
	waitForSnapshot(t, store, 5*time.Second, func(s *Snapshot) bool {
		nativeRec := s.records[model.Ref{Source: "tasks", ID: "BL-1"}]
		remoteRec := s.records[model.Ref{Source: "lin", ID: "ENG-1"}]
		eng2Rec := s.records[model.Ref{Source: "lin", ID: "ENG-2"}]
		return nativeRec != nil && nativeRec.item.Title == "Reconciled native title" &&
			remoteRec != nil && remoteRec.item.Title == "Reconciled remote title" &&
			eng2Rec != nil && eng2Rec.stale
	})
	if srv.fullLoads.Load() <= fullBefore {
		t.Fatalf("expected manual Refresh to run a full reconcile load (fullLoads before=%d after=%d)", fullBefore, srv.fullLoads.Load())
	}

	// Event log in StateDir should record the reconciled native update.
	page, err := ReadEvents(ctx, cfg, "", nil, 0)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	foundReconciled := false
	for _, ev := range page.Events {
		if ev.Type == "item.updated" && ev.Ref == "tasks:BL-1" {
			foundReconciled = true
			break
		}
	}
	if !foundReconciled {
		t.Fatalf("expected item.updated event for tasks:BL-1 after manual reconcile, got %+v", page.Events)
	}
}
