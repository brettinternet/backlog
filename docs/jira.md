# Jira Cloud

Jira Cloud REST v3 is supported. **Jira Data Center is not supported.**
The [BL-40 probe](providers/jira.md) records the observed API behavior and its
limits; default tests use fake servers, not the owner's site.

## Setup

In user config (`$XDG_CONFIG_HOME/backlog/config.yaml`, normally
`~/.config/backlog/config.yaml`), select an explicit account and token helper:

```yaml
accounts:
  jira:
    - name: work
      host: https://example.atlassian.net
      user: immutable-atlassian-account-id
      email: you@example.com
      credential: [security, find-generic-password, -s, jira-api, -w]
```

`user` is the accountId returned by `GET /rest/api/3/myself`, not the email.
The helper prints one API token line. An explicit `env: JIRA_API_TOKEN` can
replace `credential`; ambient Jira credentials are never selected. The adapter
verifies the active principal on reads and immediately before writes. Tokens
and their Basic-auth encoding stay inside the shared memory/redaction boundary.

In root `backlog.yaml` (or private `backlog.local.yaml`, using the same schema
and requiring the same `bl trust` approval):

```yaml
sources:
  - id: jira
    type: jira
    site: https://example.atlassian.net
    account: work
    jql: 'project = KAN ORDER BY id ASC'
    hardLinkTypes: [Blocks]
    unsuccessfulResolutions: [Abandoned]
    allowWrites: false
```

Use `jql: 'filter = 12345 ORDER BY id ASC'` for a saved filter. JQL controls
search enumeration; explicit issue-key or numeric-ID reads continue to work
after an issue moves outside that query. Hard link types accept exact type names or IDs;
`inwardIssue` is a blocker and `outwardIssue` is blocked by this issue. Other
link types are preserved as raw fields, not hard dependencies. Missing linked
issues remain unknown, not satisfied. Only configure types with this direction.

Run `bl trust --show` and approve the source with `bl trust` yourself. Changed
site, JQL, link mappings, or write settings require renewed trust.

### Token scopes

