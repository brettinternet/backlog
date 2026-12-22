package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/charmbracelet/x/term"
	urfave "github.com/urfave/cli/v3"

	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/git"
	"github.com/brettinternet/backlog/internal/history"
	"github.com/brettinternet/backlog/internal/itemjson"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/query"
	"github.com/brettinternet/backlog/internal/source"
	"github.com/brettinternet/backlog/internal/stats"
	"github.com/brettinternet/backlog/internal/textutil"
)

type readItem = itemjson.Summary

type readGroup struct {
	Value string     `json:"value"`
	Items []readItem `json:"items"`
	name  string     // provider display name of an opaque Value, for text only
}
type workspaceProject struct {
	ID   string `json:"id"`
	Root string `json:"root,omitempty"`
}

func workspaceProjects(cfg project.Config) []workspaceProject {
	if cfg.Workspace == nil {
		return nil
	}
	out := make([]workspaceProject, 0, len(cfg.Workspace.Projects))
	for _, p := range cfg.Workspace.Projects {
		out = append(out, workspaceProject{ID: p.Project.ID, Root: p.Discovery.ControlRoot})
	}
	return out
}

type listData struct {
	Groups   []readGroup        `json:"groups"`
	Projects []workspaceProject `json:"projects,omitempty"`
}
type nextExplanation = engine.NextExplanation
type nextData struct {
	Items        []readItem               `json:"items"`
	Summary      *engine.ReadinessSummary `json:"summary,omitempty"`
	Projects     []workspaceProject       `json:"projects,omitempty"`
	Explanations []nextExplanation        `json:"explanations,omitempty"`
	Waited       *bool                    `json:"waited,omitempty"`
	Reason       string                   `json:"reason,omitempty"`
	*engine.NextOutcome
}

