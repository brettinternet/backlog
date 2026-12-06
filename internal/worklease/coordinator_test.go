// These tests run shell-script Worklease fakes.

//go:build unix

package worklease

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/testkit"
)

type step struct {
	Argv     []string       `json:"argv"`
	Response map[string]any `json:"response"`
}

func cliFixture(t *testing.T, steps []step) *Coordinator {
	t.Helper()
	testkit.Isolate(t)
	root := t.TempDir()
	bin := t.TempDir()
	script, err := os.ReadFile("testdata/cli.py")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(bin, "worklease"), script, 0700); err != nil {
		t.Fatal(err)
	}
	plan := filepath.Join(t.TempDir(), "plan.json")
	data, _ := json.Marshal(map[string]any{"root": root, "steps": steps})
	if err = os.WriteFile(plan, data, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BL_FAKE_PLAN", plan)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("WORKLEASE_SESSION_ID", "misleading")
	t.Setenv("WORKLEASE_HANDLE", "foreign-handle")
	t.Setenv("WORKLEASE_RUN_ID", "foreign-run")
	t.Cleanup(func() {
		failure, _ := os.ReadFile(strings.TrimSuffix(plan, ".json") + ".failure")
		index, _ := os.ReadFile(strings.TrimSuffix(plan, ".json") + ".index")
		if len(failure) > 0 || string(index) != fmt.Sprint(len(steps)) {
			t.Errorf("CLI fixture consumed %s/%d; failure %s", index, len(steps), failure)
		}
	})
	return New(project.Config{Settings: project.Settings{Project: project.ProjectConfig{ID: "test"}, Sources: []project.SourceConfig{{ID: "tasks", Type: "native"}}}, Discovery: project.Discovery{ControlRoot: root}})
}

// Startup diagnostics must distinguish process failures from malformed JSON.
func TestListExecutionErrors(t *testing.T) {
	testkit.Isolate(t)
	t.Setenv("PATH", t.TempDir())
	c := New(project.Config{})
	_, err := c.List(context.Background())
	if !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("missing executable error lost: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = c.List(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation error lost: %v", err)
	}
}

func successFixture(fields map[string]any) map[string]any {
	fields["schemaVersion"] = 2
	fields["ok"] = true
	return fields
}
func errorFixture(reason, message string) map[string]any {
	return map[string]any{"schemaVersion": 2, "ok": false, "error": map[string]any{"reason": reason, "message": message, "details": map[string]any{}}}
}
func inspectFixture(state string) map[string]any {
	return successFixture(map[string]any{
		"handlePath": "/private/retained.json", "selectorType": "contextual", "selectorProvenance": "resolved", "selectorSession": "loop", "authorityId": "authority", "selectedAuthorityId": "authority", "authorityMatchesSelection": true,
		"claimId": "claim", "recordedState": state, "resources": []string{"resource"}, "pendingRequestPresent": state == "pending", "pendingKind": "acquire", "pendingOperationId": "original-operation",
	})
}
func command(args ...string) []string {
	return append(append([]string{"--json"}, args...), "--session", "loop")
}

