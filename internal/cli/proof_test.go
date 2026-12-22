package cli_test

import (
	"bufio"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/testkit"
)

type proofEnvelope struct {
	OK    bool               `json:"ok"`
	Data  engine.ProofResult `json:"data"`
	Error *struct {
		Reason  string         `json:"reason"`
		Message string         `json:"message"`
		Details map[string]any `json:"details"`
	} `json:"error"`
}

// Catches regressions in bl proof Markdown rendering (linked change head/tour,
// ran/claimed summary, criteria+DoD order, independent mark, GFM-safe code
// spans and pipe/backtick table escaping, read-only item version), bl proof
// --json, and bl show --json proof state.
func TestProofMarkdownAndJSON(t *testing.T) {
	testkit.Isolate(t)
	root, gitRun, _ := initEvidenceRepo(t)

	// Create a linked feature branch for BL-012.
	gitRun("checkout", "-q", "-b", "bl-012-proof-test")
	put(t, filepath.Join(root, "app.txt"), "v2\n")
	gitRun("add", "app.txt")
	gitRun("commit", "-q", "-m", "feat: step 1")
	earlierHead := gitRun("rev-parse", "HEAD")[:12]

	// Move item into active status under implementing session.
	code, out, stderr := run("-C", root, "--session", "impl-sess-42", "start", "12", "--json")
	if code != 0 {
		t.Fatalf("start 12 exit=%d stderr=%q out=%s", code, stderr, out)
	}

	// Add criteria with pipes and backticks, plus a DoD entry.
	code, out, stderr = run("-C", root, "--session", "impl-sess-42", "ac", "12", "add", "Handles pipes | and `backticks` in entry")
	if code != 0 {
		t.Fatalf("ac add 3 exit=%d stderr=%q out=%s", code, stderr, out)
	}
	code, out, stderr = run("-C", root, "--session", "impl-sess-42", "ac", "12", "add", "Human: approve release")
	if code != 0 {
		t.Fatalf("ac add 4 exit=%d stderr=%q out=%s", code, stderr, out)
	}
	code, out, stderr = run("-C", root, "--session", "impl-sess-42", "ac", "12", "add", "--dod", "DoD: CI passes")
	if code != 0 {
		t.Fatalf("ac add dod exit=%d stderr=%q out=%s", code, stderr, out)
	}

	// Record stale evidence on criterion 1 at earlierHead under impl session.
	code, out, stderr = run("-C", root, "--session", "impl-sess-42", "ac", "12", "check", "1", "--", "sh", "-c", "true")
	if code != 0 {
		t.Fatalf("ac check 1 exit=%d stderr=%q out=%s", code, stderr, out)
	}

	// Advance code on branch so criterion 1's evidence becomes stale.
	put(t, filepath.Join(root, "app.txt"), "v3\n")
	gitRun("add", "app.txt")
	gitRun("commit", "-q", "-m", "feat: step 2")
	currentHead := gitRun("rev-parse", "HEAD")[:12]
	fullHead := gitRun("rev-parse", "HEAD")

	// Store a CodeTour at currentHead so bl proof displays "tour current".
	tourPath := filepath.Join(root, "bl-012.tour")
	tourJSON := `{"ref":"` + fullHead + `","steps":[{"file":"app.txt","line":1,"description":"Updated app.txt"}]}`
	put(t, tourPath, tourJSON)
	code, out, stderr = run("-C", root, "tour", "12", tourPath)
	if code != 0 {
		t.Fatalf("tour 12 exit=%d stderr=%q out=%s", code, stderr, out)
	}
	_ = os.Remove(tourPath)

	// Record criterion 3 with pipes & backticks in evidence under a distinct
	// verifier session that never claimed or activated BL-012 -> independent!
	code, out, stderr = run("-C", root, "--session", "verifier-sess-99", "ac", "12", "check", "3", "--evidence", "checked `a|b` and ``c``")
	if code != 0 {
		t.Fatalf("ac check 3 exit=%d stderr=%q out=%s", code, stderr, out)
	}
	// Record DoD 1 with -- COMMAND under verifier session -> ran, independent!
	code, out, stderr = run("-C", root, "--session", "verifier-sess-99", "ac", "12", "check", "1", "--dod", "--", "sh", "-c", "echo a|cat >/dev/null")
	if code != 0 {
		t.Fatalf("ac check dod 1 exit=%d stderr=%q out=%s", code, stderr, out)
	}

	// Snapshot item version before bl proof.
	code, showOut, stderr := run("-C", root, "show", "12", "--json")
	if code != 0 {
		t.Fatalf("show 12 exit=%d stderr=%q out=%s", code, stderr, showOut)
	}
	var beforeShow showProofEnvelope
	if err := json.Unmarshal([]byte(showOut), &beforeShow); err != nil {
		t.Fatalf("parse show: %v\n%s", err, showOut)
	}
	// Verify bl show --json reports derived proof state.
	if beforeShow.Data.Criteria[0].Proof == nil || beforeShow.Data.Criteria[0].Proof.State != "stale" {
		t.Fatalf("show criterion 1 state: got %+v, want stale", beforeShow.Data.Criteria[0].Proof)
	}
	if beforeShow.Data.Criteria[1].Proof == nil || beforeShow.Data.Criteria[1].Proof.State != "unknown" || beforeShow.Data.Criteria[1].Proof.Reason != "no-commit" {
		t.Fatalf("show criterion 2 state: got %+v, want unknown/no-commit", beforeShow.Data.Criteria[1].Proof)
	}
	if beforeShow.Data.Criteria[2].Proof == nil || beforeShow.Data.Criteria[2].Proof.State != "current" {
		t.Fatalf("show criterion 3 state: got %+v, want current", beforeShow.Data.Criteria[2].Proof)
	}

	// Run bl proof 12 (Markdown).
	code, mdOut, stderr := run("-C", root, "proof", "12")
	if code != 0 {
		t.Fatalf("proof 12 exit=%d stderr=%q out=%s", code, stderr, mdOut)
	}
	for _, want := range []string{
		"**Proof** BL-012",
		"`bl-012-proof-test` at `" + currentHead + "`",
		"tour current",
		"2 ran · 2 claimed · 1 stale · 1 unknown",
		"| ran, stale |",
		"at `" + earlierHead + "`",
		"| claimed, unknown | Second   Context stays here. | `old proof` (no-commit) |",
		"| claimed, independent |",
		`Handles pipes \| and ` + "`backticks`" + ` in entry`,
		"``` checked `a\\|b` and ``c`` ```",
		"| unchecked | Human: approve release |",
		"| ran, independent | DoD: CI passes |",
	} {
		if !strings.Contains(mdOut, want) {
			t.Errorf("bl proof Markdown missing %q:\n%s", want, mdOut)
		}
	}
	// Never leak session IDs or hostnames.
	for _, secret := range []string{"impl-sess-42", "verifier-sess-99"} {
		if strings.Contains(mdOut, secret) {
			t.Errorf("bl proof Markdown leaked session %q:\n%s", secret, mdOut)
		}
	}

	// Run bl proof 12 --json.
	code, jsonOut, stderr := run("-C", root, "proof", "12", "--json")
	if code != 0 {
		t.Fatalf("proof 12 --json exit=%d stderr=%q out=%s", code, stderr, jsonOut)
	}
	var env proofEnvelope
	if err := json.Unmarshal([]byte(jsonOut), &env); err != nil {
		t.Fatalf("parse proof json: %v\n%s", err, jsonOut)
	}
	if !env.OK {
		t.Fatalf("proof json not ok: %s", jsonOut)
	}
	if env.Data.Item.ID != "BL-012" || env.Data.Item.Version != beforeShow.Data.Item.Version {
		t.Fatalf("proof item mismatch or version changed: got %+v, want version %q", env.Data.Item, beforeShow.Data.Item.Version)
	}
	if len(env.Data.Changes) != 1 || env.Data.Changes[0].Head != fullHead || env.Data.Changes[0].Tour == nil || env.Data.Changes[0].Tour.Stale {
		t.Fatalf("proof changes: %+v", env.Data.Changes)
	}
	if len(env.Data.Entries) != 5 {
		t.Fatalf("expected 5 entries (4 criteria + 1 dod), got %d", len(env.Data.Entries))
	}
	if env.Data.Entries[0].List != "criteria" || env.Data.Entries[0].Proof.State != "stale" || env.Data.Entries[0].Proof.Independent {
		t.Fatalf("entry 0: %+v", env.Data.Entries[0])
	}
	if env.Data.Entries[1].List != "criteria" || env.Data.Entries[1].Proof.State != "unknown" || env.Data.Entries[1].Proof.Reason != "no-commit" {
		t.Fatalf("entry 1: %+v", env.Data.Entries[1])
	}
	if env.Data.Entries[2].List != "criteria" || env.Data.Entries[2].Proof.State != "current" || !env.Data.Entries[2].Proof.Independent {
		t.Fatalf("entry 2: %+v", env.Data.Entries[2])
	}
	if env.Data.Entries[3].List != "criteria" || !env.Data.Entries[3].Human || env.Data.Entries[3].Checked {
		t.Fatalf("entry 3: %+v", env.Data.Entries[3])
	}
	if env.Data.Entries[4].List != "dod" || env.Data.Entries[4].Index != 1 || !env.Data.Entries[4].Proof.Independent {
		t.Fatalf("entry 4: %+v", env.Data.Entries[4])
	}
	if env.Data.Summary != (engine.ProofSummary{Ran: 2, Claimed: 2, Current: 2, Stale: 1, Unknown: 1, Unchecked: 1}) {
		t.Fatalf("summary: got %+v", env.Data.Summary)
	}
	if len(env.Data.Runs) != 0 {
		t.Fatalf("expected 0 runs, got %+v", env.Data.Runs)
	}
	for _, secret := range []string{"impl-sess-42", "verifier-sess-99"} {
		if strings.Contains(jsonOut, secret) {
			t.Errorf("bl proof JSON leaked session %q:\n%s", secret, jsonOut)
		}
	}

	// Verify item version is still unchanged after both proof calls.
	code, afterOut, stderr := run("-C", root, "show", "12", "--json")
	if code != 0 {
		t.Fatalf("show 12 after proof exit=%d stderr=%q out=%s", code, stderr, afterOut)
	}
	var afterShow showProofEnvelope
	if err := json.Unmarshal([]byte(afterOut), &afterShow); err != nil {
		t.Fatal(err)
	}
	if afterShow.Data.Item.Version != beforeShow.Data.Item.Version {
		t.Fatalf("bl proof mutated item version: %q -> %q", beforeShow.Data.Item.Version, afterShow.Data.Item.Version)
	}
}

