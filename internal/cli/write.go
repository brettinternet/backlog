package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/brettinternet/backlog/internal/editor"
	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/format"
	"github.com/brettinternet/backlog/internal/git"
	"github.com/brettinternet/backlog/internal/itemjson"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/query"
	"github.com/brettinternet/backlog/internal/source"
	urfave "github.com/urfave/cli/v3"
)

type writeOutcome struct {
	ID         string                   `json:"id"`
	Item       *readItem                `json:"item,omitempty"`
	Error      *Error                   `json:"error,omitempty"`
	Transition *engine.TransitionResult `json:"transition,omitempty"`
	// TourRequest asks for tours of the item's changes under tours.mode
	// suggest (design.md D43).
	TourRequest string `json:"tourRequest,omitempty"`
	// EvidenceRequest asks for current evidence under evidence.mode suggest
	// (design.md D49).
	EvidenceRequest string     `json:"evidenceRequest,omitempty"`
	Stamp           *git.Stamp `json:"stamp,omitempty"`
}

// handoffData reports a recorded handoff: its event and, under
// history.handoff: comment, whether the comment was posted or unsupported.
type handoffData struct {
	ID      string    `json:"id"`
	Event   string    `json:"event"`
	Comment string    `json:"comment,omitempty"`
	Item    *readItem `json:"item,omitempty"`
}
type writeData struct {
	Outcomes []writeOutcome `json:"outcomes"`
}

func writeError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	e = &Error{Reason: engine.ErrorReason(err), Message: engine.ErrorMessage(err)}
	if created := engine.ErrorCreated(err); created != "" {
		e.Details = map[string]any{"created": created}
	}
	if matches := engine.ErrorMatches(err); matches != nil {
		e.Details = map[string]any{"matches": matches}
	}
	return e
}
func writeUsage(message string) error { return &Error{Reason: "usage", Message: message} }

// WriteOptionNames reports the actual flags on CLI write commands for adapter parity checks.
func WriteOptionNames() map[string][]string {
	commands := writeCommands(new(string), nil, nil, strings.NewReader(""), io.Discard, io.Discard)
	out := make(map[string][]string, len(commands))
	for _, command := range commands {
		for _, flag := range command.Flags {
			out[command.Name] = append(out[command.Name], flag.Names()[0])
		}
	}
	return out
}

var sectionNames = map[string]string{"description": "Description", "criteria": "Acceptance criteria", "dod": "Definition of done", "plan": "Plan", "notes": "Notes", "summary": "Summary"}

