//go:build unix

package cli_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/osc7577"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/testkit"
	"github.com/brettinternet/backlog/internal/tui/ptytest"
)

type parsedOSC7577 struct {
	PID   int
	Time  int64
	Argv  []string
	CWD   string
	Clear bool
}

// extractOSC7577 parses and cryptographically verifies every OSC 7577 sequence
// in a raw PTY transcript against token, failing the test on any malformed
// sequence or MAC mismatch.
func extractOSC7577(t *testing.T, output, token string) []parsedOSC7577 {
	t.Helper()
	var reports []parsedOSC7577
	rest := output
	const opener = "\x1b]7577;"
	const terminator = "\x1b\\"
	for {
		idx := strings.Index(rest, opener)
		if idx < 0 {
			return reports
		}
		rest = rest[idx+len(opener):]
		end := strings.Index(rest, terminator)
		if end < 0 {
			t.Fatalf("unterminated OSC 7577 sequence in output: %q", rest)
		}
		body := rest[:end]
		rest = rest[end+len(terminator):]
		prefix, mac, ok := strings.Cut(body, ":mac=")
		if !ok {
			t.Fatalf("OSC 7577 missing trailing :mac=: %q", body)
		}
		sum := sha256.Sum256([]byte(prefix + ":" + token))
		if wantMAC := hex.EncodeToString(sum[:]); mac != wantMAC {
			t.Fatalf("OSC 7577 mac=%q want %q for body %q", mac, wantMAC, prefix)
		}
		if strings.Contains(body, token) {
			t.Fatalf("OSC 7577 sequence leaked token")
		}
		var r parsedOSC7577
		for _, pair := range strings.Split(prefix, ":") {
			k, v, ok := strings.Cut(pair, "=")
			if !ok {
				t.Fatalf("malformed pair %q", pair)
			}
			switch k {
			case "pid":
				n, err := strconv.Atoi(v)
				if err != nil || n <= 0 {
					t.Fatalf("invalid pid %q", v)
				}
				r.PID = n
			case "time":
				n, err := strconv.ParseInt(v, 10, 64)
				if err != nil || n <= 0 {
					t.Fatalf("invalid time %q", v)
				}
				r.Time = n
			case "argv":
				for _, elem := range strings.Split(v, ",") {
					b, err := base64.StdEncoding.DecodeString(elem)
					if err != nil {
						t.Fatalf("invalid argv base64 %q: %v", elem, err)
					}
					r.Argv = append(r.Argv, string(b))
				}
			case "cwd":
				b, err := base64.StdEncoding.DecodeString(v)
				if err != nil {
					t.Fatalf("invalid cwd base64 %q: %v", v, err)
				}
				r.CWD = string(b)
			case "clear":
				if v != "1" {
					t.Fatalf("invalid clear %q", v)
				}
				r.Clear = true
			}
		}
		if r.PID == 0 || r.Time == 0 {
			t.Fatalf("missing required pid/time in %+v", r)
		}
		reports = append(reports, r)
	}
}

func oscFixtureProject(t *testing.T) (string, string) {
	t.Helper()
	// Build before testkit.Isolate overrides HOME/XDG so Go keeps the caller's toolchain caches.
	binary := filepath.Join(t.TempDir(), "bl")
	if out, err := exec.Command("go", "build", "-o", binary, "../../cmd/bl").CombinedOutput(); err != nil {
		t.Fatalf("build bl: %v\n%s", err, out)
	}
	testkit.Isolate(t)
	root := t.TempDir()
	// Resolve symlinks (macOS /var -> /private/var) so cwd matches os.Getwd().
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	if out, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	if err := os.MkdirAll(filepath.Join(root, "backlog"), 0755); err != nil {
		t.Fatal(err)
	}
	cfg := "version: 1\nproject:\n  id: osc-test\n  name: osc-test\nsources:\n  - id: tasks\n    type: native\n    path: backlog\n    prefix: BL\nstatuses:\n  - key: todo\n    name: To Do\n    category: todo\nready:\n  statuses: [todo]\n"
	if err := os.WriteFile(filepath.Join(root, "backlog.yaml"), []byte(cfg), 0644); err != nil {
		t.Fatal(err)
	}
	item := "---\nid: BL-1\ntitle: Resume target\nstatus: todo\ncreated: 2026-10-21T00:00:00Z\nupdated: 2026-10-21T00:00:00Z\n---\n\nBody.\n"
	if err := os.WriteFile(filepath.Join(root, "backlog", "BL-1.md"), []byte(item), 0644); err != nil {
		t.Fatal(err)
	}
	return root, binary
}

func waitForOSC(t *testing.T, session *ptytest.Session, token string, match func([]parsedOSC7577) bool) []parsedOSC7577 {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		reports := extractOSC7577(t, session.Output(), token)
		if match(reports) {
			return reports
		}
		time.Sleep(25 * time.Millisecond)
	}
	reports := extractOSC7577(t, session.Output(), token)
	t.Fatalf("OSC 7577 condition not met; got %+v", reports)
	return nil
}

