# Sync Framework Design

## Purpose

This feature adds a provider-agnostic sync core for contact synchronization.
Google, Apple, CardDAV, or other third-party contact providers will be plugged
in through adapters that translate to and from the app's canonical `Person`
model.

The sync core owns common behavior:

- account connection lifecycle
- token/session state
- sync scheduling
- change detection
- conflict resolution
- local sync metadata

Provider adapters own provider-specific concerns:

- OAuth or equivalent account authorization
- remote resource listing and fetching
- remote create/update/delete operations
- provider cursors / etags / sync tokens
- field mapping quirks

## v1 Scope

The first iteration of sync should support:

- multiple connected external accounts, including multiple accounts of the
  same provider (e.g. two Google accounts), with a clear reauthorize path when
  credentials expire
- bi-directional record sync
- last-write-wins conflict handling at the record field level
- automatic sync after a local person save, limited to the changed record
- configurable sync frequency for periodic reconciliation
- an abstraction layer that can support future Google and Apple adapters

## Out of Scope for v1

The first iteration should not require:

- per-contact routing to a specific account (every connected account mirrors
  the full contact list both ways; see the multi-account model below)
- simultaneous active syncing to multiple *providers* in one release (multiple
  accounts of the *same* provider are supported)
- background queue retries beyond simple retryable failures
- webhook/push sync from providers
- contact photos (the later optional Google implementation is disabled by
  default because it can degrade images and cause sync loops)
- general provider contact-group synchronization; Google contact groups are
  used only to represent local labels
- shared provider contact books (individual Person sharing between application
  accounts is supported; this is not a shared Google address book)
- perfect field-level three-way merges for every data type
- offline sync queues

## Core Scenarios

1. Initial connect

   A user authorizes a provider account. The backend stores the resulting
   session/token material securely and links it to a sync account record.

2. Initial import or export

   The first sync can pull remote contacts into the app or push local contacts
   out, but the chosen direction must be explicit.

3. Incremental local change sync

   When a `Person` changes in the app, the sync engine can enqueue a sync only
   for that record.

4. Incremental remote change sync

   A scheduled sync can fetch provider changes since the last cursor and apply
   them locally.

5. Conflict resolution

   If the same record changes on both sides, the newest update wins. When the
   timestamps are compatible, the engine should merge non-overlapping field
   changes instead of discarding unrelated data.

6. Token refresh and reauthorization

   Expired credentials should be refreshed automatically when possible. If not,
   the sync account should move into a reconnect-required state.

## Sync Abstraction Contract

The implementation should expose a common provider adapter contract with these
capabilities:

- begin authorization
- complete authorization
- refresh credentials
- read remote changes by cursor
- fetch one remote record
- upsert one remote record
- delete one remote record
- report provider capabilities

The sync core should also define a normalized record model with:

- a stable remote identifier
- a deletion marker
- per-field timestamps
- field-level values in a provider-neutral format

## Conflict Rules

- Use last-write-wins as the baseline rule.
- Prefer field-level resolution over whole-record replacement when possible.
- If two updates touch different fields, merge them.
- If two updates touch the same field, the most recent timestamp wins.
- If timestamps are equal and values differ, resolve deterministically and log
  the conflict for later review.

## Acceptance Criteria

- A sync adapter can be implemented without changing the sync core contract.
- A person update can trigger a record-scoped sync request.
- Sync state can track provider cursors and reconnect status.
- The merge logic can preserve non-overlapping local and remote edits.

## Implemented baseline (2026-09-08)

- First production adapter: Google Contacts.
- OAuth endpoints: `GET /api/v1/sync/google/begin` and
   `GET /api/v1/sync/google/callback`.
- New sync account default interval: 5 minutes.
- UI minimum sync interval: 5 minutes.

### Callback response behavior

- Browser callback requests return an HTML completion page and try to notify the
   opener window (`postMessage`) before auto-closing.
- Programmatic/API callback clients requesting JSON continue to receive JSON.

### Reserved sync metadata keys (legacy)

Earlier versions of the Google adapter stored `google_resource_name` in
`Person.custom_fields` to remember the linked remote contact. As of the
multi-account change below, this is replaced by the `sync_record_links` table
and is no longer written. Contacts synced before that change may still carry
the old key; the frontend continues to hide it from generic custom-field
editing as a defensive/backward-compatible measure:

- `google_resource_name` (legacy, no longer written)
- `_google_updated_at` (never a Person field; derived from Google's own
  per-contact metadata)
- `contacts_sync_metadata` (never a Person field; one Google-side userDefined
  field containing the local Person id and opaque name-presentation state)
- `contacts_local_id` (legacy import-only local Person id tag)

UI guidance:
- Do not expose `google_resource_name` as a generic editable custom field if
  present on legacy data.