// Catches bl proof ID -- COMMAND mutating the item, omitting the item-level
// run row, or printing to stdout / exiting with a non-5 code when COMMAND fails.
func TestProofRunCommand(t *testing.T) {
	testkit.Isolate(t)
	root, _, head := initEvidenceRepo(t)

	itemPath := filepath.Join(root, "items", "BL-012.md")
	beforeBytes, err := os.ReadFile(itemPath)
	if err != nil {
		t.Fatal(err)
	}

	// Passing command adds one item-level run row and stores nothing.
	code, jsonOut, stderr := run("-C", root, "proof", "12", "--json", "--", "sh", "-c", "echo ok")
	if code != 0 {
		t.Fatalf("proof -- passing exit=%d stderr=%q out=%s", code, stderr, jsonOut)
	}
	var env proofEnvelope
	if err := json.Unmarshal([]byte(jsonOut), &env); err != nil {
		t.Fatalf("parse proof json: %v\n%s", err, jsonOut)
	}
	if len(env.Data.Runs) != 1 || env.Data.Runs[0].Command != "sh -c 'echo ok'" || env.Data.Runs[0].Commit != head {
		t.Fatalf("unexpected runs: %+v", env.Data.Runs)
	}
	afterBytes, err := os.ReadFile(itemPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterBytes) != string(beforeBytes) {
		t.Fatalf("bl proof -- COMMAND modified item file")
	}

	// Failing command in text mode prints NOTHING to stdout and exits 5 (rejected).
	code, out, stderr := run("-C", root, "proof", "12", "--", "sh", "-c", "echo loud; exit 7")
	if code != 5 {
		t.Fatalf("failing command exit=%d, want 5 (stderr=%q out=%q)", code, stderr, out)
	}
	if out != "" {
		t.Fatalf("failing command must print nothing to stdout, got %q", out)
	}

	// Failing command in JSON mode exits 5 with reason=rejected.
	code, out, stderr = run("-C", root, "proof", "12", "--json", "--", "sh", "-c", "exit 3")
	if code != 5 {
		t.Fatalf("failing command --json exit=%d, want 5 (stderr=%q out=%q)", code, stderr, out)
	}
	var errEnv proofEnvelope
	if err := json.Unmarshal([]byte(out), &errEnv); err != nil {
		t.Fatalf("parse error json: %v\n%s", err, out)
	}
	if errEnv.OK || errEnv.Error == nil || errEnv.Error.Reason != "rejected" {
		t.Fatalf("expected rejected error envelope, got %s", out)
	}
}

