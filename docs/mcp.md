# MCP server

`bl mcp` serves the Model Context Protocol over stdio. Launch it from the
project directory; stdout carries only MCP frames. Config loads once at startup.

## Setup

pi, globally:

```sh
pi mcp add backlog --cwd /path/to/project -- /absolute/path/to/bl mcp
```

Add `--local` from the project root for a project-scoped `.pi/mcp.json` entry.
Check with `pi mcp list`.

Claude Code, from the repository root:

```sh
claude mcp add --transport stdio backlog -- /absolute/path/to/bl mcp
```

Or in `.mcp.json`:

```json
{
  "mcpServers": {
    "backlog": {
      "command": "/absolute/path/to/bl",
      "args": ["mcp"]
    }
  }
}
```

The `bl://instructions` resource serves the `bl instructions` overview, followed
by the configured source IDs and types for `source:` filters.

## Tools

| Tool | Arguments | CLI equivalent |
| --- | --- | --- |
| `next` | `limit` (0 or omitted: all), `claim`, `start`, `session`, `run`, `agent`, `agentSession` | `bl next`, `bl next --claim --start` |
| `query` | `query`, `limit` (0 or omitted: all) | `bl ls`, `bl ls -n` |
| `stats` | `query`, `since` (default `4w`), `workspace` | `bl stats`, `bl stats --since`, `bl stats --workspace` |
| `show` | `id`, `section` (`description`\|`criteria`\|`dod`\|`plan`\|`notes`\|`summary`\|`comments`) | `bl show`, `bl show --section` (adds `resource` with coordination) |
| `create` | `title`, and optional `status`, `type`, `priority`, `description`, `criteria`, `assignees`, `labels`, `milestone`, `due`, `parent`, `blocked_by`, `refs`, `source`, `sprint` | `bl new` |
| `update` | `id`, `version`, and `fields`, `operation: archive\|unarchive`, `operation: replace_section` with `section` and `text`, or `operation: move` with `before` or `after`; `session`, `run`, `agent`, `agentSession` | `bl set`, `bl archive`, `bl edit --section`, `bl move` |
| `append` | `id`, `version`, `kind` (`note`\|`comment`\|`handoff`), `text`, `author`; `session`, `agent`, `agentSession` | `bl note`, `bl comment`, `bl handoff` |
| `criteria` | `id`, `version`, `operation` (`check`\|`uncheck`\|`add`\|`set`\|`remove`), `index`, `text`, `evidence`, `commit`, `list` (`criteria`\|`dod`) | `bl ac` (no command run) |
| `action` | `name`, `id`, `confirm`, `dryRun` | `bl action` |
| `events` | `since`, `query`, `limit` (0 or omitted: 100) | `bl events --since` (no follow) |
| `history` | `id`, `limit` (0 or omitted: all), `cursor` | `bl history` |
| `changes` | `id`, `detail` | `bl changes`, `bl changes --detail` |
| `proof` | `id` | `bl proof` (never runs commands) |
| `tour` | `id`, and `file` or `tour` to store, or `remove` and optional `change` | `bl tour`, `bl tour --remove` |
| `claim`, `release` | `id`, `session`, `run`, `agent`, `agentSession` | `bl claim`, `bl release` |
| `transfer` | `id`, `session`, `toSession`, `toAgent`, `run`, `agent`, `agentSession` | `bl transfer` |
| `heartbeat` | `session`, `run` | `bl heartbeat` |

```json
{"name":"update","arguments":{"id":"12","version":"VERSION","fields":{"status":"in-progress","labels+":["bug"]}}}
{"name":"criteria","arguments":{"id":"12","version":"VERSION","operation":"check","index":1,"evidence":"tour step 4","commit":"3ff4dea0c1b2"}}
```

- `version` is optional on writes; a stale one returns `conflict` and writes
  nothing. The server runs one write at a time, so writes sent without
  `version` don't conflict with each other.
- `fields` takes `bl set` names. Suffix a list field with `+` or `-` to add or
  remove.