// Catches OSC 7577 drift in the real bl TUI binary: startup reporting, tab
// updates, stripping OSC7577_TOKEN from $EDITOR and re-reporting after editor
// exit, clearing on user quit, and keeping the record while saving UI state on
// SIGTERM and SIGHUP.
func TestTUIOSC7577Lifecycle(t *testing.T) {
	root, binary := oscFixtureProject(t)
	const token = "tui-test-token-0123456789abcdef"

	// 1. User session: startup -> tab switch -> $EDITOR (token stripped) -> quit clears.
	t.Run("report_update_editor_and_quit_clear", func(t *testing.T) {
		editorRan := filepath.Join(t.TempDir(), "editor-env")
		editorScript := filepath.Join(t.TempDir(), "editor.sh")
		script := "#!/bin/sh\nif [ -n \"${OSC7577_TOKEN:-}\" ]; then printf 'LEAKED=%s\\n' \"$OSC7577_TOKEN\" > " + strconv.Quote(editorRan) + "; exit 1; fi\nprintf 'CLEAN\\n' > " + strconv.Quote(editorRan) + "\n"
		if err := os.WriteFile(editorScript, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(binary, "tui", "source:tasks")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), osc7577.TokenEnv+"="+token, "BL_HIGH_CONTRAST=1", "EDITOR="+editorScript, "TERM=xterm-256color")
		session, err := ptytest.Start(cmd, 100, 30)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = session.Close() }()

		if err := session.WaitFor("Resume target", 5*time.Second); err != nil {
			t.Fatal(err)
		}
		reports := waitForOSC(t, session, token, func(rs []parsedOSC7577) bool { return len(rs) >= 1 })
		first := reports[0]
		if first.PID != cmd.Process.Pid || first.CWD != root || first.Clear {
			t.Fatalf("first report = %+v (want pid=%d cwd=%q)", first, cmd.Process.Pid, root)
		}
		if !slices.Equal(first.Argv, []string{binary, "--high-contrast", "tui", "--view", "Next", "source:tasks"}) {
			t.Fatalf("first argv = %q", first.Argv)
		}

		// Switch tab with gt -> Active.
		if err := session.Write("gt"); err != nil {
			t.Fatal(err)
		}
		waitForOSC(t, session, token, func(rs []parsedOSC7577) bool {
			return len(rs) >= 2 && slices.Equal(rs[len(rs)-1].Argv, []string{binary, "--high-contrast", "tui", "--view", "Active", "source:tasks"})
		})
		// Switch back to Next so BL-1 is selectable, then open $EDITOR.
		if err := session.Write("gT"); err != nil {
			t.Fatal(err)
		}
		reports = waitForOSC(t, session, token, func(rs []parsedOSC7577) bool {
			return len(rs) >= 3 && slices.Equal(rs[len(rs)-1].Argv, []string{binary, "--high-contrast", "tui", "--view", "Next", "source:tasks"})
		})
		beforeEditor := len(reports)
		if err := session.Write("e"); err != nil {
			t.Fatal(err)
		}
		reports = waitForOSC(t, session, token, func(rs []parsedOSC7577) bool {
			return len(rs) > beforeEditor
		})
		data, err := os.ReadFile(editorRan)
		if err != nil || strings.TrimSpace(string(data)) != "CLEAN" {
			t.Fatalf("editor env check: %q (%v)", data, err)
		}

		// SIGCONT after suspend must re-report OSC 7577 with a fresh report.
		beforeContinue := len(reports)
		if err := cmd.Process.Signal(syscall.SIGCONT); err != nil {
			t.Fatal(err)
		}
		waitForOSC(t, session, token, func(rs []parsedOSC7577) bool {
			return len(rs) > beforeContinue && slices.Equal(rs[len(rs)-1].Argv, []string{binary, "--high-contrast", "tui", "--view", "Next", "source:tasks"})
		})

		// User quit with q must emit clear=1.
		if err := session.Write("q"); err != nil {
			t.Fatal(err)
		}
		if err := session.WaitExit(5 * time.Second); err != nil {
			t.Fatal(err)
		}
		reports = extractOSC7577(t, session.Output(), token)
		if len(reports) == 0 || !reports[len(reports)-1].Clear || reports[len(reports)-1].PID != cmd.Process.Pid {
			t.Fatalf("last report = %+v, want clear=1", reports)
		}
	})

	// 2. SIGTERM and SIGHUP must NOT send clear=1, and must save UI state.
	for _, tc := range []struct {
		name string
		sig  syscall.Signal
	}{
		{"sigterm_preserves_record", syscall.SIGTERM},
		{"sighup_preserves_record", syscall.SIGHUP},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testkit.Isolate(t)
			cmd := exec.Command(binary)
			cmd.Dir = root
			cmd.Env = append(os.Environ(), osc7577.TokenEnv+"="+token, "TERM=xterm-256color")
			session, err := ptytest.Start(cmd, 100, 30)
			if err != nil {
				t.Fatal(err)
			}
			if err := session.WaitFor("Resume target", 5*time.Second); err != nil {
				_ = session.Close()
				t.Fatal(err)
			}
			// Switch to Board (tab 5: 4x gt from Next -> Active -> Mine -> Open -> Board).
			if err := session.Write("gtgtgtgt"); err != nil {
				_ = session.Close()
				t.Fatal(err)
			}
			waitForOSC(t, session, token, func(rs []parsedOSC7577) bool {
				return len(rs) > 0 && slices.Equal(rs[len(rs)-1].Argv, []string{binary, "tui", "--view", "Board"})
			})
			if err := cmd.Process.Signal(tc.sig); err != nil {
				_ = session.Close()
				t.Fatal(err)
			}
			if err := session.WaitExit(5 * time.Second); err != nil {
				_ = session.Close()
				t.Fatal(err)
			}
			if err := session.Close(); err != nil {
				t.Fatal(err)
			}
			reports := extractOSC7577(t, session.Output(), token)
			if len(reports) == 0 {
				t.Fatal("expected at least one OSC 7577 report before signal")
			}
			for _, r := range reports {
				if r.Clear {
					t.Fatalf("%s must not emit clear=1; got %+v", tc.name, reports)
				}
			}
			// Saved UI state must record Board so restart restores full UI state.
			paths, err := project.UserPaths()
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := project.Resolve(paths, root, nil)
			if err != nil {
				t.Fatal(err)
			}
			rawState, err := project.ReadUIState(cfg)
			if err != nil {
				t.Fatalf("UI state not saved on %s: %v", tc.name, err)
			}
			var saved struct {
				Active string `json:"active"`
			}
			if err := json.Unmarshal(rawState, &saved); err != nil || saved.Active != "builtin:Board" {
				t.Fatalf("saved UI state on %s = %s (%v), want builtin:Board", tc.name, rawState, err)
			}
		})
	}
}

