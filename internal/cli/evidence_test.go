package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/brettinternet/backlog/internal/cli"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/testkit"
)

func initEvidenceRepo(t *testing.T) (root string, gitRun func(...string) string, head string) {
	t.Helper()
	root = writeFixture(t)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	put(t, filepath.Join(root, "app.txt"), "v1\n")
	gitRun = func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgSign=false"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	gitRun("init", "-q", "--initial-branch=main")
	gitRun("add", ".")
	gitRun("commit", "-q", "-m", "initial")
	head = gitRun("rev-parse", "HEAD")[:12]
	return root, gitRun, head
}

type acOutcomeEnvelope struct {
	OK   bool `json:"ok"`
	Data struct {
		Outcomes []struct {
			ID   string `json:"id"`
			Item *struct {
				Version string `json:"version"`
			} `json:"item"`
			Stamp *struct {
				Commit string   `json:"commit"`
				Reason string   `json:"reason"`
				Paths  []string `json:"paths"`
			} `json:"stamp"`
		} `json:"outcomes"`
	} `json:"data"`
	Error *struct {
		Reason  string         `json:"reason"`
		Message string         `json:"message"`
		Details map[string]any `json:"details"`
	} `json:"error"`
}

type showProofEnvelope struct {
	OK   bool `json:"ok"`
	Data struct {
		Item struct {
			Version string `json:"version"`
		} `json:"item"`
		Criteria []struct {
			Text     string               `json:"text"`
			Checked  bool                 `json:"checked"`
			Evidence string               `json:"evidence"`
			Proof    *model.EvidenceProof `json:"proof"`
		} `json:"criteria"`
		DoD []struct {
			Text     string               `json:"text"`
			Checked  bool                 `json:"checked"`
			Evidence string               `json:"evidence"`
			Proof    *model.EvidenceProof `json:"proof"`
		} `json:"dod"`
	} `json:"data"`
}

func showProof(t *testing.T, root, id string) showProofEnvelope {
	t.Helper()
	code, out, stderr := writeRun(root, "", "show", id)
	if code != 0 || stderr != "" {
		t.Fatalf("show %s: code=%d out=%s stderr=%s", id, code, out, stderr)
	}
	var env showProofEnvelope
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("decode show %s: %v\n%s", id, err, out)
	}
	return env
}

