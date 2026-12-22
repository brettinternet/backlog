// Package cli adapts bl operations to human and machine output.
package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/term"
	urfave "github.com/urfave/cli/v3"

	"github.com/brettinternet/backlog/internal/autocommit"
	"github.com/brettinternet/backlog/internal/changes"
	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/history"
	"github.com/brettinternet/backlog/internal/hooks"
	"github.com/brettinternet/backlog/internal/mcp"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/oauth"
	"github.com/brettinternet/backlog/internal/osc7577"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/query"
	"github.com/brettinternet/backlog/internal/textutil"
	"github.com/brettinternet/backlog/internal/tour"
	"github.com/brettinternet/backlog/internal/tui"
)

type BuildInfo struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	Go        string `json:"go"`
	BuildTime string `json:"build_time"`
}

// Run owns streams and exit codes; the framework must never exit the process.
// Help and version do not load configuration.
func Run(ctx context.Context, args []string, build BuildInfo, in io.Reader, out, errOut io.Writer) int {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	build.Go = runtime.Version()
	command := "bl"
	var directory string
	version := func(_ context.Context, cmd *urfave.Command) error {
		command = "version"
		if cmd.Bool("json") {
			return success(out, command, build)
		}
		details := make([]string, 0, 2)
		if build.Commit != "" && build.Commit != "unknown" {
			commit := build.Commit
			if len(commit) > 7 {
				commit = commit[:7]
			}
			details = append(details, commit)
		}
		if build.BuildTime != "" {
			details = append(details, "built "+build.BuildTime)
		}
		label := build.Version
		if len(details) > 0 {
			label += " (" + strings.Join(details, ", ") + ")"
		}
		_, err := fmt.Fprintf(out, "bl %s\n", label)
		return err
	}
	showConfig := func(_ context.Context, cmd *urfave.Command) error {
		cfg, err := loadConfig(cmd, directory)
		if err != nil {
			return err
		}
		effective := effectiveChanges(cfg)
		if cmd.Bool("json") {
			return success(out, "config show", struct {
				project.Config
				Changes   configChanges `json:"changes"`
				Directory string        `json:"directory"`
			}{cfg, effective, directory})
		}
		_, err = fmt.Fprintf(out, "Directory: %s\nControl root: %s\nProject: %s (host-local: %t)\nUser config: %s\nState: %s\nCache: %s\nui.highContrast: %t (%s)\n",
			directory, cfg.Discovery.ControlRoot, cfg.Project.ID, cfg.HostLocal, cfg.Paths.ConfigFile, cfg.Paths.StateDir, cfg.Paths.CacheDir, cfg.UI.HighContrast, cfg.Provenance["ui.highContrast"].Layer)
		if err != nil {
			return err
		}
		for _, f := range effective.Forges {
			line := fmt.Sprintf("Forge: %s %s on %s, account %s, %s", f.Type, f.Repo, f.Host, cmp.Or(f.Account, "none"), map[bool]string{true: "implicit", false: "explicit"}[f.Implicit])
			if f.Error != "" {
				line += " (" + f.Error + ")"
			}
			if err := writeLine(out, line); err != nil {
				return err
			}
		}
		if effective.Reason != "" {
			line := "Forges: none: " + effective.Reason
			if effective.Fix != "" {
				line += "\nFix: " + effective.Fix
			}
			if err := writeLine(out, line); err != nil {
				return err
			}
		}
		settings, err := json.MarshalIndent(cfg.Settings, "", "  ")
		if err != nil {
			return err
		}
		if err := writeLine(out, string(settings)); err != nil {
			return err
		}
		keys := make([]string, 0, len(cfg.Provenance))
		for key := range cfg.Provenance {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			p := cfg.Provenance[key]
			if err := writeLine(out, fmt.Sprintf("%s: %s (%s:%d)", key, p.Layer, p.File, p.Line)); err != nil {
				return err
			}
		}
		for _, entry := range cfg.Privileged {
			if err := writeLine(out, fmt.Sprintf("%s trusted: %t", entry.Key, entry.Trusted)); err != nil {
				return err
			}
		}
		for _, warning := range cfg.Discovery.Warnings {
			fmt.Fprintf(errOut, "bl: warning: %s\n", warning)
		}
		for _, source := range cfg.Discovery.Detected {
			fmt.Fprintf(out, "Detected %s: %s (read-only; use bl import or an explicit source)\n", source.Type, source.Path)
		}
		return nil
	}
	openTUI := func(ctx context.Context, cmd *urfave.Command) error {
		if cmd.Bool("json") {
			return &Error{Reason: "usage", Message: "the TUI does not support --json; use bl --json version or bl --json config show"}
		}
		filter := strings.Join(cmd.Args().Slice(), " ")
		if q, err := query.Parse(filter, query.Options{}); err != nil {
			return &Error{Reason: "usage", Message: err.Error()}
		} else if len(q.Sort) > 0 || q.Group != "" {
			return &Error{Reason: "usage", Message: "the TUI query filters only; tabs set sort and group"}
		}
		if !terminal(in) || !terminal(out) {
			return &Error{Reason: "unavailable", Message: "the TUI requires terminal stdin and stdout; use bl --help"}
		}
		cfg, err := loadBrowseConfig(cmd, directory, true)
		if err != nil {
			return err
		}
		if name := cmd.String("view"); name != "" && !tui.HasView(cfg.SavedViews, name) {
			return &Error{Reason: "usage", Message: "unknown view " + name}
		}
		if err := tui.ValidateKeys(cfg.Keys, cfg.Actions...); err != nil {
			return &Error{Reason: "invalid-config", Message: err.Error()}
		}
		reporter, restoreToken := osc7577.FromEnv()
		defer restoreToken()
		// A person needs no session setup and may hold many claims: each item
		// has its own stable session, so reopening anywhere resumes every claim
		// (design.md D39).
		if c, caller := engine.Coordination(ctx); caller.Session == "" {
			caller.Session, caller.PerItem = "tui", true
			ctx = engine.WithCoordination(ctx, c, caller)
		}
		defer tui.ConfigureRuntime()()
		// While the TUI owns the terminal, warnings go to its status line; the quit
		// flush runs after it exits and prints to stderr.
		var program atomic.Pointer[tea.Program]
		commits := autocommit.New(2*time.Second, "", func(message string) {
			if p := program.Load(); p != nil {
				p.Send(tui.NoticeMsg("Warning: " + message))
				return
			}
			fmt.Fprintln(errOut, "bl: warning: "+message)
		})
		defer commits.Close()
		tuiCtx, stopHangup := watchHangup(ctx)
		defer stopHangup()
		session, cancel := context.WithCancel(autocommit.WithSession(engine.WithEventOrigin(tuiCtx, "tui"), commits))
		defer cancel()
		var resumeReport func(string) string
		if reporter.Enabled() {
			baseArgv, cwd := tuiResumeSpec(resolveResumeCommand(args), cmd, cfg, directory)
			queryArgs := slices.Clone(cmd.Args().Slice())
			resumeReport = func(view string) string {
				return reporter.Report(tuiResumeArgv(baseArgv, view, queryArgs), cwd)
			}
		}
		store, err := engine.OpenProjectStore(session, cfg)
		if err != nil {
			return &Error{Reason: "unavailable", Message: err.Error()}
		}
		defer store.Close()
		projector := engine.NewProjector(session, cfg)
		defer projector.Close()
		statsWorker := engine.NewStatsWorker(session, cfg)
		defer statsWorker.Close()
		snapshots, unsubscribe := store.Subscribe()
		defer unsubscribe()
		sources := make([]string, 0, len(cfg.Sources))
		for _, s := range cfg.Sources {
			sources = append(sources, s.ID)
		}
		restored, warning := tui.LoadSession(cfg)
		createSource := ""
		if len(cfg.Sources) == 1 {
			createSource = cfg.Sources[0].ID
		}
		trustWarning := ""
		if len(cfg.Untrusted()) > 0 {
			trustWarning = "Untrusted project config · bl trust --show"
		} else if len(cfg.Discovery.Detected) > 0 {
			trustWarning = "Read-only · configure sources in backlog.yaml"
		}
		workspaceScope := cmd.String("workspace") != ""
		if cfg.Workspace != nil {
			discovery, _ := project.Discover(directory)
			workspaceScope = workspaceScope || discovery.CheckoutRoot == ""
		}
		app := tui.New(tui.Options{
			Workspace: &cfg, WorkspaceScope: workspaceScope,
			Automation:   &cfg,
			TrustWarning: trustWarning,
			CreateSource: createSource,
			ValidateItem: func(item model.Item) error {
				p, _ := cfg.SourceProject(item.Ref.Source)
				return engine.ValidateItem(p, item)
			},
			ResolveRef: func(ctx context.Context, source string, ref model.Ref) (model.Ref, error) {
				return ResolveRef(ctx, cfg, source, ref)
			},
			DuplicateTitle: func(ctx context.Context, source, title string) error {
				return engine.DuplicateTitle(ctx, cfg, source, title)
			},
			NativeBytes: func(_ context.Context, item model.Item) ([]byte, error) {
				p, local := cfg.SourceProject(item.Ref.Source)
				item.Ref.Source = local
				return readNativeBytes(p, item)
			},
			NativeSource: func(id string) bool {
				for _, s := range cfg.Sources {
					if s.ID == id {
						return s.Type == "native"
					}
				}
				return false
			},
			EditorDir: directory,
			Views:     cfg.SavedViews, Filter: filter, View: cmd.String("view"), Session: restored, Warning: warning, Keys: cfg.Keys,
			GoToItems: func(ctx context.Context) ([]tui.GoToItem, error) { return engine.GoToItems(ctx, cfg) },
			BranchItem: func(ctx context.Context) (tui.GoToItem, bool) {
				_, items, err := engine.BranchItems(ctx, cfg)
				if err != nil || len(items) != 1 {
					return tui.GoToItem{}, false
				}
				return engine.CatalogRow(items[0]), true
			},
			SaveView: func(v project.ViewConfig, shared bool) (project.SavedView, error) {
				path, scope := cfg.Paths.ConfigFile, "user"
				if shared {
					if cfg.Discovery.ControlRoot == "" {
						return project.SavedView{}, fmt.Errorf("project config requires a repository")
					}
					path, scope = filepath.Join(cfg.Discovery.ControlRoot, "backlog.yaml"), "project"
				}
				err := project.SaveView(path, !shared, v)
				return project.SavedView{ID: scope + ":" + v.Name, ViewConfig: v}, err
			},
			Context: session, Store: store, Projector: projector, Stats: statsWorker, Sources: sources, Project: cmp.Or(cfg.Project.Name, cfg.Project.ID),
			Statuses: cfg.Statuses, Labels: cfg.Labels, Milestones: cfg.Milestones, Me: cfg.Identities(),
			Read: func(readCtx context.Context, ref model.Ref) (model.Item, error) {
				item, err := engine.ReadItem(readCtx, cfg, ref)
				store.Observe(ref, item, err)
				return item, err
			},
			History: func(ctx context.Context, item model.Item, linked []changes.Change, review func(context.Context, changes.Change) (changes.Review, error)) history.Result {
				c, _ := engine.Coordination(ctx)
				return history.Load(ctx, cfg, c, item, func(context.Context) ([]changes.Change, error) { return linked, nil }, review)
			},
			Changes: engine.TrackChanges(session, cfg),
			Tour: func(ref model.Ref, change string) (tour.Stored, bool, error) {
				return engine.LoadTour(cfg, ref, change)
			},
			HistoryPosition: func(ref model.Ref) string {
				p, _ := cfg.SourceProject(ref.Source)
				if p.Paths.StateDir == "" {
					return ""
				}
				return hooks.New(p.Paths.StateDir, p.Project.ID).Position()
			},
			HighContrast: cfg.UI.HighContrast,
			NoColor:      os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb",
			ResumeReport: resumeReport,
		})
		app.Bind(snapshots)
		p := tea.NewProgram(app, tea.WithContext(session), tea.WithInput(in), tea.WithOutput(out), tea.WithFPS(120))
		program.Store(p)
		stopContinue := watchContinue(session, func() {
			if prog := program.Load(); prog != nil {
				prog.Send(tea.ResumeMsg{})
			}
		})
		final, runErr := p.Run()
		stopContinue()
		program.Store(nil)
		err = runErr
		if result, ok := final.(tui.Model); ok {
			if saveErr := result.SaveSession(cfg); saveErr != nil {
				fmt.Fprintf(errOut, "bl: warning: UI state not saved: %v\n", saveErr)
			}
			if result.UserQuit() && tuiCtx.Err() == nil && runErr == nil {
				if seq := reporter.Clear(); seq != "" {
					_, _ = io.WriteString(out, seq)
				}
			}
		}
		cancel()
		if tuiCtx.Err() != nil || errors.Is(err, tea.ErrInterrupted) {
			return nil
		}
		return err
	}
	root := &urfave.Command{
		Name: "bl", Usage: "A terminal backlog for people and coding agents",
		Reader: in, Writer: out, ErrWriter: errOut,
		ExitErrHandler: func(context.Context, *urfave.Command, error) {},
		Flags: []urfave.Flag{
			&urfave.StringFlag{Name: "workspace", Usage: "Read the configured workspace `NAME` (ls, next, stats, and the TUI)"},
			&urfave.StringFlag{Name: "session", Usage: "Coordinate as session `ID` (default: $BL_SESSION, then $WORKLEASE_SESSION_ID)"},
			&urfave.StringFlag{Name: "C", Value: ".", HideDefault: true, Usage: "Run as if bl started in `DIR`"},
			&urfave.BoolFlag{Name: "json", Aliases: []string{"j"}, Usage: "Print a versioned JSON envelope"},
			&urfave.BoolFlag{Name: "version", Aliases: []string{"v"}, Usage: "Print the version"},
			&urfave.BoolFlag{Name: "high-contrast", Usage: "Use bold and underline instead of faint text (env: BL_HIGH_CONTRAST)"},
		},
		Before: func(_ context.Context, cmd *urfave.Command) (context.Context, error) {
			requested := cmd.String("C")
			resolved, err := filepath.Abs(requested)
			if err == nil {
				var info os.FileInfo
				info, err = os.Stat(resolved)
				if err == nil && !info.IsDir() {
					err = fmt.Errorf("not a directory")
				}
			}
			if err != nil {
				return nil, &Error{Reason: "usage", Message: fmt.Sprintf("-C %q: %v", requested, err),
					Details: map[string]any{"flag": "C", "path": requested}}
			}
			directory = resolved
			return engine.WithEventCWD(ctx, resolved), nil
		},
		Action: func(ctx context.Context, cmd *urfave.Command) error {
			if cmd.Bool("version") {
				return version(ctx, cmd)
			}
			if !cmd.Bool("json") && (!terminal(in) || !terminal(out)) {
				return urfave.ShowAppHelp(cmd)
			}
			return openTUI(ctx, cmd)
		},
	}
	valueFlags := map[string]bool{}
	// Help lists item commands in this order, then each category by name.
	root.Commands = append(readCommands(&directory, args, valueFlags, in, out, errOut), writeCommands(&directory, args, valueFlags, in, out, errOut)...)
	root.Commands = append(root.Commands,
		&urfave.Command{Name: "tui", Usage: "Open the TUI (the default on a terminal)", ArgsUsage: "[QUERY]", Flags: []urfave.Flag{
			&urfave.StringFlag{Name: "view", Aliases: []string{"V"}, Usage: "Start on the tab `NAME`"},
		}, Action: openTUI},
		&urfave.Command{Name: "version", Usage: "Print the version", Hidden: true, Action: version},
		helpCommand(),
		eventsCommand(&directory, args, out), actionCommand(&directory, in, out, errOut), resumeCommand(&directory, in, out, errOut),
		&urfave.Command{Name: "mcp", Usage: "Serve MCP tools over stdio", Category: categoryAutomation, Action: func(ctx context.Context, cmd *urfave.Command) error {
			cfg, err := loadConfig(cmd, directory)
			if err != nil {
				return err
			}
			return mcp.ServeStreams(ctx, cfg, in, out, build.Version)
		}},
		instructionsCommand(&directory, out), adapterCommand(&directory, out), hooksCommand(&directory, out),
		completionCommand(out),
	)
	root.Commands = append(root.Commands, claimCommands(&directory, in, out, errOut)...)
	root.Commands = append(root.Commands, maintenanceCommands(&directory, out, errOut)...)
	root.Commands = append(root.Commands, importCommands(&directory, out)...)
	root.Commands = append(root.Commands, &urfave.Command{
		Name: "config", Usage: "Show effective settings and where they come from", Category: categoryProject, Action: showConfig,
		Commands: []*urfave.Command{{Name: "show", Usage: "Show effective settings and where they come from", Action: showConfig}},
	})
	root.Commands = append(root.Commands, diagnosticCommands(&directory, out)...)
	root.Commands = append(root.Commands, sourceCommands(&directory, out))
	root.Commands = append(root.Commands, authCommands(&directory, in, out, errOut))
	_ = root.Walk(func(cmd *urfave.Command) error {
		for _, flag := range cmd.Flags {
			if f, ok := flag.(urfave.DocGenerationFlag); ok && f.TakesValue() {
				for _, name := range flag.Names() {
					valueFlags[name] = true
				}
			}
		}
		cmd.OnUsageError = func(_ context.Context, selected *urfave.Command, err error, _ bool) error {
			command = commandName(selected)
			return &Error{Reason: "usage", Message: err.Error()}
		}
		action := cmd.Action
		if action != nil {
			cmd.Action = func(ctx context.Context, selected *urfave.Command) error {
				command = commandName(selected)
				if selected.Args().Present() && !acceptsArguments(command) {
					message := "unexpected argument %q"
					if selected == root {
						message = "unknown command %q"
					}
					return &Error{Reason: "usage", Message: fmt.Sprintf(message, selected.Args().First()), Details: map[string]any{"argument": selected.Args().First()}}
				}
				if command == "help" {
					return action(ctx, selected)
				}
				if selected.Name != "mcp" && selected.Name != "version" && selected.Name != "instructions" && !strings.HasPrefix(command, "completion") {
					if cfg, err := loadConfig(selected, directory); err == nil {
						caller := model.CallerContext{Session: selected.String("session"), Run: os.Getenv("WORKLEASE_RUN_ID")}
						if caller.Session == "" {
							caller.Session = os.Getenv("BL_SESSION")
						}
						if caller.Session == "" {
							caller.Session = os.Getenv("WORKLEASE_SESSION_ID")
						}
						caller.Agent, caller.AgentSession = cfg.DetectAgent(os.Getenv)
						ctx = engine.WithClaimEvents(engine.WithCoordination(ctx, engine.NewCoordinator(cfg), caller), cfg)
					}
				}
				if selected.Name != "mcp" {
					commits := autocommit.New(0, selected.Name, func(message string) { fmt.Fprintln(errOut, "bl: warning: "+message) })
					defer commits.Close()
					ctx = autocommit.WithSession(ctx, commits)
				}
				return action(engine.WithEventOrigin(ctx, "cli"), selected)
			}
		}
		return nil
	})
	if len(args) > 1 && args[len(args)-1] == completionMarker {
		if err := complete(ctx, root, args[1:len(args)-1], out); err != nil {
			return 1
		}
		return 0
	}
	if err := root.Run(ctx, args); err != nil {
		var status exitStatus
		if errors.As(err, &status) {
			return int(status)
		}
		var failure *Error
		if !errors.As(err, &failure) {
			failure = oauthCLIError(err)
			if failure == nil {
				failure = &Error{Reason: "internal", Message: err.Error()}
			}
		}
		if jsonRequested(args, valueFlags) {
			if err := json.NewEncoder(out).Encode(Envelope{SchemaVersion: 1, Command: command, Data: failure.Data, Error: failure}); err != nil {
				fmt.Fprintf(errOut, "bl: write JSON: %v\n", err)
				return 1
			}
		} else {
			fmt.Fprintf(errOut, "bl: %s\n", textutil.Line(failure.Message))
			if failure.Reason == "usage" {
				help := "bl --help"
				if command != "" && command != "bl" && command != "help" {
					help = "bl " + command + " --help"
				}
				fmt.Fprintln(errOut, "Run "+help+" for usage.")
			}
		}
		return failure.ExitCode()
	}
	return 0
}

