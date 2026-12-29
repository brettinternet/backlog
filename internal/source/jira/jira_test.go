package jira_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/cache"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/source"
	"github.com/brettinternet/backlog/internal/source/jira"
	"github.com/brettinternet/backlog/internal/source/remote"
	"github.com/brettinternet/backlog/internal/testkit"
	"github.com/brettinternet/backlog/internal/worklease"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type fixture struct {
	t                                                           *testing.T
	key, status, category, resolution, resolutionDate, assignee string
	comments                                                    []any
	tokens                                                      []string
	denied, empty, limited, badToken, required, failWrite       bool
	limitWrite                                                  bool
	// changelog is the issue's changelog length; changelogStarts records
	// each page's startAt.
	changelog              int
	changelogStarts        []int
	changelogPath          string
	cloudID                string
	wrongSite              bool
	writes, searches       int
	lastPath               string
	writePaths             []string
	now                    time.Time
	last                   map[string]any
	sprints, boardSprints  []any
	agileDown              bool
	fieldCalls, boardCalls int
}

func doc(text string) map[string]any {
	return map[string]any{"type": "doc", "version": 1, "content": []any{map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "text", "text": text}}}}}
}
func (f *fixture) row(id string) map[string]any {
	var resolution any
	if f.resolution != "" {
		resolution = map[string]string{"id": "7", "name": f.resolution}
	}
	var assignee any
	if f.assignee != "" {
		assignee = map[string]string{"accountId": f.assignee}
	}
	links := []any{}
	if id == "10001" {
		links = append(links, map[string]any{"id": "9", "type": map[string]string{"id": "1", "name": "Blocks"}, "inwardIssue": map[string]string{"id": "10002", "key": "OTHER-2"}})
	}
	fields := map[string]any{"summary": "Synthetic", "description": doc("café & body"), "status": map[string]any{"id": "1", "name": f.status, "statusCategory": map[string]string{"key": f.category}}, "resolution": resolution, "assignee": assignee, "labels": []string{"synthetic"}, "created": "2026-10-22T09:39:39.500-0600", "updated": "2026-10-23T00:00:00.000+0000", "issuelinks": links}
	if f.resolutionDate != "" {
		fields["resolutiondate"] = f.resolutionDate
	}
	if id == "10001" && f.sprints != nil {
		fields["customfield_10020"] = f.sprints
	}
	key := f.key
	if id == "10002" {
		key = "KAN-2"
	}
	return map[string]any{"id": id, "key": key, "fields": fields}
}
func setup(t *testing.T, cloudIDs ...string) (*jira.Source, *fixture, *remote.Secrets) {
	t.Helper()
	testkit.Isolate(t)
	t.Setenv("BL_JIRA_TEST_TOKEN", "jira-canary-secret")
	f := &fixture{t: t, key: "KAN-1", status: "To Do", category: "new", comments: []any{}, now: time.Date(2026, 10, 23, 0, 0, 0, 0, time.UTC)}
	if len(cloudIDs) > 0 {
		f.cloudID = cloudIDs[0]
	}
	server := httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(server.Close)
	u, _ := url.Parse(server.URL)
	transport := server.Client().Transport
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		copy := r.Clone(r.Context())
		copy.URL.Host = u.Host
		return transport.RoundTrip(copy)
	})}
	secrets := &remote.Secrets{}
	s, err := jira.New(jira.Options{ID: "jira", Site: "https://Example.atlassian.net/", CloudID: f.cloudID, JQL: "project = KAN ORDER BY id ASC", HardLinkTypes: []string{"Blocks"}, AllowWrites: true, Account: project.AccountConfig{User: "user-1", Email: "user@example.test", Env: "BL_JIRA_TEST_TOKEN"}, HTTP: client, Scheduler: remote.NewSchedulerWithClock(func() time.Time { return f.now }), Secrets: secrets, Credentials: &remote.Credentials{Secrets: secrets}})
	if err != nil {
		t.Fatal(err)
	}
	return s, f, secrets
}
func (f *fixture) serve(w http.ResponseWriter, r *http.Request) {
	user, password, ok := r.BasicAuth()
	if !ok || user != "user@example.test" || password != "jira-canary-secret" {
		f.t.Error("missing explicit Basic credential")
		w.WriteHeader(401)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	prefix := ""
	if f.cloudID != "" {
		prefix = "/ex/jira/" + f.cloudID
	}
	if board, ok := strings.CutPrefix(r.URL.Path, prefix+"/rest/agile/1.0/board/"); ok {
		f.boardCalls++
		if f.agileDown || board != "7/sprint" || r.URL.Query().Get("state") != "active,future" {
			w.WriteHeader(403)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"values": f.boardSprints, "isLast": true})
		return
	}
	if agile, ok := strings.CutPrefix(r.URL.Path, prefix+"/rest/agile/1.0/"); ok && r.Method == http.MethodPost {
		f.writes, f.lastPath = f.writes+1, agile
		if json.NewDecoder(r.Body).Decode(&f.last) != nil {
			f.t.Error("invalid write body")
		}
		f.sprints = nil
		if id, ok := strings.CutPrefix(strings.TrimSuffix(agile, "/issue"), "sprint/"); ok {
			n, _ := strconv.Atoi(id)
			f.sprints = []any{sprintRow(n, "future", "", "")}
		}
		w.WriteHeader(204)
		return
	}
	if !strings.HasPrefix(r.URL.Path, prefix+"/rest/api/3/") {
		f.t.Errorf("wrong gateway path: %s", r.URL.Path)
	}
	path := strings.TrimPrefix(r.URL.Path, prefix+"/rest/api/3/")
	var result any
	switch {
	case path == "serverInfo":
		site := "https://example.atlassian.net"
		if f.wrongSite {
			site = "https://other.atlassian.net"
		}
		result = map[string]string{"baseUrl": site}
	case path == "field":
		f.fieldCalls++
		result = []any{
			map[string]any{"id": "customfield_10001", "name": "Sprint", "schema": map[string]string{"custom": "com.example:sprint-lookalike"}},
			map[string]any{"id": "customfield_10020", "name": "Iteration", "schema": map[string]string{"custom": "com.pyxis.greenhopper.jira:gh-sprint"}},
		}
	case strings.HasSuffix(path, "/changelog"):
		f.changelogPath = path
		start, _ := strconv.Atoi(r.URL.Query().Get("startAt"))
		f.changelogStarts = append(f.changelogStarts, start)
		values := []any{}
		for n := start; n < min(start+100, f.changelog); n++ {
			values = append(values, map[string]any{"id": strconv.Itoa(n), "author": map[string]string{"displayName": "Ann"}, "created": "2026-01-01T00:00:00.000+0000", "items": []any{map[string]string{"field": "status", "fromString": "To Do", "toString": "In Progress"}, map[string]string{"field": "description", "fromString": "old\ntext", "toString": "new"}}})
		}
		result = map[string]any{"startAt": start, "maxResults": 100, "total": f.changelog, "isLast": start+len(values) >= f.changelog, "values": values}
	case path == "myself":
		result = map[string]any{"accountId": "user-1", "active": true}
	case path == "search/jql":
		f.searches++
		if f.limited {
			f.limited = false
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(429)
			return
		}
		if f.denied {
			w.WriteHeader(403)
			return
		}
		var body map[string]any
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			f.t.Error("invalid search")
		}
		if body["jql"] != "project = KAN ORDER BY id ASC" {
			f.t.Error("JQL scope lost")
		}
		token, _ := body["nextPageToken"].(string)
		f.tokens = append(f.tokens, token)
		switch {
		case f.empty:
			result = map[string]any{"issues": []any{}, "isLast": true}
		case token == "":
			result = map[string]any{"issues": []any{f.row("10001")}, "isLast": false, "nextPageToken": "opaque/one+="}
		case token == "opaque/one+=":
			next := "terminal"
			if f.badToken {
				next = token
			}
			result = map[string]any{"issues": []any{f.row("10002")}, "isLast": false, "nextPageToken": next}
		default:
			result = map[string]any{"issues": []any{}, "isLast": true}
		}
	case strings.HasSuffix(path, "/transitions") && r.Method == http.MethodGet:
		fields := map[string]any{}
		if f.required {
			fields["customfield_1"] = map[string]any{"required": true, "hasDefaultValue": false}
		}
		result = map[string]any{"transitions": []any{map[string]any{"id": "21", "name": "Start", "to": map[string]any{"id": "2", "name": "In Progress", "statusCategory": map[string]string{"key": "indeterminate"}}, "fields": fields}}}
	case strings.HasSuffix(path, "/comment") && r.Method == http.MethodGet:
		result = map[string]any{"startAt": 0, "total": len(f.comments), "comments": f.comments}
	case r.Method == http.MethodGet:
		if f.denied {
			w.WriteHeader(404)
			return
		}
		target := strings.TrimPrefix(path, "issue/")
		switch {
		case target == "10001" || strings.EqualFold(target, "KAN-1") || strings.EqualFold(target, f.key):
			result = f.row("10001")
		case target == "10002" || strings.EqualFold(target, "KAN-2"):
			result = f.row("10002")
		case target == "99999":
			// Simulates a mismatched numeric identity returned by Jira.
			result = f.row("10001")
		default:
			result = f.row(target)
		}
	default:
		f.writes++
		f.writePaths = append(f.writePaths, path)
		if json.NewDecoder(r.Body).Decode(&f.last) != nil {
			f.t.Error("invalid write body")
		}
		if f.failWrite {
			w.WriteHeader(500)
			return
		}
		if f.limitWrite {
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(429)
			return
		}
		switch {
		case strings.HasSuffix(path, "/transitions"):
			f.status, f.category = "In Progress", "indeterminate"
		case strings.HasSuffix(path, "/assignee"):
			f.assignee, _ = f.last["accountId"].(string)
		case strings.HasSuffix(path, "/comment"):
			f.comments = append(f.comments, map[string]any{"id": "10", "created": "2026-10-23T01:00:00.000+0000", "author": map[string]string{"accountId": "user-1"}, "body": f.last["body"]})
		}
		w.WriteHeader(204)
		return
	}
	if err := json.NewEncoder(w).Encode(result); err != nil {
		f.t.Error(err)
	}
}
func read(t *testing.T, s source.Source) model.Item {
	t.Helper()
	item, err := s.Read(context.Background(), "10001")
	if err != nil {
		t.Fatal(err)
	}
	return item
}
func reason(err error) string {
	var refusal *source.Error
	if errors.As(err, &refusal) {
		return refusal.Reason
	}
	return ""
}

