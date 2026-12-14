# Read-only admission coverage producer

Observatory supplies transport evidence only. Gateway owns business assignments,
Boss/Manager scope, coverage classification and notification episodes. Neither a
health 200 nor a complete Observatory inventory is a business-authorization pass.
This diagnostic never approves an identity, switches phones, changes credentials,
refreshes the current runtime, expires saved switches, or sends a message.

## Trusted HTTP transport

`GET /internal/wechat/admission/coverage` requires the existing trusted
`X-Bridge-Password` header. Query-string passwords do not authorize it. All responses
have `Cache-Control: no-store`; methods other than GET (including HEAD) are rejected.
Missing/wrong headers return the existing safe 401 `unauthorized` envelope. Storage
or unsupported-persistence errors return safe 503 `admission_unavailable`, without
raw errors, connection information, keys or identities.

The response is a **bare** typed `AdmissionCoverageSnapshot`, version 1:

```json
{
  "version": 1,
  "checked_at": "2026-11-15T01:00:00Z",
  "complete": true,
  "credentials_scanned": 1,
  "credential_limit": 1000,
  "devices": [{
    "device": "logical-device",
    "authority_id": "trusted-only-authority",
    "enforced": true,
    "enabled_key_count": 1,
    "current_binding_present": false,
    "current_credential_valid": false,
    "current_admitted": false,
    "current_online": false,
    "approved_identity_count": 0,
    "pending_identity_count": 1,
    "pending_evidence": {
      "evidence_ref": "e7b2452b9f1892836d6a12e9",
      "first_rejected_at": "2026-11-15T00:59:00Z",
      "last_rejected_at": "2026-11-15T01:00:00Z",
      "rejection_count": 3
    }
  }]
}
```

`last_current_activity_at` is optional RFC3339 UTC; `pending_evidence` is absent
when no fresh valid evidence exists. Every nonoptional zero/false field is emitted.
The internal snapshot is not a public browser/notification DTO. Never expose its
logical-device/authority values outside the existing trusted service boundary.
No credential reference, code, WXID, installation or raw session is returned.

### Inventory and exact-current semantics

- Fresh authoritative **metadata**, including disabled records, is grouped by
  logical device. Inventory-only/orphan credentials do not disappear because no
  runtime/device row exists. Persistent mode never substitutes config/APIKeys,
  module status, or an in-memory snapshot for MySQL.
- The bound is 1000 records, with an additional-row probe. `credentials_scanned`
  excludes the overflow probe. Overflow or invalid/absent device/ref/version metadata
  yields `complete=false` with an empty device list, not a passing-looking partial
  report. Empty complete inventory is different from an incomplete inventory.
- `current_admitted` requires saved exact current binding, existing `CheckBinding`
  authority/approval revision checks, and its exact enabled credential ref/version/
  device. Multiple enabled credentials are allowed; another enabled key cannot
  substitute for a disabled/deleted/rebound/version-stale current credential.
- `current_online` additionally requires successful current registration/poll/ACK
  runtime activity under the existing offline duration (default 5 minutes).
  MySQL uses the runtime/database clock as `ModuleOnline` does; memory records
  successful current activity against its binding/epoch. Pending/standby admission
  observations and client timestamps cannot refresh this clock. Approved offline
  remains admitted. A healthy primary plus pending spare remains current/online.
- A required device read failure makes the entire collection unavailable, never an
  empty successful list. Reads do not save policy, increment counters or expire
  saved switch pointers/maps.

### Genuine pending rejection evidence

Private bounded `pending_rejections` data is additive JSON in the existing
`AdmissionState` document, not on `AdmissionIdentity` or runtime/current/history/
outbox rows. There are no new schema columns or history rewrites.

Only a real `RegisterModule` `ErrApprovalPending` following credential revalidation,
format and session/generation/history validation increments a streak, under the
existing cross-replica per-device lock and admission save transaction. Observation
and evidence are saved once before returning the same rejection; storage-error
precedence is retained. Invalid/stale/historical-invalidated sessions, revoked or
invalid keys/identities, standby, approvals and scans do not increment it.

