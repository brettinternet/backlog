# Stats

Stats answer two questions about a backlog: what to expect from it, and where work waits. They are read-only and computed from sources each time. They are not engineering reporting: there is no score, no stored history, and no export beyond `--json`.

## Surfaces

| Surface | Form |
| --- | --- |
| TUI | A fourth view layout, `stats`, toggled on any tab or saved in a view (`layout: stats`) |
| CLI | `bl stats [QUERY] [--since DURATION] [--workspace NAME] [--json]` |
| MCP | Tool `stats` with `query`, `since`, and `workspace` |

All three return one report: a window and four panels. A panel reports its own status and never fails the others.

| Panel status | Meaning |
| --- | --- |
| `ok` | Complete for the window |
| `partial` | Numbers shown are a lower bound; `reason` says why (a backfill is running, a read hit its bound, or a source can't supply a metric) |
| `stale` | The last refresh failed; cached numbers are shown with the reason |
| `unavailable` | No source, forge, repository, or event log can supply the panel; `reason` says which |

## Window and buckets

- `--since` takes a duration (`7d`, `4w`, `12w`, `26w`, `1y`, `6mo`). The default is `4w`. The TUI cycles `7d`, `4w`, `12w`, `26w`, and `1y`. `ParseStatsWindow` accepts `y` (52 weeks / 364 days) and `mo` (30 days) while `hooks.ParseSince` keeps `m` as minutes everywhere (`bl events --since 30m` is unaffected).
- The window ends at the end of today in the clock's time zone.
- A window of 14 days or less has one bucket per calendar day (`day`). Windows of 15 to 112 days (`<= 16w`) use seven-day buckets (`week`). Windows longer than 112 days use whole 28-day buckets (`4w`), the last ending today, so every bucket is whole and comparable (`26w` reports 7 four-week buckets; `1y` reports 13 four-week buckets / 364 days). A bucket is labeled by its last day.
- A window that isn't a whole number of buckets extends back to the start of its oldest bucket: `--since 30d` reports five weeks.
- Percentiles use the nearest-rank method. Every distribution reports `p50`, `p85`, the sample count `n`, and `unknown`, the items it had to leave out.
- Durations are integer seconds in JSON. Text and the TUI show the largest unit that keeps two significant figures: `38m`, `5h`, `3d`, `6w`.
- **Period-over-period comparison:** when already-cached inputs cover the immediately preceding equal-length window (`[since - span, since)`) without exceeding bounds or truncation, Flow (`previous: {closed, leadP50?, cycleP50?}`), Reviews (`forges[].previous: {merged, firstReviewP50?, mergeP50?}`), and Activity (`repos[].previous: {commits}`) report previous figures and TUI/CLI render concise inline deltas (e.g. `58 closed (+14%)`, `p50 5h (-22%)`), omitted when the previous value is 0 or unavailable. No metric history is stored.

## Population

Flow and Agents cover the items the query matches, with two adjustments:

1. **State terms are ignored.** Flow is movement between workflow states, so a query term about an item's current state would empty half of every chart. The report drops top-level `status:` and `category:` terms, `is:open`, `is:closed`, `is:ready`, `is:blocked`, `is:waiting`, `is:unknown`, `is:claimed`, `is:pending`, and `claimed:` terms, negated or not. Every other term applies as written, so `assignee:me is:open` reports my items in every state. The report and the TUI panel header show the query that was applied. The board already separates these terms for its columns (`boardEmpty` and `statusOnly` in `internal/tui/board.go`); move that classification into `internal/query` and share it.
2. **Archived items are included.** Finished work is what gets archived, so the stats load reads `archive/` the way an `is:archived` query does (`engine.LoadReads` with `archived` set). Archived items count only in closed, lead, and cycle numbers.

Reviews and Activity cover a repository in the window, not the query, and their headers name the forge or branch so that is visible.

## Panels

### Flow

| Metric | Definition |
| --- | --- |
| Open by status | Open items now, per status in workflow order. Keys a status `includes` (D36) count under their entry. |
| Readiness (`open.readiness`) | Partition of open matched items summing to `open.count`: `humanGated` (unchecked D47 `Human:` step), `blocked`, `active` (in an `active` category, not human-gated/blocked), `ready`, `waiting` (excluding `humanGated`), and `unknown`, plus `overdue` (parseable `YYYY-MM-DD` `due` strictly before today in the clock's time zone, omitted when 0). Rendered in the TUI as a proportional glyph bar (`█` ready, `▓` active, `▒` blocked/human, `░` waiting/unknown) with non-zero counts. |
| Priority (`open.byPriority`) | Open matched items by priority in canonical order (`urgent`, `high`, `medium`, `low`, `none`), omitting zero-count priorities and omitted altogether when all open items are `none`. |
| Open / WIP trend (`openSeries`, `activeSeries`) | Open matched items (and active-category items on full timelines) at each bucket's `End`, aligned to `window.buckets` and summed across workspace projects. Remote/partial-timeline sources derive `openSeries` from `created`/`closed` and omit `activeSeries`. Rendered as compact sparklines (`Open trend`, `WIP trend`) in TUI/CLI. |
| Age of open | Now minus `created`, over open items: `p50`, `p85`, and the oldest. |
| Created | Items whose `created` falls in each bucket. |
| Closed | Items that first entered a `done` or `canceled` category in each bucket. Canceled is also reported separately; TUI shows net flow (`+created / -closed · net N`) and canceled count (when > 0) under the bucket chart. |
| Lead time | `created` to closed, for items closed in the window. Carries per-bucket nearest-rank `p50` in `byBucket` (bucketed by closed time, `null` for empty buckets, omitted when empty or single-bucket; workspace merges combine underlying per-bucket samples first). |
| Cycle time | First entry into an `active` category to closed, for items closed in the window. An item with no observed active status is `unknown`, never zero. Carries per-bucket nearest-rank `p50` in `byBucket` (bucketed by closed time). |
| Time in status | For each status, how long items that left it in the window had spent there. Only for sources with a full timeline. |
| Past p85 | Active items whose time since first becoming active already exceeds the cycle-time `p85`. |
| Clears in | Open matched items divided by the median and by the 15th-percentile weekly closed count (for `4w` buckets, each 28-day count is normalized to a weekly rate via `(c + 2) / 4`), each rounded up to whole weeks. Omitted with fewer than four week/4w buckets. When the 15th-percentile rate is zero, only the median figure is shown. |
| Reopened (`reopened`) | For sources with a full timeline, matched items transitioning from `done` back to an open category inside the window (including working-tree overlay), out of full-timeline matched items closed in the window (`{count, of}`). Omitted when no full timeline is present. |
| Closed mix (`closedByType`, `closedByLabel`) | Items closed in the window by `type` (sorted by count descending then type ascending, omitted when all untyped) and top 6 `labels` (sorted by count descending then label ascending, omitted when unlabeled). |
| Assignees (`assignees`) | Per-assignee workload (`open`, `active`, `blocked` including `waiting`/`human-step`, `closed`, and median `cycle` time in seconds), marking `me` per source (D11), counting multi-assignee items under each assignee, and appending `unassigned` when the population has both assigned and unassigned items. Sorted by `open` descending, then `active` descending, then `name` ascending — never `closed` descending (D48). Hidden in TUI and CLI text when every matched item is unassigned or when the applied query filters to a single assignee (e.g. `assignee:me`). |
| Proof | For items closed in the window on sources with criteria, checked non-`Human:` criteria and definition-of-done entries per bucket by evidence kind (`ran`, `claimed`, `missing`) and the window `ran` share (`Observed`), plus per-bucket items whose every such entry is `current` as a share of items whose state could be derived (`Proved`). Items with no linked change or underivable state count in `unknown` and stay out of the share, never as unproved. |

`Observed` reads directly from item and `archive/` files so it remains accurate over any window. `Proved` depends on linked changes: over longer windows (`12w`/`26w`/`1y`), deleted local branches or pull requests past `changes.MaxPulls` (1,000) without landed-commit links fall into `unknown` and stay out of the share rather than reading as unproved.

### Reviews

One block per forge. "Start" for a pull request is the later of when it was opened and when it was last marked ready for review.

| Metric | Definition |
| --- | --- |
| Opened, merged, closed unmerged | Pull requests by `created`, `merged`, and `closed` time per bucket. |
| Bot volume (`bot`) | Window totals (`opened`, `merged`, `closedUnmerged`) for pull requests authored by a bot (`Bot == true`). Surfaced on summary and closed-unmerged lines when non-zero; bots stay listed and marked `bot` in the Reviewer and Author tables. |
| First review | Start to the first submitted review by anyone but the author, for pull requests first reviewed in the window. Carries per-bucket nearest-rank `p50` in `byBucket` (bucketed by first-review time, `null` for empty buckets). |
| Merge | Start to merged, for pull requests merged in the window. Carries per-bucket nearest-rank `p50` in `byBucket` (bucketed by merged time, `null` for empty buckets). |
| PR size (`size`) | Nearest-rank `p50` and `p85` of `additions + deletions` across pull requests merged in the window. A merged pull request present only in `.review-stats.json` (absent from `.pulls.json`) counts in `unknown`; a genuine 0-line pull request from `.pulls.json` counts as 0. |
| Changes req (`changesRequested`) | Share (`{count, of}`) of pull requests merged in the window with review-stats rows loaded that received at least one non-pending `CHANGES_REQUESTED` review from someone other than the author. Omitted when `of` is 0. |
| Unreviewed | Open, non-draft pull requests with no review from a person other than the author: the count and the oldest's age since its start. A bot's review doesn't clear it. |
| Open PRs (`openHealth`) | Currently open pull requests from cached `PullRequest` state: `unreviewed` (matching `unreviewed.count`), `approvedWaitingMerge` (`review == "approved"`, non-draft), `changesRequested` (`review == "changes"` / `"changes_requested"`, non-draft), `failingChecks` (`checks == "failing"`, non-draft), and `draft` (`draft == true`). Zero counts are omitted in text/TUI. |
| Reviewer: reviewed | Distinct pull requests by others on which the person submitted a review in the window, plus per-bucket counts in `byBucket`. |
| Reviewer: approved, changes | Reviews submitted in the window with that state. |
| Reviewer: comments | Review comments (each review's comment count) plus conversation comments, on others' pull requests, in the window. |
| Reviewer: first review | Median of start to that reviewer's first review on each pull request. |
| Reviewer: waiting on them | Open pull requests that currently request their review: the count and the oldest's age since its start. A team request lists the team. |
| Author: open, opened, merged, merge, size | Currently open pull requests (draft and non-draft), pull requests opened and merged in the window, median start-to-merge time, median merged size (`sizeP50`, lines changed), and pull requests opened per bucket in `byBucket`. Lines are a size signal and never a sort key. |

Reviewers sort by pull requests reviewed, authors by pull requests opened. Bots are listed and marked `bot`. The viewer's row is marked `me` (D11). Pending reviews are ignored. Nothing a person does on their own pull request counts as review.

### Activity

One block per repository, for the default branch (as `defaultBranch` in `internal/changes/local.go` resolves it).

| Metric | Definition |
| --- | --- |
| Commits | Non-merge commits by author time per bucket. |
| Daily (`daily`) & Heatmap | Per-day commit counts aligned to local dates from `window.since` to `window.until`. On windows `>= 12w` with viewports wide enough to fit (`>= 70` cols for `12w`, `>= 100` cols for `26w`/`1y`), the TUI renders a 7-row Mon–Sun calendar heatmap using 5 monotonic fill glyphs (`· ░ ▒ ▓ █`) with month labels and no color dependence, dropping cleanly on narrower terminals. |
| Added, removed | Lines from `--numstat`. Binary files and paths matching `stats.activity.exclude` (slash-normalized glob patterns including `**` wildcards, configured in user, project, or local settings and applied during aggregation without re-running Git) add to neither line count while commits still count. |
| Per author | Commits (total and per-bucket `byBucket`), active days (distinct local calendar days in the window's time zone), commit share (`commits / total`), added, and removed per mailmap-resolved author, keyed by email and shown by name. Sorted by commits descending. |
| Areas | Top six directories at depth ≤ 2 (`.` for root files, `docs` for depth-1, `internal/tui` for deeper paths, normalizing `--numstat` rename notation to the destination path): distinct non-merge commits touching the area and non-excluded added/removed lines. Sorted by commits descending, then path ascending. |

Lines are shown as a size signal and are never a sort key.

### Agents

From this host's event log ([events.md](events.md)), for matched items closed in the window. The header names the host.

| Metric | Definition |
| --- | --- |
| Sessions per item | Distinct `session.id` values on the item's events: `p50`, `p85`, and the share of items with exactly one. |
| Claim to done | The item's first `claim.acquired` to its transition into a done category, per agent kind of the session that finished it. Sessions named `tui:` (D39) group as `person`, and sessions with no agent kind group as `other`. An item claimed before the window (no `claim.acquired` in the window, or a `claim.released`/`claim.transferred` before its first `claim.acquired`) has `unknown` claim time. |
| Handed over | Items a session acquired and a different session finished, with no `claim.transferred` between them: the count and its share of items with events. |
| Verified independently (`independent`) | Share (`{count, of}`) of matched items closed locally in the window on criteria sources whose cached proof state is all-`current` where a session distinct from the item's implementing/claiming sessions wrote the current evidence on every checked non-`Human:` entry (D49). Reuses Flow's cached proof input without starting Git or Worklease; omitted when `of == 0` or while proof state is still loading (marking Agents `partial` when loading). Never publishes session IDs or hostnames beyond the `host` header. |
| Concurrency (`concurrency`) | Concurrent active claims (`{peak, p50, p85, n}`) sampled at each `claim.acquired` event across matched items in the window. Active claim intervals reconstruct from `claim.acquired`, `claim.released`, `claim.transferred`, and `done`/`canceled` transitions; an unclosed claim (e.g. a crashed session) closes at the earliest of `done`/`canceled`, a later `claim.acquired` on the same item, or a 2-hour inactivity cap after the holder session's last event on that item. Workspace reports merge timestamped intervals across projects before computing `peak`, `p50`, and `p85`. Omitted when coordination is disabled or `n == 0`. |
| Human gate wait (`humanWait`) | Distribution (`Dist`, integer seconds) of elapsed time from an `item.readiness` transition into `waiting` with reason `human-step` (D47) until the item leaves `human-step` (transitions to `ready`, another readiness without `human-step`, or enters `done`/`canceled`) inside the window. Workspace reports merge raw samples across projects. Omitted when `n == 0`. |
| Closed per kind | Items closed per agent kind (total and per-bucket `byBucket`), sorted by closed count descending. |

"Closed in the window" comes from the event that moved the item into a `done` category. Items the population says closed in the window with no local events count as `unknown` when a timeline is available, and are otherwise invisible to this panel. Without coordination, the panel reports `partial` (`claim metrics unavailable`), omits `handedOver`, `concurrency`, and `claimToDone`, and still reports sessions per item, independent verification, human-gate wait, and closed per kind. While cached proof state is still loading, the panel reports `partial` (`deriving proof state`) and omits `independent`. With no event log at all, the panel is `unavailable`. One pass over the event log (`hooks.Log.VisitSince`) runs per request on a worker and starts no Worklease or Git process.

## Inputs

Nothing is written to item files, every cache is disposable (D22), and no input is read on the Bubble Tea update loop (D14). Aggregation runs on a worker over the immutable snapshot and whatever inputs are cached; a missing input makes its panel `partial`, never slow.

| Input | Read | Bound | Cache key |
| --- | --- | --- | --- |
| Items | The snapshot, archive included | None | Snapshot revision |
| Status timeline, native and Backlog.md | `git log` of commits changing a `status:` line under the source directory, then one `git cat-file --batch` of those item files, parsed as items | One year, 20,000 commits | Source and head commit; a new head reads only `OLD..NEW`; a non-descendant head rebuilds |
| Status times, remote and Beads | Fields on the existing list queries: Linear `startedAt`, `completedAt`, `canceledAt` (closed, lead, cycle); GitHub `closedAt` (closed, lead; cycle `unknown`); Jira `resolutiondate` (closed, lead; cycle `unknown`); Beads `started_at`, `closed_at` (closed, lead, cycle). No time in status; Flow reports `partial` naming each such source in the population | None; no extra request | The source's remote cache (none for Beads) |
| Pull requests | The forge list (D43): up to 1,000 newest-updated, open, merged, and closed | `changes.MaxPulls` | `.pulls.json`, unchanged |
| Review stats | One paged forge query over pull requests updated in the window: reviews, conversation comments, review requests, last ready-for-review time | The window and `changes.MaxPulls` | Beside `.pulls.json`, by pull request number and update time |
| Activity | `git log --no-merges --numstat` of the default branch | The window, 20,000 commits | Repository and head commit |
| Proof state | Derived on the stats worker with `bl proof`'s deriver from the linked changes the projection already holds; evidence kinds parse from the snapshot with no read | D43 change bounds | Disposable cache by repository, head commit, and item version |
| Agents | Per-segment scan over the event log (`*.jsonl`) for the window | The window | Disposable XDG per-segment cache keyed by file identity, size, and schema for rotated segments; active tip `current.jsonl` is parsed directly |

Rules for the reads:

- **Timeline timing.** A status change is timed by the file's `updated` at that revision when the revision advanced it, else the commit's author time. The working tree is the newest revision: when the snapshot's status differs from the last committed one, the change is timed by the item's `updated`. Statuses that came and went between two commits are unseen.
- **Timeline identity.** Timelines key by item ID, so archiving and Backlog.md folder moves keep one timeline.
- **Git.** Every command runs through `git.Run`, which supplies D43's environment. `git.Run` buffers all output and stops at 10 seconds, so a bulk read needs a streaming variant with its own deadline; a read that hits its bound or deadline keeps what it parsed and reports `partial`.
- **Review stats are demand-gated.** The read runs only while a stats layout is open or `bl stats` asks for Reviews, through the account's request queue, single-flight across processes like the pull list. An ordinary changes refresh never runs it. Review comments are counted from each review's `comments.totalCount`; review threads are never paged.
- **Remote times stay out of versions.** Started and closed times are excluded from the item version, as the sprint is (D31), so upgrading emits no events.
- **No Worklease process** is started for stats.

## Identity

Each panel names people in its own source's form: Flow by assignee, Reviews by forge login, Activity by Git author. "Me" is resolved per source (D11): the forge account's user, and the repository's `user.email` for Git. Identities are never merged across panels.

## Performance

Budgets are in [design.md §11](design.md#11-performance): the aggregate over cached inputs takes at most 30 ms at 10k items and 80 ms at 50k for a 12-week window, and the layout's first frame with warm inputs appears within 100 ms, never waiting on Git or a forge. `View` costs time proportional to the buckets and rows on screen.

## Layout

The layout replaces the list body (`I` toggles it on any tab, or declare `layout: stats` with optional `since` in `views`; `ctrl-s` saves both). Panels stack in one cursor-navigable pane (`▌` marks the focused row): `j`/`k` (with counts), `ctrl+d`/`ctrl+u`, `gg`, and `G` move and scroll, `[` and `]` jump between panel headers, `za`/`zM`/`zR` (and `enter` on a panel header) fold and unfold panels to their single header line (`▸`) while keeping header summaries and statuses visible, and `=` cycles the window (`7d`, `4w`, `12w`, `26w`, `1y`). Pressing `enter` on a drillable Flow status, `Past p85`, `Readiness`, `Assignee`, or Reviews `Unreviewed`/`Open PRs` row switches the tab to `list` layout with a valid [query](query.md) filter (preserving Flow's applied query), and `backspace` restores `layout: stats` with the prior query, window, cursor, scroll, and folds. Keys that need a selected item remain disabled. The status bar keeps the query on the left and shows the window on the right (`stats · 4w`). A panel that isn't `ok` shows its status and reason at the right of its header line, and an `unavailable` panel renders as its header line alone.

At 100 columns or wider, a panel puts its bucket chart beside its figures as below, adds a `Trend` sparkline column (`▁..█`, `·` for zero/empty buckets) on person and agent tables, and draws shared-scale log-normalized whisker bars (`─` track, `█` at `p50`, `┤` at `p85`, single `█` when `p50 == p85`) beside `Time in status`. Narrower, panels stack and drop the `Trend` column and whisker bars so numbers never wrap; inline duration sparklines stay at the end of `Lead time`, `Cycle time`, `First review`, and `Merge` lines. All bars, sparklines, and whiskers use Unicode glyphs with no legends, so nothing depends on color.

```text
 backlog   Next   Active   Mine   Open   Board                                      ✓ tasks  ✓ app

 Flow · assignee:me                                                            31 open · 58 closed

   Open                             Week to     Created             Closed
   Draft          4  ██             Nov 30      ██████        12    ████▌          9
   To Do         14  ███████        Dec  7      ████           8    ███████       14
   In Progress    6  ███            Dec 14      ███████▌      15    ██████        12
   In Review      7  ███▌           Dec 21      ███▌           7    ███████████▌  23
                                    Total       +42 / -58 · net -16 · 1 canceled

   Age of open    p50  6d   p85 34d   oldest 16w         Time in status    p50    p85
   Lead time      p50  3d   p85 11d   █▇▅▄               To Do              2d     9d   ────────█┤
   Cycle time     p50  5h   p85  2d   4 unknown   █▆▄▃   In Progress        4h     1d   ──────█─┤
   Past p85       3 active                               In Review          1d     4d   ───────█┤
   Clears in      3 to 4 weeks at 12 to 9 closed a week
   Reopened       2 of 58 (3%)
   Proof          ran 74% (40/54)   proved 68% (3 unknown)   ▁▄▆█

   Readiness      █████▓▓▓▓▒▒░░   12 ready · 10 active · 3 blocked · 2 human · 1 waiting · 3 unknown · 2 overdue
   Priority       2 urgent · 9 high · 14 med · 6 low
   Closed mix     24 feature · 11 bug · 3 chore
   Top labels     12 tui · 9 engine · 5 docs

 Reviews · github acme/app                                               partial · read 120 of 340

   Week to     Opened              Merged               First review     p50  5h   p85  2d   █▆▅▃
   Nov 30      ██████        12    █████         10     Merge            p50  1d   p85  4d   █·▅▃
   Dec  7      ████           8    ████▌          9     PR size          p50 142   p85 680 lines
   Dec 14      ███████▌      15    ██████        12     Changes req      9 of 47 (19%)
   Dec 21      ███▌           7    ████████      16     Unreviewed       5 open · oldest 6d
                                                        Open PRs         2 approved · 1 changes · 3 failing · 4 draft
                                                        Closed unmerged  22 (21 bot)

   Reviewer          Reviewed  Approved  Changes  Comments  First review  Waiting on them  Trend
   review-bot  bot         52         0        0       140            2m                   ▇█▆█
   alice                   41        33        6        87            3h           2 · 1d  ▆█▇▇
   bob  me                 18        15        2        31            9h           7 · 6d  ▃·▆█

   Author            Open  Opened  Merged   Merge     Size  Trend
   bob  me              2      22      24      1d      184  ▅▇▆█
   dependabot  bot      1      18       3      4h       12  █▅▇▆
   dana                 3      14      15      2d      420  ▃▅·█

 Activity · main                                                                       186 commits

   Week to     Commits               Added  Removed     Author        Commits  Days   Added  Removed  Trend
   Nov 30      ████████        41    3,210    1,104     bob  me            97    18   6,480    2,950  ▆▅▇█
   Dec  7      ██████▌         33    2,087      640     dana               61    14   4,120    1,310  ▇▅██
   Dec 14      ██████████▌     53    4,932    2,415
   Dec 21      ████████████    59    1,831      751

   Areas            Commits             Added  Removed
   internal/tui     ████████████  58    4,120    1,640
   internal/engine  █████████     44    2,890    1,120
   docs             ████          19      820      290

 Agents · this host (studio)                                                 58 closed · 9 unknown

   Sessions per item       p50 1   p85 3   one session 71%
   Handed over             6 of 49
   Verified independently  14 of 38 (37%)
   Concurrency             peak 4   p50 2   p85 3
   Human gate wait         p50  2h   p85  1d

   Agent       Closed  Trend   Claim to done
   claude          27  ▄▅▆█    p50 38m   p85  2h
   person           6  ·▅·█    p50  3h   p85  1d

 assignee:me is:open                                                                    stats · 4w
```

Reading it: the tab is Mine, so Flow drops `is:open` and reports `assignee:me` in every state (omitting the Assignees table because the query already narrows to one assignee; unfiltered tabs show `Assignee / Open / Active / Blocked / Closed / Cycle` sorted by open then active). Review requests are piling up on `bob` (seven waiting, the oldest six days) while `review-bot` responds in minutes, and the forge read is still backfilling.

## JSON

The frozen JSON shape is specified in [cli.md](cli.md#bl-stats-query---since-duration---workspace-name). Arrays under a panel align with `window.buckets`; the example below illustrates all four panels populated.

```json
{
  "window": {"since": "2026-11-24T00:00:00-07:00", "until": "2026-12-22T00:00:00-07:00",
             "bucket": "week", "buckets": ["2026-11-30", "2026-12-07", "2026-12-14", "2026-12-21"]},
  "flow": {
    "status": "ok", "query": "assignee:me",
    "open": {"count": 31,
             "byStatus": [{"status": "todo", "name": "To Do", "category": "todo", "count": 14}],
             "age": {"p50": 518400, "p85": 2937600, "max": 9676800, "n": 31, "unknown": 0},
             "readiness": {"ready": 12, "active": 10, "blocked": 3, "humanGated": 2, "waiting": 1, "unknown": 3, "overdue": 2},
             "byPriority": [{"priority": "urgent", "count": 2}, {"priority": "high", "count": 9}]},
    "created": [12, 8, 15, 7], "closed": [9, 14, 12, 23], "canceled": [0, 1, 0, 0],
    "lead": {"p50": 259200, "p85": 950400, "n": 58, "unknown": 0, "byBucket": [432000, 345600, 259200, 172800]},
    "cycle": {"p50": 18000, "p85": 172800, "n": 54, "unknown": 4, "byBucket": [43200, 28800, 18000, 10800]},
    "inStatus": [{"status": "todo", "name": "To Do", "p50": 172800, "p85": 777600, "n": 40, "unknown": 0}],
    "pastP85": 3,
    "forecast": {"open": 31, "weeks": 3, "weeksSlow": 4, "rate": 12, "rateSlow": 9},
    "assignees": [
      {"assignee": "alice", "name": "alice", "open": 9, "active": 3, "blocked": 2, "closed": 14, "cycle": 14400},
      {"assignee": "bob", "name": "bob", "me": true, "open": 6, "active": 2, "blocked": 0, "closed": 19, "cycle": 18000},
      {"assignee": "", "name": "unassigned", "unassigned": true, "open": 16, "active": 1, "blocked": 4, "closed": 25, "cycle": 43200}
    ],
    "closedByType": [{"type": "feature", "count": 24}, {"type": "bug", "count": 11}],
    "closedByLabel": [{"label": "tui", "count": 12}, {"label": "engine", "count": 9}],
    "reopened": {"count": 2, "of": 58},
    "proof": {
      "observed": {"ran": [6, 9, 11, 14], "claimed": [3, 2, 2, 1], "missing": [3, 2, 1, 0], "share": 0.7407},
      "proved": {"status": "ok", "current": [0, 4, 9, 14], "of": [4, 10, 12, 14], "unknown": [1, 1, 1, 0], "share": 0.675}
    }
  },
  "reviews": {
    "status": "partial", "reason": "read 120 of 340 pull requests",
    "forges": [{
      "name": "github acme/app",
      "opened": [12, 8, 15, 7], "merged": [10, 9, 12, 16], "closedUnmerged": [8, 4, 7, 3],
      "firstReview": {"p50": 18000, "p85": 172800, "n": 44, "unknown": 0, "byBucket": [32400, 21600, 18000, 10800]},
      "merge": {"p50": 86400, "p85": 345600, "n": 47, "unknown": 0, "byBucket": [172800, null, 86400, 43200]},
      "size": {"p50": 142, "p85": 680, "n": 47, "unknown": 0},
      "changesRequested": {"count": 9, "of": 47},
      "unreviewed": {"count": 5, "oldest": 518400},
      "openHealth": {"unreviewed": 5, "approvedWaitingMerge": 2, "changesRequested": 1, "failingChecks": 3, "draft": 4},
      "bot": {"opened": 24, "merged": 3, "closedUnmerged": 21},
      "reviewers": [{"login": "alice", "reviewed": 41, "approved": 33, "changesRequested": 6,
                     "comments": 87, "firstReview": 10800, "waiting": {"count": 2, "oldest": 86400},
                     "byBucket": [8, 12, 10, 11]}],
      "authors": [{"login": "bob", "me": true, "open": 2, "opened": 22, "merged": 24, "merge": 86400, "sizeP50": 184,
                   "byBucket": [4, 6, 5, 7]}]
    }]
  },
  "activity": {
    "status": "ok",
    "repos": [{"name": "acme/app", "branch": "main",
               "commits": [41, 33, 53, 59], "added": [3210, 2087, 4932, 1831], "removed": [1104, 640, 2415, 751],
               "authors": [{"name": "bob", "me": true, "commits": 97, "activeDays": 18, "share": 0.5215, "added": 6480, "removed": 2950, "byBucket": [20, 18, 28, 31]}],
               "areas": [{"path": "internal/tui", "commits": 58, "added": 4120, "removed": 1640}]}]
  },
  "agents": {
    "status": "ok", "host": "studio", "closed": 58, "unknown": 9,
    "sessions": {"p50": 1, "p85": 3, "single": 0.71},
    "handedOver": {"count": 6, "of": 49},
    "independent": {"count": 14, "of": 38},
    "concurrency": {"peak": 4, "p50": 2, "p85": 3, "n": 38},
    "humanWait": {"p50": 7200, "p85": 86400, "n": 7, "unknown": 0},
    "kinds": [{"agent": "claude", "closed": 27, "claimToDone": {"p50": 2280, "p85": 7200, "n": 27, "unknown": 0}, "byBucket": [4, 6, 7, 10]}]
  }
}
```

A panel that isn't `ok` carries `reason`. An `unavailable` panel carries only `status` and `reason`.

## Not included

Rejected in D48: a composite productivity score, merging identities across sources, stored metric history, estimates and burndown, bulk provider activity reads for time in status on remote sources, and `worklease history` per item. Deferred, with no task yet: reviewer detail for GitLab and cross-host agent stats.
