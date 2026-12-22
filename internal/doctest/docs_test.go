// Package doctest checks published examples against the built public CLI.
package doctest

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

	"github.com/brettinternet/backlog/internal/testkit"
)

// Catch examples drifting from actual arguments, mutation behavior and claim
// lifecycle, without contacting providers or touching the reader's projects.
// blDir holds the bl binary built once for every test in the package.
var blDir string

func TestMain(m *testing.M) {
	os.Exit(buildAndRun(m))
}

func buildAndRun(m *testing.M) int {
	dir, err := os.MkdirTemp("", "bl-doctest-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(dir)
	// Build before tests isolate HOME/XDG so Go keeps the caller's toolchain caches.
	if out, err := exec.Command("go", "build", "-o", filepath.Join(dir, "bl"), "../../cmd/bl").CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build bl: %v\n%s", err, out)
		return 1
	}
	blDir = dir
	return m.Run()
}

func docCLI(t *testing.T) string {
	t.Helper()
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	testkit.Isolate(t)
	fake, err := os.ReadFile(filepath.Join(repo, "internal/cli/testdata/next-worklease.py"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "worklease"), fake, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", strings.Join([]string{bin, blDir, os.Getenv("PATH")}, string(os.PathListSeparator)))
	return repo
}

func TestShellExamples(t *testing.T) {
	testkit.Unix(t, "POSIX shell examples")
	repo := docCLI(t)
	for _, doc := range []string{"README.md", "docs/guide.md"} {
		t.Run(doc, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "repo")
			if err := os.Mkdir(root, 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("BL_FAKE_ROOT", root)
			t.Setenv("BL_FAKE_STATE", filepath.Join(root, "authority.json"))
			t.Setenv("BL_FAKE_ITEMS", "backlog")
			run(t, root, "git", "init", "--quiet")
			legacy := filepath.Join(root, "old-backlog", "backlog")
			if err := os.MkdirAll(filepath.Join(legacy, "tasks"), 0755); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(legacy, "config.yml"), "project_name: Legacy\nstatuses: [To Do, In Progress, Done]\n")
			write(t, filepath.Join(legacy, "tasks", "task-1.md"), "---\nid: task-1\ntitle: Imported feature\nstatus: To Do\n---\n\n## Description\n\nLegacy task.\n")
			data, err := os.ReadFile(filepath.Join(repo, doc))
			if err != nil {
				t.Fatal(err)
			}
			blocks := shellBlocks(t, string(data))
			if len(blocks) == 0 {
				t.Fatal("no executable examples")
			}
			// One shell preserves exports and cwd across all examples in a doc.
			run(t, root, "sh", "-eu", "-c", strings.Join(blocks, "\n"))
			out := run(t, root, "bl", "show", "BL-1", "--json")
			if !strings.Contains(out, "Ship the first feature") {
				t.Fatal(out)
			}
			if doc == "docs/guide.md" {
				if !strings.Contains(out, `"status":"done"`) || !strings.Contains(out, `"checked":true`) {
					t.Fatalf("guide did not finish its verified task: %s", out)
				}
				state, err := os.ReadFile(filepath.Join(root, "authority.json"))
				if err != nil || !bytes.Contains(state, []byte(`"claims": {}`)) {
					t.Fatalf("guide left a claim: %s (%v)", state, err)
				}
				run(t, root, "bl", "-C", "../imported", "show", "TASK-1", "--json")
			}
		})
	}
}

