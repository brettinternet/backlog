package cli_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/brettinternet/backlog/internal/hooks"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/testkit"
)

// Catches CLI routing/arg validation regressions, dry-run side effects, and
// exit-code mapping on bl hooks rerun.
func TestCLIHooksRerunAndDryRun(t *testing.T) {
	testkit.Unix(t, "shell-script hooks")
	root, err := filepath.EvalSymlinks(writeFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	allow := filepath.Join(root, "allow")
	chainedOut := filepath.Join(root, "chained")

	firstScript := filepath.Join(root, "first.sh")
	if err := os.WriteFile(firstScript, []byte("#!/bin/sh\nif [ ! -f "+allow+" ]; then echo 'blocked' >&2; exit 1; fi\necho '{\"step\":\"ok\"}'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	secondScript := filepath.Join(root, "second.sh")
	if err := os.WriteFile(secondScript, []byte("#!/bin/sh\necho \"$1\" > "+chainedOut+"\n"), 0700); err != nil {
		t.Fatal(err)
	}

	configPath := filepath.Join(root, "backlog.yaml")
	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	appendYAML := "\nhooks:\n" +
		"  - name: first\n    on: item.updated\n    run: [" + firstScript + ", \"{id}\"]\n" +
		"  - name: second\n    on: hook.finished\n    if: \"hook:first outcome:ok\"\n    run: [" + secondScript + ", \"{result.step}\"]\n"
	if err := os.WriteFile(configPath, append(raw, appendYAML...), 0644); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := runCLI(root, "trust", "--json"); code != 0 {
		t.Fatalf("trust failed: code=%d out=%s err=%s", code, out, errOut)
	}

	paths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := project.Resolve(paths, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	var trigger hooks.Event
	if err := hooks.New(cfg.Paths.StateDir, cfg.Project.ID).Update(context.Background(), func(tx *hooks.Transaction) error {
		_, err := tx.Append(hooks.Event{
			Type: "item.updated", Project: cfg.Project.ID, Source: "tasks", Ref: "tasks:BL-1",
			Item:     map[string]any{"ref": map[string]any{"source": "tasks", "id": "BL-1"}, "title": "First", "status": "todo", "category": "todo"},
			Origin:   "cli",
			Depth:    0,
			Versions: []string{"v1"},
		})
		if err == nil && len(tx.Appended()) > 0 {
			trigger = tx.Appended()[0]
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := hooks.RunEvent(context.Background(), cfg, trigger, root); err != nil {
		t.Fatal(err)
	}

	// Fix cause, check --dry-run (JSON and human).
	if err := os.WriteFile(allow, []byte("1"), 0600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := runCLI(root, "hooks", "rerun", trigger.ID, "first", "--dry-run", "--json")
	if code != 0 {
		t.Fatalf("dry-run json failed: code=%d out=%s err=%s", code, out, errOut)
	}
	var dryEnv struct {
		OK   bool               `json:"ok"`
		Data hooks.RerunPreview `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &dryEnv); err != nil || !dryEnv.OK {
		t.Fatalf("decode dry-run json: err=%v out=%s", err, out)
	}
	if !slices.Equal(dryEnv.Data.Argv, []string{firstScript, "BL-1"}) || !slices.Equal(dryEnv.Data.Chained, []string{"second"}) {
		t.Fatalf("unexpected dry-run preview: %+v", dryEnv.Data)
	}
	if _, err := os.Stat(chainedOut); !os.IsNotExist(err) {
		t.Fatal("dry-run triggered chained hook")
	}

	// Run for real via CLI.
	code, out, errOut = runCLI(root, "hooks", "rerun", trigger.ID, "first", "--json")
	if code != 0 {
		t.Fatalf("hooks rerun failed: code=%d out=%s err=%s", code, out, errOut)
	}
	var runEnv struct {
		OK   bool              `json:"ok"`
		Data hooks.RerunResult `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &runEnv); err != nil || !runEnv.OK {
		t.Fatalf("decode rerun json: err=%v out=%s", err, out)
	}
	if runEnv.Data.Event.Outcome != "ok" || runEnv.Data.Event.Cause == nil || *runEnv.Data.Event.Cause != trigger.ID || runEnv.Data.Event.Depth != 1 {
		t.Fatalf("unexpected rerun event: %+v", runEnv.Data.Event)
	}
	chainedData, err := os.ReadFile(chainedOut)
	if err != nil || strings.TrimSpace(string(chainedData)) != "ok" {
		t.Fatalf("expected chained hook output 'ok', got %q err=%v", string(chainedData), err)
	}

	// Re-running after ok is refused with exit code 5.
	code, out, _ = runCLI(root, "hooks", "rerun", trigger.ID, "first", "--json")
	if code != 5 {
		t.Fatalf("expected exit 5 on rerun after ok, got %d out=%s", code, out)
	}
}
