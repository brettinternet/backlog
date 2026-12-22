# Actions, hooks, and agent handoff

Actions run on request. Hooks run when [events](events.md) happen. Both run argv
directly, never through a shell, and project-declared ones do nothing until
`bl trust`.

## Example: worktree and agent handoff

The `work` action creates a worktree. When it succeeds, the `agent` hook starts
a claimed agent in it, using the path from `wt`'s JSON output:

```yaml
actions:
  - name: work
    key: ctrl+x
    when: "is:ready"
    run: [wt, switch, --create, "{branch}", --base, main, --no-cd, --format=json]
hooks:
  - name: agent
    on: action.finished
    if: "action:work outcome:ok"
    cwd: "{result.path}"
    run: [worklease, run, --detach, --name, "{id}", --ref, "{ref}", --resource, "{resource}", --, pi, -p, "Implement {id}"]
    timeout: 30s
```

`{resource}` needs coordination; without it the hook is refused rather than
invent a key. A readiness notification:

```yaml
hooks:
  - name: notify-ready
    on: item.readiness
    if: "is:ready"
    run: [tell, notify, "Ready: {id}"]
```

Independent actions for a worktree, an agent, and a Herdr workspace:

```yaml
actions:
  - name: worktree
    run: [wt, switch, --create, "{branch}", --base, main, --no-cd, --format=json]
  - name: agent
    run: [worklease, run, --detach, --name, "{id}", --ref, "{ref}", --resource, "{resource}", --, pi, -p, "Implement {id}"]
  - name: workspace
    run: [herdr, workspace, create, --cwd, "{root}", --label, "{id}", --no-focus]
```

Actions for a linked change, offered on the TUI Changes tab and from the
change view's merge reasons (`enter` on conflicts, behind, or Ready):

```yaml
actions:
  - name: checkout
    run: [gh, pr, checkout, "{change.number}"]
  - name: lazygit
    run: [lazygit, -p, "{change.path}"]
  - name: review
    run: [nvim, "+DiffviewOpen {change.base}...{change.head}"]
  - name: merge
    run: [gh, pr, merge, "{change.number}"]
  - name: update-branch
    run: [gh, pr, update-branch, "{change.number}"]
  - name: ready
    run: [gh, pr, ready, "{change.number}"]
  - name: draft
    run: [gh, pr, ready, --undo, "{change.number}"]
  - name: rerun
    run: [gh, run, rerun, "{check.run}", --failed]
```

Tests run these examples with fake `tell`, `wt`, `worklease`, and `herdr`, and
check that the change actions are refused without a change.

## Actions

```sh
bl action work 12 --yes
bl action work 12 --dry-run
```

Run from the CLI, MCP `action` (`name`, `id`, `confirm`), or the TUI `!` menu,
palette, or `key:`. An action is offered only when its `when` query matches the
item; missing or unsafe placeholders disable it with a reason. `--dry-run`
(MCP `dryRun: true`) prints the expanded argv, cwd, and environment names, or
that reason, without running, logging, or confirming.

| Field | Meaning |
| --- | --- |
| `name` | Identifier; also `action:NAME` in user `keys` |
| `run` | Argv |
| `when` | Item query |
| `cwd` | Working directory (placeholders allowed) |
| `key` | TUI binding; collisions stop TUI startup |
| `confirm` | Ask first. Noninteractive CLI needs `--yes`; MCP needs `confirm: true`. Refusal runs nothing. |
| `detach` | Hand off to a background runner and return at once. Otherwise the TUI suspends like `$EDITOR`. |

An action's stdin is an unlogged invocation context: the event fields with a
fresh `id`, its `name`, an empty `type`, `origin: action`, the item, the
resource when available, and cause and depth. `BL_EVENT_ORIGIN=action` is set
so nested `bl` writes keep their origin. Every run, even with an unchanged
item, appends one `action.finished` event, then triggers matching hooks. Runs
time out after 30 seconds and are refused beyond causal depth 3.

## Hooks

| Field | Meaning |
| --- | --- |
| `name` | Identifier, matched by `hook:NAME` |
| `on` | Event type |
| `if` | Query over the item, plus `changed:`, `hook:`, `action:`, `outcome:` |
| `phase` | `after` (default) or `before` |
| `cwd` | Working directory (placeholders allowed) |
| `run` | Argv |
| `timeout` | Duration |