// Catch examples rotting as the config schema and CLI change. Examples that
// need a provider account or bd only have their config validated.
func TestExamples(t *testing.T) {
	testkit.Unix(t, "POSIX shell examples")
	repo := docCLI(t)
	external := map[string]bool{"07-beads": true, "08-github-issues": true, "09-github-project": true, "10-linear": true, "11-jira": true}
	entries, err := os.ReadDir(filepath.Join(repo, "examples"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		t.Run(entry.Name(), func(t *testing.T) {
			home := testkit.Isolate(t)
			root := filepath.Join(t.TempDir(), "repo")
			if err := os.CopyFS(root, os.DirFS(filepath.Join(repo, "examples", entry.Name()))); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(root, "config.yaml")); err == nil {
				config := filepath.Join(home, "XDG_CONFIG_HOME", "backlog")
				if err := os.MkdirAll(config, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(filepath.Join(root, "config.yaml"), filepath.Join(config, "config.yaml")); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("BL_FAKE_ROOT", root)
			t.Setenv("BL_FAKE_STATE", filepath.Join(root, "authority.json"))
			t.Setenv("BL_FAKE_ITEMS", "backlog")
			for _, name := range []string{"GIT_AUTHOR", "GIT_COMMITTER"} {
				t.Setenv(name+"_NAME", "Ana")
				t.Setenv(name+"_EMAIL", "ana@example.com")
			}
			run(t, root, "git", "init", "--quiet")
			if _, err := os.Stat(filepath.Join(root, "backlog.yaml")); err == nil {
				run(t, root, "bl", "config", "show", "--json")
			}
			data, err := os.ReadFile(filepath.Join(root, "README.md"))
			if err != nil {
				t.Fatal(err)
			}
			blocks := shellBlocks(t, string(data))
			if !external[entry.Name()] {
				run(t, root, "sh", "-eu", "-c", strings.Join(blocks, "\n"))
				if entry.Name() == "04-hooks-and-actions" {
					// done-log is a detached after-hook; wait for it to finish
					// before t.TempDir() removes root and state directories.
					deadline := time.Now().Add(10 * time.Second)
					for {
						if strings.Contains(run(t, root, "bl", "events"), "hook.finished") {
							break
						}
						if time.Now().After(deadline) {
							t.Fatal("timed out waiting for detached done-log hook.finished event")
						}
						time.Sleep(25 * time.Millisecond)
					}
					verifyProofAction(t, root)
				}
			}
		})
	}
}

func shellBlocks(t *testing.T, doc string) []string {
	t.Helper()
	var blocks []string
	var block strings.Builder
	fence := ""
	for _, line := range strings.Split(doc, "\n") {
		if strings.HasPrefix(line, "```") {
			if fence != "" {
				if fence == "sh" {
					blocks = append(blocks, block.String())
				}
				fence = ""
				block.Reset()
			} else {
				fence = strings.TrimPrefix(line, "```")
				if fence == "" {
					t.Fatal("code fences must name their language")
				}
				if fence == "bash" || fence == "shell" {
					t.Fatal("use sh for executable shell examples")
				}
			}
		} else if fence == "sh" {
			block.WriteString(line + "\n")
		}
	}
	if fence != "" {
		t.Fatal("unclosed code fence")
	}
	return blocks
}

// Catch missing documentation in the entry point and stale local link targets.
func TestDocumentationIndex(t *testing.T) {
	t.Parallel()
	repo := filepath.Join("..", "..")
	readme, err := os.ReadFile(filepath.Join(repo, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	err = filepath.WalkDir(filepath.Join(repo, "docs"), func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			rel, err := filepath.Rel(repo, path)
			if err != nil {
				return err
			}
			if !bytes.Contains(readme, []byte("("+filepath.ToSlash(rel)+")")) {
				t.Errorf("README does not link %s", rel)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	links := regexp.MustCompile(`\]\(([^)]+)\)`)
	for _, doc := range []string{"README.md", "docs/guide.md"} {
		data, err := os.ReadFile(filepath.Join(repo, doc))
		if err != nil {
			t.Fatal(err)
		}
		for _, link := range links.FindAllSubmatch(data, -1) {
			target := strings.SplitN(string(link[1]), "#", 2)[0]
			if target == "" || strings.Contains(target, "://") {
				continue
			}
			if _, err := os.Stat(filepath.Join(repo, filepath.Dir(doc), target)); err != nil {
				t.Errorf("%s link %s: %v", doc, target, err)
			}
		}
	}
}

func write(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

// verifyProofAction exercises examples/04-hooks-and-actions/hooks/post-proof.sh
// against a fake gh, verifying that posting twice with an intervening
// non-proof comment by the same account updates only the marked proof comment.
func verifyProofAction(t *testing.T, root string) {
	t.Helper()
	ghBin := t.TempDir()
	fakeGH := `#!/usr/bin/env python3
import json, os, re, sys

state_path = os.environ["BL_FAKE_GH_STATE"]
if os.path.exists(state_path):
    with open(state_path) as f:
        state = json.load(f)
else:
    state = {"next_id": 1, "comments": []}

args = sys.argv[1:]
if not args or args[0] != "api":
    sys.stderr.write("unsupported gh invocation: " + repr(args) + "\n")
    sys.exit(2)
args = args[1:]

method = "GET"
body = None
endpoint = None
i = 0
while i < len(args):
    a = args[i]
    if a == "--paginate":
        i += 1
    elif a in ("--method", "-X"):
        method = args[i + 1].upper()
        i += 2
    elif a in ("-F", "--field"):
        kv = args[i + 1]
        if kv == "body=@-":
            body = sys.stdin.read()
        elif kv.startswith("body="):
            body = kv[len("body="):]
        i += 2
    elif a.startswith("-"):
        sys.stderr.write("unsupported gh api flag: " + a + "\n")
        sys.exit(2)
    else:
        endpoint = a
        i += 1

m_issue = re.fullmatch(r"repos/[^/]+/[^/]+/issues/(\d+)/comments", endpoint or "")
m_comment = re.fullmatch(r"repos/[^/]+/[^/]+/issues/comments/(\d+)", endpoint or "")

if method == "GET" and m_issue:
    pr = int(m_issue.group(1))
    print(json.dumps([c for c in state["comments"] if c["pr"] == pr]))
elif method == "POST" and m_issue:
    pr = int(m_issue.group(1))
    c = {"id": state["next_id"], "pr": pr, "user": {"login": "alice"}, "body": body or ""}
    state["next_id"] += 1
    state["comments"].append(c)
    with open(state_path, "w") as f:
        json.dump(state, f)
    print(json.dumps(c))
elif method == "PATCH" and m_comment:
    cid = int(m_comment.group(1))
    for c in state["comments"]:
        if c["id"] == cid:
            c["body"] = body or ""
            with open(state_path, "w") as f:
                json.dump(state, f)
            print(json.dumps(c))
            sys.exit(0)
    sys.stderr.write(f"comment {cid} not found\n")
    sys.exit(1)
else:
    sys.stderr.write(f"unsupported gh api call: {method} {endpoint}\n")
    sys.exit(2)
`
	if err := os.WriteFile(filepath.Join(ghBin, "gh"), []byte(fakeGH), 0700); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(root, "gh-comments.json")
	t.Setenv("BL_FAKE_GH_STATE", statePath)
	t.Setenv("PATH", ghBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Without a linked change, the proof action is refused because it uses {change.number}.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dry := exec.CommandContext(ctx, "bl", "action", "proof", "BL-2", "--dry-run")
	dry.Dir = root
	dryOut, dryErr := dry.CombinedOutput()
	if dryErr == nil || !strings.Contains(string(dryOut), "runs on a linked change") {
		t.Fatalf("expected proof action without linked change to be refused, got err=%v out=%s", dryErr, dryOut)
	}

	// First post creates the marked proof comment on PR 42.
	t.Setenv("BL_ITEM_ID", "BL-2")
	run(t, root, "sh", "hooks/post-proof.sh", "42")

	// Intervening non-proof comment by the same account on PR 42.
	const unrelated = "Looks good, one question on naming."
	post := exec.CommandContext(ctx, "gh", "api", "--method", "POST", "repos/{owner}/{repo}/issues/42/comments", "-F", "body=@-")
	post.Dir = root
	post.Stdin = strings.NewReader(unrelated)
	if out, err := post.CombinedOutput(); err != nil {
		t.Fatalf("post intervening comment: %v\n%s", err, out)
	}

	// Update evidence and post proof a second time.
	run(t, root, "bl", "ac", "BL-2", "check", "1", "--evidence", "re-verified after reply")
	run(t, root, "sh", "hooks/post-proof.sh", "42")

	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var state struct {
		Comments []struct {
			ID   int `json:"id"`
			PR   int `json:"pr"`
			User struct {
				Login string `json:"login"`
			} `json:"user"`
			Body string `json:"body"`
		} `json:"comments"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	if len(state.Comments) != 2 {
		t.Fatalf("want 2 comments (1 upserted proof + 1 unrelated), got %d: %s", len(state.Comments), raw)
	}
	if state.Comments[0].ID != 1 || state.Comments[0].User.Login != "alice" ||
		!strings.Contains(state.Comments[0].Body, "<!-- bl-proof:BL-2 -->") ||
		!strings.Contains(state.Comments[0].Body, "re-verified after reply") {
		t.Fatalf("proof comment not updated in place: %+v", state.Comments[0])
	}
	if state.Comments[1].ID != 2 || state.Comments[1].User.Login != "alice" || state.Comments[1].Body != unrelated {
		t.Fatalf("intervening non-proof comment modified: %+v", state.Comments[1])
	}
}

func run(t *testing.T, dir, program string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %q: %v\n%s", program, args, err, out)
	}
	return string(out)
}
