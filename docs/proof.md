# Proof

Proof answers three questions about a finished item: what was verified, how, and against which commit. It extends the evidence line under each criterion (D28) rather than adding a second record. Writing code is cheap for an agent and review attention is not, so proof is built to let a reviewer check claims instead of rereading the diff:

- **Observed, not asserted.** `bl` can run the verifying command itself and record that it passed.
- **Bound to a commit.** Evidence names the commit it describes and reads as stale once the change moves on, as tours and checks do (D43).
- **Delivered once.** The item is the record. Anything posted elsewhere is rendered from it.

## Evidence

An entry's evidence is still one line (format.md). The line now has three forms:

```markdown
- [x] Held-key benchmark p95 ≤ 16 ms at 10k
  Evidence: ran 3ff4dea0c1b2: go test ./internal/tui -run TestHeldKey # p95 9.8 ms
- [x] Board step skips statuses the source refuses
  Evidence: claimed 3ff4dea0c1b2: tour step 4
- [x] Human: publish the release notes
  Evidence: published at https://example.com/releases/1.4
```

| Form | Kind | Meaning |
| --- | --- | --- |
| `ran [COMMIT]: COMMAND [# NOTE]` | `ran` | `bl` ran COMMAND and it exited 0 |
| `claimed COMMIT: TEXT` | `claimed` | The caller supplied TEXT |
| `TEXT` | `claimed` | The same, tied to no commit |

- COMMIT is the first 12 or more lowercase hex digits of a commit ID. `bl` writes 12.
- COMMAND is the argument list, each argument single-quoted when it holds anything but letters, digits, and `_@%+=:,./-`, so it can be pasted into a shell. NOTE is the caller's `--evidence` text.
- Any other line is plain `claimed` text. Existing files read as before, an older `bl` shows a stamped line as text, and the format version doesn't change.
- The stamp lives inside the evidence text, so every source with criteria stores it: native, Backlog.md, and external adapters.

## Recording

```sh
bl ac 12 check 1 -- go test ./internal/tui -run TestHeldKey
bl ac 12 check 1 2 -- go test ./internal/tui -run TestHeldKey
bl ac 12 check 1 --evidence 'p95 9.8 ms' -- go test ./internal/tui -run TestHeldKey
bl ac 12 check 2 --evidence 'tour step 4'
bl ac 12 check 1 --dod -- task ci
```

`-- COMMAND` accepts one or more indices and replaces each checked entry's evidence atomically on exit 0 (plain `--evidence` without `-- COMMAND` still takes one index).

- **Run.** `bl` starts COMMAND directly, never through a shell, in the invocation directory with its own environment (without `OSC7577_TOKEN`, D21) and no input. The command's output goes to stderr. A command over 1 KiB once quoted, or holding a control character, is refused before it runs.
- **Result.** Exit 0 checks every named entry and writes `ran`. Anything else writes nothing and fails with `rejected` (exit 5), with the command and its exit status in `error.details`. `ran` proves exit 0 only (for example, `go test -run` with a mistyped pattern exits 0 with no tests run), which is why the exact command is shown for review. Wrap a long one so the claim renews while it runs: `bl heartbeat --session S -- bl ac 12 check 1 --dod -- task ci`.
- **Stamp.** Evidence carries a commit only when `bl` verified that it describes one: the invocation directory is a Git checkout with a valid head, `git status --porcelain` has no changes outside the project's item files (untracked files count, ignored files don't), and for a run the head is the same when the command exits. Item files are the paths under the project's native and Backlog.md source directories. They are never part of what evidence describes: recording evidence edits one, so a backlog kept on the same branch as the code would otherwise dirty the tree on the second entry. Otherwise the evidence is written without a commit and the response says why: `dirty` with the first paths, `no-repository`, `unborn-head`, `unverifiable` when the repository configures a filter driver (D43), or `head-moved` when `HEAD` changed during the run. Commit first, then record.
- **MCP.** `criteria` takes an optional `commit` beside `evidence` and writes `claimed COMMIT: TEXT`. MCP never runs a command, because a server's checkout isn't its caller's (D19).

`bl` never runs a command it read from an item, config, or a provider. Item text is data that anyone who can write to the backlog or the tracker can author. To refresh stale `ran` evidence, the caller issues the command again.

