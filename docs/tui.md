# TUI

Run `bl` or `bl tui [QUERY] [--view|-V NAME]` in a terminal. QUERY is ANDed with
every tab's query for the session (`bl tui source:eng`); it filters only, so
`sort:` and `group:` are usage errors. `--view` starts on the first tab with that
exact name instead of the last one used. Every key is remappable, and the
[keymap table](#default-keymap) below is the tested source of the defaults.

## Principles

1. **Never wait.** Paint from cache, sync behind it, apply edits optimistically.
   Work in flight never blocks input (design.md D14, D15).
2. **Common actions take one or two keys.** Prefix keys open a which-key menu;
   `:` lists every action with its binding.
3. **Vim muscle memory.** Counts, `gg`/`G`, `ctrl-d`/`ctrl-u`, `.` repeat, `u`
   undo, `/` filter, `z` folds. Emacs motion and cancel keys work too.
4. **One program.** Views are tabs; layouts are list, board, tree, and stats; detail is
   a pane.
5. **Show only what works.** Actions appear only when the source supports them
   (D10); the palette says why one is disabled.
6. **Color is never the only signal.** Glyphs and text carry meaning under
   `NO_COLOR` and `--high-contrast`.

Status edits offer only the statuses the item's source accepts (design.md
D35): GitHub's `open`, `closed`, and mapped labels or project
options; Linear's team states; Jira's transitions discovered for the issue,
omitting unsupported required-field transitions; and for other sources the
configured statuses, narrowed by `sources[].statuses`. Replace a
Jira single assignee through the confirmed CLI/MCP operation, not the additive
assignee picker ([Jira](jira.md#writes)).

## Layout

```text
 backlog   Next   Active   Mine   Open   Board                                  ✓ tasks
       ID          Title                                       ⊘        ▣  Assignee  Updated
▌ ▾ ○ To Do  3
   ▲   BL-30    ○  Run hooks on events with results, chaini…   ⊘ 3                         1h
   ■   BL-24 ●  ○  Add go-to, the command palette  #tui        ⊘ 1           @brett        3h
   ▼   BL-41    ○  Sync Jira Cloud issues  #jira                                          12h
  ▾ ◐ In Progress  1
   ▲   BL-53    ◐  Add opt-in OAuth login for remote sources         ▣ 1/5  brett         1d
 is:open group:status                                                                  1/4
```

| Glyph | Meaning |
| --- | --- |
| `▲▲` `▲` `■` `▼` | Priority: urgent, high, medium, low |
| `◌` `○` `◐` `✓` `✕` | Status category: backlog, todo, active, done, canceled |
| `⊘ N` | N open blockers |
| `▣ a/b` | Closed descendants / all descendants |
| `☑ a/b` | Checked / all acceptance criteria, not definition of done (Active tab) |
| `●` after the ID | Edit pending |
| `!` after the ID | Edit failed or conflicted; open the item for detail |
| `•` in the gutter | Marked |
| `✓` `~` `!` in the header | Source synced, partial, error; no mark until the first sync (or first sprint catalog) finishes, then the last result while a refresh runs |

**Header:** view tabs and one badge per source. Untrusted hooks, actions, or
adapters replace the badges with `⚠ Untrusted project config · bl trust --show`;
untrusted adapters aren't opened, but native sources stay browsable.

**Rows:** priority, ID, status, title with labels, open blockers, child
progress, linked change, due date (when any row sets one; overdue open items
prefix `! ` in red so color is never the only signal), assignee, and time since
update. The Active tab also
shows acceptance criteria progress once any row has criteria; other built-in
tabs don't. The change column
shows the furthest stage of the item's most advanced change, such as `⇡#45 ✓`
([Changes](changes.md)), and appears once any row has one. For an open pull
request its last glyph is the merge verdict from the linked read, first that
applies: `⚠` conflicts, `✕` checks failing, `✎` changes requested, `↓` behind
its base, `●` checks running, `○` review required, `⊘` blocked for a reason
the list can't see, such as unresolved threads, `✓` ready. A draft, or a
pull request whose merge state is unknown, shows its checks glyph. Help lists
these under Change column. As the pane narrows,
columns drop in this order so the title keeps at least two-fifths of the width:
updated, due and assignee, children and criteria, then blockers, claim, and the status name
(the icon stays). The change column shrinks to its stage glyph and verdict, such
as `⇡ ✓`, when children drop, and drops with blockers.
Grouping by status shows only the icon. Opaque provider IDs (Linear states and
users, Jira accountIds, GitHub Projects options) show the provider's name
everywhere, including group headers and detail; a configured status name wins
([D11](design.md#3-decision-register)).

**Status bar:** the query, or the active input, prompt, or error. A notice shows
until the next key. On the right: a pending prefix or count, marks, pending `●`
and failed `!` counts, `↻` while results or a sync take over 300 ms, and the
cursor position. A loading indicator, once shown, stays at least 300 ms, so
nothing flashes.

At 30 rows or taller, a blank row separates the body from the header and from
the status bar. At 120 columns or wider, detail opens beside the list; narrower, it replaces the
list. Pickers, quick-add, and which-key menus open above the status bar. The
palette, go-to, and the full form are centered panels. Help fills the body.

## Startup

The frame paints immediately, then the first 256 items in filename order, then
the rest. The partial list is usable and editable, but readiness, order, and
counts can change, and missing blockers show as unknown until loading finishes.
While a source syncs, an empty list stays blank, then shows loading after 300 ms,
never "No matching items." Switching tabs keeps the old rows until the new ones
are ready, or loading shows.

Started in a checkout whose branch names exactly one item, as `.` does in the
[CLI](cli.md#ids), the TUI opens that item's detail as go-to does, unless a key
or click came first. The default branch names none, so the primary
checkout starts on the list.

`R` refreshes now, with `↻` once it takes over 300 ms. For remote sources it
runs a full reconciliation, which catches relation edits and deletions that the
minute poll misses ([linear.md](linear.md#sync)). Remote sources poll once a
minute and show up to 256 cached rows before the network answers. Opening an
item's detail reads it fresh and updates its row; an item the provider no
longer has turns stale. With detail focused, `R` rereads just that item,
bypassing the detail cache. Cached rows appear in Open, but a stale item is
never ready in Next, and a stale done blocker doesn't satisfy a dependency.
Quota errors stay visible until the provider's retry time.

## Views and layouts

| Tab | Query | Groups |
| --- | --- | --- |
| Next | `is:ready sort:next` | none |
| Active | `category:active` | status |
| Mine | `assignee:me is:open` | status |
| Open | `is:open` | status |
| Board | `is:open -category:backlog` | status columns (open statuses only) |

Saved views follow, in order: project `views`, user `views`, then user
`projects.<project-id>.views`. Same-named views in different layers are separate
tabs; names within a layer must be unique.

```yaml
views:
  - name: My bugs
    query: 'assignee:me label:bug is:open'
    sort: priority
    group: milestone
    layout: list        # list | board | tree | stats
    since: 4w           # stats window (7d, 4w, 12w, 26w, 1y, 6mo, or any positive duration)
    columns: [id, priority, status, title, updated]
  - {name: Sprint, query: "sprint:current", layout: board}
```

Explicit `sort` and `group` override query directives. Columns are `id`,
`priority`, `status`, `blockers`, `children`, `criteria`, `changes`, `claim`,
`assignee`, `updated`, and `title`, in display order.

`gt`/`gT` cycle tabs; `1`–`9` jump to one (a digit waits 350 ms in case it starts
a count). Each tab keeps its query, folds, and selected item across refreshes,
following the item into another group; if it disappears, the row taking its
place is selected. A tab whose query, layout, or columns differ from its
definition is marked `•`; `F` resets it, and `ctrl-s` keeps the edit as a view.

`ctrl-s` saves the current view. Edit the name (`ctrl-u` clears it), press `tab`
to switch between user and project config, then `enter`. Saving replaces a
same-named view in that file or appends a new one, rewriting only that entry
under a file lock. The tab appears at once and persists.

| Layout | Navigation | Edits |
| --- | --- | --- |
| List | Group headers with counts. `za` folds, `[` `]` jump groups. | All item keys |
| Board | A column per status (or group value). `h`/`l` change column, `j`/`k` move within it. | `<`/`>` move to the previous or next status the source accepts |
| Tree | Parent/child hierarchy. `h` collapses or goes to the parent; `l` expands or goes to the first child. | All item keys |
| Stats | One cursor-navigable pane of Flow, Reviews, Activity, and Agents panels (`j`/`k`, `ctrl+d`/`ctrl+u`, `gg`, `G`, `[`/`]` panel jump, `za`/`zM`/`zR` fold, `enter` drill-down / `backspace` return). `=` cycles the window (`7d`, `4w`, `12w`, `26w`, `1y`). | Item keys are disabled |

**Board:** configured statuses in workflow order, including empty ones, then
undeclared statuses. Keys a status `includes` share its column, and cards keep
their own status name (design.md D36). The Board tab hides drafts, which are never ready
(design.md D29); `fb` shows them. Empty columns stay unless the query's status,
category, or `is:open`/`is:closed` terms exclude that status; other terms filter
cards, not columns. Other group keys use their group order. A card shows priority, ID, open blockers, due date (with a `! ` prefix when overdue and open), child progress, and
assignee above its title; as it narrows, assignee drops first, then children,
then due date, then blockers. A column without cards is only as wide as its header; columns
with cards share the rest, each at least 28 cells, so how many fit depends on
which are in view. Columns stay in place and order; one changes width only when
it gains its first card or loses its last. Columns scroll horizontally and keep
their own cursor. Column labels use the default foreground (the focused one
bold), and a faint rule fills the rest of each header, so the row stays distinct
from the muted tabs above without a spacer row, under `NO_COLOR` and high
contrast too. `<`/`>`
always change workflow status, even when grouped by something else. Quick-add
uses the focused column's status. `l` navigates instead of opening the label
picker.

**Tree:** follows `parent` (filling gaps from explicit child relations). A filter
keeps each match's ancestors, marked `·` and faint (underlined in high
contrast); they stay selectable. `za` toggles a branch; `zM`/`zR` collapse or
expand all. `▣ a/b` counts all descendants, including filtered-out ones. Missing
parents become roots; cycles are cut so each item appears once (`bl check`
finds them). Indentation is capped for very deep trees.

**Stats:** toggles with `I` on any tab (or `layout: stats` with optional `since`
in `views`; `ctrl-s` saves both). `=` cycles the window (`7d`, `4w`, `12w`,
`26w`, `1y`), shown on the right of the status bar (`stats · 4w`). Windows
longer than 112 days render whole 28-day `4w to` buckets (`26w` shows 7 buckets,
`1y` shows 13 buckets). Headline metrics show concise inline period-over-period
deltas (e.g. `58 closed (+14%)`, `p50 5h (-22%)`) whenever cached inputs cover
the preceding equal-length window, and Flow renders compact `Open trend` and
`WIP trend` sparklines (`18 → 31   ▃▄▆▇█`). Editing the filter
re-aggregates on a background worker with latest-wins cancellation and
per-snapshot caching, loading archived items only while stats is showing without
changing what list, board, or tree see. Native and Backlog.md status timelines
read from Git on the worker (never the update loop) and cache by HEAD commit;
Flow shows `partial` while the first read runs or when a read hits its one-year,
20,000-commit, or deadline bound. Flow renders net flow (`+created / -closed ·
net N`) and canceled count (when > 0) under the bucket chart, a proportional
`Readiness` glyph bar (`█` ready, `▓` active, `▒` blocked/human, `░`
waiting/unknown) with non-zero counts and overdue count, populated `Priority`,
`Closed mix`, `Top labels`, and `Reopened` lines, and an `Assignees` workload
table sorted by `open` then `active` (hidden when all items are unassigned or
when the applied query filters to a single assignee). On projects with criteria-capable sources,
Flow also shows one `Proof` line with the observed `ran` share, derived
`proved` share (with `unknown` count), and an inline per-bucket trend sparkline
(`▁▂▃▄▅▆▇█`, `·` for empty/underivable buckets, plotting `proved%` when any
bucket has derivable state else `ran%`, with no legend and legible under
`NO_COLOR`); proof state derives on the stats worker from the projection's
linked changes, cached by HEAD commit and item version so aggregation never
starts Git and loading makes only `proved` `partial`. The Reviews panel renders
immediately from cached inputs on the first frame (showing PR size, review
rework share, open PR health, bot volume on summary and closed-unmerged lines,
and Author `Open` and `Size` columns while keeping bots listed and marked `bot`
in tables) and runs its demand-gated forge backfill in the background only
while a stats layout is showing, updating live as pages arrive.
The Activity panel reads each repository's default branch on the worker with
one bounded, incremental, head-cached `git log --no-merges --numstat` (never on
the update loop and never delaying the first frame), naming the branch in its
header, sorting mailmap-resolved authors by commits with `Days` and `user.email`
flagged `me`, rendering the top-6 codebase `Areas` bar block, honoring
`stats.activity.exclude` globs without re-running Git, rendering a 7-row
Mon–Sun calendar heatmap (`· ░ ▒ ▓ █`, legible under `NO_COLOR` and omitted
cleanly on narrow terminals) on windows `>= 12w`, reporting `partial` while
loading or on truncation, and reporting `unavailable` without a Git repository.
The Agents panel reads this host's event log once per request on that worker
(caching immutable rotated `.jsonl` segments by file identity in the disposable
XDG cache) without starting Worklease or Git, naming the host in its header and
reporting sessions per item, handed-over count, independently verified share
(`Verified independently`, reusing cached proof state and D49
independent-session rules), concurrent active claims (`Concurrency`), human-gate
wait (`Human gate wait` from D47 `human-step` readiness intervals), and closed
and claim-to-done metrics per agent kind (`partial` without coordination or
while proof state loads, `unavailable` without an event log). Duration
lines (`Lead time`, `Cycle time`, `First review`, `Merge`) show inline Unicode
sparklines (`▁..█`, `·` for empty buckets). Panels render side by side at 100
columns or wider—adding a `Trend` sparkline column on person and agent tables
and shared-scale log-normalized whisker bars (`─`/`█`/`┤`) beside Flow `Time in
status`—and stack narrower, cleanly omitting the `Trend` column and whisker
bars so numbers never wrap. All visuals stay legible under `NO_COLOR` and
`--high-contrast` with no legends; `unavailable` panels render as their header
line alone, and `partial`/`stale` panels show their status and reason without
affecting other panels. `[` and `]` jump between panel headers; `za`, `zM`,
`zR`, and `enter` on a panel header fold and unfold panels to their header lines
(`▸`) while keeping summaries and statuses visible. Pressing `enter` on a
drillable Flow status, `Past p85`, `Readiness`, `Assignee`, or Reviews
`Unreviewed`/`Open PRs` row switches to `list` layout with a valid query filter
(preserving Flow's applied query), and `backspace` restores `layout: stats` with
the prior query, window, cursor, scroll, and folds. See [Stats](stats.md).

## Navigation

`j`/`k` and arrows move by display row, including group headers. Counts work
(`5j`, `25G`), as do `gg`, `G`, `H`/`M`/`L` (top, middle, or bottom of the
screen), half and full pages, `[`/`]`, and `za`. On a board, these move within
the focused column.

`enter`, `l`, or `right` opens detail (`enter` on a group header folds it). In
detail, `j`/`k` and page keys scroll, `tab`/`shift-tab` change tabs, `m` shows
more of a cut-off body (otherwise it picks a milestone), and `enter`, `esc`, or
`q` close (`enter` follows a relation in Relations, opens a change view from
Changes, and in History opens a commit's diff or expands another entry). Edit and copy keys work in
detail on the item shown, never on marks. If an edit moves the item out of the
view, detail keeps showing it until you move. `J`/`K` select the next or
previous item from either pane, counting from where a moved item was. From a
change view they open the next item's furthest open pull request on the same
tab; an item without one shows its item tabs. At split
widths, `h` returns to the list without closing detail; a second `h` closes it.
Filter, sort, group, fold, and layout keys (`f`, `o`, `z`, `F`, `B`, `T`, `I`) act
on the list from split detail too, and detail keeps its item if it leaves the
view. Narrower, they need the list focused.

In detail, `/` finds text in the tab in view, case-insensitively, jumping as
you type from where it opened. `enter` keeps the search; `n`/`N` then step
through matching lines, wrapping, instead of creating items. The search carries
across tabs and items; `esc` clears it before closing detail.

`ctrl-p` opens go-to: fuzzy search over every ID and title, including closed and
archived items (up to 100 matches). `#45` or a pull request URL lists first the
items showing that pull request, the items linking it and its pull request
item, or says that no item shows it. `enter` opens detail without changing the
view; `esc` or `q` returns.

`:` opens the palette: every action, its bindings, and why it's disabled if it
is. With an item selected, its title names the item, and the item's actions
(see [Actions](#actions)) come first. `?` opens the same list as read-only
help. Both are searchable by label, action ID, key, and common verbs
(`close` finds Done, `delete` Archive, `rename` Edit title). Go-to, the palette,
and pickers match each query word separately, in any order; whole words rank
above partial and fuzzy matches.

Outside them, a key is shown only where it applies and nothing else suggests
it, in faint text: `m more` and `⌫ back` in the detail header, `g d open` on a diagram's caption,
`! resume` on a selected session row in History, and `! re-run` on a selected failed hook row in History.

## Detail

The header (ID, status, priority, claim, title) and tab counts follow the
selection immediately. A pane too narrow for every tab drops the counts, then
scrolls the tabs to keep the active one visible, with `‹` and `›` marking the
rest. The claim shows its holder (`mine` or `agent@host`) and
remaining lease, such as `mine 12m` or `agent@host <1m`, or `expired`, from the
polled claim list. The body loads once the selection rests for 50 ms; switching tabs
or `m` renders at once. Another item's or tab's body stays until the new one is
ready, or loading replaces it. A reload of the page in view (resize, `m`, `R`, a
new version) keeps its body and shows loading on the header row.

| Tab | Content |
| --- | --- |
| Overview | Set fields (milestone names beside keys), readiness and why, description |
| Criteria | Acceptance criteria and definition of done, with progress |
| Notes | Plan, notes, summary |
| Comments | Comments |
| Relations | Blockers → item → what it blocks, then parent, children with progress, duplicate of, related, each with live status. Blocking, children, and related include inbound links; related omits items linked by blocks. |
| Changes | Linked worktrees, branches, pull requests, and landed commits, furthest first ([Changes](changes.md)) |
| History | Events, claims, sessions, comments, linked changes with their pull requests' reviews, comments, and review threads (read when History opens), commits to the item file, and provider activity (`github:`, `linear:`, `jira:`), oldest first (design.md D40) |

In Criteria and Relations, `j`/`k` move a cursor over the entries. In Criteria,
each acceptance criterion and definition-of-done entry with evidence marks its
kind (`ran`, `claimed`) and, once linked changes arrive from the detail worker,
its derived state (`current`, `stale`, `unknown`) as text
([Proof](proof.md#state)). The stamp prefix is not repeated in the evidence
text, and the commit and reason appear in parentheses only for `stale` and
`unknown` evidence. In
Relations, `enter` opens the entry's item in detail, as go-to does: the view and
list selection stay. `backspace` leaves a change view, else returns to the
previous item, back through every jump to the original selection, then closes
detail; the detail header shows `⌫ back` while there is a previous item. A target that isn't loaded shows `?`,
and following it says why: its source isn't configured, failed, or is still
loading, or the item isn't in it.

Changes lists one entry per change, with `j`/`k` moving over them. Its first
line reads stage glyph (`◇` worktree, `⎇` branch, `⇡` pull request, `◆`
landed, `?` unknown or stale), `#45` or the branch, title, state, checks (`✓`
passing, `✕` failing, `●` pending), review decision, `+120 −30`, and age. A
branch or worktree counts `+/−` from its merge base with the default branch,
including a worktree's uncommitted files. A second line names the branch, the
worktree relative to the checkout root (or under `~`), how far an open branch
is ahead of (`↑2`) and behind (`↓1`) the default branch, and dirty files; a
third says why a change is unknown or stale. A pull request's review decision
is followed by its unresolved review threads, such as `2 unresolved`. Git
counts these on a worker each time the tab renders. `!` on an entry lists the actions that name a
`{change.*}` placeholder ([Automation](automation.md#placeholders-and-environment)), run on
that change; `O` opens its URL. `R` reloads changes along with sources.

`enter` on an entry opens its change view in place of the item's tabs, with
Overview, Files, Diff, Commits, and Conversation tabs; `backspace` returns to
the entry. `gp`, from the list or detail, opens the item's furthest open pull
request in its change view, or Changes when it has several. A pull request
item (`github-pulls`) opens in its own pull request's change view, where
`backspace` shows its item tabs. A strip under the tabs, on every tab, sums up the change: for a
pull request its head and base, verdict (`Ready`, `Unstable`, `Running`,
`Blocked`, `Behind`, `Conflicts`, `Draft`, `Merged`, `Closed`, or
`Checking`), the first reasons, and the age of the last successful read
(`stale` when the latest failed, keeping the last data); for a branch or
worktree its stage, branch, `↑ ↓`, and dirty count. While a change view or the
Changes tab shows an open pull request, its detail is read again on each
per-minute forge refresh, and `R` reads it at once. When a check finishes or
the verdict changes between reads, the status bar says so until the next key:
`✕ test (ubuntu-latest) failed`, `✓ checks passed`, `#45 ready`.
Overview lists, for a pull request, Merge (the verdict and one entry per
reason: failing checks, requested changes, unresolved threads, required
review, pending checks, conflicts, behind, branch protection, stale, or
ready), Checks (counts, then one entry per check run or commit status with
its exact state and duration, failing first; past six, passing and skipped
checks fold into one entry that `enter` or `za` opens), Reviews (the
decision, then each reviewer with their state, age, and `outdated` when they
reviewed another head), the pending review draft, About (branch → base,
commits, files with `+/−`, head, update age, uncommitted files, worktree,
URL), and the description; a branch or worktree shows About alone. `enter` on
a reviewer or requested-changes reason opens Conversation at their latest
review, on unresolved threads the Diff at the first one, and on conflicts, behind, or
ready opens `!` with the change's actions (such as `gh pr merge`), after
which the pull request is re-read; on a check or a failing or pending check
reason it opens the check view, and `O` opens the check. Conversation lists unresolved review threads by file
and line, each with the last lines of its diff hunk, then comments by time,
then one `✓ N resolved threads` entry that `enter` or `za` opens; each shows
its comments' authors, ages, and Markdown text. `enter` on a thread opens the
Diff at it (an outdated thread's line isn't there, which a notice says), `O`
opens the one under the cursor, and `m` shows more when the text is cut off.
The Conversation tab counts unresolved threads. On both, `j` and `k` scroll until the next entry shows, through a
long entry or the description past the last check. Files lists one entry per
changed file: status (`A` added, `M` modified, `D` deleted, `R` renamed,
`B` binary, `U` uncommitted), path, `+/−`, and its unresolved threads as
`● N`; `enter` opens the Diff at the file. `backspace` from a Diff opened
this way, from Overview, or from Conversation returns to the entry it came
from. Commits lists the change's
commits newest first, one line each, and `ys` copies the one under the cursor.
`enter` on a commit opens that commit's Diff in a change view one level under
the change; `backspace` returns to Commits with the cursor on it. A local
branch or worktree is read from Git against its merge base, a landed change
from its landed commits, and a pull request without a local head from the
forge. Git and forge reads run on the detail worker for the change shown, and
a worktree's uncommitted files are skipped, saying so, when repository config
defines a filter driver. `!`, `O`, and `yp` act on the change in view.

The check view sits one level under Overview; `backspace` returns to the
entry it opened from, and another tab closes it. Its header shows the check's
name, exact state, duration, and start age. A check run lists its Steps (each
with its state and duration), its Annotations (file, line, and message),
and, when it has one, its Output (title and summary as Markdown); a commit
status shows its Description. A failed GitHub Actions job adds a Log: the
lines up to and including the first `##[error]` line, or the last ones, at
most 100, without timestamps, `##[error]` lines red and `##[warning]` lines
yellow. Over 32 MiB, without Actions: read, or while the job runs, the Log
line says why. `O` opens the step, annotation, or check under the cursor (the
job from the Log), `yl` copies the excerpt, and `!` adds actions naming
`{check.*}`, such as re-running the failed jobs. The read runs on the detail
worker through the account's request queue, redacted, and is kept by check
run once the check completes.

Diff shows each file's header line, then its hunks: unified (old and new line
numbers, sign, code) when the pane is under 120 columns, side by side at 120
or wider. Code is highlighted by file type, changed lines are tinted green and
red, and the changed words of a paired line are marked; high contrast marks
them in reverse and no color leaves them plain. A cursor marks one line: `j`
and `k` move it, scrolling keeps it on screen, and `]`/`[` move it to the next
or previous file, `]c`/`[c` to the next or previous hunk, `]t`/`[t` to the next
or previous step of the change's tour, `]u`/`[u` to the next or previous
unresolved review thread in any file, wrapping with a notice, and `/` to each
match.
Each line is a file and line number on the old or new side at the change's
head: a context line on both, a split row on each half, and a file or hunk
header names only its file. The cursor stays on its line when a file expands or
the layout changes.
A pull request's review threads, and the draft's line comments and replies,
show under the line they're on, on its side when split, behind a bar: an
unresolved thread whole (each comment's author and text, up to ten lines), a
resolved one folded to its first comment with `✓` and how many comments.
`enter` or `za` on a thread shows or folds it, and `c` drafts a reply. A
thread is one cursor stop and names no line. Outdated threads, and threads read
for another head, show only in Conversation. Held `j` over a 10,000-line diff
with 100 threads stays within the navigation budget.
A file's diff over 32 KiB shows its size until `m` draws it; patches are cut
at 128 KiB, saying so. A branch or worktree diffs against its merge base with
the default branch, plus a worktree's uncommitted changes; a landed change
diffs its merges against their first parents; a pull request without a local
head shows the forge's per-file patches and says which files the forge left
out. Git runs on the detail worker with external diff and textconv drivers
off, and each file renders there, cached by head, file, width, and theme.
A tour stored with [`bl tour`](cli.md#bl-tour-id-file) puts each step's number,
title, cited criterion, and Markdown narrative above its line, or its range's
first line, on the step's side when split, and marks each line it covers with
`▎` after that side's line number. A step's lines outside every hunk come in
with three lines of context; lines the file lacks are noted under the file's
header. `]t`/`[t` put the cursor on a step's first line and keep as much of
its range in view as fits. A tour written for an earlier head is carried
forward through the diff from its commit to the head, as a forge carries
review comments: a banner names both commits and how many steps are outdated,
each step whose lines are unchanged shows at the lines they moved to, a
renamed file's at its new path, and a step whose lines were edited or deleted,
or had lines added inside its range, is outdated, showing its lines as of the
tour's commit under its file's header, where `]t`/`[t` put the cursor. The
mapping reads Git objects only, on the detail worker, cached by the tour's
commit and the head. A tour whose commit is no longer in the head's history,
as after a rebase, or whose step is on a file with uncommitted changes, shows
only that it is stale.

A pull request's change view drafts a pending review. `c` opens `$EDITOR` on
the comment for the Diff line under the cursor, on a reply to the
Conversation thread under it, on the Overview draft entry under it, and
otherwise on the review's comment; saving a blank buffer removes that part.
A line of an uncommitted file can't be commented on, since it may be another
line at the head.
Drafts are kept per pull request under the state directory's `reviews/`, so
they survive restarts, and Overview lists them under Draft. `r` opens the
submit prompt: `c` comment, `a` approve, `r` request changes, `d` discard. The
forge rereads the pull request first and refuses while a line comment was
drafted on another head (marked `stale`, never posted onto other lines) or a
reply's thread is gone; it then sends the review and the replies in one call
that is never retried. Parts the forge refused stay in the draft with its
reasons. When the call's outcome is unknown, the draft says so and `r` offers
only discard: check the pull request before drafting again. Without a forge
that posts reviews or an account that may write ([GitHub](github.md)), `c`,
`r`, and `x` are disabled with the reason.

`x` on a thread in the Diff or Conversation resolves it, or unresolves a
resolved one, with one forge call that is never retried. The thread shows
`… resolving` (or `… unresolving`), and `x` on it sends nothing more, until a
fresh read of the pull request shows its state; that read also decides after
an unknown outcome. A refusal stays on the thread as `✕` with the forge's
reason until `x` tries again. GitLab forges don't resolve threads.
Review actions on a single commit's Diff are disabled with the reason, since
drafts anchor to the pull request's head.
`enter` on a commit in History opens that commit's Diff in the change view;
`backspace` returns to the commit's entry. A single commit's Diff starts with
its SHA, author, age, and full message, subject and body wrapped to the pane
as `git show` does, above the first file; branch and pull request Diffs don't.
The message isn't an entry: `j`/`k`, file and hunk jumps, and line anchors
pass over it. Git reads the body for that one commit; a commit Git lacks, such
as one from a pull request without a local head, shows the forge's message
and why its files don't show.

History opens scrolled to the newest entry, with `j`/`k` moving over entries.
Each row reads time, source, summary, then member count and actor. The time
follows `ls -l`: `Oct 26 17:20` within six months, `Oct 26  2025` before. The
source label is `item` (edits and readiness), `claim`, `agent` (a session),
`handoff`, `comment`, `change`, `git`, `action`, `hook`, or the remote provider
(`github`, `linear`, `jira`); agents, commits, comments, and remote activity
are colored, and the column is dropped below 48 cells. An edit's summary names
each field: `status todo → in-progress`, `labels +windows -human`,
`criteria 2/5 → 3/5`, or `plan changed` for long text. Each session is one row
(agent, phases, duration, state unless it is the last phase, `resumable` or
the check that refuses it, such as `checkout removed`, the first line of its
handoff, and its live [contact](cli.md#contact) channels)
with its entries folded under it. Each linked change is one row (label, title,
state, checks, review) spanning its first event to its merge, close, or last
landed commit, with its worktree, branch, opened, merged, and closed events and
landed commits folded under it. `▸` marks a row that expands: `enter` opens a
group (or a commit's diff), a cut-off summary wrapped in full, and the entry's detail, wrapped with
hanging indents. An edit's detail lists what the summary abbreviates, per field:
added and removed lines (`+`, `-`, green and red, `…` for skipped unchanged
lines), and checked or unchecked criteria (`[x]`, `[ ]`). A session's detail
aligns its fields. `!` on a session row narrows the actions menu's Sessions to
`Resume` and `Fork` for that session, each disabled with its reason when
refused; a resumable session row shows `! resume` at its right end while
selected, and nowhere else. `!` on a failed, timed-out, or refused hook row
offers `Re-run` for that hook, disabled with its reason when refused; the row
shows `! re-run` at its right end while selected. A provider that isn't `ok` shows as one
dim line at the top, such as `claims: unavailable (coordination not
configured)`. History shows the newest 200 entries; `m` raises it to 2,000.
It loads on a worker when the tab opens and is cached by item version and
event-log position. Provider activity is fetched only then, never during sync.

Bodies render up to 32 KiB; `m` raises the limit to 128 KiB. An indicator shows
when content is still cut off.

## Filtering, sorting, grouping

In the list, `/` edits the query live, after a space so typing starts a new clause.
`up`/`down` highlight a candidate; an unfinished word highlights the first. `tab` inserts the highlighted candidate, or the first.
`enter` inserts the highlighted candidate, then applies the query if it parses;
a field name stays open for its value. `esc` restores the previous query.
Syntax errors show a byte position and keep the last valid rows; unknown values
warn. Neither shows while candidates still match the word being typed. ID and
title matches are bold and underlined.

`f`, `o`, and `z` open menus for filter, sort, and group/fold. Field filters open
a value picker. `fr` toggles ready-only; `fd` toggles closed items (not archived);
`fb` toggles drafts (`-category:backlog`). Each toggles only its own term, so
`is:mine` and other `is:` terms stay.
`fc` clears filters but keeps sort and group. `F` resets the tab to its
definition: query, layout, columns, and folds. `oo` reverses every sort key.
`zA` groups by assignee, since `za` folds.

## Editing

Edits apply at once, show `●` until confirmed, and roll back with `!` on failure.
Opening a failed item shows the reason, and for a conflict, both versions.
Nothing retries automatically. `u`/`ctrl-r` undo and redo through version
checks; an external edit breaks the undo chain. Undoing a create archives the
item. GitHub has no archive: undo deletes the issue or closes it as not planned,
the status line says which, and there's no redo.

**Pickers** preselect current values and fuzzy-filter. Assignees and labels are
multi-select, configured labels first. Milestones show names, hide archived
entries, then list undeclared keys in use; typing a new key sets it. Sprints
(Linear and Jira only) list the source's open sprints, current and next first;
opening the picker loads the catalog if no view needed it yet. Status
order follows config, then the source's undeclared keys. `<`/`>` step to the
nearest accepted status in that order, skipping columns the item's source
can't take; with none in that direction the status bar says so, naming the
source. Assignee and status pickers and filter completion show
provider names for opaque IDs and write the ID. Pickers never edit config. Unsupported operations show the
missing capability in the status bar instead of opening.

`du` opens the due-date picker with quick presets (`Today`, `Tomorrow`, `+3d`,
`+1w`, `Clear`) and free-form input (`YYYY-MM-DD`, `today`, `tomorrow`,
`mon`..`sun`, `+Nd`, `+Nw`, `none`) with a live `YYYY-MM-DD` preview before
saving; it is disabled on sources that do not support due dates (D10) and
supports undo (`u`).

**Marks:** `space` marks an item (outside the Criteria tab), `V` starts a visual
range, `ctrl-a` marks the view. Edits from the list apply to the marks, or to
the selection when nothing is marked. `esc` clears marks or closes detail. `.`
repeats the last edit on the current targets.

**Reordering:** `alt+k`/`alt+up` and `alt+j`/`alt+down` move the selected item
past the next row of its source by writing `rank`, as `bl move` does, and the
item stays selected; `.` repeats the move. They work when the view's first sort
key is `rank` or `next`, in the list layout. Under `next`, priority outranks
rank, so a move stops at a priority boundary and the status bar points to `p`.
Elsewhere, including the tree and board, they're disabled with `sort by rank or
next to reorder`; on a source other than native, the status bar names it. On the
board, drag a card instead ([Mouse](#mouse)).
On macOS, `alt+j` and `alt+k` need the terminal to send Option as Meta.

**Status keys:** `S` and `D` resolve `workflow.start` and `workflow.done` per
item source, as `bl start` and `bl done` do. A refused item names its source.

**Copy** with OSC 52: `yy` ID, `yt` title, `yb` branch name, `yu` URL, `ym`
Markdown link, `yp` the URL of the change under the Changes cursor (else the
item's most advanced change), and `ys` the SHA of the commit under the History
cursor or the head of the change under the Changes cursor. The branch name is the lowercase ID plus an ASCII title slug, at
most 48 characters, cut at a word: `bl-12-debounce-detail-rendering`.

`O` opens the item URL, or the change's on a Changes entry. Only absolute
HTTP(S) URLs without credentials open,
through the platform opener, never a shell.

### Quick-add

`n` opens a one-line prompt. Tokens become chips as you type; `tab` opens the
full form.

```text
Debounce detail rendering !high @me #tui #perf ^BL-3 <BL-10 ~m-2 :feature
```

| Token | Field |
| --- | --- |
| `!urgent`, `!high`, `!medium`, `!low` | Priority. Unique prefixes work (`!h`). |
| `@handle`, `@me` | Assignee |
| `#label` | Label |
| `^ID` | Parent |
| `<ID` | Blocked by |
| `~milestone` | Milestone |
| `:type` | Type |
| `+source` | Source to create in |

Everything else is the title. Escape a token with `\` (`\#1`) or quote it.
`bl new` and MCP use the same parser (`internal/query`). References resolve like
`bl new`.

`n` preselects the source `bl new` would use: `defaults.source`, else the only
source that can create. Without either, it asks for one first. `+source`
switches it. `N` creates a child of the selected item, in its source. Sources
that can't create disable both.
On a board, the focused column sets the status.

When the title matches an open item in the source, as `bl new` checks, `enter`
shows the matches instead of creating, and a second `enter` creates. `esc`
dismisses the matches; changing the title checks again. The full form does the
same.

`+` on a pull request item (`github-pulls`) adopts it: quick-add opens with the
pull request's title, escaped so it stays the title, and its URL in `refs`. The
source and status are the ones `n` would pick within the pull request's project,
never the pull request source, and tokens still apply. Saving is one create, so
the pull request item disappears once the new item is in the snapshot
([GitHub](github.md#adopting)).

### Forms and editors

The full form covers every field the source supports, plus description and
criteria. `tab`/`shift-tab` or `up`/`down` move between fields, `enter` saves,
`esc` cancels. Lists are comma-separated. Description, plan, notes, and summary
accept `\n` for line breaks. Criteria take one entry per line, as in item files:

```text
- [ ] Handles empty input
- [x] Preserves CRLF
  Evidence: go test ./internal/format passed
Plain text is an unchecked entry
```

Invalid values stay in the form with an error. Backlog.md forms omit `rank` and
`urgent`.

| Key | Opens in `$EDITOR` | Saves by |
| --- | --- | --- |
| `e` | Description | Replacing it |
| `E` | Native: the whole item file. Others: the full form. | Replacing it |
| `c` | A new comment | Appending |
| `i` | Notes | Replacing them |

A source that can only append notes opens an empty note instead. `c` comments
as the account user on GitHub, Linear, and Jira, else as `me.default`; without
one, it is disabled.

If the item changed while you edited:

| Key | Choice |
| --- | --- |
| `y` | Keep yours (checked against the new version) |
| `t` | Keep theirs |
| `r` | Reopen with both versions in conflict markers |

Invalid frontmatter, or leftover `<<<<<<< yours`/`>>>>>>> theirs` markers, offer
`r` reopen or `d` discard. Markers are never written to an item.

## Actions

`!`, or a right-click on a row, opens the item's menu, titled with its ID. It
lists configured actions whose `when` query matches the item, then its agent
sessions, then the built-in actions likely to apply, each with its key: Status…,
Start (not yet started) or Done (active), Priority…, Assign me (not yours) or
Assignees…, Labels…, Edit title, Comment, Claim / release, Copy ID, Copy branch,
Open URL, and Archive. Built-in actions that are disabled are left out; the
palette has every action and says why one is disabled. The palette and help
include configured actions too, with disabled reasons. The item's actions and
sessions load on a worker. A menu reopened on the same item shows the ones it
last loaded at once and refreshes them in place. Otherwise the menu waits up to
150 ms for them before drawing, so they don't push its rows down under the
cursor. `confirm` actions ask `y`/`n`.
Attached actions suspend the TUI like `$EDITOR`; detached ones return at once.
Bind one with `key:` in its declaration or `action:NAME` in user `keys`. See
[Automation](automation.md). An action that names a `{change.*}` placeholder
runs on a linked change, so it is listed from a Changes entry and disabled
elsewhere with `runs on a linked change`.

Below them, `Sessions` lists the item's recorded agent sessions, newest first,
as `Resume claude · 2h` or `Fork claude · 2h` for a closed item. A refused
session shows its reason. Enter runs it like an action; a failure reports its
exit status and stderr tail, and the session stays listed. See
[Agent sessions](automation.md#agent-sessions).

## Coordination

With coordination enabled, wide lists add a Claim column (`mine`, the holder's
`agent@host`, or `expired`), also available as a view column. `C` claims or
releases the selected item. `S` and other active transitions claim first; closing
releases your claim. A bulk edit can't activate marked items; start each one. Without
`--session`, `BL_SESSION`, or `WORKLEASE_SESSION_ID`, each item has its own
session, `tui:` plus a hash of its claim, so you can hold several claims and reopening the TUI
anywhere resumes them (design.md D39). An explicit session holds one claim.
While the TUI runs, it renews your claims at half the first remaining lease; a
failed renewal shows a notice and retries until the lease lapses. After
quitting, your claims lapse within one lease. Claims refresh
every five seconds and after each operation. If a newer UI request cancels a
poll, it uses the last completed claim list so external status changes reach
lists and boards without waiting for another provider call. Claims retry on the
next poll; expiry checks still apply. A canceled startup lookup, with no prior
list, retries on the newer request. Canceled results never replace completed
claim state. An unavailable or redacted claim list shows as unknown, never as free. See [CLI coordination](cli.md#coordination).

## Workspaces

```yaml
# ~/.config/backlog/config.yaml
workspaces:
  - {name: mine, projects: [~/dev/app, ~/dev/api]}
defaultWorkspace: mine
```

Inside a project, `bl` starts in project scope; `W` toggles to the first
workspace containing it, keeping the selection when visible. `--workspace NAME`
starts in workspace scope. Outside any repository, `defaultWorkspace` opens.

Each project keeps its own sources, statuses, trust, and write and claim
context. Wide workspace lists add Project (`project.name`, or the last part of
the project ID) and Source columns. Each item's claim, its lease, and renewal
come from its own project's coordination, as in [Coordination](#coordination).
Relations and readiness use only the loaded scope; [workspace references](format.md#frontmatter-keys) disambiguate projects.

## Mouse

Click a row to select it; double-click (within 400 ms) to open it. Clicking a
group header folds or unfolds it. Click tabs to switch, or `‹`/`›`
to show the hidden tab beside them. In detail, click `⌫ back` or
`m more`/`m less` to run them, or a diagram's caption to open it. Right-click a row, or detail, to open the item's
`!` menu. Clicking a board column
header focuses it, and its edge `‹`/`›` focus the hidden column beside them; clicking a list header sorts by ID, priority, status, title,
or update time, and again to reverse. Click a criterion to select it, or its box
to toggle it. Click a relation to select it; double-click to open it. Click a
change, or a change's commit, to select it; double-click to open it. Click a
History entry, or any line of its expansion, to select it; click its `▸` or
double-click to expand or collapse it, and click `! resume` to run it. Click the
query in the status bar to edit it there. The wheel moves three rows, or scrolls
detail under the pointer; a sideways swipe moves one board column. Drag a board
card onto another column to set its status, resolved and refused as `<` and `>`
are; the target header highlights and a line marks where the card lands. A
marked card drags every mark, changing only status. Where the view's first sort
key is `rank` or `next`, the drop also places the card beside its nearest
same-source neighbor by rank, as the move keys do, and works within a column.
`esc` cancels; a drop on a header, outside the board, or on the card's own slot
does nothing, and moving past a board edge scrolls columns. In a diagram, the
wheel scrolls it and other mouse input does nothing. Drag the
divider to resize. Drag across detail text to select it, moving past an edge to scroll;
release copies it (OSC 52).

In the palette, pickers, and completion, the wheel moves the highlight and a
click picks a row, or toggles it in a multi-select. Clicking the query being
edited moves its cursor. A click outside the palette or `!` menu closes it; a
right-click there opens the menu for the row under it. Other prompts ignore the
mouse.

## Default keymap

Keys use Bubble Tea names (`down` is ↓, `ctrl+d` is Ctrl-D, `alt+x` is Alt-X).
Spaces separate a sequence (`g g`). Keys typed into a text field or picker stay
there; `ctrl-c` quits.

Emacs aliases: `ctrl+n` down, `ctrl+v`/`alt+v` page, `alt+<`/`alt+>` first or
last row, `ctrl+g` cancel, `alt+x` palette. `ctrl+p` stays go-to. Prompts,
pickers, and menus take `ctrl+g` to cancel and `ctrl+n`/`ctrl+p` to move.
Text fields edit like a shell prompt: `ctrl+a`/`ctrl+e` start and end,
`ctrl+b`/`ctrl+f` and `alt+b`/`alt+f` move by character and word,
`ctrl+d`/`alt+d` delete forward, `ctrl+w`/`alt+backspace` delete a word back,
and `ctrl+u`/`ctrl+k` delete to the start or end. Where a field has a list
(filter completion, the palette, pickers), `ctrl+j`/`ctrl+k` move instead, as in
fzf. Alt keys need a terminal that sends Option/Alt as Meta.

Remap in user config by action ID. An override replaces every default binding;
an empty value unbinds. `ctrl+` takes a letter or arrow; `alt+` takes any
character except a capital letter. Unknown actions, invalid keys, collisions,
and prefix conflicts stop the TUI at startup and name both bindings, except
that a hunk or tour step jump may extend its file jump's binding: the file
jump runs at once and the next key replaces it. To swap
two actions, override both:

```yaml
keys:
  move-down: J
  move-up: K
  next-item: j
  previous-item: k
  first: v v
  workspace: ''
```

<!-- keymap:start -->
| Action ID | Keys | Action |
| --- | --- | --- |
| `move-down` | `j`, `down`, `ctrl+n` | Move down |
| `move-up` | `k`, `up` | Move up |
| `next-item` | `J` | Next item |
| `previous-item` | `K` | Previous item |
| `first` | `g g`, `home`, `alt+<` | First row |
| `last` | `G`, `end`, `alt+>` | Last row, or row N |
| `screen-top` | `H` | Top of screen |
| `screen-middle` | `M` | Middle of screen |
| `screen-bottom` | `L` | Bottom of screen |
| `half-down` | `ctrl+d`, `pagedown` | Half page down |
| `half-up` | `ctrl+u`, `pageup` | Half page up |
| `page-down` | `ctrl+f`, `ctrl+v` | Page down |
| `page-up` | `ctrl+b`, `alt+v` | Page up |
| `previous-group` | `[` | Previous group / file |
| `next-group` | `]` | Next group / file |
| `previous-hunk` | `[ c` | Previous hunk |
| `next-hunk` | `] c` | Next hunk |
| `previous-tour-step` | `[ t` | Previous tour step |
| `next-tour-step` | `] t` | Next tour step |
| `previous-thread` | `[ u` | Previous unresolved thread |
| `next-thread` | `] u` | Next unresolved thread |
| `left` | `h`, `left` | Back / parent / left |
| `right` | `l`, `right` | Open / child / right |
| `go-to` | `ctrl+p` | Go to item |
| `open-pull` | `g p` | Open pull request |
| `detail` | `enter` | Toggle detail |
| `next-detail-tab` | `tab` | Next tab |
| `previous-detail-tab` | `shift+tab` | Previous tab |
| `back` | `backspace` | Back |
| `open-diagram` | `g d` | Open diagram |
| `split-left` | `ctrl+left` | Shrink list |
| `split-right` | `ctrl+right` | Grow list |
| `next-view` | `g t` | Next view |
| `previous-view` | `g T` | Previous view |
| `board` | `B` | Board layout |
| `tree` | `T` | Tree layout |
| `stats` | `I` | Stats layout |
| `stats-window` | `=` | Stats window |
| `query` | `/` | Edit query / find |
| `reset-view` | `F` | Reset view |
| `save-view` | `ctrl+s` | Save view |
| `workspace` | `W` | Toggle workspace |
| `refresh` | `R` | Refresh |
| `status` | `s` | Status… |
| `previous-status` | `<` | Previous status |
| `next-status` | `>` | Next status |
| `start` | `S` | Start |
| `done` | `D` | Done |
| `priority` | `p` | Priority… |
| `assignees` | `a` | Assignees… |
| `assign-me` | `A` | Assign me |
| `labels` | `#` | Labels… |
| `milestone` | `m` | Milestone… / more |
| `sprint` | `w` | Sprint… |
| `due` | `d u` | Due date… |
| `blocker` | `b` | Blockers… |
| `parent` | `P` | Parent… |
| `title` | `t` | Edit title |
| `description` | `e` | Edit description |
| `edit` | `E` | Edit all fields |
| `comment` | `c` | Comment |
| `review` | `r` | Submit review… |
| `note` | `i` | Edit notes |
| `criterion` | `x` | Toggle criterion / resolve thread |
| `claim` | `C` | Claim / release |
| `archive` | `d d` | Archive |
| `new` | `n` | New item / next match |
| `new-child` | `N` | New child / previous match |
| `adopt` | `+` | Adopt pull request |
| `move-item-up` | `alt+k`, `alt+up` | Move item up |
| `move-item-down` | `alt+j`, `alt+down` | Move item down |
| `repeat` | `.` | Repeat edit |
| `undo` | `u` | Undo |
| `redo` | `ctrl+r` | Redo |
| `actions` | `!` | Actions… |
| `open-url` | `O` | Open URL |
| `mark` | `space` | Mark |
| `visual` | `V` | Visual range |
| `mark-all` | `ctrl+a` | Mark all |
| `cancel` | `esc`, `ctrl+g` | Cancel / clear |
| `yank-id` | `y y` | Copy ID |
| `yank-title` | `y t` | Copy title |
| `yank-branch` | `y b` | Copy branch |
| `yank-url` | `y u` | Copy URL |
| `yank-markdown` | `y m` | Copy Markdown link |
| `yank-change` | `y p` | Copy change URL |
| `yank-commit` | `y s` | Copy commit SHA |
| `yank-log` | `y l` | Copy log excerpt |
| `help` | `?` | Help |
| `palette` | `:`, `alt+x` | Commands |
| `quit` | `q` | Quit / back |
| `quit-now` | `ctrl+c` | Quit now |
| `filter-status` | `f s` | Filter: Status |
| `filter-priority` | `f p` | Filter: Priority |
| `filter-assignee` | `f a` | Filter: Assignee |
| `filter-label` | `f l` | Filter: Label |
| `filter-type` | `f t` | Filter: Type |
| `filter-milestone` | `f m` | Filter: Milestone |
| `filter-is:ready` | `f r` | Filter: Toggle ready |
| `filter-is:open,closed` | `f d` | Filter: Toggle done |
| `filter-drafts` | `f b` | Filter: Toggle drafts |
| `filter-clear` | `f c` | Filter: Clear |
| `sort-next` | `o n` | Sort: Next |
| `sort-priority` | `o p` | Sort: Priority |
| `sort-rank` | `o r` | Sort: Rank |
| `sort-updated` | `o u` | Sort: Updated |
| `sort-created` | `o c` | Sort: Created |
| `sort-due` | `o d` | Sort: Due |
| `sort-id` | `o i` | Sort: ID |
| `sort-reverse` | `o o` | Sort: Reverse |
| `group-status` | `z s` | Group: Status |
| `group-category` | `z C` | Group: Category |
| `group-priority` | `z p` | Group: Priority |
| `group-assignee` | `z A` | Group: Assignee |
| `group-label` | `z l` | Group: Label |
| `group-milestone` | `z m` | Group: Milestone |
| `group-type` | `z T` | Group: Type |
| `group-parent` | `z P` | Group: Parent |
| `group-none` | `z n` | Group: None |
| `fold` | `z a` | Toggle fold |
| `fold-open` | `z o` | Open fold |
| `fold-close` | `z c` | Close fold |
| `fold-all` | `z M` | Fold all |
| `unfold-all` | `z R` | Unfold all |
| `scroll-top` | `z t` | Scroll to top |
| `scroll-center` | `z z` | Scroll to center |
| `scroll-bottom` | `z b` | Scroll to bottom |
| `view-1` | `1` | View 1 |
| `view-2` | `2` | View 2 |
| `view-3` | `3` | View 3 |
| `view-4` | `4` | View 4 |
| `view-5` | `5` | View 5 |
| `view-6` | `6` | View 6 |
| `view-7` | `7` | View 7 |
| `view-8` | `8` | View 8 |
| `view-9` | `9` | View 9 |
<!-- keymap:end -->

## Git commits

With trusted `git.autoCommit: true`, consecutive native edits share one commit
two seconds after the last successful edit. Quitting flushes the batch. Skips and
hook failures show in the status bar, and on stderr after quitting; the edits
remain. See [CLI auto-commit](cli.md#git-auto-commit).

## State

UI state lives in `~/.local/state/backlog/ui/<sha256>.json` (`$XDG_STATE_HOME`),
per project: last view, each tab's selection, the detail tab and whether it's open, and the split width (`ctrl-left`/`ctrl-right`
resize in five-cell steps). Folds survive tab switches but not restarts.

Invalid, unsupported, or oversized state is ignored with a warning. A missing
view falls back to Next; a missing item to the first row. Tab definitions are
config, not state: every launch starts each tab from its declared query,
layout, and columns.

When the terminal advertises the Program Resume Protocol via `OSC7577_TOKEN`,
the TUI reports its relaunch command (preserving `-C`, `--workspace`,
`--session`, `--high-contrast`, active `--view`, filter query, and `cwd`) on
startup, tab switches, suspend/resume (`SIGCONT`), and return from attached
`$EDITOR`, action, or agent runs. `OSC7577_TOKEN` is removed from child
environments so editors and actions do not overwrite the record. Explicit user
quit (`q` or `ctrl-c`) sends `clear=1`; `SIGTERM` and `SIGHUP` save UI state
and leave the record intact so the terminal can relaunch `bl`.

## Rendering

All provider text is stripped of terminal control sequences (design.md D21).
Widths use terminal cells. Colors adapt to the terminal's light or dark
background, mixing neutrals from its own palette. `NO_COLOR` turns styling off;
`--high-contrast` uses bold, underline, and reverse instead of faint text.

Item bodies render GitHub Markdown. An alert (`> [!NOTE]`, `TIP`, `IMPORTANT`,
`WARNING`, or `CAUTION`) renders as a quote headed by its bold type name, with
its text on the next line. An unindented fenced block with an info string
shows the first word, its language, as a dim caption line above the block.
Both are left as written inside fenced blocks, using the fence rules in
[format.md](format.md).

A `mermaid` block of type `graph`, `flowchart`, `sequenceDiagram`, or
`erDiagram` adds `g d open` to its caption. Clicking the caption opens the
diagram full screen, drawn as text; `g d` opens the first diagram at or below
the top of the viewport. The view scrolls with the detail keys, `h`/`l` and the
arrows move sideways, and `0`/`$` jump to its edges; `esc`, `q`, or `backspace`
returns to detail where it was. Layout runs off the update loop, cached by
source, width, and theme. A source over 4 KiB, a parse error, or a renderer
failure shows its reason instead. `NO_COLOR` drops `classDef` colors. Other
diagram types keep only their source.

Interactive sessions use 20% GC heap growth instead of the CLI's fixed 300 MiB
soft memory target. Explicit `GOGC` and `GOMEMLIMIT` win and are restored on
exit. See [benchmarks](benchmarks.md#tui) for measurements.

## Implementation

Nothing on the Bubble Tea update loop does I/O or work proportional to the
backlog (D14).

- `internal/engine.OpenStore` runs sources in the background. `Current` returns
  an immutable snapshot in O(1); `Subscribe` delivers only the latest.
  `Mutate`, `Undo`, `Redo`, and `Refresh` enqueue bounded requests. `Observe`
  publishes a fresh detail read from its background command. A full queue
  or an overlapping edit to one item returns `busy`, as does an edit against a
  version this session's own pending edit replaced. Only a foreign change is a
  conflict.
- `NewProjector` filters, sorts, groups, and prepares rows on one latest-wins
  worker; superseded requests can't publish.
- Detail rendering, Markdown (Glamour), go-to, completion, pickers, board and
  tree preparation, action discovery, claim polling, config writes, and Git
  commits all run in commands or workers. Navigation and `View` touch only the
  viewport.
- Native sources watch directory entries only: two descriptors per source on
  macOS and Linux. A two-second stat sweep catches in-place edits, which don't
  signal a directory on macOS. `EMFILE`/`ENFILE` fall back to 50 ms stat
  polling. A partial or failed refresh never proves deletion.
- On Windows, one overlapped `ReadDirectoryChangesW` handle per source reports
  file name, size, and last-write changes, which include in-place edits, so
  there's no per-item sweep. A notification buffer overflow still signals, and
  the refresh rescans the directory. If the watch fails to open or fails later,
  or a two-second check finds the directory moved or replaced, the source falls
  back to 50 ms stat polling.

To capture a real render without opening a pane:

```sh
task cli:build
scripts/tui-snapshot --width 80 --height 24 -- bin/bl -C /path/to/native-project tui
scripts/tui-snapshot --width 160 --height 48 --keys g t g t g t -- bin/bl -C /path/to/native-project tui
```

The helper runs a private tmux server, waits for the render to settle, prints the
pane, and shuts down its own server. `--wait TEXT` holds the keys until the
screen shows TEXT, such as forge data that arrives after the first paint, and a
bare `@` among the keys waits for the screen to settle before the rest:

```sh
scripts/tui-snapshot --width 80 --height 40 --wait '⇡#45' --keys Enter @ BTab BTab @ Enter -- bin/bl -C /path/to/project tui
```