The exact pending pair/current authority/approval revision/credential ref/version
owns first/last server rejection times and a saturating uint64 count. A clock
reversal or gap **greater than 90 seconds** resets it. Authority/ref/version/revision
changes reset its scope; approval/revocation/eviction remove old eligibility. Old
JSON without counters warms from the next genuine rejection, never LastSeenAt.
At most 50 pending candidates/evidence entries are retained.

A qualifying streak has at least 3 rejections spanning at least 60 seconds, with
last rejection no older than the existing 90-second standby freshness. The newest
qualifying fresh streak is returned; if none qualifies, the newest fresh streak
below threshold is returned. The 24-hex digest is opaque and stable within that
streak. Reads cannot turn a single rejection into an alert. This freshness is
**not** an approval lifetime or an automatic approval/recovery mechanism.

## Image check-only executable

The image adds `/usr/local/bin/bridge-admission-check` alongside the unchanged
bridge and bridge-db executables, under the same non-root user. It loads real
`BRIDGE_*` configuration and opens the configured MySQL store; it does **not** load
normal writer startup, start HTTP/workers, run migrations/SeedFromConfig, reconcile,
bootstrap, approve, or write product state. `BRIDGE_MYSQL_AUTO_MIGRATE=true` does not
change check-only behavior. An unmigrated database is unavailable, not auto-fixed.

Use the deployment's existing private configuration without putting credentials in
URLs, terminal history or output. For an already-running container:

```sh
docker exec <observatory-container> /usr/local/bin/bridge-admission-check
```

For a staged image, use an operator-approved private env file/network and override
the entrypoint to `/usr/local/bin/bridge-admission-check`; do not start dependencies
or run bridge-db as part of this check.

- Exit **0**: one complete transport snapshot collected on stdout. An empty,
  unapproved, or offline inventory can still exit 0. Run the Gateway shared business
  coverage checker to decide release authorization.
- Exit **1**: unavailable or incomplete collection (or output failure). Incomplete
  data emits the same `complete=false` snapshot; unavailable emits only a safe
  standard error on stderr. No DSN/config/raw errors are printed.
- Context timeout: 30 seconds. There are no flags that bypass admission or force a
  pass. Do not post this trusted output to public reports or notifications.

During additive rollout, this executable can collect evidence before the new HTTP
route is staged. A missing/old route stays unknown; it is never silently waived.
Existing gate-aware rollback, approvals, session/epoch/history and source receipts
remain mandatory. No production tests or live phone messages are needed here.

## Verification

Memory producer/evidence/HTTP tests, SQL read-only driver tests and checker startup
spies run with ordinary `go test ./...`. The tests panic on any checker migration,
seed or product writer invocation. Focused repetition:

```sh
go test ./internal/bridge ./internal/storage/mysql ./cmd/bridge-admission-check -run 'TestAdmission(Coverage|PendingEvidence|Check)' -count=10
go test ./...
go vet ./...
go test -race ./internal/bridge ./internal/storage/mysql
```

Real MySQL coverage tests are explicit opt-in and **skip**, not pass, without
`BRIDGE_ADMISSION_COVERAGE_MYSQL_TEST_DSN`. Supply a disposable loopback TCP MySQL 8
server user with create/drop-schema privileges. Each test creates a random unique
owned schema and drops only that schema; it never uses ambient `BRIDGE_MYSQL_DSN`.
They cover two stores/replicas, genuine rejection spacing over 60 seconds, concurrent
counts, runtime/HTTP parity/overflow, and the actual checker against read-only
transactions and a separate unmigrated schema. Spawned processes strip all ambient
`BRIDGE_*` and use only test-owned settings. Build/temp artifacts require
`PI_SCRATCH_DIR` and must stay outside the worktree.

```sh
go test ./internal/storage/mysql -run '^TestAdmissionCoverageMySQLIsolated' -v -count=1 -timeout=5m
```

Without a disposable server these tests remain not executed. No production,
external database, real financial commands or manufactured WeChat messages are an
automated-validation substitute.
