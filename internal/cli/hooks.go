package cli

import (
	"context"
	"fmt"
	"io"
	"strings"

	urfave "github.com/urfave/cli/v3"

	"github.com/brettinternet/backlog/internal/hooks"
)

func hooksCommand(directory *string, out io.Writer) *urfave.Command {
	return &urfave.Command{Name: "hooks", Usage: "Re-run event hooks", Category: categoryAutomation, Commands: []*urfave.Command{{
		Name: "rerun", Usage: "Re-run a failed, timed-out, or refused after hook for an event", ArgsUsage: "EVENT_ID NAME",
		Flags: []urfave.Flag{&urfave.BoolFlag{Name: "dry-run", Usage: "Show argv and chained hooks without running anything"}},
		Action: func(ctx context.Context, cmd *urfave.Command) error {
			if cmd.Args().Len() != 2 {
				return writeUsage("hooks rerun requires EVENT_ID NAME")
			}
			cfg, err := loadConfig(cmd, *directory)
			if err != nil {
				return err
			}
			eventID, name := cmd.Args().Get(0), cmd.Args().Get(1)
			if cmd.Bool("dry-run") {
				preview, err := hooks.PreviewRerun(ctx, cfg, eventID, name, *directory)
				if err != nil {
					return writeError(err)
				}
				if cmd.Bool("json") {
					return success(out, "hooks rerun", preview)
				}
				chained := "none"
				if len(preview.Chained) > 0 {
					chained = strings.Join(preview.Chained, ", ")
				}
				return writeLine(out, fmt.Sprintf("argv:    %s\ncwd:     %s\nenv:     %s\nchained: %s", quoteArgv(preview.Argv), preview.CWD, strings.Join(preview.Env, " "), chained))
			}
			result, err := hooks.Rerun(ctx, cfg, eventID, name, *directory)
			if err != nil {
				return writeError(err)
			}
			if result.Event.Outcome != "ok" {
				msg := fmt.Sprintf("hook %s %s", result.Event.Name, result.Event.Outcome)
				if result.Message != "" {
					msg += ": " + result.Message
				}
				return &Error{Reason: "rejected", Message: msg}
			}
			if cmd.Bool("json") {
				return success(out, "hooks rerun", result)
			}
			return writeLine(out, fmt.Sprintf("%s %s (%s)", result.Event.Name, result.Event.Outcome, result.Event.ID))
		},
	}, {
		Name: "run", Usage: "Run hooks for appended event IDs", ArgsUsage: "EVENT_ID...", Hidden: true,
		Action: func(ctx context.Context, cmd *urfave.Command) error {
			ids := cmd.Args().Slice()
			if len(ids) == 0 {
				return writeUsage("hooks run requires at least one event ID")
			}
			cfg, err := loadConfig(cmd, *directory)
			if err != nil {
				return err
			}
			if err := hooks.RunEvents(ctx, cfg, ids, *directory); err != nil {
				return &Error{Reason: "unavailable", Message: fmt.Sprintf("hook runner: %v", err)}
			}
			return nil
		},
	}, {
		Name: "action", Usage: "Execute a prepared detached action", ArgsUsage: "HANDOFF", Hidden: true,
		Action: func(ctx context.Context, cmd *urfave.Command) error {
			if cmd.Args().Len() != 1 {
				return writeUsage("hooks action requires a handoff")
			}
			invocation, err := hooks.ReadActionInvocation(cmd.Args().First())
			if err != nil {
				return err
			}
			cfg, err := loadConfig(cmd, *directory)
			if err != nil {
				return err
			}
			_, err = hooks.RunAction(ctx, cfg, invocation, nil, nil)
			return err
		},
	}}}
}