## Multi-account support (2026-09-09)

### Decisions

- **Routing model**: mirror-all. Every connected account (including multiple
  accounts of the same provider) syncs the entire local contact list, both
  directions. There is no per-contact assignment to a specific account.
- **Account identity**: each Google sync account is identified by the OAuth
  ID token subject (`sub`), verified against Google's OIDC issuer
  (`https://accounts.google.com`) using the same `go-oidc` library already
  used for Authentik. This requires the `openid` and `email` scopes in
  addition to `https://www.googleapis.com/auth/contacts`.
- **Display identity**: the verified email claim is stored as
  `sync_accounts.display_name` purely for UI labeling (e.g. distinguishing
  "alice@example.com" from "bob@example.com"). It is never used for identity
  matching, since email addresses can change; `provider_account_id` (the
  subject) is the durable key.
- **Connecting an account**: `GET /api/v1/sync/google/begin` requests
  `prompt=consent select_account`, so Google always shows the account chooser,
  letting a user pick a different Google account without first signing out of
  Google. The callback matches existing accounts by `(provider,
  provider_account_id)`, not by provider alone, so connecting a second Google
  account creates a new row instead of overwriting the first.
- **Per-account remote-record mapping**: a Person can be linked to a different
  remote contact per connected account. A single `Person.custom_fields` value
  cannot hold more than one remote id, so a dedicated `sync_record_links`
  table (`sync_account_id`, `person_id`, `remote_id`, unique per pair) replaces
  the old flat `google_resource_name` custom field for outgoing sync. Remote
  contacts already carry a `local_id` userDefined field pointing back to the
  local person, so remote-to-local matching remains per-account safe without
  any additional schema.
- **Disconnecting**: `DELETE /api/v1/sync-accounts/{id}` removes one account;
  `sync_record_links` rows for that account cascade-delete automatically.

### Why a mapping table instead of Person.custom_fields

Storing the remote id on `Person.custom_fields.google_resource_name` only
supports one linked account per contact. With mirror-all routing, the same
contact is expected to be linked to every connected Google account
simultaneously, so a shared single-value field would cause the adapter to
lose track of one account's remote id every time it wrote the other account's
id, leading to duplicate contact creation on every sync cycle. The
`sync_record_links` table keys the mapping by `(sync_account_id, person_id)`
so each account keeps its own record independently.

## Periodic reconciliation fix (2026-09-09)

`Repository.ListDue` (accounts whose `sync_frequency_minutes` interval has
elapsed) existed but was never called anywhere. In practice this meant a
connected account only ever pulled remote changes once, immediately after
connecting; new contacts added on the provider side afterward were never
imported unless a local edit happened to enqueue an unrelated sync job. Fixed
by having `Runner.RunLoop` call a new `runDueAccounts` step on every tick,
which checks each connected account's own `sync_frequency_minutes` against its
`last_synced_at` and calls the adapter with an empty `Job{}` (pull-only, no
local mutation to push) when due. One account's failure does not stop
reconciliation of the others.

## Background loop resilience + logging fix (2026-09-09)

`Runner.RunLoop` previously returned as soon as any single job failed to
process (`RunOnce` propagated the error), and `runSyncLoop` in `main.go` only
logged that failure once and let the goroutine exit — permanently stopping
*all* background sync (both job-triggered and the periodic reconciliation
above) until the process restarted, with only one easy-to-miss log line as a
clue. `RunLoop` now logs job/account failures via a `*slog.Logger` (threaded
through `NewRunner`) and keeps ticking regardless.

The Google adapter also gained a logger (threaded through `NewAdapter`) and
now logs sync start/finish, per-page remote record counts, export counts, and
failures — previously only the OAuth-callback-triggered sync logged anything;
job- and periodic-triggered syncs (the common case after the first connect)
were completely silent even on failure. See the README "Diagnosing Google
sync issues" section for the exact log lines to look for.

## Matching and merge fixes (2026-09-10)

Found via a new automated test harness
(`backend/internal/contactsync/google/sync_scenarios_integration_test.go` +
`fake_server_test.go`, see
[docs/testing/google-sync-test-scenarios.md](../testing/google-sync-test-scenarios.md))
that exercises the real `Adapter.Sync()` against a real Postgres-backed
`person.Service` and a fake in-memory Google People API.

- **Tombstone-vs-edit 404 (bug fix)**: pushing a local edit newer than
  Google's own delete of the same contact used to PATCH the already-deleted
  resourceName, which 404s and aborted the *whole account's* sync run, not
  just that record. Fixed: on that specific 404, `reconcileExisting`
  recreates the contact under a new resourceName instead, the same recovery
  already used for an unmapped tombstone.