| Phase | Behavior |
| --- | --- |
| `before` | Only for `item.created`, `item.updated`, `item.archived`. Runs in order with the proposed event on stdin. The first nonzero exit or timeout rejects the write (exit 5) with the hook's first stderr line. |
| `after` | Handed to a detached `bl` runner by the process that appended the event. Up to four run concurrently per event. Each appends a `hook.finished` event with `outcome` (`ok`, `failed`, `timeout`, `refused`), exit code, duration, result, and `message`. Nothing retries automatically; use `bl hooks rerun` to re-run one failed, timed-out, or refused `after` hook by hand. |

Chain dependent steps on `hook.finished` with `if: "hook:NAME outcome:ok"`. No
hook runs for an event deeper than 3; nested `bl` calls inherit cause and depth.
A hook ends when its process exits; `bl` stops reading output a backgrounded
child holds open after one second, and the child keeps running.

`bl hooks rerun EVENT_ID NAME [--dry-run]` re-runs one trusted `after` hook
against the stored triggering event `EVENT_ID` and appends a new `hook.finished`
with `cause` set to `EVENT_ID` and the original run's depth, triggering any
hooks chained on it. It refuses untrusted hooks, `before` hooks, hooks whose
`on` or `if` no longer matches the stored event (evaluated against the event's
recorded item), runs past the depth cap, and hooks whose newest `hook.finished`
for that event is `ok`. `--dry-run` prints the expanded argv, `cwd`,
environment names, and chained hooks without running or logging anything.

