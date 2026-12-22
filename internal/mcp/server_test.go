package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/itemjson"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/oauth"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/testkit"
)

func TestOAuthDiagnosticsUseStableMCPFailureShape(t *testing.T) {
	codes := []string{
		oauth.CodeAuthenticationRequired, oauth.CodeProviderUnavailable, oauth.CodeTokenExpired,
		oauth.CodeGrantRevoked, oauth.CodeInsufficientScope, oauth.CodeSSORequired,
		oauth.CodeRateLimited, oauth.CodeProviderDown, oauth.CodePrincipalMismatch,
		oauth.CodeNotOptedIn, oauth.CodeStorageUnavailable, oauth.CodeInteractionRequired,
	}
	for _, code := range codes {
		t.Run(code, func(t *testing.T) {
			diagnostic := oauth.Failure(code, time.Time{})
			result, _, err := failed[any](ErrorReason(diagnostic), engine.ErrorMessage(diagnostic))
			if err != nil || result == nil || !result.IsError || len(result.Content) != 1 {
				t.Fatalf("MCP diagnostic result: %#v %v", result, err)
			}
			var response map[string]string
			text := result.Content[0].(*mcp.TextContent).Text
			if json.Unmarshal([]byte(text), &response) != nil || response["reason"] != code || response["message"] == "" {
				t.Fatalf("MCP diagnostic shape: %s", text)
			}
		})
	}
}