// Helper subprocess acting as a fake external provider without criteria.
func TestProofFakeProviderProcess(t *testing.T) {
	if len(os.Args) < 2 || os.Args[len(os.Args)-1] != "proof-fake-provider" {
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var req struct {
			ID     string `json:"id"`
			Method string `json:"method"`
		}
		if json.Unmarshal(scanner.Bytes(), &req) != nil {
			os.Exit(1)
		}
		item := map[string]any{
			"ref":      map[string]any{"source": "ext", "id": "EXT-1"},
			"title":    "External issue without criteria",
			"status":   "open",
			"category": "active",
			"priority": "medium",
			"version":  "v1",
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{
				"protocolVersion": 1,
				"manifest": map[string]any{
					"id":           "fake-ext",
					"version":      "1.0.0",
					"capabilities": []string{"list", "read"},
				},
			}
		case "capabilities":
			result = map[string]any{"capabilities": []string{"list", "read"}}
		case "list":
			result = map[string]any{"items": []any{item}, "nextCursor": "", "coverage": "complete"}
		case "read":
			result = map[string]any{"item": item}
		default:
			result = map[string]any{}
		}
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  result,
		})
	}
	os.Exit(0)
}

// Catches bl proof rendering an empty entry table on a source without criteria,
// or failing to render the linked change and -- COMMAND run.
func TestProofNoCriteriaSource(t *testing.T) {
	testkit.Isolate(t)
	root := t.TempDir()
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)

	cfgYAML := "version: 1\nsources:\n  - id: ext\n    type: external\n    run:\n      - " + os.Args[0] + "\n      - -test.run=^TestProofFakeProviderProcess$\n      - --\n      - proof-fake-provider\n"
	put(t, filepath.Join(root, "backlog.yaml"), cfgYAML)
	put(t, filepath.Join(root, "code.txt"), "hello\n")

	// Initialize Git repo with a linked branch ext-1-fix.
	runGitCmd := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgSign=false"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGitCmd("init", "-q", "--initial-branch=main")
	runGitCmd("add", ".")
	runGitCmd("commit", "-q", "-m", "initial")
	runGitCmd("checkout", "-q", "-b", "ext-1-fix")
	put(t, filepath.Join(root, "code.txt"), "fixed\n")
	runGitCmd("add", "code.txt")
	runGitCmd("commit", "-q", "-m", "fix ext-1")
	head := runGitCmd("rev-parse", "HEAD")[:12]

	// Trust the repository's external adapter.
	code, out, stderr := run("-C", root, "trust")
	if code != 0 {
		t.Fatalf("trust exit=%d stderr=%q out=%s", code, stderr, out)
	}

	// Run bl proof EXT-1 -- sh -c true (Markdown).
	code, mdOut, stderr := run("-C", root, "proof", "EXT-1", "--", "sh", "-c", "true")
	if code != 0 {
		t.Fatalf("proof EXT-1 exit=%d stderr=%q out=%s", code, stderr, mdOut)
	}
	if !strings.Contains(mdOut, "**Proof** EXT-1 · `ext-1-fix` at `"+head+"`") {
		t.Errorf("expected linked change header, got:\n%s", mdOut)
	}
	if !strings.Contains(mdOut, "ran `sh -c true` at `"+head+"`") {
		t.Errorf("expected item-level run line, got:\n%s", mdOut)
	}
	if strings.Contains(mdOut, "| | Entry | Evidence |") {
		t.Errorf("source without criteria must not render entry table:\n%s", mdOut)
	}

	// Run bl proof EXT-1 --json -- sh -c true.
	code, jsonOut, stderr := run("-C", root, "proof", "EXT-1", "--json", "--", "sh", "-c", "true")
	if code != 0 {
		t.Fatalf("proof EXT-1 --json exit=%d stderr=%q out=%s", code, stderr, jsonOut)
	}
	var env proofEnvelope
	if err := json.Unmarshal([]byte(jsonOut), &env); err != nil {
		t.Fatalf("parse proof json: %v\n%s", err, jsonOut)
	}
	if len(env.Data.Changes) != 1 || len(env.Data.Entries) != 0 || len(env.Data.Runs) != 1 {
		t.Fatalf("unexpected no-criteria proof json: %+v", env.Data)
	}
}