// Pinned handle inspection is offline only. Only status + credential verify can
// promote a ready handle to held. Corrupt/foreign/stale/ambiguous state is not empty.
func TestPinnedSessionInspection(t *testing.T) {
	for _, mode := range []string{"absent", "corrupt", "foreign", "stale", "expired", "uncertain", "pending", "held"} {
		t.Run(mode, func(t *testing.T) {
			inspect := inspectFixture("ready")
			steps := []step{}
			want := "unresolved"
			switch mode {
			case "absent":
				inspect = errorFixture("handle-malformed", "handle is missing")
				want = "absent"
			case "corrupt":
				inspect = errorFixture("handle-malformed", "handle is malformed")
			case "foreign":
				inspect["authorityMatchesSelection"] = false
			case "pending":
				inspect = inspectFixture("pending")
				want = "pending"
			case "held":
				want = "held"
			case "expired":
				want = "absent"
			}
			steps = append(steps, step{command("handle", "inspect"), inspect})
			if mode == "stale" || mode == "expired" || mode == "uncertain" || mode == "held" {
				expires := "2030-01-01T00:00:00Z"
				if mode == "expired" {
					expires = "2020-01-01T00:00:00Z"
				}
				response := successFixture(map[string]any{"claim": map[string]any{"claimId": "claim", "authorityId": "authority", "resources": []string{"resource"}, "sessionId": "loop", "active": mode != "stale" && mode != "expired", "expiresAt": expires}})
				if mode == "uncertain" {
					response = errorFixture("authority-unavailable", "authority unavailable")
				}
				steps = append(steps, step{command("status"), response})
				if mode == "held" {
					steps = append(steps, step{command("verify"), response}, step{[]string{"--json", "runs", "--all"}, successFixture(map[string]any{"runs": []any{}})})
				}
				// Only an expired ready handle is archived; pending and stale state never reach archive.
				if mode == "expired" {
					steps = append(steps, step{[]string{"--json", "runs", "--all"}, successFixture(map[string]any{"runs": []any{}})}, step{command("handle", "archive"), successFixture(map[string]any{"claimId": "claim", "authorityMutation": "none"})})
				}
			}
			c := cliFixture(t, steps)
			state := c.InspectSession(context.Background(), model.CallerContext{Session: "loop"})
			if string(state.State) != want {
				t.Fatalf("got %+v want %s", state, want)
			}
			if want == "pending" && (state.Recovery == nil || state.Claim.ID != "claim") {
				t.Fatalf("pending identity lost: %+v", state)
			}
		})
	}
}

// Recovery passes only an adapter-owned opaque reference. The bare-handle CLI
// form delegates identity, ttl, agent, workKey, wait and deadlines to Worklease.
func TestExactPendingReplay(t *testing.T) {
	steps := []step{{command("handle", "inspect"), inspectFixture("pending")}, {command("handle", "inspect"), inspectFixture("pending")}, {command("acquire", "--handle", "/private/retained.json"), successFixture(map[string]any{"claimId": "claim", "resources": []string{"resource"}, "expiresAt": "2030-01-01T00:00:00Z"})}}
	c := cliFixture(t, steps)
	caller := model.CallerContext{Session: "loop"}
	state := c.InspectSession(context.Background(), caller)
	result := c.ResumeAcquire(context.Background(), caller, state.Recovery)
	if result.Outcome != "acquired" || result.Claim.ID != "claim" {
		t.Fatalf("exact replay failed: %+v", result)
	}
}
func TestChangedPendingRefusesReplay(t *testing.T) {
	changed := inspectFixture("pending")
	changed["pendingOperationId"] = "changed"
	c := cliFixture(t, []step{{command("handle", "inspect"), inspectFixture("pending")}, {command("handle", "inspect"), changed}})
	caller := model.CallerContext{Session: "loop"}
	state := c.InspectSession(context.Background(), caller)
	result := c.ResumeAcquire(context.Background(), caller, state.Recovery)
	if result.Outcome != "uncertain" {
		t.Fatal(result)
	}
}
func TestPinnedRunVerificationAndHeartbeat(t *testing.T) {
	now := time.Unix(100, 0)
	expiry := now.Add(time.Minute).UTC().Format(time.RFC3339)
	claim := map[string]any{"claimId": "claim", "authorityId": "authority", "sessionId": "loop", "resources": []string{"resource"}, "expiresAt": expiry, "state": "held", "active": true}
	steps := []step{{[]string{"--json", "runs", "show", "run", "--lines", "0"}, successFixture(map[string]any{"run": map[string]any{"id": "run", "state": "running", "health": "idle", "claim": claim}})}, {command("status", "--claim-id", "claim"), successFixture(map[string]any{"claim": claim})}, {command("heartbeat"), successFixture(map[string]any{"receipt": map[string]any{"result": map[string]any{"expiresAt": expiry}}})}}
	c := cliFixture(t, steps)
	c.Now = func() time.Time { return now }
	result := c.VerifyRun(context.Background(), model.CallerContext{Session: "loop", Run: "run"}, "resource")
	if result.Outcome != "run-managed" {
		t.Fatal(result)
	}
	result = c.Heartbeat(context.Background(), model.CallerContext{Session: "loop"})
	if result.Outcome != "renewed" || !result.ExpiresAt.Equal(now.Add(time.Minute)) {
		t.Fatal(result)
	}
}

