package github

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/cache"
	"github.com/brettinternet/backlog/internal/changes"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/query"
	"github.com/brettinternet/backlog/internal/source"
	"github.com/brettinternet/backlog/internal/source/remote"
	"github.com/brettinternet/backlog/internal/testkit"
)

type fixture struct {
	mu                                              sync.Mutex
	option, state, stateReason, title, body         string
	labels, assignees                               []string
	failWrites                                      bool
	writes, lists, hints, notModified, projectPages int
	limited, readOnly                               bool
	oauthApp, issuePermission, projectPermission    string
	pullPermission                                  string
	repositoryMissing                               bool
	personalProject                                 bool
	// iterationFieldID, secondIterationFieldID, iterations and
	// completedIterations configure the Projects v2 iteration field returned
	// by discovery; a project with none left unset is not sprint-capable.
	// itemIterationID assigns the single project item to one of them.
	iterationFieldID, secondIterationFieldID string
	iterations, completedIterations          []map[string]any
	itemIterationID                          string
	lastFieldsQuery, lastSprintFieldName     string
	// issueCount sets the repository size (default 2); updated and itemUpdated
	// override the fixed timestamps of issues and of issue 1's project item.
	issueCount  int
	updated     map[int]time.Time
	closedAt    map[int]time.Time
	itemUpdated time.Time
	requests    int
	// mutations records GraphQL follow-up and delete mutations by name with
	// their variables; failMutation fails the named one after dispatch.
	mutations             []string
	mutationVars          []map[string]any
	failMutation, created string
	canDelete             bool
	// missing is an issue number the detail query reports as NOT_FOUND.
	missing int
	// projectOnly serves a project spanning owner/repo#1 and other/lib#5 plus
	// a redacted item, a pull request and a draft; paths records REST writes.
	projectOnly bool
	paths       []string
	// withDraft adds the draft PVTI_draft to the project; converted is the
	// issue number it became, 0 while it's a draft.
	withDraft             bool
	draftTitle, draftBody string
	draftAssignees        []string
	converted             int
	// timelineTypes records the item types the last timeline query asked for.
	timelineTypes string
	// timelineStuck answers every timeline page with the same cursor.
	timelineStuck bool
	timelineCalls int
	// pulls are the repository's pull request nodes, paged newest updated
	// first with the index after a page as its cursor, leaving out a field
	// the query doesn't name; one without commits answers FORBIDDEN for its
	// checks. pullsFail reports the repository unavailable.
	// A page over pullsBusy nodes, or from the cursor pullsDown, answers 502,
	// or null data with a GraphQL error when pullsNull. pullsAsked records
	// each page's states and size. pullsRemaining, when set, is each page's
	// X-RateLimit-Remaining of a 5000 limit.
	pulls          []map[string]any
	pullsFail      bool
	pullsBusy      int
	pullsDown      string
	pullsNull      bool
	pullsAsked     []string
	pullsRemaining string
	// listVerdicts records whether a list page named mergeStateStatus,
	// reviewDecision, or statusCheckRollup; verdictsAsked records each
	// aliased verdict query's pull request numbers.
	listVerdicts  bool
	verdictsAsked [][]int
	// pullFiles and pullCommits answer pull request 45's REST lists.
	pullFiles, pullCommits string
	// review is pull request 45's review node; reviewFail reports it
	// unavailable; reviews counts its reads.
	review     map[string]any
	reviewFail bool
	reviews    int
	// submitted records each review submission's variables; submitReply
	// answers it, or a 502 after dispatch when empty.
	submitted   []map[string]any
	submitReply string
	// resolved records each thread resolve or unresolve as its mutation
	// name and thread ID; resolveReply answers it, or a 502 after dispatch
	// when empty.
	resolved     []string
	resolveReply string
	// check is the check run node the detail query reads, counted by
	// checkReads. Its job log redirects to /blob/log, which serves log, or
	// 33 MiB when hugeLog, and records each request's Authorization in
	// blobAuth; logStatus refuses the log instead.
	check             map[string]any
	checkReads        int
	log               string
	hugeLog           bool
	logStatus         int
	blobAuth          []string
	actionsPermission string
}

// draftItem is the project's draft item, holding its issue once converted.
func (f *fixture) draftItem() map[string]any {
	logins := []any{}
	for _, v := range f.draftAssignees {
		logins = append(logins, map[string]string{"login": v})
	}
	item := f.projectItem()
	item["id"], item["type"], item["project"] = "PVTI_draft", "DRAFT_ISSUE", map[string]string{"id": "PVT_test"}
	item["content"] = map[string]any{"__typename": "DraftIssue", "id": "DI_1", "title": f.draftTitle, "body": f.draftBody, "createdAt": f.itemUpdated, "updatedAt": f.itemUpdated, "assignees": map[string]any{"nodes": logins, "pageInfo": map[string]any{"hasNextPage": false}}}
	if f.converted > 0 {
		item["type"], item["content"] = "ISSUE", map[string]any{"__typename": "Issue", "id": fmt.Sprint("I_", f.converted), "number": f.converted, "repository": map[string]string{"nameWithOwner": "owner/repo"}}
	}
	return item
}

// projectIssues are the issues in a projectOnly fixture's project.
var projectIssues = []struct {
	repo string
	n    int
}{{"owner/repo", 1}, {"other/lib", 5}}

// projectRow is a project-only issue with its bound project item.
func (f *fixture) projectRow(repo string, n int) map[string]any {
	row := f.row(n)
	row["repository"] = map[string]string{"id": "R_" + repo, "nameWithOwner": repo}
	item := f.projectItem()
	item["id"], item["project"] = fmt.Sprint("PVTI_", n), map[string]string{"id": "PVT_test"}
	row["projectItems"] = map[string]any{"nodes": []any{item}, "pageInfo": map[string]any{"hasNextPage": false}}
	return row
}

func newFixture(t *testing.T, configure ...func(*Options)) (*Source, *fixture) {
	t.Helper()
	testkit.Isolate(t)
	t.Setenv("BL_GITHUB_TEST_TOKEN", "fake-secret")
	f := &fixture{draftTitle: "Draft", draftBody: "Idea", option: "todo", state: "OPEN", stateReason: "COMPLETED", title: "Issue", body: "Body", issueCount: 2, updated: map[int]time.Time{}, itemUpdated: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	server := httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(server.Close)
	u, _ := url.Parse(server.URL)
	transport := server.Client().Transport
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		copy := r.Clone(r.Context())
		copy.URL.Host = u.Host
		return transport.RoundTrip(copy)
	})}
	secrets := &remote.Secrets{}
	o := Options{ID: "gh", Repo: "owner/repo", Account: project.AccountConfig{Host: "github.com", User: "alice", Env: "BL_GITHUB_TEST_TOKEN"}, Project: &project.GitHubProjectConfig{ID: "PVT_test", Owner: "alice", Number: 9, FieldID: "PVTSSF_status", Options: map[string]string{"todo": "todo", "active": "active"}, AllowWrites: true}, HTTP: client, Scheduler: remote.NewScheduler(), Secrets: secrets, Credentials: &remote.Credentials{Secrets: secrets}}
	for _, c := range configure {
		c(&o)
	}
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return s, f
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func (f *fixture) row(n int) map[string]any {
	nodes := func(v any) map[string]any {
		return map[string]any{"nodes": v, "pageInfo": map[string]any{"hasNextPage": false}}
	}
	labels := []map[string]string{}
	for _, v := range f.labels {
		labels = append(labels, map[string]string{"name": v})
	}
	assignees := []map[string]string{}
	for _, v := range f.assignees {
		assignees = append(assignees, map[string]string{"login": v})
	}
	projectItems := []any{}
	if n == 1 {
		item := f.projectItem()
		item["project"] = map[string]string{"id": "PVT_test"}
		projectItems = append(projectItems, item)
	}
	row := map[string]any{"id": fmt.Sprint("I_", n), "number": n, "title": f.title, "body": f.body, "state": f.state, "stateReason": f.stateReason, "updatedAt": f.issueUpdated(n), "projectItems": nodes(projectItems), "repository": map[string]string{"nameWithOwner": "owner/repo"}, "labels": nodes(labels), "assignees": nodes(assignees), "blockedBy": nodes([]any{map[string]any{"id": "I_2", "number": 2, "repository": map[string]string{"nameWithOwner": "owner/repo"}}}), "subIssues": nodes([]any{}), "parent": map[string]any{"id": "I_2", "number": 2, "repository": map[string]string{"nameWithOwner": "owner/repo"}}}
	if t, ok := f.closedAt[n]; ok {
		row["closedAt"] = t
	}
	return row
}
func (f *fixture) issueUpdated(n int) time.Time {
	if t, ok := f.updated[n]; ok {
		return t
	}
	return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
}