func readCommands(directory *string, rawArgs []string, valueFlags map[string]bool, in io.Reader, out, errOut io.Writer) []*urfave.Command {
	load := func(ctx context.Context, cfg project.Config, archived bool, text string) (engine.ReadSnapshot, error) {
		snapshot, err := engine.LoadReads(ctx, cfg, archived, text)
		if err != nil {
			if auth := oauthCLIError(err); auth != nil {
				return snapshot, auth
			}
			return snapshot, &Error{Reason: "unavailable", Message: err.Error()}
		}
		for _, warning := range append(cfg.Discovery.Warnings, snapshot.Warnings...) {
			fmt.Fprintf(errOut, "bl: warning: %s\n", textutil.Line(warning))
		}
		for _, detected := range cfg.Discovery.Detected {
			fmt.Fprintf(errOut, "bl: detected %s (read-only); use bl import or an explicit source\n", textutil.Line(detected.Type))
		}
		return snapshot, nil
	}
	limitFlag := func(n int) urfave.Flag {
		return &urfave.IntFlag{Name: "n", Value: n, HideDefault: n == 0, Usage: "Print at most `N` items; 0 prints all"}
	}
	return []*urfave.Command{
		{Name: "ls", Aliases: []string{"list"}, Usage: "List items", ArgsUsage: "[QUERY]", Description: lsHelp, Flags: []urfave.Flag{
			&urfave.StringFlag{Name: "view", Usage: "Apply the saved view `NAME`"},
			&urfave.StringFlag{Name: "sort", Usage: "Sort by comma-separated `KEYS`; prefix - to reverse"},
			&urfave.StringFlag{Name: "group", Usage: "Group by `FIELD`"},
			limitFlag(0),
		}, Action: func(ctx context.Context, cmd *urfave.Command) error {
			if cmd.Int("n") < 0 {
				return &Error{Reason: "usage", Message: "-n must be nonnegative"}
			}
			cfg, err := loadBrowseConfig(cmd, *directory, false)
			if err != nil {
				return err
			}
			text := strings.Join(cmd.Args().Slice(), " ")
			if name := cmd.String("view"); name != "" {
				found := false
				for _, v := range cfg.Views {
					if v.Name == name {
						found = true
						text = v.Query + " " + text
						if v.Sort != "" {
							text += " sort:" + v.Sort
						}
						if v.Group != "" {
							text += " group:" + v.Group
						}
						break
					}
				}
				if !found {
					return &Error{Reason: "usage", Message: "unknown view " + name}
				}
			}
			if cmd.IsSet("sort") {
				text += " sort:" + cmd.String("sort")
			}
			if cmd.IsSet("group") {
				text += " group:" + cmd.String("group")
			}
			parsed, err := query.Parse(text, query.Options{})
			if err != nil {
				return &Error{Reason: "usage", Message: err.Error()}
			}
			open, archived := parsed.Scope()
			if open {
				text += " is:open"
			}
			s, err := load(ctx, cfg, archived, text)
			if err != nil {
				return err
			}
			q, err := s.Parse(text)
			if err != nil {
				return &Error{Reason: "usage", Message: err.Error()}
			}
			items := make([]model.Item, 0, len(s.Query.Items))
			for _, i := range s.Query.Items {
				if q.Match(i, s.Query, nil) {
					items = append(items, i)
				}
			}
			s.Query.Sort(items, q.Sort)
			if n := cmd.Int("n"); n > 0 && len(items) > n {
				items = items[:n]
			}
			data := listData{Groups: []readGroup{}, Projects: workspaceProjects(cfg)}
			groups := []query.Group{{Items: items}}
			if q.Group != "" && q.Group != "none" {
				groups = s.Query.Group(items, q.Group)
			}
			for _, g := range groups {
				group := readGroup{Value: g.Value, Items: []readItem{}, name: groupName(q.Group, g)}
				for _, i := range g.Items {
					group.Items = append(group.Items, itemjson.NewSummary(i))
				}
				data.Groups = append(data.Groups, group)
			}
			if cmd.Bool("json") {
				return success(out, "ls", data)
			}
			if len(items) == 0 {
				return writeEmpty(out, "No items.")
			}
			all := make([][]readItem, len(data.Groups))
			for n, g := range data.Groups {
				all[n] = g.Items
			}
			table := newItemTable(out, cfg, all...)
			for n, g := range data.Groups {
				if q.Group != "" && q.Group != "none" {
					value := cmp.Or(g.name, g.Value, "none")
					header := table.p.paint("1", textutil.Line(value)) + fmt.Sprintf(" (%d)", len(g.Items))
					if n > 0 {
						header = "\n" + header
					}
					if _, err := fmt.Fprintln(out, header); err != nil {
						return err
					}
				}
				if err := table.writeAll(g.Items); err != nil {
					return err
				}
			}
			return nil
		}},
		{Name: "stats", Usage: "Show read-only backlog stats", ArgsUsage: "[QUERY]", Description: statsHelp, Flags: []urfave.Flag{
			&urfave.StringFlag{Name: "since", Value: stats.DefaultSince, Usage: "Time window duration (e.g. 7d, 4w, 12w, 26w, 1y, 6mo)"},
		}, Action: func(ctx context.Context, cmd *urfave.Command) error {
			cfg, err := loadBrowseConfig(cmd, *directory, false)
			if err != nil {
				return err
			}
			text := strings.Join(cmd.Args().Slice(), " ")
			report, warnings, err := engine.LoadStats(ctx, cfg, text, cmd.String("since"), time.Now())
			if err != nil {
				if auth := oauthCLIError(err); auth != nil {
					return auth
				}
				return &Error{Reason: engine.ErrorReason(err), Message: engine.ErrorMessage(err)}
			}
			for _, warning := range append(cfg.Discovery.Warnings, warnings...) {
				fmt.Fprintf(errOut, "bl: warning: %s\n", textutil.Line(warning))
			}
			for _, detected := range cfg.Discovery.Detected {
				fmt.Fprintf(errOut, "bl: detected %s (read-only); use bl import or an explicit source\n", textutil.Line(detected.Type))
			}
			if cmd.Bool("json") {
				return success(out, "stats", report)
			}
			return writeStats(out, report)
		}},
		{Name: "show", Usage: "Show an item", ArgsUsage: "ID", Flags: []urfave.Flag{&urfave.StringFlag{Name: "section", Aliases: []string{"s"}, Usage: "Print only section `NAME`: description, criteria, dod, plan, notes, summary, or comments"}}, Action: func(ctx context.Context, cmd *urfave.Command) error {
			if cmd.Args().Len() != 1 {
				return &Error{Reason: "usage", Message: "show requires exactly one ID"}
			}
			section := cmd.String("section")
			if section != "" && !validSection(section) {
				return &Error{Reason: "usage", Message: "unknown section " + section}
			}
			cfg, err := loadConfig(cmd, *directory)
			if err != nil {
				return err
			}
			i, err := readOne(ctx, cfg, cmd.Args().First())
			if err != nil {
				return err
			}
			sections := itemjson.Sections(i)
			if section != "" {
				sections = map[string]string{section: sections[section]}
			}
			resource := ""
			c, _ := engine.Coordination(ctx)
			if c != nil {
				var e error
				if resource, e = c.Resource(i); e != nil && cmd.Bool("json") {
					return writeError(e)
				}
			}
			detail := itemjson.Detail{Resource: resource, Item: itemjson.NewSummary(i), Metadata: itemjson.Metadata(i), Sections: sections, Criteria: itemjson.Criteria(i.Criteria), DoD: itemjson.Criteria(i.DoD)}
			engine.ShowProof(ctx, cfg, i, &detail)
			if section == "" {
				detail.Claims, detail.ClaimsError = engine.ClaimHistory(ctx, c, resource)
				detail.Sessions, detail.SessionsError = engine.ItemSessions(ctx, cfg, i, detail.Claims)
			}
			if cmd.Bool("json") {
				return success(out, "show", detail)
			}
			if section != "" {
				return writeLine(out, sections[section])
			}
			return writeShow(out, cfg, i, detail)
		}},
		{Name: "history", Usage: "Show an item's history", ArgsUsage: "ID", Flags: []urfave.Flag{
			&urfave.IntFlag{Name: "limit", Aliases: []string{"n"}, Usage: "Print at most `N` entries; 0 prints all"},
			&urfave.StringFlag{Name: "cursor", Usage: "Start after entry `ID`"},
		}, Action: func(ctx context.Context, cmd *urfave.Command) error {
			if cmd.Args().Len() != 1 {
				return &Error{Reason: "usage", Message: "history requires exactly one ID"}
			}
			cfg, err := loadConfig(cmd, *directory)
			if err != nil {
				return err
			}
			i, err := readOne(ctx, cfg, cmd.Args().First())
			if err != nil {
				return err
			}
			c, _ := engine.Coordination(ctx)
			page, err := history.Load(ctx, cfg, c, i, engine.LinkedChanges(cfg, i.Ref), engine.LinkedReviews(cfg)).Page(cmd.String("cursor"), cmd.Int("limit"))
			if err != nil {
				return &Error{Reason: engine.ErrorReason(err), Message: engine.ErrorMessage(err)}
			}
			if cmd.Bool("json") {
				return success(out, "history", page)
			}
			return writeHistory(out, page)
		}},
		{Name: "changes", Usage: "Show an item's linked worktrees, branches, pull requests, and landed commits", ArgsUsage: "ID", Flags: []urfave.Flag{
			&urfave.BoolFlag{Name: "detail", Usage: "Add each open pull request's verdict and reasons, check timing, reviewers, and review threads"},
		}, Action: func(ctx context.Context, cmd *urfave.Command) error {
			if cmd.Args().Len() != 1 {
				return &Error{Reason: "usage", Message: "changes requires exactly one ID"}
			}
			cfg, err := loadConfig(cmd, *directory)
			if err != nil {
				return err
			}
			i, err := readOne(ctx, cfg, cmd.Args().First())
			if err != nil {
				return err
			}
			load := engine.ItemChanges
			if cmd.Bool("detail") {
				load = engine.ItemChangesDetail
			}
			result, err := load(ctx, cfg, i.Ref)
			if err != nil {
				return &Error{Reason: engine.ErrorReason(err), Message: engine.ErrorMessage(err)}
			}
			if cmd.Bool("json") {
				return success(out, "changes", result)
			}
			return writeChanges(out, result)
		}},
		{Name: "proof", Usage: "Show an item's proof of delivery", ArgsUsage: "ID [-- COMMAND [ARG...]]", Description: proofHelp, Action: func(ctx context.Context, cmd *urfave.Command) error {
			rawAfter, hasDashDash := dashDashArgs(rawArgs, valueFlags)
			args := cmd.Args().Slice()
			var runArgv []string
			if hasDashDash {
				if len(rawAfter) == 0 {
					return &Error{Reason: "usage", Message: "proof -- requires a command"}
				}
				if len(args) < len(rawAfter) {
					return &Error{Reason: "usage", Message: "proof requires an ID before -- COMMAND"}
				}
				runArgv = rawAfter
				args = args[:len(args)-len(rawAfter)]
			}
			if len(args) != 1 {
				return &Error{Reason: "usage", Message: "proof requires exactly one ID"}
			}
			cfg, err := loadConfig(cmd, *directory)
			if err != nil {
				return err
			}
			i, err := readOne(ctx, cfg, args[0])
			if err != nil {
				return err
			}
			var run *engine.ProofRun
			if hasDashDash {
				quoted, err := model.QuoteCommand(runArgv)
				if err != nil {
					return &Error{Reason: "rejected", Message: err.Error()}
				}
				preHead := git.Head(cfg.Discovery)
				if runErr := runEvidenceCommand(ctx, *directory, runArgv, quoted, errOut); runErr != nil {
					return runErr
				}
				stamp := git.CheckRunStamp(ctx, cfg.Discovery, projectItemDirs(cfg), preHead)
				run = &engine.ProofRun{Command: quoted, Commit: stamp.Commit, Reason: stamp.Reason}
			}
			result, err := engine.ItemProof(ctx, cfg, i)
			if err != nil {
				return &Error{Reason: engine.ErrorReason(err), Message: engine.ErrorMessage(err)}
			}
			if run != nil {
				result.Runs = append(result.Runs, *run)
			}
			if cmd.Bool("json") {
				return success(out, "proof", result)
			}
			return writeProof(out, result)
		}},
		{Name: "tour", Usage: "Store a CodeTour file (- reads stdin) for the linked change whose head is its ref, or print or remove the stored tours", ArgsUsage: "ID [FILE|-|CHANGE]", Flags: []urfave.Flag{&urfave.BoolFlag{Name: "remove", Usage: "Remove the tour stored for CHANGE, or for the only linked change with one"}}, Action: func(ctx context.Context, cmd *urfave.Command) error {
			if n := cmd.Args().Len(); n != 1 && n != 2 {
				return &Error{Reason: "usage", Message: "tour requires ID and an optional FILE or -, or with --remove an optional CHANGE"}
			}
			cfg, err := loadConfig(cmd, *directory)
			if err != nil {
				return err
			}
			id, err := itemID(ctx, cfg, cmd.Args().Get(0))
			if err != nil {
				return err
			}
			if cmd.Bool("remove") {
				result, err := engine.RemoveTour(ctx, cfg, id, cmd.Args().Get(1))
				if err != nil {
					return &Error{Reason: engine.ErrorReason(err), Message: engine.ErrorMessage(err)}
				}
				if cmd.Bool("json") {
					return success(out, "tour", result)
				}
				switch {
				case result.Removed:
					_, err = fmt.Fprintf(out, "Removed the tour for %s on %s.\n", result.Item, textutil.Line(result.Change))
				case result.Change != "":
					_, err = fmt.Fprintf(out, "No tour is stored for %s on %s.\n", result.Item, textutil.Line(result.Change))
				default:
					_, err = fmt.Fprintf(out, "No tour is stored for %s.\n", result.Item)
				}
				return err
			}
			if cmd.Args().Len() == 1 {
				result, err := engine.ReadTours(ctx, cfg, id)
				if err != nil {
					return &Error{Reason: engine.ErrorReason(err), Message: engine.ErrorMessage(err)}
				}
				if cmd.Bool("json") {
					return success(out, "tour", result)
				}
				return writeTours(out, result)
			}
			var result engine.TourResult
			if file := cmd.Args().Get(1); file == "-" {
				result, err = engine.StoreTourReader(ctx, cfg, id, in)
			} else {
				result, err = engine.StoreTourFile(ctx, cfg, id, file)
			}
			if err != nil {
				return &Error{Reason: engine.ErrorReason(err), Message: engine.ErrorMessage(err)}
			}
			if cmd.Bool("json") {
				return success(out, "tour", result)
			}
			_, err = fmt.Fprintf(out, "Stored a %d-step tour for %s on %s at %s.\n", result.Steps, result.Item, textutil.Line(result.Change), result.Ref[:7])
			return err
		}},
		{Name: "next", Usage: "Rank ready items", ArgsUsage: "[QUERY]", Flags: []urfave.Flag{
			limitFlag(1),
			&urfave.BoolFlag{Name: "explain", Usage: "Explain every included and excluded item"},
			&urfave.BoolFlag{Name: "claim", Usage: "Claim the top ready item for --session, resuming its claim first"},
			&urfave.BoolFlag{Name: "start", Usage: "Start the claimed item"},
			&urfave.BoolFlag{Name: "wait", Usage: "Block until a ready item appears, timeout elapses, or the backlog settles"},
			&urfave.DurationFlag{Name: "timeout", Usage: "Maximum `DURATION` to wait with --wait"},
			&urfave.DurationFlag{Name: "poll", Usage: "Poll `DURATION` for remote sources and fallback with --wait"},
			&urfave.BoolFlag{Name: "exit-when-settled", Usage: "Exit cleanly when no ready items or active claims remain (requires --wait)"},
		}, Action: func(ctx context.Context, cmd *urfave.Command) error {
			if cmd.Int("n") < 0 {
				return &Error{Reason: "usage", Message: "-n must be nonnegative"}
			}
			if !cmd.Bool("wait") {
				if cmd.IsSet("timeout") {
					return &Error{Reason: "usage", Message: "--timeout requires --wait"}
				}
				if cmd.IsSet("poll") {
					return &Error{Reason: "usage", Message: "--poll requires --wait"}
				}
				if cmd.Bool("exit-when-settled") {
					return &Error{Reason: "usage", Message: "--exit-when-settled requires --wait"}
				}
			}
			if cmd.IsSet("timeout") && cmd.Duration("timeout") <= 0 {
				return &Error{Reason: "usage", Message: "--timeout must be positive"}
			}
			if cmd.IsSet("poll") && cmd.Duration("poll") <= 0 {
				return &Error{Reason: "usage", Message: "--poll must be positive"}
			}
			cfg, err := loadBrowseConfig(cmd, *directory, false)
			if err != nil {
				return err
			}
			if cmd.Bool("start") && !cmd.Bool("claim") {
				return &Error{Reason: "usage", Message: "--start requires --claim"}
			}
			if cmd.Bool("wait") {
				result, err := engine.NextWait(ctx, cfg, engine.NextWaitOptions{
					Query:           strings.Join(cmd.Args().Slice(), " "),
					Limit:           cmd.Int("n"),
					Explain:         cmd.Bool("explain"),
					Claim:           cmd.Bool("claim"),
					Start:           cmd.Bool("start"),
					Timeout:         cmd.Duration("timeout"),
					Poll:            cmd.Duration("poll"),
					ExitWhenSettled: cmd.Bool("exit-when-settled"),
				})
				for _, warning := range append(cfg.Discovery.Warnings, result.Warnings...) {
					fmt.Fprintf(errOut, "bl: warning: %s\n", textutil.Line(warning))
				}
				for _, detected := range cfg.Discovery.Detected {
					fmt.Fprintf(errOut, "bl: detected %s (read-only); use bl import or an explicit source\n", textutil.Line(detected.Type))
				}
				waited := result.Waited
				summary := result.Summary
				data := nextData{
					Items:        []readItem{},
					Summary:      &summary,
					Projects:     workspaceProjects(cfg),
					Explanations: result.Explanations,
					Waited:       &waited,
					Reason:       string(result.Reason),
					NextOutcome:  result.NextOutcome,
				}
				for _, item := range result.Items {
					data.Items = append(data.Items, itemjson.NewSummary(item))
				}
				if err != nil {
					if auth := oauthCLIError(err); auth != nil {
						return auth
					}
					if cmd.Bool("claim") {
						return &Error{Reason: engine.ErrorReason(err), Message: engine.ErrorMessage(err), Data: data}
					}
					return &Error{Reason: engine.ErrorReason(err), Message: engine.ErrorMessage(err)}
				}
				if cmd.Bool("json") {
					return success(out, "next", data)
				}
				return writeNext(out, errOut, cfg, data)
			}
			if cmd.Bool("claim") {
				result, err := engine.NextClaim(ctx, cfg, engine.NextClaimOptions{Query: strings.Join(cmd.Args().Slice(), " "), Start: cmd.Bool("start"), Explain: cmd.Bool("explain")})
				data := nextData{Items: []readItem{}, Projects: workspaceProjects(cfg), Explanations: result.Explanations, NextOutcome: &result.NextOutcome}
				for _, item := range result.Items {
					data.Items = append(data.Items, itemjson.NewSummary(item))
				}
				if err != nil {
					return &Error{Reason: engine.ErrorReason(err), Message: engine.ErrorMessage(err), Data: data}
				}
				if cmd.Bool("json") {
					return success(out, "next", data)
				}
				return writeNext(out, errOut, cfg, data)
			}
			s, err := load(ctx, cfg, false, strings.Join(cmd.Args().Slice(), " "))
			if err != nil {
				return err
			}
			q, err := s.Parse(strings.Join(cmd.Args().Slice(), " "))
			if err != nil {
				return &Error{Reason: "usage", Message: err.Error()}
			}
			if len(q.Sort) > 0 || q.Group != "" {
				return &Error{Reason: "usage", Message: "next uses readiness ranking; sort and group are not supported"}
			}
			byRef := make(map[model.Ref]int, len(s.Query.Items))
			for n, i := range s.Query.Items {
				byRef[i.Ref] = n
			}
			summary := s.Ranking.Summary
			data := nextData{Items: []readItem{}, Summary: &summary, Projects: workspaceProjects(cfg)}
			for _, e := range s.Ranking.Items {
				i := s.Query.Items[byRef[e.Ref]]
				match := q.Match(i, s.Query, nil)
				included := e.Readiness == engine.Ready && match && (cmd.Int("n") == 0 || len(data.Items) < cmd.Int("n"))
				if included {
					data.Items = append(data.Items, itemjson.NewSummary(i))
				} else if e.Readiness == engine.Ready {
					code := "limit"
					if !match {
						code = "query"
					}
					e.Reasons = append(append([]engine.Reason{}, e.Reasons...), engine.Reason{Code: code})
				}
				if cmd.Bool("explain") {
					data.Explanations = append(data.Explanations, nextExplanation{Explanation: e, Included: included})
				}
			}
			if cmd.Bool("json") {
				return success(out, "next", data)
			}
			return writeNext(out, errOut, cfg, data)
		}},
	}
}