// The pinned lifecycle redaction bug must never become apparent known-free
// overlay state, inferred ownership, or authorization for a fresh acquire.
func TestPinnedRedactedMembershipFailsClosed(t *testing.T) {
	for _, mode := range []string{"inspect", "list", "acquire"} {
		t.Run(mode, func(t *testing.T) {
			response := inspectFixture("ready")
			response["resources"] = []string{"coordination:generic:[REDACTED]"}
			argv := command("handle", "inspect")
			if mode == "list" {
				argv = []string{"--json", "list"}
				response = successFixture(map[string]any{"claims": []any{map[string]any{"claimId": "claim", "resources": []string{"coordination:generic:[REDACTED]"}}}})
			}
			var item = model.Item{Ref: model.Ref{Source: "tasks", ID: "BL-1"}}
			if mode == "acquire" {
				key, _ := Key("generic", "test", "BL-1")
				argv = command("acquire", "--resource", key, "--wait", "0s", "--work-key", "test BL-1")
				response = successFixture(map[string]any{"claimId": "claim", "resources": []string{"coordination:generic:[REDACTED]"}})
			}
			c := cliFixture(t, []step{{argv, response}})
			switch mode {
			case "inspect":
				if state := c.InspectSession(context.Background(), model.CallerContext{Session: "loop"}); state.State != "unresolved" {
					t.Fatal(state)
				}
			case "list":
				if claims, err := c.List(context.Background()); err == nil || len(claims) != 0 {
					t.Fatalf("redaction became free: %+v %v", claims, err)
				}
			case "acquire":
				if r := c.Acquire(context.Background(), model.CallerContext{Session: "loop"}, item); r.Outcome != "uncertain" {
					t.Fatal(r)
				}
			}
		})
	}
}
func FuzzProviderEnvelope(f *testing.F) {
	for _, seed := range []string{`{"schemaVersion":2,"ok":true,"claims":[]}`, `{"schemaVersion":2,"ok":false,"error":{"reason":"already-claimed","details":{"holder":{"claimId":"other"}}}}`, `{"schemaVersion":2,"ok":true,"recordedState":"pending","pendingKind":"acquire"}`, `null`} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		v, err := decodeEnvelope(data)
		if err == nil && v.SchemaVersion != 2 {
			t.Fatal("accepted foreign schema")
		}
	})
}

func TestPinnedRunMismatchRefusesMutation(t *testing.T) {
	for _, mode := range []string{"wrong-resource", "abandoned", "authority-unavailable"} {
		t.Run(mode, func(t *testing.T) {
			claim := map[string]any{"claimId": "claim", "authorityId": "authority", "sessionId": "loop", "resources": []string{"resource"}, "expiresAt": "2030-01-01T00:00:00Z", "state": "held"}
			run := map[string]any{"id": "run", "state": "running", "health": "running", "claim": claim}
			if mode == "wrong-resource" {
				claim["resources"] = []string{"another-item"}
			}
			if mode == "abandoned" {
				run["health"] = "abandoned"
			}
			steps := []step{{[]string{"--json", "runs", "show", "run", "--lines", "0"}, successFixture(map[string]any{"run": run})}}
			if mode == "authority-unavailable" {
				steps = append(steps, step{command("status", "--claim-id", "claim"), errorFixture("authority-unavailable", "cannot verify")})
			}
			c := cliFixture(t, steps)
			result := c.VerifyRun(context.Background(), model.CallerContext{Session: "loop", Run: "run"}, "resource")
			if result.Reason != "run-mismatch" {
				t.Fatalf("unverified run authorized: %+v", result)
			}
		})
	}
}