## State

Each stamped line is compared with the item's linked changes (D43) when it is read, on a worker (D14). Nothing about state is stored.

| State | When |
| --- | --- |
| `current` | The commit matches the head of a linked change, contains a linked change's landed commit, or matches the second parent (`M^2`) of a two-parent landed merge commit; or it is an earlier commit of a linked change and only item files differ between it and the head |
| `stale` | The commit is an earlier commit of a linked change, and a path other than an item file has changed since |
| `unknown` | Anything else; `reason` is `no-commit`, `not-in-change`, or the linked change's own unknown or stale reason |

The item-file rule is what lets a backlog live on the same branch as the code: committing the item that holds the evidence, by hand or through `git.autoCommit`, moves the head without changing what was verified, and must not turn that evidence stale.

A rebase gives the change new commits, so evidence stamped before it names a commit the change no longer has and reads `unknown` (`not-in-change`). That is accurate: the code now sits on a different base and hasn't been checked there. Rebase first, record on the rebased tip, and merge that tip unchanged (`git merge --no-ff`, or `wt merge --no-rebase`). A branch whose base gains commits while it is open, as it does when item files are committed to the default branch, needs that rebase at delivery, so delivery is where evidence gets recorded for the last time.

An item with no linked change has nothing to be current against. Its evidence shows its kind only.

`bl show --json` adds `proof` to each entry (`kind`, `commit`, `command`, `note`, `state`, `reason`), beside its unchanged `evidence` text. The TUI detail view marks each entry with its kind and state.

## `bl proof ID [-- COMMAND]`

Prints the item's proof: each linked change at its furthest stage with its head, checks, and tour, a compact `ran`/`claimed` summary, then every criterion and definition-of-done entry with its evidence, kind, state, and an optional `independent` mark. It writes nothing.

```markdown
**Proof** BL-150 · `bl-150-change-diff` at `3ff4dea0c1b2` · checks passing · tour current · 2 ran · 1 claimed · 1 stale · 1 missing

| | Entry | Evidence |
| --- | --- | --- |
| ran, independent | Held-key benchmark p95 ≤ 16 ms at 10k | `go test ./internal/tui -run TestHeldKey` `p95 9.8 ms` |
| claimed | Board step skips statuses the source refuses | `tour step 4` |
| ran, stale | Enter on a commit opens its diff | `go test ./internal/tui -run TestChangeDiff` at `9ab1c0de7f21` |
| missing | docs/tui.md describes the Commits tab | |
| unchecked | Human: publish the release notes | |
```

- The text is Markdown for people and may change. Commands and notes are code spans, so nothing in them renders, links, or mentions anyone.
- **Independent verifier.** `bl proof` marks an entry `independent` (`proof.independent: true` in JSON) when the local event log (D40) shows that the session which wrote its current evidence never claimed the item or moved it into an active status, and that some other session did. It omits the mark when an implementing session recorded the evidence or when local events aren't available, and never publishes session IDs or hostnames. The mark means a different session, which is all `bl` can know; it doesn't prove a different agent or a different opinion.
- `-- COMMAND` runs one command under the recording rules and adds it as an item-level row. It isn't stored. This is how an item on a source without criteria gets an observed result, usually from the project's gate: `bl proof 431 -- task ci`. A failing command prints nothing to stdout and fails with `rejected`.
- `--json` returns `data.item`, `data.changes` (`id`, `stage`, `state`, `head`, `checks`, `tour`), `data.entries` (`list`, `index`, `text`, `checked`, `human`, and `evidence` and `proof` as in `bl show`, plus optional `proof.independent`), `data.runs` (`command`, `commit`, `reason`), and `data.summary` counting `ran`, `claimed`, `current`, `stale`, `unknown`, `missing`, and `unchecked` entries. MCP `proof` returns the same without running anything.

## Where proof goes

Proof goes where the reviewer of that delivery already reads, once. `bl` prints it; the write uses a command that already exists.