// A changelog past the bound skips ahead so the newest entries are kept, and
// a multi-line or long value is summarized as changed.
func TestActivityChangelog(t *testing.T) {
	s, f, _ := setup(t)
	f.changelog = source.ActivityLimit + 2
	activity, truncated, err := s.Activity(context.Background(), model.Item{Ref: model.Ref{Source: "jira", ID: "KAN-1"}, Fields: map[string]any{"id": "10001"}})
	if err != nil || !truncated || len(activity) != source.ActivityLimit {
		t.Fatalf("activity: %d entries truncated=%v: %v", len(activity), truncated, err)
	}
	if f.changelogPath != "issue/10001/changelog" {
		t.Fatalf("changelog path = %q, want issue/10001/changelog", f.changelogPath)
	}
	if f.changelogStarts[0] != 0 || f.changelogStarts[1] != 2 || activity[0].ID != "2" {
		t.Fatalf("starts %v, first %s", f.changelogStarts[:2], activity[0].ID)
	}
	if a := activity[0]; a.Actor != "Ann" || a.Summary != "status To Do → In Progress; description changed" || !a.Time.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("entry %+v", a)
	}
}

// A scoped token gateway must not silently bind the wrong site to claim keys.
func TestScopedGatewaySiteBinding(t *testing.T) {
	s, _, _ := setup(t, "cloud-1")
	item := read(t, s)
	if item.Fields["site"] != "https://example.atlassian.net" {
		t.Fatal("gateway replaced stable site identity")
	}
	s2, f2, _ := setup(t, "cloud-1")
	f2.wrongSite = true
	if _, err := s2.Read(context.Background(), "10001"); err == nil {
		t.Fatal("wrong cloudId/site binding accepted")
	}
}