func TestFoundationToolsAndWriteGuards(t *testing.T) {
	home := testkit.Isolate(t)
	root := filepath.Join(home, "repo")
	common := filepath.Join(root, ".git")
	for _, dir := range []string{common, filepath.Join(root, "items"), filepath.Join(home, "cache")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := project.Config{Settings: project.Settings{Project: project.ProjectConfig{ID: "test"}, Sources: []project.SourceConfig{{ID: "tasks", Type: "native", Path: filepath.Join(root, "items"), Prefix: "BL"}}, Statuses: []project.StatusConfig{{Key: "draft", Category: "backlog"}, {Key: "todo", Category: "todo"}, {Key: "done", Category: "done"}}, Ready: project.ReadyConfig{Statuses: []string{"todo"}, SatisfiedBy: []string{"done"}, SkipContainers: true}}, Discovery: project.Discovery{ControlRoot: root, CommonDir: common}, Paths: project.Paths{CacheDir: filepath.Join(home, "cache")}}
	server := New(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, ct := mcp.NewInMemoryTransports()
	serverSession, err := server.server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "test"}, nil)
	session, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	call := func(name string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		result, e := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if e != nil {
			t.Fatalf("%s: %v", name, e)
		}
		return result
	}
	assertErr := func(result *mcp.CallToolResult, want string) {
		t.Helper()
		if !result.IsError || len(result.Content) == 0 {
			t.Fatalf("expected %s failure: %#v", want, result)
		}
		text := result.Content[0].(*mcp.TextContent).Text
		var response map[string]string
		if err := json.Unmarshal([]byte(text), &response); err != nil || response["reason"] != want {
			t.Fatalf("wanted reason %s; got %s", want, text)
		}
	}
	// show must use the bl show --json names, which agents pass back verbatim.
	show := func(id string) (itemjson.Detail, map[string]any) {
		t.Helper()
		got := call("show", map[string]any{"id": id})
		if got.IsError {
			t.Fatalf("show: %#v", got)
		}
		b, _ := json.Marshal(got.StructuredContent)
		var detail itemjson.Detail
		var raw map[string]any
		if json.Unmarshal(b, &detail) != nil || json.Unmarshal(b, &raw) != nil {
			t.Fatalf("show shape: %s", b)
		}
		return detail, raw
	}
	created := call("create", map[string]any{"title": "Draft", "status": "draft"})
	if created.IsError {
		t.Fatalf("create draft: %#v", created)
	}
	var draft ItemResult
	encoded, _ := json.Marshal(created.StructuredContent)
	if err := json.Unmarshal(encoded, &draft); err != nil {
		t.Fatal(err)
	}
	if draft.Item.Status != "draft" {
		t.Fatalf("draft status: %#v", draft.Item)
	}
	if got := call("next", map[string]any{}); got.IsError {
		t.Fatalf("next: %#v", got)
	} else {
		var result NextResult
		b, _ := json.Marshal(got.StructuredContent)
		_ = json.Unmarshal(b, &result)
		if len(result.Items) != 0 || result.Summary != (engine.ReadinessSummary{}) {
			t.Fatalf("draft was ready or summary nonzero: %#v", result)
		}
	}
	originalSources := server.cfg.Sources
	server.cfg.Sources = append([]project.SourceConfig(nil), originalSources...)
	server.cfg.Sources[0].Type = "unknown"
	assertErr(call("next", map[string]any{}), "rejected")
	server.cfg.Sources = originalSources
	assertErr(call("create", map[string]any{"title": "Bad", "status": "unknown"}), "rejected")
	entries, err := os.ReadDir(filepath.Join(root, "items"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("unknown status wrote item: %v", entries)
	}
	assertErr(call("show", map[string]any{"id": "missing"}), "not-found")
	// The server's checkout isn't the caller's, so "." names nothing here.
	assertErr(call("show", map[string]any{"id": "."}), "usage")
	assertErr(call("query", map[string]any{"query": "badfield:value"}), "usage")
	created = call("create", map[string]any{"title": "Ready"})
	if created.IsError {
		t.Fatalf("create: %#v", created)
	}
	var ready ItemResult
	encoded, _ = json.Marshal(created.StructuredContent)
	if err := json.Unmarshal(encoded, &ready); err != nil {
		t.Fatal(err)
	}
	if ready.Item.Version == "" {
		t.Fatal("create omitted version")
	}
	if got := call("next", map[string]any{}); got.IsError {
		t.Fatalf("next: %#v", got)
	} else {
		var result NextResult
		b, _ := json.Marshal(got.StructuredContent)
		_ = json.Unmarshal(b, &result)
		if len(result.Items) != 1 || result.Summary.ReadyUnclaimed != 1 || result.Summary.ActiveClaims != 0 || result.Summary.BlockedByInFlight != 0 || result.Summary.BlockedExternally != 0 {
			t.Fatalf("next summary: %#v", result)
		}
	}
	if got := call("next", map[string]any{"explain": true}); got.IsError {
		t.Fatalf("next explain: %#v", got)
	} else {
		var result NextResult
		b, _ := json.Marshal(got.StructuredContent)
		_ = json.Unmarshal(b, &result)
		if len(result.Explanations) == 0 || result.Summary.ReadyUnclaimed != 1 {
			t.Fatalf("next explain summary: %#v", result)
		}
	}
	q := call("query", map[string]any{"query": "status:todo"})
	if q.IsError {
		t.Fatalf("query: %#v", q)
	}
	numericID := strings.TrimPrefix(ready.Item.ID, "BL-")
	child := call("create", map[string]any{"title": "Child", "parent": numericID, "blocked_by": []string{numericID}, "milestone": "m1", "due": "2030-01-02", "priority": "high", "labels": []string{"agent"}})
	if child.IsError {
		t.Fatalf("create quick-add fields: %#v", child.Content)
	}
	var childResult ItemResult
	encoded, _ = json.Marshal(child.StructuredContent)
	if err := json.Unmarshal(encoded, &childResult); err != nil {
		t.Fatal(err)
	}
	childDetail, raw := show(childResult.Item.ID)
	target := "tasks:" + ready.Item.ID
	meta := childDetail.Metadata
	if meta["parent"] != target || len(meta["blockedBy"].([]any)) != 1 || meta["blockedBy"].([]any)[0] != target || meta["milestone"] != "m1" || meta["due"] != "2030-01-02" || childDetail.Item.Priority != "high" || len(meta["labels"].([]any)) != 1 || meta["labels"].([]any)[0] != "agent" {
		t.Fatalf("create quick-add fields: %#v", childDetail)
	}
	if item, _ := raw["item"].(map[string]any); item["version"] != childResult.Item.Version || item["id"] != childResult.Item.ID {
		t.Fatalf("show item names: %#v", raw)
	}
	// A newline would split one criterion into Markdown the parser reads back differently.
	assertErr(call("create", map[string]any{"title": "Bad criterion", "criteria": []string{"one\n- [ ] two"}}), "usage")
	// MCP resolves the target with bl new's rules, so an unknown source is a usage error.
	assertErr(call("create", map[string]any{"title": "Nowhere", "source": "nope"}), "usage")
	path := filepath.Join(root, "items", ready.Item.ID+".md")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	assertErr(call("update", map[string]any{"id": ready.Item.ID, "version": "stale", "fields": map[string]any{"title": "No write"}}), "conflict")
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("stale update changed item bytes")
	}
	updated := call("update", map[string]any{"id": ready.Item.ID, "version": ready.Item.Version, "fields": map[string]any{"title": "Updated", "labels+": []string{"mcp"}}})
	if updated.IsError {
		t.Fatalf("update: %#v", updated.Content[0].(*mcp.TextContent).Text)
	}
	updated, _ = session.CallTool(ctx, &mcp.CallToolParams{Name: "update", Arguments: map[string]any{"id": ready.Item.ID, "fields": map[string]any{"labels-": []string{"mcp"}}}})
	if updated.IsError {
		t.Fatalf("list remove update: %#v", updated)
	}
	var afterList ItemResult
	b, _ := json.Marshal(updated.StructuredContent)
	if err := json.Unmarshal(b, &afterList); err != nil {
		t.Fatal(err)
	}
	listed, _ := show(ready.Item.ID)
	if labels, _ := listed.Metadata["labels"].([]any); slices.Contains(labels, any("mcp")) {
		t.Fatal("list -= did not remove label")
	}
	// Section replacement must target the requested section and honor the same
	// version guard as field updates, rather than bypassing concurrency checks.
	replaced := call("update", map[string]any{"id": ready.Item.ID, "version": afterList.Item.Version, "operation": "replace_section", "section": "summary", "text": "Delivered"})
	if replaced.IsError {
		t.Fatalf("replace section: %#v", replaced)
	}
	var afterSection ItemResult
	b, _ = json.Marshal(replaced.StructuredContent)
	if err := json.Unmarshal(b, &afterSection); err != nil {
		t.Fatal(err)
	}
	if sectioned, _ := show(ready.Item.ID); sectioned.Sections["summary"] != "Delivered" {
		t.Fatalf("section replacement: %#v", sectioned.Sections)
	}
	before, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	assertErr(call("update", map[string]any{"id": ready.Item.ID, "version": afterList.Item.Version, "operation": "replace_section", "section": "summary", "text": "Stale"}), "conflict")
	after, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("stale section replacement changed item bytes")
	}
	// A swapped before/after places the item on the wrong side without an error.
	ranks := func() (string, string) {
		a, _ := show(ready.Item.ID)
		b, _ := show(childResult.Item.ID)
		return a.Metadata["rank"].(string), b.Metadata["rank"].(string)
	}
	for _, side := range []string{"after", "before"} {
		if moved := call("update", map[string]any{"id": childResult.Item.ID, "operation": "move", side: ready.Item.ID}); moved.IsError {
			t.Fatalf("move %s: %#v", side, moved.Content)
		}
		parent, child := ranks()
		if child == "" || (side == "after") != (parent != "" && parent < child) {
			t.Fatalf("move %s: parent rank %q, child rank %q", side, parent, child)
		}
	}
	assertErr(call("update", map[string]any{"id": childResult.Item.ID, "operation": "move"}), "usage")
	appended := call("append", map[string]any{"id": ready.Item.ID, "kind": "note", "text": "note"})
	if appended.IsError {
		t.Fatalf("append: %#v", appended)
	}
	assertErr(call("append", map[string]any{"id": ready.Item.ID, "kind": "other", "text": "x"}), "rejected")
	criterion := call("criteria", map[string]any{"id": ready.Item.ID, "operation": "add", "text": "Acceptance"})
	if criterion.IsError {
		t.Fatalf("criteria add: %#v", criterion)
	}
	evidence := call("criteria", map[string]any{"id": ready.Item.ID, "operation": "check", "index": 1, "evidence": "reason"})
	if evidence.IsError {
		t.Fatalf("single-line evidence containing r/n: %#v", evidence)
	}
	shownPlain, _ := show(ready.Item.ID)
	if len(shownPlain.Criteria) != 1 || shownPlain.Criteria[0].Evidence != "reason" || shownPlain.Criteria[0].Proof == nil || *shownPlain.Criteria[0].Proof != (model.EvidenceProof{Kind: model.EvidenceClaimed, Note: "reason"}) {
		t.Fatalf("show plain proof: %+v", shownPlain.Criteria)
	}
	// Commit with 40-char lowercase hex canonicalizes to 12 chars in claimed form.
	fullCommit := "3ff4dea0c1b29999888877776666555544443333"
	stamped := call("criteria", map[string]any{"id": ready.Item.ID, "operation": "check", "index": 1, "evidence": "tour step 4", "commit": fullCommit})
	if stamped.IsError {
		t.Fatalf("criteria check with commit: %#v", stamped)
	}
	shownStamped, _ := show(ready.Item.ID)
	wantEv := "claimed 3ff4dea0c1b2: tour step 4"
	if len(shownStamped.Criteria) != 1 || shownStamped.Criteria[0].Evidence != wantEv || shownStamped.Criteria[0].Proof == nil || *shownStamped.Criteria[0].Proof != (model.EvidenceProof{Kind: model.EvidenceClaimed, Commit: "3ff4dea0c1b2", Note: "tour step 4"}) {
		t.Fatalf("show stamped proof: %+v", shownStamped.Criteria)
	}
	// Commit validation: requires check + evidence and 12..64 lowercase hex.
	assertErr(call("criteria", map[string]any{"id": ready.Item.ID, "operation": "check", "index": 1, "commit": "3ff4dea0c1b2"}), "usage")
	assertErr(call("criteria", map[string]any{"id": ready.Item.ID, "operation": "uncheck", "index": 1, "evidence": "x", "commit": "3ff4dea0c1b2"}), "usage")
	assertErr(call("criteria", map[string]any{"id": ready.Item.ID, "operation": "check", "index": 1, "evidence": "x", "commit": "3ff4dea0c1b"}), "usage")
	assertErr(call("criteria", map[string]any{"id": ready.Item.ID, "operation": "check", "index": 1, "evidence": "x", "commit": "3FF4DEA0C1B2"}), "usage")
	// Empty evidence omits proof on show.
	if un := call("criteria", map[string]any{"id": ready.Item.ID, "operation": "uncheck", "index": 1}); un.IsError {
		t.Fatalf("criteria uncheck: %#v", un)
	}
	shownEmpty, _ := show(ready.Item.ID)
	if len(shownEmpty.Criteria) != 1 || shownEmpty.Criteria[0].Evidence != "" || shownEmpty.Criteria[0].Proof != nil {
		t.Fatalf("empty evidence should omit proof: %+v", shownEmpty.Criteria)
	}
	path = filepath.Join(root, "items", ready.Item.ID+".md")
	before, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	assertErr(call("criteria", map[string]any{"id": ready.Item.ID, "operation": "check", "index": 1, "evidence": "line one\nline two"}), "usage")
	after, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("multiline evidence changed item bytes")
	}
	assertErr(call("criteria", map[string]any{"id": ready.Item.ID, "operation": "wat"}), "rejected")
	// Writes without a version must not conflict with each other just because
	// a client sent them without waiting for responses.
	var wg sync.WaitGroup
	results := make([]*mcp.CallToolResult, 8)
	for i := range results {
		req := &mcp.CallToolParams{Name: "update", Arguments: map[string]any{"id": ready.Item.ID, "fields": map[string]any{"title": fmt.Sprint("Concurrent ", i)}}}
		if i%2 == 1 {
			req = &mcp.CallToolParams{Name: "criteria", Arguments: map[string]any{"id": ready.Item.ID, "operation": "uncheck", "index": 1}}
		}
		wg.Go(func() { results[i], _ = session.CallTool(ctx, req) })
	}
	wg.Wait()
	for _, result := range results {
		if result == nil || result.IsError {
			t.Fatalf("concurrent implicit-version write: %#v", result)
		}
	}
	tools, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	foundCreate, foundCriteria := false, false
	for _, tool := range tools.Tools {
		if tool.Name == "create" {
			foundCreate = true
			schema, _ := json.Marshal(tool.InputSchema)
			for _, option := range []string{"status", "description", "criteria", "source", "version"} {
				if !contains(string(schema), option) {
					t.Fatalf("create schema lacks CLI new option %q: %s", option, schema)
				}
			}
		}
		if tool.Name == "criteria" {
			foundCriteria = true
			schema, _ := json.Marshal(tool.InputSchema)
			if !contains(string(schema), `"commit"`) {
				t.Fatalf("criteria schema lacks commit: %s", schema)
			}
			for _, forbidden := range []string{`"command"`, `"argv"`, `"args"`} {
				if contains(string(schema), forbidden) {
					t.Fatalf("criteria schema must not offer command execution (%s): %s", forbidden, schema)
				}
			}
		}
	}
	if !foundCreate || !foundCriteria {
		t.Fatal("create or criteria tool missing")
	}
	resource, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: InstructionsURI})
	if err != nil {
		t.Fatal(err)
	}
	if len(resource.Contents) != 1 || resource.Contents[0].Text == "" {
		t.Fatalf("instructions resource missing: %#v", resource)
	}
}
func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

