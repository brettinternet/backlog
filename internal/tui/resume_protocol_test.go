package tui

import (
	"reflect"
	"slices"
	"testing"

	tea "charm.land/bubbletea/v2"
)

func collectRawStrings(cmd tea.Cmd) []string {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	if raw, ok := msg.(tea.RawMsg); ok {
		if s, ok := raw.Msg.(string); ok {
			return []string{s}
		}
		return nil
	}
	// Handle both tea.BatchMsg and Bubble Tea's unexported sequenceMsg.
	v := reflect.ValueOf(msg)
	if v.IsValid() && v.Kind() == reflect.Slice {
		var out []string
		for i := range v.Len() {
			if c, ok := v.Index(i).Interface().(tea.Cmd); ok {
				out = append(out, collectRawStrings(c)...)
			}
		}
		return out
	}
	return nil
}

// Catches missing or out-of-order OSC 7577 reports on TUI init, view switch,
// rapid tab switching, suspend resume, or attached child return, spurious
// reports on detached actions or navigation, or UserQuit failing to distinguish
// explicit user quit from external signals.
func TestResumeProtocolTriggersAndUserQuit(t *testing.T) {
	t.Parallel()
	m := New(Options{
		ResumeReport: func(view string) string {
			return "\x1b]7577;view=" + view + "\x1b\\"
		},
	})
	if m.UserQuit() {
		t.Fatal("fresh model should not be UserQuit")
	}

	// Init queues resumeInitMsg which emits the initial view report.
	next, cmd := m.Update(resumeInitMsg{})
	m = next.(Model)
	if got := collectRawStrings(cmd); !slices.Equal(got, []string{"\x1b]7577;view=Next\x1b\\"}) {
		t.Fatalf("Init raw = %v", got)
	}
	next, _ = m.Update(resumeSentMsg{})
	m = next.(Model)

	// Non-view key must not re-report.
	next, cmd = m.Update(tea.KeyPressMsg{Code: 'j', Text: "j"})
	m = next.(Model)
	if got := collectRawStrings(cmd); len(got) != 0 {
		t.Fatalf("navigation re-reported: %v", got)
	}

	// Switching view (gt) emits the new view; rapid switches while in flight
	// coalesce and flush in order once resumeSentMsg lands.
	next, _ = m.Update(tea.KeyPressMsg{Code: 'g', Text: "g"})
	m = next.(Model)
	next, cmd = m.Update(tea.KeyPressMsg{Code: 't', Text: "t"})
	m = next.(Model)
	if got := collectRawStrings(cmd); !slices.Equal(got, []string{"\x1b]7577;view=Active\x1b\\"}) {
		t.Fatalf("gt raw = %v", got)
	}
	next, _ = m.Update(tea.KeyPressMsg{Code: 'g', Text: "g"})
	m = next.(Model)
	next, cmd = m.Update(tea.KeyPressMsg{Code: 't', Text: "t"})
	m = next.(Model)
	if got := collectRawStrings(cmd); len(got) != 0 {
		t.Fatalf("in-flight switch emitted concurrently: %v", got)
	}
	next, cmd = m.Update(resumeSentMsg{})
	m = next.(Model)
	if got := collectRawStrings(cmd); !slices.Equal(got, []string{"\x1b]7577;view=Mine\x1b\\"}) {
		t.Fatalf("coalesced flush raw = %v", got)
	}
	next, _ = m.Update(resumeSentMsg{})
	m = next.(Model)

	// Returning from suspend (SIGCONT) or $EDITOR or attached action must re-report.
	for _, msg := range []tea.Msg{
		tea.ResumeMsg{},
		editFinishedMsg{},
		actionFinishedMsg{message: "ok", attached: true},
	} {
		next, cmd = m.Update(msg)
		m = next.(Model)
		if got := collectRawStrings(cmd); !slices.Equal(got, []string{"\x1b]7577;view=Mine\x1b\\"}) {
			t.Fatalf("%T raw = %v", msg, got)
		}
		next, _ = m.Update(resumeSentMsg{})
		m = next.(Model)
	}

	// Detached action completion never owned the terminal, so it must not re-report.
	next, cmd = m.Update(actionFinishedMsg{message: "started", attached: false})
	m = next.(Model)
	if got := collectRawStrings(cmd); len(got) != 0 {
		t.Fatalf("detached action re-reported: %v", got)
	}

	// Explicit user quit sets UserQuit and emits tea.Quit without re-reporting.
	for _, key := range []tea.KeyPressMsg{
		{Code: 'q', Text: "q"},
		{Code: 'c', Mod: tea.ModCtrl},
	} {
		qModel := m
		next, cmd := qModel.Update(key)
		if !next.(Model).UserQuit() {
			t.Fatalf("%v did not mark UserQuit", key)
		}
		if got := collectRawStrings(cmd); len(got) != 0 {
			t.Fatalf("%v emitted raw sequence on quit: %v", key, got)
		}
	}
}