// duplicateFiles reports an ID stored by two files (active and archived) as
// ambiguous rather than unavailable; bl renumber accepts a path selector.
func duplicateFiles(err error) *Error {
	var refusal *source.Error
	if !errors.As(err, &refusal) || refusal.Reason != "duplicate-id" {
		return nil
	}
	return &Error{Reason: "usage", Message: "ambiguous ID " + refusal.Message + ": active and archived files share it; resolve with bl renumber"}
}

func validSection(s string) bool {
	for _, v := range strings.Fields("description criteria dod plan notes summary comments") {
		if s == v {
			return true
		}
	}
	return false
}
func writeLine(out io.Writer, s string) error {
	_, err := fmt.Fprintln(out, textutil.Sanitize(s))
	return err
}
func outputWidth(out io.Writer) int {
	if f, ok := out.(*os.File); ok && term.IsTerminal(f.Fd()) {
		if w, _, err := term.GetSize(f.Fd()); err == nil && w > 0 {
			return w
		}
	}
	return 80
}

// groupName is the provider display name of an opaque status, assignee or sprint group value.
func groupName(field string, g query.Group) string {
	if field != "status" && field != "assignee" && field != "sprint" {
		return ""
	}
	for _, i := range g.Items {
		if name := i.Names[g.Value]; name != "" {
			return name
		}
	}
	return ""
}

