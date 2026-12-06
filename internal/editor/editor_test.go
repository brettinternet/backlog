package editor

import (
	"context"
	"strings"
	"testing"

	"github.com/brettinternet/backlog/internal/osc7577"
)

// Catches $EDITOR inheriting OSC7577_TOKEN and registering a resume command
// pointing at a temporary edit buffer.
func TestEditorStripsOSC7577Token(t *testing.T) {
	t.Setenv(osc7577.TokenEnv, "dummy-token-replace-me")
	cmd, err := Command(context.Background(), "item.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range cmd.Env {
		name, _, _ := strings.Cut(entry, "=")
		if strings.EqualFold(name, osc7577.TokenEnv) {
			t.Fatalf("editor command retained %s", entry)
		}
	}
}
