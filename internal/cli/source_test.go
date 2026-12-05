package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/brettinternet/backlog/internal/cli"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/testkit"
)

func runCLI(root string, args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	full := append([]string{"bl", "-C", root}, args...)
	code := cli.Run(context.Background(), full, cli.BuildInfo{Version: "test"}, strings.NewReader(""), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

// Catches regressions in `bl source add`: validation for native/github/linear/jira,
// preserving existing backlog.yaml comments and keys, never writing credentials
// or auto-granting trust (D16/D17), account readiness checks, and --json envelope.
func TestSourceAddGuidedWorkflow(t *testing.T) {
	testkit.Isolate(t)
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(root, ".git", "config"), "[core]\n bare = false\n")
	configPath := filepath.Join(root, "backlog.yaml")
	put(t, configPath, "# Project config comment\nversion: 1\nproject:\n  name: demo\n")

	// Bare `bl source --json` returns usage (exit 2).
	code, out, _ := runCLI(root, "source", "--json")
	if code != 2 || !strings.Contains(out, `"reason":"usage"`) {
		t.Fatalf("bare source --json: %d %s", code, out)
	}

	// 1. Add native source (text output) and verify directory + comment preservation.
	code, out, stderr := runCLI(root, "source", "add", "--id", "tasks", "--type", "native", "--path", "backlog", "--prefix", "BL")
	if code != 0 || stderr != "" {
		t.Fatalf("source add native: %d %s %s", code, out, stderr)
	}
	if !strings.Contains(out, `Added native source "tasks"`) || !strings.Contains(out, "bl doctor") {
		t.Fatalf("unexpected native output:\n%s", out)
	}
	if info, err := os.Stat(filepath.Join(root, "backlog")); err != nil || !info.IsDir() {
		t.Fatalf("native directory was not created: %v", err)
	}

	// 2. Add GitHub source with no matching user account (--json).
	code, out, stderr = runCLI(root, "source", "add", "--json", "--id", "gh", "--type", "github", "--repo", "acme/app", "--account", "personal", "--status-label", "in-progress=active")
	if code != 0 || stderr != "" {
		t.Fatalf("source add github: %d %s %s", code, out, stderr)
	}
	type sourceAddEnv struct {
		SchemaVersion int    `json:"schemaVersion"`
		OK            bool   `json:"ok"`
		Command       string `json:"command"`
		Data          struct {
			Config            string               `json:"config"`
			UserConfig        string               `json:"userConfig"`
			Source            project.SourceConfig `json:"source"`
			AccountConfigured *bool                `json:"accountConfigured"`
			AccountReady      *bool                `json:"accountReady"`
			AccountSnippet    string               `json:"accountSnippet"`
			TrustRequired     bool                 `json:"trustRequired"`
			NextSteps         []string             `json:"nextSteps"`
		} `json:"data"`
	}
	var env sourceAddEnv
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("invalid source add JSON: %v\n%s", err, out)
	}
	if env.SchemaVersion != 1 || !env.OK || env.Command != "source add" {
		t.Fatalf("unexpected envelope: %+v", env)
	}
	if env.Data.AccountConfigured == nil || *env.Data.AccountConfigured || !env.Data.TrustRequired {
		t.Fatalf("expected unconfigured account and trustRequired=true: %+v", env.Data)
	}
	if !strings.Contains(env.Data.AccountSnippet, "accounts: {github:") || !strings.Contains(strings.Join(env.Data.NextSteps, "\n"), "bl auth login github personal") || !strings.Contains(strings.Join(env.Data.NextSteps, "\n"), "bl trust --show && bl trust") {
		t.Fatalf("missing guided next steps: %+v", env.Data)
	}

	// Verify trust was NOT auto-granted (D16) and no credentials were written (D17).
	rawConfig := get(t, configPath)
	if !strings.Contains(rawConfig, "# Project config comment") {
		t.Fatalf("comment clobbered:\n%s", rawConfig)
	}
	for _, forbidden := range []string{"token", "credential", "oauth", "env:"} {
		if strings.Contains(strings.ToLower(rawConfig), forbidden) {
			t.Fatalf("backlog.yaml must never contain %q:\n%s", forbidden, rawConfig)
		}
	}
	code, docOut, _ := runCLI(root, "doctor", "--json")
	if code != 5 || !strings.Contains(docOut, `"name":"trust","status":"fail"`) {
		t.Fatalf("expected untrusted source after source add; doctor: %d %s", code, docOut)
	}

	// 3. Configure a Linear user account (with env set) and add Linear source.
	paths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LINEAR_TEST_TOKEN", "dummy-token")
	put(t, paths.ConfigFile, "accounts:\n  linear:\n    - name: work\n      user: 00000000-0000-0000-0000-000000000099\n      env: LINEAR_TEST_TOKEN\n")

	code, out, stderr = runCLI(root, "source", "add", "--json", "--id", "eng", "--type", "linear", "--site", "00000000-0000-0000-0000-000000000001", "--team", "00000000-0000-0000-0000-000000000002", "--account", "work")
	if code != 0 || stderr != "" {
		t.Fatalf("source add linear: %d %s %s", code, out, stderr)
	}
	env = sourceAddEnv{}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("invalid linear JSON: %v\n%s", err, out)
	}
	if env.Data.AccountConfigured == nil || !*env.Data.AccountConfigured || env.Data.AccountReady == nil || !*env.Data.AccountReady {
		t.Fatalf("expected configured and ready Linear account: %+v", env.Data)
	}
	if env.Data.AccountSnippet != "" || !env.Data.TrustRequired {
		t.Fatalf("expected no snippet and trustRequired=true: %+v", env.Data)
	}

	// 4. Add Jira source (text output) and verify canonical site + non-OAuth guidance.
	code, out, stderr = runCLI(root, "source", "add", "--id", "jira", "--type", "jira", "--site", "https://ACME.Atlassian.NET/", "--jql", "project = ENG", "--account", "jira-work")
	if code != 0 || stderr != "" {
		t.Fatalf("source add jira: %d %s %s", code, out, stderr)
	}
	if !strings.Contains(out, paths.ConfigFile) || !strings.Contains(out, "bl auth status") || !strings.Contains(out, "bl trust --show && bl trust") {
		t.Fatalf("unexpected Jira guidance:\n%s", out)
	}

	// 5. Duplicate ID is rejected (exit 5, reason rejected); invalid flags exit 2 (usage).
	code, out, _ = runCLI(root, "source", "add", "--json", "--id", "gh", "--type", "github", "--repo", "acme/app", "--account", "personal")
	if code != 5 || !strings.Contains(out, `"reason":"rejected"`) {
		t.Fatalf("duplicate source should exit 5 rejected: %d %s", code, out)
	}
	code, out, _ = runCLI(root, "source", "add", "--json", "--id", "bad", "--type", "github", "--repo", "not-owner-repo", "--account", "personal")
	if code != 2 || !strings.Contains(out, `"reason":"usage"`) {
		t.Fatalf("invalid repo should exit 2 usage: %d %s", code, out)
	}
}