// Catches observed command runs failing to execute without a shell in -C,
// leaking stdout into --json or OSC7577_TOKEN into the child, failing to check
// multiple indices atomically, or dirtying the checkout on sequential checks
// without auto-commit.
func TestACEvidenceObservedRunAndSequentialStamps(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX script fixture")
	}
	root, _, _ := initEvidenceRepo(t)
	// Add a third criterion so we can test checking two indices in one run and
	// sequential checks in a single checkout without auto-commit.
	writeOK(t, root, "", "ac", "12", "add", "Third criterion")
	// Commit the added criterion so the checkout starts clean.
	cmd := exec.Command("git", "-C", root, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgSign=false", "commit", "-am", "add third criterion")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("commit: %v: %s", err, out)
	}
	headBytes, err := exec.Command("git", "-C", root, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	head := strings.TrimSpace(string(headBytes))[:12]

	// Put a helper script in an external temp dir so the repo stays clean.
	binDir := t.TempDir()
	script := filepath.Join(binDir, "probe")
	put(t, script, "#!/bin/sh\nset -eu\nif [ -n \"${OSC7577_TOKEN:-}\" ]; then echo 'leaked token' >&2; exit 9; fi\nif read -r _unused; then echo 'unexpected stdin' >&2; exit 8; fi\nprintf 'stdout-from-cmd cwd=%s arg1=%s\\n' \"$PWD\" \"${1:-}\"\n")
	if err := os.Chmod(script, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OSC7577_TOKEN", "secret-token")

	// 1. Check criterion 1 with -- COMMAND and --evidence note.
	// Also pass a flag-like argument (-n) and spaces/hash to confirm no shell
	// and no bl flag parsing after --.
	code, out, stderr := writeRun(root, "stdin-must-not-reach-child\n", "ac", "12", "check", "1", "--evidence", "p95 9.8 ms", "--", script, "a # b", "--json")
	if code != 0 {
		t.Fatalf("ac check 1 --: code=%d out=%s stderr=%s", code, out, stderr)
	}
	// Command stdout must go to bl's stderr, keeping --json stdout clean.
	if !strings.Contains(stderr, "stdout-from-cmd") || !strings.Contains(stderr, "arg1=a # b") {
		t.Fatalf("command output missing from stderr: %q", stderr)
	}
	var env acOutcomeEnvelope
	if err := json.Unmarshal([]byte(out), &env); err != nil || !env.OK {
		t.Fatalf("invalid json stdout: err=%v out=%s", err, out)
	}
	if len(env.Data.Outcomes) != 1 || env.Data.Outcomes[0].Stamp == nil || env.Data.Outcomes[0].Stamp.Commit != head {
		t.Fatalf("unexpected stamp on criterion 1: %+v (want %s)", env.Data.Outcomes, head)
	}

	// 2. Immediately check criteria 2 and 3 atomically in the SAME checkout
	// without auto-commit: the edited item file under items/ must NOT dirty the tree.
	code, out, stderr = writeRun(root, "", "ac", "12", "check", "2", "3", "--", script, "multi")
	if code != 0 {
		t.Fatalf("ac check 2 3 --: code=%d out=%s stderr=%s", code, out, stderr)
	}
	var env2 acOutcomeEnvelope
	if err := json.Unmarshal([]byte(out), &env2); err != nil || !env2.OK {
		t.Fatalf("invalid json stdout: err=%v out=%s", err, out)
	}
	if len(env2.Data.Outcomes) != 1 || env2.Data.Outcomes[0].Stamp == nil || env2.Data.Outcomes[0].Stamp.Commit != head {
		t.Fatalf("sequential check lost commit stamp: %+v (want %s)", env2.Data.Outcomes, head)
	}

	// 3. Verify show --json reports proof object beside unchanged evidence text.
	shown := showProof(t, root, "12")
	if len(shown.Data.Criteria) != 3 {
		t.Fatalf("expected 3 criteria, got %d", len(shown.Data.Criteria))
	}
	wantCmd1 := script + " 'a # b' --json"
	wantEv1 := "ran " + head + ": " + wantCmd1 + " # p95 9.8 ms"
	c1 := shown.Data.Criteria[0]
	if !c1.Checked || c1.Evidence != wantEv1 || c1.Proof == nil || *c1.Proof != (model.EvidenceProof{Kind: model.EvidenceRan, Commit: head, Command: wantCmd1, Note: "p95 9.8 ms"}) {
		t.Fatalf("criterion 1 mismatch: %+v (proof=%+v)", c1, c1.Proof)
	}
	wantCmd23 := script + " multi"
	wantEv23 := "ran " + head + ": " + wantCmd23
	for idx := 1; idx <= 2; idx++ {
		c := shown.Data.Criteria[idx]
		if !c.Checked || c.Evidence != wantEv23 || c.Proof == nil || *c.Proof != (model.EvidenceProof{Kind: model.EvidenceRan, Commit: head, Command: wantCmd23}) {
			t.Fatalf("criterion %d mismatch: %+v (proof=%+v)", idx+1, c, c.Proof)
		}
	}
	// Unchecked criterion with empty evidence must omit proof.
	writeOK(t, root, "", "ac", "12", "add", "No evidence yet")
	shown = showProof(t, root, "12")
	if shown.Data.Criteria[3].Proof != nil || shown.Data.Criteria[3].Evidence != "" {
		t.Fatalf("empty evidence should omit proof: %+v", shown.Data.Criteria[3])
	}
}

// Catches failing or unstartable commands mutating the item, omitting command
// or exitStatus in error.details, or running before pre-validation fails.
func TestACEvidenceFailureAndPreValidation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX script fixture")
	}
	root, _, _ := initEvidenceRepo(t)
	before := showProof(t, root, "12")
	version := before.Data.Item.Version

	binDir := t.TempDir()
	failScript := filepath.Join(binDir, "fail7")
	put(t, failScript, "#!/bin/sh\nexit 7\n")
	if err := os.Chmod(failScript, 0o755); err != nil {
		t.Fatal(err)
	}

	// Nonzero exit writes nothing and exits 5 rejected with command & exitStatus.
	code, out, _ := writeRun(root, "", "ac", "12", "check", "1", "--", failScript, "arg")
	if code != 5 {
		t.Fatalf("nonzero exit code=%d, want 5: %s", code, out)
	}
	var env acOutcomeEnvelope
	if err := json.Unmarshal([]byte(out), &env); err != nil || env.Error == nil || env.Error.Reason != "rejected" {
		t.Fatalf("unexpected error envelope: %s", out)
	}
	if env.Error.Details["command"] != failScript+" arg" || env.Error.Details["exitStatus"] != float64(7) {
		t.Fatalf("unexpected error.details: %#v", env.Error.Details)
	}
	if after := showProof(t, root, "12"); after.Data.Item.Version != version || after.Data.Criteria[0].Checked {
		t.Fatalf("item mutated on nonzero exit: before=%s after=%s", version, after.Data.Item.Version)
	}

	// Unstartable command writes nothing and exits 5 rejected.
	missingBin := filepath.Join(binDir, "does-not-exist")
	code, out, _ = writeRun(root, "", "ac", "12", "check", "1", "--", missingBin)
	if code != 5 {
		t.Fatalf("unstartable exit code=%d, want 5: %s", code, out)
	}
	env = acOutcomeEnvelope{}
	if err := json.Unmarshal([]byte(out), &env); err != nil || env.Error == nil || env.Error.Reason != "rejected" {
		t.Fatalf("unexpected unstartable envelope: %s", out)
	}
	if env.Error.Details["command"] != missingBin || env.Error.Details["exitStatus"] != float64(-1) {
		t.Fatalf("unexpected unstartable error.details: %#v", env.Error.Details)
	}
	if after := showProof(t, root, "12"); after.Data.Item.Version != version {
		t.Fatalf("item mutated on unstartable command")
	}

	// Pre-run validation: sentinel script must NEVER execute on bad index,
	// stale --if-version, control character, or >1 KiB command.
	sentinel := filepath.Join(binDir, "ran-marker")
	touchScript := filepath.Join(binDir, "touch-marker")
	put(t, touchScript, "#!/bin/sh\ntouch "+sentinel+"\n")
	if err := os.Chmod(touchScript, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		args     []string
		wantCode int
	}{
		{"out-of-range index", []string{"ac", "12", "check", "99", "--", touchScript}, 5},
		{"stale if-version", []string{"ac", "12", "check", "1", "--if-version", "stale-ver", "--", touchScript}, 4},
		{"control char", []string{"ac", "12", "check", "1", "--", touchScript, "bad\narg"}, 5},
		{"over 1 KiB", []string{"ac", "12", "check", "1", "--", touchScript, strings.Repeat("x", 1025)}, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, o, _ := writeRun(root, "", tc.args...)
			if c != tc.wantCode {
				t.Fatalf("%s: code=%d want %d: %s", tc.name, c, tc.wantCode, o)
			}
			if _, err := os.Stat(sentinel); err == nil {
				t.Fatalf("%s: command ran despite pre-run validation failure", tc.name)
			}
		})
	}
}