// Search tokens must be followed through the empty terminal page, while a
// permission loss or empty visible search must not delete cached issues.
func TestPagingCoveragePermissionAndRetry(t *testing.T) {
	s, f, secrets := setup(t)
	ctx := context.Background()
	wrapped := remote.New(s, cache.New(filepath.Join(t.TempDir(), "cache"), "project", "jira", "scope"), secrets)
	delta, err := wrapped.Load(ctx, source.Cursor{})
	if err != nil || delta.Coverage != source.Partial || len(delta.Items) != 2 || len(f.tokens) != 3 || f.tokens[1] != "opaque/one+=" {
		t.Fatalf("paging: %+v %v tokens=%v", delta, err, f.tokens)
	}
	if len(delta.Findings) == 0 || delta.Items[0].Ref.ID != "KAN-1" || delta.Items[1].Ref.ID != "KAN-2" || delta.Items[0].Fields["id"] != "10001" || len(delta.Items[0].BlockedBy) != 1 || delta.Items[0].BlockedBy[0].ID != "OTHER-2" {
		t.Fatalf("missing partial evidence or hard edge: %+v", delta)
	}
	f.empty = true
	delta, err = wrapped.Load(ctx, source.Cursor{})
	if err != nil || len(delta.Items) != 2 || !delta.Stale[delta.Items[0].Ref] {
		t.Fatalf("empty search erased cached rows: %+v %v", delta, err)
	}
	f.empty = false
	f.denied = true
	_, err = wrapped.Load(ctx, source.Cursor{})
	if err == nil {
		t.Fatal("permission loss was not reported")
	}
	delta, err = wrapped.LoadInitial(ctx)
	if err != nil || delta.Coverage != source.Unknown || len(delta.Items) != 2 || !delta.Stale[delta.Items[0].Ref] {
		t.Fatalf("permission loss erased cache: %+v %v", delta, err)
	}
	if _, err = s.Read(ctx, "10001"); reason(err) != "not-found" {
		t.Fatalf("404 read: reason=%q err=%v, want not-found", reason(err), err)
	}
	if _, err = wrapped.Read(ctx, "BL-1"); reason(err) != "not-found" {
		t.Fatalf("404 unqualified key through remote wrapper: reason=%q err=%v, want not-found", reason(err), err)
	}
	f.denied = false
	f.limited = true
	_, err = s.Load(ctx, source.Cursor{})
	var diagnostic remote.ScheduleDiagnostic
	if !errors.As(err, &diagnostic) || diagnostic.Code != "rate-limited" || !diagnostic.RetryAt.Equal(f.now.Add(2*time.Second)) {
		t.Fatalf("rate limit: %v", err)
	}
	requests := f.searches
	if _, err = s.Load(ctx, source.Cursor{}); err == nil || f.searches != requests {
		t.Fatal("retry sent before deadline")
	}
	f.now = f.now.Add(2 * time.Second)
	if delta, err = s.Load(ctx, source.Cursor{}); err != nil || len(delta.Items) != 2 {
		t.Fatalf("retry after deadline: %+v %v", delta, err)
	}
	f.badToken = true
	if _, err = s.Load(ctx, source.Cursor{}); err == nil {
		t.Fatal("repeated page token accepted")
	}
}

