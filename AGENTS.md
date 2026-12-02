# AGENTS.md

Guidance for AI coding agents (and humans) working in this repository. Read this
before making changes. It captures the architecture, conventions, commands, and
the binding decisions that govern this project.

## What this project is

A self-hosted **contact management system**:

- **Backend** — Go REST API (`net/http` + [chi] router), PostgreSQL via [pgx],
  schema migrations via [golang-migrate].
- **Frontend** — React + Vite + TypeScript, installable PWA (no offline in v1),
  served by nginx which also reverse-proxies `/api` to the backend.
- **Delivery** — Docker images for backend and frontend; Docker Compose for local
  development; GitHub Actions for CI and tagged releases.

It can run behind a reverse proxy, or use the built-in Authentik OIDC
integration for account authentication.

[chi]: https://github.com/go-chi/chi
[pgx]: https://github.com/jackc/pgx
[golang-migrate]: https://github.com/golang-migrate/migrate

## Authoritative design documents

These are **binding requirements**. When in doubt, follow them. If they conflict,
the implementation-decisions file wins.

1. [docs/design/01-design-spec.md](docs/design/01-design-spec.md) — product intent.
2. [docs/design/02-development-guide.md](docs/design/02-development-guide.md) — engineering contract.
3. [docs/design/03-implementation-decisions.md](docs/design/03-implementation-decisions.md) — final decisions (**overrides** the guide on conflict).
4. [docs/design/04-sync-framework.md](docs/design/04-sync-framework.md) — sync architecture and Google baseline behavior.

## Guiding principles for agents

- **Canonical data integrity:** Store each value in the local `Person` field
  that accurately describes its meaning. Do not overload a field because its
  current rendering is convenient; for example, an annotation is not a suffix.
  Keep canonical values separate from presentation fields and provider-specific
  projections. When an external schema forces a workaround, confine it to the
  adapter mapping and preserve metadata for reversal where possible; document
  any unavoidable information loss.
- **Two-way sync consistency:** For every synchronized field, verify both
  directions and test a local-to-provider-to-local round trip. Preserve values
  when the provider omits fields or has a different schema. If a provider
  limitation makes a round trip ambiguous or lossy, document that limitation
  and add a regression test for the chosen behavior rather than claiming exact
  preservation.

## Repository layout

```
backend/                Go API
  cmd/server/           main entrypoint (config load, migrate, serve, purge loop)
  internal/config/      env-based configuration + validation
  internal/logging/     slog setup (JSON in prod, text in dev)
  internal/db/          pgx pool + migration runner
  internal/httpapi/     router, middleware, handlers, error envelope
  internal/person/      domain: model, validation, repository, service
  migrations/           golang-migrate SQL files (embedded)
frontend/               React + Vite PWA
  src/                  app, api client, components, custom-field logic
  tests/                Vitest unit/component tests
  e2e/                  Playwright end-to-end tests
  nginx.conf            serves SPA + proxies /api to the backend
api/openapi.yaml        OpenAPI 3 contract (validated in CI)
docs/design/            authoritative design documents
.github/workflows/      build.yml (lint, test, integration, e2e, publish, automatic release), scan.yml (Trivy)
```

## Non-negotiable decisions (v1)

- **Person fields**: `id` (UUID); either `first_name` or `organization.name` is
  required; `last_name` is optional; `middle_names` (ordered string array);
  `suffix` (optional name suffix); `display_name_override` and `annotation`
  (optional nullable presentation fields, each up to 255 UTF-8 bytes);
  `display_name` (read-only presentation: override; otherwise nickname plus
  last name; otherwise first name, last name, and suffix; otherwise
  organization name. Middle names are excluded, and annotation is appended in
  parentheses); `nickname`, `pronouns`, `birthdate` (ISO-8601 date string,
  YYYY-MM-DD), `emails` (ordered array of labeled entries, max 10:
  `{label, value}`, value must be a valid email address ≤ 254 chars),
  `phone_numbers` (ordered array of labeled entries, max 10: `{label, value}`,
  value ≤ 50 chars), `addresses` (ordered array of structured entries, max 10:
  `{label, street, city, region, postal_code, country}`, each string field
  ≤ 255 chars), `organization` (optional single `{name, title, department}`
  object), `notes` (optional free-text string, max 4096 chars),
  `custom_fields` (JSONB), `is_favorite` (boolean, default false),
  `created_at`, `updated_at`, `deleted_at` optional.
