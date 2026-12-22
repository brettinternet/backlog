package mcp_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/cli"
	serverpkg "github.com/brettinternet/backlog/internal/mcp"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/testkit"
	"github.com/brettinternet/backlog/internal/tour"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestWriteCommandOptionParity(t *testing.T) {
	testkit.Isolate(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server := serverpkg.New(project.Config{})
	st, ct := mcp.NewInMemoryTransports()
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Run(ctx, st) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "parity-test", Version: "test"}, nil)
	session, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	defer func() { cancel(); <-serverDone }()
	listed, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	schemas := map[string]map[string]any{}
	for _, tool := range listed.Tools {
		encoded, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var schema map[string]any
		if err := json.Unmarshal(encoded, &schema); err != nil {
			t.Fatal(err)
		}
		props, _ := schema["properties"].(map[string]any)
		schemas[tool.Name] = props
	}
	// Each CLI flag has a named schema destination. These are deliberate aliases
	// for the corresponding CLI operation, not excluded commands.
	mapping := map[string]map[string]string{
		"new":   {"if-version": "create.version", "body": "create.description", "ac": "create.criteria", "ref": "create.refs", "source": "create.source", "status": "create.status", "sprint": "create.sprint", "due": "create.due", "force": "create.force"},
		"set":   {"if-version": "update.version", "yes": "update.confirm"},
		"start": {"if-version": "update.version"}, "done": {"if-version": "update.version"},
		"archive": {"if-version": "update.version"}, "unarchive": {"if-version": "update.version"},
		"note": {"if-version": "append.version"}, "comment": {"if-version": "append.version", "author": "append.author"},
		"handoff": {"if-version": "append.version"},
		"ac":      {"if-version": "criteria.version", "evidence": "criteria.evidence", "dod": "criteria.list"},
		"edit":    {"if-version": "update.version", "section": "update.section", "text": "update.text"},
		"move":    {"if-version": "update.version", "before": "update.before", "after": "update.after"},
	}
	for command, flags := range cli.WriteOptionNames() {
		destinations, ok := mapping[command]
		if !ok {
			t.Errorf("write command %q has no MCP mapping", command)
			continue
		}
		for _, flag := range flags {
			destination, ok := destinations[flag]
			if !ok {
				t.Errorf("write option %s --%s has no MCP equivalent", command, flag)
				continue
			}
			tool, property, _ := splitDestination(destination)
			if schemas[tool] == nil || schemas[tool][property] == nil {
				t.Errorf("write option %s --%s maps to missing MCP property %s", command, flag, destination)
			}
		}
	}
	for command, fields := range map[string][]string{
		"new": {"type", "priority", "assignees", "labels", "milestone", "due", "parent", "blocked_by"},
		"set": {"fields"}, "start": {"fields"}, "done": {"fields"},
		"archive": {"operation"}, "unarchive": {"operation"},
		"note": {"kind", "text"}, "comment": {"kind", "text"}, "handoff": {"kind", "text", "session"},
		"ac": {"operation", "index", "text"}, "edit": {"operation", "text"}, "move": {"operation", "before", "after"},
	} {
		for _, property := range fields {
			if schemas[map[string]string{"new": "create", "set": "update", "start": "update", "done": "update", "archive": "update", "unarchive": "update", "note": "append", "comment": "append", "handoff": "append", "ac": "criteria", "edit": "update", "move": "update"}[command]][property] == nil {
				t.Errorf("write command %s has no MCP equivalent property %s", command, property)
			}
		}
	}
}

func splitDestination(value string) (string, string, string) {
	for i, r := range value {
		if r == '.' {
			return value[:i], value[i+1:], ""
		}
	}
	return value, "", ""
}