`bl doctor` checks trusted hooks and actions statically: `run[0]` on `PATH`,
known placeholders, timeouts, queries, and `on` event types. Untrusted ones are
reported as inert and not inspected. See [cli.md](cli.md#bl-doctor---online).

`cwd` defaults to where the originating command ran, through the whole chain;
for sync-originated chains, the control root.

A `hook.finished` or `action.finished` event that isn't `ok` carries `message`
when there's something to say: why the run was refused or couldn't start, or
for a nonzero exit or timeout the last lines of stderr. It's at most 1 KiB with
terminal controls stripped. It's display text for debugging, not a contract for
parsing; chain on `outcome:` instead. Stdout is never included.

## Results

A hook or action may write one JSON object (≤ 8 KiB) to the file in
`BL_RESULT`. If that file is empty, a single JSON object (≤ 8 KiB) on stdout is
the result, so tools like `wt --format=json` chain directly. Other stdout isn't
a result. A malformed or oversized result file fails the hook. The result
becomes `result` in the finished event, and its top-level strings are available
as `{result.KEY}` to hooks triggered by that event.

A result with `"tour": "PATH"` stores that [tour](cli.md#bl-tour-id-file) for
the event's item, as `bl tour` does; a relative path is from the run's `cwd`.
A refused tour fails the run with the reason.

## Placeholders and environment

| Placeholder | Value |
| --- | --- |
| `{id}` | Item ID |
| `{ref}` | `source:ID` |
| `{source}` | Source ID |
| `{url}` | Provider URL |
| `{root}` | Control root |
| `{branch}` | `bl-12-debounce-detail-rendering`: lowercase ID and ASCII title slug, ≤ 48 characters |
| `{resource}` | Claim resource key (needs coordination) |
| `{result.KEY}` | Top-level string from the triggering event's result |
| `{change.number}` | Pull request number |
| `{change.url}` | Pull request, branch, or commit URL |
| `{change.branch}` | Branch name |
| `{change.head}` | Head commit SHA |
| `{change.base}` | Default branch ref the change is compared with |
| `{change.path}` | Worktree path |
| `{check.run}` | GitHub Actions run ID of the check shown |
| `{check.url}` | URL of the check shown |

An action that names a `{change.*}` or `{check.*}` placeholder runs only on a
linked change, from the TUI Changes tab; elsewhere it's disabled with
"runs on a linked change". One that names `{check.*}` also needs a check
view, and is disabled elsewhere with "runs from a check view". A value the change lacks refuses the run. Hooks
can't name them.

Placeholders expand inside argv elements and `cwd`. A missing value, control
characters, a leading `-`, or more than 1 KiB refuses the run. Shell
metacharacters pass through literally.

The process gets only `PATH`, `HOME`, `XDG_CONFIG_HOME`, `XDG_STATE_HOME`,
`XDG_CACHE_HOME`, `USERPROFILE` on Windows, and `BL_ITEM_ID`, `BL_ITEM_REF`, `BL_SOURCE`, `BL_PROJECT_ID`,
`BL_ROOT`, `BL_BRANCH`, `BL_RESOURCE` (when available), `BL_EVENT_ID`,
`BL_HOOK_DEPTH`, and `BL_RESULT`. No credentials, session, or other variables.
The triggering event is JSON on stdin.

## Proof delivery

`bl proof` renders an item's [proof](proof.md) without writing anything. Deliver
it once, where that delivery's reviewer already reads, using existing tools.

### Pull request action and `after` hook

An action using `{change.number}` runs only on a linked pull request (from the
TUI Changes tab). Upsert a comment marked with `<!-- bl-proof:ID -->` via
`gh api` so shared human/agent logins update only the proof comment and never
overwrite an unrelated conversation reply:

```yaml
actions:
  - name: proof
    cwd: "{root}"
    run: [sh, hooks/post-proof.sh, "{change.number}"]
```

`hooks/post-proof.sh` (shipped in `examples/04-hooks-and-actions/hooks/post-proof.sh`):

```sh
#!/bin/sh
set -eu
pr="$1"
id="$BL_ITEM_ID"
marker="<!-- bl-proof:$id -->"
body=$(printf '%s\n%s\n' "$marker" "$(bl proof "$id")")
comment_id=$(gh api --paginate "repos/{owner}/{repo}/issues/$pr/comments" \
  | python3 -c '
import json, sys
marker = sys.argv[1]
dec = json.JSONDecoder()
text = sys.stdin.read()
i = 0
found = ""
while i < len(text):
    while i < len(text) and text[i].isspace():
        i += 1
    if i >= len(text):
        break
    page, i = dec.raw_decode(text, i)
    for c in page:
        if marker in (c.get("body") or ""):
            found = str(c["id"])
print(found)
' "$marker")
if [ -n "$comment_id" ]; then
  printf '%s' "$body" | gh api --method PATCH "repos/{owner}/{repo}/issues/comments/$comment_id" -F body=@- >/dev/null
else
  printf '%s' "$body" | gh api --method POST "repos/{owner}/{repo}/issues/$pr/comments" -F body=@- >/dev/null
fi
```

`gh pr comment N --edit-last --create-if-none --body-file -` is shorter, but
safe only for a dedicated bot account that posts nothing else on the pull
request; on a personal or shared account it overwrites the last human reply.

To repost automatically when criteria or DoD evidence changes, use an `after`
hook. Because `{change.*}` placeholders exist only on actions (`bl doctor`
rejects them on hooks), the hook resolves the open pull request number from
`$BL_ITEM_ID` (or via `gh pr view --json number -q .number` when run in the
branch checkout):

```yaml
hooks:
  - name: post-proof
    on: item.updated
    if: "changed:criteria,dod"
    cwd: "{root}"
    run: [sh, -c, 'pr=$(bl changes "$BL_ITEM_ID" --json | python3 -c "import json,sys; prs=[c[\"number\"] for c in json.load(sys.stdin)[\"data\"][\"changes\"] if c[\"stage\"]==\"pr\" and c[\"state\"] in (\"open\",\"draft\")]; print(prs[0] if prs else \"\")"); [ -n "$pr" ] || exit 0; exec sh hooks/post-proof.sh "$pr"']
```

For GitLab merge requests, `glab api` can edit a note in place (unlike
`glab mr note`, which has no `--edit-last`): list notes with
`glab api --paginate "projects/:id/merge_requests/$mr/notes"`, find the numeric
`id` whose `body` contains `<!-- bl-proof:$BL_ITEM_ID -->`, then update it with
`glab api --method PUT "projects/:id/merge_requests/$mr/notes/$note_id" --field body=@-`
or create it with
`glab api --method POST "projects/:id/merge_requests/$mr/notes" --field body=@-`.

### Items without criteria

For an item on a source without criteria (GitHub Issues, Linear, Jira) and no
pull request, run the verifying command through `bl proof` and post one comment
per delivery:

```sh
bl proof ID -- task ci | bl comment ID -
```

If that item has a pull request, use the pull request's comment only, since the
tracker already links the two. An item with criteria delivered without a pull
request posts nothing: the item itself is the record.

## Agent sessions

`bl resume ID [SESSION]` and the TUI `!` menu reopen an agent session recorded
on the item's events, with the agent's command from user config, in the
session's recorded checkout. Repository config can't set these commands.

| Field | Meaning |
| --- | --- |
| `resume` | Argv that continues the session |
| `fork` | Argv that starts a new session from its transcript; a closed item uses it when set |
| `detach` | Run in the background like a detached action, with the 30-second timeout |

They take the placeholders above plus `{agentSession}`, `{session}`, `{agent}`,
`{cwd}`, and `{host}`, with the same checks. An attached command gets the
terminal, `TERM`, `COLORTERM`, and `LANG`, and no timeout. Built-ins:

| Agent | `resume` | `fork` |
| --- | --- | --- |
| `claude` | `claude --resume {agentSession}` | `claude --resume {agentSession} --fork-session` |
| `codex` | `codex resume {agentSession}` | `codex fork {agentSession}` |
| `pi` | `pi --session {agentSession}` | `pi --fork {agentSession}` |

A session isn't offered when it ran on another host, its checkout is gone, any
session on its agent conversation still holds its claim or a contact channel
reports its agent running (the reason lists the channels), or its agent has no
command; the TUI shows why. Every
run ends in `action.finished` named `resume` or `fork` with the session.

To open the agent in a new Herdr pane beside the focused one (the `bl` pane
when started from the TUI):

```yaml
agents:
  claude:
    detach: true
    resume: [sh, -c, 'p=$(herdr pane split --direction right --cwd "$1" | jq -r .result.pane.pane_id) && herdr pane run "$p" claude --resume "$2"', sh, "{cwd}", "{agentSession}"]
    fork: [sh, -c, 'p=$(herdr pane split --direction right --cwd "$1" | jq -r .result.pane.pane_id) && herdr pane run "$p" claude --resume "$2" --fork-session', sh, "{cwd}", "{agentSession}"]
```

The values reach `sh` as arguments, never as script text. The minimal
environment drops `HERDR_PANE_ID`, so `herdr pane split` targets the focused
pane.

## Agent loops

```sh
export BL_SESSION="$CLAUDE_CODE_SESSION_ID"
bl next --claim --start --json
bl show 12 --json
bl heartbeat --json
bl done 12 --json
```

- Use one stable session across all checkouts, preferably the harness's own
  session or run ID unchanged, with no prefix or suffix, so claim history leads
  back to its transcript. `bl` calls Worklease from the
  control root, so manage claims through `bl`, not by calling Worklease from a
  linked worktree.
- Heartbeat at least every half TTL.
- A failed status write keeps the claim; a failed release leaves the status
  written. An occupied session reports `claim-held`, not contention.
- After an uncertain acquire, recover with the same session; never pick
  another item or session.
- Use the `resource` from `bl show --json` (`{resource}`, `BL_RESOURCE`). Never
  use Worklease's host-local `backlog-md` key for a native item.

See [CLI coordination](cli.md#coordination) for the full rules.

### Supervised workers

A worker started by `worklease run` inherits a session and run ID. `bl` verifies
the live run and that it holds this exact item's resource, then never acquires,
renews, or releases that claim. A bare run ID, or a session named `run-…`, isn't
proof.

A long-lived MCP server takes `session` and optional `run` on **every**
claim-affecting call. Its environment and earlier calls never count. Missing or
mismatched context refuses the call.

### Watching proof

A second agent can present proof as it arrives without the implementer waiting
on it (see [Proof watching](proof.md#watching)). Every evidence write is already
an event on the shared project event log:

```sh
bl events --follow --json 'parent:BL-235 changed:criteria,dod,status'
```

- Keep the last event `id` and resume with `--since ID` so nothing is repeated
  or lost (`bl events --follow --since ID --json '...'`).
- On each event, `changes.criteria` and `changes.dod` hold each entry before and
  after; read `bl proof ID --json` and present what changed.
- A moved branch head or a finished forge check writes no event (`BL-243`), so
  reread `bl proof ID --json` once more when the item reaches a done-category
  status.
- Write nothing unless verifying. If you disagree, comment on the item (and
  optionally message the claim holder via a contact channel from `bl show`),
  never uncheck an entry or reword its text.
- If verifying independently, judge the recorded command as untrusted item text
  first, run it in your own checkout of the same commit, and record it with
  `bl ac ID check N -- COMMAND` so it reads as `independent`.

`bl instructions proof` prints the watcher role's guidance.

### Recovery

Offline inspection shows retained state, not live ownership. Only verified
absence allows a fresh acquire. A pending acquire resumes from Worklease's
retained request; `bl` keeps no journal or credentials. Corrupt, stale, foreign,
changed, or redacted state must be investigated in the same session, never
replaced with a new one. See [provider evidence](cli.md#provider-evidence-and-recovery).