// Catches regressions where CLI refusal messages drop config paths or concrete
// next commands, or alter machine error reason codes.
func TestActionableCLIRefusalMessages(t *testing.T) {
	testkit.Isolate(t)
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(root, ".git", "config"), "[core]\n bare = false\n")
	paths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}

	parseErr := func(t *testing.T, out string) (string, string) {
		t.Helper()
		var env struct {
			Error *struct {
				Reason  string `json:"reason"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(out), &env); err != nil || env.Error == nil {
			t.Fatalf("expected JSON error envelope, got: %s (err=%v)", out, err)
		}
		return env.Error.Reason, env.Error.Message
	}

	// Missing account in `bl auth status`: reason not-found, names config.yaml and bl doctor.
	code, out, _ := runCLI(root, "auth", "status", "github", "personal", "--json")
	reason, msg := parseErr(t, out)
	if code != 3 || reason != "not-found" || !strings.Contains(msg, paths.ConfigFile) || !strings.Contains(msg, "bl doctor") {
		t.Fatalf("auth status refusal: %d %s %s", code, reason, msg)
	}

	// Untrusted remote source in `bl ls`: reason unavailable, names backlog.yaml and bl trust --show && bl trust.
	put(t, filepath.Join(root, "backlog.yaml"), "version: 1\nsources:\n  - id: gh\n    type: github\n    repo: acme/app\n    account: personal\n")
	code, out, _ = runCLI(root, "ls", "--json")
	reason, msg = parseErr(t, out)
	if code != 6 || reason != "unavailable" || !strings.Contains(msg, "backlog.yaml") || !strings.Contains(msg, "bl trust --show && bl trust") {
		t.Fatalf("untrusted ls refusal: %d %s %s", code, reason, msg)
	}

	// Trust the source, then missing account fails `bl ls` with reason unavailable, config.yaml, and bl auth login.
	code, out, _ = runCLI(root, "trust", "--json")
	if code != 0 {
		t.Fatalf("trust failed: %d %s", code, out)
	}
	code, out, _ = runCLI(root, "ls", "--json")
	reason, msg = parseErr(t, out)
	if code != 6 || reason != "unavailable" || !strings.Contains(msg, paths.ConfigFile) || !strings.Contains(msg, "bl auth login github personal") {
		t.Fatalf("missing account ls refusal: %d %s %s", code, reason, msg)
	}

	// No sources configured in `bl check`: reason invalid-config, names backlog.yaml and bl source add / bl init.
	put(t, filepath.Join(root, "backlog.yaml"), "version: 1\n")
	code, out, _ = runCLI(root, "check", "--json")
	reason, msg = parseErr(t, out)
	if code != 5 || reason != "invalid-config" || !strings.Contains(msg, "backlog.yaml") || !strings.Contains(msg, "bl source add") {
		t.Fatalf("no-sources check refusal: %d %s %s", code, reason, msg)
	}
}