// A cross-project display-key change must not rekey a claim, and cache merge
// and observation must replace the superseded key without leaving a stale row.
// Resolution and dependency changes remain visible even if Jira's updated
// timestamp is unchanged.
func TestMoveIdentityAndUnsuccessfulResolution(t *testing.T) {
	s, f, secrets := setup(t)
	ctx := context.Background()
	before := read(t, s)
	if before.Ref.ID != "KAN-1" || before.Fields["id"] != "10001" || before.Fields["key"] != "KAN-1" {
		t.Fatalf("initial identity: %+v", before)
	}
	for _, lookup := range []string{"kan-1", "KAN-1", "10001"} {
		got, err := s.Read(ctx, lookup)
		if err != nil || got.Ref.ID != "KAN-1" || got.Fields["id"] != "10001" {
			t.Fatalf("Read(%q): %+v %v", lookup, got, err)
		}
	}
	for _, bad := range []string{"", "0123", "KAN-0", "1ABC-1", "../10001", "KAN-1?x=1", "not a key"} {
		if _, err := s.Read(ctx, bad); reason(err) != "invalid-id" {
			t.Fatalf("Read(%q) reason=%q err=%v, want invalid-id", bad, reason(err), err)
		}
	}
	if _, err := s.Read(ctx, "99999"); reason(err) != "unavailable" {
		t.Fatalf("mismatched numeric ID: reason=%q err=%v, want unavailable", reason(err), err)
	}
	cfg := project.Config{Settings: project.Settings{Sources: []project.SourceConfig{{ID: "jira", Type: "jira", Site: "https://EXAMPLE.atlassian.net/", Project: "KAN"}}}}
	first, err := worklease.New(cfg).Resource(before)
	if err != nil {
		t.Fatal(err)
	}
	// Populate cache before the move so we verify both RemoteObserve and Merge.
	store := cache.New(filepath.Join(t.TempDir(), "cache"), "project", "jira", "scope")
	wrapped := remote.New(s, store, secrets)
	if delta, err := wrapped.Load(ctx, source.Cursor{}); err != nil || len(delta.Items) != 2 || delta.Items[0].Ref.ID != "KAN-1" {
		t.Fatalf("pre-move load: %+v %v", delta, err)
	}

	f.key = "MOVED-72"
	f.status, f.category, f.resolution = "Closed", "done", "Won't Do"
	for _, lookup := range []string{"kan-1", "KAN-1", "10001", "MOVED-72", "moved-72"} {
		got, err := s.Read(ctx, lookup)
		if err != nil || got.Ref.ID != "MOVED-72" || got.Fields["id"] != "10001" || got.Fields["key"] != "MOVED-72" {
			t.Fatalf("post-move Read(%q): %+v %v", lookup, got, err)
		}
	}
	after := read(t, s)
	cfg.Sources[0].Project = "MOVED"
	second, err := worklease.New(cfg).Resource(after)
	want, _ := worklease.Key("generic", "https://example.atlassian.net", "10001")
	if err != nil || first != second || second != want || after.Ref.ID != "MOVED-72" || after.Category != model.Canceled || after.Status != "Closed" || after.Fields["key"] != "MOVED-72" || before.Version == after.Version {
		t.Fatalf("move/resolution: %s %s %s %+v %v", first, second, want, after, err)
	}

	// Single-item read of the old key through remote wrapper replaces the cached row.
	if observed, err := wrapped.Read(ctx, "KAN-1"); err != nil || observed.Ref.ID != "MOVED-72" {
		t.Fatalf("wrapped.Read(KAN-1): %+v %v", observed, err)
	}
	cached, err := store.RemoteCached(ctx)
	if err != nil || len(cached.Items) != 2 || cached.Items[0].Ref.ID != "MOVED-72" || cached.Items[1].Ref.ID != "KAN-2" || len(cached.Stale) != 0 {
		t.Fatalf("cache after RemoteObserve move: items=%v stale=%v err=%v", []model.Ref{cached.Items[0].Ref, cached.Items[1].Ref}, cached.Stale, err)
	}

	// Fresh cache with KAN-1 followed by Load + source.Merge replaces KAN-1 with MOVED-72.
	f.key = "KAN-1"
	store2 := cache.New(filepath.Join(t.TempDir(), "cache2"), "project", "jira", "scope")
	wrapped2 := remote.New(s, store2, secrets)
	if _, err := wrapped2.Load(ctx, source.Cursor{}); err != nil {
		t.Fatal(err)
	}
	f.key = "MOVED-72"
	merged, err := wrapped2.Load(ctx, source.Cursor{})
	if err != nil || len(merged.Items) != 2 || merged.Items[0].Ref.ID != "MOVED-72" || merged.Items[1].Ref.ID != "KAN-2" || len(merged.Stale) != 0 {
		t.Fatalf("merged after move: len=%d stale=%v err=%v", len(merged.Items), merged.Stale, err)
	}
}

