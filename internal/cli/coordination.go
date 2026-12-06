package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/model"
	urfave "github.com/urfave/cli/v3"
)

type heartbeatData struct {
	Outcomes []engine.HeartbeatOutcome `json:"outcomes"`
}

func heartbeatSessions(cmd *urfave.Command) []string {
	var sessions []string
	if root := cmd.Root(); root != nil && root != cmd && root.IsSet("session") {
		sessions = append(sessions, root.String("session"))
	}
	if slices.Contains(cmd.LocalFlagNames(), "session") {
		sessions = append(sessions, cmd.StringSlice("session")...)
	}
	return sessions
}

func claimCommands(directory *string, in io.Reader, out, errOut io.Writer) []*urfave.Command {
	commands := []*urfave.Command{}
	for _, c := range [][3]string{
		{"claim", "Claim an item for this session", "ID"},
		{"release", "Release this session's claim on an item", "ID"},
		{"heartbeat", "Renew this session's claim, or keep renewing it while COMMAND runs", "[-- COMMAND [ARGS...]]"},
	} {
		command := &urfave.Command{Name: c[0], Usage: c[1], ArgsUsage: c[2], Category: categoryCoordination, Action: func(ctx context.Context, cmd *urfave.Command) error {
			if cmd.Name != "heartbeat" && cmd.Args().Len() != 1 {
				return writeUsage(cmd.Name + " requires exactly one ID")
			}
			var sessions []string
			if cmd.Name == "heartbeat" {
				sessions = heartbeatSessions(cmd)
				if len(sessions) > 1 && cmd.Args().Len() != 0 {
					return writeUsage("heartbeat with multiple --session flags does not accept a command")
				}
			}
			cfg, err := loadConfig(cmd, *directory)
			if err != nil {
				return err
			}
			var result model.ClaimResult
			var label string
			if cmd.Name == "heartbeat" {
				if len(sessions) > 1 {
					return runMultiHeartbeat(ctx, cmd, sessions, out)
				}
				if len(sessions) == 1 && sessions[0] != "" {
					coord, caller := engine.Coordination(ctx)
					caller.Session = sessions[0]
					ctx = engine.WithCoordination(ctx, coord, caller)
				}
				result = engine.Heartbeat(ctx)
				if result.Reason == "" && cmd.Args().Len() != 0 {
					return renewWhile(ctx, result.ExpiresAt, cmd.Args().Slice(), in, out, errOut)
				}
			} else {
				item, e := writeItem(ctx, cfg, cmd.Args().First())
				if e != nil {
					return e
				}
				label = refsFor(cfg).ref(item.Ref, item.Ref.Source) + " "
				if cmd.Name == "claim" {
					result = engine.ClaimItem(ctx, item)
				} else {
					result = engine.ReleaseItem(ctx, item)
				}
			}
			if result.Reason != "" {
				return &Error{Reason: result.Reason, Message: result.Message, Data: result}
			}
			if cmd.Bool("json") {
				return success(out, cmd.Name, result)
			}
			text := label + string(result.Outcome)
			if !result.ExpiresAt.IsZero() {
				text += " until " + result.ExpiresAt.Local().Format(time.DateTime)
			}
			return writeLine(out, text)
		}}
		if c[0] == "heartbeat" {
			// Session IDs are opaque strings, so a comma must not split one --session into several.
			command.DisableSliceFlagSeparator = true
			command.Flags = []urfave.Flag{
				&urfave.StringSliceFlag{Name: "session", Usage: "Coordinate as session `ID` (repeatable without -- COMMAND; default: $BL_SESSION, then $WORKLEASE_SESSION_ID)"},
			}
		}
		commands = append(commands, command)
	}
	commands = append(commands, &urfave.Command{
		Name:      "transfer",
		Usage:     "Transfer this session's claim on an item to another session",
		ArgsUsage: "ID",
		Category:  categoryCoordination,
		Flags: []urfave.Flag{
			&urfave.StringFlag{Name: "to-session", Usage: "Destination session ID"},
			&urfave.StringFlag{Name: "to-agent", Usage: "Destination agent kind (defaults to current claim's agent)"},
		},
		Action: func(ctx context.Context, cmd *urfave.Command) error {
			if cmd.Args().Len() != 1 {
				return writeUsage("transfer requires exactly one ID")
			}
			toSession := strings.TrimSpace(cmd.String("to-session"))
			if toSession == "" {
				return writeUsage("transfer requires --to-session")
			}
			cfg, err := loadConfig(cmd, *directory)
			if err != nil {
				return err
			}
			item, e := writeItem(ctx, cfg, cmd.Args().First())
			if e != nil {
				return e
			}
			label := refsFor(cfg).ref(item.Ref, item.Ref.Source) + " "
			result := engine.TransferItem(ctx, item, toSession, cmd.String("to-agent"))
			if result.Reason != "" {
				return &Error{Reason: result.Reason, Message: result.Message, Data: result}
			}
			if cmd.Bool("json") {
				return success(out, cmd.Name, result)
			}
			text := label + string(result.Outcome) + " to " + toSession
			if !result.ExpiresAt.IsZero() {
				text += " until " + result.ExpiresAt.Local().Format(time.DateTime)
			}
			return writeLine(out, text)
		},
	})
	return commands
}