func loadConfig(cmd *urfave.Command, directory string) (project.Config, error) {
	paths, err := project.UserPaths()
	if err != nil {
		return project.Config{}, &Error{Reason: "invalid-config", Message: err.Error()}
	}
	var contrast *bool
	if cmd.IsSet("high-contrast") {
		value := cmd.Bool("high-contrast")
		contrast = &value
	}
	cfg, err := project.Resolve(paths, directory, contrast)
	if err != nil {
		return project.Config{}, &Error{Reason: "invalid-config", Message: err.Error()}
	}
	for i, hook := range cfg.Hooks {
		if hook.If == "" {
			continue
		}
		if _, err := query.Parse(hook.If, query.Options{Hook: true}); err != nil {
			return project.Config{}, &Error{Reason: "invalid-config", Message: fmt.Sprintf("hooks[%d].if: %v", i, err)}
		}
	}
	return cfg, nil
}

func terminal(stream any) bool {
	file, ok := stream.(*os.File)
	return ok && term.IsTerminal(file.Fd())
}

// acceptsArguments takes the full command path, since names like check repeat.
func acceptsArguments(command string) bool {
	switch command {
	case "help", "claim", "release", "transfer", "heartbeat", "events", "action", "resume", "instructions", "tui", "ls", "stats", "show", "history", "changes", "proof", "tour", "next", "new", "set", "move", "start", "done", "note", "comment", "handoff", "ac", "edit", "archive", "unarchive", "renumber",
		"adapter check", "hooks rerun", "hooks run", "hooks action", "import backlog-md", "auth status", "auth login", "auth logout":
		return true
	}
	return false
}

