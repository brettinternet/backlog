package cli

import (
	"context"
	"fmt"
	"strings"

	urfave "github.com/urfave/cli/v3"
)

// Help lists item commands first, then these categories in name order.
const (
	categoryAutomation   = "Automation"
	categoryCoordination = "Coordination"
	categoryProject      = "Project"
)

const lsHelp = `QUERY uses the query language (bl instructions query). Without an is: term,
ls lists open items.

Examples:
  bl ls status:todo label:bug
  bl ls is:closed sort:-updated -n 10`

const statsHelp = `QUERY uses the query language (bl instructions query). Current workflow-state
terms (status:, category:, is:open/closed/ready/blocked/waiting/unknown/claimed/
pending, claimed:) are ignored for Flow; all other terms apply as written.

Examples:
  bl stats
  bl stats 'assignee:me' --since 12w
  bl stats 'label:bug' --since 7d --json`

const newHelp = `Tokens in TITLE set fields: !high priority, @me assignee, #bug label,
^BL-1 parent, <BL-2 blocker, ~m-1 milestone, :feature type, and +tasks source.

An open item in the target source with the same title, ignoring case and
spacing, refuses the create and names the match; update it, or pass --force.

Examples:
  bl new 'Fix login !high #bug @me'
  bl new 'Write the guide' --status draft --ac 'Covers setup'
  bl new 'Fix flaky login test' --ref https://github.com/acme/app/pull/45`

const setHelp = `FIELD=VALUE sets a field, FIELD+=VALUE adds list entries, and FIELD-=VALUE
removes them. List values are comma-separated; an empty value clears a field.

Fields: title status type priority assignees labels milestone parent
blocked_by related duplicate_of rank due refs files

Examples:
  bl set 12 status=in-progress priority=high
  bl set 12 13 label+=bug blocked_by+=7`

const completionHelp = `Prints a script that completes commands, flags, item IDs, bl set fields and
values, and queries from config and cached items. Completion never runs
hooks, actions, adapters, or Git, and never contacts a provider.

Examples:
  eval "$(bl completion bash)"      # ~/.bashrc
  source <(bl completion zsh)       # ~/.zshrc
  bl completion fish > ~/.config/fish/completions/bl.fish
  bl completion pwsh | Out-String | Invoke-Expression   # $PROFILE`

const moveHelp = `Places the items, in the order given, together just before or after X by
writing new rank keys. Placing beside an unranked item first ranks the
unranked items shown before it, so nothing else changes position. Native
sources only.

Examples:
  bl move 12 --before 7
  bl move 12 13 --after 7`

const proofHelp = `Prints an item's linked changes (head, checks, tour), a ran/claimed summary,
and every criterion and definition-of-done entry with its derived state and
optional independent verifier mark. Writes nothing to the item.

With -- COMMAND [ARG...], runs COMMAND directly (without a shell) in the
invocation directory and adds one unstored item-level row on exit 0. A failing
command prints nothing to stdout and exits 5 (rejected).

Examples:
  bl proof 12
  bl proof 12 --json
  bl proof 12 -- task ci`

const acHelp = `Criteria are numbered from 1. When the numbers come from an earlier read,
pass its version with --if-version so a changed list fails instead of
updating the wrong criterion. --dod targets definition-of-done items, which
are numbered separately.

With -- COMMAND [ARG...], bl runs COMMAND directly (without a shell) in the
invocation directory and checks every named entry atomically on exit 0,
recording ran COMMIT: COMMAND (with --evidence text as the note). Plain
--evidence without -- COMMAND takes one index and records claimed COMMIT: TEXT
on a clean checkout.

Examples:
  bl ac 12 check 1 2
  bl ac 12 check 1 2 -- go test ./internal/tui -run TestHeldKey
  bl ac 12 check 1 --evidence 'p95 9.8 ms' -- go test ./internal/tui -run TestHeldKey
  bl ac 12 check 3 --evidence 'tour step 4'
  bl ac 12 add 'Docs updated'
  bl ac 12 set 2 'Handles empty input'
  bl ac 12 rm 4
  bl ac 12 check 1 --dod -- task ci`

const sourceAddHelp = `Validates source parameters and appends the declaration to backlog.yaml
without modifying existing comments or keys. Never writes credentials into
backlog.yaml and never grants trust automatically.

Examples:
  bl source add --id tasks --type native --path backlog --prefix BL
  bl source add --id gh --type github --repo acme/app --account personal
  bl source add --id eng --type linear --site ORG_UUID --team TEAM_UUID --account work
  bl source add --id jira --type jira --site https://acme.atlassian.net --jql 'project = ENG' --account work`

func init() {
	// Match the capitalization of every other option.
	urfave.HelpFlag = &urfave.BoolFlag{Name: "help", Aliases: []string{"h"}, Usage: "Show help", HideDefault: true, Local: true}
	// Categories group the root listing; a command's own help need not repeat its group.
	const category = "{{if .Category}}\n\nCATEGORY:\n   {{.Category}}{{end}}"
	urfave.CommandHelpTemplate = strings.Replace(urfave.CommandHelpTemplate, category, "", 1)
	urfave.SubcommandHelpTemplate = strings.Replace(urfave.SubcommandHelpTemplate, category, "", 1)
}

// helpCommand keeps "bl help [COMMAND...]" working without listing itself,
// including for subcommands such as "bl help auth login".
func helpCommand() *urfave.Command {
	return &urfave.Command{Name: "help", Hidden: true, ArgsUsage: "[COMMAND...]", Action: func(ctx context.Context, cmd *urfave.Command) error {
		names := cmd.Args().Slice()
		parent := cmd.Root()
		for i, name := range names {
			if parent.Command(name) == nil {
				return &Error{Reason: "usage", Message: fmt.Sprintf("unknown command %q", strings.Join(names[:i+1], " "))}
			}
			if i == len(names)-1 {
				return urfave.ShowCommandHelp(ctx, parent, name)
			}
			parent = parent.Command(name)
		}
		return urfave.ShowAppHelp(parent)
	}}
}

// groupHelp shows a command group's subcommands when none is named; JSON
// callers get a usage error instead of help text.
func groupHelp(message string) urfave.ActionFunc {
	return func(_ context.Context, cmd *urfave.Command) error {
		if cmd.Bool("json") {
			return &Error{Reason: "usage", Message: message}
		}
		return urfave.ShowSubcommandHelp(cmd)
	}
}
