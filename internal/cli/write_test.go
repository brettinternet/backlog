package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/cli"
	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/format"
	"github.com/brettinternet/backlog/internal/hooks"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/testkit"
)

func writeFixture(t *testing.T) string {
	t.Helper()
	testkit.Isolate(t)
	root := t.TempDir()
	for _, dir := range []string{".git", ".config", "items"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	put(t, filepath.Join(root, ".git/config"), "[core]\n bare = false\n")
	put(t, filepath.Join(root, "backlog.yaml"), "version: 1\nsources: [{id: tasks, type: native, path: items, prefix: BL}]\nstatuses: [{key: todo, name: To Do, category: todo}, {key: doing, name: Doing, category: active}, {key: done, name: Done, category: done}]\nworkflow: {start: doing, done: done}\ndefaults: {type: task, dod: [Run checks]}\n")
	input := get(t, "testdata/write-input.md")
	put(t, filepath.Join(root, "items/BL-012.md"), input)
	return root
}
func put(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}
func get(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
func enableCoordination(t *testing.T, root string) {
	t.Helper()
	path := filepath.Join(root, "backlog.yaml")
	put(t, path, get(t, path)+"coordination: {worklease: {}}\n")
	t.Setenv("BL_SESSION", "loop")
}
func writeRun(root, stdin string, args ...string) (int, string, string) {
	var out, stderr bytes.Buffer
	code := cli.Run(context.Background(), append([]string{"bl", "-C", root, "--json"}, args...), cli.BuildInfo{}, strings.NewReader(stdin), &out, &stderr)
	return code, out.String(), stderr.String()
}
func writeOK(t *testing.T, root, stdin string, args ...string) string {
	t.Helper()
	code, out, stderr := writeRun(root, stdin, args...)
	if code != 0 || stderr != "" {
		t.Fatalf("%v: %d %s %s", args, code, out, stderr)
	}
	if !strings.Contains(out, `"version":"`) {
		t.Fatalf("write lacks version: %s", out)
	}
	return out
}

// += and -= split comma lists like =, so related+=A,B adds two IDs rather than
// one invalid reference reported by frontmatter line.
func TestSetCommaListEntries(t *testing.T) {
	root := writeFixture(t)
	path := filepath.Join(root, "items/BL-012.md")
	writeOK(t, root, "", "set", "12", "related+=7,8", "labels+=x,y", "labels-=bug,keep")
	if text := get(t, path); !strings.Contains(text, "labels: [x, y]") || !strings.Contains(text, "related: [BL-7, BL-8]") {
		t.Fatalf("comma entries not applied:\n%s", text)
	}
	writeOK(t, root, "", "set", "12", "related-=7,8")
	if strings.Contains(get(t, path), "related") {
		t.Fatalf("related-= kept entries:\n%s", get(t, path))
	}
	for _, value := range []string{"not an id", ""} {
		code, out, _ := writeRun(root, "", "set", "12", "related+=7,"+value)
		if code != 5 || !strings.Contains(out, `related value \"`+value+`\"`) || strings.Contains(out, "line") {
			t.Fatalf("invalid reference %q: %d %s", value, code, out)
		}
	}
}

// Catches done slipping past tours.mode require without a tour for the
// change's current head, or refused when its tour carries forward with no
// step outdated, a nudge for a change outside tours.stages, and tour
// guidance leaking into workflow or done output with tours off.
func TestToursSetting(t *testing.T) {
	root := writeFixture(t)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	git := func(args ...string) string {
		t.Helper()
		data, err := exec.Command("git", append([]string{"-C", root, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgSign=false"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, data)
		}
		return strings.TrimSpace(string(data))
	}
	git("init", "-q", "--initial-branch=main")
	git("add", ".")
	git("commit", "-q", "-m", "initial")
	git("checkout", "-q", "-b", "BL-012-fix")
	commit := func(first string) string {
		t.Helper()
		put(t, filepath.Join(root, "main.go"), first+"\n// "+git("rev-parse", "HEAD")+"\n")
		git("add", "main.go")
		git("commit", "-q", "-m", "fix")
		return git("rev-parse", "HEAD")
	}
	head := commit("package main")
	git("checkout", "-q", "main")
	configPath := filepath.Join(root, "backlog.yaml")
	base := get(t, configPath)
	configure := func(tours string) {
		t.Helper()
		put(t, configPath, base+tours)
	}
	writeOK(t, root, "", "start", "12")
	workflow := func() string {
		t.Helper()
		var result struct{ Data struct{ Markdown string } }
		_, out, _ := writeRun(root, "", "instructions", "workflow")
		if err := json.Unmarshal([]byte(out), &result); err != nil {
			t.Fatal(err)
		}
		return result.Data.Markdown
	}

	if out := workflow(); strings.Contains(strings.ToLower(out), "tour") {
		t.Fatalf("workflow mentions tours with the setting absent: %s", out)
	}
	if out := writeOK(t, root, "", "done", "12"); strings.Contains(strings.ToLower(out), "tour") {
		t.Fatalf("done mentions tours with the setting absent: %s", out)
	}
	writeOK(t, root, "", "set", "12", "status=doing")

	configure("tours: {mode: require}\n")
	code, out, _ := writeRun(root, "", "done", "12")
	if code == 0 || !strings.Contains(out, "tours are required before done: write a tour of ") || !strings.Contains(out, " at "+head[:7]) || !strings.Contains(out, "bl tour BL-012 FILE") {
		t.Fatalf("done without a tour under require: %d %s", code, out)
	}
	tourFile := filepath.Join(t.TempDir(), "change.tour")
	put(t, tourFile, `{"ref":"`+head+`","steps":[{"file":"main.go","line":1,"description":"The fix.","criterion":1}]}`)
	if code, out, _ := writeRun(root, "", "tour", "12", tourFile); code != 0 {
		t.Fatalf("tour: %d %s", code, out)
	}
	writeOK(t, root, "", "done", "12")
	writeOK(t, root, "", "set", "12", "status=doing")

	// A new head that leaves the step's line alone carries the tour forward.
	git("checkout", "-q", "BL-012-fix")
	commit("package main")
	git("checkout", "-q", "main")
	writeOK(t, root, "", "done", "12")
	writeOK(t, root, "", "set", "12", "status=doing")

	// Editing the step's line outdates it, which suggest asks to replace.
	git("checkout", "-q", "BL-012-fix")
	head = commit("package fix")
	git("checkout", "-q", "main")
	configure("tours: {mode: suggest}\n")
	if out := workflow(); !strings.Contains(out, "Before done, write a tour of each open worktree, branch, or pull request") {
		t.Fatalf("workflow under suggest: %s", out)
	}
	if out := writeOK(t, root, "", "done", "12"); !strings.Contains(out, `"tourRequest":"Tours are suggested: write a tour of `) || !strings.Contains(out, " at "+head[:7]) {
		t.Fatalf("done under suggest: %s", out)
	}
	writeOK(t, root, "", "set", "12", "status=doing")

	configure("tours: {mode: require, stages: [pr]}\n")
	if out := writeOK(t, root, "", "done", "12"); strings.Contains(out, "tour") {
		t.Fatalf("a branch outside stages [pr] was required: %s", out)
	}
}

// Catches evidence.mode off altering workflow/done, suggest omitting
// evidenceRequest or workflow guidance, require letting missing/stale evidence
// reach done or writing on refusal, and Human:/no-change/already-done
// exemptions breaking.
func TestEvidenceGateCLI(t *testing.T) {
	root := writeFixture(t)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	git := func(args ...string) string {
		t.Helper()
		data, err := exec.Command("git", append([]string{"-C", root, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgSign=false"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, data)
		}
		return strings.TrimSpace(string(data))
	}
	git("init", "-q", "--initial-branch=main")
	git("add", ".")
	git("commit", "-q", "-m", "initial")

	configPath := filepath.Join(root, "backlog.yaml")
	base := get(t, configPath)
	configure := func(extra string) {
		t.Helper()
		put(t, configPath, base+extra)
	}
	workflow := func() string {
		t.Helper()
		var result struct{ Data struct{ Markdown string } }
		_, out, _ := writeRun(root, "", "instructions", "workflow")
		if err := json.Unmarshal([]byte(out), &result); err != nil {
			t.Fatal(err)
		}
		return result.Data.Markdown
	}

	// writeFixture creates BL-012 with 2 criteria ("First" unchecked, "Second" checked with unstamped evidence).
	// Uncheck #2 (unchecked entries are not evaluated), add a Human: criterion (#3), and check #1 and #3.
	writeOK(t, root, "", "ac", "12", "uncheck", "2")
	writeOK(t, root, "", "ac", "12", "add", "Human: verify release notes")
	writeOK(t, root, "", "ac", "12", "check", "1")
	writeOK(t, root, "", "ac", "12", "check", "3")
	writeOK(t, root, "", "start", "12")

	// With off (default), workflow is unchanged and done returns no evidenceRequest.
	offWorkflow := workflow()
	if strings.Contains(offWorkflow, "evidenceRequest") || strings.Contains(offWorkflow, "record current evidence after the final commit") {
		t.Fatalf("workflow mentions evidence gate with mode off: %s", offWorkflow)
	}
	if out := writeOK(t, root, "", "done", "12"); strings.Contains(out, "evidenceRequest") {
		t.Fatalf("done mentions evidenceRequest with mode off: %s", out)
	}

	// Exemption: an item already done is never refused under require.
	configure("evidence: {mode: require}\n")
	writeOK(t, root, "", "done", "12")
	writeOK(t, root, "", "set", "12", "status=done")

	// Move back to active to test no-linked-change and Human: exemptions.
	writeOK(t, root, "", "set", "12", "status=doing")

	// No linked change: missing evidence on non-Human checked criterion #1 is refused;
	// Human: criterion #3 is exempt and not named.
	code, out, _ := writeRun(root, "", "done", "12")
	if code == 0 || !strings.Contains(out, `"reason":"rejected"`) || !strings.Contains(out, `criteria #1`) || strings.Contains(out, `criteria #3`) {
		t.Fatalf("done under require without evidence: %d %s", code, out)
	}
	// Verify nothing was written on refusal.
	if show := writeOK(t, root, "", "show", "12"); !strings.Contains(show, `"status":"doing"`) {
		t.Fatalf("refused done mutated status: %s", show)
	}
	// bl set ID status=done is also refused.
	code, out, _ = writeRun(root, "", "set", "12", "status=done")
	if code == 0 || !strings.Contains(out, `"reason":"rejected"`) || !strings.Contains(out, `criteria #1`) {
		t.Fatalf("set status=done under require without evidence: %d %s", code, out)
	}

	// No linked change: unstamped text evidence satisfies the gate; Human: #3 stays exempt.
	// backlog.yaml is uncommitted, so ac writes unstamped evidence.
	writeOK(t, root, "", "ac", "12", "check", "1", "--evidence", "verified offline")
	writeOK(t, root, "", "done", "12")

	// Now create a linked branch for BL-012 so evidence must be current against it.
	writeOK(t, root, "", "set", "12", "status=doing")
	git("checkout", "-q", "-b", "BL-012-evidence")
	put(t, filepath.Join(root, "main.go"), "package main\n// v1\n")
	git("add", "main.go", "backlog.yaml")
	git("commit", "-q", "-m", "v1")

	// Unstamped evidence is unknown (no-commit) against a linked change -> refused under require.
	code, out, _ = writeRun(root, "", "done", "12")
	if code == 0 || !strings.Contains(out, `"reason":"rejected"`) || !strings.Contains(out, `criteria #1`) || !strings.Contains(out, "unknown: no-commit") {
		t.Fatalf("done under require with unstamped evidence on linked change: %d %s", code, out)
	}

	// Record stamped evidence at clean branch HEAD -> current -> done succeeds.
	writeOK(t, root, "", "ac", "12", "check", "1", "--evidence", "verified at v1")
	writeOK(t, root, "", "done", "12")

	// Move branch HEAD forward -> evidence becomes stale -> refused under require, suggested under suggest.
	writeOK(t, root, "", "set", "12", "status=doing")
	put(t, filepath.Join(root, "main.go"), "package main\n// v2\n")
	git("add", "main.go")
	git("commit", "-q", "-m", "v2")

	code, out, _ = writeRun(root, "", "done", "12")
	if code == 0 || !strings.Contains(out, `"reason":"rejected"`) || !strings.Contains(out, `criteria #1`) || !strings.Contains(out, "(stale)") {
		t.Fatalf("done under require with stale evidence: %d %s", code, out)
	}

	// Under suggest, workflow asks for evidence recorded after the final commit,
	// and done succeeds with evidenceRequest naming the stale entry.
	configure("evidence: {mode: suggest}\n")
	suggestWorkflow := workflow()
	if !strings.Contains(suggestWorkflow, "record current evidence after the final commit") || !strings.Contains(suggestWorkflow, "evidenceRequest") {
		t.Fatalf("workflow under suggest: %s", suggestWorkflow)
	}
	if out := writeOK(t, root, "", "done", "12"); !strings.Contains(out, `"evidenceRequest":"Evidence is suggested: record current evidence for criteria #1`) || !strings.Contains(out, "(stale)") {
		t.Fatalf("done under suggest: %s", out)
	}
}

// Auto-commit must stay off by default, require trust for project-enabled Git
// hooks, and commit a multi-item command exactly once through the real CLI.
func TestAutoCommitCLI(t *testing.T) {
	root := writeFixture(t)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	git := func(args ...string) string {
		t.Helper()
		data, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, data)
		}
		return string(data)
	}
	git("init", "--initial-branch=main")
	git("config", "user.name", "Test")
	git("config", "user.email", "test@example.invalid")
	put(t, filepath.Join(root, "items/BL-13.md"), strings.ReplaceAll(get(t, filepath.Join(root, "items/BL-012.md")), "BL-012", "BL-13"))
	git("add", ".")
	git("commit", "-m", "initial")
	head := git("rev-parse", "HEAD")
	writeOK(t, root, "", "set", "12", "title=Default off")
	if git("rev-parse", "HEAD") != head {
		t.Fatal("autoCommit defaulted on")
	}
	git("add", "items/BL-012.md")
	git("commit", "-m", "baseline")
	configPath := filepath.Join(root, "backlog.yaml")
	put(t, configPath, get(t, configPath)+"git: {autoCommit: true}\n")
	git("add", "backlog.yaml")
	git("commit", "-m", "enable")
	head = git("rev-parse", "HEAD")
	code, out, warnings := writeRun(root, "", "set", "12", "title=Untrusted write")
	if code != 0 || !strings.Contains(warnings, "untrusted") || git("rev-parse", "HEAD") != head {
		t.Fatalf("trust gate: %d %s %s", code, out, warnings)
	}
	git("add", "items/BL-012.md")
	git("commit", "-m", "baseline")
	if code, out, warnings := writeRun(root, "", "trust"); code != 0 {
		t.Fatalf("trust: %d %s %s", code, out, warnings)
	}
	count := git("rev-list", "--count", "HEAD")
	writeOK(t, root, "", "set", "12", "13", "priority=high")
	if got := git("show", "--format=", "--name-only", "HEAD"); got != "items/BL-012.md\nitems/BL-13.md\n" {
		t.Fatalf("wrong paths: %s", got)
	}
	if git("rev-list", "--count", "HEAD~1") != count {
		t.Fatal("multi-item command made multiple commits")
	}
	if !strings.HasPrefix(git("log", "-1", "--format=%s"), "docs(backlog): set BL-13 ") {
		t.Fatal("wrong message")
	}
}

func fileVersion(t *testing.T, root string) string {
	t.Helper()
	d, err := format.Parse([]byte(get(t, filepath.Join(root, "items/BL-012.md"))))
	if err != nil {
		t.Fatal(err)
	}
	return d.Version()
}

// These goldens detect incidental rewrites of quoting, unknown fields, comments,
// and unrelated sections at the actual command boundary, not a mocked codec.
func TestWriteGolden(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		stdin  string
		file   string
		editor string
	}{
		{"new", []string{"new", "New item !h #fresh @agent :feature <12 ^99", "--body", "-", "--ac", "New criterion, with a comma", "--ref", "https://github.com/acme/app/pull/45", "--ref", "docs/a,b.md"}, "Body from stdin.\n", "items/BL-13.md", ""},
		{"set", []string{"set", "12", "title=Changed", "priority=high", "label+=new", "label-=bug", "related+=12"}, "", "", ""},
		{"start", []string{"start", "12"}, "", "", ""},
		{"done", []string{"done", "12"}, "", "", ""},
		{"note", []string{"note", "12", "-"}, "Note from stdin.\n", "", ""},
		{"comment", []string{"comment", "12", "-", "--author", "@agent"}, "Comment from stdin.\n", "", ""},
		{"ac-check", []string{"ac", "12", "check", "1", "--evidence", "task test passed"}, "", "", ""},
		{"ac-replace", []string{"ac", "12", "check", "2", "--evidence", "new proof"}, "", "", ""},
		{"ac-uncheck", []string{"ac", "12", "uncheck", "2"}, "", "", ""},
		{"ac-add", []string{"ac", "12", "add", "Third criterion"}, "", "", ""},
		{"ac-rm", []string{"ac", "12", "rm", "1"}, "", "", ""},
		{"edit", []string{"edit", "12"}, "", "", "sed \"s/Original'/Edited'/\" \"$1\" > \"$1.next\"\nmv \"$1.next\" \"$1\"\n"},
		{"edit-section", []string{"edit", "12", "--section", "plan"}, "", "", "printf 'New plan.\\n' > \"$1\"\n"},
		{"edit-criteria", []string{"edit", "12", "--section", "criteria"}, "", "", "printf '\\n- [ ] Added in editor.\\n' >> \"$1\"\n"},
		{"archive", []string{"archive", "12"}, "", "items/archive/BL-012.md", ""},
		{"unarchive", []string{"unarchive", "12"}, "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writeFixture(t)
			if tc.editor != "" {
				testkit.Unix(t, "a shell-script editor")
				path := filepath.Join(root, "editor")
				put(t, path, "#!/bin/sh\nset -eu\n"+tc.editor)
				if err := os.Chmod(path, 0700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("EDITOR", path)
			}
			if tc.name == "unarchive" {
				writeOK(t, root, "", "archive", "12")
			}
			beforeEvents := readEvents(t, root)
			writeOK(t, root, tc.stdin, tc.args...)
			events := readEvents(t, root)[len(beforeEvents):]
			var mutations []hooks.Event
			for _, event := range events {
				if event.Type != "item.readiness" {
					mutations = append(mutations, event)
				}
			}
			if len(mutations) != 1 {
				t.Fatalf("expected one mutation event: %+v", events)
			}
			event := mutations[0]
			if event.Origin != "cli" || event.Depth != 0 || event.Cause != nil {
				t.Fatalf("wrong event context: %+v", event)
			}
			field := map[string]string{"new": "title", "set": "title", "start": "status", "done": "status", "note": "notes", "comment": "comments", "ac-check": "criteria", "ac-replace": "criteria", "ac-uncheck": "criteria", "ac-add": "criteria", "ac-rm": "criteria", "edit": "title", "edit-section": "plan", "edit-criteria": "criteria", "archive": "archived", "unarchive": "archived"}[tc.name]
			if _, ok := event.Changes[field]; !ok {
				t.Fatalf("event changes omit %s: %+v", field, event)
			}
			path := tc.file
			if path == "" {
				path = "items/BL-012.md"
			}
			result := get(t, filepath.Join(root, path))
			if tc.name == "archive" {
				if _, err := os.Stat(filepath.Join(root, "items/BL-012.md")); !os.IsNotExist(err) {
					t.Fatalf("archive did not move file: %v", err)
				}
			}
			if tc.name == "unarchive" {
				if _, err := os.Stat(filepath.Join(root, "items/archive/BL-012.md")); !os.IsNotExist(err) {
					t.Fatalf("unarchive did not move file: %v", err)
				}
			}
			// Only generated timestamps are normalized; every other byte is compared.
			result = regexp.MustCompile(`(?m)^updated: .*`).ReplaceAllString(result, "updated: <TIME>")
			if tc.name == "new" {
				result = regexp.MustCompile(`(?m)^created: .*`).ReplaceAllString(result, "created: <TIME>")
			}
			result = regexp.MustCompile(`(?m)^### \S+ @agent$`).ReplaceAllString(result, "### <TIME> @agent")
			golden := filepath.Join("testdata", "write-"+tc.name+".md")
			if *update {
				put(t, golden, result)
			}
			if want := get(t, golden); want != result {
				t.Fatalf("%s differs (-update to regenerate):\n%s", golden, result)
			}
		})
	}
}

// A veto and a timeout must both fail with exit 5 before item bytes or events change.
func TestBeforeHookVetoAndTimeoutDoNotWrite(t *testing.T) {
	testkit.Unix(t, "shell-script hooks")
	for _, tc := range []struct {
		name, script, timeout, stderr string
	}{
		{"stderr", `#!/bin/sh
printf 'deny first\nsecond line\n' >&2
exit 7
`, "1s", "bl: deny first"},
		{"timeout", `#!/bin/sh
exec /bin/sleep 1
`, "10ms", "bl: before hook veto timed out"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writeFixture(t)
			paths, err := project.UserPaths()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0700); err != nil {
				t.Fatal(err)
			}
			hookPath := filepath.Join(root, "before-hook")
			put(t, hookPath, tc.script)
			if err := os.Chmod(hookPath, 0700); err != nil {
				t.Fatal(err)
			}
			put(t, paths.ConfigFile, fmt.Sprintf(`hooks:
  - name: veto
    on: item.updated
    phase: before
    run: [%q]
    timeout: %s
`, hookPath, tc.timeout))
			itemPath := filepath.Join(root, "items", "BL-012.md")
			before := get(t, itemPath)
			var out, stderr bytes.Buffer
			code := cli.Run(context.Background(), []string{"bl", "-C", root, "set", "12", "title=Rejected"}, cli.BuildInfo{}, strings.NewReader(""), &out, &stderr)
			if code != 5 || !strings.HasPrefix(stderr.String(), tc.stderr) {
				t.Fatalf("before hook result: exit=%d stdout=%q stderr=%q", code, out.String(), stderr.String())
			}
			if got := get(t, itemPath); got != before {
				t.Fatalf("veto wrote the item: %s", got)
			}
			if _, err := os.Stat(filepath.Join(paths.StateDir, "events")); !os.IsNotExist(err) {
				t.Fatalf("veto appended an event: %v", err)
			}
		})
	}
}

func TestWriteValidationAndBatch(t *testing.T) {
	root := writeFixture(t)
	path := filepath.Join(root, "items/BL-012.md")
	before := get(t, path)
	for _, args := range [][]string{
		{"set", "12", "unknown=value"}, {"set", "12", "status=missing"}, {"set", "12", "priority=missing"},
		{"set", "12", "title=Must not persist", "due=not-a-date"}, {"set", "12", "sprint=current"},
	} {
		code, out, _ := writeRun(root, "", args...)
		if code != 5 || !strings.Contains(out, `"reason":"rejected"`) {
			t.Fatalf("%v: %d %s", args, code, out)
		}
		if args[2] != "title=Must not persist" && args[2] != "sprint=current" && !strings.Contains(out, "allowed") {
			t.Fatalf("missing allowed values: %s", out)
		}
		if get(t, path) != before {
			t.Fatalf("rejected %v changed bytes", args)
		}
	}
	code, out, _ := writeRun(root, "", "set", "12", "999", "priority=high")
	var result struct {
		Data struct {
			Outcomes []struct {
				ID    string
				Item  *struct{ Version string }
				Error *cli.Error
			}
		}
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatal(err)
	}
	if code != 3 || len(result.Data.Outcomes) != 2 || result.Data.Outcomes[0].Item == nil || result.Data.Outcomes[0].Item.Version == "" || result.Data.Outcomes[1].Error == nil || result.Data.Outcomes[1].Error.Reason != "not-found" {
		t.Fatalf("partial batch: %d %s", code, out)
	}
	if !strings.Contains(get(t, path), "priority: high") {
		t.Fatal("successful batch item not written")
	}
	for _, name := range []string{"set", "archive", "unarchive"} {
		args := []string{name, "12", "999", "--if-version", "stale"}
		if name == "set" {
			args = append(args, "priority=low")
		}
		current := get(t, path)
		code, out, _ := writeRun(root, "", args...)
		if code != 2 || get(t, path) != current {
			t.Fatalf("multi version %s: %d %s", name, code, out)
		}
	}
	// A draft must be created in its status, never briefly ready for an agent to claim.
	code, out, _ = writeRun(root, "", "new", "Parked", "--status", "missing")
	if _, err := os.Stat(filepath.Join(root, "items/BL-13.md")); code != 5 || !strings.Contains(out, "allowed values") || !os.IsNotExist(err) {
		t.Fatalf("unknown status: %d %s %v", code, out, err)
	}
	code, out, _ = writeRun(root, "", "new", "Parked", "--status", "doing")
	if code != 0 || !strings.Contains(out, `"status":"doing"`) {
		t.Fatalf("new --status: %d %s", code, out)
	}
}

func TestCriterionVersionAndEvidence(t *testing.T) {
	root := writeFixture(t)
	path := filepath.Join(root, "items/BL-012.md")
	old := fileVersion(t, root)
	writeOK(t, root, "", "ac", "12", "rm", "1", "--if-version", old)
	current := get(t, path)
	version := fileVersion(t, root)
	code, out, _ := writeRun(root, "", "ac", "12", "check", "1", "--if-version", old)
	if code != 4 || !strings.Contains(out, `"reason":"conflict"`) || get(t, path) != current {
		t.Fatalf("stale criterion changed: %d %s", code, out)
	}
	writeOK(t, root, "", "ac", "12", "check", "1", "--if-version", version, "--evidence", "fresh proof")
	result := get(t, path)
	if !strings.Contains(result, "- [x] Second\n  Context stays here.\n  Evidence: fresh proof") || strings.Contains(result, "old proof") {
		t.Fatal(result)
	}
	// Rewording keeps the entry's check state, position, and evidence.
	writeOK(t, root, "", "ac", "12", "set", "1", "Second", "reworded")
	if result = get(t, path); !strings.Contains(result, "- [x] Second reworded\n  Context stays here.\n  Evidence: fresh proof") {
		t.Fatal(result)
	}
	code, out, _ = writeRun(root, "", "show", "12")
	var detail struct {
		Data struct {
			Criteria []struct {
				Text, Evidence string
				Checked        bool
			}
		}
	}
	if err := json.Unmarshal([]byte(out), &detail); err != nil {
		t.Fatal(err)
	}
	if code != 0 || len(detail.Data.Criteria) != 1 || detail.Data.Criteria[0].Evidence != "fresh proof" || !detail.Data.Criteria[0].Checked {
		t.Fatalf("show evidence: %d %s", code, out)
	}
	before := get(t, path)
	code, out, _ = writeRun(root, "", "ac", "12", "check", "1", "2", "--evidence", "bad target")
	if code != 2 || get(t, path) != before {
		t.Fatalf("multiple evidence targets: %d %s", code, out)
	}
	writeOK(t, root, "", "ac", "12", "uncheck", "1")
	if strings.Contains(get(t, path), "Evidence:") {
		t.Fatal("uncheck retained evidence")
	}
	// DoD numbering is separate, so --dod must never touch criterion 1.
	writeOK(t, root, "", "ac", "12", "add", "Run checks", "--dod")
	writeOK(t, root, "", "ac", "12", "check", "1", "--dod", "--evidence", "task ci passed")
	result = get(t, path)
	if !strings.Contains(result, "## Definition of done\n\n- [x] Run checks\n  Evidence: task ci passed") || !strings.Contains(result, "- [ ] Second") {
		t.Fatal(result)
	}
	// --text must replace the section without ever launching the editor.
	t.Setenv("EDITOR", "false")
	writeOK(t, root, "Step one.\nStep two.\n", "edit", "12", "--section", "plan", "--text", "-")
	if result = get(t, path); !strings.Contains(result, "## Plan\n\nStep one.\nStep two.\n") {
		t.Fatal(result)
	}
}

func TestEditorRejectsAndRetains(t *testing.T) {
	testkit.Unix(t, "a shell-script editor")
	for _, concurrent := range []bool{true, false} {
		name := "invalid"
		if concurrent {
			name = "concurrent"
		}
		t.Run(name, func(t *testing.T) {
			root := writeFixture(t)
			path := filepath.Join(root, "items/BL-012.md")
			before := get(t, path)
			script := "#!/bin/sh\nset -eu\n"
			wantCode := 5
			if concurrent {
				script += "printf '\\nConcurrent note.\\n' >> items/BL-012.md\nsed \"s/Original'/Edited'/\" \"$1\" > \"$1.next\"\nmv \"$1.next\" \"$1\"\n"
				wantCode = 4
			} else {
				script += "printf 'invalid frontmatter\\n' > \"$1\"\n"
			}
			editor := filepath.Join(root, "editor")
			put(t, editor, script)
			if err := os.Chmod(editor, 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("EDITOR", editor)
			code, out, _ := writeRun(root, "", "edit", "12")
			var envelope struct {
				Error struct {
					Reason  string
					Details struct{ EditedPath string }
				}
			}
			if err := json.Unmarshal([]byte(out), &envelope); err != nil {
				t.Fatal(err)
			}
			if code != wantCode || envelope.Error.Details.EditedPath == "" {
				t.Fatalf("editor: %d %s", code, out)
			}
			edited := get(t, envelope.Error.Details.EditedPath)
			t.Cleanup(func() { _ = os.Remove(envelope.Error.Details.EditedPath) })
			if concurrent {
				if envelope.Error.Reason != "conflict" || get(t, path) != before+"\nConcurrent note.\n" || !strings.Contains(edited, "title: 'Edited'") {
					t.Fatalf("lost concurrent or editor data: %s %s", get(t, path), edited)
				}
			} else if get(t, path) != before || edited != "invalid frontmatter\n" {
				t.Fatal("invalid edit changed original or was lost")
			}
		})
	}
}

func TestAllSingleWritesGuardVersion(t *testing.T) {
	root := writeFixture(t)
	path := filepath.Join(root, "items/BL-012.md")
	before := get(t, path)
	for _, args := range [][]string{
		{"set", "12", "priority=high"}, {"start", "12"}, {"done", "12"}, {"note", "12", "text"},
		{"comment", "12", "text", "--author", "@agent"}, {"ac", "12", "add", "new"}, {"archive", "12"}, {"unarchive", "12"}, {"edit", "12"},
	} {
		code, out, _ := writeRun(root, "", append(args, "--if-version", "stale")...)
		if code != 4 || !strings.Contains(out, `"reason":"conflict"`) || get(t, path) != before {
			t.Fatalf("unguarded %v: %d %s", args, code, out)
		}
	}
	code, out, _ := writeRun(root, "", "new", "New", "--if-version", "stale")
	if code != 4 || !strings.Contains(out, `"reason":"conflict"`) {
		t.Fatalf("create version: %d %s", code, out)
	}
}

// An agent that doesn't search first files the same work twice. Only an open,
// unarchived item in the target source may refuse a create, matched ignoring
// case and spacing, and a hand-written item counts before any index exists.
func TestNewRefusesDuplicateTitle(t *testing.T) {
	root := writeFixture(t)
	put(t, filepath.Join(root, "backlog.yaml"), "version: 1\nsources: [{id: tasks, type: native, path: items, prefix: BL}, {id: other, type: native, path: other, prefix: OT}]\nstatuses: [{key: todo, name: To Do, category: todo}, {key: done, name: Done, category: done}]\ndefaults: {source: tasks}\n")
	refused := func(title, match string) {
		t.Helper()
		code, out, _ := writeRun(root, "", "new", title)
		if code != 5 || !strings.Contains(out, `"reason":"rejected"`) || !strings.Contains(out, `"matches":["tasks:`+match+`"]`) {
			t.Fatalf("new %q: %d %s", title, code, out)
		}
	}
	refused("  ORIGINAL ", "BL-012")
	// A read builds the title index; later matches come from bl's own writes.
	if code, out, _ := writeRun(root, "", "ls"); code != 0 {
		t.Fatalf("ls: %d %s", code, out)
	}
	writeOK(t, root, "", "new", "Fix  login redirect")
	refused("fix LOGIN\tredirect", "BL-13")
	writeOK(t, root, "", "new", "fix login redirect", "--force")
	writeOK(t, root, "", "new", "--source", "other", "Other work")
	writeOK(t, root, "", "new", "other work")
	writeOK(t, root, "", "set", "12", "13", "14", "status=done")
	writeOK(t, root, "", "new", "Original")
	writeOK(t, root, "", "archive", "15")
	writeOK(t, root, "", "new", "other work")
}

// An unqualified blocker that exists only in another queue previously stored a
// local ref that never resolves, leaving the item silently never ready.
func TestNewResolvesBlockersAcrossSources(t *testing.T) {
	root := writeFixture(t)
	put(t, filepath.Join(root, "backlog.yaml"), "version: 1\nsources: [{id: web, type: native, path: web, prefix: WEB}, {id: api, type: native, path: api, prefix: API}, {id: legacy, type: native, path: legacy, prefix: API}]\nstatuses: [{key: todo, name: To Do, category: todo}, {key: done, name: Done, category: done}]\n")
	writeOK(t, root, "", "new", "--source", "api", "First")
	writeOK(t, root, "", "new", "--source", "api", "Second")
	writeOK(t, root, "", "new", "--source", "legacy", "Legacy first")
	for _, tc := range []struct {
		blocker string
		stored  model.Ref
		warning string
	}{
		{"API-2", model.Ref{Source: "api", ID: "API-2"}, ""},
		{"API-1", model.Ref{ID: "API-1"}, "bl: warning: blocker API-1 matches no single item; qualify it as source:ID\n"},
		{"API-9", model.Ref{ID: "API-9"}, "bl: warning: blocker API-9 matches no single item; qualify it as source:ID\n"},
	} {
		code, out, stderr := writeRun(root, "", "new", "--source", "web", "Blocked by "+tc.blocker+" <"+tc.blocker)
		if code != 0 || stderr != tc.warning {
			t.Fatalf("<%s: %d %s %q", tc.blocker, code, out, stderr)
		}
		var envelope struct{ Data struct{ ID string } }
		if err := json.Unmarshal([]byte(out), &envelope); err != nil {
			t.Fatal(err)
		}
		doc, err := format.Parse([]byte(get(t, filepath.Join(root, "web", envelope.Data.ID+".md"))))
		if err != nil {
			t.Fatal(err)
		}
		if got := doc.Item().BlockedBy; len(got) != 1 || got[0] != tc.stored {
			t.Fatalf("<%s stored %+v", tc.blocker, got)
		}
	}
}

// Adding a remote source that can't create used to break every bl new without
// --source; the target must resolve the same way from flag, token, and config.
func TestNewResolvesCreateSource(t *testing.T) {
	root := writeFixture(t)
	paths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	put(t, paths.ConfigFile, "accounts:\n  github:\n    - name: work\n      host: github.com\n      user: alice\n  linear:\n    - name: work\n      user: 00000000-0000-0000-0000-000000000001\n")
	statuses := "statuses: [{key: todo, name: To Do, category: todo}]\n"
	put(t, filepath.Join(root, "backlog.yaml"), "version: 1\nsources: [{id: tasks, type: native, path: items, prefix: BL}, {id: eng, type: linear, site: 00000000-0000-0000-0000-000000000002, team: 00000000-0000-0000-0000-000000000003, account: work}]\n"+statuses)
	if code, out, stderr := writeRun(root, "", "trust"); code != 0 {
		t.Fatalf("trust: %d %s %s", code, out, stderr)
	}
	// Any write loads every source for readiness events, so offline the remote
	// cases stop at resolution, which reads only declared capabilities.
	cfg, err := project.Resolve(paths, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if id, err := engine.CreateSource(context.Background(), cfg, "", "", nil); id != "tasks" || err != nil {
		t.Fatalf("implicit: %q %v", id, err)
	}
	if _, err := engine.CreateSource(context.Background(), cfg, "eng", "", nil); err == nil || !strings.Contains(err.Error(), "source eng cannot create items; creatable sources: tasks") {
		t.Fatalf("explicit eng: %v", err)
	}
	// GitHub creates until a load shows the repository is read-only.
	put(t, filepath.Join(root, "backlog.yaml"), "version: 1\nsources: [{id: tasks, type: native, path: items, prefix: BL}, {id: gh, type: github, repo: o/r, account: work}]\n"+statuses)
	if cfg, err = project.Resolve(paths, root, nil); err != nil {
		t.Fatal(err)
	}
	if id, err := engine.CreateSource(context.Background(), cfg, "gh", "", nil); id != "gh" || err != nil {
		t.Fatalf("explicit gh: %q %v", id, err)
	}
	put(t, filepath.Join(root, "backlog.yaml"), "version: 1\nsources: [{id: tasks, type: native, path: items, prefix: BL}, {id: issues, type: native, path: issues, prefix: IS}]\n"+statuses)
	created := func(args ...string) string {
		t.Helper()
		var envelope struct {
			Data struct{ Source, Title string }
		}
		// Every case creates the title T; only the source is under test.
		if err := json.Unmarshal([]byte(writeOK(t, root, "", append([]string{"new", "--force"}, args...)...)), &envelope); err != nil {
			t.Fatal(err)
		}
		return envelope.Data.Source + " " + envelope.Data.Title
	}
	refused := func(want string, args ...string) {
		t.Helper()
		code, out, _ := writeRun(root, "", append([]string{"new"}, args...)...)
		if code != 2 || !strings.Contains(out, want) {
			t.Fatalf("%v: %d %s", args, code, out)
		}
	}
	refused("several sources can create items; name one or set defaults.source: tasks, issues", "T")
	refused("unknown source nope; creatable sources: tasks, issues", "T +nope")
	refused("--source tasks and +issues name different sources", "--source", "tasks", "T +issues")
	for _, args := range [][]string{{"T +issues"}, {"--source", "issues", "T"}, {"--source", "issues", "T", "+issues"}} {
		if got := created(args...); got != "issues T" {
			t.Fatalf("%v: %s", args, got)
		}
	}
	put(t, filepath.Join(root, "backlog.local.yaml"), "defaults: {source: issues}\n")
	if got := created(`T \+x`); got != "issues T +x" {
		t.Fatal(got)
	}
	if got := created("T +tasks"); got != "tasks T" {
		t.Fatal(got)
	}
	code, out, _ := writeRun(root, "", "config", "show")
	if code != 0 || !strings.Contains(out, `"defaults.source":{"layer":"local"`) {
		t.Fatalf("config show: %d %s", code, out)
	}
	put(t, filepath.Join(root, "backlog.local.yaml"), "defaults: {source: nope}\n")
	refused("unknown defaults.source nope; creatable sources: tasks, issues", "T")
}

// "." resolves the invoking checkout's branch, not the control root's: here the
// control root's branch names an item ID two sources share.
func TestDotNamesBranchItem(t *testing.T) {
	root := writeFixture(t)
	put(t, filepath.Join(root, "backlog.yaml"), "version: 1\nsources: [{id: tasks, type: native, path: items, prefix: BL}, {id: mirror, type: native, path: mirror, prefix: BL}]\nstatuses: [{key: todo, name: To Do, category: todo}, {key: doing, name: Doing, category: active}, {key: done, name: Done, category: done}]\nworkflow: {start: doing, done: done}\n")
	if err := os.MkdirAll(filepath.Join(root, "mirror"), 0700); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(root, "mirror/BL-012.md"), get(t, filepath.Join(root, "items/BL-012.md")))
	var created struct{ Data struct{ ID string } }
	if err := json.Unmarshal([]byte(writeOK(t, root, "", "new", "--source", "tasks", "Branch item")), &created); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(root, ".git/HEAD"), "ref: refs/heads/bl-012-root\n")
	linked := linkedCoordinationFixture(t, root)
	head := filepath.Join(root, ".git/worktrees/linked/HEAD")

	put(t, head, "ref: refs/heads/feat/"+strings.ToLower(created.Data.ID)+"-slug\n")
	if code, out, stderr := writeRun(linked, "", "show", "."); code != 0 || !strings.Contains(out, `"id":"`+created.Data.ID+`"`) {
		t.Fatalf("show .: %d %s %s", code, out, stderr)
	}
	writeOK(t, linked, "", "note", ".", "from the branch")
	if !strings.Contains(get(t, filepath.Join(root, "items", created.Data.ID+".md")), "from the branch") {
		t.Fatal("note . missed the branch item")
	}
	writeOK(t, linked, "", "archive", ".")
	writeOK(t, linked, "", "unarchive", ".")
	var child struct{ Data struct{ ID string } }
	if err := json.Unmarshal([]byte(writeOK(t, linked, "", "new", "--source", "tasks", "Child ^.")), &child); err != nil {
		t.Fatal(err)
	}
	writeOK(t, linked, "", "set", "tasks:BL-012", "blocked_by=.")
	for _, id := range []string{child.Data.ID, "BL-012"} {
		if text := get(t, filepath.Join(root, "items", id+".md")); !strings.Contains(text, created.Data.ID) {
			t.Fatalf("%s does not reference the branch item:\n%s", id, text)
		}
	}

	for _, tc := range []struct {
		head, want string
		code       int
	}{
		{"0123456789abcdef0123456789abcdef01234567\n", "HEAD is detached", 3},
		{"ref: refs/heads/unlinked\n", "branch unlinked links none", 3},
		{"ref: refs/heads/bl-012-slug\n", "mirror:BL-012", 2},
	} {
		put(t, head, tc.head)
		if code, out, _ := writeRun(linked, "", "done", "."); code != tc.code || !strings.Contains(out, tc.want) {
			t.Fatalf("%q: %d %s", tc.head, code, out)
		}
	}
}

// Catches bl new --due and bl set due= failing to normalize relative dates,
// failing to clear on empty/none, or mutating items on invalid dates.
func TestDueDateCLI(t *testing.T) {
	root := writeFixture(t)
	now := time.Now()
	y, m, d := now.Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, now.Location())
	wantTomorrow := today.AddDate(0, 0, 1).Format(time.DateOnly)
	wantPlus3d := today.AddDate(0, 0, 3).Format(time.DateOnly)

	// bl new --due ISO and relative
	var created struct{ Data struct{ ID string } }
	if err := json.Unmarshal([]byte(writeOK(t, root, "", "new", "Due ISO", "--due", "2026-12-20")), &created); err != nil {
		t.Fatal(err)
	}
	if text := get(t, filepath.Join(root, "items", created.Data.ID+".md")); !strings.Contains(text, `due: "2026-12-20"`) {
		t.Fatalf("new --due ISO missing canonical date:\n%s", text)
	}

	if err := json.Unmarshal([]byte(writeOK(t, root, "", "new", "Due relative", "--due", "tomorrow")), &created); err != nil {
		t.Fatal(err)
	}
	if text := get(t, filepath.Join(root, "items", created.Data.ID+".md")); !strings.Contains(text, `due: "`+wantTomorrow+`"`) {
		t.Fatalf("new --due tomorrow missing %s:\n%s", wantTomorrow, text)
	}

	if err := json.Unmarshal([]byte(writeOK(t, root, "", "new", "Due none", "--due", "none")), &created); err != nil {
		t.Fatal(err)
	}
	if text := get(t, filepath.Join(root, "items", created.Data.ID+".md")); strings.Contains(text, "due:") {
		t.Fatalf("new --due none wrote due:\n%s", text)
	}

	// bl new --due invalid must fail without creating a file.
	entriesBefore, err := os.ReadDir(filepath.Join(root, "items"))
	if err != nil {
		t.Fatal(err)
	}
	if code, out, _ := writeRun(root, "", "new", "Due invalid", "--due", "2026-02-30"); code != 5 || !strings.Contains(out, `"reason":"rejected"`) {
		t.Fatalf("new --due invalid: code=%d out=%s", code, out)
	}
	entriesAfter, err := os.ReadDir(filepath.Join(root, "items"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entriesAfter) != len(entriesBefore) {
		t.Fatalf("new --due invalid created an item: %d -> %d", len(entriesBefore), len(entriesAfter))
	}

	// bl set due= relative, clear on none and empty, and reject invalid without mutating.
	path := filepath.Join(root, "items/BL-012.md")
	writeOK(t, root, "", "set", "12", "due=+3d")
	if text := get(t, path); !strings.Contains(text, `due: "`+wantPlus3d+`"`) {
		t.Fatalf("set due=+3d missing %s:\n%s", wantPlus3d, text)
	}
	beforeInvalid := get(t, path)
	if code, out, _ := writeRun(root, "", "set", "12", "due=not-a-date"); code != 5 || !strings.Contains(out, `"reason":"rejected"`) {
		t.Fatalf("set due=invalid: code=%d out=%s", code, out)
	}
	if get(t, path) != beforeInvalid {
		t.Fatal("set due=invalid mutated item")
	}
	writeOK(t, root, "", "set", "12", "due=none")
	if text := get(t, path); strings.Contains(text, "due:") {
		t.Fatalf("set due=none did not clear:\n%s", text)
	}
	writeOK(t, root, "", "set", "12", "due=2026-12-25")
	writeOK(t, root, "", "set", "12", "due=")
	if text := get(t, path); strings.Contains(text, "due:") {
		t.Fatalf("set due= did not clear:\n%s", text)
	}
}