func oauthCLIError(err error) *Error {
	var diagnostic *oauth.Diagnostic
	if !errors.As(err, &diagnostic) || diagnostic == nil {
		return nil
	}
	details := map[string]any{"code": diagnostic.Code}
	if !diagnostic.RetryAt.IsZero() {
		details["retryAt"] = diagnostic.RetryAt
	}
	return &Error{Reason: diagnostic.Code, Message: diagnostic.Message, Details: details}
}

func commandName(cmd *urfave.Command) string {
	return strings.TrimPrefix(cmd.FullName(), "bl ")
}

// dashDashArgs returns the arguments after the first standalone "--" outside
// flag values, matching jsonRequested's flag scan.
func dashDashArgs(args []string, valueFlags map[string]bool) ([]string, bool) {
	for i := 1; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return args[i+1:], true
		}
		name, _, hasValue := strings.Cut(arg, "=")
		if strings.HasPrefix(name, "-") && valueFlags[strings.TrimLeft(name, "-")] && !hasValue {
			i++
			continue
		}
	}
	return nil, false
}

// Inspect output flags even when parsing fails before reaching --json.
// Skip values of non-boolean flags and positional data after "--".
func jsonRequested(args []string, valueFlags map[string]bool) bool {
	if len(args) < 2 {
		return false
	}
	value := false
	for i := 1; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		name, raw, hasValue := strings.Cut(arg, "=")
		if strings.HasPrefix(name, "-") && valueFlags[strings.TrimLeft(name, "-")] && !hasValue {
			i++
			continue
		}
		if name == "--json" || name == "-j" {
			value = true
			if hasValue {
				// An invalid value is still a request for machine-readable errors.
				if parsed, err := strconv.ParseBool(raw); err == nil {
					value = parsed
				}
			}
		}
	}
	return value
}
