//go:build unix

package tui

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/stats"
	"github.com/brettinternet/backlog/internal/testkit"
	"github.com/brettinternet/backlog/internal/tui/ptytest"
)

// AC6 PTY verification: real 80x24 PTY under NO_COLOR and high contrast.
func TestStatsPTY80Columns(t *testing.T) {
	if os.Getenv("BL_TUI_STATS_PTY_HELPER") == "1" {
		noColor := os.Getenv("NO_COLOR") != ""
		highContrast := os.Getenv("BL_HIGH_CONTRAST") == "1"
		r := fullMockupReport()
		now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		worker := engine.NewStatsWorkerWithPanels(context.Background(), project.Config{}, func() time.Time { return now }, engine.StatsPanels{
			Flow:     func(context.Context) (stats.FlowPanel, error) { return r.Flow, nil },
			Reviews:  func(context.Context) (stats.ReviewsPanel, error) { return r.Reviews, nil },
			Activity: func(context.Context) (stats.ActivityPanel, error) { return r.Activity, nil },
			Agents:   func(context.Context) (stats.AgentsPanel, error) { return r.Agents, nil },
		})
		defer worker.Close()
		m := New(Options{
			Context:      context.Background(),
			Stats:        worker,
			NoColor:      noColor,
			HighContrast: highContrast,
			Views: []project.SavedView{{
				ID:         "user:Stats",
				ViewConfig: project.ViewConfig{Name: "Stats", Query: "assignee:me is:open", Layout: "stats"},
			}},
			View: "Stats",
		})
		m.snapshot = &engine.Snapshot{Generation: 1}
		m.requestStats()
		p := tea.NewProgram(m)
		if _, err := p.Run(); err != nil {
			os.Exit(2)
		}
		return
	}

	for _, tc := range []struct {
		name string
		env  []string
	}{
		{"no-color", []string{"NO_COLOR=1"}},
		{"high-contrast", []string{"BL_HIGH_CONTRAST=1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testkit.Isolate(t)
			cmd := exec.Command(os.Args[0], "-test.run=^TestStatsPTY80Columns$")
			cmd.Env = append(os.Environ(), "BL_TUI_STATS_PTY_HELPER=1")
			cmd.Env = append(cmd.Env, tc.env...)
			session, err := ptytest.Start(cmd, 80, 24)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := session.Close(); err != nil {
					t.Error(err)
				}
			}()
			if err := session.WaitFor("Flow · assignee:me", 5*time.Second); err != nil {
				t.Fatalf("missing Flow header: %v", err)
			}
			if err := session.WaitFor("stats · 4w", 5*time.Second); err != nil {
				t.Fatalf("missing status bar window: %v", err)
			}
			if _, err := session.KeyToOutput("=", "stats · 12w", 5*time.Second); err != nil {
				t.Fatalf("window cycle failed: %v", err)
			}
			// Scroll to bottom and verify Agents panel is visible.
			if _, err := session.KeyToOutput("G", "Agents · this host (studio)", 5*time.Second); err != nil {
				t.Fatalf("scroll to bottom failed: %v", err)
			}
			_ = session.Write("q")
			_ = session.WaitExit(3 * time.Second)
		})
	}
}