- **Exact-name matching**: a Google contact with no local ID in
  `contacts_sync_metadata` (or legacy `contacts_local_id`)
  now first tries an exact first+last name match against existing,
  not-yet-linked local contacts (`person.FindByExactName`) before creating a
  duplicate. Ambiguous (more than one match) or absent matches still fall
  back to creating a new Person, same as before. This is a plain exact,
  case-sensitive string match — no fuzzy/similarity logic — matching the
  precedent already used for resolving relationship names.
- **Per-field merge on the remote-wins path**: `fieldAwareUpdate` only
  applies a field from Google's payload when Google's own data actually
  reported it (`FieldState.IsSet`), instead of unconditionally overwriting
  every locally-tracked field whenever the record as a whole was newer on
  Google's side. This stops a field Google's copy never had any data in
  (e.g. no biography at all) from silently wiping out a local edit to that
  same field. Two edits to the *same* field still resolve via the
  whole-record timestamp — true field-level merge would need a per-field
  modification timestamp or a 3-way baseline, which neither Postgres
  (`persons.updated_at` is one timestamp per row) nor the Google People API
  (`metadata.updateTime` is one timestamp per contact) currently provide.
  `sync_record_links` provides nullable per-account baseline storage and a
  revision-checked write API; replacing a remote link clears its baseline.
  Existing links start without a baseline. No sync adapter uses this storage
  yet, so conflict behavior is unchanged until reconciliation is implemented.

### Google name presentation

A contact's effective `display_name` is exported in Google's single writable
`givenName` component; `middleName`, `familyName`, and `honorificSuffix` are
empty. Google's native nickname and organization fields remain separate.
Canonical first/last names, ordered middle names as readable JSON arrays
(numbered fields only when needed to keep each value within 1024 characters),
suffix, display-name override, and annotation use readable `real_*`
`userDefined` fields. A single `contacts_sync_metadata` JSON field carries the
version, `local_id`, `exported_display_name`, and `empty_fields` values; the
legacy `contacts_local_id` field is read for existing contacts.
Pronouns use the readable `Pronouns` label.
Legacy chunked `contacts_name_presentation` versions 1 and 2 and the
`contacts_pronouns` field remain readable and are replaced on the next write.
With valid name fields, Google-side visible-name edits update the local
override without changing canonical names or annotation. A successful import
acknowledges the edit and restores the current projection, so later pulls do
not replay an already-imported edit over a newer local override. If the remote
parenthesized annotation changes, retain the local annotation and log the
ambiguity. Google-side suffix-component edits are ambiguous: retain the local
suffix and annotation and log the ambiguity.

Migration `000023_display_name_projection` recomputes persisted display names
and clears all Google account cursors. Each account's next sync re-exports its
linked contacts using the new projection.

`last_name` is optional. Incoming Google contacts without valid presentation
metadata preserve an empty family name instead of substituting a placeholder.

For linked contacts, missing or invalid metadata preserves the existing local
name and is logged. Canonical-name recovery from Google alone is impossible
without the metadata. Existing local custom fields colliding with the reserved
prefix are retained; Google export fails explicitly until they are removed.

## Google membership retry

Google contact and group-membership writes are separate operations. Before an
export, `sync_pending_memberships` records the account and local contact. Once
the contact write and link are confirmed, a failed membership write can be
retried independently without overwriting newer Google contact edits. Pending
local labels, and favorites belonging to the pending account's owner, are not
replaced by stale pulls; a simultaneous Google edit to those same memberships
loses to the pending local value. A newer local revision keeps the retry pending.
Failures before the contact write is confirmed require normal job retry or
reconciliation; they are not blindly retried by the periodic membership pass.
Revoking a share removes that recipient's pending entries.

## Google import retry

The local person and provider link for a new import commit together. A link
also records whether Google still needs its local-ID tag, so replay after a
failed tag or retry-queue write does not create another person. Failed imports
are recorded before advancing the page cursor. Each account retries up to 100
oldest-attempted failures per pull, reports an error while any remain, and
defers exports for affected linked contacts. Disconnecting an account removes
its pending imports. While any failed import remains unlinked, unlinked local
contacts are also deferred because they could match that import. A full-pull
cursor retains the need to export them after recovery; already-linked unrelated
contacts can continue syncing. After such a job is delivered, outstanding
imports are left for the periodic pull rather than causing the delivered job
to fail and retry.

Relationship reconciliation is still a best-effort second pass: errors or an
interrupted pull can leave relationships unapplied. The import retry queue does
not yet persist that separate work.

If a failed import later returns 404, Google no longer provides a deletion
timestamp. For an owned contact, an unchanged local copy is treated as deleted;
an edit after the first failure wins and is recreated remotely. This is a
conservative approximation, not a way to determine the actual order of the
edit and deletion. For a recipient's shared contact, the missing Google record
removes the recipient's share, as with other Google deletions.