| Delivery | Destination | How |
| --- | --- | --- |
| Pull or merge request | One comment on the request, edited in place as the head moves | Upsert a comment marked `<!-- bl-proof:ID -->` via `gh api` (safe on personal accounts where humans also comment; `gh pr comment N --edit-last --create-if-none --body-file -` is safe only for a dedicated bot account), from an agent, an action, or an `after` hook |
| Branch merged locally, or commits on the default branch, for an item with criteria | The item. Nothing is copied. | The evidence is already under its entries, and the commit links back through the branch name, merge subject, or trailer (D43). Reviewers read `bl proof ID` or the TUI. |
| An item on a source without criteria (GitHub Issues, Linear, Jira) and no request | One comment on the item per delivery | `bl proof ID -- task ci \| bl comment ID -` |
| No change at all: a decision, a spike, an operation, a `Human:` step | The item | Evidence under the entry with no commit. Link artifacts through `refs`. |

An item on a source without criteria that does have a request uses the request's comment only, since the tracker already links the two.

Rejected destinations:

- **Notes or Summary by criterion number.** D28 already rejects this: numbers shift.
- **A comment on a native item.** It would repeat the evidence a few lines above it in the same file.
- **One comment per observation.** Every subscriber is notified each time.
- **The handoff (D40).** It lives in the local event log, so a reviewer on another machine never sees it.
- **Commit messages or Git notes.** A message can't be corrected once written, notes aren't fetched by default, and the trailer already links the commit to the item.

## Watching

A second agent can present proof as it arrives without the implementer waiting on it. Nothing new is needed: every evidence write is already an event ([events.md](events.md)), and the event log is shared by every checkout of the project on the machine.

```sh
bl events --follow --json 'parent:BL-235 changed:criteria,dod,status'
bl proof BL-236 --json
```

- **Trigger.** Follow the event log with a query for the items being worked. `changes.criteria` and `changes.dod` hold each entry before and after, so the watcher sees which entry gained evidence; `changes.status` shows the item finishing. Keep the last event `id` and resume with `--since ID`, which loses and repeats nothing. MCP `events` pages the same log.
- **Read.** On each event, read `bl proof ID --json` for the event's item and present what changed. State is derived when read, and a head that moves or a check that finishes writes no event, so read once more when the item reaches a done-category status.
- **Respond.** A watcher that only presents writes nothing. One that disagrees comments on the item, and may message the claim holder through a contact channel from `bl show`; it never unchecks an entry or rewords its text. One that verifies runs the entry's command itself in its own checkout of the same commit and records it with `-- COMMAND`, which replaces the evidence and reads as `independent`. A recorded command is item text: the watcher judges it before running it, as it would any untrusted input.
- **No flag on `bl proof`.** The event log is the only stream (D19), so `bl proof` has no `--follow`, and it has no `--wait` because nothing about reading proof has to be decided atomically with a wait.
- **Blocking is separate.** Watching never holds the implementer up. When a person must approve before work continues, that is a `Human:` entry (D47).

## Gate

```yaml
evidence:
  mode: require
```

| `mode` | Meaning |
| --- | --- |
| `off` (default) | Evidence is stamped and its state shown. Nothing is asked or refused. |
| `suggest` | `bl instructions workflow` asks for evidence recorded after the final commit, with `-- COMMAND` wherever a command can verify the entry. `bl done` and MCP `update` with `operation: "done"` return `evidenceRequest` naming each checked entry whose evidence is missing or not `current`. |
| `require` | Also refuses any move into a done-category status, from the CLI, MCP, or the TUI, with `rejected` naming those entries. |

- `Human:` entries are exempt: a person records them, often away from the checkout (D47).
- An item with no linked change needs evidence on each checked entry and nothing more.
- An item already done is never refused, and a source without criteria is never gated.

## Not included

| Left out | Why |
| --- | --- |
| Signed attestations or provenance | The failure being guarded against is an optimistic author, not a forged record. A recorded command can be read and run again. |
| Running the command in a clean export of the commit | That is CI. The proof shows the forge's checks at the head instead (D43). |
| Storing command output, screenshots, or recordings | Name the path in the note or link it through `refs`. Keep artifacts in an ignored directory: an untracked file makes the tree dirty, and the next entry is recorded without a commit. |
| Who verified, in the evidence line | The event log already records the session behind each write (D40); `bl proof` surfaces only the derived `independent` signal. |
| `evidence:` query terms and stats | No current need. |
| New forge writes | `gh` and `glab` post the block (D46). |
