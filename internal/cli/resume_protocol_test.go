package cli

import (
	"slices"
	"testing"
)

// Catches malformed flag/positional quoting when building OSC 7577 resume argv,
// especially negated query terms (-status:done) or leading-dash flag values.
func TestResumeArgvBuilders(t *testing.T) {
	t.Parallel()
	base := []string{"bl", "-C", "/repo", "--workspace", "work"}

	if got := tuiResumeArgv(base, "Board", nil); !slices.Equal(got, []string{"bl", "-C", "/repo", "--workspace", "work", "tui", "--view", "Board"}) {
		t.Fatalf("board argv = %q", got)
	}
	if got := tuiResumeArgv(base, "-custom", []string{"source:eng", "-status:done"}); !slices.Equal(got, []string{"bl", "-C", "/repo", "--workspace", "work", "tui", "--view=-custom", "--", "source:eng", "-status:done"}) {
		t.Fatalf("negated query argv = %q", got)
	}
	if got := tuiResumeArgv([]string{"bl"}, "", nil); !slices.Equal(got, []string{"bl"}) {
		t.Fatalf("bare argv = %q", got)
	}
}