// Catches OSC 7577 drift in bl events --follow: reporting with flags/cwd on a
// terminal, clearing on SIGINT, preserving on SIGTERM, and staying silent under
// --json.
func TestEventsFollowOSC7577(t *testing.T) {
	root, binary := oscFixtureProject(t)
	const token = "events-test-token-0123456789abc"

	t.Run("sigint_clears", func(t *testing.T) {
		cmd := exec.Command(binary, "events", "--follow", "--since", "1h")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), osc7577.TokenEnv+"="+token, "TERM=xterm-256color")
		session, err := ptytest.Start(cmd, 80, 24)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = session.Close() }()
		reports := waitForOSC(t, session, token, func(rs []parsedOSC7577) bool { return len(rs) >= 1 })
		if !slices.Equal(reports[0].Argv, []string{binary, "events", "--follow", "--since", "1h"}) || reports[0].CWD != root {
			t.Fatalf("events report = %+v", reports[0])
		}
		if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
			t.Fatal(err)
		}
		if err := session.WaitExit(5 * time.Second); err != nil {
			t.Fatal(err)
		}
		reports = extractOSC7577(t, session.Output(), token)
		if len(reports) < 2 || !reports[len(reports)-1].Clear {
			t.Fatalf("expected clear=1 on SIGINT; got %+v", reports)
		}
	})

	t.Run("sigterm_preserves", func(t *testing.T) {
		cmd := exec.Command(binary, "events", "--follow")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), osc7577.TokenEnv+"="+token, "TERM=xterm-256color")
		session, err := ptytest.Start(cmd, 80, 24)
		if err != nil {
			t.Fatal(err)
		}
		waitForOSC(t, session, token, func(rs []parsedOSC7577) bool { return len(rs) >= 1 })
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			_ = session.Close()
			t.Fatal(err)
		}
		if err := session.WaitExit(5 * time.Second); err != nil {
			_ = session.Close()
			t.Fatal(err)
		}
		if err := session.Close(); err != nil {
			t.Fatal(err)
		}
		for _, r := range extractOSC7577(t, session.Output(), token) {
			if r.Clear {
				t.Fatalf("SIGTERM must not emit clear=1")
			}
		}
	})

	t.Run("json_emits_nothing", func(t *testing.T) {
		cmd := exec.Command(binary, "events", "--follow", "--json")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), osc7577.TokenEnv+"="+token, "TERM=xterm-256color")
		session, err := ptytest.Start(cmd, 80, 24)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(150 * time.Millisecond)
		_ = cmd.Process.Signal(syscall.SIGINT)
		_ = session.Close()
		if strings.Contains(session.Output(), "\x1b]7577;") {
			t.Fatalf("--json emitted OSC 7577: %q", session.Output())
		}
	})
}