func writeCommands(directory *string, rawArgs []string, valueFlags map[string]bool, in io.Reader, out, errOut io.Writer) []*urfave.Command {
	flag := func() []urfave.Flag {
		return []urfave.Flag{&urfave.StringFlag{Name: "if-version", Usage: "Fail unless the item is still at `VERSION`"}}
	}
	body := func(text string) (string, error) {
		if text != "-" {
			return text, nil
		}
		data, err := io.ReadAll(in)
		return string(data), err
	}
	batchWithStamp := func(ctx context.Context, cmd *urfave.Command, cfg project.Config, ids []string, changes []model.Mutation, stamp *git.Stamp) error {
		if len(ids) == 0 {
			return writeUsage(cmd.Name + " requires an ID")
		}
		if cmd.IsSet("if-version") && (len(ids) != 1 || cmd.String("if-version") == "") {
			return writeUsage("--if-version requires exactly one ID and a nonempty version")
		}
		if cfg.Coordination.Enabled() && len(ids) > 1 {
			_, category, changes := engine.StatusTarget(cfg, model.Mutation{Op: model.Batch, Changes: changes})
			if changes && category == model.Active {
				return writeUsage("coordination refuses multi-item activation")
			}
		}
		data := writeData{Outcomes: []writeOutcome{}}
		var first *Error
		for _, id := range ids {
			if resolved, err := itemID(ctx, cfg, id); err == nil {
				id = resolved
			}
			var transition engine.TransitionResult
			ctx := engine.WithTransitionResult(ctx, &transition)
			item, err := writeItem(ctx, cfg, id)
			changes := changes
			if err == nil {
				changes, err = resolveChanges(ctx, cfg, item.Ref.Source, changes)
			}
			if err == nil && (cmd.Name == "start" || cmd.Name == "done") {
				category := map[string]model.StatusCategory{"start": model.Active, "done": model.Done}[cmd.Name]
				var status string
				status, err = engine.WorkflowStatus(ctx, cfg, item, category)
				changes = []model.Mutation{{Op: model.Set, Field: "status", Value: status}}
			}
			if err == nil {
				version := item.Version
				if cmd.IsSet("if-version") {
					version = cmd.String("if-version")
				}
				m := model.Mutation{Op: model.Batch, Changes: changes, Ref: item.Ref, ExpectedVersion: version}
				if len(changes) == 1 {
					m = changes[0]
					m.Ref = item.Ref
					m.ExpectedVersion = version
				}
				m.Confirmed = cmd.Name == "set" && cmd.Bool("yes")
				item, err = engine.ApplyWrite(ctx, cfg, m)
			}
			outcome := writeOutcome{ID: id}
			if transition.Status != "" {
				outcome.Transition = &transition
			}
			if transition.Status == "written" {
				summary := itemjson.NewSummary(item)
				outcome.Item = &summary
			}
			if err != nil {
				outcome.Error = writeError(err)
				if first == nil {
					first = outcome.Error
				}
			} else {
				summary := itemjson.NewSummary(item)
				outcome.Item = &summary
				outcome.Stamp = stamp
				if cmd.Name == "done" {
					outcome.TourRequest = engine.TourSuggestion(ctx, cfg, item.Ref)
					outcome.EvidenceRequest = engine.EvidenceSuggestion(ctx, cfg, item)
				}
			}
			data.Outcomes = append(data.Outcomes, outcome)
		}
		if !cmd.Bool("json") {
			written := []readItem{}
			for _, r := range data.Outcomes {
				if r.Item != nil {
					written = append(written, *r.Item)
				}
			}
			table := newItemTable(out, cfg, written)
			for _, r := range data.Outcomes {
				if r.Error == nil {
					if err := table.write(*r.Item); err != nil {
						return err
					}
					if r.TourRequest != "" {
						fmt.Fprintln(errOut, "bl: "+r.TourRequest)
					}
					if r.EvidenceRequest != "" {
						fmt.Fprintln(errOut, "bl: "+r.EvidenceRequest)
					}
					warnStampOmitted(errOut, r.Stamp)
				} else if len(data.Outcomes) > 1 {
					// A single failure is reported once, on stderr.
					if err := writeLine(out, r.ID+": "+r.Error.Message); err != nil {
						return err
					}
				}
			}
		}
		if first != nil {
			failure := *first
			failure.Data = data
			return &failure
		}
		if cmd.Bool("json") {
			return success(out, cmd.Name, data)
		}
		return nil
	}
	batch := func(ctx context.Context, cmd *urfave.Command, cfg project.Config, ids []string, changes []model.Mutation) error {
		return batchWithStamp(ctx, cmd, cfg, ids, changes, nil)
	}
	commands := []*urfave.Command{}
	// Criteria are prose, so a comma must not split one --ac into several.
	commands = append(commands, &urfave.Command{Name: "new", Aliases: []string{"create"}, Usage: "Create an item", ArgsUsage: "TITLE [TOKENS...]", Description: newHelp, DisableSliceFlagSeparator: true, Flags: append([]urfave.Flag{
		&urfave.StringFlag{Name: "status", Aliases: []string{"s"}, Usage: "Create in status `KEY`, such as draft"},
		&urfave.StringFlag{Name: "body", Aliases: []string{"b"}, Usage: "Set the description to `TEXT`; - reads stdin"},
		&urfave.StringSliceFlag{Name: "ac", Usage: "Add the acceptance criterion `TEXT`"},
		&urfave.StringSliceFlag{Name: "ref", Usage: "Add the reference `URL`, such as a pull request to adopt"},
		&urfave.StringFlag{Name: "source", Usage: "Create in source `ID` (default: defaults.source, else the only source that can create)"},
		&urfave.StringFlag{Name: "sprint", Usage: "Add to sprint `VALUE`: current, next, or a name or key (Linear)"},
		&urfave.StringFlag{Name: "due", Usage: "Set the due date to `DATE`: YYYY-MM-DD, today, tomorrow, mon..sun, +Nd, +Nw, or none"},
		&urfave.BoolFlag{Name: "force", Usage: "Create even when an open item has the same title"},
	}, flag()...), Action: func(ctx context.Context, cmd *urfave.Command) error {
		if !cmd.Args().Present() {
			return writeUsage("new requires a title")
		}
		cfg, err := loadConfig(cmd, *directory)
		if err != nil {
			return err
		}
		// @me needs the target source, so QuickAdd may resolve it first.
		sourceID := ""
		resolve := func(token string) (string, error) {
			var err error
			sourceID, err = engine.CreateSource(ctx, cfg, cmd.String("source"), token, nil)
			return cfg.Identities()[sourceID], err
		}
		item, err := query.QuickAdd(strings.Join(cmd.Args().Slice(), " "), resolve)
		if err != nil {
			return writeUsage(engine.ErrorMessage(err))
		}
		if sourceID == "" {
			if _, err := resolve(item.Ref.Source); err != nil {
				return writeError(err)
			}
		}
		item.Ref.Source = sourceID
		if !cmd.Bool("force") {
			if err := engine.DuplicateTitle(ctx, cfg, sourceID, item.Title); err != nil {
				return writeError(err)
			}
		}
		engine.ApplyCreateDefaults(cfg, sourceID, &item)
		for _, c := range cmd.StringSlice("ac") {
			if strings.TrimSpace(c) == "" || strings.ContainsAny(c, "\r\n") {
				return writeUsage("--ac requires nonempty single-line text")
			}
			item.Criteria = append(item.Criteria, model.Criterion{Text: c})
		}
		for _, r := range cmd.StringSlice("ref") {
			if strings.TrimSpace(r) == "" || strings.ContainsAny(r, "\r\n") {
				return writeUsage("--ref requires nonempty single-line text")
			}
			item.Refs = append(item.Refs, r)
		}
		item.Description, err = body(cmd.String("body"))
		if err != nil {
			return err
		}
		item.Status = cmd.String("status")
		item.Sprint = cmd.String("sprint")
		item.Due = cmd.String("due")
		for _, s := range cfg.Statuses {
			if item.Status == "" && s.Category == "todo" {
				item.Status = s.Key
			}
		}
		if item.Status == "" && len(cfg.Statuses) > 0 {
			item.Status = cfg.Statuses[0].Key
		}
		if item.Parent != nil {
			parent, err := ResolveRef(ctx, cfg, sourceID, *item.Parent)
			if err != nil {
				return err
			}
			item.Parent = &parent
		}
		// A missing or ambiguous blocker is stored as written but leaves the
		// item unknown, so say so now rather than only in bl check.
		var unresolved []model.Ref
		for n, ref := range item.BlockedBy {
			resolved, found, err := resolveRef(ctx, cfg, sourceID, ref)
			if err != nil {
				return err
			}
			if !found {
				unresolved = append(unresolved, resolved)
			}
			item.BlockedBy[n] = resolved
		}
		item, err = engine.ApplyWrite(ctx, cfg, model.Mutation{Op: model.Create, Ref: model.Ref{Source: sourceID}, Item: &item, ExpectedVersion: cmd.String("if-version")})
		if err != nil {
			return writeError(err)
		}
		for _, ref := range unresolved {
			fmt.Fprintf(errOut, "bl: warning: blocker %s matches no single item; qualify it as source:ID\n", refs{}.ref(ref, sourceID))
		}
		if cmd.Bool("json") {
			return success(out, "new", itemjson.NewSummary(item))
		}
		return writeItemRow(out, cfg, itemjson.NewSummary(item))
	}})
	commands = append(commands, &urfave.Command{Name: "set", Usage: "Set item fields", ArgsUsage: "ID... FIELD=VALUE...", Description: setHelp, Flags: append(flag(), &urfave.BoolFlag{Name: "yes", Usage: "Confirm provider assignee replacement"}), Action: func(ctx context.Context, cmd *urfave.Command) error {
		ids := []string{}
		changes := []model.Mutation{}
		for _, arg := range cmd.Args().Slice() {
			if !strings.Contains(arg, "=") {
				if len(changes) > 0 {
					return writeUsage("IDs must precede field assignments")
				}
				ids = append(ids, arg)
				continue
			}
			field, value, _ := strings.Cut(arg, "=")
			op := model.Set
			if strings.HasSuffix(field, "+") {
				op = model.Add
				field = strings.TrimSuffix(field, "+")
			} else if strings.HasSuffix(field, "-") {
				op = model.Remove
				field = strings.TrimSuffix(field, "-")
			}
			switch field {
			case "label":
				field = "labels"
			case "assignee":
				field = "assignees"
			}
			if !engine.ListField(field) {
				changes = append(changes, model.Mutation{Op: op, Field: field, Value: value})
				continue
			}
			values := []string{}
			if value != "" {
				values = strings.Split(value, ",")
			}
			if op == model.Set {
				changes = append(changes, model.Mutation{Op: op, Field: field, Value: values})
				continue
			}
			for _, entry := range values {
				changes = append(changes, model.Mutation{Op: op, Field: field, Value: entry})
			}
		}
		if len(changes) == 0 {
			return writeUsage("set requires field assignments")
		}
		cfg, err := loadConfig(cmd, *directory)
		if err != nil {
			return err
		}
		return batch(ctx, cmd, cfg, ids, changes)
	}})
	commands = append(commands, &urfave.Command{Name: "move", Usage: "Reorder items by rank", ArgsUsage: "ID... (--before X | --after X)", Description: moveHelp, Flags: append([]urfave.Flag{&urfave.StringFlag{Name: "before", Usage: "Place the items just before `ID`"}, &urfave.StringFlag{Name: "after", Usage: "Place the items just after `ID`"}}, flag()...), Action: func(ctx context.Context, cmd *urfave.Command) error {
		ids := cmd.Args().Slice()
		if len(ids) == 0 || cmd.String("before") == "" == (cmd.String("after") == "") {
			return writeUsage("move requires IDs and one of --before ID or --after ID")
		}
		if cmd.IsSet("if-version") && (len(ids) != 1 || cmd.String("if-version") == "") {
			return writeUsage("--if-version requires exactly one ID and a nonempty version")
		}
		cfg, err := loadConfig(cmd, *directory)
		if err != nil {
			return err
		}
		target, err := writeItem(ctx, cfg, cmp.Or(cmd.String("before"), cmd.String("after")))
		if err != nil {
			return err
		}
		moving := make([]model.Item, len(ids))
		for n, id := range ids {
			if moving[n], err = writeItem(ctx, cfg, id); err != nil {
				return err
			}
		}
		if cmd.IsSet("if-version") {
			moving[0].Version = cmd.String("if-version")
		}
		placed, err := engine.Move(ctx, cfg, moving, target, cmd.String("after") != "")
		data := writeData{Outcomes: []writeOutcome{}}
		for _, item := range placed {
			summary := itemjson.NewSummary(item)
			data.Outcomes = append(data.Outcomes, writeOutcome{ID: item.Ref.ID, Item: &summary})
		}
		if err != nil {
			failure := writeError(err)
			if len(placed) > 0 {
				failure.Data = data
			}
			return failure
		}
		if cmd.Bool("json") {
			return success(out, cmd.Name, data)
		}
		written := make([]readItem, len(data.Outcomes))
		for n, r := range data.Outcomes {
			written[n] = *r.Item
		}
		table := newItemTable(out, cfg, written)
		for _, r := range written {
			if err := table.write(r); err != nil {
				return err
			}
		}
		return nil
	}})
	transitions := map[string]*urfave.Command{}
	for name, usage := range map[string][2]string{
		"start":     {"Move an item to the workflow start status", "ID"},
		"done":      {"Move an item to the workflow done status", "ID"},
		"archive":   {"Move items to the archive", "ID..."},
		"unarchive": {"Restore archived items", "ID..."},
	} {
		transitions[name] = &urfave.Command{Name: name, Usage: usage[0], ArgsUsage: usage[1], Flags: flag(), Action: func(ctx context.Context, cmd *urfave.Command) error {
			ids := cmd.Args().Slice()
			if (cmd.Name == "start" || cmd.Name == "done") && len(ids) != 1 {
				return writeUsage(cmd.Name + " requires exactly one ID")
			}
			cfg, err := loadConfig(cmd, *directory)
			if err != nil {
				return err
			}
			// batch resolves start and done per item source.
			return batch(ctx, cmd, cfg, ids, []model.Mutation{{Op: model.Operation(cmd.Name)}})
		}}
	}
	commands = append(commands, transitions["start"], transitions["done"])
	for _, name := range []string{"note", "comment"} {
		flags := flag()
		usage := "Append to an item's notes"
		if name == "comment" {
			flags = append([]urfave.Flag{&urfave.StringFlag{Name: "author", Usage: "Comment as `NAME` (default: me.default; provider items use the account user)"}}, flags...)
			usage = "Comment on an item"
		}
		commands = append(commands, &urfave.Command{Name: name, Usage: usage, ArgsUsage: "ID TEXT|-", Flags: flags, Action: func(ctx context.Context, cmd *urfave.Command) error {
			args := cmd.Args().Slice()
			if len(args) < 2 {
				return writeUsage(cmd.Name + " requires ID and TEXT or -")
			}
			text, err := body(strings.Join(args[1:], " "))
			if err != nil {
				return err
			}
			if strings.TrimSpace(text) == "" {
				return writeUsage("text must not be empty")
			}
			cfg, err := loadConfig(cmd, *directory)
			if err != nil {
				return err
			}
			m := model.Mutation{Op: model.AppendNote, Text: text}
			if cmd.Name == "comment" {
				// The target source decides the author; see engine.CommentAuthor.
				m = model.Mutation{Op: model.AppendComment, Comment: model.Comment{Author: cmd.String("author"), Body: text, Time: time.Now()}}
			}
			return batch(ctx, cmd, cfg, args[:1], []model.Mutation{m})
		}})
	}
	commands = append(commands, &urfave.Command{Name: "handoff", Usage: "Record this session's handoff for an item", ArgsUsage: "ID TEXT|-", Flags: flag(), Action: func(ctx context.Context, cmd *urfave.Command) error {
		args := cmd.Args().Slice()
		if len(args) < 2 {
			return writeUsage("handoff requires ID and TEXT or -")
		}
		if cmd.IsSet("if-version") && cmd.String("if-version") == "" {
			return writeUsage("--if-version must not be empty")
		}
		text, err := body(strings.Join(args[1:], " "))
		if err != nil {
			return err
		}
		if text = strings.TrimSpace(text); text == "" {
			return writeUsage("text must not be empty")
		}
		if len(text) > engine.HandoffLimit {
			return &Error{Reason: "invalid-value", Message: fmt.Sprintf("handoff exceeds %d bytes", engine.HandoffLimit)}
		}
		cfg, err := loadConfig(cmd, *directory)
		if err != nil {
			return err
		}
		if args[0], err = itemID(ctx, cfg, args[0]); err != nil {
			return err
		}
		item, err := writeItem(ctx, cfg, args[0])
		if err != nil {
			return err
		}
		version := item.Version
		if cmd.IsSet("if-version") {
			version = cmd.String("if-version")
		}
		result, err := engine.RecordHandoff(ctx, cfg, item, version, text)
		data := handoffData{ID: args[0], Event: result.Event, Comment: result.Comment}
		if result.Event != "" {
			summary := itemjson.NewSummary(result.Item)
			data.Item = &summary
		}
		if err != nil {
			failure := writeError(err)
			// An unknown-outcome comment still recorded the handoff.
			if result.Event != "" {
				failure.Data = data
			}
			return failure
		}
		if cmd.Bool("json") {
			return success(out, cmd.Name, data)
		}
		line := refsFor(cfg).ref(item.Ref, item.Ref.Source) + " handoff recorded"
		if result.Comment != "" {
			line += "; comment " + result.Comment
		}
		return writeLine(out, line)
	}})
	commands = append(commands, &urfave.Command{Name: "ac", Usage: "Check, uncheck, add, reword, or remove acceptance criteria or definition of done", ArgsUsage: "ID (check|uncheck N... [-- COMMAND [ARG...]] | add TEXT | set N TEXT | rm N)", Description: acHelp, Flags: append([]urfave.Flag{&urfave.StringFlag{Name: "evidence", Aliases: []string{"e"}, Usage: "Record `TEXT` as evidence (or note with -- COMMAND) when checking"}, &urfave.BoolFlag{Name: "dod", Usage: "Change definition-of-done items instead of acceptance criteria"}}, flag()...), Action: func(ctx context.Context, cmd *urfave.Command) error {
		rawAfter, hasDashDash := dashDashArgs(rawArgs, valueFlags)
		args := cmd.Args().Slice()
		var runArgv []string
		if hasDashDash {
			if len(rawAfter) == 0 {
				return writeUsage("ac -- requires a command")
			}
			if len(args) < len(rawAfter) {
				return writeUsage("ac requires ID, check, index, and -- COMMAND")
			}
			runArgv = rawAfter
			args = args[:len(args)-len(rawAfter)]
		}
		if len(args) < 3 {
			return writeUsage("ac requires ID, check|uncheck|add|set|rm, and text or index")
		}
		ops := map[string]model.Operation{"check": model.CheckCriterion, "uncheck": model.UncheckCriterion, "add": model.AddCriterion, "set": model.SetCriterion, "rm": model.RemoveCriterion}
		op, ok := ops[args[1]]
		if !ok {
			return writeUsage("ac operation must be check, uncheck, add, set, or rm")
		}
		if hasDashDash && op != model.CheckCriterion {
			return writeUsage("-- COMMAND requires ac check")
		}
		if cmd.IsSet("evidence") {
			ev := cmd.String("evidence")
			if op != model.CheckCriterion || strings.TrimSpace(ev) == "" || strings.ContainsAny(ev, "\r\n") {
				return writeUsage("--evidence requires check with nonempty single-line text")
			}
			if !hasDashDash && len(args) != 3 {
				return writeUsage("--evidence requires check with exactly one index and nonempty single-line text")
			}
		}
		if cmd.IsSet("if-version") && cmd.String("if-version") == "" {
			return writeUsage("--if-version requires exactly one ID and a nonempty version")
		}
		section := "Acceptance criteria"
		if cmd.Bool("dod") {
			section = "Definition of done"
		}
		changes := []model.Mutation{}
		if op == model.SetCriterion {
			n, err := strconv.Atoi(args[2])
			text := strings.Join(args[3:], " ")
			if len(args) < 4 || err != nil || n < 1 {
				return writeUsage("ac set takes one positive index and text")
			}
			if strings.TrimSpace(text) == "" || strings.ContainsAny(text, "\r\n") {
				return writeUsage("criterion must be nonempty and single-line")
			}
			changes = append(changes, model.Mutation{Op: op, Section: section, Index: n, Text: text})
		} else if op == model.AddCriterion {
			text := strings.Join(args[2:], " ")
			if strings.TrimSpace(text) == "" || strings.ContainsAny(text, "\r\n") {
				return writeUsage("criterion must be nonempty and single-line")
			}
			changes = append(changes, model.Mutation{Op: op, Section: section, Text: text})
		} else {
			if op == model.RemoveCriterion && len(args) != 3 {
				return writeUsage("ac rm takes one index")
			}
			for _, raw := range args[2:] {
				n, err := strconv.Atoi(raw)
				if err != nil || n < 1 {
					return writeUsage("criterion indices must be positive integers")
				}
				changes = append(changes, model.Mutation{Op: op, Section: section, Index: n})
			}
		}
		cfg, err := loadConfig(cmd, *directory)
		if err != nil {
			return err
		}
		if hasDashDash {
			quoted, err := model.QuoteCommand(runArgv)
			if err != nil {
				return &Error{Reason: "rejected", Message: err.Error()}
			}
			id := args[0]
			if resolved, err := itemID(ctx, cfg, id); err == nil {
				id = resolved
			}
			item, err := writeItem(ctx, cfg, id)
			if err != nil {
				return writeError(err)
			}
			if cmd.IsSet("if-version") && cmd.String("if-version") != item.Version {
				return &Error{Reason: "conflict", Message: "expected version does not match current content"}
			}
			checkMut := model.Mutation{Op: model.Batch, Ref: item.Ref, Changes: changes}
			if len(changes) == 1 {
				checkMut = changes[0]
				checkMut.Ref = item.Ref
			}
			if err := engine.ValidateWrite(ctx, cfg, checkMut); err != nil {
				return writeError(err)
			}
			entries := item.Criteria
			if cmd.Bool("dod") {
				entries = item.DoD
			}
			for _, m := range changes {
				if m.Index < 1 || m.Index > len(entries) {
					return &Error{Reason: "rejected", Message: fmt.Sprintf("criterion index %d out of range (1..%d)", m.Index, len(entries))}
				}
			}
			preHead := git.Head(cfg.Discovery)
			if runErr := runEvidenceCommand(ctx, *directory, runArgv, quoted, errOut); runErr != nil {
				return runErr
			}
			stamp := git.CheckRunStamp(ctx, cfg.Discovery, projectItemDirs(cfg), preHead)
			ev := model.FormatRanEvidence(stamp.Commit, quoted, cmd.String("evidence"))
			for i := range changes {
				changes[i].Evidence = &ev
			}
			return batchWithStamp(ctx, cmd, cfg, args[:1], changes, &stamp)
		}
		if op == model.CheckCriterion && cmd.IsSet("evidence") {
			stamp := git.CheckStamp(ctx, cfg.Discovery, projectItemDirs(cfg))
			ev := model.FormatClaimedEvidence(stamp.Commit, cmd.String("evidence"))
			changes[0].Evidence = &ev
			return batchWithStamp(ctx, cmd, cfg, args[:1], changes, &stamp)
		}
		return batch(ctx, cmd, cfg, args[:1], changes)
	}})
	commands = append(commands, &urfave.Command{Name: "edit", Usage: "Edit an item in $EDITOR, or replace a section with --text", ArgsUsage: "ID", Flags: append([]urfave.Flag{&urfave.StringFlag{Name: "section", Aliases: []string{"s"}, Usage: "Edit only section `NAME`: description, criteria, dod, plan, notes, or summary"}, &urfave.StringFlag{Name: "text", Usage: "Replace the section with `TEXT` (- reads stdin) instead of opening $EDITOR"}}, flag()...), Action: func(ctx context.Context, cmd *urfave.Command) error {
		if cmd.Args().Len() != 1 {
			return writeUsage("edit requires exactly one ID")
		}
		if cmd.IsSet("if-version") && cmd.String("if-version") == "" {
			return writeUsage("--if-version must not be empty")
		}
		section := cmd.String("section")
		if section != "" && (!validSection(section) || section == "comments") {
			return writeUsage("editable sections: description criteria dod plan notes summary; comments are append-only")
		}
		if cmd.IsSet("text") && section == "" {
			return writeUsage("--text requires --section")
		}
		cfg, err := loadConfig(cmd, *directory)
		if err != nil {
			return err
		}
		item, err := writeItem(ctx, cfg, cmd.Args().First())
		if err != nil {
			return err
		}
		version := item.Version
		if cmd.IsSet("if-version") && cmd.String("if-version") != version {
			return &Error{Reason: "conflict", Message: "expected version does not match current content"}
		}
		var content []byte
		providerSection := false
		for _, configured := range cfg.Sources {
			if configured.ID == item.Ref.Source && configured.Type == "backlog-md" {
				if cfg.ReadOnlySources[configured.ID] {
					return &Error{Reason: "unavailable", Message: "detected Backlog.md source is read-only; configure it first"}
				}
				providerSection = section != ""
			}
		}
		if cmd.IsSet("text") {
			text, err := body(cmd.String("text"))
			if err != nil {
				return err
			}
			item, err = engine.ApplyWrite(ctx, cfg, model.Mutation{Op: model.ReplaceSection, Ref: item.Ref, ExpectedVersion: version, Section: sectionNames[section], Text: text})
			if err != nil {
				return writeError(err)
			}
			if cmd.Bool("json") {
				return success(out, "edit", itemjson.NewSummary(item))
			}
			return writeItemRow(out, cfg, itemjson.NewSummary(item))
		}
		if providerSection {
			content = []byte(itemjson.Sections(item)[section] + "\n")
		} else {
			original, err := readNativeBytes(cfg, item)
			if err != nil {
				return writeError(err)
			}
			// Bind the editor buffer to the bytes actually read, not an earlier lookup.
			doc, err := format.Parse(original)
			if err != nil {
				return writeError(err)
			}
			if doc.Version() != version {
				return &Error{Reason: "conflict", Message: "item changed before opening editor"}
			}
			content = original
			if section != "" {
				content = []byte(doc.SectionText(sectionNames[section]) + "\n")
			}
		}
		file, err := os.CreateTemp("", "bl-edit-*.md")
		if err != nil {
			return err
		}
		path := file.Name()
		_, err = file.Write(content)
		closeErr := file.Close()
		if err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		retain := func(err error) error {
			e := writeError(err)
			e.Message += "; edited buffer retained at " + path
			e.Details = map[string]any{"editedPath": path}
			return e
		}
		process, err := editor.Command(ctx, path)
		if err != nil {
			return retain(err)
		}
		process.Dir = *directory
		process.Stdin = in
		process.Stdout = errOut
		process.Stderr = errOut
		if err = process.Run(); err != nil {
			return retain(err)
		}
		edited, err := os.ReadFile(path)
		if err != nil {
			return retain(err)
		}
		if string(edited) == string(content) {
			_ = os.Remove(path)
			if cmd.Bool("json") {
				return success(out, "edit", itemjson.NewSummary(item))
			}
			return writeLine(out, refsFor(cfg).ref(item.Ref, item.Ref.Source)+" unchanged")
		}
		m := model.Mutation{Op: model.Restore, Ref: item.Ref, ExpectedVersion: version, Original: edited}
		if section != "" {
			m.Op = model.ReplaceSection
			m.Section = sectionNames[section]
			m.Text = string(edited)
		}
		item, err = engine.ApplyWrite(ctx, cfg, m)
		if err != nil {
			return retain(err)
		}
		_ = os.Remove(path)
		if cmd.Bool("json") {
			return success(out, "edit", itemjson.NewSummary(item))
		}
		return writeItemRow(out, cfg, itemjson.NewSummary(item))
	}})
	return append(commands, transitions["archive"], transitions["unarchive"])
}