func TestAcquireLostOrMalformedResponseIsUncertain(t *testing.T) {
	key, _ := Key("generic", "test", "BL-1")
	response := map[string]any{"schemaVersion": 99, "ok": true}
	c := cliFixture(t, []step{{command("acquire", "--resource", key, "--wait", "0s", "--work-key", "test BL-1"), response}})
	result := c.Acquire(context.Background(), model.CallerContext{Session: "loop"}, model.Item{Ref: model.Ref{Source: "tasks", ID: "BL-1"}})
	if result.Outcome != model.ClaimUncertain {
		t.Fatalf("unknown commit became definitive: %+v", result)
	}
}

// The agent kind names the claim's holder, but an agent Worklease would
// refuse falls back to its default instead of failing the acquire.
func TestAcquireNamesAgentKind(t *testing.T) {
	key, _ := Key("generic", "test", "BL-1")
	grant := successFixture(map[string]any{"claimId": "claim", "resources": []string{key}, "expiresAt": "2030-01-01T00:00:00Z"})
	for agent, extra := range map[string][]string{"claude": {"--agent=claude"}, "": nil, "bad\x00agent": nil, "-x": {"--agent=-x"}} {
		t.Run(agent, func(t *testing.T) {
			argv := append([]string{"--json", "acquire", "--resource", key, "--wait", "0s", "--work-key", "test BL-1"}, extra...)
			c := cliFixture(t, []step{{append(argv, "--session", "loop"), grant}})
			if r := c.Acquire(context.Background(), model.CallerContext{Session: "loop", Agent: agent}, model.Item{Ref: model.Ref{Source: "tasks", ID: "BL-1"}}); r.Outcome != "acquired" {
				t.Fatalf("agent %q: %+v", agent, r)
			}
		})
	}
}

func TestSessionAloneCannotMutateSupervisorClaim(t *testing.T) {
	claim := map[string]any{"claimId": "claim", "authorityId": "authority", "resources": []string{"resource"}, "sessionId": "loop", "active": true, "expiresAt": "2030-01-01T00:00:00Z", "state": "held"}
	status := successFixture(map[string]any{"claim": claim})
	// No naming convention or workKey marker: only exact public identities bind it.
	c := cliFixture(t, []step{{command("handle", "inspect"), inspectFixture("ready")}, {command("status"), status}, {command("verify"), status}, {[]string{"--json", "runs", "--all"}, successFixture(map[string]any{"runs": []any{map[string]any{"id": "supervisor", "state": "running", "health": "running", "claim": claim}}})}})
	state := c.InspectSession(context.Background(), model.CallerContext{Session: "loop"})
	if state.State != model.SessionUnresolved || !strings.Contains(state.Message, "explicit run context") {
		t.Fatalf("session downgraded run ownership: %+v", state)
	}
}

// Worklease rejects an acquire whose work key breaks its public-text limits,
// so a long or unprintable project ID must never fail the claim.
func TestWorkKeyStaysPublicText(t *testing.T) {
	long := strings.Repeat("é", 600)
	for _, tc := range []struct{ project, item, want string }{
		{"github.com/brettinternet/backlog", "BL-76", "github.com/brettinternet/backlog BL-76"},
		{"/srv/a\nb\u200f", "#12", "/srv/ab #12"},
		{long, "BL-1", strings.Repeat("é", 509) + " BL-1"},
		{"test", "\x01", "resource"},
	} {
		got := workKey(tc.project, tc.item, "resource")
		if got != tc.want || len(got) > 1024 || !utf8.ValidString(got) {
			t.Errorf("workKey(%q, %q) = %q (%d bytes), want %q", tc.project, tc.item, got, len(got), tc.want)
		}
	}
}

