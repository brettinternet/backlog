package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	urfave "github.com/urfave/cli/v3"

	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/hooks"
	"github.com/brettinternet/backlog/internal/osc7577"
	"github.com/brettinternet/backlog/internal/query"
	"github.com/brettinternet/backlog/internal/textutil"
)

func eventsCommand(directory *string, args []string, out io.Writer) *urfave.Command {
	return &urfave.Command{Name: "events", Usage: "Print or follow project events", ArgsUsage: "[QUERY]", Category: categoryAutomation, Flags: []urfave.Flag{
		&urfave.BoolFlag{Name: "follow", Aliases: []string{"f"}, Usage: "Watch sources and stream new events"},
		&urfave.StringFlag{Name: "since", Usage: "Start from event `ID`, duration (e.g. 12h, 7d), RFC3339 timestamp, or YYYY-MM-DD date"},
	}, Action: func(ctx context.Context, cmd *urfave.Command) error {
		cfg, err := loadConfig(cmd, *directory)
		if err != nil {
			return err
		}
		q, err := query.Parse(strings.Join(cmd.Args().Slice(), " "), query.Options{Hook: true})
		if err != nil {
			return &Error{Reason: "usage", Message: err.Error()}
		}
		since, err := hooks.ParseSince(cmd.String("since"), time.Now())
		if err != nil {
			return &Error{Reason: "usage", Message: err.Error()}
		}
		if _, err = engine.LoadReads(ctx, cfg, false); err != nil {
			if auth := oauthCLIError(err); auth != nil {
				return auth
			}
			return &Error{Reason: "unavailable", Message: err.Error()}
		}
		match := engine.EventMatcher(cfg, q)
		emit := func(runCtx context.Context) error {
			page, err := engine.ReadEventsSince(runCtx, cfg, since, time.Now(), match, 0)
			if err != nil {
				return writeError(err)
			}
			if page.Cursor != "" {
				since = hooks.Since{Cursor: page.Cursor}
			}
			if !cmd.Bool("follow") && cmd.Bool("json") {
				return success(out, "events", struct {
					Events []hooks.Event `json:"events"`
				}{page.Events})
			}
			for _, e := range page.Events {
				if cmd.Bool("follow") && cmd.Bool("json") {
					err = success(out, "events", struct {
						Event hooks.Event `json:"event"`
					}{e})
				} else {
					_, err = fmt.Fprintf(out, "%s %s %s\n", e.ID, textutil.Line(e.Type), textutil.Line(e.Ref))
				}
				if err != nil {
					return err
				}
			}
			return nil
		}
		if !cmd.Bool("follow") {
			return emit(ctx)
		}
		followCtx, stopHangup := watchHangup(ctx)
		defer stopHangup()
		var reporter *osc7577.Reporter
		var resumeArgv []string
		var resumeDir string
		continued := make(chan struct{}, 1)
		if !cmd.Bool("json") && terminal(out) {
			var restoreToken func()
			reporter, restoreToken = osc7577.FromEnv()
			defer restoreToken()
			if reporter.Enabled() {
				resumeArgv, resumeDir = eventsFollowResumeSpec(resolveResumeCommand(args), cmd, *directory, slices.Clone(cmd.Args().Slice()))
			}
		}
		store, err := engine.OpenProjectStore(followCtx, cfg)
		if err != nil {
			return err
		}
		defer store.Close()
		if reporter.Enabled() {
			if seq := reporter.Report(resumeArgv, resumeDir); seq != "" {
				_, _ = io.WriteString(out, seq)
			}
			stopContinue := watchContinue(followCtx, func() {
				select {
				case continued <- struct{}{}:
				default:
				}
			})
			defer stopContinue()
		}
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for {
			if err = emit(followCtx); err != nil {
				if followCtx.Err() != nil {
					if errors.Is(context.Cause(ctx), ErrUserInterrupt) {
						if seq := reporter.Clear(); seq != "" {
							_, _ = io.WriteString(out, seq)
						}
					}
					return nil
				}
				return err
			}
			select {
			case <-continued:
				if seq := reporter.Report(resumeArgv, resumeDir); seq != "" {
					_, _ = io.WriteString(out, seq)
				}
			case <-followCtx.Done():
				if errors.Is(context.Cause(ctx), ErrUserInterrupt) {
					if seq := reporter.Clear(); seq != "" {
						_, _ = io.WriteString(out, seq)
					}
				}
				return nil
			case <-ticker.C:
			}
		}
	}}
}