// Catches MCP events diverging from bl events --json, and paging that skips or
// repeats events across cursors, including filtered events past the limit.
func TestEventsMatchCLI(t *testing.T) {
	testkit.Isolate(t)
	root := t.TempDir()
	for _, dir := range []string{".git", "items"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	// Origin's forge serves a pull request linked to BL-1 by title, whose
	// checks and unresolved threads bl changes and MCP must both report.
	forge := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Query string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		at := "2026-01-01T00:00:00Z"
		var data any
		switch {
		case strings.Contains(body.Query, "{viewer"):
			data = map[string]any{"viewer": map[string]any{"login": "alice"}}
		case strings.Contains(body.Query, "pullRequests("):
			data = map[string]any{"repository": map[string]any{"pullRequests": map[string]any{"pageInfo": map[string]any{}, "nodes": []any{map[string]any{"number": 7, "title": "BL-1 fix", "url": "https://github.fake/owner/repo/pull/7", "state": "OPEN", "createdAt": at, "updatedAt": at, "headRefName": "fix", "headRefOid": parityHead}}}}}
		case strings.Contains(body.Query, "pullRequest(number"):
			data = map[string]any{"repository": map[string]any{"pullRequest": map[string]any{"headRefOid": parityHead, "mergeStateStatus": "BLOCKED", "mergeable": "MERGEABLE",
				"latestReviews": map[string]any{"nodes": []any{map[string]any{"author": map[string]any{"login": "bo"}, "state": "APPROVED", "submittedAt": at, "commit": map[string]any{"oid": "old"}}}},
				"reviewThreads": map[string]any{"nodes": []any{map[string]any{"isResolved": true, "path": "a.go"}, map[string]any{"id": "T_b", "path": "b.go", "line": 3, "diffSide": "LEFT", "comments": map[string]any{"nodes": []any{map[string]any{"author": map[string]any{"login": "bo"}, "body": "why?", "createdAt": at, "diffHunk": "@@ -1,3 +1,2 @@"}}}}}},
				"commits":       map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{"statusCheckRollup": map[string]any{"contexts": map[string]any{"nodes": []any{map[string]any{"__typename": "CheckRun", "name": "test", "status": "COMPLETED", "conclusion": "FAILURE", "detailsUrl": "https://ci.fake/1", "databaseId": 9, "startedAt": at, "completedAt": "2026-01-01T00:04:12Z"}}}}}}}},
			}}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer forge.Close()
	original := http.DefaultTransport
	transport := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, forge.Listener.Addr().String())
	}}
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = original; transport.CloseIdleConnections() })
	t.Setenv("BL_PARITY_TOKEN", "fake-token")
	userPaths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(userPaths.ConfigFile), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(userPaths.ConfigFile, []byte("accounts:\n  github:\n    - {name: fake, host: github.fake, user: alice, env: BL_PARITY_TOKEN}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		".git/config":  "[core]\n bare = false\n[remote \"origin\"]\n url = https://github.fake/owner/repo\n",
		"backlog.yaml": "version: 1\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\nstatuses: [{key: todo, name: To Do, category: todo}, {key: doing, name: Doing, category: active}, {key: done, name: Done, category: done}]\nworkflow: {start: doing, done: done}\n",
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) (int, string) {
		var out, stderr bytes.Buffer
		code := cli.Run(context.Background(), append([]string{"bl", "-C", root, "--json"}, args...), cli.BuildInfo{}, strings.NewReader(""), &out, &stderr)
		return code, out.String()
	}
	for _, args := range [][]string{{"new", "One"}, {"new", "Two"}, {"new", "Three"}, {"start", "1"}, {"done", "1"}, {"start", "3"}} {
		if code, out := run(args...); code != 0 {
			t.Fatalf("%v: %d %s", args, code, out)
		}
	}
	paths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := project.Resolve(paths, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The session spans dozens of CLI runs and tool calls, so a fixed deadline
	// fails a slow but healthy run under -race; go test's timeout catches a hang.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, ct := mcp.NewInMemoryTransports()
	serverDone := make(chan error, 1)
	go func() { serverDone <- serverpkg.New(cfg).Run(ctx, st) }()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "events-test", Version: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { session.Close(); cancel(); <-serverDone }()
	call := func(args map[string]any) (serverpkg.EventsResult, map[string]string) {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "events", Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		text := result.Content[0].(*mcp.TextContent).Text
		var page serverpkg.EventsResult
		var failure map[string]string
		if result.IsError {
			_ = json.Unmarshal([]byte(text), &failure)
		} else if err := json.Unmarshal([]byte(text), &page); err != nil {
			t.Fatalf("events shape: %s", text)
		}
		return page, failure
	}
	cliEvents := func(args ...string) json.RawMessage {
		t.Helper()
		code, out := run(append([]string{"events"}, args...)...)
		var response struct {
			Data struct {
				Events json.RawMessage `json:"events"`
			} `json:"data"`
		}
		if code != 0 || json.Unmarshal([]byte(out), &response) != nil {
			t.Fatalf("bl events: %d %s", code, out)
		}
		return response.Data.Events
	}
	for _, q := range []string{"", "changed:status"} {
		want := cliEvents(q)
		var got []json.RawMessage
		pages, since := 0, ""
		for {
			page, failure := call(map[string]any{"since": since, "query": q, "limit": 2})
			if failure != nil {
				t.Fatalf("events %q: %v", q, failure)
			}
			for _, e := range page.Events {
				b, _ := json.Marshal(e)
				got = append(got, b)
			}
			pages++
			since = page.Cursor
			if !page.More {
				break
			}
		}
		joined, _ := json.Marshal(got)
		var a, b any
		_ = json.Unmarshal(joined, &a)
		_ = json.Unmarshal(want, &b)
		if len(got) < 3 || pages < 2 || !reflect.DeepEqual(a, b) {
			t.Fatalf("query %q: %d pages\nMCP %s\nCLI %s", q, pages, joined, want)
		}
		if page, _ := call(map[string]any{"since": since, "query": q}); len(page.Events) != 0 || page.More || page.Cursor != since {
			t.Fatalf("query %q: exhausted cursor %s returned %+v", q, since, page)
		}
	}
	unknown := "01ZZZZZZZZZZZZZZZZZZZZZZZZ"
	if _, failure := call(map[string]any{"since": unknown}); failure["reason"] != "not-found" {
		t.Fatalf("MCP unknown since: %v", failure)
	}
	if code, out := run("events", "--since", unknown); code != 3 || !strings.Contains(out, `"reason":"not-found"`) {
		t.Fatalf("CLI unknown since: %d %s", code, out)
	}
	for _, invalid := range []string{"0h", "-1h", "2026-02-30"} {
		if _, failure := call(map[string]any{"since": invalid}); failure["reason"] != "usage" {
			t.Fatalf("MCP invalid since %q: %v", invalid, failure)
		}
		if code, out := run("events", "--since", invalid); code != 2 || !strings.Contains(out, `"reason":"usage"`) {
			t.Fatalf("CLI invalid since %q: %d %s", invalid, code, out)
		}
	}
	// Duration, RFC3339, and YYYY-MM-DD since match CLI and hand off a pollable event-ID cursor.
	allPage, failure := call(map[string]any{"since": "12h"})
	if failure != nil || len(allPage.Events) < 3 || len(allPage.Cursor) != 26 {
		t.Fatalf("MCP since 12h: page=%+v failure=%v", allPage, failure)
	}
	cutoffTS := allPage.Events[len(allPage.Events)-2].Time.Format(time.RFC3339Nano)
	for _, sinceVal := range []string{"12h", cutoffTS, time.Now().Format(time.DateOnly)} {
		page, failure := call(map[string]any{"since": sinceVal})
		if failure != nil {
			t.Fatalf("MCP since %q: %v", sinceVal, failure)
		}
		gotJSON, _ := json.Marshal(page.Events)
		wantJSON := cliEvents("--since", sinceVal)
		var a, b any
		_ = json.Unmarshal(gotJSON, &a)
		_ = json.Unmarshal(wantJSON, &b)
		if !reflect.DeepEqual(a, b) {
			t.Fatalf("since %q differs\nMCP %s\nCLI %s", sinceVal, gotJSON, wantJSON)
		}
		if page.Cursor != allPage.Cursor {
			t.Fatalf("since %q cursor = %q, want %q", sinceVal, page.Cursor, allPage.Cursor)
		}
	}
	if code, out := run("note", "2", "After cursor handoff"); code != 0 {
		t.Fatalf("note 2: %d %s", code, out)
	}
	polled, failure := call(map[string]any{"since": allPage.Cursor})
	if failure != nil || len(polled.Events) != 1 || polled.Events[0].Ref != "tasks:BL-2" || polled.Cursor == allPage.Cursor {
		t.Fatalf("poll after time-since cursor: page=%+v failure=%v", polled, failure)
	}

	// bl history and the MCP history tool return the same entries and provider
	// statuses, and paging neither skips nor repeats entries.
	code, out := run("history", "1")
	var cliHistory struct {
		Data struct {
			Entries   []json.RawMessage `json:"entries"`
			Providers json.RawMessage   `json:"providers"`
		} `json:"data"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &cliHistory) != nil || len(cliHistory.Data.Entries) < 3 {
		t.Fatalf("bl history: %d %s", code, out)
	}
	var mcpEntries []json.RawMessage
	var providers json.RawMessage
	for cursor, pages := "", 0; ; pages++ {
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "history", Arguments: map[string]any{"id": "1", "limit": 2, "cursor": cursor}})
		if err != nil || result.IsError {
			t.Fatalf("history: %v %+v", err, result)
		}
		var page struct {
			Entries   []json.RawMessage `json:"entries"`
			Providers json.RawMessage   `json:"providers"`
			Cursor    string            `json:"cursor"`
			More      bool              `json:"more"`
		}
		if err := json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &page); err != nil {
			t.Fatal(err)
		}
		mcpEntries, providers, cursor = append(mcpEntries, page.Entries...), page.Providers, page.Cursor
		if !page.More {
			break
		}
	}
	a, _ := json.Marshal(mcpEntries)
	b, _ := json.Marshal(cliHistory.Data.Entries)
	if !bytes.Equal(a, b) || !bytes.Equal(providers, cliHistory.Data.Providers) {
		t.Fatalf("history differs\nMCP %s %s\nCLI %s %s", a, providers, b, cliHistory.Data.Providers)
	}
	if code, out := run("history", "1", "--cursor", "event:missing"); code != 3 || !strings.Contains(out, `"reason":"not-found"`) {
		t.Fatalf("CLI unknown history cursor: %d %s", code, out)
	}

	// bl changes and the MCP changes tool return the same changes and statuses.
	code, out = run("changes", "1")
	var cliChanges struct {
		Data json.RawMessage `json:"data"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &cliChanges) != nil || !strings.Contains(string(cliChanges.Data), `"checkRuns":[{"name":"test","state":"failing","url":"https://ci.fake/1"}]`) || !strings.Contains(string(cliChanges.Data), `"unresolved":1`) || !strings.Contains(string(cliChanges.Data), `"providers"`) || strings.Contains(string(cliChanges.Data), `"merge"`) {
		t.Fatalf("bl changes: %d %s", code, out)
	}
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "changes", Arguments: map[string]any{"id": "1"}})
	if err != nil || result.IsError {
		t.Fatalf("changes: %v %+v", err, result)
	}
	var cliData, mcpData any
	_ = json.Unmarshal(cliChanges.Data, &cliData)
	_ = json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &mcpData)
	if !reflect.DeepEqual(cliData, mcpData) {
		t.Fatalf("changes differ\nMCP %v\nCLI %v", mcpData, cliData)
	}
	// --detail and detail: true add the verdict, check timing, reviewers, and threads.
	code, out = run("changes", "1", "--detail")
	if code != 0 || json.Unmarshal([]byte(out), &cliChanges) != nil {
		t.Fatalf("bl changes --detail: %d %s", code, out)
	}
	for _, want := range []string{`"merge":{"state":"blocked","verdict":"blocked","reasons":[{"kind":"failing","text":"test failed","check":"test"}`, `"status":"failed","run":9,"startedAt":"2026-01-01T00:00:00Z","completedAt":"2026-01-01T00:04:12Z"`, `"reviewers":[{"login":"bo","state":"approved","submittedAt":"2026-01-01T00:00:00Z","outdated":true}]`, `{"id":"T_b","path":"b.go","line":3,"old":true,"hunk":"@@ -1,3 +1,2 @@","comments":[{"author":"bo","body":"why?","time":"2026-01-01T00:00:00Z"}]}`} {
		if !strings.Contains(string(cliChanges.Data), want) {
			t.Fatalf("bl changes --detail lacks %s\n%s", want, cliChanges.Data)
		}
	}
	if result, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "changes", Arguments: map[string]any{"id": "1", "detail": true}}); err != nil || result.IsError {
		t.Fatalf("changes detail: %v %+v", err, result)
	}
	_ = json.Unmarshal(cliChanges.Data, &cliData)
	_ = json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &mcpData)
	if !reflect.DeepEqual(cliData, mcpData) {
		t.Fatalf("detailed changes differ\nMCP %v\nCLI %v", mcpData, cliData)
	}

	// bl tour and the MCP tour tool store a tour only for a linked change's
	// head, and refuse any other ref with the reason.
	tourFile := func(ref string) string {
		name := filepath.Join(t.TempDir(), "change.tour")
		data := `{"ref":"` + ref + `","steps":[{"file":"main.go","line":1,"description":"Start here."}]}`
		if err := os.WriteFile(name, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		return name
	}
	// Before one is stored, reading tours returns none rather than an error.
	if code, out := run("tour", "1"); code != 0 || !strings.Contains(out, `"tours":[]`) {
		t.Fatalf("bl tour read before storing: %d %s", code, out)
	}
	if code, out := run("tour", "1", tourFile(parityHead)); code != 0 || !strings.Contains(out, `"steps":1`) {
		t.Fatalf("bl tour: %d %s", code, out)
	}
	// bl tour ID and the MCP tour tool without file read the stored tour
	// back alike, and bl changes notes it on its change.
	code, out = run("tour", "1")
	var cliTours struct {
		Data json.RawMessage `json:"data"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &cliTours) != nil || !strings.Contains(string(cliTours.Data), `"ref":"`+parityHead+`","stale":false`) || !strings.Contains(string(cliTours.Data), `"description":"Start here."`) {
		t.Fatalf("bl tour read: %d %s", code, out)
	}
	result, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "tour", Arguments: map[string]any{"id": "1"}})
	if err != nil || result.IsError {
		t.Fatalf("tour read: %v %+v", err, result)
	}
	cliData, mcpData = nil, nil
	_ = json.Unmarshal(cliTours.Data, &cliData)
	_ = json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &mcpData)
	if !reflect.DeepEqual(cliData, mcpData) {
		t.Fatalf("tours differ\nMCP %v\nCLI %v", mcpData, cliData)
	}
	if code, out := run("changes", "1"); code != 0 || !strings.Contains(out, `"tour":{"ref":"`+parityHead+`","steps":1,"stale":false}`) {
		t.Fatalf("bl changes with a tour: %d %s", code, out)
	}
	// bl proof and the MCP proof tool return the exact same item, changes,
	// entries, runs (empty), and summary without running anything.
	code, out = run("proof", "1")
	var cliProof struct {
		Data json.RawMessage `json:"data"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &cliProof) != nil {
		t.Fatalf("bl proof: %d %s", code, out)
	}
	for _, key := range []string{`"item":`, `"changes":`, `"entries":`, `"runs":[]`, `"summary":`} {
		if !strings.Contains(string(cliProof.Data), key) {
			t.Fatalf("bl proof missing %s: %s", key, cliProof.Data)
		}
	}
	result, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "proof", Arguments: map[string]any{"id": "1"}})
	if err != nil || result.IsError {
		t.Fatalf("mcp proof: %v %+v", err, result)
	}
	cliData, mcpData = nil, nil
	_ = json.Unmarshal(cliProof.Data, &cliData)
	_ = json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &mcpData)
	if !reflect.DeepEqual(cliData, mcpData) {
		t.Fatalf("proof differs\nMCP %v\nCLI %v", mcpData, cliData)
	}
	stale := strings.Repeat("0", 40)
	if code, out := run("tour", "1", tourFile(stale)); code == 0 || !strings.Contains(out, "is the head of no change linked to BL-1") {
		t.Fatalf("bl tour with another ref: %d %s", code, out)
	}
	result, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "tour", Arguments: map[string]any{"id": "1", "file": tourFile(parityHead)}})
	if err != nil || result.IsError {
		t.Fatalf("tour: %v %+v", err, result)
	}
	result, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "tour", Arguments: map[string]any{"id": "1", "file": tourFile(stale)}})
	if err != nil || !result.IsError || !strings.Contains(result.Content[0].(*mcp.TextContent).Text, "is the head of no change linked to BL-1") {
		t.Fatalf("tour with another ref: %v %+v", err, result)
	}

	// A client without bl's filesystem passes the tour itself: bl tour ID -
	// reads stdin and the MCP tour tool takes a tour object. Both store and
	// refuse exactly as a file does.
	tourJSON := func(ref string) string {
		return `{"ref":"` + ref + `","steps":[{"file":"main.go","line":1,"description":"Start here."}]}`
	}
	inline := func(text string) map[string]any {
		var v map[string]any
		if err := json.Unmarshal([]byte(text), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	stdin := func(text string, args ...string) (int, string) {
		var out, stderr bytes.Buffer
		code := cli.Run(context.Background(), append([]string{"bl", "-C", root, "--json"}, args...), cli.BuildInfo{}, strings.NewReader(text), &out, &stderr)
		return code, out.String()
	}
	oversize := `{"ref":"` + parityHead + `","description":"` + strings.Repeat("x", tour.MaxBytes) + `","steps":[]}`
	for _, c := range []struct{ name, text, want string }{
		{"store", tourJSON(parityHead), `"steps":1`},
		{"another ref", tourJSON(stale), "is the head of no change linked to BL-1"},
		{"oversize", oversize, "tour exceeds 1 MiB"},
		{"bad step", `{"ref":"` + parityHead + `","steps":[{"file":"main.go","line":1,"description":"x","criterion":9}]}`, "has no acceptance criterion 9"},
	} {
		code, out := stdin(c.text, "tour", "1", "-")
		if (code == 0) != (c.name == "store") || !strings.Contains(out, c.want) {
			t.Fatalf("bl tour - %s: %d %.300s", c.name, code, out)
		}
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "tour", Arguments: map[string]any{"id": "1", "tour": inline(c.text)}})
		if err != nil || result.IsError != (c.name != "store") || !strings.Contains(result.Content[0].(*mcp.TextContent).Text, c.want) {
			t.Fatalf("tour inline %s: %v %.300v", c.name, err, result)
		}
	}
	result, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "tour", Arguments: map[string]any{"id": "1", "file": tourFile(parityHead), "tour": inline(tourJSON(parityHead))}})
	if err != nil || !result.IsError || !strings.Contains(result.Content[0].(*mcp.TextContent).Text, "give file or tour, not both") {
		t.Fatalf("tour with file and tour: %v %+v", err, result)
	}
	// bl tour --remove and the MCP tour tool with remove delete the stored
	// tour, so it reads back as none, and removing none succeeds saying so.
	if code, out := run("tour", "1", "--remove", "branch:missing"); code == 0 || !strings.Contains(out, "branch:missing is not a change linked to BL-1") {
		t.Fatalf("bl tour --remove an unlinked change: %d %s", code, out)
	}
	if code, out := run("tour", "1", "--remove"); code != 0 || !strings.Contains(out, `"removed":true`) {
		t.Fatalf("bl tour --remove: %d %s", code, out)
	}
	if code, out := run("tour", "1"); code != 0 || !strings.Contains(out, `"tours":[]`) {
		t.Fatalf("bl tour read after removing: %d %s", code, out)
	}
	if code, out := run("changes", "1"); code != 0 || strings.Contains(out, `"tour":`) {
		t.Fatalf("bl changes after removing the tour: %d %s", code, out)
	}
	code, out = run("tour", "1", "--remove")
	if code != 0 || !strings.Contains(out, `"removed":false`) {
		t.Fatalf("bl tour --remove with none stored: %d %s", code, out)
	}
	var cliRemoved struct {
		Data json.RawMessage `json:"data"`
	}
	_ = json.Unmarshal([]byte(out), &cliRemoved)
	result, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "tour", Arguments: map[string]any{"id": "1", "remove": true}})
	if err != nil || result.IsError {
		t.Fatalf("tour remove with none stored: %v %+v", err, result)
	}
	cliData, mcpData = nil, nil
	_ = json.Unmarshal(cliRemoved.Data, &cliData)
	_ = json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &mcpData)
	if !reflect.DeepEqual(cliData, mcpData) {
		t.Fatalf("tour removals differ\nMCP %v\nCLI %v", mcpData, cliData)
	}
	if _, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "tour", Arguments: map[string]any{"id": "1", "file": tourFile(parityHead)}}); err != nil {
		t.Fatal(err)
	}
	result, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "tour", Arguments: map[string]any{"id": "1", "remove": true, "change": "branch:fix"}})
	if err != nil || result.IsError || !strings.Contains(result.Content[0].(*mcp.TextContent).Text, `"removed":true`) {
		t.Fatalf("tour remove: %v %+v", err, result)
	}
	if code, out := run("tour", "1"); code != 0 || !strings.Contains(out, `"tours":[]`) {
		t.Fatalf("bl tour read after the MCP removal: %d %s", code, out)
	}
}