// Writes must refuse stale comments/relations/workflows, unoffered transitions,
// and unconfirmed single-assignee replacement before sending any mutation.
func TestDiscoveredTransitionsAndVersionedWrites(t *testing.T) {
	s, f, _ := setup(t)
	ctx := context.Background()
	item := read(t, s)
	mutation := model.Mutation{Ref: item.Ref, ExpectedVersion: item.Version, Op: model.Set, Field: "status", Value: "In Progress"}
	f.required = true
	if got := read(t, s).Fields["jiraTransitions"].(map[string]any); len(got) != 0 {
		t.Fatalf("required-field transition offered: %v", got)
	}
	if _, err := s.Apply(ctx, mutation); reason(err) != "conflict" || f.writes != 0 {
		t.Fatalf("changed workflow: %v", err)
	}
	f.required = false
	mutation.Value = "Done"
	if _, err := s.Apply(ctx, mutation); reason(err) != "rejected" || f.writes != 0 {
		t.Fatalf("unavailable transition: %v", err)
	}
	mutation.Value = "In Progress"
	updated, err := s.Apply(ctx, mutation)
	if err != nil || updated.Category != model.Active || f.writes != 1 {
		t.Fatalf("transition: %+v %v", updated, err)
	}
	if _, err = s.Apply(ctx, mutation); reason(err) != "conflict" || f.writes != 1 {
		t.Fatalf("stale transition: %v", err)
	}
	mutation = model.Mutation{Ref: item.Ref, ExpectedVersion: updated.Version, Op: model.Set, Field: "assignees", Value: []string{"new-user"}}
	if _, err = s.Apply(ctx, mutation); reason(err) != "rejected" || f.writes != 1 {
		t.Fatalf("missing confirmation: %v", err)
	}
	mutation.Confirmed = true
	updated, err = s.Apply(ctx, model.Mutation{Ref: item.Ref, ExpectedVersion: updated.Version, Op: model.Batch, Changes: []model.Mutation{mutation}, Confirmed: true})
	if err != nil || len(updated.Assignees) != 1 || updated.Assignees[0] != "new-user" {
		t.Fatalf("replacement: %+v %v", updated, err)
	}
	mutation = model.Mutation{Ref: item.Ref, ExpectedVersion: updated.Version, Op: model.AppendComment, Text: "hello & café\nsecond line"}
	updated, err = s.Apply(ctx, mutation)
	if err != nil || len(updated.Comments) != 1 || updated.Comments[0].Body != "hello & café\nsecond line" {
		t.Fatalf("ADF comment: %+v %v", updated, err)
	}
	if _, err = s.Apply(ctx, mutation); reason(err) != "conflict" || f.writes != 3 {
		t.Fatalf("comment state not versioned: %v", err)
	}
	if want := []string{"issue/10001/transitions", "issue/10001/assignee", "issue/10001/comment"}; !slices.Equal(f.writePaths, want) {
		t.Fatalf("write paths = %v, want %v (numeric ID)", f.writePaths, want)
	}
	f.failWrite = true
	mutation.ExpectedVersion = updated.Version
	if _, err = s.Apply(ctx, mutation); reason(err) != "unknown-outcome" || f.writes != 4 {
		t.Fatalf("uncertain mutation retried or hidden: %v writes=%d", err, f.writes)
	}
	// A 429 proves the write was not applied; report when to retry, not an unknown outcome.
	f.failWrite, f.limitWrite = false, true
	var diagnostic remote.ScheduleDiagnostic
	if _, err = s.Apply(ctx, mutation); !errors.As(err, &diagnostic) || diagnostic.Code != "rate-limited" {
		t.Fatalf("rate-limited write: %v", err)
	}
}