// A released item keeps its sessions in history, the only way back to who
// worked it once the active claim list forgets it.
func TestHistoryKeepsReleasedClaims(t *testing.T) {
	history := successFixture(map[string]any{"epochs": []any{
		map[string]any{"claimId": "current", "sessionId": "loop-b", "agentId": "b", "status": "open", "acquiredAt": "2030-01-02T00:00:00Z", "resources": []string{"coordination:generic:[REDACTED]"}},
		map[string]any{"claimId": "past", "sessionId": "loop-a", "agentId": "a", "status": "complete", "endReason": "released", "acquiredAt": "2030-01-01T00:00:00Z", "endedAt": "2030-01-01T01:00:00Z", "resources": []string{"coordination:generic:[REDACTED]"}},
	}})
	list := successFixture(map[string]any{"claims": []any{map[string]any{"claimId": "current", "resources": []string{"resource"}, "expiresAt": "2030-01-02T00:15:00Z"}}})
	c := cliFixture(t, []step{{[]string{"--json", "history", "--resource", "resource", "--limit", "1000"}, history}, {[]string{"--json", "list"}, list}})
	epochs, err := c.History(context.Background(), "resource")
	if err != nil || len(epochs) != 2 {
		t.Fatalf("history lost: %+v %v", epochs, err)
	}
	past, current := epochs[0], epochs[1]
	if past.Session != "loop-a" || past.Agent != "a" || past.EndReason != "released" || !past.EndedAt.Equal(time.Date(2030, 1, 1, 1, 0, 0, 0, time.UTC)) || !past.ExpiresAt.IsZero() {
		t.Fatalf("released epoch: %+v", past)
	}
	if current.Session != "loop-b" || !current.EndedAt.IsZero() || !current.ExpiresAt.Equal(time.Date(2030, 1, 2, 0, 15, 0, 0, time.UTC)) {
		t.Fatalf("open epoch: %+v", current)
	}
}

// Transfer must derive the destination's authority-scoped contextual handle
// under the control root only after proving the predecessor handle matches the
// same formula; a mismatched layout or changed claim ID must fail closed
// without invoking worklease transfer.
func TestTransferDerivesControlRootSuccessorHandle(t *testing.T) {
	item := model.Item{Ref: model.Ref{Source: "tasks", ID: "BL-12"}}
	root := t.TempDir()
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	cfg := project.Config{
		Settings:  project.Settings{Project: project.ProjectConfig{ID: "github.com/acme/repo"}, Sources: []project.SourceConfig{{ID: "tasks", Type: "native"}}},
		Discovery: project.Discovery{ControlRoot: root},
	}
	key, err := New(cfg).Resource(item)
	if err != nil {
		t.Fatal(err)
	}
	handlesDir := filepath.Join(t.TempDir(), "handles")
	srcHandle := contextualHandlePath(handlesDir, resolvedRoot, "loop", "authority")
	dstHandle := contextualHandlePath(handlesDir, resolvedRoot, "worker", "authority")
	inspectOK := func(claimID, handlePath string) map[string]any {
		return successFixture(map[string]any{
			"claimId": claimID, "authorityId": "authority", "selectedAuthorityId": "authority",
			"authorityMatchesSelection": true, "selectorType": "contextual",
			"selectorProvenance": "resolved", "selectorSession": "loop",
			"recordedState": "ready", "resources": []string{key},
			"handlePath": handlePath, "agentId": "claude",
		})
	}
	transferResp := successFixture(map[string]any{
		"claimId": "next-claim", "authorityId": "authority", "sessionId": "worker",
		"agentId": "pi", "expiresAt": "2030-01-01T00:15:00Z",
	})
	plan := []step{
		{command("handle", "inspect"), inspectOK("claim-1", srcHandle)},
		{[]string{"--json", "transfer", "--successor-handle", dstHandle, "--to-session", "worker", "--to-agent=pi", "--to-work-key", "github.com/acme/repo BL-12", "--session", "loop"}, transferResp},
	}
	c := cliFixtureWithConfig(t, cfg, plan)
	got := c.Transfer(context.Background(), model.CallerContext{Session: "loop"}, item, "claim-1", "worker", "pi")
	if got.Outcome != model.ClaimTransferred || got.Reason != "" || got.Claim == nil || got.Claim.ID != "next-claim" || got.Claim.Session != "worker" || got.Claim.Agent != "pi" || !slices.Equal(got.Claim.Resources, []string{key}) {
		t.Fatalf("transfer result: %+v", got)
	}

	// Incompatible handle path fails closed without calling worklease transfer.
	badPath := filepath.Join(handlesDir, "ctx-unknown-format.json")
	cBad := cliFixtureWithConfig(t, cfg, []step{{command("handle", "inspect"), inspectOK("claim-1", badPath)}})
	if res := cBad.Transfer(context.Background(), model.CallerContext{Session: "loop"}, item, "claim-1", "worker", "pi"); res.Outcome != model.ClaimUnavailable || res.Reason != "unavailable" {
		t.Fatalf("mismatched handle path did not fail closed: %+v", res)
	}

	// Replaced predecessor claim fails closed without calling worklease transfer.
	cChanged := cliFixtureWithConfig(t, cfg, []step{{command("handle", "inspect"), inspectOK("claim-replaced", srcHandle)}})
	if res := cChanged.Transfer(context.Background(), model.CallerContext{Session: "loop"}, item, "claim-1", "worker", "pi"); res.Outcome != model.ClaimUncertain || res.Reason != "unavailable" {
		t.Fatalf("replaced claim did not fail closed: %+v", res)
	}
}