// ResolveRef expands ID shorthand in a reference written to an item of
// sourceID: an existing item keeps its stored ID, an unqualified ref found only
// in another native source is qualified, and a missing numeric ID takes the
// source's prefix (dangling refs are allowed).
func ResolveRef(ctx context.Context, cfg project.Config, sourceID string, ref model.Ref) (model.Ref, error) {
	resolved, _, err := resolveRef(ctx, cfg, sourceID, ref)
	return resolved, err
}

func resolveRef(ctx context.Context, cfg project.Config, sourceID string, ref model.Ref) (model.Ref, bool, error) {
	if ref.Source == "" && ref.ID == "." {
		id, err := itemID(ctx, cfg, ref.ID)
		if err != nil {
			return ref, false, err
		}
		ref.Source, ref.ID, _ = strings.Cut(id, ":")
	}
	resolved, found, err := engine.ResolveRef(ctx, cfg, sourceID, ref)
	if e := duplicateFiles(err); e != nil {
		return ref, false, e
	}
	if err != nil {
		return ref, false, writeError(err)
	}
	return resolved, found, nil
}

// resolveChanges expands reference shorthand in set mutations for one item.
func resolveChanges(ctx context.Context, cfg project.Config, sourceID string, changes []model.Mutation) ([]model.Mutation, error) {
	changes = slices.Clone(changes)
	for n, m := range changes {
		switch m.Field {
		case "parent", "duplicate_of", "blocked_by", "related":
		default:
			continue
		}
		switch value := m.Value.(type) {
		case string:
			id, err := itemID(ctx, cfg, value)
			if err != nil {
				return nil, err
			}
			changes[n].Value = id
		case []string:
			values := make([]string, len(value))
			for k, raw := range value {
				id, err := itemID(ctx, cfg, raw)
				if err != nil {
					return nil, err
				}
				values[k] = id
			}
			changes[n].Value = values
		}
	}
	resolved, err := engine.ResolveChanges(ctx, cfg, sourceID, changes)
	if err != nil {
		return nil, writeError(err)
	}
	return resolved, nil
}