// Versions exclude the sprint, so a stale observed sprint must be caught before
// dispatch, and a foreign or missing key must be refused without a request.
func TestSprintWrites(t *testing.T) {
	s, f, _ := setup(t)
	ctx := context.Background()
	f.sprints = []any{sprintRow(42, "future", "", "")}
	item := read(t, s)
	key := func(id string) string { return "example.atlassian.net/sprint/" + id }
	mutation := model.Mutation{Ref: item.Ref, ExpectedVersion: item.Version, Op: model.Set, Field: "sprint", Value: key("43"), ExpectedSprint: new(key("42"))}
	for _, bad := range []model.Mutation{
		{Ref: item.Ref, ExpectedVersion: item.Version, Op: model.Set, Field: "sprint", Value: "other.atlassian.net/sprint/43", ExpectedSprint: new(key("42"))},
		{Ref: item.Ref, ExpectedVersion: item.Version, Op: model.Set, Field: "sprint", Value: key("43")},
	} {
		if _, err := s.Apply(ctx, bad); reason(err) != "rejected" || f.writes != 0 {
			t.Fatalf("refusal: %v writes=%d", err, f.writes)
		}
	}
	mutation.ExpectedSprint = new("")
	if _, err := s.Apply(ctx, mutation); reason(err) != "conflict" || f.writes != 0 {
		t.Fatalf("stale sprint dispatched: %v writes=%d", err, f.writes)
	}
	mutation.ExpectedSprint = new(key("42"))
	updated, err := s.Apply(ctx, mutation)
	if err != nil || updated.Sprint != key("43") || f.lastPath != "sprint/43/issue" || !slices.Equal(f.last["issues"].([]any), []any{"10001"}) {
		t.Fatalf("move: %q %s %v %v", updated.Sprint, f.lastPath, f.last, err)
	}
	updated, err = s.Apply(ctx, model.Mutation{Ref: item.Ref, ExpectedVersion: updated.Version, Op: model.Set, Field: "sprint", Value: "", ExpectedSprint: new(key("43"))})
	if err != nil || updated.Sprint != "" || f.lastPath != "backlog/issue" || f.writes != 2 {
		t.Fatalf("remove: %q %s %v", updated.Sprint, f.lastPath, err)
	}
}