- **Labels**: `Person.labels` is a simple freeform string array (CATEGORIES/
  tag style, like vCard/CardDAV or Apple/Nextcloud Contacts) - not a
  first-class entity; no separate `Label` table, rename-everywhere
  operation, or dedicated CRUD API, edited via `PATCH /persons/{id}` like
  any other array field. Max 25 labels per Person, each a non-empty,
  printable string up to 64 chars. Google sync maps a label to a
  same-named `contactGroups` resource (created on first export if
  missing); importing, only **user-created** group membership becomes a
  label - the `starred` system group maps to `is_favorite` (now a synced
  field) instead, and every other system group (`myContacts`, etc.) is
  ignored. Membership changes are always applied via
  `contactGroups.members.modify`, never via `people.updateContact`'s
  `memberships` field (Google rejects that when it would leave zero
  memberships, e.g. clearing every label). Removing a label never deletes
  the underlying Google group, only the membership.
- **Relationships**: a `Person` can be related to another `Person` (or a
  free-text name, for someone not in the account's contacts) via exactly one
  of five fixed types: `parent`, `child`, `spouse`, `sibling`, `partner` — no
  custom types. One row is stored per relationship, from the creating
  person's perspective; the reverse view is computed by inverting the type
  (Parent↔Child; Spouse/Sibling/Partner are self-inverse), so there is never a
  second row to keep in sync. There is no update endpoint for a relationship —
  delete and recreate to change its type. Google sync only stores a relation
  as a free-text name (no record link); import links to an existing contact
  only on an exact, unambiguous display-name match, otherwise the
  relationship stays name-only. Owners and share recipients can manage
  relationships on contacts they can access; a linked relationship is only
  visible or editable when the caller can access both contacts.
- **Custom fields**: any non-empty, printable key (case-sensitive, no format
  requirement) up to 64 chars; string/number/boolean values; max 64 fields;
  string ≤ 1024 chars. `null` is rejected — omit a field to remove it.
- **Delete**: soft delete (recycle bin); a background job purges rows soft-deleted
  more than `PURGE_AFTER_DAYS` (default 30) ago.
- **List**: page size 25 (max 100); default sort `last_name, first_name asc`;
  API filters `first_name`, `last_name`, `favorite`, and case-insensitive
  substring `search` across searchable contact fields (names, emails, phones,
  addresses, organization, notes, custom-field keys/values, and labels).
  Search remains account-scoped and includes contacts shared with the current
  account. The main UI uses one broad search; the always-visible Favorites
  section is fetched separately.
- **Favorites**: `Person.is_favorite` (boolean) is scoped to the viewer:
  the owner uses `persons.is_favorite`, and each share recipient uses
  `person_shares.is_favorite`. Existing owner favorites are preserved on
  upgrade; recipients start unfavorited. Google starred sync uses the
  connected account owner's own favorite status. The UI shows favorited
  contacts in an always-visible Favorites section, independent of the main
  list's page/sort/search — implemented client-side by fetching favorites
  separately (`GET /persons?favorite=true`), not by reordering the main
  list's results.
- **CORS**: explicit allow-list (dev: `http://localhost:5173`,
  `http://127.0.0.1:5173`). In the Compose setup the frontend nginx proxies
  same-origin, so CORS is not exercised locally.
- **Config**: env vars `PORT`, `LOG_LEVEL`, `ENV`, `DB_HOST`, `DB_PORT`,
  `DB_USER`, `DB_PASSWORD`, `DB_PASSWORD_FILE`, `DB_NAME` (default `postgres`),
  `DB_SSLMODE`, `CORS_ALLOWED_ORIGINS`, `PURGE_AFTER_DAYS`. `DB_PASSWORD_FILE`
  takes precedence over `DB_PASSWORD`; if neither is set, **startup fails**.
- **Logging**: JSON in production, human-readable in development, stdout/stderr
  only — never write log files.
- **License**: Apache-2.0. **Versioning**: SemVer. CI publishes `main` and
  `sha-<shortsha>` images on every push to `main`; a merge that changes
  `backend/` or `frontend/` releases automatically, with the bump taken from the
  Conventional Commit subject (`feat:` minor, `!`/`BREAKING CHANGE` major, else
  patch), re-tagging the published images `X.Y.Z`/`X.Y`/`X`/`latest` — no
  rebuild. Use Conventional Commit subjects. See the README release section.
- **CI pins**: GitHub Actions are pinned to commit SHAs (required by the repo
  settings) and base images by digest; Renovate updates both.
- **Coverage**: CI enforces ≥ 70% on `config`, `httpapi`, `person`.
- **Scope**: authentication is limited to Authentik OIDC SSO and account-owned
  or account-shared Person records (see **Sharing** below). Google Contacts
  sync is supported through the existing sync framework and Google adapter
  only, including **multiple Google accounts** connected at once (each
  mirrors the full contact list both ways; no per-contact routing). Do NOT
  add passwords, local accounts, SSO providers other than Authentik, new sync
  *providers* without a design decision, background queues, file attachments,
  or offline PWA support.
- **Multi-account identity**: Google sync accounts are identified by the
  verified OAuth ID token subject (`sync_accounts.provider_account_id`), not
  by provider alone — never match/overwrite an existing account by provider
  name only. `sync_accounts.display_name` (the connected email) is for UI
  labeling only, never for identity matching.
- **Sync UX rules**: keep sync metadata keys (`google_resource_name`
  (legacy), `_google_updated_at`, `contacts_sync_metadata`,
  legacy `contacts_local_id`, `Pronouns`, legacy
  `contacts_pronouns`, the `real_` name-field prefix, and the legacy
  `contacts_name_presentation` prefix) reserved for system use; do not expose
  them as generic editable custom
  fields in list/detail UI. New Google syncs track remote record ids per
  account via the `sync_record_links` table, not `Person.custom_fields`.
  `Person.custom_fields`
  **is synced with Google bidirectionally** via `userDefined` entries: keys
  are used verbatim as the Google label (no snake_case/humanization), values
  are stringified on export and type-sniffed (number/boolean/string) on
  import. There is no origin distinction - a field added directly in Google
  Contacts is treated the same as one added locally, and propagates to every
  other Google account the Person is linked to. `toGooglePerson` rebuilds
  `userDefined` authoritatively from `custom_fields`, readable name fields,
  and one `contacts_sync_metadata` entry on every write (no longer merges
  with whatever was there before). Its versioned JSON contains `version`,
  `local_id`, `exported_display_name`, and `empty_fields`.
- **Google name presentation:** `display_name` is exported in Google's single
  writable `givenName` component; `middleName`, `familyName`, and
  `honorificSuffix` are empty. Readable `real_*` user-defined fields preserve
  canonical first/last names, ordered middle names as JSON arrays, suffix,
  display-name override, and annotation. The exported-name baseline and
  intentionally empty values share the `contacts_sync_metadata` entry with
  the local Person ID. Middle names use numbered JSON fields only when needed
  to keep each value within 1024 characters. Nickname and organization remain
  in Google's native fields;
  pronouns use the readable
  `Pronouns` field. Continue reading legacy chunked
  `contacts_name_presentation` versions 1 and 2 and `contacts_pronouns` entries.
  Google-side visible-name edits update the local override while preserving
  canonical names and annotation. If the annotation's parenthesized text is
  edited remotely, keep the local annotation and log the ambiguity. If
  metadata is missing or invalid for a linked contact, preserve the existing
  local name and log the problem. A Google-side suffix-component edit is
  ambiguous, so preserve the local suffix and annotation and log it. Migration
  `000023_display_name_projection` recomputes persisted display names and
  clears Google cursors so each account's next sync re-exports the projection.
- **Sync robustness**: a single record failing to merge/export is logged
  and skipped, not treated as fatal for the whole pull/export - and the
  cursor returned reflects whatever progress was actually made, never a
  stale pre-run value, since replaying already-linked records can
  duplicate them (`findUnlinkedMatch` won't reuse a match already linked
  to the current account). `Adapter.Sync` also rejects a second concurrent
  call for the same account (in-process `sync.Map` guard) instead of
  letting two overlapping pulls race and duplicate contacts - the periodic
  scheduler and the post-OAuth-connect trigger can otherwise both fire for
  the same account while a large/rate-limited pull is still in flight.
  Busy job-scoped syncs are deferred without consuming a failure attempt;
  successful account deliveries are recorded so retries skip those accounts.
  In-process only; would need a DB advisory lock if ever scaled to
  multiple backend replicas. A 429 retry (`Adapter.do`) prefers Google's
  `Retry-After` header, then a `window_start_time`-derived wait for its
  per-minute "Critical read requests" quota (which our own exponential
  backoff alone, capped well under a minute, can't reliably outlast),
  falling back to backoff otherwise; 6 attempts, backoff capped at 30s.
- A single Sync() run only refreshed the OAuth access token once, at the
  very top, before pulling/exporting - a large/slow pull (heavy 429
  backoff) can outlive the token's remaining lifetime and then fail
  partway through with 401 UNAUTHENTICATED even though the refresh token
  is fine. `pullRemote`/`exportLocal` now re-check (and refresh if needed)
  before every page, not just once per run.
- A pull spanning more than one page never terminated (ran 10+ hours in
  production): the second and later page requests sent Google's
  `nextPageToken` through the `syncToken` query parameter instead of
  `pageToken` - two different tokens for two different purposes - which
  Google silently treats as invalid and restarts the whole listing from
  scratch, so `has_more` never reached false. `ListChanges` now encodes
  which kind of token its cursor holds (`contactSyncCursor`, JSON in the
  same opaque `SyncCursor` string column) and sends it via the correct
  parameter. The test fake Google server never paginated before this, so
  no test could have caught it; it now supports forced pagination
  (`setListPageSize`/`listCallCount`) and there's a regression test
  asserting a multi-page pull terminates in a bounded number of calls.
- `Adapter.Sync` held its own in-memory `Account` snapshot for the whole
  run (which, per the bug above, could be hours) and, via `ensureSession`'s
  periodic token refresh or its own completion/failure handling, wrote
  that ENTIRE stale snapshot back with a blanket `UPDATE ... SET` - so a
  user changing `sync_frequency_minutes` (or `display_name`) via
  `PATCH /sync-accounts/{id}` while a sync was still in flight for that
  account got silently reverted back to whatever the sync's own snapshot
  had at the start of the run. `Repository.UpdateSyncState` now persists
  only the fields a sync itself owns (tokens, cursor, status,
  last-synced/error); `Adapter` uses it exclusively and never touches
  `display_name`/`sync_frequency_minutes`. The full `Update` (still used
  by the HTTP handlers for user-initiated changes) is unchanged.
- **Sync matching/merge**: a Google contact with no local ID in
  `contacts_sync_metadata` (or legacy `contacts_local_id`)
  matches an existing local contact only on an exact, unambiguous
  first+last name match (`person.FindByExactName`), otherwise it's created
  as a new Person — no fuzzy matching. When Google's copy of an
  already-linked contact wins the record-level last-write-wins comparison,
  only fields Google's own payload actually reported are applied
  (`FieldState.IsSet`); a field Google never had data for doesn't overwrite
  a local edit to that same field. Two edits to the *same* field still
  resolve by whichever side's timestamp is newer — there's no per-field
  timestamp on either side to do a real 3-way merge. `nickname` and
  `birthdate` were mapped on contact creation but missing from
  `fieldAwareUpdate`, so editing either directly in Google after the
  initial sync never reached the local copy on a later "remote wins"
  merge — both are now included there too. `pronouns` has no native Google
  People API field, so it round-trips through a reserved userDefined entry
  (`Pronouns`, distinct from the user's own `custom_fields`)
  instead — exported by `toGooglePerson`, imported by `toProviderRecord`,
  and included in `fieldAwareUpdate` like any other field.
- Google's People API has only one `middleName` string per name, unlike our
  ordered `middle_names` array. The current display-name projection leaves
  Google's middle-name component empty and preserves canonical middle names
  in the readable `real_MiddleNames` JSON field. Empty canonical name fields
  are omitted from `userDefined` and listed in the `empty_fields` array of
  `contacts_sync_metadata`; the importer also reads the previous readable
  format with explicit empty values or a `real_EmptyFields` marker. Contacts
  imported without readable fields or legacy metadata still retain Google's
  supplied middle-name component.
- **OAuth verification pages**: unauthenticated users must be able to view a
  public home page describing app purpose, and a public privacy policy page at
  `/privacy`.
- **Sharing**: an owner can share an individual Person with another account
  (looked up by exact email match; the recipient must have logged in at
  least once) via `person_shares`, granting that account view+edit access to
  the same record (not a copy). Deletion, restore/hard-delete, and share
  management on that Person remain **owner-only**. Recipients can manage
  relationships on shared contacts, but must have access to both contacts
  for a linked relationship. Shared contacts are merged into the recipient's
  own list (`is_owner`/`owner_display_name`
  on the API response drive a "Shared by X" badge) and are included in the
  recipient's own Google sync export, since `person.List`/`GetAccessible`
  include both owned and shared-with-me rows for the current account. A
  recipient can remove their own access via `DELETE /persons/{id}/shares/mine`
  without the owner's involvement. Shares and relationships are each capped
  at 50 per Person. Share creation and login are rate-limited per IP
  (20/minute) via `internal/ratelimit`.
- That "included in the recipient's own Google sync export" promise above
  only held at initial-sync time: `exportLocal` (the pass that scans
  `person.List`, owned + shared, for anything not yet linked to *this*
  account) only ever runs once, when `Account.SyncCursor` is still empty.
  A contact shared with a recipient whose account had already completed
  its first sync before the share existed was then structurally
  unreachable - no scheduled sync, and no edit-triggered job (which fanned
  out only to the *owner's* accounts plus accounts *already* linked to
  that Person) ever re-scanned for newly-accessible shared records.
  `Runner.runJob` now also fans out to `ListSharedWithAccountsForPerson`
  (every sync account owned by anyone the Person is currently shared
  with), so editing a shared Person pushes the change - and, the first
  time, creates the link - on the recipient's own connected accounts too,
  not just the owner's. Revoking a share removes the recipient's sync links,
  not their Google copies.
- `POST /sync-accounts/{id}/sync` ("Sync now") is a manual full-resync
  override, not an incremental nudge: the handler clears the account's
  `SyncCursor` before calling `Adapter.Sync`, so it re-pulls every remote
  record from scratch and re-runs `exportLocal` (since `initialSync` is
  cursor-emptiness-based) instead of only picking up changes since the
  last cursor - the only way, short of disconnect/reconnect, to force an
  already-initialized account to fully realign with Google (e.g. to pick
  up newly-shared-but-never-linked contacts without waiting for an edit).
- A change merged in *from* a sync account (a contact edited directly in
  Google) used to never propagate onward at all: `person.Service.notify`
  unconditionally skipped raising a sync job for any `WithSyncOrigin`
  context, to avoid pushing the change straight back to the same account
  in a ping-pong loop. That also meant it could never reach any *other*
  linked/shared account either. `WithSyncOrigin(ctx, accountID)` now
  carries which account the change came from; `notify` still raises a job
  but tags it `Job.OriginAccountID`, and `Runner.runJob` excludes just
  that one account from its fan-out - so the change reaches every other
  linked/shared account (and even a second Google account of the *same*
  owner) without ever looping back to where it came from.
- A job-scoped `Adapter.Sync` call that lost the same-account concurrency
  race (see `syncing sync.Map` above) used to return `nil` just like a
  plain periodic/full sync - so `Runner.runJob` marked the job "done"
  even though `syncLocalJob` never got a chance to push that job's own
  edit, silently dropping it with no retry. It now returns
  `google.ErrSyncInProgress` for job-scoped calls specifically, so the
  job's existing retry/backoff machinery tries again shortly instead.
- `Runner.RunOnce` (per-job batch loop) and `Runner.runJob` (per-account
  fan-out) both used to return on the very first failure, silently
  skipping every other pending job or fan-out account that came after it
  in that pass. Both are now best-effort: every job/account in the batch
  is attempted regardless of earlier failures, matching the same
  per-record resilience already used inside `pullRemote`/`exportLocal`.
- The 30-day retention purge (`PurgeExpired`) used to hard-delete rows
  directly via bulk SQL, bypassing `notify()` entirely - so a purged
  contact's linked remote copy (if any) was never deleted, and its now-
  dangling `contacts_local_id` tag would make the next pull recreate it
  locally as if brand new. `PurgeExpired` now notifies sync exactly like
  an explicit `HardDelete` for each purged record. Since the purge loop
  has no authenticated actor in ctx, `notify` falls back to the Person's
  own `OwnerID` (and `JobRepository.Create` falls back to `Job.OwnerID`
  the same way) rather than persisting an unscoped job that would
  otherwise fan out to every connected account system-wide.
- Enabling propagation of sync-origin changes (above) exposed a latent,
  more severe bug: `reconcileExisting`'s "remote wins" branch called
  `people.Update` purely off a timestamp comparison, with no check for
  whether the incoming data actually differs from what's already stored.
  Google bumps a contact's own `updateTime` on *every* write, including
  our own exports - so once a Person is linked to two accounts, each
  side's harmless re-export of identical data made the *other* side's
  copy look newer on its next pull, triggering another no-op update,
  another job, another export back - an infinite ping-pong between the
  two accounts that never converges and never stops on its own.
  `person.Service.Update` now diffs the fully-applied result against the
  pre-update snapshot (`reflect.DeepEqual`) and skips the repository
  write *and* `notify()` entirely when nothing actually changed - this is
  what actually breaks the loop, not the `OriginAccountID` exclusion
  (which only prevents bouncing back to the *same* account, not a second
  hop through a third).

## Conventions

### Backend (Go)
- Keep dependencies minimal (Renovate-friendly). Prefer stdlib + chi.
- All SQL uses parameterized queries (never string-concatenate user input).
- Handlers return the standard error envelope `{ "error": { code, message, details? } }`.
- Validation lives in `internal/person/validate.go`; keep API and UI rules aligned.
- Business logic in `service.go`; persistence in `repository.go`; HTTP only in `internal/httpapi`.
- Format with `gofmt`/`goimports`; lint with `golangci-lint` (config in `backend/.golangci.yml`).
- Use `errors.Is` for sentinel comparisons; wrap errors with `%w`.

### Frontend (TypeScript/React)
- Strict TypeScript. Lint with ESLint (`frontend/eslint.config.js`); format with Prettier.
- API access goes through `src/api.ts`; custom-field validation/coercion through `src/customFields.ts`.
- Keep the API base URL empty by default (same-origin via the nginx proxy).

### API contract
- Any behavior change MUST update `api/openapi.yaml` and the relevant tests.
- Update the README when configuration or commands change.

## Common commands

Run `make help` for the full list. Key targets:

```bash
make up                  # build + start full stack (postgres, app, frontend)
make down                # stop and remove volumes

make backend-test        # Go unit tests
make backend-cover       # unit tests + 70% coverage gate
make backend-integration # integration tests (needs TEST_DATABASE_URL)
make backend-lint        # golangci-lint
make migrate-up          # apply migrations (needs DATABASE_URL)

make frontend-test       # Vitest
make frontend-lint       # ESLint
make frontend-build      # production build
make e2e                 # Playwright create/edit flow
```

No Go/Node toolchain locally? Every command above can be run inside the official
Docker images, e.g.:

```bash
docker run --rm -v "$PWD/backend":/src -w /src golang:1.26-bookworm go test ./...
docker run --rm -v "$PWD/frontend":/app -w /app node:22-bookworm-slim sh -c "npm ci && npm test"
```

## Definition of done for a change

1. Code compiles; `go vet` and `golangci-lint` are clean.
2. Backend unit tests pass and coverage stays ≥ 70%; frontend tests pass.
3. `api/openapi.yaml` and `README.md` updated if behavior/commands changed.
4. Migrations are forward-only and apply cleanly (`up` then `down`).
5. No secrets, `.env`, `node_modules`, build output, or coverage files committed
   (see `.gitignore`).
6. Changes stay within the released v1 data model and the v2 Authentik SSO
   feature scope.

## Safety / operational notes

- Never commit real secrets. Local config lives in `.env` (git-ignored);
  `.env.example` documents every variable.
- Migrations are destructive if written carelessly — review `down` scripts.
- Prefer small, reviewable commits with SemVer-aware messages.
