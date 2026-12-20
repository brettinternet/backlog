# JSON and exit codes

Request --json on commands used by automation. Parse exactly one envelope on
stdout; diagnostics belong on stderr. Check ok and the process exit code.
Do not parse human tables. Envelope schemaVersion is 1.

```json
{"schemaVersion":1,"ok":true,"command":"next","data":{"items":[],"summary":{"readyUnclaimed":0,"activeClaims":0,"blockedByInFlight":0,"blockedExternally":0}}}
{"schemaVersion":1,"ok":false,"command":"show","error":{"reason":"not-found","message":"item not found: 999","details":{}}}
```

Read summaries include source, id, title, status, category, priority, and version.
Each read command's data:
- ls: groups, each with value and items (summaries). Without --group there is
  one group whose value is empty; there is no top-level data.items. With
  --workspace, projects lists each resolved project's id and local control root
  (root omitted when non-local).
- next: items (summaries) and summary (readyUnclaimed, activeClaims,
  blockedByInFlight, blockedExternally); --workspace adds projects; --claim
  adds attempts, resumed, claim, and status; --wait adds waited and reason
  (ready, timeout, empty, or all-blocked).
- show: item (a summary), metadata, and sections; criteria and dod when
  present; resource, claims, and sessions with coordination.
- changes: changes (each with id, stage, state, and link) and providers.
- history: entries (each with id, time, kind, summary, and provider),
  providers, and more; cursor when more is true.

With --explain, next also includes explanations for included and excluded
candidates in a nonempty snapshot. Reasons include blocker, blocker-unknown,
excluded-label, human-step, query, and limit; inspect readiness and reasons, not just inclusion.

New and edit return the summary directly in data. Other writes return
data.outcomes in input order. Batches attempt all IDs and are atomic per item,
not per batch. On partial failure, ok is false but successful outcomes remain;
inspect each outcome before retrying. Guarded writes accept one item only.

Exit codes and reasons:
- 0: success, including no ready candidates.
- 1: internal/unclassified failure.
- 2: usage (including invalid query, command, or flag).
- 3: not-found.
- 4: conflict (stale version or occupied target); resume refusals other-host,
  checkout-removed, live, and no-agent-config.
- 5: rejected, invalid-config, or oauth-not-opted-in.
- 6: unavailable (unsupported source or incomplete load), unknown-outcome (a
  write that may have applied), and provider reasons such as
  authentication-required, token-expired, insufficient-scope, app-not-installed,
  rate-limited, and provider-unavailable.
- 7: contention (claimed by another holder).

Login reasons need a person to run `bl auth login`; rate-limited reports
error.details.retryAt.

Session-required (2), claim-held/run-mismatch (4), and contention (7) are
coordination reasons. Claim/release/heartbeat return separate claim outcomes
(repeating --session on heartbeat returns data.outcomes in input order);
status writes include transition.status and transition.claim. Show includes
resource and claim history (claims, or claimsError) when coordination is enabled. Redacted provider membership is unknown,
never permission to write or acquire again.
Treat item versions as opaque strings and pass them verbatim to
--if-version whenever a write depends on previously read content.