func sprintRow(id int, state, start, complete string) map[string]any {
	row := map[string]any{"id": id, "name": "Sprint " + strconv.Itoa(id), "state": state, "boardId": 7}
	if start != "" {
		row["startDate"] = start
	}
	if complete != "" {
		row["completeDate"] = complete
	}
	return row
}

// Catches a multi-sprint issue resolving to a stale closed sprint or a later
// future one, a hardcoded sprint field, and sprint requests or version drift
// when no caller asked for sprints.
func TestSprintSelectionAndCatalog(t *testing.T) {
	s, f, secrets := setup(t)
	ctx := context.Background()
	f.sprints = []any{
		sprintRow(40, "closed", "2026-09-01T00:00:00.000Z", "2026-09-14T00:00:00.000Z"),
		sprintRow(43, "future", "2026-11-15T00:00:00.000Z", ""),
		sprintRow(42, "future", "2026-11-01T00:00:00.000Z", ""),
		sprintRow(41, "closed", "2026-09-15T00:00:00.000Z", "2026-10-01T00:00:00.000Z"),
	}
	f.boardSprints = []any{sprintRow(42, "future", "2026-11-01T00:00:00.000Z", ""), sprintRow(43, "future", "2026-11-15T00:00:00.000Z", ""), sprintRow(44, "future", "2026-11-29T00:00:00.000Z", "")}
	plain, err := s.Load(ctx, source.Cursor{})
	if err != nil || f.fieldCalls+f.boardCalls != 0 || plain.Sprints != nil || plain.Items[0].Sprint != "" {
		t.Fatalf("sprint work without demand: field=%d board=%d %+v %v", f.fieldCalls, f.boardCalls, plain.Sprints, err)
	}
	d, err := s.Load(ctx, source.Cursor{Sprints: true})
	if err != nil {
		t.Fatal(err)
	}
	item := d.Items[0]
	if item.Sprint != "example.atlassian.net/sprint/42" || item.Names[item.Sprint] != "Sprint 42" || item.Version != plain.Items[0].Version {
		t.Fatalf("selected %q (%q), version changed %v", item.Sprint, item.Names[item.Sprint], item.Version != plain.Items[0].Version)
	}
	states := map[string]model.SprintState{}
	for _, sprint := range d.Sprints {
		states[strings.TrimPrefix(sprint.Key, "example.atlassian.net/sprint/")] = sprint.State
	}
	if len(states) != 5 || states["44"] != model.SprintFuture || states["41"] != model.SprintClosed || f.fieldCalls != 1 || f.boardCalls != 1 {
		t.Fatalf("catalog %v field=%d board=%d", states, f.fieldCalls, f.boardCalls)
	}
	// Active wins over future; with only closed sprints the latest closed wins.
	f.sprints = append(f.sprints, sprintRow(45, "active", "2026-10-20T00:00:00.000Z", ""))
	if item = read(t, s); item.Sprint != "example.atlassian.net/sprint/45" {
		t.Fatalf("active sprint not selected: %q", item.Sprint)
	}
	f.sprints = []any{sprintRow(41, "closed", "", "2026-10-01T00:00:00.000Z"), sprintRow(40, "closed", "", "2026-09-14T00:00:00.000Z")}
	if item = read(t, s); item.Sprint != "example.atlassian.net/sprint/41" {
		t.Fatalf("latest closed sprint not selected: %q", item.Sprint)
	}
	// A closed board sprint list degrades to issue-embedded states with a warning.
	f.agileDown = true
	d, err = s.Load(ctx, source.Cursor{Sprints: true})
	if err != nil || len(d.Sprints) != 2 || f.fieldCalls != 1 || !slices.ContainsFunc(d.Findings, func(f source.Finding) bool { return f.Code == "jira-agile-unavailable" }) {
		t.Fatalf("agile fallback: %+v %+v %v", d.Sprints, d.Findings, err)
	}
	// Jira has no cursor value; sprint demand must still persist in a shared
	// cache, or a sprint-free process strips the catalog for everyone.
	f.agileDown = false
	wrapped := remote.New(s, cache.New(filepath.Join(t.TempDir(), "cache"), "project", "jira", "scope"), secrets)
	if _, err = wrapped.Load(ctx, source.Cursor{Sprints: true}); err != nil {
		t.Fatal(err)
	}
	if d, err = wrapped.Load(ctx, source.Cursor{}); err != nil || len(d.Sprints) == 0 {
		t.Fatalf("sprint demand not sticky: %+v %v", d.Sprints, err)
	}
}