// projectItem is issue 1's entry in the bound project.
func (f *fixture) projectItem() map[string]any {
	return map[string]any{"id": "PVTI_1", "updatedAt": f.itemUpdated, "content": map[string]any{"__typename": "Issue", "id": "I_1", "number": 1, "repository": map[string]string{"nameWithOwner": "owner/repo"}}, "fieldValueByName": map[string]any{"optionId": f.option, "name": map[string]string{"todo": "Todo", "active": "In Progress"}[f.option], "field": map[string]string{"id": "PVTSSF_status"}}, "sprint": map[string]any{"iterationId": f.itemIterationID}}
}
func (f *fixture) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	if r.URL.Path == "/blob/log" {
		f.blobAuth = append(f.blobAuth, r.Header.Get("Authorization"))
		if !f.hugeLog {
			_, _ = io.WriteString(w, f.log)
			return
		}
		chunk := strings.Repeat(strings.Repeat("x", 1023)+"\n", 1024)
		for range 33 {
			_, _ = io.WriteString(w, chunk)
		}
		return
	}
	if r.Header.Get("Authorization") != "Bearer fake-secret" {
		w.WriteHeader(401)
		return
	}
	w.Header().Set("X-OAuth-Scopes", "repo, project")
	// Like GitHub, a repeated GET whose content is unchanged gets an empty 304.
	conditional := func(body []byte) {
		etag := fmt.Sprintf(`"%x"`, sha256.Sum256(body))
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		_, _ = w.Write(body)
	}
	if r.Method == http.MethodGet {
		if r.URL.Path == "/user/installations" {
			permissions := map[string]string{"issues": f.issuePermission, "organization_projects": f.projectPermission}
			if f.pullPermission != "" {
				permissions["pull_requests"] = f.pullPermission
			}
			if f.actionsPermission != "" {
				permissions["actions"] = f.actionsPermission
			}
			body, _ := json.Marshal(map[string]any{"total_count": 1, "installations": []any{map[string]any{"id": 42, "app_slug": f.oauthApp, "account": map[string]string{"login": "owner", "type": "Organization"}, "permissions": permissions}}})
			conditional(body)
			return
		}
		if r.URL.Path == "/user/installations/42/repositories" {
			repos := []any{}
			if !f.repositoryMissing {
				repos = append(repos, map[string]any{"id": 1, "full_name": "owner/repo"})
			}
			body, _ := json.Marshal(map[string]any{"total_count": len(repos), "repositories": repos})
			conditional(body)
			return
		}
		if r.URL.Path == "/repos/owner/repo/actions/jobs/11/logs" {
			if f.logStatus != 0 {
				w.WriteHeader(f.logStatus)
				return
			}
			w.Header().Set("Location", "https://blob.example/blob/log?sig=signed")
			w.WriteHeader(http.StatusFound)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/repos/owner/repo/pulls/45/") {
			list := map[string]string{"files": f.pullFiles, "commits": f.pullCommits}[path.Base(r.URL.Path)]
			if r.URL.Query().Get("page") != "1" || list == "" {
				list = "[]"
			}
			conditional([]byte(list))
			return
		}
		f.hints++
		if f.limited {
			w.WriteHeader(403)
			fmt.Fprint(w, `{"message":"You have exceeded a secondary rate limit"}`)
			return
		}
		if r.Header.Get("If-None-Match") == `"hint"` {
			f.notModified++
			w.WriteHeader(304)
			return
		}
		w.Header().Set("ETag", `"hint"`)
		fmt.Fprint(w, `[]`)
		return
	}
	if !strings.HasSuffix(r.URL.Path, "graphql") {
		f.writes++
		f.paths = append(f.paths, r.URL.Path)
		if f.failWrites {
			w.WriteHeader(502)
			return
		}
		var payload map[string]json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&payload)
		// Add and remove endpoints change one entry and keep the rest.
		if _, entry, ok := strings.Cut(r.URL.Path, "/issues/1/"); ok && (strings.HasPrefix(entry, "labels") || entry == "assignees") {
			field := &f.assignees
			var values []string
			if strings.HasPrefix(entry, "labels") {
				field = &f.labels
				_ = json.Unmarshal(payload["labels"], &values)
				if name, found := strings.CutPrefix(entry, "labels/"); found {
					values = []string{name}
				}
			} else {
				_ = json.Unmarshal(payload["assignees"], &values)
			}
			for _, v := range values {
				*field = slices.DeleteFunc(*field, func(e string) bool { return e == v })
				if r.Method == http.MethodPost {
					*field = append(*field, v)
				}
			}
			fmt.Fprint(w, `{}`)
			return
		}
		for key, target := range map[string]*string{"title": &f.title, "body": &f.body} {
			if v := payload[key]; v != nil {
				_ = json.Unmarshal(v, target)
			}
		}
		if v := payload["state"]; v != nil {
			var state string
			_ = json.Unmarshal(v, &state)
			f.state = strings.ToUpper(state)
		}
		if v := payload["labels"]; v != nil {
			_ = json.Unmarshal(v, &f.labels)
		}
		if v := payload["assignees"]; v != nil {
			_ = json.Unmarshal(v, &f.assignees)
		}
		if r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/issues" {
			raw, _ := json.Marshal(payload)
			f.created = string(raw)
			fmt.Fprint(w, `{"number":3,"node_id":"I_3"}`)
			return
		}
		if v := payload["state_reason"]; v != nil {
			var reason string
			_ = json.Unmarshal(v, &reason)
			f.stateReason = strings.ToUpper(reason)
		}
		fmt.Fprint(w, `{}`)
		return
	}
	var request struct {
		Query     string
		Variables map[string]any
	}
	_ = json.NewDecoder(r.Body).Decode(&request)
	q, v := request.Query, request.Variables
	emit := func(data any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": data}) }
	for _, name := range []string{"addSubIssue", "addBlockedBy", "addProjectV2ItemById", "updateProjectV2ItemFieldValue", "deleteIssue", "updateProjectV2DraftIssue", "addProjectV2DraftIssue", "convertProjectV2DraftIssueItemToIssue", "deleteProjectV2Item"} {
		if strings.Contains(q, name+"(") {
			f.mutations = append(f.mutations, name)
			f.mutationVars = append(f.mutationVars, v)
			if name == f.failMutation {
				w.WriteHeader(502)
				return
			}
		}
	}
	repo := fmt.Sprint(v["owner"], "/", v["repo"])
	draftInput := func() map[string]any {
		input, _ := v["input"].(map[string]any)
		if title, ok := input["title"].(string); ok {
			f.draftTitle = title
		}
		if body, ok := input["body"].(string); ok {
			f.draftBody = body
		}
		if ids, ok := input["assigneeIds"].([]any); ok {
			f.draftAssignees = nil
			for _, id := range ids {
				f.draftAssignees = append(f.draftAssignees, strings.TrimPrefix(id.(string), "U_"))
			}
		}
		return input
	}
	if name, _, ok := strings.Cut(q, "ReviewThread("); ok && strings.HasPrefix(q, "mutation") {
		f.resolved = append(f.resolved, name[strings.LastIndex(name, "{")+1:]+"ReviewThread "+fmt.Sprint(v["id"]))
		if f.resolveReply == "" {
			w.WriteHeader(502)
			return
		}
		fmt.Fprint(w, f.resolveReply)
		return
	}
	if strings.Contains(q, "addPullRequestReview") {
		f.submitted = append(f.submitted, v)
		if f.submitReply == "" {
			w.WriteHeader(502)
			return
		}
		fmt.Fprint(w, f.submitReply)
		return
	}
	switch {
	case strings.Contains(q, "... on CheckRun{status"):
		f.checkReads++
		emit(map[string]any{"node": f.check})
	case verdictAlias.MatchString(q):
		var asked []int
		repository, failures := map[string]any{}, []any{}
		for _, m := range verdictAlias.FindAllStringSubmatch(q, -1) {
			number, _ := strconv.Atoi(m[1])
			asked = append(asked, number)
			alias := "n" + m[1]
			repository[alias] = nil
			for _, n := range f.pulls {
				if n["number"] == number {
					node := map[string]any{"number": number, "reviewDecision": n["reviewDecision"], "mergeStateStatus": n["mergeStateStatus"], "commits": n["commits"]}
					if n["commits"] == nil {
						failures = append(failures, map[string]any{"type": "FORBIDDEN", "path": []any{"repository", alias, "commits"}})
					}
					repository[alias] = node
				}
			}
			if repository[alias] == nil {
				failures = append(failures, map[string]any{"type": "NOT_FOUND", "path": []any{"repository", alias}})
			}
		}
		f.verdictsAsked = append(f.verdictsAsked, asked)
		_ = json.NewEncoder(w).Encode(map[string]any{"errors": failures, "data": map[string]any{"repository": repository}})
	case strings.Contains(q, "pullRequest(number"):
		f.reviews++
		if f.reviewFail {
			emit(map[string]any{"repository": nil})
			return
		}
		emit(map[string]any{"repository": map[string]any{"pullRequest": f.review}})
	case strings.Contains(q, "pullRequests("):
		if f.pullsFail {
			emit(map[string]any{"repository": nil})
			return
		}
		var all []map[string]any
		for _, n := range f.pulls {
			if strings.Contains(fmt.Sprint(v["states"]), n["state"].(string)) {
				all = append(all, n)
			}
		}
		slices.SortStableFunc(all, func(a, b map[string]any) int { return b["updatedAt"].(time.Time).Compare(a["updatedAt"].(time.Time)) })
		after, _ := v["after"].(string)
		start, _ := strconv.Atoi(after)
		end := min(len(all), start+int(v["first"].(float64)))
		f.pullsAsked = append(f.pullsAsked, fmt.Sprint(v["states"], v["first"]))
		if f.pullsBusy > 0 && end-start > f.pullsBusy || f.pullsDown != "" && after == f.pullsDown {
			if f.pullsNull {
				fmt.Fprint(w, `{"data":null,"errors":[{"message":"Something went wrong while executing your query. This may be the result of a timeout."}]}`)
				return
			}
			w.WriteHeader(502)
			return
		}
		f.listVerdicts = f.listVerdicts || strings.Contains(q, "mergeStateStatus") || strings.Contains(q, "reviewDecision") || strings.Contains(q, "statusCheckRollup")
		nodes, failures := []any{}, []any{}
		for _, n := range all[start:end] {
			n = maps.Clone(n)
			for _, field := range []string{"reviewDecision", "mergeStateStatus", "commits(last:1)"} {
				if !strings.Contains(q, field) {
					delete(n, strings.TrimSuffix(field, "(last:1)"))
				}
			}
			if n["commits"] == nil && strings.Contains(q, "commits(last:1)") {
				failures = append(failures, map[string]any{"type": "FORBIDDEN", "path": []any{"repository", "pullRequests", "nodes", len(nodes), "commits"}})
			}
			nodes = append(nodes, n)
		}
		page := map[string]any{"hasNextPage": end < len(all), "endCursor": strconv.Itoa(end)}
		if f.pullsRemaining != "" {
			w.Header().Set("X-RateLimit-Limit", "5000")
			w.Header().Set("X-RateLimit-Remaining", f.pullsRemaining)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"errors": failures, "data": map[string]any{"repository": map[string]any{"pullRequests": map[string]any{"pageInfo": page, "nodes": nodes}}}})
	case strings.Contains(q, "timelineItems("):
		// Two pages read newest first: before names the older page.
		types, _ := v["types"].([]any)
		f.timelineTypes = fmt.Sprint(types)
		if f.timelineCalls++; f.timelineStuck {
			if f.timelineCalls > 10 {
				w.WriteHeader(500)
				return
			}
			emit(map[string]any{"repository": map[string]any{"issue": map[string]any{"timelineItems": map[string]any{"pageInfo": map[string]any{"hasPreviousPage": true, "startCursor": "c2"}, "nodes": []any{}}}}})
			return
		}
		actor := map[string]string{"login": "bob"}
		at := func(day int) string { return time.Date(2026, 1, day, 0, 0, 0, 0, time.UTC).Format(time.RFC3339) }
		nodes := []any{
			map[string]any{"__typename": "LabeledEvent", "id": "LE_1", "createdAt": at(1), "actor": actor, "label": map[string]string{"name": "bug"}},
			map[string]any{"__typename": "CrossReferencedEvent", "id": "CR_1", "createdAt": at(2), "actor": actor, "source": map[string]any{"number": 7, "title": "Fix it", "repository": map[string]string{"nameWithOwner": "other/lib"}}},
		}
		info := map[string]any{"hasPreviousPage": false, "startCursor": "c1"}
		if v["before"] != nil {
			// A reference from a pull request the token can't read.
			nodes = append(nodes, map[string]any{"__typename": "CrossReferencedEvent", "id": "CR_2", "createdAt": at(2), "actor": actor, "source": nil})
			page := map[string]any{"pageInfo": info, "nodes": nodes}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"repository": map[string]any{"issue": map[string]any{"timelineItems": page}}},
				"errors": []any{map[string]any{"type": "FORBIDDEN", "path": []any{"repository", "issue", "timelineItems", "nodes", 2, "source"}, "message": "Resource not accessible by integration"}}})
			return
		}
		if v["before"] == nil {
			nodes = []any{
				map[string]any{"__typename": "ProjectV2ItemStatusChangedEvent", "id": "PS_1", "createdAt": at(3), "actor": actor, "previousStatus": "Todo", "status": "In Progress", "project": map[string]string{"title": "Board"}},
				map[string]any{"__typename": "ClosedEvent", "id": "CE_1", "createdAt": at(4), "actor": actor, "stateReason": "NOT_PLANNED"},
			}
			info = map[string]any{"hasPreviousPage": true, "startCursor": "c2"}
		}
		emit(map[string]any{"repository": map[string]any{"issue": map[string]any{"timelineItems": map[string]any{"pageInfo": info, "nodes": nodes}}}})
	case strings.Contains(q, "updateProjectV2DraftIssue("):
		emit(map[string]any{"updateProjectV2DraftIssue": map[string]any{"draftIssue": map[string]any{"id": draftInput()["draftIssueId"]}}})
	case strings.Contains(q, "addProjectV2DraftIssue("):
		f.withDraft = true
		draftInput()
		emit(map[string]any{"addProjectV2DraftIssue": map[string]any{"projectItem": map[string]any{"id": "PVTI_draft"}}})
	case strings.Contains(q, "convertProjectV2DraftIssueItemToIssue("):
		f.converted = 3
		emit(map[string]any{"convertProjectV2DraftIssueItemToIssue": map[string]any{"item": f.draftItem()}})
	case strings.Contains(q, "deleteProjectV2Item("):
		f.withDraft = false
		emit(map[string]any{"deleteProjectV2Item": map[string]any{"deletedItemId": v["itemID"]}})
	case strings.Contains(q, "node(id:$itemID)"):
		if v["itemID"] != "PVTI_draft" || !f.withDraft && !f.projectOnly {
			fmt.Fprint(w, `{"data":{"node":null},"errors":[{"type":"NOT_FOUND","path":["node"],"message":"Could not resolve to a node"}]}`)
			return
		}
		emit(map[string]any{"node": f.draftItem()})
	case strings.Contains(q, "user(login:"):
		emit(map[string]any{"user": map[string]any{"id": fmt.Sprint("U_", v["login"]), "login": v["login"]}})
	case f.projectOnly && strings.Contains(q, "id type updatedAt"):
		since := time.Time{}
		if filter, ok := v["filter"].(string); ok {
			since, _ = time.Parse("updated:>=2006-01-02", filter)
		}
		rows := []any{map[string]any{"type": "REDACTED", "content": nil}, map[string]any{"id": "PVTI_pr", "type": "PULL_REQUEST", "updatedAt": f.itemUpdated, "content": map[string]any{"__typename": "PullRequest"}}, f.draftItem()}
		for _, issue := range projectIssues {
			if !f.itemUpdated.Before(since) {
				row := f.projectRow(issue.repo, issue.n)
				row["__typename"] = "Issue"
				item := f.projectItem()
				item["id"], item["type"], item["content"] = fmt.Sprint("PVTI_", issue.n), "ISSUE", row
				rows = append(rows, item)
			}
		}
		emit(map[string]any{"node": map[string]any{"id": "PVT_test", "number": 9, "owner": map[string]string{"login": "alice"}, "items": map[string]any{"nodes": rows, "pageInfo": map[string]any{"hasNextPage": false}}}})
	case f.projectOnly && strings.Contains(q, "filterBy:{since:$since}"):
		since, _ := time.Parse(time.RFC3339, v["since"].(string))
		rows := []any{}
		for _, issue := range projectIssues {
			if issue.repo == repo && !f.issueUpdated(issue.n).Before(since) {
				rows = append(rows, f.projectRow(issue.repo, issue.n))
			}
		}
		emit(map[string]any{"repository": map[string]any{"id": "R_" + repo, "nameWithOwner": repo, "issues": map[string]any{"nodes": rows, "pageInfo": map[string]any{"hasNextPage": false}}}})
	case f.projectOnly && strings.Contains(q, "viewerPermission"):
		permission := "WRITE"
		if f.readOnly {
			permission = "READ"
		}
		emit(map[string]any{"repository": map[string]any{"id": "R_" + repo, "nameWithOwner": repo, "viewerPermission": permission, "issue": f.projectRow(repo, int(v["number"].(float64)))}})
	case strings.Contains(q, "addSubIssue"):
		emit(map[string]any{"addSubIssue": map[string]any{"issue": map[string]any{"id": v["parent"]}, "subIssue": map[string]any{"id": v["child"]}}})
	case strings.Contains(q, "addBlockedBy"):
		emit(map[string]any{"addBlockedBy": map[string]any{"issue": map[string]any{"id": v["id"]}, "blockingIssue": map[string]any{"id": v["blocker"]}}})
	case strings.Contains(q, "addProjectV2ItemById"):
		emit(map[string]any{"addProjectV2ItemById": map[string]any{"item": map[string]any{"id": "PVTI_3"}}})
	case strings.Contains(q, "deleteIssue"):
		emit(map[string]any{"deleteIssue": map[string]any{"repository": map[string]any{"id": "R_test"}}})
	case strings.Contains(q, "viewerCanDelete"):
		n := int(v["number"].(float64))
		emit(map[string]any{"repository": map[string]any{"id": "R_test", "issue": map[string]any{"id": fmt.Sprint("I_", n), "number": n, "viewerCanDelete": f.canDelete}}})
	case strings.Contains(q, "viewer {login}"):
		emit(map[string]any{"viewer": map[string]string{"login": "alice"}})
	case strings.Contains(q, "viewerPermission"):
		permission := "WRITE"
		if f.readOnly {
			permission = "READ"
		}
		emit(map[string]any{"repository": map[string]string{"id": "R_test", "nameWithOwner": "owner/repo", "viewerPermission": permission}})
	case strings.Contains(q, "updateProjectV2ItemFieldValue"):
		f.writes++
		f.option = v["optionID"].(string)
		emit(map[string]any{"updateProjectV2ItemFieldValue": map[string]any{"projectV2Item": map[string]any{"id": v["itemID"]}}})
	case strings.Contains(q, "fields(first:"):
		f.lastFieldsQuery = q
		owner := "alice"
		if f.oauthApp != "" {
			owner = "owner"
		}
		kind := "Organization"
		if f.personalProject {
			kind = "User"
		}
		nodes := []any{}
		if f.iterationFieldID != "" {
			nodes = append(nodes, map[string]any{"id": f.iterationFieldID, "name": "Sprint", "configuration": map[string]any{"iterations": f.iterations, "completedIterations": f.completedIterations}})
		}
		if f.secondIterationFieldID != "" {
			nodes = append(nodes, map[string]any{"id": f.secondIterationFieldID, "name": "Sprint2", "configuration": map[string]any{"iterations": []any{}, "completedIterations": []any{}}})
		}
		nodes = append(nodes, map[string]any{"id": "PVTSSF_status", "name": "Status", "options": []any{map[string]string{"id": "todo", "name": "Todo"}, map[string]string{"id": "active", "name": "Active"}}})
		emit(map[string]any{"node": map[string]any{"id": "PVT_test", "number": 9, "viewerCanUpdate": !f.readOnly, "owner": map[string]string{"login": owner, "__typename": kind}, "fields": map[string]any{"nodes": nodes, "pageInfo": map[string]any{"hasNextPage": false}}}})
	case strings.Contains(q, "query:$filter"):
		// Change-window project items: the filter is date-granular.
		since, _ := time.Parse("updated:>=2006-01-02", v["filter"].(string))
		rows := []any{}
		if !f.itemUpdated.Before(since) {
			rows = append(rows, f.projectItem())
			if f.withDraft {
				rows = append(rows, f.draftItem())
			}
		}
		emit(map[string]any{"node": map[string]any{"id": "PVT_test", "number": 9, "owner": map[string]string{"login": "alice"}, "items": map[string]any{"nodes": rows, "pageInfo": map[string]any{"hasNextPage": false}}}})
	case strings.Contains(q, "items(first:"):
		f.projectPages++
		rows := []any{}
		next := v["after"] == nil
		if next {
			row := f.projectItem()
			if strings.Contains(q, "ProjectV2ItemFieldIterationValue") {
				f.lastSprintFieldName, _ = v["sprintFieldName"].(string)
			} else {
				delete(row, "sprint")
			}
			rows = append(rows, row)
			if f.withDraft {
				rows = append(rows, f.draftItem())
			}
		}
		owner := "alice"
		if f.oauthApp != "" {
			owner = "owner"
		}
		emit(map[string]any{"node": map[string]any{"id": "PVT_test", "number": 9, "owner": map[string]string{"login": owner}, "items": map[string]any{"nodes": rows, "pageInfo": map[string]any{"hasNextPage": next, "endCursor": "project-next"}}}})
	case strings.Contains(q, "filterBy:{since:$since}"):
		f.lists++
		since, _ := time.Parse(time.RFC3339, v["since"].(string))
		rows := []any{}
		for n := 1; n <= f.issueCount; n++ {
			if !f.issueUpdated(n).Before(since) {
				rows = append(rows, f.row(n))
			}
		}
		emit(map[string]any{"repository": map[string]any{"id": "R_test", "nameWithOwner": "owner/repo", "issues": map[string]any{"nodes": rows, "pageInfo": map[string]any{"hasNextPage": false}}}})
	case strings.Contains(q, "issues(first:"):
		// One issue per page, so reconciliation cost grows with the repository.
		f.lists++
		n := 1
		if after, ok := v["after"].(string); ok {
			n, _ = strconv.Atoi(strings.TrimPrefix(after, "issue-"))
			n++
		}
		emit(map[string]any{"repository": map[string]any{"id": "R_test", "nameWithOwner": "owner/repo", "issues": map[string]any{"nodes": []any{f.row(n)}, "pageInfo": map[string]any{"hasNextPage": n < f.issueCount, "endCursor": fmt.Sprint("issue-", n)}}}})
	case strings.Contains(q, "i0:repository("):
		data := map[string]any{}
		for i := 0; v[fmt.Sprint("n", i)] != nil; i++ {
			data[fmt.Sprint("i", i)] = map[string]any{"id": "R_test", "nameWithOwner": "owner/repo", "issue": f.row(int(v[fmt.Sprint("n", i)].(float64)))}
		}
		emit(data)
	case strings.Contains(q, "issue(number:"):
		n := int(v["number"].(float64))
		if n == f.missing {
			fmt.Fprint(w, `{"data":{"repository":{"id":"R_test","nameWithOwner":"owner/repo","issue":null}},"errors":[{"type":"NOT_FOUND","path":["repository","issue"],"message":"Could not resolve to an Issue"}]}`)
			return
		}
		emit(map[string]any{"repository": map[string]any{"id": "R_test", "nameWithOwner": "owner/repo", "issue": f.row(n)}})
	default:
		w.WriteHeader(400)
	}
}

