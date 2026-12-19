package native_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/source/native"
)

// Standalone single-repo bl check must not emit dangling-ref warnings for
// well-formed qualified cross-project references, while still flagging local
// and malformed dangling references.
func TestCheckCrossProjectReferences(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	itemsDir := filepath.Join(dir, "tasks")
	if err := os.MkdirAll(itemsDir, 0700); err != nil {
		t.Fatal(err)
	}
	writeItem := func(id, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(itemsDir, id+".md"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeItem("BL-1", `---
id: BL-1
title: Cross-project dependent
status: todo
blocked_by:
  - "github.com%2Facme%2Fapp/tasks:APP-1"
  - "other-project/upstream:UP-2"
created: 2026-10-22T00:00:00Z
updated: 2026-10-22T00:00:00Z
---
`)
	src, err := native.New(native.Options{
		ID:          "tasks",
		ProjectID:   "test-project",
		Path:        itemsDir,
		Prefix:      "BL",
		ControlRoot: dir,
		Statuses: map[string]model.StatusCategory{
			"todo": model.Todo,
			"done": model.Done,
		},
	})
	if err != nil {
		t.Fatalf("native.New: %v", err)
	}
	findings, err := native.Check(context.Background(), []*native.Source{src}, false)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if len(findings) != 0 {
		t.Fatalf("expected no findings for well-formed cross-project refs, got: %+v", findings)
	}

	writeItem("BL-2", `---
id: BL-2
title: Dangling local and malformed refs
status: todo
blocked_by:
  - BL-999
  - docs:DOC-1
  - "bad%ZZ/tasks:BL-1"
created: 2026-10-22T00:00:00Z
updated: 2026-10-22T00:00:00Z
---
`)
	findings, err = native.Check(context.Background(), []*native.Source{src}, false)
	if err != nil {
		t.Fatalf("Check with dangling refs: %v", err)
	}
	dangling := 0
	for _, f := range findings {
		if f.Code == "dangling-ref" && f.Severity == "warning" {
			dangling++
		}
	}
	if dangling != 3 {
		t.Fatalf("expected 3 dangling-ref warnings (local bare, local source, malformed cross-project), got %d: %+v", dangling, findings)
	}
}