- `operation: "start"` or `"done"` sets the status `bl start` or `bl done`
  would, resolved per item source, and takes no `fields`. Under
  [`tours.mode`](changes.md#tours) `suggest`, a done result carries
  `tourRequest`; under `require`, done is refused until each matching change
  has a tour for its head. Under [`evidence.mode`](proof.md#gate) `suggest`, a
  done result carries `evidenceRequest` naming each checked non-`Human:` entry
  whose evidence is missing or not `current`; under `require`, any move into a
  done-category status is refused with `rejected` naming those entries, writing
  nothing and releasing no claim.
- `criteria` changes acceptance criteria unless `list` is `dod`. `set` rewords
  the entry at `index` to `text`, keeping its check state and evidence. `commit`
  (12 to 64 lowercase hex, canonicalized to 12 characters) writes
  `claimed COMMIT: EVIDENCE` on `check` when `evidence` is also given, and fails
  with `usage` otherwise; MCP never runs commands ([proof.md](proof.md#recording)).
- Editable sections: `description`, `criteria`, `dod`, `plan`, `notes`,
  `summary`.
- `operation: "move"` places the item just before or after another item of
  its native source, like `bl move`, and returns the moved item.
- References accept the same shorthand as `bl new`. `status: draft` creates an
  item that is never ready.
- `create` picks its source like `bl new`: `source`, `defaults.source`, else
  the only source that can create.
- `create` `refs` are written in the same create, like `bl new --ref`, so one
  call adopts a pull request item.
- `create` refuses a title that matches an open item in its source, like
  `bl new`: `rejected` with `matches`, each a `source:ID`. `force: true`
  creates anyway.
- Comment `author` defaults to `me.default`. On GitHub, Linear, and Jira it is
  the source account's `user`, and any other `author` is `rejected`.
- Errors are tool results with `isError: true` and JSON `reason` and `message`.
  A `create` that leaves an item behind but fails a later step also returns
  `created`, the item's `source:ID`. A duplicate-title refusal returns
  `matches`.

## Results

Results use the `data` shapes of the matching CLI `--json` command
([cli.md](cli.md)), without the envelope. `next` and `query` return `items`,
and write tools return `item`, each an item summary:

```json
{"item":{"source":"tasks","id":"BL-2","title":"Add sign-in page","status":"in-progress","category":"active","priority":"high","version":"VERSION"}}
```

`stats` returns `window` (`day` `<= 14d`, `week` `15d..112d`, or whole 28-day
`4w` buckets `> 112d`), `flow` (including `flow.open.readiness` with D47
`humanGated` and `overdue`, `flow.open.byPriority`, `flow.assignees` sorted by
`open` then `active`, `flow.closedByType`, top-6 `flow.closedByLabel`,
full-timeline `flow.reopened`, `flow.proof` with `observed` entry
kinds/share and cached `proved` state share/unknown on sources with criteria,
`openSeries`, `activeSeries` on full timelines, normalized `4w` `forecast`, and
`previous` when covered by cached bounds), `reviews`, `activity`, `agents`, and,
with `workspace`, `projects`, matching `bl stats --json` ([cli.md](cli.md)),
including per-bucket `byBucket` nearest-rank `p50` duration trends on Flow
`lead`/`cycle` and Reviews `firstReview`/`merge` (with `null` for empty
buckets, merged from underlying per-bucket samples across workspaces),
per-bucket `byBucket` count slices on Reviews `reviewers`/`authors`, Activity
`authors`, and Agents `kinds`, the demand-gated per-forge `reviews` panel
(`openHealth`, merged `size`, `changesRequested` rework share, `bot` volume
totals, `previous`, and per-author `open` and `sizeP50` alongside reviewers and
authors), and the cached, incremental default-branch `activity` panel (per-day
`daily` commit counts, `previous`, mailmap-resolved authors with `activeDays`,
`share`, and `byBucket` sorted by commits, top-6 codebase `areas` at depth ≤ 2,
and binary files or `stats.activity.exclude` globs adding to neither line
count). `agents` aggregates this host's event log once per request (caching
immutable rotated `.jsonl` segments by file identity in the disposable XDG
cache) without starting Worklease or Git, reporting `sessions`, `handedOver`,
`independent` (reusing cached proof state and D49 independent-session rules,
marking `partial` while proof state loads), `concurrency` (bounded lapsed-claim
active concurrency), `humanWait` (D47 `human-step` readiness wait distribution),
and `kinds` (`partial` without coordination, `unavailable` without an event
log). `since` defaults to `4w` and accepts `y` (52w / 364d) and `mo` (30d) in
addition to `s`/`m`/`h`/`d`/`w`;
malformed or non-positive durations return `usage`.

`events` returns `events` like `bl events --json`, plus `cursor` and `more`.
`since` accepts an exclusive event ID cursor, a positive relative duration (`s`,
`m`, `h`, `d`, `w`, e.g. `30m`, `12h`, `7d`, `2w`), an RFC3339 timestamp, or a
`YYYY-MM-DD` local date (returning events with `time >= cutoff`). Pass the
returned event-ID `cursor` back as `since` to continue: `more` means another
page is ready, otherwise poll later. Malformed or non-positive durations,
timestamps, or dates return `usage`; an unknown cursor ID returns `not-found`.

`history` returns `entries`, `providers`, `cursor`, and `more`, like `bl
history --json`; read it to pick up earlier sessions' handoffs before starting.
An unknown `cursor` returns `not-found`.

`changes` returns `changes` and `providers`, like `bl changes --json`, so an
agent can see whether its pull request is open, green, and approved, which
checks fail, and how many review threads are unresolved, without calling the
forge itself. With `detail: true` it adds the merge verdict and its reasons,
check timing, reviewers, review threads with their hunk and comments, and,
for the first five failing check runs, their `steps`, `annotations`, and `log`
excerpt or `logUnavailable`, like `bl changes --detail --json`.

`proof` returns `item`, `changes`, `entries` (with derived `proof.state`,
`proof.reason`, and optional `proof.independent`), `runs` (always empty), and
`summary` (`ran`, `claimed`, `current`, `stale`, `unknown`, `missing`,
`unchecked`), like `bl proof ID --json`. Read-only; never runs commands
([proof.md](proof.md#bl-proof-id----command)).

`tour` stores a tour for the item's linked change whose head is its `ref` and
returns `item`, `change`, `ref`, and `steps`, like `bl tour --json`;
`bl instructions tours` describes the format. Pass a `file` path, or, when the
client doesn't share bl's filesystem, the tour object itself as `tour`, as in
`{"id": "BL-12", "tour": {"ref": "…", "steps": […]}}`; both go through the same
validator and 1 MiB limit, and giving both is refused. With neither it returns
`tours`, like `bl tour ID --json`. With `remove`, it deletes the tour stored
for `change`, or for the only linked change with one, and returns `item`,
`change`, and `removed`, like `bl tour ID --remove --json`.

`show` returns `item`, `metadata`, `sections`, `criteria`, `dod` (each entry
including `proof` with derived `state` and `reason` from local Git and cached
forge data when `evidence` is nonempty, never triggering remote forge requests),
and, with coordination, `resource`, `claims`, and `claimsError`, plus `sessions` with
their live [`contact`](cli.md#contact), like `bl show --json`. Passing `section`
returns only that section in `sections` and skips claim and session lookups,
like `bl show --section --json`. Edge targets in `metadata`
are always `source:id`. With coordination, a status `update` adds `transition`.

## Claims

The server never takes a session, handle, or run from its environment or an
earlier call, because one server can outlive the agent loop that started it.
Pass `session` (required) and `run` (optional) on every call that can claim,
renew, transfer, or release: `next` with `claim`, `claim`, `release`,
`transfer`, `heartbeat`, and a status `update` while coordination is on.

Events record the caller's session ([events.md](events.md#wire-format)). Pass
`agent` (your kind, such as `claude`) and `agentSession` (your harness session
ID; defaults to `session`) beside `session` on `next`, writes, `claim`,
`transfer`, and `release`. `create`, `append`, and `criteria` also accept `session`, `agent`, and
`agentSession` for their events.

`append` with `kind: "handoff"` records the session's handoff like
[`bl handoff`](cli.md#bl-handoff-id-text----session-s---if-version-v): it
requires `session` but no claim, refuses text over 4 KiB with `invalid-value`,
and returns `{event, comment?, item}`. `version` applies only under
`history.handoff: comment`.

| Problem | Result |
| --- | --- |
| No session | `session-required`, nothing written |
| Run doesn't verify for this caller and resource | `run-mismatch`, nothing written |

Behavior matches the [CLI](cli.md#coordination): claimed `next` resumes the
session's open item, replays a pending acquire, or walks one ranked snapshot,
skipping contention and stopping on an unknown outcome. Run-managed claims are
never acquired, renewed, or released. Results report claim and status outcomes
separately. A done update releases before returning. Renew with `heartbeat`
before half the TTL. Keep one session per loop and never switch sessions to get
past recovery. Unresolved or redacted [evidence](cli.md#provider-evidence-and-recovery)
never authorizes side effects.