// Catches Jira resolutiondate missing from search or single-item reads, adding
// extra requests, or changing item versions on upgrade.
func TestFlowResolutionDateExcludedFromVersion(t *testing.T) {
	s, f, _ := setup(t)
	ctx := context.Background()
	f.status = "Done"
	f.category = "done"
	f.resolution = "Done"

	plain, err := s.Load(ctx, source.Cursor{})
	if err != nil || len(plain.Items) == 0 {
		t.Fatalf("plain load: %+v %v", plain, err)
	}
	baseVersion := plain.Items[0].Version
	baseSearches := f.searches

	f.resolutionDate = "2026-10-23T11:30:00.000+0000"
	wantClosed := time.Date(2026, 10, 23, 11, 30, 0, 0, time.UTC)
	f.searches = 0

	// Search load carries resolutiondate with no added search request.
	full, err := s.Load(ctx, source.Cursor{})
	if err != nil || len(full.Items) != len(plain.Items) {
		t.Fatalf("full load: %+v %v", full, err)
	}
	if f.searches != baseSearches {
		t.Fatalf("searches = %d, want %d (no added request)", f.searches, baseSearches)
	}
	got := full.Items[0]
	if !got.Closed.Equal(wantClosed) || !got.Started.IsZero() {
		t.Fatalf("search times: started=%v closed=%v, want zero and %v", got.Started, got.Closed, wantClosed)
	}
	if got.Version != baseVersion {
		t.Fatalf("version changed when resolutiondate added: got %s want %s", got.Version, baseVersion)
	}

	// Single-item read carries resolutiondate and same version.
	item, err := s.Read(ctx, "10001")
	if err != nil || !item.Closed.Equal(wantClosed) || item.Version != baseVersion {
		t.Fatalf("single read: closed=%v version=%s err=%v", item.Closed, item.Version, err)
	}
}