type historySpyCoordinator struct {
	*callCoordinator
	historyCalls int
	epochs       []model.ClaimEpoch
}

func (c *historySpyCoordinator) History(context.Context, string) ([]model.ClaimEpoch, error) {
	c.historyCalls++
	return c.epochs, nil
}

func TestQueryLimitShowSectionAndBuildVersion(t *testing.T) {
	home := testkit.Isolate(t)
	root := filepath.Join(home, "repo")
	common := filepath.Join(root, ".git")
	for _, dir := range []string{common, filepath.Join(root, "items"), filepath.Join(home, "cache")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := project.Config{
		Settings: project.Settings{
			Project:  project.ProjectConfig{ID: "test"},
			Sources:  []project.SourceConfig{{ID: "tasks", Type: "native", Path: filepath.Join(root, "items"), Prefix: "BL"}},
			Statuses: []project.StatusConfig{{Key: "todo", Category: "todo"}, {Key: "done", Category: "done"}},
			Ready:    project.ReadyConfig{Statuses: []string{"todo"}, SatisfiedBy: []string{"done"}},
		},
		Discovery: project.Discovery{ControlRoot: root, CommonDir: common},
		Paths:     project.Paths{CacheDir: filepath.Join(home, "cache")},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Verify build version propagation and fallback to "dev".
	for _, tc := range []struct {
		name    string
		version []string
		want    string
	}{
		{name: "omitted", want: "dev"},
		{name: "empty", version: []string{""}, want: "dev"},
		{name: "explicit", version: []string{"v1.2.3"}, want: "v1.2.3"},
	} {
		t.Run("version/"+tc.name, func(t *testing.T) {
			srv := New(cfg, tc.version...)
			st, ct := mcp.NewInMemoryTransports()
			serverSession, err := srv.server.Connect(ctx, st, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer serverSession.Close()
			clientSession, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "test"}, nil).Connect(ctx, ct, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer clientSession.Close()
			got := clientSession.InitializeResult().ServerInfo.Version
			if got != tc.want {
				t.Fatalf("server version = %q, want %q", got, tc.want)
			}
		})
	}

	server := New(cfg, "v2.0.0")
	spy := &historySpyCoordinator{
		callCoordinator: &callCoordinator{claims: map[string]*model.ClaimInfo{}},
		epochs: []model.ClaimEpoch{{
			ID:         "c1",
			Session:    "sess-1",
			AcquiredAt: time.Unix(100, 0).UTC(),
			ExpiresAt:  time.Unix(200, 0).UTC(),
			EndReason:  "released",
		}},
	}
	server.coordinator = spy

	st, ct := mcp.NewInMemoryTransports()
	serverSession, err := server.server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	call := func(name string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		res, e := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if e != nil {
			t.Fatalf("%s: %v", name, e)
		}
		return res
	}
	assertReason := func(res *mcp.CallToolResult, want string) {
		t.Helper()
		if !res.IsError || len(res.Content) == 0 {
			t.Fatalf("expected %s error, got %#v", want, res)
		}
		var body map[string]string
		text := res.Content[0].(*mcp.TextContent).Text
		if err := json.Unmarshal([]byte(text), &body); err != nil || body["reason"] != want {
			t.Fatalf("expected reason %q, got %s", want, text)
		}
	}

	// Create 3 items with distinct priorities so sort:priority order is deterministic.
	var firstID string
	for _, spec := range []struct{ title, priority, desc string }{
		{"Low item", "low", "Low description"},
		{"Urgent item", "urgent", "Urgent description"},
		{"High item", "high", "High description"},
	} {
		res := call("create", map[string]any{"title": spec.title, "priority": spec.priority, "description": spec.desc})
		if res.IsError {
			t.Fatalf("create %s: %#v", spec.title, res.Content)
		}
		if firstID == "" {
			var created ItemResult
			b, _ := json.Marshal(res.StructuredContent)
			_ = json.Unmarshal(b, &created)
			firstID = created.Item.ID
		}
	}
	if res := call("update", map[string]any{"id": firstID, "operation": "replace_section", "section": "plan", "text": "Step 1"}); res.IsError {
		t.Fatalf("replace_section plan: %#v", res.Content)
	}

	// Query limit: negative rejected, 0/omitted returns all, positive truncates after sorting.
	assertReason(call("query", map[string]any{"query": "status:todo", "limit": -1}), "usage")
	for _, args := range []map[string]any{
		{"query": "status:todo sort:priority"},
		{"query": "status:todo sort:priority", "limit": 0},
	} {
		res := call("query", args)
		if res.IsError {
			t.Fatalf("query %v: %#v", args, res.Content)
		}
		var out ItemsResult
		b, _ := json.Marshal(res.StructuredContent)
		_ = json.Unmarshal(b, &out)
		if len(out.Items) != 3 {
			t.Fatalf("query %v returned %d items, want 3", args, len(out.Items))
		}
	}
	limited := call("query", map[string]any{"query": "status:todo sort:priority", "limit": 2})
	if limited.IsError {
		t.Fatalf("limited query: %#v", limited.Content)
	}
	var out ItemsResult
	b, _ := json.Marshal(limited.StructuredContent)
	_ = json.Unmarshal(b, &out)
	if len(out.Items) != 2 || out.Items[0].Title != "Urgent item" || out.Items[1].Title != "High item" {
		t.Fatalf("limited sorted query = %#v, want [Urgent item, High item]", out.Items)
	}

	// Show section: unknown rejected with usage; valid section filters detail.Sections
	// and skips ClaimHistory/ItemSessions.
	assertReason(call("show", map[string]any{"id": firstID, "section": "unknown"}), "usage")
	if spy.historyCalls != 0 {
		t.Fatalf("unknown section called History %d times", spy.historyCalls)
	}

	secRes := call("show", map[string]any{"id": firstID, "section": "plan"})
	if secRes.IsError {
		t.Fatalf("show section plan: %#v", secRes.Content)
	}
	var secDetail itemjson.Detail
	b, _ = json.Marshal(secRes.StructuredContent)
	_ = json.Unmarshal(b, &secDetail)
	if len(secDetail.Sections) != 1 || secDetail.Sections["plan"] != "Step 1" {
		t.Fatalf("show section plan sections = %#v, want only plan", secDetail.Sections)
	}
	if spy.historyCalls != 0 || len(secDetail.Claims) != 0 || len(secDetail.Sessions) != 0 {
		t.Fatalf("show with section should skip ClaimHistory/ItemSessions: calls=%d claims=%#v sessions=%#v", spy.historyCalls, secDetail.Claims, secDetail.Sessions)
	}

	// Full show without section populates claims and invokes ClaimHistory.
	fullRes := call("show", map[string]any{"id": firstID})
	if fullRes.IsError {
		t.Fatalf("full show: %#v", fullRes.Content)
	}
	var fullDetail itemjson.Detail
	b, _ = json.Marshal(fullRes.StructuredContent)
	_ = json.Unmarshal(b, &fullDetail)
	if spy.historyCalls != 1 || len(fullDetail.Claims) != 1 || len(fullDetail.Sections) < 2 {
		t.Fatalf("full show should call History and return all sections: calls=%d claims=%#v sections=%#v", spy.historyCalls, fullDetail.Claims, fullDetail.Sections)
	}
}

// Catches MCP update(operation="done") omitting evidenceRequest under suggest
// or allowing done / writing under require when checked evidence is missing.
func TestEvidenceGateMCP(t *testing.T) {
	home := testkit.Isolate(t)
	root := filepath.Join(home, "repo")
	common := filepath.Join(root, ".git")
	for _, dir := range []string{common, filepath.Join(root, "items"), filepath.Join(home, "cache")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	baseCfg := func(mode string) project.Config {
		return project.Config{
			Settings: project.Settings{
				Project:  project.ProjectConfig{ID: "test"},
				Sources:  []project.SourceConfig{{ID: "tasks", Type: "native", Path: filepath.Join(root, "items"), Prefix: "BL"}},
				Statuses: []project.StatusConfig{{Key: "todo", Category: "todo"}, {Key: "in-progress", Category: "active"}, {Key: "done", Category: "done"}},
				Workflow: project.WorkflowConfig{Start: "in-progress", Done: "done"},
				Ready:    project.ReadyConfig{Statuses: []string{"todo"}, SatisfiedBy: []string{"done"}, SkipContainers: true},
				Evidence: project.EvidenceConfig{Mode: mode},
			},
			Discovery: project.Discovery{ControlRoot: root, CheckoutRoot: root, CommonDir: common},
			Paths:     project.Paths{CacheDir: filepath.Join(home, "cache")},
		}
	}
	connect := func(mode string) (*mcp.ClientSession, func()) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		server := New(baseCfg(mode))
		st, ct := mcp.NewInMemoryTransports()
		ss, err := server.server.Connect(ctx, st, nil)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "test"}, nil)
		cs, err := client.Connect(ctx, ct, nil)
		if err != nil {
			_ = ss.Close()
			cancel()
			t.Fatal(err)
		}
		return cs, func() {
			_ = cs.Close()
			_ = ss.Close()
			cancel()
		}
	}

	// Create an item with a checked criterion lacking evidence.
	cs, closeConn := connect("suggest")
	call := func(s *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return res
	}
	created := call(cs, "create", map[string]any{"title": "Gate test", "criteria": []string{"Verify output"}})
	if created.IsError {
		t.Fatalf("create: %#v", created.Content)
	}
	var createdOut ItemResult
	b, _ := json.Marshal(created.StructuredContent)
	_ = json.Unmarshal(b, &createdOut)
	id := createdOut.Item.ID

	checked := call(cs, "criteria", map[string]any{"id": id, "operation": "check", "index": 1})
	if checked.IsError {
		t.Fatalf("criteria check: %#v", checked.Content)
	}

	// Under suggest, update(operation="done") succeeds and returns evidenceRequest.
	doneRes := call(cs, "update", map[string]any{"id": id, "operation": "done"})
	if doneRes.IsError {
		t.Fatalf("done under suggest: %#v", doneRes.Content)
	}
	var doneOut ItemResult
	b, _ = json.Marshal(doneRes.StructuredContent)
	_ = json.Unmarshal(b, &doneOut)
	if !strings.Contains(doneOut.EvidenceRequest, "criteria #1") || !strings.Contains(doneOut.EvidenceRequest, "(missing)") {
		t.Fatalf("suggest evidenceRequest = %q, want criteria #1 (missing)", doneOut.EvidenceRequest)
	}
	// Reset to active for require test.
	if res := call(cs, "update", map[string]any{"id": id, "fields": map[string]any{"status": "in-progress"}}); res.IsError {
		t.Fatalf("reset to active: %#v", res.Content)
	}
	closeConn()

	// Under require, update(operation="done") and fields.status="done" both refuse with rejected and write nothing.
	cs, closeConn = connect("require")
	defer closeConn()
	for _, args := range []map[string]any{
		{"id": id, "operation": "done"},
		{"id": id, "fields": map[string]any{"status": "done"}},
	} {
		res := call(cs, "update", args)
		if !res.IsError || len(res.Content) == 0 {
			t.Fatalf("expected rejected for %v, got %#v", args, res)
		}
		text := res.Content[0].(*mcp.TextContent).Text
		var errResp map[string]string
		if err := json.Unmarshal([]byte(text), &errResp); err != nil || errResp["reason"] != "rejected" || !strings.Contains(errResp["message"], "criteria #1") {
			t.Fatalf("unexpected error for %v: %s", args, text)
		}
	}
	showRes := call(cs, "show", map[string]any{"id": id})
	var detail itemjson.Detail
	b, _ = json.Marshal(showRes.StructuredContent)
	_ = json.Unmarshal(b, &detail)
	if detail.Item.Status != "in-progress" {
		t.Fatalf("refused MCP update wrote status %q, want in-progress", detail.Item.Status)
	}
}