func runMultiHeartbeat(ctx context.Context, cmd *urfave.Command, sessions []string, out io.Writer) error {
	outcomes := engine.HeartbeatSessions(ctx, sessions)
	data := heartbeatData{Outcomes: outcomes}
	var first *Error
	for _, o := range outcomes {
		if o.Reason != "" && first == nil {
			first = &Error{Reason: o.Reason, Message: o.Message}
		}
		if !cmd.Bool("json") {
			line := o.Session + ": "
			if o.Reason != "" {
				line += o.Message
			} else {
				line += string(o.Outcome)
				if !o.ExpiresAt.IsZero() {
					line += " until " + o.ExpiresAt.Local().Format(time.DateTime)
				}
			}
			if err := writeLine(out, line); err != nil {
				return err
			}
		}
	}
	if first != nil {
		first.Data = data
		return first
	}
	if cmd.Bool("json") {
		return success(out, cmd.Name, data)
	}
	return nil
}

// exitStatus carries a child's exit code through Run without an error message.
type exitStatus int

func (e exitStatus) Error() string { return "exit status " + strconv.Itoa(int(e)) }

// renewWhile runs argv and renews the claim at half its remaining lease until
// argv exits, so a long blocking command cannot outlive the claim. A failed
// renewal warns and retries sooner; once the lease has lapsed it stops renewing.
// The child is never stopped for a renewal failure.
func renewWhile(ctx context.Context, expires time.Time, argv []string, in io.Reader, out, errOut io.Writer) error {
	child := exec.CommandContext(ctx, argv[0], argv[1:]...)
	child.Stdin, child.Stdout, child.Stderr = in, out, errOut
	child.Cancel = func() error { return child.Process.Signal(os.Interrupt) }
	child.WaitDelay = 10 * time.Second
	if err := child.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- child.Wait() }()
	renewing := true
	for {
		var tick <-chan time.Time
		if renewing && ctx.Err() == nil {
			tick = time.After(max(time.Until(expires)/2, time.Second))
		}
		select {
		case err := <-done:
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
					return exitStatus(128 + int(status.Signal()))
				}
				return exitStatus(exit.ExitCode())
			}
			return err
		case <-tick:
			result := engine.Heartbeat(ctx)
			if result.Reason == "" {
				expires = result.ExpiresAt
				continue
			}
			fmt.Fprintf(errOut, "bl: warning: heartbeat failed: %s\n", result.Message)
			if time.Now().After(expires) {
				fmt.Fprintln(errOut, "bl: warning: claim lapsed; no longer renewing")
				renewing = false
			}
		}
	}
}