// parityHead is the fake pull request's head commit.
const parityHead = "0123456789abcdef0123456789abcdef01234567"

func TestMCPNextWorkspaceClaim(t *testing.T) {
	testkit.Isolate(t)
	testkit.Unix(t, "a Python fake Worklease")
	base := t.TempDir()
	bin := t.TempDir()
	write := func(path, value string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	wlPath := filepath.Join(bin, "worklease")
	write(wlPath, `#!/usr/bin/env python3
import fcntl, json, pathlib, sys
argv = sys.argv[1:]
if argv == ["version", "--json"]:
    print(json.dumps(dict(schemaVersion=2, ok=True, version="1.10.1")))
    sys.exit(0)
if argv == ["--json", "profile", "show"]:
    print(json.dumps(dict(schemaVersion=2, ok=True, builtin=True, profile=dict(builtin=True, name="local"))))
    sys.exit(0)
op = argv[1]
session = argv[argv.index("--session") + 1] if "--session" in argv else None
state_path = pathlib.Path.cwd() / ".worklease-fake.json"
lock = open(str(state_path) + ".lock", "a+")
fcntl.flock(lock, fcntl.LOCK_EX)
state = json.loads(state_path.read_text()) if state_path.exists() else dict(claims={})
claim = state["claims"].get(session)
resp = dict(schemaVersion=2, ok=True)
if op == "handle":
    if claim is None:
        resp.update(ok=False, error=dict(reason="handle-malformed", message="handle is missing"))
    else:
        resp.update(claim, authorityId="a", selectedAuthorityId="a", authorityMatchesSelection=True, selectorType="contextual", selectorProvenance="resolved", selectorSession=session, recordedState="ready", handlePath="/h/" + session, pendingRequestPresent=False)
elif op == "runs":
    resp["runs"] = []
elif op in ("status", "verify"):
    resp["claim"] = claim
elif op == "acquire":
    res = argv[argv.index("--resource") + 1]
    key = argv[argv.index("--work-key") + 1]
    claim = dict(claimId="c-" + session, resources=[res], workKey=key, sessionId=session, agentId="agent", authorityId="a", active=True, expiresAt="2030-01-01T00:00:00Z")
    state["claims"][session] = claim
    resp.update(claim)
elif op == "list":
    resp["claims"] = list(state["claims"].values())
state_path.write_text(json.dumps(state))
print(json.dumps(resp))
sys.exit(0 if resp["ok"] else 2)
`)
	if err := os.Chmod(wlPath, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	upRoot := filepath.Join(base, "upstream")
	appRoot := filepath.Join(base, "app")
	write(filepath.Join(upRoot, ".git", "config"), "[core]\n bare = false\n")
	write(filepath.Join(appRoot, ".git", "config"), "[core]\n bare = false\n")
	write(filepath.Join(upRoot, "backlog.yaml"), "version: 1\nproject: {id: github.com/acme/upstream, name: Up}\nsources: [{id: tasks, type: native, path: items, prefix: UP}]\nstatuses: [{key: todo, name: Todo, category: todo}, {key: working, name: Working, category: active}, {key: done, name: Done, category: done}]\nworkflow: {start: working, done: done}\ncoordination: {worklease: {}}\n")
	write(filepath.Join(appRoot, "backlog.yaml"), "version: 1\nproject: {id: github.com/acme/app, name: App}\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\nstatuses: [{key: todo, name: Todo, category: todo}, {key: doing, name: Doing, category: active}, {key: done, name: Done, category: done}]\nworkflow: {start: doing, done: done}\ncoordination: {worklease: {}}\n")
	write(filepath.Join(upRoot, "items", "UP-1.md"), "---\nid: UP-1\ntitle: Upstream done\nstatus: done\ncreated: 2026-10-22T00:00:00Z\nupdated: 2026-10-22T00:00:00Z\n---\n")
	write(filepath.Join(appRoot, "items", "BL-1.md"), "---\nid: BL-1\ntitle: App ready\nstatus: todo\nblocked_by: [\"github.com%2Facme%2Fupstream/tasks:UP-1\"]\ncreated: 2026-10-22T00:00:00Z\nupdated: 2026-10-22T00:00:00Z\n---\n")

	paths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}
	write(paths.ConfigFile, "workspaces:\n  - name: suite\n    projects: ["+jsonQuote(upRoot)+", "+jsonQuote(appRoot)+"]\n")
	cfg, err := project.Resolve(paths, upRoot, nil)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, ct := mcp.NewInMemoryTransports()
	serverDone := make(chan error, 1)
	go func() { serverDone <- serverpkg.New(cfg).Run(ctx, st) }()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "ws-next-test", Version: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { session.Close(); cancel(); <-serverDone }()

	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "next",
		Arguments: map[string]any{
			"workspace": "suite",
			"query":     "source:github.com%2Facme%2Fapp/tasks",
			"claim":     true,
			"start":     true,
			"session":   "mcp-ws",
			"agent":     "pi",
		},
	})
	if err != nil || result.IsError {
		t.Fatalf("MCP workspace next claim: err=%v result=%+v", err, result)
	}
	text := result.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(text, `"id":"BL-1"`) || !strings.Contains(text, `"status":"doing"`) || !strings.Contains(text, `"outcome":"acquired"`) || !strings.Contains(text, `"projects":[`) {
		t.Fatalf("unexpected MCP workspace next output: %s", text)
	}
	appState, err := os.ReadFile(filepath.Join(appRoot, ".worklease-fake.json"))
	if err != nil || !strings.Contains(string(appState), `"c-mcp-ws"`) {
		t.Fatalf("expected claim in app control root: %v %s", err, appState)
	}
	if upState, err := os.ReadFile(filepath.Join(upRoot, ".worklease-fake.json")); err == nil && strings.Contains(string(upState), `"c-mcp-ws"`) {
		t.Fatalf("claim leaked into upstream control root: %s", upState)
	}
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