[Atlassian distinguishes scoped and unscoped API tokens](https://support.atlassian.com/atlassian-account/docs/manage-api-tokens-for-your-atlassian-account/):

- An unscoped token uses the configured site directly.
- For a scoped token, add `cloudId: YOUR-CLOUD-ID` to the source. Requests use
  `https://api.atlassian.com/ex/jira/YOUR-CLOUD-ID`; `serverInfo.baseUrl` must
  match `site`. Claim identity still uses the site, never the gateway URL.

The documented recommended classic scopes are `read:jira-user` for
[principal verification](https://developer.atlassian.com/cloud/jira/platform/rest/v3/api-group-myself/)
and `read:jira-work` for
[search](https://developer.atlassian.com/cloud/jira/platform/rest/v3/api-group-issue-search/),
issue, link, transition and comment reads. Add `write:jira-work` only for
[transitions, assignment](https://developer.atlassian.com/cloud/jira/platform/rest/v3/api-group-issues/)
and [comment writes](https://developer.atlassian.com/cloud/jira/platform/rest/v3/api-group-issue-comments/).
Granular-scope tokens must include every scope listed for those endpoints;
this adapter does not discover or elevate grants. This is documented scope
guidance, not a live least-privilege qualification of the BL-40 token.

Jira's Browse Projects, issue security, Transition Issues, Assign Issues and
Add Comments permissions still apply. Tokens do not grant missing permissions.
No Jira OAuth login: 3LO exchange and refresh require a client secret.
Use the helper or `env` above, not `oauth: true`.
See [eligibility and reopening gates](oauth.md#jira-and-external-adapter-boundary).

## Reads and coverage

Items use the Jira issue key as `Ref.ID` (`bl show KAN-1` or `bl show jira:KAN-1`),
so branches, PRs, and handoffs link by ticket key. Explicit reads accept issue
keys (case-insensitive, including old keys resolved by Jira across a project
move) and numeric issue IDs (`bl show jira:10001`), returning the canonical key.
`fields.id` keeps the immutable numeric issue ID and `fields.key` keeps the
issue key; the URL follows the key after a project move, and cache merges and
observations replace superseded keys sharing the same numeric ID.
Claims and write/activity API calls use the immutable numeric issue ID
(Worklease `generic` with the canonical HTTPS site origin and `fields.id`).
Project, account, query and display-key changes never rekey a claim.
A site-domain migration needs explicit reconciliation; it is not an alias.

Search follows opaque `nextPageToken` values until `isLast: true`, including an
empty terminal page. Coverage is **partial**, with evidence: Jira returns only
visible indexed issues and offers no proven snapshot or deletion guarantee.
An estimated count never upgrades coverage. Unseen cached issues become stale;
a 404 cannot distinguish deletion from permission loss. Errors retain cached
rows but cannot make them ready or satisfy dependencies.

The raw status name is displayed. Assignees store the accountId and display
the user's `displayName`. `fields.status` includes its ID and
`statusCategory`; `fields.resolution` preserves the nullable resolution. Jira
`new`, `indeterminate` and `done` map to todo, active and done. A done issue with
Won't Do, Won't Fix, Duplicate, Cannot Reproduce, Declined, Canceled or Cancelled
resolution maps to canceled (case-insensitive). `unsuccessfulResolutions` adds
site-specific names or IDs. A null resolution does not turn Done into canceled.

Requests share a serial host/account scheduler and bounded bodies. A 429 records
`Retry-After`; requests are refused until the deadline and a later refresh
retries. No mutation is automatically replayed.

### Sprints

Sprints (design.md D31) are read only when a query, view, group, or
`ready.sprint` mentions them. The sprint field is discovered once per process
from `GET /rest/api/3/field` (`schema.custom` is
`com.pyxis.greenhopper.jira:gh-sprint`). An issue in several sprints resolves to
its active sprint, else its earliest future one, else its latest closed one.
Each sync lists open sprints with
`GET /rest/agile/1.0/board/{id}/sprint?state=active,future` for every distinct
board seen on issues, up to 10 (`jira-sprint-boards` reports the rest), so a
sprint starting is seen without an issue update. If the Agile API fails, the
`jira-agile-unavailable` warning is reported and sprint states come from issues.
Sprint keys are `SITE/sprint/ID`.

### Flow stats

Search and single-issue reads carry `resolutiondate` in the existing field list
at no extra request. [Flow](stats.md#flow) uses it for closed per bucket and
lead time; Jira issues expose no start time on the issue fields, so cycle time
is `unknown`, and time in status is unavailable, making Flow `partial` naming
the source when Jira items are in the population. `resolutiondate` stays out of
item versions and the frozen `--json` item shape.

## Activity

History (`bl history`, the TUI History tab) adds the issue changelog,
`GET /rest/api/3/issue/{id}/changelog`, one entry per change set, such as
`status To Do → Done`. A long or multi-line value shows as `FIELD changed`.
Requests go through the account queue only when History opens, keeping the
newest 1,000 change sets, and are cached by item version. Atlassian documents
the endpoint under `read:jira-work`; only an unscoped API token was tested live (BL-140: `TestLiveActivity`
created a synthetic issue, transitioned it, read
`resolution ∅ → Done; status To Do → Done`, and deleted it, 404 verified).

```sh
BL_PROVIDER_TESTS=1 BL_JIRA_TEST_SITE=https://SITE.atlassian.net \
BL_JIRA_TEST_EMAIL=EMAIL BL_JIRA_TEST_PROJECT=KEY \
task cli:test PKG=./internal/source/jira -- -run '^TestLiveActivity$' -count=1 -v
```

## Writes

Enable `allowWrites: true` deliberately. Supported operations are one status
transition, one single-assignee replacement, one sprint move, or one plain-text
ADF comment per request. Multi-field atomic batches are refused before any write.

```sh
bl set jira:KAN-1 'status=In Progress' --if-version VERSION
bl set jira:KAN-1 assignees=ACCOUNT-ID --yes --if-version VERSION
bl set jira:KAN-1 assignees= --yes --if-version VERSION
bl set jira:KAN-1 sprint=current --if-version VERSION
bl comment jira:KAN-1 'Checked the reproduction' --if-version VERSION
```

Writes accept either an issue key or numeric issue ID and dispatch Jira REST
mutations using the immutable numeric `fields.id` from the preflight read.

Jira attributes a comment to the account's `user`, so `bl` needs no
`me.default` and refuses any other `--author` with `rejected`.

Status values are destination names from that issue's discovered transitions,
not global workflow IDs. Required-field transitions without defaults and
ambiguous destination names are not offered. The TUI status picker uses only
these discovered choices; assignment replacement is available through CLI
`--yes` or MCP `update` with `confirm: true`, not the additive TUI assignee picker.
The MCP `fields` form otherwise matches the CLI; one field is allowed per write.

Sprint values are `current`, `next`, `none` (or empty), a sprint name, or a
sprint key, resolved against the open-sprint catalog; closed sprints are
refused. A sprint moves the issue with `POST /rest/agile/1.0/sprint/{id}/issue`;
`none` uses `POST /rest/agile/1.0/backlog/issue`. Both are on the trusted host.
An issue whose earlier sprints are all closed still shows the latest one after
`none`, as on reads.

Every write refreshes the principal, issue, directional links, full comments,
and discovered transitions, then compares the composite version. A sprint write
also reads the sprint, which versions exclude, and refuses `conflict` if it
differs from what the caller saw. Observed
conflicts are rejected. Jira has no established server compare-and-swap here:
a concurrent edit can still race between preflight and dispatch. A rate-limited
or overloaded write was not applied and reports `rate-limited` or `overloaded`.
Any other failed mutation or failed post-write refresh reports `unknown-outcome`;
refresh before deciding whether to act again. Never blindly repeat a comment or transition.