// itemID resolves "." to the item the invoking checkout's branch names,
// qualified by source (D19). Any other value is returned unchanged.
func itemID(ctx context.Context, cfg project.Config, value string) (string, error) {
	if value != "." {
		return value, nil
	}
	branch, items, err := engine.BranchItems(ctx, cfg)
	if e := duplicateFiles(err); e != nil {
		return "", e
	}
	if err != nil {
		if auth := oauthCLIError(err); auth != nil {
			return "", auth
		}
		return "", &Error{Reason: "unavailable", Message: err.Error()}
	}
	switch {
	case branch == "":
		return "", &Error{Reason: "not-found", Message: ". names no item: HEAD is detached"}
	case len(items) == 0:
		return "", &Error{Reason: "not-found", Message: ". names no item: branch " + branch + " links none", Details: map[string]any{"branch": branch}}
	case len(items) > 1:
		names := []string{}
		for _, i := range items {
			names = append(names, i.Ref.Source+":"+i.Ref.ID)
		}
		return "", &Error{Reason: "usage", Message: "ambiguous ID .; branch " + branch + " matches: " + strings.Join(names, ", "), Details: map[string]any{"branch": branch, "matches": names}}
	}
	return items[0].Ref.Source + ":" + items[0].Ref.ID, nil
}