func writeItem(ctx context.Context, cfg project.Config, id string) (model.Item, error) {
	id, err := itemID(ctx, cfg, id)
	if err != nil {
		return model.Item{}, err
	}
	matches, err := engine.ReadDetail(ctx, cfg, id)
	if e := duplicateFiles(err); e != nil {
		return model.Item{}, e
	}
	if err != nil {
		return model.Item{}, writeError(err)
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
	return matches[0], nil
}

// Whole-file editing is native-only. Never derive a path from user-supplied ID.
func readNativeBytes(cfg project.Config, item model.Item) ([]byte, error) {
	for _, c := range cfg.Sources {
		if c.ID == item.Ref.Source && c.Type == "native" {
			root := c.Path
			if !filepath.IsAbs(root) {
				root = filepath.Join(cfg.Discovery.ControlRoot, root)
			}
			for _, dir := range []string{root, filepath.Join(root, "archive")} {
				path := filepath.Join(dir, item.Ref.ID+".md")
				info, err := os.Lstat(path)
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err != nil {
					return nil, err
				}
				if !info.Mode().IsRegular() {
					return nil, fmt.Errorf("item is not a regular file")
				}
				return os.ReadFile(path)
			}
			return nil, source.Refuse("not-found", item.Ref.ID)
		}
	}
	return nil, fmt.Errorf("whole-file editing requires a native source")
}