func cliFixtureWithConfig(t *testing.T, cfg project.Config, steps []step) *Coordinator {
	t.Helper()
	dir := t.TempDir()
	planPath := filepath.Join(dir, "plan.json")
	raw, err := json.Marshal(map[string]any{"root": cfg.Discovery.ControlRoot, "steps": steps})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(planPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile("testdata/cli.py")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "worklease")
	if err := os.WriteFile(bin, script, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BL_FAKE_PLAN", planPath)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("WORKLEASE_SESSION_ID", "leaked")
	t.Setenv("WORKLEASE_HANDLE", "leaked")
	t.Setenv("WORKLEASE_RUN_ID", "leaked")
	t.Cleanup(func() {
		if failure, err := os.ReadFile(planPath + ".failure"); err == nil {
			t.Fatalf("fake worklease rejected invocation: %s", failure)
		}
	})
	return New(cfg)
}

func TestCoordinatorWatchClaims(t *testing.T) {
	testkit.Unix(t, "a shell-script Worklease fake")
	c := cliFixture(t, []step{
		{
			Argv: []string{"--json", "watch", "--resource", "r1", "--until", "free", "--timeout", "10s"},
			Response: map[string]any{
				"schemaVersion": 2,
				"ok":            true,
				"operation":     "watch",
				"free":          true,
				"changed":       true,
				"timedOut":      false,
				"resources":     []map[string]any{{"resource": "r1", "state": "free", "expiresAt": "0001-01-01T00:00:00Z"}},
			},
		},
		{
			Argv: []string{"--json", "watch", "--resource", "r1", "--resource", "r2", "--until", "change", "--timeout", "1h0m0s"},
			Response: map[string]any{
				"schemaVersion": 2,
				"ok":            true,
				"operation":     "watch",
				"free":          false,
				"changed":       true,
				"timedOut":      false,
				"resources": []map[string]any{
					{"resource": "r1", "state": "free", "expiresAt": "0001-01-01T00:00:00Z"},
					{"resource": "r2", "state": "claimed", "expiresAt": "2030-01-01T00:00:00Z"},
				},
			},
		},
		{
			Argv:     []string{"--json", "watch", "--resource", "r1", "--until", "free", "--timeout", "5s"},
			Response: map[string]any{"schemaVersion": 2, "ok": false, "error": map[string]any{"reason": "unavailable", "message": "watch unsupported"}},
		},
	})
	if err := c.WatchClaims(context.Background(), []string{"r1"}, 10*time.Second); err != nil {
		t.Fatalf("single watch: %v", err)
	}
	if err := c.WatchClaims(context.Background(), []string{"r1", "r2"}, 2*time.Hour); err != nil {
		t.Fatalf("multi watch: %v", err)
	}
	if err := c.WatchClaims(context.Background(), []string{"r1"}, 5*time.Second); err == nil {
		t.Fatal("expected error on non-ok watch response")
	}
}