// A project-only source reads issues across repositories under OWNER/REPO#N,
// and its drafts, counts the items it can't read, and writes to each item's
// own repository only after rechecking the viewer's permission there. It
// creates only drafts and, without a repo, can't convert them.
func TestProjectOnlySource(t *testing.T) {
	s, f := newFixture(t, func(o *Options) { o.Repo = "" })
	f.projectOnly = true
	ctx := context.Background()
	if _, err := s.Apply(ctx, model.Mutation{Ref: model.Ref{Source: "gh"}, Op: model.Create, Item: &model.Item{Title: "New"}}); !reason(err, "rejected") {
		t.Fatalf("issue create without repo: %v", err)
	}
	now := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	s.o.Now = func() time.Time { return now }
	full, err := s.Load(ctx, source.Cursor{})
	if err != nil || len(full.Items) != 3 || len(full.Findings) != 1 || full.Findings[0].Code != "github-project-redacted" || !strings.HasPrefix(full.Findings[0].Message, "1 project items") {
		t.Fatalf("project-only load: %+v %v", full, err)
	}
	lib := itemByID(t, full.Items, "other/lib#5")
	itemByID(t, full.Items, "owner/repo#1")
	draft := itemByID(t, full.Items, "PVTI_draft")
	if _, err = s.Apply(ctx, model.Mutation{Ref: draft.Ref, ExpectedVersion: draft.Version, Op: model.Set, Field: "status", Value: "active"}); !reason(err, "rejected") {
		t.Fatalf("convert without repo: %v", err)
	}
	if lib.Parent == nil || *lib.Parent != (model.Ref{Source: "gh", ID: "owner/repo#2"}) || lib.Category != model.Todo {
		t.Fatalf("cross-repository refs: %+v", lib)
	}
	// A comment bumps only the issue, so the item's repository window finds it.
	now = now.Add(5 * time.Minute)
	f.mu.Lock()
	f.updated[5] = now.Add(-10 * time.Second)
	f.mu.Unlock()
	now = now.Add(time.Minute)
	delta, err := s.Load(ctx, full.Cursor)
	if err != nil || !delta.Incremental || len(delta.Items) != 1 || delta.Items[0].Ref.ID != "other/lib#5" {
		t.Fatalf("repository window: %+v %v", delta, err)
	}
	// A project option edit bumps only the project item.
	now = now.Add(5 * time.Minute)
	f.mu.Lock()
	f.option, f.itemUpdated = "active", now.Add(-10*time.Second)
	f.mu.Unlock()
	now = now.Add(time.Minute)
	if delta, err = s.Load(ctx, delta.Cursor); err != nil || !delta.Incremental || len(delta.Items) != 3 || itemByID(t, delta.Items, "owner/repo#1").Category != model.Active {
		t.Fatalf("project item window: %+v %v", delta, err)
	}

	if _, err = s.Read(ctx, "5"); !reason(err, "invalid-id") {
		t.Fatalf("bare number: %v", err)
	}
	current, err := s.Read(ctx, "other/lib#5")
	if err != nil {
		t.Fatal(err)
	}
	rename := model.Mutation{Ref: current.Ref, ExpectedVersion: current.Version, Op: model.Set, Field: "title", Value: "Renamed"}
	f.mu.Lock()
	f.readOnly = true
	f.mu.Unlock()
	if _, err = s.Apply(ctx, rename); !reason(err, "rejected") {
		t.Fatalf("read-only repository: %v", err)
	}
	f.mu.Lock()
	f.readOnly = false
	f.mu.Unlock()
	if current, err = s.Apply(ctx, rename); err != nil || current.Title != "Renamed" {
		t.Fatalf("write: %+v %v", current, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !slices.Equal(f.paths, []string{"/repos/other/lib/issues/5"}) {
		t.Fatalf("write paths: %v", f.paths)
	}
}

// A REST 304 or unchanged issue timestamp must not hide a project-only edit,
// pagination must not drop issues/items, and secondary limits must halt dispatch.
func TestReconciliationPaginationETagAndBackoff(t *testing.T) {
	s, f := newFixture(t)
	ctx := context.Background()
	first, err := s.Load(ctx, source.Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Items) != 2 || first.Coverage != source.Complete || first.Items[0].Category != model.Todo || len(first.Items[0].BlockedBy) != 1 || first.Items[0].Parent == nil {
		t.Fatalf("incomplete read: %+v", first)
	}
	f.mu.Lock()
	f.option = "active"
	f.mu.Unlock()
	second, err := s.Load(ctx, source.Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	if second.Items[0].Category != model.Active || second.Items[0].Version == first.Items[0].Version || !second.Items[0].Updated.Equal(first.Items[0].Updated) {
		t.Fatal("project-only update missed")
	}
	// An open issue outside the project, or with an unmapped option, is never ready.
	if second.Items[1].Status != "unknown" || second.Items[1].Category != model.Backlog {
		t.Fatalf("issue outside project: %+v", second.Items[1])
	}
	f.mu.Lock()
	if f.notModified != 1 || f.lists != 4 || f.projectPages != 4 {
		t.Fatalf("pagination/304: %+v", f)
	}
	f.option = "unmapped"
	f.mu.Unlock()
	unmapped, err := s.Load(ctx, source.Cursor{})
	if err != nil || unmapped.Items[0].Status != "unknown" || unmapped.Items[0].Category != model.Backlog {
		t.Fatalf("unmapped option: %+v, %v", unmapped.Items, err)
	}
	f.mu.Lock()
	f.limited = true
	f.mu.Unlock()
	_, err = s.Load(ctx, source.Cursor{})
	var limited remote.ScheduleDiagnostic
	if !errors.As(err, &limited) || !limited.RetryAt.After(time.Now()) {
		t.Fatalf("secondary limit: %v", err)
	}
	f.mu.Lock()
	calls := f.hints
	f.mu.Unlock()
	_, err = s.Load(ctx, source.Cursor{})
	if !errors.As(err, &limited) {
		t.Fatalf("backoff missing: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hints != calls {
		t.Fatal("request escaped shared account backoff")
	}
}

// A warm change window costs the same requests whatever the repository size,
// yet sees issue edits, new issues and project-only option changes. It never
// drops unseen rows, and reconciliation still runs hourly and on request.
func TestChangeWindowSync(t *testing.T) {
	ctx := context.Background()
	load := func(s *Source, cursor source.Cursor, incremental bool, count int) source.Delta {
		t.Helper()
		delta, err := s.Load(ctx, cursor)
		if err != nil || delta.Incremental != incremental || delta.RetainUnseen != incremental || delta.Coverage != source.Complete || len(delta.Items) != count {
			t.Fatalf("load (incremental %v): %+v, %v", incremental, delta, err)
		}
		return delta
	}
	warm := map[int]int{}
	for _, count := range []int{2, 40} {
		s, f := newFixture(t)
		now := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
		s.o.Now = func() time.Time { return now }
		f.issueCount = count
		full := load(s, source.Cursor{}, false, count)
		now = now.Add(time.Minute)
		f.mu.Lock()
		f.requests = 0
		f.mu.Unlock()
		empty := load(s, full.Cursor, true, 0)
		if merged := source.Merge(full, empty); len(merged.Items) != count || len(merged.Stale) != 0 {
			t.Fatalf("change window dropped or staled rows: %+v", merged)
		}
		f.mu.Lock()
		warm[count] = f.requests
		f.mu.Unlock()
	}
	if warm[2] != warm[40] {
		t.Fatalf("warm requests grew with issue count: %v", warm)
	}

	s, f := newFixture(t)
	now := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	s.o.Now = func() time.Time { return now }
	cursor := load(s, source.Cursor{}, false, 2).Cursor
	// A project option edit bumps only the project item.
	now = now.Add(time.Minute)
	f.mu.Lock()
	f.option, f.itemUpdated = "active", now.Add(-10*time.Second)
	f.mu.Unlock()
	now = now.Add(time.Minute)
	delta := load(s, cursor, true, 1)
	if item := delta.Items[0]; item.Ref.ID != "1" || item.Category != model.Active || item.Fields["projectOptionID"] != "active" {
		t.Fatalf("project option change missed: %+v", item)
	}
	// The overlap rereads it once more; the window after that starts past it.
	now = now.Add(5 * time.Minute)
	delta = load(s, delta.Cursor, true, 1)
	// Edited, closed, relabelled and new issues appear by their own updatedAt.
	now = now.Add(5 * time.Minute)
	f.mu.Lock()
	f.title, f.state, f.labels, f.issueCount = "Edited", "CLOSED", []string{"bug"}, 3
	f.updated[2], f.updated[3] = now.Add(-10*time.Second), now.Add(-5*time.Second)
	f.mu.Unlock()
	now = now.Add(time.Minute)
	delta = load(s, delta.Cursor, true, 2)
	for i, item := range delta.Items {
		if item.Ref.ID != strconv.Itoa(i+2) || item.Title != "Edited" || item.Category != model.Done || !slices.Equal(item.Labels, []string{"bug"}) {
			t.Fatalf("issue change missed: %+v", item)
		}
	}
	now = now.Add(time.Hour)
	delta = load(s, delta.Cursor, false, 3)
	delta.Cursor.Reconcile = true
	load(s, delta.Cursor, false, 3)
}

// Stale project-only versions, missing versions, denied capabilities and unknown
// fields must never dispatch writes. Accepted writes exercise each public surface.
func TestVersionedCapabilityGatedWrites(t *testing.T) {
	s, f := newFixture(t)
	ctx := context.Background()
	current, err := s.Read(ctx, "1")
	if err != nil {
		t.Fatal(err)
	}
	apply := func(field string, value any, version string) (model.Item, error) {
		return s.Apply(ctx, model.Mutation{Ref: current.Ref, Op: model.Set, Field: field, Value: value, ExpectedVersion: version})
	}
	f.mu.Lock()
	f.option = "active"
	f.mu.Unlock()
	if _, err = apply("status", "closed", current.Version); !reason(err, "conflict") {
		t.Fatalf("stale project version: %v", err)
	}
	if _, err = apply("status", "closed", ""); !reason(err, "conflict") {
		t.Fatalf("missing version: %v", err)
	}
	current, err = s.Read(ctx, "1")
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.readOnly = true
	f.mu.Unlock()
	if _, err = apply("status", "closed", current.Version); !reason(err, "rejected") {
		t.Fatalf("permission: %v", err)
	}
	// The TUI offers create from capabilities, so a read-only repository hides it.
	if s.Info().Capabilities.Allows(model.Create) {
		t.Fatal("read-only repository still offers create")
	}
	f.mu.Lock()
	f.readOnly = false
	if f.writes != 0 {
		t.Fatal("refused writes dispatched")
	}
	f.mu.Unlock()
	for _, change := range []struct {
		field string
		value any
	}{{"labels", []string{"bug"}}, {"assignees", []string{"alice"}}, {"title", "Renamed"}, {"status", "todo"}, {"status", "closed"}} {
		current, err = apply(change.field, change.value, current.Version)
		if err != nil {
			t.Fatalf("%s: %v", change.field, err)
		}
	}
	current, err = s.Apply(ctx, model.Mutation{Ref: current.Ref, Op: model.AppendComment, Text: "hello", ExpectedVersion: current.Version})
	if err != nil {
		t.Fatal(err)
	}
	if current.Category != model.Done || len(current.Labels) != 1 || len(current.Assignees) != 1 || current.Title != "Renamed" {
		t.Fatalf("write read-back: %+v", current)
	}
	if _, err = apply("milestone", "not supported", current.Version); !reason(err, "rejected") {
		t.Fatal(err)
	}
	s.o.Project.AllowWrites = false
	if _, err = apply("status", "active", current.Version); !reason(err, "rejected") {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.writes != 6 {
		t.Fatalf("writes=%d", f.writes)
	}
}

// Label statuses: no mapped label stays open, several fail closed and are never
// ready, and a status write swaps only mapped labels in one mutation.
func TestLabelStatuses(t *testing.T) {
	s, f := newFixture(t, func(o *Options) {
		o.Project, o.StatusLabels = nil, map[string]string{"ready": "todo", "in-progress": "active"}
	})
	ctx := context.Background()
	f.labels = []string{"Ready", "bug"}
	current, err := s.Read(ctx, "1")
	if err != nil || current.Status != "ready" || current.Category != model.Todo || !slices.Equal(current.Labels, []string{"Ready", "bug"}) {
		t.Fatalf("mapped label: %+v %v", current, err)
	}
	apply := func(value string) (model.Item, error) {
		return s.Apply(ctx, model.Mutation{Ref: current.Ref, Op: model.Set, Field: "status", Value: value, ExpectedVersion: current.Version})
	}
	if current, err = apply("in-progress"); err != nil || current.Status != "in-progress" || current.Category != model.Active || !slices.Equal(f.labels, []string{"bug", "in-progress"}) {
		t.Fatalf("label status write: %+v %v %v", current, err, f.labels)
	}
	if current, err = apply("open"); err != nil || current.Status != "open" || current.Category != model.Todo || !slices.Equal(f.labels, []string{"bug"}) {
		t.Fatalf("open write: %+v %v %v", current, err, f.labels)
	}
	if current, err = apply("open"); err != nil || current.Status != "open" || f.writes != 2 {
		t.Fatalf("open write without mapped labels: %+v %v writes=%d", current, err, f.writes)
	}
	f.labels = []string{"ready", "In-Progress"}
	delta, err := s.Load(ctx, source.Cursor{})
	if err != nil || delta.Items[0].Status != "unknown" || delta.Items[0].Category != model.Backlog || len(delta.Findings) != 2 || !strings.Contains(delta.Findings[0].Message, "(ready, in-progress)") {
		t.Fatalf("several mapped labels: %+v %v", delta, err)
	}
	f.state = "CLOSED"
	if current, err = s.Read(ctx, "1"); err != nil || current.Status != "closed" || current.Category != model.Done {
		t.Fatalf("closed issue: %+v %v", current, err)
	}
	if _, err = apply("ready"); !reason(err, "rejected") || f.writes != 2 {
		t.Fatalf("closed label write: %v writes=%d", err, f.writes)
	}
	if current, err = apply("open"); err != nil || current.Status != "unknown" || f.state != "OPEN" {
		t.Fatalf("reopen: %+v %v", current, err)
	}
	// A create status sends its label in the issue POST, replacing other mapped labels.
	if _, err = s.Apply(ctx, model.Mutation{Ref: model.Ref{Source: "gh"}, Op: model.Create, Item: &model.Item{Title: "New", Status: "In-Progress", Labels: []string{"Ready", "bug"}}}); err != nil || f.created != `{"body":"","labels":["in-progress","bug"],"title":"New"}` {
		t.Fatalf("create with label status: %v %s", err, f.created)
	}
	if _, err = s.Apply(ctx, model.Mutation{Ref: model.Ref{Source: "gh"}, Op: model.Create, Item: &model.Item{Title: "New", Status: "active"}}); !reason(err, "rejected") {
		t.Fatalf("create with unmapped status: %v", err)
	}
}

// Unqualified shorthand asks every source; a native ID or a missing issue
// number must read as absent, or one GitHub source breaks every bl show BL-1.
func TestReadAbsentIssue(t *testing.T) {
	s, f := newFixture(t)
	f.missing = 404
	ctx := context.Background()
	if _, err := s.Read(ctx, "BL-1"); !reason(err, "invalid-id") {
		t.Fatalf("native ID: %v", err)
	}
	if _, err := s.Read(ctx, "404"); !reason(err, "not-found") {
		t.Fatalf("missing issue: %v", err)
	}
}

// The timeline pages backward from the newest events, maps each kind to one
// summary, skips a node the token can't read rather than failing the timeline,
// stops on a cursor that doesn't advance, and asks for Projects v2 status
// changes only with a project binding.
func TestActivityTimeline(t *testing.T) {
	s, f := newFixture(t)
	activity, truncated, err := s.Activity(context.Background(), model.Item{Ref: model.Ref{Source: "gh", ID: "1"}})
	if err != nil || truncated {
		t.Fatalf("activity: %v truncated=%v", err, truncated)
	}
	var got []string
	for _, a := range activity {
		got = append(got, a.ID+" "+a.Actor+" "+a.Summary+" | "+a.Detail)
	}
	want := []string{
		"LE_1 bob labeled bug | ",
		"CR_1 bob referenced from other/lib#7 | Fix it",
		"PS_1 bob status Todo → In Progress | project: Board",
		"CE_1 bob closed as not planned | ",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("activity:\n%s", strings.Join(got, "\n"))
	}
	if !strings.Contains(f.timelineTypes, "PROJECT_V2_ITEM_STATUS_CHANGED_EVENT") || strings.Contains(f.timelineTypes, "ISSUE_COMMENT") {
		t.Fatalf("types %s", f.timelineTypes)
	}
	s, f = newFixture(t)
	f.timelineStuck = true
	if _, truncated, err := s.Activity(context.Background(), model.Item{Ref: model.Ref{Source: "gh", ID: "1"}}); err != nil || !truncated || f.timelineCalls != 2 {
		t.Fatalf("stuck cursor: %v truncated=%v after %d pages", err, truncated, f.timelineCalls)
	}
	s, f = newFixture(t, func(o *Options) { o.Project = nil })
	if _, _, err := s.Activity(context.Background(), model.Item{Ref: model.Ref{Source: "gh", ID: "1"}}); err != nil || strings.Contains(f.timelineTypes, "PROJECT_V2") {
		t.Fatalf("repository-only types %s: %v", f.timelineTypes, err)
	}
}

// Catches checks left stale because an open pull request's update time didn't
// move, the list reading merge state, review, and checks for every open pull
// request rather than one query for the linked ones (7.2 s against 1.3 s a
// page on cli/cli), an unlinked one carrying them, one pull request whose
// checks the token can't read failing the list or the verdicts,
// a token echoed in a body reaching the cache, a failed refresh dropping
// what was cached, and a pull request's renamed, binary, or deleted files or
// commit order read wrongly.
func TestForgePullRequests(t *testing.T) {
	s, f := newFixture(t)
	cache := filepath.Join(t.TempDir(), "forge.pulls.json")
	forge := &Forge{s: s, cache: cache, reviews: changes.NewReviews(cache, s.o.Repo)}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rollup := func(state string) map[string]any {
		return map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{"statusCheckRollup": map[string]any{"state": state}}}}}
	}
	f.pulls = []map[string]any{
		{"number": 45, "title": "BL-12 fix", "body": "token fake-secret", "url": "https://github.com/owner/repo/pull/45", "state": "OPEN", "createdAt": at, "updatedAt": at, "headRefName": "bl-12-fix", "headRefOid": "aaa", "reviewDecision": "APPROVED", "closingIssuesReferences": map[string]any{"nodes": []any{map[string]any{"id": "I_1"}}}, "commits": rollup("PENDING"), "author": map[string]any{"login": "ann", "__typename": "User"}},
		{"number": 46, "title": "Bump deps", "url": "https://github.com/owner/repo/pull/46", "state": "OPEN", "createdAt": at, "updatedAt": at, "headRefName": "deps", "commits": rollup("SUCCESS"), "author": map[string]any{"login": "dependabot", "__typename": "Bot"}},
		{"number": 44, "title": "Old", "url": "https://github.com/owner/repo/pull/44", "state": "MERGED", "createdAt": at, "updatedAt": at, "mergedAt": at, "headRefName": "old", "mergeCommit": map[string]any{"oid": "mmm"}, "reviewDecision": "APPROVED", "commits": rollup("FAILURE")},
	}
	// read loads the list as the changes tracker does, then the verdicts of
	// pull request 45, linked to an unfinished item, and of one in another
	// repository.
	read := func() map[int]changes.PullRequest {
		t.Helper()
		prs, statuses := changes.LoadForges(context.Background(), []changes.Forge{forge})
		changes.ReadVerdicts(context.Background(), changes.Options{Forges: []changes.Forge{forge}}, prs, statuses, []changes.PullID{{Repo: "other/repo", Number: 45}, {Repo: "Owner/Repo", Number: 45}})
		if statuses[0].State != changes.OK {
			t.Fatalf("status: %+v", statuses[0])
		}
		out := map[int]changes.PullRequest{}
		for _, pr := range prs {
			out[pr.Number] = pr
		}
		return out
	}
	prs := read()
	open, merged := prs[45], prs[44]
	if open.State != changes.StateOpen || open.Head != "bl-12-fix" || open.HeadSHA != "aaa" || open.Review != changes.ReviewApproved || open.Checks != changes.ChecksPending || !slices.Equal(open.Closes, []string{"I_1"}) || strings.Contains(open.Body, "fake-secret") {
		t.Fatalf("open: %+v", open)
	}
	if unlinked := prs[46]; unlinked.Checks != "" || unlinked.Review != "" || unlinked.MergeState != "" || f.listVerdicts || !reflect.DeepEqual(f.verdictsAsked, [][]int{{45}}) {
		t.Fatalf("unlinked: %+v, list named verdicts %v, verdicts asked %v", unlinked, f.listVerdicts, f.verdictsAsked)
	}
	// Checks the token can't read leave the review and merge state.
	f.pulls[0]["commits"] = nil
	if prs = read(); prs[45].Review != changes.ReviewApproved || prs[45].Checks != "" {
		t.Fatalf("checks unreadable: %+v", prs[45])
	}
	if merged.State != changes.StateMerged || merged.MergeSHA != "mmm" || merged.Checks != "" || merged.Review != "" {
		t.Fatalf("merged: %+v", merged)
	}
	if data, err := os.ReadFile(cache); err != nil || strings.Contains(string(data), "fake-secret") {
		t.Fatalf("cache: %v %s", err, data)
	}
	// A github-pulls source skips app-opened pull requests.
	if delta, err := NewPulls("prs", forge).Load(context.Background(), source.Cursor{}); err != nil || len(delta.Items) != 1 || delta.Items[0].Ref.ID != "#45" || !slices.Equal(delta.Items[0].Assignees, []string{"ann"}) {
		t.Fatalf("pulls source: %v %+v", err, delta.Items)
	}
	f.pulls[0]["commits"] = rollup("SUCCESS")
	if prs = read(); prs[45].Checks != changes.ChecksPassing {
		t.Fatalf("checks after refresh: %+v", prs[45])
	}
	f.pullsFail = true
	if list, err := forge.PullRequests(context.Background()); err == nil || len(list) != 3 {
		t.Fatalf("failed refresh: %v %+v", err, list)
	}
	f.pullFiles = `[{"filename":"new.go","previous_filename":"old.go","status":"renamed","additions":1,"deletions":2,"patch":"@@"},{"filename":"logo.png","status":"added"},{"filename":"gone.go","status":"removed","deletions":3,"patch":"@@"},{"filename":"huge.go","status":"modified","additions":9000}]`
	f.pullCommits = `[{"sha":"c1","commit":{"message":"first\n\nbody","author":{"name":"Ann"},"committer":{"date":"2026-01-01T00:00:00Z"}}},{"sha":"c2","commit":{"message":"second fake-secret","author":{"name":"Bo"},"committer":{"date":"2026-01-02T00:00:00Z"}}}]`
	d, err := forge.Pull(context.Background(), 45)
	if err != nil {
		t.Fatal(err)
	}
	want := []changes.File{{Path: "new.go", From: "old.go", Status: changes.FileRenamed, Additions: 1, Deletions: 2, Patch: "@@"}, {Path: "logo.png", Status: changes.FileBinary}, {Path: "gone.go", Status: changes.FileDeleted, Deletions: 3, Patch: "@@"},
		{Path: "huge.go", Status: changes.FileModified, Additions: 9000, Cut: "GitHub left out this file's diff"}}
	if !slices.Equal(d.Files, want) || !d.Patched || len(d.Commits) != 2 || d.Commits[0].SHA != "c2" || strings.Contains(d.Commits[0].Subject, "fake-secret") || d.Commits[1].Subject != "first" || d.Commits[1].Author != "Ann" {
		t.Fatalf("pull detail: %+v", d)
	}

	// A review maps every check to its exact state and timing, keeps a
	// re-requested reviewer waiting, marks a review on an older commit
	// outdated, reads the merge state, and is redacted and stripped of
	// terminal sequences before it is kept.
	nodes := func(v ...any) map[string]any { return map[string]any{"nodes": v} }
	comment := func(login, body string) map[string]any {
		return map[string]any{"author": map[string]any{"login": login}, "body": body, "createdAt": at, "url": "https://github.com/owner/repo/pull/45#c-" + login}
	}
	f.review = map[string]any{
		"body": "Fixes BL-12 \x1b]52;c;cGF5bG9hZA==\x07with fake-secret", "headRefOid": "aaa", "mergeStateStatus": "BLOCKED", "mergeable": "MERGEABLE",
		"reviewRequests": nodes(map[string]any{"requestedReviewer": map[string]any{"login": "bo"}}, map[string]any{"requestedReviewer": nil}),
		"latestReviews":  nodes(map[string]any{"author": map[string]any{"login": "ann"}, "state": "APPROVED", "submittedAt": at, "commit": map[string]any{"oid": "old"}}, map[string]any{"author": map[string]any{"login": "bo"}, "state": "CHANGES_REQUESTED", "commit": map[string]any{"oid": "aaa"}}),
		"reviews":        nodes(map[string]any{"author": map[string]any{"login": "bo"}, "body": "needs work", "state": "CHANGES_REQUESTED", "submittedAt": at}),
		"comments":       nodes(comment("cy", "looks good")),
		"reviewThreads": nodes(
			map[string]any{"isResolved": true, "path": "a.go", "line": 3, "comments": nodes(comment("ann", "done"))},
			map[string]any{"isResolved": false, "path": "b.go", "line": nil, "originalLine": 7, "diffSide": "LEFT", "comments": nodes(map[string]any{"author": map[string]any{"login": "bo"}, "body": "why?", "diffHunk": "@@ -7 +7 @@\n-\x1b[2Jfake-secret", "createdAt": at}, comment("ann", "because"))},
		),
		"commits": nodes(map[string]any{"commit": map[string]any{"statusCheckRollup": map[string]any{"contexts": nodes(
			map[string]any{"__typename": "CheckRun", "name": "test", "status": "COMPLETED", "conclusion": "SUCCESS", "detailsUrl": "https://ci/1", "databaseId": 11, "startedAt": at, "completedAt": at.Add(252 * time.Second)},
			map[string]any{"__typename": "CheckRun", "name": "lint", "status": "IN_PROGRESS", "url": "https://github.com/run/2"},
			map[string]any{"__typename": "CheckRun", "name": "e2e", "status": "COMPLETED", "conclusion": "TIMED_OUT"},
			map[string]any{"__typename": "CheckRun", "name": "docs", "status": "COMPLETED", "conclusion": "SKIPPED"},
			map[string]any{"__typename": "StatusContext", "context": "ci/legacy", "state": "ERROR", "targetUrl": "https://legacy/3"},
		)}}}),
	}
	r, ok, err := forge.Review(context.Background(), 45, "aaa", false)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	wantChecks := []changes.Check{
		{Name: "test", State: changes.ChecksPassing, Status: changes.CheckPassed, URL: "https://ci/1", Run: 11, StartedAt: at, CompletedAt: at.Add(252 * time.Second)},
		{Name: "lint", State: changes.ChecksPending, Status: changes.CheckRunning, URL: "https://github.com/run/2"},
		{Name: "e2e", State: changes.ChecksFailing, Status: changes.CheckTimedOut},
		{Name: "docs", State: changes.ChecksSkipped, Status: changes.CheckSkipped},
		{Name: "ci/legacy", State: changes.ChecksFailing, Status: changes.CheckFailed, URL: "https://legacy/3"},
	}
	wantReviewers := []changes.Reviewer{{Login: "ann", State: changes.ReviewApproved, SubmittedAt: at, Outdated: true}, {Login: "bo", State: changes.ReviewRequested}}
	if !slices.EqualFunc(r.Checks, wantChecks, func(a, b changes.Check) bool {
		return a.StartedAt.Equal(b.StartedAt) && a.CompletedAt.Equal(b.CompletedAt) && a.Name == b.Name && a.State == b.State && a.Status == b.Status && a.URL == b.URL && a.Run == b.Run
	}) ||
		!slices.EqualFunc(r.Reviewers, wantReviewers, func(a, b changes.Reviewer) bool {
			return a.SubmittedAt.Equal(b.SubmittedAt) && a.Login == b.Login && a.State == b.State && a.Outdated == b.Outdated
		}) ||
		r.MergeState != "blocked" || r.Mergeable != "mergeable" || r.Fetched.IsZero() || r.Unresolved() != 1 || r.Threads[1].Line != 7 || !r.Threads[1].Old || r.Threads[0].Old || r.Threads[1].Hunk != "@@ -7 +7 @@\n-[REDACTED]" || len(r.Comments) != 2 || r.Comments[0].State != changes.ReviewChanges {
		t.Fatalf("review: %+v", r)
	}
	if strings.Contains(r.Body, "fake-secret") || strings.ContainsAny(r.Body, "\x1b\x07") {
		t.Fatalf("review body not redacted and stripped: %q", r.Body)
	}
	if entries := r.Conversation(); entries[0].Thread == nil || entries[0].Thread.Path != "b.go" || entries[len(entries)-1].Thread == nil || !entries[len(entries)-1].Thread.Resolved {
		t.Fatalf("conversation order: %+v", entries)
	}
	if data, err := os.ReadFile(forge.reviews.Path()); err != nil || strings.Contains(string(data), "fake-secret") {
		t.Fatalf("review cache: %v %s", err, data)
	}
	// The same head reuses the read; a new head reads again, and a failed
	// read keeps the last one with the error.
	reads := f.reviews
	if _, _, err := forge.Review(context.Background(), 45, "aaa", false); err != nil || f.reviews != reads {
		t.Fatalf("reused review: %v %d reads", err, f.reviews-reads)
	}
	f.reviewFail = true
	if kept, ok, err := forge.Review(context.Background(), 45, "bbb", false); err == nil || !ok || !reflect.DeepEqual(kept.Checks, wantChecks) || f.reviews != reads+1 {
		t.Fatalf("failed review read: %v %v %+v", ok, err, kept)
	}
}

// largePulls is 130 pull requests, newest updated first, every 40th open.
func largePulls(f *fixture) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 130 {
		state := "MERGED"
		if i%40 == 0 {
			state = "OPEN"
		}
		f.pulls = append(f.pulls, map[string]any{"number": i + 1, "title": "pr", "state": state, "createdAt": at, "updatedAt": at.Add(-time.Duration(i) * time.Hour), "mergeStateStatus": "CLEAN", "reviewDecision": "APPROVED", "commits": map[string]any{"nodes": []any{}}})
	}
}

// loadForge reads forge as the changes tracker does, by number.
func loadForge(forge *Forge) (map[int]changes.PullRequest, changes.Status) {
	prs, statuses := changes.LoadForges(context.Background(), []changes.Forge{forge})
	out := map[int]changes.PullRequest{}
	for _, pr := range prs {
		out[pr.Number] = pr
	}
	return out, statuses[0]
}

// Catches a large repository whose slow pages GitHub answers with 502, or with
// null data and a GraphQL error, never listing its open pull requests or never
// converging, because one failed page discarded every page read; the merge
// state lost from open pull requests once the closed and merged pass stopped
// reading it; that pass reading review and checks or small pages again; and
// a failed older page reported unavailable though every open pull request was
// read and the read resumes.
func TestForgePullRequestsLarge(t *testing.T) {
	for _, null := range []bool{false, true} {
		s, f := newFixture(t)
		forge := &Forge{s: s, cache: filepath.Join(t.TempDir(), "forge.pulls.json")}
		largePulls(f)
		// Pages over 25 time out, and the page after the second of 25 is down.
		f.pullsBusy, f.pullsDown, f.pullsNull = 25, "50", null
		prs, status := loadForge(forge)
		if status.State != changes.Partial || !strings.HasPrefix(status.Reason, "reading older pull requests, 50 read, will resume after: ") || len(prs) != 54 {
			t.Fatalf("null %v first refresh: %+v, %d listed", null, status, len(prs))
		}
		if want := []string{"[OPEN] 50", "[CLOSED MERGED] 100", "[CLOSED MERGED] 50", "[CLOSED MERGED] 25", "[CLOSED MERGED] 25", "[CLOSED MERGED] 25", "[CLOSED MERGED] 12"}; !slices.Equal(f.pullsAsked, want) {
			t.Fatalf("null %v pages asked: %q", null, f.pullsAsked)
		}
		for _, n := range []int{1, 41, 81, 121} {
			if prs[n].State != changes.StateOpen || prs[n].MergeState != "" || prs[n].Review != "" || prs[n].Stale != "" {
				t.Fatalf("null %v open #%d: %+v", null, n, prs[n])
			}
		}
		if prs[2].State != changes.StateMerged || prs[2].MergeState != "" || prs[2].Review != "" {
			t.Fatalf("null %v merged #2: %+v", null, prs[2])
		}
		// Each later refresh reads the newly updated, then 3 more pages.
		f.pullsDown = ""
		f.pulls[1]["updatedAt"] = time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
		if prs, status = loadForge(forge); status.State != changes.Partial || status.Reason != "reading older pull requests, 125 read, will resume" || len(prs) != 129 || prs[2].Updated.Hour() != 1 {
			t.Fatalf("null %v second refresh: %+v, %d listed, #2 %+v", null, status, len(prs), prs[2])
		}
		if prs, status = loadForge(forge); status.State != changes.OK || len(prs) != 130 || prs[121].State != changes.StateOpen {
			t.Fatalf("null %v resumed refresh: %+v, %d listed", null, status, len(prs))
		}
		// A failed open pass leaves every cached entry stale.
		f.pullsFail = true
		if prs, status = loadForge(forge); status.State != changes.Unavailable || len(prs) != 130 || prs[1].Stale == "" || prs[2].Stale == "" {
			t.Fatalf("null %v failed open pass: %+v, %d listed", null, status, len(prs))
		}
	}
}

// Catches more linked pull requests than one query should carry read in one,
// or out of order, so active items' pull requests wait behind the others.
func TestForgeVerdictChunks(t *testing.T) {
	s, f := newFixture(t)
	forge := &Forge{s: s, cache: filepath.Join(t.TempDir(), "forge.pulls.json")}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var linked []changes.PullID
	var want [][]int
	for i := range 120 {
		f.pulls = append(f.pulls, map[string]any{"number": i + 1, "title": "pr", "state": "OPEN", "createdAt": at, "updatedAt": at, "mergeStateStatus": "CLEAN", "commits": map[string]any{"nodes": []any{}}})
		linked = append(linked, changes.PullID{Repo: "owner/repo", Number: 120 - i})
		if i%50 == 0 {
			want = append(want, nil)
		}
		want[len(want)-1] = append(want[len(want)-1], 120-i)
	}
	prs, statuses := changes.LoadForges(context.Background(), []changes.Forge{forge})
	changes.ReadVerdicts(context.Background(), changes.Options{Forges: []changes.Forge{forge}}, prs, statuses, linked)
	if !reflect.DeepEqual(f.verdictsAsked, want) || statuses[0].State != changes.OK {
		t.Fatalf("asked %v: %+v", f.verdictsAsked, statuses[0])
	}
	for _, pr := range prs {
		if pr.MergeState != "clean" {
			t.Fatalf("#%d: %+v", pr.Number, pr)
		}
	}
}

// Catches a large repository's first refresh reading every closed and merged
// pull request before showing any (149.5 s on cli/cli), and a backfill that
// spends the rate limit interactive reads and other tools share.
func TestForgePullRequestsBackfill(t *testing.T) {
	s, f := newFixture(t)
	forge := &Forge{s: s, cache: filepath.Join(t.TempDir(), "forge.pulls.json")}
	largePulls(f)
	f.pullsBusy = 25
	prs, status := loadForge(forge)
	if want := []string{"[OPEN] 50", "[CLOSED MERGED] 100", "[CLOSED MERGED] 50", "[CLOSED MERGED] 25", "[CLOSED MERGED] 25", "[CLOSED MERGED] 25"}; !slices.Equal(f.pullsAsked, want) {
		t.Fatalf("pages asked: %q", f.pullsAsked)
	}
	if status.State != changes.Partial || status.Reason != "reading older pull requests, 75 read, will resume" || len(prs) != 79 || prs[121].State != changes.StateOpen {
		t.Fatalf("first refresh: %+v, %d listed", status, len(prs))
	}

	// Under a tenth of the limit left, the backfill stops after its first
	// page, while open pull requests are still read.
	s, f = newFixture(t)
	forge = &Forge{s: s, cache: filepath.Join(t.TempDir(), "forge.pulls.json")}
	largePulls(f)
	f.pullsRemaining = "499"
	prs, status = loadForge(forge)
	if want := []string{"[OPEN] 50", "[CLOSED MERGED] 100"}; !slices.Equal(f.pullsAsked, want) || status.State != changes.Partial || status.Reason != "reading older pull requests, 100 read, will resume" || len(prs) != 104 {
		t.Fatalf("low rate limit: %q %+v, %d listed", f.pullsAsked, status, len(prs))
	}
	f.pullsAsked = nil
	if prs, status = loadForge(forge); !slices.Equal(f.pullsAsked, []string{"[OPEN] 50", "[CLOSED MERGED] 100", "[CLOSED MERGED] 100"}) || status.State != changes.OK || len(prs) != 130 {
		t.Fatalf("resumed under a low limit: %q %+v, %d listed", f.pullsAsked, status, len(prs))
	}
}

// Catches a line comment posted onto a moved head, a review not pinned to the
// head it was read at, a part GitHub refused dropped from the draft or its
// reason unredacted, and a submission whose outcome is unknown resent.
func TestForgeSubmitReview(t *testing.T) {
	s, f := newFixture(t)
	cache := filepath.Join(t.TempDir(), "forge.pulls.json")
	forge := &Forge{s: s, cache: cache, reviews: changes.NewReviews(cache, s.o.Repo)}
	ctx := context.Background()
	thread := func(id string) map[string]any {
		return map[string]any{"id": id, "path": "a.go", "line": 3, "comments": map[string]any{"nodes": []any{}}}
	}
	f.review = map[string]any{"id": "PR_45", "headRefOid": "aaa", "reviewThreads": map[string]any{"nodes": []any{thread("T_1"), thread("T_2")}}}
	draft := changes.Draft{
		URL: "https://github.com/owner/repo/pull/45", Body: "LGTM",
		Comments: []changes.LineComment{{Head: "aaa", Path: "a.go", Old: true, Line: 2, Body: "why?"}},
		Replies:  []changes.Reply{{Thread: "T_1", Path: "a.go", Line: 3, Body: "done"}, {Thread: "T_2", Path: "a.go", Line: 3, Body: "ok"}},
	}

	stale := draft
	stale.Comments = []changes.LineComment{{Head: "old", Path: "a.go", Line: 2, Body: "why?"}}
	if left, err := forge.SubmitReview(ctx, 45, stale, changes.EventComment); !reason(err, "conflict") || left.Error == "" || len(f.submitted) != 0 {
		t.Fatalf("stale comment: %v %+v sent=%d", err, left, len(f.submitted))
	}

	f.submitReply = `{"data":{"review":{"pullRequestReview":{"id":"PRR_1"}},"r0":null,"r1":{"comment":{"id":"C_1"}}},"errors":[{"message":"thread T_1 is locked fake-secret","path":["r0"]}]}`
	left, err := forge.SubmitReview(ctx, 45, draft, changes.EventApprove)
	if !reason(err, "rejected") || left.Body != "" || len(left.Comments) != 0 || len(left.Replies) != 1 || left.Replies[0].Thread != "T_1" || !strings.Contains(left.Error, "locked") || strings.Contains(left.Error, "fake-secret") {
		t.Fatalf("partial: %v %+v", err, left)
	}
	review, _ := f.submitted[0]["review"].(map[string]any)
	threads, _ := review["threads"].([]any)
	if review["commitOID"] != "aaa" || review["event"] != "APPROVE" || review["pullRequestId"] != "PR_45" || len(threads) != 1 || fmt.Sprint(threads[0]) != "map[body:why? line:2 path:a.go side:LEFT]" {
		t.Fatalf("review input: %v", f.submitted[0])
	}

	f.submitReply = ""
	left, err = forge.SubmitReview(ctx, 45, draft, changes.EventComment)
	if !reason(err, "unknown-outcome") || left.Unknown == "" || left.Body != draft.Body || len(left.Replies) != 2 || len(f.submitted) != 2 {
		t.Fatalf("unknown outcome: %v %+v sent=%d", err, left, len(f.submitted))
	}
	pr := changes.Change{URL: draft.URL, Number: 45}
	if _, err := changes.SubmitReview(ctx, pr, []changes.Forge{forge}, left, changes.EventComment); err == nil || !strings.Contains(err.Error(), "unknown") || len(f.submitted) != 2 {
		t.Fatalf("unknown draft resent: %v sent=%d", err, len(f.submitted))
	}
}

// Catches a thread write retried after dispatch, which would toggle the
// thread back, an unknown outcome reported as a refusal, and a refusal that
// drops GitHub's reason or leaks a secret in it.
func TestForgeResolveThread(t *testing.T) {
	s, f := newFixture(t)
	forge := &Forge{s: s}
	ctx := context.Background()
	f.resolveReply = `{"data":{"resolveReviewThread":{"thread":{"id":"T_1","isResolved":true}}}}`
	if err := forge.ResolveThread(ctx, "T_1", true); err != nil || !slices.Equal(f.resolved, []string{"resolveReviewThread T_1"}) {
		t.Fatalf("resolve: %v %v", err, f.resolved)
	}
	f.resolveReply = ""
	if err := forge.ResolveThread(ctx, "T_1", false); !reason(err, "unknown-outcome") || !slices.Equal(f.resolved, []string{"resolveReviewThread T_1", "unresolveReviewThread T_1"}) {
		t.Fatalf("unknown outcome: %v %v", err, f.resolved)
	}
	f.resolveReply = `{"data":{"unresolveReviewThread":null},"errors":[{"message":"thread is locked fake-secret"}]}`
	err := forge.ResolveThread(ctx, "T_1", false)
	if !reason(err, "rejected") || !strings.Contains(err.Error(), "locked") || strings.Contains(err.Error(), "fake-secret") || len(f.resolved) != 3 {
		t.Fatalf("refusal: %v %v", err, f.resolved)
	}
}

// Add and remove must change one entry without replacing the list, so an entry
// another writer added survives; a write whose result is lost is never resent.
func TestEntryEditsAndUnknownOutcome(t *testing.T) {
	s, f := newFixture(t)
	ctx := context.Background()
	f.labels = []string{"bug"}
	current, err := s.Read(ctx, "1")
	if err != nil {
		t.Fatal(err)
	}
	edit := func(m model.Mutation) {
		t.Helper()
		m.Ref, m.ExpectedVersion = current.Ref, current.Version
		if current, err = s.Apply(ctx, m); err != nil {
			t.Fatalf("%s %s: %v", m.Op, m.Field, err)
		}
	}
	edit(model.Mutation{Op: model.Add, Field: "labels", Value: "docs"})
	f.mu.Lock()
	f.labels = append(f.labels, "concurrent")
	f.mu.Unlock()
	if current, err = s.Read(ctx, "1"); err != nil {
		t.Fatal(err)
	}
	edit(model.Mutation{Op: model.Remove, Field: "labels", Value: "bug"})
	edit(model.Mutation{Op: model.Remove, Field: "labels", Value: "absent"})
	edit(model.Mutation{Op: model.Add, Field: "assignees", Value: "alice"})
	edit(model.Mutation{Op: model.Add, Field: "assignees", Value: "bob"})
	edit(model.Mutation{Op: model.Remove, Field: "assignees", Value: "alice"})
	edit(model.Mutation{Op: model.ReplaceSection, Section: "Description", Text: "New body"})
	if !slices.Equal(current.Labels, []string{"docs", "concurrent"}) || !slices.Equal(current.Assignees, []string{"bob"}) || current.Description != "New body" {
		t.Fatalf("entry read-back: labels=%v assignees=%v body=%q", current.Labels, current.Assignees, current.Description)
	}
	f.mu.Lock()
	writes := f.writes
	f.failWrites = true
	f.mu.Unlock()
	if writes != 6 {
		t.Fatalf("no-op remove dispatched: writes=%d", writes)
	}
	_, err = s.Apply(ctx, model.Mutation{Ref: current.Ref, ExpectedVersion: current.Version, Op: model.Set, Field: "title", Value: "Lost"})
	if !reason(err, "unknown-outcome") {
		t.Fatalf("lost write: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.writes != writes+1 {
		t.Fatalf("lost write resent: writes=%d", f.writes-writes)
	}
}

// A draft loads in the draft status, reads at the same version, and takes
// only draft edits. A status write converts it in the configured repo, then
// sets the option; a failure after the conversion names the new issue.
func TestDrafts(t *testing.T) {
	s, f := newFixture(t)
	f.withDraft, f.draftAssignees = true, []string{"alice"}
	ctx := context.Background()
	full, err := s.Load(ctx, source.Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	draft := itemByID(t, full.Items, "PVTI_draft")
	if draft.Status != "draft" || draft.Category != model.Backlog || draft.Title != "Draft" || draft.Description != "Idea" || !slices.Equal(draft.Assignees, []string{"alice"}) {
		t.Fatalf("draft: %+v", draft)
	}
	current, err := s.Read(ctx, "PVTI_draft")
	if err != nil || current.Version != draft.Version {
		t.Fatalf("read disagrees with load: %+v %v", current, err)
	}
	if _, err = s.Apply(ctx, model.Mutation{Ref: current.Ref, ExpectedVersion: current.Version, Op: model.Add, Field: "labels", Value: "bug"}); !reason(err, "rejected") {
		t.Fatalf("draft label: %v", err)
	}
	if current, err = s.Apply(ctx, model.Mutation{Ref: current.Ref, ExpectedVersion: current.Version, Op: model.Set, Field: "title", Value: "Sharper"}); err != nil || current.Title != "Sharper" {
		t.Fatalf("draft title: %+v %v", current, err)
	}
	if current, err = s.Apply(ctx, model.Mutation{Ref: current.Ref, ExpectedVersion: current.Version, Op: model.Add, Field: "assignees", Value: "bob"}); err != nil || !slices.Equal(current.Assignees, []string{"alice", "bob"}) {
		t.Fatalf("draft assignee: %+v %v", current, err)
	}
	if _, err = s.Apply(ctx, model.Mutation{Ref: current.Ref, ExpectedVersion: draft.Version, Op: model.Set, Field: "title", Value: "Stale"}); !reason(err, "conflict") {
		t.Fatalf("stale draft write: %v", err)
	}
	f.mu.Lock()
	if !slices.Equal(f.mutations, []string{"updateProjectV2DraftIssue", "updateProjectV2DraftIssue"}) || fmt.Sprint(f.mutationVars[1]["input"]) != "map[assigneeIds:[U_alice U_bob] draftIssueId:DI_1]" {
		t.Fatalf("draft mutations: %v %v", f.mutations, f.mutationVars)
	}
	f.mutations, f.mutationVars = nil, nil
	f.mu.Unlock()
	promoted, err := s.Apply(ctx, model.Mutation{Ref: current.Ref, ExpectedVersion: current.Version, Op: model.Set, Field: "status", Value: "active"})
	if err != nil || promoted.Ref.ID != "3" || promoted.Category != model.Active {
		t.Fatalf("promote: %+v %v", promoted, err)
	}
	f.mu.Lock()
	if !slices.Equal(f.mutations, []string{"convertProjectV2DraftIssueItemToIssue", "updateProjectV2ItemFieldValue"}) || f.mutationVars[0]["repositoryID"] != "R_test" || f.mutationVars[1]["itemID"] != "PVTI_draft" {
		t.Fatalf("promote mutations: %v %v", f.mutations, f.mutationVars)
	}
	f.mu.Unlock()
	if _, err = s.Read(ctx, "PVTI_draft"); !reason(err, "not-found") {
		t.Fatalf("converted draft still reads: %v", err)
	}

	s, f = newFixture(t)
	f.withDraft, f.failMutation = true, "updateProjectV2ItemFieldValue"
	if current, err = s.Read(ctx, "PVTI_draft"); err != nil {
		t.Fatal(err)
	}
	_, err = s.Apply(ctx, model.Mutation{Ref: current.Ref, ExpectedVersion: current.Version, Op: model.Set, Field: "status", Value: "active"})
	var refusal *source.Error
	if !errors.As(err, &refusal) || refusal.Reason != "unknown-outcome" || !strings.Contains(refusal.Message, "PVTI_draft") || refusal.Created == nil || *refusal.Created != (model.Ref{Source: "gh", ID: "3"}) {
		t.Fatalf("failed follow-up: %v", err)
	}
}

// A draft create sends one addProjectV2DraftIssue with resolved assignees,
// refuses issue-only fields, and undo deletes the unchanged draft.
func TestDraftCreateAndUndo(t *testing.T) {
	s, f := newFixture(t)
	ctx := context.Background()
	if _, err := s.Apply(ctx, model.Mutation{Ref: model.Ref{Source: "gh"}, Op: model.Create, Item: &model.Item{Title: "Spike", Status: "draft", Labels: []string{"bug"}}}); !reason(err, "rejected") {
		t.Fatalf("draft label: %v", err)
	}
	created, err := s.Apply(ctx, model.Mutation{Ref: model.Ref{Source: "gh"}, Op: model.Create, Item: &model.Item{Title: "Spike", Description: "Maybe", Status: "draft", Assignees: []string{"bob"}}})
	if err != nil || created.Ref.ID != "PVTI_draft" || created.Status != "draft" || created.Title != "Spike" || !slices.Equal(created.Assignees, []string{"bob"}) {
		t.Fatalf("draft create: %+v %v", created, err)
	}
	if _, err = s.Apply(ctx, model.Mutation{Ref: created.Ref, ExpectedVersion: created.Version, Op: model.Delete}); err != nil {
		t.Fatalf("undo: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !slices.Equal(f.mutations, []string{"addProjectV2DraftIssue", "deleteProjectV2Item"}) || f.withDraft || f.writes != 0 {
		t.Fatalf("draft create mutations: %v writes=%d", f.mutations, f.writes)
	}
}

// A create sends one issue POST, then each follow-up once. A failure after
// dispatch names the created issue and is never retried (writes count the
// issue POST and the project field update); undo deletes only an
// unchanged issue the viewer can delete and otherwise closes it as not planned.
func TestCreateFollowUpsAndUndo(t *testing.T) {
	s, f := newFixture(t)
	ctx := context.Background()
	two := model.Ref{Source: "gh", ID: "2"}
	template := func() *model.Item {
		return &model.Item{Title: "New", Description: "Text", Labels: []string{"bug"}, Assignees: []string{"alice"}, Status: "active", Parent: &two, BlockedBy: []model.Ref{two}}
	}
	created, err := s.Apply(ctx, model.Mutation{Ref: model.Ref{Source: "gh"}, Op: model.Create, Item: template()})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	if created.Ref.ID != "3" || created.Version == "" || f.created != `{"assignees":["alice"],"body":"Text","labels":["bug"],"title":"New"}` || f.writes != 2 {
		t.Fatalf("create: ref=%v payload=%s writes=%d", created.Ref, f.created, f.writes)
	}
	if !slices.Equal(f.mutations, []string{"addSubIssue", "addBlockedBy", "addProjectV2ItemById", "updateProjectV2ItemFieldValue"}) || f.mutationVars[0]["parent"] != "I_2" || f.mutationVars[1]["blocker"] != "I_2" || f.mutationVars[2]["contentID"] != "I_3" || f.mutationVars[3]["optionID"] != "active" || f.mutationVars[3]["itemID"] != "PVTI_3" {
		t.Fatalf("follow-ups: %v %v", f.mutations, f.mutationVars)
	}
	f.mutations, f.writes, f.failMutation = nil, 0, "addBlockedBy"
	f.mu.Unlock()
	_, err = s.Apply(ctx, model.Mutation{Ref: model.Ref{Source: "gh"}, Op: model.Create, Item: template()})
	var refusal *source.Error
	if !errors.As(err, &refusal) || refusal.Reason != "unknown-outcome" || refusal.Created == nil || *refusal.Created != (model.Ref{Source: "gh", ID: "3"}) {
		t.Fatalf("failed follow-up: %v", err)
	}
	f.mu.Lock()
	if f.writes != 1 || !slices.Equal(f.mutations, []string{"addSubIssue", "addBlockedBy"}) {
		t.Fatalf("failed follow-up resent or continued: writes=%d %v", f.writes, f.mutations)
	}
	f.writes, f.failMutation, f.failWrites = 0, "", true
	f.mu.Unlock()
	_, err = s.Apply(ctx, model.Mutation{Ref: model.Ref{Source: "gh"}, Op: model.Create, Item: template()})
	if !errors.As(err, &refusal) || refusal.Reason != "unknown-outcome" || refusal.Created != nil {
		t.Fatalf("lost create: %v", err)
	}
	f.mu.Lock()
	if f.writes != 1 {
		t.Fatalf("lost create resent: writes=%d", f.writes)
	}
	f.writes, f.failWrites = 0, false
	f.mu.Unlock()
	for _, item := range []model.Item{{Title: "x", Priority: model.High}, {Title: "x", Milestone: "m-1"}, {Title: "x", Status: "closed"}, {Title: "x", Parent: &model.Ref{Source: "tasks", ID: "BL-1"}}} {
		if _, err := s.Apply(ctx, model.Mutation{Ref: model.Ref{Source: "gh"}, Op: model.Create, Item: &item}); !reason(err, "rejected") {
			t.Fatalf("unsupported %+v: %v", item, err)
		}
	}

	// The second create's version was never recorded: undo closes it.
	f.mu.Lock()
	f.canDelete, f.mutations = true, nil
	f.mu.Unlock()
	undo := func(version string) (model.Item, error) {
		return s.Apply(ctx, model.Mutation{Ref: created.Ref, Op: model.Delete, ExpectedVersion: version})
	}
	s.created = map[string]string{}
	kept, err := undo(created.Version)
	if err != nil || kept.Version == "" || kept.Category != model.Canceled || f.mutations != nil {
		t.Fatalf("undo of an unrecorded create: %+v %v %v", kept, err, f.mutations)
	}
	f.mu.Lock()
	f.state, f.stateReason = "OPEN", "COMPLETED"
	f.mu.Unlock()
	s.created = map[string]string{"3": created.Version}
	f.canDelete = false
	if kept, err = undo(created.Version); err != nil || kept.Category != model.Canceled || f.mutations != nil {
		t.Fatalf("undo without delete permission: %+v %v %v", kept, err, f.mutations)
	}
	f.mu.Lock()
	f.state, f.stateReason, f.canDelete = "OPEN", "COMPLETED", true
	f.mu.Unlock()
	s.created = map[string]string{"3": created.Version}
	deleted, err := undo(created.Version)
	if err != nil || deleted.Version != "" || deleted.Ref != created.Ref || !slices.Equal(f.mutations, []string{"deleteIssue"}) || f.mutationVars[len(f.mutationVars)-1]["id"] != "I_3" {
		t.Fatalf("undo delete: %+v %v %v", deleted, err, f.mutations)
	}
}

// Display names must not replace immutable option IDs in queries or inverses.
func TestProjectStatusQueryAndInverse(t *testing.T) {
	backend, f := newFixture(t)
	s := remote.New(backend, cache.New(t.TempDir(), "test", "gh", "owner/repo"), backend.o.Secrets)
	ctx := context.Background()
	before, err := s.Read(ctx, "1")
	if err != nil {
		t.Fatal(err)
	}
	q, err := query.Parse("status:todo", query.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if before.Status != "todo" || before.Fields["projectStatus"] != "Todo" || !q.Match(before, query.Snapshot{}, nil) {
		t.Fatalf("project status ID/name: %+v", before)
	}
	m := model.Mutation{Ref: before.Ref, ExpectedVersion: before.Version, Op: model.Set, Field: "status", Value: "active"}
	prepared, err := s.Prepare(ctx, m)
	if err != nil || prepared.Inverse.Value != "todo" {
		t.Fatalf("inverse: %+v %v", prepared, err)
	}
	after, err := s.Apply(ctx, m)
	if err != nil || after.Status != "active" || after.Fields["projectStatus"] != "In Progress" {
		t.Fatalf("status write: %+v %v", after, err)
	}
	inverse := prepared.Inverse
	inverse.ExpectedVersion = after.Version
	restored, err := s.Apply(ctx, inverse)
	if err != nil || restored.Status != "todo" || restored.Fields["projectStatus"] != "Todo" {
		t.Fatalf("restore: %+v %v", restored, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.option != "todo" || f.writes != 2 {
		t.Fatalf("inverse did not restore option ID: option=%s writes=%d", f.option, f.writes)
	}
}

// Iteration states are classified once, when the catalog is fetched from
// discovery's configuration lists, never during query evaluation: the fixture
// clock below is read only by classify, and items with/without sprint demand
// must still agree on version for --if-version.
func TestSprintCatalogClassification(t *testing.T) {
	s, f := newFixture(t)
	f.mu.Lock()
	f.iterationFieldID = "PVTIF_sprint"
	f.completedIterations = []map[string]any{{"id": "I_past", "title": "Sprint 0", "startDate": "2025-12-01", "duration": 14}}
	f.iterations = []map[string]any{
		{"id": "I_current", "title": "Sprint 1", "startDate": "2026-01-01", "duration": 14},
		{"id": "I_next", "title": "Sprint 2", "startDate": "2026-01-15", "duration": 14},
	}
	f.itemIterationID = "I_current"
	f.mu.Unlock()
	s.o.Now = func() time.Time { return time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC) }

	ctx := context.Background()
	delta, err := s.Load(ctx, source.Cursor{Sprints: true})
	if err != nil {
		t.Fatal(err)
	}
	if !delta.Cursor.Sprints {
		t.Fatal("cursor should record sprint demand")
	}
	states := map[string]model.SprintState{}
	for _, sp := range delta.Sprints {
		states[sp.Key] = sp.State
	}
	if len(states) != 3 || states["I_past"] != model.SprintClosed || states["I_current"] != model.SprintActive || states["I_next"] != model.SprintFuture {
		t.Fatalf("classification: %+v", states)
	}
	item := itemByID(t, delta.Items, "1")
	if item.Sprint != "I_current" || item.Names["I_current"] != "Sprint 1" {
		t.Fatalf("item sprint: %+v", item)
	}

	without, err := s.Load(ctx, source.Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	withoutItem := itemByID(t, without.Items, "1")
	if withoutItem.Sprint != "" {
		t.Fatal("sprint leaked without demand")
	}
	if withoutItem.Version != item.Version {
		t.Fatal("sprint demand changed item version; reads must agree for --if-version")
	}
}

func itemByID(t *testing.T, items []model.Item, id string) model.Item {
	t.Helper()
	for _, item := range items {
		if item.Ref.ID == id {
			return item
		}
	}
	t.Fatalf("no item with id %q in %+v", id, items)
	return model.Item{}
}

// A break between iterations - none covering the clock - leaves every entry
// future rather than inventing a past state: GitHub's own iterations list
// holds only current and upcoming entries, never elapsed ones.
func TestSprintCatalogBreakLeavesIterationsFuture(t *testing.T) {
	s, f := newFixture(t)
	f.mu.Lock()
	f.iterationFieldID = "PVTIF_sprint"
	f.iterations = []map[string]any{
		{"id": "I_a", "title": "Sprint A", "startDate": "2026-01-01", "duration": 10},
		{"id": "I_b", "title": "Sprint B", "startDate": "2026-01-20", "duration": 10},
	}
	f.mu.Unlock()
	s.o.Now = func() time.Time { return time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC) }

	delta, err := s.Load(context.Background(), source.Cursor{Sprints: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(delta.Sprints) != 2 {
		t.Fatalf("catalog: %+v", delta.Sprints)
	}
	for _, sp := range delta.Sprints {
		if sp.State != model.SprintFuture {
			t.Fatalf("expected future during a break, got %s=%s", sp.Key, sp.State)
		}
	}
}

// A project with no iteration field at all is not sprint-capable: Load must
// succeed with an empty catalog, not error.
func TestSprintCatalogAbsentIterationField(t *testing.T) {
	s, _ := newFixture(t)
	delta, err := s.Load(context.Background(), source.Cursor{Sprints: true})
	if err != nil {
		t.Fatal(err)
	}
	if delta.Sprints != nil || itemByID(t, delta.Items, "1").Sprint != "" {
		t.Fatalf("expected no catalog: %+v", delta)
	}
}

// A sprint-free load must make no iteration-shaped request.
func TestSprintDemandGating(t *testing.T) {
	s, f := newFixture(t)
	f.mu.Lock()
	f.iterationFieldID = "PVTIF_sprint"
	f.iterations = []map[string]any{{"id": "I_current", "title": "Sprint 1", "startDate": "2026-01-01", "duration": 14}}
	f.mu.Unlock()
	s.o.Now = func() time.Time { return time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC) }

	delta, err := s.Load(context.Background(), source.Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.Contains(f.lastFieldsQuery, "ProjectV2IterationField") {
		t.Fatal("iteration field requested without sprint demand")
	}
	if delta.Sprints != nil || itemByID(t, delta.Items, "1").Sprint != "" {
		t.Fatalf("sprints leaked without demand: %+v", delta)
	}
}

// Several Projects v2 iteration fields with no configured choice is a
// refusal, not a guess.
func TestSprintMultipleIterationFieldsRefused(t *testing.T) {
	s, f := newFixture(t)
	f.mu.Lock()
	f.iterationFieldID = "PVTIF_sprint"
	f.secondIterationFieldID = "PVTIF_sprint2"
	f.iterations = []map[string]any{{"id": "I_current", "title": "Sprint 1", "startDate": "2026-01-01", "duration": 14}}
	f.mu.Unlock()
	if _, err := s.Load(context.Background(), source.Cursor{Sprints: true}); !reason(err, "rejected") {
		t.Fatalf("expected refusal for ambiguous iteration field: %v", err)
	}
}

// A configured iterationFieldId selects among several candidates instead of
// guessing.
func TestSprintConfiguredIterationField(t *testing.T) {
	s, f := newFixture(t)
	s.o.Project.IterationFieldID = "PVTIF_sprint2"
	f.mu.Lock()
	f.iterationFieldID = "PVTIF_sprint"
	f.secondIterationFieldID = "PVTIF_sprint2"
	f.iterations = []map[string]any{{"id": "I_wrong", "title": "Wrong", "startDate": "2026-01-01", "duration": 14}}
	f.mu.Unlock()

	delta, err := s.Load(context.Background(), source.Cursor{Sprints: true})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lastSprintFieldName != "Sprint2" {
		t.Fatalf("expected the configured field's name, got %q", f.lastSprintFieldName)
	}
	if len(delta.Sprints) != 0 {
		t.Fatalf("expected the configured (second, empty) field's catalog, not the other field's: %+v", delta.Sprints)
	}
}

// verdictAlias matches one pull request of an aliased verdict query.
var verdictAlias = regexp.MustCompile(`\bn(\d+):pullRequest\(number:\d+\)`)

func reason(err error, want string) bool {
	var e *source.Error
	return errors.As(err, &e) && e.Reason == want
}
func FuzzProviderJSON(f *testing.F) {
	f.Add([]byte(`{"data":{"repository":{"issue":{"id":"I_1","number":1}}}}`))
	f.Add([]byte(`{"errors":[{"message":"forbidden"}]}`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		var data struct {
			Repository *struct{ Issue *issue }
			Node       *struct{ Items struct{ Nodes []projectItem } }
		}
		_ = decode(raw, &data)
	})
}

// A failed Actions job's log excerpt must come from signed storage without
// the account's credential, redacted and stripped, stopping at the error; a
// completed run is kept without secrets, a running one is read again, and a
// huge log is refused rather than read whole.
func TestForgeCheck(t *testing.T) {
	s, f := newFixture(t)
	ctx := context.Background()
	cache := filepath.Join(t.TempDir(), "forge.pulls.json")
	forge := &Forge{s: s, cache: cache, reviews: changes.NewReviews(cache, s.o.Repo), checks: changes.NewChecks(cache, s.o.Repo)}
	nodes := func(v ...any) map[string]any { return map[string]any{"nodes": v} }
	f.check = map[string]any{
		"status": "COMPLETED", "conclusion": "FAILURE", "title": "lint failed", "summary": "1 error",
		"checkSuite": map[string]any{"app": map[string]any{"slug": "github-actions"}, "workflowRun": map[string]any{"databaseId": 99}},
		"steps":      nodes(map[string]any{"number": 3, "name": "Run lint", "status": "COMPLETED", "conclusion": "FAILURE"}),
		"annotations": nodes(map[string]any{"path": "a.go", "location": map[string]any{"start": map[string]any{"line": 3}}, "annotationLevel": "FAILURE",
			"message": "unused x fake-secret", "blobUrl": "https://github.com/owner/repo/blob/aaa/a.go"}),
	}
	// The long line is cut as read mid-secret; stripping its escapes leaves
	// the fragment inside the kept 2 KiB.
	long := strings.Repeat("\x1b[0m", 100) + strings.Repeat("y", 1707)
	f.log = "2026-01-01T00:00:00Z setup\n2026-01-01T00:00:01Z token fake-secret \x1b[31mred\x1b[0m\n" + long + "fake-secret\n2026-01-01T00:00:02Z ##[error]exit 1\nafter\n"
	check := changes.Check{ID: "CR_11", Run: 11, URL: "https://github.com/owner/repo/actions/runs/99/job/11"}
	d, err := forge.Check(ctx, check, false)
	if err != nil {
		t.Fatal(err)
	}
	if d.Log != "setup\ntoken [REDACTED] red\n"+strings.Repeat("y", 1707)+"…\n##[error]exit 1" || d.LogUnavailable != "" || d.Workflow != 99 || len(f.blobAuth) != 1 || f.blobAuth[0] != "" {
		t.Fatalf("log %q (%q), workflow %d, blob auth %q", d.Log, d.LogUnavailable, d.Workflow, f.blobAuth)
	}
	if len(d.Steps) != 1 || d.Steps[0].Status != "failed" || d.Steps[0].URL != check.URL+"#step:3:1" ||
		len(d.Annotations) != 1 || d.Annotations[0].URL != "https://github.com/owner/repo/blob/aaa/a.go#L3" || strings.Contains(d.Annotations[0].Message, "fake-secret") {
		t.Fatalf("steps %+v annotations %+v", d.Steps, d.Annotations)
	}
	reads := f.checkReads
	if again, err := forge.Check(ctx, check, false); err != nil || f.checkReads != reads || again.Log != d.Log {
		t.Fatalf("completed run not reused: %v %d", err, f.checkReads)
	}
	if data, err := os.ReadFile(strings.TrimSuffix(cache, ".pulls.json") + ".checks.json"); err != nil || strings.Contains(string(data), "fake-secret") {
		t.Fatalf("kept checks: %v", err)
	}
	f.hugeLog = true
	if d, err = forge.Check(ctx, check, true); err != nil || d.Log != "" || !strings.Contains(d.LogUnavailable, "over 32 MiB") {
		t.Fatalf("huge log: %v %q", err, d.LogUnavailable)
	}
	f.check["status"], f.check["conclusion"] = "IN_PROGRESS", nil
	running := changes.Check{ID: "CR_12", Run: 12}
	for range 2 {
		if d, err = forge.Check(ctx, running, false); err != nil || !strings.Contains(d.LogUnavailable, "still running") {
			t.Fatalf("running: %v %q", err, d.LogUnavailable)
		}
	}
	if f.checkReads != reads+3 {
		t.Fatalf("running job kept: %d reads", f.checkReads-reads)
	}
}

// Catches GitHub closedAt missing from list, incremental, or single-item reads,
// adding extra requests, or changing item versions on upgrade.
func TestFlowClosedAtExcludedFromVersion(t *testing.T) {
	s, f := newFixture(t)
	ctx := context.Background()
	f.state = "CLOSED"
	f.stateReason = "COMPLETED"
	f.issueCount = 1

	plain, err := s.Load(ctx, source.Cursor{})
	if err != nil || len(plain.Items) != 1 {
		t.Fatalf("plain load: %+v %v", plain, err)
	}
	baseVersion := plain.Items[0].Version
	baseRequests := f.requests

	closedAt := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	f.closedAt = map[int]time.Time{1: closedAt}
	f.requests = 0

	// Full list load carries closedAt with no added request and same version.
	full, err := s.Load(ctx, source.Cursor{})
	if err != nil || len(full.Items) != 1 {
		t.Fatalf("full load: %+v %v", full, err)
	}
	if f.requests > baseRequests {
		t.Fatalf("full load requests = %d, want <= %d (no added request)", f.requests, baseRequests)
	}
	got := full.Items[0]
	if !got.Closed.Equal(closedAt) || !got.Started.IsZero() {
		t.Fatalf("full load times: started=%v closed=%v, want zero and %v", got.Started, got.Closed, closedAt)
	}
	if got.Version != baseVersion {
		t.Fatalf("version changed when closedAt added: got %s want %s", got.Version, baseVersion)
	}

	// Single-item read carries closedAt and same version.
	item, err := s.Read(ctx, "1")
	if err != nil || !item.Closed.Equal(closedAt) || item.Version != baseVersion {
		t.Fatalf("single read: closed=%v version=%s err=%v", item.Closed, item.Version, err)
	}

	// Incremental change-window load carries updated closedAt.
	reclosedAt := time.Now().UTC().Truncate(time.Second)
	f.closedAt[1] = reclosedAt
	f.updated = map[int]time.Time{1: reclosedAt.Add(time.Minute)}
	inc, err := s.Load(ctx, full.Cursor)
	if err != nil || len(inc.Items) != 1 || !inc.Items[0].Closed.Equal(reclosedAt) {
		t.Fatalf("incremental load: %+v %v", inc, err)
	}
}