// Catches evidence stamping a commit when the tree is dirty, outside Git,
// unborn, filter-configured, or when HEAD moved during the run.
func TestACEvidenceCommitOmittedReasons(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX script fixture")
	}

	assertOmitted := func(t *testing.T, root string, args []string, wantReason, wantPath string) {
		t.Helper()
		code, out, _ := writeRun(root, "", args...)
		if code != 0 {
			t.Fatalf("ac %v: code=%d out=%s", args, code, out)
		}
		var env acOutcomeEnvelope
		if err := json.Unmarshal([]byte(out), &env); err != nil || !env.OK || len(env.Data.Outcomes) != 1 || env.Data.Outcomes[0].Stamp == nil {
			t.Fatalf("unexpected outcome: %s", out)
		}
		st := env.Data.Outcomes[0].Stamp
		if st.Commit != "" || st.Reason != wantReason {
			t.Fatalf("stamp = %+v, want commit='' reason=%q", st, wantReason)
		}
		if wantPath != "" && !strings.Contains(strings.Join(st.Paths, ","), wantPath) {
			t.Fatalf("stamp paths = %v, want %q", st.Paths, wantPath)
		}
	}

	t.Run("modified file", func(t *testing.T) {
		root, _, _ := initEvidenceRepo(t)
		put(t, filepath.Join(root, "app.txt"), "modified\n")
		assertOmitted(t, root, []string{"ac", "12", "check", "1", "--evidence", "manual check"}, "dirty", "app.txt")
		shown := showProof(t, root, "12")
		if shown.Data.Criteria[0].Evidence != "manual check" || shown.Data.Criteria[0].Proof.Commit != "" {
			t.Fatalf("dirty claimed evidence should be plain text: %+v", shown.Data.Criteria[0])
		}
	})

	t.Run("staged file", func(t *testing.T) {
		root, gitRun, _ := initEvidenceRepo(t)
		put(t, filepath.Join(root, "staged.txt"), "staged\n")
		gitRun("add", "staged.txt")
		assertOmitted(t, root, []string{"ac", "12", "check", "1", "--", "true"}, "dirty", "staged.txt")
		shown := showProof(t, root, "12")
		if shown.Data.Criteria[0].Evidence != "ran: true" {
			t.Fatalf("dirty ran evidence = %q, want %q", shown.Data.Criteria[0].Evidence, "ran: true")
		}
	})

	t.Run("untracked file", func(t *testing.T) {
		root, _, _ := initEvidenceRepo(t)
		put(t, filepath.Join(root, "untracked.txt"), "hi\n")
		assertOmitted(t, root, []string{"ac", "12", "check", "1", "--", "true"}, "dirty", "untracked.txt")
	})

	t.Run("no repository", func(t *testing.T) {
		testkit.Isolate(t)
		root := t.TempDir()
		itemsDir := filepath.Join(root, "items")
		if err := os.MkdirAll(itemsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		put(t, filepath.Join(itemsDir, "BL-012.md"), get(t, "testdata/write-input.md"))
		paths, err := project.UserPaths()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
			t.Fatal(err)
		}
		put(t, paths.ConfigFile, "version: 1\nproject: {id: standalone}\nsources: [{id: tasks, type: native, path: "+filepath.ToSlash(itemsDir)+", prefix: BL}]\nstatuses: [{key: todo, name: To Do, category: todo}, {key: doing, name: Doing, category: active}, {key: done, name: Done, category: done}]\n")
		assertOmitted(t, root, []string{"ac", "12", "check", "1", "--", "true"}, "no-repository", "")
		// Also verify text mode warns on stderr when commit is omitted.
		var out, stderr bytes.Buffer
		code := cli.Run(context.Background(), []string{"bl", "-C", root, "ac", "12", "check", "1", "--evidence", "ok"}, cli.BuildInfo{}, strings.NewReader(""), &out, &stderr)
		if code != 0 || !strings.Contains(stderr.String(), "no-repository") {
			t.Fatalf("text warning missing: code=%d out=%s stderr=%s", code, out.String(), stderr.String())
		}
	})

	t.Run("unborn HEAD", func(t *testing.T) {
		root := writeFixture(t)
		t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
		t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
		if out, err := exec.Command("git", "-C", root, "init", "-q", "--initial-branch=main").CombinedOutput(); err != nil {
			t.Fatalf("git init: %v: %s", err, out)
		}
		assertOmitted(t, root, []string{"ac", "12", "check", "1", "--", "true"}, "unborn-head", "")
	})

	t.Run("filter driver configured", func(t *testing.T) {
		root, gitRun, _ := initEvidenceRepo(t)
		gitRun("config", "--local", "filter.demo.clean", "cat")
		assertOmitted(t, root, []string{"ac", "12", "check", "1", "--", "true"}, "unverifiable", "")
	})

	t.Run("HEAD moved during run", func(t *testing.T) {
		root, _, _ := initEvidenceRepo(t)
		binDir := t.TempDir()
		mover := filepath.Join(binDir, "move-head")
		put(t, mover, "#!/bin/sh\nset -eu\ngit -c user.name=Test -c user.email=test@example.invalid -c commit.gpgSign=false commit --allow-empty -q -m moved\n")
		if err := os.Chmod(mover, 0o755); err != nil {
			t.Fatal(err)
		}
		assertOmitted(t, root, []string{"ac", "12", "check", "1", "--", mover}, "head-moved", "")
		shown := showProof(t, root, "12")
		if shown.Data.Criteria[0].Evidence != "ran: "+mover {
			t.Fatalf("head-moved evidence = %q, want %q", shown.Data.Criteria[0].Evidence, "ran: "+mover)
		}
	})
}

// Catches plain --evidence failing to stamp claimed COMMIT: TEXT on a clean checkout.
func TestACEvidenceClaimedOnCleanCheckout(t *testing.T) {
	root, _, head := initEvidenceRepo(t)
	code, out, _ := writeRun(root, "", "ac", "12", "check", "1", "--evidence", "tour step 4")
	if code != 0 {
		t.Fatalf("ac check --evidence: code=%d out=%s", code, out)
	}
	var env acOutcomeEnvelope
	if err := json.Unmarshal([]byte(out), &env); err != nil || len(env.Data.Outcomes) != 1 || env.Data.Outcomes[0].Stamp == nil || env.Data.Outcomes[0].Stamp.Commit != head {
		t.Fatalf("unexpected stamp: %s", out)
	}
	shown := showProof(t, root, "12")
	wantEv := "claimed " + head + ": tour step 4"
	c := shown.Data.Criteria[0]
	if c.Evidence != wantEv || c.Proof == nil || *c.Proof != (model.EvidenceProof{Kind: model.EvidenceClaimed, Commit: head, Note: "tour step 4"}) {
		t.Fatalf("claimed clean checkout mismatch: %+v (proof=%+v)", c, c.Proof)
	}
}
