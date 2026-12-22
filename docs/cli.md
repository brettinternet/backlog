# CLI

```sh
bl ls 'is:open priority:>=high' --sort priority,id --group status -n 20
bl ls --view Next
bl show 12
bl show tasks:BL-012 --section criteria --json
bl next 'label:cli' -n 3 --explain --json
```

Every command accepts `-C DIR` and `--json` (`-j`), before or after the command
name. JSON output is the [schema-version-1 envelope](design.md#7-agent-interface).
The `ls`, `show`, `next`, and write command interfaces are frozen.

`bl --help` lists item commands first, then the Automation, Coordination, and
Project groups. `bl COMMAND --help` (or `bl help COMMAND`, including
subcommands such as `bl help auth login`) shows arguments, options, and
examples. Bare `bl config` runs `config show`. `import`, `adapter`, `source`,
and `auth` without a subcommand print their help, or exit 2 with `--json`. A usage error
prints the problem and `Run bl COMMAND --help for usage.` on stderr.

Short flags: `-n` limit, `-s` status (`new`) or section (`show`, `edit`), `-b`
body, `-e` evidence, `-f` follow, `-y` yes, `-j` JSON, and `-C` directory.

## Version

`bl version` and `bl --version` print `bl VERSION (SHA, built TIME)`, with a
seven-character commit SHA and a UTC RFC 3339 build timestamp. Builds without
injected metadata report an unknown build time and omit the unknown commit.
With `--json`, `data` contains `version`, `commit` (unshortened), `build_time`,
and `go`.

## IDs

`12`, `012`, and `BL-12` all find `BL-012`. Numeric IDs use each native
source's prefix. `source:ID` picks one source. An ambiguous ID exits 2 and lists
the matches in the message and `error.details.matches`; so does an ID stored
both active and archived (pick one with a [path selector](#bl-renumber-from-to)).
A missing ID exits 3.

`.` is the item the current branch names: `bl show .` in a worktree on
`feat/bl-12-slug` shows BL-12, and `bl new "Fix ^."` or `bl set 7 blocked_by=.`
references it. The branch is the invoking checkout's (`-C DIR`'s),
read by the rule that [links changes](design.md) (D43): the branch name, or its last
`/` segment, starts with the ID followed by `-` or the end. A detached HEAD or a
branch naming no item exits 3; a branch naming several items exits 2 and lists
them. MCP refuses `.` with `usage`.

## Read commands

### `bl ls [QUERY] [--view V] [--sort S] [--group G] [-n N] [--workspace NAME]`

Alias: `bl list`.

QUERY uses the [query language](query.md); multiple arguments are joined with
spaces. Put `--` before a negated first term: `bl ls -- -label:wontfix`.

- Without an `is:` term, `is:open` is added. Use `is:closed` for closed items.
- Archived items load only for a positive `is:archived` term and are never ready.
- `--view` selects a saved view by exact name. Its query is ANDed with QUERY.
  Precedence for sort and group: flags, then the view, then query directives.
- Without a sort, `next` ranking orders items. Sorting runs before `-n`, then
  grouping. An item with several labels or assignees appears in each group.
- `-n` defaults to 0 (all). Negative values are usage errors.
- `--workspace NAME` reads every project in a [workspace](design.md#5-projects-configuration-and-trust)
  with its own statuses and trust. Items gain `project`, `source` becomes
  `url.QueryEscape(project.id)/source-id`, and JSON adds top-level `projects`
  (`[{id, root?}]`, omitting `root` when a project has no local control root)
  without altering item fields.

Partial remote scans still return results: fresh rows can be ready, but stale
rows and missing or stale blockers never are. Unknown coverage or error findings
fail the read.

```json
{"groups":[{"value":"todo","items":[{"source":"tasks","id":"BL-012","title":"Ready","status":"todo","category":"todo","priority":"high","version":"opaque-content-hash"}]}]}
```

An ungrouped result is one group with `value: ""`, even when empty. An empty
grouped result is `groups: []`. Every item has all eight fields; unset priority
is `""`. `status` is the raw provider status. IDs keep their padding.

### `bl stats [QUERY] [--since DURATION] [--workspace NAME]`

Computes read-only backlog stats over a time window ([stats.md](stats.md)).
QUERY uses the [query language](query.md); multiple arguments are joined with
spaces.

- `--since` takes a positive duration (`7d`, `4w`, `12w`, `26w`, `1y`, `6mo`;
  default `4w`). `y` is 52 weeks (364 days) and `mo` is 30 days, while
  `bl events --since` keeps `m` as minutes. Windows of 14 days or less use
  calendar-day buckets (`day`); windows of 15 to 112 days (`<= 16w`) use
  seven-day buckets (`week`); longer windows use whole 28-day buckets (`4w`,
  so `26w` reports 7 buckets and `1y` reports 13 buckets), ending today and
  extending back to the start of the oldest whole bucket (`--since 30d` reports
  five weeks). On `4w` buckets, Flow's `forecast` normalizes 28-day closed
  counts to weekly rates.
- Flow reports `openSeries` (open matched items at each bucket's `End`) and
  `activeSeries` (active-category matched items on full timelines), aligned to
  `window.buckets` and summed across workspace projects, rendered as `Open
  trend` / `WIP trend` lines in text output.
- When already-cached inputs cover the immediately preceding equal-length window
  without exceeding bounds or truncation, `flow.previous` (`{closed, leadP50?,
  cycleP50?}`), `reviews.forges[].previous` (`{merged, firstReviewP50?,
  mergeP50?}`), and `activity.repos[].previous` (`{commits}`) report previous
  figures and text output renders concise inline deltas (omitted when previous
  is 0 or unavailable).
- Flow ignores top-level workflow-state terms (`status:`, `category:`,
  `is:open`, `is:closed`, `is:ready`, `is:blocked`, `is:waiting`, `is:unknown`,
  `is:claimed`, `is:pending`, `claimed:`, negated or not) and applies all other
  terms as written. `data.flow.query` names the applied query.
- Archived items are loaded with the snapshot and count only in closed-side
  metrics, never in `open`, `age`, or `created`.
- `flow.open.readiness` partitions open matched items into `ready`, `active`,
  `blocked`, D47 `humanGated`, `waiting`, and `unknown` (summing to
  `open.count`), plus `overdue` (parseable `YYYY-MM-DD` `due` strictly before
  today, omitted when 0). `flow.open.byPriority` reports non-zero open counts
  in canonical priority order (`urgent`, `high`, `medium`, `low`, `none`),
  omitted when all open items are `none`.
- `flow.assignees` reports per-assignee workload (`assignee`, `name`, `me?`,
  `unassigned?`, `open`, `active`, `blocked`, `closed`, and median `cycle`
  seconds), sorted by `open` desc then `active` desc then `name` asc (never
  `closed`), counting multi-assignee items under each assignee, appending
  `unassigned` when mixed, and merging raw cycle samples across workspaces.
  CLI text and TUI hide the table when all matched items are unassigned or when
  the applied query narrows to a single assignee.
- `flow.closedByType` and `flow.closedByLabel` (top 6) report closed workload
  mix in the window, sorted by count desc then key asc (omitted when untyped or
  unlabeled). `flow.reopened` (`{count, of}`) reports full-timeline items
  transitioning from `done` back to an open category inside the window out of
  full-timeline closed items, omitted when no full timeline is present.
- `flow.proof` (on projects with criteria-capable sources) reports, for items
  closed in the window on those sources, `observed` checked non-`Human:`
  criteria and definition-of-done entries per bucket by kind (`ran`, `claimed`,
  `missing`) with the window `ran` `share`, and `proved` items per bucket whose
  every such entry is `current` (`current`, `of`, `unknown`, `share`, `status`,
  and `reason` when `partial`). Items with no linked change or underivable
  state count in `unknown` and stay out of `of` and `share`. State is derived
  with the `bl proof` deriver and cached by head commit and item version so
  aggregation starts no Git process.
- `--workspace NAME` computes each project in its own context, sums counts,
  merges distributions (including per-bucket `byBucket` duration samples) from
  the underlying samples, and adds top-level `projects` (`[{id, root?}]`).
- Every panel (`flow`, `reviews`, `activity`, `agents`) reports its own `status`
  (`ok`, `partial`, `stale`, or `unavailable`) and `reason` when not `ok`. A
  failing or cancelled panel never fails the command. An `unavailable` panel
  carries only `status` and `reason`.
- `reviews` reports per-forge pull request counts (opened, merged, closed
  unmerged per bucket, plus `bot` window totals `{opened, merged, closedUnmerged}`),
  first-review and merge time distributions measured from the later of opened
  and last marked ready (each with nearest-rank `p50` per bucket in `byBucket`,
  `null` for empty buckets, omitted when empty or single-bucket), merged pull
  request `size` distribution (`additions + deletions` at p50/p85), review
  rework share (`changesRequested`: `{count, of}` on merged pull requests with
  review-stats rows loaded, omitted when `of` is 0), unreviewed open non-draft
  pull requests (`unreviewed`) alongside `openHealth` (`unreviewed`,
  `approvedWaitingMerge`, `changesRequested`, `failingChecks`, `draft`) derived
  from cached pull requests with zero extra forge requests, per-reviewer
  activity, waiting requests, and distinct PRs reviewed per bucket (`byBucket`,
  sorted by reviewed), and per-author `open`, `opened`, `merged`, median
  `merge` time, median merged `sizeP50`, and PRs opened per bucket (`byBucket`,
  sorted by opened descending, never by lines). Bots remain listed and marked
  `bot` in both tables. On GitHub it runs a demand-gated, incremental,
  single-flight read with a bounded wait, returning `partial` during backfill
  and `stale` with cached rows after a failed refresh. On GitLab it reports
  list-derived numbers and `partial` for reviewers with a reason.
- `activity` reads each repository's default branch with one bounded
  `git log --no-merges --numstat` in the D43 Git environment (bounded to the
  window and 20,000 commits), cached in the disposable XDG cache by repository
  and head commit with per-file entries, incremental (`OLD..NEW`) when the head
  advances, and rebuilt on a non-descendant head. It reports per-bucket
  `commits`, `added`, and `removed` by author time (binary files and paths
  matching `stats.activity.exclude` glob patterns add to neither line count
  without dropping commit counts, applied during aggregation without re-running
  Git), mailmap-resolved `authors` keyed by email, shown by name, with
  `activeDays` (distinct local calendar days), `share` (`commits / total`), and
  per-bucket commit counts (`byBucket`), sorted by commits descending (never by
  lines), with the viewer's `user.email` flagged `me`, `areas` (top 6
  directories at depth ≤ 2, normalizing `--numstat` rename paths, sorted by
  commits descending then path ascending), and `daily` per-day commit counts
  aligned to local calendar dates from `window.since` to `window.until`.
  Truncated reads report `partial`; projects without a Git repository or
  default branch report `unavailable`.
- `agents` reads this host's event log once per request (`*.jsonl` segments,
  caching immutable rotated segments by platform file identity, size, and schema
  in the disposable XDG cache so repeated `26w`/`1y` reads parse only
  `current.jsonl`, starting no Worklease or Git process) for matched items in
  the window: `host`, `closed`, `unknown`, `sessions` (`p50`, `p85`, `single`),
  `handedOver` (`count`, `of`; `claim.transferred` does not count as handed
  over), `independent` (`count`, `of`; matched items closed locally on criteria
  sources whose cached proof state is all-`current` with D49 independent-session
  evidence on every checked non-`Human:` entry, omitted when `of == 0` or while
  proof state is loading with `status: "partial"`), `concurrency` (`peak`,
  `p50`, `p85`, `n`; concurrent active claims sampled at each `claim.acquired`
  with a 2-hour lapsed-claim inactivity cap, merged across workspaces before
  percentiles and omitted when coordination is disabled or `n == 0`),
  `humanWait` (`Dist` of seconds in D47 `waiting`/`human-step` intervals ending
  in the window, merged from raw samples across workspaces and omitted when
  `n == 0`), and `kinds` (`agent`, `closed`, `claimToDone`, `byBucket`, with
  `tui:` grouped as `person`, empty agent as `other`, and pre-window claims
  counted as `unknown`). Without coordination, `agents` is `partial` with claim
  metrics (`handedOver`, `concurrency`, `claimToDone`) omitted; without an event
  log, `agents` is `unavailable`.

Frozen JSON `data` shape (durations in integer seconds; arrays under a panel
align with `window.buckets`; distribution percentiles use the nearest-rank
method and omit `p50`/`p85`/`max` when `n` is 0):

```json
{
  "window": {
    "since": "2026-11-24T00:00:00-07:00",
    "until": "2026-12-22T00:00:00-07:00",
    "bucket": "week",
    "buckets": ["2026-11-30", "2026-12-07", "2026-12-14", "2026-12-21"]
  },
  "flow": {
    "status": "ok",
    "query": "assignee:me",
    "open": {
      "count": 31,
      "byStatus": [{"status": "todo", "name": "To Do", "category": "todo", "count": 14}],
      "age": {"p50": 518400, "p85": 2937600, "max": 9676800, "n": 31, "unknown": 0},
      "readiness": {"ready": 12, "active": 10, "blocked": 3, "humanGated": 2, "waiting": 1, "unknown": 3, "overdue": 2},
      "byPriority": [{"priority": "urgent", "count": 2}, {"priority": "high", "count": 9}]
    },
    "created": [12, 8, 15, 7],
    "closed": [9, 14, 12, 23],
    "canceled": [0, 1, 0, 0],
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
  "reviews": {"status": "unavailable", "reason": "no forge configured"},
  "activity": {
    "status": "ok",
    "repos": [{
      "name": "acme/app",
      "branch": "main",
      "commits": [41, 33, 53, 59],
      "added": [3210, 2087, 4932, 1831],
      "removed": [1104, 640, 2415, 751],
      "authors": [{"name": "bob", "me": true, "commits": 97, "activeDays": 18, "share": 0.5215, "added": 6480, "removed": 2950, "byBucket": [20, 18, 28, 31]}],
      "areas": [{"path": "internal/tui", "commits": 58, "added": 4120, "removed": 1640}]
    }]
  },
  "agents": {
    "status": "ok",
    "host": "studio",
    "closed": 4,
    "sessions": {"p50": 1, "p85": 2, "single": 0.5},
    "handedOver": {"count": 1, "of": 4},
    "independent": {"count": 1, "of": 2},
    "concurrency": {"peak": 2, "p50": 1, "p85": 2, "n": 3},
    "humanWait": {"p50": 7200, "p85": 7200, "n": 1, "unknown": 0},
    "kinds": [
      {"agent": "claude", "closed": 2, "claimToDone": {"p50": 3600, "p85": 7200, "n": 2, "unknown": 0}, "byBucket": [1, 0, 1, 0]},
      {"agent": "person", "closed": 1, "claimToDone": {"p50": 1800, "p85": 1800, "n": 1, "unknown": 0}, "byBucket": [0, 0, 0, 1]}
    ]
  }
}
```

### `bl show ID [--section S]`

Reads only the matched file and computes no readiness. Text output prints the
ID and title, each set field, then each nonempty section.

`--section` is one of `description`, `criteria`, `dod`, `plan`, `notes`,
`summary`, or `comments`. Text output prints only that section; JSON keeps the
metadata and only that section key. A missing section is `""`.

```json
{
  "item":{"source":"tasks","id":"BL-012","title":"Ready","status":"todo","category":"todo","priority":"high","version":"opaque-content-hash"},
  "metadata":{
    "type":"task","rank":"","assignees":null,"labels":null,
    "milestone":"","due":"","parent":"","children":[],
    "blockedBy":[],"blocks":[],"related":[],"duplicateOf":"",
    "refs":null,"files":null,
    "created":"2026-10-21T00:00:00Z","updated":"2026-10-21T00:00:00Z",
    "url":"","fields":{}
  },
  "sections":{"description":"Body.","criteria":"- [ ] Works","dod":"","plan":"","notes":"","summary":"","comments":""}
}
```

- `item` has the `ls` shape. `metadata` always has every key shown.
- References are source-qualified strings; unset ones are `""`. Edge arrays are
  `[]` when unset. `assignees`, `labels`, `refs`, and `files` may be `null`.
- `fields` is the raw frontmatter, including unknown keys.
- Native reads return stored edges only; inverse edges aren't computed.
- Nonempty criteria and DoD also appear as `criteria` and `dod` arrays of
  `{text, checked, evidence?, proof?}`. When `evidence` is nonempty, `proof`
  reports `{kind, commit?, command?, note?, state?, reason?}` parsed from
  `evidence` (omitted when `evidence` is empty; [proof.md](proof.md#evidence)).
  When at least one entry has a commit stamp and the item has a linked change
  from local Git or cached forge pull requests (never triggering remote forge
  network requests), `state` (`current`, `stale`, or `unknown`) and `reason`
  (`no-commit`, `not-in-change`, or the change's unknown/stale reason) are
  derived; items with no linked change omit `state`. The Markdown sections
  include evidence lines.
- With coordination enabled, `data.resource` is the item's claim key, and
  `data.claims` lists the item's past and current claims from Worklease
  history, oldest first: `{claimId, session, agent, acquiredAt, endedAt?,
  endReason?, expiresAt?}`. An open claim has no `endedAt`. If history can't be
  read, `data.claimsError` says why and `show` still succeeds.
- `data.sessions` folds the item's [events](events.md) and claims by session,
  oldest first: `{id, agent?, agentSession?, host?, cwd?, branch?, firstSeen,
  lastSeen, phases?, claim?, handoff?, ended?, contact?}`. `phases` are the
  status categories the session's events saw. `ended` is `done` (the session
  closed the item), `released`, `transferred`, or `lapsed`; open sessions omit it. A
  claim-only session, such as one from another host, has only `claim`. If
  events can't be read, `data.sessionsError` says why and `show` still
  succeeds. Text output adds a Sessions section, one line per session.
- `contact` lists how to reach a session that holds its claim or was seen in
  the last 24 hours, looked up now and never stored (see
  [Contact](#contact)): one `{resolver, status, reason?, channels?}` per
  resolver, where `status` is `ok` or `unavailable` and each channel is
  `{channel, handle, status, detail?}` with a live `status` of `working`,
  `idle`, `waiting`, or `unknown`.

`item.version` is the source's opaque version: a content hash for files, a
composite fingerprint for GitHub. Pass it unchanged to `--if-version`.

### `bl changes ID`

Lists the item's linked worktrees, branches, pull requests, and landed commits,
furthest first ([Changes](changes.md)). Each line reads label (`#45` or the
branch), stage and state, checks, review decision, title, and URL, then why a
change is unknown or stale. JSON returns `data.changes`, each with `id`,
`stage` (`worktree`, `branch`, `pr`, `landed`), `state` (`open`, `draft`,
`merged`, `closed`, `unknown`, `stale`), `link` (how it was found: `branch`,
`title`, `closes`, `provider`, `trailer`, `merge`, `ref`), and optional
`reason`, `checks`, `review`, `mergeState` (the forge's lowercased merge state
from its linked read, such as `clean`, `behind`, or `dirty`; GitHub only),
`branch`, `head`, `title`, `url`, `repo`,
`number`, `additions`, `deletions` (a branch or worktree's from its merge base
with the default branch, counting a worktree's uncommitted files), `worktree`,
`dirty`, `ahead`, `behind`, an open pull request's `checkRuns` (`name`,
`state`, `url`) and `unresolved` review thread count, `commits` (`sha`,
`subject`, `time`),
`events` (`kind`, `time`), `updated`, and `tour` (`ref`, `steps`, `stale`)
when a tour is stored for the change, stale once its head is another commit;
`data.providers` lists `git` and each forge with its `state` and
`reason`; a forge is `partial` while a bounded refresh has older pull requests
left to read on later calls ([changes](changes.md#forge-refresh)). Diff text
stays out of JSON. Pull requests come from the forge's cache, refreshed
incrementally; Git is read from `.git` and never fetched.

`--detail` adds, for an open pull request, `merge` (`state`, the forge's merge
state; `verdict`; and `reasons`, each with `kind`, `text`, and the `check` or
`login` it names, in fix-first order), each check run's exact `status`, `run`,
`startedAt`, and `completedAt`, and `reviewers` (`login`, `state`,
`submittedAt`, `outdated`), and `threads` (`id`, `path`, `line`, `old` when on
the old side, `resolved`, `outdated`, `hunk`, and `comments` with `author`,
`body`, `time`, and `url`) ([Changes](changes.md)). The first five failing
check runs of each open pull request also carry their node `id`,
`workflowRun` (the Actions run), `steps` (`number`, `name`, `status`, `url`),
`annotations` (`path`, `line`, `level`, `title`, `message`, `url`), and either
`log`, the failed job's log excerpt, or `logUnavailable` with why there is
none. Text output prints the
verdict, then one reason per line. Without it, output is unchanged.

### `bl proof ID [-- COMMAND [ARG...]]`

Prints an item's proof of delivery in Markdown: each linked change at its
furthest stage (head, checks, and tour), a compact `ran`/`claimed` summary, and
every acceptance criterion and definition-of-done entry in order with its kind,
derived state, optional `independent` mark, and GFM-safe evidence code spans
([proof.md](proof.md#bl-proof-id----command)). On a source without criteria, it
renders the linked changes and any run without an entry table. Read-only: it
leaves the item version unchanged and writes nothing.

With `-- COMMAND [ARG...]`, `bl` runs `COMMAND` directly without a shell in the
invocation directory under the same recording and stamping rules as
`bl ac -- COMMAND`, adding one unstored item-level row on exit 0. A failing
command prints nothing to stdout and exits 5 (`rejected`) with `command` and
`exitStatus` in `error.details`.

`--json` returns `data.item`, `data.changes` (`id`, `stage`, `state`, `reason?`,
`head?`, `checks?`, `tour?`), `data.entries` (`list`, `index`, `text`,
`checked`, `human`, `evidence?`, `proof?` including `state`, `reason`, and
optional `independent: true` when the local event log shows a non-empty
recording session that never claimed or activated the item while another session
did; session IDs and hostnames are never published), `data.runs` (`command`,
`commit?`, `reason?`), and `data.summary` (`ran`, `claimed`, `current`,
`stale`, `unknown`, `missing`, `unchecked`).

### `bl tour ID [FILE|-]`

With FILE, or `-` to read it from stdin, stores a tour an agent wrote for the
item's linked change whose head is the tour's `ref`, for the TUI Diff tab
([schema](schemas/tour.json)). It refuses, with the reason, a tour over 1 MiB,
an invalid tour, a step citing a criterion the item lacks, or a `ref` that
heads no linked change, listing the linked heads. It also refuses steps whose
file doesn't exist at `ref` (or, for `side: "old"`, before the change, where a
renamed file may use its old path) or whose line or range end is past the
file's end, listing every such step's index, file, lines, and the file's line
count in one refusal. The check reads Git objects only, never a worktree; steps on files
the change doesn't touch are accepted, and a `ref` the checkout doesn't hold
is stored unchecked. A later tour for the same
change replaces it. JSON returns `data.item`, `change`, `ref`, and `steps`.
`bl` never writes a tour itself; `bl instructions tours` explains how to.

Without FILE, prints the tour stored for each linked change: its change, ref,
step count, whether it is stale (the change's head is now another commit), and
its steps. JSON returns `data.tours`, each the stored tour (`item`, `change`,
`stored`, and the CodeTour `tour`) plus `ref` and `stale`; an item without a
stored tour returns an empty list.

`bl tour ID --remove [CHANGE]` deletes the tour stored for the linked change
CHANGE, or without CHANGE for the only linked change with one, refusing when
several have one or CHANGE isn't linked. Nothing to remove succeeds and says
so. JSON returns `data.item`, `change`, and `removed`; the TUI Diff drops the
tour on its next render.

### `bl next [QUERY] [-n N] [--explain] [--claim [--start]] [--wait [--timeout D] [--poll D] [--exit-when-settled]] [--workspace NAME]`

Returns ready items in [ranking order](readiness.md). QUERY narrows the
candidates, but blockers outside the query still count. `-n` defaults to 1;
0 means all. Sort and group directives are rejected. No candidates is success
with `items: []`.

```json
{"items":[{"source":"tasks","id":"BL-012","title":"Ready","status":"todo","category":"todo","priority":"high","version":"opaque-content-hash"}],"summary":{"readyUnclaimed":1,"activeClaims":0,"blockedByInFlight":0,"blockedExternally":0}}
```

Read-only `bl next --json` (and MCP `next`) also include a top-level `summary`
object computed from the [D12 readiness graph](design.md#6-readiness-and-next):
`readyUnclaimed`, `activeClaims`, `blockedByInFlight` (open eligible items
blocked only by in-flight work), and `blockedExternally` (open eligible items
excluded by labels, assignee, sprint, unchecked `Human:` steps, unknown/stale
state, cycles, or external blockers).

`--wait` blocks until a ready unclaimed item is available, `--timeout DURATION`
elapses, or (with `--exit-when-settled`) no ready unclaimed items or active
claims remain. When a ready item already exists it returns immediately with
`waited: false`. While waiting, it watches native directories, watches active
Worklease claims (`worklease watch`), wakes on claim expiry, and polls remote
sources or fallback state every `--poll DURATION` (default `5s`), without a
daemon. `--timeout`, `--poll`, and `--exit-when-settled` require `--wait`;
`--timeout` and `--poll` must be positive durations. With `--wait --json`,
`data` adds `waited` (boolean), `reason` (`ready`, `timeout`, `empty`, or
`all-blocked`), and always includes `summary`. Combined with `--claim [--start]
--session S`, `--wait` atomically claims the item once ready and continues
waiting within the remaining timeout when all candidates are contended.

`--explain` adds `explanations` for **every** item, included or not, in ranking
order (omitted on an empty snapshot):

```json
{"items":[],"summary":{"readyUnclaimed":0,"activeClaims":0,"blockedByInFlight":0,"blockedExternally":1},"explanations":[{"ref":{"source":"tasks","id":"BL-13"},"readiness":"blocked","reasons":[{"code":"blocker","refs":[{"source":"tasks","id":"BL-012"}]}],"priority":"","unblockImpact":0,"included":false}]}
```

Entries may also carry `rank` and `unblocks` (up to two refs); reasons may carry
`refs` or `values`. A ready item left out by QUERY or `-n` gets a `query` or
`limit` reason. Text output prints the items, then one wrapped line per
explanation:

```text
BL-1  todo  high  Debounce detail rendering

BL-1  ready       high · unblocks 2 (BL-2, BL-3)
BL-2  ineligible  unset · unblocks 0 · status: active; blocker: BL-1
BL-3  blocked     unset · unblocks 0 · blocker: BL-1
```

`--workspace NAME` ranks each item by its own project's policy, adds top-level
`projects` (`[{id, root?}]`, omitting `root` when non-local) in `--json`
without altering item fields, and supports `--claim [--start]` and `--wait`
(as does MCP `next` with `workspace`). Claim inspection, acquisition, resume,
and `--start` status transitions route to the winning candidate's owning
project context and Worklease control root without leaking claims or status
policies across projects; pair with a `source:<escaped-project-id>/<source>`
query to claim only one repository's items while waking on sibling project
unblocks. In single-project `bl next` and `bl next --wait`, qualified
cross-project `blocked_by` references (`<escaped-project-id>/<source>:<ID>`)
resolve read-only against local projects configured in user `workspaces`
(attaching sibling native directory watchers for `--wait`), failing closed as
`blocker-unknown` for missing, ambiguous, stale, or untrusted targets.
For `--claim`, see [Coordination](#coordination).

## Write commands

All writes accept `--if-version V`. A stale version exits 4 (`conflict`) and
changes nothing. Without the flag, a write is still checked against the version
it read, under the source's write lock for local files. Native writes are atomic
and preserve unchanged lines, unknown fields, comments, and quoting. GitHub and
Linear and [Jira Cloud](jira.md) check a fresh version before one mutation, but have no compare-and-swap,
so a concurrent edit can still race ([GitHub](github.md#writes-and-claims)).

`new` and `edit` return the item as `data`. Other writes return one outcome per
ID, in input order:

```json
{"outcomes":[{"id":"12","item":{"source":"tasks","id":"BL-012","title":"Ready","status":"todo","category":"todo","priority":"high","version":"new-hash"}},{"id":"999","error":{"reason":"not-found","message":"item not found: 999","details":{}}}]}
```

Every ID is attempted. Each item is atomic; the batch is not. If any ID fails,
the envelope is `ok: false` with the first failure's error and exit code, and
keeps `data.outcomes`. `--if-version` with several IDs exits 2 before writing.
Text output prints each written item, then `ID: message` for each failure.

### `bl new TITLE [TOKENS] [--status S] [--body TEXT|-] [--ac TEXT]... [--ref URL]... [--source SOURCE] [--sprint S] [--due DATE] [--force]`

Alias: `bl create`.

```sh
bl new 'Fix login redirect !h @me #bug ^BL-1 <BL-2 ~m-1 :bug' --ac 'Redirect keeps the path'
echo 'Long description' | bl new 'Write docs' --body -
bl new 'Fix flaky login test' --ref https://github.com/acme/app/pull/45
```

- [Quick-add tokens](query.md#shared-quick-add-parser) set fields. `@me` uses
  your identity in the target source: its account `user` for a provider,
  else `me.default`.
- `^` and `<` references accept ID shorthand and store the target's real ID
  (`<1` stores `BL-1`, or `BL-001` if that file exists). An unqualified ID
  missing from `--source` but found in exactly one other native source is
  stored qualified (`<API-1` stores `api:API-1`). A missing target is stored as
  written; `bl check` reports it, and `bl new` warns about a blocker that
  matches no item or several.
- Each `--ac` adds one criterion; commas stay in the text.
- Each `--ref` adds one entry to `refs`, written in the same create. A pull
  request URL adopts its `github-pulls` item, which then disappears
  ([GitHub](github.md#adopting)). GitHub and Linear creates can't store refs
  and exit 5 with `rejected` naming `refs`.
- `--status` takes a status key. `--status draft` creates an item that is never
  ready. An unknown key exits 5 and lists the allowed keys. The default is the
  first todo-category status, else the first status.
- `defaults.type` and `defaults.dod` from config apply to native and Backlog.md
  sources; Linear has no type or DoD, so its creates omit them.
- The source is the first of: `--source` or a `+ID` token (both given and
  different exits 2), `defaults.source`, or the only source that can create.
  Otherwise, or for an unknown source or one that can't create, `bl new` exits
  2 and lists the sources that can.
- `--sprint` takes `current`, `next`, `none`, a sprint name, or a key, resolved
  like `bl set sprint=`. Only Linear sources create with a sprint.
- `--due` sets the due date using `YYYY-MM-DD`, `today`, `tomorrow`, a weekday
  name (`mon`..`sun`, `monday`..`sunday`, resolved to the next occurrence),
  `+Nd`, `+Nw`, or `none` / empty to leave unset. Values normalize to canonical
  `YYYY-MM-DD`; invalid dates exit 5 with `rejected`.
- `--if-version` on create always conflicts.
- A title that matches an open item in the target source, ignoring case and
  surrounding or repeated whitespace, exits 5 with `rejected`, naming the
  matches in the message and `error.details.matches`. Closed and archived
  items and other sources never match. `--force` creates anyway. The check
  reads cached titles and makes no provider request, so a stale cache can miss
  a match: an edit outside `bl` until the next read refreshes it, or a remote
  item created since the last sync.
- A create that leaves an item behind but fails a later step, such as a Linear
  blocker relation, exits 6 with `unknown-outcome` and names the item in the
  message and `error.details.created`. Check it before creating again.

### `bl set ID... FIELD=V FIELD+=V FIELD-=V [--yes]`

```sh
bl set 12 status=in-progress priority=high label+=bug blocked_by+=BL-7
bl set 12 13 milestone=
```

IDs come first. All assignments to one item succeed or fail together. Jira
accepts one field per request; `status` must be a discovered destination name.
Jira single-assignee replacement (including clearing) requires `--yes` (MCP
`update.confirm: true`), and accepts zero or one accountId. See [Jira setup](jira.md).
`sprint` takes `current`, `next`, `none`, a sprint name, or a key, resolved
against the source's catalog; only Linear and Jira sources accept it, and a
sprint changed since the read fails with `conflict`. `due` accepts `YYYY-MM-DD`,
`today`, `tomorrow`, a weekday name (`mon`..`sun`, `monday`..`sunday`), `+Nd`,
`+Nw`, or empty / `none` to clear, normalizing to canonical `YYYY-MM-DD` and
exiting 5 with `rejected` on invalid values without mutating the item.

| | |
| --- | --- |
| Fields | `title status type priority assignees labels milestone sprint parent blocked_by related duplicate_of rank due refs files` (`label`, `assignee` are aliases) |
| `=` | Set. Lists take comma-separated values. An empty value clears. |
| `+=`, `-=` | Add or remove comma-separated list entries; idempotent |
| References | `parent`, `blocked_by`, `related`, `duplicate_of` expand ID shorthand like `new` |

Unknown fields, statuses, and priorities exit 5 and list allowed values. A
reference that isn't an item ID exits 5 naming the field and value. Types,
labels, and milestones are free text.

### `bl start ID` and `bl done ID`

Set the status to `workflow.start` or `workflow.done` if the item's source
accepts it, else to the source's only active or done status, else to its
default (GitHub: `closed`). Anything else is refused naming the source
([details](format.md#frontmatter-keys)). One ID each.

Under [`tours.mode`](changes.md#tours) `suggest`, a done outcome carries
`tourRequest` (text mode: one line on stderr) naming each matching change
without a tour for its head and the command that stores one. Under `require`,
done is refused instead until each has one.

Under [`evidence.mode`](proof.md#gate) `suggest`, a done outcome carries
`evidenceRequest` (text mode: one line on stderr) naming each checked
non-`Human:` criterion or definition-of-done entry whose evidence is missing or
not `current`. Under `require`, any move into a done-category status (`bl done`
or `bl set ID status=done`) is refused with `rejected` naming those entries,
writing nothing and releasing no claim. `Human:` entries, items already done,
and sources without criteria are exempt; an item with no linked change needs
only non-empty evidence on each checked entry.

### `bl note ID TEXT|-` and `bl comment ID TEXT|- [--author A]`

Append a paragraph to Notes, or a timestamped comment. `-` reads stdin. The
author defaults to `me.default`; without it, pass `--author`. GitHub, Linear,
and Jira attribute a comment to the source account's `user` instead, so neither
is needed, and any other `--author` is `rejected`. Comments can't be edited
through the CLI.

### `bl handoff ID TEXT|- --session S [--if-version V]`

Records what this session did, tried, and left for the next person or agent as
a `session.handoff` [event](events.md) with the session's identity. It needs a
session (exit 2, `session-required`) but no claim, so PR and review sessions
can record one. Text is trimmed; over 4 KiB is `invalid-value` (exit 5), never
truncated. `bl show` lists each session's newest handoff under its Sessions
line, with terminal controls stripped.

By default nothing is written to the item, and `--if-version` is ignored. With
`history.handoff: comment` in any config layer, the handoff is also a comment,
as `bl comment` writes, checked against `--if-version` or the version read:

```text
Handoff from claude on 2026-10-29

TEXT
```

The comment names only the agent kind and date, never the host, checkout,
branch, or session IDs. A refused comment records nothing. An
`unknown-outcome` comment still records the handoff, and the error's `data`
names the event. A source that can't comment records locally.

```json
{"id":"12","event":"01M64Z3BHTVDFPPBF7YNE5VHV5","comment":"posted","item":{"source":"tasks","id":"BL-012","title":"Ready","status":"todo","category":"todo","priority":"high","version":"new-hash"}}
```

`comment` is `posted` or `unsupported` under `history.handoff: comment`, and
absent otherwise.

A skill or hook that works an item without claiming it, such as PR follow-up
or review, can record a handoff for the item its PR's head branch names
(`bl-12-fix-login` is `BL-12`). Run it in a checkout of the PR's repository. It
does nothing outside a `bl` project:

```sh
top=$(git rev-parse --show-toplevel 2>/dev/null) || exit 0
branch=$(gh pr view 41 --json headRefName --jq .headRefName)
id=$(printf '%s\n' "$branch" | sed -nE 's/^([A-Za-z]+-[0-9]+).*/\1/p' | tr '[:lower:]' '[:upper:]')
if [ -f "$top/backlog.yaml" ] && [ -n "$id" ]; then
  printf '%s\n' "Reviewed PR 41; asked for a retry test. Next: rerun task ci after the fix." |
    bl handoff "$id" - --session "${CLAUDE_CODE_SESSION_ID:?}"
fi
```

Read the PR's head branch, not the current one: a review may run from another
branch, and a worktree at the PR head may be detached. A branch that names no
item exits 3 and records nothing. Pass your harness's own session ID, as for a
claimed loop.

### `bl ac ID ...`

```sh
bl ac 12 check 1 3
bl ac 12 uncheck 2
bl ac 12 check 1 2 -- go test ./internal/tui -run TestHeldKey
bl ac 12 check 1 --evidence 'p95 9.8 ms' --if-version VERSION -- go test ./internal/tui -run TestHeldKey
bl ac 12 check 1 --evidence 'tour step 4' --if-version VERSION
bl ac 12 add 'Handles empty input'
bl ac 12 set 2 'Handles empty and blank input'
bl ac 12 rm 2
bl ac 12 check 1 --dod -- task ci
```

Indices start at 1. `-- COMMAND [ARG...]` runs `COMMAND` directly without a
shell in the invocation directory (`-C`), with `bl`'s environment minus
`OSC7577_TOKEN`, no stdin, and both stdout and stderr routed to `bl`'s stderr
so `--json` stays clean. Item resolution, criteria capability, index bounds,
`--if-version`, and command limits (at most 1 KiB once POSIX-shell-quoted and
no control characters) are validated before starting `COMMAND`. On exit 0, every
named index is checked atomically with `ran COMMIT: COMMAND` (plus `# NOTE`
when `--evidence NOTE` is given); any nonzero exit or start failure writes
nothing and exits 5 (`rejected`) with `command` and `exitStatus` in
`error.details`.

Without `-- COMMAND`, `--evidence TEXT` takes one index and one line, writing
`claimed COMMIT: TEXT` on a clean checkout and plain `TEXT` otherwise. Evidence
carries a commit only when the invocation directory is a Git checkout with a
valid `HEAD`, no repository-configured filter driver, no modified, staged, or
untracked paths outside the project's native and Backlog.md item directories,
and (for `-- COMMAND`) an unchanged `HEAD` across the run. Otherwise evidence
is written without a commit; JSON `outcomes[0].stamp` reports `{commit}` or
`{reason, paths?}` (`dirty`, `no-repository`, `unborn-head`, `unverifiable`, or
`head-moved`), and text output warns on stderr.

Checking without `--evidence` or `-- COMMAND` keeps existing evidence;
unchecking removes it. `set N TEXT` rewords one entry in place, keeping its
check state, position, and evidence. Criteria renumber when one is removed, and
evidence moves with its criterion. Always pass `--if-version` when the indices
came from an earlier read. `--dod` applies the same operations to
definition-of-done items, which are numbered separately from criteria. Any
unchecked criterion or definition-of-done entry whose trimmed text starts with
`Human:` (case-insensitive) marks a human step (design.md D47): the item stays
`waiting` with reason `human-step` until every such entry is checked, and
checking the last one emits an `item.readiness` event and wakes `bl next --wait`.

### `bl edit ID [--section S [--text TEXT|-]]`

Opens the native file, or one section, in `$EDITOR` (default `vi`, run through
the shell so arguments work; on Windows, default `notepad`, split into arguments
without a shell). Sections: `description`, `criteria`, `dod`,
`plan`, `notes`, `summary`. Editor output goes to stderr, so JSON on stdout stays
clean.

`--text` replaces the section without opening an editor; `-` reads stdin. It
requires `--section` and fails like any other write.

```sh
bl edit 12 --section plan --text - --if-version VERSION < plan.md
```

| Outcome | Exit | Result |
| --- | --- | --- |
| Saved with changes | 0 | New version |
| No changes | 0 | Nothing written |
| Someone else saved first | 4 | Their file kept |
| Invalid frontmatter or values | 5 | Original kept |

On failure, your buffer is kept; the message and `error.details.editedPath` name it.

### `bl move ID... (--before X | --after X)`

Place the items, in argument order, together just before or after X in the
source's `sort:rank` order, writing only `rank` (D45). Placing beside an
unranked item first ranks the unranked items shown before it, after the
source's greatest key, so nothing else changes position; those writes are
listed with the moved items. An item already in place writes nothing.
`--if-version` takes exactly one ID. Native sources only; a target in another
source refuses `rejected`, as does a gap with no key between its neighbors
(change one of them). Items are written one at a time; after a failure, the
output lists those already written.

```sh
bl move 12 --before 7
bl move 12 13 --after 7
```

### `bl archive ID...` and `bl unarchive ID...`

Move native items into or out of `archive/` without changing their bytes or
version. An occupied target is a conflict. Archived items stay readable by ID
but leave lists and `next`. Linear sources with `allowWrites` archive and
unarchive the issue in Linear ([linear.md](linear.md#writes-and-claims)).

## Coordination

Enable with `coordination: {worklease: {}}` (Worklease 1.10.1 or later, or
1.13.0 on Windows).

```sh
bl next --claim --start --session loop-a --json
bl heartbeat --session loop-a --json
bl done BL-012 --session loop-a --if-version VERSION --json
```

The session comes from `--session`, then `BL_SESSION`, then
`WORKLEASE_SESSION_ID`; without one, the TUI uses a session per item, `tui:` plus a hash of its claim, so a person can hold several claims. `WORKLEASE_RUN_ID` requests run verification. MCP
instead takes `session` and `run` on each call. Use one stable session per loop,
distinct from every other loop.

Events record the agent running the session. `BL_AGENT=KIND` names it;
otherwise the first `agents:` entry, in key order, whose `session` variable is
set wins, and that variable's value is the agent's own session ID. Built-ins
detect `claude` (`CLAUDE_CODE_SESSION_ID`), `codex` (`CODEX_THREAD_ID`), and
`pi` (`PI_SESSION_ID`). Add kinds in user config; `backlog.yaml` and
`backlog.local.yaml` can't set `agents:`, and `bl doctor` warns if they try.
`resume` and `fork` reopen a recorded session ([`bl resume`](#bl-resume-id-session---fork--resume)).

```yaml
agents:
  mine:
    session: MINE_SESSION_ID
    resume: [mine, --resume, "{agentSession}"]
```

### Contact

`bl show` looks up live ways to reach each held or recent session from its
recorded agent, agent session, and host. `bl` never sends a message; use the
channel's own tool.

| Resolver | Source | Handle |
| --- | --- | --- |
| `herdr` | `herdr agent list`, matching the pane's agent session | pane ID, for `herdr agent prompt` |
| `claude-peer` | Claude Code's `sessions/*.json` under `CLAUDE_CONFIG_DIR` or `~/.claude`, for `claude` sessions | peer name, for `SendMessage` |

Built-ins report `unavailable: other host` for a session recorded on another
host. All resolvers share a 100 ms budget, and a slow one reports
`unavailable: timeout` without hiding the others. Text output adds a
`contact:` line under the session.

User config can add resolvers, replace a built-in by name, or disable one with
`false`; `backlog.yaml` and `backlog.local.yaml` can't set `contact:`. A
resolver is an argv run without a shell in the hook environment (PATH, HOME,
the XDG directories, and USERPROFILE on Windows), with `{agent}`, `{agentSession}`, `{session}`,
`{host}`, and `{cwd}` checked like hook placeholders. It prints a JSON array of
channels on stdout:

```yaml
contact:
  hcom: [hcom-resolve, "{agentSession}"]   # prints [{"channel":"hcom","handle":"…","status":"idle"}]
  claude-peer: false
```

Every Worklease call runs from the control root, even from a linked worktree.
`WORKLEASE_HOME` and `WORKLEASE_PROFILE` pass through; inherited
`WORKLEASE_SESSION_ID`, `WORKLEASE_HANDLE`, and `WORKLEASE_RUN_ID` don't.

### Remote authority

To coordinate across hosts, run one `worklease serve` and enroll each host
(see Worklease's remote claim authority guide). Enrollment makes the remote
profile the user default; select another with `worklease profile bind NAME` in
the repository or `WORKLEASE_PROFILE=NAME`. `bl` commands don't change:

```sh
worklease enroll --invite-file PATH
worklease profile show            # remote profile and its selection source
bl next --claim --start --session loop-a --json
```

Every clone must share the project ID, which defaults to the `origin` remote.
Without one, the ID is host-local and other hosts would derive different keys,
so `bl` refuses to acquire through a remote profile (exit 6, `unavailable`)
before writing, and `bl doctor` fails its `worklease` check. Heartbeat and
release still work. Set `project.id` in `backlog.yaml` or add `origin`.

### Claimed selection

`bl next --claim [--start]` returns at most one item:

1. Inside a verified run, it returns that run's item without acquiring, or
   `claim-held` once the item is closed. The supervisor renews and releases.
2. If the session holds an open item, it returns it with `resumed: true`,
   even if the item no longer matches.
3. If the session has a pending acquire, it replays the exact request. A
   still-uncertain replay stops with `unknown-outcome`.
4. Otherwise it walks one ranked snapshot without waiting. Contention skips to
   the next item; an uncertain acquire stops with `unknown-outcome`.

If the session's last claim expired, `bl` archives its handle with
`worklease handle archive` and continues as if the session held nothing, so the
same session can claim again. A pending or recovery handle, or an inactive claim
that hasn't expired, still refuses as unresolved.

A held closed item (`claim-held`), a missing item, or unresolved state stops
selection. Don't switch sessions to get past it. `--claim` without a session
exits 2 (`session-required`). `--start` needs `--claim`; a failed start keeps
the claim. JSON lists every attempt with separate claim and status outcomes.

### `bl claim`, `bl transfer`, `bl heartbeat`, `bl release`

```sh
bl claim 12 --session loop-a --json
bl transfer 12 --to-session loop-b --to-agent pi --session loop-a --json
bl heartbeat --session loop-a --json
bl heartbeat --session loop-a --session loop-b --json
bl heartbeat --session loop-a -- task ci
bl release 12 --session loop-a --json
```

| Result | Exit | Reason |
| --- | --- | --- |
| Claimed by someone else | 7 | `contention` (names the holder) |
| Session or transfer destination holds another item | 4 | `claim-held` |
| No session | 2 | `session-required` |
| Run doesn't verify | 4 | `run-mismatch` |
| Verified run owns the claim | 0 | outcome `run-managed`; nothing changes (`transfer` refuses with exit 5 `rejected`) |
| Release of a claim you don't hold | 0 | outcome `not-held` |
| Transfer of an unheld, expired, or unverifiable claim | 6 | `unavailable` (item is not mutated) |

`claim` never waits. `transfer` atomically hands a verified held claim from
`--session` to `--to-session` (defaulting `--to-agent` to the current claim's
agent), placing the successor's contextual handle under the control root so the
destination session can `heartbeat`, update, and `done` the item from any linked
worktree or MCP. `heartbeat` reports `expiresAt`. Repeating `--session`
renews each named session in input order and returns per-session
`data.outcomes` (attempting every session; `ok` is `false` if any fails while
retaining all outcomes). Combining multiple `--session` flags with
`-- COMMAND` fails with a usage error (exit 2). With a single session and
`-- COMMAND`, `heartbeat` renews, runs the command with bl's streams, renews
again at half the remaining lease until the command exits, and exits with the
command's status. A failed renewal warns on stderr and retries sooner, never
stopping the command; after the lease lapses it stops renewing. If the first
renewal fails, the command doesn't run. Text output looks like
`BL-12 acquired until 2030-01-01 00:00:00`.

```json
{"schemaVersion":1,"ok":false,"command":"claim","data":{"outcome":"contended","reason":"contention","message":"resource claimed (holder agent@host)","claim":{"claimId":"holder","resources":["RESOURCE"],"session":"other","agent":"agent@host","expiresAt":"2030-01-01T00:00:00Z"}},"error":{"reason":"contention","message":"resource claimed (holder agent@host)","details":{}}}
{"schemaVersion":1,"ok":true,"command":"transfer","data":{"outcome":"transferred","resource":"RESOURCE","claim":{"claimId":"next","resources":["RESOURCE"],"session":"loop-b","agent":"pi","item":"project BL-12","expiresAt":"2030-01-01T00:00:00Z"},"expiresAt":"2030-01-01T00:00:00Z"}}
{"schemaVersion":1,"ok":true,"command":"release","data":{"outcome":"released","resource":"RESOURCE","claim":{"claimId":"claim","resources":["RESOURCE"],"session":"loop-a","agent":"agent@host","expiresAt":"2030-01-01T00:00:00Z"}}}
{"schemaVersion":1,"ok":true,"command":"heartbeat","data":{"outcome":"renewed","expiresAt":"2030-01-01T00:00:00Z"}}
{"schemaVersion":1,"ok":true,"command":"heartbeat","data":{"outcomes":[{"session":"loop-a","outcome":"renewed","expiresAt":"2030-01-01T00:00:00Z"},{"session":"loop-b","outcome":"renewed","expiresAt":"2030-01-01T00:00:00Z"}]}}
```

### Status changes

The same rules apply to `start`, `done`, `set status=`, the TUI, editor restores,
and MCP `update`:

| Transition | Order | On failure |
| --- | --- | --- |
| Into an active status | Claim, then write | Contention writes nothing. A failed write keeps the claim. |
| Into done or canceled | Write, then release your claim | A failed release leaves the status written. |

Activating several items at once is refused. Unresolved claim state refuses the
write. JSON outcomes add
`transition: {status: "not-written"|"failed"|"written", claim: {...}}`, even on
error. Check both before retrying.

### Resource keys

`bl show --json` reports `data.resource`. Native and Backlog.md keys use the
project ID and item ID, never a worktree path. GitHub and Linear keys match
Worklease's own policies. Regenerate the pinned test vectors with
`mise exec -- python3 scripts/worklease-key-vectors`.

### Provider evidence and recovery

`bl` requires Worklease's schema-v2 JSON, which exposes exact resource
identities, and guarded release (`release --if-claim-id ID`), which binds a
release to the verified claim. Worklease 1.10.1 is the minimum; 1.9.3 is only
the key-policy baseline. Windows needs 1.13.0, the first Windows release: with
an older Worklease there, claim commands and active transitions refuse
`unavailable` naming that version.

Anything `bl` can't verify fails closed:

- A redacted acquire is `uncertain` (exit 6) and keeps the claim.
- Unusable session inspection is unresolved and refuses selection.
- An unusable bulk claim list makes readiness unknown.

Pending acquires are replayed by Worklease from its retained request; `bl` never
rebuilds credentials, TTL, agent, key, or deadlines. Worklease doesn't expose
local pending options, so local recovery may need the original Worklease command.
Corrupt, foreign, stale, or unverifiable state never permits a fresh acquire.
Inspect and recover the same session instead.

## Automation

### `bl action NAME ID [--yes|-y] [--dry-run]`

Runs a trusted configured action on one matching item. `confirm: true` actions
need an interactive yes or `--yes`; otherwise they refuse without running. JSON
`data` has `event` (the `action.finished` event), optional `message`, and
`detached: true` for background actions. See [Automation](automation.md).

`--dry-run` resolves `when` and expands placeholders through the same path as a
run, then prints the argv, cwd, and environment variable names. It runs nothing,
appends no event, and needs no `--yes`. JSON `data` has `name`, `ref`, `argv`,
`cwd`, and `env`. A disabled action fails as a real run would (exit 5) with the
reason, such as the placeholder that could not expand.

```text
argv: wt switch --create bl-12-debounce-detail-rendering
cwd:  /home/me/project
env:  BL_BRANCH BL_EVENT_ID BL_EVENT_ORIGIN BL_HOOK_DEPTH BL_ITEM_ID BL_ITEM_REF BL_PROJECT_ID BL_RESULT BL_ROOT BL_SOURCE HOME PATH
```

### `bl resume ID [SESSION] [--fork|--resume]`

Reopens an agent session that worked the item, with its agent's `resume` or
`fork` command from user config, in the session's recorded checkout. SESSION is
a session ID or the agent's own session ID; without it, the only resumable
session is used, and several fail with `usage` listing the candidates. A closed
item forks when `fork` is configured; `--fork` and `--resume` choose. The agent
gets the terminal, so `--json` writes its output to stderr. JSON `data` has
`event` (the `action.finished` event) and `detached`.

Refusals exit 4 and list the candidates in `error.details.candidates`:

| Reason | Meaning |
| --- | --- |
| `other-host` | The session ran on another host |
| `checkout-removed` | The recorded checkout no longer exists |
| `live` | A session on the same agent conversation still holds its claim, or a [contact](#contact) channel reports its agent running at any age; the message lists the channels |
| `no-agent-config` | The agent has no `resume` or `fork` command |

A command that fails exits 5 with its exit status and, under `--json`, its
stderr tail. See [Automation](automation.md#agent-sessions).

### `bl history ID [--limit N] [--cursor C]`

Prints the item's history, oldest first: its events, claims (from Worklease,
including other hosts), sessions folded from both, comments, and the commits
that touched its file (native and Backlog.md sources, following renames), and
provider activity (GitHub timeline, Linear history, Jira changelog), and its
linked changes. Each line
reads time, source label (`item`, `claim`, `agent`, `handoff`, `comment`,
`change`, `review`, `git`, `action`, `hook`, or the provider, such as
`github`), and summary. A change's row spans it and its events, landed
commits, and, for a pull request, its reviews, conversation comments, and
review threads (`review`, with the author as `actor` and the body as
`detail`) follow it, indented. Reviews are read for at most the 10 most
recently updated pull requests, through the forge's minute cache; a failed
read or the cap makes `changes` `partial`. An
edit's summary names each changed field, such as `labels +windows -human` or
`criteria 2/5 → 3/5`, and its `detail` holds what the summary abbreviates:
per field, lines marked `+ ` or `- ` (`…` for skipped unchanged lines) and
criteria marked `[x] ` or `[ ] `. A session's entries follow it, indented, and
its row names live contact channels, looked up when read. A provider that can't answer is a dim
line, never a failure. JSON returns `data.entries`, each with `id`, `time`,
`kind`, `summary`, `provider`, and optional `actor`, `session`, `group` (the
`id` of the entry it nests under), `span` (`start`, `end`, `state`, on group
heads), `detail`, and `resumable` (on a session row `bl resume` can reopen);
`data.providers` lists each provider's `state` (`ok`,
`partial`, or `unavailable`) and `reason`. `--limit` pages; pass `data.cursor`
back as `--cursor` while `data.more` is true. An unknown cursor is `not-found`.
A cursor is `conflict` when entries before it changed, such as one added to an
earlier session; page again from the start.
Commits come from `git log --follow` with external diff, textconv, and
fsmonitor off, in the minimal hook environment, cached by item version and HEAD
(at most the newest 1,000, reported as `partial`).

### `bl events [--follow|-f] [--since CURSOR|DURATION|TIME] [QUERY]`

Reads the project event log. JSON returns `data.events`; `--follow` prints one
envelope per line with `data.event`. `--since` accepts an exclusive event ID
cursor (an unknown ID is `not-found`), a positive relative duration (`s`, `m`,
`h`, `d`, `w`, such as `30m`, `12h`, `7d`, `2w`), an RFC3339 timestamp, or a
`YYYY-MM-DD` local calendar date (inclusive: events with `time >= cutoff`).
Malformed or non-positive durations, timestamps, or dates fail with `usage`.
Non-JSON `--follow` runs on a terminal with `OSC7577_TOKEN` report their
relaunch command via OSC 7577, clear it on user interrupt (`SIGINT`), and keep
the record on `SIGTERM` or `SIGHUP`.
See [Events](events.md).

### `bl hooks rerun EVENT_ID NAME [--dry-run]`

Re-runs one trusted `after` hook `NAME` against the stored triggering event
`EVENT_ID` and appends a new `hook.finished` event with `cause` = `EVENT_ID`
and the original run's depth, triggering hooks chained on it. Refuses (exit 5)
untrusted hooks, `before` hooks, hooks whose `on` or `if` no longer matches the
stored event, runs past the depth cap of 3, and hooks whose newest
`hook.finished` for `EVENT_ID` is `ok`. `--dry-run` prints the expanded argv,
`cwd`, environment names, and hooks that would chain on its outcome without
running anything. Under `--json`, `--dry-run` returns `{eventId, name, ref,
argv, cwd, env, depth, chained}` and a run returns `{event, message}`. See
[Automation](automation.md#hooks).

## Project commands

### `bl init [--prefix P] [--path DIR]`

Creates `backlog.yaml` and the item directory (default prefix `BL`, path
`backlog`, relative to the control root). The config declares `draft`, `todo`,
`in-progress`, and `done` with a matching workflow. `project.id` is written only
when it comes from a shared `origin` remote. Run inside Git. An existing config
is never overwritten (exit 5, nothing created).

### `bl import backlog-md [PATH] [--to DIR | --in-place] [--dry-run]`

Imports Backlog.md files into a native project. PATH defaults to the current
directory and may be a repository root or backlog directory. `--to` defaults to
`backlog-import`. The destination must be empty or absent, even for a dry run
(exit 5 otherwise), and the source is unchanged. `--in-place` instead writes
into the source project and removes the committed Backlog.md files.
`--dry-run` prints the report without writing. See [Import](import.md).

### `bl config [show]`

Loads settings without running anything or contacting sources. JSON `data` holds
the effective non-secret settings plus `directory`, `paths`, `discovery`,
`hostLocal`, `provenance`, and `privileged`:

```json
{"ui":{"highContrast":false},"provenance":{"ui.highContrast":{"layer":"project","file":"/repo/backlog.yaml","line":4}},"privileged":[{"key":"hooks[0]","trusted":false,"origin":{"layer":"project","file":"/repo/backlog.yaml","line":8}}]}
```

`changes.forges` lists the [forges](changes.md#configuration) it resolved,
explicit or from `origin`, each with `type`, `host`, `repo`, `account`,
`implicit`, and `error` when it can't be read. With none, `changes.reason` and
`fix` say why in `bl doctor`'s words. Text output prints a `Forge:` line for
each, or `Forges: none:` with the reason and fix.

Provenance layers are `built-in`, `discovery`, `user`, `project`, `local`,
`user-project`, `environment`, and `flag`. Implicit defaults (such as
`milestones[0].archived: false`) are `built-in`. `privileged` lists hooks,
actions, and program or network sources with their trust state. Credentials are
never printed. `backlog.yaml` is overlaid by `backlog.local.yaml`, then user
`projects.<id>` overrides. Both repository files use the project schema and
control-root routing; `root: checkout` selects the invoking checkout. Each local
value reports layer `local`, its file, and line. Either file marks a project.
Legacy `.config/backlog.yaml` is rejected with
`git mv .config/backlog.yaml backlog.yaml`.

### `bl trust [--show]`

`--show` prints the control root, digest, declarations, and trust markers
without granting anything. `bl trust` records consent under
`~/.local/state/backlog/trust/` (`$XDG_STATE_HOME`). JSON `data` has `root`,
`digest`, `granted`, `entries`, and any `hooks`, `actions`, and `sources`.

Consent covers the control-root path, project ID, and every field of the
project's effective shared and local privileged declarations (argv, cwd, conditions, subscriptions,
timeouts). Key order, comments, and other settings don't affect it. User config
is always trusted. Trusting runs nothing.

Untrusted programs and network sources stay inert everywhere. The TUI shows a
banner and still browses native sources.

### `bl doctor [--online]`

```text
pass  config        Configuration is valid
pass  trust         All effective privileged declarations are trusted
pass  hooks         Trusted hooks and actions resolve
warn  control-root  Default branch is unknown (control checkout: master)
                    Fix: Set the local origin/HEAD symbolic ref to the repository's default branch
skip  local-config  No backlog.local.yaml
pass  cache         Configured native caches are healthy or not yet created
pass  worklease     Worklease 1.10.1 (schema v2)
warn  claims        Active without a live claim: BL-7
                    Fix: Resume each with bl claim ID, or move it to todo, done, or canceled
pass  sources       Sources are configured; no network checks requested
pass  accounts      Provider source accounts are ready; reads verify them
pass  forges        github acme/app on github.com, account personal, implicit: ok; 120 pull requests kept, refreshed 2026-11-17T21:55:51Z
```

Eleven checks: `config`, `trust`, `hooks`, `control-root`, `local-config`, `cache`, `worklease`, `claims`, `sources`, `accounts`, `forges`.
Each has a `status` (`pass`, `warn`, `fail`, `skip`), `message`, and `fix`. JSON
`data.checks` lists all of them. Any failure exits 5 (`rejected`); warnings
alone exit 0. Invalid config fails `config` and skips the checks that need it.

- `hooks` fails when a trusted hook or action has a `run[0]` that is not on
  `PATH` (or an absolute path that is not executable), an unknown placeholder,
  `{result.KEY}` outside a hook on `hook.finished` or `action.finished`,
  `{resource}` without coordination, an empty `run`, an invalid `timeout` or
  `when`, or an unknown `on` event type. Each finding names the hook or action.
  Checks that load already enforces, such as `phase` and `if`, are not
  repeated. Untrusted declarations are reported as inert (warn) and are not
  inspected. Item-dependent expansion is left to `bl action --dry-run`.
- `control-root` compares the branch with local `origin/HEAD`, then
  `init.defaultBranch`, then `main`/`master`. It never fetches.
- `local-config` warns when `backlog.local.yaml` is tracked or not ignored.
  Keep it untracked and ignore `/backlog.local.yaml`; `bl` never writes it or
  edits `.gitignore`, and auto-commit cannot include it.
- `cache` reads existing caches without repairing them.
- `worklease` needs `version --json` to report schema v2 and version 1.10.1 or
  later (1.13.0 on Windows). A missing binary warns, or fails when coordination
  is configured.
- `claims` warns about native and Backlog.md items in an active status whose
  claim is missing or expired, such as work an agent abandoned. `bl` never
  reclaims them: a person resumes, resets, or closes each one. It skips
  without coordination or when the claim list is unavailable.
- `sources` checks native and Backlog.md directories and prefixes. Remote
  sources are checked on read, not here; credential helpers never run.
- `accounts` fails when a GitHub, Linear, or Jira source's account is missing
  from user config or can't authenticate, by the same offline rules as
  [`bl auth status`](#bl-auth-status-provider-account-and-bl-auth-loginlogout-provider-account).
  It skips untrusted sources, which are inert.
- `forges` reports each [linked changes forge](changes.md#configuration):
  its type, host, repository, account, and whether it is explicit
  (`changes.forges`) or implicit (`origin`). It reads one uncached page of
  pull requests with their checks and closing references, through the
  account's credentials, and reports `ok`, `warn` naming checks or closing
  references the token can't read, or `fail` when it can't read pull
  requests. It also shows the cache's sync state: pull requests kept, the last
  refresh, and whether older ones are still being read. A GitHub or GitLab
  `origin` with no forge warns why: no account for its host (`github.com` or
  `gitlab.com`; another host is known only by its accounts), with a user
  config snippet and `bl auth login`, or several, naming them and a
  `changes.forges` entry that picks one. An explicit forge that can't be
  built, such as an untrusted one or one with an unknown account, fails. Any
  other origin, or none, skips. JSON `data.forges` lists each forge's `type`,
  `host`, `repo`, `account`, `explicit`, `status`, `unreadable`, `error`, and
  `sync` (`kept`, `refreshed`, `reading`).
- `--online` allows network probes of sources after trust. None are defined
  yet.

### `bl check [--fix]`

Validates every active and archived native item. Findings have `code`,
`severity`, `path`, `line`, and `message` (JSON `data.findings`, `[]` when
clean). Errors exit 5; warnings don't. Well-formed qualified cross-project
references (`<escaped-project-id>/<source>:<ID>`) are not flagged as
`dangling-ref` warnings in standalone single-repo checks; genuinely dangling
local references still warn. `duplicate-title` warns on each open
active item whose title matches another's in the same source, the duplicates
`bl new` refuses.

`--fix` applies only the [repairs in the format spec](format.md#validation):
filename renames, `updated`-only and comment-only merge conflicts, and line
endings. It holds the write lock, then reports what remains.

### `bl renumber FROM TO`

```sh
bl renumber BL-9 BL-31
bl renumber 1 7
bl renumber tasks:archive/BL-9.md BL-32
```

Renames an item and rewrites every `parent`, `blocked_by`, `related`, and
`duplicate_of` reference to it in active and archived items. A numeric TO takes
the source's prefix. When an active and an archived item share an ID, select one
by path (`tasks:BL-9.md` or `tasks:archive/BL-9.md`). An existing target,
ambiguous FROM, or invalid item file stops the rename before anything changes.

### `bl adapter check [--timeout 5s] EXEC [ARG...]`

Runs an external adapter and checks negotiation, required capabilities, a
bounded list page, and a read of the first item. Put `--` before EXEC if its
arguments start with `-`. Timeout is at most one minute. Success prints
`Adapter protocol v1: PASS` (JSON `{"protocolVersion":1,"valid":true}`); failure
uses reason `adapter-check`. It doesn't trust configured sources. See the
[protocol](external-adapter-protocol.md).

### `bl instructions [TOPIC]`

Prints Markdown guidance matching the installed version. Topics: `overview`
(default), `workflow`, `query`, `format`, `json`, `changes` (forge setup,
token permissions, provider states, and `bl changes` JSON), `tours`, `proof`
(watching proof arrive). Unknown
topics exit 2. JSON `data` has `topic`, `topics`, and `markdown`.

Guidance never needs a project. In one whose config sets
`history.commitTrailer: KEY` (for example `Refs`), `workflow` adds one line
asking agents to end each commit for an item with `KEY: ID`. Unset, it says
nothing about commits. Under [`tours.mode`](changes.md#tours) `suggest` or
`require`, `workflow` asks for a tour of each matching change before done.
Under [`evidence.mode`](proof.md#gate) `suggest` or `require`, `workflow` asks
for current evidence recorded after the final commit for every checked
non-`Human:` entry.
A config that fails to load is ignored here.

### `bl completion bash|zsh|fish|pwsh`

Prints a shell script that completes subcommands, flags, item IDs, `bl set`
fields and values, query fields and values, and the values of `--view`,
`--workspace`, `--source`, `--status`, `--sort`, `--group`, `--before`, and
`--after`. [Install](guide.md#shell-completion) it once per shell.

Candidates come only from config and cached items. Native and Backlog.md
sources use the read cache, and remote sources use their cached rows. External
and Beads sources contribute no IDs. Completion never runs hooks, actions,
adapters, or Git, never contacts a provider, and never needs trust.

A numeric word completes a prefixed source's shorthand (`12` for `BL-012`). An
ID present in several sources completes as `SOURCE:ID`. Query values that need
quoting are quoted.

The scripts call `bl WORD... CURRENT --generate-shell-completion`, which prints
one `VALUE<TAB>DESCRIPTION` line per candidate. It's an internal protocol
between the script and the same `bl` version.

### `bl source add`

```sh
bl source add --id tasks --type native --path backlog --prefix BL
bl source add --id gh --type github --repo acme/app --account personal [--host HOST] [--status-label LABEL=CATEGORY]...
bl source add --id eng --type linear --site ORG_UUID --team TEAM_UUID [--project PROJECT_UUID] --account work [--allow-writes]
bl source add --id jira --type jira --site https://acme.atlassian.net --jql 'project = ENG' [--cloud-id ID] --account work [--allow-writes]
```

Validates the source parameters and appends the entry to `backlog.yaml` using
an atomic minimal-diff edit that preserves existing comments and keys. For a
`native` source, creates the item directory if it does not exist. Rejects
duplicate source IDs (exit 5) and invalid or inapplicable flags (exit 2).

`bl source add` never writes credentials or tokens into `backlog.yaml`, never
edits `~/.config/backlog/config.yaml`, and never grants trust automatically.
For remote sources (`github`, `linear`, `jira`), it checks offline whether a
matching user account is configured and ready, and prints the exact remaining
steps (`accounts:` snippet for `~/.config/backlog/config.yaml`,
`bl auth login` or `bl auth status`, `bl trust --show && bl trust`, and
`bl doctor`).

JSON `data` contains `config`, `userConfig`, `source`, `trustRequired`,
`nextSteps`, and for remote sources `accountConfigured`, `accountReady`,
`accountStatus` (when configured), and `accountSnippet` (when missing).

### `bl auth status [PROVIDER [ACCOUNT]]` and `bl auth login|logout PROVIDER ACCOUNT`

```sh
bl auth status                     # every account in user config
bl auth login linear work          # read access
bl auth login linear work --write  # read and write
bl auth logout linear work         # delete local tokens and cache; revoke if supported
```

Works for accounts with `oauth: true` in user config, for `linear`
([PKCE](linear.md#oauth-login)) and `github` ([device login](github.md#oauth-login)).
For a `github` account with no `credential`, `env`, or `oauth`, login first
offers the [`gh` helper](github.md#setup) when `gh` has a token for the
configured user and host, and writes it to user config after you confirm.
Login needs a terminal; MCP, claims, hooks, and actions never start it. Logout
says when you must revoke access manually in provider settings. Tokens live in
owner-only XDG state. See [OAuth](oauth.md).

`status` lists each account's provider, name, user, method (`credential`,
`env`, `oauth`), and state, offline: a helper must be on `PATH` but never runs,
an environment variable must be set, and an OAuth account needs a stored grant
for its configured user that is refreshable or unexpired. It shows `read` or
`read+write` and when a non-refreshable grant expires. Reads still verify the
principal. Any account that can't authenticate exits 5 (`rejected`) and prints
a fix; an unmatched filter exits 3. JSON `data.accounts` has `provider`,
`account`, `user`, `method`, `ready`, `state`, `writes`, `expiresAt`, and `fix`.

For login and logout, JSON returns `provider`, `account`, write-consent state
(or `method: credential` when login configured the `gh` helper), and for logout whether
revocation was remote or manual. Failures use the [OAuth reason codes](oauth.md#errors)
and never include provider bodies or tokens.

## Output

```text
BL-1  todo         high  Debounce detail rendering
BL-2  in-progress        Add board layout
BL-3  todo               Third
```

- Columns align across rows. Priority is dropped when no row has one.
- IDs are bare, or `source:ID` with several sources, or `project source:ID` in
  a workspace.
- Rows fit the terminal width (80 columns when piped), counting wide characters.
- Grouped `ls` prints `value (count)` before each group, `none` for unset.
- `No items.` prints only on a terminal. `next` with nothing ready always says
  so, with a hint to use `--explain`: on stdout at a terminal, otherwise on
  stderr.
- Colors follow the terminal palette. `NO_COLOR`, `TERM=dumb`, and pipes print
  no escape sequences.
- Text output strips terminal escape sequences and control characters; table
  cells flatten tabs and newlines. JSON keeps original strings.

Read commands never run hooks, claim, or write; only `next --claim` does. An
unsupported source type or incomplete native load exits 6 (`unavailable`) rather
than return a partial ranking. A detected but unconfigured Backlog.md project is
read-only; a detected Beads checkout isn't loaded until configured.

Golden JSON lives in `internal/cli/testdata/{ls,show,next}.json`. Regenerate with
`task cli:test PKG=./internal/cli -- -update` and review the diff.

## Native read cache

`ls` and `next` keep a disposable SQLite cache in
`~/.cache/backlog/projects/<project-id-hash>/` (`$XDG_CACHE_HOME`), one database
per source. Files are revalidated by size, mtime, inode, and ctime; only changed
files are reparsed. A corrupt or incompatible cache is rebuilt with a warning,
rows from a different `bl` build are reparsed, and an unavailable cache falls
back to the files. Deleting the cache only slows the next read. `show` and
writes always read the files.

## Git auto-commit

```yaml
git:
  autoCommit: true   # default false; requires bl trust in project config
```

Each CLI command that changes native items (including `check --fix` and
`renumber`) makes one commit of only those files, in the control checkout. MCP
commits once per request; the [TUI](tui.md#git-commits) batches edits. The
message is `docs(backlog): <verb> <ID> <title>`: the command name (or mutation
for TUI and MCP) and the batch's last item.

`bl` never fetches, pulls, pushes, or bypasses hooks. It skips the commit with a
warning, keeping the file changes, when:

- a target file was already dirty, changed externally, or staged mid-batch;
- a merge, rebase, or cherry-pick is in progress, or HEAD is detached;
- the repository is busy, Git is missing, a hook fails, or Git takes over 30 s.

Skipped commits aren't retried. Hooks must not edit the backlog while the commit
holds the repository lock. `init`, import, user config, and remote writes never
auto-commit.