// readOne reads the one item that id names, in full.
func readOne(ctx context.Context, cfg project.Config, id string) (model.Item, error) {
	id, err := itemID(ctx, cfg, id)
	if err != nil {
		return model.Item{}, err
	}
	matches, err := engine.ReadDetail(ctx, cfg, id)
	if e := duplicateFiles(err); e != nil {
		return model.Item{}, e
	}
	if err != nil {
		if auth := oauthCLIError(err); auth != nil {
			return model.Item{}, auth
		}
		return model.Item{}, &Error{Reason: "unavailable", Message: err.Error()}
	}
	if len(matches) == 0 {
		return model.Item{}, &Error{Reason: "not-found", Message: "item not found: " + id}
	}
	if len(matches) > 1 {
		names := []string{}
		for _, i := range matches {
			names = append(names, i.Ref.Source+":"+i.Ref.ID)
		}
		return model.Item{}, &Error{Reason: "usage", Message: "ambiguous ID; matches: " + strings.Join(names, ", "), Details: map[string]any{"matches": names}}
	}
	if err := engine.HiddenPull(ctx, cfg, matches[0]); err != nil {
		return model.Item{}, &Error{Reason: engine.ErrorReason(err), Message: engine.ErrorMessage(err)}
	}
	return matches[0], nil
}
