package cli_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/engine"
	blmcp "github.com/brettinternet/backlog/internal/mcp"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/testkit"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func nextFake(t *testing.T, root string) string {
	t.Helper()
	bin := t.TempDir()
	path := filepath.Join(bin, "worklease")
	put(t, path, get(t, "testdata/next-worklease.py"))
	if err := os.Chmod(path, 0700); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(t.TempDir(), "state.json")
	t.Setenv("BL_FAKE_ROOT", root)
	t.Setenv("BL_FAKE_STATE", state)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return state
}
func nextItems(t *testing.T, root string) {
	t.Helper()
	put(t, filepath.Join(root, "items/BL-013.md"), strings.ReplaceAll(get(t, filepath.Join(root, "items/BL-012.md")), "BL-012", "BL-013"))
}
func nextClient(t *testing.T, root string) (context.Context, *sdk.ClientSession) {
	t.Helper()
	paths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := project.Resolve(paths, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	st, ct := sdk.NewInMemoryTransports()
	done := make(chan error, 1)
	go func() { done <- blmcp.New(cfg).Run(ctx, st) }()
	client, err := sdk.NewClient(&sdk.Implementation{Name: "claimed-loop", Version: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close(); cancel(); <-done })
	return ctx, client
}

// A session is a hard authorization boundary: neither transport may consult
// Worklease or inherit an MCP server's ambient caller when it is omitted.
func TestNextClaimRequiresSessionAcrossTransports(t *testing.T) {
	testkit.Unix(t, "a shell-script Worklease fake")
	root := writeFixture(t)
	enableCoordination(t, root)
	state := nextFake(t, root)
	t.Setenv("BL_SESSION", "")
	code, out, _ := writeRun(root, "", "next", "--claim")
	if code != 2 || !strings.Contains(out, `"reason":"session-required"`) {
		t.Fatalf("CLI missing session: %d %s", code, out)
	}
	t.Setenv("BL_SESSION", "ambient-server-session")
	ctx, client := nextClient(t, root)
	result, err := client.CallTool(ctx, &sdk.CallToolParams{Name: "next", Arguments: map[string]any{"claim": true}})
	if err != nil || !result.IsError {
		t.Fatalf("MCP missing session: %+v %v", result, err)
	}
	b, _ := json.Marshal(result.StructuredContent)
	if !strings.Contains(string(b), `"reason":"session-required"`) {
		t.Fatalf("MCP missing reason: %s", b)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("Worklease called without session: %v", err)
	}
	code, out, _ = writeRun(root, "", "next", "--start")
	if code != 2 || !strings.Contains(out, "requires --claim") {
		t.Fatalf("ungated start: %d %s", code, out)
	}
}

// The fake's barrier forces both transports to try the same first item; the
// authority records no second held claim, and asserts todo at every new grant.
func TestNextClaimConcurrentCLIAndMCP(t *testing.T) { testNextClaimConcurrentCLIAndMCP(t, false) }
func TestProviderNextClaimConcurrentCLIAndMCP(t *testing.T) {
	if os.Getenv("BL_PROVIDER_TESTS") != "1" {
		t.Skip("set BL_PROVIDER_TESTS=1 for Worklease 1.10.1")
	}
	testNextClaimConcurrentCLIAndMCP(t, true)
}
func testNextClaimConcurrentCLIAndMCP(t *testing.T, real bool) {
	providerBinary := os.Getenv("BL_PROVIDER_WORKLEASE")
	root := writeFixture(t)
	enableCoordination(t, root)
	nextItems(t, root)
	state := ""
	if real {
		selectProviderBinary(t, providerBinary)
		assertProviderBuild(t)
	} else {
		testkit.Unix(t, "a shell-script Worklease fake")
		state = nextFake(t, root)
		t.Setenv("BL_FAKE_BARRIER", "1")
	}
	ctx, client := nextClient(t, root)
	type cliResult struct {
		code        int
		out, stderr string
	}
	cliDone := make(chan cliResult, 1)
	go func() {
		code, out, stderr := writeRun(root, "", "--session", "cli-loop", "next", "--claim", "--start", "--explain")
		cliDone <- cliResult{code, out, stderr}
	}()
	mcpResult, err := client.CallTool(ctx, &sdk.CallToolParams{Name: "next", Arguments: map[string]any{"claim": true, "start": true, "session": "mcp-loop", "explain": true}})
	cliResultValue := <-cliDone
	if err != nil || mcpResult.IsError || cliResultValue.code != 0 {
		t.Fatalf("concurrent calls: CLI %+v MCP %+v %v", cliResultValue, mcpResult, err)
	}
	var cliDecoded struct {
		Data struct {
			Items []struct{ ID, Status string }
			engine.NextOutcome
			Explanations []engine.NextExplanation
		}
	}
	if err := json.Unmarshal([]byte(cliResultValue.out), &cliDecoded); err != nil {
		t.Fatal(err)
	}
	var mcpDecoded blmcp.NextClaimResult
	b, _ := json.Marshal(mcpResult.StructuredContent)
	if err := json.Unmarshal(b, &mcpDecoded); err != nil {
		t.Fatal(err)
	}
	if len(cliDecoded.Data.Items) != 1 || len(mcpDecoded.Items) != 1 || cliDecoded.Data.Items[0].ID == mcpDecoded.Items[0].ID {
		t.Fatalf("same or missing item: %s %s", cliResultValue.out, b)
	}
	if cliDecoded.Data.Status != "written" || mcpDecoded.Status != "written" || cliDecoded.Data.Claim.Outcome != model.ClaimAcquired || mcpDecoded.Claim.Outcome != model.ClaimAcquired {
		t.Fatalf("separate outcomes: %s %s", cliResultValue.out, b)
	}
	if len(cliDecoded.Data.Explanations) != 2 || len(mcpDecoded.Explanations) == 0 {
		t.Fatalf("explain ignored: %s %s", cliResultValue.out, b)
	}
	if !real {
		var ledger struct {
			Calls []struct {
				Op, Session string
				Argv        []string
			}
			Claims map[string]model.ClaimInfo
		}
		if err := json.Unmarshal([]byte(get(t, state)), &ledger); err != nil {
			t.Fatal(err)
		}
		acquires := 0
		for _, call := range ledger.Calls {
			if call.Op == "acquire" {
				acquires++
			}
		}
		if acquires != 3 || len(ledger.Claims) != 2 {
			t.Fatalf("walk did not skip contention once: %s", get(t, state))
		}
	}
	// Each caller closes its own item. If done returned before release, reuse
	// would fail claim-held or resume the just-closed item.
	code, out, stderr := writeRun(root, "", "--session", "cli-loop", "done", cliDecoded.Data.Items[0].ID)
	if code != 0 || !strings.Contains(out, `"outcome":"released"`) {
		t.Fatalf("done: %d %s %s", code, out, stderr)
	}
	result, err := client.CallTool(ctx, &sdk.CallToolParams{Name: "update", Arguments: map[string]any{"id": mcpDecoded.Items[0].ID, "session": "mcp-loop", "fields": map[string]any{"status": "done"}}})
	if err != nil || result.IsError {
		t.Fatalf("MCP done: %+v %v", result, err)
	}
}

// A lost acquire reply survives process/request restart. Only the bare retained
// handle replay can confirm it; still-unknown replay must not try item two.
func TestNextClaimPendingRestart(t *testing.T) {
	testkit.Unix(t, "a shell-script Worklease fake")
	for _, unknown := range []bool{false, true} {
		t.Run(map[bool]string{false: "confirmed", true: "still-unknown"}[unknown], func(t *testing.T) {
			root := writeFixture(t)
			enableCoordination(t, root)
			nextItems(t, root)
			state := nextFake(t, root)
			t.Setenv("BL_FAKE_PENDING", "1")
			code, out, _ := writeRun(root, "", "next", "--claim")
			if code != 6 || !strings.Contains(out, `"reason":"unknown-outcome"`) || !strings.Contains(out, `"id":"BL-012"`) {
				t.Fatalf("lost acquire: %d %s", code, out)
			}
			if unknown {
				t.Setenv("BL_FAKE_REPLAY_UNKNOWN", "1")
			}
			code, out, _ = writeRun(root, "", "next", "--claim")
			if unknown {
				if code != 6 || !strings.Contains(out, `"resumed":false`) || !strings.Contains(out, `"reason":"unknown-outcome"`) {
					t.Fatalf("uncertain resume: %d %s", code, out)
				}
			} else {
				if code != 0 || !strings.Contains(out, `"resumed":true`) || !strings.Contains(out, `"id":"BL-012"`) {
					t.Fatalf("confirmed resume: %d %s", code, out)
				}
				code, out, _ = writeRun(root, "", "next", "--claim")
				if code != 0 || !strings.Contains(out, `"outcome":"held"`) || !strings.Contains(out, `"resumed":true`) {
					t.Fatalf("held resume: %d %s", code, out)
				}
			}
			var ledger struct {
				Calls []struct {
					Op   string
					Argv []string
				}
			}
			if err := json.Unmarshal([]byte(get(t, state)), &ledger); err != nil {
				t.Fatal(err)
			}
			acquires := 0
			for _, call := range ledger.Calls {
				if call.Op == "acquire" {
					acquires++
				}
			}
			if acquires != 2 {
				t.Fatalf("pending restarted walk: %s", get(t, state))
			}
		})
	}
}

func TestNextClaimDoneThenNextCLI(t *testing.T) {
	testkit.Unix(t, "a shell-script Worklease fake")
	root := writeFixture(t)
	enableCoordination(t, root)
	nextItems(t, root)
	nextFake(t, root)
	for _, operation := range []struct {
		args []string
		want string
	}{
		{[]string{"next", "--claim", "--start"}, `"id":"BL-012"`},
		{[]string{"done", "12"}, `"outcome":"released"`},
		{[]string{"next", "--claim"}, `"id":"BL-013"`},
	} {
		code, out, stderr := writeRun(root, "", operation.args...)
		if code != 0 || !strings.Contains(out, operation.want) {
			t.Fatalf("%v: %d %s %s", operation.args, code, out, stderr)
		}
	}
}

func TestNextWaitCLI(t *testing.T) {
	root := writeFixture(t)
	put(t, filepath.Join(root, "items/BL-13.md"), "---\nid: BL-13\ntitle: Blocked\nstatus: todo\nblocked_by: [BL-012]\ncreated: 2026-10-21T00:00:00Z\nupdated: 2026-10-21T00:00:00Z\n---\n")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"next", "--timeout", "1s"}, "--timeout requires --wait"},
		{[]string{"next", "--poll", "1s"}, "--poll requires --wait"},
		{[]string{"next", "--exit-when-settled"}, "--exit-when-settled requires --wait"},
		{[]string{"next", "--wait", "--timeout", "0s"}, "--timeout must be positive"},
		{[]string{"next", "--wait", "--poll", "-1s"}, "--poll must be positive"},
	} {
		code, out, _ := run(append([]string{"-C", root, "--json"}, tc.args...)...)
		if code != 2 || !strings.Contains(out, tc.want) {
			t.Fatalf("%v: %d %s", tc.args, code, out)
		}
	}

	// Immediate ready item returns waited:false, reason:ready.
	code, out, stderr := run("-C", root, "next", "--wait", "--timeout", "2s", "--json")
	if code != 0 || stderr != "" || !strings.Contains(out, `"waited":false`) || !strings.Contains(out, `"reason":"ready"`) || !strings.Contains(out, `"id":"BL-012"`) {
		t.Fatalf("immediate ready: %d %s %s", code, out, stderr)
	}

	// Make BL-012 doing so BL-13 is blocked; verify timeout then native unblock.
	code, _, stderr = run("-C", root, "set", "12", "status=doing")
	if code != 0 || stderr != "" {
		t.Fatalf("set in-progress: %d %s", code, stderr)
	}
	code, out, stderr = run("-C", root, "next", "--wait", "--timeout", "1500ms", "--poll", "2s", "--json")
	if code != 0 || stderr != "" || !strings.Contains(out, `"waited":true`) || !strings.Contains(out, `"reason":"timeout"`) || !strings.Contains(out, `"items":[]`) {
		t.Fatalf("timeout: %d %s %s", code, out, stderr)
	}

	done := make(chan struct {
		code        int
		out, stderr string
	}, 1)
	go func() {
		c, o, e := run("-C", root, "next", "--wait", "--timeout", "5s", "--poll", "5s", "--json")
		done <- struct {
			code        int
			out, stderr string
		}{c, o, e}
	}()
	time.Sleep(80 * time.Millisecond)
	code, _, stderr = run("-C", root, "done", "12")
	if code != 0 || stderr != "" {
		t.Fatalf("done 12: %d %s", code, stderr)
	}
	select {
	case res := <-done:
		if res.code != 0 || res.stderr != "" || !strings.Contains(res.out, `"waited":true`) || !strings.Contains(res.out, `"reason":"ready"`) || !strings.Contains(res.out, `"id":"BL-13"`) {
			t.Fatalf("native unblock: %d %s %s", res.code, res.out, res.stderr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for CLI native unblock")
	}

	// Assign BL-13 to someone else so it is externally blocked -> --exit-when-settled exits all-blocked.
	code, _, stderr = run("-C", root, "set", "13", "assignees=other")
	if code != 0 || stderr != "" {
		t.Fatalf("set assignees: %d %s", code, stderr)
	}
	code, out, stderr = run("-C", root, "next", "--wait", "--exit-when-settled", "--timeout", "5s", "--json")
	if code != 0 || stderr != "" || !strings.Contains(out, `"waited":false`) || !strings.Contains(out, `"reason":"all-blocked"`) {
		t.Fatalf("settled all-blocked: %d %s %s", code, out, stderr)
	}

	// Mark BL-13 done -> --exit-when-settled exits immediately with reason:empty.
	code, _, stderr = run("-C", root, "done", "13")
	if code != 0 || stderr != "" {
		t.Fatalf("done 13: %d %s", code, stderr)
	}
	code, out, stderr = run("-C", root, "next", "--wait", "--exit-when-settled", "--timeout", "5s", "--json")
	if code != 0 || stderr != "" || !strings.Contains(out, `"waited":false`) || !strings.Contains(out, `"reason":"empty"`) {
		t.Fatalf("settled empty: %d %s %s", code, out, stderr)
	}
}

func TestWorkspaceNextClaimAndCrossProjectResolution(t *testing.T) {
	testkit.Isolate(t)
	testkit.Unix(t, "a Python fake Worklease")
	base := t.TempDir()
	bin := t.TempDir()
	put(t, filepath.Join(bin, "worklease"), `#!/usr/bin/env python3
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
    holder = next((c for c in state["claims"].values() if res in c["resources"]), None)
    if holder:
        resp.update(ok=False, error=dict(reason="already-claimed", message="held", details=dict(holder=holder)))
    else:
        key = argv[argv.index("--work-key") + 1]
        claim = dict(claimId="c-" + session, resources=[res], workKey=key, sessionId=session, agentId="agent", authorityId="a", active=True, expiresAt="2030-01-01T00:00:00Z")
        state["claims"][session] = claim
        resp.update(claim)
elif op == "list":
    resp["claims"] = list(state["claims"].values())
elif op == "release":
    del state["claims"][session]
elif op == "watch":
    sys.exit(0)
state_path.write_text(json.dumps(state))
print(json.dumps(resp))
sys.exit(0 if resp["ok"] else 2)
`)
	if err := os.Chmod(filepath.Join(bin, "worklease"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	upRoot := filepath.Join(base, "upstream")
	appRoot := filepath.Join(base, "app")
	for _, dir := range []string{filepath.Join(upRoot, ".git"), filepath.Join(upRoot, "items"), filepath.Join(appRoot, ".git"), filepath.Join(appRoot, "items")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	put(t, filepath.Join(upRoot, ".git", "config"), "[core]\n bare = false\n")
	put(t, filepath.Join(appRoot, ".git", "config"), "[core]\n bare = false\n")
	put(t, filepath.Join(upRoot, "backlog.yaml"), "version: 1\nproject: {id: github.com/acme/upstream, name: Up}\nsources: [{id: tasks, type: native, path: items, prefix: UP}]\nstatuses: [{key: todo, name: Todo, category: todo}, {key: working, name: Working, category: active}, {key: done, name: Done, category: done}]\nworkflow: {start: working, done: done}\ncoordination: {worklease: {}}\n")
	put(t, filepath.Join(appRoot, "backlog.yaml"), "version: 1\nproject: {id: github.com/acme/app, name: App}\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\nstatuses: [{key: todo, name: Todo, category: todo}, {key: doing, name: Doing, category: active}, {key: done, name: Done, category: done}]\nworkflow: {start: doing, done: done}\ncoordination: {worklease: {}}\n")
	put(t, filepath.Join(upRoot, "items", "UP-1.md"), "---\nid: UP-1\ntitle: Upstream done\nstatus: done\ncreated: 2026-10-22T00:00:00Z\nupdated: 2026-10-22T00:00:00Z\n---\n")
	put(t, filepath.Join(appRoot, "items", "BL-1.md"), "---\nid: BL-1\ntitle: App unblocked\nstatus: todo\nblocked_by: [\"github.com%2Facme%2Fupstream/tasks:UP-1\"]\ncreated: 2026-10-22T00:00:00Z\nupdated: 2026-10-22T00:00:00Z\n---\n")

	paths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0700); err != nil {
		t.Fatal(err)
	}
	put(t, paths.ConfigFile, fmt.Sprintf("workspaces:\n  - name: suite\n    projects: [%q, %q]\n", upRoot, appRoot))

	// Standalone bl check on appRoot must exit 0 with no dangling-ref warning.
	code, out, stderr := run("-C", appRoot, "check", "--json")
	if code != 0 || stderr != "" || !strings.Contains(out, `"findings":[]`) {
		t.Fatalf("standalone bl check with cross-project ref: %d %s %s", code, out, stderr)
	}

	// Workspace next --claim --start from upRoot acquires and starts appRoot's BL-1 in appRoot's context.
	code, out, stderr = run("-C", upRoot, "next", "--workspace", "suite", "--claim", "--start", "--session", "ws-loop", "source:github.com%2Facme%2Fapp/tasks", "--json")
	if code != 0 || stderr != "" {
		t.Fatalf("workspace next --claim --start: %d %s %s", code, out, stderr)
	}
	if !strings.Contains(out, `"id":"BL-1"`) || !strings.Contains(out, `"status":"doing"`) || !strings.Contains(out, `"outcome":"acquired"`) || !strings.Contains(out, `"projects":[`) {
		t.Fatalf("unexpected workspace next --claim --start output: %s", out)
	}
	// Resuming the same session returns the held item without acquiring again.
	code, out, stderr = run("-C", upRoot, "next", "--workspace", "suite", "--claim", "--session", "ws-loop", "--json")
	if code != 0 || stderr != "" || !strings.Contains(out, `"resumed":true`) || !strings.Contains(out, `"id":"BL-1"`) {
		t.Fatalf("workspace next resume: %d %s %s", code, out, stderr)
	}
	// Single-project bl next --claim --start on appRoot with a second item also resolves cross-project blocker.
	put(t, filepath.Join(appRoot, "items", "BL-2.md"), "---\nid: BL-2\ntitle: Second app item\nstatus: todo\nblocked_by: [\"github.com%2Facme%2Fupstream/tasks:UP-1\"]\ncreated: 2026-10-22T00:00:01Z\nupdated: 2026-10-22T00:00:01Z\n---\n")
	code, out, stderr = run("-C", appRoot, "next", "--claim", "--start", "--session", "single-loop", "--json")
	if code != 0 || stderr != "" || !strings.Contains(out, `"id":"BL-2"`) || !strings.Contains(out, `"status":"doing"`) {
		t.Fatalf("single-project next --claim --start with cross-project blocker: %d %s %s", code, out, stderr)
	}
}
